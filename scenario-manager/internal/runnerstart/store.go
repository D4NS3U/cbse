// Copyright 2025-2026 Daniel Seufferth
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Package runnerstart implements the bounded ordered runner-start scheduler.
// It discovers every StartingRunners scenario from the Core DB in ascending
// positive-ID order, de-duplicates the process-local ready, delayed, and
// in-flight sets by scenario-status ID, dispatches the lowest currently
// eligible ID to a free reconciler, and applies the guarded database
// transition dictated by the resource-neutral scheduler adapter outcome. A
// transient failure records a process-local nextEligibleAt five seconds after
// the attempt completes without occupying a reconciler; when the delay expires
// the ID rejoins the eligible set and regains its ascending-ID position. The
// scheduler is process-local: a restart loses the in-memory state and the
// immediate discovery reconstructs it from the authoritative database rows.
package runnerstart

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/D4NS3U/cbse/scenario-manager/internal/communication"
	"github.com/D4NS3U/cbse/scenario-manager/internal/persistence"
)

// Projection is the runner-start DB projection for one StartingRunners scenario.
// It is a self-contained copy of persistence.RunnerStartProjection so the
// scheduler contract does not depend on the persistence struct layout.
// RootSeed and ScenarioSeed are the persisted seed coordinates (D1);
// NumberOfComputedReps is the cumulative completed count persisted before the
// current round and becomes the request's ReplicationOffset (D2).
// ConfigMap is the accepted A1 artifact file data (the persisted
// scenario_status.configmap JSONB decoded to a flat map); nil means the row
// stored SQL NULL and no artifact ConfigMap is materialized. ArtifactMode is
// the accepted recipe artifact output mode resolved from the persisted
// recipe_info ("image", "configmap", "both"); it is never inferred from the
// digests or from the presence of ConfigMap.
type Projection struct {
	ID                   int
	TranslationAttempt   int
	NumberOfReps         int
	NumberOfComputedReps int
	Round                int
	RoundReps            int
	ContainerImage       string
	ProjectNamespace     string
	ProjectName          string
	RootSeed             int64
	ScenarioSeed         int64
	ConfigMap            map[string]string
	ArtifactMode         string
}

// ErrInvalidProjection is the permanent projection-integrity failure: the
// persisted recipe_info does not resolve to a valid artifact output mode, or
// the accepted configmap JSONB is not decodable into a flat string map. The
// worker moves the scenario StartingRunners -> Failed (the mode is never
// inferred) and makes no Kubernetes call. It is distinct from a transport
// error, which is transient.
var ErrInvalidProjection = errors.New("runner-start projection violates the accepted-outcome invariant")

// Store is the Core DB surface the runner-start scheduler needs. The guarded
// MarkInProcessing and MarkFailed transitions are single-row UPDATEs that return
// false when the row was no longer in the expected source state (stale success
// or lifecycle-gate closure). A nil projection from LoadProjection means the
// row is absent or no longer StartingRunners (stale): the scheduler removes the
// ID without a state transition.
type Store interface {
	ListStartingRunners(ctx context.Context) ([]int, error)
	LoadProjection(ctx context.Context, scenarioID int) (*Projection, error)
	MarkInProcessing(ctx context.Context, scenarioID int) (bool, error)
	MarkFailed(ctx context.Context, scenarioID int) (bool, error)
}

// PersistenceStore adapts a persistence.DB to the runnerstart.Store interface.
// It is the production Core DB surface; tests use a fake Store.
type PersistenceStore struct {
	DB persistence.DB
}

// ListStartingRunners returns every StartingRunners scenario ID in ascending
// positive-ID order.
func (s *PersistenceStore) ListStartingRunners(ctx context.Context) ([]int, error) {
	return persistence.ListStartingRunnersScenarios(ctx, s.DB)
}

