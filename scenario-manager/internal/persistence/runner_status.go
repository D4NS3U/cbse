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
	"database/sql"
	"errors"
	"fmt"
)

// This file owns the runner-start and observation persistence surface: the
// guarded StartingRunners/InProcessing transitions, the monotonic
// computed-repetitions update, the runner-start and observation projections,
// and the discovery queries that list StartingRunners and InProcessing
// scenario IDs in ascending positive-ID order.
//
// The bounded ordered runner-start scheduler
// (scenario-manager/internal/runnerstart) discovers StartingRunners rows
// directly and the per-scenario observation queue
// (scenario-manager/internal/observation) discovers InProcessing rows
// directly. Both use the deterministic Job name and guarded database
// transitions so multiple SM replicas converge.

// nonTerminalFailureStates lists the non-terminal scenario states from which a
// guarded single-row failure transition is permitted. It mirrors the
// terminal-action bulk set so a runtime Forbidden, ownership collision, or
// invalid projection can fail an individual scenario from any non-terminal
// state the runner-start or observation workflows encounter.
var nonTerminalFailureStates = []string{
	ScenarioStateCreated,
	ScenarioStateScheduled,
	ScenarioStateStartingRunners,
	ScenarioStateInProcessing,
	ScenarioStatePostProcessing,
}

// failureAllowList lets MarkScenarioFailedFrom reject an unexpected from-state
// without a SQL round-trip.
var failureAllowList = func() map[string]struct{} {
	m := make(map[string]struct{}, len(nonTerminalFailureStates))
	for _, s := range nonTerminalFailureStates {
		m[s] = struct{}{}
	}
	return m
}()

// MarkScenarioInProcessing transitions a scenario from StartingRunners to
// InProcessing. It is the guarded runner-start success transition applied after
// a matching Job exists (created or ownership-verified AlreadyExists). A false
// result means the row was no longer StartingRunners: either another replica
// won the transition (stale success), or the lifecycle gate closed and the
// terminal action already moved the row to Failed. The caller treats a
// zero-row result as stale success unless it created the Job, in which case it
// follows the create/gate-closure cleanup contract.
func MarkScenarioInProcessing(ctx context.Context, db DB, scenarioID int) (bool, error) {
	if scenarioID <= 0 {
		return false, errPositiveID
	}
	query := fmt.Sprintf(`
		UPDATE %s
		SET state = $2, updated_at = NOW()
		WHERE id = $1 AND state = $3`,
		ScenarioStatusTable())
	res, err := db.ExecContext(ctx, query, scenarioID, ScenarioStateInProcessing, ScenarioStateStartingRunners)
	if err != nil {
		return false, fmt.Errorf("mark scenario %d in-processing: %w", scenarioID, err)
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("inspect in-processing update for scenario %d: %w", scenarioID, err)
	}
	return rows > 0, nil
}

// MarkScenarioPostProcessing transitions a scenario from InProcessing to
// PostProcessing. It is applied after a Complete Job recorded all requested
// repetitions of the current round. A false result means the row was no
// longer InProcessing (stale success or terminal action). This branch does
// not execute post-processing; PostProcessing is the evaluation-boundary
// state from which the scenario either finishes (guarded Finished) or claims
// a new runner round (guarded StartingRunners round-claim).
func MarkScenarioPostProcessing(ctx context.Context, db DB, scenarioID int) (bool, error) {
	if scenarioID <= 0 {
		return false, errPositiveID
	}
	query := fmt.Sprintf(`
		UPDATE %s
		SET state = $2, updated_at = NOW()
		WHERE id = $1 AND state = $3`,
		ScenarioStatusTable())
	res, err := db.ExecContext(ctx, query, scenarioID, ScenarioStatePostProcessing, ScenarioStateInProcessing)
	if err != nil {
		return false, fmt.Errorf("mark scenario %d post-processing: %w", scenarioID, err)
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("inspect post-processing update for scenario %d: %w", scenarioID, err)
	}
	return rows > 0, nil
}

// MarkScenarioFailedFrom transitions a scenario to Failed only when its current
// state is exactly fromState, preserving computed repetitions, attempts,
// timestamps, the runner image, and diagnostics. It is the guarded single-row
// failure transition for runner-start startup failures
// (StartingRunners -> Failed) and observation failures
// (InProcessing -> Failed). A false result is a stale no-op. An unsupported
// fromState is a programmer error and returns an error without a SQL round-trip.
func MarkScenarioFailedFrom(ctx context.Context, db DB, scenarioID int, fromState string) (bool, error) {
	if scenarioID <= 0 {
		return false, errPositiveID
	}
	if _, ok := failureAllowList[fromState]; !ok {
		return false, fmt.Errorf("unsupported failure source state %q", fromState)
	}
	query := fmt.Sprintf(`
		UPDATE %s
		SET state = $2, updated_at = NOW()
		WHERE id = $1 AND state = $3`,
		ScenarioStatusTable())
	res, err := db.ExecContext(ctx, query, scenarioID, ScenarioStateFailed, fromState)
	if err != nil {
		return false, fmt.Errorf("mark scenario %d failed from %q: %w", scenarioID, fromState, err)
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("inspect failure update for scenario %d: %w", scenarioID, err)
	}
	return rows > 0, nil
}

