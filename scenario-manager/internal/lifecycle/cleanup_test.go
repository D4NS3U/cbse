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
	"errors"
	"fmt"
	"strings"
	"testing"

	experimentalpha4 "github.com/D4NS3U/cbse/experiment-operator/api/alpha4"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// testEDSStream and testTranslatorStream are the canonical JetStream stream
// names injected into RunDeletionCleanup in tests. They mirror the nats
// package's exported constants without this transport-neutral package's tests
// importing the transport package (which would create an import cycle, since
// nats imports lifecycle).
const (
	testEDSStream        = "cbse_eds_scenarios"
	testTranslatorStream = "cbse_translator"
	testPPSStream        = "cbse_pps"
)

var (
	errFakeCollision = errors.New("consumer collision")
	errFakePurge     = errors.New("purge failed")
)

// fakePPSCleaner is a lifecycle.PPSCleaner fake that records the PPS consumer
// deletions in order.
type fakePPSCleaner struct {
	deletions []string
	err       error
}

func (f *fakePPSCleaner) DeletePPSConsumer(_ context.Context, uid, namespace, project string) error {
	f.deletions = append(f.deletions, uid+"/"+namespace+"/"+project)
	return f.err
}

func TestRunDeletionCleanupHappyPath(t *testing.T) {
	exp := newExperiment("ns", "proj", "uid-abc123", PhaseInProgress, true, true)
	k8s := fakeK8s(t, exp)
	store := &fakeStore{}
	msg := &fakeMsg{}
	pps := &fakePPSCleaner{}

	if err := RunDeletionCleanup(context.Background(), k8s, store, msg, pps, testEDSStream, testTranslatorStream, testPPSStream, exp); err != nil {
		t.Fatalf("RunDeletionCleanup: %v", err)
	}

	// Step 2: one ownership-verified Translator consumer deletion.
	if len(msg.consumerDeletions) != 1 || msg.consumerDeletions[0] != "uid-abc123/ns/proj" {
		t.Fatalf("consumerDeletions = %v; want [uid-abc123/ns/proj]", msg.consumerDeletions)
	}

	// Steps 3-5: three purges on the two shared streams.
	wantPurges := []purgeCall{
		{testEDSStream, "cbse.ns.proj.eds.scenarios"},
		{testTranslatorStream, "cbse.ns.proj.trans.request"},
		{testTranslatorStream, "cbse.ns.proj.trans.*.ready"},
		// Steps 9-10: the PPS extension purges on the PPS stream.
		{testPPSStream, "cbse.ns.proj.pps.request"},
		{testPPSStream, "cbse.ns.proj.pps.*.evaluation"},
	}
	if len(msg.purges) != len(wantPurges) {
		t.Fatalf("purges = %v; want %v", msg.purges, wantPurges)
	}
	for i, want := range wantPurges {
		if msg.purges[i] != want {
			t.Errorf("purge[%d] = %+v; want %+v", i, msg.purges[i], want)
		}
	}

	// Step 6: the project row is deleted (cascade removes scenarios).
	if len(store.deleteCalls) != 1 || store.deleteCalls[0] != "ns/proj" {
		t.Fatalf("deleteCalls = %v; want [ns/proj]", store.deleteCalls)
	}

	// Step 11: one ownership-verified PPS consumer deletion.
	if len(pps.deletions) != 1 || pps.deletions[0] != "uid-abc123/ns/proj" {
		t.Fatalf("pps deletions = %v; want [uid-abc123/ns/proj]", pps.deletions)
	}

	// Step 8: the SM finalizer is removed. With the finalizer gone on a deleting
	// object the fake client completes deletion, so the object is no longer
	// present.
	gone := &experimentalpha4.SimulationExperiment{}
	if err := k8s.Get(context.Background(), types.NamespacedName{Name: exp.Name, Namespace: exp.Namespace}, gone); err == nil {
		t.Fatalf("experiment still present after finalizer removal: %v", gone.Finalizers)
	}
}

