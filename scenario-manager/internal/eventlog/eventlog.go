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

// Package eventlog provides the lightweight scenario-observability logger.
// Scenario Manager emits exactly two kinds of records per scenario: one Job
// creation or adoption record (when the runner-start reconciler creates or
// confirms the deterministic Job) and one terminal scenario-outcome record
// (when the scenario reaches a terminal state — Failed at runner start, or
// Completed or Failed during observation). SM does not log every successful
// repetition or every unchanged observation poll, and no record carries
// credentials or recipe payloads.
//
// The Logger interface is resource-neutral so the runner-start and observation
// schedulers can emit records without importing Kubernetes types. A NopLogger
// discards records; tests use a capturing fake.
//
// A terminal fail record carries the allowlisted failing step in Stage: one
// of the fixed Stage* values, chosen at the failing branch and never a
// free-form error string, object content, ConfigMap data, or credential
// material.
package eventlog

import "sync"

// Event is the kind of scenario-observability record.
type Event string

const (
	// EventCreate is emitted when the runner-start reconciler creates the
	// deterministic Job.
	EventCreate Event = "create"
	// EventAdopt is emitted when the runner-start reconciler confirms an
	// already-existing deterministic Job (AlreadyExists recovery).
	EventAdopt Event = "adopt"
	// EventComplete is emitted when observation observes Kubernetes
	// Complete=True and the scenario advances to PostProcessing.
	EventComplete Event = "complete"
	// EventFail is emitted when the scenario reaches a terminal Failed state,
	// whether at runner start (Collision/Forbidden/ProjectionInvalid) or
	// during observation (Failed/Collision/Forbidden).
	EventFail Event = "fail"
)

// Record is one lightweight scenario-observability record. It carries exactly
// the required scenario fields and never credentials or recipe payloads. The
// ComputedReps field is zero for creation/adoption records and the final
// monotonic count for terminal records.
type Record struct {
	Event         Event
	Namespace     string // experiment namespace
	Experiment    string // experiment name
	ScenarioID    int
	Attempt       int // translation attempt
	JobName       string
	RequestedReps int
	ComputedReps  int
	Outcome       string // stable outcome name
	Stage         string // allowlisted failing step; one of the Stage* values on a terminal fail record, empty otherwise
	Reason        string // short reason; must not contain credential material
}

// Logger emits scenario-observability records.
type Logger interface {
	Log(rec Record)
}

// Stage values are the allowlisted runner-start failing steps a terminal
// fail record may carry. Stage is a structured, fixed-vocabulary diagnostic:
// it is set at the failing branch to exactly one of these values and is
// never derived from an error string or object content. Stage is empty on
// non-fail records.
const (
	// StageProjection means the persisted runner-start projection failed
	// integrity or validation before any Kubernetes call: the recipe mode or
	// accepted configmap data does not resolve, or the persisted runner
	// image does not validate (digest form, repository match).
	StageProjection = "projection"
	// StageAdmission means a live admission check failed before any runner
	// object is created: the experiment get or lifecycle gate, the registry
	// Secret fetch, content, authority, and auth validation, or the runner
	// ServiceAccount get.
	StageAdmission = "admission"
	// StageJobBuild means the effective Job failed to build from the
	// Operator-validated template (invalid seed coordinates, template, or
	// request values).
	StageJobBuild = "job-build"
	// StageConfigMapEnsure means the runner artifact ConfigMap create or
	// its AlreadyExists verification (immutable flag, owner identity,
	// exact contents) failed.
	StageConfigMapEnsure = "configmap-ensure"
	// StageJobCreate means the runner Job create, or the AlreadyExists
	// verification of the existing Job, failed.
	StageJobCreate = "job-create"
)

// NopLogger discards all records.
type NopLogger struct{}

// Log implements Logger by discarding the record.
func (NopLogger) Log(Record) {}

// Recorder is an in-memory Logger for tests. It is safe for concurrent use.
type Recorder struct {
	mu      sync.Mutex
	records []Record
}

// Log appends the record.
func (r *Recorder) Log(rec Record) {
	r.mu.Lock()
	r.records = append(r.records, rec)
	r.mu.Unlock()
}

// Records returns a copy of the captured records.
func (r *Recorder) Records() []Record {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]Record, len(r.records))
	copy(out, r.records)
	return out
}
