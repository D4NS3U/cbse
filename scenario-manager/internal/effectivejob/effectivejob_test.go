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

package effectivejob

import (
	"encoding/json"
	"reflect"
	"strconv"
	"strings"
	"testing"

	experimentalpha4 "github.com/D4NS3U/cbse/experiment-operator/api/alpha4"
	"github.com/D4NS3U/cbse/scenario-manager/internal/nats"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

var validDigest = "registry.example.com/cbse/runner@sha256:" + strings.Repeat("a", 64)

func newExperiment(uid string, tmpl *batchv1.JobTemplateSpec) *experimentalpha4.SimulationExperiment {
	return &experimentalpha4.SimulationExperiment{
		ObjectMeta: metav1.ObjectMeta{Name: "exp-x", Namespace: "ns-x", UID: types.UID(uid)},
		Spec: experimentalpha4.SimulationExperimentSpec{
			Runner:     experimentalpha4.RunnerSpec{JobTemplate: tmpl},
			Translator: experimentalpha4.TranslatorSpec{RegistryAuthSecretRef: corev1.LocalObjectReference{Name: "cbse-registry-auth"}},
		},
	}
}

// requireDefaultTemplateShape asserts the SM-controlled fields that the default
// (no custom template) Job must carry.
func requireDefaultTemplateShape(t *testing.T, job *batchv1.Job, exp *experimentalpha4.SimulationExperiment, scenarioID, attempt, round, reps int) {
	t.Helper()

	// Round 1 keeps today's exact byte-identical name; rounds >= 2 append -r<round>.
	wantName := "simrun-" + nats.UIDPrefix(string(exp.UID)) + "-s" + strconv.Itoa(scenarioID) + "-a" + strconv.Itoa(attempt)
	if round > 1 {
		wantName += "-r" + strconv.Itoa(round)
	}
	if job.Name != wantName {
		t.Fatalf("Job name = %q, want %q", job.Name, wantName)
	}
	if job.Namespace != exp.Namespace {
		t.Fatalf("Job namespace = %q, want %q", job.Namespace, exp.Namespace)
	}

	if job.Spec.CompletionMode == nil || *job.Spec.CompletionMode != batchv1.IndexedCompletion {
		t.Fatalf("Job completionMode = %v, want Indexed", job.Spec.CompletionMode)
	}
	if job.Spec.Completions == nil || *job.Spec.Completions != int32(reps) {
		t.Fatalf("Job completions = %v, want %d", job.Spec.Completions, reps)
	}
	if job.Spec.Parallelism == nil || *job.Spec.Parallelism != int32(reps) {
		t.Fatalf("Job parallelism = %v, want %d", job.Spec.Parallelism, reps)
	}
	if job.Spec.BackoffLimit == nil || *job.Spec.BackoffLimit != 4 {
		t.Fatalf("Job backoffLimit = %v, want 4", job.Spec.BackoffLimit)
	}
	if job.Spec.BackoffLimitPerIndex != nil {
		t.Fatalf("Job backoffLimitPerIndex = %v, want nil", job.Spec.BackoffLimitPerIndex)
	}
	if job.Spec.MaxFailedIndexes != nil {
		t.Fatalf("Job maxFailedIndexes = %v, want nil", job.Spec.MaxFailedIndexes)
	}
	if job.Spec.TTLSecondsAfterFinished != nil {
		t.Fatalf("Job ttlSecondsAfterFinished = %v, want nil", job.Spec.TTLSecondsAfterFinished)
	}
	if job.Spec.ActiveDeadlineSeconds != nil {
		t.Fatalf("Job activeDeadlineSeconds = %v, want nil for default template", job.Spec.ActiveDeadlineSeconds)
	}

	if len(job.OwnerReferences) != 1 {
		t.Fatalf("Job ownerReferences len = %d, want 1", len(job.OwnerReferences))
	}
	or := job.OwnerReferences[0]
	if or.Controller == nil || !*or.Controller || or.BlockOwnerDeletion != nil && *or.BlockOwnerDeletion {
		t.Fatalf("Job owner ref controller=%v blockOwnerDeletion=%v, want controller=true blockOwnerDeletion=false", or.Controller, or.BlockOwnerDeletion)
	}
	if or.UID != exp.UID || or.Name != exp.Name {
		t.Fatalf("Job owner ref uid=%q name=%q, want uid=%q name=%q", or.UID, or.Name, exp.UID, exp.Name)
	}
	if or.APIVersion != "experiment.cbse.terministic.de/alpha4" || or.Kind != "SimulationExperiment" {
		t.Fatalf("Job owner ref apiVersion=%q kind=%q, want alpha4/SimulationExperiment", or.APIVersion, or.Kind)
	}

	// Labels on both Job and Pod template.
	wantLabels := map[string]string{
		"experiment.cbse.terministic.de/project":             exp.Name,
		"experiment.cbse.terministic.de/experiment-uid":      string(exp.UID),
		"experiment.cbse.terministic.de/scenario-id":         strconv.Itoa(scenarioID),
		"experiment.cbse.terministic.de/translation-attempt": strconv.Itoa(attempt),
		"experiment.cbse.terministic.de/runner-round":        strconv.Itoa(round),
	}
	for k, v := range wantLabels {
		if got := job.Labels[k]; got != v {
			t.Fatalf("Job label %s = %q, want %q", k, got, v)
		}
		if got := job.Spec.Template.Labels[k]; got != v {
			t.Fatalf("Pod label %s = %q, want %q", k, got, v)
		}
	}

	// Pod contract.
	pod := &job.Spec.Template.Spec
	if pod.ServiceAccountName != "simrunner-"+nats.UIDPrefix(string(exp.UID)) {
		t.Fatalf("Pod serviceAccountName = %q, want simrunner-<uidPrefix>", pod.ServiceAccountName)
	}
	if pod.AutomountServiceAccountToken == nil || *pod.AutomountServiceAccountToken {
		t.Fatalf("Pod automountServiceAccountToken = %v, want false", pod.AutomountServiceAccountToken)
	}
	if pod.RestartPolicy != corev1.RestartPolicyNever {
		t.Fatalf("Pod restartPolicy = %q, want Never", pod.RestartPolicy)
	}
	if pod.SecurityContext == nil || pod.SecurityContext.SeccompProfile == nil || pod.SecurityContext.SeccompProfile.Type != corev1.SeccompProfileTypeRuntimeDefault {
		t.Fatalf("Pod seccomp not RuntimeDefault: %+v", pod.SecurityContext)
	}

	// imagePullSecrets: exactly the registry secret.
	if len(pod.ImagePullSecrets) != 1 || pod.ImagePullSecrets[0].Name != "cbse-registry-auth" {
		t.Fatalf("Pod imagePullSecrets = %+v, want [cbse-registry-auth]", pod.ImagePullSecrets)
	}

	// Exactly one runner container with the accepted image and non-root security.
	if len(pod.Containers) != 1 {
		t.Fatalf("default Pod containers len = %d, want 1", len(pod.Containers))
	}
	c := pod.Containers[0]
	if c.Name != "runner" {
		t.Fatalf("container name = %q, want runner", c.Name)
	}
	if c.Image != validDigest {
		t.Fatalf("runner image = %q, want %q", c.Image, validDigest)
	}
	requireContainerSecurity(t, &c)
}

func requireContainerSecurity(t *testing.T, c *corev1.Container) {
	t.Helper()
	if c.SecurityContext == nil {
		t.Fatalf("container %q has nil security context", c.Name)
	}
	if c.SecurityContext.RunAsNonRoot == nil || !*c.SecurityContext.RunAsNonRoot {
		t.Fatalf("container %q runAsNonRoot = %v, want true", c.Name, c.SecurityContext.RunAsNonRoot)
	}
	if c.SecurityContext.AllowPrivilegeEscalation == nil || *c.SecurityContext.AllowPrivilegeEscalation {
		t.Fatalf("container %q allowPrivilegeEscalation = %v, want false", c.Name, c.SecurityContext.AllowPrivilegeEscalation)
	}
	if c.SecurityContext.Capabilities == nil || len(c.SecurityContext.Capabilities.Drop) != 1 || c.SecurityContext.Capabilities.Drop[0] != "ALL" {
		t.Fatalf("container %q capabilities.drop = %+v, want [ALL]", c.Name, c.SecurityContext.Capabilities)
	}
}

func TestBuildDefaultTemplate(t *testing.T) {
	exp := newExperiment("1234abcd-5678-4321-abcd-9999ccccdddd", nil)
	job, err := Build(BuildRequest{Experiment: exp, ScenarioID: 42, TranslationAttempt: 1, Round: 1, NumberOfReps: 7, ContainerImage: validDigest})
	if err != nil {
		t.Fatalf("Build default template: %v", err)
	}
	requireDefaultTemplateShape(t, job, exp, 42, 1, 1, 7)
}

// TestBuildRoundOneNameByteIdentical is the round-1 regression pin: a round-1
// Job name must equal today's exact single-round format
// simrun-<uid12>-s<scenario-id>-a<attempt> byte for byte, with the runner-round
// label present as "1".
func TestBuildRoundOneNameByteIdentical(t *testing.T) {
	exp := newExperiment("1234abcd-5678-4321-abcd-9999ccccdddd", nil)
	job, err := Build(BuildRequest{Experiment: exp, ScenarioID: 42, TranslationAttempt: 3, Round: 1, NumberOfReps: 5, ContainerImage: validDigest})
	if err != nil {
		t.Fatalf("Build round 1: %v", err)
	}
	want := "simrun-1234abcd5678-s42-a3"
	if job.Name != want {
		t.Fatalf("round-1 Job name = %q; want %q (byte-identical single-round format)", job.Name, want)
	}
	if got := job.Labels["experiment.cbse.terministic.de/runner-round"]; got != "1" {
		t.Fatalf("round-1 runner-round label = %q; want \"1\"", got)
	}
	if got := job.Spec.Template.Labels["experiment.cbse.terministic.de/runner-round"]; got != "1" {
		t.Fatalf("round-1 Pod runner-round label = %q; want \"1\"", got)
	}
}

// TestBuildRoundTwoNameAndLabel proves the round >= 2 naming: the -r<round>
// suffix appears only from round 2 on, and the runner-round label carries the
// round on both the Job and the Pod template.
func TestBuildRoundTwoNameAndLabel(t *testing.T) {
	exp := newExperiment("1234abcd-5678-4321-abcd-9999ccccdddd", nil)
	job, err := Build(BuildRequest{Experiment: exp, ScenarioID: 42, TranslationAttempt: 3, Round: 2, NumberOfReps: 5, ContainerImage: validDigest})
	if err != nil {
		t.Fatalf("Build round 2: %v", err)
	}
	want := "simrun-1234abcd5678-s42-a3-r2"
	if job.Name != want {
		t.Fatalf("round-2 Job name = %q; want %q", job.Name, want)
	}
	const roundLabel = "experiment.cbse.terministic.de/runner-round"
	if got := job.Labels[roundLabel]; got != "2" {
		t.Fatalf("round-2 Job runner-round label = %q; want \"2\"", got)
	}
	if got := job.Spec.Template.Labels[roundLabel]; got != "2" {
		t.Fatalf("round-2 Pod runner-round label = %q; want \"2\"", got)
	}
	// Round-1 and round-2 names for the same scenario/attempt never collide.
	j1, err := Build(BuildRequest{Experiment: exp, ScenarioID: 42, TranslationAttempt: 3, Round: 1, NumberOfReps: 5, ContainerImage: validDigest})
	if err != nil {
		t.Fatalf("Build round 1: %v", err)
	}
	if j1.Name == job.Name {
		t.Fatalf("round-1 and round-2 Job names collide: %q", job.Name)
	}
}

// TestBuildRejectsRoundOutOfRange proves the round input validation.
func TestBuildRejectsRoundOutOfRange(t *testing.T) {
	exp := newExperiment("1234abcd-5678-4321-abcd-9999ccccdddd", nil)
	for _, round := range []int{0, -1} {
		if _, err := Build(BuildRequest{Experiment: exp, ScenarioID: 1, TranslationAttempt: 1, Round: round, NumberOfReps: 1, ContainerImage: validDigest}); err == nil {
			t.Fatalf("round %d: expected error, got nil", round)
		}
	}
}

func TestBuildMaxValidReps(t *testing.T) {
	exp := newExperiment("1234abcd-5678-4321-abcd-9999ccccdddd", nil)
	job, err := Build(BuildRequest{Experiment: exp, ScenarioID: 1, TranslationAttempt: 1, Round: 1, NumberOfReps: 100000, ContainerImage: validDigest})
	if err != nil {
		t.Fatalf("Build 100000 reps: %v", err)
	}
	if *job.Spec.Completions != 100000 || *job.Spec.Parallelism != 100000 {
		t.Fatalf("completions/parallelism = %d/%d, want 100000/100000", *job.Spec.Completions, *job.Spec.Parallelism)
	}
}

func TestBuildRejectsRepsOutOfRange(t *testing.T) {
	cases := []int{0, -1, 100001, 1_000_000}
	for _, reps := range cases {
		exp := newExperiment("1234abcd-5678-4321-abcd-9999ccccdddd", nil)
		_, err := Build(BuildRequest{Experiment: exp, ScenarioID: 1, TranslationAttempt: 1, Round: 1, NumberOfReps: reps, ContainerImage: validDigest})
		if err == nil {
			t.Fatalf("reps %d: expected error, got nil", reps)
		}
	}
}

func TestBuildRejectsNonDigestImage(t *testing.T) {
	exp := newExperiment("1234abcd-5678-4321-abcd-9999ccccdddd", nil)
	_, err := Build(BuildRequest{Experiment: exp, ScenarioID: 1, TranslationAttempt: 1, Round: 1, NumberOfReps: 1, ContainerImage: "registry.example.com/runner:latest"})
	if err == nil {
		t.Fatalf("non-digest image: expected error, got nil")
	}
}

func TestBuildRejectsNilExperiment(t *testing.T) {
	if _, err := Build(BuildRequest{ScenarioID: 1, TranslationAttempt: 1, Round: 1, NumberOfReps: 1, ContainerImage: validDigest}); err == nil {
		t.Fatal("nil experiment: expected error")
	}
}

func TestBuildRejectsBadScenarioAndAttempt(t *testing.T) {
	exp := newExperiment("1234abcd-5678-4321-abcd-9999ccccdddd", nil)
	for _, req := range []BuildRequest{
		{Experiment: exp, ScenarioID: 0, TranslationAttempt: 1, Round: 1, NumberOfReps: 1, ContainerImage: validDigest},
		{Experiment: exp, ScenarioID: 1, TranslationAttempt: 0, Round: 1, NumberOfReps: 1, ContainerImage: validDigest},
	} {
		if _, err := Build(req); err == nil {
			t.Fatalf("ScenarioID=%d TranslationAttempt=%d: expected error", req.ScenarioID, req.TranslationAttempt)
		}
	}
}

func TestBuildCustomTemplateMergesUserFields(t *testing.T) {
	deadline := int64(120)
	uid := int64(1000)
	ro := true
	tmpl := &batchv1.JobTemplateSpec{
		ObjectMeta: metav1.ObjectMeta{
			Labels:      map[string]string{"app.example.com/team": "sims"},
			Annotations: map[string]string{"app.example.com/owner": "research"},
		},
		Spec: batchv1.JobSpec{
			ActiveDeadlineSeconds: &deadline,
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels:      map[string]string{"app.example.com/cost-center": "lab-7"},
					Annotations: map[string]string{"prometheus.io/scrape": "true"},
				},
				Spec: corev1.PodSpec{
					ImagePullSecrets: []corev1.LocalObjectReference{
						{Name: "registry.example.com-pull"},
						{Name: "cbse-registry-auth"}, // already present; must not duplicate
					},
					SecurityContext: &corev1.PodSecurityContext{
						RunAsUser:      &uid,
						FSGroup:        &uid,
						SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeUnconfined}, // ignored template field; would be rejected by operator, but builder overrides to RuntimeDefault
					},
					Volumes: []corev1.Volume{{Name: "data", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}},
					Containers: []corev1.Container{
						{
							Name:  "runner",
							Image: "", // Operator forbids runner image; SM supplies accepted digest.
							SecurityContext: &corev1.SecurityContext{
								RunAsUser:              &uid,
								ReadOnlyRootFilesystem: &ro,
							},
							VolumeMounts: []corev1.VolumeMount{{Name: "data", MountPath: "/data"}},
						},
						{Name: "sidecar", Image: validDigest}, // auxiliary container image preserved, security added.
					},
					InitContainers: []corev1.Container{
						{Name: "init-setup", Image: validDigest},
					},
				},
			},
		},
	}
	exp := newExperiment("1234abcd-5678-4321-abcd-9999ccccdddd", tmpl)

	job, err := Build(BuildRequest{Experiment: exp, ScenarioID: 9, TranslationAttempt: 2, Round: 1, NumberOfReps: 3, ContainerImage: validDigest})
	if err != nil {
		t.Fatalf("Build custom template: %v", err)
	}

	// Job-level annotations preserved from template; reserved labels added.
	if got := job.Annotations["app.example.com/owner"]; got != "research" {
		t.Fatalf("Job annotation lost: %q", got)
	}
	if got := job.Labels["app.example.com/team"]; got != "sims" {
		t.Fatalf("Job user label lost: %q", got)
	}
	for k, v := range map[string]string{
		"experiment.cbse.terministic.de/project":             exp.Name,
		"experiment.cbse.terministic.de/experiment-uid":      string(exp.UID),
		"experiment.cbse.terministic.de/scenario-id":         "9",
		"experiment.cbse.terministic.de/translation-attempt": "2",
		"experiment.cbse.terministic.de/runner-round":        "1",
	} {
		if got := job.Labels[k]; got != v {
			t.Fatalf("Job reserved label %s = %q, want %q", k, got, v)
		}
		if got := job.Spec.Template.Labels[k]; got != v {
			t.Fatalf("Pod reserved label %s = %q, want %q", k, got, v)
		}
	}

	// activeDeadlineSeconds preserved from template.
	if job.Spec.ActiveDeadlineSeconds == nil || *job.Spec.ActiveDeadlineSeconds != 120 {
		t.Fatalf("activeDeadlineSeconds = %v, want 120", job.Spec.ActiveDeadlineSeconds)
	}

	pod := &job.Spec.Template.Spec

	// User pod security context identity preserved; seccomp overridden to RuntimeDefault.
	if pod.SecurityContext == nil || pod.SecurityContext.RunAsUser == nil || *pod.SecurityContext.RunAsUser != 1000 {
		t.Fatalf("pod RunAsUser not preserved: %+v", pod.SecurityContext)
	}
	if pod.SecurityContext.FSGroup == nil || *pod.SecurityContext.FSGroup != 1000 {
		t.Fatalf("pod FSGroup not preserved: %+v", pod.SecurityContext)
	}
	if pod.SecurityContext.SeccompProfile.Type != corev1.SeccompProfileTypeRuntimeDefault {
		t.Fatalf("pod seccomp = %v, want RuntimeDefault", pod.SecurityContext.SeccompProfile.Type)
	}

	// Volumes preserved.
	if len(pod.Volumes) != 1 || pod.Volumes[0].Name != "data" {
		t.Fatalf("volumes not preserved: %+v", pod.Volumes)
	}

	// imagePullSecrets: user secret + registry secret, sorted and de-duped (registry not duplicated).
	wantSecrets := []string{"cbse-registry-auth", "registry.example.com-pull"}
	if len(pod.ImagePullSecrets) != 2 {
		t.Fatalf("imagePullSecrets len = %d, want 2", len(pod.ImagePullSecrets))
	}
	for i, name := range wantSecrets {
		if pod.ImagePullSecrets[i].Name != name {
			t.Fatalf("imagePullSecrets[%d] = %q, want %q (sorted+deduped)", i, pod.ImagePullSecrets[i].Name, name)
		}
	}

	// Runner image replaced with accepted digest; user identity preserved; non-root added.
	runner := pod.Containers[0]
	if runner.Name != "runner" {
		t.Fatalf("containers[0] name = %q, want runner", runner.Name)
	}
	if runner.Image != validDigest {
		t.Fatalf("runner image = %q, want accepted digest", runner.Image)
	}
	if runner.SecurityContext == nil || runner.SecurityContext.RunAsUser == nil || *runner.SecurityContext.RunAsUser != 1000 {
		t.Fatalf("runner RunAsUser not preserved: %+v", runner.SecurityContext)
	}
	if runner.SecurityContext.ReadOnlyRootFilesystem == nil || !*runner.SecurityContext.ReadOnlyRootFilesystem {
		t.Fatalf("runner ReadOnlyRootFilesystem not preserved: %+v", runner.SecurityContext)
	}
	requireContainerSecurity(t, &runner)
	if len(runner.VolumeMounts) != 1 || runner.VolumeMounts[0].Name != "data" {
		t.Fatalf("runner volumeMounts not preserved: %+v", runner.VolumeMounts)
	}

	// Sidecar image preserved; security added.
	side := pod.Containers[1]
	if side.Image != validDigest {
		t.Fatalf("sidecar image = %q, want preserved %q", side.Image, validDigest)
	}
	requireContainerSecurity(t, &side)

	// Init container image preserved; security added.
	if len(pod.InitContainers) != 1 {
		t.Fatalf("initContainers len = %d, want 1", len(pod.InitContainers))
	}
	requireContainerSecurity(t, &pod.InitContainers[0])
}

