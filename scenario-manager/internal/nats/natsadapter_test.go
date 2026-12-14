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

package nats

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"

	experimentalpha4 "github.com/D4NS3U/cbse/experiment-operator/api/alpha4"
	"github.com/D4NS3U/cbse/scenario-manager/internal/communication"
	"github.com/D4NS3U/cbse/scenario-manager/internal/lifecycle"
	"github.com/D4NS3U/cbse/scenario-manager/internal/persistence"
	"github.com/D4NS3U/cbse/scenario-manager/internal/subject"
	natsgo "github.com/nats-io/nats.go"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func testScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := experimentalpha4.AddToScheme(s); err != nil {
		t.Fatalf("add alpha4: %v", err)
	}
	return s
}

func fakeK8s(t *testing.T, objs ...client.Object) client.Client {
	t.Helper()
	return fake.NewClientBuilder().
		WithScheme(testScheme(t)).
		WithObjects(objs...).
		WithStatusSubresource(&experimentalpha4.SimulationExperiment{}).
		Build()
}

func phaseExperiment(namespace, name, phase string) *experimentalpha4.SimulationExperiment {
	rootSeed := int64(123456789)
	return &experimentalpha4.SimulationExperiment{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, UID: types.UID("uid-1")},
		Spec:       experimentalpha4.SimulationExperimentSpec{Randomness: experimentalpha4.RandomnessSpec{RootSeed: &rootSeed}},
		Status:     experimentalpha4.SimulationExperimentStatus{Phase: phase},
	}
}

// testAdapters builds an Adapters with a fake k8s client, a recording insert
// function, finalization fakes, and a ready handler whose result is
// configurable. nc/js are nil (the Handle* methods do not use them).
func testAdapters(t *testing.T, k8s client.Client, insertErr error, readyStatus communication.TranslatorReadyHandlingStatus) (*Adapters, *insertRecorder, *finalizationRecorder, *readyRecorder) {
	t.Helper()
	ins := &insertRecorder{err: insertErr}
	fin := &finalizationRecorder{}
	rr := &readyRecorder{status: readyStatus}
	a := &Adapters{
		k8s: k8s,
		insertBatch: func(ctx context.Context, namespace, project string, rootSeed int64, records []persistence.ScenarioIntakeRecord) (int, error) {
			ins.record(namespace, project, rootSeed, records)
			if ins.err != nil {
				return 0, ins.err
			}
			return len(records), nil
		},
		markFinalized: func(ctx context.Context, namespace, project string, rootSeed int64) error {
			fin.mark(namespace, project, rootSeed)
			return fin.markErr
		},
		isFinalized: func(ctx context.Context, namespace, project string) (bool, error) {
			fin.lookup(namespace, project)
			return fin.finalized, fin.lookupErr
		},
		readyHandler: func(ctx context.Context, m communication.TranslatorReadyMessage) communication.TranslatorReadyHandlingResult {
			rr.record(m)
			return communication.TranslatorReadyHandlingResult{Status: rr.status, Reason: "test"}
		},
	}
	return a, ins, fin, rr
}

// finalizationRecorder fakes the durable finalization marker: lookupErr and
// lookupCalls drive IsFinalized, markCalls and markErr drive MarkFinalized.
type finalizationRecorder struct {
	finalized   bool
	lookupErr   error
	lookupCalls []string
	markErr     error
	markCalls   []string
}

func keyPair(namespace, project string) string { return namespace + "/" + project }

func (r *finalizationRecorder) lookup(namespace, project string) {
	r.lookupCalls = append(r.lookupCalls, keyPair(namespace, project))
}

func (r *finalizationRecorder) mark(namespace, project string, rootSeed int64) {
	r.markCalls = append(r.markCalls, fmt.Sprintf("%s/%d", keyPair(namespace, project), rootSeed))
}

type insertRecorder struct {
	called    bool
	namespace string
	project   string
	rootSeed  int64
	records   []persistence.ScenarioIntakeRecord
	err       error
}

func (r *insertRecorder) record(namespace, project string, rootSeed int64, records []persistence.ScenarioIntakeRecord) {
	r.called = true
	r.namespace = namespace
	r.project = project
	r.rootSeed = rootSeed
	r.records = records
}

type readyRecorder struct {
	called bool
	msg    communication.TranslatorReadyMessage
	status communication.TranslatorReadyHandlingStatus
}

func (r *readyRecorder) record(m communication.TranslatorReadyMessage) {
	r.called = true
	r.msg = m
}

func batchPayload(project string, reps int) []byte {
	batch := communication.ScenarioBatch{
		BatchID:   "b1",
		Project:   project,
		Scenarios: []communication.ScenarioRecord{{Priority: 1, NumberOfReps: reps, RecipeInfo: json.RawMessage(`{"parameterset_id":5}`), ScenarioSeed: 7001}},
	}
	data, _ := json.Marshal(batch)
	return data
}

// finalBatchPayload builds the finalization-only wire shape: the empty scenario
// array present, final true.
func finalBatchPayload(project string) []byte {
	batch := communication.ScenarioBatch{BatchID: "fin", Project: project, Scenarios: []communication.ScenarioRecord{}, Final: true}
	data, _ := json.Marshal(batch)
	return data
}

// finalBatchWithScenariosPayload builds a final batch carrying one scenario.
func finalBatchWithScenariosPayload(project string, reps int) []byte {
	batch := communication.ScenarioBatch{
		BatchID:   "fin",
		Project:   project,
		Scenarios: []communication.ScenarioRecord{{Priority: 1, NumberOfReps: reps, RecipeInfo: json.RawMessage(`{"parameterset_id":5}`), ScenarioSeed: 7001}},
		Final:     true,
	}
	data, _ := json.Marshal(batch)
	return data
}

func readyPayload(attempt int, image string) []byte {
	p := translatorReadyPayload{TranslationAttempt: attempt, ContainerImage: image}
	data, _ := json.Marshal(p)
	return data
}

// --- EDS availability ---

func TestAvailabilityAdmittedRepliesReadyWithBatchSubject(t *testing.T) {
	k8s := fakeK8s(t, phaseExperiment("ns", "proj", lifecycle.PhaseInProgress))
	a, _, _, _ := testAdapters(t, k8s, nil, communication.TranslatorReadyHandled)
	r := NewEDSAvailabilityResponder(a)

	reply, err := r.HandleAvailability(context.Background(), subject.EDSAvailabilitySubject("ns", "proj"), nil)
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if reply.Status != communication.AvailabilityStatusReady {
		t.Fatalf("status = %q; want ready", reply.Status)
	}
	if reply.BatchSubject != subject.EDSBatchSubject("ns", "proj") {
		t.Fatalf("batch subject = %q; want exact", reply.BatchSubject)
	}
}

func TestAvailabilityUnavailableRepliesError(t *testing.T) {
	k8s := fakeK8s(t, phaseExperiment("ns", "proj", lifecycle.PhasePending))
	a, _, _, _ := testAdapters(t, k8s, nil, communication.TranslatorReadyHandled)
	r := NewEDSAvailabilityResponder(a)

	reply, _ := r.HandleAvailability(context.Background(), subject.EDSAvailabilitySubject("ns", "proj"), nil)
	if reply.Status != communication.AvailabilityStatusError {
		t.Fatalf("status = %q; want error", reply.Status)
	}
	if reply.BatchSubject != "" {
		t.Fatalf("unavailable batch subject = %q; want empty", reply.BatchSubject)
	}
}

