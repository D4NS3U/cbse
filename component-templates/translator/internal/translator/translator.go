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

// Package translator is the reference Translator framework orchestrator. It
// owns request consumption and validation, serial delivery, workspace
// lifecycle, BuildKit admission, generation, mode-branched workflow, build
// and push, registry digest and OCI annotation verification, ready
// publication, and request acknowledgement.
//
// The requested artifact output mode (image, configmap, both) is resolved
// from the recipe before any generation work and branches the workflow:
//
//   - image: the existing generate, build+push, and digest verification
//     path; the ready carries the generated digest reference and no
//     configmap (the pre-map wire shape, unchanged).
//   - configmap: generation writes the map data only. No BuildKit build, no
//     push, and no generated-image lookup of any kind; the ready carries the
//     accepted file data and an empty container image (the effective runner
//     image is the experiment base digest resolved by the Scenario Manager).
//   - both: the full image path plus the map data (scenario parameters
//     only); the ready carries the generated digest reference and the file
//     data. The image never bakes a competing scenario copy.
//
// The whole translation attempt is the replay unit. The durable outcome
// marker persists the exact accepted file bytes and, for the image-bearing
// modes, the accepted digest; a valid retained marker is republished
// byte-for-byte (the same image reference and file data) without
// regeneration or rebuild. A successfully pushed image is never rebuilt. A
// recovered digest is paired only with the workspace map bytes from the
// same generation; a missing or mismatched map is a rejected
// non-recoverable outcome, never a partial success.
//
// The two independent inclusive size ceilings are enforced before
// publication: the 512 KiB decoded map ceiling at generation and marker
// time, and the 1 MiB serialized-ready envelope ceiling (a lower
// broker/stream limit wins) before any ready publish. An oversized outcome
// is rejected with a size-only diagnostic and no automatic mode switch.
//
// The orchestrator depends on narrow seams (messaging.Consumer/Publisher/
// Manager, generator.Generator, a registry verifier, BuildKit solve/list
// functions, and a filesystem workspace) so the full request protocol is
// unit-testable with fakes and no real NATS, BuildKit, or registry.
package translator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/D4NS3U/cbse/component-templates/translator/internal/buildkit"
	"github.com/D4NS3U/cbse/component-templates/translator/internal/config"
	"github.com/D4NS3U/cbse/component-templates/translator/internal/generator"
	"github.com/D4NS3U/cbse/component-templates/translator/internal/imageref"
	"github.com/D4NS3U/cbse/component-templates/translator/internal/messaging"
	"github.com/D4NS3U/cbse/component-templates/translator/internal/registry"
	"github.com/D4NS3U/cbse/component-templates/translator/internal/subject"
	"github.com/D4NS3U/cbse/component-templates/translator/internal/wire"
	"github.com/D4NS3U/cbse/component-templates/translator/internal/workspace"
)

// registryClient is the registry seam the orchestrator needs: verify the tag,
// repository, and identity annotations and return the digest, distinguishing a
// not-found tag (permits generation) from other resolution failures.
type registryClient interface {
	VerifyAndResolve(ctx context.Context, tagRef, repo, uid string, scenarioID, attempt int) (string, error)
}

// Deps holds the replaceable dependencies. Production wires the real adapters;
// tests inject fakes.
type Deps struct {
	Config      *config.Config
	Workspace   *workspace.Workspace
	Generator   generator.Generator
	Registry    registryClient
	Solve       buildkit.SolveFunc
	ListWorkers buildkit.ListWorkersFunc
	Consumer    messaging.Consumer
	Publisher   messaging.Publisher
	Manager     messaging.Manager
	Logger      *log.Logger
	// InProgressInterval overrides the 30-second in-progress ack cadence for
	// tests. Zero defaults to messaging.InProgressInterval.
	InProgressInterval time.Duration
	// StreamMaxMsgSize reports the reconciled translator stream's configured
	// maximum message size (0 or a lookup failure-free absence means the
	// stream sets no limit). The ready envelope limit is the lower of the
	// canonical 1 MiB and this limit; a lower broker limit wins. Nil keeps
	// the canonical limit. A lookup error is transient (the request stays
	// unacknowledged for redelivery).
	StreamMaxMsgSize func(ctx context.Context) (int32, error)
}

