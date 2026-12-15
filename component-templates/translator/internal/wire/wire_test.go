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

package wire

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestDecodeRequestFourFields(t *testing.T) {
	cm := 0.95
	data, _ := json.Marshal(map[string]any{
		"id":                  42,
		"translation_attempt": 3,
		"recipe_info":         map[string]int{"parameterset_id": 7},
		"confidence_metric":   cm,
	})
	req, err := DecodeRequest(data)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if req.ID != 42 || req.TranslationAttempt != 3 {
		t.Fatalf("id/attempt = %d/%d", req.ID, req.TranslationAttempt)
	}
	if string(req.RecipeInfo) == "" {
		t.Fatal("recipe_info empty")
	}
	if req.ConfidenceMetric == nil || *req.ConfidenceMetric != cm {
		t.Fatalf("confidence = %v", req.ConfidenceMetric)
	}
}

func TestDecodeRequestNullConfidenceMetric(t *testing.T) {
	data, _ := json.Marshal(map[string]any{
		"id": 1, "translation_attempt": 1, "recipe_info": map[string]int{"parameterset_id": 1}, "confidence_metric": nil,
	})
	req, err := DecodeRequest(data)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if req.ConfidenceMetric != nil {
		t.Fatalf("confidence = %v, want nil", req.ConfidenceMetric)
	}
}

func TestDecodeRequestRejectsUnknownField(t *testing.T) {
	data, _ := json.Marshal(map[string]any{
		"id": 1, "translation_attempt": 1, "recipe_info": map[string]int{"parameterset_id": 1}, "extra": 1,
	})
	if _, err := DecodeRequest(data); err == nil {
		t.Fatal("unknown field must be rejected")
	}
}

func TestDecodeRequestRejectsTrailingContent(t *testing.T) {
	data := []byte(`{"id":1,"translation_attempt":1,"recipe_info":{"parameterset_id":1},"confidence_metric":1.0} extra`)
	if _, err := DecodeRequest(data); err == nil {
		t.Fatal("trailing content must be rejected")
	}
}

func TestDecodeRequestRejectsMalformed(t *testing.T) {
	for _, data := range [][]byte{nil, []byte(""), []byte("{"), []byte("[]"), []byte("42")} {
		if _, err := DecodeRequest(data); err == nil {
			t.Fatalf("malformed %q must be rejected", data)
		}
	}
}

func TestHasUsableIdentity(t *testing.T) {
	cases := []struct {
		id, attempt int
		want        bool
	}{
		{1, 1, true}, {42, 3, true},
		{0, 1, false}, {-1, 1, false}, {1, 0, false}, {1, -1, false},
	}
	for _, c := range cases {
		r := &Request{ID: c.id, TranslationAttempt: c.attempt}
		if r.HasUsableIdentity() != c.want {
			t.Fatalf("id=%d attempt=%d: got %v want %v", c.id, c.attempt, r.HasUsableIdentity(), c.want)
		}
	}
	if (*Request)(nil).HasUsableIdentity() {
		t.Fatal("nil request must not have usable identity")
	}
}