func TestAvailabilityTerminalRepliesErrorNoBatchSubject(t *testing.T) {
	k8s := fakeK8s(t, phaseExperiment("ns", "proj", lifecycle.PhaseFailed))
	a, _, _, _ := testAdapters(t, k8s, nil, communication.TranslatorReadyHandled)
	r := NewEDSAvailabilityResponder(a)

	reply, _ := r.HandleAvailability(context.Background(), subject.EDSAvailabilitySubject("ns", "proj"), nil)
	if reply.Status != communication.AvailabilityStatusError || reply.BatchSubject != "" {
		t.Fatalf("terminal reply = %+v; want error no batch subject", reply)
	}
}

func TestAvailabilityNotFoundRepliesError(t *testing.T) {
	k8s := fakeK8s(t) // no experiment
	a, _, _, _ := testAdapters(t, k8s, nil, communication.TranslatorReadyHandled)
	r := NewEDSAvailabilityResponder(a)

	reply, _ := r.HandleAvailability(context.Background(), subject.EDSAvailabilitySubject("ns", "missing"), nil)
	if reply.Status != communication.AvailabilityStatusError {
		t.Fatalf("status = %q; want error", reply.Status)
	}
}

func TestAvailabilityInvalidSubjectRepliesError(t *testing.T) {
	k8s := fakeK8s(t)
	a, _, _, _ := testAdapters(t, k8s, nil, communication.TranslatorReadyHandled)
	r := NewEDSAvailabilityResponder(a)

	reply, _ := r.HandleAvailability(context.Background(), "not-a-subject", nil)
	if reply.Status != communication.AvailabilityStatusError {
		t.Fatalf("status = %q; want error", reply.Status)
	}
}

func availabilityPayload(experimentType string) []byte {
	req := communication.EDSAvailabilityRequest{BatchID: "b1", Project: "proj", ScenarioCount: 1}
	if experimentType != "" {
		req.ExperimentType = experimentType
	}
	data, _ := json.Marshal(req)
	return data
}

func TestAvailabilityEchoesDeclaredExperimentTypeOnReady(t *testing.T) {
	k8s := fakeK8s(t, phaseExperiment("ns", "proj", lifecycle.PhaseInProgress))
	a, _, _, _ := testAdapters(t, k8s, nil, communication.TranslatorReadyHandled)
	r := NewEDSAvailabilityResponder(a)

	reply, err := r.HandleAvailability(context.Background(), subject.EDSAvailabilitySubject("ns", "proj"), availabilityPayload("standard"))
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if reply.Status != communication.AvailabilityStatusReady {
		t.Fatalf("status = %q; want ready", reply.Status)
	}
	if reply.ExperimentType != "standard" {
		t.Fatalf("ready echo = %q; want verbatim standard", reply.ExperimentType)
	}
	// The declared echo rides the canonical wire bytes.
	out, err := json.Marshal(reply)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if string(out) != `{"status":"ready","batch_subject":"cbse.ns.proj.eds.scenarios","experiment_type":"standard"}` {
		t.Fatalf("ready reply bytes = %s; want echo included", out)
	}
}

func TestAvailabilityEchoesDeclaredExperimentTypeOnError(t *testing.T) {
	// The echo is status-independent: the error reply carries it verbatim.
	k8s := fakeK8s(t, phaseExperiment("ns", "proj", lifecycle.PhasePending))
	a, _, _, _ := testAdapters(t, k8s, nil, communication.TranslatorReadyHandled)
	r := NewEDSAvailabilityResponder(a)

	reply, err := r.HandleAvailability(context.Background(), subject.EDSAvailabilitySubject("ns", "proj"), availabilityPayload("standard"))
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if reply.Status != communication.AvailabilityStatusError {
		t.Fatalf("status = %q; want error", reply.Status)
	}
	if reply.ExperimentType != "standard" {
		t.Fatalf("error echo = %q; want verbatim standard (status-independent)", reply.ExperimentType)
	}
	if reply.BatchSubject != "" {
		t.Fatalf("error reply batch subject = %q; want empty", reply.BatchSubject)
	}
}

func TestAvailabilityUndeclaredRequestGetsLegacyReply(t *testing.T) {
	// No declaration: no echo, the legacy reply stays byte-identical on both
	// statuses.
	k8s := fakeK8s(t, phaseExperiment("ns", "proj", lifecycle.PhaseInProgress))
	a, _, _, _ := testAdapters(t, k8s, nil, communication.TranslatorReadyHandled)
	r := NewEDSAvailabilityResponder(a)

	ready, err := r.HandleAvailability(context.Background(), subject.EDSAvailabilitySubject("ns", "proj"), nil)
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if ready.ExperimentType != "" {
		t.Fatalf("undeclared ready echo = %q; want absent", ready.ExperimentType)
	}
	out, _ := json.Marshal(ready)
	if string(out) != `{"status":"ready","batch_subject":"cbse.ns.proj.eds.scenarios"}` {
		t.Fatalf("legacy ready reply bytes = %s; want byte-identical", out)
	}

	k8sPending := fakeK8s(t, phaseExperiment("ns", "proj", lifecycle.PhasePending))
	aPending, _, _, _ := testAdapters(t, k8sPending, nil, communication.TranslatorReadyHandled)
	rPending := NewEDSAvailabilityResponder(aPending)
	errReply, err := rPending.HandleAvailability(context.Background(), subject.EDSAvailabilitySubject("ns", "proj"), availabilityPayload(""))
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if errReply.ExperimentType != "" {
		t.Fatalf("undeclared error echo = %q; want absent", errReply.ExperimentType)
	}
	out, _ = json.Marshal(errReply)
	if string(out) != `{"status":"error","reason":"experiment unavailable"}` {
		t.Fatalf("legacy error reply bytes = %s; want byte-identical", out)
	}
}

// --- EDS batch ---

func TestEDSBatchAdmittedInsertsAndACKs(t *testing.T) {
	k8s := fakeK8s(t, phaseExperiment("ns", "proj", lifecycle.PhaseInProgress))
	a, ins, fin, _ := testAdapters(t, k8s, nil, communication.TranslatorReadyHandled)
	c := NewEDSBatchConsumer(a)

	decision, ack, err := c.HandleEDSBatch(context.Background(), subject.EDSBatchSubject("ns", "proj"), batchPayload("proj", 10))
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if decision != decisionACK {
		t.Fatalf("decision = %v; want ACK", decision)
	}
	if !ins.called || ins.namespace != "ns" || ins.project != "proj" || len(ins.records) != 1 || ins.records[0].NumberOfReps != 10 {
		t.Fatalf("insert not called as expected: %+v", ins)
	}
	// The normal inserted ack reports the inserted count; a non-final batch
	// touches no finalization marker.
	if ack.Status != communication.BatchAckStatusInserted || ack.BatchID != "b1" || ack.Received != 1 || ack.Inserted != 1 || ack.Failed != 0 || ack.Reason != "" {
		t.Fatalf("ack = %+v; want inserted b1 received=1 inserted=1", ack)
	}
	if len(fin.lookupCalls) != 1 || len(fin.markCalls) != 0 {
		t.Fatalf("finalization recorder = lookups=%v marks=%v; want one read, no mark", fin.lookupCalls, fin.markCalls)
	}
}

