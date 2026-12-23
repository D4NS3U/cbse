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

package core

import (
	"context"
	"errors"
	"log"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/D4NS3U/cbse/scenario-manager/internal/config"
	"github.com/D4NS3U/cbse/scenario-manager/internal/eventlog"
	"github.com/D4NS3U/cbse/scenario-manager/internal/runnerstart"
	"github.com/D4NS3U/cbse/scenario-manager/internal/scheduler"
)

// Env var name literals for the messaging template/stream-name checks (the
// names are unexported in package messaging).
const (
	edsAvailableTemplateEnv = "SCENARIO_MANAGER_EDS_AVAILABLE_SUBJECT_TEMPLATE"
	edsStreamNameEnv        = "SCENARIO_MANAGER_EDS_STREAM_NAME"
)

// envMap returns a getenv function over a map, defaulting missing keys to "".
func envMap(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

// baseEnv returns a getenv with valid alpha4 defaults so each test mutates one
// setting to isolate a failure class.
func baseEnv() map[string]string {
	return map[string]string{
		// Valid runner-start workers (default 4).
		// (absent resolves to default; set explicitly to "" is invalid)
		// NATS authentication-free.
		natsURLEnv: "nats://nats:4222",
		// Single release/experiment watch namespace (v0.1 required).
		config.WatchNamespaceEnv: "cbse-system",
		// Core DB credentials present (form only; not opened by these tests).
		coreDBDSNEnv:      "postgres://db:5432/cbse",
		coreDBUserEnv:     "cbse",
		coreDBPasswordEnv: "secret",
	}
}

func TestValidatePureConfigAcceptsDefaults(t *testing.T) {
	cfg, err := validatePureConfig(envMap(baseEnv()))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.workers != 4 {
		t.Fatalf("workers = %d; want default 4", cfg.workers)
	}
}

func TestValidatePureConfigRejectsMalformedWorkers(t *testing.T) {
	env := baseEnv()
	env[config.RunnerStartWorkersEnv] = "notanumber"
	if _, err := validatePureConfig(envMap(env)); err == nil {
		t.Fatal("malformed worker count: want error")
	}
}

func TestValidatePureConfigRejectsZeroWorkers(t *testing.T) {
	env := baseEnv()
	env[config.RunnerStartWorkersEnv] = "0"
	if _, err := validatePureConfig(envMap(env)); err == nil {
		t.Fatal("zero worker count: want error")
	}
}

func TestValidatePureConfigRejectsTooManyWorkers(t *testing.T) {
	env := baseEnv()
	env[config.RunnerStartWorkersEnv] = "65"
	if _, err := validatePureConfig(envMap(env)); err == nil {
		t.Fatal("worker count > 64: want error")
	}
}

func TestValidatePureConfigRejectsNonCanonicalTemplate(t *testing.T) {
	env := baseEnv()
	env[edsAvailableTemplateEnv] = "cbse.{namespace}.eds.scenarios.available" // missing {project}
	if _, err := validatePureConfig(envMap(env)); err == nil {
		t.Fatal("non-canonical template: want error")
	}
}

func TestValidatePureConfigRejectsNonCanonicalStreamName(t *testing.T) {
	env := baseEnv()
	env[edsStreamNameEnv] = "wrong_stream_name"
	if _, err := validatePureConfig(envMap(env)); err == nil {
		t.Fatal("non-canonical stream name: want error")
	}
}

// TestValidatePureConfigAcceptsWatchNamespace pins that a valid watch
// namespace passes the pure configuration phase and is carried through to
// component construction.
func TestValidatePureConfigAcceptsWatchNamespace(t *testing.T) {
	cfg, err := validatePureConfig(envMap(baseEnv()))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.watchNamespace != "cbse-system" {
		t.Fatalf("watchNamespace = %q; want cbse-system", cfg.watchNamespace)
	}
}

// TestValidatePureConfigRejectsMissingWatchNamespace pins the v0.1
// single-namespace contract: an absent SCENARIO_MANAGER_WATCH_NAMESPACE is a
// fatal startup error (no cluster-wide fallback).
func TestValidatePureConfigRejectsMissingWatchNamespace(t *testing.T) {
	env := baseEnv()
	delete(env, config.WatchNamespaceEnv)
	if _, err := validatePureConfig(envMap(env)); err == nil {
		t.Fatal("missing watch namespace: want error")
	}
}

// TestValidatePureConfigRejectsMalformedWatchNamespace pins the fatal startup
// handling for malformed watch-namespace values.
func TestValidatePureConfigRejectsMalformedWatchNamespace(t *testing.T) {
	for _, bad := range []string{"CBSE-SYSTEM", "cbse_system", "-cbse", "cbse "} {
		env := baseEnv()
		env[config.WatchNamespaceEnv] = bad
		if _, err := validatePureConfig(envMap(env)); err == nil {
			t.Fatalf("malformed watch namespace %q: want error", bad)
		}
	}
}

func TestValidateNATSConfigAcceptsAuthenticationFree(t *testing.T) {
	env := baseEnv()
	url, err := validateNATSConfig(envMap(env))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if url != env[natsURLEnv] {
		t.Fatalf("url = %q; want %q", url, env[natsURLEnv])
	}
}

func TestValidateNATSConfigRejectsMissingURL(t *testing.T) {
	env := baseEnv()
	delete(env, natsURLEnv)
	if _, err := validateNATSConfig(envMap(env)); err == nil {
		t.Fatal("missing NATS URL: want error")
	}
}

func TestValidateNATSConfigRejectsUserInfoInURL(t *testing.T) {
	env := baseEnv()
	env[natsURLEnv] = "nats://user:pass@nats:4222"
	if _, err := validateNATSConfig(envMap(env)); err == nil {
		t.Fatal("credential-bearing NATS URL: want error")
	}
}

func TestValidateNATSConfigRejectsLegacyUser(t *testing.T) {
	env := baseEnv()
	env[natsUserEnv] = "legacy-user"
	if _, err := validateNATSConfig(envMap(env)); err == nil {
		t.Fatal("legacy NATS user: want error")
	}
}

func TestValidateNATSConfigRejectsLegacyPassword(t *testing.T) {
	env := baseEnv()
	env[natsPasswordEnv] = "legacy-pass"
	if _, err := validateNATSConfig(envMap(env)); err == nil {
		t.Fatal("legacy NATS password: want error")
	}
}

func TestValidateNATSConfigRejectsMalformedURL(t *testing.T) {
	env := baseEnv()
	env[natsURLEnv] = "://bad"
	_, err := validateNATSConfig(envMap(env))
	if err == nil {
		t.Fatal("malformed NATS URL: want error")
	}
	if !strings.Contains(err.Error(), "malformed") {
		t.Fatalf("error = %v; want malformed classification", err)
	}
}

func TestBuildCoreDBConnStringMergesCredentials(t *testing.T) {
	got, err := buildCoreDBConnString("postgres://db:5432/cbse", "user", "pass")
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if !strings.Contains(got, "user:pass@db:5432") {
		t.Fatalf("merged DSN = %q; want credentials merged", got)
	}
}

func TestBuildCoreDBConnStringRejectsMalformed(t *testing.T) {
	if _, err := buildCoreDBConnString("://bad", "u", "p"); err == nil {
		t.Fatal("malformed DSN: want error")
	}
}

// transitionRecorder records readiness transitions in a shared event slice
// so a test can order them against log output.
type transitionRecorder struct {
	events *[]string
}

func (r *transitionRecorder) Ready() {
	*r.events = append(*r.events, "ready")
}

func (r *transitionRecorder) NotReady() {
	*r.events = append(*r.events, "notready")
}

// orderedLogSink is an io.Writer that records each written log line in the
// shared event slice as "log:<line>", so a test can order log output against
// readiness transitions.
type orderedLogSink struct {
	events *[]string
}

func (o *orderedLogSink) Write(p []byte) (int, error) {
	for _, line := range strings.Split(string(p), "\n") {
		if line == "" {
			continue
		}
		*o.events = append(*o.events, "log:"+line)
	}
	return len(p), nil
}

// TestMarkReadyTransitionsReadinessBeforeReadyLog pins the ready
// transition ordering: markReady flips the explicit readiness state to ready
// strictly before emitting the existing "Scenario Manager is ready" log, so
// the /readyz 200 answer can never trail the ready log. RunScenarioManager
// calls markReady only after the last component start; this test pins the
// transition point itself.
func TestMarkReadyTransitionsReadinessBeforeReadyLog(t *testing.T) {
	var events []string
	recorder := &transitionRecorder{events: &events}
	previous := log.Writer()
	log.SetOutput(&orderedLogSink{events: &events})
	defer log.SetOutput(previous)

	markReady(recorder)

	if len(events) != 2 {
		t.Fatalf("events = %#v, want exactly [ready, log:*Scenario Manager is ready]", events)
	}
	if events[0] != "ready" {
		t.Fatalf("events = %#v, want Ready() strictly before the ready log", events)
	}
	if !strings.HasSuffix(events[1], " Scenario Manager is ready") || !strings.HasPrefix(events[1], "log:") {
		t.Fatalf("events = %#v, want the ready log line after Ready()", events)
	}
}

// TestMarkReadyAllowsNilReporter pins that a nil readiness reporter disables
// the transition without breaking the ready log emission.
func TestMarkReadyAllowsNilReporter(t *testing.T) {
	previous := log.Writer()
	sink := &orderedLogSink{events: &[]string{}}
	log.SetOutput(sink)
	defer log.SetOutput(previous)

	markReady(nil)

	if len(*sink.events) != 1 || !strings.HasSuffix((*sink.events)[0], " Scenario Manager is ready") || !strings.HasPrefix((*sink.events)[0], "log:") {
		t.Fatalf("events = %#v, want exactly the ready log line", *sink.events)
	}
}

// TestRunScenarioManagerStartupFailureSkipsReadyTransition pins the
// ready-after-start ordering from the failure side: a startup configuration
// failure exits fatal in the first validation class, before any informer,
// consumer, selector, or scheduler starts, so neither the ready log nor the
// readiness transition may happen. The fatal path runs in a re-executed
// child of this test binary because log.Fatalf exits the process.
func TestRunScenarioManagerStartupFailureSkipsReadyTransition(t *testing.T) {
	// Child mode: exercise the fatal startup path in-process. The invalid
	// worker count fails the first startup validation class; log.Fatalf
	// exits the child.
	if os.Getenv("CBSE_SM_READY_ORDER_PROBE") != "" {
		RunScenarioManager(context.Background(), nil)
		return
	}
	// Inherit the environment without any SCENARIO_MANAGER_* setting so the
	// injected malformed worker count is the only startup input.
	var env []string
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "SCENARIO_MANAGER_") {
			continue
		}
		env = append(env, kv)
	}
	cmd := exec.Command(os.Args[0], "-test.run=TestRunScenarioManagerStartupFailureSkipsReadyTransition")
	cmd.Env = append(env, "CBSE_SM_READY_ORDER_PROBE=1", "SCENARIO_MANAGER_RUNNER_START_WORKERS=0")
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatal("child exited cleanly; want a fatal startup failure")
	}
	if !strings.Contains(string(out), "startup configuration error") {
		t.Fatalf("child output = %q, want the startup configuration failure class", out)
	}
	if strings.Contains(string(out), "Scenario Manager is ready") {
		t.Fatal("ready log emitted although startup validation failed")
	}
}

