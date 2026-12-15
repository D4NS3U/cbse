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

// Package effectivejob builds the effective batch/v1 runner Job for one scenario
// attempt by merging the Operator-validated runner template (or the default
// template) with the Scenario-Manager-controlled fields. The Operator alone
// validates and persists the immutable template; SM treats an InProgress
// experiment's template as already validated and does not run a second
// template-policy validation pass. The builder only applies the SM executable
// contract: the deterministic name, the indexed manifest shape, the exact
// owner reference, the reserved identity labels, the deterministic
// ServiceAccount, the non-root security context, the accepted runner image,
// the required registry image-pull Secret, and the four framework runtime
// coordinate variables injected into the single regular runner container
// (persisted root/scenario seeds, the round's replication offset, and the
// Downward API completion-index projection). For either file-bearing outcome
// the builder also adds the reserved artifact ConfigMap volume/mount
// (read-only, /opt/cbse/config) and the restricted Result DB connection
// Secret mount (read-only, /resultdb-connection); map-only mode additionally
// invokes the base image entrypoint on the mounted entrypoint.
package effectivejob

import (
	"fmt"
	"sort"
	"strconv"
	"strings"

	experimentalpha4 "github.com/D4NS3U/cbse/experiment-operator/api/alpha4"
	"github.com/D4NS3U/cbse/scenario-manager/internal/lifecycle"
	"github.com/D4NS3U/cbse/scenario-manager/internal/registry"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// globalBackoffLimit is the global Kubernetes Job retry budget shared across
// all completion indexes. The Job is indexed with parallelism == completions,
// so failed Pods anywhere in the Job consume this one budget; Kubernetes
// creates replacement Pods while the budget remains and marks the Job Failed
// when it is exhausted.
const globalBackoffLimit int32 = 4

// runnerContainerName is the single regular container the Operator requires in
// a custom runner template and that the default template supplies.
const runnerContainerName = "runner"

// Reserved runner artifact ConfigMap identity and the agreed restricted Result
// DB connection mount. The volume names and mount paths are owned by the CBSE
// executable contract for every file-bearing runner Pod: the artifact ConfigMap
// is mounted read-only into the regular runner container at
// runnerConfigMountPath, and the experiment's Result DB connection Secret
// (<experiment-name>-resultdb-sct, generated and owner-referenced by the
// Operator) is mounted read-only at resultdbMountPath. The Operator's
// runner-template policy rejects these exact volume names and mount paths in
// every container, so a validated template never carries them; the builder
// checks anyway and fails closed rather than silently overriding.
// The Secret name derivation mirrors the Operator's <experiment-name>-resultdb-sct
// convention without a cross-module import.
const (
	runnerConfigVolumeName = "cbse-runner-config"
	runnerConfigMountPath  = "/opt/cbse/config"
	resultdbVolumeName     = "resultdb-connection"
	resultdbMountPath      = "/resultdb-connection"
	resultdbSecretSuffix   = "-resultdb-sct"
)

// mapOnlyEntrypoint is the ConfigMap-only runner invocation per the settled
// runner file contract: the base image's Python interpreter executes the
// mounted entrypoint script. The Operator forbids runner command/args in
// validated templates, so the builder injects them only for map-only outcomes.
var mapOnlyEntrypoint = []string{"python3", "/opt/cbse/config/main.py"}

// frameworkCoordEnv are the exact framework-owned runtime coordinate variables
// the Builder injects into the single regular runner container, in this stable
// append order: the persisted root seed, the persisted scenario seed, the
// round's replication offset (explicit 0 in round 1), and the Kubernetes
// Downward API projection of the Indexed Job completion-index annotation.
// The Operator rejects these exact names in every regular and init container
// of a custom template, so a validated template never contains them.
const (
	envRootSeed          = "CBSE_ROOT_SEED"
	envScenarioSeed      = "CBSE_SCENARIO_SEED"
	envReplicationOffset = "CBSE_REPLICATION_OFFSET"
	envCompletionIndex   = "CBSE_COMPLETION_INDEX"
)

// completionIndexFieldRef is the Downward API projection of the Indexed Job
// completion index: the v1 Pod annotation set by the Job controller.
var completionIndexFieldRef = corev1.ObjectFieldSelector{
	APIVersion: "v1",
	FieldPath:  "metadata.annotations['batch.kubernetes.io/job-completion-index']",
}

// BuildRequest carries the inputs to build one effective runner Job. The
// experiment must be a live, non-deleting InProgress object whose template SM
// treats as already validated. NumberOfReps is the validated 1..100000
// per-round completion count (the round's round_reps; for round 1 the caller
// passes what arrives as number_of_reps, so round-1 Jobs stay byte-identical);
// Round is the scenario's runner round (>= 1, round 1 = no name suffix);
// ContainerImage is the accepted Translator digest that replaces the runner
// container image. RootSeed, ScenarioSeed, and ReplicationOffset are the
// persisted replication coordinates from the runner-start projection: the
// project root seed, the scenario seed, and the cumulative completed reps
// before this round (explicit 0 in round 1). They are validated non-negative
// and injected into the effective Job template; they are never re-sourced from
// the live CR and never derived from the round or the Job name.
//
// ArtifactMode is the accepted recipe artifact output mode ("image",
// "configmap", "both"; mirroring the A1 wire domain) and ConfigMap is the
// accepted A1 artifact file map. An empty ConfigMap is the image-only outcome:
// no artifact ConfigMap is materialized and the Job keeps its existing command
// and mounts. For either file-bearing mode the builder adds the reserved
// artifact ConfigMap volume/mount and the restricted Result DB Secret
// mount; map-only mode additionally invokes the base image entrypoint on the
// mounted entrypoint, while both mode keeps the generated image entrypoint.
type BuildRequest struct {
	Experiment         *experimentalpha4.SimulationExperiment
	ScenarioID         int
	TranslationAttempt int
	Round              int
	NumberOfReps       int
	ContainerImage     string
	RootSeed           int64
	ScenarioSeed       int64
	ReplicationOffset  int
	ConfigMap          map[string]string
	ArtifactMode       string
}

// Accepted artifact output modes (mirrors the A1 wire domain
// communication.ArtifactMode*: the builder validates the mode without
// importing the communication package).
const (
	ModeImage     = "image"
	ModeConfigMap = "configmap"
	ModeBoth      = "both"
)

// Build returns the effective batch/v1 Job for the request. It merges the
// Operator-validated runner template (or the default template) with the
// SM-controlled fields and applies the non-root security context. An error
// means SM could not construct the effective Job from an accepted template;
// the caller treats it as a permanent scenario startup failure and makes no
// Kubernetes create call. This is a defensive construction failure, not a
// second template-policy validation pass.
func Build(req BuildRequest) (*batchv1.Job, error) {
	if req.Experiment == nil {
		return nil, fmt.Errorf("experiment must not be nil")
	}
	if req.ScenarioID <= 0 {
		return nil, fmt.Errorf("scenario id must be positive")
	}
	if req.TranslationAttempt <= 0 {
		return nil, fmt.Errorf("translation attempt must be positive")
	}
	if req.Round < 1 {
		return nil, fmt.Errorf("runner round must be positive")
	}
	if req.NumberOfReps < 1 || req.NumberOfReps > maxIndexedCompletions {
		return nil, fmt.Errorf("number of reps %d is outside 1..%d", req.NumberOfReps, maxIndexedCompletions)
	}
	if req.RootSeed < 0 {
		return nil, fmt.Errorf("root seed %d must be non-negative", req.RootSeed)
	}
	if req.ScenarioSeed < 0 {
		return nil, fmt.Errorf("scenario seed %d must be non-negative", req.ScenarioSeed)
	}
	if req.ReplicationOffset < 0 {
		return nil, fmt.Errorf("replication offset %d must be non-negative", req.ReplicationOffset)
	}
	if err := registry.ValidateDigestImage(req.ContainerImage); err != nil {
		return nil, fmt.Errorf("runner image: %w", err)
	}
	if err := validateArtifactMode(req.ArtifactMode, req.ConfigMap); err != nil {
		return nil, err
	}

	exp := req.Experiment
	uid := exp.UID
	labels := reservedLabels(exp.Name, uid, req.ScenarioID, req.TranslationAttempt, req.Round)

	podTemplate, jobLabels, jobAnnotations, activeDeadline, err := basePodTemplate(exp, req, labels)
	if err != nil {
		return nil, err
	}
	if err := appendFrameworkCoordinates(podTemplate, req); err != nil {
		return nil, err
	}
	if err := applyArtifactConfig(podTemplate, req); err != nil {
		return nil, err
	}

	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:            lifecycle.RunnerJobName(uid, req.ScenarioID, req.TranslationAttempt, req.Round),
			Namespace:       exp.Namespace,
			Labels:          mergeLabels(jobLabels, labels),
			Annotations:     jobAnnotations,
			OwnerReferences: []metav1.OwnerReference{lifecycle.ControllerOwnerReference(exp)},
		},
		Spec: batchv1.JobSpec{
			CompletionMode:        completionModePtr(batchv1.IndexedCompletion),
			Completions:           int32Ptr(int32(req.NumberOfReps)),
			Parallelism:           int32Ptr(int32(req.NumberOfReps)),
			BackoffLimit:          int32Ptr(globalBackoffLimit),
			ActiveDeadlineSeconds: activeDeadline,
			Template:              *podTemplate,
		},
	}
	normalizeJob(job)
	return job, nil
}