func TestBuildCustomTemplateRejectsMissingRunner(t *testing.T) {
	tmpl := &batchv1.JobTemplateSpec{
		Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{{Name: "other", Image: validDigest}},
			},
		}},
	}
	exp := newExperiment("1234abcd-5678-4321-abcd-9999ccccdddd", tmpl)
	if _, err := Build(BuildRequest{Experiment: exp, ScenarioID: 1, TranslationAttempt: 1, Round: 1, NumberOfReps: 1, ContainerImage: validDigest}); err == nil {
		t.Fatal("missing runner container: expected error")
	}
}

func TestBuildCustomTemplateRejectsDuplicateRunner(t *testing.T) {
	tmpl := &batchv1.JobTemplateSpec{
		Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{
					{Name: "runner"},
					{Name: "runner"},
				},
			},
		}},
	}
	exp := newExperiment("1234abcd-5678-4321-abcd-9999ccccdddd", tmpl)
	if _, err := Build(BuildRequest{Experiment: exp, ScenarioID: 1, TranslationAttempt: 1, Round: 1, NumberOfReps: 1, ContainerImage: validDigest}); err == nil {
		t.Fatal("duplicate runner container: expected error")
	}
}

func TestBuildDoesNotMutateExperiment(t *testing.T) {
	tmpl := &batchv1.JobTemplateSpec{
		ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"keep": "me"}},
		Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{{Name: "runner"}},
			},
		}},
	}
	exp := newExperiment("1234abcd-5678-4321-abcd-9999ccccdddd", tmpl)
	if _, err := Build(BuildRequest{Experiment: exp, ScenarioID: 1, TranslationAttempt: 1, Round: 1, NumberOfReps: 1, ContainerImage: validDigest,
		RootSeed: 123456789, ScenarioSeed: 1001, ReplicationOffset: 30}); err != nil {
		t.Fatalf("Build: %v", err)
	}
	// The CR's template runner container must still have an empty image and no
	// framework coordinate env: the builder is non-mutating.
	if c := exp.Spec.Runner.JobTemplate.Spec.Template.Spec.Containers[0]; c.Image != "" || len(c.Env) != 0 {
		t.Fatalf("Build mutated experiment template runner: image=%q env=%+v", c.Image, c.Env)
	}
	// The CR's labels must be untouched.
	if got := exp.Spec.Runner.JobTemplate.Labels["keep"]; got != "me" {
		t.Fatalf("Build mutated experiment template labels: %q", got)
	}
}