func TestRunDeletionCleanupConsumerCollisionRetainsFinalizer(t *testing.T) {
	exp := newExperiment("ns", "proj", "uid-abc123", PhaseInProgress, true, true)
	k8s := fakeK8s(t, exp)
	store := &fakeStore{}
	msg := &fakeMsg{consumerErr: errFakeCollision}

	err := RunDeletionCleanup(context.Background(), k8s, store, msg, &fakePPSCleaner{}, testEDSStream, testTranslatorStream, testPPSStream, exp)
	if err == nil || !strings.Contains(err.Error(), "translator consumer") {
		t.Fatalf("err = %v; want translator consumer error", err)
	}
	// Purges must not run when the consumer collision fails the attempt.
	if len(msg.purges) != 0 {
		t.Fatalf("purges = %v; want none on collision", msg.purges)
	}
	// The project row must not be deleted.
	if len(store.deleteCalls) != 0 {
		t.Fatalf("deleteCalls = %v; want none on collision", store.deleteCalls)
	}
	// The finalizer must remain so the caller retries.
	got := getExperiment(t, k8s, exp)
	if !containsFinalizer(got.Finalizers, FinalizerName) {
		t.Fatal("finalizer removed on collision; must be retained")
	}
}

func TestRunDeletionCleanupJobStillPresentFailsEarly(t *testing.T) {
	exp := newExperiment("ns", "proj", "uid-abc123", PhaseInProgress, true, true)
	verified := verifiedJob(exp, 5, 1, 1)
	collision := verifiedJob(exp, 6, 2, 1)
	collision.OwnerReferences[0].UID = "someone-else"
	k8s := fakeK8s(t, exp, verified, collision)
	store := &fakeStore{}
	msg := &fakeMsg{}
	pps := &fakePPSCleaner{}

	err := RunDeletionCleanup(context.Background(), k8s, store, msg, pps, testEDSStream, testTranslatorStream, testPPSStream, exp)
	if err == nil || !strings.Contains(err.Error(), "ownership collision") {
		t.Fatalf("err = %v; want ownership collision at step 1", err)
	}
	// The consumer deletion and purges must not run when step 1 fails.
	if len(msg.consumerDeletions) != 0 || len(msg.purges) != 0 {
		t.Fatalf("msg = %+v; want no consumer/purge activity", msg)
	}
	if len(pps.deletions) != 0 {
		t.Fatalf("pps = %+v; want no PPS consumer activity", pps)
	}
	if len(store.deleteCalls) != 0 {
		t.Fatalf("deleteCalls = %v; want none", store.deleteCalls)
	}
	// The finalizer must remain so the caller retries.
	got := getExperiment(t, k8s, exp)
	if !containsFinalizer(got.Finalizers, FinalizerName) {
		t.Fatal("finalizer removed on collision; must be retained")
	}
}

func TestRunDeletionCleanupPurgeFailureRetainsFinalizer(t *testing.T) {
	exp := newExperiment("ns", "proj", "uid-abc123", PhaseInProgress, true, true)
	k8s := fakeK8s(t, exp)
	store := &fakeStore{}
	msg := &fakeMsg{purgeErr: errFakePurge}

	err := RunDeletionCleanup(context.Background(), k8s, store, msg, &fakePPSCleaner{}, testEDSStream, testTranslatorStream, testPPSStream, exp)
	if err == nil || !strings.Contains(err.Error(), "purge") {
		t.Fatalf("err = %v; want purge error", err)
	}
	// The project row must not be deleted after a purge failure.
	if len(store.deleteCalls) != 0 {
		t.Fatalf("deleteCalls = %v; want none on purge failure", store.deleteCalls)
	}
	got := getExperiment(t, k8s, exp)
	if !containsFinalizer(got.Finalizers, FinalizerName) {
		t.Fatal("finalizer removed on purge failure; must be retained")
	}
}

func TestRunDeletionCleanupPPSConsumerCollision(t *testing.T) {
	exp := newExperiment("ns", "proj", "uid-abc123", PhaseInProgress, true, true)
	k8s := fakeK8s(t, exp)
	store := &fakeStore{}
	msg := &fakeMsg{}
	pps := &fakePPSCleaner{err: errFakeCollision}

	err := RunDeletionCleanup(context.Background(), k8s, store, msg, pps, testEDSStream, testTranslatorStream, testPPSStream, exp)
	if err == nil || !strings.Contains(err.Error(), "pps consumer") {
		t.Fatalf("err = %v; want pps consumer error at step 10", err)
	}
	if len(pps.deletions) != 1 {
		t.Fatalf("pps deletions = %v; want exactly one attempt", pps.deletions)
	}
}

