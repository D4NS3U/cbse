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

//go:build e2e

// Package e2e — artifact-mode acceptance helpers (A4).
//
// This file carries the seams the artifact-mode acceptance specs in
// smoke_test.go share: the registry v2 distribution probe that proves
// published-image and no-scenario-image claims live, the EDS API driver
// extension for the explicit recipe artifact_mode, the parameterized
// Result/Detail DB query helpers, the accepted artifact ConfigMap
// identity verification, and the persisted configmap JSONB decoding and
// credential-free content checks. It runs only inside the live suite; the
// registry probe and the naming helpers additionally have targeted
// plain-Go tests (TestRegistryProbe*, TestArtifactConfigMapHelpers) that
// need no cluster.

package e2e

import (
	"bytes"
	"context"
	"crypto/md5" //nolint:gosec // md5 is the value-identity comparison digest, not a security primitive
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// ---- parameterized Result/Detail DB query helpers -------------------------
//
// The green-experiment helpers in smoke_test.go bind to CBSE_TEST_PROJECT;
// the artifact-mode experiment needs the same kubectl-exec pattern against
// its own per-experiment Result and Detail DB workloads, so the project is
// an explicit parameter.

// queryResultDatabaseFor executes a SQL query against the named project's
// Result DB (deployment/<project>-resultdb, dbname=result_db, user=smoke).
// It mirrors queryResultDatabase and returns a "query-error: ..." string on
// any failure so Eventually callers can keep polling.
func queryResultDatabaseFor(project, query string) string {
	return dbExecQuery(project+"-resultdb", "result_db", query)
}

// queryDetailDatabaseFor executes a SQL query against the named project's
// Scenario Detail DB (deployment/<project>-detaildb,
// dbname=simulation_db, user=smoke). It mirrors queryDetailDatabase.
func queryDetailDatabaseFor(project, query string) string {
	return dbExecQuery(project+"-detaildb", "simulation_db", query)
}

// dbExecQuery is the shared kubectl-exec psql execution behind the
// parameterized DB query helpers (the fixed smoke fixture user and password
// of the per-experiment databases, mirroring queryResultDatabase).
func dbExecQuery(workload, dbname, query string) string {
	kubectl := requiredEnv("KUBECTL")
	namespace := requiredEnv("CBSE_TEST_NAMESPACE")
	cmd := exec.Command(
		kubectl,
		"--kubeconfig", requiredEnv("KUBECONFIG"),
		"exec", "-n", namespace, "deployment/"+workload, "--",
		"sh", "-c", "PGPASSWORD=smoke psql -U smoke -d "+dbname+" -At -F '|' -c "+shQuote(query),
	)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "query-error: " + strings.TrimSpace(stdout.String()+stderr.String())
	}
	return strings.TrimSpace(stdout.String())
}

// ---- EDS API driver extension: the explicit recipe artifact_mode ----------

// edsAddRecipeWithMode posts POST /api/recipes and returns the EDS-assigned
// parameterset_id (>= 5). The artifactMode parameter is the explicit
// recipe artifact output mode ("image", "configmap", "both"); the empty
// string omits the field entirely (the legacy image default the green
// experiment's recipes exercise). An invalid value is a 400 from the EDS
// (an explicit null, a non-string, and an unknown string are never a
// default).
func edsAddRecipeWithMode(base string, arrivalRateID, serviceRateID, runDurationID, scenarioSeedID int, artifactMode string) int {
	payload := map[string]any{
		"arrival_rate_id":  arrivalRateID,
		"service_rate_id":  serviceRateID,
		"run_duration_id":  runDurationID,
		"scenario_seed_id": scenarioSeedID,
	}
	if artifactMode != "" {
		payload["artifact_mode"] = artifactMode
	}
	code, data := edsDo(base, http.MethodPost, "/api/recipes", payload)
	Expect(code).To(Equal(http.StatusOK),
		"POST /api/recipes (parameterset %d/%d/%d/%d, artifact_mode %q) refused (HTTP %d): %s",
		arrivalRateID, serviceRateID, runDurationID, scenarioSeedID, artifactMode, code, data)
	var out struct {
		ParametersetID int `json:"parameterset_id"`
	}
	Expect(json.Unmarshal(data, &out)).To(Succeed())
	Expect(out.ParametersetID).To(BeNumerically(">=", 5))
	return out.ParametersetID
}

// ---- accepted artifact ConfigMap identity (SM's per-translation runner map)

// artifactConfigMapName returns the deterministic runner artifact ConfigMap
// name SM materializes for the experiment's scenario/attempt:
// simcfg-<12-char-UID-prefix>-s<scenario-id>-a<attempt> (the same
// derivation lifecycle.RunnerConfigMapName applies; it is reproduced here
// so the live suite asserts the deterministic name independently of the
// production package).
func artifactConfigMapName(uid types.UID, scenarioID, attempt int) string {
	return "simcfg-" + artifactUIDPrefix(string(uid)) + "-s" + fmt.Sprintf("%d", scenarioID) + "-a" + fmt.Sprintf("%d", attempt)
}

// artifactUIDPrefix returns the first 12 lowercase alphanumeric characters
// of the experiment UID with hyphens removed (the canonical per-experiment
// prefix shared by the deterministic Job, ConfigMap, ServiceAccount, and
// runner image tag names).
func artifactUIDPrefix(uid string) string {
	stripped := strings.ToLower(strings.ReplaceAll(uid, "-", ""))
	if len(stripped) > 12 {
		stripped = stripped[:12]
	}
	return stripped
}

