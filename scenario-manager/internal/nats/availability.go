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

package nats

import (
	"context"
	"encoding/json"
	"fmt"
	"log"

	"github.com/D4NS3U/cbse/scenario-manager/internal/communication"
	"github.com/D4NS3U/cbse/scenario-manager/internal/subject"
	natsgo "github.com/nats-io/nats.go"
)

// EDSAvailabilityResponder answers EDS availability probes on the Core NATS
// request/reply subject cbse.*.*.eds.scenarios.available. It parses the
// subject, validates the identity, fetches the experiment, applies the
// lifecycle gate, and replies ready with the exact batch subject for an
// admitted experiment or error with no batch subject otherwise.
type EDSAvailabilityResponder struct {
	a *Adapters
}

// NewEDSAvailabilityResponder returns a responder bound to the adapter set.
func NewEDSAvailabilityResponder(a *Adapters) *EDSAvailabilityResponder {
	return &EDSAvailabilityResponder{a: a}
}

// Start subscribes to the cluster-wide EDS availability wildcard and replies to
// each probe. It returns an error if the subscription fails. The subscription
// is Core NATS (not JetStream); on shutdown the caller cancels ctx and the
// connection close cleans up the subscription.
func (r *EDSAvailabilityResponder) Start(ctx context.Context) error {
	if r.a == nil || r.a.nc == nil {
		return fmt.Errorf("NATS connection is not initialized")
	}
	if _, err := r.a.nc.QueueSubscribe(subject.EDSAvailabilityWildcard, EDSConsumerConfig().DeliverGroup, func(msg *natsgo.Msg) {
		reply, err := r.HandleAvailability(ctx, msg.Subject, msg.Data)
		if err != nil {
			log.Printf("alpha4 eds availability: subject=%q: %v", msg.Subject, err)
		}
		respondAvailability(msg, reply)
	}); err != nil {
		return fmt.Errorf("subscribe to EDS availability subject %q: %w", subject.EDSAvailabilityWildcard, err)
	}
	if err := r.a.nc.Flush(); err != nil {
		return fmt.Errorf("flush EDS availability subscription: %w", err)
	}
	return nil
}

// HandleAvailability applies the availability workflow to one probe and
// returns the reply. It is pure with respect to the transport: it takes the raw
// subject and payload and returns the reply, so it can be unit-tested without
// a NATS server. The declared experiment_type is echoed verbatim and
// status-independently on every reply (a capability handshake); a missing
// declaration leaves the field absent, so the legacy reply is byte-identical.
func (r *EDSAvailabilityResponder) HandleAvailability(ctx context.Context, subjectStr string, data []byte) (communication.EDSAvailabilityReply, error) {
	identity, err := subject.ParseIdentity(subjectStr)
	if err != nil {
		return errorReply("invalid availability subject", ""), err
	}
	// Decode the (optional) availability payload to surface a malformed request
	// as an error reply; the EDS may send an empty payload.
	var notice communication.EDSAvailabilityRequest
	if len(data) > 0 {
		if err := json.Unmarshal(data, &notice); err != nil {
			return errorReply("invalid availability payload", ""), fmt.Errorf("decode availability payload: %w", err)
		}
	}
	notice.ProjectNamespace = identity.Namespace.String()
	notice.ProjectName = identity.Project.String()

	decision, _, err := r.a.admit(ctx, identity.Namespace.String(), identity.Project.String())
	if err != nil {
		// Transient lookup failure: reply error so the EDS retries availability.
		return errorReply("experiment lookup failed", notice.ExperimentType), err
	}
	if !decision.IsAdmitted() {
		// Unavailable (Pending/Provisioning/empty) or terminal: no batch subject.
		return errorReply(fmt.Sprintf("experiment %s", decision), notice.ExperimentType), nil
	}
	return communication.EDSAvailabilityReply{
		Status:         communication.AvailabilityStatusReady,
		BatchSubject:   subject.EDSBatchSubject(identity.Namespace, identity.Project),
		ExperimentType: notice.ExperimentType,
	}, nil
}

// errorReply returns an availability error reply with no batch subject.
// experimentType is the verbatim echo of the request's declared experiment
// type (empty before the payload is decoded: no declaration, no echo).
func errorReply(reason, experimentType string) communication.EDSAvailabilityReply {
	return communication.EDSAvailabilityReply{Status: communication.AvailabilityStatusError, Reason: reason, ExperimentType: experimentType}
}

// respondAvailability marshals and publishes the reply when a reply subject is
// present.
func respondAvailability(msg *natsgo.Msg, reply communication.EDSAvailabilityReply) {
	data, err := json.Marshal(reply)
	if err != nil {
		log.Printf("alpha4 eds availability: marshal reply: %v", err)
		return
	}
	if err := msg.Respond(data); err != nil {
		log.Printf("alpha4 eds availability: publish reply: %v", err)
	}
}