func TestDispatchAction(t *testing.T) {
	cases := []struct {
		phase    string
		deleting bool
		want     ActionKind
	}{
		{PhaseError, false, ActionTerminal},
		{PhaseFailed, false, ActionTerminal},
		{PhaseFinished, false, ActionCompleted},
		{PhaseInProgress, false, ActionNone},
		{PhasePending, false, ActionNone},
		{PhaseInProgress, true, ActionDeletionCleanup},
		{PhaseFinished, true, ActionDeletionCleanup},
	}
	for _, c := range cases {
		exp := newExperiment("ns", "proj", "uid-1", c.phase, true, c.deleting)
		if got := DispatchAction(exp); got != c.want {
			t.Errorf("phase=%q deleting=%v: got %s; want %s", c.phase, c.deleting, got, c.want)
		}
	}
	if got := DispatchAction(nil); got != ActionNone {
		t.Errorf("nil: got %s; want none", got)
	}
}

func getExperiment(t *testing.T, k8s client.Client, exp *experimentalpha4.SimulationExperiment) *experimentalpha4.SimulationExperiment {
	t.Helper()
	got := &experimentalpha4.SimulationExperiment{}
	if err := k8s.Get(context.Background(), types.NamespacedName{Name: exp.Name, Namespace: exp.Namespace}, got); err != nil {
		t.Fatalf("get experiment %s/%s: %v", exp.Namespace, exp.Name, err)
	}
	return got
}

// ---- A2: runner artifact ConfigMap deletion cleanup ----

func cmOwnerRef(name, uid string) metav1.OwnerReference {
	ctrl := true
	block := false
	return metav1.OwnerReference{
		APIVersion:         "experiment.cbse.terministic.de/alpha4",
		Kind:               "SimulationExperiment",
		Name:               name,
		UID:                types.UID(uid),
		Controller:         &ctrl,
		BlockOwnerDeletion: &block,
	}
}

func ownedCMFor(exp *experimentalpha4.SimulationExperiment, scenarioID, attempt int) *corev1.ConfigMap {
	name := fmt.Sprintf("simcfg-%s-s%d-a%d", uidPrefix(string(exp.UID)), scenarioID, attempt)
	immutable := true
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: exp.Namespace,
			UID:       types.UID("cm-uid-" + name),
			Labels: map[string]string{
				"experiment.cbse.terministic.de/project":             exp.Name,
				"experiment.cbse.terministic.de/experiment-uid":      string(exp.UID),
				"experiment.cbse.terministic.de/scenario-id":         fmt.Sprintf("%d", scenarioID),
				"experiment.cbse.terministic.de/translation-attempt": fmt.Sprintf("%d", attempt),
			},
			OwnerReferences: []metav1.OwnerReference{cmOwnerRef(exp.Name, string(exp.UID))},
		},
		Immutable: &immutable,
		Data:      map[string]string{"main.py": "print('sim')\n"},
	}
}

func foreignCMFor(exp *experimentalpha4.SimulationExperiment, scenarioID, attempt int) *corev1.ConfigMap {
	cm := ownedCMFor(exp, scenarioID, attempt)
	cm.OwnerReferences = []metav1.OwnerReference{cmOwnerRef(exp.Name, "someone-else")}
	return cm
}

// TestRunDeletionCleanupDeletesOwnedConfigMaps proves the deletion cleanup
// removes the experiment's owned artifact ConfigMaps — including maps created
// before a Job ever existed (no Jobs present here) — before the finalizer is
// removed.
func TestRunDeletionCleanupDeletesOwnedConfigMaps(t *testing.T) {
	exp := newExperiment("ns", "proj", "uid-abc123", PhaseInProgress, true, true)
	cm := ownedCMFor(exp, 5, 1)
	k8s := fakeK8s(t, exp, cm)
	store := &fakeStore{}
	msg := &fakeMsg{}
	pps := &fakePPSCleaner{}

	if err := RunDeletionCleanup(context.Background(), k8s, store, msg, pps, testEDSStream, testTranslatorStream, testPPSStream, exp); err != nil {
		t.Fatalf("RunDeletionCleanup: %v", err)
	}
	gone := &corev1.ConfigMap{}
	if err := k8s.Get(context.Background(), types.NamespacedName{Name: cm.Name, Namespace: exp.Namespace}, gone); !apierrorsIsNotFound(err) {
		t.Fatalf("owned configmap still present after cleanup (err=%v)", err)
	}
	goneExp := &experimentalpha4.SimulationExperiment{}
	if err := k8s.Get(context.Background(), types.NamespacedName{Name: exp.Name, Namespace: exp.Namespace}, goneExp); err == nil {
		t.Fatalf("experiment still present after finalizer removal")
	}
}