// LoadProjection loads the runner-start projection for one StartingRunners
// scenario, including the accepted artifact outcome: the decoded configmap
// file data and the recipe artifact mode. A nil result with nil error means
// the row is absent or no longer StartingRunners (stale): the scheduler
// removes the ID without a state transition. An error wrapped with
// ErrInvalidProjection is a permanent projection-integrity failure.
func (s *PersistenceStore) LoadProjection(ctx context.Context, scenarioID int) (*Projection, error) {
	p, err := persistence.LoadRunnerStartProjection(ctx, s.DB, scenarioID)
	if err != nil {
		return nil, err
	}
	if p == nil {
		return nil, nil
	}

	// The requested artifact mode is read from the scenario's persisted
	// recipe (the A1 read contract); a nil recipe is the legacy image
	// default. A row gone between the two reads is stale (nil projection).
	recipeInfo, found, err := persistence.LoadScenarioRecipeInfo(ctx, s.DB, scenarioID)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, nil
	}
	mode, err := communication.RecipeInfoArtifactMode(recipeInfo)
	if err != nil {
		return nil, fmt.Errorf("%w: scenario %d: %v", ErrInvalidProjection, scenarioID, err)
	}

	// The accepted configmap data is the JSONB stored by the attempt-guarded
	// accept transition; SQL NULL means no artifact ConfigMap.
	var configMap map[string]string
	if len(p.ConfigMap) != 0 {
		if err := json.Unmarshal(p.ConfigMap, &configMap); err != nil {
			return nil, fmt.Errorf("%w: scenario %d: %v", ErrInvalidProjection, scenarioID, err)
		}
	}

	return &Projection{
		ID:                   p.ID,
		TranslationAttempt:   p.TranslationAttempt,
		NumberOfReps:         p.NumberOfReps,
		NumberOfComputedReps: p.NumberOfComputedReps,
		Round:                p.Round,
		RoundReps:            p.RoundReps,
		ContainerImage:       p.ContainerImage,
		ProjectNamespace:     p.ProjectNamespace,
		ProjectName:          p.ProjectName,
		RootSeed:             p.RootSeed,
		ScenarioSeed:         p.ScenarioSeed,
		ConfigMap:            configMap,
		ArtifactMode:         mode,
	}, nil
}

// MarkInProcessing is the guarded StartingRunners -> InProcessing transition.
// A false result means the row was no longer StartingRunners.
func (s *PersistenceStore) MarkInProcessing(ctx context.Context, scenarioID int) (bool, error) {
	return persistence.MarkScenarioInProcessing(ctx, s.DB, scenarioID)
}

// MarkFailed is the guarded StartingRunners -> Failed transition for a
// permanent startup failure. A false result means the row was no longer
// StartingRunners (stale no-op).
func (s *PersistenceStore) MarkFailed(ctx context.Context, scenarioID int) (bool, error) {
	return persistence.MarkScenarioFailedFrom(ctx, s.DB, scenarioID, persistence.ScenarioStateStartingRunners)
}

// Config fixes the runner-start scheduler behavior for the lifetime of the SM
// process. Workers is the number of reconciler goroutines (1..64). The discovery
// interval and transient delay default to five seconds; tests may shorten them
// to assert ordering without waiting.
type Config struct {
	Workers           int
	DiscoveryInterval time.Duration
	TransientDelay    time.Duration
}

func (c Config) withDefaults() Config {
	out := c
	if out.DiscoveryInterval <= 0 {
		out.DiscoveryInterval = 5 * time.Second
	}
	if out.TransientDelay <= 0 {
		out.TransientDelay = 5 * time.Second
	}
	return out
}

// validateWorkers returns a programmer error if Workers is outside 1..64. The
// startup configuration package performs the env-parse and SM-startup fatal
// check; this guard defends direct construction (tests and wiring).
func validateWorkers(workers int) error {
	if workers < 1 || workers > 64 {
		return fmt.Errorf("runner-start workers %d out of range [1,64]", workers)
	}
	return nil
}
