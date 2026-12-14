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

package ready

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	experimentalpha4 "github.com/D4NS3U/cbse/experiment-operator/api/alpha4"
	"github.com/D4NS3U/cbse/scenario-manager/internal/communication"
)

const (
	testRepo   = "registry.example.com/proj/runner"
	testDigest = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	testImage  = "registry.example.com/proj/runner@sha256:" + testDigest
	testBase   = "registry.example.com/base/runner@sha256:" + testDigest
)

// legacyRecipe is the pre-mode persisted recipe locator (no artifact_mode):
// the ready workflow resolves it to the image default.
const legacyRecipe = `{"parameterset_id":5}`

func testScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := experimentalpha4.AddToScheme(s); err != nil {
		t.Fatalf("add alpha4 to scheme: %v", err)
	}
	if err := corev1.AddToScheme(s); err != nil {
		t.Fatalf("add core/v1 to scheme: %v", err)
	}
	return s
}

func inProgressExperiment(namespace, name, repo string) *experimentalpha4.SimulationExperiment {
	return &experimentalpha4.SimulationExperiment{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, UID: types.UID("uid-1")},
		Spec: experimentalpha4.SimulationExperimentSpec{
			Translator: experimentalpha4.TranslatorSpec{
				Image:      "registry.example.com/trans:v1",
				Repository: repo,
				BaseImage:  testBase,
			},
		},
		Status: experimentalpha4.SimulationExperimentStatus{Phase: "InProgress"},
	}
}

// fakeDB is a minimal persistence.DB for the ready workflow. ExecContext
// backs the guarded transitions; QueryRowContext (the LoadScenarioRecipeInfo
// read) is served by a database/sql driver connection whose DSN is the
// persisted recipe_info JSON. A DSN of scenarioMissingDSN simulates an absent
// scenario row (sql.ErrNoRows).
type fakeDB struct {
	rowsAffected int64
	err          error
	called       bool
	lastQuery    string
	dsn          *sql.DB // serves one recipe_info row per QueryRow call
}

// scenarioMissingDSN is the driver name sentinel for an absent scenario row.
const scenarioMissingDSN = "NO-SCENARIO-ROW"

func newFakeDB(rowsAffected int64, recipeInfo string) *fakeDB {
	f := &fakeDB{rowsAffected: rowsAffected}
	if recipeInfo == "" {
		recipeInfo = legacyRecipe
	}
	name := recipeInfo
	if recipeInfo == "MISSING" {
		name = scenarioMissingDSN
	}
	dsn, err := sql.Open("readyfakedriver", name)
	if err != nil {
		panic(err)
	}
	f.dsn = dsn
	return f
}

func (f *fakeDB) ExecContext(ctx context.Context, query string, args ...interface{}) (sql.Result, error) {
	f.called = true
	f.lastQuery = query
	if f.err != nil {
		return nil, f.err
	}
	return fakeResult{rows: f.rowsAffected}, nil
}

func (f *fakeDB) QueryRowContext(ctx context.Context, query string, args ...interface{}) *sql.Row {
	return f.dsn.QueryRow("SELECT 1")
}

func (f *fakeDB) QueryContext(ctx context.Context, query string, args ...interface{}) (*sql.Rows, error) {
	return nil, nil
}

// readyfakedriver serves one row whose single column holds the recipe_info
// payload encoded in the DSN.
type readyFakeDriver struct{}

func (readyFakeDriver) Open(name string) (driver.Conn, error) {
	conn := readyFakeConn{}
	if name == scenarioMissingDSN {
		conn.noRows = true
	} else {
		conn.payload = name
	}
	return conn, nil
}

type readyFakeConn struct {
	payload string
	noRows  bool
}

func (c readyFakeConn) Prepare(query string) (driver.Stmt, error) { return readyFakeStmt{}, nil }
func (c readyFakeConn) Close() error                              { return nil }
func (c readyFakeConn) Begin() (driver.Tx, error)                 { return nil, errors.New("no tx") }

// QueryContext implements driver.QueryerContext so the driver never goes
// through Prepare for the recipe_info read.
func (c readyFakeConn) QueryContext(_ context.Context, _ string, _ []driver.NamedValue) (driver.Rows, error) {
	if c.noRows {
		return nil, sql.ErrNoRows
	}
	return &readyFakeRows{value: c.payload}, nil
}

func (c readyFakeConn) CheckNamedValue(*driver.NamedValue) error { return nil }

