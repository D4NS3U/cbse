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

// natsadapter.go implements the four concrete NATS adapters that bind the
// transport-neutral communication interfaces to a nats.go client: the
// translation-request publisher, the EDS availability responder, the EDS batch
// JetStream consumer, and the translator-ready JetStream consumer.
//
// The adapters own transport-level concerns only: exact subject construction,
// subject parsing and identity validation, strict JSON decode, the lifecycle
// gate (lifecycle.AdmitExperiment on the fetched experiment), and ACK/NAK
// mapping. All domain decisions belong to lifecycle, communication, registry,
// persistence, and the ready workflow. Stream and consumer reconciliation is
// delegated to ReconcileStreamsAndConsumers at startup; the adapters
// attach to the reconciled SM-owned durables for EDS batch and translator-ready
// and use a fresh JetStream publish for translation requests.
//
// The handler logic is split from the nats.go subscription so it can be
// unit-tested without a real NATS server: each handler takes the raw subject
// and payload bytes and returns an ACK/NAK decision (or an availability reply);
// the subscription wrapper applies the decision to the nats.go message.

package nats

import (
	"context"
	"encoding/json"

	experimentalpha4 "github.com/D4NS3U/cbse/experiment-operator/api/alpha4"
	"github.com/D4NS3U/cbse/scenario-manager/internal/communication"
	"github.com/D4NS3U/cbse/scenario-manager/internal/lifecycle"
	"github.com/D4NS3U/cbse/scenario-manager/internal/persistence"
	natsgo "github.com/nats-io/nats.go"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// translationRequestPayload is the four-field translation request the Scenario
// Manager publishes on cbse.<namespace>.<project>.trans.request. It matches the
// Translator's wire.Request decode (id, translation_attempt, recipe_info,
// confidence_metric).
type translationRequestPayload struct {
	ID                 int             `json:"id"`
	TranslationAttempt int             `json:"translation_attempt"`
	RecipeInfo         json.RawMessage `json:"recipe_info"`
	ConfidenceMetric   *float64        `json:"confidence_metric"`
}

// translatorReadyPayload is the ready-message payload the Translator
// publishes on cbse.<namespace>.<project>.trans.<scenario-id>.ready. It
// matches the Translator's wire.ReadyPayload (translation_attempt,
// container_image) plus the optional flat configmap object of UTF-8 filename
// to text (absent on the legacy and image-only ready shapes). The configmap
// must be a flat object of strings: a nested value, a null, or any non-string
// fails the strict decode before any handler runs.
type translatorReadyPayload struct {
	TranslationAttempt int               `json:"translation_attempt"`
	ContainerImage     string            `json:"container_image"`
	ConfigMap          map[string]string `json:"configmap,omitempty"`
}

// deliveryDecision is the transport ACK/NAK decision a JetStream handler
// returns. decisionACK covers a successful domain outcome, a permanent poison
// (ACK-and-discard), and a terminal experiment (ACK-and-discard); decisionNAK
// covers a transient dependency failure or an unavailable (pre-InProgress)
// experiment.
type deliveryDecision int

const (
	decisionACK deliveryDecision = iota
	decisionNAK
)

// Adapters holds the shared dependencies for the four NATS adapters: the NATS
// connection and JetStream context, the controller-runtime client used to
// fetch the live experiment for the lifecycle gate, the EDS batch insert
// function, the finalization marker functions (mark and read), and the
// translator-ready semantic handler. The insert and mark functions carry the
// experiment root seed so project registration verifies the stored scientific
// identity (there is no rootless project-row creation path).
type Adapters struct {
	nc            *natsgo.Conn
	js            natsgo.JetStreamContext
	k8s           client.Client
	insertBatch   func(ctx context.Context, namespace, project string, rootSeed int64, records []persistence.ScenarioIntakeRecord) (int, error)
	markFinalized func(ctx context.Context, namespace, project string, rootSeed int64) error
	isFinalized   func(ctx context.Context, namespace, project string) (bool, error)
	readyHandler  communication.TranslatorReadyHandler
}

// NewAdapters constructs the adapter set. nc and js must be a connected NATS
// connection and its JetStream context (reconciled by
// ReconcileStreamsAndConsumers at startup). k8s must have a scheme
// that knows the alpha4 SimulationExperiment. db backs the EDS batch insert.
// readyHandler is the semantic translator-ready workflow (e.g.
// ready.Handler.Handle).
func NewAdapters(nc *natsgo.Conn, js natsgo.JetStreamContext, k8s client.Client, db persistence.DB, readyHandler communication.TranslatorReadyHandler) *Adapters {
	return &Adapters{
		nc:  nc,
		js:  js,
		k8s: k8s,
		insertBatch: func(ctx context.Context, namespace, project string, rootSeed int64, records []persistence.ScenarioIntakeRecord) (int, error) {
			return persistence.InsertScenarioBatch(ctx, db, namespace, project, rootSeed, records)
		},
		markFinalized: func(ctx context.Context, namespace, project string, rootSeed int64) error {
			return persistence.MarkFinalized(ctx, db, namespace, project, rootSeed)
		},
		isFinalized: func(ctx context.Context, namespace, project string) (bool, error) {
			return persistence.IsFinalized(ctx, db, namespace, project)
		},
		readyHandler: readyHandler,
	}
}

// fetchExperiment loads the live alpha4 SimulationExperiment for the
// (namespace, name) pair. A NotFound result returns nil with no error so the
// caller can apply lifecycle.AdmitExperiment(nil) (terminal); a transient
// lookup error is returned so the caller can NAK or reply error.
func (a *Adapters) fetchExperiment(ctx context.Context, namespace, project string) (*experimentalpha4.SimulationExperiment, error) {
	exp := &experimentalpha4.SimulationExperiment{}
	if err := a.k8s.Get(ctx, types.NamespacedName{Namespace: namespace, Name: project}, exp); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	return exp, nil
}

// admit fetches the live experiment and applies the lifecycle gate. It
// returns the AdmitTerminal decision for a gone experiment (NotFound maps to
// AdmitExperiment(nil)), the live decision for a fetched experiment, and —
// when the experiment is admitted — the validated root seed read from the
// live CR (lifecycle.RootSeedOf) so the batch path persists the scientific
// identity sourced from the live object. A non-nil error is either a
// transient lookup failure (the caller NAKs) or
// lifecycle.ErrRootSeedAbsent for an admitted experiment without a root seed
// (legacy stored data: permanent, the caller ACKs-and-discards because there
// is no rootless project-row creation path and retrying cannot change the
// live CR).
func (a *Adapters) admit(ctx context.Context, namespace, project string) (lifecycle.AdmitDecision, int64, error) {
	exp, err := a.fetchExperiment(ctx, namespace, project)
	if err != nil {
		return 0, 0, err
	}
	decision := lifecycle.AdmitExperiment(exp)
	if !decision.IsAdmitted() {
		return decision, 0, nil
	}
	rootSeed, err := lifecycle.RootSeedOf(exp)
	if err != nil {
		return decision, 0, err
	}
	return decision, rootSeed, nil
}

// edsConsumerOptions returns the JetStream subscribe options that attach to the
// reconciled SM-owned EDS durable consumer: the canonical durable name, manual
// ACK, AckWait, and MaxAckPending from EDSConsumerConfig.
func edsConsumerOptions() []natsgo.SubOpt {
	cfg := EDSConsumerConfig()
	return []natsgo.SubOpt{
		natsgo.Durable(cfg.Durable),
		natsgo.ManualAck(),
		natsgo.AckWait(cfg.AckWait),
		natsgo.MaxAckPending(cfg.MaxAckPending),
	}
}

// translatorReadyConsumerOptions returns the JetStream subscribe options that
// attach to the reconciled SM-owned translator-ready durable consumer.
func translatorReadyConsumerOptions() []natsgo.SubOpt {
	cfg := TranslatorReadyConsumerConfig()
	return []natsgo.SubOpt{
		natsgo.Durable(cfg.Durable),
		natsgo.ManualAck(),
		natsgo.AckWait(cfg.AckWait),
		natsgo.MaxAckPending(cfg.MaxAckPending),
	}
}

// queueGroup returns the canonical SM queue group for an SM-owned consumer.
func queueGroup(cfg *natsgo.ConsumerConfig) string {
	if cfg.DeliverGroup == "" {
		return cfg.Durable
	}
	return cfg.DeliverGroup
}