func TestEDSBatchSubjectPayloadMismatchIsPoisonACK(t *testing.T) {
	k8s := fakeK8s(t, phaseExperiment("ns", "proj", lifecycle.PhaseInProgress))
	a, ins, _, _ := testAdapters(t, k8s, nil, communication.TranslatorReadyHandled)
	c := NewEDSBatchConsumer(a)

	// Subject says proj; payload project says other.
	decision, _, _ := c.HandleEDSBatch(context.Background(), subject.EDSBatchSubject("ns", "proj"), batchPayload("other", 10))
	if decision != decisionACK {
		t.Fatalf("decision = %v; want ACK (poison)", decision)
	}
	if ins.called {
		t.Fatal("poison mismatch must not insert")
	}
}

func TestEDSBatchOutOfRangeRepsIsPoisonACK(t *testing.T) {
	k8s := fakeK8s(t, phaseExperiment("ns", "proj", lifecycle.PhaseInProgress))
	a, ins, _, _ := testAdapters(t, k8s, nil, communication.TranslatorReadyHandled)
	c := NewEDSBatchConsumer(a)

	decision, _, _ := c.HandleEDSBatch(context.Background(), subject.EDSBatchSubject("ns", "proj"), batchPayload("proj", communication.MaxReps+1))
	if decision != decisionACK {
		t.Fatalf("decision = %v; want ACK (poison)", decision)
	}
	if ins.called {
		t.Fatal("out-of-range reps must not insert")
	}
}

func TestEDSBatchInvalidSubjectIsPoisonACK(t *testing.T) {
	k8s := fakeK8s(t, phaseExperiment("ns", "proj", lifecycle.PhaseInProgress))
	a, ins, _, _ := testAdapters(t, k8s, nil, communication.TranslatorReadyHandled)
	c := NewEDSBatchConsumer(a)

	decision, _, _ := c.HandleEDSBatch(context.Background(), "cbse.ns.proj.eds.bogus", batchPayload("proj", 1))
	if decision != decisionACK {
		t.Fatalf("decision = %v; want ACK (poison)", decision)
	}
	if ins.called {
		t.Fatal("invalid subject must not insert")
	}
}

func TestEDSBatchTerminalACKDiscardNoInsert(t *testing.T) {
	k8s := fakeK8s(t, phaseExperiment("ns", "proj", lifecycle.PhaseFailed))
	a, ins, _, _ := testAdapters(t, k8s, nil, communication.TranslatorReadyHandled)
	c := NewEDSBatchConsumer(a)

	decision, _, _ := c.HandleEDSBatch(context.Background(), subject.EDSBatchSubject("ns", "proj"), batchPayload("proj", 1))
	if decision != decisionACK {
		t.Fatalf("decision = %v; want ACK (terminal discard)", decision)
	}
	if ins.called {
		t.Fatal("terminal must not insert")
	}
}

func TestEDSBatchUnavailableNAKs(t *testing.T) {
	k8s := fakeK8s(t, phaseExperiment("ns", "proj", lifecycle.PhasePending))
	a, ins, _, _ := testAdapters(t, k8s, nil, communication.TranslatorReadyHandled)
	c := NewEDSBatchConsumer(a)

	decision, _, _ := c.HandleEDSBatch(context.Background(), subject.EDSBatchSubject("ns", "proj"), batchPayload("proj", 1))
	if decision != decisionNAK {
		t.Fatalf("decision = %v; want NAK (unavailable)", decision)
	}
	if ins.called {
		t.Fatal("unavailable must not insert")
	}
}

func TestEDSBatchInsertErrorNAKs(t *testing.T) {
	k8s := fakeK8s(t, phaseExperiment("ns", "proj", lifecycle.PhaseInProgress))
	a, ins, _, _ := testAdapters(t, k8s, errors.New("connection refused"), communication.TranslatorReadyHandled)
	c := NewEDSBatchConsumer(a)

	decision, _, _ := c.HandleEDSBatch(context.Background(), subject.EDSBatchSubject("ns", "proj"), batchPayload("proj", 1))
	if decision != decisionNAK {
		t.Fatalf("decision = %v; want NAK (insert error)", decision)
	}
	if !ins.called {
		t.Fatal("insert should have been attempted")
	}
}

// --- the finalization protocol (SBO) ---

func TestEDSBatchFinalWithScenariosInsertsAndFinalizes(t *testing.T) {
	k8s := fakeK8s(t, phaseExperiment("ns", "proj", lifecycle.PhaseInProgress))
	a, ins, fin, _ := testAdapters(t, k8s, nil, communication.TranslatorReadyHandled)
	c := NewEDSBatchConsumer(a)

	decision, ack, err := c.HandleEDSBatch(context.Background(), subject.EDSBatchSubject("ns", "proj"), finalBatchWithScenariosPayload("proj", 10))
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if decision != decisionACK {
		t.Fatalf("decision = %v; want ACK", decision)
	}
	// The scenarios insert first (the landed insert path).
	if !ins.called || len(ins.records) != 1 || ins.records[0].NumberOfReps != 10 {
		t.Fatalf("insert not called as expected: %+v", ins)
	}
	// Then the project is durably finalized (the mark carries the live-CR root
	// seed: there is no rootless project-row creation path).
	if len(fin.markCalls) != 1 || fin.markCalls[0] != "ns/proj/123456789" {
		t.Fatalf("mark calls = %v; want one for ns/proj with the live-CR root seed", fin.markCalls)
	}
	// The ack is the normal inserted ack for the inserted count.
	if ack.Status != communication.BatchAckStatusInserted || ack.BatchID != "fin" || ack.Received != 1 || ack.Inserted != 1 || ack.Reason != "" {
		t.Fatalf("ack = %+v; want inserted fin received=1 inserted=1", ack)
	}
}

func TestEDSBatchFinalizationOnlyBatchRegistersAndMarks(t *testing.T) {
	// The finalization-only shape (scenarios: [], final: true) on a
	// not-yet-registered project: nothing inserts, MarkFinalized registers
	// the project and sets the marker, and the ack reports zero inserts.
	k8s := fakeK8s(t, phaseExperiment("ns", "proj", lifecycle.PhaseInProgress))
	a, ins, fin, _ := testAdapters(t, k8s, nil, communication.TranslatorReadyHandled)
	c := NewEDSBatchConsumer(a)

	decision, ack, err := c.HandleEDSBatch(context.Background(), subject.EDSBatchSubject("ns", "proj"), finalBatchPayload("proj"))
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if decision != decisionACK {
		t.Fatalf("decision = %v; want ACK", decision)
	}
	if ins.called {
		t.Fatalf("finalization-only batch must not insert: %+v", ins)
	}
	if len(fin.markCalls) != 1 || fin.markCalls[0] != "ns/proj/123456789" {
		t.Fatalf("mark calls = %v; want one for ns/proj with the live-CR root seed (project registered by the mark)", fin.markCalls)
	}
	if ack.Status != communication.BatchAckStatusInserted || ack.Received != 0 || ack.Inserted != 0 || ack.Failed != 0 {
		t.Fatalf("ack = %+v; want inserted received=0 inserted=0", ack)
	}
}

// rawBatchPayload returns a scenario batch payload as raw JSON so the
// scenario_seed wire form can be shaped exactly (missing, null, string,
// fractional, negative, or out-of-range).
func rawBatchPayload(project string, scenarioSeedJSON string) []byte {
	scenario := `{"priority":1,"number_of_reps":10,"recipe_info":{"parameterset_id":5}`
	if scenarioSeedJSON != "" {
		scenario += `,"scenario_seed":` + scenarioSeedJSON
	}
	scenario += `}`
	return []byte(`{"batch_id":"b1","project":` + strconv.Quote(project) + `,"scenarios":[` + scenario + `]}`)
}