// ---- production scenario-observability wiring ----

// TestEventRecordLoggerEmitsAllowlistedFields proves the production
// scenario-observability logger formats one record as one process log line
// carrying exactly the record's allowlisted fields: the event kind, the
// scenario identity, the deterministic Job name, the repetition counts, the
// stable outcome, the allowlisted failing step (fail records only), and the
// bounded reason.
func TestEventRecordLoggerEmitsAllowlistedFields(t *testing.T) {
	previous := log.Writer()
	sink := &orderedLogSink{events: &[]string{}}
	log.SetOutput(sink)
	defer log.SetOutput(previous)

	eventRecordLogger{}.Log(eventlog.Record{
		Event: eventlog.EventFail, Namespace: "ns-x", Experiment: "exp-x",
		ScenarioID: 7, Attempt: 2, JobName: "simrun-abcdef1234-s7-a2",
		RequestedReps: 4, Outcome: "forbidden",
		Stage:  eventlog.StageConfigMapEnsure,
		Reason: "injected short reason",
	})
	eventRecordLogger{}.Log(eventlog.Record{
		Event: eventlog.EventCreate, Namespace: "ns-x", Experiment: "exp-x",
		ScenarioID: 7, Attempt: 2, JobName: "simrun-abcdef1234-s7-a2",
		RequestedReps: 4, Outcome: "created",
	})

	events := *sink.events
	if len(events) != 2 {
		t.Fatalf("events = %#v, want exactly 2 log lines", events)
	}
	failLine, createLine := events[0], events[1]
	for _, want := range []string{
		"event=fail", "namespace=ns-x", "experiment=exp-x", "scenario_id=7", "attempt=2",
		"job=simrun-abcdef1234-s7-a2", "requested_reps=4", "outcome=forbidden",
		"stage=configmap-ensure", "reason=injected short reason",
	} {
		if !strings.Contains(failLine, want) {
			t.Errorf("fail line %q missing %q", failLine, want)
		}
	}
	for _, want := range []string{"event=create", "outcome=created"} {
		if !strings.Contains(createLine, want) {
			t.Errorf("create line %q missing %q", createLine, want)
		}
	}
	// Non-fail records carry no failing step.
	if !strings.Contains(createLine, "stage= reason=") {
		t.Errorf("create line %q, want an empty stage and reason", createLine)
	}
}