// artifactConfigMapKeyDiff reports the filenames present in exactly one of
// two filename sets: missing (in want, absent from got) and extra (in got,
// absent from want). Both results are sorted; an empty pair means the sets
// are exactly equal. The comparison is over filenames only and never
// inspects file contents: per-key value identity is the caller's
// persisted-versus-live digest comparison.
func artifactConfigMapKeyDiff(got, want []string) (missing, extra []string) {
	gotSet := make(map[string]bool, len(got))
	for _, key := range got {
		gotSet[key] = true
	}
	wantSet := make(map[string]bool, len(want))
	for _, key := range want {
		wantSet[key] = true
	}
	for key := range wantSet {
		if !gotSet[key] {
			missing = append(missing, key)
		}
	}
	for key := range gotSet {
		if !wantSet[key] {
			extra = append(extra, key)
		}
	}
	sort.Strings(missing)
	sort.Strings(extra)
	return missing, extra
}

// getArtifactConfigMap Gets the deterministic runner artifact ConfigMap for
// the experiment and verifies its full accepted identity: the deterministic
// name, immutability, the four reserved identity labels, the exact alpha4
// controller owner reference, no binary data, and the exact expected
// filename set (no missing file, no extra file). It never compares value
// contents: the per-key persisted-versus-live value identity is the
// caller's digest comparison against the accepted configmap data. It
// returns the live object so the caller can record the UID and content for
// the later-wave reuse assertions.
func getArtifactConfigMap(ctx context.Context, k8sClient client.Client, namespace, project string, uid types.UID, scenarioID, attempt int, wantKeys []string) *corev1.ConfigMap {
	cm := &corev1.ConfigMap{}
	Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: artifactConfigMapName(uid, scenarioID, attempt)}, cm)).To(Succeed(),
		"the accepted artifact ConfigMap simcfg-%s-s%d-a%d must exist in %s", artifactUIDPrefix(string(uid)), scenarioID, attempt, namespace)
	Expect(cm.Immutable).NotTo(BeNil(), "the accepted artifact ConfigMap must be immutable")
	Expect(*cm.Immutable).To(BeTrue(), "the accepted artifact ConfigMap must be immutable")
	Expect(cm.Namespace).To(Equal(namespace))
	Expect(cm.Labels).To(HaveKeyWithValue("experiment.cbse.terministic.de/project", project))
	Expect(cm.Labels).To(HaveKeyWithValue("experiment.cbse.terministic.de/experiment-uid", string(uid)))
	Expect(cm.Labels).To(HaveKeyWithValue("experiment.cbse.terministic.de/scenario-id", fmt.Sprintf("%d", scenarioID)))
	Expect(cm.Labels).To(HaveKeyWithValue("experiment.cbse.terministic.de/translation-attempt", fmt.Sprintf("%d", attempt)))
	Expect(cm.Labels).NotTo(HaveKey("experiment.cbse.terministic.de/runner-round"),
		"the map's lifetime spans all rounds of the scenario; the round belongs to the Job, not to the map")
	Expect(cm.BinaryData).To(BeEmpty(), "the accepted artifact ConfigMap must carry no binary data")
	owned := false
	for _, ref := range cm.OwnerReferences {
		if ref.APIVersion == "experiment.cbse.terministic.de/alpha4" &&
			ref.Kind == "SimulationExperiment" &&
			ref.Name == project &&
			ref.UID == uid &&
			ref.Controller != nil && *ref.Controller &&
			ref.BlockOwnerDeletion != nil && !*ref.BlockOwnerDeletion {
			owned = true
		}
	}
	Expect(owned).To(BeTrue(),
		"the accepted artifact ConfigMap must carry the exact alpha4 controller owner reference of %s", project)
	liveKeys := make([]string, 0, len(cm.Data))
	for key := range cm.Data {
		liveKeys = append(liveKeys, key)
	}
	sort.Strings(liveKeys)
	missing, extra := artifactConfigMapKeyDiff(liveKeys, wantKeys)
	Expect(missing).To(BeEmpty(),
		"the ConfigMap is missing accepted file(s) %v: the live filename set is %v", missing, liveKeys)
	Expect(extra).To(BeEmpty(),
		"the ConfigMap carries unexpected file(s) %v: the expected filename set is %v", extra, wantKeys)
	return cm
}

// artifactMapKeys returns the persisted configmap JSONB's key set as the
// canonical comma-joined string. The keys are validated safe filenames, so
// they are transport-safe in a single psql cell. The server-side order of
// string_agg follows the core DB's collation (byte order under C collation,
// locale order otherwise), so the order is normalized in Go via
// artifactMapKeysSorted and the exact-set comparison is collation-
// independent.
func artifactMapKeys(project string, scenarioID int) string {
	row := queryDatabase(fmt.Sprintf(
		"SELECT COALESCE(string_agg(k, ','), '') FROM (SELECT jsonb_object_keys(ss.configmap) AS k FROM scenario_status ss JOIN project p ON p.id=ss.project_id WHERE p.project_name='%s' AND ss.id=%d) t",
		project, scenarioID))
	Expect(row).NotTo(HavePrefix("query-error"))
	return artifactMapKeysSorted(row)
}

// artifactMapKeysSorted takes the persisted configmap key set as a
// comma-joined psql cell in any server-side order and returns the canonical
// byte-order (sort.Strings) joined form. An empty cell yields the empty
// string. Filenames are validated safe names (no commas), so the cell
// round-trips through split/join exactly.
func artifactMapKeysSorted(cell string) string {
	if cell == "" {
		return ""
	}
	keys := strings.Split(cell, ",")
	sort.Strings(keys)
	return strings.Join(keys, ",")
}

