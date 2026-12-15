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
	"context"
	"fmt"

	experimentalpha4 "github.com/D4NS3U/cbse/experiment-operator/api/alpha4"
	"github.com/D4NS3U/cbse/scenario-manager/internal/subject"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// PPSCleaner performs the PPS-side deletion-time cleanup for one experiment:
// ownership-verified deletion of the per-experiment PPS consumer. It is
// injected so unit tests exercise the cleanup ordering with fakes; the real
// adapter wraps a JetStream context (nats.NATSDeletionClient). The PPS
// subject-filtered purges ride the shared MessagingCleaner.PurgeSubject on the
// PPS stream.
type PPSCleaner interface {
	// DeletePPSConsumer deletes the per-experiment PPS consumer after
	// ownership verification. A missing consumer is success (nil). An
	// ownership collision returns an error so the caller retains the
	// finalizer and retries.
	DeletePPSConsumer(ctx context.Context, uid, namespace, project string) error
}

// RunDeletionCleanup performs the idempotent deleted-experiment cleanup in the
// required order. The caller has already closed the lifecycle gate and re-got
// the current object; exp is the still-present CR protected by the SM finalizer
// and supplies the authoritative namespace, name, and UID.
//
// The three canonical JetStream stream names (edsStreamName,
// translatorStreamName, and ppsStreamName) are injected by the caller rather
// than imported from the NATS package so this transport-neutral package has no
// dependency on the transport; the composition (internal/core) supplies the
// nats package's canonical constants.
//
//  1. Delete and confirm absence of all ownership-verified runner Jobs.
//  2. Delete and confirm absence of all ownership-verified runner artifact
//     ConfigMaps, including maps created before a Job ever existed (a crash
//     between map and Job creation still owns the map to the experiment).
//  3. Retrieve and ownership-verify the per-experiment Translator consumer; a
//     missing consumer is success, a collision fails the attempt.
//  4. Purge cbse.<ns>.<proj>.eds.scenarios from edsStreamName.
//  5. Purge cbse.<ns>.<proj>.trans.request from translatorStreamName.
//  6. Purge cbse.<ns>.<proj>.trans.*.ready from translatorStreamName.
//  7. Delete the (project_namespace, project_name) row; ON DELETE CASCADE
//     removes its scenarios.
//  8. Final verified workload absence check (runner Jobs and artifact
//     ConfigMaps).
//  9. Purge cbse.<ns>.<proj>.pps.request from ppsStreamName.
//  10. Purge cbse.<ns>.<proj>.pps.*.evaluation from ppsStreamName.
//  11. Retrieve and ownership-verify the per-experiment PPS consumer; a missing
//     consumer is success, a collision fails the attempt.
//  12. Remove the SM finalizer (always last).
//
// A missing stream, consumer, project row, verified Job, verified ConfigMap, or
// finalizer is success. Any failure returns an error so the caller retains the
// finalizer and retries on the fixed cadence.
//
// Steps 9-11 are the PPS deletion-cleanup extension, appended to the
// translator-flow steps; step 2 is the runner artifact ConfigMap extension
// (A2), which owns the maps the experiment created before deletion.
func RunDeletionCleanup(ctx context.Context, k8s client.Client, store ProjectStore, msg MessagingCleaner, pps PPSCleaner, edsStreamName, translatorStreamName, ppsStreamName string, exp *experimentalpha4.SimulationExperiment) error {
	if exp == nil {
		return fmt.Errorf("deletion cleanup: experiment must not be nil")
	}
	nsIdent, err := subject.ValidateIdent(exp.Namespace)
	if err != nil {
		return fmt.Errorf("deletion cleanup namespace: %w", err)
	}
	projIdent, err := subject.ValidateIdent(exp.Name)
	if err != nil {
		return fmt.Errorf("deletion cleanup project: %w", err)
	}

	// 1. Delete and confirm absence of verified runner Jobs.
	deleted, err := DeleteVerifiedRunnerJobs(ctx, k8s, exp)
	if err != nil {
		return fmt.Errorf("deletion cleanup step 1 (delete jobs): %w", err)
	}
	if err := ConfirmRunnerJobsAbsent(ctx, k8s, exp.Namespace, deleted); err != nil {
		return fmt.Errorf("deletion cleanup step 1 (confirm jobs absent): %w", err)
	}

	// 2. Delete and confirm absence of verified runner artifact ConfigMaps.
	// The experiment owns the map lifetime across all waves and replacement
	// Pods, including maps created before a Job existed.
	deletedMaps, err := DeleteVerifiedRunnerConfigMaps(ctx, k8s, exp)
	if err != nil {
		return fmt.Errorf("deletion cleanup step 2 (delete configmaps): %w", err)
	}
	if err := ConfirmRunnerConfigMapsAbsent(ctx, k8s, exp.Namespace, deletedMaps); err != nil {
		return fmt.Errorf("deletion cleanup step 2 (confirm configmaps absent): %w", err)
	}

	// 3. Retrieve and ownership-verify the Translator consumer, then delete.
	if err := msg.DeleteTranslatorConsumer(ctx, string(exp.UID), exp.Namespace, exp.Name); err != nil {
		return fmt.Errorf("deletion cleanup step 3 (translator consumer): %w", err)
	}

	// 4-6. Subject-filtered purges on the two shared streams.
	purges := []struct {
		stream  string
		subject string
		step    int
	}{
		{edsStreamName, subject.EDSBatchSubject(nsIdent, projIdent), 4},
		{translatorStreamName, subject.TranslatorRequestSubject(nsIdent, projIdent), 5},
		{translatorStreamName, subject.TranslatorReadyWildcardSubject(nsIdent, projIdent), 6},
	}
	for _, p := range purges {
		if err := msg.PurgeSubject(ctx, p.stream, p.subject); err != nil {
			return fmt.Errorf("deletion cleanup step %d (purge %s from %s): %w", p.step, p.subject, p.stream, err)
		}
	}

	// 7. Delete the project row; cascade removes its scenarios. A missing row is
	// success.
	if err := store.DeleteProjectByNamespaceAndName(ctx, exp.Namespace, exp.Name); err != nil {
		return fmt.Errorf("deletion cleanup step 7 (delete project): %w", err)
	}

	// 8. Final verified workload absence check (Jobs and ConfigMaps).
	if err := ConfirmAllRunnerJobsAbsent(ctx, k8s, exp); err != nil {
		return fmt.Errorf("deletion cleanup step 8 (final job absence): %w", err)
	}
	if err := ConfirmAllRunnerConfigMapsAbsent(ctx, k8s, exp); err != nil {
		return fmt.Errorf("deletion cleanup step 8 (final configmap absence): %w", err)
	}

	// 9-10. PPS subject-filtered purges on the PPS stream.
	ppsPurges := []struct {
		stream  string
		subject string
		step    int
	}{
		{ppsStreamName, subject.PPSRequestSubject(nsIdent, projIdent), 9},
		{ppsStreamName, subject.PPSEvaluationWildcardSubject(nsIdent, projIdent), 10},
	}
	for _, p := range ppsPurges {
		if err := msg.PurgeSubject(ctx, p.stream, p.subject); err != nil {
			return fmt.Errorf("deletion cleanup step %d (purge %s from %s): %w", p.step, p.subject, p.stream, err)
		}
	}

	// 11. Retrieve and ownership-verify the PPS consumer, then delete.
	if err := pps.DeletePPSConsumer(ctx, string(exp.UID), exp.Namespace, exp.Name); err != nil {
		return fmt.Errorf("deletion cleanup step 11 (pps consumer): %w", err)
	}

	// 12. Remove the SM finalizer — the completion signal and the LAST step.
	// The finalizer gates the entire cleanup: while it is present, a failed
	// attempt retries the idempotent sequence on the still-existing object;
	// once it is removed the API server deletes the object immediately, so no
	// cleanup step may follow it (a step after the finalizer would leak its
	// resources permanently whenever the object vanishes mid-cleanup).
	if err := RemoveFinalizer(ctx, k8s, exp); err != nil {
		return fmt.Errorf("deletion cleanup step 11 (remove finalizer): %w", err)
	}
	return nil
}