// TestEDSBatchScenarioSeedFormsArePoison proves the strict scenario_seed wire
// contract: missing, null, string, fractional, negative, and out-of-range
// forms are permanent batch validation failures (ACK, no insert).
func TestEDSBatchScenarioSeedFormsArePoison(t *testing.T) {
	for name, form := range map[string]string{
		"missing":      ``,
		"null":         `null`,
		"string":       `"7001"`,
		"fractional":   `7001.5`,
		"negative":     `-1`,
		"out-of-range": `9223372036854775808`,
	} {
		t.Run(name, func(t *testing.T) {
			k8s := fakeK8s(t, phaseExperiment("ns", "proj", lifecycle.PhaseInProgress))
			a, ins, _, _ := testAdapters(t, k8s, nil, communication.TranslatorReadyHandled)
			c := NewEDSBatchConsumer(a)
			decision, _, err := c.HandleEDSBatch(context.Background(), subject.EDSBatchSubject("ns", "proj"), rawBatchPayload("proj", form))
			if decision != decisionACK {
				t.Fatalf("%s scenario_seed: decision = %v; want ACK poison (err=%v)", name, decision, err)
			}
			if ins.called {
				t.Fatalf("%s scenario_seed: no insert may be attempted: %+v", name, ins)
			}
		})
	}
}

// TestEDSBatchCarriesWireScenarioSeedToIntake proves the wire scenario_seed
// reaches the intake record verbatim and the live-CR root seed reaches the
// insert call.
func TestEDSBatchCarriesWireScenarioSeedToIntake(t *testing.T) {
	k8s := fakeK8s(t, phaseExperiment("ns", "proj", lifecycle.PhaseInProgress))
	a, ins, _, _ := testAdapters(t, k8s, nil, communication.TranslatorReadyHandled)
	c := NewEDSBatchConsumer(a)

	decision, _, err := c.HandleEDSBatch(context.Background(), subject.EDSBatchSubject("ns", "proj"), rawBatchPayload("proj", "7001"))
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if decision != decisionACK {
		t.Fatalf("decision = %v; want ACK", decision)
	}
	if !ins.called || len(ins.records) != 1 {
		t.Fatalf("insert not called as expected: %+v", ins)
	}
	if ins.records[0].ScenarioSeed != 7001 {
		t.Fatalf("intake scenario seed = %d; want the wire value 7001", ins.records[0].ScenarioSeed)
	}
	if ins.rootSeed != 123456789 {
		t.Fatalf("insert root seed = %d; want the live CR value 123456789", ins.rootSeed)
	}
}

// TestEDSBatchAdmittedWithoutRootSeedFailsClosed proves that an admitted
// (InProgress) experiment whose live CR carries no root seed is permanent
// poison: ACK-and-discard, no insert, and no rootless project-row creation
// path.
func TestEDSBatchAdmittedWithoutRootSeedFailsClosed(t *testing.T) {
	exp := phaseExperiment("ns", "proj", lifecycle.PhaseInProgress)
	exp.Spec.Randomness.RootSeed = nil // legacy stored data
	k8s := fakeK8s(t, exp)
	a, ins, _, _ := testAdapters(t, k8s, nil, communication.TranslatorReadyHandled)
	c := NewEDSBatchConsumer(a)

	decision, _, err := c.HandleEDSBatch(context.Background(), subject.EDSBatchSubject("ns", "proj"), batchPayload("proj", 10))
	if err == nil {
		t.Fatalf("missing root seed must surface an error: decision=%v", decision)
	}
	if decision != decisionACK {
		t.Fatalf("decision = %v; want ACK (permanent, no retry)", decision)
	}
	if ins.called {
		t.Fatalf("no insert may be attempted for a rootless admitted experiment: %+v", ins)
	}
}

func TestEDSBatchNonFinalAfterFinalizationRejectedWithPinnedReason(t *testing.T) {
	k8s := fakeK8s(t, phaseExperiment("ns", "proj", lifecycle.PhaseInProgress))
	a, ins, fin, _ := testAdapters(t, k8s, nil, communication.TranslatorReadyHandled)
	fin.finalized = true // the durable marker says the project is finalized
	c := NewEDSBatchConsumer(a)

	decision, ack, err := c.HandleEDSBatch(context.Background(), subject.EDSBatchSubject("ns", "proj"), batchPayload("proj", 10))
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if decision != decisionACK {
		t.Fatalf("decision = %v; want ACK (permanent rejection, no redelivery)", decision)
	}
	if ins.called {
		t.Fatalf("post-final batch must not insert: %+v", ins)
	}
	if len(fin.markCalls) != 0 {
		t.Fatalf("post-final batch must not re-mark: %v", fin.markCalls)
	}
	// The exact rejection ack, including the pinned reason string.
	if ack.Status != communication.BatchAckStatusError {
		t.Fatalf("ack status = %q; want error", ack.Status)
	}
	if ack.BatchID != "b1" {
		t.Fatalf("ack batch_id = %q; want b1 echoed", ack.BatchID)
	}
	if ack.Received != 1 || ack.Inserted != 0 || ack.Failed != 0 {
		t.Fatalf("ack counts = received %d inserted %d failed %d; want 1/0/0", ack.Received, ack.Inserted, ack.Failed)
	}
	if ack.Reason != "experiment finalized; no further batches accepted" {
		t.Fatalf("ack reason = %q; want exactly the pinned reason", ack.Reason)
	}
	if ack.Reason != communication.ReasonExperimentFinalized {
		t.Fatalf("ack reason = %q; want the communication-layer pinned constant", ack.Reason)
	}
}

func TestEDSBatchRepeatedFinalizationOnlyBatchIsIdempotent(t *testing.T) {
	// A redelivered finalization-only batch is an idempotent no-op: the
	// marker insert is ON CONFLICT DO NOTHING, no scenario rows are touched,
	// and the ack reports zero inserts again.
	k8s := fakeK8s(t, phaseExperiment("ns", "proj", lifecycle.PhaseInProgress))
	a, ins, fin, _ := testAdapters(t, k8s, nil, communication.TranslatorReadyHandled)
	fin.finalized = true // already finalized from the first delivery
	c := NewEDSBatchConsumer(a)

	decision, ack, err := c.HandleEDSBatch(context.Background(), subject.EDSBatchSubject("ns", "proj"), finalBatchPayload("proj"))
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if decision != decisionACK {
		t.Fatalf("decision = %v; want ACK (redelivery-safe)", decision)
	}
	if ins.called {
		t.Fatalf("repeated finalization-only batch must not insert: %+v", ins)
	}
	if len(fin.markCalls) != 1 {
		t.Fatalf("mark calls = %v; want the idempotent re-mark (ON CONFLICT DO NOTHING)", fin.markCalls)
	}
	if ack.Status != communication.BatchAckStatusInserted || ack.Inserted != 0 {
		t.Fatalf("ack = %+v; want inserted inserted=0", ack)
	}
}

