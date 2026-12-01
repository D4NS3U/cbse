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

package scheduler

import (
	"context"
	"testing"
)

// passthroughAdapter records the received RunnerStartRequest and returns a
// Created outcome. It stands in for the workload adapter so the resource-
// neutral request contract can be tested without a Kubernetes surface.
type passthroughAdapter struct {
	got RunnerStartRequest
}

func (a *passthroughAdapter) Start(ctx context.Context, req RunnerStartRequest) RunnerStartResult {
	a.got = req
	return RunnerStartResult{Outcome: RunnerStartCreated, JobName: "job-x", CreatedJobUID: "uid-x"}
}

func (a *passthroughAdapter) DeleteCreated(ctx context.Context, namespace, name, createdUID string) error {
	return nil
}

// TestRunnerStartRequestCarriesReplicationCoordinates pins the D2 contract:
// RunnerStartRequest carries the persisted seed coordinates RootSeed (int64)
// and ScenarioSeed (int64) plus the cumulative ReplicationOffset (int), and
// the adapter boundary passes them through unchanged. The offset is the value
// the projection supplied (the cumulative completed count before the round),
// not a value derived from the round number or the requested reps.
func TestRunnerStartRequestCarriesReplicationCoordinates(t *testing.T) {
	adapter := &passthroughAdapter{}
	var boundary RunnerStartAdapter = adapter // compile-time contract pin

	req := RunnerStartRequest{
		Namespace:          "ns-x",
		ExperimentName:     "exp-x",
		ScenarioID:         7,
		TranslationAttempt: 2,
		NumberOfReps:       5,
		Round:              3,
		ContainerImage:     "registry.example.com/cbse/runner@sha256:" + "a1",
		RootSeed:           123456789,
		ScenarioSeed:       1001,
		ReplicationOffset:  30,
	}
	boundary.Start(context.Background(), req)

	got := adapter.got
	if got.RootSeed != 123456789 || got.ScenarioSeed != 1001 || got.ReplicationOffset != 30 {
		t.Fatalf("coordinates = root %d / scenario %d / offset %d; want root 123456789 / scenario 1001 / offset 30 (carried unchanged, not derived from Round %d or NumberOfReps %d)",
			got.RootSeed, got.ScenarioSeed, got.ReplicationOffset, got.Round, got.NumberOfReps)
	}
}

// TestRunnerStartRequestExplicitZeroOffset pins the initial-round contract:
// a zero ReplicationOffset is the explicit "cumulative completed count before
// the round is zero" value, distinct from an omitted one at the interface
// boundary (both are the same int zero, and the boundary carries no marker).
func TestRunnerStartRequestExplicitZeroOffset(t *testing.T) {
	adapter := &passthroughAdapter{}
	var boundary RunnerStartAdapter = adapter

	req := RunnerStartRequest{
		Namespace: "ns-x", ExperimentName: "exp-x",
		ScenarioID: 7, TranslationAttempt: 1,
		NumberOfReps: 5, Round: 1,
		ContainerImage: "registry.example.com/cbse/runner@sha256:" + "a1",
		RootSeed:       0, ScenarioSeed: 0,
		ReplicationOffset: 0,
	}
	boundary.Start(context.Background(), req)

	if got := adapter.got; got.ReplicationOffset != 0 || got.RootSeed != 0 || got.ScenarioSeed != 0 {
		t.Fatalf("initial-round coordinates = root %d / scenario %d / offset %d; want the explicit zeros",
			got.RootSeed, got.ScenarioSeed, got.ReplicationOffset)
	}
}