func TestBuildDeterministicNameAndSA(t *testing.T) {
	exp := newExperiment("1234abcd-5678-4321-abcd-9999ccccdddd", nil)
	j1, _ := Build(BuildRequest{Experiment: exp, ScenarioID: 5, TranslationAttempt: 1, Round: 1, NumberOfReps: 1, ContainerImage: validDigest})
	exp2 := newExperiment("1234abcd-5678-4321-abcd-9999ccccdddd", nil)
	j2, _ := Build(BuildRequest{Experiment: exp2, ScenarioID: 5, TranslationAttempt: 1, Round: 1, NumberOfReps: 1, ContainerImage: validDigest})
	if j1.Name != j2.Name || j1.Spec.Template.Spec.ServiceAccountName != j2.Spec.Template.Spec.ServiceAccountName {
		t.Fatalf("name/SA not deterministic across equal UIDs: %q/%q vs %q/%q",
			j1.Name, j1.Spec.Template.Spec.ServiceAccountName, j2.Name, j2.Spec.Template.Spec.ServiceAccountName)
	}
}

func TestBuildImagePullSecretsSortsUnordered(t *testing.T) {
	tmpl := &batchv1.JobTemplateSpec{
		Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{
			Spec: corev1.PodSpec{
				ImagePullSecrets: []corev1.LocalObjectReference{
					{Name: "z-late"},
					{Name: "a-early"},
				},
				Containers: []corev1.Container{{Name: "runner"}},
			},
		}},
	}
	exp := newExperiment("1234abcd-5678-4321-abcd-9999ccccdddd", tmpl)
	job, err := Build(BuildRequest{Experiment: exp, ScenarioID: 1, TranslationAttempt: 1, Round: 1, NumberOfReps: 1, ContainerImage: validDigest})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	ips := job.Spec.Template.Spec.ImagePullSecrets
	want := []string{"a-early", "cbse-registry-auth", "z-late"}
	if len(ips) != 3 {
		t.Fatalf("imagePullSecrets len = %d, want 3", len(ips))
	}
	for i, w := range want {
		if ips[i].Name != w {
			t.Fatalf("imagePullSecrets[%d] = %q, want %q", i, ips[i].Name, w)
		}
	}
}