// Translator is the reference framework orchestrator.
type Translator struct {
	deps Deps
	log  *log.Logger
}

// New returns a Translator wired to deps.
func New(deps Deps) *Translator {
	logger := deps.Logger
	if logger == nil {
		logger = log.Default()
	}
	return &Translator{deps: deps, log: logger}
}

// Run applies the BuildKit admission gate, creates or attaches the per-experiment
// request consumer, and consumes one request at a time until ctx is cancelled.
func (t *Translator) Run(ctx context.Context) error {
	if err := buildkit.AdmissionGate(ctx, t.deps.ListWorkers); err != nil {
		return fmt.Errorf("buildkit admission gate: %w", err)
	}
	if err := t.deps.Manager.EnsureConsumer(); err != nil {
		return fmt.Errorf("ensure consumer: %w", err)
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		msg, err := t.deps.Consumer.Fetch(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			t.log.Printf("translator: fetch error: %v", err)
			continue
		}
		if err := t.handle(ctx, msg); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			t.log.Printf("translator: request left unacknowledged for redelivery: %v", err)
		}
	}
}

// handle processes one request delivery through the full protocol and performs
// the server-ack itself. It returns nil after a terminal acknowledged outcome
// (success, empty-failure, or raw poison). A non-nil return means the request
// was left unacknowledged for JetStream redelivery (cancellation, marker write
// failure, ready-publication failure, or final-ack failure).
func (t *Translator) handle(ctx context.Context, msg messaging.Message) error {
	req, err := wire.DecodeRequest(msg.Data())
	if err != nil || !req.HasUsableIdentity() {
		// Raw poison: ACK without a ready message or outcome marker.
		t.log.Printf("translator: acknowledging raw poison: decode=%v", err)
		return msg.Ack()
	}
	scenarioID := req.ID
	attempt := req.TranslationAttempt
	readySubject := subject.ReadySubject(t.deps.Config.Namespace, t.deps.Config.Project, scenarioID)
	uid := t.deps.Config.ExperimentUID
	repo := t.deps.Config.Repository
	uidPrefix := imageref.UIDPrefix(uid)

	dir, err := t.deps.Workspace.EnsureAttemptDir(scenarioID, attempt)
	if err != nil {
		return err
	}

	// 1. Retained outcome marker: republish the exact ready message (the same
	// image reference and the same file data) without regeneration.
	if m, ok, err := workspace.ReadMarker(dir); err != nil {
		return err
	} else if ok {
		mode, merr := t.deps.Generator.Mode(ctx, req.RecipeInfo)
		if merr != nil {
			mode = "" // unresolvable request: trust the marker's own mode
		}
		if verr := workspace.ValidateMarker(m, uid, scenarioID, attempt, readySubject, mode); verr != nil {
			t.log.Printf("translator: discarding invalid retained marker: %v", verr)
			_ = workspace.RemoveBuildInput(dir)
		} else {
			return t.reuseMarker(ctx, dir, m, repo, msg)
		}
	}

	// 2. Resolve the requested artifact mode (no marker). The mode branches
	// the workflow before any registry lookup or build.
	mode, err := t.deps.Generator.Mode(ctx, req.RecipeInfo)
	if err != nil {
		// A bad recipe is a permanent generator-input failure with an
		// unresolvable mode (empty marker mode).
		t.log.Printf("translator: generator mode resolution failed scenario=%d attempt=%d: %v", scenarioID, attempt, err)
		return t.emptyFailure(ctx, dir, scenarioID, attempt, readySubject, uid, "", "generator", msg)
	}
	if mode == generator.ArtifactModeConfigMap {
		return t.handleConfigMapOnly(ctx, dir, scenarioID, attempt, readySubject, uid, req, msg, mode)
	}
	return t.handleImage(ctx, dir, scenarioID, attempt, readySubject, uid, repo, uidPrefix, req, msg, mode)
}