// attachProbeStore is the minimal runnerstart.Store for the logger-attachment
// test: one StartingRunners scenario with a loadable projection and working
// guarded transitions.
type attachProbeStore struct {
	mu         sync.Mutex
	id         int
	starting   bool
	markFailed bool
}

func (s *attachProbeStore) ListStartingRunners(ctx context.Context) ([]int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.starting {
		return nil, nil
	}
	return []int{s.id}, nil
}

func (s *attachProbeStore) LoadProjection(ctx context.Context, scenarioID int) (*runnerstart.Projection, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.starting {
		return nil, nil
	}
	return &runnerstart.Projection{
		ID: s.id, TranslationAttempt: 1, NumberOfReps: 4, Round: 1, RoundReps: 4,
		ContainerImage:   "registry.example.com/cbse/runner@sha256:" + strings.Repeat("a", 64),
		ProjectNamespace: "ns-x", ProjectName: "exp-x",
	}, nil
}

func (s *attachProbeStore) MarkInProcessing(ctx context.Context, scenarioID int) (bool, error) {
	return false, nil
}

func (s *attachProbeStore) MarkFailed(ctx context.Context, scenarioID int) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.starting {
		return false, nil
	}
	s.starting = false
	s.markFailed = true
	return true, nil
}

// attachProbeAdapter is the minimal scheduler.RunnerStartAdapter returning one
// fixed permanent runner-start failure with the allowlisted failing step.
type attachProbeAdapter struct {
	res scheduler.RunnerStartResult
}