// frameworkCoordEnv is the expected four framework runtime coordinate entries,
// in the stable injection order, for the given persisted coordinates.
func frameworkCoordEnv(rootSeed, scenarioSeed int64, offset int) []corev1.EnvVar {
	return []corev1.EnvVar{
		{Name: "CBSE_ROOT_SEED", Value: strconv.FormatInt(rootSeed, 10)},
		{Name: "CBSE_SCENARIO_SEED", Value: strconv.FormatInt(scenarioSeed, 10)},
		{Name: "CBSE_REPLICATION_OFFSET", Value: strconv.Itoa(offset)},
		{Name: "CBSE_COMPLETION_INDEX", ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{
			APIVersion: "v1",
			FieldPath:  "metadata.annotations['batch.kubernetes.io/job-completion-index']",
		}}},
	}
}

// requireFrameworkCoordEnv asserts the runner container carries exactly the
// expected user env followed by the four framework coordinates in stable
// order, and that only the completion index uses a Downward API projection.
func requireFrameworkCoordEnv(t *testing.T, runner *corev1.Container, userEnv []corev1.EnvVar, rootSeed, scenarioSeed int64, offset int) {
	t.Helper()
	want := append(append([]corev1.EnvVar{}, userEnv...), frameworkCoordEnv(rootSeed, scenarioSeed, offset)...)
	if len(runner.Env) != len(want) {
		t.Fatalf("runner env len = %d, want %d: %+v", len(runner.Env), len(want), runner.Env)
	}
	for i, w := range want {
		if !reflect.DeepEqual(runner.Env[i], w) {
			t.Fatalf("runner env[%d] = %+v, want %+v", i, runner.Env[i], w)
		}
	}
	// The framework coordinates occupy the last four positions: the three
	// persisted values are literals and only the completion index uses a
	// Downward API projection.
	framework := runner.Env[len(runner.Env)-4:]
	for i := 0; i < 3; i++ {
		if framework[i].ValueFrom != nil {
			t.Fatalf("persisted coordinate %s must be a literal value, got valueFrom %+v", framework[i].Name, framework[i].ValueFrom)
		}
	}
	if w := framework[3]; w.Name != "CBSE_COMPLETION_INDEX" || w.Value != "" || w.ValueFrom == nil || w.ValueFrom.FieldRef == nil {
		t.Fatalf("completion index must be a Downward API fieldRef only: %+v", w)
	} else if w.ValueFrom.FieldRef.APIVersion != "v1" || w.ValueFrom.FieldRef.FieldPath != "metadata.annotations['batch.kubernetes.io/job-completion-index']" {
		t.Fatalf("completion index fieldRef = %+v, want v1 job-completion-index annotation", w.ValueFrom.FieldRef)
	}
}