// artifactMapValueDigest returns the md5 of one persisted configmap JSONB
// value (the value-identity digest the ConfigMap comparison uses; a digest
// sidesteps any pipe or newline in the value text).
func artifactMapValueDigest(project string, scenarioID int, key string) string {
	row := queryDatabase(fmt.Sprintf(
		"SELECT md5(ss.configmap->>'%s') FROM scenario_status ss JOIN project p ON p.id=ss.project_id WHERE p.project_name='%s' AND ss.id=%d",
		key, project, scenarioID))
	Expect(row).NotTo(HavePrefix("query-error"))
	return row
}

// artifactMapValueAbsent reports whether every persisted configmap value is
// free of the named marker substring (the credential-boundary check: the
// Result DB host/user/password and registry material must not appear in any
// map value).
func artifactMapValueAbsent(project string, scenarioID int, marker string) bool {
	row := queryDatabase(fmt.Sprintf(
		"SELECT COUNT(*) FROM scenario_status ss JOIN project p ON p.id=ss.project_id, jsonb_each(ss.configmap) kv WHERE p.project_name='%s' AND ss.id=%d AND kv.value::text LIKE '%%%s%%'",
		project, scenarioID, marker))
	Expect(row).NotTo(HavePrefix("query-error"))
	Expect(row).NotTo(BeEmpty())
	return row == "0"
}

// artifactMapHasKey reports whether the persisted configmap JSONB carries
// the exact key (the resultdb.json absence check: the connection material
// is never a map file in any mode).
func artifactMapHasKey(project string, scenarioID int, key string) bool {
	row := queryDatabase(fmt.Sprintf(
		"SELECT COUNT(*) FROM scenario_status ss JOIN project p ON p.id=ss.project_id WHERE p.project_name='%s' AND ss.id=%d AND ss.configmap ? '%s'",
		project, scenarioID, key))
	Expect(row).NotTo(HavePrefix("query-error"))
	return row == "1"
}

// artifactScenarioRow reads one artifact-experiment scenario's accepted
// outcome row from the shared Core DB: the scenario id, the persisted
// recipe artifact mode, the accepted container image, and whether the
// configmap JSONB is SQL NULL. ok=false means the row is not (yet) present.
func artifactScenarioRow(project string, priority int) (scenarioID int, mode, image string, configMapNULL, ok bool) {
	row := queryDatabase(fmt.Sprintf(
		"SELECT ss.id, COALESCE(ss.recipe_info->>'artifact_mode', ''), COALESCE(ss.container_image, ''), (ss.configmap IS NULL) FROM scenario_status ss JOIN project p ON p.id=ss.project_id WHERE p.project_name='%s' AND ss.priority=%d ORDER BY ss.id LIMIT 1",
		project, priority))
	if row == "" || strings.HasPrefix(row, "query-error") {
		return 0, "", "", false, false
	}
	parts := strings.SplitN(row, "|", 4)
	if len(parts) != 4 {
		return 0, "", "", false, false
	}
	_, err := fmt.Sscanf(parts[0], "%d", &scenarioID)
	if err != nil {
		return 0, "", "", false, false
	}
	return scenarioID, parts[1], parts[2], parts[3] == "t", true
}

// runnerJobName returns the deterministic runner Job name for the
// experiment's scenario/attempt/round (simrun-<uid-prefix>-s<id>-a<attempt>
// [-r<round>]).
func runnerJobName(uid types.UID, scenarioID, attempt, round int) string {
	name := fmt.Sprintf("simrun-%s-s%d-a%d", artifactUIDPrefix(string(uid)), scenarioID, attempt)
	if round > 1 {
		name += fmt.Sprintf("-r%d", round)
	}
	return name
}

// runnerJobByName returns the deterministic runner Job for the experiment's
// scenario/attempt/round (simrun-<uid-prefix>-s<id>-a<attempt>[-r<round>]).
func runnerJobByName(ctx context.Context, k8sClient client.Client, namespace string, uid types.UID, scenarioID, attempt, round int) *batchv1.Job {
	job := &batchv1.Job{}
	Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: runnerJobName(uid, scenarioID, attempt, round)}, job)).To(Succeed(),
		"the deterministic runner Job %s must exist", runnerJobName(uid, scenarioID, attempt, round))
	return job
}

// runnerJobsForScenario lists every runner Job of the scenario (all rounds)
// by the reserved scenario-id and project labels.
func runnerJobsForScenario(ctx context.Context, k8sClient client.Client, namespace, project, scenarioID string) []batchv1.Job {
	jobs := &batchv1.JobList{}
	Expect(k8sClient.List(ctx, jobs,
		client.InNamespace(namespace),
		client.MatchingLabels{
			"experiment.cbse.terministic.de/project":     project,
			"experiment.cbse.terministic.de/scenario-id": scenarioID,
		})).To(Succeed())
	return jobs.Items
}

// runnerContainer returns the single regular runner container of the Job's
// Pod template, failing the caller's spec on a missing or duplicate runner.
func runnerContainer(job *batchv1.Job) corev1.Container {
	count := 0
	var runner corev1.Container
	for i := range job.Spec.Template.Spec.Containers {
		if job.Spec.Template.Spec.Containers[i].Name == "runner" {
			count++
			runner = job.Spec.Template.Spec.Containers[i]
		}
	}
	if count != 1 {
		Fail(fmt.Sprintf("the runner Job template must carry exactly one runner container, found %d", count))
	}
	return runner
}