// readyFakeStmt is the never-used prepared statement stub the fake driver
// returns from Prepare.
type readyFakeStmt struct{}

func (readyFakeStmt) Close() error  { return nil }
func (readyFakeStmt) NumInput() int { return -1 }
func (readyFakeStmt) Exec([]driver.Value) (driver.Result, error) {
	return nil, errors.New("no exec")
}
func (readyFakeStmt) Query([]driver.Value) (driver.Rows, error) {
	return nil, errors.New("no query")
}

type readyFakeRows struct {
	value string
	done  bool
}

func (r *readyFakeRows) Columns() []string { return []string{"recipe_info"} }
func (r *readyFakeRows) Close() error      { return nil }
func (r *readyFakeRows) Next(dest []driver.Value) error {
	if r.done {
		return io.EOF
	}
	r.done = true
	dest[0] = r.value
	return nil
}

func init() { sql.Register("readyfakedriver", readyFakeDriver{}) }

type fakeResult struct{ rows int64 }

func (r fakeResult) LastInsertId() (int64, error) { return 0, nil }
func (r fakeResult) RowsAffected() (int64, error) { return r.rows, nil }

func fakeK8s(t *testing.T, objs ...client.Object) client.Client {
	t.Helper()
	return fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(objs...).Build()
}

func readyMsg(namespace, project string, scenarioID, attempt int, image string) communication.TranslatorReadyMessage {
	return communication.TranslatorReadyMessage{
		ProjectNamespace:   namespace,
		ProjectName:        project,
		ScenarioID:         scenarioID,
		TranslationAttempt: attempt,
		ContainerImage:     image,
	}
}

func readyMsgWithConfigMap(namespace, project string, scenarioID, attempt int, image string, cm map[string]string) communication.TranslatorReadyMessage {
	m := readyMsg(namespace, project, scenarioID, attempt, image)
	m.ConfigMap = cm
	return m
}

func TestHandleImageMatchAdvancesStartingRunners(t *testing.T) {
	exp := inProgressExperiment("ns", "proj", testRepo)
	k8s := fakeK8s(t, exp)
	db := newFakeDB(1, legacyRecipe)
	h := NewHandler(k8s, db, 3)

	res := h.Handle(context.Background(), readyMsg("ns", "proj", 7, 1, testImage))
	if res.Status != communication.TranslatorReadyHandled {
		t.Fatalf("status = %q; want Handled", res.Status)
	}
	if !db.called {
		t.Fatal("expected MarkScenarioStartingRunners DB call")
	}
	if !strings.Contains(db.lastQuery, "StartingRunners") && !strings.Contains(db.lastQuery, "starting") {
		// The query sets state to the StartingRunners constant via a placeholder;
		// just confirm a guarded UPDATE was issued.
		if !strings.Contains(db.lastQuery, "UPDATE") {
			t.Fatalf("lastQuery = %q; want an UPDATE", db.lastQuery)
		}
	}
}

// TestHandleLegacyRecipeDefaultsToImage pins the image-only compatibility:
// a persisted recipe_info without artifact_mode is treated as the image
// default — an image digest in the generated repository is accepted with SQL
// NULL configmap, and a configmap for a legacy recipe is poison.
func TestHandleLegacyRecipeDefaultsToImage(t *testing.T) {
	exp := inProgressExperiment("ns", "proj", testRepo)
	k8s := fakeK8s(t, exp)
	db := newFakeDB(1, legacyRecipe)
	h := NewHandler(k8s, db, 3)

	if res := h.Handle(context.Background(), readyMsg("ns", "proj", 7, 1, testImage)); res.Status != communication.TranslatorReadyHandled {
		t.Fatalf("legacy image ready: status = %q; want Handled", res.Status)
	}
	if !db.called {
		t.Fatal("legacy image ready must persist")
	}

	// A configmap for a legacy (image-default) recipe is poison: no mutation.
	db2 := newFakeDB(1, legacyRecipe)
	h2 := NewHandler(k8s, db2, 3)
	res := h2.Handle(context.Background(), readyMsgWithConfigMap("ns", "proj", 7, 1, "", map[string]string{"a.txt": "x"}))
	if res.Status != communication.TranslatorReadyHandled || db2.called {
		t.Fatalf("legacy configmap-for-image: status=%q called=%v; want Handled with no mutation", res.Status, db2.called)
	}
}

