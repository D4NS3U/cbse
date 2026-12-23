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

// Package wire defines the alpha4 translation request and ready-message JSON
// payloads the reference Translator framework decodes and publishes. The
// four-field request and the ready message match the Scenario Manager wire
// contract exactly.
//
// Request:
//
//	{"id": <positive int>, "translation_attempt": <positive int>,
//	 "recipe_info": <object>, "confidence_metric": <number|null>}
//
// Ready (image-only and legacy shape, byte-identical to the pre-map contract):
//
//	{"translation_attempt": <positive int>, "container_image": "<digest ref>"}
//
// Ready with accepted ConfigMap file data (configmap-only and both modes)
// carries the flat configmap object of UTF-8 filename to text:
//
//	{"translation_attempt": <positive int>, "container_image": "<ref or empty>",
//	 "configmap": {"<filename>": "<text>", ...}}
//
// The configmap field is omitted for the image-only ready so the existing
// wire shape is preserved exactly. A map-only ready carries an empty
// container_image (the effective runner image is the experiment base digest
// resolved by the Scenario Manager, never a Translator-produced artifact).
//
// Decoding is strict: unknown fields and trailing JSON tokens are rejected so a
// malformed or shape-incompatible request is detected before any workspace or
// generator work. A request that fails strict decoding, or that carries a
// non-positive id or translation_attempt, has no usable attempt identity and is
// treated as raw poison: the framework ACKs it without creating an outcome
// marker or publishing a ready message. A request with usable identity but a
// bad recipe_info is a generator-input failure handled through the empty-image
// workflow.
//
// Two independent inclusive size ceilings bound the file-data ready before
// publication (see ReadyEnvelopeLimitCanonical, MaxConfigMapDecodedBytes, and
// EffectiveReadyEnvelopeLimit): a lower broker or stream limit wins, and an
// oversized outcome is rejected with a size-only diagnostic — the framework
// never switches artifact modes as a fallback.
package wire

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"unicode/utf8"
)

// Request is the four-field translation request payload.
type Request struct {
	ID                 int             `json:"id"`
	TranslationAttempt int             `json:"translation_attempt"`
	RecipeInfo         json.RawMessage `json:"recipe_info"`
	ConfidenceMetric   *float64        `json:"confidence_metric"`
}

// ReadyPayload is the ready-message payload. ConfigMap is the accepted
// translator file data (UTF-8 filename to text); it is omitted when the ready
// carries no file data (the image-only and legacy ready shapes).
type ReadyPayload struct {
	TranslationAttempt int               `json:"translation_attempt"`
	ContainerImage     string            `json:"container_image"`
	ConfigMap          map[string]string `json:"configmap,omitempty"`
}

// ReadyEnvelopeLimitCanonical is the inclusive application-level ceiling on
// the complete ready message as serialized on the wire (1 MiB, including JSON
// escaping). A lower broker or stream limit wins; the framework never raises
// infrastructure limits.
const ReadyEnvelopeLimitCanonical = 1 << 20 // 1,048,576 bytes

// MaxConfigMapDecodedBytes is the inclusive ceiling on the sum of the UTF-8
// byte lengths of all configmap filenames and file contents (512 KiB). It is
// independent of the serialized-ready envelope limit.
const MaxConfigMapDecodedBytes = 524288 // 512 KiB

// maxConfigMapKeyLen is the inclusive ceiling on a single configmap filename
// in UTF-8 bytes (the Kubernetes ConfigMap key length bound the accepted data
// must survive materialization).
const maxConfigMapKeyLen = 253

// EffectiveReadyEnvelopeLimit resolves the ready envelope limit against the
// broker/stream limit: the canonical 1 MiB, or the broker limit when it is
// configured (positive) and lower. A lower broker or stream limit wins.
func EffectiveReadyEnvelopeLimit(brokerLimit int32) int {
	if brokerLimit > 0 && int(brokerLimit) < ReadyEnvelopeLimitCanonical {
		return int(brokerLimit)
	}
	return ReadyEnvelopeLimitCanonical
}

// DecodedConfigMapSize returns the sum of the UTF-8 byte lengths of all
// filenames and file contents in m (the decoded map size the
// MaxConfigMapDecodedBytes ceiling bounds).
func DecodedConfigMapSize(m map[string]string) int {
	total := 0
	for k, v := range m {
		total += len(k) + len(v)
	}
	return total
}