// verifyNonRootRunnerPod asserts the SM non-root, least-privilege Pod
// contract on the effective Job's Pod template (the contract every
// file-bearing and image-only runner Pod must carry in every mode).
func verifyNonRootRunnerPod(job *batchv1.Job, uidPrefix string) {
	spec := job.Spec.Template.Spec
	Expect(spec.ServiceAccountName).To(Equal("simrunner-"+uidPrefix),
		"the runner Pod must use the deterministic runner ServiceAccount")
	Expect(spec.AutomountServiceAccountToken).NotTo(BeNil())
	Expect(*spec.AutomountServiceAccountToken).To(BeFalse(),
		"the runner Pod must not automount a ServiceAccount token")
	Expect(spec.RestartPolicy).To(Equal(corev1.RestartPolicyNever))
	Expect(spec.SecurityContext).NotTo(BeNil())
	Expect(spec.SecurityContext.SeccompProfile).NotTo(BeNil())
	Expect(spec.SecurityContext.SeccompProfile.Type).To(Equal(corev1.SeccompProfileTypeRuntimeDefault))
	foundRequiredPull := false
	for _, ref := range spec.ImagePullSecrets {
		if ref.Name == "cbse-registry-auth" {
			foundRequiredPull = true
		}
	}
	Expect(foundRequiredPull).To(BeTrue(),
		"the runner Pod must carry the required registry image-pull Secret")
	runner := runnerContainer(job)
	Expect(runner.SecurityContext).NotTo(BeNil(), "the runner container must carry a security context")
	Expect(runner.SecurityContext.RunAsNonRoot).NotTo(BeNil())
	Expect(*runner.SecurityContext.RunAsNonRoot).To(BeTrue(), "the runner container must be non-root")
	Expect(runner.SecurityContext.AllowPrivilegeEscalation).NotTo(BeNil())
	Expect(*runner.SecurityContext.AllowPrivilegeEscalation).To(BeFalse(), "the runner container must not allow privilege escalation")
	Expect(runner.SecurityContext.Capabilities).NotTo(BeNil())
	Expect(runner.SecurityContext.Capabilities.Drop).To(ContainElement(corev1.Capability("ALL")))
}

// verifyFileBearingMounts asserts the reserved artifact volume/mount
// contract on the effective Job's Pod template: the two reserved volumes
// (the accepted artifact ConfigMap and the experiment Result DB connection
// Secret) exist and source the exact objects, and the runner container
// mounts both read-only at the two reserved paths.
func verifyFileBearingMounts(job *batchv1.Job, configMapName, resultdbSecretName string) {
	spec := job.Spec.Template.Spec
	var cmVolume, sctVolume *corev1.Volume
	for i := range spec.Volumes {
		v := &spec.Volumes[i]
		switch v.Name {
		case "cbse-runner-config":
			cmVolume = v
		case "resultdb-connection":
			sctVolume = v
		}
	}
	Expect(cmVolume).NotTo(BeNil(), "the reserved artifact ConfigMap volume cbse-runner-config must exist")
	if cmVolume != nil && cmVolume.ConfigMap != nil {
		Expect(cmVolume.ConfigMap.Name).To(Equal(configMapName),
			"the artifact volume must reference the accepted artifact ConfigMap")
	}
	Expect(sctVolume).NotTo(BeNil(), "the reserved Result DB connection Secret volume resultdb-connection must exist")
	if sctVolume != nil && sctVolume.Secret != nil {
		Expect(sctVolume.Secret.SecretName).To(Equal(resultdbSecretName),
			"the Result DB volume must reference the experiment's Result DB connection Secret")
	}
	runner := runnerContainer(job)
	var configMount, resultMount *corev1.VolumeMount
	for i := range runner.VolumeMounts {
		m := &runner.VolumeMounts[i]
		switch m.MountPath {
		case "/opt/cbse/config":
			configMount = m
		case "/resultdb-connection":
			resultMount = m
		}
	}
	Expect(configMount).NotTo(BeNil(), "the runner must mount the artifact ConfigMap at /opt/cbse/config")
	if configMount != nil {
		Expect(configMount.ReadOnly).To(BeTrue(), "the artifact ConfigMap mount must be read-only")
		Expect(configMount.Name).To(Equal("cbse-runner-config"))
	}
	Expect(resultMount).NotTo(BeNil(), "the runner must mount the Result DB connection Secret at /resultdb-connection")
	if resultMount != nil {
		Expect(resultMount.ReadOnly).To(BeTrue(), "the Result DB connection mount must be read-only")
		Expect(resultMount.Name).To(Equal("resultdb-connection"))
	}
}

// decodeConfigMapJSONB decodes one persisted configmap JSONB value (the
// psql canonical JSON rendering) into a flat filename-to-text map.
func decodeConfigMapJSONB(text string) map[string]string {
	var data map[string]string
	Expect(json.Unmarshal([]byte(text), &data)).To(Succeed(),
		"the persisted configmap JSONB must decode into a flat string map")
	return data
}

// ---- registry v2 distribution probe (the published/no-image proof) --------

// registryProbe is the live registry v2 distribution API seam the
// artifact-mode acceptance specs use to prove the image claims: the
// accepted digest of the image-bearing scenarios is published in the
// authorized runner repository (manifest fetch by digest, and tag-to-digest
// identity for the deterministic push tag), and the map-only scenario's
// deterministic tag is absent (no scenario image was built or pushed). It
// authenticates with the basic credentials for the repository authority
// from the protected Docker config JSON (CBSE_REGISTRY_AUTH_FILE); the
// credentials never leave the process and never appear in an assertion or
// artifact.
type registryProbe struct {
	base     string // https://<authority> (override for tests)
	repoPath string // the repository path below the authority (no host)
	username string
	password string
	client   *http.Client
}

