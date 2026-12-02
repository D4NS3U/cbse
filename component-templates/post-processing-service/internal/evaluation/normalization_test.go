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

package evaluation

import (
	"bytes"
	"fmt"
	"sort"
	"testing"

	"github.com/D4NS3U/cbse/component-templates/post-processing-service/internal/resultdb"
)

// attempt builds one attempt row with the given identity and payload.
func attempt(id, repIdx int64, payload string) resultdb.Attempt {
	return resultdb.Attempt{ID: id, ReplicationIndex: repIdx, Result: []byte(payload)}
}

func TestNormalizeOneAttemptOneLogicalObservation(t *testing.T) {
	canonical, conflicts := NormalizeAttempts([]resultdb.Attempt{
		attempt(1, 0, `{"mean_wait_time":1.5}`),
	})
	if len(canonical) != 1 || conflicts != nil {
		t.Fatalf("canonical/conflicts = %d/%d, want 1/0", len(canonical), len(conflicts))
	}
	if canonical[0].ID != 1 || canonical[0].ReplicationIndex != 0 {
		t.Fatalf("canonical = %+v, want id=1 index=0", canonical[0])
	}
	if !bytes.Equal(canonical[0].Result, []byte(`{"mean_wait_time":1.5}`)) {
		t.Fatalf("payload = %s", canonical[0].Result)
	}
}

func TestNormalizeEmptyInput(t *testing.T) {
	canonical, conflicts := NormalizeAttempts(nil)
	if len(canonical) != 0 || len(conflicts) != 0 {
		t.Fatalf("canonical/conflicts = %d/%d, want 0/0", len(canonical), len(conflicts))
	}
}

func TestNormalizeLowestIDIsCanonical(t *testing.T) {
	// The read is ordered by (replication_index, id); the lowest-id row is
	// the canonical logical observation and the later rows are excluded.
	canonical, conflicts := NormalizeAttempts([]resultdb.Attempt{
		attempt(2, 0, `{"mean_wait_time":1.5}`),
		attempt(3, 0, `{"mean_wait_time":2.5}`),
		attempt(4, 0, `{"mean_wait_time":3.5}`),
	})
	if len(canonical) != 1 || canonical[0].ID != 2 {
		t.Fatalf("canonical = %+v, want exactly the lowest-id row (id=2)", canonical)
	}
	if len(conflicts) != 2 {
		t.Fatalf("conflicts = %v, want the two differing later rows", conflicts)
	}
	if conflicts[0].ReplicationIndex != 0 || conflicts[0].CanonicalID != 2 || conflicts[0].RejectedID != 3 ||
		conflicts[1].RejectedID != 4 {
		t.Fatalf("conflicts = %+v, want canonical 2 vs rejected 3 and 4", conflicts)
	}
}

func TestNormalizeIdenticalLaterPayloadsAreHarmlessDuplicates(t *testing.T) {
	// A same-index retry with the equal complete payload (object key order
	// differs) is excluded as a harmless duplicate: no conflict, no
	// inflation of the sample.
	payloadA := `{"mean_wait_time":1.5,"root_seed":123456789,"replication_index":0,"effective_seed":7}`
	payloadB := `{"effective_seed":7,"replication_index":0,"root_seed":123456789,"mean_wait_time":1.5}`
	canonical, conflicts := NormalizeAttempts([]resultdb.Attempt{
		attempt(1, 0, payloadA),
		attempt(2, 0, payloadB),
		attempt(3, 0, payloadA),
	})
	if len(canonical) != 1 || canonical[0].ID != 1 {
		t.Fatalf("canonical = %+v, want the first row (id=1)", canonical)
	}
	if len(conflicts) != 0 {
		t.Fatalf("conflicts = %+v, want none for equal payloads", conflicts)
	}
}

