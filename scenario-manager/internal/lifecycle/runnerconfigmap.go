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
	"reflect"

	experimentalpha4 "github.com/D4NS3U/cbse/experiment-operator/api/alpha4"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// RunnerConfigMapName returns the deterministic runner artifact ConfigMap name
// for the given experiment UID, scenario id, and translation attempt:
// simcfg-<12-char-UID-prefix>-s<scenario-id>-a<attempt>. The identity is
// scoped to the experiment, scenario, and translation attempt — never to a
// runner round (wave), a Job name, or a Pod index — so every round's Job and
// every replacement Pod of the scenario reuse the one accepted artifact map.
// The UID prefix follows the same lowercase, hyphen-stripped, 12-character
// rule as RunnerJobName, so the name is stable across SM replicas and
// restarts.
func RunnerConfigMapName(uid types.UID, scenarioID, attempt int) string {
	return fmt.Sprintf("simcfg-%s-s%d-a%d", uidPrefix(string(uid)), scenarioID, attempt)
}

// RunnerConfigMapLabels returns the reserved identity labels for one runner
// artifact ConfigMap: the project, experiment-UID, scenario-id, and
// translation-attempt labels. There is deliberately no runner-round label:
// the map's lifetime spans all rounds of the scenario, and the round belongs
// to the Job, not to the map.
func RunnerConfigMapLabels(project string, uid types.UID, scenarioID, attempt int) map[string]string {
	return map[string]string{
		LabelProject:            project,
		LabelExperimentUID:      string(uid),
		LabelScenarioID:         fmt.Sprintf("%d", scenarioID),
		LabelTranslationAttempt: fmt.Sprintf("%d", attempt),
	}
}

// VerifyRunnerConfigMap returns nil only when configMap is the accepted
// artifact map for the experiment's exact scenario/attempt: it lives in the
// experiment namespace under the deterministic name, carries the four
// reserved identity labels (canonical positive decimals for scenario id and
// attempt), carries the exact alpha4 controller owner reference, is
// immutable, and holds EXACTLY the accepted file data (no extra keys, no
// binary data, no missing keys). Any mismatch is an identity collision: the
// object must not be adopted, patched, or deleted by the caller.
func VerifyRunnerConfigMap(configMap *corev1.ConfigMap, exp *experimentalpha4.SimulationExperiment, scenarioID, attempt int, wantData map[string]string) error {
	if configMap == nil {
		return fmt.Errorf("configmap %s/%s is nil", exp.Namespace, RunnerConfigMapName(exp.UID, scenarioID, attempt))
	}
	name := RunnerConfigMapName(exp.UID, scenarioID, attempt)
	if configMap.Namespace != exp.Namespace {
		return fmt.Errorf("configmap %s/%s namespace mismatch; want %s", configMap.Namespace, configMap.Name, exp.Namespace)
	}
	if configMap.Name != name {
		return fmt.Errorf("configmap %s/%s name %q does not match the deterministic name %q", configMap.Namespace, configMap.Name, configMap.Name, name)
	}
	if err := configMapLabelsMatch(configMap, exp, scenarioID, attempt); err != nil {
		return err
	}
	if !hasControllerOwnerReferenceObject(configMap.OwnerReferences, exp) {
		return fmt.Errorf("configmap %s/%s missing exact alpha4 controller owner reference", configMap.Namespace, configMap.Name)
	}
	if configMap.Immutable == nil || !*configMap.Immutable {
		return fmt.Errorf("configmap %s/%s is not immutable; the accepted artifact map must be immutable", configMap.Namespace, configMap.Name)
	}
	if len(configMap.BinaryData) != 0 {
		return fmt.Errorf("configmap %s/%s carries unexpected binary data", configMap.Namespace, configMap.Name)
	}
	if !reflect.DeepEqual(configMap.Data, wantData) {
		return fmt.Errorf("configmap %s/%s data does not match the accepted artifact file data", configMap.Namespace, configMap.Name)
	}
	return nil
}