// maxIndexedCompletions is the Kubernetes Indexed Job maximum when parallelism
// equals completions. number_of_reps is limited to 1..100000.
const maxIndexedCompletions = 100000

// basePodTemplate returns the effective Pod template (with SM-controlled fields
// applied), the Job-level labels and annotations copied from the template, and
// the optional activeDeadlineSeconds. It merges a custom template or builds the
// default template.
func basePodTemplate(exp *experimentalpha4.SimulationExperiment, req BuildRequest, labels map[string]string) (*corev1.PodTemplateSpec, map[string]string, map[string]string, *int64, error) {
	tmpl := exp.Spec.Runner.JobTemplate
	if tmpl == nil {
		// Default template: one runner container, no volumes, no sidecars.
		pod := &corev1.PodTemplateSpec{
			ObjectMeta: metav1.ObjectMeta{Labels: labels},
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{
					{Name: runnerContainerName, Image: req.ContainerImage},
				},
			},
		}
		applyPodContract(pod, exp.UID)
		return pod, nil, nil, nil, nil
	}

	// Custom template: deep-copy so the builder never mutates the CR. The
	// Operator validated and normalized this template before InProgress.
	spec := tmpl.Spec.Template.DeepCopy()
	jobLabels := copyMap(tmpl.ObjectMeta.Labels)
	jobAnnotations := copyMap(tmpl.ObjectMeta.Annotations)

	// Merge reserved labels onto both Job and Pod metadata; reserved keys are
	// absent from the validated template, so this does not mutate user input.
	spec.ObjectMeta.Labels = mergeLabels(spec.ObjectMeta.Labels, labels)

	// Apply the SM contract to the copied pod template.
	applyPodContract(spec, exp.UID)
	// Replace the runner image with the accepted Translator digest.
	if err := setRunnerImage(spec, req.ContainerImage); err != nil {
		return nil, nil, nil, nil, err
	}
	return spec, jobLabels, jobAnnotations, tmpl.Spec.ActiveDeadlineSeconds, nil
}

