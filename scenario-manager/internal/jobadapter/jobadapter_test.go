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

package jobadapter

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"

	experimentalpha4 "github.com/D4NS3U/cbse/experiment-operator/api/alpha4"
	"github.com/D4NS3U/cbse/scenario-manager/internal/eventlog"
	"github.com/D4NS3U/cbse/scenario-manager/internal/scheduler"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
)

const (
	ns        = "ns-x"
	expName   = "exp-x"
	expUID    = "1234abcd-5678-4321-abcd-9999ccccdddd"
	uidPrefix = "1234abcd5678" // UIDPrefix("1234abcd-5678-4321-abcd-9999ccccdddd")
	repo      = "registry.example.com/cbse/runner"
	saName    = "simrunner-" + uidPrefix
)

var validDigest = "registry.example.com/cbse/runner@sha256:" + strings.Repeat("a", 64)

// validBaseDigest is a digest in a DIFFERENT repository than repo, standing in
// for spec.translator.baseimage (the ConfigMap-only effective digest).
var validBaseDigest = "registry.example.com/cbse/runner-base@sha256:" + strings.Repeat("b", 64)

func validDockerConfig() []byte {
	return []byte(`{"auths":{"registry.example.com":{"username":"u","password":"p","auth":"dTpw"}}}`)
}

func newExperiment(phase string) *experimentalpha4.SimulationExperiment {
	return &experimentalpha4.SimulationExperiment{
		ObjectMeta: metav1.ObjectMeta{Name: expName, Namespace: ns, UID: types.UID(expUID)},
		Status:     experimentalpha4.SimulationExperimentStatus{Phase: phase},
		Spec: experimentalpha4.SimulationExperimentSpec{
			Translator: experimentalpha4.TranslatorSpec{
				Repository:            repo,
				RegistryAuthSecretRef: corev1.LocalObjectReference{Name: "cbse-registry-auth"},
			},
		},
	}
}

func validSecret() *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "cbse-registry-auth", Namespace: ns},
		Type:       corev1.SecretTypeDockerConfigJson,
		Data:       map[string][]byte{".dockerconfigjson": validDockerConfig()},
	}
}

// jobLabels returns the four reserved labels for a scenario/attempt.
func jobLabels(scenarioID, attempt, round int) map[string]string {
	return map[string]string{
		"experiment.cbse.terministic.de/project":             expName,
		"experiment.cbse.terministic.de/experiment-uid":      expUID,
		"experiment.cbse.terministic.de/scenario-id":         intToStr(scenarioID),
		"experiment.cbse.terministic.de/translation-attempt": intToStr(attempt),
		"experiment.cbse.terministic.de/runner-round":        intToStr(round),
	}
}

func intToStr(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}

func int32Ptr(v int32) *int32 { return &v }

func alpha4GR(name string) schema.GroupResource {
	return schema.GroupResource{Group: experimentalpha4.GroupVersion.Group, Resource: name}
}

func ownerRef() metav1.OwnerReference {
	ctrl := true
	block := false
	return metav1.OwnerReference{
		APIVersion: "experiment.cbse.terministic.de/alpha4", Kind: "SimulationExperiment",
		Name: expName, UID: types.UID(expUID), Controller: &ctrl, BlockOwnerDeletion: &block,
	}
}

// ownedJob returns a Job with the deterministic name, namespace, reserved
// labels, and exact controller owner reference.
func ownedJob(scenarioID, attempt, round int) *batchv1.Job {
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:            jobName(scenarioID, attempt, round),
			Namespace:       ns,
			Labels:          jobLabels(scenarioID, attempt, round),
			OwnerReferences: []metav1.OwnerReference{ownerRef()},
			UID:             types.UID("job-uid-existing"),
		},
	}
}

func jobName(scenarioID, attempt, round int) string {
	name := "simrun-" + uidPrefix + "-s" + intToStr(scenarioID) + "-a" + intToStr(attempt)
	if round > 1 {
		name += "-r" + intToStr(round)
	}
	return name
}

// fakeK8s is a configurable fake of the jobadapter k8sClient. Tests set the
// fields they need; unset fields yield the happy path.
type fakeK8s struct {
	mu sync.Mutex

	exp       *experimentalpha4.SimulationExperiment
	expErr    error // overrides GetExperiment (NotFound, Forbidden, transport)
	secret    *corev1.Secret
	secretErr error
	saErr     error

	jobs          map[string]*batchv1.Job                   // pre-populated for AlreadyExists / Observe
	createErr     error                                     // returned by CreateJob (AlreadyExists, Forbidden, transport)
	createdUID    string                                    // UID assigned to the stored created Job
	createMutator func(submitted *batchv1.Job) *batchv1.Job // mutates the CreateJob RESPONSE (admission fixture)
	getJobErr     error                                     // overrides GetJob (Forbidden, transport)
	deleteErr     error
	deleted       []string // names of DeleteJob calls that attempted

	configMaps  map[string]*corev1.ConfigMap // pre-populated for the ensure AlreadyExists path
	cmCreateErr error                        // returned by CreateConfigMap (AlreadyExists, Forbidden, transport)
	cmGetErr    error                        // overrides GetConfigMap (Forbidden, transport)
	cmCreated   []*corev1.ConfigMap          // specs submitted to CreateConfigMap, in order
}

func (f *fakeK8s) GetExperiment(ctx context.Context, namespace, name string) (*experimentalpha4.SimulationExperiment, error) {
	if f.expErr != nil {
		return nil, f.expErr
	}
	if f.exp == nil {
		return nil, apierrors.NewNotFound(alpha4GR("simulationexperiments"), name)
	}
	return f.exp.DeepCopy(), nil
}

func (f *fakeK8s) GetSecret(ctx context.Context, namespace, name string) (*corev1.Secret, error) {
	if f.secretErr != nil {
		return nil, f.secretErr
	}
	if f.secret == nil {
		return nil, apierrors.NewNotFound(corev1.Resource("secrets"), name)
	}
	return f.secret.DeepCopy(), nil
}

func (f *fakeK8s) GetServiceAccount(ctx context.Context, namespace, name string) (*corev1.ServiceAccount, error) {
	if f.saErr != nil {
		return nil, f.saErr
	}
	return &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace}}, nil
}

func (f *fakeK8s) CreateJob(ctx context.Context, job *batchv1.Job) (*batchv1.Job, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.createErr != nil {
		return nil, f.createErr
	}
	key := job.Namespace + "/" + job.Name
	if f.jobs == nil {
		f.jobs = map[string]*batchv1.Job{}
	}
	if _, exists := f.jobs[key]; exists {
		return nil, apierrors.NewAlreadyExists(batchv1.Resource("jobs"), job.Name)
	}
	stored := job.DeepCopy()
	if f.createdUID != "" {
		stored.UID = types.UID(f.createdUID)
	}
	f.jobs[key] = stored
	resp := stored.DeepCopy()
	if f.createMutator != nil {
		resp = f.createMutator(resp)
	}
	return resp, nil
}

func (f *fakeK8s) CreateConfigMap(ctx context.Context, configMap *corev1.ConfigMap) (*corev1.ConfigMap, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.cmCreateErr != nil {
		return nil, f.cmCreateErr
	}
	if f.configMaps == nil {
		f.configMaps = map[string]*corev1.ConfigMap{}
	}
	key := configMap.Namespace + "/" + configMap.Name
	if _, exists := f.configMaps[key]; exists {
		return nil, apierrors.NewAlreadyExists(corev1.Resource("configmaps"), configMap.Name)
	}
	stored := configMap.DeepCopy()
	stored.UID = types.UID("cm-uid-" + configMap.Name)
	f.configMaps[key] = stored
	f.cmCreated = append(f.cmCreated, configMap.DeepCopy())
	return stored.DeepCopy(), nil
}

func (f *fakeK8s) GetConfigMap(ctx context.Context, namespace, name string) (*corev1.ConfigMap, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.cmGetErr != nil {
		return nil, f.cmGetErr
	}
	if cm, ok := f.configMaps[namespace+"/"+name]; ok {
		return cm.DeepCopy(), nil
	}
	return nil, apierrors.NewNotFound(corev1.Resource("configmaps"), name)
}

func (f *fakeK8s) GetJob(ctx context.Context, namespace, name string) (*batchv1.Job, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.getJobErr != nil {
		return nil, f.getJobErr
	}
	key := namespace + "/" + name
	if j, ok := f.jobs[key]; ok {
		return j.DeepCopy(), nil
	}
	return nil, apierrors.NewNotFound(batchv1.Resource("jobs"), name)
}