// ValidateConfigMap applies the accepted file-data contract to a configmap:
// a nonempty flat map of UTF-8 filenames to text, with safe keys (nonempty,
// within the length bound, valid UTF-8, no path separators, traversal names,
// NUL or control characters) and values that are valid UTF-8 without NUL
// bytes, within the decoded-size ceiling. Diagnostics report sizes and key
// shapes only, never file bodies.
func ValidateConfigMap(m map[string]string) error {
	if len(m) == 0 {
		return errors.New("configmap is empty")
	}
	for k, v := range m {
		if err := validateConfigMapKey(k); err != nil {
			return err
		}
		if !utf8.ValidString(v) {
			return fmt.Errorf("configmap value for key %q is not valid UTF-8", k)
		}
		for _, r := range v {
			if r == '\x00' {
				return fmt.Errorf("configmap value for key %q contains a NUL byte (not JSONB-representable)", k)
			}
		}
	}
	if total := DecodedConfigMapSize(m); total > MaxConfigMapDecodedBytes {
		return fmt.Errorf("configmap decoded size %d bytes exceeds the %d-byte limit", total, MaxConfigMapDecodedBytes)
	}
	return nil
}

// validateConfigMapKey applies the key/path-safety contract to one filename:
// nonempty, valid UTF-8, no NUL or control characters, no path separators, no
// traversal names ("." and ".."), and within the length bound.
func validateConfigMapKey(key string) error {
	if key == "" {
		return errors.New("configmap key must be non-empty")
	}
	if len(key) > maxConfigMapKeyLen {
		return fmt.Errorf("configmap key length %d bytes exceeds the %d-byte limit", len(key), maxConfigMapKeyLen)
	}
	if !utf8.ValidString(key) {
		return errors.New("configmap key is not valid UTF-8")
	}
	if key == "." || key == ".." {
		return fmt.Errorf("configmap key %q is an unsafe traversal name", key)
	}
	for _, r := range key {
		switch {
		case r == '/' || r == '\\':
			return errors.New("configmap key contains a path separator (unsafe filename)")
		case r == '\x00':
			return errors.New("configmap key contains a NUL byte")
		case r < 0x20 || r == 0x7f:
			return errors.New("configmap key contains a control character")
		}
	}
	return nil
}

// DecodeRequest strictly decodes a translation request payload. It rejects
// malformed JSON, unknown fields, and trailing tokens. It does NOT validate
// positivity of id or translation_attempt; the caller classifies the request
// after decoding.
func DecodeRequest(data []byte) (*Request, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var req Request
	if err := dec.Decode(&req); err != nil {
		return nil, fmt.Errorf("decode translation request: %w", err)
	}
	// Reject trailing tokens after the single object.
	var trailing json.RawMessage
	if err := dec.Decode(&trailing); err == nil {
		return nil, errors.New("decode translation request: unexpected trailing JSON content")
	} else if !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("decode translation request: %w", err)
	}
	return &req, nil
}

// HasUsableIdentity reports whether the decoded request carries a positive id
// and translation_attempt, the minimum identity needed to derive a ready
// subject and a deterministic registry tag. A request without usable identity
// is raw poison.
func (r *Request) HasUsableIdentity() bool {
	return r != nil && r.ID > 0 && r.TranslationAttempt > 0
}

// EncodeReady encodes a ready-message payload for publication. A success
// outcome carries a non-empty container_image (the digest reference); an
// empty-image failure outcome carries an empty container_image. A non-nil
// configMap adds the flat configmap object to the ready (the map-only and
// both-mode success shapes); a nil configMap leaves the ready in the exact
// two-field image-only shape. The caller is responsible for publishing an
// empty image only after an empty-failure outcome marker.
func EncodeReady(attempt int, containerImage string, configMap map[string]string) ([]byte, error) {
	if attempt <= 0 {
		return nil, fmt.Errorf("encode ready message: translation attempt must be positive")
	}
	if configMap != nil {
		if err := ValidateConfigMap(configMap); err != nil {
			return nil, fmt.Errorf("encode ready message: %w", err)
		}
	}
	payload := ReadyPayload{TranslationAttempt: attempt, ContainerImage: containerImage, ConfigMap: configMap}
	data, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("encode ready message: %w", err)
	}
	return data, nil
}