func TestEDSBatchFinalInsertErrorNAKsBeforeMark(t *testing.T) {
	k8s := fakeK8s(t, phaseExperiment("ns", "proj", lifecycle.PhaseInProgress))
	a, _, fin, _ := testAdapters(t, k8s, errors.New("connection refused"), communication.TranslatorReadyHandled)
	c := NewEDSBatchConsumer(a)

	decision, _, _ := c.HandleEDSBatch(context.Background(), subject.EDSBatchSubject("ns", "proj"), finalBatchWithScenariosPayload("proj", 10))
	if decision != decisionNAK {
		t.Fatalf("decision = %v; want NAK (insert error, redeliver)", decision)
	}
	if len(fin.markCalls) != 0 {
		t.Fatalf("insert failure must not finalize: %v", fin.markCalls)
	}
}

func TestEDSBatchFinalMarkErrorNAKs(t *testing.T) {
	k8s := fakeK8s(t, phaseExperiment("ns", "proj", lifecycle.PhaseInProgress))
	a, _, fin, _ := testAdapters(t, k8s, nil, communication.TranslatorReadyHandled)
	fin.markErr = errors.New("marker write failed")
	c := NewEDSBatchConsumer(a)

	decision, _, _ := c.HandleEDSBatch(context.Background(), subject.EDSBatchSubject("ns", "proj"), finalBatchPayload("proj"))
	if decision != decisionNAK {
		t.Fatalf("decision = %v; want NAK (mark error, redeliver)", decision)
	}
}

func TestEDSBatchFinalizedLookupErrorNAKs(t *testing.T) {
	k8s := fakeK8s(t, phaseExperiment("ns", "proj", lifecycle.PhaseInProgress))
	a, ins, fin, _ := testAdapters(t, k8s, nil, communication.TranslatorReadyHandled)
	fin.lookupErr = errors.New("marker read failed")
	c := NewEDSBatchConsumer(a)

	decision, _, _ := c.HandleEDSBatch(context.Background(), subject.EDSBatchSubject("ns", "proj"), batchPayload("proj", 10))
	if decision != decisionNAK {
		t.Fatalf("decision = %v; want NAK (transient marker read failure, redeliver)", decision)
	}
	if ins.called {
		t.Fatalf("unknown finalization state must not insert: %+v", ins)
	}
}

// --- Translator ready ---

func TestTranslatorReadyAdmittedHandledACKs(t *testing.T) {
	k8s := fakeK8s(t, phaseExperiment("ns", "proj", lifecycle.PhaseInProgress))
	a, _, _, rr := testAdapters(t, k8s, nil, communication.TranslatorReadyHandled)
	c := NewTranslatorReadyConsumer(a)

	decision, err := c.handleTranslatorReady(context.Background(), subject.TranslatorReadySubject("ns", "proj", "7"), readyPayload(1, "img@sha256:abc"), a.readyHandler)
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if decision != decisionACK {
		t.Fatalf("decision = %v; want ACK", decision)
	}
	if !rr.called || rr.msg.ScenarioID != 7 || rr.msg.TranslationAttempt != 1 || rr.msg.ProjectNamespace != "ns" || rr.msg.ProjectName != "proj" {
		t.Fatalf("handler not called as expected: %+v", rr)
	}
}

func TestTranslatorReadyAdmittedRetryNAKs(t *testing.T) {
	k8s := fakeK8s(t, phaseExperiment("ns", "proj", lifecycle.PhaseInProgress))
	a, _, _, _ := testAdapters(t, k8s, nil, communication.TranslatorReadyRetry)
	c := NewTranslatorReadyConsumer(a)

	decision, _ := c.handleTranslatorReady(context.Background(), subject.TranslatorReadySubject("ns", "proj", "7"), readyPayload(1, "img"), a.readyHandler)
	if decision != decisionNAK {
		t.Fatalf("decision = %v; want NAK", decision)
	}
}

func TestTranslatorReadyTerminalACKDiscardNoHandler(t *testing.T) {
	k8s := fakeK8s(t, phaseExperiment("ns", "proj", lifecycle.PhaseFinished))
	a, _, _, rr := testAdapters(t, k8s, nil, communication.TranslatorReadyHandled)
	c := NewTranslatorReadyConsumer(a)

	decision, _ := c.handleTranslatorReady(context.Background(), subject.TranslatorReadySubject("ns", "proj", "7"), readyPayload(1, "img"), a.readyHandler)
	if decision != decisionACK {
		t.Fatalf("decision = %v; want ACK (terminal discard)", decision)
	}
	if rr.called {
		t.Fatal("terminal must not invoke the ready handler")
	}
}

func TestTranslatorReadyUnavailableNAKsNoHandler(t *testing.T) {
	k8s := fakeK8s(t, phaseExperiment("ns", "proj", lifecycle.PhasePending))
	a, _, _, rr := testAdapters(t, k8s, nil, communication.TranslatorReadyHandled)
	c := NewTranslatorReadyConsumer(a)

	decision, _ := c.handleTranslatorReady(context.Background(), subject.TranslatorReadySubject("ns", "proj", "7"), readyPayload(1, "img"), a.readyHandler)
	if decision != decisionNAK {
		t.Fatalf("decision = %v; want NAK", decision)
	}
	if rr.called {
		t.Fatal("unavailable must not invoke the ready handler")
	}
}

func TestTranslatorReadyInvalidSubjectPoisonACK(t *testing.T) {
	k8s := fakeK8s(t, phaseExperiment("ns", "proj", lifecycle.PhaseInProgress))
	a, _, _, rr := testAdapters(t, k8s, nil, communication.TranslatorReadyHandled)
	c := NewTranslatorReadyConsumer(a)

	decision, _ := c.handleTranslatorReady(context.Background(), "cbse.ns.proj.trans.request", readyPayload(1, "img"), a.readyHandler)
	if decision != decisionACK {
		t.Fatalf("decision = %v; want ACK (poison)", decision)
	}
	if rr.called {
		t.Fatal("invalid subject must not invoke the handler")
	}
}

func TestTranslatorReadyNonPositiveScenarioIDPoisonACK(t *testing.T) {
	k8s := fakeK8s(t, phaseExperiment("ns", "proj", lifecycle.PhaseInProgress))
	a, _, _, rr := testAdapters(t, k8s, nil, communication.TranslatorReadyHandled)
	c := NewTranslatorReadyConsumer(a)

	// scenario id "0" is not a canonical positive decimal.
	decision, _ := c.handleTranslatorReady(context.Background(), subject.TranslatorReadySubject("ns", "proj", "0"), readyPayload(1, "img"), a.readyHandler)
	if decision != decisionACK {
		t.Fatalf("decision = %v; want ACK (poison)", decision)
	}
	if rr.called {
		t.Fatal("non-positive scenario id must not invoke the handler")
	}
}

func TestTranslatorReadyNonPositiveAttemptPoisonACK(t *testing.T) {
	k8s := fakeK8s(t, phaseExperiment("ns", "proj", lifecycle.PhaseInProgress))
	a, _, _, rr := testAdapters(t, k8s, nil, communication.TranslatorReadyHandled)
	c := NewTranslatorReadyConsumer(a)

	decision, _ := c.handleTranslatorReady(context.Background(), subject.TranslatorReadySubject("ns", "proj", "7"), readyPayload(0, "img"), a.readyHandler)
	if decision != decisionACK {
		t.Fatalf("decision = %v; want ACK (poison)", decision)
	}
	if rr.called {
		t.Fatal("non-positive attempt must not invoke the handler")
	}
}