func TestHandleImageStaleAttemptIsPoison(t *testing.T) {
	exp := inProgressExperiment("ns", "proj", testRepo)
	k8s := fakeK8s(t, exp)
	db := newFakeDB(0, legacyRecipe) // guarded transition matched no row
	h := NewHandler(k8s, db, 3)

	res := h.Handle(context.Background(), readyMsg("ns", "proj", 7, 1, testImage))
	if res.Status != communication.TranslatorReadyHandled {
		t.Fatalf("status = %q; want Handled (stale poison)", res.Status)
	}
	if res.Reason == "" || !strings.Contains(res.Reason, "stale") {
		t.Fatalf("reason = %q; want stale", res.Reason)
	}
}

func TestHandleImageRepositoryMismatchIsPoison(t *testing.T) {
	exp := inProgressExperiment("ns", "proj", "registry.example.com/other/runner")
	k8s := fakeK8s(t, exp)
	db := newFakeDB(1, legacyRecipe)
	h := NewHandler(k8s, db, 3)

	res := h.Handle(context.Background(), readyMsg("ns", "proj", 7, 1, testImage))
	if res.Status != communication.TranslatorReadyHandled {
		t.Fatalf("status = %q; want Handled (poison)", res.Status)
	}
	if db.called {
		t.Fatal("repository mismatch must not persist or create a Job")
	}
}

func TestHandleImageInvalidDigestIsPoison(t *testing.T) {
	exp := inProgressExperiment("ns", "proj", testRepo)
	k8s := fakeK8s(t, exp)
	db := newFakeDB(1, legacyRecipe)
	h := NewHandler(k8s, db, 3)

	res := h.Handle(context.Background(), readyMsg("ns", "proj", 7, 1, "registry.example.com/proj/runner:v1"))
	if res.Status != communication.TranslatorReadyHandled {
		t.Fatalf("status = %q; want Handled (invalid digest poison)", res.Status)
	}
	if db.called {
		t.Fatal("invalid digest must not persist")
	}
}

// TestHandleConfigMapReadyResolvesBaseDigest pins the map-only ready: the
// accepted effective image is the exact experiment base digest, the
// generated-repository check does not apply (the returned container_image is
// irrelevant/absent), and the validated file data is persisted atomically.
func TestHandleConfigMapReadyResolvesBaseDigest(t *testing.T) {
	exp := inProgressExperiment("ns", "proj", testRepo)
	k8s := fakeK8s(t, exp)
	db := newFakeDB(1, `{"parameterset_id":5,"artifact_mode":"configmap"}`)
	h := NewHandler(k8s, db, 3)

	res := h.Handle(context.Background(), readyMsgWithConfigMap("ns", "proj", 7, 1, "", map[string]string{"run.sh": "#!/bin/sh\necho run"}))
	if res.Status != communication.TranslatorReadyHandled {
		t.Fatalf("status = %q; want Handled (base digest resolved)", res.Status)
	}
	if !db.called {
		t.Fatal("map-only ready must persist")
	}
}

// TestHandleConfigMapReadyMissingDataIsPoison: a configmap recipe with no
// file data is not a valid map-only ready; the attempt is consumed through
// the existing recovery path.
func TestHandleConfigMapReadyMissingDataIsPoison(t *testing.T) {
	exp := inProgressExperiment("ns", "proj", testRepo)
	k8s := fakeK8s(t, exp)
	db := newFakeDB(1, `{"parameterset_id":5,"artifact_mode":"configmap"}`)
	h := NewHandler(k8s, db, 3)

	res := h.Handle(context.Background(), readyMsg("ns", "proj", 7, 1, ""))
	if res.Status != communication.TranslatorReadyHandled {
		t.Fatalf("status = %q; want Handled", res.Status)
	}
	if !strings.Contains(res.Reason, "consumed") {
		t.Fatalf("reason = %q; want the attempt-consuming recovery", res.Reason)
	}
}

// TestHandleConfigMapReadyUnsafeKeyIsPoison: a non-UTF8, path-containing, or
// traversal filename is permanent poison with no database mutation.
func TestHandleConfigMapReadyUnsafeKeyIsPoison(t *testing.T) {
	exp := inProgressExperiment("ns", "proj", testRepo)
	k8s := fakeK8s(t, exp)

	unsafe := []map[string]string{
		{"a/b.txt": "x"},
		{"..": "x"},
		{".": "x"},
		{"bad\xff": "x"},
		{"a\x00b": "x"},
		{"a\tb": "x"},
	}
	for _, cm := range unsafe {
		db := newFakeDB(1, `{"parameterset_id":5,"artifact_mode":"configmap"}`)
		h := NewHandler(k8s, db, 3)
		res := h.Handle(context.Background(), readyMsgWithConfigMap("ns", "proj", 7, 1, "", cm))
		if res.Status != communication.TranslatorReadyHandled || db.called {
			t.Fatalf("unsafe key %v: status=%q called=%v; want Handled with no mutation", cm, res.Status, db.called)
		}
	}
}