// handleConfigMapOnly runs the ConfigMap-only workflow: generation writes the
// map data only, so there is no BuildKit build, no push, and no
// generated-image lookup of any kind. The ready carries the accepted file
// data and an empty container image.
func (t *Translator) handleConfigMapOnly(ctx context.Context, dir string, scenarioID, attempt int, readySubject, uid string, req *wire.Request, msg messaging.Message, mode string) error {
	// Remove any stale generated input so a fresh generation writes a
	// complete map (stale map bytes are never paired with a new outcome).
	if workspace.BuildInputExists(dir) {
		if err := workspace.RemoveBuildInput(dir); err != nil {
			return err
		}
	}
	if err := t.generate(ctx, dir, scenarioID, attempt, req, msg, mode); err != nil {
		if errors.Is(err, context.Canceled) {
			return err // cancellation: leave unacked, no marker
		}
		t.log.Printf("translator: generator failed scenario=%d attempt=%d: %v", scenarioID, attempt, err)
		return t.emptyFailure(ctx, dir, scenarioID, attempt, readySubject, uid, mode, "generator", msg)
	}
	m, err := t.markerFromGeneratedMap(dir, scenarioID, attempt, readySubject, uid, mode, "", "")
	if err != nil {
		t.log.Printf("translator: generated map not publishable scenario=%d attempt=%d: %v", scenarioID, attempt, err)
		return t.emptyFailure(ctx, dir, scenarioID, attempt, readySubject, uid, mode, errClass(err), msg)
	}
	return t.finishSuccess(ctx, dir, *m, t.deps.Config.Repository, msg)
}

