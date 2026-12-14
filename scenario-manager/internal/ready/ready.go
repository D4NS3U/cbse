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

// Package ready implements the alpha4 Translator-ready workflow as a
// communication.TranslatorReadyHandler. The workflow owns the semantic
// decision for one Translator ready message after the transport adapter has
// validated subject shape, JSON payload shape, and the serialized-ready
// envelope limit and applied the lifecycle gate.
//
// The requested artifact output mode is read from the scenario's persisted
// recipe (recipe_info.artifact_mode; an absent field is the legacy image
// default). It is never inferred from the returned artifacts or by comparing
// image digests:
//
//   - image (explicit or legacy): the ready must carry the Translator-produced
//     digest and no configmap. The digest is validated with
//     registry.ValidateDigestImage and must match the live experiment's
//     spec.translator.repository; the accepted outcome stores the digest and
//     SQL NULL for the configmap.
//   - configmap: the ready must carry validated flat file data. The effective
//     runner image is the exact experiment base digest
//     (spec.translator.baseimage), never an arbitrary returned image, and the
//     generated-repository check does not apply to it. The accepted outcome
//     stores the base digest and the validated file data.
//   - both: the ready must carry validated flat file data AND a digest in the
//     authorized generated repository; the accepted outcome stores both.
//
// An invalid supplied artifact (a configmap for an image recipe, a missing
// artifact a mode requires, an unsafe filename, or an oversized payload) is
// permanent poison: the ready is ACKed without a database mutation, and the
// mode is never silently downgraded. A ready carrying neither artifact is the
// no-outcome case: the attempt-consuming recovery path through
// persistence.MarkScenarioTranslationAttemptFailed (Created retry below the
// limit, Failed at the limit), identical across all modes, and never a
// map-only ready.
//
// A stale translation attempt (the row is no longer Scheduled for the exact
// attempt) or an identity mismatch is permanent poison: the workflow returns
// TranslatorReadyHandled so the adapter ACKs without a database mutation or
// Job creation. A transient database or Kubernetes lookup failure returns
// TranslatorReadyRetry so the adapter NAKs for redelivery.
package ready

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	experimentalpha4 "github.com/D4NS3U/cbse/experiment-operator/api/alpha4"
	"github.com/D4NS3U/cbse/scenario-manager/internal/communication"
	"github.com/D4NS3U/cbse/scenario-manager/internal/persistence"
	"github.com/D4NS3U/cbse/scenario-manager/internal/registry"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// MaxConfigMapDecodedBytes is the inclusive ceiling on the sum of the UTF-8
// byte lengths of all configmap filenames and file contents (512 KiB).
// It is independent of the serialized-ready envelope limit.
const MaxConfigMapDecodedBytes = 524288 // 512 KiB

// maxConfigMapKeyLen is the inclusive ceiling on a single configmap filename
// in UTF-8 bytes (the Kubernetes ConfigMap key length bound the accepted data
// must survive materialization).
const maxConfigMapKeyLen = 253

// Handler is the alpha4 Translator-ready workflow. It fetches the live
// experiment for the repository match, validates the ready image, and applies
// the guarded persistence transition. It satisfies the
// communication.TranslatorReadyHandler func type via its Handle method.
type Handler struct {
	k8s         client.Client
	db          persistence.DB
	maxAttempts int
}

// NewHandler returns a ready-workflow handler. k8s must have a scheme that knows
// the alpha4 SimulationExperiment. maxAttempts is the shared
// SCENARIO_MANAGER_TRANS_MAX_ATTEMPTS policy; the caller loads it once via
// translatorconfig.LoadMaxAttempts so the handler does not re-read the
// environment per message.
func NewHandler(k8s client.Client, db persistence.DB, maxAttempts int) *Handler {
	return &Handler{k8s: k8s, db: db, maxAttempts: maxAttempts}
}