func (f *fakeK8s) DeleteJob(ctx context.Context, namespace, name string, uid types.UID) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleted = append(f.deleted, name)
	if f.deleteErr != nil {
		return f.deleteErr
	}
	if f.jobs != nil {
		key := namespace + "/" + name
		if j, ok := f.jobs[key]; ok {
			if uid != "" && j.UID != uid {
				return apierrors.NewConflict(batchv1.Resource("jobs"), name, errors.New("uid mismatch"))
			}
			delete(f.jobs, key)
		} else {
			return apierrors.NewNotFound(batchv1.Resource("jobs"), name)
		}
	}
	return nil
}

func startReq(scenarioID, attempt, round, reps int, image string) scheduler.RunnerStartRequest {
	if image == "" {
		image = validDigest
	}
	return scheduler.RunnerStartRequest{
		Namespace: ns, ExperimentName: expName,
		ScenarioID: scenarioID, TranslationAttempt: attempt,
		Round:        round,
		NumberOfReps: reps, ContainerImage: image,
	}
}

func observeReq(scenarioID, attempt, round, reps int) scheduler.ObservationRequest {
	return scheduler.ObservationRequest{
		Namespace: ns, ExperimentName: expName,
		ScenarioID: scenarioID, TranslationAttempt: attempt,
		Round: round, NumberOfReps: reps,
	}
}

func happyFake() *fakeK8s {
	return &fakeK8s{
		exp:        newExperiment("InProgress"),
		secret:     validSecret(),
		createdUID: "server-uid-new",
	}
}

// TestStartSuccessfulCreateIsAuthoritative proves the adapter returns Created and
// retains ONLY the returned UID, ignoring admission-mutated namespace, name,
// owner references, reserved labels, and specification values.
func TestStartSuccessfulCreateIsAuthoritative(t *testing.T) {
	f := happyFake()
	// Mutate the create response to change every identity and spec field; the
	// adapter must ignore all of them and keep only the UID.
	f.createMutator = func(submitted *batchv1.Job) *batchv1.Job {
		mutated := submitted.DeepCopy()
		mutated.Namespace = "mutated-ns"
		mutated.Name = "mutated-name"
		mutated.Labels = map[string]string{"admission": "changed"}
		mutated.OwnerReferences = []metav1.OwnerReference{{UID: "wrong"}}
		mutated.Spec.Completions = int32Ptr(999)
		mutated.UID = "admission-returned-uid-xyz"
		return mutated
	}
	a := NewAdapter(f)

	res := a.Start(context.Background(), startReq(7, 1, 1, 4, ""))
	if res.Outcome != scheduler.RunnerStartCreated {
		t.Fatalf("outcome = %s, want created", res.Outcome)
	}
	if res.JobName != jobName(7, 1, 1) {
		t.Fatalf("JobName = %q, want %q", res.JobName, jobName(7, 1, 1))
	}
	if res.CreatedJobUID != "admission-returned-uid-xyz" {
		t.Fatalf("CreatedJobUID = %q, want admission-returned-uid-xyz (the only retained field)", res.CreatedJobUID)
	}
}

func TestStartAlreadyExistsConfirmed(t *testing.T) {
	f := happyFake()
	f.jobs = map[string]*batchv1.Job{"ns-x/" + jobName(7, 1, 1): ownedJob(7, 1, 1)}
	f.createErr = apierrors.NewAlreadyExists(batchv1.Resource("jobs"), jobName(7, 1, 1))
	a := NewAdapter(f)

	res := a.Start(context.Background(), startReq(7, 1, 1, 4, ""))
	if res.Outcome != scheduler.RunnerStartConfirmed {
		t.Fatalf("outcome = %s, want confirmed", res.Outcome)
	}
	if res.JobName != jobName(7, 1, 1) {
		t.Fatalf("JobName = %q, want %q", res.JobName, jobName(7, 1, 1))
	}
}

func TestStartAlreadyExistsCollisionWrongOwner(t *testing.T) {
	f := happyFake()
	colliding := ownedJob(7, 1, 1)
	colliding.OwnerReferences[0].UID = "different-uid"
	f.jobs = map[string]*batchv1.Job{"ns-x/" + jobName(7, 1, 1): colliding}
	f.createErr = apierrors.NewAlreadyExists(batchv1.Resource("jobs"), jobName(7, 1, 1))
	a := NewAdapter(f)

	res := a.Start(context.Background(), startReq(7, 1, 1, 4, ""))
	if res.Outcome != scheduler.RunnerStartCollision {
		t.Fatalf("outcome = %s, want collision", res.Outcome)
	}
}

func TestStartAlreadyExistsCollisionWrongLabel(t *testing.T) {
	f := happyFake()
	colliding := ownedJob(7, 1, 1)
	colliding.Labels["experiment.cbse.terministic.de/scenario-id"] = "999"
	// Adjust the name to match the mutated scenario-id label so the job name
	// still reproduces (s9-a1) — but the requested scenario is 7, so the label
	// mismatch vs the deterministic name is the collision. Use a name that does
	// NOT reproduce the label scenario-id to trigger the name-reproduce check.
	colliding.Name = jobName(7, 1, 1) // keep deterministic get target
	f.jobs = map[string]*batchv1.Job{"ns-x/" + jobName(7, 1, 1): colliding}
	f.createErr = apierrors.NewAlreadyExists(batchv1.Resource("jobs"), jobName(7, 1, 1))
	a := NewAdapter(f)

	res := a.Start(context.Background(), startReq(7, 1, 1, 4, ""))
	if res.Outcome != scheduler.RunnerStartCollision {
		t.Fatalf("outcome = %s, want collision (wrong scenario-id label)", res.Outcome)
	}
}

func TestStartForbiddenOnCreate(t *testing.T) {
	f := happyFake()
	f.createErr = apierrors.NewForbidden(batchv1.Resource("jobs"), jobName(7, 1, 1), errors.New("rbac"))
	a := NewAdapter(f)
	res := a.Start(context.Background(), startReq(7, 1, 1, 4, ""))
	if res.Outcome != scheduler.RunnerStartForbidden {
		t.Fatalf("outcome = %s, want forbidden", res.Outcome)
	}
}

func TestStartForbiddenOnGetExperiment(t *testing.T) {
	f := happyFake()
	f.expErr = apierrors.NewForbidden(alpha4GR("simulationexperiments"), expName, errors.New("rbac"))
	a := NewAdapter(f)
	res := a.Start(context.Background(), startReq(7, 1, 1, 4, ""))
	if res.Outcome != scheduler.RunnerStartForbidden {
		t.Fatalf("outcome = %s, want forbidden", res.Outcome)
	}
}

func TestStartNotFoundExperimentIsPermanent(t *testing.T) {
	f := happyFake()
	f.exp = nil // NotFound
	a := NewAdapter(f)
	res := a.Start(context.Background(), startReq(7, 1, 1, 4, ""))
	if res.Outcome != scheduler.RunnerStartProjectionInvalid {
		t.Fatalf("outcome = %s, want projection-invalid (missing experiment outside finalizer lifecycle)", res.Outcome)
	}
}

func TestStartTerminalExperimentIsNoOp(t *testing.T) {
	for _, phase := range []string{"Error", "Failed", "Finished"} {
		f := happyFake()
		f.exp = newExperiment(phase)
		a := NewAdapter(f)
		res := a.Start(context.Background(), startReq(7, 1, 1, 4, ""))
		if res.Outcome != scheduler.RunnerStartExperimentTerminal {
			t.Fatalf("phase %s: outcome = %s, want experiment-terminal", phase, res.Outcome)
		}
	}
}

func TestStartDeletingExperimentIsNoOp(t *testing.T) {
	f := happyFake()
	f.exp = newExperiment("InProgress")
	ts := metav1.Now()
	f.exp.DeletionTimestamp = &ts
	a := NewAdapter(f)
	res := a.Start(context.Background(), startReq(7, 1, 1, 4, ""))
	if res.Outcome != scheduler.RunnerStartExperimentTerminal {
		t.Fatalf("outcome = %s, want experiment-terminal (deleting)", res.Outcome)
	}
}

func TestStartUnavailableExperimentIsTransient(t *testing.T) {
	for _, phase := range []string{"Pending", "Provisioning", ""} {
		f := happyFake()
		f.exp = newExperiment(phase)
		a := NewAdapter(f)
		res := a.Start(context.Background(), startReq(7, 1, 1, 4, ""))
		if res.Outcome != scheduler.RunnerStartTransient {
			t.Fatalf("phase %q: outcome = %s, want transient", phase, res.Outcome)
		}
	}
}

func TestStartInvalidDigestIsPermanent(t *testing.T) {
	f := happyFake()
	a := NewAdapter(f)
	res := a.Start(context.Background(), startReq(7, 1, 1, 4, "registry.example.com/runner:latest"))
	if res.Outcome != scheduler.RunnerStartProjectionInvalid {
		t.Fatalf("outcome = %s, want projection-invalid (non-digest image)", res.Outcome)
	}
}