func TestTranslatorReadyMalformedPayloadPoisonACK(t *testing.T) {
	k8s := fakeK8s(t, phaseExperiment("ns", "proj", lifecycle.PhaseInProgress))
	a, _, _, rr := testAdapters(t, k8s, nil, communication.TranslatorReadyHandled)
	c := NewTranslatorReadyConsumer(a)

	decision, _ := c.handleTranslatorReady(context.Background(), subject.TranslatorReadySubject("ns", "proj", "7"), []byte("{not json"), a.readyHandler)
	if decision != decisionACK {
		t.Fatalf("decision = %v; want ACK (poison)", decision)
	}
	if rr.called {
		t.Fatal("malformed payload must not invoke the handler")
	}
}

// TestTranslatorReadyDecodesConfigMap proves the optional flat configmap
// object is decoded into the ready message (and that a nested value is poison
// before any handler runs).
func TestTranslatorReadyDecodesConfigMap(t *testing.T) {
	k8s := fakeK8s(t, phaseExperiment("ns", "proj", lifecycle.PhaseInProgress))
	a, _, _, rr := testAdapters(t, k8s, nil, communication.TranslatorReadyHandled)
	c := NewTranslatorReadyConsumer(a)

	decision, err := c.handleTranslatorReady(context.Background(), subject.TranslatorReadySubject("ns", "proj", "7"),
		[]byte(`{"translation_attempt":1,"container_image":"","configmap":{"run.sh":"#!/bin/sh\necho run"}}`), a.readyHandler)
	if err != nil || decision != decisionACK {
		t.Fatalf("decision=%v err=%v; want ACK nil", decision, err)
	}
	if !rr.called || rr.msg.ConfigMap == nil || rr.msg.ConfigMap["run.sh"] != "#!/bin/sh\necho run" {
		t.Fatalf("configmap not carried: %+v", rr.msg.ConfigMap)
	}

	// A nested value is not a flat string map: strict decode fails (poison,
	// handler not invoked).
	a2, _, _, rr2 := testAdapters(t, k8s, nil, communication.TranslatorReadyHandled)
	c2 := NewTranslatorReadyConsumer(a2)
	decision2, _ := c2.handleTranslatorReady(context.Background(), subject.TranslatorReadySubject("ns", "proj", "7"),
		[]byte(`{"translation_attempt":1,"container_image":"","configmap":{"a":{"b":"c"}}}`), a2.readyHandler)
	if decision2 != decisionACK || rr2.called {
		t.Fatalf("nested configmap: decision=%v called=%v; want ACK poison", decision2, rr2.called)
	}
}

// TestTranslatorReadyOversizedPayloadIsPoison proves the serialized-ready
// envelope limit rejects an oversized message before any decode or handler.
func TestTranslatorReadyOversizedPayloadIsPoison(t *testing.T) {
	k8s := fakeK8s(t, phaseExperiment("ns", "proj", lifecycle.PhaseInProgress))
	a, _, _, rr := testAdapters(t, k8s, nil, communication.TranslatorReadyHandled)
	c := NewTranslatorReadyConsumer(a)
	c.envelopeLimit = 64 // tiny limit for the test

	// A payload larger than the 64-byte limit (the image digest padding
	// pushes it over).
	payload := `{"translation_attempt":1,"container_image":"` + strings.Repeat("a", 100) + `"}`
	decision, _ := c.handleTranslatorReady(context.Background(), subject.TranslatorReadySubject("ns", "proj", "7"),
		[]byte(payload), a.readyHandler)
	if decision != decisionACK {
		t.Fatalf("decision = %v; want ACK (poison)", decision)
	}
	if rr.called {
		t.Fatal("oversized payload must not invoke the handler")
	}
}

// TestEffectiveReadyEnvelopeLimit pins the lower-limit-wins rule: the broker
// limit wins when positive and below the canonical 1 MiB; absent (0) or
// higher broker limits keep the canonical.
func TestEffectiveReadyEnvelopeLimit(t *testing.T) {
	if got := EffectiveReadyEnvelopeLimit(0); got != ReadyEnvelopeLimitCanonical {
		t.Fatalf("absent broker limit = %d; want canonical %d", got, ReadyEnvelopeLimitCanonical)
	}
	if got := EffectiveReadyEnvelopeLimit(1048577); got != ReadyEnvelopeLimitCanonical {
		t.Fatalf("higher broker limit = %d; want canonical", got)
	}
	if got := EffectiveReadyEnvelopeLimit(1048576); got != ReadyEnvelopeLimitCanonical {
		t.Fatalf("equal broker limit = %d; want canonical (inclusive)", got)
	}
	if got := EffectiveReadyEnvelopeLimit(1024); got != 1024 {
		t.Fatalf("lower broker limit = %d; want 1024", got)
	}
}

// limitJS wraps a nil natsgo.JetStreamContext, overriding only StreamInfo so
// resolveEnvelopeLimit can read a configured broker/stream MaxMsgSize without
// a live broker. Any other method would panic if called (none are).
type limitJS struct {
	natsgo.JetStreamContext
	info *natsgo.StreamInfo
}

func (l *limitJS) StreamInfo(string, ...natsgo.JSOpt) (*natsgo.StreamInfo, error) {
	if l.info == nil {
		return nil, natsgo.ErrStreamNotFound
	}
	return l.info, nil
}

// TestReadyConsumerResolvesBrokerLimit proves the consumer refines its
// serialized-ready envelope limit from the reconciled stream configuration:
// a lower configured MaxMsgSize wins, an unset (0) keeps the canonical.
func TestReadyConsumerResolvesBrokerLimit(t *testing.T) {
	// Lower broker limit wins.
	aLow := &Adapters{js: &limitJS{info: &natsgo.StreamInfo{Config: natsgo.StreamConfig{MaxMsgSize: 2048}}}}
	cLow := NewTranslatorReadyConsumer(aLow)
	if err := cLow.resolveEnvelopeLimit(); err != nil {
		t.Fatalf("resolveEnvelopeLimit: %v", err)
	}
	if cLow.envelopeLimit != 2048 {
		t.Fatalf("lower broker limit: envelopeLimit = %d; want 2048", cLow.envelopeLimit)
	}

	// Unset broker limit keeps the canonical.
	aNone := &Adapters{js: &limitJS{info: &natsgo.StreamInfo{Config: natsgo.StreamConfig{MaxMsgSize: 0}}}}
	cNone := NewTranslatorReadyConsumer(aNone)
	if err := cNone.resolveEnvelopeLimit(); err != nil {
		t.Fatalf("resolveEnvelopeLimit: %v", err)
	}
	if cNone.envelopeLimit != ReadyEnvelopeLimitCanonical {
		t.Fatalf("unset broker limit: envelopeLimit = %d; want canonical", cNone.envelopeLimit)
	}

	// A missing stream is an error (the stream is reconciled at startup).
	aMissing := &Adapters{js: &limitJS{}}
	cMissing := NewTranslatorReadyConsumer(aMissing)
	if err := cMissing.resolveEnvelopeLimit(); err == nil {
		t.Fatal("missing stream: want an error")
	}
}

