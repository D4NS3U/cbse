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

package lifecycle

import (
	"errors"
	"fmt"
	"math"

	experimentalpha4 "github.com/D4NS3U/cbse/experiment-operator/api/alpha4"
)

// AdmitDecision classifies the result of the canonical lifecycle gate.
type AdmitDecision int

const (
	// AdmitUnavailable means the experiment is not yet active (Pending,
	// Provisioning, or empty phase) and not deleting. For availability the
	// caller returns status=error without a batch subject; for a JetStream
	// delivery the caller NAKs for later redelivery. No database mutation,
	// attempt consumption, or Job creation is performed.
	AdmitUnavailable AdmitDecision = iota
	// Admit means the experiment is live, non-deleting, and InProgress. The
	// caller may publish a Translator request or perform domain processing.
	Admit
	// AdmitTerminal means the experiment is permanently inactive for messaging
	// (Error, Failed, Finished, or deletion). For availability the caller
	// returns status=error without a batch subject; for a JetStream delivery
	// the caller ACKs and discards without database mutation, attempt
	// consumption, or Job creation.
	AdmitTerminal
)

// String returns a stable name for logs and tests.
func (d AdmitDecision) String() string {
	switch d {
	case AdmitUnavailable:
		return "unavailable"
	case Admit:
		return "admit"
	case AdmitTerminal:
		return "terminal"
	default:
		return "unknown"
	}
}

// AdmitExperiment applies the canonical lifecycle gate to a fetched experiment.
// It returns Admit only when the object is non-nil, has no DeletionTimestamp,
// and has phase InProgress. Terminal phases (Error, Failed, Finished) and a
// present DeletionTimestamp map to AdmitTerminal; a non-terminal phase is
// terminal when deletion has begun. Pending, Provisioning, and an empty phase
// map to AdmitUnavailable.
//
// A nil object (the lookup found no experiment) maps to AdmitTerminal: the
// experiment is gone or never existed, so a late delivery is ACKed as poison
// and an availability request returns status=error. The caller distinguishes a
// transient lookup failure (retryable) from a permanent absence (terminal)
// based on the lookup error, not this function.
func AdmitExperiment(exp *experimentalpha4.SimulationExperiment) AdmitDecision {
	if exp == nil {
		return AdmitTerminal
	}
	if !exp.DeletionTimestamp.IsZero() {
		return AdmitTerminal
	}
	switch exp.Status.Phase {
	case PhaseInProgress:
		return Admit
	case PhaseError, PhaseFailed, PhaseFinished:
		return AdmitTerminal
	case PhasePending, PhaseProvisioning, "":
		return AdmitUnavailable
	default:
		// An unknown phase is conservatively terminal so a misconfigured
		// experiment cannot consume work.
		return AdmitTerminal
	}
}

// IsAdmitted reports whether the decision permits scenario work.
func (d AdmitDecision) IsAdmitted() bool { return d == Admit }

// IsTerminal reports whether the decision is a permanent inactivation.
func (d AdmitDecision) IsTerminal() bool { return d == AdmitTerminal }

// ErrRootSeedAbsent is returned when a live experiment carries no root seed:
// rootSeed is nil (legacy stored data — the pointer keeps a missing value
// observable as nil). Missing legacy data fails closed; there is no
// generated-root mode and no default.
var ErrRootSeedAbsent = errors.New("experiment root seed is absent")

// RootSeedOf reads and validates the live experiment's root seed
// (spec.randomness.rootSeed). A nil experiment or a nil rootSeed (legacy
// stored data — the pointer keeps a missing value observable as nil) fails
// closed with ErrRootSeedAbsent; the value is range-checked defensively
// against 0..math.MaxInt64. Both the informer project-registration path and
// the EDS batch admission path source the root seed from the live CR through
// this function so the persisted scientific identity always comes from the
// live object, never from a process-local cache.
func RootSeedOf(exp *experimentalpha4.SimulationExperiment) (int64, error) {
	if exp == nil {
		return 0, ErrRootSeedAbsent
	}
	if exp.Spec.Randomness.RootSeed == nil {
		return 0, ErrRootSeedAbsent
	}
	seed := *exp.Spec.Randomness.RootSeed
	if seed < 0 || seed > math.MaxInt64 {
		return 0, fmt.Errorf("experiment root seed %d must be in 0..9223372036854775807", seed)
	}
	return seed, nil
}