// TestHandleConfigMapReadyOverDecodedLimitIsPoison: file data over the 512
// KiB decoded limit is permanent poison; exactly at the limit (inclusive,
// counting UTF-8 bytes of filenames plus contents) is accepted.
func TestHandleConfigMapReadyOverDecodedLimitIsPoison(t *testing.T) {
	exp := inProgressExperiment("ns", "proj", testRepo)
	k8s := fakeK8s(t, exp)
	mode := `{"parameterset_id":5,"artifact_mode":"configmap"}`

	// Exactly one byte over the inclusive decoded limit (key bytes count too).
	over := map[string]string{
		"big.txt":  strings.Repeat("a", MaxConfigMapDecodedBytes-16), // 7 + (L-16)
		"more.txt": "bb",                                             // + 8 + 2 == L+1
	}
	db := newFakeDB(1, mode)
	h := NewHandler(k8s, db, 3)
	res := h.Handle(context.Background(), readyMsgWithConfigMap("ns", "proj", 7, 1, "", over))
	if res.Status != communication.TranslatorReadyHandled || db.called {
		t.Fatalf("over-limit configmap: status=%q called=%v; want Handled with no mutation", res.Status, db.called)
	}

	// Exactly at the limit is accepted (the limit is inclusive).
	exact := map[string]string{
		"big.txt":  strings.Repeat("a", MaxConfigMapDecodedBytes-16), // 7 + (L-16)
		"more.txt": "b",                                              // + 8 + 1 == L
	}
	db2 := newFakeDB(1, mode)
	h2 := NewHandler(k8s, db2, 3)
	if res := h2.Handle(context.Background(), readyMsgWithConfigMap("ns", "proj", 7, 1, "", exact)); res.Status != communication.TranslatorReadyHandled || !db2.called {
		t.Fatalf("at-limit configmap: status=%q called=%v; want accepted", res.Status, db2.called)
	}
}

// TestHandleConfigMapReadyMultibyteUTF8 pins that the decoded limit counts
// UTF-8 bytes, not runes, and that multibyte filenames and contents are
// accepted as valid UTF-8.
func TestHandleConfigMapReadyMultibyteUTF8(t *testing.T) {
	exp := inProgressExperiment("ns", "proj", testRepo)
	k8s := fakeK8s(t, exp)
	mode := `{"parameterset_id":5,"artifact_mode":"configmap"}`

	// naïve.txt is 9 runes but 10 UTF-8 bytes; the content carries é (2
	// bytes) per character. Byte accounting, not rune accounting, decides.
	cm := map[string]string{"naïve.txt": strings.Repeat("é", (MaxConfigMapDecodedBytes-10)/2)}
	// 10 key bytes + (L-10) value bytes == L exactly: accepted.
	db := newFakeDB(1, mode)
	h := NewHandler(k8s, db, 3)
	if res := h.Handle(context.Background(), readyMsgWithConfigMap("ns", "proj", 7, 1, "", cm)); res.Status != communication.TranslatorReadyHandled || !db.called {
		t.Fatalf("multibyte at L bytes: status=%q called=%v; want accepted", res.Status, db.called)
	}

	// Push exactly one UTF-8 byte over with a second key: rejected.
	over := map[string]string{
		"naïve.txt": strings.Repeat("é", (MaxConfigMapDecodedBytes-10)/2),
		"z":         "a", // +1 key byte + 1 value byte == L+1
	}
	db2 := newFakeDB(1, mode)
	h2 := NewHandler(k8s, db2, 3)
	if res := h2.Handle(context.Background(), readyMsgWithConfigMap("ns", "proj", 7, 1, "", over)); res.Status != communication.TranslatorReadyHandled || db2.called {
		t.Fatalf("multibyte over limit: status=%q called=%v; want Handled with no mutation", res.Status, db2.called)
	}
}