func TestStartRepositoryMismatchIsPermanent(t *testing.T) {
	f := happyFake()
	f.exp = newExperiment("InProgress")
	f.exp.Spec.Translator.Repository = "other.example.com/runner"
	a := NewAdapter(f)
	res := a.Start(context.Background(), startReq(7, 1, 1, 4, ""))
	if res.Outcome != scheduler.RunnerStartProjectionInvalid {
		t.Fatalf("outcome = %s, want projection-invalid (repository mismatch)", res.Outcome)
	}
}

func TestStartMissingSecretIsPermanent(t *testing.T) {
	f := happyFake()
	f.secret = nil // NotFound
	a := NewAdapter(f)
	res := a.Start(context.Background(), startReq(7, 1, 1, 4, ""))
	if res.Outcome != scheduler.RunnerStartProjectionInvalid {
		t.Fatalf("outcome = %s, want projection-invalid (missing pull secret)", res.Outcome)
	}
}

func TestStartWrongTypeSecretIsPermanent(t *testing.T) {
	f := happyFake()
	f.secret = &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "cbse-registry-auth", Namespace: ns},
		Type:       corev1.SecretTypeOpaque,
		Data:       map[string][]byte{".dockerconfigjson": validDockerConfig()},
	}
	a := NewAdapter(f)
	res := a.Start(context.Background(), startReq(7, 1, 1, 4, ""))
	if res.Outcome != scheduler.RunnerStartProjectionInvalid {
		t.Fatalf("outcome = %s, want projection-invalid (wrong-type secret)", res.Outcome)
	}
}

// TestStartReplacedSecretCredentialsAreRevalidated covers S01-D06: a Secret that
// still exists and is well-formed but whose basic credentials no longer resolve
// for the runner image's registry authority (e.g. replaced after provisioning)
// is revalidated by SM and fails permanently without logging credentials or
// attempting a Job create.
func TestStartReplacedSecretCredentialsAreRevalidated(t *testing.T) {
	f := happyFake()
	// Well-formed dockerconfigjson for a DIFFERENT registry authority; the
	// runner image lives at registry.example.com, so ResolveDockerAuth fails.
	// Use distinctive credential values so the assertion can prove they are not
	// echoed back in the failure reason.
	replaced := []byte(`{"auths":{"other.example.com":{"username":"leaked-user","password":"leaked-pass","auth":"bGVha2VkLXVzZXI6bGVha2VkLXBhc3M="}}}`)
	f.secret = &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "cbse-registry-auth", Namespace: ns},
		Type:       corev1.SecretTypeDockerConfigJson,
		Data:       map[string][]byte{".dockerconfigjson": replaced},
	}
	a := NewAdapter(f)
	res := a.Start(context.Background(), startReq(7, 1, 1, 4, ""))
	if res.Outcome != scheduler.RunnerStartProjectionInvalid {
		t.Fatalf("outcome = %s, want projection-invalid (replaced secret credentials)", res.Outcome)
	}
	if res.Err == nil {
		t.Fatal("expected an error describing the registry-auth failure")
	}
	// The failure reason must not leak the credential material.
	for _, leak := range []string{"leaked-user", "leaked-pass", "bGVha2Vk"} {
		if strings.Contains(res.Err.Error(), leak) {
			t.Fatalf("credential material leaked in error: %v (contained %q)", res.Err, leak)
		}
	}
	// No Job create must be attempted for a permanent validation failure.
	if len(f.jobs) != 0 {
		t.Fatalf("stored %d jobs, want 0 (no create on revalidation failure)", len(f.jobs))
	}
}

func TestStartMissingServiceAccountIsPermanent(t *testing.T) {
	f := happyFake()
	f.saErr = apierrors.NewNotFound(corev1.Resource("serviceaccounts"), saName)
	a := NewAdapter(f)
	res := a.Start(context.Background(), startReq(7, 1, 1, 4, ""))
	if res.Outcome != scheduler.RunnerStartProjectionInvalid {
		t.Fatalf("outcome = %s, want projection-invalid (missing SA)", res.Outcome)
	}
}

func TestStartRepsOutOfRangeIsPermanent(t *testing.T) {
	f := happyFake()
	a := NewAdapter(f)
	res := a.Start(context.Background(), startReq(7, 1, 1, 100001, ""))
	if res.Outcome != scheduler.RunnerStartProjectionInvalid {
		t.Fatalf("outcome = %s, want projection-invalid (reps out of range)", res.Outcome)
	}
}

// startReqWithCoords returns a RunnerStartRequest carrying the persisted seed
// coordinates and replication offset, for adapter-level coordinate tests.
func startReqWithCoords(scenarioID, attempt, round, reps int, image string, rootSeed, scenarioSeed int64, offset int) scheduler.RunnerStartRequest {
	req := startReq(scenarioID, attempt, round, reps, image)
	req.RootSeed = rootSeed
	req.ScenarioSeed = scenarioSeed
	req.ReplicationOffset = offset
	return req
}

// TestStartInvalidCoordinatesMakeNoCreateCall proves that a negative root
// seed, scenario seed, or replication offset fails closed as a permanent
// projection-invalid outcome with no Kubernetes create call.
func TestStartInvalidCoordinatesMakeNoCreateCall(t *testing.T) {
	for _, tc := range []struct {
		name string
		req  scheduler.RunnerStartRequest
	}{
		{name: "negative root seed", req: startReqWithCoords(7, 1, 1, 4, "", -1, 0, 0)},
		{name: "negative scenario seed", req: startReqWithCoords(7, 1, 1, 4, "", 0, -1, 0)},
		{name: "negative replication offset", req: startReqWithCoords(7, 1, 1, 4, "", 0, 0, -1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := happyFake()
			a := NewAdapter(f)
			res := a.Start(context.Background(), tc.req)
			if res.Outcome != scheduler.RunnerStartProjectionInvalid {
				t.Fatalf("outcome = %s, want projection-invalid", res.Outcome)
			}
			f.mu.Lock()
			jobs := len(f.jobs)
			f.mu.Unlock()
			if jobs != 0 {
				t.Fatalf("create call made despite invalid coordinates: %d Job(s) stored", jobs)
			}
		})
	}
}

// TestStartCarriesCoordinatesIntoCreatedJob proves the adapter wires the
// request's persisted seed coordinates into the created effective Job: the
// round-2 runner container carries exactly the four framework variables in
// stable order, with the request's literal values and the Downward API
// completion-index projection, and nothing else.
func TestStartCarriesCoordinatesIntoCreatedJob(t *testing.T) {
	f := happyFake()
	a := NewAdapter(f)
	res := a.Start(context.Background(), startReqWithCoords(7, 1, 2, 4, "", 123456789, 1001, 30))
	if res.Outcome != scheduler.RunnerStartCreated {
		t.Fatalf("outcome = %s, want created", res.Outcome)
	}
	f.mu.Lock()
	created, ok := f.jobs["ns-x/"+jobName(7, 1, 2)]
	f.mu.Unlock()
	if !ok {
		t.Fatalf("created Job not stored at deterministic round-2 name %q", jobName(7, 1, 2))
	}
	env := created.Spec.Template.Spec.Containers[0].Env
	if len(env) != 4 {
		t.Fatalf("runner env len = %d, want exactly the four framework variables: %+v", len(env), env)
	}
	want := []struct {
		name  string
		value string
	}{
		{"CBSE_ROOT_SEED", "123456789"},
		{"CBSE_SCENARIO_SEED", "1001"},
		{"CBSE_REPLICATION_OFFSET", "30"},
		{"CBSE_COMPLETION_INDEX", ""},
	}
	for i, w := range want {
		if env[i].Name != w.name {
			t.Fatalf("env[%d].name = %q, want %q (stable order)", i, env[i].Name, w.name)
		}
		if w.name == "CBSE_COMPLETION_INDEX" {
			if env[i].Value != "" || env[i].ValueFrom == nil || env[i].ValueFrom.FieldRef == nil {
				t.Fatalf("completion index must be a Downward API fieldRef: %+v", env[i])
			}
			if env[i].ValueFrom.FieldRef.APIVersion != "v1" || env[i].ValueFrom.FieldRef.FieldPath != "metadata.annotations['batch.kubernetes.io/job-completion-index']" {
				t.Fatalf("completion index fieldRef = %+v, want v1 job-completion-index annotation", env[i].ValueFrom.FieldRef)
			}
			continue
		}
		if env[i].Value != w.value || env[i].ValueFrom != nil {
			t.Fatalf("env[%d] = %+v, want literal %q", i, env[i], w.value)
		}
	}
}

func TestStartTransportOnCreateIsTransient(t *testing.T) {
	f := happyFake()
	f.createErr = errors.New("connection refused")
	a := NewAdapter(f)
	res := a.Start(context.Background(), startReq(7, 1, 1, 4, ""))
	if res.Outcome != scheduler.RunnerStartTransient {
		t.Fatalf("outcome = %s, want transient (transport)", res.Outcome)
	}
}