func TestNormalizeDifferingProvenanceFieldIsRejectedWithDiagnostic(t *testing.T) {
	// A later row differing only in a provenance field (effective_seed) is
	// rejected from the sample with a conflict naming the index and both
	// attempt IDs; the canonical first payload is retained and never
	// replaced.
	canonical, conflicts := NormalizeAttempts([]resultdb.Attempt{
		attempt(1, 3, `{"mean_wait_time":1.5,"effective_seed":100,"replication_index":3}`),
		attempt(2, 3, `{"mean_wait_time":1.5,"effective_seed":200,"replication_index":3}`),
	})
	if len(canonical) != 1 || canonical[0].ID != 1 {
		t.Fatalf("canonical = %+v, want the first row (id=1)", canonical)
	}
	if !bytes.Equal(canonical[0].Result, []byte(`{"mean_wait_time":1.5,"effective_seed":100,"replication_index":3}`)) {
		t.Fatalf("canonical payload was replaced: %s", canonical[0].Result)
	}
	if len(conflicts) != 1 || conflicts[0].ReplicationIndex != 3 || conflicts[0].CanonicalID != 1 || conflicts[0].RejectedID != 2 {
		t.Fatalf("conflicts = %+v, want index 3, canonical 1, rejected 2", conflicts)
	}
	warning := conflicts[0].Warning()
	for _, want := range []string{
		"replication_index=3", "canonical_attempt_id=1", "rejected_attempt_id=2",
	} {
		if !bytes.Contains([]byte(warning), []byte(want)) {
			t.Fatalf("warning %q missing %q", warning, want)
		}
	}
	// The warning is credential-free: it names identities only.
	for _, forbidden := range []string{"password", "123456789", "host="} {
		if bytes.Contains([]byte(warning), []byte(forbidden)) {
			t.Fatalf("warning %q must be credential-free, contains %q", warning, forbidden)
		}
	}
}

func TestNormalizeJSONBKeyOrderIrrelevantArraysSignificant(t *testing.T) {
	mustCanonical := func(t *testing.T, payload string) string {
		t.Helper()
		got, ok := canonicalJSON([]byte(payload))
		if !ok {
			t.Fatalf("canonicalJSON(%q) = %q, want a valid canonical form", payload, got)
		}
		return got
	}
	// Object key order is irrelevant at every nesting level...
	a := `{"b":1,"a":{"y":[1,2],"x":{"n":0}}}`
	b := `{"a":{"x":{"n":0},"y":[1,2]},"b":1}`
	if got, want := mustCanonical(t, a), mustCanonical(t, b); got != want {
		t.Fatalf("nested key-order equality: %q != %q", got, want)
	}
	// ...array order remains significant...
	c := `{"a":[1,2]}`
	d := `{"a":[2,1]}`
	if got, want := mustCanonical(t, c), mustCanonical(t, d); got == want {
		t.Fatalf("array order must be significant: %q == %q", got, want)
	}
	// ...and so is the integer-vs-float number spelling (JSONB stores
	// integer and float distinctly).
	e := `{"mean_wait_time":1}`
	f := `{"mean_wait_time":1.0}`
	if got, want := mustCanonical(t, e), mustCanonical(t, f); got == want {
		t.Fatalf("number spelling must be significant: %q == %q", got, want)
	}
	// A differing value is significant.
	g := `{"mean_wait_time":1.50}`
	if got, want := mustCanonical(t, e), mustCanonical(t, g); got == want {
		t.Fatalf("value change must be significant: %q == %q", got, want)
	}
}

func TestNormalizeMalformedCanonicalPayload(t *testing.T) {
	// A malformed canonical payload (missing mean_wait_time) is retained as
	// the canonical observation and fails under the existing
	// malformed-result behavior: the later, well-formed row for the same
	// index is rejected (not a duplicate), never substitutes, and the
	// extraction skips the canonical with no fall-through.
	canonical, conflicts := NormalizeAttempts([]resultdb.Attempt{
		attempt(1, 0, `{}`),
		attempt(2, 0, `{"mean_wait_time":9.5}`),
	})
	if len(canonical) != 1 || canonical[0].ID != 1 {
		t.Fatalf("canonical = %+v, want the first row (id=1) even though it is malformed", canonical)
	}
	if len(conflicts) != 1 || conflicts[0].RejectedID != 2 {
		t.Fatalf("conflicts = %+v, want the later differing row rejected", conflicts)
	}
	if v, ok := ExtractMeanWaitTime(canonical[0].Result); ok || v != 0 {
		t.Fatalf("malformed canonical extracted = %v/%v, want the existing malformed behavior (skip)", v, ok)
	}
}

func TestNormalizeDoesNotMutateRows(t *testing.T) {
	attempts := []resultdb.Attempt{
		attempt(1, 0, `{"mean_wait_time":1.5}`),
		attempt(2, 0, `{"mean_wait_time":2.5}`),
		attempt(3, 1, `{"mean_wait_time":3.5}`),
	}
	before := make([]string, len(attempts))
	for i, a := range attempts {
		before[i] = fmt.Sprintf("%d|%d|%s", a.ID, a.ReplicationIndex, a.Result)
	}
	NormalizeAttempts(attempts)
	for i, a := range attempts {
		if got := fmt.Sprintf("%d|%d|%s", a.ID, a.ReplicationIndex, a.Result); got != before[i] {
			t.Fatalf("row %d mutated: %s -> %s (no normalization step may update or delete Result DB rows)", i, before[i], got)
		}
	}
}