// handleImage runs the image-bearing workflows (image and both). It attempts
// registry-tag recovery for a lost success marker, then — when the tag is not
// recoverable — generates, builds and pushes, resolves and verifies the
// digest, and (both mode) pairs it with the workspace map bytes from the same
// generation.
func (t *Translator) handleImage(ctx context.Context, dir string, scenarioID, attempt int, readySubject, uid, repo, uidPrefix string, req *wire.Request, msg messaging.Message, mode string) error {
	tag := imageref.Tag(repo, uidPrefix, scenarioID, attempt)

	// 2. No marker: attempt registry-tag recovery (success-marker-loss path).
	digest, rerr := t.deps.Registry.VerifyAndResolve(ctx, tag, repo, uid, scenarioID, attempt)
	if rerr == nil {
		m, merr := t.successMarkerFromTagRecovery(dir, scenarioID, attempt, readySubject, uid, mode, tag, digest)
		if merr != nil {
			// Non-recoverable mismatch: the recovered digest is rejected
			// rather than paired with missing or changed map files. A
			// successfully pushed image is never rebuilt to work around a
			// lost map.
			t.log.Printf("translator: tag recovery mismatch scenario=%d attempt=%d: %v", scenarioID, attempt, merr)
			return t.emptyFailure(ctx, dir, scenarioID, attempt, readySubject, uid, mode, "artifact_recovery", msg)
		}
		return t.finishSuccess(ctx, dir, *m, repo, msg)
	}
	if !errors.Is(rerr, registry.ErrNotFound) {
		// Resolution error (not a clean not-found): confirmed empty-image outcome.
		return t.emptyFailure(ctx, dir, scenarioID, attempt, readySubject, uid, mode, "digest_resolution", msg)
	}

	// 3. No marker and no recoverable tag: recreate build input and generate.
	if workspace.BuildInputExists(dir) {
		if err := workspace.RemoveBuildInput(dir); err != nil {
			return err
		}
	}
	if err := t.generate(ctx, dir, scenarioID, attempt, req, msg, mode); err != nil {
		if errors.Is(err, context.Canceled) {
			return err // cancellation: leave unacked, no marker
		}
		t.log.Printf("translator: generator failed scenario=%d attempt=%d: %v", scenarioID, attempt, err)
		return t.emptyFailure(ctx, dir, scenarioID, attempt, readySubject, uid, mode, "generator", msg)
	}

	// 4. Build and push (exactly as today for image mode; the both mode
	// builds the same executable model, without a baked scenario copy).
	if err := t.runWithInProgress(ctx, msg, func(opCtx context.Context) error {
		_, err := buildkit.Build(opCtx, t.deps.Solve, buildkit.SolveOptions{
			BuildDir:    dir,
			Tag:         tag,
			Annotations: imageref.Annotations(uid, scenarioID, attempt),
		})
		return err
	}); err != nil {
		if errors.Is(err, context.Canceled) {
			return err
		}
		t.log.Printf("translator: build failed scenario=%d attempt=%d: %v", scenarioID, attempt, err)
		return t.emptyFailure(ctx, dir, scenarioID, attempt, readySubject, uid, mode, "build", msg)
	}

	// 5. Resolve the digest and verify the repository and identity annotations.
	digest, err := t.resolveWithInProgress(ctx, msg, tag, repo, uid, scenarioID, attempt)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return err
		}
		t.log.Printf("translator: digest resolution failed scenario=%d attempt=%d: %v", scenarioID, attempt, err)
		return t.emptyFailure(ctx, dir, scenarioID, attempt, readySubject, uid, mode, "digest_resolution", msg)
	}

	m, merr := t.markerFromGeneratedMap(dir, scenarioID, attempt, readySubject, uid, mode, tag, digest)
	if merr != nil {
		t.log.Printf("translator: generated map not publishable scenario=%d attempt=%d: %v", scenarioID, attempt, merr)
		return t.emptyFailure(ctx, dir, scenarioID, attempt, readySubject, uid, mode, errClass(merr), msg)
	}
	return t.finishSuccess(ctx, dir, *m, repo, msg)
}

// generate runs the generator under the in-progress ack loop and asserts the
// generator's reported mode matches the requested mode.
func (t *Translator) generate(ctx context.Context, dir string, scenarioID, attempt int, req *wire.Request, msg messaging.Message, mode string) error {
	genInput := generator.GenerationInput{
		ScenarioID:         scenarioID,
		TranslationAttempt: attempt,
		RecipeInfo:         req.RecipeInfo,
		ConfidenceMetric:   req.ConfidenceMetric,
		BaseImage:          t.deps.Config.BaseImage,
		Workspace:          dir,
		DetailDatabase:     t.deps.Config.DetailDB,
		ResultDatabase:     t.deps.Config.ResultDB,
	}
	return t.runWithInProgress(ctx, msg, func(opCtx context.Context) error {
		got, err := t.deps.Generator.Generate(opCtx, genInput)
		if err != nil {
			return err
		}
		if got != mode {
			return fmt.Errorf("generator mode mismatch: generated %q != requested %q", got, mode)
		}
		return nil
	})
}

// markerFromGeneratedMap assembles the success marker from the generated
// workspace: the exact map file bytes (configmap and both modes) plus the
// tag and digest for the image-bearing modes. A map-bearing mode without
// valid, publishable map data is an error (never a partial success).
func (t *Translator) markerFromGeneratedMap(dir string, scenarioID, attempt int, readySubject, uid, mode, tag, digest string) (*workspace.Marker, error) {
	m := workspace.Marker{
		Outcome: workspace.OutcomeSuccess, ScenarioID: scenarioID, Attempt: attempt,
		ReadySubject: readySubject, ExperimentUID: uid, Mode: mode, Tag: tag, Digest: digest,
	}
	if mode == generator.ArtifactModeConfigMap || mode == generator.ArtifactModeBoth {
		mapData, err := t.readAttemptMap(dir, scenarioID)
		if err != nil {
			return nil, err
		}
		m.ConfigMap = mapData
	}
	return &m, nil
}