func TestStartForbiddenOnGetSecretIsPermanent(t *testing.T) {
	f := happyFake()
	f.secretErr = apierrors.NewForbidden(corev1.Resource("secrets"), "cbse-registry-auth", errors.New("rbac"))
	a := NewAdapter(f)
	res := a.Start(context.Background(), startReq(7, 1, 1, 4, ""))
	if res.Outcome != scheduler.RunnerStartForbidden {
		t.Fatalf("outcome = %s, want forbidden", res.Outcome)
	}
}

// --- DeleteCreated ---

func TestDeleteCreatedSuccess(t *testing.T) {
	f := happyFake()
	f.jobs = map[string]*batchv1.Job{"ns-x/" + jobName(7, 1, 1): ownedJob(7, 1, 1)}
	a := NewAdapter(f)
	if err := a.DeleteCreated(context.Background(), ns, jobName(7, 1, 1), "job-uid-existing"); err != nil {
		t.Fatalf("DeleteCreated: %v", err)
	}
	if len(f.deleted) != 1 || f.deleted[0] != jobName(7, 1, 1) {
		t.Fatalf("deleted = %v, want [%s]", f.deleted, jobName(7, 1, 1))
	}
}

func TestDeleteCreatedNotFoundIsNoOp(t *testing.T) {
	f := happyFake()
	a := NewAdapter(f)
	if err := a.DeleteCreated(context.Background(), ns, jobName(7, 1, 1), "any"); err != nil {
		t.Fatalf("DeleteCreated NotFound: %v", err)
	}
}

func TestDeleteCreatedUIDMismatchIsNoOp(t *testing.T) {
	f := happyFake()
	f.jobs = map[string]*batchv1.Job{"ns-x/" + jobName(7, 1, 1): ownedJob(7, 1, 1)}
	a := NewAdapter(f)
	if err := a.DeleteCreated(context.Background(), ns, jobName(7, 1, 1), "stale-uid"); err != nil {
		t.Fatalf("DeleteCreated UID mismatch: %v", err)
	}
	// Job must remain (not deleted) because the UID precondition did not match.
	if _, ok := f.jobs["ns-x/"+jobName(7, 1, 1)]; !ok {
		t.Fatal("UID-mismatch delete removed the Job; it should remain")
	}
}

func TestDeleteCreatedForbiddenReturnsError(t *testing.T) {
	f := happyFake()
	f.deleteErr = apierrors.NewForbidden(batchv1.Resource("jobs"), jobName(7, 1, 1), errors.New("rbac"))
	a := NewAdapter(f)
	if err := a.DeleteCreated(context.Background(), ns, jobName(7, 1, 1), "any"); err == nil {
		t.Fatal("DeleteCreated Forbidden: expected error for cleanup retry cadence")
	}
}

// --- Observe ---

func setConditions(job *batchv1.Job, conds ...batchv1.JobCondition) {
	job.Status.Conditions = conds
}

func trueCond(ct batchv1.JobConditionType) batchv1.JobCondition {
	return batchv1.JobCondition{Type: ct, Status: corev1.ConditionTrue}
}

func TestObserveCompleted(t *testing.T) {
	f := happyFake()
	j := ownedJob(7, 1, 1)
	setConditions(j, trueCond(batchv1.JobComplete))
	j.Status.CompletedIndexes = "0-3"
	f.jobs = map[string]*batchv1.Job{"ns-x/" + jobName(7, 1, 1): j}
	a := NewAdapter(f)
	res := a.Observe(context.Background(), observeReq(7, 1, 1, 4))
	if res.Outcome != scheduler.ObservationCompleted {
		t.Fatalf("outcome = %s, want completed", res.Outcome)
	}
	if res.CompletedReps != 4 {
		t.Fatalf("CompletedReps = %d, want 4 (full count)", res.CompletedReps)
	}
}

func TestObserveFailedPreservesPartialCount(t *testing.T) {
	f := happyFake()
	j := ownedJob(7, 1, 1)
	setConditions(j, trueCond(batchv1.JobFailed))
	j.Status.CompletedIndexes = "0-2" // 3 succeeded before failure
	f.jobs = map[string]*batchv1.Job{"ns-x/" + jobName(7, 1, 1): j}
	a := NewAdapter(f)
	res := a.Observe(context.Background(), observeReq(7, 1, 1, 4))
	if res.Outcome != scheduler.ObservationFailed {
		t.Fatalf("outcome = %s, want failed", res.Outcome)
	}
	if res.CompletedReps != 3 {
		t.Fatalf("CompletedReps = %d, want 3 (partial count)", res.CompletedReps)
	}
}

func TestObserveBothTerminalPrefersFailed(t *testing.T) {
	f := happyFake()
	j := ownedJob(7, 1, 1)
	setConditions(j, trueCond(batchv1.JobComplete), trueCond(batchv1.JobFailed))
	j.Status.CompletedIndexes = "0-3"
	f.jobs = map[string]*batchv1.Job{"ns-x/" + jobName(7, 1, 1): j}
	a := NewAdapter(f)
	res := a.Observe(context.Background(), observeReq(7, 1, 1, 4))
	if res.Outcome != scheduler.ObservationFailed {
		t.Fatalf("outcome = %s, want failed (Failed wins over Complete)", res.Outcome)
	}
}

func TestObserveRunningRecordsPartialCount(t *testing.T) {
	f := happyFake()
	j := ownedJob(7, 1, 1)
	j.Status.CompletedIndexes = "0-1" // 2 of 4 done, still running
	f.jobs = map[string]*batchv1.Job{"ns-x/" + jobName(7, 1, 1): j}
	a := NewAdapter(f)
	res := a.Observe(context.Background(), observeReq(7, 1, 1, 4))
	if res.Outcome != scheduler.ObservationRetry {
		t.Fatalf("outcome = %s, want retry (running)", res.Outcome)
	}
	if res.CompletedReps != 2 {
		t.Fatalf("CompletedReps = %d, want 2 (partial monotonic)", res.CompletedReps)
	}
}

func TestObserveMissingJobIsRetry(t *testing.T) {
	f := happyFake()
	a := NewAdapter(f)
	res := a.Observe(context.Background(), observeReq(7, 1, 1, 4))
	if res.Outcome != scheduler.ObservationRetry {
		t.Fatalf("outcome = %s, want retry (missing job)", res.Outcome)
	}
	if res.CompletedReps != 0 {
		t.Fatalf("CompletedReps = %d, want 0", res.CompletedReps)
	}
}

func TestObserveCollision(t *testing.T) {
	f := happyFake()
	colliding := ownedJob(7, 1, 1)
	colliding.OwnerReferences[0].UID = "different"
	f.jobs = map[string]*batchv1.Job{"ns-x/" + jobName(7, 1, 1): colliding}
	a := NewAdapter(f)
	res := a.Observe(context.Background(), observeReq(7, 1, 1, 4))
	if res.Outcome != scheduler.ObservationCollision {
		t.Fatalf("outcome = %s, want collision", res.Outcome)
	}
}

func TestObserveForbiddenOnGetJob(t *testing.T) {
	f := happyFake()
	f.getJobErr = apierrors.NewForbidden(batchv1.Resource("jobs"), jobName(7, 1, 1), errors.New("rbac"))
	a := NewAdapter(f)
	res := a.Observe(context.Background(), observeReq(7, 1, 1, 4))
	if res.Outcome != scheduler.ObservationForbidden {
		t.Fatalf("outcome = %s, want forbidden", res.Outcome)
	}
}

func TestObserveForbiddenOnGetExperiment(t *testing.T) {
	f := happyFake()
	f.expErr = apierrors.NewForbidden(alpha4GR("simulationexperiments"), expName, errors.New("rbac"))
	a := NewAdapter(f)
	res := a.Observe(context.Background(), observeReq(7, 1, 1, 4))
	if res.Outcome != scheduler.ObservationForbidden {
		t.Fatalf("outcome = %s, want forbidden", res.Outcome)
	}
}

func TestObserveTerminalExperimentIsRetry(t *testing.T) {
	for _, phase := range []string{"Error", "Failed", "Finished"} {
		f := happyFake()
		f.exp = newExperiment(phase)
		a := NewAdapter(f)
		res := a.Observe(context.Background(), observeReq(7, 1, 1, 4))
		if res.Outcome != scheduler.ObservationRetry {
			t.Fatalf("phase %s: outcome = %s, want retry (no-op)", phase, res.Outcome)
		}
	}
}

func TestObserveDeletingExperimentIsRetry(t *testing.T) {
	f := happyFake()
	f.exp = newExperiment("InProgress")
	ts := metav1.Now()
	f.exp.DeletionTimestamp = &ts
	a := NewAdapter(f)
	res := a.Observe(context.Background(), observeReq(7, 1, 1, 4))
	if res.Outcome != scheduler.ObservationRetry {
		t.Fatalf("outcome = %s, want retry (deleting no-op)", res.Outcome)
	}
}