func TestNormalizeAscendingIndexOrderIndependentOfArrival(t *testing.T) {
	canonical, _ := NormalizeAttempts([]resultdb.Attempt{
		attempt(9, 2, `{"mean_wait_time":3}`),
		attempt(5, 0, `{"mean_wait_time":1}`),
		attempt(7, 1, `{"mean_wait_time":2}`),
	})
	if len(canonical) != 3 {
		t.Fatalf("canonical = %d rows, want 3", len(canonical))
	}
	got := make([]int64, len(canonical))
	for i, c := range canonical {
		got[i] = c.ReplicationIndex
	}
	if !sort.SliceIsSorted(got, func(i, j int) bool { return got[i] < got[j] }) {
		t.Fatalf("canonical order = %v, want ascending replication index", got)
	}
	if canonical[0].ID != 5 || canonical[1].ID != 7 || canonical[2].ID != 9 {
		t.Fatalf("canonical = %+v, want ids 5, 7, 9 in index order", canonical)
	}
}

func TestNormalizeUnorderedIDsStillSelectLowestID(t *testing.T) {
	// Defensive: even if a row with the lower id arrived second (the read
	// is ordered, so this should not happen), the lowest id is canonical.
	canonical, conflicts := NormalizeAttempts([]resultdb.Attempt{
		attempt(4, 0, `{"mean_wait_time":2.5}`),
		attempt(3, 0, `{"mean_wait_time":2.5}`),
	})
	if len(canonical) != 1 || canonical[0].ID != 3 {
		t.Fatalf("canonical = %+v, want the lowest id (3)", canonical)
	}
	if len(conflicts) != 0 {
		t.Fatalf("conflicts = %+v, want none (equal payloads)", conflicts)
	}
}

func TestNormalizeDuplicateAttemptsCannotInflateSampleSize(t *testing.T) {
	// Three identical attempts of index 0 and one attempt of index 1
	// normalize to exactly two logical observations: duplicates cannot
	// inflate the sample.
	payload := `{"mean_wait_time":1.5,"replication_index":0,"effective_seed":7}`
	canonical, conflicts := NormalizeAttempts([]resultdb.Attempt{
		attempt(1, 0, payload),
		attempt(2, 0, payload),
		attempt(3, 0, payload),
		attempt(4, 1, `{"mean_wait_time":2.5,"replication_index":1,"effective_seed":8}`),
	})
	if len(canonical) != 2 || len(conflicts) != 0 {
		t.Fatalf("canonical/conflicts = %d/%d, want 2/0 (one observation per index)", len(canonical), len(conflicts))
	}
	values := make([]float64, 0, len(canonical))
	for _, obs := range canonical {
		if v, ok := ExtractMeanWaitTime(obs.Result); ok {
			values = append(values, v)
		}
	}
	if len(values) != 2 {
		t.Fatalf("sample size = %d, want 2 (duplicates excluded)", len(values))
	}
	// The downstream statistics see exactly the canonical observations in
	// ascending index order.
	out, err := Evaluate(Input{
		RunnerRound:      2,
		NumberOfReps:     2,
		ConfidenceMetric: 100,
		Observations:     values,
		Params:           testParams(),
	})
	if err != nil {
		t.Fatalf("evaluate: %v", err)
	}
	if out.Replications != 2 {
		t.Fatalf("replications = %d, want 2 (the cumulative logical sample)", out.Replications)
	}
}

func TestExtractMeanWaitTimePreservesExistingMalformedSemantics(t *testing.T) {
	valid := []struct {
		payload string
		want    float64
	}{
		{`{"parameterset_id":1,"arrival_rate":1.0,"service_rate":2.0,"run_duration":60,"effective_seed":7,"completed_customers":9,"mean_wait_time":1.5}`, 1.5},
		{`{"mean_wait_time":2.5}`, 2.5},
		{`{"mean_wait_time":0}`, 0},
		{`{"mean_wait_time":1,"other":true}`, 1},
	}
	for _, tc := range valid {
		if v, ok := ExtractMeanWaitTime([]byte(tc.payload)); !ok || v != tc.want {
			t.Fatalf("payload %s = %v/%v, want %v/true", tc.payload, v, ok, tc.want)
		}
	}
	malformed := []string{
		`{}`,                        // missing key
		`{"mean_wait_time":null}`,   // JSON null
		`{"mean_wait_time":"fast"}`, // not a number
		`[1,2,3]`,                   // not an object
		``,                          // empty record
		`{"mean_wait_time":{}}`,     // not a JSON number
	}
	for _, payload := range malformed {
		if v, ok := ExtractMeanWaitTime([]byte(payload)); ok {
			t.Fatalf("payload %s extracted = %v, want malformed (skipped)", payload, v)
		}
	}
}