// TestBuildInjectsFrameworkCoordinatesCustomTemplate proves D2.3 on a custom
// template: the four framework coordinates are appended after the preserved
// user env in stable order with exact values, the completion index is the
// only Downward API projection, and no init or sidecar container receives any
// of the four variables.
func TestBuildInjectsFrameworkCoordinatesCustomTemplate(t *testing.T) {
	userEnv := []corev1.EnvVar{
		{Name: "USER_FIRST", Value: "1"},
		{Name: "USER_DOWNWARD", ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{APIVersion: "v1", FieldPath: "metadata.name"}}},
	}
	tmpl := &batchv1.JobTemplateSpec{
		Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{
					{Name: "runner", Env: userEnv, EnvFrom: []corev1.EnvFromSource{{ConfigMapRef: &corev1.ConfigMapEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: "runner-cfg"}}}}},
					{Name: "sidecar", Image: validDigest, Env: []corev1.EnvVar{{Name: "SIDE", Value: "x"}}},
				},
				InitContainers: []corev1.Container{{Name: "init-setup", Image: validDigest, Env: []corev1.EnvVar{{Name: "INIT", Value: "y"}}}},
			},
		}},
	}
	exp := newExperiment("1234abcd-5678-4321-abcd-9999ccccdddd", tmpl)
	job, err := Build(BuildRequest{Experiment: exp, ScenarioID: 9, TranslationAttempt: 2, Round: 2, NumberOfReps: 3, ContainerImage: validDigest,
		RootSeed: 123456789, ScenarioSeed: 1001, ReplicationOffset: 30})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}

	runner := job.Spec.Template.Spec.Containers[0]
	requireFrameworkCoordEnv(t, &runner, userEnv, 123456789, 1001, 30)
	if len(runner.EnvFrom) != 1 || runner.EnvFrom[0].ConfigMapRef == nil {
		t.Fatalf("user envFrom not preserved: %+v", runner.EnvFrom)
	}

	// The ordinary sidecar and the init container are not assigned framework
	// stream coordinates: their env is exactly the user env, unchanged.
	if got := job.Spec.Template.Spec.Containers[1].Env; len(got) != 1 || got[0].Name != "SIDE" {
		t.Fatalf("sidecar env mutated: %+v", got)
	}
	if got := job.Spec.Template.Spec.InitContainers[0].Env; len(got) != 1 || got[0].Name != "INIT" {
		t.Fatalf("init container env mutated: %+v", got)
	}
}

// TestBuildDefaultAndCustomTemplateParity proves both the default and the
// custom template receive the same four variables with the same values and
// fieldRef.
func TestBuildDefaultAndCustomTemplateParity(t *testing.T) {
	tmpl := &batchv1.JobTemplateSpec{
		Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{{Name: "runner", Env: []corev1.EnvVar{{Name: "USER", Value: "v"}}}},
			},
		}},
	}
	req := BuildRequest{Experiment: newExperiment("1234abcd-5678-4321-abcd-9999ccccdddd", nil),
		ScenarioID: 3, TranslationAttempt: 1, Round: 2, NumberOfReps: 2, ContainerImage: validDigest,
		RootSeed: 123456789, ScenarioSeed: 1001, ReplicationOffset: 30}
	defaultJob, err := Build(req)
	if err != nil {
		t.Fatalf("Build default: %v", err)
	}
	req.Experiment = newExperiment("1234abcd-5678-4321-abcd-9999ccccdddd", tmpl)
	customJob, err := Build(req)
	if err != nil {
		t.Fatalf("Build custom: %v", err)
	}

	want := frameworkCoordEnv(123456789, 1001, 30)
	dEnv := defaultJob.Spec.Template.Spec.Containers[0].Env
	cEnv := customJob.Spec.Template.Spec.Containers[0].Env
	if len(dEnv) != len(want) {
		t.Fatalf("default template runner env len = %d, want %d", len(dEnv), len(want))
	}
	// The custom template's user env precedes the identical four coordinates.
	if len(cEnv) != len(want)+1 {
		t.Fatalf("custom template runner env len = %d, want %d", len(cEnv), len(want)+1)
	}
	for i, w := range want {
		if !reflect.DeepEqual(dEnv[i], w) || !reflect.DeepEqual(cEnv[i+1], w) {
			t.Fatalf("coordinate mismatch at %d: default %+v custom %+v want %+v", i, dEnv[i], cEnv[i+1], w)
		}
	}
}

// TestBuildRoundOffsetIndependentOfRoundAndReps proves the round/job name is
// not a seed-coordinate value: round 1 and round 2 with the same persisted
// coordinates carry byte-identical coordinate env even though their Job
// names differ, and a later round with cumulative offset 30 carries 30.
func TestBuildRoundOffsetIndependentOfRoundAndReps(t *testing.T) {
	build := func(round, reps int) *batchv1.Job {
		job, err := Build(BuildRequest{Experiment: newExperiment("1234abcd-5678-4321-abcd-9999ccccdddd", nil),
			ScenarioID: 3, TranslationAttempt: 1, Round: round, NumberOfReps: reps, ContainerImage: validDigest,
			RootSeed: 123456789, ScenarioSeed: 1001, ReplicationOffset: 30})
		if err != nil {
			t.Fatalf("Build round %d: %v", round, err)
		}
		return job
	}
	r1 := build(1, 4)
	r2 := build(2, 5)
	if r1.Name == r2.Name {
		t.Fatalf("round 1 and round 2 Job names collide: %q", r1.Name)
	}
	e1 := r1.Spec.Template.Spec.Containers[0].Env
	e2 := r2.Spec.Template.Spec.Containers[0].Env
	if len(e1) != 4 || len(e2) != 4 {
		t.Fatalf("env len round1=%d round2=%d, want 4 each", len(e1), len(e2))
	}
	for i := range e1 {
		if !reflect.DeepEqual(e1[i], e2[i]) {
			t.Fatalf("coordinate env differs between rounds at %d: %+v vs %+v (names must not be coordinates)", i, e1[i], e2[i])
		}
	}
	if got := e1[2]; got.Name != "CBSE_REPLICATION_OFFSET" || got.Value != "30" {
		t.Fatalf("round-2 offset env = %+v, want CBSE_REPLICATION_OFFSET=30", got)
	}
}