// successMarkerFromTagRecovery assembles the success marker on the
// registry-tag recovery path (the success marker was lost after a successful
// push). The recovered digest is paired with the workspace map bytes only
// when they are present and consistent; a missing or mismatched map is a
// non-recoverable outcome.
func (t *Translator) successMarkerFromTagRecovery(dir string, scenarioID, attempt int, readySubject, uid, mode, tag, digest string) (*workspace.Marker, error) {
	m := workspace.Marker{
		Outcome: workspace.OutcomeSuccess, ScenarioID: scenarioID, Attempt: attempt,
		ReadySubject: readySubject, ExperimentUID: uid, Mode: mode, Tag: tag, Digest: digest,
	}
	if mode == generator.ArtifactModeBoth {
		mapData, err := t.readAttemptMap(dir, scenarioID)
		if err != nil {
			return nil, fmt.Errorf("recover both-mode outcome: %w", err)
		}
		m.ConfigMap = mapData
	}
	return &m, nil
}

// readAttemptMap reads the generated map data from the attempt workspace and
// validates it as publishable: nonempty, flat, safe UTF-8 filenames, within
// the decoded-size ceiling, and carrying the scenario.json for this scenario
// (the shared runner file contract).
func (t *Translator) readAttemptMap(dir string, scenarioID int) (map[string]string, error) {
	mapData, err := workspace.ReadMap(dir)
	if err != nil {
		return nil, err
	}
	if len(mapData) == 0 {
		return nil, errors.New("generated map data is empty")
	}
	if err := wire.ValidateConfigMap(mapData); err != nil {
		return nil, err
	}
	scenarioJSON, ok := mapData["scenario.json"]
	if !ok {
		return nil, errors.New("generated map data missing scenario.json")
	}
	var scenario struct {
		ScenarioID int `json:"scenario_id"`
	}
	if err := json.Unmarshal([]byte(scenarioJSON), &scenario); err != nil {
		return nil, fmt.Errorf("generated map scenario.json is invalid: %v", err)
	}
	if scenario.ScenarioID != scenarioID {
		return nil, fmt.Errorf("generated map scenario.json scenario_id %d != request %d", scenario.ScenarioID, scenarioID)
	}
	return mapData, nil
}

// errReadyLimitLookup marks a transient failure to read the effective
// serialized-ready envelope limit (the reconciled stream's configured maximum
// message size). It is not an outcome rejection: the request stays
// unacknowledged for redelivery, and no marker is written or replaced.
var errReadyLimitLookup = errors.New("read ready envelope limit")

// reuseMarker republishes the exact ready message from a valid retained
// marker, confirms publication, acknowledges the request, and removes the
// attempt workspace. If the retained outcome no longer fits under the
// effective serialized-ready envelope limit (for example a lowered broker
// limit), the success is rejected: it is replaced by the empty-failure
// outcome without a partial success and without regeneration. A transient
// limit-lookup failure leaves the retained marker intact and the request
// unacknowledged for redelivery.
func (t *Translator) reuseMarker(ctx context.Context, dir string, m *workspace.Marker, repo string, msg messaging.Message) error {
	if err := t.checkReadySize(ctx, m, repo); err != nil {
		if errors.Is(err, errReadyLimitLookup) {
			t.log.Printf("translator: ready envelope limit lookup failed; leaving retained marker for redelivery scenario=%d attempt=%d: %v", m.ScenarioID, m.Attempt, err)
			return err // transient: no marker replacement, request stays unacked
		}
		t.log.Printf("translator: retained marker no longer fits the ready envelope scenario=%d attempt=%d: %v", m.ScenarioID, m.Attempt, err)
		return t.emptyFailure(ctx, dir, m.ScenarioID, m.Attempt, m.ReadySubject, m.ExperimentUID, m.Mode, "ready_envelope", msg)
	}
	if err := t.publishReady(m, repo); err != nil {
		return err
	}
	if err := msg.Ack(); err != nil {
		return err
	}
	_ = t.deps.Workspace.RemoveAttemptDir(m.ScenarioID, m.Attempt)
	return nil
}

