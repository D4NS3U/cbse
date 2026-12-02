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

// normalization.go implements the reference PPS logical-observation
// normalization (the D4 append-only attempt contract) that runs before the
// existing statistical-policy KPI extraction.
//
// The runner appends one row per execution attempt, so the cumulative
// attempt rows carry retries: several rows can share the global replication
// index. A successful transaction means the first runner completed and
// committed a structurally valid result; a later row for the same index
// exists because Kubernetes did not observe that attempt as successfully
// completed, not because the committed result is known to be wrong. The
// normalization therefore:
//
//  1. groups the attempt rows by replication index;
//  2. makes the lowest-id row per index the canonical logical observation;
//  3. excludes later rows whose complete scientific/provenance JSONB payload
//     equals the canonical payload (harmless duplicates);
//  4. rejects later rows whose payload differs in any scientific result or
//     provenance field, reporting each as a credential-free structured
//     conflict that names the replication index and the attempt IDs, while
//     retaining the canonical first row;
//  5. sends exactly one canonical observation per index, in ascending
//     replication-index order, to the existing extraction.
//
// Payload equality follows PostgreSQL JSONB semantics: JSON object key
// order is irrelevant at every nesting level, while array order and every
// value (including the integer-vs-float number spelling) remain
// significant. The normalization is a pure selection: it never updates or
// deletes Result DB rows, never substitutes a later row for a malformed
// canonical, and never changes KPI extraction, confidence calculations, or
// wave-size policy.
package evaluation

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"sort"

	"github.com/D4NS3U/cbse/component-templates/post-processing-service/internal/resultdb"
)

// AttemptConflict is one rejected later attempt row whose complete
// scientific/provenance payload differs from the canonical payload of the
// same replication index.
type AttemptConflict struct {
	// ReplicationIndex is the logical identity the conflicting rows share.
	ReplicationIndex int64
	// CanonicalID is the database id of the retained canonical row.
	CanonicalID int64
	// RejectedID is the database id of the differing row excluded from the
	// sample.
	RejectedID int64
}

// Warning renders the conflict as a credential-free structured log message
// naming the replication index and both attempt IDs.
func (c AttemptConflict) Warning() string {
	return fmt.Sprintf(
		"attempt conflict: replication_index=%d canonical_attempt_id=%d rejected_attempt_id=%d: "+
			"the later attempt payload differs from the canonical payload; the canonical "+
			"first observation is retained, the differing row is excluded from the sample, "+
			"and all stored rows remain unchanged",
		c.ReplicationIndex, c.CanonicalID, c.RejectedID,
	)
}

// NormalizeAttempts groups the cumulative attempt rows by replication index
// and returns exactly one canonical logical observation per index in
// ascending replication-index order, plus one conflict per rejected later
// differing row. The input (and the stored rows behind it) is never
// modified. The selection does not depend on the input order: the lowest-id
// row per index is canonical regardless of arrival order.
func NormalizeAttempts(attempts []resultdb.Attempt) (canonical []resultdb.Attempt, conflicts []AttemptConflict) {
	type group struct {
		canonical resultdb.Attempt
		key       string
	}
	groups := make(map[int64]*group)
	for _, attempt := range attempts {
		key, ok := canonicalJSON(attempt.Result)
		if !ok {
			// A JSONB column can only hold valid JSON; if one payload
			// nevertheless does not decode, compare it by its verbatim
			// bytes so the selection stays total and deterministic.
			key = string(attempt.Result)
		}
		g, seen := groups[attempt.ReplicationIndex]
		if !seen {
			groups[attempt.ReplicationIndex] = &group{canonical: attempt, key: key}
			continue
		}
		if attempt.ID < g.canonical.ID {
			// Defensive: the read is ordered by (replication_index, id),
			// so a lower id should never arrive second. Re-canonicalize
			// and re-classify the old canonical against the new one.
			if key == g.key {
				// Equal payloads: the lower id becomes canonical and the
				// old canonical is excluded as a harmless duplicate.
				g.canonical, g.key = attempt, key
				continue
			}
			conflicts = append(conflicts, AttemptConflict{
				ReplicationIndex: attempt.ReplicationIndex,
				CanonicalID:      attempt.ID,
				RejectedID:       g.canonical.ID,
			})
			g.canonical, g.key = attempt, key
			continue
		}
		if key == g.key {
			// Equal complete payload: harmless duplicate, excluded.
			continue
		}
		conflicts = append(conflicts, AttemptConflict{
			ReplicationIndex: attempt.ReplicationIndex,
			CanonicalID:      g.canonical.ID,
			RejectedID:       attempt.ID,
		})
	}
	indices := make([]int64, 0, len(groups))
	for index := range groups {
		indices = append(indices, index)
	}
	sort.Slice(indices, func(i, j int) bool { return indices[i] < indices[j] })
	canonical = make([]resultdb.Attempt, 0, len(indices))
	for _, index := range indices {
		canonical = append(canonical, groups[index].canonical)
	}
	return canonical, conflicts
}

// resultRecord is the subset of the runner's JSONB result record the PPS
// reads. mean_wait_time is the reference KPI; the remaining fields are the
// baked scenario parameters and secondary metrics, which the PPS ignores.
type resultRecord struct {
	MeanWaitTime json.RawMessage `json:"mean_wait_time"`
}

// ExtractMeanWaitTime extracts the finite-float mean_wait_time value from a
// canonical observation's JSONB payload. It reports false for a payload
// that is not a JSON object, that lacks mean_wait_time or carries JSON
// null, whose mean_wait_time is not a JSON number, or whose numeric value
// is not finite. A malformed canonical payload is counted and excluded
// under this existing malformed-result behavior; it is never substituted
// by a later attempt row.
func ExtractMeanWaitTime(record []byte) (float64, bool) {
	var rec resultRecord
	if err := json.Unmarshal(record, &rec); err != nil {
		return 0, false
	}
	raw := bytes.TrimSpace(rec.MeanWaitTime)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return 0, false // key absent or JSON null
	}
	var v float64
	if err := json.Unmarshal(raw, &v); err != nil {
		return 0, false // not a JSON number
	}
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, false
	}
	return v, true
}

// canonicalJSON returns the canonical byte form of a JSONB payload for
// value comparison: JSON object keys are sorted at every nesting level
// (Go's map marshaling sorts keys), array order is preserved, and number
// literals are kept verbatim so the integer-vs-float spelling stays
// significant. This mirrors PostgreSQL JSONB value equality: object key
// order is irrelevant, values and array order are significant. It reports
// false when the payload is not a single valid JSON value.
func canonicalJSON(payload []byte) (string, bool) {
	dec := json.NewDecoder(bytes.NewReader(payload))
	dec.UseNumber()
	var value any
	if err := dec.Decode(&value); err != nil {
		return "", false
	}
	if dec.More() {
		return "", false // trailing content after the single JSON value
	}
	canonical, err := json.Marshal(value)
	if err != nil {
		return "", false
	}
	return string(canonical), true
}