// TestBuildReplacementByteIdentical proves replacement construction for the
// same request is byte-identical: a retry that rebuilds the effective Job from
// the same persisted coordinates produces the same serialized manifest.
func TestBuildReplacementByteIdentical(t *testing.T) {
	req := func() BuildRequest {
		return BuildRequest{Experiment: newExperiment("1234abcd-5678-4321-abcd-9999ccccdddd", nil),
			ScenarioID: 4, TranslationAttempt: 2, Round: 2, NumberOfReps: 6, ContainerImage: validDigest,
			RootSeed: 123456789, ScenarioSeed: 1001, ReplicationOffset: 30}
	}
	j1, err := Build(req())
	if err != nil {
		t.Fatalf("Build first: %v", err)
	}
	j2, err := Build(req())
	if err != nil {
		t.Fatalf("Build replacement: %v", err)
	}
	b1, err := json.Marshal(j1)
	if err != nil {
		t.Fatalf("marshal first: %v", err)
	}
	b2, err := json.Marshal(j2)
	if err != nil {
		t.Fatalf("marshal replacement: %v", err)
	}
	if string(b1) != string(b2) {
		t.Fatalf("replacement construction not byte-identical:\nfirst=%s\nreplacement=%s", b1, b2)
	}
}

// TestBuildRejectsReservedCoordConflict proves fail-closed behavior on an
// existing exact reserved variable, whether in the runner or in an init
// container.
func TestBuildRejectsReservedCoordConflict(t *testing.T) {
	conflicts := []struct {
		name string
		env  corev1.EnvVar
		init bool
	}{
		{name: "runner root seed", env: corev1.EnvVar{Name: "CBSE_ROOT_SEED", Value: "0"}},
		{name: "runner scenario seed", env: corev1.EnvVar{Name: "CBSE_SCENARIO_SEED", ValueFrom: &corev1.EnvVarSource{}}},
		{name: "runner replication offset", env: corev1.EnvVar{Name: "CBSE_REPLICATION_OFFSET", Value: "5"}},
		{name: "runner completion index", env: corev1.EnvVar{Name: "CBSE_COMPLETION_INDEX", ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{APIVersion: "v1", FieldPath: "metadata.annotations['batch.kubernetes.io/job-completion-index']"}}}},
		{name: "init container completion index", init: true, env: corev1.EnvVar{Name: "CBSE_COMPLETION_INDEX", Value: "forged"}},
	}
	for _, c := range conflicts {
		t.Run(c.name, func(t *testing.T) {
			tmpl := &batchv1.JobTemplateSpec{
				Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers:     []corev1.Container{{Name: "runner"}},
						InitContainers: []corev1.Container{{Name: "init-setup", Image: validDigest}},
					},
				}},
			}
			if c.init {
				tmpl.Spec.Template.Spec.InitContainers[0].Env = []corev1.EnvVar{c.env}
			} else {
				tmpl.Spec.Template.Spec.Containers[0].Env = []corev1.EnvVar{c.env}
			}
			exp := newExperiment("1234abcd-5678-4321-abcd-9999ccccdddd", tmpl)
			_, err := Build(BuildRequest{Experiment: exp, ScenarioID: 1, TranslationAttempt: 1, Round: 1, NumberOfReps: 1, ContainerImage: validDigest,
				RootSeed: 1, ScenarioSeed: 1, ReplicationOffset: 0})
			if err == nil {
				t.Fatalf("reserved env %s accepted: want fail-closed error", c.env.Name)
			}
		})
	}
}

// TestBuildRejectsNegativeSeedOrOffset proves invalid coordinate values fail
// closed before the Job is constructed (and so before any Kubernetes create).
func TestBuildRejectsNegativeSeedOrOffset(t *testing.T) {
	base := BuildRequest{Experiment: newExperiment("1234abcd-5678-4321-abcd-9999ccccdddd", nil),
		ScenarioID: 1, TranslationAttempt: 1, Round: 1, NumberOfReps: 1, ContainerImage: validDigest,
		RootSeed: 0, ScenarioSeed: 0, ReplicationOffset: 0}
	negative := func(mutate func(*BuildRequest), what string) {
		t.Run(what, func(t *testing.T) {
			req := base
			mutate(&req)
			if _, err := Build(req); err == nil {
				t.Fatalf("%s: expected error, got nil", what)
			}
		})
	}
	negative(func(r *BuildRequest) { r.RootSeed = -1 }, "negative root seed")
	negative(func(r *BuildRequest) { r.ScenarioSeed = -1 }, "negative scenario seed")
	negative(func(r *BuildRequest) { r.ReplicationOffset = -1 }, "negative replication offset")
}

// TestBuildZeroAndMaxInt64SeedsSerialize proves the persisted coordinate
// serialization at the boundaries: zero and MaxInt64 serialize to their exact
// decimal spellings.
func TestBuildZeroAndMaxInt64SeedsSerialize(t *testing.T) {
	job, err := Build(BuildRequest{Experiment: newExperiment("1234abcd-5678-4321-abcd-9999ccccdddd", nil),
		ScenarioID: 1, TranslationAttempt: 1, Round: 1, NumberOfReps: 1, ContainerImage: validDigest,
		RootSeed: 0, ScenarioSeed: 9223372036854775807, ReplicationOffset: 0})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	env := job.Spec.Template.Spec.Containers[0].Env
	if env[0].Value != "0" || env[1].Value != "9223372036854775807" || env[2].Value != "0" {
		t.Fatalf("boundary serialization = %q/%q/%q, want 0/9223372036854775807/0", env[0].Value, env[1].Value, env[2].Value)
	}
}

// ---- A2: runner artifact ConfigMap and Result DB mount contract ----

var (
	validBaseDigest = "registry.example.com/cbse/runner-base@sha256:" + strings.Repeat("b", 64)
	acceptedFiles   = map[string]string{"main.py": "print('sim')\n", "scenario.json": `{"reps": 4}`}
)

