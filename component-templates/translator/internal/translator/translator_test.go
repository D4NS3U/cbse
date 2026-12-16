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

package translator_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/D4NS3U/cbse/component-templates/translator/internal/buildkit"
	"github.com/D4NS3U/cbse/component-templates/translator/internal/config"
	"github.com/D4NS3U/cbse/component-templates/translator/internal/dbconfig"
	"github.com/D4NS3U/cbse/component-templates/translator/internal/generator"
	"github.com/D4NS3U/cbse/component-templates/translator/internal/imageref"
	"github.com/D4NS3U/cbse/component-templates/translator/internal/messaging"
	"github.com/D4NS3U/cbse/component-templates/translator/internal/registry"
	"github.com/D4NS3U/cbse/component-templates/translator/internal/subject"
	"github.com/D4NS3U/cbse/component-templates/translator/internal/translator"
	"github.com/D4NS3U/cbse/component-templates/translator/internal/wire"
	"github.com/D4NS3U/cbse/component-templates/translator/internal/workspace"
)

// --- fakes ---

type fakeMessage struct {
	data      []byte
	subj      string
	ackErr    error
	inProgErr error
	acks      int
	inProgs   int
}

func (m *fakeMessage) Data() []byte      { return m.data }
func (m *fakeMessage) Subject() string   { return m.subj }
func (m *fakeMessage) Ack() error        { m.acks++; return m.ackErr }
func (m *fakeMessage) Nak() error        { return nil }
func (m *fakeMessage) InProgress() error { m.inProgs++; return m.inProgErr }

type fakeConsumer struct {
	msgs chan messaging.Message
}

func (c *fakeConsumer) Fetch(ctx context.Context) (messaging.Message, error) {
	select {
	case m := <-c.msgs:
		return m, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

type pubRecord struct {
	subject string
	data    []byte
}

type fakePublisher struct {
	mu   sync.Mutex
	pubs []pubRecord
	err  error
}

func (p *fakePublisher) Publish(s string, d []byte) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.pubs = append(p.pubs, pubRecord{s, d})
	return p.err
}

func (p *fakePublisher) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.pubs)
}

func (p *fakePublisher) records() []pubRecord {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]pubRecord, len(p.pubs))
	copy(out, p.pubs)
	return out
}

type fakeManager struct {
	calls int
	err   error
}

func (m *fakeManager) EnsureConsumer() error { m.calls++; return m.err }

type fakeGenerator struct {
	calls   int
	mode    string
	modeErr error
	err     error
	genFn   func(context.Context, generator.GenerationInput) (string, error)
}

func (g *fakeGenerator) Mode(ctx context.Context, recipeInfo json.RawMessage) (string, error) {
	if g.modeErr != nil {
		return "", g.modeErr
	}
	if g.mode != "" {
		return g.mode, nil
	}
	return generator.ArtifactModeImage, nil
}

func (g *fakeGenerator) Generate(ctx context.Context, in generator.GenerationInput) (string, error) {
	g.calls++
	if g.genFn != nil {
		return g.genFn(ctx, in)
	}
	if g.err != nil {
		return "", g.err
	}
	if g.mode != "" {
		return g.mode, nil
	}
	return generator.ArtifactModeImage, nil
}

type fakeRegistry struct {
	calls  int
	verify func(ctx context.Context, tag, repo, uid string, sid, attempt int) (string, error)
}

func (r *fakeRegistry) VerifyAndResolve(ctx context.Context, tag, repo, uid string, sid, attempt int) (string, error) {
	r.calls++
	return r.verify(ctx, tag, repo, uid, sid, attempt)
}

// --- helpers ---

func encodeReq(t *testing.T, id, attempt int, recipe json.RawMessage) []byte {
	t.Helper()
	type reqJSON struct {
		ID                 int             `json:"id"`
		TranslationAttempt int             `json:"translation_attempt"`
		RecipeInfo         json.RawMessage `json:"recipe_info"`
		ConfidenceMetric   *float64        `json:"confidence_metric"`
	}
	cm := 1.0
	b, err := json.Marshal(reqJSON{id, attempt, recipe, &cm})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

const (
	testRepo = "registry.example.com/test"
	testUID  = "a1b2c3d4-e5f6-7890-abcd-ef1234567890"
	testNS   = "ns"
	testProj = "proj"
)

func newTestConfig(t *testing.T) *config.Config {
	t.Helper()
	return &config.Config{
		Repository:           testRepo,
		BaseImage:            "registry.example.com/runner-base:latest",
		ExperimentUID:        testUID,
		Namespace:            testNS,
		Project:              testProj,
		RequestSubject:       "cbse.ns.proj.trans.request",
		ReadySubjectTemplate: "cbse.{namespace}.{project}.trans.{scenario_id}.ready",
		Stream:               "TRANSLATOR",
		Consumer:             "translator-a1b2c3d4e5f6",
		NATSURL:              "nats://localhost:4222",
		DetailDB:             dbconfig.DatabaseConfig{Host: "h", Port: 5432, DBName: "d", User: "u", Password: "p"},
		ResultDB:             dbconfig.DatabaseConfig{Host: "h", Port: 5432, DBName: "d", User: "u", Password: "p"},
	}
}

type env struct {
	tr         *translator.Translator
	ws         *workspace.Workspace
	root       string
	cfg        *config.Config
	consumer   *fakeConsumer
	pub        *fakePublisher
	mgr        *fakeManager
	gen        *fakeGenerator
	reg        *fakeRegistry
	solve      buildkit.SolveFunc
	list       buildkit.ListWorkersFunc
	solveCalls int
	limit      int32 // 0 = stream sets no limit (canonical envelope limit)
	limitErr   error // transient StreamMaxMsgSize lookup failure (when set)
}

func newEnv(t *testing.T) *env {
	t.Helper()
	root := t.TempDir()
	ws := workspace.New(root)
	cfg := newTestConfig(t)
	cons := &fakeConsumer{msgs: make(chan messaging.Message, 8)}
	pub := &fakePublisher{}
	mgr := &fakeManager{}
	gen := &fakeGenerator{}
	// Default registry: tag not found (permits generation).
	reg := &fakeRegistry{verify: func(ctx context.Context, tag, repo, uid string, sid, attempt int) (string, error) {
		return "", registry.ErrNotFound
	}}
	e := &env{ws: ws, root: root, cfg: cfg, consumer: cons, pub: pub, mgr: mgr, gen: gen, reg: reg}
	e.solve = func(ctx context.Context, opt buildkit.SolveOptions, status chan<- buildkit.Status) (string, error) {
		e.solveCalls++
		return "sha256:solved-digest", nil
	}
	e.list = func(ctx context.Context) (int, error) { return 1, nil }
	e.rewire()
	return e
}

// rewire rebuilds the translator with the env's current seams.
func (e *env) rewire() {
	streamMaxMsgSize := func(ctx context.Context) (int32, error) {
		if e.limitErr != nil {
			return 0, e.limitErr
		}
		return e.limit, nil
	}
	e.tr = translator.New(translator.Deps{
		Config: e.cfg, Workspace: e.ws, Generator: e.gen, Registry: e.reg,
		Solve: e.solve, ListWorkers: e.list, Consumer: e.consumer, Publisher: e.pub, Manager: e.mgr,
		InProgressInterval: 5 * time.Millisecond,
		StreamMaxMsgSize:   streamMaxMsgSize,
	})
}

// runOne runs the translator until it has handled one message, then cancels.
func runOne(t *testing.T, e *env, msg messaging.Message) {
	t.Helper()
	e.consumer.msgs <- msg
	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()
	if err := e.tr.Run(ctx); err != nil && !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) {
		t.Fatalf("Run: %v", err)
	}
}

func readySubject(id int) string {
	return subject.ReadySubject(testNS, testProj, id)
}

func attemptDir(root string, id, attempt int) string {
	return filepath.Join(root, fmt.Sprintf("scenario-%d", id), fmt.Sprintf("attempt-%d", attempt))
}

func decodeReady(t *testing.T, data []byte) (int, string) {
	t.Helper()
	attempt, image, _ := decodeReadyFull(t, data)
	return attempt, image
}

// decodeReadyFull decodes a published ready payload into attempt, image,
// and the flat configmap (nil when absent).
func decodeReadyFull(t *testing.T, data []byte) (int, string, map[string]string) {
	t.Helper()
	var p wire.ReadyPayload
	if err := json.Unmarshal(data, &p); err != nil {
		t.Fatal(err)
	}
	return p.TranslationAttempt, p.ContainerImage, p.ConfigMap
}

// twoStepVerify returns ErrNotFound on the first call and digest on the second
// (tag recovery miss, then post-push verification).
func twoStepVerify(digest string) func(context.Context, string, string, string, int, int) (string, error) {
	first := true
	return func(ctx context.Context, tag, repo, uid string, sid, attempt int) (string, error) {
		if first {
			first = false
			return "", registry.ErrNotFound
		}
		return digest, nil
	}
}

// dirExists reports whether the attempt directory still exists.
func dirExists(root string, id, attempt int) bool {
	_, err := os.Stat(attemptDir(root, id, attempt))
	return err == nil
}

// --- tests: raw poison ---

func TestRawPoisonDecodeFailureAcksWithoutReady(t *testing.T) {
	e := newEnv(t)
	msg := &fakeMessage{data: []byte("not json")}
	runOne(t, e, msg)
	if msg.acks != 1 {
		t.Fatalf("acks = %d, want 1", msg.acks)
	}
	if e.pub.count() != 0 {
		t.Fatal("poison must not publish ready")
	}
	if dirExists(e.root, 42, 1) {
		t.Fatal("poison must not leave an attempt dir")
	}
}