// newRegistryProbe resolves the authority and repository path from the
// runner repository reference and loads the basic credentials for that
// authority from the protected Docker config JSON file.
func newRegistryProbe(repository, authFile string) (*registryProbe, error) {
	authority, repoPath, ok := strings.Cut(repository, "/")
	if !ok || repoPath == "" {
		return nil, fmt.Errorf("repository %q has no registry authority", repository)
	}
	if strings.TrimSpace(authFile) == "" {
		return nil, fmt.Errorf("registry auth file is not set")
	}
	data, err := os.ReadFile(authFile)
	if err != nil {
		return nil, fmt.Errorf("read registry auth file: %w", err)
	}
	var cfg struct {
		Auths map[string]struct {
			Auth     string `json:"auth"`
			Username string `json:"username"`
			Password string `json:"password"`
		} `json:"auths"`
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("parse registry auth file: %w", err)
	}
	entry, ok := cfg.Auths[authority]
	if !ok {
		entry, ok = cfg.Auths[authority+":443"]
	}
	if !ok {
		return nil, fmt.Errorf("registry auth file has no entry for authority %q", authority)
	}
	var username, password string
	if entry.Auth != "" {
		decoded, err := base64.StdEncoding.DecodeString(entry.Auth)
		if err != nil {
			return nil, fmt.Errorf("registry auth base64: %w", err)
		}
		username, password, ok = strings.Cut(string(decoded), ":")
		if !ok {
			return nil, fmt.Errorf("registry auth payload has no user:password form")
		}
	} else {
		username, password = entry.Username, entry.Password
	}
	if username == "" && password == "" {
		return nil, fmt.Errorf("registry auth entry for %q carries no basic credentials", authority)
	}
	return &registryProbe{
		base:     "https://" + authority,
		repoPath: repoPath,
		username: username,
		password: password,
		client:   &http.Client{Timeout: 30 * time.Second},
	}, nil
}

// manifestDigest fetches the manifest at the reference (tag or digest) and
// returns the registry's Docker-Content-Digest. It reports absent=true when
// the registry answers 404 (the tag was never pushed, or the repository is
// absent), and an error for authentication failures and transport errors.
func (p *registryProbe) manifestDigest(reference string) (digest string, absent bool, err error) {
	url := p.base + "/v2/" + p.repoPath + "/manifests/" + reference
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return "", false, err
	}
	req.SetBasicAuth(p.username, p.password)
	req.Header.Set("Accept", strings.Join([]string{
		"application/vnd.oci.image.manifest.v1+json",
		"application/vnd.oci.image.index.v1+json",
		"application/vnd.docker.distribution.manifest.v2+json",
		"application/vnd.docker.distribution.manifest.list.v2+json",
	}, ", "))
	resp, err := p.client.Do(req)
	if err != nil {
		return "", false, fmt.Errorf("manifest fetch %s: %w", reference, err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<20))
	switch resp.StatusCode {
	case http.StatusOK:
		digest := resp.Header.Get("Docker-Content-Digest")
		if digest == "" {
			return "", false, fmt.Errorf("manifest %s returned no Docker-Content-Digest", reference)
		}
		return digest, false, nil
	case http.StatusNotFound:
		return "", true, nil
	case http.StatusUnauthorized, http.StatusForbidden:
		return "", false, fmt.Errorf("manifest fetch %s: registry answered HTTP %d (credentials for the authority are invalid or missing)", reference, resp.StatusCode)
	default:
		return "", false, fmt.Errorf("manifest fetch %s: registry answered HTTP %d", reference, resp.StatusCode)
	}
}

// ---- targeted plain-Go tests (no cluster) ---------------------------------

// TestRegistryProbeManifest pins the registry v2 probe against a stub
// distribution endpoint: a 200 manifest returns the Docker-Content-Digest,
// a 404 reports absent, a 401 errors, and every request carries the basic
// credentials and the manifest Accept header. It runs targeted as
// `go test -tags=e2e -run TestRegistryProbeManifest`.
func TestRegistryProbeManifest(t *testing.T) {
	var gotAuth, gotAccept, gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth, gotAccept, gotPath = r.Header.Get("Authorization"), r.Header.Get("Accept"), r.URL.Path
		switch r.URL.Path {
		case "/v2/team/runner/manifests/missing":
			http.NotFound(w, r)
			return
		case "/v2/team/runner/manifests/locked":
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Docker-Content-Digest", "sha256:aaaabbbbccccddddeeeeffff0000111122223333444455556666777788889999")
		_, _ = w.Write([]byte(`{"schemaVersion":2}`))
	}))
	defer srv.Close()

	probe := &registryProbe{
		base:     srv.URL,
		repoPath: "team/runner",
		username: "user",
		password: "pass",
		client:   srv.Client(),
	}
	digest, absent, err := probe.manifestDigest("runner-x123-s1-a1")
	if err != nil {
		t.Fatalf("manifest fetch: %v", err)
	}
	if absent {
		t.Fatal("a 200 manifest must not report absent")
	}
	if digest != "sha256:aaaabbbbccccddddeeeeffff0000111122223333444455556666777788889999" {
		t.Fatalf("digest = %q, want the Docker-Content-Digest header", digest)
	}
	wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("user:pass"))
	if gotAuth != wantAuth {
		t.Fatalf("Authorization = %q, want %q", gotAuth, wantAuth)
	}
	if !strings.Contains(gotAccept, "application/vnd.oci.image.manifest.v1+json") {
		t.Fatalf("Accept = %q, want the OCI manifest media type", gotAccept)
	}
	if gotPath != "/v2/team/runner/manifests/runner-x123-s1-a1" {
		t.Fatalf("path = %q, want the v2 manifest path", gotPath)
	}

	_, absent, err = probe.manifestDigest("missing")
	if err != nil {
		t.Fatalf("404 fetch: %v", err)
	}
	if !absent {
		t.Fatal("a 404 manifest must report absent")
	}
	if _, _, err := probe.manifestDigest("locked"); err == nil {
		t.Fatal("a 401 must error")
	}
}