// configMapLabelsMatch checks the four reserved identity labels: project and
// experiment-UID verbatim, scenario-id and translation-attempt as canonical
// positive decimals equal to the requested identity.
func configMapLabelsMatch(configMap *corev1.ConfigMap, exp *experimentalpha4.SimulationExperiment, scenarioID, attempt int) error {
	labels := configMap.Labels
	if labels[LabelProject] != exp.Name {
		return fmt.Errorf("configmap %s/%s label %s = %q; want %q", configMap.Namespace, configMap.Name, LabelProject, labels[LabelProject], exp.Name)
	}
	if labels[LabelExperimentUID] != string(exp.UID) {
		return fmt.Errorf("configmap %s/%s label %s = %q; want %q", configMap.Namespace, configMap.Name, LabelExperimentUID, labels[LabelExperimentUID], string(exp.UID))
	}
	sid, ok := parsePositiveDecimal(labels[LabelScenarioID])
	if !ok || sid != scenarioID {
		return fmt.Errorf("configmap %s/%s label %s = %q; want canonical %d", configMap.Namespace, configMap.Name, LabelScenarioID, labels[LabelScenarioID], scenarioID)
	}
	att, ok := parsePositiveDecimal(labels[LabelTranslationAttempt])
	if !ok || att != attempt {
		return fmt.Errorf("configmap %s/%s label %s = %q; want canonical %d", configMap.Namespace, configMap.Name, LabelTranslationAttempt, labels[LabelTranslationAttempt], attempt)
	}
	return nil
}

// hasControllerOwnerReferenceObject reports whether the owner-reference list
// carries exactly the alpha4 controller owner reference for the experiment
// (the ObjectMeta form of the Job ownership check).
func hasControllerOwnerReferenceObject(refs []metav1.OwnerReference, exp *experimentalpha4.SimulationExperiment) bool {
	want := ownerReference(exp)
	for _, ref := range refs {
		if ref.APIVersion == want.APIVersion &&
			ref.Kind == want.Kind &&
			ref.Name == want.Name &&
			ref.UID == want.UID &&
			ref.Controller != nil && *ref.Controller == true &&
			ref.BlockOwnerDeletion != nil && *ref.BlockOwnerDeletion == false {
			return true
		}
	}
	return false
}

// runnerConfigMapListOptions returns the list options for runner artifact
// ConfigMaps belonging to the experiment: the experiment namespace plus the
// reserved project and experiment-UID labels. Label-based pre-filtering
// narrows the candidate set; full ownership verification is applied to each
// candidate by the delete helpers.
func runnerConfigMapListOptions(exp *experimentalpha4.SimulationExperiment) []client.ListOption {
	return []client.ListOption{
		client.InNamespace(exp.Namespace),
		client.MatchingLabels{LabelProject: exp.Name, LabelExperimentUID: string(exp.UID)},
	}
}

// ListRunnerConfigMaps returns the candidate runner artifact ConfigMaps
// matching the experiment's project and experiment-UID labels in its
// namespace. It performs no ownership verification; callers must verify each
// candidate before relying on it.
func ListRunnerConfigMaps(ctx context.Context, k8s client.Client, exp *experimentalpha4.SimulationExperiment) ([]corev1.ConfigMap, error) {
	list := &corev1.ConfigMapList{}
	if err := k8s.List(ctx, list, runnerConfigMapListOptions(exp)...); err != nil {
		return nil, fmt.Errorf("list runner configmaps for %s/%s: %w", exp.Namespace, exp.Name, err)
	}
	return list.Items, nil
}

// DeleteVerifiedRunnerConfigMaps lists candidate runner artifact ConfigMaps,
// verifies each against its encoded scenario/attempt identity, and deletes
// every verified map with foreground propagation. It returns the names of the
// maps it deleted (or began deleting) and an error if any candidate is an
// identity collision; a collision does not prevent deleting the verified maps
// in the same pass, but it fails the attempt so the caller retries on the
// fixed cadence. A missing candidate list is success. Maps created before a
// Job ever existed are deleted exactly like Job-backed maps: the map's
// lifetime is owned by the experiment, not by the first Job.
func DeleteVerifiedRunnerConfigMaps(ctx context.Context, k8s client.Client, exp *experimentalpha4.SimulationExperiment) ([]string, error) {
	candidates, err := ListRunnerConfigMaps(ctx, k8s, exp)
	if err != nil {
		return nil, err
	}
	var (
		deleted   []string
		collision error
	)
	for i := range candidates {
		cm := &candidates[i]
		if _, _, verr := configMapEncodedIdentity(cm, exp); verr != nil {
			// Record the first collision; keep deleting verified maps in this
			// pass so the attempt makes progress on owned work.
			if collision == nil {
				collision = fmt.Errorf("ownership collision: %w", verr)
			}
			continue
		}
		if derr := deleteConfigMapForeground(ctx, k8s, cm); derr != nil && !apierrors.IsNotFound(derr) {
			return deleted, fmt.Errorf("delete configmap %s/%s: %w", cm.Namespace, cm.Name, derr)
		}
		deleted = append(deleted, cm.Name)
	}
	return deleted, collision
}