// artifactConfigShape asserts the file-bearing Pod additions: the two reserved
// volumes, the two read-only runner mounts, and the exact volume sources
// (deterministic ConfigMap name and <experiment-name>-resultdb-sct Secret).
func artifactConfigShape(t *testing.T, job *batchv1.Job, exp *experimentalpha4.SimulationExperiment, scenarioID, attempt int) {
	t.Helper()
	pod := &job.Spec.Template.Spec

	byName := map[string]corev1.Volume{}
	for _, v := range pod.Volumes {
		byName[v.Name] = v
	}
	if v, ok := byName["cbse-runner-config"]; !ok || v.ConfigMap == nil {
		t.Fatalf("artifact configmap volume missing or wrong source: %+v", pod.Volumes)
	} else if want := "simcfg-" + nats.UIDPrefix(string(exp.UID)) + "-s" + strconv.Itoa(scenarioID) + "-a" + strconv.Itoa(attempt); v.ConfigMap.Name != want {
		t.Fatalf("configmap volume source = %q, want %q", v.ConfigMap.Name, want)
	}
	if v, ok := byName["resultdb-connection"]; !ok || v.Secret == nil {
		t.Fatalf("resultdb Secret volume missing or wrong source: %+v", pod.Volumes)
	} else if v.Secret.SecretName != exp.Name+"-resultdb-sct" {
		t.Fatalf("resultdb Secret volume source = %q, want %q", v.Secret.SecretName, exp.Name+"-resultdb-sct")
	}

	var runner *corev1.Container
	for i := range pod.Containers {
		if pod.Containers[i].Name == "runner" {
			runner = &pod.Containers[i]
		}
	}
	if runner == nil {
		t.Fatal("runner container missing")
	}
	mounts := map[string]corev1.VolumeMount{}
	for _, m := range runner.VolumeMounts {
		mounts[m.MountPath] = m
	}
	for _, p := range []string{"/opt/cbse/config", "/resultdb-connection"} {
		m, ok := mounts[p]
		if !ok {
			t.Fatalf("runner missing reserved mount %s: %+v", p, runner.VolumeMounts)
		}
		if !m.ReadOnly {
			t.Fatalf("runner mount %s is not read-only", p)
		}
	}
	if m := mounts["/opt/cbse/config"]; m.Name != "cbse-runner-config" {
		t.Fatalf("runner config mount name = %q, want cbse-runner-config", m.Name)
	}
	if m := mounts["/resultdb-connection"]; m.Name != "resultdb-connection" {
		t.Fatalf("runner resultdb mount name = %q, want resultdb-connection", m.Name)
	}

	// The mounts land only on the regular runner container, never on init or
	// sidecar containers.
	for i := range pod.InitContainers {
		for _, m := range pod.InitContainers[i].VolumeMounts {
			if m.MountPath == "/opt/cbse/config" || m.MountPath == "/resultdb-connection" {
				t.Fatalf("init container %s carries a reserved mount", pod.InitContainers[i].Name)
			}
		}
	}
}

// TestBuildConfigMapOnlyDefaultTemplate proves the map-only default-template
// contract: base digest, the reserved config volume/mount, the restricted
// Result DB Secret mount, and the settled entrypoint command
// (python3 /opt/cbse/config/main.py).
func TestBuildConfigMapOnlyDefaultTemplate(t *testing.T) {
	exp := newExperiment("1234abcd-5678-4321-abcd-9999ccccdddd", nil)
	job, err := Build(BuildRequest{
		Experiment: exp, ScenarioID: 42, TranslationAttempt: 1, Round: 1, NumberOfReps: 7,
		ContainerImage: validBaseDigest, ConfigMap: acceptedFiles, ArtifactMode: ModeConfigMap,
	})
	if err != nil {
		t.Fatalf("Build configmap-only: %v", err)
	}
	artifactConfigShape(t, job, exp, 42, 1)
	runner := job.Spec.Template.Spec.Containers[0]
	if runner.Image != validBaseDigest {
		t.Fatalf("runner image = %q, want the exact base digest", runner.Image)
	}
	if len(runner.Command) != 1 || runner.Command[0] != "python3" {
		t.Fatalf("map-only command = %+v, want [python3]", runner.Command)
	}
	if len(runner.Args) != 1 || runner.Args[0] != "/opt/cbse/config/main.py" {
		t.Fatalf("map-only args = %+v, want [/opt/cbse/config/main.py]", runner.Args)
	}
}

// TestBuildBothModeKeepsEntrypoint proves the combined-outcome contract: the
// generated image digest and entrypoint are preserved (no command injection),
// and the input files are mounted externally.
func TestBuildBothModeKeepsEntrypoint(t *testing.T) {
	exp := newExperiment("1234abcd-5678-4321-abcd-9999ccccdddd", nil)
	job, err := Build(BuildRequest{
		Experiment: exp, ScenarioID: 42, TranslationAttempt: 2, Round: 3, NumberOfReps: 5,
		ContainerImage: validDigest, ConfigMap: map[string]string{"scenario.json": `{"reps": 5}`}, ArtifactMode: ModeBoth,
	})
	if err != nil {
		t.Fatalf("Build both mode: %v", err)
	}
	artifactConfigShape(t, job, exp, 42, 2)
	runner := job.Spec.Template.Spec.Containers[0]
	if runner.Image != validDigest {
		t.Fatalf("runner image = %q, want the accepted generated digest", runner.Image)
	}
	if len(runner.Command) != 0 || len(runner.Args) != 0 {
		t.Fatalf("both-mode command/args = %+v/%+v, want none (generated image entrypoint kept)", runner.Command, runner.Args)
	}
	// The Job identity is round-scoped while the ConfigMap identity is not.
	if job.Name != "simrun-1234abcd5678-s42-a2-r3" {
		t.Fatalf("Job name = %q, want simrun-1234abcd5678-s42-a2-r3", job.Name)
	}
}

// TestBuildImageOnlyCreatesNoArtifactMount proves the image-only outcome: no
// artifact ConfigMap volume, no Result DB Secret mount, no command — the
// existing command and mounts are kept untouched.
func TestBuildImageOnlyCreatesNoArtifactMount(t *testing.T) {
	exp := newExperiment("1234abcd-5678-4321-abcd-9999ccccdddd", nil)
	job, err := Build(BuildRequest{
		Experiment: exp, ScenarioID: 42, TranslationAttempt: 1, Round: 1, NumberOfReps: 7,
		ContainerImage: validDigest, ArtifactMode: ModeImage,
	})
	if err != nil {
		t.Fatalf("Build image-only: %v", err)
	}
	pod := &job.Spec.Template.Spec
	if len(pod.Volumes) != 0 {
		t.Fatalf("image-only volumes = %+v, want none", pod.Volumes)
	}
	runner := pod.Containers[0]
	if len(runner.VolumeMounts) != 0 || len(runner.Command) != 0 || len(runner.Args) != 0 {
		t.Fatalf("image-only runner mounts/command = %+v/%+v/%+v, want none", runner.VolumeMounts, runner.Command, runner.Args)
	}
}

// TestBuildConfigMapNameStableAcrossRounds proves the map identity derives
// from experiment UID, scenario, and translation attempt only: rounds (waves)
// of the same scenario/attempt reference the same deterministic ConfigMap
// name while the Job names differ.
func TestBuildConfigMapNameStableAcrossRounds(t *testing.T) {
	exp := newExperiment("1234abcd-5678-4321-abcd-9999ccccdddd", nil)
	var jobs []*batchv1.Job
	for _, round := range []int{1, 2} {
		job, err := Build(BuildRequest{
			Experiment: exp, ScenarioID: 7, TranslationAttempt: 1, Round: round, NumberOfReps: 3,
			ContainerImage: validBaseDigest, ConfigMap: acceptedFiles, ArtifactMode: ModeConfigMap,
		})
		if err != nil {
			t.Fatalf("Build round %d: %v", round, err)
		}
		jobs = append(jobs, job)
	}
	first, second := jobs[0], jobs[1]
	firstCM := first.Spec.Template.Spec.Volumes[0].ConfigMap
	secondCM := second.Spec.Template.Spec.Volumes[0].ConfigMap
	if firstCM == nil || secondCM == nil {
		t.Fatalf("first volume is not the configmap volume: %+v / %+v", first.Spec.Template.Spec.Volumes[0], second.Spec.Template.Spec.Volumes[0])
	}
	if firstCM.Name != secondCM.Name {
		t.Fatalf("round-1/round-2 ConfigMap names differ: %q vs %q", firstCM.Name, secondCM.Name)
	}
	if want := "simcfg-1234abcd5678-s7-a1"; firstCM.Name != want {
		t.Fatalf("ConfigMap name = %q, want %q", firstCM.Name, want)
	}
	if first.Name == second.Name {
		t.Fatalf("round-1 and round-2 Job names collide: %q", first.Name)
	}
}