// TestHandleBothReadyRequiresBothArtifacts pins both mode: valid file data
// AND a digest in the generated repository are required; the generated
// repository check applies to the image.
func TestHandleBothReadyRequiresBothArtifacts(t *testing.T) {
	mode := `{"parameterset_id":5,"artifact_mode":"both"}`
	cm := map[string]string{"run.sh": "echo"}
	both := func() (*fakeDB, *Handler) {
		db := newFakeDB(1, mode)
		return db, NewHandler(fakeK8s(t, inProgressExperiment("ns", "proj", testRepo)), db, 3)
	}

	// Missing image digest: poison.
	db, h := both()
	if res := h.Handle(context.Background(), readyMsgWithConfigMap("ns", "proj", 7, 1, "", cm)); res.Status != communication.TranslatorReadyHandled || db.called {
		t.Fatalf("both missing image: status=%q called=%v; want Handled no mutation", res.Status, db.called)
	}
	// Missing configmap: poison.
	db, h = both()
	if res := h.Handle(context.Background(), readyMsg("ns", "proj", 7, 1, testImage)); res.Status != communication.TranslatorReadyHandled || db.called {
		t.Fatalf("both missing configmap: status=%q called=%v; want Handled no mutation", res.Status, db.called)
	}
	// Image from another repository: poison (the generated-repository check
	// applies in both mode).
	db, h = both()
	other := "registry.example.com/other/runner@sha256:" + testDigest
	if res := h.Handle(context.Background(), readyMsgWithConfigMap("ns", "proj", 7, 1, other, cm)); res.Status != communication.TranslatorReadyHandled || db.called {
		t.Fatalf("both wrong repo: status=%q called=%v; want Handled no mutation", res.Status, db.called)
	}
	// Both valid: accepted and persisted.
	db, h = both()
	if res := h.Handle(context.Background(), readyMsgWithConfigMap("ns", "proj", 7, 1, testImage, cm)); res.Status != communication.TranslatorReadyHandled || !db.called {
		t.Fatalf("both valid: status=%q called=%v; want Handled and persisted", res.Status, db.called)
	}
}

// TestHandleImageOnlyRecipeRejectsConfigMap pins the no-downgrade rule: an
// explicit image recipe with a configmap is poison.
func TestHandleImageOnlyRecipeRejectsConfigMap(t *testing.T) {
	exp := inProgressExperiment("ns", "proj", testRepo)
	k8s := fakeK8s(t, exp)
	db := newFakeDB(1, `{"parameterset_id":5,"artifact_mode":"image"}`)
	h := NewHandler(k8s, db, 3)

	res := h.Handle(context.Background(), readyMsgWithConfigMap("ns", "proj", 7, 1, "", map[string]string{"a.txt": "x"}))
	if res.Status != communication.TranslatorReadyHandled || db.called {
		t.Fatalf("configmap for image recipe: status=%q called=%v; want Handled with no mutation", res.Status, db.called)
	}
}

// TestHandleScenarioGoneIsPoison: an absent scenario row (no persisted
// recipe) is poison with no mutation.
func TestHandleScenarioGoneIsPoison(t *testing.T) {
	exp := inProgressExperiment("ns", "proj", testRepo)
	k8s := fakeK8s(t, exp)
	db := newFakeDB(1, "MISSING")
	h := NewHandler(k8s, db, 3)

	res := h.Handle(context.Background(), readyMsg("ns", "proj", 7, 1, testImage))
	if res.Status != communication.TranslatorReadyHandled || db.called {
		t.Fatalf("gone scenario: status=%q called=%v; want Handled with no mutation", res.Status, db.called)
	}
}

func TestHandleEmptyImageConsumesAttempt(t *testing.T) {
	exp := inProgressExperiment("ns", "proj", testRepo)
	k8s := fakeK8s(t, exp)
	db := newFakeDB(1, legacyRecipe)
	h := NewHandler(k8s, db, 3)

	res := h.Handle(context.Background(), readyMsg("ns", "proj", 7, 1, ""))
	if res.Status != communication.TranslatorReadyHandled {
		t.Fatalf("status = %q; want Handled", res.Status)
	}
	if !strings.Contains(res.Reason, "consumed") {
		t.Fatalf("reason = %q; want consumed attempt", res.Reason)
	}
}

func TestHandleEmptyImageAtLimitMovesFailed(t *testing.T) {
	exp := inProgressExperiment("ns", "proj", testRepo)
	k8s := fakeK8s(t, exp)
	db := newFakeDB(1, legacyRecipe)
	h := NewHandler(k8s, db, 3)

	// attempt == maxAttempts -> finalState Failed; the guarded UPDATE still
	// affects one row, so the reason records the Failed outcome.
	res := h.Handle(context.Background(), readyMsg("ns", "proj", 7, 3, ""))
	if res.Status != communication.TranslatorReadyHandled {
		t.Fatalf("status = %q; want Handled", res.Status)
	}
	if !strings.Contains(res.Reason, "Failed") {
		t.Fatalf("reason = %q; want Failed at limit", res.Reason)
	}
}