// applyPodContract applies the SM-controlled pod-template fields: the
// deterministic ServiceAccount, disabled token automount, Never restart
// policy, RuntimeDefault seccomp, non-root/least-privilege container security,
// and the required registry image-pull Secret.
func applyPodContract(pod *corev1.PodTemplateSpec, uid types.UID) {
	pod.Spec.ServiceAccountName = lifecycle.RunnerServiceAccountName(uid)
	automount := false
	pod.Spec.AutomountServiceAccountToken = &automount
	pod.Spec.RestartPolicy = corev1.RestartPolicyNever

	pod.Spec.SecurityContext = mergePodSeccomp(pod.Spec.SecurityContext)

	pod.Spec.ImagePullSecrets = mergeImagePullSecrets(pod.Spec.ImagePullSecrets, registry.RegistryAuthSecretName)

	for i := range pod.Spec.Containers {
		applyContainerSecurity(&pod.Spec.Containers[i])
	}
	for i := range pod.Spec.InitContainers {
		applyContainerSecurity(&pod.Spec.InitContainers[i])
	}
}

// mergePodSeccomp returns a pod security context that preserves any validated
// user identity fields and sets RuntimeDefault seccomp. The Operator's
// template policy does not allow seccomp in the template, so this is the
// SM-owned field.
func mergePodSeccomp(existing *corev1.PodSecurityContext) *corev1.PodSecurityContext {
	if existing == nil {
		existing = &corev1.PodSecurityContext{}
	}
	existing.SeccompProfile = &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault}
	return existing
}

