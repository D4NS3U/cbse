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
// order is irrelevant at every nesting level, array order and every value
// remain significant, and JSON numbers compare by their exact mathematical
// value, so numerically equal numbers (1, 1.0, 1e0; 0 and -0) are equal
// JSONB payload values and are never conflicts. The normalization is a
// pure selection: it never updates or deletes Result DB rows, never
// substitutes a later row for a malformed canonical, and never changes KPI
// extraction, confidence calculations, or wave-size policy.
package evaluation

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"sort"
	"strconv"
	"strings"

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
// value comparison: it decodes the payload and re-renders it as canonical
// JSON — object keys sorted at every nesting level, array order
// preserved, strings/booleans/null exact, and numbers as their exact
// canonical decimal value — so JSONB-equivalent payloads (duplicate object
// keys resolved to the decoded value, key-order differences, numerically
// equal numbers) produce identical bytes and differing values never do.
// This mirrors PostgreSQL JSONB value equality. It reports false when the
// payload is not exactly one valid JSON value, including a payload with a
// trailing JSON token after the single value.
func canonicalJSON(payload []byte) (string, bool) {
	dec := json.NewDecoder(bytes.NewReader(payload))
	dec.UseNumber()
	var value any
	if err := dec.Decode(&value); err != nil {
		return "", false
	}
	// Exactly one JSON value: a second Decode must reach end of input.
	// This rejects every trailing JSON token, including a stray ']' or '}'
	// that Decoder.More would accept because it only looks for array or
	// object continuation tokens.
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return "", false // trailing content after the single JSON value
	}
	canonical, err := canonicalForm(value)
	if err != nil {
		return "", false
	}
	return canonical, true
}

// canonicalForm renders one decoded JSON value in canonical JSON form:
// object keys are sorted at every nesting level, array order is preserved,
// strings are JSON-quoted, booleans and null render as true/false/null, and
// numbers render as their exact canonical decimal value
// (canonicalNumber). The output is byte-stable for JSONB-equivalent values
// and is itself a valid JSON document.
func canonicalForm(value any) (string, error) {
	switch node := value.(type) {
	case nil:
		return "null", nil
	case bool:
		if node {
			return "true", nil
		}
		return "false", nil
	case string:
		quoted, err := json.Marshal(node)
		if err != nil {
			return "", err
		}
		return string(quoted), nil
	case json.Number:
		canonical, ok := canonicalNumber(node)
		if !ok {
			return "", fmt.Errorf("number %q is not exactly renderable", node)
		}
		return canonical, nil
	case map[string]any:
		keys := make([]string, 0, len(node))
		for key := range node {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		var buf bytes.Buffer
		buf.WriteByte('{')
		for i, key := range keys {
			if i > 0 {
				buf.WriteByte(',')
			}
			quoted, err := json.Marshal(key)
			if err != nil {
				return "", err
			}
			buf.Write(quoted)
			buf.WriteByte(':')
			child, err := canonicalForm(node[key])
			if err != nil {
				return "", err
			}
			buf.WriteString(child)
		}
		buf.WriteByte('}')
		return buf.String(), nil
	case []any:
		var buf bytes.Buffer
		buf.WriteByte('[')
		for i, child := range node {
			if i > 0 {
				buf.WriteByte(',')
			}
			rendered, err := canonicalForm(child)
			if err != nil {
				return "", err
			}
			buf.WriteString(rendered)
		}
		buf.WriteByte(']')
		return buf.String(), nil
	default:
		return "", fmt.Errorf("unsupported decoded JSON value of type %T", node)
	}
}

// maxCanonicalExponent bounds the magnitude of the decimal exponent that
// canonicalNumber renders exactly. PostgreSQL JSONB stores numbers as
// numerics whose scale fits a smallint, so every value a JSONB column can
// hold is orders of magnitude inside this bound; the guard is purely
// defensive against a literal that is not JSONB-storable.
const maxCanonicalExponent = 1 << 20

// canonicalNumber renders a JSON number literal as the exact canonical
// decimal form of its mathematical value: the significant digits with an
// exact decimal point, no exponent, no trailing zeros, no leading zeros,
// and a single spelling for zero. The form is a function of the value
// alone, not of the literal's spelling, so 1, 1.0, and 1e0 all render as
// "1", -0 renders as "0", and long high-precision decimals are preserved
// digit-for-digit, without any float64 rounding. This mirrors PostgreSQL
// JSONB numeric equality, where 1 == 1.0 == 1e0 and 0 == -0. It reports
// false only for a literal that is not exactly renderable (an exponent
// beyond int64 or beyond the JSONB-storable range).
func canonicalNumber(n json.Number) (string, bool) {
	s := string(n)
	sign := ""
	if strings.HasPrefix(s, "-") {
		sign = "-"
		s = s[1:]
	}
	var exponent int64
	if i := strings.IndexAny(s, "eE"); i >= 0 {
		e, err := strconv.ParseInt(s[i+1:], 10, 64)
		if err != nil {
			return "", false // exponent beyond int64
		}
		exponent = e
		s = s[:i]
	}
	fractionDigits := 0
	if i := strings.IndexByte(s, '.'); i >= 0 {
		fractionDigits = len(s) - i - 1
		s = s[:i] + s[i+1:]
	}
	digits := strings.TrimLeft(s, "0")
	if digits == "" {
		// Zero: sign and exponent are irrelevant, so 0 == -0 == 0.0 == 0e9.
		return "0", true
	}
	decimalPoint := exponent - int64(fractionDigits)
	for strings.HasSuffix(digits, "0") {
		digits = digits[:len(digits)-1]
		decimalPoint++
	}
	if decimalPoint > maxCanonicalExponent || decimalPoint < -maxCanonicalExponent {
		return "", false // not exactly renderable within the JSONB range
	}
	if decimalPoint >= 0 {
		return sign + digits + strings.Repeat("0", int(decimalPoint)), true
	}
	shift := -decimalPoint
	if int64(len(digits)) > shift {
		cut := len(digits) - int(shift)
		return sign + digits[:cut] + "." + digits[cut:], true
	}
	return sign + "0." + strings.Repeat("0", int(shift)-len(digits)) + digits, true
}