// Handle applies the semantic Translator-ready workflow to one validated ready
// message. It returns TranslatorReadyHandled for every terminal semantic
// outcome (transition, duplicate, stale, or poison) and TranslatorReadyRetry
// only for a transient dependency failure.
func (h *Handler) Handle(ctx context.Context, ready communication.TranslatorReadyMessage) communication.TranslatorReadyHandlingResult {
	if h == nil {
		return communication.TranslatorReadyHandlingResult{Status: communication.TranslatorReadyRetry, Reason: "ready handler is nil"}
	}
	image := strings.TrimSpace(ready.ContainerImage)

	// Fetch the live experiment for the repository match (image and both
	// modes) and the base digest (configmap mode). The transport adapter
	// already applied lifecycle.AdmitExperiment and only invokes the handler
	// for an admitted (live, non-deleting, InProgress) experiment; a NotFound
	// here is a race where the experiment disappeared between the adapter gate
	// and this fetch, which is permanent poison (ACK, no mutation). A
	// transient lookup error is retryable (NAK).
	exp := &experimentalpha4.SimulationExperiment{}
	if err := h.k8s.Get(ctx, types.NamespacedName{Namespace: ready.ProjectNamespace, Name: ready.ProjectName}, exp); err != nil {
		if apierrors.IsNotFound(err) {
			return communication.TranslatorReadyHandlingResult{Status: communication.TranslatorReadyHandled, Reason: "experiment gone: poison ready"}
		}
		return communication.TranslatorReadyHandlingResult{Status: communication.TranslatorReadyRetry, Reason: fmt.Sprintf("fetch experiment: %v", err)}
	}

	// The requested mode is read from the scenario's persisted recipe, never
	// inferred from the returned artifacts. An absent row is poison (ACK, no
	// mutation); a transient read failure is retryable (NAK).
	recipeInfo, found, err := persistence.LoadScenarioRecipeInfo(ctx, h.db, ready.ScenarioID)
	if err != nil {
		return communication.TranslatorReadyHandlingResult{Status: communication.TranslatorReadyRetry, Reason: fmt.Sprintf("load recipe info: %v", err)}
	}
	if !found {
		return communication.TranslatorReadyHandlingResult{Status: communication.TranslatorReadyHandled, Reason: "scenario gone: poison ready"}
	}
	mode, err := communication.RecipeInfoArtifactMode(recipeInfo)
	if err != nil {
		return communication.TranslatorReadyHandlingResult{Status: communication.TranslatorReadyHandled, Reason: fmt.Sprintf("invalid persisted recipe_info: %v", err)}
	}

	// Neither artifact supplied: the no-outcome case. The existing
	// attempt-consuming recovery applies, identical across all modes, and is
	// distinct from a valid map-only ready (which carries file data).
	if image == "" && len(ready.ConfigMap) == 0 {
		return h.handleEmptyImage(ctx, ready)
	}

	switch mode {
	case communication.ArtifactModeImage:
		if len(ready.ConfigMap) > 0 {
			return poison("image-only recipe: configmap supplied for a recipe that requested only the image; the mode is never downgraded")
		}
		return h.handleImage(ctx, ready, image, exp, nil)
	case communication.ArtifactModeConfigMap:
		if len(ready.ConfigMap) == 0 {
			return poison("configmap-only recipe: no file data supplied; the ready is not a valid map-only outcome")
		}
		if err := validateConfigMapData(ready.ConfigMap); err != nil {
			return poison(fmt.Sprintf("configmap-only recipe: invalid file data: %v", err))
		}
		// The effective runner image is the exact experiment base digest, not
		// an arbitrary returned image; the generated-repository check does not
		// apply to it.
		base := strings.TrimSpace(exp.Spec.Translator.BaseImage)
		if err := registry.ValidateDigestImage(base); err != nil {
			return poison(fmt.Sprintf("spec.translator.baseimage is not a usable digest reference: %v", err))
		}
		return h.accept(ctx, ready, base, ready.ConfigMap)
	case communication.ArtifactModeBoth:
		if len(ready.ConfigMap) == 0 {
			return poison("both-mode recipe: no file data supplied")
		}
		if err := validateConfigMapData(ready.ConfigMap); err != nil {
			return poison(fmt.Sprintf("both-mode recipe: invalid file data: %v", err))
		}
		if image == "" {
			return poison("both-mode recipe: no image digest supplied")
		}
		return h.handleImage(ctx, ready, image, exp, ready.ConfigMap)
	default:
		return poison(fmt.Sprintf("unknown artifact mode %q", mode))
	}
}

// poison builds the permanent-poison handling result (Handled, so the adapter
// ACKs without a database mutation or Job creation).
func poison(reason string) communication.TranslatorReadyHandlingResult {
	return communication.TranslatorReadyHandlingResult{Status: communication.TranslatorReadyHandled, Reason: reason}
}

// validateConfigMapData applies the accepted file-data contract to a decoded
// configmap: a nonempty flat map of UTF-8 filenames to text, with safe keys
// (no path separators, traversal names, NUL, or control characters; bounded
// length) and values free of NUL bytes (JSONB representability), and a total
// decoded size within the inclusive ceiling. Diagnostics report sizes and key
// safety, never file bodies.
func validateConfigMapData(m map[string]string) error {
	if len(m) == 0 {
		return errors.New("configmap is empty")
	}
	total := 0
	for key, value := range m {
		if err := validateConfigMapKey(key); err != nil {
			return err
		}
		if strings.ContainsRune(value, '\x00') {
			return fmt.Errorf("configmap value for key %q contains a NUL byte (not JSONB-representable)", key)
		}
		if !utf8.ValidString(value) {
			return fmt.Errorf("configmap value for key %q is not valid UTF-8", key)
		}
		total += len(key) + len(value)
	}
	if total > MaxConfigMapDecodedBytes {
		return fmt.Errorf("configmap decoded size %d bytes exceeds the %d-byte limit", total, MaxConfigMapDecodedBytes)
	}
	return nil
}