func TestRawPoisonNonPositiveID(t *testing.T) {
	for _, id := range []int{0, -1} {
		t.Run(fmt.Sprintf("id-%d", id), func(t *testing.T) {
			e := newEnv(t)
			msg := &fakeMessage{data: encodeReq(t, id, 1, json.RawMessage(`{"parameterset_id":1}`))}
			runOne(t, e, msg)
			if msg.acks != 1 {
				t.Fatalf("acks = %d, want 1", msg.acks)
			}
			if e.pub.count() != 0 {
				t.Fatal("non-positive id poison must not publish ready")
			}
		})
	}
}

// --- tests: retained marker reuse ---

func TestRetainedSuccessMarkerReusesDigestReady(t *testing.T) {
	e := newEnv(t)
	dir := attemptDir(e.root, 7, 2)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	digest := "sha256:abc123"
	marker := workspace.Marker{
		Outcome: workspace.OutcomeSuccess, ScenarioID: 7, Attempt: 2,
		ReadySubject: readySubject(7), ExperimentUID: testUID,
		Tag: imageref.Tag(testRepo, imageref.UIDPrefix(testUID), 7, 2), Digest: digest,
	}
	if err := workspace.WriteMarker(dir, marker); err != nil {
		t.Fatal(err)
	}
	msg := &fakeMessage{data: encodeReq(t, 7, 2, json.RawMessage(`{"parameterset_id":1}`))}
	runOne(t, e, msg)
	if msg.acks != 1 {
		t.Fatalf("acks = %d", msg.acks)
	}
	if e.gen.calls != 0 || e.reg.calls != 0 {
		t.Fatal("must not generate or resolve on retained marker")
	}
	if e.pub.count() != 1 {
		t.Fatal("must republish ready")
	}
	_, img := decodeReady(t, e.pub.records()[0].data)
	if img != imageref.DigestRef(testRepo, digest) {
		t.Fatalf("ready image = %q, want digest ref", img)
	}
	if dirExists(e.root, 7, 2) {
		t.Fatal("attempt dir must be removed after terminal ack")
	}
}

func TestRetainedEmptyFailureMarkerReusesEmptyReady(t *testing.T) {
	e := newEnv(t)
	dir := attemptDir(e.root, 7, 2)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	marker := workspace.Marker{
		Outcome: workspace.OutcomeEmptyFailure, ScenarioID: 7, Attempt: 2,
		ReadySubject: readySubject(7), ExperimentUID: testUID, EmptyImage: true, FailureClass: "generator",
	}
	if err := workspace.WriteMarker(dir, marker); err != nil {
		t.Fatal(err)
	}
	msg := &fakeMessage{data: encodeReq(t, 7, 2, json.RawMessage(`{"parameterset_id":1}`))}
	runOne(t, e, msg)
	if msg.acks != 1 {
		t.Fatalf("acks = %d", msg.acks)
	}
	if e.gen.calls != 0 || e.reg.calls != 0 {
		t.Fatal("must not generate or resolve on retained marker")
	}
	if e.pub.count() != 1 {
		t.Fatal("must republish empty ready")
	}
	_, img := decodeReady(t, e.pub.records()[0].data)
	if img != "" {
		t.Fatalf("ready image = %q, want empty", img)
	}
	if dirExists(e.root, 7, 2) {
		t.Fatal("attempt dir must be removed after terminal ack")
	}
}

func TestRetainedInvalidMarkerDiscardedThenTagRecovery(t *testing.T) {
	e := newEnv(t)
	dir := attemptDir(e.root, 7, 2)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	bad := workspace.Marker{
		Outcome: workspace.OutcomeSuccess, ScenarioID: 7, Attempt: 2,
		ReadySubject: readySubject(7), ExperimentUID: "wrong-uid",
		Tag: "t", Digest: "sha256:x",
	}
	if err := workspace.WriteMarker(dir, bad); err != nil {
		t.Fatal(err)
	}
	e.reg.verify = func(ctx context.Context, tag, repo, uid string, sid, attempt int) (string, error) {
		return "sha256:recovered", nil
	}
	msg := &fakeMessage{data: encodeReq(t, 7, 2, json.RawMessage(`{"parameterset_id":1}`))}
	runOne(t, e, msg)
	if msg.acks != 1 {
		t.Fatalf("acks = %d", msg.acks)
	}
	if e.gen.calls != 0 {
		t.Fatal("must not generate when tag recovers")
	}
	if e.pub.count() != 1 {
		t.Fatal("must publish ready")
	}
	_, img := decodeReady(t, e.pub.records()[0].data)
	if img != imageref.DigestRef(testRepo, "sha256:recovered") {
		t.Fatalf("ready image = %q", img)
	}
}

// --- tests: tag recovery ---

func TestTagRecoverySuccess(t *testing.T) {
	e := newEnv(t)
	e.reg.verify = func(ctx context.Context, tag, repo, uid string, sid, attempt int) (string, error) {
		return "sha256:tagged", nil
	}
	msg := &fakeMessage{data: encodeReq(t, 9, 1, json.RawMessage(`{"parameterset_id":1}`))}
	runOne(t, e, msg)
	if msg.acks != 1 {
		t.Fatalf("acks = %d", msg.acks)
	}
	if e.gen.calls != 0 {
		t.Fatal("must not generate on tag recovery")
	}
	_, img := decodeReady(t, e.pub.records()[0].data)
	if img != imageref.DigestRef(testRepo, "sha256:tagged") {
		t.Fatalf("ready image = %q", img)
	}
	if dirExists(e.root, 9, 1) {
		t.Fatal("attempt dir must be removed after terminal ack")
	}
}

func TestTagRecoveryResolutionErrorEmptyFailure(t *testing.T) {
	e := newEnv(t)
	e.reg.verify = func(ctx context.Context, tag, repo, uid string, sid, attempt int) (string, error) {
		return "", errors.New("registry timeout")
	}
	msg := &fakeMessage{data: encodeReq(t, 9, 1, json.RawMessage(`{"parameterset_id":1}`))}
	runOne(t, e, msg)
	if msg.acks != 1 {
		t.Fatalf("acks = %d", msg.acks)
	}
	if e.gen.calls != 0 {
		t.Fatal("must not generate on resolution error")
	}
	if e.pub.count() != 1 {
		t.Fatal("must publish empty ready")
	}
	_, img := decodeReady(t, e.pub.records()[0].data)
	if img != "" {
		t.Fatalf("ready image = %q, want empty", img)
	}
	if dirExists(e.root, 9, 1) {
		t.Fatal("attempt dir must be removed after terminal ack")
	}
}

// --- tests: full generate+build+resolve ---

func TestFullGenerateBuildResolveSuccess(t *testing.T) {
	e := newEnv(t)
	e.reg.verify = twoStepVerify("sha256:verified")
	e.gen.genFn = func(ctx context.Context, in generator.GenerationInput) (string, error) {
		err := os.WriteFile(filepath.Join(in.Workspace, "Dockerfile"), []byte("FROM base\n"), 0o644)
		return generator.ArtifactModeImage, err
	}
	msg := &fakeMessage{data: encodeReq(t, 11, 3, json.RawMessage(`{"parameterset_id":5}`))}
	runOne(t, e, msg)
	if msg.acks != 1 {
		t.Fatalf("acks = %d", msg.acks)
	}
	if e.gen.calls != 1 {
		t.Fatal("must generate")
	}
	if e.reg.calls != 2 {
		t.Fatalf("registry calls = %d, want 2", e.reg.calls)
	}
	if e.pub.count() != 1 {
		t.Fatal("must publish digest ready")
	}
	_, img := decodeReady(t, e.pub.records()[0].data)
	if img != imageref.DigestRef(testRepo, "sha256:verified") {
		t.Fatalf("ready image = %q", img)
	}
	if dirExists(e.root, 11, 3) {
		t.Fatal("attempt dir must be removed after terminal ack")
	}
}

func TestGeneratorFailureEmptyFailure(t *testing.T) {
	e := newEnv(t)
	e.gen.err = errors.New("lookup failed")
	msg := &fakeMessage{data: encodeReq(t, 11, 3, json.RawMessage(`{"parameterset_id":5}`))}
	runOne(t, e, msg)
	if msg.acks != 1 {
		t.Fatalf("acks = %d", msg.acks)
	}
	if e.pub.count() != 1 {
		t.Fatal("must publish empty ready")
	}
	_, img := decodeReady(t, e.pub.records()[0].data)
	if img != "" {
		t.Fatalf("ready image = %q, want empty", img)
	}
	if dirExists(e.root, 11, 3) {
		t.Fatal("attempt dir must be removed after terminal ack")
	}
}