func TestObserveUnavailableExperimentIsRetry(t *testing.T) {
	f := happyFake()
	f.exp = newExperiment("Pending")
	a := NewAdapter(f)
	res := a.Observe(context.Background(), observeReq(7, 1, 1, 4))
	if res.Outcome != scheduler.ObservationRetry {
		t.Fatalf("outcome = %s, want retry (unavailable)", res.Outcome)
	}
}

func TestObserveNotFoundExperimentIsRetry(t *testing.T) {
	f := happyFake()
	f.exp = nil
	a := NewAdapter(f)
	res := a.Observe(context.Background(), observeReq(7, 1, 1, 4))
	if res.Outcome != scheduler.ObservationRetry {
		t.Fatalf("outcome = %s, want retry (experiment gone)", res.Outcome)
	}
}

func TestObserveMalformedCompletedIndexesFails(t *testing.T) {
	f := happyFake()
	j := ownedJob(7, 1, 1)
	setConditions(j, trueCond(batchv1.JobFailed))
	j.Status.CompletedIndexes = "0-2,abc"
	f.jobs = map[string]*batchv1.Job{"ns-x/" + jobName(7, 1, 1): j}
	a := NewAdapter(f)
	res := a.Observe(context.Background(), observeReq(7, 1, 1, 4))
	if res.Outcome != scheduler.ObservationFailed {
		t.Fatalf("outcome = %s, want failed (malformed completedIndexes)", res.Outcome)
	}
	if res.CompletedReps != 0 {
		t.Fatalf("CompletedReps = %d, want 0 (preserve current on malformed)", res.CompletedReps)
	}
}

func TestObserveOutOfRangeIndexFails(t *testing.T) {
	f := happyFake()
	j := ownedJob(7, 1, 1)
	j.Status.CompletedIndexes = "0-4" // max index is 3 for 4 reps
	f.jobs = map[string]*batchv1.Job{"ns-x/" + jobName(7, 1, 1): j}
	a := NewAdapter(f)
	res := a.Observe(context.Background(), observeReq(7, 1, 1, 4))
	if res.Outcome != scheduler.ObservationFailed {
		t.Fatalf("outcome = %s, want failed (out-of-range index)", res.Outcome)
	}
}

func TestObserveTransportOnGetJobIsRetry(t *testing.T) {
	f := happyFake()
	f.getJobErr = errors.New("timeout")
	a := NewAdapter(f)
	res := a.Observe(context.Background(), observeReq(7, 1, 1, 4))
	if res.Outcome != scheduler.ObservationRetry {
		t.Fatalf("outcome = %s, want retry (transport)", res.Outcome)
	}
}

// --- parseCompletedIndexes unit tests ---

func TestParseCompletedIndexes(t *testing.T) {
	cases := []struct {
		in      string
		max     int
		want    int
		wantErr bool
	}{
		{"", 4, 0, false},
		{"0", 4, 1, false},
		{"3", 4, 1, false},
		{"0-3", 4, 4, false},
		{"0,2,4", 4, 3, false},
		{"0-1,3-4", 4, 4, false},
		{"1-1", 4, 1, false},
		// 100000 reps, full completion, no expansion.
		{"0-99999", 99999, 100000, false},
		// out of range
		{"4", 3, 0, true},
		{"0-4", 3, 0, true},
		// overlap / non-increasing
		{"1-2,2-3", 9, 0, true},
		{"2-3,0-1", 9, 0, true},
		{"1-3,1-2", 9, 0, true},
		// malformed
		{"abc", 9, 0, true},
		{"0-", 9, 0, true},
		{"-2", 9, 0, true},
		{"3-1", 9, 0, true}, // start > end
		{"0,,1", 9, 0, true},
		{" 0 ", 9, 0, true}, // whitespace inside index rejected
	}
	for _, c := range cases {
		got, err := parseCompletedIndexes(c.in, c.max)
		if c.wantErr {
			if err == nil {
				t.Errorf("parseCompletedIndexes(%q, %d): expected error, got %d", c.in, c.max, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("parseCompletedIndexes(%q, %d): unexpected error: %v", c.in, c.max, err)
			continue
		}
		if got != c.want {
			t.Errorf("parseCompletedIndexes(%q, %d) = %d, want %d", c.in, c.max, got, c.want)
		}
	}
}

// --- round-scoped name parsing and round awareness ---

func TestParseRunnerJobName(t *testing.T) {
	// Round-1 form: no -r suffix parses as round 1.
	sid, att, round, err := ParseRunnerJobName("simrun-1234abcd5678-s7-a2")
	if err != nil || sid != 7 || att != 2 || round != 1 {
		t.Fatalf("round-1 form: sid=%d att=%d round=%d err=%v; want 7/2/1 nil", sid, att, round, err)
	}
	// Round >= 2 form.
	sid, att, round, err = ParseRunnerJobName("simrun-1234abcd5678-s7-a2-r3")
	if err != nil || sid != 7 || att != 2 || round != 3 {
		t.Fatalf("round-2 form: sid=%d att=%d round=%d err=%v; want 7/2/3 nil", sid, att, round, err)
	}
	// Multi-digit round.
	sid, att, round, err = ParseRunnerJobName("simrun-1234abcd5678-s120-a1-r12")
	if err != nil || sid != 120 || att != 1 || round != 12 {
		t.Fatalf("multi-digit: sid=%d att=%d round=%d err=%v; want 120/1/12 nil", sid, att, round, err)
	}
	// Malformed names.
	for _, name := range []string{
		"",
		"simrun-",
		"simrun-1234abcd56-s7-a2",        // UID prefix too short
		"simrun-1234abcd56789-s7-a2",     // UID prefix too long
		"simrun-ABCDEF5678-s7-a2",        // uppercase UID prefix
		"simrun-1234abcd5678-7-a2",       // missing -s
		"simrun-1234abcd5678-s07-a2",     // leading zero scenario id
		"simrun-1234abcd5678-s7-2",       // missing -a
		"simrun-1234abcd5678-s7-a02",     // leading zero attempt
		"simrun-1234abcd5678-s7-a2-r0",   // round must be positive
		"simrun-1234abcd5678-s7-a2-r",    // empty round
		"simrun-1234abcd5678-s7-a2-r2-x", // trailing garbage
		"simrun-1234abcd5678-s7-a2-2",    // wrong separator before round
		"jobs-1234abcd5678-s7-a2",        // wrong prefix
	} {
		if _, _, _, err := ParseRunnerJobName(name); err == nil {
			t.Fatalf("ParseRunnerJobName(%q): expected error, got nil", name)
		}
	}
}

// TestStartRoundTwoAfterRoundOneComplete proves the round-scoped create
// semantics: after the round-1 Job completed, a round-2 Start for the same
// scenario/attempt succeeds (Created) under the distinct -r2 name and never
// collides with the completed round-1 Job, which remains in place.
func TestStartRoundTwoAfterRoundOneComplete(t *testing.T) {
	f := happyFake()
	// A completed round-1 Job already exists.
	roundOne := ownedJob(7, 1, 1)
	setConditions(roundOne, trueCond(batchv1.JobComplete))
	f.jobs = map[string]*batchv1.Job{"ns-x/" + roundOne.Name: roundOne}
	a := NewAdapter(f)

	res := a.Start(context.Background(), startReq(7, 1, 2, 5, ""))
	if res.Outcome != scheduler.RunnerStartCreated {
		t.Fatalf("outcome = %s (err=%v), want created (round-2 name must not collide with the completed round-1 Job)", res.Outcome, res.Err)
	}
	want := jobName(7, 1, 2)
	if res.JobName != want {
		t.Fatalf("JobName = %q, want %q", res.JobName, want)
	}
	// The round-2 Job is stored under the -r2 name; the round-1 Job survives.
	if _, ok := f.jobs["ns-x/"+want]; !ok {
		t.Fatalf("round-2 Job not created under %q", want)
	}
	got := f.jobs["ns-x/"+roundOne.Name]
	if got == nil {
		t.Fatal("round-1 Job disappeared")
	}
	if len(got.Status.Conditions) != 1 || got.Status.Conditions[0].Type != batchv1.JobComplete {
		t.Fatalf("round-1 Job status disturbed: %+v", got.Status.Conditions)
	}
	// The created round-2 Job carries the round-2 label.
	created := f.jobs["ns-x/"+want]
	if created.Labels["experiment.cbse.terministic.de/runner-round"] != "2" {
		t.Fatalf("round-2 Job runner-round label = %q; want \"2\"", created.Labels["experiment.cbse.terministic.de/runner-round"])
	}
	if created.Spec.Completions == nil || *created.Spec.Completions != 5 {
		t.Fatalf("round-2 Job completions = %v; want 5 (round_reps)", created.Spec.Completions)
	}
}

// TestStartRoundTwoAlreadyExistsConfirmed proves the round-scoped confirm
// semantics: an already-existing round-2 Job with the exact identity is
// confirmed, not collided.
func TestStartRoundTwoAlreadyExistsConfirmed(t *testing.T) {
	f := happyFake()
	f.jobs = map[string]*batchv1.Job{"ns-x/" + jobName(7, 1, 2): ownedJob(7, 1, 2)}
	f.createErr = apierrors.NewAlreadyExists(batchv1.Resource("jobs"), jobName(7, 1, 2))
	a := NewAdapter(f)

	res := a.Start(context.Background(), startReq(7, 1, 2, 5, ""))
	if res.Outcome != scheduler.RunnerStartConfirmed {
		t.Fatalf("outcome = %s, want confirmed", res.Outcome)
	}
	if res.JobName != jobName(7, 1, 2) {
		t.Fatalf("JobName = %q, want %q", res.JobName, jobName(7, 1, 2))
	}
}

// TestObserveRoundTwoJob proves the observation lookup uses the current
// round's Job name: a round-2 InProcessing scenario observes the -r2 Job, and
// a round-1 request would miss it entirely.
func TestObserveRoundTwoJob(t *testing.T) {
	f := happyFake()
	j := ownedJob(7, 1, 2)
	j.Status.CompletedIndexes = "0-2" // 3 of 5 done, still running
	f.jobs = map[string]*batchv1.Job{"ns-x/" + jobName(7, 1, 2): j}
	a := NewAdapter(f)

	res := a.Observe(context.Background(), observeReq(7, 1, 2, 5))
	if res.Outcome != scheduler.ObservationRetry {
		t.Fatalf("outcome = %s, want retry (running round-2 Job)", res.Outcome)
	}
	if res.JobName != jobName(7, 1, 2) {
		t.Fatalf("JobName = %q, want %q", res.JobName, jobName(7, 1, 2))
	}
	if res.CompletedReps != 3 {
		t.Fatalf("CompletedReps = %d, want 3 (partial round-2 count)", res.CompletedReps)
	}

	// A round-1 request for the same scenario sees no round-1 Job: missing
	// Job is a retry with zero count, not a collision with the round-2 Job.
	res1 := a.Observe(context.Background(), observeReq(7, 1, 1, 5))
	if res1.Outcome != scheduler.ObservationRetry {
		t.Fatalf("round-1 outcome = %s, want retry (no round-1 Job)", res1.Outcome)
	}
	if res1.CompletedReps != 0 {
		t.Fatalf("round-1 CompletedReps = %d, want 0", res1.CompletedReps)
	}
}

// TestObserveRoundTwoCompleted proves a complete round-2 Job records the
// round's full repetition count (round_reps), which the observation worker
// feeds to the round-scoped computed-reps update.
func TestObserveRoundTwoCompleted(t *testing.T) {
	f := happyFake()
	j := ownedJob(7, 1, 2)
	setConditions(j, trueCond(batchv1.JobComplete))
	j.Status.CompletedIndexes = "0-4"
	f.jobs = map[string]*batchv1.Job{"ns-x/" + jobName(7, 1, 2): j}
	a := NewAdapter(f)

	res := a.Observe(context.Background(), observeReq(7, 1, 2, 5))
	if res.Outcome != scheduler.ObservationCompleted {
		t.Fatalf("outcome = %s, want completed", res.Outcome)
	}
	if res.CompletedReps != 5 {
		t.Fatalf("CompletedReps = %d, want 5 (round-2 full count)", res.CompletedReps)
	}
}

// ---- A2: runner artifact ConfigMap ensure, verify, and outcomes ----

func cmName(scenarioID, attempt int) string {
	return "simcfg-" + uidPrefix + "-s" + intToStr(scenarioID) + "-a" + intToStr(attempt)
}

func ownedCM(scenarioID, attempt int, data map[string]string, immutable bool) *corev1.ConfigMap {
	immutablePtr := immutable
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      cmName(scenarioID, attempt),
			Namespace: ns,
			Labels: map[string]string{
				"experiment.cbse.terministic.de/project":             expName,
				"experiment.cbse.terministic.de/experiment-uid":      expUID,
				"experiment.cbse.terministic.de/scenario-id":         intToStr(scenarioID),
				"experiment.cbse.terministic.de/translation-attempt": intToStr(attempt),
			},
			OwnerReferences: []metav1.OwnerReference{ownerRef()},
		},
		Immutable: &immutablePtr,
		Data:      data,
	}
}