// TestBuildCustomTemplateFileBearingMerges proves a custom template keeps its
// user volumes/mounts while the reserved artifact additions are appended.
func TestBuildCustomTemplateFileBearingMerges(t *testing.T) {
	tmpl := &batchv1.JobTemplateSpec{
		Spec: batchv1.JobSpec{
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Volumes: []corev1.Volume{
						{Name: "data", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
					},
					Containers: []corev1.Container{
						{
							Name:         "runner",
							VolumeMounts: []corev1.VolumeMount{{Name: "data", MountPath: "/data"}},
						},
						{Name: "sidecar", Image: validDigest},
					},
					InitContainers: []corev1.Container{{Name: "init-setup", Image: validDigest}},
				},
			},
		},
	}
	exp := newExperiment("1234abcd-5678-4321-abcd-9999ccccdddd", tmpl)
	job, err := Build(BuildRequest{
		Experiment: exp, ScenarioID: 9, TranslationAttempt: 2, Round: 1, NumberOfReps: 3,
		ContainerImage: validBaseDigest, ConfigMap: acceptedFiles, ArtifactMode: ModeConfigMap,
	})
	if err != nil {
		t.Fatalf("Build custom template file-bearing: %v", err)
	}
	artifactConfigShape(t, job, exp, 9, 2)
	pod := &job.Spec.Template.Spec
	names := map[string]bool{}
	for _, v := range pod.Volumes {
		names[v.Name] = true
	}
	if !names["data"] || !names["cbse-runner-config"] || !names["resultdb-connection"] {
		t.Fatalf("volumes = %v, want data + the two reserved volumes", names)
	}
	runner := pod.Containers[0]
	paths := map[string]bool{}
	for _, m := range runner.VolumeMounts {
		paths[m.MountPath] = true
	}
	if !paths["/data"] || !paths["/opt/cbse/config"] || !paths["/resultdb-connection"] {
		t.Fatalf("runner mounts = %v, want /data + the two reserved paths", paths)
	}
}

func TestBuildRejectsReservedVolumeAndMountCollisions(t *testing.T) {
	cases := []struct {
		name    string
		mutate  func(pod *corev1.PodSpec)
		mode    string
		wantSub string
	}{
		{
			name: "reserved config volume name",
			mutate: func(pod *corev1.PodSpec) {
				pod.Volumes = []corev1.Volume{{Name: "cbse-runner-config", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}}
			},
			wantSub: "reserved by the CBSE runner artifact ConfigMap",
		},
		{
			name: "reserved resultdb volume name",
			mutate: func(pod *corev1.PodSpec) {
				pod.Volumes = []corev1.Volume{{Name: "resultdb-connection", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}}
			},
			wantSub: "reserved by the CBSE Result DB connection Secret mount",
		},
		{
			name: "runner mount on the reserved config path",
			mutate: func(pod *corev1.PodSpec) {
				pod.Containers[0].VolumeMounts = []corev1.VolumeMount{{Name: "data", MountPath: "/opt/cbse/config"}}
			},
			wantSub: "overlaps the reserved CBSE runner config path",
		},
		{
			name: "runner mount on the reserved resultdb path",
			mutate: func(pod *corev1.PodSpec) {
				pod.Containers[0].VolumeMounts = []corev1.VolumeMount{{Name: "data", MountPath: "/resultdb-connection"}}
			},
			wantSub: "overlaps the reserved CBSE Result DB connection path",
		},
		{
			name: "runner device on the reserved config path",
			mutate: func(pod *corev1.PodSpec) {
				pod.Containers[0].VolumeDevices = []corev1.VolumeDevice{{Name: "data", DevicePath: "/opt/cbse/config"}}
			},
			wantSub: "overlaps the reserved CBSE runner config path",
		},
		{
			name:    "map-only template command conflict",
			mode:    ModeConfigMap,
			mutate:  func(pod *corev1.PodSpec) { pod.Containers[0].Command = []string{"./run.sh"} },
			wantSub: "conflict with the required map-only entrypoint",
		},
		{
			name:    "map-only template args conflict",
			mode:    ModeConfigMap,
			mutate:  func(pod *corev1.PodSpec) { pod.Containers[0].Args = []string{"--custom"} },
			wantSub: "conflict with the required map-only entrypoint",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mode := tc.mode
			if mode == "" {
				mode = ModeConfigMap
			}
			tmpl := &batchv1.JobTemplateSpec{
				Spec: batchv1.JobSpec{
					Template: corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							Volumes: []corev1.Volume{
								{Name: "data", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "data"}}},
							},
							Containers: []corev1.Container{{Name: "runner"}},
						},
					},
				},
			}
			tc.mutate(&tmpl.Spec.Template.Spec)
			exp := newExperiment("1234abcd-5678-4321-abcd-9999ccccdddd", tmpl)
			_, err := Build(BuildRequest{
				Experiment: exp, ScenarioID: 1, TranslationAttempt: 1, Round: 1, NumberOfReps: 1,
				ContainerImage: validBaseDigest, ConfigMap: acceptedFiles, ArtifactMode: mode,
			})
			if err == nil {
				t.Fatalf("expected collision rejection, got nil error")
			}
			if !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("error = %v, want it to contain %q", err, tc.wantSub)
			}
		})
	}
}

// TestBuildRejectsModeDataMismatch proves the builder fails closed on an
// inconsistent (mode, configmap) pair instead of inferring the mode.
func TestBuildRejectsModeDataMismatch(t *testing.T) {
	exp := newExperiment("1234abcd-5678-4321-abcd-9999ccccdddd", nil)
	cases := []BuildRequest{
		{Experiment: exp, ScenarioID: 1, TranslationAttempt: 1, Round: 1, NumberOfReps: 1, ContainerImage: validDigest, ConfigMap: acceptedFiles, ArtifactMode: ModeImage},
		{Experiment: exp, ScenarioID: 1, TranslationAttempt: 1, Round: 1, NumberOfReps: 1, ContainerImage: validBaseDigest, ArtifactMode: ModeConfigMap},
		{Experiment: exp, ScenarioID: 1, TranslationAttempt: 1, Round: 1, NumberOfReps: 1, ContainerImage: validDigest, ArtifactMode: ModeBoth},
		{Experiment: exp, ScenarioID: 1, TranslationAttempt: 1, Round: 1, NumberOfReps: 1, ContainerImage: validDigest, ConfigMap: acceptedFiles, ArtifactMode: "map"},
	}
	for _, req := range cases {
		if _, err := Build(req); err == nil {
			t.Fatalf("mode=%q configmap-set=%v: expected error, got nil", req.ArtifactMode, len(req.ConfigMap) > 0)
		}
	}
}