// applyContainerSecurity sets the non-root, least-privilege container security
// context the SM executable contract requires on every container, preserving
// any validated user identity fields (RunAsUser, RunAsGroup,
// ReadOnlyRootFilesystem). The Operator's template policy does not allow
// RunAsNonRoot, AllowPrivilegeEscalation, or Capabilities, so these are
// SM-owned fields.
func applyContainerSecurity(container *corev1.Container) {
	if container.SecurityContext == nil {
		container.SecurityContext = &corev1.SecurityContext{}
	}
	runAsNonRoot := true
	container.SecurityContext.RunAsNonRoot = &runAsNonRoot
	allowPrivEscalation := false
	container.SecurityContext.AllowPrivilegeEscalation = &allowPrivEscalation
	if container.SecurityContext.Capabilities == nil {
		container.SecurityContext.Capabilities = &corev1.Capabilities{}
	}
	container.SecurityContext.Capabilities.Drop = []corev1.Capability{"ALL"}
}

// mergeImagePullSecrets returns a sorted, de-duplicated image-pull Secret list
// that always includes the required registry Secret. The Operator's template
// policy already sorts and de-duplicates user-supplied pull Secrets; this
// re-applies the set-like ordering after adding the required entry.
func mergeImagePullSecrets(existing []corev1.LocalObjectReference, required string) []corev1.LocalObjectReference {
	merged := make([]corev1.LocalObjectReference, 0, len(existing)+1)
	seen := map[string]struct{}{}
	for _, ref := range existing {
		if ref.Name == "" {
			continue
		}
		if _, ok := seen[ref.Name]; ok {
			continue
		}
		seen[ref.Name] = struct{}{}
		merged = append(merged, ref)
	}
	if _, ok := seen[required]; !ok {
		merged = append(merged, corev1.LocalObjectReference{Name: required})
	}
	sort.Slice(merged, func(i, j int) bool { return merged[i].Name < merged[j].Name })
	return merged
}

// setRunnerImage replaces the single runner container's image with the
// accepted Translator digest. The Operator requires exactly one container
// named runner; a missing or duplicate runner is a defensive construction
// failure, not a template-policy re-validation.
func setRunnerImage(pod *corev1.PodTemplateSpec, image string) error {
	runner, err := runnerContainer(pod)
	if err != nil {
		return err
	}
	runner.Image = image
	return nil
}

// appendFrameworkCoordinates appends the four framework runtime coordinate
// env entries, in stable order, to the single regular runner container of the
// effective Pod template: CBSE_ROOT_SEED and CBSE_SCENARIO_SEED as the
// persisted decimal seeds, CBSE_REPLICATION_OFFSET as the persisted decimal
// offset (including the explicit 0 of round 1), and CBSE_COMPLETION_INDEX as
// the Kubernetes Downward API projection of the Indexed Job completion-index
// annotation. All other user env and envFrom entries are preserved; no other
// container (init, native sidecar, or ordinary sidecar) receives any of the
// four variables. The caller has already deep-copied the custom template (or
// built the default template), so this never mutates the CR's template. The
// function fails closed on a missing or duplicate runner and on any container
// claiming an exact reserved coordinate name.
func appendFrameworkCoordinates(pod *corev1.PodTemplateSpec, req BuildRequest) error {
	runner, err := runnerContainer(pod)
	if err != nil {
		return err
	}
	if conflicts := reservedCoordEnvConflicts(pod); len(conflicts) != 0 {
		return fmt.Errorf("template environment variable %s is reserved by the CBSE random-stream coordinate", conflicts[0])
	}
	runner.Env = append(runner.Env,
		corev1.EnvVar{Name: envRootSeed, Value: strconv.FormatInt(req.RootSeed, 10)},
		corev1.EnvVar{Name: envScenarioSeed, Value: strconv.FormatInt(req.ScenarioSeed, 10)},
		corev1.EnvVar{Name: envReplicationOffset, Value: strconv.Itoa(req.ReplicationOffset)},
		corev1.EnvVar{Name: envCompletionIndex, ValueFrom: &corev1.EnvVarSource{FieldRef: &completionIndexFieldRef}},
	)
	return nil
}