func (a attachProbeAdapter) Start(ctx context.Context, req scheduler.RunnerStartRequest) scheduler.RunnerStartResult {
	return a.res
}

func (a attachProbeAdapter) DeleteCreated(ctx context.Context, namespace, name, createdUID string) error {
	return nil
}

// TestRunnerStartLoggerAttachmentEmitsFailingStage verifies the production
// logger attachment path as practical: the same logger type the production
// composition attaches is wired to a real runner-start scheduler via SetLogger
// before Start, and an injected permanent failure reaches the process log as
// the sanitized failing step while the existing state behavior is preserved
// (the guarded MarkFailed applies and the scenario leaves StartingRunners).
func TestRunnerStartLoggerAttachmentEmitsFailingStage(t *testing.T) {
	previous := log.Writer()
	sink := &orderedLogSink{events: &[]string{}}
	log.SetOutput(sink)
	defer log.SetOutput(previous)

	store := &attachProbeStore{id: 3, starting: true}
	adapter := attachProbeAdapter{res: scheduler.RunnerStartResult{
		Outcome: scheduler.RunnerStartForbidden,
		JobName: "simrun-1234abcd5678-s3-a1",
		Stage:   eventlog.StageConfigMapEnsure,
		Err:     errors.New("injected configmap ensure forbidden"),
	}}
	s, err := runnerstart.NewScheduler(store, adapter, runnerstart.Config{Workers: 1})
	if err != nil {
		t.Fatalf("NewScheduler: %v", err)
	}
	// The same attachment the production composition performs: SetLogger
	// before Start.
	s.SetLogger(eventRecordLogger{})
	s.Start()

	deadline := time.Now().Add(5 * time.Second)
	var failed bool
	for {
		store.mu.Lock()
		failed = store.markFailed
		store.mu.Unlock()
		if failed || time.Now().After(deadline) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !failed {
		t.Fatal("injected permanent failure did not apply the guarded MarkFailed")
	}

	// Join the scheduler before reading the captured log: the shutdown join
	// guarantees no worker can still be writing a record, giving this read a
	// happens-before edge against every emission.
	if err := s.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	var line string
	for _, e := range *sink.events {
		if strings.Contains(e, "stage=configmap-ensure") {
			line = e
		}
	}
	if line == "" {
		t.Fatalf("events = %#v, want the fail record line with the sanitized failing step", *sink.events)
	}
	for _, want := range []string{"event=fail", "scenario_id=3", "outcome=forbidden", "stage=configmap-ensure"} {
		if !strings.Contains(line, want) {
			t.Errorf("line %q missing %q", line, want)
		}
	}
}