// GateClosedForDeletion reports whether the lifecycle gate should be closed for
// deletion rather than a phase action: when the current object carries a
// DeletionTimestamp, deletion cleanup takes precedence over its phase.
func GateClosedForDeletion(exp *experimentalpha4.SimulationExperiment) bool {
	return exp != nil && !exp.DeletionTimestamp.IsZero()
}

// DispatchAction selects the action for an accepted informer event. When the
// current object has a DeletionTimestamp it queues only deletion cleanup; an
// Error or Failed phase without deletion queues the terminal action; a
// Finished phase without deletion queues the completed (gate-close) action.
// Any other phase returns nil (no action).
func DispatchAction(exp *experimentalpha4.SimulationExperiment) ActionKind {
	if exp == nil {
		return ActionNone
	}
	if GateClosedForDeletion(exp) {
		return ActionDeletionCleanup
	}
	switch exp.Status.Phase {
	case PhaseError, PhaseFailed:
		return ActionTerminal
	case PhaseFinished:
		return ActionCompleted
	default:
		return ActionNone
	}
}

// ActionKind names the lifecycle action queued for an accepted event.
type ActionKind int

const (
	ActionNone ActionKind = iota
	ActionTerminal
	ActionCompleted
	ActionDeletionCleanup
)

// String returns a stable name for logs and tests.
func (a ActionKind) String() string {
	switch a {
	case ActionTerminal:
		return "terminal"
	case ActionCompleted:
		return "completed"
	case ActionDeletionCleanup:
		return "deletion-cleanup"
	default:
		return "none"
	}
}