func startFileReq(scenarioID, attempt, round, reps int, image, mode string, files map[string]string) scheduler.RunnerStartRequest {
	req := startReq(scenarioID, attempt, round, reps, image)
	req.ConfigMap = files
	req.ArtifactMode = mode
	return req
}

var testFiles = map[string]string{"main.py": "print('sim')\n", "scenario.json": `{"reps": 4}`}

// TestStartFileBearingCreatesConfigMapBeforeJob proves the map-only first
// create: the deterministic, immutable, experiment-owned ConfigMap is
// submitted before any Job create, and the created Job references the same
// map.
func TestStartFileBearingCreatesConfigMapBeforeJob(t *testing.T) {
	f := happyFake()
	a := NewAdapter(f)

	res := a.Start(context.Background(), startFileReq(7, 1, 1, 4, validBaseDigest, scheduler.ArtifactModeConfigMap, testFiles))
	if res.Outcome != scheduler.RunnerStartCreated {
		t.Fatalf("outcome = %s, want created", res.Outcome)
	}
	if len(f.cmCreated) != 1 {
		t.Fatalf("configmap creates = %d, want exactly 1 before the Job", len(f.cmCreated))
	}
	cm := f.cmCreated[0]
	if cm.Name != cmName(7, 1) || cm.Namespace != ns {
		t.Fatalf("configmap identity = %s/%s, want %s/%s", cm.Namespace, cm.Name, ns, cmName(7, 1))
	}
	if cm.Immutable == nil || !*cm.Immutable {
		t.Fatalf("configmap immutable = %v, want true", cm.Immutable)
	}
	if len(cm.OwnerReferences) != 1 {
		t.Fatalf("configmap ownerReferences len = %d, want 1", len(cm.OwnerReferences))
	}
	or := cm.OwnerReferences[0]
	if or.UID != types.UID(expUID) || or.Name != expName || or.Controller == nil || !*or.Controller {
		t.Fatalf("configmap owner ref = %+v, want exact alpha4 controller reference", or)
	}
	if cm.Labels["experiment.cbse.terministic.de/scenario-id"] != "7" || cm.Labels["experiment.cbse.terministic.de/translation-attempt"] != "1" {
		t.Fatalf("configmap labels = %+v, want scenario/attempt identity", cm.Labels)
	}
	if !reflect.DeepEqual(cm.Data, testFiles) {
		t.Fatalf("configmap data = %v, want the accepted file map", cm.Data)
	}

	// The created Job references the same deterministic map.
	created := f.jobs[ns+"/"+jobName(7, 1, 1)]
	if created == nil {
		t.Fatal("created Job missing")
	}
	found := false
	for _, v := range created.Spec.Template.Spec.Volumes {
		if v.Name == "cbse-runner-config" && v.ConfigMap != nil && v.ConfigMap.Name == cmName(7, 1) {
			found = true
		}
	}
	if !found {
		t.Fatalf("created Job volumes = %+v, want the cbse-runner-config volume sourced from %s", created.Spec.Template.Spec.Volumes, cmName(7, 1))
	}
}

// TestStartImageOnlyCreatesNoConfigMap proves the image-only outcome performs
// no ConfigMap create and keeps the existing Job shape.
func TestStartImageOnlyCreatesNoConfigMap(t *testing.T) {
	f := happyFake()
	a := NewAdapter(f)

	res := a.Start(context.Background(), startReq(7, 1, 1, 4, validDigest))
	if res.Outcome != scheduler.RunnerStartCreated {
		t.Fatalf("outcome = %s, want created", res.Outcome)
	}
	if len(f.cmCreated) != 0 {
		t.Fatalf("configmap creates = %d, want none for image-only", len(f.cmCreated))
	}
}

// TestStartConfigMapRestartReconcileCompletesOriginalJob is the crash-between-
// creates regression: the map exists (owned, immutable, exact contents) and
// the Job is missing; reconciliation verifies the map instead of allocating a
// second one and completes the original Job.
func TestStartConfigMapRestartReconcileCompletesOriginalJob(t *testing.T) {
	f := happyFake()
	f.configMaps = map[string]*corev1.ConfigMap{ns + "/" + cmName(7, 1): ownedCM(7, 1, testFiles, true)}
	a := NewAdapter(f)

	res := a.Start(context.Background(), startFileReq(7, 1, 1, 4, validBaseDigest, scheduler.ArtifactModeConfigMap, testFiles))
	if res.Outcome != scheduler.RunnerStartCreated {
		t.Fatalf("outcome = %s, want created (original Job completed)", res.Outcome)
	}
	if len(f.cmCreated) != 0 {
		t.Fatalf("second configmap create attempted (%d); the existing owned map must be verified, not reallocated", len(f.cmCreated))
	}
	if len(f.configMaps) != 1 {
		t.Fatalf("configmap count = %d, want the single pre-existing map", len(f.configMaps))
	}
}