// validateArtifactMode checks the accepted outcome's mode/data consistency:
// the mode must be in the three-value domain (an empty mode is the legacy
// image default, mirroring the A1 wire rule "an absent field means image")
// and must agree with the accepted configmap data (image pairs with no data;
// configmap and both pair with nonempty data). A mismatch means the
// persisted accepted outcome is inconsistent; the builder fails closed
// without inferring the mode.
func validateArtifactMode(mode string, configMap map[string]string) error {
	switch mode {
	case "", ModeImage:
		if len(configMap) != 0 {
			return fmt.Errorf("artifact mode %q must not carry configmap data", mode)
		}
	case ModeConfigMap, ModeBoth:
		if len(configMap) == 0 {
			return fmt.Errorf("artifact mode %q requires the accepted configmap data", mode)
		}
	default:
		return fmt.Errorf("artifact mode %q must be one of %q, %q, %q", mode, ModeImage, ModeConfigMap, ModeBoth)
	}
	return nil
}

// applyArtifactConfig applies the file-bearing outcome contract to the
// effective Pod template: the reserved artifact ConfigMap volume (sourced
// from the deterministic, experiment-owned map) and the restricted Result DB
// connection Secret volume are added to the Pod spec, and both are mounted
// read-only into the single regular runner container — never into init or
// sidecar containers. Map-only mode additionally injects the settled
// entrypoint command (python3 /opt/cbse/config/main.py); both mode keeps the
// generated image entrypoint. It rejects conflicting reserved volume names,
// overlapping mount/device paths, and map-only template commands/args rather
// than silently overriding them (the Operator already rejects all of these
// in validated templates, so a hit is a defensive construction failure).
func applyArtifactConfig(pod *corev1.PodTemplateSpec, req BuildRequest) error {
	if len(req.ConfigMap) == 0 {
		// Image-only outcome: no artifact ConfigMap, no added volumes or mounts;
		// the Job keeps its existing command and mounts.
		return nil
	}
	runner, err := runnerContainer(pod)
	if err != nil {
		return err
	}
	for _, volume := range pod.Spec.Volumes {
		switch volume.Name {
		case runnerConfigVolumeName:
			return fmt.Errorf("template volume %q is reserved by the CBSE runner artifact ConfigMap", volume.Name)
		case resultdbVolumeName:
			return fmt.Errorf("template volume %q is reserved by the CBSE Result DB connection Secret mount", volume.Name)
		}
	}
	for _, mount := range runner.VolumeMounts {
		switch mount.MountPath {
		case runnerConfigMountPath:
			return fmt.Errorf("template runner mount %q overlaps the reserved CBSE runner config path", mount.MountPath)
		case resultdbMountPath:
			return fmt.Errorf("template runner mount %q overlaps the reserved CBSE Result DB connection path", mount.MountPath)
		}
	}
	for _, device := range runner.VolumeDevices {
		switch device.DevicePath {
		case runnerConfigMountPath:
			return fmt.Errorf("template runner device path %q overlaps the reserved CBSE runner config path", device.DevicePath)
		case resultdbMountPath:
			return fmt.Errorf("template runner device path %q overlaps the reserved CBSE Result DB connection path", device.DevicePath)
		}
	}
	if req.ArtifactMode == ModeConfigMap {
		if len(runner.Command) != 0 || len(runner.Args) != 0 {
			return fmt.Errorf("template runner command/args conflict with the required map-only entrypoint %s", strings.Join(mapOnlyEntrypoint, " "))
		}
		runner.Command = []string{mapOnlyEntrypoint[0]}
		runner.Args = []string{mapOnlyEntrypoint[1]}
	}
	pod.Spec.Volumes = append(pod.Spec.Volumes,
		corev1.Volume{
			Name: runnerConfigVolumeName,
			VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
				LocalObjectReference: corev1.LocalObjectReference{
					Name: lifecycle.RunnerConfigMapName(req.Experiment.UID, req.ScenarioID, req.TranslationAttempt),
				},
			}},
		},
		corev1.Volume{
			Name: resultdbVolumeName,
			VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
				SecretName: req.Experiment.Name + resultdbSecretSuffix,
			}},
		},
	)
	runner.VolumeMounts = append(runner.VolumeMounts,
		corev1.VolumeMount{Name: runnerConfigVolumeName, MountPath: runnerConfigMountPath, ReadOnly: true},
		corev1.VolumeMount{Name: resultdbVolumeName, MountPath: resultdbMountPath, ReadOnly: true},
	)
	return nil
}