// configMapEncodedIdentity decodes the scenario-id and translation-attempt
// labels of a candidate map and verifies the candidate against that identity
// (deterministic name, all labels, and the exact controller owner reference).
func configMapEncodedIdentity(cm *corev1.ConfigMap, exp *experimentalpha4.SimulationExperiment) (scenarioID, attempt int, err error) {
	if cm.Labels[LabelProject] != exp.Name || cm.Labels[LabelExperimentUID] != string(exp.UID) {
		return 0, 0, fmt.Errorf("configmap %s/%s is not labeled for this experiment", cm.Namespace, cm.Name)
	}
	sid, ok := parsePositiveDecimal(cm.Labels[LabelScenarioID])
	if !ok {
		return 0, 0, fmt.Errorf("configmap %s/%s label %s = %q; want canonical positive decimal", cm.Namespace, cm.Name, LabelScenarioID, cm.Labels[LabelScenarioID])
	}
	att, ok := parsePositiveDecimal(cm.Labels[LabelTranslationAttempt])
	if !ok {
		return 0, 0, fmt.Errorf("configmap %s/%s label %s = %q; want canonical positive decimal", cm.Namespace, cm.Name, LabelTranslationAttempt, cm.Labels[LabelTranslationAttempt])
	}
	if cm.Name != RunnerConfigMapName(exp.UID, sid, att) {
		return 0, 0, fmt.Errorf("configmap %s/%s name does not reproduce the deterministic name for s%d-a%d", cm.Namespace, cm.Name, sid, att)
	}
	if !hasControllerOwnerReferenceObject(cm.OwnerReferences, exp) {
		return 0, 0, fmt.Errorf("configmap %s/%s missing exact alpha4 controller owner reference", cm.Namespace, cm.Name)
	}
	return sid, att, nil
}

// deleteConfigMapForeground deletes a ConfigMap with foreground propagation.
// A NotFound result is success (the map is already absent).
func deleteConfigMapForeground(ctx context.Context, k8s client.Client, cm *corev1.ConfigMap) error {
	if err := k8s.Delete(ctx, cm, client.PropagationPolicy(metav1.DeletePropagationForeground)); err != nil {
		return err
	}
	return nil
}

// ConfirmRunnerConfigMapsAbsent reports whether every named ConfigMap is
// absent from the experiment namespace. A map still present (terminating or
// recreated) is not absent: the caller must keep retrying until the named
// read reports it gone.
func ConfirmRunnerConfigMapsAbsent(ctx context.Context, k8s client.Client, namespace string, names []string) error {
	for _, name := range names {
		cm := &corev1.ConfigMap{}
		if err := k8s.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, cm); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return fmt.Errorf("confirm configmap %s/%s absent: %w", namespace, name, err)
		}
		return fmt.Errorf("configmap %s/%s still present", namespace, name)
	}
	return nil
}

// ConfirmAllRunnerConfigMapsAbsent lists candidate runner artifact ConfigMaps
// and requires the set to be empty. It is part of the final verified absence
// check that catches a create that crossed gate closure or the first
// deletion pass.
func ConfirmAllRunnerConfigMapsAbsent(ctx context.Context, k8s client.Client, exp *experimentalpha4.SimulationExperiment) error {
	candidates, err := ListRunnerConfigMaps(ctx, k8s, exp)
	if err != nil {
		return err
	}
	if len(candidates) == 0 {
		return nil
	}
	present := make([]string, 0, len(candidates))
	for i := range candidates {
		present = append(present, candidates[i].Name)
	}
	return fmt.Errorf("runner configmaps still present for %s/%s: %v", exp.Namespace, exp.Name, present)
}
