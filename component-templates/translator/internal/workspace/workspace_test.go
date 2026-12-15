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

package workspace

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAttemptDir(t *testing.T) {
	w := New("/workspace")
	if got := w.AttemptDir(7, 2); got != "/workspace/scenario-7/attempt-2" {
		t.Fatalf("AttemptDir = %q", got)
	}
}

func TestMarkerAtomicWriteAndRead(t *testing.T) {
	dir := t.TempDir()
	m := Marker{
		Outcome:       OutcomeSuccess,
		ScenarioID:    7,
		Attempt:       2,
		ReadySubject:  "cbse.ns.proj.trans.7.ready",
		ExperimentUID: "a1b2c3d4-e5f6-7890-abcd-ef1234567890",
		Tag:           "repo:runner-x-s7-a2",
		Digest:        "sha256:abc",
	}
	if err := WriteMarker(dir, m); err != nil {
		t.Fatal(err)
	}
	// The temp file must not linger after a successful rename.
	if _, err := os.Stat(filepath.Join(dir, markerTmpName)); err == nil {
		t.Fatal("temp marker file lingered after rename")
	}
	got, ok, err := ReadMarker(dir)
	if err != nil || !ok {
		t.Fatalf("ReadMarker ok=%v err=%v", ok, err)
	}
	if got.Tag != "repo:runner-x-s7-a2" || got.Digest != "sha256:abc" || got.Outcome != OutcomeSuccess {
		t.Fatalf("read marker = %+v", got)
	}
}

func TestMarkerValidation(t *testing.T) {
	uid := "a1b2c3d4-e5f6-7890-abcd-ef1234567890"
	rs := "cbse.ns.proj.trans.7.ready"
	good := Marker{Outcome: OutcomeSuccess, ScenarioID: 7, Attempt: 2, ReadySubject: rs, ExperimentUID: uid, Mode: "image", Tag: "t", Digest: "d"}
	if err := ValidateMarker(&good, uid, 7, 2, rs, "image"); err != nil {
		t.Fatalf("valid success marker rejected: %v", err)
	}
	mapMarker := Marker{Outcome: OutcomeSuccess, ScenarioID: 7, Attempt: 2, ReadySubject: rs, ExperimentUID: uid, Mode: "configmap", ConfigMap: map[string]string{"main.py": "x", "scenario.json": `{"scenario_id":7}`}}
	if err := ValidateMarker(&mapMarker, uid, 7, 2, rs, "configmap"); err != nil {
		t.Fatalf("valid map-only success marker rejected: %v", err)
	}
	// A map-only marker for an image request is a non-reusable mismatch.
	if err := ValidateMarker(&mapMarker, uid, 7, 2, rs, "image"); err == nil {
		t.Fatal("map marker for an image request must be rejected")
	}
	// A legacy (mode-less) image marker satisfies only image requests.
	legacy := Marker{Outcome: OutcomeSuccess, ScenarioID: 7, Attempt: 2, ReadySubject: rs, ExperimentUID: uid, Tag: "t", Digest: "d"}
	if err := ValidateMarker(&legacy, uid, 7, 2, rs, "image"); err != nil {
		t.Fatalf("legacy image marker rejected for an image request: %v", err)
	}
	if err := ValidateMarker(&legacy, uid, 7, 2, rs, "configmap"); err == nil {
		t.Fatal("legacy image marker must not satisfy a configmap request")
	}
	// An unresolvable request mode ("" ) trusts the marker's own identity.
	if err := ValidateMarker(&legacy, uid, 7, 2, rs, ""); err != nil {
		t.Fatalf("legacy marker with unresolvable request mode rejected: %v", err)
	}
	empty := Marker{Outcome: OutcomeEmptyFailure, ScenarioID: 7, Attempt: 2, ReadySubject: rs, ExperimentUID: uid, EmptyImage: true, FailureClass: "build"}
	if err := ValidateMarker(&empty, uid, 7, 2, rs, ""); err != nil {
		t.Fatalf("valid empty marker rejected: %v", err)
	}
	// Mismatched identity.
	if err := ValidateMarker(&good, "other-uid", 7, 2, rs, "image"); err == nil {
		t.Fatal("mismatched UID must be rejected")
	}
	if err := ValidateMarker(&good, uid, 8, 2, rs, "image"); err == nil {
		t.Fatal("mismatched scenario must be rejected")
	}
	if err := ValidateMarker(&good, uid, 7, 3, rs, "image"); err == nil {
		t.Fatal("mismatched attempt must be rejected")
	}
	if err := ValidateMarker(&good, uid, 7, 2, "other.ready", "image"); err == nil {
		t.Fatal("mismatched ready subject must be rejected")
	}
}