func TestBuildFailureEmptyFailure(t *testing.T) {
	e := newEnv(t)
	e.solve = func(ctx context.Context, opt buildkit.SolveOptions, status chan<- buildkit.Status) (string, error) {
		return "", errors.New("buildkit solve failed")
	}
	e.gen.genFn = func(ctx context.Context, in generator.GenerationInput) (string, error) {
		return generator.ArtifactModeImage, nil
	}
	e.tr = translator.New(translator.Deps{
		Config: newTestConfig(t), Workspace: e.ws, Generator: e.gen, Registry: e.reg,
		Solve: e.solve, ListWorkers: e.list, Consumer: e.consumer, Publisher: e.pub, Manager: e.mgr,
		InProgressInterval: 5 * time.Millisecond,
	})
	msg := &fakeMessage{data: encodeReq(t, 11, 3, json.RawMessage(`{"parameterset_id":5}`))}
	runOne(t, e, msg)
	if msg.acks != 1 {
		t.Fatalf("acks = %d", msg.acks)
	}
	_, img := decodeReady(t, e.pub.records()[0].data)
	if img != "" {
		t.Fatalf("ready image = %q, want empty", img)
	}
	if dirExists(e.root, 11, 3) {
		t.Fatal("attempt dir must be removed after terminal ack")
	}
}

func TestPostPushDigestResolutionFailureEmptyFailure(t *testing.T) {
	e := newEnv(t)
	e.reg.verify = func(ctx context.Context, tag, repo, uid string, sid, attempt int) (string, error) {
		// First call (tag recovery) not found; second (post-push) resolution error.
		if e.reg.calls == 1 {
			return "", registry.ErrNotFound
		}
		return "", errors.New("post-push resolution failed")
	}
	e.gen.genFn = func(ctx context.Context, in generator.GenerationInput) (string, error) {
		return generator.ArtifactModeImage, nil
	}
	msg := &fakeMessage{data: encodeReq(t, 11, 3, json.RawMessage(`{"parameterset_id":5}`))}
	runOne(t, e, msg)
	if msg.acks != 1 {
		t.Fatalf("acks = %d", msg.acks)
	}
	_, img := decodeReady(t, e.pub.records()[0].data)
	if img != "" {
		t.Fatalf("ready image = %q, want empty", img)
	}
	if dirExists(e.root, 11, 3) {
		t.Fatal("attempt dir must be removed after terminal ack")
	}
}

// --- tests: leaves-unacked (marker persisted) ---

func TestReadyPublishFailureSuccessLeavesUnacked(t *testing.T) {
	e := newEnv(t)
	e.pub.err = errors.New("nats down")
	e.reg.verify = twoStepVerify("sha256:verified")
	e.gen.genFn = func(ctx context.Context, in generator.GenerationInput) (string, error) {
		return generator.ArtifactModeImage, nil
	}
	msg := &fakeMessage{data: encodeReq(t, 11, 3, json.RawMessage(`{"parameterset_id":5}`))}
	runOne(t, e, msg)
	if msg.acks != 0 {
		t.Fatalf("acks = %d, want 0 (unacked)", msg.acks)
	}
	if !dirExists(e.root, 11, 3) {
		t.Fatal("attempt dir must be retained when unacked")
	}
	m, ok, _ := workspace.ReadMarker(attemptDir(e.root, 11, 3))
	if !ok || m.Outcome != workspace.OutcomeSuccess || m.Digest != "sha256:verified" {
		t.Fatalf("success marker must be retained: %+v", m)
	}
}

func TestFinalAckFailureSuccessLeavesUnacked(t *testing.T) {
	e := newEnv(t)
	e.reg.verify = twoStepVerify("sha256:verified")
	e.gen.genFn = func(ctx context.Context, in generator.GenerationInput) (string, error) {
		return generator.ArtifactModeImage, nil
	}
	msg := &fakeMessage{
		data:   encodeReq(t, 11, 3, json.RawMessage(`{"parameterset_id":5}`)),
		ackErr: errors.New("ack failed"),
	}
	runOne(t, e, msg)
	if msg.acks != 1 {
		t.Fatalf("acks = %d, want 1 attempt", msg.acks)
	}
	if e.pub.count() != 1 {
		t.Fatal("must have published ready")
	}
	if !dirExists(e.root, 11, 3) {
		t.Fatal("attempt dir must be retained when unacked")
	}
	m, ok, _ := workspace.ReadMarker(attemptDir(e.root, 11, 3))
	if !ok || m.Outcome != workspace.OutcomeSuccess || m.Digest != "sha256:verified" {
		t.Fatalf("success marker must be retained: %+v", m)
	}
}

func TestReadyPublishFailureEmptyOutcomeLeavesUnacked(t *testing.T) {
	e := newEnv(t)
	e.pub.err = errors.New("nats down")
	e.gen.err = errors.New("lookup failed") // empty-failure path
	msg := &fakeMessage{data: encodeReq(t, 11, 3, json.RawMessage(`{"parameterset_id":5}`))}
	runOne(t, e, msg)
	if msg.acks != 0 {
		t.Fatalf("acks = %d, want 0 (unacked)", msg.acks)
	}
	m, ok, _ := workspace.ReadMarker(attemptDir(e.root, 11, 3))
	if !ok || m.Outcome != workspace.OutcomeEmptyFailure || m.FailureClass != "generator" {
		t.Fatalf("empty-failure marker must be retained: %+v", m)
	}
}

func TestRedeliveryReusesSuccessMarkerNoRepeatedCalls(t *testing.T) {
	e := newEnv(t)
	e.reg.verify = twoStepVerify("sha256:verified")
	e.gen.genFn = func(ctx context.Context, in generator.GenerationInput) (string, error) {
		return generator.ArtifactModeImage, nil
	}
	// First delivery: publish fails, leaving a success marker unacked.
	e.pub.err = errors.New("nats down")
	msg1 := &fakeMessage{data: encodeReq(t, 11, 3, json.RawMessage(`{"parameterset_id":5}`))}
	runOne(t, e, msg1)
	if e.gen.calls != 1 || e.reg.calls != 2 {
		t.Fatalf("first delivery: gen=%d reg=%d", e.gen.calls, e.reg.calls)
	}
	// Second delivery (redelivery): reuse marker, no repeated work.
	e.pub.err = nil
	msg2 := &fakeMessage{data: encodeReq(t, 11, 3, json.RawMessage(`{"parameterset_id":5}`))}
	runOne(t, e, msg2)
	if msg2.acks != 1 {
		t.Fatalf("acks = %d, want 1", msg2.acks)
	}
	if e.gen.calls != 1 || e.reg.calls != 2 {
		t.Fatalf("redelivery must not repeat work: gen=%d reg=%d", e.gen.calls, e.reg.calls)
	}
	if e.pub.count() != 2 {
		t.Fatalf("must republish ready (pubs=%d)", e.pub.count())
	}
	_, img := decodeReady(t, e.pub.records()[1].data)
	if img != imageref.DigestRef(testRepo, "sha256:verified") {
		t.Fatalf("redelivery ready image = %q", img)
	}
	if dirExists(e.root, 11, 3) {
		t.Fatal("attempt dir must be removed after terminal ack")
	}
}

// --- tests: in-progress acks ---

func TestInProgressAcksDuringLongOp(t *testing.T) {
	e := newEnv(t)
	e.reg.verify = twoStepVerify("sha256:verified")
	started := make(chan struct{})
	done := make(chan struct{})
	e.gen.genFn = func(ctx context.Context, in generator.GenerationInput) (string, error) {
		close(started)
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-done:
			return generator.ArtifactModeImage, nil
		}
	}
	e.tr = translator.New(translator.Deps{
		Config: newTestConfig(t), Workspace: e.ws, Generator: e.gen, Registry: e.reg,
		Solve: e.solve, ListWorkers: e.list, Consumer: e.consumer, Publisher: e.pub, Manager: e.mgr,
		InProgressInterval: 2 * time.Millisecond,
	})
	msg := &fakeMessage{data: encodeReq(t, 11, 3, json.RawMessage(`{"parameterset_id":5}`))}
	e.consumer.msgs <- msg
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	runErr := make(chan error, 1)
	go func() { runErr <- e.tr.Run(ctx) }()
	<-started
	time.Sleep(20 * time.Millisecond)
	close(done)
	if err := <-runErr; err != nil && !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) {
		t.Fatalf("Run: %v", err)
	}
	if msg.inProgs < 3 {
		t.Fatalf("in-progress acks = %d, want >=3", msg.inProgs)
	}
	if msg.acks != 1 {
		t.Fatalf("acks = %d, want 1 after op completes", msg.acks)
	}
}

func TestInProgressAckFailureCancelsOpLeavesUnacked(t *testing.T) {
	e := newEnv(t)
	e.gen.genFn = func(ctx context.Context, in generator.GenerationInput) (string, error) {
		<-ctx.Done()
		return "", ctx.Err()
	}
	e.tr = translator.New(translator.Deps{
		Config: newTestConfig(t), Workspace: e.ws, Generator: e.gen, Registry: e.reg,
		Solve: e.solve, ListWorkers: e.list, Consumer: e.consumer, Publisher: e.pub, Manager: e.mgr,
		InProgressInterval: 2 * time.Millisecond,
	})
	msg := &fakeMessage{
		data:      encodeReq(t, 11, 3, json.RawMessage(`{"parameterset_id":5}`)),
		inProgErr: errors.New("progress ack failed"),
	}
	runOne(t, e, msg)
	if msg.acks != 0 {
		t.Fatalf("acks = %d, want 0 (unacked)", msg.acks)
	}
	if _, ok, _ := workspace.ReadMarker(attemptDir(e.root, 11, 3)); ok {
		t.Fatal("must not write marker on cancellation")
	}
	if e.pub.count() != 0 {
		t.Fatal("must not publish ready on cancellation")
	}
}

// --- tests: build input recreation ---