// TestRegistryProbeCredentials pins the protected Docker config parsing:
// the basic auths (base64 user:password and username/password forms) are
// resolved for the exact authority, and a missing authority or missing
// credentials is an error (never a silent anonymous probe). It runs
// targeted as `go test -tags=e2e -run TestRegistryProbeCredentials`.
func TestRegistryProbeCredentials(t *testing.T) {
	writeAuth := func(t *testing.T, body string) string {
		t.Helper()
		path := t.TempDir() + "/config.json"
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	basic := base64.StdEncoding.EncodeToString([]byte("alice:bob"))

	file := writeAuth(t, fmt.Sprintf(
		`{"auths":{"registry.example":{"auth":%q}}}`, basic))
	probe, err := newRegistryProbe("registry.example/team/runner", file)
	if err != nil {
		t.Fatalf("base64 auth: %v", err)
	}
	if probe.username != "alice" || probe.password != "bob" {
		t.Fatalf("credentials = %q/%q, want alice/bob", probe.username, probe.password)
	}
	if probe.repoPath != "team/runner" {
		t.Fatalf("repoPath = %q, want team/runner", probe.repoPath)
	}

	file = writeAuth(t, `{"auths":{"registry.example":{"username":"carol","password":"dave"}}}`)
	probe, err = newRegistryProbe("registry.example/team/runner", file)
	if err != nil {
		t.Fatalf("username/password auth: %v", err)
	}
	if probe.username != "carol" || probe.password != "dave" {
		t.Fatalf("credentials = %q/%q, want carol/dave", probe.username, probe.password)
	}

	if _, err := newRegistryProbe("other.example/team/runner", file); err == nil {
		t.Fatal("a missing authority entry must fail (no silent anonymous probe)")
	}
	if _, err := newRegistryProbe("registry.example/team/runner", ""); err == nil {
		t.Fatal("an unset auth file must fail")
	}
}

// TestArtifactConfigMapHelpers pins the deterministic naming: the simcfg
// ConfigMap name form, the UID-prefix rule, the runner Job name forms, and
// the persisted-configmap JSONB decode. It runs targeted as
// `go test -tags=e2e -run TestArtifactConfigMapHelpers`.
func TestArtifactConfigMapHelpers(t *testing.T) {
	RegisterFailHandler(func(message string, callerSkip ...int) {
		t.Helper()
		t.Error(message)
	})
	uid := types.UID("ABCD-ef01-2345-6789-abcdef012345")
	if got := artifactUIDPrefix(string(uid)); got != "abcdef012345" {
		t.Fatalf("uid prefix = %q, want abcdef012345", got)
	}
	if got := artifactConfigMapName(uid, 7, 2); got != "simcfg-abcdef012345-s7-a2" {
		t.Fatalf("configmap name = %q, want simcfg-abcdef012345-s7-a2", got)
	}
	// The deterministic runner Job name forms (round 1 keeps the plain
	// form; later rounds add the -r<round> suffix).
	if got := runnerJobName(uid, 7, 1, 1); got != "simrun-abcdef012345-s7-a1" {
		t.Fatalf("round-1 job name = %q, want simrun-abcdef012345-s7-a1", got)
	}
	if got := runnerJobName(uid, 7, 1, 2); got != "simrun-abcdef012345-s7-a1-r2" {
		t.Fatalf("round-2 job name = %q, want simrun-abcdef012345-s7-a1-r2", got)
	}
	decoded := decodeConfigMapJSONB(`{"b":"2","a":"1"}`)
	if len(decoded) != 2 || decoded["a"] != "1" || decoded["b"] != "2" {
		t.Fatalf("decode = %v, want the flat map", decoded)
	}
}

// TestArtifactConfigMapKeyDiff pins the exact-filename-set semantics of the
// shared ConfigMap identity assertion: missing, extra, and matching files
// are reported over filenames only, in sorted order, independent of value
// contents. The A4 runner-start diagnostic gate receipt
// (a4-runnerstart-diag-r1) showed the former placeholder-value form of the
// assertion (values compared against empty placeholders) failing on a
// correctly populated ConfigMap; this regression keeps a value-coupled
// comparison from returning. It runs targeted as
// `go test -tags=e2e -run TestArtifactConfigMapKeyDiff`.
func TestArtifactConfigMapKeyDiff(t *testing.T) {
	cases := []struct {
		name        string
		got, want   []string
		wantMissing []string
		wantExtra   []string
	}{
		{
			name: "identical set in different order is an exact match",
			got:  []string{"main.py", "scenario.json", "model.py"},
			want: []string{"model.py", "main.py", "scenario.json"},
		},
		{
			name:        "a missing accepted file is reported missing",
			got:         []string{"main.py", "model.py"},
			want:        []string{"main.py", "model.py", "scenario.json"},
			wantMissing: []string{"scenario.json"},
		},
		{
			name:      "an unexpected live file is reported extra",
			got:       []string{"main.py", "model.py", "stray.py"},
			want:      []string{"main.py", "model.py"},
			wantExtra: []string{"stray.py"},
		},
		{
			name:        "missing and extra files are reported independently",
			got:         []string{"main.py", "stray.py"},
			want:        []string{"main.py", "model.py"},
			wantMissing: []string{"model.py"},
			wantExtra:   []string{"stray.py"},
		},
		{
			name: "two empty sets match",
			got:  nil,
			want: nil,
		},
		{
			name:        "an empty live set reports every accepted file missing",
			got:         nil,
			want:        []string{"scenario.json"},
			wantMissing: []string{"scenario.json"},
		},
		{
			name:      "an empty expected set reports every live file extra",
			got:       []string{"scenario.json"},
			want:      nil,
			wantExtra: []string{"scenario.json"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			missing, extra := artifactConfigMapKeyDiff(tc.got, tc.want)
			if len(missing) != len(tc.wantMissing) {
				t.Fatalf("missing = %v, want %v", missing, tc.wantMissing)
			}
			for i := range tc.wantMissing {
				if missing[i] != tc.wantMissing[i] {
					t.Fatalf("missing = %v, want %v", missing, tc.wantMissing)
				}
			}
			if len(extra) != len(tc.wantExtra) {
				t.Fatalf("extra = %v, want %v", extra, tc.wantExtra)
			}
			for i := range tc.wantExtra {
				if extra[i] != tc.wantExtra[i] {
					t.Fatalf("extra = %v, want %v", extra, tc.wantExtra)
				}
			}
		})
	}
}

// TestArtifactMapKeysSorted pins the collation-independent canonical
// ordering of the persisted configmap key set: a byte-order cell and a
// locale-collation cell (resultdb.py before result.py — the order a
// punctuation-ignoring collation produces) normalize to the same canonical
// string, and a missing or an extra file still fails the exact-set
// comparison.
func TestArtifactMapKeysSorted(t *testing.T) {
	const want = "database_endpoint.py,main.py,model.py,result.py,resultdb.py,scenario.json"
	cases := []struct {
		name  string
		cell  string
		canon bool
	}{
		{"byte-order cell is the canonical form", want, true},
		{"locale-order cell (resultdb.py before result.py) normalizes to the same set",
			"database_endpoint.py,main.py,model.py,resultdb.py,result.py,scenario.json", true},
		{"an arbitrary server order normalizes to the same set",
			"scenario.json,resultdb.py,main.py,database_endpoint.py,model.py,result.py", true},
		{"a missing accepted file fails the exact-set comparison",
			"database_endpoint.py,main.py,model.py,resultdb.py,scenario.json", false},
		{"an unexpected extra file fails the exact-set comparison",
			"database_endpoint.py,extra.py,main.py,model.py,result.py,resultdb.py,scenario.json", false},
		{"an empty cell yields the empty canonical string", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := artifactMapKeysSorted(tc.cell)
			if tc.canon && got != want {
				t.Fatalf("got %q, want the canonical byte-order set %q", got, want)
			}
			if !tc.canon && got == want {
				t.Fatalf("got the canonical set %q, want a differing set", want)
			}
		})
	}
}