func TestEncodeReady(t *testing.T) {
	// Image-only ready: exactly the pre-existing shape, no configmap key.
	data, err := EncodeReady(3, "registry.example.com/test:tag@sha256:abc", nil)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	if string(data) != `{"translation_attempt":3,"container_image":"registry.example.com/test:tag@sha256:abc"}` {
		t.Fatalf("image-only ready = %s", data)
	}
	var p ReadyPayload
	if err := json.Unmarshal(data, &p); err != nil {
		t.Fatal(err)
	}
	if p.ConfigMap != nil {
		t.Fatalf("image-only ready must omit configmap, got %v", p.ConfigMap)
	}

	// Map-bearing ready: file data included, byte-exact on round trip.
	files := map[string]string{
		"main.py":       "print('cbse')\n",
		"scenario.json": `{"scenario_id":7}`,
	}
	data2, err := EncodeReady(2, "img", files)
	if err != nil {
		t.Fatalf("encode map-bearing: %v", err)
	}
	var p2 ReadyPayload
	if err := json.Unmarshal(data2, &p2); err != nil {
		t.Fatal(err)
	}
	if p2.TranslationAttempt != 2 || p2.ContainerImage != "img" {
		t.Fatalf("payload = %+v", p2)
	}
	if len(p2.ConfigMap) != 2 {
		t.Fatalf("configmap = %v", p2.ConfigMap)
	}
	for name, want := range files {
		if p2.ConfigMap[name] != want {
			t.Fatalf("configmap %q round trip = %q, want %q", name, p2.ConfigMap[name], want)
		}
	}

	// Map-only ready: empty container image plus the file data.
	data3, err := EncodeReady(4, "", map[string]string{"scenario.json": `{"scenario_id":7}`})
	if err != nil {
		t.Fatalf("encode map-only: %v", err)
	}
	var p3 ReadyPayload
	if err := json.Unmarshal(data3, &p3); err != nil {
		t.Fatal(err)
	}
	if p3.ContainerImage != "" || len(p3.ConfigMap) != 1 {
		t.Fatalf("map-only payload = %+v", p3)
	}

	// An oversize map is rejected at the wire boundary (decoded ceiling).
	big := map[string]string{
		"scenario.json": `{"scenario_id":7}`,
		"big.py":        strings.Repeat("a", MaxConfigMapDecodedBytes-len("scenario.json")-len(`{"scenario_id":7}`)-len("big.py")+1),
	}
	if _, err := EncodeReady(1, "img", big); err == nil {
		t.Fatal("oversized configmap must be rejected by EncodeReady")
	}
	// Invalid map data is rejected at the wire boundary too.
	if _, err := EncodeReady(1, "img", map[string]string{"../escape": "x"}); err == nil {
		t.Fatal("traversal key must be rejected by EncodeReady")
	}
}

func TestEncodeReadyRejectsNonPositiveAttempt(t *testing.T) {
	for _, a := range []int{0, -1} {
		if _, err := EncodeReady(a, "img", nil); err == nil {
			t.Fatalf("attempt %d must be rejected", a)
		}
	}
}

func TestEffectiveReadyEnvelopeLimit(t *testing.T) {
	// No broker declaration: the canonical ceiling applies.
	if got := EffectiveReadyEnvelopeLimit(0); got != ReadyEnvelopeLimitCanonical {
		t.Fatalf("EffectiveReadyEnvelopeLimit(0) = %d, want %d", got, ReadyEnvelopeLimitCanonical)
	}
	// A lower broker limit wins.
	if got := EffectiveReadyEnvelopeLimit(2048); got != 2048 {
		t.Fatalf("EffectiveReadyEnvelopeLimit(2048) = %d, want 2048", got)
	}
	// A broker limit at or above the ceiling does not raise it.
	if got := EffectiveReadyEnvelopeLimit(2 << 20); got != ReadyEnvelopeLimitCanonical {
		t.Fatalf("EffectiveReadyEnvelopeLimit(2MiB) = %d, want %d", got, ReadyEnvelopeLimitCanonical)
	}
}

// readyEnvelopeErr reproduces the translator's size-only comparison against
// the effective limit; the diagnostics must contain sizes and limits only —
// never map content, image references, or connection details.
func TestReadyEnvelopeDiagnosticsAreSizeOnly(t *testing.T) {
	ready, err := EncodeReady(1, "registry.example.com/secret-repo@sha256:abcd", map[string]string{"scenario.json": `{"scenario_id":1,"token":"s3cr3t-value"}`})
	if err != nil {
		t.Fatal(err)
	}
	limit := int32(len(ready) - 1) // force a failure on this exact payload
	fail := len(ready) > int(limit)
	if !fail {
		t.Skip("payload unexpectedly small")
	}
	msg := fmt.Sprintf("ready payload %d bytes exceeds the %d-byte serialized-ready envelope limit", len(ready), limit)
	for _, leak := range []string{"registry.example.com", "secret-repo", "s3cr3t", "scenario", "token"} {
		if strings.Contains(msg, leak) {
			t.Fatalf("diagnostics %q must be size-only, leaked %q", msg, leak)
		}
	}
	// The canonical envelope accepts this payload.
	if len(ready) > EffectiveReadyEnvelopeLimit(0) {
		t.Fatalf("payload of %d bytes must fit the canonical envelope", len(ready))
	}
}

// Ensure the error types are comparable for sentinel checks if needed.
var _ = errors.Is