// TestTranslatorReadyCanonicalEnvelopeBoundaries proves the canonical
// serialized-ready envelope limit boundary with JSON escaping in the payload:
// exactly 1,048,576 wire bytes is accepted, one byte over is rejected before
// any decode or handler invocation.
func TestTranslatorReadyCanonicalEnvelopeBoundaries(t *testing.T) {
	k8s := fakeK8s(t, phaseExperiment("ns", "proj", lifecycle.PhaseInProgress))
	a, _, _, rr := testAdapters(t, k8s, nil, communication.TranslatorReadyHandled)
	c := NewTranslatorReadyConsumer(a)

	prefix := `{"translation_attempt":1,"container_image":"`
	suffix := `"}`
	limit := ReadyEnvelopeLimitCanonical
	// Padding units of a\" (3 wire bytes each, one escaped quote) so the
	// boundary exercises JSON escaping inside the serialized envelope.
	units := (limit - len(prefix) - len(suffix)) / 3
	build := func(extra int) []byte {
		b := make([]byte, 0, limit+extra)
		b = append(b, prefix...)
		for i := 0; i < units; i++ {
			b = append(b, 'a', '\\', '"')
		}
		for i := 0; i < extra; i++ {
			b = append(b, 'a')
		}
		b = append(b, suffix...)
		return b
	}

	if got := len(build(0)); got != limit {
		t.Fatalf("boundary payload = %d bytes; want exactly %d (unit arithmetic off)", got, limit)
	}
	decision, err := c.handleTranslatorReady(context.Background(), subject.TranslatorReadySubject("ns", "proj", "7"), build(0), a.readyHandler)
	if err != nil || decision != decisionACK || !rr.called {
		t.Fatalf("exactly-at-limit: decision=%v err=%v called=%v; want ACK and handler", decision, err, rr.called)
	}

	a2, _, _, rr2 := testAdapters(t, k8s, nil, communication.TranslatorReadyHandled)
	c2 := NewTranslatorReadyConsumer(a2)
	if got := len(build(1)); got != limit+1 {
		t.Fatalf("boundary payload = %d bytes; want %d (unit arithmetic off)", got, limit+1)
	}
	decision2, _ := c2.handleTranslatorReady(context.Background(), subject.TranslatorReadySubject("ns", "proj", "7"), build(1), a2.readyHandler)
	if decision2 != decisionACK || rr2.called {
		t.Fatalf("one-over-limit: decision=%v called=%v; want ACK poison, no handler", decision2, rr2.called)
	}
}

// --- PPS evaluation ---

func evaluationPayload(namespace, project, uid, metric, verdict string, additionalRunners int) []byte {
	payload := communication.PPSEvaluationVerdict{
		ExperimentUID:     uid,
		Namespace:         namespace,
		Project:           project,
		ScenarioID:        7,
		RunnerRound:       1,
		Metric:            metric,
		Verdict:           verdict,
		SampleMean:        10.1,
		HalfWidth:         0.9,
		Replications:      40,
		ConfidenceMetric:  0.5,
		AdditionalRunners: additionalRunners,
		MaxReplications:   10000,
	}
	data, _ := json.Marshal(payload)
	return data
}

type evalRecorder struct {
	called bool
	msg    communication.PPSEvaluationMessage
	status communication.PPSEvaluationHandlingStatus
}

func (r *evalRecorder) record(m communication.PPSEvaluationMessage) {
	r.called = true
	r.msg = m
}

// testEvalAdapters builds an Adapters whose readyHandler slot carries the
// PPS-evaluation handler under test (the Adapters struct holds the handler
// function directly).
func testEvalAdapters(t *testing.T, k8s client.Client, status communication.PPSEvaluationHandlingStatus) (*Adapters, *evalRecorder) {
	t.Helper()
	er := &evalRecorder{status: status}
	a := &Adapters{
		k8s: k8s,
		readyHandler: func(ctx context.Context, m communication.TranslatorReadyMessage) communication.TranslatorReadyHandlingResult {
			// Never invoked in the PPS evaluation tests.
			t.Fatal("translator ready handler invoked by pps evaluation consumer")
			return communication.TranslatorReadyHandlingResult{}
		},
	}
	return a, er
}

func TestPPSEvaluationAdmittedHandledACKs(t *testing.T) {
	k8s := fakeK8s(t, phaseExperiment("ns", "proj", lifecycle.PhaseInProgress))
	a, er := testEvalAdapters(t, k8s, communication.PPSEvaluationHandled)
	c := NewPPSEvaluationConsumer(a)
	handler := communication.PPSEvaluationHandler(func(ctx context.Context, m communication.PPSEvaluationMessage) communication.PPSEvaluationHandlingResult {
		er.record(m)
		return communication.PPSEvaluationHandlingResult{Status: er.status, Reason: "test"}
	})

	decision, err := c.handlePPSEvaluation(context.Background(), subject.PPSEvaluationSubject("ns", "proj", "7"), evaluationPayload("ns", "proj", "uid-1", "mean_wait_time", communication.VerdictMet, 0), handler)
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if decision != decisionACK {
		t.Fatalf("decision = %v; want ACK", decision)
	}
	if !er.called || er.msg.ScenarioID != 7 || er.msg.RunnerRound != 1 || er.msg.Verdict != communication.VerdictMet || er.msg.ProjectNamespace != "ns" || er.msg.ProjectName != "proj" || er.msg.ExperimentUID != "uid-1" {
		t.Fatalf("handler not called as expected: %+v", er)
	}
}

func TestPPSEvaluationAdmittedRetryNAKs(t *testing.T) {
	k8s := fakeK8s(t, phaseExperiment("ns", "proj", lifecycle.PhaseInProgress))
	a, _ := testEvalAdapters(t, k8s, communication.PPSEvaluationRetry)
	c := NewPPSEvaluationConsumer(a)
	handler := communication.PPSEvaluationHandler(func(ctx context.Context, m communication.PPSEvaluationMessage) communication.PPSEvaluationHandlingResult {
		return communication.PPSEvaluationHandlingResult{Status: communication.PPSEvaluationRetry, Reason: "transient"}
	})

	decision, _ := c.handlePPSEvaluation(context.Background(), subject.PPSEvaluationSubject("ns", "proj", "7"), evaluationPayload("ns", "proj", "uid-1", "mean_wait_time", communication.VerdictMet, 0), handler)
	if decision != decisionNAK {
		t.Fatalf("decision = %v; want NAK", decision)
	}
}

func TestPPSEvaluationTerminalACKDiscardNoHandler(t *testing.T) {
	k8s := fakeK8s(t, phaseExperiment("ns", "proj", lifecycle.PhaseFinished))
	a, er := testEvalAdapters(t, k8s, communication.PPSEvaluationHandled)
	c := NewPPSEvaluationConsumer(a)
	handler := communication.PPSEvaluationHandler(func(ctx context.Context, m communication.PPSEvaluationMessage) communication.PPSEvaluationHandlingResult {
		er.record(m)
		return communication.PPSEvaluationHandlingResult{Status: er.status}
	})

	decision, _ := c.handlePPSEvaluation(context.Background(), subject.PPSEvaluationSubject("ns", "proj", "7"), evaluationPayload("ns", "proj", "uid-1", "mean_wait_time", communication.VerdictMet, 0), handler)
	if decision != decisionACK {
		t.Fatalf("decision = %v; want ACK (terminal discard)", decision)
	}
	if er.called {
		t.Fatal("terminal must not invoke the evaluation handler")
	}
}