// TestStartConfigMapDuplicateDeliveryConfirmed proves a full redelivery (map
// and Job both present and owned) confirms without mutation.
func TestStartConfigMapDuplicateDeliveryConfirmed(t *testing.T) {
	f := happyFake()
	f.configMaps = map[string]*corev1.ConfigMap{ns + "/" + cmName(7, 1): ownedCM(7, 1, testFiles, true)}
	f.jobs = map[string]*batchv1.Job{ns + "/" + jobName(7, 1, 1): ownedJob(7, 1, 1)}
	a := NewAdapter(f)

	res := a.Start(context.Background(), startFileReq(7, 1, 1, 4, validBaseDigest, scheduler.ArtifactModeConfigMap, testFiles))
	if res.Outcome != scheduler.RunnerStartConfirmed {
		t.Fatalf("outcome = %s, want confirmed", res.Outcome)
	}
	if len(f.cmCreated) != 0 || len(f.jobs) != 1 {
		t.Fatalf("duplicate delivery mutated resources: cmCreated=%d jobs=%d", len(f.cmCreated), len(f.jobs))
	}
}

// TestStartConfigMapForeignOwnerCollision proves an AlreadyExists map owned by
// another experiment is rejected without adoption, patch, or delete.
func TestStartConfigMapForeignOwnerCollision(t *testing.T) {
	f := happyFake()
	foreign := ownedCM(7, 1, testFiles, true)
	foreign.OwnerReferences[0].UID = "different-uid"
	f.configMaps = map[string]*corev1.ConfigMap{ns + "/" + cmName(7, 1): foreign}
	a := NewAdapter(f)

	res := a.Start(context.Background(), startFileReq(7, 1, 1, 4, validBaseDigest, scheduler.ArtifactModeConfigMap, testFiles))
	if res.Outcome != scheduler.RunnerStartCollision {
		t.Fatalf("outcome = %s, want collision", res.Outcome)
	}
	if len(f.jobs) != 0 {
		t.Fatalf("Job created after a map collision: %v", f.jobs)
	}
	// The foreign object is untouched: not patched, not deleted.
	got := f.configMaps[ns+"/"+cmName(7, 1)]
	if got.OwnerReferences[0].UID != "different-uid" || !reflect.DeepEqual(got.Data, testFiles) {
		t.Fatalf("foreign configmap mutated: %+v", got)
	}
}

// TestStartConfigMapSameOwnerDifferentContentsCollision proves same-owner maps
// with different contents are rejected (exact contents are part of the
// identity verification).
func TestStartConfigMapSameOwnerDifferentContentsCollision(t *testing.T) {
	f := happyFake()
	f.configMaps = map[string]*corev1.ConfigMap{ns + "/" + cmName(7, 1): ownedCM(7, 1, map[string]string{"main.py": "other()\n"}, true)}
	a := NewAdapter(f)

	res := a.Start(context.Background(), startFileReq(7, 1, 1, 4, validBaseDigest, scheduler.ArtifactModeConfigMap, testFiles))
	if res.Outcome != scheduler.RunnerStartCollision {
		t.Fatalf("outcome = %s, want collision", res.Outcome)
	}
	if len(f.jobs) != 0 {
		t.Fatalf("Job created after a content mismatch")
	}
}

// TestStartConfigMapNotImmutableCollision proves an existing map missing the
// immutable flag is rejected.
func TestStartConfigMapNotImmutableCollision(t *testing.T) {
	f := happyFake()
	f.configMaps = map[string]*corev1.ConfigMap{ns + "/" + cmName(7, 1): ownedCM(7, 1, testFiles, false)}
	a := NewAdapter(f)

	res := a.Start(context.Background(), startFileReq(7, 1, 1, 4, validBaseDigest, scheduler.ArtifactModeConfigMap, testFiles))
	if res.Outcome != scheduler.RunnerStartCollision {
		t.Fatalf("outcome = %s, want collision (non-immutable existing map)", res.Outcome)
	}
}

// TestStartConfigMapForbiddenIsPermanent proves a 403 on the map create is a
// permanent Forbidden startup failure with no Job create.
func TestStartConfigMapForbiddenIsPermanent(t *testing.T) {
	f := happyFake()
	f.cmCreateErr = apierrors.NewForbidden(corev1.Resource("configmaps"), cmName(7, 1), errors.New("rbac"))
	a := NewAdapter(f)

	res := a.Start(context.Background(), startFileReq(7, 1, 1, 4, validBaseDigest, scheduler.ArtifactModeConfigMap, testFiles))
	if res.Outcome != scheduler.RunnerStartForbidden {
		t.Fatalf("outcome = %s, want forbidden", res.Outcome)
	}
	if len(f.jobs) != 0 {
		t.Fatalf("Job created after a forbidden map create")
	}
}

// TestStartConfigMapTransientRetries proves an ordinary transport failure on
// the map create is transient (no state change by the caller).
func TestStartConfigMapTransientRetries(t *testing.T) {
	f := happyFake()
	f.cmCreateErr = errors.New("apiserver timeout")
	a := NewAdapter(f)

	res := a.Start(context.Background(), startFileReq(7, 1, 1, 4, validBaseDigest, scheduler.ArtifactModeConfigMap, testFiles))
	if res.Outcome != scheduler.RunnerStartTransient {
		t.Fatalf("outcome = %s, want transient", res.Outcome)
	}
}

// TestStartConfigMapModeSkipsRepositoryCheck proves the ConfigMap-only
// effective digest (the exact base digest) is not subject to the
// generated-repository check, while registry auth for its authority still
// applies.
func TestStartConfigMapModeSkipsRepositoryCheck(t *testing.T) {
	f := happyFake()
	a := NewAdapter(f)

	// validBaseDigest's repository (registry.example.com/cbse/runner-base)
	// differs from spec.translator.repository; image/both modes would reject
	// it, map-only must accept it.
	res := a.Start(context.Background(), startFileReq(7, 1, 1, 4, validBaseDigest, scheduler.ArtifactModeConfigMap, testFiles))
	if res.Outcome != scheduler.RunnerStartCreated {
		t.Fatalf("outcome = %s (err %v), want created with the base digest", res.Outcome, res.Err)
	}
}

// TestStartConfigMapModeRejectsInvalidDigest proves map-only still requires a
// digest-shaped effective image.
func TestStartConfigMapModeRejectsInvalidDigest(t *testing.T) {
	f := happyFake()
	a := NewAdapter(f)

	res := a.Start(context.Background(), startFileReq(7, 1, 1, 4, "registry.example.com/base:latest", scheduler.ArtifactModeConfigMap, testFiles))
	if res.Outcome != scheduler.RunnerStartProjectionInvalid {
		t.Fatalf("outcome = %s, want projection-invalid", res.Outcome)
	}
	if len(f.cmCreated) != 0 {
		t.Fatalf("configmap created before digest validation")
	}
}

// TestStartBothModeKeepsRepositoryCheck proves the combined outcome still
// applies the generated-repository check to its digest.
func TestStartBothModeKeepsRepositoryCheck(t *testing.T) {
	f := happyFake()
	a := NewAdapter(f)

	// validBaseDigest is not in spec.translator.repository: both mode must
	// reject it exactly like image mode.
	res := a.Start(context.Background(), startFileReq(7, 1, 1, 4, validBaseDigest, scheduler.ArtifactModeBoth, testFiles))
	if res.Outcome != scheduler.RunnerStartProjectionInvalid {
		t.Fatalf("outcome = %s, want projection-invalid (repository mismatch in both mode)", res.Outcome)
	}
}