// UpdateScenarioComputedRepsForRound is the round-scoped computed-reps update.
// It maintains two bookkeeping columns in one guarded single-row update:
//
//   - round_computed_reps (the current round's completed reps) becomes
//     LEAST(round_reps, GREATEST(round_computed_reps, count)): monotone within
//     the round, clamped to the round's requested count.
//   - number_of_computed_reps (the total across all rounds) accumulates as
//     GREATEST(total, total - priorRound + newRound), where priorRound is the
//     pre-update round_computed_reps and newRound is the post-update value:
//     each update adds exactly the round's newly completed reps to the running
//     total, and the GREATEST keeps the total monotone under redelivered or
//     out-of-order counts. The single-round equality pin holds by
//     construction: when round 1 completes, round_computed_reps == round_reps
//     == number_of_reps, so the total equals number_of_reps.
//
// The update is guarded by scenario ID, state InProcessing, and the requested
// runner round (only the current round's row may be updated). The adapter
// validates completedIndexes against 0..round_reps-1 before calling. It
// returns the resulting cross-round total and whether a row matched. A false
// match means the row was no longer InProcessing in that round (stale success
// or terminal action); the caller does not apply a further transition.
//
// SQL note: the total expression is listed before the round-column update so
// it evaluates against the original row values (the old round_computed_reps);
// the round-column expression repeats the same pure function of the old row,
// so the statement is correct regardless of whether the database re-evaluates
// later SET expressions against already-updated columns.
func UpdateScenarioComputedRepsForRound(ctx context.Context, db DB, scenarioID, round, roundCount int) (int, bool, error) {
	if scenarioID <= 0 {
		return 0, false, errPositiveID
	}
	if round < 1 {
		return 0, false, fmt.Errorf("runner round must be positive")
	}
	if roundCount < 0 {
		return 0, false, fmt.Errorf("computed reps count must not be negative")
	}
	query := fmt.Sprintf(`
		UPDATE %s
		SET number_of_computed_reps = GREATEST(
				number_of_computed_reps,
				number_of_computed_reps
					+ LEAST(round_reps, GREATEST(round_computed_reps, $2))
					- round_computed_reps),
			round_computed_reps = LEAST(round_reps, GREATEST(round_computed_reps, $2))
		WHERE id = $1 AND state = $3 AND runner_round = $4
		RETURNING number_of_computed_reps`,
		ScenarioStatusTable())
	var total int
	err := db.QueryRowContext(ctx, query, scenarioID, roundCount, ScenarioStateInProcessing, round).Scan(&total)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, false, nil
		}
		return 0, false, fmt.Errorf("update computed reps for scenario %d round %d: %w", scenarioID, round, err)
	}
	return total, true, nil
}

// RunnerStartProjection is the DB projection the runner-start reconciler loads
// for one StartingRunners scenario. It carries the persisted runner digest
// (container_image), the accepted configmap file data (ConfigMap; nil means
// the row stored SQL NULL and no ConfigMap is materialized), the requested and
// computed repetition counts, the current runner round and the round's
// requested count (round_reps is the Job's completion count; round 1 equals
// number_of_reps), the translation attempt, the static project identity needed
// to read the live experiment from Kubernetes, and the two replication seed
// coordinates: RootSeed from project.root_seed and ScenarioSeed from
// scenario_status.scenario_seed through the existing project join. The
// seeds are persisted scientific identity, not runtime configuration: they
// are never stored in the status subresource, labels, annotations, NATS
// subjects, or Secrets, and D2 consumes this projection to build the runner
// Job environment.
type RunnerStartProjection struct {
	ID                   int
	TranslationAttempt   int
	NumberOfReps         int
	NumberOfComputedReps int
	Round                int
	RoundReps            int
	ContainerImage       string
	ConfigMap            []byte
	ProjectNamespace     string
	ProjectName          string
	RootSeed             int64
	ScenarioSeed         int64
}