// finishSuccess enforces the serialized-ready envelope ceiling, writes the
// success marker, publishes the ready message, confirms publication,
// acknowledges the request, and removes the attempt workspace. An outcome
// that cannot fit under the effective limit is rejected before the durable
// marker is written (no partial success, no mode switch). A transient
// limit-lookup failure leaves no marker and leaves the request
// unacknowledged for redelivery.
func (t *Translator) finishSuccess(ctx context.Context, dir string, m workspace.Marker, repo string, msg messaging.Message) error {
	if err := t.checkReadySize(ctx, &m, repo); err != nil {
		if errors.Is(err, errReadyLimitLookup) {
			t.log.Printf("translator: ready envelope limit lookup failed; leaving request unacknowledged scenario=%d attempt=%d: %v", m.ScenarioID, m.Attempt, err)
			return err // transient: no marker, request stays unacked
		}
		t.log.Printf("translator: ready outcome rejected before durable marker scenario=%d attempt=%d: %v", m.ScenarioID, m.Attempt, err)
		return t.emptyFailure(ctx, dir, m.ScenarioID, m.Attempt, m.ReadySubject, m.ExperimentUID, m.Mode, "ready_envelope", msg)
	}
	if err := workspace.WriteMarker(dir, m); err != nil {
		return err
	}
	if err := t.publishReady(&m, repo); err != nil {
		return err
	}
	if err := msg.Ack(); err != nil {
		return err
	}
	_ = t.deps.Workspace.RemoveAttemptDir(m.ScenarioID, m.Attempt)
	return nil
}

// emptyFailure atomically writes the empty-failure marker, publishes the
// empty-image ready message, confirms publication, acknowledges the request,
// and removes the attempt workspace. It logs the failure class so a
// generator, build, digest-resolution, artifact-recovery, or
// ready-envelope failure is observable in the Translator container logs (the
// marker itself is credential-free; size diagnostics report sizes, not file
// bodies).
func (t *Translator) emptyFailure(ctx context.Context, dir string, scenarioID, attempt int, readySubject, uid, mode, class string, msg messaging.Message) error {
	t.log.Printf("translator: empty-failure scenario=%d attempt=%d class=%s", scenarioID, attempt, class)
	m := workspace.Marker{
		Outcome: workspace.OutcomeEmptyFailure, ScenarioID: scenarioID, Attempt: attempt,
		ReadySubject: readySubject, ExperimentUID: uid, Mode: mode, EmptyImage: true, FailureClass: class,
	}
	if err := workspace.WriteMarker(dir, m); err != nil {
		return err
	}
	if err := t.publishReady(&m, t.deps.Config.Repository); err != nil {
		return err
	}
	if err := msg.Ack(); err != nil {
		return err
	}
	_ = t.deps.Workspace.RemoveAttemptDir(scenarioID, attempt)
	return nil
}

// readyImageRef returns the container_image field for a marker's ready
// message: the generated digest reference (repository@digest) for the
// image-bearing success outcomes, and an empty string for the map-only
// success and every empty-failure outcome.
func readyImageRef(m *workspace.Marker, repo string) string {
	if m.Outcome == workspace.OutcomeSuccess && m.Digest != "" {
		return imageref.DigestRef(repo, m.Digest)
	}
	return ""
}