// TestStartConfigMapLaterWaveReusesSameMap proves a later round (wave) of the
// same scenario/attempt reuses the single experiment-owned ConfigMap while
// the Job identity (name) is round-scoped.
func TestStartConfigMapLaterWaveReusesSameMap(t *testing.T) {
	f := happyFake()
	a := NewAdapter(f)

	round1 := a.Start(context.Background(), startFileReq(7, 1, 1, 4, validBaseDigest, scheduler.ArtifactModeConfigMap, testFiles))
	if round1.Outcome != scheduler.RunnerStartCreated {
		t.Fatalf("round 1 outcome = %s, want created", round1.Outcome)
	}
	round2 := a.Start(context.Background(), startFileReq(7, 1, 2, 4, validBaseDigest, scheduler.ArtifactModeConfigMap, testFiles))
	if round2.Outcome != scheduler.RunnerStartCreated {
		t.Fatalf("round 2 outcome = %s, want created (map verified, Job created)", round2.Outcome)
	}
	if len(f.cmCreated) != 1 {
		t.Fatalf("configmap creates = %d, want exactly one across both waves", len(f.cmCreated))
	}
	j1 := f.jobs[ns+"/"+jobName(7, 1, 1)]
	j2 := f.jobs[ns+"/"+jobName(7, 1, 2)]
	if j1 == nil || j2 == nil {
		t.Fatalf("expected both round Jobs, have %+v", f.jobs)
	}
	if j1.Name == j2.Name {
		t.Fatalf("Job names collide across rounds: %q", j1.Name)
	}
	vol1 := configMapVolumeName(t, j1)
	vol2 := configMapVolumeName(t, j2)
	if vol1 != vol2 || vol1 != cmName(7, 1) {
		t.Fatalf("wave ConfigMap sources = %q/%q, want the single %q", vol1, vol2, cmName(7, 1))
	}
}

func configMapVolumeName(t *testing.T, job *batchv1.Job) string {
	t.Helper()
	for _, v := range job.Spec.Template.Spec.Volumes {
		if v.Name == "cbse-runner-config" {
			if v.ConfigMap == nil {
				t.Fatalf("cbse-runner-config volume has no configmap source: %+v", v)
			}
			return v.ConfigMap.Name
		}
	}
	t.Fatalf("created Job carries no cbse-runner-config volume: %+v", job.Spec.Template.Spec.Volumes)
	return ""
}

// ---- sanitized failing-step diagnostics ----

// TestStartPermanentOutcomeCarriesFailingStage proves each permanent adapter
// failure branch reports its allowlisted failing step in the result's Stage:
// the structured, fixed-vocabulary diagnostic the terminal fail record
// carries, chosen at the failing branch and never derived from the error.
func TestStartPermanentOutcomeCarriesFailingStage(t *testing.T) {
	cases := []struct {
		name    string
		mutate  func(*fakeK8s)
		req     scheduler.RunnerStartRequest
		outcome scheduler.RunnerStartOutcome
		stage   string
	}{
		{
			name: "experiment forbidden",
			mutate: func(f *fakeK8s) {
				f.expErr = apierrors.NewForbidden(alpha4GR("simulationexperiments"), expName, errors.New("rbac"))
			},
			req:     startReq(7, 1, 1, 4, ""),
			outcome: scheduler.RunnerStartForbidden,
			stage:   eventlog.StageAdmission,
		},
		{
			name:    "experiment missing",
			mutate:  func(f *fakeK8s) { f.exp = nil },
			req:     startReq(7, 1, 1, 4, ""),
			outcome: scheduler.RunnerStartProjectionInvalid,
			stage:   eventlog.StageAdmission,
		},
		{
			name:    "registry secret missing",
			mutate:  func(f *fakeK8s) { f.secret = nil },
			req:     startReq(7, 1, 1, 4, ""),
			outcome: scheduler.RunnerStartProjectionInvalid,
			stage:   eventlog.StageAdmission,
		},
		{
			name: "registry secret forbidden",
			mutate: func(f *fakeK8s) {
				f.secretErr = apierrors.NewForbidden(corev1.Resource("secrets"), "cbse-registry-auth", errors.New("rbac"))
			},
			req:     startReq(7, 1, 1, 4, ""),
			outcome: scheduler.RunnerStartForbidden,
			stage:   eventlog.StageAdmission,
		},
		{
			name: "service account missing",
			mutate: func(f *fakeK8s) {
				f.saErr = apierrors.NewNotFound(corev1.Resource("serviceaccounts"), saName)
			},
			req:     startReq(7, 1, 1, 4, ""),
			outcome: scheduler.RunnerStartProjectionInvalid,
			stage:   eventlog.StageAdmission,
		},
		{
			name:    "invalid digest",
			req:     startReq(7, 1, 1, 4, "registry.example.com/runner:latest"),
			outcome: scheduler.RunnerStartProjectionInvalid,
			stage:   eventlog.StageProjection,
		},
		{
			name: "repository mismatch",
			mutate: func(f *fakeK8s) {
				f.exp = newExperiment("InProgress")
				f.exp.Spec.Translator.Repository = "other.example.com/runner"
			},
			req:     startReq(7, 1, 1, 4, ""),
			outcome: scheduler.RunnerStartProjectionInvalid,
			stage:   eventlog.StageProjection,
		},
		{
			name:    "reps out of range (effective job build)",
			req:     startReq(7, 1, 1, 100001, ""),
			outcome: scheduler.RunnerStartProjectionInvalid,
			stage:   eventlog.StageJobBuild,
		},
		{
			name: "configmap create forbidden",
			mutate: func(f *fakeK8s) {
				f.cmCreateErr = apierrors.NewForbidden(corev1.Resource("configmaps"), cmName(7, 1), errors.New("rbac"))
			},
			req:     startFileReq(7, 1, 1, 4, validBaseDigest, scheduler.ArtifactModeConfigMap, testFiles),
			outcome: scheduler.RunnerStartForbidden,
			stage:   eventlog.StageConfigMapEnsure,
		},
		{
			name: "configmap verification collision",
			mutate: func(f *fakeK8s) {
				foreign := ownedCM(7, 1, testFiles, true)
				foreign.OwnerReferences[0].UID = "different-uid"
				f.configMaps = map[string]*corev1.ConfigMap{ns + "/" + cmName(7, 1): foreign}
			},
			req:     startFileReq(7, 1, 1, 4, validBaseDigest, scheduler.ArtifactModeConfigMap, testFiles),
			outcome: scheduler.RunnerStartCollision,
			stage:   eventlog.StageConfigMapEnsure,
		},
		{
			name: "job create forbidden",
			mutate: func(f *fakeK8s) {
				f.createErr = apierrors.NewForbidden(batchv1.Resource("jobs"), jobName(7, 1, 1), errors.New("rbac"))
			},
			req:     startReq(7, 1, 1, 4, ""),
			outcome: scheduler.RunnerStartForbidden,
			stage:   eventlog.StageJobCreate,
		},
		{
			name: "job verification collision",
			mutate: func(f *fakeK8s) {
				wrong := ownedJob(7, 1, 1)
				wrong.OwnerReferences[0].UID = "different-uid"
				f.jobs = map[string]*batchv1.Job{ns + "/" + jobName(7, 1, 1): wrong}
			},
			req:     startReq(7, 1, 1, 4, ""),
			outcome: scheduler.RunnerStartCollision,
			stage:   eventlog.StageJobCreate,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := happyFake()
			if tc.mutate != nil {
				tc.mutate(f)
			}
			res := NewAdapter(f).Start(context.Background(), tc.req)
			if res.Outcome != tc.outcome {
				t.Fatalf("outcome = %s, want %s", res.Outcome, tc.outcome)
			}
			if res.Stage != tc.stage {
				t.Fatalf("stage = %q, want %q", res.Stage, tc.stage)
			}
		})
	}
}

// TestStartNonPermanentOutcomeCarriesNoStage proves the failing step is a
// terminal-failure diagnostic only: success, transient, and experiment-terminal
// outcomes carry an empty Stage.
func TestStartNonPermanentOutcomeCarriesNoStage(t *testing.T) {
	// Created.
	f := happyFake()
	if res := NewAdapter(f).Start(context.Background(), startReq(7, 1, 1, 4, "")); res.Stage != "" {
		t.Fatalf("created stage = %q, want empty", res.Stage)
	}
	// Confirmed (AlreadyExists recovery).
	f = happyFake()
	f.jobs = map[string]*batchv1.Job{ns + "/" + jobName(7, 1, 1): ownedJob(7, 1, 1)}
	if res := NewAdapter(f).Start(context.Background(), startReq(7, 1, 1, 4, "")); res.Stage != "" {
		t.Fatalf("confirmed stage = %q, want empty", res.Stage)
	}
	// Transient: ordinary transport failure on the Job create.
	f = happyFake()
	f.createErr = errors.New("apiserver timeout")
	if res := NewAdapter(f).Start(context.Background(), startReq(7, 1, 1, 4, "")); res.Stage != "" {
		t.Fatalf("transient stage = %q, want empty", res.Stage)
	}
	// Transient admission: an unavailable (Pending) experiment.
	f = happyFake()
	f.exp = newExperiment("Pending")
	if res := NewAdapter(f).Start(context.Background(), startReq(7, 1, 1, 4, "")); res.Stage != "" {
		t.Fatalf("transient admission stage = %q, want empty", res.Stage)
	}
	// Experiment terminal.
	f = happyFake()
	f.exp = newExperiment("Finished")
	if res := NewAdapter(f).Start(context.Background(), startReq(7, 1, 1, 4, "")); res.Stage != "" {
		t.Fatalf("experiment-terminal stage = %q, want empty", res.Stage)
	}
}