func TestMarkerFieldsRejectInvalid(t *testing.T) {
	dir := t.TempDir()
	cases := []Marker{
		{Outcome: "bogus", ScenarioID: 1, Attempt: 1, ReadySubject: "r", ExperimentUID: "u"},
		{Outcome: OutcomeSuccess, ScenarioID: 1, Attempt: 1, ReadySubject: "r", ExperimentUID: "u"}, // missing tag/digest
		{Outcome: OutcomeSuccess, ScenarioID: 1, Attempt: 1, ReadySubject: "r", ExperimentUID: "u", Tag: "t", Digest: "d", EmptyImage: true},
		{Outcome: OutcomeEmptyFailure, ScenarioID: 1, Attempt: 1, ReadySubject: "r", ExperimentUID: "u", EmptyImage: true}, // missing failure class
		{Outcome: OutcomeEmptyFailure, ScenarioID: 1, Attempt: 1, ReadySubject: "r", ExperimentUID: "u", EmptyImage: true, FailureClass: "build", Tag: "t"},
	}
	for i, m := range cases {
		if err := WriteMarker(dir, m); err == nil {
			t.Fatalf("case %d: invalid marker accepted: %+v", i, m)
		}
	}
}

func TestReadMarkerMissing(t *testing.T) {
	got, ok, err := ReadMarker(t.TempDir())
	if err != nil || ok || got != nil {
		t.Fatalf("ReadMarker missing = %v %v %v", got, ok, err)
	}
}

func TestBuildInput(t *testing.T) {
	dir := t.TempDir()
	if BuildInputExists(dir) {
		t.Fatal("empty dir must not have build input")
	}
	if err := os.MkdirAll(filepath.Join(dir, "runner"), 0o755); err != nil {
		t.Fatal(err)
	}
	if !BuildInputExists(dir) {
		t.Fatal("runner/ dir must count as build input")
	}
	if err := RemoveBuildInput(dir); err != nil {
		t.Fatal(err)
	}
	if BuildInputExists(dir) {
		t.Fatal("RemoveBuildInput must remove runner/")
	}
}

func TestRemoveAttemptDir(t *testing.T) {
	w := New(t.TempDir())
	dir, err := w.EnsureAttemptDir(7, 2)
	if err != nil {
		t.Fatal(err)
	}
	_ = json.Marshal // keep import
	_ = dir
	if err := w.RemoveAttemptDir(7, 2); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(w.AttemptDir(7, 2)); !os.IsNotExist(err) {
		t.Fatal("attempt dir must be removed")
	}
}