func TestPPSEvaluationUnavailableNAKsNoHandler(t *testing.T) {
	k8s := fakeK8s(t, phaseExperiment("ns", "proj", lifecycle.PhasePending))
	a, er := testEvalAdapters(t, k8s, communication.PPSEvaluationHandled)
	c := NewPPSEvaluationConsumer(a)
	handler := communication.PPSEvaluationHandler(func(ctx context.Context, m communication.PPSEvaluationMessage) communication.PPSEvaluationHandlingResult {
		er.record(m)
		return communication.PPSEvaluationHandlingResult{Status: er.status}
	})

	decision, _ := c.handlePPSEvaluation(context.Background(), subject.PPSEvaluationSubject("ns", "proj", "7"), evaluationPayload("ns", "proj", "uid-1", "mean_wait_time", communication.VerdictMet, 0), handler)
	if decision != decisionNAK {
		t.Fatalf("decision = %v; want NAK (unavailable)", decision)
	}
	if er.called {
		t.Fatal("unavailable must not invoke the evaluation handler")
	}
}

func TestPPSEvaluationInvalidSubjectPoisonACK(t *testing.T) {
	k8s := fakeK8s(t, phaseExperiment("ns", "proj", lifecycle.PhaseInProgress))
	a, er := testEvalAdapters(t, k8s, communication.PPSEvaluationHandled)
	c := NewPPSEvaluationConsumer(a)
	handler := communication.PPSEvaluationHandler(func(ctx context.Context, m communication.PPSEvaluationMessage) communication.PPSEvaluationHandlingResult {
		er.record(m)
		return communication.PPSEvaluationHandlingResult{Status: er.status}
	})

	// The PPS request subject is not an evaluation subject.
	decision, _ := c.handlePPSEvaluation(context.Background(), subject.PPSRequestSubject("ns", "proj"), evaluationPayload("ns", "proj", "uid-1", "m", communication.VerdictMet, 0), handler)
	if decision != decisionACK {
		t.Fatalf("decision = %v; want ACK (poison)", decision)
	}
	if er.called {
		t.Fatal("invalid subject must not invoke the handler")
	}
}

func TestPPSEvaluationNonPositiveScenarioIDPoisonACK(t *testing.T) {
	k8s := fakeK8s(t, phaseExperiment("ns", "proj", lifecycle.PhaseInProgress))
	a, er := testEvalAdapters(t, k8s, communication.PPSEvaluationHandled)
	c := NewPPSEvaluationConsumer(a)
	handler := communication.PPSEvaluationHandler(func(ctx context.Context, m communication.PPSEvaluationMessage) communication.PPSEvaluationHandlingResult {
		er.record(m)
		return communication.PPSEvaluationHandlingResult{Status: er.status}
	})

	// scenario id "0" is not a canonical positive decimal; the subject itself
	// is malformed and rejected by Parse.
	decision, _ := c.handlePPSEvaluation(context.Background(), "cbse.ns.proj.pps.0.evaluation", evaluationPayload("ns", "proj", "uid-1", "m", communication.VerdictMet, 0), handler)
	if decision != decisionACK {
		t.Fatalf("decision = %v; want ACK (poison)", decision)
	}
	if er.called {
		t.Fatal("non-positive scenario id must not invoke the handler")
	}
}

func TestPPSEvaluationMalformedPayloadPoisonACK(t *testing.T) {
	k8s := fakeK8s(t, phaseExperiment("ns", "proj", lifecycle.PhaseInProgress))
	a, er := testEvalAdapters(t, k8s, communication.PPSEvaluationHandled)
	c := NewPPSEvaluationConsumer(a)
	handler := communication.PPSEvaluationHandler(func(ctx context.Context, m communication.PPSEvaluationMessage) communication.PPSEvaluationHandlingResult {
		er.record(m)
		return communication.PPSEvaluationHandlingResult{Status: er.status}
	})

	decision, _ := c.handlePPSEvaluation(context.Background(), subject.PPSEvaluationSubject("ns", "proj", "7"), []byte("{not json"), handler)
	if decision != decisionACK {
		t.Fatalf("decision = %v; want ACK (poison)", decision)
	}
	if er.called {
		t.Fatal("malformed payload must not invoke the handler")
	}
}

func TestPPSEvaluationInvalidEnumPoisonACK(t *testing.T) {
	k8s := fakeK8s(t, phaseExperiment("ns", "proj", lifecycle.PhaseInProgress))
	a, er := testEvalAdapters(t, k8s, communication.PPSEvaluationHandled)
	c := NewPPSEvaluationConsumer(a)
	handler := communication.PPSEvaluationHandler(func(ctx context.Context, m communication.PPSEvaluationMessage) communication.PPSEvaluationHandlingResult {
		er.record(m)
		return communication.PPSEvaluationHandlingResult{Status: er.status}
	})

	// An unknown verdict enum is rejected by the strict wire type on decode.
	bad := strings.Replace(string(evaluationPayload("ns", "proj", "uid-1", "m", "met", 0)), `"verdict":"met"`, `"verdict":"bogus"`, 1)
	decision, _ := c.handlePPSEvaluation(context.Background(), subject.PPSEvaluationSubject("ns", "proj", "7"), []byte(bad), handler)
	if decision != decisionACK {
		t.Fatalf("decision = %v; want ACK (poison)", decision)
	}
	if er.called {
		t.Fatal("invalid verdict enum must not invoke the handler")
	}
}

func TestPPSEvaluationIdentityMismatchPoisonACK(t *testing.T) {
	k8s := fakeK8s(t, phaseExperiment("ns", "proj", lifecycle.PhaseInProgress))
	a, er := testEvalAdapters(t, k8s, communication.PPSEvaluationHandled)
	c := NewPPSEvaluationConsumer(a)
	handler := communication.PPSEvaluationHandler(func(ctx context.Context, m communication.PPSEvaluationMessage) communication.PPSEvaluationHandlingResult {
		er.record(m)
		return communication.PPSEvaluationHandlingResult{Status: er.status}
	})

	// Payload identity differs from the subject identity: permanent poison.
	decision, _ := c.handlePPSEvaluation(context.Background(), subject.PPSEvaluationSubject("ns", "proj", "7"), evaluationPayload("other", "proj", "uid-1", "m", communication.VerdictMet, 0), handler)
	if decision != decisionACK {
		t.Fatalf("decision = %v; want ACK (poison)", decision)
	}
	if er.called {
		t.Fatal("identity mismatch must not invoke the handler")
	}
}

func TestPPSEvaluationGateFetchErrorNAKs(t *testing.T) {
	k8s := &errK8s{Client: fakeK8s(t, phaseExperiment("ns", "proj", lifecycle.PhaseInProgress)), err: errors.New("apiserver unavailable")}
	a, er := testEvalAdapters(t, k8s, communication.PPSEvaluationHandled)
	c := NewPPSEvaluationConsumer(a)
	handler := communication.PPSEvaluationHandler(func(ctx context.Context, m communication.PPSEvaluationMessage) communication.PPSEvaluationHandlingResult {
		er.record(m)
		return communication.PPSEvaluationHandlingResult{Status: er.status}
	})

	decision, _ := c.handlePPSEvaluation(context.Background(), subject.PPSEvaluationSubject("ns", "proj", "7"), evaluationPayload("ns", "proj", "uid-1", "m", communication.VerdictMet, 0), handler)
	if decision != decisionNAK {
		t.Fatalf("decision = %v; want NAK (transient gate fetch failure)", decision)
	}
	if er.called {
		t.Fatal("gate fetch failure must not invoke the handler")
	}
}

// errK8s wraps a real client.Client and overrides Get to always fail with a
// transient (non-NotFound) error, exercising the retry branch.
type errK8s struct {
	client.Client
	err error
}

func (e *errK8s) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	return e.err
}