// validateConfigMapKey applies the key/path-safety contract to one filename:
// nonempty, valid UTF-8, no NUL or control characters, no path separators,
// no traversal names ("." and ".."), and within the length bound.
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

// handleEmptyImage applies the attempt-consuming recovery path for a Translator
// that returned no usable image. It never refunds the attempt. A false result
// is a stale no-op (the row was no longer Scheduled for the exact attempt),
// which is still a terminal Handled outcome.
func (h *Handler) handleEmptyImage(ctx context.Context, ready communication.TranslatorReadyMessage) communication.TranslatorReadyHandlingResult {
	changed, finalState, err := persistence.MarkScenarioTranslationAttemptFailed(ctx, h.db, ready.ScenarioID, ready.TranslationAttempt, h.maxAttempts)
	if err != nil {
		return communication.TranslatorReadyHandlingResult{Status: communication.TranslatorReadyRetry, Reason: fmt.Sprintf("db recovery failed for empty image: %v", err)}
	}
	reason := "empty container image classified as poison ready"
	if changed {
		reason = fmt.Sprintf("empty container image consumed attempt; scenario -> %s", finalState)
	} else {
		reason = "empty container image stale or already handled"
	}
	return communication.TranslatorReadyHandlingResult{Status: communication.TranslatorReadyHandled, Reason: reason}
}

// handleImage validates the digest and repository match, then applies the
// guarded Scheduled -> StartingRunners transition with the accepted configmap
// (nil for the image-only recipe, the validated file data for the both-mode
// recipe). An invalid digest or a repository mismatch is permanent poison
// (Handled, ACK, no persistence, no Job). A false transition is a stale
// attempt (Handled, ACK, no mutation). A transient DB error is retryable
// (Retry, NAK).
func (h *Handler) handleImage(ctx context.Context, ready communication.TranslatorReadyMessage, image string, exp *experimentalpha4.SimulationExperiment, configMap map[string]string) communication.TranslatorReadyHandlingResult {
	if err := registry.ValidateDigestImage(image); err != nil {
		return poison(fmt.Sprintf("invalid digest: poison: %v", err))
	}
	repo, err := registry.RepositoryFromDigest(image)
	if err != nil {
		return poison(fmt.Sprintf("repository from digest: poison: %v", err))
	}
	if repo != exp.Spec.Translator.Repository {
		return poison(fmt.Sprintf("repository %q != spec.translator.repository %q: poison", repo, exp.Spec.Translator.Repository))
	}
	return h.accept(ctx, ready, image, configMap)
}

// accept serializes the accepted file data (nil means SQL NULL — no mount) and
// applies the attempt-guarded Scheduled -> StartingRunners transition that
// stores the effective digest, the configmap, and the state atomically. A
// false transition means the row was no longer an eligible Scheduled attempt
// for the exact attempt (a duplicate or stale ready must not replace the
// first accepted outcome): the ready is handled without a mutation. A
// transient DB error is retryable (Retry, NAK).
func (h *Handler) accept(ctx context.Context, ready communication.TranslatorReadyMessage, image string, configMap map[string]string) communication.TranslatorReadyHandlingResult {
	var configBytes []byte
	if configMap != nil {
		b, err := json.Marshal(configMap)
		if err != nil {
			// A validated flat map of UTF-8 strings cannot fail to marshal;
			// treat it as a transient dependency failure anyway.
			return communication.TranslatorReadyHandlingResult{Status: communication.TranslatorReadyRetry, Reason: fmt.Sprintf("marshal accepted configmap: %v", err)}
		}
		configBytes = b
	}
	ok, err := persistence.MarkScenarioStartingRunners(ctx, h.db, ready.ScenarioID, ready.TranslationAttempt, image, configBytes)
	if err != nil {
		return communication.TranslatorReadyHandlingResult{Status: communication.TranslatorReadyRetry, Reason: fmt.Sprintf("db update failed: %v", err)}
	}
	if !ok {
		return communication.TranslatorReadyHandlingResult{Status: communication.TranslatorReadyHandled, Reason: "stale translation attempt: poison"}
	}
	reason := "scenario -> StartingRunners"
	if configMap != nil {
		reason = "scenario -> StartingRunners (configmap accepted)"
	}
	return communication.TranslatorReadyHandlingResult{Status: communication.TranslatorReadyHandled, Reason: reason}
}