func TestReadMap(t *testing.T) {
	dir := t.TempDir()
	// Missing directory: no map data.
	got, err := ReadMap(dir)
	if err != nil || got != nil {
		t.Fatalf("missing map dir: got=%v err=%v, want (nil, nil)", got, err)
	}
	// Flat files read back byte-exact.
	if err := os.MkdirAll(MapDir(dir), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(MapDir(dir), "main.py"), []byte("print(1)\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(MapDir(dir), "scenario.json"), []byte(`{"scenario_id":7}`), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err = ReadMap(dir)
	if err != nil {
		t.Fatalf("ReadMap: %v", err)
	}
	if len(got) != 2 || got["main.py"] != "print(1)\n" || got["scenario.json"] != `{"scenario_id":7}` {
		t.Fatalf("ReadMap = %v", got)
	}
	// A subdirectory is a partial/corrupted generation: never reusable.
	if err := os.MkdirAll(filepath.Join(MapDir(dir), "nested"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadMap(dir); err == nil {
		t.Fatal("subdirectory in the map dir must be rejected")
	}
}

func TestBuildInputIncludesMapDir(t *testing.T) {
	dir := t.TempDir()
	if BuildInputExists(dir) {
		t.Fatal("empty dir must not have build input")
	}
	if err := os.MkdirAll(MapDir(dir), 0o755); err != nil {
		t.Fatal(err)
	}
	if !BuildInputExists(dir) {
		t.Fatal("configmap/ dir must count as generated input")
	}
	if err := RemoveBuildInput(dir); err != nil {
		t.Fatal(err)
	}
	if BuildInputExists(dir) {
		t.Fatal("RemoveBuildInput must remove configmap/")
	}
}

func TestMarkerFieldModeValidation(t *testing.T) {
	dir := t.TempDir()
	uid := "a1b2c3d4-e5f6-7890-abcd-ef1234567890"
	rs := "cbse.ns.proj.trans.7.ready"
	cases := []Marker{
		// success: mode must match the artifact fields.
		{Outcome: OutcomeSuccess, ScenarioID: 1, Attempt: 1, ReadySubject: rs, ExperimentUID: uid, Mode: "configmap", Tag: "t", Digest: "d"},
		{Outcome: OutcomeSuccess, ScenarioID: 1, Attempt: 1, ReadySubject: rs, ExperimentUID: uid, Mode: "both", Digest: "d"},
		{Outcome: OutcomeSuccess, ScenarioID: 1, Attempt: 1, ReadySubject: rs, ExperimentUID: uid, Mode: "both"},
		{Outcome: OutcomeSuccess, ScenarioID: 1, Attempt: 1, ReadySubject: rs, ExperimentUID: uid, Mode: "image", ConfigMap: map[string]string{"main.py": "x"}},
		{Outcome: OutcomeSuccess, ScenarioID: 1, Attempt: 1, ReadySubject: rs, ExperimentUID: uid, Mode: "banana", Tag: "t", Digest: "d"},
		// empty failure: no artifacts, mode optional and domain-bounded.
		{Outcome: OutcomeEmptyFailure, ScenarioID: 1, Attempt: 1, ReadySubject: rs, ExperimentUID: uid, EmptyImage: true, FailureClass: "build", ConfigMap: map[string]string{"main.py": "x"}},
		{Outcome: OutcomeEmptyFailure, ScenarioID: 1, Attempt: 1, ReadySubject: rs, ExperimentUID: uid, Mode: "banana", EmptyImage: true, FailureClass: "build"},
	}
	for i, m := range cases {
		if err := WriteMarker(dir, m); err == nil {
			t.Fatalf("case %d: invalid marker accepted: %+v", i, m)
		}
	}
	// Valid map-bearing successes.
	okBoth := Marker{Outcome: OutcomeSuccess, ScenarioID: 1, Attempt: 1, ReadySubject: rs, ExperimentUID: uid, Mode: "both", Tag: "t", Digest: "d", ConfigMap: map[string]string{"scenario.json": `{"scenario_id":1}`}}
	if err := WriteMarker(dir, okBoth); err != nil {
		t.Fatalf("valid both marker rejected: %v", err)
	}
	okMap := Marker{Outcome: OutcomeSuccess, ScenarioID: 1, Attempt: 1, ReadySubject: rs, ExperimentUID: uid, Mode: "configmap", ConfigMap: map[string]string{"scenario.json": `{"scenario_id":1}`}}
	if err := WriteMarker(dir, okMap); err != nil {
		t.Fatalf("valid configmap marker rejected: %v", err)
	}
	// The inclusive decoded boundary: exactly the 512 KiB decoded ceiling is
	// durable, one byte over is rejected.
	atCeil := map[string]string{
		"scenario.json": `{"scenario_id":1}`,
		"big.py":        strings.Repeat("a", 524288-len("scenario.json")-len(`{"scenario_id":1}`)-len("big.py")),
	}
	ceil := Marker{Outcome: OutcomeSuccess, ScenarioID: 1, Attempt: 1, ReadySubject: rs, ExperimentUID: uid, Mode: "configmap", ConfigMap: atCeil}
	if err := WriteMarker(dir, ceil); err != nil {
		t.Fatalf("map at the decoded ceiling must be durable: %v", err)
	}
	over := map[string]string{
		"scenario.json": `{"scenario_id":1}`,
		"big.py":        strings.Repeat("a", 524288-len("scenario.json")-len(`{"scenario_id":1}`)-len("big.py")+1),
	}
	overMarker := Marker{Outcome: OutcomeSuccess, ScenarioID: 1, Attempt: 1, ReadySubject: rs, ExperimentUID: uid, Mode: "configmap", ConfigMap: over}
	if err := WriteMarker(dir, overMarker); err == nil {
		t.Fatal("oversized map marker must be rejected (decoded ceiling)")
	}
}
