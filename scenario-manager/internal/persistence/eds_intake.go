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

package persistence

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

// ScenarioIntakeRecord is the per-scenario subset the EDS batch handler maps
// from a transport-neutral communication.ScenarioRecord before insertion. It
// is restricted to the columns the EDS supplies; the remaining scenario_status
// columns take their schema defaults (state=Created, runner_round=1,
// number_of_computed_reps=0, round_computed_reps=0, translation_attempts=0,
// evaluation_attempts=0, container_image=NULL, translation_*_at=NULL,
// evaluation_*_at=NULL). round_reps is inserted explicitly as the round-1
// value: number_of_reps, so every later round reads a single round_reps column.
// ScenarioSeed is the required integer scenario seed the EDS resolved from the
// saved simulation_parameters view and published on the wire
// (0..9223372036854775807); the communication-layer strict wire validation has
// already refused missing, null, string, or out-of-range forms as permanent
// poison before this record exists.
type ScenarioIntakeRecord struct {
	Priority         int
	NumberOfReps     int
	RecipeInfo       json.RawMessage
	ConfidenceMetric *float64
	ScenarioSeed     int64
}

// InsertScenarioBatch registers the (namespace, project) pair idempotently
// with the experiment's root seed and inserts every intake record as a
// Created scenario_status row in a single statement. It returns the number of
// rows inserted.
//
// The project is registered with RegisterProject so the namespace/name pair
// exists before the FK-bearing scenario rows are inserted; the registration
// verifies the stored root seed against the supplied one (idempotent for an
// equal seed, failing closed on a mismatch). There is no rootless
// project-row creation path. A nil recipe_info or confidence_metric is
// inserted as NULL. number_of_reps and scenario_seed are stored verbatim; the
// communication-layer rep-range and scenario-seed guards (MinReps..MaxReps,
// 0..9223372036854775807) have already rejected invalid batches as permanent
// poison before this function is called.
func InsertScenarioBatch(ctx context.Context, db DB, namespace, project string, rootSeed int64, records []ScenarioIntakeRecord) (int, error) {
	namespace = strings.TrimSpace(namespace)
	project = strings.TrimSpace(project)
	if namespace == "" || project == "" {
		return 0, fmt.Errorf("eds batch namespace and project must not be empty")
	}
	if len(records) == 0 {
		return 0, nil
	}
	if db == nil {
		return 0, fmt.Errorf("db must not be nil")
	}

	projectID, err := RegisterProject(ctx, db, namespace, project, rootSeed)
	if err != nil {
		return 0, fmt.Errorf("register project %s/%s: %w", namespace, project, err)
	}

	table := ScenarioStatusTable()
	// A single multi-row INSERT keeps the batch atomic. The schema defaults
	// supply state, number_of_computed_reps, round_computed_reps,
	// translation_attempts, evaluation_attempts, the two translation
	// publication timestamps, the two evaluation publication timestamps,
	// runner_round (round 1), and container_image. round_reps is the only
	// round column the intake supplies: the round-1 requested count equals
	// number_of_reps. scenario_seed is the per-scenario seed persisted at
	// scenario scope; the root seed stays at project scope and is not
	// duplicated into scenario_status.
	values := make([]string, 0, len(records))
	args := make([]interface{}, 0, len(records)*8)
	placeholder := 1
	for _, r := range records {
		values = append(values, fmt.Sprintf("($%d, $%d, $%d, $%d, $%d, $%d, $%d, $%d)", placeholder, placeholder+1, placeholder+2, placeholder+3, placeholder+4, placeholder+5, placeholder+6, placeholder+7))
		args = append(args, projectID, ScenarioStateCreated, r.Priority, r.NumberOfReps, r.NumberOfReps, r.RecipeInfo, r.ConfidenceMetric, r.ScenarioSeed)
		placeholder += 8
	}
	query := fmt.Sprintf(`
		INSERT INTO %s (project_id, state, priority, number_of_reps, round_reps, recipe_info, confidence_metric, scenario_seed)
		VALUES %s`,
		table, strings.Join(values, ", "))

	res, err := db.ExecContext(ctx, query, args...)
	if err != nil {
		return 0, fmt.Errorf("insert scenario batch for project %s/%s: %w", namespace, project, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("rows affected for scenario batch insert: %w", err)
	}
	return int(affected), nil
}

// MarkScenarioStartingRunners applies the guarded Scheduled -> StartingRunners
// transition and records the accepted translation outcome: the effective
// runner image digest and the nullable configmap file data. It is the
// persistence backing for the Translator-ready handler: only a row that is
// currently Scheduled for the EXACT translation attempt AND has a non-null
// translation_request_published_at (the request was durably accepted by the
// transport) may advance. The accepted digest, the configmap JSONB, and the
// state transition land in the same guarded update, so an obsolete or
// duplicate ready can never replace either artifact of the first accepted
// outcome. A false result means the row was no longer an eligible Scheduled
// attempt for the exact attempt (already advanced, cancelled back to
// Created, failed, or stale): the caller treats the ready message as handled
// without a transition.
//
// containerImage must be non-empty; the communication-layer adapter validates
// the digest shape before this call (for the ConfigMap-only recipe the
// handler resolves the effective image from spec.translator.baseimage). A nil
// configMap stores SQL NULL (no mount); a non-nil configMap stores the
// validated accepted file data as JSONB. The transition sets updated_at =
// NOW() and leaves the two publication timestamps intact for audit.
func MarkScenarioStartingRunners(ctx context.Context, db DB, scenarioID, attempt int, containerImage string, configMap []byte) (bool, error) {
	if scenarioID <= 0 {
		return false, errPositiveID
	}
	if attempt <= 0 {
		return false, errPositiveAttempt
	}
	if strings.TrimSpace(containerImage) == "" {
		return false, fmt.Errorf("container image must not be empty")
	}
	if db == nil {
		return false, fmt.Errorf("db must not be nil")
	}

	table := ScenarioStatusTable()
	var configMapArg interface{}
	if configMap != nil {
		configMapArg = configMap
	}
	query := fmt.Sprintf(`
		UPDATE %s
		SET state = $2,
			container_image = $3,
			configmap = $4,
			updated_at = NOW()
		WHERE id = $1
			AND state = $5
			AND translation_attempts = $6
			AND translation_request_published_at IS NOT NULL`,
		table)
	res, err := db.ExecContext(ctx, query, scenarioID, ScenarioStateStartingRunners, containerImage, configMapArg, ScenarioStateScheduled, attempt)
	if err != nil {
		return false, fmt.Errorf("mark scenario %d starting runners: %w", scenarioID, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("rows affected for starting runners transition: %w", err)
	}
	return affected > 0, nil
}