func TestHandleEmptyImageStaleIsHandled(t *testing.T) {
	exp := inProgressExperiment("ns", "proj", testRepo)
	k8s := fakeK8s(t, exp)
	db := newFakeDB(0, legacyRecipe)
	h := NewHandler(k8s, db, 3)

	res := h.Handle(context.Background(), readyMsg("ns", "proj", 7, 1, ""))
	if res.Status != communication.TranslatorReadyHandled {
		t.Fatalf("status = %q; want Handled (stale)", res.Status)
	}
}

func TestHandleDBErrorIsRetry(t *testing.T) {
	exp := inProgressExperiment("ns", "proj", testRepo)
	k8s := fakeK8s(t, exp)
	db := newFakeDB(1, legacyRecipe)
	db.err = errors.New("connection refused")
	h := NewHandler(k8s, db, 3)

	// Non-empty image path.
	if res := h.Handle(context.Background(), readyMsg("ns", "proj", 7, 1, testImage)); res.Status != communication.TranslatorReadyRetry {
		t.Fatalf("non-empty db error: status = %q; want Retry", res.Status)
	}
	// Empty image path.
	db2 := newFakeDB(1, legacyRecipe)
	db2.err = errors.New("connection refused")
	h2 := NewHandler(k8s, db2, 3)
	if res := h2.Handle(context.Background(), readyMsg("ns", "proj", 7, 1, "")); res.Status != communication.TranslatorReadyRetry {
		t.Fatalf("empty db error: status = %q; want Retry", res.Status)
	}
}

func TestHandleExperimentGoneIsPoison(t *testing.T) {
	// No experiment in the fake client.
	k8s := fakeK8s(t)
	db := newFakeDB(1, legacyRecipe)
	h := NewHandler(k8s, db, 3)

	res := h.Handle(context.Background(), readyMsg("ns", "missing", 7, 1, testImage))
	if res.Status != communication.TranslatorReadyHandled {
		t.Fatalf("status = %q; want Handled (experiment gone poison)", res.Status)
	}
	if db.called {
		t.Fatal("a gone experiment must not persist")
	}
}

func TestHandleExperimentTransientErrorIsRetry(t *testing.T) {
	k8s := &errK8s{Client: fakeK8s(t), err: errors.New("apiserver unavailable")}
	db := newFakeDB(1, legacyRecipe)
	h := NewHandler(k8s, db, 3)

	res := h.Handle(context.Background(), readyMsg("ns", "proj", 7, 1, testImage))
	if res.Status != communication.TranslatorReadyRetry {
		t.Fatalf("status = %q; want Retry", res.Status)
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

// TestValidateConfigMapKey pins the filename safety contract unit-by-unit.
func TestValidateConfigMapKey(t *testing.T) {
	valid := []string{"a.txt", "data.json", "run.sh", strings.Repeat("k", maxConfigMapKeyLen)}
	for _, key := range valid {
		if err := validateConfigMapKey(key); err != nil {
			t.Fatalf("key %q must be valid, err = %v", key, err)
		}
	}
	invalid := []string{"", "a/b", "a\\b", ".", "..", strings.Repeat("k", maxConfigMapKeyLen+1), "bad\xff", "nul\x00", "ctrl\x1b"}
	for _, key := range invalid {
		if err := validateConfigMapKey(key); err == nil {
			t.Fatalf("key %q must be rejected", key)
		}
	}
}

// TestValidateConfigMapData pins the value and decoded-size contract.
func TestValidateConfigMapData(t *testing.T) {
	if err := validateConfigMapData(nil); err == nil {
		t.Fatal("empty configmap must be rejected")
	}
	if err := validateConfigMapData(map[string]string{"a": "x\x00y"}); err == nil {
		t.Fatal("NUL value must be rejected")
	}
	if err := validateConfigMapData(map[string]string{"a\xff": "x"}); err == nil {
		t.Fatal("non-UTF-8 key must be rejected")
	}
	over := map[string]string{"a": strings.Repeat("x", MaxConfigMapDecodedBytes)}
	if err := validateConfigMapData(over); err == nil {
		t.Fatal("over-limit decoded size must be rejected")
	}
}