// valueDigest is the md5 comparison digest of a ConfigMap value (the
// value-identity comparison against the persisted configmap JSONB md5).
func valueDigest(data string) string {
	sum := md5.Sum([]byte(data)) //nolint:gosec // value-identity comparison only
	return fmt.Sprintf("%x", sum)
}

// edsArtifactLocalPort is the fixed deterministic local port the
// artifact-mode experiment's EDS Service binds (the Ordered container runs
// the specs sequentially and each defers its own port-forward kill, so the
// three fixed ports never collide).
const edsArtifactLocalPort = 18084

// artifactRegistryProbe returns the registry v2 probe for the artifact
// experiment's runner repository. It requires the protected Docker config
// (CBSE_REGISTRY_AUTH_FILE): the registry-side proof of the published and
// absent scenario images is mandatory for the artifact-mode acceptance.
func artifactRegistryProbe(repository string) *registryProbe {
	authFile := strings.TrimSpace(os.Getenv("CBSE_REGISTRY_AUTH_FILE"))
	Expect(authFile).NotTo(BeEmpty(),
		"CBSE_REGISTRY_AUTH_FILE must be set for the registry acceptance proof")
	probe, err := newRegistryProbe(repository, authFile)
	Expect(err).NotTo(HaveOccurred(), "the registry probe must resolve the credentials for the runner repository authority")
	return probe
}

// artifactScenarioJSON returns the persisted scenario.json map value (the
// exact generated scenario bytes as accepted by the Scenario Manager).
func artifactScenarioJSON(project string, scenarioID int) map[string]int {
	row := queryDatabase(fmt.Sprintf(
		"SELECT ss.configmap->>'scenario.json' FROM scenario_status ss JOIN project p ON p.id=ss.project_id WHERE p.project_name='%s' AND ss.id=%d",
		project, scenarioID))
	Expect(row).NotTo(HavePrefix("query-error"))
	Expect(row).NotTo(BeEmpty())
	var scenario map[string]int
	Expect(json.Unmarshal([]byte(row), &scenario)).To(Succeed())
	return scenario
}

// artifactMapValueDigests returns the persisted configmap JSONB's per-key md5
// digests (the value-identity evidence recorded for the later-wave reuse and
// drift checks).
func artifactMapValueDigests(project string, scenarioID int) map[string]string {
	keys := strings.Split(artifactMapKeys(project, scenarioID), ",")
	digests := make(map[string]string, len(keys))
	for _, key := range keys {
		if key == "" {
			continue
		}
		digests[key] = artifactMapValueDigest(project, scenarioID, key)
	}
	return digests
}