// TestRunDeletionCleanupForeignConfigMapRetainsFinalizer proves a foreign map
// under the experiment's labels is an ownership collision: the attempt fails,
// the foreign object is not deleted, and the finalizer is retained.
func TestRunDeletionCleanupForeignConfigMapRetainsFinalizer(t *testing.T) {
	exp := newExperiment("ns", "proj", "uid-abc123", PhaseInProgress, true, true)
	foreign := foreignCMFor(exp, 5, 1)
	k8s := fakeK8s(t, exp, foreign)
	store := &fakeStore{}
	msg := &fakeMsg{}
	pps := &fakePPSCleaner{}

	err := RunDeletionCleanup(context.Background(), k8s, store, msg, pps, testEDSStream, testTranslatorStream, testPPSStream, exp)
	if err == nil || !strings.Contains(err.Error(), "ownership collision") {
		t.Fatalf("err = %v; want ownership collision at the configmap step", err)
	}
	// The foreign map must not be deleted.
	got := &corev1.ConfigMap{}
	if err := k8s.Get(context.Background(), types.NamespacedName{Name: foreign.Name, Namespace: exp.Namespace}, got); err != nil {
		t.Fatalf("foreign configmap was deleted: %v", err)
	}
	// No messaging cleanup ran after the collision.
	if len(msg.consumerDeletions) != 0 || len(msg.purges) != 0 || len(store.deleteCalls) != 0 || len(pps.deletions) != 0 {
		t.Fatalf("cleanup continued after collision: msg=%+v store=%v pps=%v", msg, store.deleteCalls, pps.deletions)
	}
	// The finalizer must remain so the caller retries.
	live := getExperiment(t, k8s, exp)
	if !containsFinalizer(live.Finalizers, FinalizerName) {
		t.Fatal("finalizer removed on configmap collision; must be retained")
	}
}

// TestRunDeletionCleanupBothJobsAndMaps proves cleanup removes owned Jobs and
// owned ConfigMaps in the same pass.
func TestRunDeletionCleanupBothJobsAndMaps(t *testing.T) {
	exp := newExperiment("ns", "proj", "uid-abc123", PhaseInProgress, true, true)
	job := verifiedJob(exp, 5, 1, 1)
	cm := ownedCMFor(exp, 5, 1)
	k8s := fakeK8s(t, exp, job, cm)
	store := &fakeStore{}
	msg := &fakeMsg{}
	pps := &fakePPSCleaner{}

	if err := RunDeletionCleanup(context.Background(), k8s, store, msg, pps, testEDSStream, testTranslatorStream, testPPSStream, exp); err != nil {
		t.Fatalf("RunDeletionCleanup: %v", err)
	}
	goneJob := &batchv1.Job{}
	if err := k8s.Get(context.Background(), types.NamespacedName{Name: job.Name, Namespace: exp.Namespace}, goneJob); !apierrorsIsNotFound(err) {
		t.Fatalf("job still present after cleanup (err=%v)", err)
	}
	goneCM := &corev1.ConfigMap{}
	if err := k8s.Get(context.Background(), types.NamespacedName{Name: cm.Name, Namespace: exp.Namespace}, goneCM); !apierrorsIsNotFound(err) {
		t.Fatalf("configmap still present after cleanup (err=%v)", err)
	}
}