func TestBuildInputRecreatedBeforeGenerate(t *testing.T) {
	e := newEnv(t)
	staleDir := attemptDir(e.root, 11, 3)
	if err := os.MkdirAll(staleDir, 0o755); err != nil {
		t.Fatal(err)
	}
	staleFile := filepath.Join(staleDir, "Dockerfile")
	if err := os.WriteFile(staleFile, []byte("STALE\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var observed string
	e.gen.genFn = func(ctx context.Context, in generator.GenerationInput) (string, error) {
		observed = in.Workspace
		// Write a fresh Dockerfile to prove generation ran after removal.
		err := os.WriteFile(filepath.Join(in.Workspace, "Dockerfile"), []byte("FROM base\n"), 0o644)
		return generator.ArtifactModeImage, err
	}
	e.reg.verify = twoStepVerify("sha256:verified")
	msg := &fakeMessage{data: encodeReq(t, 11, 3, json.RawMessage(`{"parameterset_id":5}`))}
	runOne(t, e, msg)
	if observed == "" {
		t.Fatal("generate not called")
	}
	if msg.acks != 1 {
		t.Fatalf("acks = %d", msg.acks)
	}
}

// --- tests: admission gate ---

func TestAdmissionGateZeroWorkersNoConsumer(t *testing.T) {
	e := newEnv(t)
	e.list = func(ctx context.Context) (int, error) { return 0, nil }
	e.tr = translator.New(translator.Deps{
		Config: newTestConfig(t), Workspace: e.ws, Generator: e.gen, Registry: e.reg,
		Solve: e.solve, ListWorkers: e.list, Consumer: e.consumer, Publisher: e.pub, Manager: e.mgr,
		InProgressInterval: 5 * time.Millisecond,
	})
	e.consumer.msgs <- &fakeMessage{data: encodeReq(t, 1, 1, json.RawMessage(`{"parameterset_id":1}`))}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	err := e.tr.Run(ctx)
	if err == nil {
		t.Fatal("Run must block at admission gate and return ctx error")
	}
	if e.mgr.calls != 0 {
		t.Fatal("must not create consumer before admission gate opens")
	}
	if e.pub.count() != 0 {
		t.Fatal("must not publish before admission gate opens")
	}
}

func TestEnsureConsumerFailureStopsRun(t *testing.T) {
	e := newEnv(t)
	e.mgr.err = errors.New("ownership collision")
	e.tr = translator.New(translator.Deps{
		Config: newTestConfig(t), Workspace: e.ws, Generator: e.gen, Registry: e.reg,
		Solve: e.solve, ListWorkers: e.list, Consumer: e.consumer, Publisher: e.pub, Manager: e.mgr,
		InProgressInterval: 5 * time.Millisecond,
	})
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if err := e.tr.Run(ctx); err == nil {
		t.Fatal("Run must fail when consumer cannot be ensured")
	}
	if e.pub.count() != 0 {
		t.Fatal("must not publish on consumer failure")
	}
}

// --- tests: tag-collision (mismatched / unannotated tag) ---

func TestTagRecoveryMismatchedAnnotationEmptyFailure(t *testing.T) {
	e := newEnv(t)
	// An existing tag whose identity annotations mismatch the request is a
	// permanent collision: registry returns a non-ErrNotFound verification error.
	e.reg.verify = func(ctx context.Context, tag, repo, uid string, sid, attempt int) (string, error) {
		return "", errors.New("registry: annotation experiment-uid=other != current")
	}
	msg := &fakeMessage{data: encodeReq(t, 9, 1, json.RawMessage(`{"parameterset_id":1}`))}
	runOne(t, e, msg)
	if msg.acks != 1 {
		t.Fatalf("acks = %d", msg.acks)
	}
	if e.gen.calls != 0 {
		t.Fatal("must not generate on a tag collision")
	}
	if e.pub.count() != 1 {
		t.Fatal("must publish empty ready")
	}
	if _, img := decodeReady(t, e.pub.records()[0].data); img != "" {
		t.Fatalf("ready image = %q, want empty", img)
	}
}

func TestTagRecoveryUnannotatedTagEmptyFailure(t *testing.T) {
	e := newEnv(t)
	e.reg.verify = func(ctx context.Context, tag, repo, uid string, sid, attempt int) (string, error) {
		return "", errors.New("registry: missing manifest annotation experiment-uid")
	}
	msg := &fakeMessage{data: encodeReq(t, 9, 1, json.RawMessage(`{"parameterset_id":1}`))}
	runOne(t, e, msg)
	if e.gen.calls != 0 {
		t.Fatal("must not rebuild or overwrite an unannotated tag")
	}
	if e.reg.calls != 1 {
		t.Fatalf("registry calls = %d, want 1 (resolve only)", e.reg.calls)
	}
}

// --- tests: empty-outcome ack-fail + redelivery reuse ---

func TestEmptyOutcomeAckFailureLeavesUnacked(t *testing.T) {
	e := newEnv(t)
	e.gen.err = errors.New("lookup failed") // empty-failure path
	msg := &fakeMessage{
		data:   encodeReq(t, 11, 3, json.RawMessage(`{"parameterset_id":5}`)),
		ackErr: errors.New("ack failed"),
	}
	runOne(t, e, msg)
	if msg.acks != 1 {
		t.Fatalf("acks = %d, want 1 attempt", msg.acks)
	}
	if e.pub.count() != 1 {
		t.Fatal("must have published empty ready")
	}
	if !dirExists(e.root, 11, 3) {
		t.Fatal("attempt dir must be retained when unacked")
	}
	m, ok, _ := workspace.ReadMarker(attemptDir(e.root, 11, 3))
	if !ok || m.Outcome != workspace.OutcomeEmptyFailure || m.FailureClass != "generator" {
		t.Fatalf("empty-failure marker must be retained: %+v", m)
	}
}

func TestRedeliveryReusesEmptyMarkerNoRepeatedCalls(t *testing.T) {
	e := newEnv(t)
	e.gen.err = errors.New("lookup failed")
	msg1 := &fakeMessage{
		data:   encodeReq(t, 11, 3, json.RawMessage(`{"parameterset_id":5}`)),
		ackErr: errors.New("ack failed"),
	}
	runOne(t, e, msg1)
	if e.gen.calls != 1 {
		t.Fatalf("first delivery gen calls = %d", e.gen.calls)
	}
	// Redelivery: reuse the empty-failure marker, no repeated generate.
	msg2 := &fakeMessage{data: encodeReq(t, 11, 3, json.RawMessage(`{"parameterset_id":5}`))}
	runOne(t, e, msg2)
	if msg2.acks != 1 {
		t.Fatalf("acks = %d, want 1", msg2.acks)
	}
	if e.gen.calls != 1 {
		t.Fatalf("redelivery must not repeat generate: gen=%d", e.gen.calls)
	}
	if e.pub.count() != 2 {
		t.Fatalf("must republish empty ready (pubs=%d)", e.pub.count())
	}
	if _, img := decodeReady(t, e.pub.records()[1].data); img != "" {
		t.Fatalf("redelivery ready image = %q, want empty", img)
	}
	if dirExists(e.root, 11, 3) {
		t.Fatal("attempt dir must be removed after terminal ack")
	}
}

// --- tests: shutdown cancellation ---

func TestShutdownCancellationLeavesUnackedNoEmptyOutcome(t *testing.T) {
	e := newEnv(t)
	release := make(chan struct{})
	e.gen.genFn = func(ctx context.Context, in generator.GenerationInput) (string, error) {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-release:
			return generator.ArtifactModeImage, nil
		}
	}
	msg := &fakeMessage{data: encodeReq(t, 11, 3, json.RawMessage(`{"parameterset_id":5}`))}
	e.consumer.msgs <- msg
	ctx, cancel := context.WithCancel(context.Background())
	runErr := make(chan error, 1)
	go func() { runErr <- e.tr.Run(ctx) }()
	cancel() // shutdown mid-operation
	if err := <-runErr; err == nil {
		t.Fatal("Run must return on shutdown")
	}
	close(release)
	if msg.acks != 0 {
		t.Fatalf("acks = %d, want 0 (unacked)", msg.acks)
	}
	if e.pub.count() != 0 {
		t.Fatal("must not publish on shutdown cancellation")
	}
	if _, ok, _ := workspace.ReadMarker(attemptDir(e.root, 11, 3)); ok {
		t.Fatal("must not write a marker on shutdown cancellation")
	}
}

// --- tests: A3 artifact modes and replay ---

// mapFilesFor returns the deterministic map files a fake generator writes for
// one attempt (main.py plus scenario.json for this scenario).
func mapFilesFor(scenarioID int) map[string]string {
	scenario := fmt.Sprintf(`{
  "scenario_id": %d,
  "parameterset_id": 5,
  "arrival_rate": 2,
  "service_rate": 4,
  "run_duration": 100
}
`, scenarioID)
	return map[string]string{
		"main.py":       "print('cbse reference runner')\n",
		"scenario.json": scenario,
	}
}

// writeMapFiles simulates the generator writing the map data files into the
// attempt workspace.
func writeMapFiles(t *testing.T, ws string, files map[string]string) {
	t.Helper()
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(ws, "configmap", name), []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func mapOnlyEnv(t *testing.T, scenarioID int) *env {
	t.Helper()
	e := newEnv(t)
	e.gen.mode = generator.ArtifactModeConfigMap
	e.gen.genFn = func(ctx context.Context, in generator.GenerationInput) (string, error) {
		if err := os.MkdirAll(filepath.Join(in.Workspace, "configmap"), 0o755); err != nil {
			return "", err
		}
		if _, err := writeMapFilesErr(in.Workspace, mapFilesFor(scenarioID)); err != nil {
			return "", err
		}
		return generator.ArtifactModeConfigMap, nil
	}
	return e
}

func writeMapFilesErr(ws string, files map[string]string) (int, error) {
	n := 0
	for name, data := range files {
		if err := os.MkdirAll(filepath.Join(ws, "configmap"), 0o755); err != nil {
			return n, err
		}
		if err := os.WriteFile(filepath.Join(ws, "configmap", name), []byte(data), 0o644); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

func bothModeEnv(t *testing.T, scenarioID int) *env {
	t.Helper()
	e := newEnv(t)
	e.gen.mode = generator.ArtifactModeBoth
	e.gen.genFn = func(ctx context.Context, in generator.GenerationInput) (string, error) {
		if err := os.WriteFile(filepath.Join(in.Workspace, "Dockerfile"), []byte("FROM base\n"), 0o644); err != nil {
			return "", err
		}
		if _, err := writeMapFilesErr(in.Workspace, map[string]string{"scenario.json": mapFilesFor(scenarioID)["scenario.json"]}); err != nil {
			return "", err
		}
		return generator.ArtifactModeBoth, nil
	}
	e.reg.verify = twoStepVerify("sha256:verified")
	return e
}

// TestMapOnlyZeroBuildPushRepublishesMapReady proves the map-only workflow:
// no BuildKit build, no push, and no generated-image lookup of any kind; the
// ready carries the accepted file data and an empty container image; the
// retained marker is the map-only success.
func TestMapOnlyZeroBuildPushRepublishesMapReady(t *testing.T) {
	e := mapOnlyEnv(t, 21)
	msg := &fakeMessage{data: encodeReq(t, 21, 1, json.RawMessage(`{"parameterset_id": 5, "artifact_mode": "configmap"}`))}
	runOne(t, e, msg)
	if msg.acks != 1 {
		t.Fatalf("acks = %d, want 1", msg.acks)
	}
	if e.gen.calls != 1 {
		t.Fatalf("generator calls = %d, want 1", e.gen.calls)
	}
	if e.solveCalls != 0 {
		t.Fatalf("build/push calls = %d, want 0 for map-only", e.solveCalls)
	}
	if e.reg.calls != 0 {
		t.Fatalf("registry calls = %d, want 0 for map-only (no generated-image lookup)", e.reg.calls)
	}
	if e.pub.count() != 1 {
		t.Fatalf("pubs = %d, want 1", e.pub.count())
	}
	attempt, image, cm := decodeReadyFull(t, e.pub.records()[0].data)
	if attempt != 1 || image != "" {
		t.Fatalf("map-only ready = attempt %d image %q; want attempt 1 and empty image", attempt, image)
	}
	if len(cm) != 2 || cm["scenario.json"] != mapFilesFor(21)["scenario.json"] || cm["main.py"] != mapFilesFor(21)["main.py"] {
		t.Fatalf("map-only ready configmap = %v", cm)
	}
	if dirExists(e.root, 21, 1) {
		t.Fatal("attempt dir must be removed after terminal ack")
	}
}

// TestMapOnlyPubAckFailureRepublishesIdenticalWithoutRegeneration injects a
// failure after the durable outcome and before PubAck: the redelivery must
// republish byte-for-byte the first outcome's ready (same file data) without
// regeneration, build, or registry work.
func TestMapOnlyPubAckFailureRepublishesIdenticalWithoutRegeneration(t *testing.T) {
	// Baseline: the first outcome for this attempt.
	base := mapOnlyEnv(t, 21)
	runOne(t, base, &fakeMessage{data: encodeReq(t, 21, 1, json.RawMessage(`{"parameterset_id": 5, "artifact_mode": "configmap"}`))})
	first := base.pub.records()[0].data

	// Failure env: publish fails after the durable marker (PubAck failure).
	e := mapOnlyEnv(t, 21)
	e.pub.err = errors.New("nats down")
	msg1 := &fakeMessage{data: encodeReq(t, 21, 1, json.RawMessage(`{"parameterset_id": 5, "artifact_mode": "configmap"}`))}
	runOne(t, e, msg1)
	if msg1.acks != 0 {
		t.Fatalf("first delivery acks = %d, want 0 (unacked)", msg1.acks)
	}
	m, ok, _ := workspace.ReadMarker(attemptDir(e.root, 21, 1))
	if !ok || m.Outcome != workspace.OutcomeSuccess || m.Mode != generator.ArtifactModeConfigMap || len(m.ConfigMap) != 2 {
		t.Fatalf("map-only success marker must be retained with the file bytes: %+v", m)
	}
	if m.Tag != "" || m.Digest != "" {
		t.Fatalf("map-only marker must not carry image artifacts: %+v", m)
	}

	// Redelivery: republish the identical content from the marker.
	e.pub.err = nil
	msg2 := &fakeMessage{data: encodeReq(t, 21, 1, json.RawMessage(`{"parameterset_id": 5, "artifact_mode": "configmap"}`))}
	runOne(t, e, msg2)
	if msg2.acks != 1 {
		t.Fatalf("redelivery acks = %d, want 1", msg2.acks)
	}
	if e.gen.calls != 1 || e.solveCalls != 0 || e.reg.calls != 0 {
		t.Fatalf("redelivery must not regenerate, build, or resolve: gen=%d solve=%d reg=%d", e.gen.calls, e.solveCalls, e.reg.calls)
	}
	if e.pub.count() != 2 {
		t.Fatalf("pubs = %d, want 2 (failed first attempt + republish)", e.pub.count())
	}
	replayed := e.pub.records()[1].data
	if string(replayed) != string(first) {
		t.Fatalf("replayed ready differs from the first outcome:\nfirst=%s\nreplay=%s", first, replayed)
	}
	if dirExists(e.root, 21, 1) {
		t.Fatal("attempt dir must be removed after terminal ack")
	}
}

// TestMapOnlyPreMarkerFailureRedeliveryRepublishesIdentical injects a
// failure before the durable outcome (cancellation mid-generation leaves no
// marker): the redelivery regenerates and republishes content byte-for-byte
// identical to the first outcome.
func TestMapOnlyPreMarkerFailureRedeliveryRepublishesIdentical(t *testing.T) {
	// Baseline: the first outcome for this attempt.
	base := mapOnlyEnv(t, 21)
	runOne(t, base, &fakeMessage{data: encodeReq(t, 21, 1, json.RawMessage(`{"parameterset_id": 5, "artifact_mode": "configmap"}`))})
	first := base.pub.records()[0].data

	// Failure env: the in-progress ack fails mid-generation (cancellation,
	// no durable outcome, no ready).
	e := mapOnlyEnv(t, 21)
	block := make(chan struct{})
	e.gen.genFn = func(ctx context.Context, in generator.GenerationInput) (string, error) {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-block:
			if err := os.MkdirAll(filepath.Join(in.Workspace, "configmap"), 0o755); err != nil {
				return "", err
			}
			if _, err := writeMapFilesErr(in.Workspace, mapFilesFor(21)); err != nil {
				return "", err
			}
			return generator.ArtifactModeConfigMap, nil
		}
	}
	e.tr = translator.New(translator.Deps{
		Config: e.cfg, Workspace: e.ws, Generator: e.gen, Registry: e.reg,
		Solve: e.solve, ListWorkers: e.list, Consumer: e.consumer, Publisher: e.pub, Manager: e.mgr,
		InProgressInterval: 2 * time.Millisecond,
		StreamMaxMsgSize:   func(ctx context.Context) (int32, error) { return e.limit, nil },
	})
	msg1 := &fakeMessage{
		data:      encodeReq(t, 21, 1, json.RawMessage(`{"parameterset_id": 5, "artifact_mode": "configmap"}`)),
		inProgErr: errors.New("progress ack failed"),
	}
	runOne(t, e, msg1)
	if msg1.acks != 0 {
		t.Fatalf("first delivery acks = %d, want 0 (unacked)", msg1.acks)
	}
	if _, ok, _ := workspace.ReadMarker(attemptDir(e.root, 21, 1)); ok {
		t.Fatal("no durable outcome may exist before the failure point")
	}
	if e.pub.count() != 0 {
		t.Fatal("no ready may be published before the durable outcome")
	}
	close(block)

	// Redelivery: regenerate (deterministic) and republish the identical
	// content.
	e.gen.genFn = func(ctx context.Context, in generator.GenerationInput) (string, error) {
		if err := os.MkdirAll(filepath.Join(in.Workspace, "configmap"), 0o755); err != nil {
			return "", err
		}
		if _, err := writeMapFilesErr(in.Workspace, mapFilesFor(21)); err != nil {
			return "", err
		}
		return generator.ArtifactModeConfigMap, nil
	}
	msg2 := &fakeMessage{data: encodeReq(t, 21, 1, json.RawMessage(`{"parameterset_id": 5, "artifact_mode": "configmap"}`))}
	runOne(t, e, msg2)
	if msg2.acks != 1 {
		t.Fatalf("redelivery acks = %d, want 1", msg2.acks)
	}
	if e.pub.count() != 1 {
		t.Fatalf("redelivery must publish the ready (pubs=%d)", e.pub.count())
	}
	replayed := e.pub.records()[0].data
	if string(replayed) != string(first) {
		t.Fatalf("replayed ready differs from the first outcome:\nfirst=%s\nreplay=%s", first, replayed)
	}
}

// TestBothModeBuildsOnceAndRepublishesImagePlusMap proves the both-mode
// workflow: exactly one build/push for the successful image, the ready
// carries the generated digest reference and the file data, and a
// publish-failure redelivery republishes both byte-for-byte without
// rebuilding the successfully pushed image.
func TestBothModeBuildsOnceAndRepublishesImagePlusMap(t *testing.T) {
	// Baseline: the first outcome for this attempt.
	base := bothModeEnv(t, 21)
	runOne(t, base, &fakeMessage{data: encodeReq(t, 21, 1, json.RawMessage(`{"parameterset_id": 5, "artifact_mode": "both"}`))})
	if base.solveCalls != 1 {
		t.Fatalf("baseline build/push calls = %d, want exactly 1", base.solveCalls)
	}
	first := base.pub.records()[0].data

	// Failure env: publish fails after the durable marker (PubAck failure).
	e := bothModeEnv(t, 21)
	e.pub.err = errors.New("nats down")
	msg1 := &fakeMessage{data: encodeReq(t, 21, 1, json.RawMessage(`{"parameterset_id": 5, "artifact_mode": "both"}`))}
	runOne(t, e, msg1)
	if msg1.acks != 0 {
		t.Fatalf("first delivery acks = %d, want 0 (unacked)", msg1.acks)
	}
	m, ok, _ := workspace.ReadMarker(attemptDir(e.root, 21, 1))
	if !ok || m.Outcome != workspace.OutcomeSuccess || m.Mode != generator.ArtifactModeBoth || m.Digest != "sha256:verified" || len(m.ConfigMap) != 1 {
		t.Fatalf("both-mode success marker must carry digest and file bytes: %+v", m)
	}

	// Redelivery: republish the identical image reference and file data
	// without rebuilding.
	e.pub.err = nil
	msg2 := &fakeMessage{data: encodeReq(t, 21, 1, json.RawMessage(`{"parameterset_id": 5, "artifact_mode": "both"}`))}
	runOne(t, e, msg2)
	if msg2.acks != 1 {
		t.Fatalf("redelivery acks = %d, want 1", msg2.acks)
	}
	if e.solveCalls != 1 {
		t.Fatalf("redelivery must not rebuild a successfully pushed image (solve=%d)", e.solveCalls)
	}
	if e.gen.calls != 1 || e.reg.calls != 2 {
		t.Fatalf("redelivery must not regenerate or re-resolve: gen=%d reg=%d", e.gen.calls, e.reg.calls)
	}
	replayed := e.pub.records()[0].data
	if string(replayed) != string(first) {
		t.Fatalf("replayed ready differs from the first outcome:\nfirst=%s\nreplay=%s", first, replayed)
	}
	attempt, image, cm := decodeReadyFull(t, replayed)
	if attempt != 1 || image != imageref.DigestRef(testRepo, "sha256:verified") {
		t.Fatalf("replayed ready image = %q (attempt %d)", image, attempt)
	}
	if len(cm) != 1 || cm["scenario.json"] != mapFilesFor(21)["scenario.json"] {
		t.Fatalf("replayed ready configmap = %v", cm)
	}
}

// TestBothModeTagRecoveryWithoutMapRejects proves the non-recoverable
// mismatch: a recovered digest is never paired with missing map files, and a
// successfully pushed image is never rebuilt to work around the loss. The
// outcome is the confirmed empty-image recovery, not a partial success.
func TestBothModeTagRecoveryWithoutMapRejects(t *testing.T) {
	e := bothModeEnv(t, 21)
	// The tag exists in the registry (marker lost after push), but the
	// attempt workspace carries no map data.
	e.reg.verify = func(ctx context.Context, tag, repo, uid string, sid, attempt int) (string, error) {
		return "sha256:recovered", nil
	}
	msg := &fakeMessage{data: encodeReq(t, 21, 1, json.RawMessage(`{"parameterset_id": 5, "artifact_mode": "both"}`))}
	runOne(t, e, msg)
	if msg.acks != 1 {
		t.Fatalf("acks = %d, want 1", msg.acks)
	}
	if e.gen.calls != 0 || e.solveCalls != 0 {
		t.Fatalf("no generation or rebuild may run on a rejected mismatch: gen=%d solve=%d", e.gen.calls, e.solveCalls)
	}
	if e.pub.count() != 1 {
		t.Fatalf("pubs = %d, want 1 (empty ready)", e.pub.count())
	}
	_, image, cm := decodeReadyFull(t, e.pub.records()[0].data)
	if image != "" || len(cm) != 0 {
		t.Fatalf("rejected mismatch must not emit a partial success: image=%q map=%v", image, cm)
	}
	// The terminal empty-failure consumes the attempt workspace (the marker
	// was durable until the confirmed ack); the observable outcome is the
	// empty ready with neither artifact.
	if dirExists(e.root, 21, 1) {
		t.Fatal("attempt dir must be removed after the terminal empty outcome")
	}
}

// TestBothModeTagRecoveryWithMapCompletes proves the recoverable marker-loss
// path: the recovered digest is paired with the workspace map bytes from the
// same generation and published without regeneration or rebuild.
func TestBothModeTagRecoveryWithMapCompletes(t *testing.T) {
	e := bothModeEnv(t, 21)
	dir := attemptDir(e.root, 21, 1)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := writeMapFilesErr(dir, map[string]string{"scenario.json": mapFilesFor(21)["scenario.json"]}); err != nil {
		t.Fatal(err)
	}
	e.reg.verify = func(ctx context.Context, tag, repo, uid string, sid, attempt int) (string, error) {
		return "sha256:recovered", nil
	}
	msg := &fakeMessage{data: encodeReq(t, 21, 1, json.RawMessage(`{"parameterset_id": 5, "artifact_mode": "both"}`))}
	runOne(t, e, msg)
	if msg.acks != 1 {
		t.Fatalf("acks = %d, want 1", msg.acks)
	}
	if e.gen.calls != 0 || e.solveCalls != 0 {
		t.Fatalf("tag recovery must not regenerate or rebuild: gen=%d solve=%d", e.gen.calls, e.solveCalls)
	}
	if e.pub.count() != 1 {
		t.Fatalf("pubs = %d, want 1", e.pub.count())
	}
	_, image, cm := decodeReadyFull(t, e.pub.records()[0].data)
	if image != imageref.DigestRef(testRepo, "sha256:recovered") {
		t.Fatalf("recovered ready image = %q", image)
	}
	if len(cm) != 1 || cm["scenario.json"] != mapFilesFor(21)["scenario.json"] {
		t.Fatalf("recovered ready configmap = %v", cm)
	}
}

// TestBothModeTagRecoveryMismatchedScenarioRejects proves a changed map file
// (scenario.json for a different scenario) is rejected rather than paired
// with the recovered digest.
func TestBothModeTagRecoveryMismatchedScenarioRejects(t *testing.T) {
	e := bothModeEnv(t, 21)
	dir := attemptDir(e.root, 21, 1)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := writeMapFilesErr(dir, map[string]string{"scenario.json": mapFilesFor(999)["scenario.json"]}); err != nil {
		t.Fatal(err)
	}
	e.reg.verify = func(ctx context.Context, tag, repo, uid string, sid, attempt int) (string, error) {
		return "sha256:recovered", nil
	}
	msg := &fakeMessage{data: encodeReq(t, 21, 1, json.RawMessage(`{"parameterset_id": 5, "artifact_mode": "both"}`))}
	runOne(t, e, msg)
	if msg.acks != 1 {
		t.Fatalf("acks = %d, want 1", msg.acks)
	}
	_, image, cm := decodeReadyFull(t, e.pub.records()[0].data)
	if image != "" || len(cm) != 0 {
		t.Fatalf("mismatched map must be rejected without a partial success: image=%q map=%v", image, cm)
	}
	if dirExists(e.root, 21, 1) {
		t.Fatal("attempt dir must be removed after the terminal empty outcome")
	}
}

// TestReadyEnvelopeLimitRejectsOversizeBeforeMarker proves the serialized
// ready envelope ceiling is enforced before the durable outcome is written:
// an outcome that cannot fit under the effective limit (a lower broker limit
// wins) is rejected with the empty-failure outcome — no partial success, no
// mode switch.
func TestReadyEnvelopeLimitRejectsOversizeBeforeMarker(t *testing.T) {
	e := mapOnlyEnv(t, 21)
	// A lower broker limit: the serialized ready (with its ~200-byte map)
	// must exceed it.
	e.limit = 128
	msg := &fakeMessage{data: encodeReq(t, 21, 1, json.RawMessage(`{"parameterset_id": 5, "artifact_mode": "configmap"}`))}
	runOne(t, e, msg)
	if msg.acks != 1 {
		t.Fatalf("acks = %d, want 1", msg.acks)
	}
	if e.pub.count() != 1 {
		t.Fatalf("pubs = %d, want 1 (empty ready)", e.pub.count())
	}
	_, image, cm := decodeReadyFull(t, e.pub.records()[0].data)
	if image != "" || len(cm) != 0 {
		t.Fatalf("oversize outcome must not be published with artifacts: image=%q map=%v", image, cm)
	}
	if dirExists(e.root, 21, 1) {
		t.Fatal("attempt dir must be removed after the terminal empty outcome")
	}
}

// TestRetainedMapMarkerModeMismatchDiscarded proves a retained marker whose
// recorded mode conflicts with the redelivered request is discarded, and the
// attempt regenerates under the requested mode.
func TestRetainedMapMarkerModeMismatchDiscarded(t *testing.T) {
	e := newEnv(t) // image-mode generator
	dir := attemptDir(e.root, 21, 1)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	marker := workspace.Marker{
		Outcome: workspace.OutcomeSuccess, ScenarioID: 21, Attempt: 1,
		ReadySubject: readySubject(21), ExperimentUID: testUID,
		Mode:      generator.ArtifactModeConfigMap,
		ConfigMap: map[string]string{"main.py": "x", "scenario.json": `{"scenario_id":21}`},
	}
	if err := workspace.WriteMarker(dir, marker); err != nil {
		t.Fatal(err)
	}
	e.reg.verify = twoStepVerify("sha256:verified")
	e.gen.genFn = func(ctx context.Context, in generator.GenerationInput) (string, error) {
		return generator.ArtifactModeImage, nil
	}
	// The request resolves to image mode; the retained configmap marker must
	// be discarded, not reused.
	msg := &fakeMessage{data: encodeReq(t, 21, 1, json.RawMessage(`{"parameterset_id": 5}`))}
	runOne(t, e, msg)
	if msg.acks != 1 {
		t.Fatalf("acks = %d, want 1", msg.acks)
	}
	if e.solveCalls != 1 {
		t.Fatalf("mismatched marker must force regeneration (solve=%d)", e.solveCalls)
	}
	_, image, cm := decodeReadyFull(t, e.pub.records()[0].data)
	if image != imageref.DigestRef(testRepo, "sha256:verified") || len(cm) != 0 {
		t.Fatalf("regenerated image ready = image %q map %v", image, cm)
	}
}

// TestRetainedMapMarkerReusesExactBytes pins the replay contract for a
// map-only success marker: the republished ready carries exactly the marker's
// file bytes (byte-for-byte), with an empty container image.
func TestRetainedMapMarkerReusesExactBytes(t *testing.T) {
	e := newEnv(t)
	e.gen.mode = generator.ArtifactModeConfigMap
	dir := attemptDir(e.root, 21, 1)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	files := mapFilesFor(21)
	marker := workspace.Marker{
		Outcome: workspace.OutcomeSuccess, ScenarioID: 21, Attempt: 1,
		ReadySubject: readySubject(21), ExperimentUID: testUID,
		Mode: generator.ArtifactModeConfigMap, ConfigMap: files,
	}
	if err := workspace.WriteMarker(dir, marker); err != nil {
		t.Fatal(err)
	}
	msg := &fakeMessage{data: encodeReq(t, 21, 1, json.RawMessage(`{"parameterset_id": 5, "artifact_mode": "configmap"}`))}
	runOne(t, e, msg)
	if msg.acks != 1 {
		t.Fatalf("acks = %d, want 1", msg.acks)
	}
	if e.gen.calls != 0 || e.reg.calls != 0 || e.solveCalls != 0 {
		t.Fatalf("retained marker must short-circuit all work: gen=%d reg=%d solve=%d", e.gen.calls, e.reg.calls, e.solveCalls)
	}
	if e.pub.count() != 1 {
		t.Fatalf("pubs = %d, want 1", e.pub.count())
	}
	_, image, cm := decodeReadyFull(t, e.pub.records()[0].data)
	if image != "" {
		t.Fatalf("retained map-only marker ready image = %q, want empty", image)
	}
	for name, data := range files {
		if cm[name] != data {
			t.Fatalf("retained marker republish changed file %q", name)
		}
	}
}

// --- tests: GLM review findings (transient limit lookup + envelope boundary) ---

// TestStreamLimitLookupErrorLeavesUnackedNoMarker pins Finding 1 on the fresh
// path: a transient StreamMaxMsgSize lookup failure during first publication
// must leave the request unacknowledged for redelivery with no marker written
// and no terminal outcome — and the subsequent successful retry must
// republish the exact outcome (byte-for-byte identical ready).
func TestStreamLimitLookupErrorLeavesUnackedNoMarker(t *testing.T) {
	// Baseline: the first outcome for this attempt with a working lookup.
	base := mapOnlyEnv(t, 21)
	runOne(t, base, &fakeMessage{data: encodeReq(t, 21, 1, json.RawMessage(`{"parameterset_id": 5, "artifact_mode": "configmap"}`))})
	first := base.pub.records()[0].data

	// Failure env: the stream-limit lookup fails transiently at publication.
	e := mapOnlyEnv(t, 21)
	e.limitErr = errors.New("jetstream stream info unavailable")
	msg1 := &fakeMessage{data: encodeReq(t, 21, 1, json.RawMessage(`{"parameterset_id": 5, "artifact_mode": "configmap"}`))}
	runOne(t, e, msg1)
	if msg1.acks != 0 {
		t.Fatalf("first delivery acks = %d, want 0 (transient lookup failure must stay unacked)", msg1.acks)
	}
	if _, ok, _ := workspace.ReadMarker(attemptDir(e.root, 21, 1)); ok {
		t.Fatal("no durable outcome may be written on a transient limit-lookup failure")
	}
	if e.pub.count() != 0 {
		t.Fatalf("no ready may be published on a transient limit-lookup failure (pubs=%d)", e.pub.count())
	}
	if e.solveCalls != 0 || e.reg.calls != 0 {
		t.Fatalf("no build or registry work on the map-only lookup failure: solve=%d reg=%d", e.solveCalls, e.reg.calls)
	}

	// The lookup recovers: the successful retry preserves the exact outcome.
	e.limitErr = nil
	msg2 := &fakeMessage{data: encodeReq(t, 21, 1, json.RawMessage(`{"parameterset_id": 5, "artifact_mode": "configmap"}`))}
	runOne(t, e, msg2)
	if msg2.acks != 1 {
		t.Fatalf("retry acks = %d, want 1", msg2.acks)
	}
	if e.pub.count() != 1 {
		t.Fatalf("retry pubs = %d, want 1", e.pub.count())
	}
	replayed := e.pub.records()[0].data
	if string(replayed) != string(first) {
		t.Fatalf("successful retry must preserve the exact outcome:\nfirst=%s\nretry=%s", first, replayed)
	}
	if dirExists(e.root, 21, 1) {
		t.Fatal("attempt dir must be removed after the terminal retry ack")
	}
}

// TestStreamLimitLookupErrorRetainedMarkerIntact pins Finding 1 on the reuse
// path: a transient StreamMaxMsgSize lookup failure while republishing a
// retained success marker must leave the marker intact (not replaced by an
// empty-failure marker) and the request unacknowledged; the recovered
// redelivery republishes the exact retained ready.
func TestStreamLimitLookupErrorRetainedMarkerIntact(t *testing.T) {
	seed := func(e *env) {
		dir := attemptDir(e.root, 21, 1)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		files := mapFilesFor(21)
		marker := workspace.Marker{
			Outcome: workspace.OutcomeSuccess, ScenarioID: 21, Attempt: 1,
			ReadySubject: readySubject(21), ExperimentUID: testUID,
			Mode: generator.ArtifactModeConfigMap, ConfigMap: files,
		}
		if err := workspace.WriteMarker(dir, marker); err != nil {
			t.Fatal(err)
		}
	}

	// Baseline republish of the retained marker.
	base := newEnv(t)
	base.gen.mode = generator.ArtifactModeConfigMap
	seed(base)
	runOne(t, base, &fakeMessage{data: encodeReq(t, 21, 1, json.RawMessage(`{"parameterset_id": 5, "artifact_mode": "configmap"}`))})
	first := base.pub.records()[0].data

	// Failure env: lookup fails while reusing the retained marker.
	e := newEnv(t)
	e.gen.mode = generator.ArtifactModeConfigMap
	seed(e)
	e.limitErr = errors.New("jetstream stream info unavailable")
	msg1 := &fakeMessage{data: encodeReq(t, 21, 1, json.RawMessage(`{"parameterset_id": 5, "artifact_mode": "configmap"}`))}
	runOne(t, e, msg1)
	if msg1.acks != 0 {
		t.Fatalf("first delivery acks = %d, want 0 (transient lookup failure must stay unacked)", msg1.acks)
	}
	if e.pub.count() != 0 {
		t.Fatalf("no ready may be published on a transient limit-lookup failure (pubs=%d)", e.pub.count())
	}
	// The retained success marker must be intact: not replaced, bytes exact.
	m, ok, _ := workspace.ReadMarker(attemptDir(e.root, 21, 1))
	if !ok {
		t.Fatal("retained marker must survive a transient limit-lookup failure")
	}
	if m.Outcome != workspace.OutcomeSuccess || m.Mode != generator.ArtifactModeConfigMap || len(m.ConfigMap) != 2 {
		t.Fatalf("retained marker altered by transient lookup failure: %+v", m)
	}
	for name, data := range mapFilesFor(21) {
		if m.ConfigMap[name] != data {
			t.Fatalf("retained marker file %q changed", name)
		}
	}
	if !dirExists(e.root, 21, 1) {
		t.Fatal("attempt workspace must survive a transient limit-lookup failure")
	}

	// The lookup recovers: republish the exact retained ready.
	e.limitErr = nil
	msg2 := &fakeMessage{data: encodeReq(t, 21, 1, json.RawMessage(`{"parameterset_id": 5, "artifact_mode": "configmap"}`))}
	runOne(t, e, msg2)
	if msg2.acks != 1 {
		t.Fatalf("redelivery acks = %d, want 1", msg2.acks)
	}
	if e.pub.count() != 1 {
		t.Fatalf("redelivery pubs = %d, want 1", e.pub.count())
	}
	replayed := e.pub.records()[0].data
	if string(replayed) != string(first) {
		t.Fatalf("redelivery must republish the exact retained ready:\nfirst=%s\nreplay=%s", first, replayed)
	}
	if e.gen.calls != 0 || e.solveCalls != 0 || e.reg.calls != 0 {
		t.Fatalf("reuse must not regenerate, build, or resolve: gen=%d solve=%d reg=%d", e.gen.calls, e.solveCalls, e.reg.calls)
	}
	if dirExists(e.root, 21, 1) {
		t.Fatal("attempt dir must be removed after the terminal redelivery ack")
	}
}

// sizedMapEnv returns a map-only env whose fake generator writes scenario.json
// (for the scenario) plus pad.py of exactly plain plain-text bytes ('a') and
// quotes JSON-quote bytes (each serialized as a two-byte \" escape), so the
// serialized ready size is controlled byte-for-byte while the decoded map
// stays within the independent 512 KiB decoded ceiling.
func sizedMapEnv(t *testing.T, scenarioID, plain, quotes int) *env {
	t.Helper()
	e := newEnv(t)
	e.gen.mode = generator.ArtifactModeConfigMap
	scenario := fmt.Sprintf(`{"scenario_id":%d}`, scenarioID)
	pad := strings.Repeat("a", plain) + strings.Repeat(`"`, quotes)
	e.gen.genFn = func(ctx context.Context, in generator.GenerationInput) (string, error) {
		dir := filepath.Join(in.Workspace, "configmap")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return "", err
		}
		if err := os.WriteFile(filepath.Join(dir, "scenario.json"), []byte(scenario), 0o644); err != nil {
			return "", err
		}
		if err := os.WriteFile(filepath.Join(dir, "pad.py"), []byte(pad), 0o644); err != nil {
			return "", err
		}
		return generator.ArtifactModeConfigMap, nil
	}
	return e
}

// envelopeScaffolding returns the serialized-ready size for the fixed map
// (pad.py empty, scenario.json carrying the scenario content for scenarioID):
// the JSON scaffolding plus the escaped scenario content. Every pad byte adds
// exactly one serialized byte (plain) or two (a JSON quote), so the serialized
// ready size is scaffold + plain + 2*quotes.
func envelopeScaffolding(t *testing.T, scenarioID int) int {
	t.Helper()
	scenario := fmt.Sprintf(`{"scenario_id":%d}`, scenarioID)
	data, err := wire.EncodeReady(1, "", map[string]string{"pad.py": "", "scenario.json": scenario})
	if err != nil {
		t.Fatal(err)
	}
	return len(data)
}

// TestReadyEnvelopeExactLimitAccepted pins the inclusive boundary of the
// canonical serialized-ready envelope ceiling (Finding 2): a ready of exactly
// 1,048,576 bytes is durably accepted and published.
func TestReadyEnvelopeExactLimitAccepted(t *testing.T) {
	// The decoded ceiling (524,288) bounds the raw map, so reaching the
	// serialized envelope ceiling (1,048,576) needs JSON-escaped content
	// (each quote serializes as two bytes). Fill the decoded ceiling with
	// pad content and tune the quote count so the serialized ready is
	// exactly the canonical limit.
	limit := wire.ReadyEnvelopeLimitCanonical
	scaffold := envelopeScaffolding(t, 21)
	// raw pad content fills the decoded ceiling (inclusive) minus the fixed
	// names and the scenario content.
	scenarioLen := len(`{"scenario_id":21}`)
	raw := wire.MaxConfigMapDecodedBytes - len("pad.py") - len("scenario.json") - scenarioLen
	quotes := limit - scaffold - raw
	if quotes < 0 || quotes > raw {
		t.Fatalf("internal: computed quote count %d outside [0, %d]", quotes, raw)
	}
	e := sizedMapEnv(t, 21, raw-quotes, quotes)
	msg := &fakeMessage{data: encodeReq(t, 21, 1, json.RawMessage(`{"parameterset_id": 5, "artifact_mode": "configmap"}`))}
	runOne(t, e, msg)
	if msg.acks != 1 {
		t.Fatalf("acks = %d, want 1 (ready exactly at the limit must be accepted)", msg.acks)
	}
	if e.pub.count() != 1 {
		t.Fatalf("pubs = %d, want 1", e.pub.count())
	}
	ready := e.pub.records()[0].data
	if len(ready) != limit {
		t.Fatalf("published ready is %d bytes, want exactly %d (the inclusive ceiling)", len(ready), limit)
	}
	_, image, cm := decodeReadyFull(t, ready)
	if image != "" || len(cm) != 2 {
		t.Fatalf("boundary ready = image %q map %v; want empty image and the two map files", image, cm)
	}
	if dirExists(e.root, 21, 1) {
		t.Fatal("attempt dir must be removed after the terminal ack")
	}
}

// TestReadyEnvelopeOneByteOverLimitRejected pins the other side of the
// inclusive boundary (Finding 2): one byte over the canonical ceiling is
// rejected before the durable marker with the empty-failure outcome,
// size-only diagnostics, no artifacts, and no automatic mode switch.
func TestReadyEnvelopeOneByteOverLimitRejected(t *testing.T) {
	// One more quote than the exactly-at-limit case: the serialized ready
	// is one byte over the canonical ceiling (the decoded map is unchanged
	// and still within its own inclusive ceiling).
	limit := wire.ReadyEnvelopeLimitCanonical
	scaffold := envelopeScaffolding(t, 21)
	scenarioLen := len(`{"scenario_id":21}`)
	raw := wire.MaxConfigMapDecodedBytes - len("pad.py") - len("scenario.json") - scenarioLen
	quotes := limit - scaffold - raw + 1
	if quotes < 0 || quotes > raw {
		t.Fatalf("internal: computed quote count %d outside [0, %d]", quotes, raw)
	}
	e := sizedMapEnv(t, 21, raw-quotes, quotes)
	msg := &fakeMessage{data: encodeReq(t, 21, 1, json.RawMessage(`{"parameterset_id": 5, "artifact_mode": "configmap"}`))}
	runOne(t, e, msg)
	if msg.acks != 1 {
		t.Fatalf("acks = %d, want 1 (terminal empty outcome)", msg.acks)
	}
	if e.pub.count() != 1 {
		t.Fatalf("pubs = %d, want 1 (empty ready)", e.pub.count())
	}
	ready := e.pub.records()[0].data
	if len(ready) > limit {
		t.Fatalf("empty ready is %d bytes, must fit under the limit", len(ready))
	}
	_, image, cm := decodeReadyFull(t, ready)
	if image != "" || len(cm) != 0 {
		t.Fatalf("one byte over must publish no artifacts: image=%q map=%v", image, cm)
	}
	// No automatic mode switch: no image generation, build, or lookup.
	if e.gen.calls != 1 || e.solveCalls != 0 || e.reg.calls != 0 {
		t.Fatalf("no mode switch on oversize rejection: gen=%d solve=%d reg=%d", e.gen.calls, e.solveCalls, e.reg.calls)
	}
	if dirExists(e.root, 21, 1) {
		t.Fatal("attempt dir must be removed after the terminal empty outcome")
	}
}

// TestReadyEnvelopeBrokerLimitBoundary pins the inclusive boundary against a
// lower broker limit (Finding 2, lower-limit leg): exactly the broker limit is
// accepted; one byte over is rejected before the durable marker.
func TestReadyEnvelopeBrokerLimitBoundary(t *testing.T) {
	broker := int32(4096) // a lower broker limit wins against the canonical ceiling
	scaffold := envelopeScaffolding(t, 21)
	// All plain content (no escaping): serialized == scaffold + plain.
	plainAt := int(broker) - scaffold
	if plainAt <= 0 {
		t.Fatalf("internal: computed plain length %d must be positive", plainAt)
	}

	t.Run("exactly_broker_limit_accepted", func(t *testing.T) {
		e := sizedMapEnv(t, 21, plainAt, 0)
		e.limit = broker
		msg := &fakeMessage{data: encodeReq(t, 21, 1, json.RawMessage(`{"parameterset_id": 5, "artifact_mode": "configmap"}`))}
		runOne(t, e, msg)
		if msg.acks != 1 {
			t.Fatalf("acks = %d, want 1 (ready exactly at the broker limit must be accepted)", msg.acks)
		}
		if e.pub.count() != 1 {
			t.Fatalf("pubs = %d, want 1", e.pub.count())
		}
		ready := e.pub.records()[0].data
		if len(ready) != int(broker) {
			t.Fatalf("published ready is %d bytes, want exactly %d (the lower broker limit)", len(ready), broker)
		}
	})

	t.Run("one_byte_over_broker_limit_rejected", func(t *testing.T) {
		e := sizedMapEnv(t, 21, plainAt+1, 0)
		e.limit = broker
		msg := &fakeMessage{data: encodeReq(t, 21, 1, json.RawMessage(`{"parameterset_id": 5, "artifact_mode": "configmap"}`))}
		runOne(t, e, msg)
		if msg.acks != 1 {
			t.Fatalf("acks = %d, want 1 (terminal empty outcome)", msg.acks)
		}
		ready := e.pub.records()[0].data
		_, image, cm := decodeReadyFull(t, ready)
		if image != "" || len(cm) != 0 {
			t.Fatalf("one byte over the broker limit must publish no artifacts: image=%q map=%v", image, cm)
		}
		if len(ready) > int(broker) {
			t.Fatalf("empty ready is %d bytes, must fit under the broker limit", len(ready))
		}
	})
}