// publishReady encodes and publishes the ready message for a marker with
// JetStream confirmation. The image-only ready stays in the exact two-field
// pre-map wire shape; the map-bearing success readyies add the flat configmap
// object.
func (t *Translator) publishReady(m *workspace.Marker, repo string) error {
	data, err := wire.EncodeReady(m.Attempt, readyImageRef(m, repo), m.ConfigMap)
	if err != nil {
		return err
	}
	return t.deps.Publisher.Publish(m.ReadySubject, data)
}

// checkReadySize encodes the marker's ready message and enforces the
// serialized-ready envelope ceiling: the canonical 1 MiB, or the lower
// broker/stream limit when the reconciled stream configures one. Diagnostics
// report sizes only, never payload or file bodies.
func (t *Translator) checkReadySize(ctx context.Context, m *workspace.Marker, repo string) error {
	data, err := wire.EncodeReady(m.Attempt, readyImageRef(m, repo), m.ConfigMap)
	if err != nil {
		return err
	}
	limit, err := t.effectiveReadyEnvelopeLimit(ctx)
	if err != nil {
		return err
	}
	if len(data) > limit {
		return fmt.Errorf("ready payload %d bytes exceeds the %d-byte serialized-ready envelope limit", len(data), limit)
	}
	return nil
}

// effectiveReadyEnvelopeLimit resolves the ready envelope limit against the
// broker/stream limit. A StreamMaxMsgSize lookup error is transient and is
// returned wrapped in errReadyLimitLookup so the request stays
// unacknowledged for redelivery instead of being confirmed as an
// empty-failure outcome.
func (t *Translator) effectiveReadyEnvelopeLimit(ctx context.Context) (int, error) {
	if t.deps.StreamMaxMsgSize == nil {
		return wire.ReadyEnvelopeLimitCanonical, nil
	}
	broker, err := t.deps.StreamMaxMsgSize(ctx)
	if err != nil {
		return 0, fmt.Errorf("%w: %v", errReadyLimitLookup, err)
	}
	return wire.EffectiveReadyEnvelopeLimit(broker), nil
}

// errClass maps a pre-publication outcome rejection to a short non-sensitive
// marker failure class. Size and map-validation rejections are reported as
// ready_envelope (the serialized-ready envelope and its decoded bound are the
// enforced ceilings); map identity mismatches are artifact_recovery.
func errClass(err error) string {
	if err == nil {
		return "generator"
	}
	msg := err.Error()
	switch {
	case strings.Contains(msg, "exceeds the"), strings.Contains(msg, "configmap decoded size"):
		return "ready_envelope"
	case strings.Contains(msg, "generated map"):
		return "artifact_recovery"
	}
	return "generator"
}

// runWithInProgress runs op under a derived context, sending 30-second
// in-progress acknowledgements so the server does not redeliver under the
// two-minute AckWait. If an in-progress acknowledgement fails, the operation is
// cancelled and the error is returned (the caller leaves the request
// unacknowledged for redelivery).
func (t *Translator) runWithInProgress(ctx context.Context, msg messaging.Message, op func(context.Context) error) error {
	opCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	interval := t.deps.InProgressInterval
	if interval <= 0 {
		interval = messaging.InProgressInterval
	}
	done := make(chan error, 1)
	go func() { done <- op(opCtx) }()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case err := <-done:
			return err
		case <-ticker.C:
			if err := msg.InProgress(); err != nil {
				cancel()
				return <-done
			}
		}
	}
}

// resolveWithInProgress runs the registry verification under the in-progress
// ack loop and returns the verified digest.
func (t *Translator) resolveWithInProgress(ctx context.Context, msg messaging.Message, tag, repo, uid string, scenarioID, attempt int) (string, error) {
	var digest string
	err := t.runWithInProgress(ctx, msg, func(opCtx context.Context) error {
		var err error
		digest, err = t.deps.Registry.VerifyAndResolve(opCtx, tag, repo, uid, scenarioID, attempt)
		return err
	})
	return digest, err
}