// LoadRunnerStartProjection loads the runner-start projection for one scenario
// that is currently in StartingRunners. A nil result with nil error means the
// row is absent or no longer StartingRunners (stale): the reconciler removes
// the ID without a state transition.
func LoadRunnerStartProjection(ctx context.Context, db DB, scenarioID int) (*RunnerStartProjection, error) {
	if scenarioID <= 0 {
		return nil, errPositiveID
	}
	query := fmt.Sprintf(`
		SELECT s.id, s.translation_attempts, s.number_of_reps, s.number_of_computed_reps,
			s.runner_round, s.round_reps,
			COALESCE(s.container_image, ''), s.configmap,
			p.project_namespace, p.project_name,
			p.root_seed, s.scenario_seed
		FROM %s s
		JOIN %s p ON p.id = s.project_id
		WHERE s.id = $1 AND s.state = $2`,
		ScenarioStatusTable(), ProjectTable())
	var pr RunnerStartProjection
	var containerImage sql.NullString
	err := db.QueryRowContext(ctx, query, scenarioID, ScenarioStateStartingRunners).Scan(
		&pr.ID, &pr.TranslationAttempt, &pr.NumberOfReps, &pr.NumberOfComputedReps,
		&pr.Round, &pr.RoundReps,
		&containerImage, &pr.ConfigMap,
		&pr.ProjectNamespace, &pr.ProjectName,
		&pr.RootSeed, &pr.ScenarioSeed,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("load runner-start projection for scenario %d: %w", scenarioID, err)
	}
	pr.ContainerImage = containerImage.String
	return &pr, nil
}

// ObservationProjection is the DB projection the observation worker loads for
// one InProcessing scenario. It carries the original and current round's
// requested repetition counts, the computed repetition total, the translation
// attempt, the current runner round (the Job name is derived from it), and the
// static project identity needed to read the live experiment and the
// deterministic Job from Kubernetes.
type ObservationProjection struct {
	ID                   int
	TranslationAttempt   int
	NumberOfReps         int
	NumberOfComputedReps int
	Round                int
	RoundReps            int
	ProjectNamespace     string
	ProjectName          string
}

// LoadObservationProjection loads the observation projection for one scenario
// that is currently in InProcessing. A nil result with nil error means the row
// is absent or no longer InProcessing (stale): the observation is a successful
// no-op.
func LoadObservationProjection(ctx context.Context, db DB, scenarioID int) (*ObservationProjection, error) {
	if scenarioID <= 0 {
		return nil, errPositiveID
	}
	query := fmt.Sprintf(`
		SELECT s.id, s.translation_attempts, s.number_of_reps, s.number_of_computed_reps,
			s.runner_round, s.round_reps,
			p.project_namespace, p.project_name
		FROM %s s
		JOIN %s p ON p.id = s.project_id
		WHERE s.id = $1 AND s.state = $2`,
		ScenarioStatusTable(), ProjectTable())
	var pr ObservationProjection
	err := db.QueryRowContext(ctx, query, scenarioID, ScenarioStateInProcessing).Scan(
		&pr.ID, &pr.TranslationAttempt, &pr.NumberOfReps, &pr.NumberOfComputedReps,
		&pr.Round, &pr.RoundReps,
		&pr.ProjectNamespace, &pr.ProjectName,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("load observation projection for scenario %d: %w", scenarioID, err)
	}
	return &pr, nil
}

// ListStartingRunnersScenarios returns every scenario ID currently in
// StartingRunners with a positive id, ordered by ascending id. The runner-start
// scheduler uses the positive scenario-status id as its process-local
// de-duplication key.
func ListStartingRunnersScenarios(ctx context.Context, db DB) ([]int, error) {
	return listScenariosByState(ctx, db, ScenarioStateStartingRunners)
}

// ListInProcessingScenarios returns every scenario ID currently in
// InProcessing with a positive id, ordered by ascending id. The observation
// queue adds these keys to its de-duplicating work set each discovery tick.
func ListInProcessingScenarios(ctx context.Context, db DB) ([]int, error) {
	return listScenariosByState(ctx, db, ScenarioStateInProcessing)
}

func listScenariosByState(ctx context.Context, db DB, state string) ([]int, error) {
	query := fmt.Sprintf(`
		SELECT id FROM %s
		WHERE id > 0 AND state = $1
		ORDER BY id ASC`,
		ScenarioStatusTable())
	rows, err := db.QueryContext(ctx, query, state)
	if err != nil {
		return nil, fmt.Errorf("list %s scenarios: %w", state, err)
	}
	defer rows.Close()
	var ids []int
	for rows.Next() {
		var id int
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan %s scenario id: %w", state, err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate %s scenario ids: %w", state, err)
	}
	return ids, nil
}