// verifyResultStreamProvenance waits for at least minRows physical attempt
// rows in the scenario's Result table and verifies every present row's
// scientific/provenance payload: the JSON replication_index equals the
// table column, the parameterset and the recipe's fixture parameters are
// exact, the root seed equals the canonical fixture root seed, the scenario
// seed equals the scenario's persisted seed, the derivation and RNG ids are
// exact, and the effective seed equals the independent Go calculation for
// the row's coordinates (same-index attempts derive the same seed). The
// full canonical 0..N-1 stream verification runs at the convergence spec
// with the final computed total.
func verifyResultStreamProvenance(project string, scenarioID int, parameterset, fixtureArrival, fixtureService, fixtureDuration string, scenarioSeed int64, minRows int) {
	table := fmt.Sprintf("scenario_%d_results", scenarioID)
	Eventually(func() int {
		row := queryResultDatabaseFor(project, "SELECT COUNT(*) FROM "+table)
		if row == "" || strings.HasPrefix(row, "query-error") {
			return 0
		}
		n, err := strconv.Atoi(row)
		if err != nil {
			return 0
		}
		return n
	}, 5*time.Minute, 2*time.Second).Should(BeNumerically(">=", minRows),
		"scenario %d: the Result table must hold at least %d attempt rows (the actual Pod completion persisted results)", scenarioID, minRows)

	rows := queryResultDatabaseFor(project, fmt.Sprintf(
		"SELECT replication_index, result->>'replication_index', result->>'parameterset_id', result->>'arrival_rate', result->>'service_rate', result->>'run_duration', result->>'root_seed', result->>'scenario_seed', result->>'seed_derivation', result->>'rng_algorithm', result->>'effective_seed', result->>'completed_customers', result->>'mean_wait_time' FROM %s ORDER BY replication_index ASC, id ASC",
		table))
	Expect(rows).NotTo(HavePrefix("query-error"))
	Expect(rows).NotTo(BeEmpty())
	lines := strings.Split(rows, "\n")
	seedByIndex := map[int64]uint64{}
	for _, line := range lines {
		cols := strings.Split(line, "|")
		Expect(cols).To(HaveLen(13), "scenario %d: result row missing expected fields: %q", scenarioID, line)
		columnIndex, err := strconv.ParseInt(cols[0], 10, 64)
		Expect(err).NotTo(HaveOccurred())
		Expect(cols[1]).To(Equal(cols[0]),
			"scenario %d: attempt JSON replication_index %q must equal the table column %q", scenarioID, cols[1], cols[0])
		Expect(cols[2]).To(Equal(parameterset),
			"scenario %d: parameterset_id mismatch: got %q want %q", scenarioID, cols[2], parameterset)
		Expect(cols[3]).To(Equal(fixtureArrival),
			"scenario %d: arrival_rate mismatch: got %q want %q", scenarioID, cols[3], fixtureArrival)
		Expect(cols[4]).To(Equal(fixtureService),
			"scenario %d: service_rate mismatch: got %q want %q", scenarioID, cols[4], fixtureService)
		Expect(cols[5]).To(Equal(fixtureDuration),
			"scenario %d: run_duration mismatch: got %q want %q", scenarioID, cols[5], fixtureDuration)
		Expect(cols[6]).To(Equal("123456789"),
			"scenario %d: result root_seed must equal the canonical fixture root seed; got %q", scenarioID, cols[6])
		Expect(cols[7]).To(Equal(strconv.FormatInt(scenarioSeed, 10)),
			"scenario %d: result scenario_seed must equal the scenario's persisted seed; got %q", scenarioID, cols[7])
		Expect(cols[8]).To(Equal("cbse-sha256-u63-v1"),
			"scenario %d: seed_derivation must be exact; got %q", scenarioID, cols[8])
		Expect(cols[9]).To(Equal("python-random-mt19937"),
			"scenario %d: rng_algorithm must be exact; got %q", scenarioID, cols[9])
		actualSeed, err := strconv.ParseUint(cols[10], 10, 64)
		Expect(err).NotTo(HaveOccurred())
		expectedSeed := expectedEffectiveSeed(123456789, scenarioSeed, columnIndex)
		Expect(actualSeed).To(Equal(expectedSeed),
			"scenario %d: effective_seed %d for index %d must equal the independent Go calculation %d", scenarioID, actualSeed, columnIndex, expectedSeed)
		if seen, ok := seedByIndex[columnIndex]; ok {
			Expect(seen).To(Equal(actualSeed),
				"scenario %d: same-index attempts must derive the same effective seed (index %d)", scenarioID, columnIndex)
		}
		seedByIndex[columnIndex] = actualSeed
		Expect(cols[11]).NotTo(BeEmpty(), "scenario %d: completed_customers must be present: %q", scenarioID, line)
		Expect(cols[12]).NotTo(BeEmpty(), "scenario %d: mean_wait_time must be present: %q", scenarioID, line)
	}
}

// bookkeepingByScenario returns the scenario's final cumulative computed
// total (number_of_computed_reps) by scenario id from the shared Core DB.
func bookkeepingByScenario(project string, scenarioID int) int {
	row := queryDatabase(fmt.Sprintf(
		"SELECT ss.number_of_computed_reps FROM scenario_status ss WHERE ss.id=%d", scenarioID))
	Expect(row).NotTo(HavePrefix("query-error"))
	n, err := strconv.Atoi(row)
	Expect(err).NotTo(HaveOccurred())
	return n
}