// runnerContainer returns the single regular runner container of the Pod
// template. The Operator requires exactly one container named runner in a
// custom template, so a missing or duplicate runner is a defensive
// construction failure.
func runnerContainer(pod *corev1.PodTemplateSpec) (*corev1.Container, error) {
	idx := -1
	for i := range pod.Spec.Containers {
		if pod.Spec.Containers[i].Name == runnerContainerName {
			if idx >= 0 {
				return nil, fmt.Errorf("template has more than one runner container")
			}
			idx = i
		}
	}
	if idx < 0 {
		return nil, fmt.Errorf("template has no runner container")
	}
	return &pod.Spec.Containers[idx], nil
}

// reservedCoordEnvConflicts reports the exact reserved coordinate names found
// in the env of any regular or init container. The Operator rejects these
// names in a validated custom template, so a non-empty result is a defensive
// construction failure.
func reservedCoordEnvConflicts(pod *corev1.PodTemplateSpec) []string {
	reserved := map[string]struct{}{
		envRootSeed: {}, envScenarioSeed: {}, envReplicationOffset: {}, envCompletionIndex: {},
	}
	var conflicts []string
	check := func(vars []corev1.EnvVar) {
		for _, v := range vars {
			if _, ok := reserved[v.Name]; ok {
				conflicts = append(conflicts, v.Name)
			}
		}
	}
	for i := range pod.Spec.Containers {
		check(pod.Spec.Containers[i].Env)
	}
	for i := range pod.Spec.InitContainers {
		check(pod.Spec.InitContainers[i].Env)
	}
	return conflicts
}

// reservedLabels returns the five reserved identity labels for the Job and Pod
// template metadata. The runner-round label is always set ("1" for round 1)
// following the other label conventions.
func reservedLabels(project string, uid types.UID, scenarioID, attempt, round int) map[string]string {
	return map[string]string{
		lifecycle.LabelProject:            project,
		lifecycle.LabelExperimentUID:      string(uid),
		lifecycle.LabelScenarioID:         fmt.Sprintf("%d", scenarioID),
		lifecycle.LabelTranslationAttempt: fmt.Sprintf("%d", attempt),
		lifecycle.LabelRunnerRound:        fmt.Sprintf("%d", round),
	}
}

// mergeLabels returns a new label map that combines the user labels with the
// reserved labels, letting the reserved labels win any (unexpected) conflict.
func mergeLabels(user, reserved map[string]string) map[string]string {
	out := make(map[string]string, len(user)+len(reserved))
	for k, v := range user {
		out[k] = v
	}
	for k, v := range reserved {
		out[k] = v
	}
	return out
}

// copyMap returns a shallow copy of a string map, or nil if the input is nil so
// the Job never aliases the CR.
func copyMap(in map[string]string) map[string]string {
	if in == nil {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

// normalizeJob ensures the effective Job's label maps are non-nil and the pod
// template carries the reserved labels, applying nil/empty normalization so
// the manifest shape is stable for unit tests.
func normalizeJob(job *batchv1.Job) {
	if job.ObjectMeta.Labels == nil {
		job.ObjectMeta.Labels = map[string]string{}
	}
	if job.Spec.Template.ObjectMeta.Labels == nil {
		job.Spec.Template.ObjectMeta.Labels = map[string]string{}
	}
}

func completionModePtr(m batchv1.CompletionMode) *batchv1.CompletionMode { return &m }
func int32Ptr(v int32) *int32                                            { return &v }