// TestDeleteVerifiedRunnerConfigMapsCollisionKeepsDeletingVerified proves the
// delete helper deletes verified maps while reporting the first collision.
func TestDeleteVerifiedRunnerConfigMapsCollisionKeepsDeletingVerified(t *testing.T) {
	exp := newExperiment("ns", "proj", "uid-abc123", PhaseInProgress, true, false)
	owned := ownedCMFor(exp, 5, 1)
	foreign := foreignCMFor(exp, 6, 2)
	k8s := fakeK8s(t, exp, owned, foreign)

	deleted, err := DeleteVerifiedRunnerConfigMaps(context.Background(), k8s, exp)
	if err == nil || !strings.Contains(err.Error(), "ownership collision") {
		t.Fatalf("err = %v; want ownership collision", err)
	}
	if len(deleted) != 1 || deleted[0] != owned.Name {
		t.Fatalf("deleted = %v; want [%s]", deleted, owned.Name)
	}
	stillThere := &corev1.ConfigMap{}
	if err := k8s.Get(context.Background(), types.NamespacedName{Name: foreign.Name, Namespace: exp.Namespace}, stillThere); err != nil {
		t.Fatalf("foreign configmap was deleted: %v", err)
	}
}

// TestVerifyRunnerConfigMap is the table test for the exact-contents and
// ownership verification.
func TestVerifyRunnerConfigMap(t *testing.T) {
	exp := newExperiment("ns", "proj", "uid-abc123", PhaseInProgress, true, false)
	want := map[string]string{"main.py": "print('sim')\n"}
	base := func() *corev1.ConfigMap { return ownedCMFor(exp, 5, 1) }

	cases := []struct {
		name    string
		mutate  func(cm *corev1.ConfigMap)
		wantErr bool
	}{
		{name: "exact owned map"},
		{name: "mutable map", mutate: func(cm *corev1.ConfigMap) { f := false; cm.Immutable = &f }, wantErr: true},
		{name: "nil immutable flag", mutate: func(cm *corev1.ConfigMap) { cm.Immutable = nil }, wantErr: true},
		{name: "foreign owner uid", mutate: func(cm *corev1.ConfigMap) {
			cm.OwnerReferences = []metav1.OwnerReference{cmOwnerRef("proj", "someone-else")}
		}, wantErr: true},
		{name: "missing owner reference", mutate: func(cm *corev1.ConfigMap) { cm.OwnerReferences = nil }, wantErr: true},
		{name: "different data", mutate: func(cm *corev1.ConfigMap) { cm.Data = map[string]string{"main.py": "other()\n"} }, wantErr: true},
		{name: "extra data key", mutate: func(cm *corev1.ConfigMap) {
			cm.Data = map[string]string{"main.py": "print('sim')\n", "creds.json": "{}"}
		}, wantErr: true},
		{name: "binary data present", mutate: func(cm *corev1.ConfigMap) { cm.BinaryData = map[string][]byte{"blob": {1}} }, wantErr: true},
		{name: "wrong scenario label", mutate: func(cm *corev1.ConfigMap) { cm.Labels["experiment.cbse.terministic.de/scenario-id"] = "999" }, wantErr: true},
		{name: "non-canonical attempt label", mutate: func(cm *corev1.ConfigMap) { cm.Labels["experiment.cbse.terministic.de/translation-attempt"] = "01" }, wantErr: true},
		{name: "wrong name", mutate: func(cm *corev1.ConfigMap) { cm.Name = "simcfg-something-else" }, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cm := base()
			if tc.mutate != nil {
				tc.mutate(cm)
			}
			err := VerifyRunnerConfigMap(cm, exp, 5, 1, want)
			if tc.wantErr && err == nil {
				t.Fatalf("expected verification failure, got nil")
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("expected verification success, got %v", err)
			}
		})
	}
}

// TestRunnerConfigMapNameDerivation pins the deterministic map identity:
// experiment UID, scenario, and attempt only — no round, Job name, or Pod
// index component — and the 12-char UID prefix rule.
func TestRunnerConfigMapNameDerivation(t *testing.T) {
	uid := types.UID("1234abcd-5678-4321-abcd-9999ccccdddd")
	if got := RunnerConfigMapName(uid, 42, 3); got != "simcfg-1234abcd5678-s42-a3" {
		t.Fatalf("name = %q, want simcfg-1234abcd5678-s42-a3", got)
	}
	// The name is stable for the identity regardless of any round value (the
	// function takes no round argument by design).
	for _, attempt := range []int{1, 2} {
		if a, b := RunnerConfigMapName(uid, 7, attempt), RunnerConfigMapName(uid, 7, attempt); a != b {
			t.Fatalf("name not stable: %q vs %q", a, b)
		}
	}
}

func apierrorsIsNotFound(err error) bool {
	return apierrors.IsNotFound(err)
}
