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

// Package e2e is the CBSE full-stack smoke suite. It runs against a live
// cluster that smoke.sh has already provisioned (Experiment Operator, Scenario
// Manager, core DB, NATS/JetStream, and the alpha4 reference Translator; the
// reference EDS is provisioned per experiment by the operator) and verifies the end-to-end experiment lifecycle through
// Kubernetes resources and the three PostgreSQL databases (Core, Result, and
// Scenario Detail). The ordered specs cover owned-resource reconciliation,
// deterministic EDS intake, the full reference Translator build/run/publish
// chain, idempotent re-reconciliation, and garbage collection of owned
// resources and persisted rows.
package e2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	experimentalpha4 "github.com/D4NS3U/cbse/experiment-operator/api/alpha4"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// The "full-stack smoke" container is the ordered Ginkgo root for the suite.
// It shares one controller-runtime client and the smoke.sh-provisioned
// namespace across all specs, which run in declaration order: owned-resource
// reconciliation, deterministic intake, the reference end-to-end chain,
// idempotent re-reconciliation, and finally cleanup.
var _ = Describe("full-stack smoke", Ordered, func() {
	var (
		ctx       context.Context
		k8sClient client.Client
		namespace string
		project   string

		// D5 live reference PPS normalization exercise state: the re-arm
		// spec inserts the synthetic same-index attempts into the batch-2
		// loop scenario's attempt table while its second runner round is in
		// flight and records the pre-insert snapshot; the convergence spec
		// consumes it to verify the live normalization and that no stored
		// row was modified.
		syntheticScenarioID  int64
		syntheticMinID       int64
		syntheticSnapshot    []attemptRow
		syntheticDuplicateID int64
		syntheticConflictID  int64
	)

	BeforeAll(func() {
		ctx = context.Background()
		namespace = requiredEnv("CBSE_TEST_NAMESPACE")
		project = requiredEnv("CBSE_TEST_PROJECT")
		kubeconfig := requiredEnv("KUBECONFIG")

		config, err := clientcmd.BuildConfigFromFlags("", kubeconfig)
		Expect(err).NotTo(HaveOccurred())
		scheme := runtime.NewScheme()
		Expect(clientgoscheme.AddToScheme(scheme)).To(Succeed())
		Expect(experimentalpha4.AddToScheme(scheme)).To(Succeed())
		k8sClient, err = client.New(config, client.Options{Scheme: scheme})
		Expect(err).NotTo(HaveOccurred())
	})

	// Verifies the experiment reaches InProgress and that the operator
	// reconciled the complete owned resource set: the detaildb, resultdb,
	// translator, and eds Deployments carry owner references and the project
	// label, and their matching Services, DB credential Secrets, and
	// translator ConfigMap all exist. The InProgress message asserts the
	// full provisioned set (ruling R5: the EDS joins the readiness gate, so
	// "All components provisioned and ready" is true only with the EDS
	// Ready).
	It("reaches InProgress with the complete owned resource set", func() {
		key := types.NamespacedName{Namespace: namespace, Name: project}
		Eventually(func(g Gomega) string {
			experiment := &experimentalpha4.SimulationExperiment{}
			g.Expect(k8sClient.Get(ctx, key, experiment)).To(Succeed())
			g.Expect(experiment.Status.Phase).NotTo(Equal("Error"), experiment.Status.Message)
			return experiment.Status.Phase
		}, 4*time.Minute, 2*time.Second).Should(Equal("InProgress"))

		// The R5 gate's message: the EDS Deployment is Ready because it joins
		// the gate, so the InProgress message covers the full set.
		ready := &experimentalpha4.SimulationExperiment{}
		Expect(k8sClient.Get(ctx, key, ready)).To(Succeed())
		Expect(ready.Status.Message).To(Equal("All components provisioned and ready"))

		for _, suffix := range []string{"detaildb", "resultdb", "translator", "eds"} {
			deployment := &appsv1.Deployment{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: project + "-" + suffix}, deployment)).To(Succeed())
			Expect(deployment.OwnerReferences).NotTo(BeEmpty())
			Expect(deployment.Spec.Template.Labels).To(HaveKeyWithValue("experiment.cbse.terministic.de/project", project))
		}

		for _, suffix := range []string{"detaildb-svc", "resultdb-svc", "translator-svc", "eds-svc"} {
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: project + "-" + suffix}, &corev1.Service{})).To(Succeed())
		}
		for _, suffix := range []string{"detaildb-sct", "resultdb-sct"} {
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: project + "-" + suffix}, &corev1.Secret{})).To(Succeed())
		}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: project + "-translator-cfg"}, &corev1.ConfigMap{})).To(Succeed())
	})

	// Drives the reference EDS's JSON API (the non-interactive client mode,
	// ruling R1) through the first three flow actions: Design, Save
	// Experiment, and Start Experiment (batch 1). The design is fixed and
	// deterministic: two entries per parameter (the EDS assigns ids 5 and 6
	// in each entry table - the baseline ids 1-4 stay read-only), two
	// recipes (parameterset_ids 5 and 6), and two scenarios per batch across
	// two batches. Recipe 5 (arrival_rate 4, service_rate 8, run_duration
	// 100, scenario_seed 1005) carries the met-path scenarios (priority 1,
	// 40 reps - the met verdict lands single-wave); recipe 6 (arrival_rate
	// 5, service_rate 9, run_duration 120, scenario_seed 1006) carries the
	// loop-path scenarios (priority 2, 1 rep - deterministically not-met on
	// wave 1 via the degenerate n<2 rule, topped up by the PPS). No scenario
	// references the seeded baseline rows 1-4.
	It("designs, saves, and starts the experiment through the reference EDS API", func() {
		base, done := portForwardEDS(ctx, k8sClient, project, edsGreenLocalPort)
		defer done()

		// 1. Design: the two entries per parameter (ids 5 and 6 in every
		// entry table), then the two recipes (parameterset_ids 5 and 6).
		ids5, ids6 := map[string]int{}, map[string]int{}
		for _, pair := range []struct {
			parameter string
			value     int
		}{
			{"arrival_rate", 4}, {"service_rate", 8}, {"run_duration", 100}, {"scenario_seed", 1005},
		} {
			ids5[pair.parameter] = edsAddEntry(base, pair.parameter, pair.value)
			Expect(ids5[pair.parameter]).To(Equal(5), "the first %s entry must take id 5", pair.parameter)
		}
		for _, pair := range []struct {
			parameter string
			value     int
		}{
			{"arrival_rate", 5}, {"service_rate", 9}, {"run_duration", 120}, {"scenario_seed", 1006},
		} {
			ids6[pair.parameter] = edsAddEntry(base, pair.parameter, pair.value)
			Expect(ids6[pair.parameter]).To(Equal(6), "the second %s entry must take id 6", pair.parameter)
		}
		recipe5 := edsAddRecipe(base, ids5["arrival_rate"], ids5["service_rate"], ids5["run_duration"], ids5["scenario_seed"])
		Expect(recipe5).To(Equal(5))
		recipe6 := edsAddRecipe(base, ids6["arrival_rate"], ids6["service_rate"], ids6["run_duration"], ids6["scenario_seed"])
		Expect(recipe6).To(Equal(6))
		// The two batch-1 scenarios: the met-path and the loop-path shapes.
		edsAddScenario(base, 1, 40, 0.91, recipe5)
		edsAddScenario(base, 2, 1, 0.92, recipe6)

		// 2. Save Experiment: one transaction into the Detail DB (the eight
		// entries and the two recipe locator rows).
		savedEntries, savedRecipes := edsSave(base)
		Expect(savedEntries).To(Equal(8))
		Expect(savedRecipes).To(Equal(2))

		// 3. Assert the Detail DB: the entry rows (ids 5-6 in every table),
		// the recipes locator rows, the view's projection for the new ids,
		// and the baseline rows 1-4 still present (the read-only baseline
		// coexisting with the EDS rows).
		Expect(queryDetailDatabase("SELECT id, value FROM public.arrival_rate ORDER BY id")).To(Equal("1|2\n2|3\n3|4\n4|5\n5|4\n6|5"))
		Expect(queryDetailDatabase("SELECT id, value FROM public.service_rate ORDER BY id")).To(Equal("1|4\n2|5\n3|7\n4|8\n5|8\n6|9"))
		Expect(queryDetailDatabase("SELECT id, value FROM public.run_duration ORDER BY id")).To(Equal("1|100\n2|120\n3|150\n4|180\n5|100\n6|120"))
		Expect(queryDetailDatabase("SELECT id, value FROM public.scenario_seed ORDER BY id")).To(Equal("1|1001\n2|1002\n3|1003\n4|1004\n5|1005\n6|1006"))
		Expect(queryDetailDatabase("SELECT parameterset_id, arrival_rate_id, service_rate_id, run_duration_id, scenario_seed_id FROM public.recipes ORDER BY parameterset_id")).To(Equal("1|1|1|1|1\n2|2|2|2|2\n3|3|3|3|3\n4|4|4|4|4\n5|5|5|5|5\n6|6|6|6|6"))
		Expect(queryDetailDatabase("SELECT parameterset_id, arrival_rate, service_rate, run_duration, scenario_seed FROM public.simulation_parameters ORDER BY parameterset_id")).To(Equal("1|2|4|100|1001\n2|3|5|120|1002\n3|4|7|150|1003\n4|5|8|180|1004\n5|4|8|100|1005\n6|5|9|120|1006"))

		// 4. Start Experiment (batch 1): the pre-flight passes, the
		// availability handshake completes, and the two scenarios publish.
		batchID, published := edsStart(base)
		Expect(published).To(Equal(2), "batch 1 must publish exactly the two designed scenarios")
		Expect(batchID).NotTo(BeEmpty())

		// 5. Assert the Core DB intake: the project registered and the two
		// scenarios persisted with their design (priority, number_of_reps)
		// and the parameterset_id recipe_info the Translator resolves through
		// the view.
		Eventually(func() string {
			return queryDatabase(fmt.Sprintf(
				"SELECT COUNT(*) FROM project WHERE project_name='%s'",
				project,
			))
		}, 2*time.Minute, 2*time.Second).Should(Equal("1"))
		Eventually(func() string {
			return queryDatabase(fmt.Sprintf(
				"SELECT COUNT(*), COUNT(*) FILTER (WHERE ss.recipe_info ? 'parameterset_id') FROM scenario_status ss JOIN project p ON p.id=ss.project_id WHERE p.project_name='%s'",
				project,
			))
		}, 3*time.Minute, 2*time.Second).Should(Equal("2|2"))
		Eventually(func() string {
			return queryDatabase(fmt.Sprintf(
				"SELECT ss.priority, ss.number_of_reps FROM scenario_status ss JOIN project p ON p.id=ss.project_id WHERE p.project_name='%s' ORDER BY ss.priority, ss.id",
				project,
			))
		}, 3*time.Minute, 2*time.Second).Should(Equal("1|40\n2|1"))
	})

	// Verifies the API-driven EDS intake (the two Start actions across the
	// two batches) persisted exactly one project and four deterministic
	// scenario_status rows, each carrying the parameterset_id recipe_info
	// the reference Translator's Detail DB lookup resolves through the
	// view. The full Created -> PostProcessing chain is asserted by the
	// reference end-to-end spec below; this spec writes the persisted rows
	// to the artifact directory for triage.
	It("persists one project and the two batch-1 Created scenarios", func() {
		Eventually(func() string {
			return queryDatabase(fmt.Sprintf(
				"SELECT COUNT(*) FROM project WHERE project_name='%s'",
				project,
			))
		}, 2*time.Minute, 2*time.Second).Should(Equal("1"))

		if os.Getenv("CBSE_SELECTOR_ENABLED") == "1" {
			Eventually(func() string {
				return queryDatabase(fmt.Sprintf(
					"SELECT COUNT(*), COUNT(*) FILTER (WHERE ss.translation_attempts > 0 AND ss.container_image IS NOT NULL) FROM scenario_status ss JOIN project p ON p.id=ss.project_id WHERE p.project_name='%s'",
					project,
				))
			}, 4*time.Minute, 2*time.Second).Should(Equal("2|2"))
		} else {
			// The alpha4 Scenario Manager always runs the selection loop (there
			// is no SELECTOR_ENABLED disable), so scenarios advance past
			// Created toward Scheduled/StartingRunners/InProcessing/
			// PostProcessing. At this point in the ordered flow only batch 1 (the
			// two scenarios published by the design spec above) has been
			// ingested; this spec verifies EDS intake persisted the project
			// and its two batch-1 scenario_status rows with the
			// parameterset_id recipe_info the reference Translator's Detail DB
			// lookup expects; the full end-to-end chain (Created ->
			// PostProcessing + Result DB rows) is verified by the reference
			// end-to-end spec below.
			Eventually(func() string {
				return queryDatabase(fmt.Sprintf(
					"SELECT COUNT(*), COUNT(*) FILTER (WHERE ss.recipe_info ? 'parameterset_id') FROM scenario_status ss JOIN project p ON p.id=ss.project_id WHERE p.project_name='%s'",
					project,
				))
			}, 3*time.Minute, 2*time.Second).Should(Equal("2|2"))
		}

		writeDatabaseArtifact(queryDatabase(fmt.Sprintf(
			"SELECT ss.id, ss.state, ss.priority, ss.number_of_reps, ss.recipe_info->>'parameterset_id', ss.scenario_seed FROM scenario_status ss JOIN project p ON p.id=ss.project_id WHERE p.project_name='%s' ORDER BY ss.id",
			project,
		)))

		// The D1 seed-contract evidence: the single project row carries the
		// canonical fixture root seed, and every batch-1 scenario row carries
		// the scenario seed the EDS resolved from the saved Detail DB view
		// (recipe 5 -> scenario_seed 1005, recipe 6 -> scenario_seed 1006, in
		// scenario-id order).
		Eventually(func() string {
			return queryDatabase(fmt.Sprintf(
				"SELECT root_seed FROM project WHERE project_name='%s'",
				project,
			))
		}, 2*time.Minute, 2*time.Second).Should(Equal("123456789"),
			"project.root_seed must be the canonical fixture root seed")
		Eventually(func() string {
			return queryDatabase(fmt.Sprintf(
				"SELECT ss.scenario_seed FROM scenario_status ss JOIN project p ON p.id=ss.project_id WHERE p.project_name='%s' ORDER BY ss.id",
				project,
			))
		}, 2*time.Minute, 2*time.Second).Should(Equal("1005\n1006"),
			"batch-1 scenario seeds must be the EDS-published values in scenario order")
	})

	// Reference end-to-end smoke: the smoke path runs the real alpha4 reference
	// Translator (not a synthetic mock). With the alpha4 selection loop always
	// running (no SELECTOR_ENABLED disable), this spec drives one scenario
	// through the full chain: request consumption -> Detail DB parameter lookup
	// -> SimPy context generation from the digest-pinned runner base -> rootless
	// sidecar build -> authenticated registry push -> immutable digest
	// publication -> runner Job creation -> non-root model execution ->
	// PostgreSQL Result DB persistence -> scenario transition through
	// InProcessing to PostProcessing. This spec does NOT delete the experiment;
	// the cleanup spec owns deletion.
	It("drives one scenario through the full reference Translator chain to Finished and persists results", func() {
		// 1. Wait for the met-path scenario to reach the terminal Finished
		// state. The chain runs into the real PPS evaluation and the met
		// verdict lands the scenario in Finished; the full chain (Detail DB
		// lookup, rootless BuildKit build, authenticated push, runner Job,
		// SimPy run, Result DB insert) takes minutes.
		var doneScenarioID string
		var doneParametersetID string
		Eventually(func(g Gomega) bool {
			row := queryDatabase(fmt.Sprintf(
				"SELECT ss.id, ss.state, ss.recipe_info->>'parameterset_id' FROM scenario_status ss JOIN project p ON p.id=ss.project_id WHERE p.project_name='%s' AND ss.state='Finished' AND ss.priority = 1 ORDER BY ss.id LIMIT 1",
				project,
			))
			if row == "" || strings.HasPrefix(row, "query-error") {
				return false
			}
			parts := strings.SplitN(row, "|", 3)
			if len(parts) != 3 || parts[0] == "" {
				return false
			}
			doneScenarioID = parts[0]
			doneParametersetID = parts[2]
			g.Expect(doneScenarioID).NotTo(BeEmpty())
			g.Expect(doneParametersetID).NotTo(BeEmpty())
			return true
		}, 8*time.Minute, 5*time.Second).Should(BeTrue(),
			"no scenario reached PostProcessing within 8 minutes; chain stalled (inspect translator/buildkit/SM logs)")

		scenarioID := doneScenarioID
		parametersetID := doneParametersetID

		// 2. Assert a simrun-* runner Job exists and completed for this
		// scenario (batchv1 client, listed by the reserved project label).
		Eventually(func(g Gomega) *batchv1.Job {
			jobs := &batchv1.JobList{}
			g.Expect(k8sClient.List(ctx, jobs,
				client.InNamespace(namespace),
				client.MatchingLabels{"experiment.cbse.terministic.de/project": project},
			)).To(Succeed())
			for i := range jobs.Items {
				j := &jobs.Items[i]
				if strings.HasPrefix(j.Name, "simrun-") {
					scenarioLabel := j.Labels["experiment.cbse.terministic.de/scenario-id"]
					if scenarioLabel == scenarioID {
						return j
					}
				}
			}
			return nil
		}, 2*time.Minute, 2*time.Second).ShouldNot(BeNil(),
			"no simrun-* Job found for scenario %s", scenarioID)

		var completedJob *batchv1.Job
		Eventually(func(g Gomega) bool {
			jobs := &batchv1.JobList{}
			g.Expect(k8sClient.List(ctx, jobs,
				client.InNamespace(namespace),
				client.MatchingLabels{
					"experiment.cbse.terministic.de/project":     project,
					"experiment.cbse.terministic.de/scenario-id": scenarioID,
				},
			)).To(Succeed())
			for i := range jobs.Items {
				j := &jobs.Items[i]
				if strings.HasPrefix(j.Name, "simrun-") {
					completedJob = j
					for _, cond := range j.Status.Conditions {
						if cond.Type == batchv1.JobComplete && cond.Status == corev1.ConditionTrue {
							return true
						}
					}
				}
			}
			return false
		}, 4*time.Minute, 2*time.Second).Should(BeTrue(),
			"simrun Job for scenario %s did not complete", scenarioID)

		// 3. Assert the completed Job was indexed (parallelism == completions
		// == number_of_reps) and ran the generated runner image.
		numberOfReps := 0
		Eventually(func(g Gomega) {
			// number_of_reps is a fixed, positive value set at intake.
			row := queryDatabase(fmt.Sprintf(
				"SELECT ss.number_of_reps, ss.number_of_computed_reps FROM scenario_status ss JOIN project p ON p.id=ss.project_id WHERE p.project_name='%s' AND ss.id=%s",
				project, scenarioID,
			))
			g.Expect(row).NotTo(HavePrefix("query-error"))
			parts := strings.Split(row, "|")
			g.Expect(parts).To(HaveLen(2))
			nr, err := strconv.Atoi(parts[0])
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(nr).To(BeNumerically(">=", 2))
			numberOfReps = nr
		}, 2*time.Minute, 2*time.Second).Should(Succeed())
		Expect(completedJob.Spec.CompletionMode).NotTo(BeNil())
		Expect(*completedJob.Spec.CompletionMode).To(Equal(batchv1.IndexedCompletion))
		Expect(completedJob.Spec.Completions).NotTo(BeNil())
		Expect(int(*completedJob.Spec.Completions)).To(Equal(numberOfReps))
		Expect(completedJob.Spec.Parallelism).NotTo(BeNil())
		Expect(int(*completedJob.Spec.Parallelism)).To(Equal(numberOfReps))

		// The runner container image must be the digest-pinned generated
		// runner published to the configured runner repository (not a tag).
		// The repository is environment-provided by the smoke harness
		// (CBSE_RUNNER_REPOSITORY, no tracked default).
		Expect(completedJob.Spec.Template.Spec.Containers).NotTo(BeEmpty())
		runnerImage := completedJob.Spec.Template.Spec.Containers[0].Image
		Expect(runnerImage).To(HavePrefix(requiredEnv("CBSE_RUNNER_REPOSITORY")+"@sha256:"),
			"runner image must be a digest reference in the generated-runner repository; got %q", runnerImage)
		Expect(strings.Contains(runnerImage, ":")).To(BeTrue())

		// 4. number_of_computed_reps == number_of_reps in Core DB.
		Eventually(func(g Gomega) string {
			return queryDatabase(fmt.Sprintf(
				"SELECT ss.number_of_computed_reps FROM scenario_status ss JOIN project p ON p.id=ss.project_id WHERE p.project_name='%s' AND ss.id=%s",
				project, scenarioID,
			))
		}, 2*time.Minute, 2*time.Second).Should(Equal(strconv.Itoa(numberOfReps)),
			"number_of_computed_reps != number_of_reps (%d) for scenario %s", numberOfReps, scenarioID)

		// 5. Query the Detail DB (the simulation_parameters view) for the
		// recipe row the translator looked up: the e2e's API-created
		// parameterset (ids >= 5 - no assertion may depend on the seeded
		// baseline rows 1-4), so the result assertions below verify the
		// exact API-driven lookup parameters.
		detailRow := queryDetailDatabase(fmt.Sprintf(
			"SELECT arrival_rate, service_rate, run_duration, scenario_seed FROM public.simulation_parameters WHERE parameterset_id=%s",
			parametersetID,
		))
		Expect(detailRow).NotTo(HavePrefix("query-error"))
		Expect(detailRow).NotTo(BeEmpty())
		detailParts := strings.Split(detailRow, "|")
		Expect(detailParts).To(HaveLen(4))
		expectArrivalRate := detailParts[0]
		expectServiceRate := detailParts[1]
		expectRunDuration := detailParts[2]
		expectScenarioSeed := detailParts[3]

		// The Core DB seed evidence (the D1 seed contract): the driven
		// scenario's persisted scenario_seed equals the Detail DB view value
		// the EDS resolved and published, and the project row carries the
		// single canonical root seed from the experiment spec.
		Eventually(func() string {
			return queryDatabase(fmt.Sprintf(
				"SELECT ss.scenario_seed FROM scenario_status ss JOIN project p ON p.id=ss.project_id WHERE p.project_name='%s' AND ss.id=%s",
				project, scenarioID,
			))
		}, 2*time.Minute, 2*time.Second).Should(Equal(expectScenarioSeed),
			"scenario_status.scenario_seed must equal the Detail DB view value (%s) for scenario %s", expectScenarioSeed, scenarioID)
		Eventually(func() string {
			return queryDatabase(fmt.Sprintf(
				"SELECT root_seed FROM project WHERE project_name='%s'",
				project,
			))
		}, 2*time.Minute, 2*time.Second).Should(Equal("123456789"),
			"project.root_seed must be the canonical fixture root seed")

		// 6. Pin the canonical experiment root seed from the rendered CR
		// (the D5 independent derivation is anchored on this value) and the
		// persisted Core DB project snapshot's parity with it.
		cr := &experimentalpha4.SimulationExperiment{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: project}, cr)).To(Succeed())
		Expect(cr.Spec.Randomness.RootSeed).NotTo(BeNil(),
			"the rendered CR must carry spec.randomness.rootSeed")
		Expect(*cr.Spec.Randomness.RootSeed).To(BeNumerically("==", 123456789),
			"the rendered CR must pin the canonical fixture root seed")

		// 7. Result attempt table (the D4 append-only contract): the
		// physical row count is at least number_of_computed_reps because
		// retries may append duplicate same-index attempts, and the canonical
		// logical observations (the reference PPS normalization: the lowest-
		// id attempt per replication index) are exactly contiguous 0..N-1
		// with N = number_of_computed_reps.
		resultTable := fmt.Sprintf("scenario_%s_results", scenarioID)
		rowCountRaw := queryResultDatabase(fmt.Sprintf("SELECT COUNT(*) FROM %s", resultTable))
		Expect(rowCountRaw).NotTo(HavePrefix("query-error"))
		Expect(rowCountRaw).NotTo(BeEmpty())
		physicalRowCount, err := strconv.Atoi(rowCountRaw)
		Expect(err).NotTo(HaveOccurred())
		Expect(physicalRowCount).To(BeNumerically(">=", numberOfReps),
			"%s physical row count %d < number_of_computed_reps %d (append-only: retries may append duplicates, never fewer rows)", resultTable, physicalRowCount, numberOfReps)

		attemptRows, err := parseAttemptRows(queryResultDatabase(fmt.Sprintf(
			"SELECT id, replication_index, result FROM %s ORDER BY replication_index ASC, id ASC",
			resultTable,
		)))
		Expect(err).NotTo(HaveOccurred())
		Expect(attemptRows).To(HaveLen(physicalRowCount))
		canonical, conflicts := normalizeAttemptRows(attemptRows)
		Expect(conflicts).To(BeEmpty(),
			"the single-wave no-failure path must not produce conflicting same-index payloads; conflicts: %v", conflicts)
		Expect(canonical).To(HaveLen(numberOfReps),
			"canonical logical observations must equal number_of_computed_reps (%d)", numberOfReps)
		for i, row := range canonical {
			Expect(row.replicationIndex).To(BeNumerically("==", i),
				"canonical replication indices must be exactly contiguous 0..N-1; position %d carries index %d", i, row.replicationIndex)
		}

		// Every physical attempt carries the exact scientific/provenance
		// fields: the JSON replication_index equals the table column, the
		// root seed equals the CR pin and the Core DB project snapshot,
		// the scenario seed equals the Core DB scenario snapshot and the
		// Detail DB value, the derivation and RNG ids are exact, and the
		// effective seed equals the independent Go calculation for the
		// row's coordinates (seeds are deterministic per index, so a same-
		// index retry appends the identical payload).
		resultRows := queryResultDatabase(fmt.Sprintf(
			"SELECT replication_index, result->>'replication_index', result->>'parameterset_id', result->>'arrival_rate', result->>'service_rate', result->>'run_duration', result->>'root_seed', result->>'scenario_seed', result->>'seed_derivation', result->>'rng_algorithm', result->>'effective_seed', result->>'completed_customers', result->>'mean_wait_time' FROM %s ORDER BY replication_index ASC, id ASC",
			resultTable,
		))
		Expect(resultRows).NotTo(HavePrefix("query-error"))
		Expect(resultRows).NotTo(BeEmpty())
		rows := strings.Split(resultRows, "\n")
		Expect(rows).To(HaveLen(physicalRowCount))

		scenarioSeedValue, err := strconv.ParseInt(expectScenarioSeed, 10, 64)
		Expect(err).NotTo(HaveOccurred())
		seedByIndex := map[int64]uint64{}
		for _, row := range rows {
			cols := strings.Split(row, "|")
			Expect(cols).To(HaveLen(13), "result row missing expected fields: %q", row)
			columnIndex, err := strconv.ParseInt(cols[0], 10, 64)
			Expect(err).NotTo(HaveOccurred())
			Expect(cols[1]).To(Equal(cols[0]),
				"attempt JSON replication_index %q must equal the table column %q", cols[1], cols[0])
			Expect(cols[2]).To(Equal(parametersetID), "parameterset_id mismatch: got %q want %q", cols[2], parametersetID)
			Expect(cols[3]).To(Equal(expectArrivalRate), "arrival_rate mismatch: got %q want %q", cols[3], expectArrivalRate)
			Expect(cols[4]).To(Equal(expectServiceRate), "service_rate mismatch: got %q want %q", cols[4], expectServiceRate)
			Expect(cols[5]).To(Equal(expectRunDuration), "run_duration mismatch: got %q want %q", cols[5], expectRunDuration)
			Expect(cols[6]).To(Equal("123456789"),
				"result root_seed must equal the CR root seed and the Core DB project snapshot; got %q", cols[6])
			Expect(cols[7]).To(Equal(expectScenarioSeed),
				"result scenario_seed must equal the Core DB scenario snapshot and the Detail DB value; got %q", cols[7])
			Expect(cols[8]).To(Equal("cbse-sha256-u63-v1"), "seed_derivation must be exact; got %q", cols[8])
			Expect(cols[9]).To(Equal("python-random-mt19937"), "rng_algorithm must be exact; got %q", cols[9])
			Expect(cols[11]).NotTo(BeEmpty(), "completed_customers must be present: %q", row)
			Expect(cols[12]).NotTo(BeEmpty(), "mean_wait_time must be present: %q", row)
			actualSeed, err := strconv.ParseUint(cols[10], 10, 64)
			Expect(err).NotTo(HaveOccurred())
			expectedSeed := expectedEffectiveSeed(123456789, scenarioSeedValue, columnIndex)
			Expect(actualSeed).To(Equal(expectedSeed),
				"effective_seed %d for index %d must equal the independent Go calculation %d", actualSeed, columnIndex, expectedSeed)
			if seen, ok := seedByIndex[columnIndex]; ok {
				Expect(seen).To(Equal(actualSeed),
					"same-index attempts must derive the same effective seed (index %d)", columnIndex)
			}
			seedByIndex[columnIndex] = actualSeed
		}
		distinctSeeds := map[uint64]struct{}{}
		for index, seed := range seedByIndex {
			Expect(distinctSeeds).NotTo(HaveKey(seed),
				"effective seed %d (index %d) is not distinct across indices", seed, index)
			distinctSeeds[seed] = struct{}{}
		}
		Expect(distinctSeeds).To(HaveLen(len(seedByIndex)),
			"expected %d distinct effective seeds across the contiguous indices, got %d", len(seedByIndex), len(distinctSeeds))
	})

	// Re-arms the reference EDS API mid-run (D4: one Start = one handshake +
	// one batch publish, and the Scenario Manager accepts multiple batches
	// over time on the same InProgress experiment): two more scenarios with
	// the same met-path/loop-path shapes on the same recipes, the explicit
	// Save (the idempotent upsert of the already-saved entries and recipes),
	// and the second Start - the delta publish: only the not-yet-published
	// scenarios leave the EDS (an empty delta would be refused).
	It("re-arms the reference EDS API with the second scenario batch", func() {
		base, done := portForwardEDS(ctx, k8sClient, project, edsGreenLocalPort)
		defer done()

		// The two batch-2 scenarios: the same met-path and loop-path shapes,
		// bound to the same recipes (parameterset_ids 5 and 6).
		edsAddScenario(base, 1, 40, 0.93, 5)
		edsAddScenario(base, 2, 1, 0.94, 6)

		// Save (the design's entries and recipes are unchanged; the save is
		// the single-transaction idempotent upsert) and Start (the delta).
		savedEntries, savedRecipes := edsSave(base)
		Expect(savedEntries).To(Equal(8))
		Expect(savedRecipes).To(Equal(2))
		batchID, published := edsStart(base)
		Expect(published).To(Equal(2), "batch 2 must publish exactly the two new scenarios (the delta)")
		Expect(batchID).NotTo(BeEmpty())

		// The Core DB now carries all four scenarios across the two batches,
		// each with its design and the parameterset_id recipe_info.
		Eventually(func() string {
			return queryDatabase(fmt.Sprintf(
				"SELECT COUNT(*), COUNT(*) FILTER (WHERE ss.recipe_info ? 'parameterset_id') FROM scenario_status ss JOIN project p ON p.id=ss.project_id WHERE p.project_name='%s'",
				project,
			))
		}, 3*time.Minute, 2*time.Second).Should(Equal("4|4"))
		Eventually(func() string {
			return queryDatabase(fmt.Sprintf(
				"SELECT ss.priority, ss.number_of_reps FROM scenario_status ss JOIN project p ON p.id=ss.project_id WHERE p.project_name='%s' ORDER BY ss.priority, ss.id",
				project,
			))
		}, 3*time.Minute, 2*time.Second).Should(Equal("1|40\n1|40\n2|1\n2|1"))

		// D5 live reference PPS normalization exercise (harness-owned data,
		// cleaned by the run's existing lifecycle: the final experiment
		// deletion cascade removes the whole per-experiment Result DB). The
		// batch-2 loop scenario is the newest scenario, so here its second
		// runner round is the first in-flight round of any scenario that has
		// not yet been evaluated: inserting the synthetic same-index rows
		// now guarantees the scenario's next reference PPS evaluation
		// normalizes cumulative attempts that include them - the lowest-id
		// real attempt stays canonical, the identical synthetic duplicate is
		// excluded from the sample without a conflict, and the differing
		// synthetic row is rejected with the credential-free structured
		// diagnostic. The assertions on the live outcome run in the
		// convergence spec once the scenario is terminally verified.
		loop2IDRaw := queryDatabase(fmt.Sprintf(
			"SELECT ss.id FROM scenario_status ss JOIN project p ON p.id=ss.project_id WHERE p.project_name='%s' AND ss.priority=2 ORDER BY ss.id DESC LIMIT 1",
			project,
		))
		Expect(loop2IDRaw).NotTo(HavePrefix("query-error"))
		Expect(loop2IDRaw).NotTo(BeEmpty())
		loop2ID, err := strconv.ParseInt(loop2IDRaw, 10, 64)
		Expect(err).NotTo(HaveOccurred())

		Eventually(func() bool {
			row := queryDatabase(fmt.Sprintf(
				"SELECT ss.runner_round, ss.state FROM scenario_status ss WHERE ss.id=%d", loop2ID))
			parts := strings.SplitN(row, "|", 2)
			if len(parts) != 2 {
				return false
			}
			runnerRound, parseErr := strconv.Atoi(parts[0])
			if parseErr != nil {
				return false
			}
			return runnerRound >= 2 && parts[1] != "Finished"
		}, 5*time.Minute, 2*time.Second).Should(BeTrue(),
			"the batch-2 loop scenario did not enter its in-flight second runner round within 5 minutes")

		// The pre-insert snapshot: the full table state is preserved as
		// the reference for the later no-mutation checks. By the time the
		// second round is observed in flight, its runners may already have
		// written natural attempts, so the snapshot can carry mixed
		// indices; canonical payload selection for the synthetic inserts
		// therefore uses only the index-0 group. The round-1 attempt is
		// persisted before the second round is in flight (a round begins
		// only after the PPS evaluation of the completed round), so the
		// index-0 group must be nonempty; same-index retries (if any)
		// appended identical payloads (same coordinates derive the same
		// stream and model output), so the group holds one payload.
		syntheticSnapshot, err = parseAttemptRows(queryResultDatabase(fmt.Sprintf(
			"SELECT id, replication_index, result FROM scenario_%d_results ORDER BY replication_index ASC, id ASC",
			loop2ID,
		)))
		Expect(err).NotTo(HaveOccurred())
		index0Group := index0AttemptGroup(syntheticSnapshot)
		Expect(index0Group).NotTo(BeEmpty(),
			"the batch-2 loop scenario's round-1 attempt must be persisted before its second round is in flight")
		var minSnapshotRow attemptRow
		for i, row := range index0Group {
			if i == 0 || row.id < minSnapshotRow.id {
				minSnapshotRow = row
			}
		}
		for _, row := range index0Group {
			Expect(row.resultText).To(Equal(minSnapshotRow.resultText),
				"same-index retry attempts must carry the identical payload")
		}
		syntheticMinID = minSnapshotRow.id

		// The identical synthetic duplicate: the canonical row's JSONB
		// payload verbatim at index 0 (the harmless duplicate the reference
		// PPS must exclude from the sample without a conflict).
		syntheticDuplicateID, err = insertResultAttemptRow(
			fmt.Sprintf("scenario_%d_results", loop2ID), 0, minSnapshotRow.resultText)
		Expect(err).NotTo(HaveOccurred())

		// The differing synthetic row: the same payload except
		// mean_wait_time (the differing scientific field the reference PPS
		// must reject from the sample with the credential-free diagnostic).
		// Decoding with UseNumber keeps every other field's exact JSON
		// literal verbatim; only mean_wait_time is replaced.
		dec := json.NewDecoder(strings.NewReader(minSnapshotRow.resultText))
		dec.UseNumber()
		var record map[string]any
		Expect(dec.Decode(&record)).To(Succeed())
		_, hasMeanWait := record["mean_wait_time"]
		Expect(hasMeanWait).To(BeTrue(), "the canonical payload must carry mean_wait_time")
		record["mean_wait_time"] = json.Number("9999.5")
		conflictPayload, err := json.Marshal(record)
		Expect(err).NotTo(HaveOccurred())
		syntheticConflictID, err = insertResultAttemptRow(
			fmt.Sprintf("scenario_%d_results", loop2ID), 0, string(conflictPayload))
		Expect(err).NotTo(HaveOccurred())

		// The synthetic rows must enter the stream before the scenario's
		// final reference PPS evaluation: the scenario must still be in
		// flight here. (If the in-flight window was missed, the conflict
		// would never be observed and the failure would be opaque; name it
		// explicitly.)
		stateNow := queryDatabase(fmt.Sprintf(
			"SELECT ss.state FROM scenario_status ss WHERE ss.id=%d", loop2ID))
		Expect(stateNow).NotTo(Equal("Finished"),
			"the batch-2 loop scenario finalized before the synthetic inserts landed; the in-flight window was missed (harness timing - rerun)")

		syntheticScenarioID = loop2ID
	})

	// Convergence spec for the live smoke profile (ruling Q6: determinism
	// through fleet-size variation, never ε manipulation). The EDS batch is
	// two met-path scenarios (priority 1, number_of_reps 40) that are met on
	// the first wave, and two loop-path scenarios (priority 2,
	// number_of_reps 1) that are deterministically not-met via the
	// degenerate n<2 rule and each top themselves up naturally under the
	// real statistical policy. This spec pins the per-family bookkeeping of
	// that loop plus the round-Job identities: the met path stays
	// single-wave (runner_round 1, round_reps == number_of_reps == computed
	// == 40, byte-identical single-round Job name); the loop path shows the
	// natural top-up (runner_round >= 2 — never pinned equal, computed > 1)
	// with the final wave bounded by the experiment's -max-runners-per-round
	// 30 (rulings Q4/Q7: the per-round safety clamp made observable; 0
	// disables pacing). Each round is one runner Job, so exactly two Jobs
	// carry the runner-round "2" label — one per loop scenario, each with
	// the -r2 name suffix — and no met-path Job carries a round label above
	// "1". Wave counts are the estimator's output and stay unpinned beyond
	// the structural invariants.
	It("converges all four scenarios: met-path single-wave bookkeeping and loop-path natural top-up", func() {
		// computedRepsByScenario records each scenario's final cumulative
		// total from the bookkeeping rows below; the D5 result-stream
		// verification uses it as N (number_of_computed_reps).
		computedRepsByScenario := map[string]int{}

		// 1. Convergence gate: all four scenarios reach the terminal
		// Finished state. The chain spec above already proved one met-path
		// Finished; in the observed runs the loop-path scenarios converge
		// within minutes of the met-path scenarios.
		Eventually(func() string {
			return queryDatabase(fmt.Sprintf(
				"SELECT COUNT(*) FROM scenario_status ss JOIN project p ON p.id=ss.project_id WHERE p.project_name='%s' AND ss.state='Finished'",
				project,
			))
		}, 8*time.Minute, 5*time.Second).Should(Equal("4"),
			"not all four scenarios reached Finished within 8 minutes; loop stalled (inspect SM/PPS logs and the runner Jobs)")

		// 2a. Met-path bookkeeping (both priority=1 rows): single wave.
		// Round 1's round_reps equals the intake number_of_reps (40), the
		// computed total equals it, and the verdict was published at least
		// once; >= tolerates the at-least-once redelivery the settlement
		// runs observed.
		var metScenarioIDs []string
		Eventually(func(g Gomega) bool {
			rows := strings.Split(queryDatabase(fmt.Sprintf(
				"SELECT ss.id, ss.runner_round, ss.round_reps, ss.number_of_reps, ss.number_of_computed_reps, ss.evaluation_attempts FROM scenario_status ss JOIN project p ON p.id=ss.project_id WHERE p.project_name='%s' AND ss.priority = 1 AND ss.state='Finished' ORDER BY ss.id",
				project,
			)), "\n")
			g.Expect(len(rows)).To(Equal(2), "expected both priority-1 met-path rows, got %d", len(rows))
			metScenarioIDs = metScenarioIDs[:0]
			for _, row := range rows {
				parts := strings.Split(row, "|")
				g.Expect(parts).To(HaveLen(6), "malformed met-path row %q", row)
				runnerRound, err := strconv.Atoi(parts[1])
				g.Expect(err).NotTo(HaveOccurred(), row)
				roundReps, err := strconv.Atoi(parts[2])
				g.Expect(err).NotTo(HaveOccurred(), row)
				numberOfReps, err := strconv.Atoi(parts[3])
				g.Expect(err).NotTo(HaveOccurred(), row)
				computedReps, err := strconv.Atoi(parts[4])
				g.Expect(err).NotTo(HaveOccurred(), row)
				evaluationAttempts, err := strconv.Atoi(parts[5])
				g.Expect(err).NotTo(HaveOccurred(), row)
				metScenarioIDs = append(metScenarioIDs, parts[0])
				computedRepsByScenario[parts[0]] = computedReps
				g.Expect(runnerRound).To(Equal(1),
					"met-path scenario %s: runner_round %d, want single-wave 1", parts[0], runnerRound)
				g.Expect(numberOfReps).To(Equal(40),
					"met-path scenario %s: number_of_reps %d, want the smoke batch's 40", parts[0], numberOfReps)
				g.Expect(roundReps).To(Equal(40),
					"met-path scenario %s: round_reps %d, want 40 (round 1 = number_of_reps)", parts[0], roundReps)
				g.Expect(computedReps).To(Equal(40),
					"met-path scenario %s: number_of_computed_reps %d, want 40", parts[0], computedReps)
				g.Expect(evaluationAttempts).To(BeNumerically(">=", 1),
					"met-path scenario %s: evaluation_attempts %d, want >= 1", parts[0], evaluationAttempts)
			}
			return true
		}, 2*time.Minute, 2*time.Second).Should(BeTrue(),
			"met-path single-wave bookkeeping did not settle within 2 minutes")

		// 2b. Loop-path bookkeeping (both priority=2 rows): natural top-up.
		// runner_round is >= 2 and never pinned equal — observed runs
		// converged at round 3, but wave counts vary with the estimator.
		// The final wave's round_reps must respect the experiment's
		// -max-runners-per-round 30 cap (rulings Q4/Q7). Each round
		// publishes one verdict, so evaluation_attempts >= runner_round
		// (>= tolerates the at-least-once redelivery the settlement runs
		// observed).
		var loopScenarioIDs []string
		Eventually(func(g Gomega) bool {
			rows := strings.Split(queryDatabase(fmt.Sprintf(
				"SELECT ss.id, ss.runner_round, ss.round_reps, ss.number_of_reps, ss.number_of_computed_reps, ss.evaluation_attempts FROM scenario_status ss JOIN project p ON p.id=ss.project_id WHERE p.project_name='%s' AND ss.priority = 2 AND ss.state='Finished' ORDER BY ss.id",
				project,
			)), "\n")
			g.Expect(len(rows)).To(Equal(2), "expected both priority-2 loop-path rows, got %d", len(rows))
			loopScenarioIDs = loopScenarioIDs[:0]
			for _, row := range rows {
				parts := strings.Split(row, "|")
				g.Expect(parts).To(HaveLen(6), "malformed loop-path row %q", row)
				runnerRound, err := strconv.Atoi(parts[1])
				g.Expect(err).NotTo(HaveOccurred(), row)
				roundReps, err := strconv.Atoi(parts[2])
				g.Expect(err).NotTo(HaveOccurred(), row)
				numberOfReps, err := strconv.Atoi(parts[3])
				g.Expect(err).NotTo(HaveOccurred(), row)
				computedReps, err := strconv.Atoi(parts[4])
				g.Expect(err).NotTo(HaveOccurred(), row)
				evaluationAttempts, err := strconv.Atoi(parts[5])
				g.Expect(err).NotTo(HaveOccurred(), row)
				loopScenarioIDs = append(loopScenarioIDs, parts[0])
				computedRepsByScenario[parts[0]] = computedReps
				g.Expect(runnerRound).To(BeNumerically(">=", 2),
					"loop-path scenario %s: runner_round %d, want >= 2 (natural top-up)", parts[0], runnerRound)
				g.Expect(numberOfReps).To(Equal(1),
					"loop-path scenario %s: number_of_reps %d, want the smoke batch's 1", parts[0], numberOfReps)
				g.Expect(computedReps).To(BeNumerically(">", 1),
					"loop-path scenario %s: number_of_computed_reps %d, want > 1", parts[0], computedReps)
				g.Expect(roundReps).To(BeNumerically("<=", 30),
					"loop-path scenario %s: round_reps %d exceeds the -max-runners-per-round 30 wave cap", parts[0], roundReps)
				g.Expect(evaluationAttempts).To(BeNumerically(">=", runnerRound),
					"loop-path scenario %s: evaluation_attempts %d < runner_round %d", parts[0], evaluationAttempts, runnerRound)
			}
			return true
		}, 2*time.Minute, 2*time.Second).Should(BeTrue(),
			"loop-path natural top-up bookkeeping did not settle within 2 minutes")

		// Echo the full four-row dump for diagnostics.
		dump := queryDatabase(fmt.Sprintf(
			"SELECT ss.id, ss.state, ss.priority, ss.number_of_reps, ss.runner_round, ss.round_reps, ss.number_of_computed_reps, ss.evaluation_attempts, ss.confidence_metric FROM scenario_status ss JOIN project p ON p.id=ss.project_id WHERE p.project_name='%s' ORDER BY ss.id",
			project,
		))
		Expect(dump).NotTo(HavePrefix("query-error"))
		Expect(strings.Count(dump, "\n")+1).To(Equal(4), "expected the full four-row scenario dump, got %q", dump)
		writeDatabaseArtifact(dump)

		// 3. Round-Job identity (the chain spec's Job-listing pattern): each
		// round is exactly one runner Job. Exactly two Jobs carry the
		// runner-round "2" label — one per loop scenario — each named with
		// the -r2 suffix; no met-path Job carries a round label above "1".
		var allJobs batchv1.JobList
		Eventually(func(g Gomega) bool {
			g.Expect(k8sClient.List(ctx, &allJobs,
				client.InNamespace(namespace),
				client.MatchingLabels{"experiment.cbse.terministic.de/project": project},
			)).To(Succeed())
			roundTwoScenarioIDs := map[string]bool{}
			roundTwo := 0
			for i := range allJobs.Items {
				j := &allJobs.Items[i]
				if j.Labels["experiment.cbse.terministic.de/runner-round"] != "2" {
					continue
				}
				roundTwo++
				g.Expect(strings.Contains(j.Name, "-r2")).To(BeTrue(),
					"round-2 Job %s name lacks the -r2 suffix", j.Name)
				g.Expect(loopScenarioIDs).To(ContainElement(j.Labels["experiment.cbse.terministic.de/scenario-id"]),
					"round-2 Job %s belongs to scenario %q, not a loop-path scenario",
					j.Name, j.Labels["experiment.cbse.terministic.de/scenario-id"])
				roundTwoScenarioIDs[j.Labels["experiment.cbse.terministic.de/scenario-id"]] = true
			}
			g.Expect(roundTwo).To(Equal(2),
				"expected exactly two runner-round-2 Jobs (one per loop scenario), got %d", roundTwo)
			g.Expect(len(roundTwoScenarioIDs)).To(Equal(2),
				"the two round-2 Jobs must belong to two distinct loop scenarios")
			return true
		}, 2*time.Minute, 2*time.Second).Should(BeTrue(),
			"exactly two round-2 runner Jobs (one per loop scenario, -r2 names) did not appear within 2 minutes")

		// Round-3 Jobs may or may not exist depending on where the estimator
		// converged; their presence is intentionally unpinned.
		roundThree := 0
		for i := range allJobs.Items {
			if allJobs.Items[i].Labels["experiment.cbse.terministic.de/runner-round"] == "3" {
				roundThree++
			}
		}
		Expect(roundThree).To(BeNumerically(">=", 0),
			"round-3 Job count is convergence-dependent and deliberately unpinned")

		// No met-path scenario's Job may carry a round label above "1":
		// every priority-1 Job keeps runner-round "1" and the
		// byte-identical single-round name (no -r<round> suffix).
		for _, sid := range metScenarioIDs {
			for i := range allJobs.Items {
				j := &allJobs.Items[i]
				if j.Labels["experiment.cbse.terministic.de/scenario-id"] != sid {
					continue
				}
				Expect(j.Labels["experiment.cbse.terministic.de/runner-round"]).To(Equal("1"),
					"met-path scenario %s Job %s carries runner-round %q; the met path is single-wave",
					sid, j.Name, j.Labels["experiment.cbse.terministic.de/runner-round"])
				Expect(strings.Contains(j.Name, "-r")).To(BeFalse(),
					"met-path scenario %s Job name %q must keep the byte-identical single-round format (no -r suffix)",
					sid, j.Name)
			}
		}

		// D5 result-stream verification for every final scenario: physical
		// row count >= computed reps; canonical logical observations exactly
		// contiguous 0..N-1 with N = number_of_computed_reps; every
		// attempt's JSON index equals the table column; root/scenario seed
		// parity across CR/Core DB/Detail DB/results; exact derivation/RNG
		// ids; every effective seed equals the independent Go calculation;
		// and within-scenario index seeds distinct.
		rootSeedRaw := queryDatabase(fmt.Sprintf(
			"SELECT root_seed FROM project WHERE project_name='%s'", project))
		Expect(rootSeedRaw).To(Equal("123456789"),
			"the Core DB project snapshot must carry the canonical fixture root seed")
		rootSeed, err := strconv.ParseInt(rootSeedRaw, 10, 64)
		Expect(err).NotTo(HaveOccurred())

		// The Detail DB scenario seeds (the simulation_parameters view
		// values resolved and published by the EDS for the two recipes).
		detailSeedByParameterset := map[string]int64{}
		for _, parametersetID := range []string{"5", "6"} {
			row := queryDetailDatabase(fmt.Sprintf(
				"SELECT scenario_seed FROM public.simulation_parameters WHERE parameterset_id=%s", parametersetID))
			Expect(row).NotTo(HavePrefix("query-error"))
			Expect(row).NotTo(BeEmpty())
			seed, parseErr := strconv.ParseInt(row, 10, 64)
			Expect(parseErr).NotTo(HaveOccurred())
			detailSeedByParameterset[parametersetID] = seed
		}

		canonicalSeedsByScenario := map[string]map[int64]uint64{}
		for _, scenarioID := range append(append([]string{}, metScenarioIDs...), loopScenarioIDs...) {
			ssRow := queryDatabase(fmt.Sprintf(
				"SELECT ss.scenario_seed, ss.recipe_info->>'parameterset_id' FROM scenario_status ss WHERE ss.id=%s", scenarioID))
			Expect(ssRow).NotTo(HavePrefix("query-error"))
			ssCols := strings.Split(ssRow, "|")
			Expect(ssCols).To(HaveLen(2), "malformed scenario seed row %q", ssRow)
			coreScenarioSeed, err := strconv.ParseInt(ssCols[0], 10, 64)
			Expect(err).NotTo(HaveOccurred())
			Expect(coreScenarioSeed).To(Equal(detailSeedByParameterset[ssCols[1]]),
				"scenario %s: the Core DB scenario snapshot must equal the Detail DB value resolved and published by the EDS", scenarioID)

			tableName := fmt.Sprintf("scenario_%s_results", scenarioID)
			physicalRows, err := parseAttemptRows(queryResultDatabase(fmt.Sprintf(
				"SELECT id, replication_index, result FROM %s ORDER BY replication_index ASC, id ASC", tableName)))
			Expect(err).NotTo(HaveOccurred())
			computedReps := computedRepsByScenario[scenarioID]
			Expect(len(physicalRows)).To(BeNumerically(">=", computedReps),
				"scenario %s: physical row count %d < number_of_computed_reps %d (append-only: retries may append duplicates)", scenarioID, len(physicalRows), computedReps)
			canonical, conflicts := normalizeAttemptRows(physicalRows)
			if strconv.FormatInt(syntheticScenarioID, 10) == scenarioID {
				// The harness-owned synthetic same-index exercise: exactly
				// the one differing synthetic row is rejected, and the
				// identical synthetic duplicate is excluded without a
				// conflict (the sample continues with the first payload).
				Expect(conflicts).To(HaveLen(1),
					"scenario %s: exactly the differing synthetic row must be rejected; conflicts: %v", scenarioID, conflicts)
				Expect(conflicts[0]).To(Equal(attemptConflict{
					replicationIndex: 0,
					canonicalID:      syntheticMinID,
					rejectedID:       syntheticConflictID,
				}),
					"scenario %s: the conflict must name the lowest-id canonical attempt and the differing synthetic row", scenarioID)
				Expect(canonical[0].id).To(Equal(syntheticMinID),
					"scenario %s: the lowest-id same-index attempt must remain the canonical observation", scenarioID)
				var minSnapshotPayload string
				for _, prior := range syntheticSnapshot {
					if prior.id == syntheticMinID {
						minSnapshotPayload = prior.resultText
					}
				}
				Expect(minSnapshotPayload).NotTo(BeEmpty())
				Expect(canonical[0].resultText).To(Equal(minSnapshotPayload),
					"scenario %s: the sample must continue with the first payload", scenarioID)
			} else {
				Expect(conflicts).To(BeEmpty(),
					"scenario %s: the reference normalization must not report conflicts for the real attempts; conflicts: %v", scenarioID, conflicts)
			}
			Expect(canonical).To(HaveLen(computedReps),
				"scenario %s: canonical logical observations must equal number_of_computed_reps", scenarioID)
			for i, row := range canonical {
				Expect(row.replicationIndex).To(BeNumerically("==", i),
					"scenario %s: canonical replication indices must be exactly contiguous 0..N-1; position %d carries index %d", scenarioID, i, row.replicationIndex)
			}
			fieldRows := queryResultDatabase(fmt.Sprintf(
				"SELECT replication_index, result->>'replication_index', result->>'root_seed', result->>'scenario_seed', result->>'seed_derivation', result->>'rng_algorithm', result->>'effective_seed' FROM %s ORDER BY replication_index ASC, id ASC",
				tableName))
			Expect(fieldRows).NotTo(HavePrefix("query-error"))
			Expect(fieldRows).NotTo(BeEmpty())
			lines := strings.Split(fieldRows, "\n")
			Expect(lines).To(HaveLen(len(physicalRows)))
			seeds := map[int64]uint64{}
			for _, line := range lines {
				cols := strings.Split(line, "|")
				Expect(cols).To(HaveLen(7), "scenario %s: malformed field row %q", scenarioID, line)
				columnIndex, err := strconv.ParseInt(cols[0], 10, 64)
				Expect(err).NotTo(HaveOccurred())
				Expect(cols[1]).To(Equal(cols[0]),
					"scenario %s: attempt JSON replication_index %q must equal the table column %q", scenarioID, cols[1], cols[0])
				Expect(cols[2]).To(Equal("123456789"),
					"scenario %s: result root_seed must equal the CR root seed and the Core DB project snapshot", scenarioID)
				Expect(cols[3]).To(Equal(ssCols[0]),
					"scenario %s: result scenario_seed must equal the Core DB scenario snapshot and the Detail DB value", scenarioID)
				Expect(cols[4]).To(Equal("cbse-sha256-u63-v1"),
					"scenario %s: seed_derivation must be exact", scenarioID)
				Expect(cols[5]).To(Equal("python-random-mt19937"),
					"scenario %s: rng_algorithm must be exact", scenarioID)
				actualSeed, err := strconv.ParseUint(cols[6], 10, 64)
				Expect(err).NotTo(HaveOccurred())
				expectedSeed := expectedEffectiveSeed(rootSeed, coreScenarioSeed, columnIndex)
				Expect(actualSeed).To(Equal(expectedSeed),
					"scenario %s: effective_seed %d for index %d must equal the independent Go calculation %d", scenarioID, actualSeed, columnIndex, expectedSeed)
				if seen, ok := seeds[columnIndex]; ok {
					Expect(seen).To(Equal(actualSeed),
						"scenario %s: same-index attempts must derive the same effective seed", scenarioID)
				}
				seeds[columnIndex] = actualSeed
			}
			distinct := map[uint64]struct{}{}
			for index, seed := range seeds {
				Expect(distinct).NotTo(HaveKey(seed),
					"scenario %s: effective seed %d (index %d) is not distinct across indices", scenarioID, seed, index)
				distinct[seed] = struct{}{}
			}
			Expect(len(seeds)).To(Equal(computedReps),
				"scenario %s: one canonical effective seed per contiguous index is required", scenarioID)
			canonicalSeedsByScenario[scenarioID] = seeds
		}

		// Explicit common random numbers: scenarios reusing the same
		// recipe/scenario seed have equal effective seeds at equal
		// replication indices. The two met scenarios (recipe 5, scenario
		// seed 1005) share the full 0..39 range; the two loop scenarios
		// (recipe 6, scenario seed 1006) share the shorter of their
		// converged ranges (their confidence metrics differ, so their
		// converged totals may differ).
		metSeedsA := canonicalSeedsByScenario[metScenarioIDs[0]]
		metSeedsB := canonicalSeedsByScenario[metScenarioIDs[1]]
		Expect(metSeedsA).To(HaveLen(40))
		Expect(metSeedsB).To(HaveLen(40))
		for index := int64(0); index < 40; index++ {
			Expect(metSeedsB[index]).To(Equal(metSeedsA[index]),
				"met scenarios reusing scenario seed 1005 must have equal effective seeds at index %d", index)
		}
		loopSeedsA := canonicalSeedsByScenario[loopScenarioIDs[0]]
		loopSeedsB := canonicalSeedsByScenario[loopScenarioIDs[1]]
		minLoopRange := min(len(loopSeedsA), len(loopSeedsB))
		Expect(minLoopRange).To(BeNumerically(">", 1),
			"loop-path scenarios must converge past the degenerate single replication")
		for index := int64(0); index < int64(minLoopRange); index++ {
			Expect(loopSeedsB[index]).To(Equal(loopSeedsA[index]),
				"loop scenarios reusing scenario seed 1006 must have equal effective seeds at index %d", index)
		}

		// Adaptive loop-path scenarios remain contiguous across runner
		// rounds: each computed more than one replication over >= 2 rounds,
		// and its canonical indices are exactly 0..N-1 (proven per scenario
		// above) - the replication offset continued instead of resetting.
		for _, scenarioID := range loopScenarioIDs {
			Expect(computedRepsByScenario[scenarioID]).To(BeNumerically(">", 1),
				"loop-path scenario %s must have accumulated replications across runner rounds", scenarioID)
		}

		// The live reference PPS normalization over the harness's synthetic
		// same-index rows (inserted by the re-arm spec while this scenario's
		// second round was in flight, so at least one real evaluation
		// normalized cumulative attempts containing them): no stored row
		// changed across those evaluations, and the actual service logged
		// the credential-free conflict diagnostic and a non-inflated sample.
		Expect(syntheticScenarioID).NotTo(BeZero(),
			"the re-arm spec must have inserted the synthetic same-index attempts")
		finalRows, err := parseAttemptRows(queryResultDatabase(fmt.Sprintf(
			"SELECT id, replication_index, result FROM scenario_%d_results ORDER BY replication_index ASC, id ASC",
			syntheticScenarioID)))
		Expect(err).NotTo(HaveOccurred())
		// The snapshot was taken while the scenario's second round was in
		// flight, so natural attempts written after the snapshot are
		// legitimate; the invariant is that nothing from the snapshot or the
		// synthetic pair was lost or modified (checked below) and every row
		// (including late natural ones) is stream-consistent (checked in the
		// per-scenario verification above over the full final row set).
		Expect(len(finalRows)).To(BeNumerically(">=", len(syntheticSnapshot)+2),
			"the synthetic scenario's attempt table must hold at least the pre-insert snapshot plus the two harness-owned synthetic rows")
		byID := map[int64]attemptRow{}
		for _, row := range finalRows {
			byID[row.id] = row
		}
		for _, prior := range syntheticSnapshot {
			current, ok := byID[prior.id]
			Expect(ok).To(BeTrue(),
				"a stored row disappeared: the reference normalization must never delete rows")
			Expect(current.replicationIndex).To(Equal(prior.replicationIndex))
			Expect(current.resultText).To(Equal(prior.resultText),
				"a stored row was modified: the reference normalization must be a pure selection")
		}
		Expect(byID[syntheticDuplicateID].replicationIndex).To(BeNumerically("==", 0))
		Expect(byID[syntheticConflictID].replicationIndex).To(BeNumerically("==", 0))

		logs := ppsLogs()
		Expect(logs).To(ContainSubstring(fmt.Sprintf(
			"attempt conflict: replication_index=0 canonical_attempt_id=%d rejected_attempt_id=%d",
			syntheticMinID, syntheticConflictID)),
			"the reference PPS must log the credential-free conflict diagnostic naming the replication index and both attempt ids")
		verdictLine := ""
		for _, line := range strings.Split(logs, "\n") {
			if strings.Contains(line, fmt.Sprintf("scenario=%d round=", syntheticScenarioID)) &&
				strings.Contains(line, "verdict=met") &&
				strings.Contains(line, fmt.Sprintf("replications=%d", computedRepsByScenario[strconv.FormatInt(syntheticScenarioID, 10)])) {
				verdictLine = line
				break
			}
		}
		Expect(verdictLine).NotTo(BeEmpty(),
			"the reference PPS met verdict must report replications equal to the scenario's computed total: the synthetic attempts must not inflate the sample")
	})

	// Proves the SBO finalization protocol's InProgress diagnostic (E3):
	// with all four scenarios terminally verified and the finalization batch
	// still outstanding, the Scenario Manager's aggregate pass merge-patches
	// status.message to "awaiting EDS finalization" (never the phase, never
	// the verdict - the operator's terminal derivation overwrites the message
	// only at the phase transition). The experiment idles InProgress, awaiting
	// the explicit Finish; the message lands on the next aggregate tick, so
	// it is observed with Eventually.
	It("holds the experiment InProgress with the awaiting-EDS-finalization diagnostic", func() {
		key := types.NamespacedName{Namespace: namespace, Name: project}
		Eventually(func() string {
			experiment := &experimentalpha4.SimulationExperiment{}
			Expect(k8sClient.Get(ctx, key, experiment)).To(Succeed())
			if experiment.Status.Phase != "InProgress" {
				return experiment.Status.Phase + ": " + experiment.Status.Message
			}
			return experiment.Status.Message
		}, 2*time.Minute, 2*time.Second).Should(Equal("awaiting EDS finalization"),
			"the aggregate pass's awaiting-EDS-finalization diagnostic did not land while InProgress within 2 minutes")
	})

	// Drives the fourth flow action (the SBO ruling): Finish Experiment
	// publishes the finalization batch (scenarios [], final: true) through
	// the reference EDS API. Finalization is irrevocable (a second Finish or
	// any later Start is refused), and the Finished verdict asserted next
	// required it (the finalization-aware rule: all scenarios terminally
	// verified AND final received).
	It("finishes the experiment through the reference EDS API", func() {
		base, done := portForwardEDS(ctx, k8sClient, project, edsGreenLocalPort)
		defer done()
		finalBatchID := edsFinish(base)
		Expect(finalBatchID).NotTo(BeEmpty(), "the finalization batch must carry a batch id")
	})

	// Proves the live Finished chain end-to-end (D10): after the convergence
	// spec above has driven all four scenarios to the terminal Finished
	// state, the Scenario Manager's aggregation pass reports
	// status.scenarioManagerVerdict = "Finished", and the Experiment Operator
	// derives the absorbing terminal phase from that report. The spec
	// observes the verdict at or before the phase (the report precedes the
	// derivation), proves stickiness under a follow-up reconcile triggered
	// the same way as the idempotent-metadata spec (a metadata-only
	// annotation update plus a bounded Consistently window), and persists
	// the terminal experiment status to the artifact directory for triage.
	It("derives the experiment's terminal phase from the scenario-aggregate verdict", func() {
		key := types.NamespacedName{Namespace: namespace, Name: project}

		// 1. The verdict and the phase. The aggregation pass runs at its
		// 5-second cadence, so the verdict lands at most one tick after the
		// scenarios converge, and the operator's watch reacts to the status
		// patch immediately - a ~2-minute bound is generous for the live
		// chain. Both values are observed in this single poll loop: the poll
		// on which the verdict first reads "Finished" is recorded, likewise
		// for the phase, so the report-precedes-derivation ordering is
		// asserted from what the spec actually observed, not just from the
		// phase value.
		var poll int
		var verdictSeenAtPoll int
		var phaseSeenAtPoll int
		Eventually(func(g Gomega) bool {
			poll++
			experiment := &experimentalpha4.SimulationExperiment{}
			g.Expect(k8sClient.Get(ctx, key, experiment)).To(Succeed())
			if verdictSeenAtPoll == 0 && experiment.Status.ScenarioManagerVerdict == "Finished" {
				verdictSeenAtPoll = poll
			}
			if phaseSeenAtPoll == 0 && experiment.Status.Phase == "Finished" {
				phaseSeenAtPoll = poll
			}
			return verdictSeenAtPoll != 0 && phaseSeenAtPoll != 0
		}, 2*time.Minute, 2*time.Second).Should(BeTrue(),
			"the scenario-aggregate verdict and the derived terminal phase did not both read Finished within 2 minutes")

		Expect(verdictSeenAtPoll).To(BeNumerically("<=", phaseSeenAtPoll),
			"the scenarioManagerVerdict report (first observed at poll %d) must appear at or before the derived phase (poll %d): the report precedes the derivation",
			verdictSeenAtPoll, phaseSeenAtPoll)

		// 2. Stickiness under a follow-up reconcile. A metadata-only
		// annotation update (the idempotent-metadata spec's reconcile
		// trigger) forces a fresh reconcile after the terminal phase is
		// reached; the absorbing verdict (the aggregation pass no-ops once
		// written) and the parked terminal case (the reconcile parks without
		// re-deriving) guarantee neither value can regress. The window spans
		// several of the aggregation pass's 5-second ticks.
		experiment := &experimentalpha4.SimulationExperiment{}
		Expect(k8sClient.Get(ctx, key, experiment)).To(Succeed())
		if experiment.Annotations == nil {
			experiment.Annotations = map[string]string{}
		}
		experiment.Annotations["cbse.terministic.de/phase-stickiness-probe"] = time.Now().UTC().Format(time.RFC3339Nano)
		Expect(k8sClient.Update(ctx, experiment)).To(Succeed())

		Consistently(func(g Gomega) {
			terminal := &experimentalpha4.SimulationExperiment{}
			g.Expect(k8sClient.Get(ctx, key, terminal)).To(Succeed())
			g.Expect(terminal.Status.ScenarioManagerVerdict).To(Equal("Finished"),
				"the absorbing scenarioManagerVerdict regressed from Finished")
			g.Expect(terminal.Status.Phase).To(Equal("Finished"),
				"the terminal phase regressed from Finished under a follow-up reconcile")
		}, 30*time.Second, time.Second).Should(Succeed())

		// 3. Diagnostics artifact: persist the terminal experiment status
		// (phase, message, verdict) under CBSE_ARTIFACT_DIR so the live
		// Finished chain's outcome is captured alongside the run's JUnit
		// artifacts, following the suite's writeDatabaseArtifact discipline.
		terminal := &experimentalpha4.SimulationExperiment{}
		Expect(k8sClient.Get(ctx, key, terminal)).To(Succeed())
		writeExperimentStatusArtifact("experiment-terminal-status.txt", fmt.Sprintf(
			"phase=%s\nmessage=%s\nscenarioManagerVerdict=%s\n",
			terminal.Status.Phase,
			terminal.Status.Message,
			terminal.Status.ScenarioManagerVerdict,
		))

		// 4. D5 seed manifest artifact: at this terminal successful point,
		// write the stable, schema-limited scientific seed manifest (root
		// seed, derivation id, per-scenario ordinal/priority/parameterset/
		// scenario seed, and the sorted (replication index, effective seed)
		// assignments) to ${CBSE_ARTIFACT_DIR}/seed-manifest.json. It
		// carries no run or cluster identity; the harness validates it
		// after the suite, and the D5 cross-run comparison uses it as the
		// normalized scientific stream assignment.
		writeSeedManifest()
	})

	// ------------------------------------------------------------------
	// Artifact-mode acceptance (A4): a second real experiment, driven
	// through the same real EDS recipe interface as the green experiment,
	// carries one scenario per artifact output mode — the explicit image
	// mode, the ConfigMap-only mode, and the combined mode — and proves the
	// accepted DB state, the immutable per-translation runner ConfigMap (or
	// its absence), the effective Job, the actual Pod completion, the Result
	// rows, the map-only base-digest/no-scenario-image property, the
	// combined-mode consumed-mounted-inputs property, the later-wave reuse
	// of one immutable map, the non-root/read-only/credential-free contract,
	// the cross-experiment isolation, and the owner-scoped cleanup.
	// ------------------------------------------------------------------

	var (
		// The artifact-mode experiment's identity and rendered contract.
		artifactProject    string
		artifactUID        types.UID
		artifactRunnerRepo string
		artifactBaseImage  string

		// The per-mode accepted outcomes recorded by the acceptance specs
		// and re-verified by the later-wave, convergence, security, and
		// isolation specs (scenario ids, the accepted images, the ConfigMap
		// UIDs, and the persisted configmap value digests).
		artImageScenarioID int
		artMapScenarioID   int
		artBothScenarioID  int

		artImageAcceptedImage string
		artMapAcceptedImage   string
		artBothAcceptedImage  string

		artMapConfigMapUID  types.UID
		artBothConfigMapUID types.UID
		artMapValueDigests  map[string]string
		artBothValueDigests map[string]string
	)

	// Provisions the artifact-mode experiment (the A4 second green): a
	// deep copy of the live green experiment's CR renamed to
	// <project>-artifacts with no spec delta, so the single red-delta
	// builder's contract (fresh identity, no status) applies unchanged. The
	// operator provisions the complete owned set; the spec asserts
	// InProgress with the full owned child set and the Operator-managed
	// Translator settings ConfigMap (the <name>-translator-cfg object with
	// REPOSITORY and BASEIMAGE — deliberately distinct from SM's
	// per-translation runner ConfigMap, simcfg-*, which does not exist yet).
	It("provisions the artifact-mode experiment with the complete owned resource set", func() {
		artifactProject = project + "-artifacts"
		art := buildRedExperiment(ctx, k8sClient, types.NamespacedName{Namespace: namespace, Name: project}, artifactProject)
		Expect(k8sClient.Create(ctx, art)).To(Succeed())
		artifactUID = art.UID
		Expect(artifactUID).NotTo(BeEmpty())

		key := types.NamespacedName{Namespace: namespace, Name: artifactProject}
		Eventually(func(g Gomega) string {
			experiment := &experimentalpha4.SimulationExperiment{}
			g.Expect(k8sClient.Get(ctx, key, experiment)).To(Succeed())
			g.Expect(experiment.Status.Phase).NotTo(Equal("Error"), experiment.Status.Message)
			return experiment.Status.Phase
		}, 4*time.Minute, 2*time.Second).Should(Equal("InProgress"))

		ready := &experimentalpha4.SimulationExperiment{}
		Expect(k8sClient.Get(ctx, key, ready)).To(Succeed())
		Expect(ready.Status.Message).To(Equal("All components provisioned and ready"))

		states := observeOwnedChildren(ctx, k8sClient, namespace, artifactProject, artifactUID)
		for _, state := range states {
			Expect(state.state).To(Equal("present"),
				"owned %s %s must exist for the artifact-mode experiment", state.kind, state.name)
		}

		// The Operator-managed Translator settings ConfigMap (the
		// experiment-owned <name>-translator-cfg): it carries the exact
		// REPOSITORY and BASEIMAGE the suite asserts against, and nothing
		// else. This is the settings object the Translator Deployment reads
		// its REPOSITORY/BASEIMAGE environment from — not SM's
		// per-translation runner artifact ConfigMap (simcfg-*), which SM
		// materializes only for file-bearing accepted outcomes.
		settings := &corev1.ConfigMap{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: artifactProject + "-translator-cfg"}, settings)).To(Succeed())
		Expect(settings.Data).To(HaveLen(2),
			"the Operator's Translator settings ConfigMap must carry exactly REPOSITORY and BASEIMAGE")
		Expect(settings.Data["REPOSITORY"]).To(Equal(art.Spec.Translator.Repository))
		Expect(settings.Data["BASEIMAGE"]).To(Equal(art.Spec.Translator.BaseImage))

		artifactRunnerRepo = art.Spec.Translator.Repository
		artifactBaseImage = art.Spec.Translator.BaseImage
		Expect(artifactBaseImage).To(ContainSubstring("@sha256:"),
			"spec.translator.baseimage must be a digest reference")
		Expect(artifactBaseImage).NotTo(HavePrefix(artifactRunnerRepo),
			"the base digest must not belong to the generated-runner repository")
		writeExperimentStatusArtifact("artifact-experiment-status.txt", fmt.Sprintf(
			"experiment=%s\nuid=%s\nphase=%s\nrepository=%s\nbaseimage=%s\nowned children:\n%s\n",
			artifactProject, artifactUID, ready.Status.Phase, artifactRunnerRepo, artifactBaseImage, ownedChildrenText(states)))
	})

	// Drives the artifact-mode experiment's reference EDS through the same
	// real recipe interface the green spec uses, with one recipe per
	// artifact output mode: the explicit artifact_mode values (image,
	// configmap, both) — the legacy omitted-mode default is exercised by
	// the green experiment's own recipes. The design is fixed and
	// deterministic: twelve entries (ids 5-7 per parameter table), three
	// recipes, and three scenarios — the image met-path shape (priority 1,
	// 40 reps), the configmap loop-path shape (priority 2, 1 rep), and the
	// both loop-path shape (priority 3, 1 rep). Recipe 5 (4, 8, 100, seed
	// 1005) and recipe 7 (4, 8, 100, seed 1007) carry the canonical fixture
	// parameters; recipe 6 (5, 9, 120, seed 1006) carries the loop fixture.
	It("designs, saves, and starts the artifact-mode experiment through the reference EDS API", func() {
		base, done := portForwardEDS(ctx, k8sClient, artifactProject, edsArtifactLocalPort)
		defer done()

		// 1. Design: the three entries per parameter (ids 5, 6, 7 in every
		// entry table — the baseline ids 1-4 stay read-only).
		ids5, ids6, ids7 := map[string]int{}, map[string]int{}, map[string]int{}
		for _, pair := range []struct {
			parameter string
			value     int
		}{
			{"arrival_rate", 4}, {"service_rate", 8}, {"run_duration", 100}, {"scenario_seed", 1005},
		} {
			ids5[pair.parameter] = edsAddEntry(base, pair.parameter, pair.value)
			Expect(ids5[pair.parameter]).To(Equal(5), "the first %s entry must take id 5", pair.parameter)
		}
		for _, pair := range []struct {
			parameter string
			value     int
		}{
			{"arrival_rate", 5}, {"service_rate", 9}, {"run_duration", 120}, {"scenario_seed", 1006},
		} {
			ids6[pair.parameter] = edsAddEntry(base, pair.parameter, pair.value)
			Expect(ids6[pair.parameter]).To(Equal(6), "the second %s entry must take id 6", pair.parameter)
		}
		for _, pair := range []struct {
			parameter string
			value     int
		}{
			{"arrival_rate", 4}, {"service_rate", 8}, {"run_duration", 100}, {"scenario_seed", 1007},
		} {
			ids7[pair.parameter] = edsAddEntry(base, pair.parameter, pair.value)
			Expect(ids7[pair.parameter]).To(Equal(7), "the third %s entry must take id 7", pair.parameter)
		}
		recipe5 := edsAddRecipeWithMode(base, ids5["arrival_rate"], ids5["service_rate"], ids5["run_duration"], ids5["scenario_seed"], "image")
		Expect(recipe5).To(Equal(5))
		recipe6 := edsAddRecipeWithMode(base, ids6["arrival_rate"], ids6["service_rate"], ids6["run_duration"], ids6["scenario_seed"], "configmap")
		Expect(recipe6).To(Equal(6))
		recipe7 := edsAddRecipeWithMode(base, ids7["arrival_rate"], ids7["service_rate"], ids7["run_duration"], ids7["scenario_seed"], "both")
		Expect(recipe7).To(Equal(7))

		// 2. The three scenarios: one per mode. The image scenario keeps the
		// met-path shape (single wave); the configmap and both scenarios keep
		// the loop-path shape (the natural top-up is what exercises the
		// later-wave reuse of the one immutable map).
		edsAddScenario(base, 1, 40, 0.91, recipe5)
		edsAddScenario(base, 2, 1, 0.92, recipe6)
		edsAddScenario(base, 3, 1, 0.93, recipe7)

		// 3. Save Experiment: one transaction into the artifact Detail DB
		// (the twelve entries and the three recipe locator rows).
		savedEntries, savedRecipes := edsSave(base)
		Expect(savedEntries).To(Equal(12))
		Expect(savedRecipes).To(Equal(3))

		// 4. Assert the artifact Detail DB: the entry rows (ids 5-7 in every
		// table), the recipes locator rows, the view's projection, and the
		// coexisting baseline rows 1-4.
		Expect(queryDetailDatabaseFor(artifactProject, "SELECT id, value FROM public.arrival_rate ORDER BY id")).To(Equal("1|2\n2|3\n3|4\n4|5\n5|4\n6|5\n7|4"))
		Expect(queryDetailDatabaseFor(artifactProject, "SELECT id, value FROM public.service_rate ORDER BY id")).To(Equal("1|4\n2|5\n3|7\n4|8\n5|8\n6|9\n7|8"))
		Expect(queryDetailDatabaseFor(artifactProject, "SELECT id, value FROM public.run_duration ORDER BY id")).To(Equal("1|100\n2|120\n3|150\n4|180\n5|100\n6|120\n7|100"))
		Expect(queryDetailDatabaseFor(artifactProject, "SELECT id, value FROM public.scenario_seed ORDER BY id")).To(Equal("1|1001\n2|1002\n3|1003\n4|1004\n5|1005\n6|1006\n7|1007"))
		Expect(queryDetailDatabaseFor(artifactProject, "SELECT parameterset_id, arrival_rate_id, service_rate_id, run_duration_id, scenario_seed_id FROM public.recipes ORDER BY parameterset_id")).To(Equal("1|1|1|1|1\n2|2|2|2|2\n3|3|3|3|3\n4|4|4|4|4\n5|5|5|5|5\n6|6|6|6|6\n7|7|7|7|7"))
		Expect(queryDetailDatabaseFor(artifactProject, "SELECT parameterset_id, arrival_rate, service_rate, run_duration, scenario_seed FROM public.simulation_parameters ORDER BY parameterset_id")).To(Equal("1|2|4|100|1001\n2|3|5|120|1002\n3|4|7|150|1003\n4|5|8|180|1004\n5|4|8|100|1005\n6|5|9|120|1006\n7|4|8|100|1007"))

		// 5. Start Experiment (batch 1): the pre-flight passes, the
		// availability handshake completes, and the three scenarios publish
		// with their explicit artifact modes.
		batchID, published := edsStart(base)
		Expect(published).To(Equal(3), "the artifact batch 1 must publish exactly the three designed scenarios")
		Expect(batchID).NotTo(BeEmpty())

		// 6. Assert the Core DB intake: the project registered, the three
		// scenarios persisted with their design and the explicit
		// recipe_info.artifact_mode per scenario.
		Eventually(func() string {
			return queryDatabase(fmt.Sprintf(
				"SELECT COUNT(*), COUNT(*) FILTER (WHERE ss.recipe_info ? 'parameterset_id' AND ss.recipe_info ? 'artifact_mode') FROM scenario_status ss JOIN project p ON p.id=ss.project_id WHERE p.project_name='%s'",
				artifactProject))
		}, 3*time.Minute, 2*time.Second).Should(Equal("3|3"))
		Eventually(func() string {
			return queryDatabase(fmt.Sprintf(
				"SELECT ss.priority || '|' || (ss.recipe_info->>'artifact_mode') FROM scenario_status ss JOIN project p ON p.id=ss.project_id WHERE p.project_name='%s' ORDER BY ss.priority",
				artifactProject))
		}, 3*time.Minute, 2*time.Second).Should(Equal("1|image\n2|configmap\n3|both"))
		Eventually(func() string {
			return queryDatabase(fmt.Sprintf(
				"SELECT ss.priority, ss.number_of_reps FROM scenario_status ss JOIN project p ON p.id=ss.project_id WHERE p.project_name='%s' ORDER BY ss.priority",
				artifactProject))
		}, 3*time.Minute, 2*time.Second).Should(Equal("1|40\n2|1\n3|1"))
		Eventually(func() string {
			return queryDatabase(fmt.Sprintf(
				"SELECT root_seed FROM project WHERE project_name='%s'", artifactProject))
		}, 2*time.Minute, 2*time.Second).Should(Equal("123456789"),
			"the artifact project must carry the canonical fixture root seed")
		Eventually(func() string {
			return queryDatabase(fmt.Sprintf(
				"SELECT ss.scenario_seed FROM scenario_status ss JOIN project p ON p.id=ss.project_id WHERE p.project_name='%s' ORDER BY ss.id",
				artifactProject))
		}, 2*time.Minute, 2*time.Second).Should(Equal("1005\n1006\n1007"),
			"the artifact scenario seeds must be the EDS-published values in scenario order")
	})

	// Accepts the explicit image-mode outcome (recipe 5): the Translator
	// publishes the generated digest reference from the authorized runner
	// repository, the accepted row stores it with SQL NULL for the
	// configmap, no artifact ConfigMap is materialized for the scenario, and
	// the effective Job keeps its existing shape (no extra volume, no
	// injected command). The chain proves the actual Pod completion and the
	// Result rows with the unchanged seed provenance.
	It("accepts the explicit image-mode outcome: authorized-repository digest, NULL config, no artifact volume", func() {
		// 1. Wait for the image scenario to reach the terminal Finished state
		// (the full chain: request, Detail DB lookup, rootless BuildKit build,
		// authenticated push, runner Job, SimPy run, Result DB insert, PPS met
		// verdict).
		Eventually(func() string {
			return queryDatabase(fmt.Sprintf(
				"SELECT ss.state FROM scenario_status ss JOIN project p ON p.id=ss.project_id WHERE p.project_name='%s' AND ss.priority=1 ORDER BY ss.id",
				artifactProject))
		}, 8*time.Minute, 5*time.Second).Should(Equal("Finished"))

		scenarioID, mode, image, configMapNULL, ok := artifactScenarioRow(artifactProject, 1)
		Expect(ok).To(BeTrue())
		artImageScenarioID = scenarioID
		artImageAcceptedImage = image
		Expect(mode).To(Equal("image"))
		Expect(configMapNULL).To(BeTrue(), "the explicit image mode must store SQL NULL for the configmap")
		Expect(image).To(HavePrefix(artifactRunnerRepo+"@sha256:"),
			"the accepted image must be a digest reference from the authorized runner repository; got %q", image)
		Expect(image).NotTo(Equal(artifactBaseImage),
			"the image mode must carry the generated digest, not the base digest")

		// 2. Absence: no artifact ConfigMap was materialized for this
		// scenario (the image-only outcome owns no simcfg map).
		maps := &corev1.ConfigMapList{}
		Expect(k8sClient.List(ctx, maps,
			client.InNamespace(namespace),
			client.MatchingLabels{
				"experiment.cbse.terministic.de/project":     artifactProject,
				"experiment.cbse.terministic.de/scenario-id": fmt.Sprintf("%d", scenarioID),
			})).To(Succeed())
		Expect(maps.Items).To(BeEmpty(),
			"the explicit image-mode scenario must have no artifact ConfigMap")

		// 3. The effective Job: the accepted digest, no extra volume, no
		// injected command/args (the generated image's own entrypoint).
		job := runnerJobByName(ctx, k8sClient, namespace, artifactUID, scenarioID, 1, 1)
		runner := runnerContainer(job)
		Expect(runner.Image).To(Equal(image))
		Expect(job.Spec.Template.Spec.Volumes).To(BeEmpty(),
			"the image-mode Job must carry no artifact volumes")
		Expect(runner.VolumeMounts).To(BeEmpty(),
			"the image-mode runner must carry no artifact mounts")
		Expect(runner.Command).To(BeEmpty())
		Expect(runner.Args).To(BeEmpty())

		// 4. Registry proof: the accepted digest is published in the
		// authorized runner repository.
		probe := artifactRegistryProbe(artifactRunnerRepo)
		ref := strings.TrimPrefix(image, artifactRunnerRepo+"@")
		digest, absent, err := probe.manifestDigest(ref)
		Expect(err).NotTo(HaveOccurred())
		Expect(absent).To(BeFalse(), "the accepted image-mode digest must be published in the authorized runner repository")
		Expect(digest).To(Equal("sha256:"+strings.TrimPrefix(ref, "sha256:")),
			"the registry's manifest digest for the accepted reference must match")

		// 5. The Result rows: the actual Pod completion persisted results
		// with the unchanged seed provenance and the recipe's fixture values.
		verifyResultStreamProvenance(artifactProject, scenarioID, "5", "4", "8", "100", 1005, 40)
	})

	// Accepts the map-only outcome (recipe 6): the effective runner image is
	// the exact experiment base digest (never a Translator-produced
	// artifact), the accepted row stores the six-file map data, the
	// deterministic immutable ConfigMap carries exactly the persisted data,
	// the effective Job invokes the base image entrypoint on the mounted
	// entrypoint with the two reserved read-only mounts, and the registry
	// proves no scenario image was built or pushed (the deterministic tag is
	// absent). The mounted entrypoint actually runs and returns a result.
	It("accepts the map-only outcome: exact base digest, mounted entrypoint, no scenario image build", func() {
		// 1. Wait until the accepted outcome is persisted (the state advanced
		// past StartingRunners) — no BuildKit build gates this mode, so the
		// transition lands quickly after the EDS intake.
		Eventually(func() string {
			return queryDatabase(fmt.Sprintf(
				"SELECT ss.state FROM scenario_status ss JOIN project p ON p.id=ss.project_id WHERE p.project_name='%s' AND ss.priority=2 ORDER BY ss.id",
				artifactProject))
		}, 5*time.Minute, 2*time.Second).Should(Or(Equal("InProcessing"), Equal("PostProcessing"), Equal("Finished")),
			"the map-only scenario must leave StartingRunners (accepted outcome persisted)")

		scenarioID, mode, image, configMapNULL, ok := artifactScenarioRow(artifactProject, 2)
		Expect(ok).To(BeTrue())
		artMapScenarioID = scenarioID
		artMapAcceptedImage = image
		Expect(mode).To(Equal("configmap"))
		Expect(configMapNULL).To(BeFalse(), "the map-only outcome must store the accepted configmap data")
		Expect(image).To(Equal(artifactBaseImage),
			"the map-only effective runner image must be the exact experiment base digest, not a generated reference")

		// 2. The persisted map: the exact six-file reference map-only layout.
		Expect(artifactMapKeys(artifactProject, scenarioID)).To(
			Equal("database_endpoint.py,main.py,model.py,result.py,resultdb.py,scenario.json"),
			"the persisted configmap must carry exactly the reference map-only file set")
		scenario := artifactScenarioJSON(artifactProject, scenarioID)
		Expect(scenario).To(HaveLen(5),
			"the persisted scenario.json must carry exactly the five scenario fields (no seed field)")
		Expect(scenario["scenario_id"]).To(Equal(scenarioID))
		Expect(scenario["parameterset_id"]).To(Equal(6))
		Expect(scenario["arrival_rate"]).To(Equal(5))
		Expect(scenario["service_rate"]).To(Equal(9))
		Expect(scenario["run_duration"]).To(Equal(120))

		// 3. The ConfigMap: the deterministic immutable, experiment-owned map
		// with the exact accepted filename set (the six-file reference
		// layout) and value-identical data (per-key md5 of every live value
		// against the persisted JSONB).
		artMapValueDigests = artifactMapValueDigests(artifactProject, scenarioID)
		wantKeys := []string{"database_endpoint.py", "main.py", "model.py", "result.py", "resultdb.py", "scenario.json"}
		cm := getArtifactConfigMap(ctx, k8sClient, namespace, artifactProject, artifactUID, scenarioID, 1, wantKeys)
		artMapConfigMapUID = cm.UID
		for key, data := range cm.Data {
			Expect(valueDigest(data)).To(Equal(artMapValueDigests[key]),
				"the ConfigMap value for %s must be byte-identical to the persisted configmap data", key)
		}

		// 4. The effective Job: the base digest, the map-only entrypoint on
		// the mounted entrypoint, and the two reserved read-only mounts.
		job := runnerJobByName(ctx, k8sClient, namespace, artifactUID, scenarioID, 1, 1)
		runner := runnerContainer(job)
		Expect(runner.Image).To(Equal(artifactBaseImage))
		Expect(runner.Command).To(Equal([]string{"python3"}),
			"the map-only runner must invoke the base image entrypoint on the mounted entrypoint")
		Expect(runner.Args).To(Equal([]string{"/opt/cbse/config/main.py"}))
		verifyFileBearingMounts(job, artifactConfigMapName(artifactUID, scenarioID, 1), artifactProject+"-resultdb-sct")

		// 5. Credential boundary: the map carries no Result DB connection
		// material and no registry material (the connection arrives through
		// the mounted experiment Secret, never through the map).
		Expect(artifactMapHasKey(artifactProject, scenarioID, "resultdb.json")).To(BeFalse(),
			"the map-only data must not carry a resultdb.json file")
		for _, marker := range []string{"smoke", artifactProject + "-resultdb-svc", artifactRunnerRepo, "cbse-registry-auth"} {
			Expect(artifactMapValueAbsent(artifactProject, scenarioID, marker)).To(BeTrue(),
				"the map-only data must not carry the credential-boundary marker %q", marker)
		}

		// 6. Registry proof: the deterministic scenario tag was never pushed
		// (no scenario image was built in this mode).
		probe := artifactRegistryProbe(artifactRunnerRepo)
		_, absent, err := probe.manifestDigest("runner-" + artifactUIDPrefix(string(artifactUID)) + "-s" + fmt.Sprintf("%d", scenarioID) + "-a1")
		Expect(err).NotTo(HaveOccurred())
		Expect(absent).To(BeTrue(),
			"the map-only deterministic scenario tag must be absent from the runner repository: no scenario image was built")

		// 7. The mounted entrypoint actually ran and returned a result (the
		// base-digest Pod persisted at least one attempt row with the
		// recipe's fixture values and the unchanged seed provenance).
		verifyResultStreamProvenance(artifactProject, scenarioID, "6", "5", "9", "120", 1006, 1)
	})

	// Accepts the combined outcome (recipe 7): the accepted row stores the
	// generated digest reference from the authorized runner repository AND
	// the one-file map data, the ConfigMap carries exactly the persisted
	// scenario.json, the effective Job keeps the generated image entrypoint
	// (no injected command) with the two reserved read-only mounts, and the
	// registry proves the tag-to-digest identity. The mounted inputs are
	// actually consumed: the generated image bakes no competing scenario
	// copy, so every Result row carries the recipe's recognizable fixture
	// values only if the mounted scenario.json was read.
	It("accepts the combined outcome: generated digest and consumed mounted inputs", func() {
		// 1. Wait until the accepted outcome is persisted (the image-bearing
		// combined mode gates on the BuildKit build+push).
		Eventually(func() string {
			return queryDatabase(fmt.Sprintf(
				"SELECT ss.state FROM scenario_status ss JOIN project p ON p.id=ss.project_id WHERE p.project_name='%s' AND ss.priority=3 ORDER BY ss.id",
				artifactProject))
		}, 8*time.Minute, 5*time.Second).Should(Or(Equal("InProcessing"), Equal("PostProcessing"), Equal("Finished")),
			"the combined scenario must leave StartingRunners (accepted outcome persisted)")

		scenarioID, mode, image, configMapNULL, ok := artifactScenarioRow(artifactProject, 3)
		Expect(ok).To(BeTrue())
		artBothScenarioID = scenarioID
		artBothAcceptedImage = image
		Expect(mode).To(Equal("both"))
		Expect(configMapNULL).To(BeFalse(), "the combined outcome must store the accepted configmap data")
		Expect(image).To(HavePrefix(artifactRunnerRepo+"@sha256:"),
			"the combined mode must carry the generated digest reference; got %q", image)
		Expect(image).NotTo(Equal(artifactBaseImage))

		// 2. The persisted map: exactly the one file scenario.json (the
		// image owns the code; the map carries only the non-secret scenario
		// parameters — no competing baked copy exists in the image).
		Expect(artifactMapKeys(artifactProject, scenarioID)).To(Equal("scenario.json"),
			"the combined-mode configmap must carry exactly scenario.json")
		scenario := artifactScenarioJSON(artifactProject, scenarioID)
		Expect(scenario).To(HaveLen(5))
		Expect(scenario["scenario_id"]).To(Equal(scenarioID))
		Expect(scenario["parameterset_id"]).To(Equal(7))
		Expect(scenario["arrival_rate"]).To(Equal(4))
		Expect(scenario["service_rate"]).To(Equal(8))
		Expect(scenario["run_duration"]).To(Equal(100))

		// 3. The ConfigMap: the deterministic immutable, experiment-owned map
		// with exactly the one accepted filename and value-identical data
		// (per-key md5 of the live value against the persisted JSONB).
		artBothValueDigests = artifactMapValueDigests(artifactProject, scenarioID)
		cm := getArtifactConfigMap(ctx, k8sClient, namespace, artifactProject, artifactUID, scenarioID, 1, []string{"scenario.json"})
		artBothConfigMapUID = cm.UID
		Expect(valueDigest(cm.Data["scenario.json"])).To(Equal(artBothValueDigests["scenario.json"]),
			"the ConfigMap scenario.json must be byte-identical to the persisted configmap data")

		// 4. The effective Job: the accepted generated digest, the generated
		// image entrypoint (no injected command), and the two reserved
		// read-only mounts.
		job := runnerJobByName(ctx, k8sClient, namespace, artifactUID, scenarioID, 1, 1)
		runner := runnerContainer(job)
		Expect(runner.Image).To(Equal(image))
		Expect(runner.Command).To(BeEmpty(),
			"the combined-mode runner must keep the generated image entrypoint (no injected command)")
		Expect(runner.Args).To(BeEmpty())
		verifyFileBearingMounts(job, artifactConfigMapName(artifactUID, scenarioID, 1), artifactProject+"-resultdb-sct")

		// 5. Registry proof: the accepted digest is published, and the
		// deterministic push tag resolves to exactly that digest.
		probe := artifactRegistryProbe(artifactRunnerRepo)
		ref := strings.TrimPrefix(image, artifactRunnerRepo+"@")
		digest, absent, err := probe.manifestDigest(ref)
		Expect(err).NotTo(HaveOccurred())
		Expect(absent).To(BeFalse(), "the accepted combined-mode digest must be published in the authorized runner repository")
		Expect(digest).To(Equal("sha256:" + strings.TrimPrefix(ref, "sha256:")))
		tagDigest, absent, err := probe.manifestDigest("runner-" + artifactUIDPrefix(string(artifactUID)) + "-s" + fmt.Sprintf("%d", scenarioID) + "-a1")
		Expect(err).NotTo(HaveOccurred())
		Expect(absent).To(BeFalse(), "the combined-mode deterministic scenario tag must be present")
		Expect(tagDigest).To(Equal(digest),
			"the deterministic tag must resolve to the accepted digest")

		// 6. The mounted inputs are actually consumed: at least one Result row
		// carries the recipe's recognizable fixture values (arrival 4,
		// service 8, duration 100) — impossible without reading the mounted
		// scenario.json, since the generated image bakes no competing copy.
		verifyResultStreamProvenance(artifactProject, scenarioID, "7", "4", "8", "100", 1007, 1)
	})

	// Proves the adaptive-wave reuse contract: each file-bearing scenario
	// tops up through a later runner round (multiple completions), and every
	// round's Job references the one deterministic immutable map (the same
	// simcfg name, the same ConfigMap UID, the same content, the same
	// accepted image) — the map is never rebuilt, republished, or replaced
	// across waves.
	It("reuses one immutable map across later waves", func() {
		for _, tc := range []struct {
			priority   int
			uidVar     *types.UID
			image      string
			digestsVar *map[string]string
		}{
			{2, &artMapConfigMapUID, artMapAcceptedImage, &artMapValueDigests},
			{3, &artBothConfigMapUID, artBothAcceptedImage, &artBothValueDigests},
		} {
			By(fmt.Sprintf("scenario priority %d", tc.priority))
			// 1. The natural top-up lands: the scenario reaches a later
			// runner round (multiple completions across waves).
			var scenarioID int
			Eventually(func() bool {
				row := queryDatabase(fmt.Sprintf(
					"SELECT ss.id, ss.runner_round FROM scenario_status ss JOIN project p ON p.id=ss.project_id WHERE p.project_name='%s' AND ss.priority=%d",
					artifactProject, tc.priority))
				parts := strings.SplitN(row, "|", 2)
				if len(parts) != 2 {
					return false
				}
				_, err := fmt.Sscanf(parts[0], "%d", &scenarioID)
				if err != nil {
					return false
				}
				round, err := strconv.Atoi(parts[1])
				return err == nil && round >= 2
			}, 10*time.Minute, 5*time.Second).Should(BeTrue(),
				"the priority-%d scenario must reach a later runner round (the adaptive top-up)", tc.priority)

			// 2. Exactly one artifact ConfigMap for the scenario, with the
			// recorded UID (the map is not replaced across waves).
			maps := &corev1.ConfigMapList{}
			Expect(k8sClient.List(ctx, maps,
				client.InNamespace(namespace),
				client.MatchingLabels{
					"experiment.cbse.terministic.de/project":     artifactProject,
					"experiment.cbse.terministic.de/scenario-id": fmt.Sprintf("%d", scenarioID),
				})).To(Succeed())
			Expect(maps.Items).To(HaveLen(1),
				"exactly one artifact ConfigMap must exist for the scenario across all waves")
			Expect(maps.Items[0].UID).To(Equal(*tc.uidVar),
				"the artifact ConfigMap must be the same object across later waves (UID unchanged)")

			// 3. Every round's Job references the same deterministic map, and
			// keeps the accepted image across waves. Seeing the persisted
			// round advance (step 1) is not proof the later-wave Job exists
			// yet: the round is claimed before its Job is created, so
			// bound-wait for the exact expected later-wave Job instead of
			// taking a one-shot list snapshot.
			wantMapName := artifactConfigMapName(artifactUID, scenarioID, 1)
			wantJobName := runnerJobName(artifactUID, scenarioID, 1, 2)
			var jobs []batchv1.Job
			Eventually(func() bool {
				listed := runnerJobsForScenario(ctx, k8sClient, namespace, artifactProject, fmt.Sprintf("%d", scenarioID))
				for i := range listed {
					if listed[i].Name == wantJobName {
						jobs = listed
						return true
					}
				}
				return false
			}, 5*time.Minute, 2*time.Second).Should(BeTrue(),
				"the exact expected later-wave Job %s must exist for the scenario", wantJobName)
			Expect(jobs).NotTo(BeEmpty())
			for i := range jobs {
				job := &jobs[i]
				Expect(job.Spec.Template.Labels["experiment.cbse.terministic.de/runner-round"]).NotTo(BeEmpty())
				found := false
				for _, volume := range job.Spec.Template.Spec.Volumes {
					if volume.Name == "cbse-runner-config" && volume.ConfigMap != nil {
						Expect(volume.ConfigMap.Name).To(Equal(wantMapName),
							"every round's Job must reference the one deterministic artifact ConfigMap")
						found = true
					}
				}
				Expect(found).To(BeTrue(), "round Job %s must carry the artifact ConfigMap volume", job.Name)
				Expect(runnerContainer(job).Image).To(Equal(tc.image),
					"round Job %s must keep the accepted image across waves", job.Name)
			}

			// 4. The persisted configmap data is unchanged (same key set, same
			// per-key value digests) — no later wave rewrites the accepted
			// outcome.
			current := artifactMapValueDigests(artifactProject, scenarioID)
			Expect(current).To(BeEquivalentTo(*tc.digestsVar),
				"the persisted configmap value digests must be unchanged across later waves")
		}
	})

	// Verifies the non-root, read-only, and credential-free runner contract
	// across all three modes: every effective Job's Pod template carries the
	// deterministic runner ServiceAccount, the disabled token automount,
	// the Never restart policy, the RuntimeDefault seccomp profile, and the
	// non-root least-privilege container security; the round-1 Pods actually
	// completed (Succeeded); and the persisted ConfigMap data is credential-
	// free and drift-free against the live ConfigMap objects.
	It("verifies the non-root, read-only, and credential-free runner contract in all three modes", func() {
		uidPrefix := artifactUIDPrefix(string(artifactUID))
		for _, tc := range []struct {
			priority    int
			scenarioID  int
			roundReps   int
			fileBearing bool
		}{
			{1, artImageScenarioID, 40, false},
			{2, artMapScenarioID, 1, true},
			{3, artBothScenarioID, 1, true},
		} {
			By(fmt.Sprintf("mode priority %d", tc.priority))
			job := runnerJobByName(ctx, k8sClient, namespace, artifactUID, tc.scenarioID, 1, 1)
			verifyNonRootRunnerPod(job, uidPrefix)
			if tc.fileBearing {
				verifyFileBearingMounts(job, artifactConfigMapName(artifactUID, tc.scenarioID, 1), artifactProject+"-resultdb-sct")
			}

			// The round-1 Pods actually completed (the Pod-level proof of the
			// non-root execution: every completion index of the round has a
			// Succeeded Pod whose template carries the asserted security
			// contract; the count, not the whole list, so a transiently
			// replaced Pod's failed predecessor cannot mask the proof).
			Eventually(func() int {
				pods := &corev1.PodList{}
				if err := k8sClient.List(ctx, pods,
					client.InNamespace(namespace),
					client.MatchingLabels{
						"experiment.cbse.terministic.de/project":      artifactProject,
						"experiment.cbse.terministic.de/scenario-id":  fmt.Sprintf("%d", tc.scenarioID),
						"experiment.cbse.terministic.de/runner-round": "1",
					}); err != nil {
					return 0
				}
				n := 0
				for i := range pods.Items {
					if pods.Items[i].Status.Phase == corev1.PodSucceeded {
						n++
					}
				}
				return n
			}, 5*time.Minute, 2*time.Second).Should(BeNumerically(">=", tc.roundReps),
				"the round-1 Pods of the priority-%d scenario must complete every completion index", tc.priority)
		}

		// The credential boundary on the live ConfigMap objects: their data is
		// drift-free against the persisted configmap (per-key value digests)
		// and carries no connection or registry material.
		for _, tc := range []struct {
			scenarioID   int
			valueDigests map[string]string
		}{
			{artMapScenarioID, artMapValueDigests},
			{artBothScenarioID, artBothValueDigests},
		} {
			cm := &corev1.ConfigMap{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: artifactConfigMapName(artifactUID, tc.scenarioID, 1)}, cm)).To(Succeed())
			Expect(cm.Data).To(HaveLen(len(tc.valueDigests)))
			for key, data := range cm.Data {
				Expect(valueDigest(data)).To(Equal(tc.valueDigests[key]),
					"the live ConfigMap value for %s must be drift-free against the persisted configmap", key)
			}
		}
		for _, scenarioID := range []int{artMapScenarioID, artBothScenarioID} {
			Expect(artifactMapHasKey(artifactProject, scenarioID, "resultdb.json")).To(BeFalse(),
				"the accepted configmap must never carry a resultdb.json file")
			for _, marker := range []string{"smoke", artifactProject + "-resultdb-svc", artifactRunnerRepo, "cbse-registry-auth"} {
				Expect(artifactMapValueAbsent(artifactProject, scenarioID, marker)).To(BeTrue(),
					"the accepted configmap for scenario %d must be free of the credential-boundary marker %q", scenarioID, marker)
			}
		}
	})

	// Converges the three artifact-mode scenarios and verifies the
	// per-mode final bookkeeping (the image scenario single-wave, the two
	// loop-path scenarios naturally topped up), the full deterministic
	// seed provenance over every Result row in every mode (the unchanged
	// seed contract: root seed, scenario seed, derivation and RNG ids, and
	// the independent effective-seed calculation), and persists the
	// credential-free mode-matrix receipt.
	It("converges the three artifact-mode scenarios with unchanged seed provenance", func() {
		// 1. Convergence: all three scenarios reach the terminal Finished
		// state.
		Eventually(func() string {
			return queryDatabase(fmt.Sprintf(
				"SELECT COUNT(*) FROM scenario_status ss JOIN project p ON p.id=ss.project_id WHERE p.project_name='%s' AND ss.state='Finished'",
				artifactProject))
		}, 10*time.Minute, 5*time.Second).Should(Equal("3"),
			"not all three artifact-mode scenarios reached Finished within 10 minutes (inspect SM/PPS logs and the runner Jobs)")

		// 2. Per-mode bookkeeping: the image scenario stays single-wave
		// (met-path shape); the configmap and both scenarios show the
		// natural top-up (runner_round >= 2, computed > 1, final wave bounded
		// by the experiment's -max-runners-per-round 30 cap).
		bookkeeping := func(priority int) (scenarioID, runnerRound, roundReps, computedReps int) {
			row := queryDatabase(fmt.Sprintf(
				"SELECT ss.id, ss.runner_round, ss.round_reps, ss.number_of_computed_reps FROM scenario_status ss JOIN project p ON p.id=ss.project_id WHERE p.project_name='%s' AND ss.priority=%d",
				artifactProject, priority))
			Expect(row).NotTo(HavePrefix("query-error"))
			parts := strings.Split(row, "|")
			Expect(parts).To(HaveLen(4), "malformed bookkeeping row %q", row)
			_, err := fmt.Sscanf(parts[0], "%d", &scenarioID)
			Expect(err).NotTo(HaveOccurred())
			runnerRound, err = strconv.Atoi(parts[1])
			Expect(err).NotTo(HaveOccurred())
			roundReps, err = strconv.Atoi(parts[2])
			Expect(err).NotTo(HaveOccurred())
			computedReps, err = strconv.Atoi(parts[3])
			Expect(err).NotTo(HaveOccurred())
			return
		}
		_, imageRound, imageRoundReps, imageComputed := bookkeeping(1)
		Expect(imageRound).To(Equal(1), "the image scenario must stay single-wave (met path)")
		Expect(imageRoundReps).To(Equal(40))
		Expect(imageComputed).To(Equal(40))
		for _, priority := range []int{2, 3} {
			_, loopRound, loopRoundReps, loopComputed := bookkeeping(priority)
			Expect(loopRound).To(BeNumerically(">=", 2),
				"the priority-%d loop-path scenario must show the natural top-up", priority)
			Expect(loopComputed).To(BeNumerically(">", 1))
			Expect(loopRoundReps).To(BeNumerically("<=", 30),
				"the priority-%d final wave exceeds the -max-runners-per-round 30 cap", priority)
		}

		// 3. The final accepted outcomes per mode: the image mode stores the
		// generated digest with SQL NULL config; the map-only mode stores the
		// exact base digest with the configmap; the combined mode stores the
		// generated digest with the configmap.
		imageID, imageMode, imageRef, imageNULL, ok := artifactScenarioRow(artifactProject, 1)
		Expect(ok).To(BeTrue())
		Expect(imageMode).To(Equal("image"))
		Expect(imageRef).To(HavePrefix(artifactRunnerRepo + "@sha256:"))
		Expect(imageNULL).To(BeTrue())
		Expect(imageID).To(Equal(artImageScenarioID))
		Expect(imageRef).To(Equal(artImageAcceptedImage))
		mapID, mapMode, mapRef, mapNULL, ok := artifactScenarioRow(artifactProject, 2)
		Expect(ok).To(BeTrue())
		Expect(mapMode).To(Equal("configmap"))
		Expect(mapRef).To(Equal(artifactBaseImage))
		Expect(mapNULL).To(BeFalse())
		Expect(mapID).To(Equal(artMapScenarioID))
		Expect(mapRef).To(Equal(artMapAcceptedImage))
		bothID, bothMode, bothRef, bothNULL, ok := artifactScenarioRow(artifactProject, 3)
		Expect(ok).To(BeTrue())
		Expect(bothMode).To(Equal("both"))
		Expect(bothRef).To(HavePrefix(artifactRunnerRepo + "@sha256:"))
		Expect(bothNULL).To(BeFalse())
		Expect(bothID).To(Equal(artBothScenarioID))
		Expect(bothRef).To(Equal(artBothAcceptedImage))

		// 4. The full deterministic seed provenance over every Result row in
		// every mode (unchanged seed contract: the root seed equals the CR
		// pin and the project snapshot, the scenario seed equals the Detail
		// DB value, the derivation and RNG ids are exact, and every
		// effective seed equals the independent Go calculation).
		detailSeedByParameterset := map[string]int64{}
		for _, parametersetID := range []string{"5", "6", "7"} {
			row := queryDetailDatabaseFor(artifactProject,
				"SELECT scenario_seed FROM public.simulation_parameters WHERE parameterset_id="+parametersetID)
			Expect(row).NotTo(HavePrefix("query-error"))
			seed, err := strconv.ParseInt(row, 10, 64)
			Expect(err).NotTo(HaveOccurred())
			detailSeedByParameterset[parametersetID] = seed
		}
		for _, tc := range []struct {
			scenarioID   int
			parameterset string
			fixture      string
		}{
			{artImageScenarioID, "5", "4|8|100"},
			{artMapScenarioID, "6", "5|9|120"},
			{artBothScenarioID, "7", "4|8|100"},
		} {
			By(fmt.Sprintf("scenario %d (parameterset %s)", tc.scenarioID, tc.parameterset))
			ssRow := queryDatabase(fmt.Sprintf(
				"SELECT ss.scenario_seed, ss.recipe_info->>'parameterset_id' FROM scenario_status ss WHERE ss.id=%d", tc.scenarioID))
			Expect(ssRow).NotTo(HavePrefix("query-error"))
			ssCols := strings.Split(ssRow, "|")
			Expect(ssCols).To(HaveLen(2))
			coreScenarioSeed, err := strconv.ParseInt(ssCols[0], 10, 64)
			Expect(err).NotTo(HaveOccurred())
			Expect(coreScenarioSeed).To(Equal(detailSeedByParameterset[ssCols[1]]),
				"scenario %d: the Core DB scenario snapshot must equal the Detail DB value", tc.scenarioID)

			tableName := fmt.Sprintf("scenario_%d_results", tc.scenarioID)
			physicalRows, err := parseAttemptRows(queryResultDatabaseFor(artifactProject, fmt.Sprintf(
				"SELECT id, replication_index, result FROM %s ORDER BY replication_index ASC, id ASC", tableName)))
			Expect(err).NotTo(HaveOccurred())
			computedReps := bookkeepingByScenario(artifactProject, tc.scenarioID)
			Expect(len(physicalRows)).To(BeNumerically(">=", computedReps),
				"scenario %d: physical row count %d < number_of_computed_reps %d", tc.scenarioID, len(physicalRows), computedReps)
			canonical, conflicts := normalizeAttemptRows(physicalRows)
			Expect(conflicts).To(BeEmpty(),
				"scenario %d: the reference normalization must not report conflicts for the real attempts; conflicts: %v", tc.scenarioID, conflicts)
			Expect(canonical).To(HaveLen(computedReps))
			for i, row := range canonical {
				Expect(row.replicationIndex).To(BeNumerically("==", i),
					"scenario %d: canonical replication indices must be exactly contiguous 0..N-1", tc.scenarioID)
			}

			fieldRows := queryResultDatabaseFor(artifactProject, fmt.Sprintf(
				"SELECT replication_index, result->>'replication_index', result->>'parameterset_id', result->>'arrival_rate', result->>'service_rate', result->>'run_duration', result->>'root_seed', result->>'scenario_seed', result->>'seed_derivation', result->>'rng_algorithm', result->>'effective_seed' FROM %s ORDER BY replication_index ASC, id ASC",
				tableName))
			Expect(fieldRows).NotTo(HavePrefix("query-error"))
			lines := strings.Split(fieldRows, "\n")
			Expect(lines).To(HaveLen(len(physicalRows)))
			seeds := map[int64]uint64{}
			for _, line := range lines {
				cols := strings.Split(line, "|")
				Expect(cols).To(HaveLen(11), "scenario %d: malformed field row %q", tc.scenarioID, line)
				columnIndex, err := strconv.ParseInt(cols[0], 10, 64)
				Expect(err).NotTo(HaveOccurred())
				Expect(cols[1]).To(Equal(cols[0]),
					"scenario %d: attempt JSON replication_index %q must equal the table column %q", tc.scenarioID, cols[1], cols[0])
				Expect(cols[2]).To(Equal(tc.parameterset),
					"scenario %d: parameterset_id mismatch: got %q want %q", tc.scenarioID, cols[2], tc.parameterset)
				Expect(cols[3]+"|"+cols[4]+"|"+cols[5]).To(Equal(tc.fixture),
					"scenario %d: the result row must carry the recipe's fixture parameters; got %q", tc.scenarioID, cols[3]+"|"+cols[4]+"|"+cols[5])
				Expect(cols[6]).To(Equal("123456789"),
					"scenario %d: result root_seed must equal the canonical fixture root seed", tc.scenarioID)
				Expect(cols[7]).To(Equal(ssCols[0]),
					"scenario %d: result scenario_seed must equal the Core DB scenario snapshot", tc.scenarioID)
				Expect(cols[8]).To(Equal("cbse-sha256-u63-v1"),
					"scenario %d: seed_derivation must be exact", tc.scenarioID)
				Expect(cols[9]).To(Equal("python-random-mt19937"),
					"scenario %d: rng_algorithm must be exact", tc.scenarioID)
				actualSeed, err := strconv.ParseUint(cols[10], 10, 64)
				Expect(err).NotTo(HaveOccurred())
				expectedSeed := expectedEffectiveSeed(123456789, coreScenarioSeed, columnIndex)
				Expect(actualSeed).To(Equal(expectedSeed),
					"scenario %d: effective_seed %d for index %d must equal the independent Go calculation %d", tc.scenarioID, actualSeed, columnIndex, expectedSeed)
				if seen, ok := seeds[columnIndex]; ok {
					Expect(seen).To(Equal(actualSeed),
						"scenario %d: same-index attempts must derive the same effective seed", tc.scenarioID)
				}
				seeds[columnIndex] = actualSeed
			}
			distinct := map[uint64]struct{}{}
			for index, seed := range seeds {
				Expect(distinct).NotTo(HaveKey(seed),
					"scenario %d: effective seed %d (index %d) is not distinct across indices", tc.scenarioID, seed, index)
				distinct[seed] = struct{}{}
			}
			Expect(len(seeds)).To(Equal(computedReps),
				"scenario %d: one canonical effective seed per contiguous index is required", tc.scenarioID)
		}

		// 5. The credential-free mode-matrix receipt (mode, references,
		// counts, and the deterministic map names — no file bodies,
		// no Secret payloads, no private infrastructure beyond the
		// already-public image references).
		writeExperimentStatusArtifact("artifact-mode-receipt.txt", fmt.Sprintf(
			"root_seed=123456789\nseed_derivation=cbse-sha256-u63-v1\n"+
				"mode=image scenario=%d container_image=%s configmap=absent\n"+
				"mode=configmap scenario=%d container_image=%s configmap=%s\n"+
				"mode=both scenario=%d container_image=%s configmap=%s\n",
			artImageScenarioID, artImageAcceptedImage,
			artMapScenarioID, artMapAcceptedImage, artifactConfigMapName(artifactUID, artMapScenarioID, 1),
			artBothScenarioID, artBothAcceptedImage, artifactConfigMapName(artifactUID, artBothScenarioID, 1)))
	})

	// Proves the cross-experiment isolation and the owner-scoped cleanup:
	// every simcfg-* artifact ConfigMap in the namespace belongs to the
	// artifact experiment (the green experiment is image-only and owns
	// none), and deleting the artifact experiment removes its complete owned
	// set — the artifact maps included — plus its persisted rows, leaving no
	// leaked objects and the green experiment untouched.
	It("isolates the artifact maps across experiments and cleans up on deletion", func() {
		if os.Getenv("CBSE_RETAIN_RESOURCES") == "1" {
			Skip("retained E2E run requested; leaving the artifact-mode experiment and its resources intact")
		}

		// 1. Isolation: every simcfg-* ConfigMap in the namespace belongs to
		// the artifact experiment (deterministic names are UID-scoped, and
		// the label/owner verification is the live proof).
		all := &corev1.ConfigMapList{}
		Expect(k8sClient.List(ctx, all, client.InNamespace(namespace))).To(Succeed())
		var simcfg []corev1.ConfigMap
		for i := range all.Items {
			if strings.HasPrefix(all.Items[i].Name, "simcfg-") {
				simcfg = append(simcfg, all.Items[i])
			}
		}
		Expect(simcfg).To(HaveLen(2),
			"exactly the two accepted artifact maps must exist in the namespace")
		for i := range simcfg {
			cm := &simcfg[i]
			Expect(cm.Labels["experiment.cbse.terministic.de/project"]).To(Equal(artifactProject),
				"the artifact ConfigMap %s must be labeled for the artifact experiment", cm.Name)
			Expect(cm.Labels["experiment.cbse.terministic.de/experiment-uid"]).To(Equal(string(artifactUID)))
			owned := false
			for _, ref := range cm.OwnerReferences {
				if ref.Kind == "SimulationExperiment" && ref.Name == artifactProject && ref.UID == artifactUID {
					owned = true
				}
			}
			Expect(owned).To(BeTrue(), "the artifact ConfigMap %s must be owned by the artifact experiment", cm.Name)
		}

		// 2. The green experiment produced no configmap (its recipes are
		// image mode, explicit or omitted): every green scenario row stores
		// SQL NULL.
		Expect(queryDatabase(fmt.Sprintf(
			"SELECT COUNT(*) FROM scenario_status ss JOIN project p ON p.id=ss.project_id WHERE p.project_name='%s' AND ss.configmap IS NOT NULL",
			project))).To(Equal("0"),
			"the green experiment must store no configmap data (image mode only)")

		// 3. The owner-scoped cleanup: the user deletes the artifact
		// experiment while the Scenario Manager is alive, and the complete
		// owned set disappears — the two artifact maps included (the owner
		// cascade over the experiment-owned maps) — with the persisted rows
		// cascade-deleted and no leaked objects.
		key := types.NamespacedName{Namespace: namespace, Name: artifactProject}
		Expect(k8sClient.Delete(ctx, &experimentalpha4.SimulationExperiment{ObjectMeta: metav1.ObjectMeta{Name: artifactProject, Namespace: namespace}})).To(Succeed())
		Eventually(func() bool {
			err := k8sClient.Get(ctx, key, &experimentalpha4.SimulationExperiment{})
			if !apierrors.IsNotFound(err) {
				return false
			}
			for _, state := range observeOwnedChildren(ctx, k8sClient, namespace, artifactProject, artifactUID) {
				if state.state != "absent" {
					return false
				}
			}
			remaining := &corev1.ConfigMapList{}
			if err := k8sClient.List(ctx, remaining, client.InNamespace(namespace)); err != nil {
				return false
			}
			for i := range remaining.Items {
				if strings.HasPrefix(remaining.Items[i].Name, "simcfg-") {
					return false
				}
			}
			jobs := &batchv1.JobList{}
			if err := k8sClient.List(ctx, jobs,
				client.InNamespace(namespace),
				client.MatchingLabels{"experiment.cbse.terministic.de/project": artifactProject}); err != nil {
				return false
			}
			return len(jobs.Items) == 0
		}, 120*time.Second, 2*time.Second).Should(BeTrue(),
			"the GC cascade did not remove the artifact experiment, its owned set, its artifact maps, and its runner Jobs within 120 seconds")
		Eventually(func() string {
			return queryDatabase(fmt.Sprintf("SELECT COUNT(*) FROM project WHERE project_name='%s'", artifactProject))
		}, 120*time.Second, 2*time.Second).Should(Equal("0"))
		Expect(queryDatabase(fmt.Sprintf(
			"SELECT COUNT(*) FROM scenario_status ss JOIN project p ON p.id=ss.project_id WHERE p.project_name='%s'",
			artifactProject))).To(Equal("0"),
			"the artifact project's scenario rows must be cascade-deleted with the project row")

		// 4. The green experiment is untouched: its owned set persists (the
		// final GC spec below owns its deletion).
		greenStates := observeOwnedChildren(ctx, k8sClient, namespace, project, func() types.UID {
			green := &experimentalpha4.SimulationExperiment{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: project}, green)).To(Succeed())
			return green.UID
		}())
		for _, state := range greenStates {
			Expect(state.state).To(Equal("present"),
				"the green experiment's owned %s %s must persist across the artifact cleanup", state.kind, state.name)
		}
	})

	// Verifies a metadata-only update (an annotation timestamp) is reconciled
	// idempotently: the operator does not create duplicate owned Deployments,
	// so the project-labeled Deployment count stays at five (detaildb,
	// resultdb, translator, PPS, and EDS).
	It("reconciles an idempotent metadata update without duplicating children", func() {
		key := types.NamespacedName{Namespace: namespace, Name: project}
		experiment := &experimentalpha4.SimulationExperiment{}
		Expect(k8sClient.Get(ctx, key, experiment)).To(Succeed())
		if experiment.Annotations == nil {
			experiment.Annotations = map[string]string{}
		}
		experiment.Annotations["cbse.terministic.de/idempotence-check"] = time.Now().UTC().Format(time.RFC3339Nano)
		Expect(k8sClient.Update(ctx, experiment)).To(Succeed())

		Consistently(func(g Gomega) {
			deployments := &appsv1.DeploymentList{}
			g.Expect(k8sClient.List(ctx, deployments, client.InNamespace(namespace), client.MatchingLabels{
				"experiment.cbse.terministic.de/project": project,
			})).To(Succeed())
			g.Expect(deployments.Items).To(HaveLen(5))
		}, 10*time.Second, time.Second).Should(Succeed())
	})

	// Proves the pre-creation validation gate live (FEATURE.md D1, Error
	// flavor 1): the builder deep-copies the live green experiment's CR and
	// applies exactly one red delta - translator.image as a tag-form
	// reference without a digest - so validateExperiment rejects the
	// experiment before any component is created. The spec asserts the Error
	// phase with the digest-form message, zero owned children (the full
	// owned-suffix set enumerated the way the InProgress spec does),
	// stickiness across an annotation-triggered reconcile (the parked Error
	// phase never re-transitions and no child appears), and the CR's own
	// removal on user deletion. The green experiment is read by the builder
	// and never touched.
	It("lands a tag-form translator.image in Error before any component exists", func() {
		redName := project + "-errval"
		redKey := types.NamespacedName{Namespace: namespace, Name: redName}

		// Builder: deep-copy the live green experiment, rename, apply the
		// single red delta (a tag without a digest on translator.image),
		// create.
		red := buildRedExperiment(ctx, k8sClient, types.NamespacedName{Namespace: namespace, Name: project}, redName)
		red.Spec.Translator.Image = errValImage
		Expect(k8sClient.Create(ctx, red)).To(Succeed())

		// 1. The pre-creation gate: the phase is Error and the message names
		// the image validation (the digest-form error). Phase and message
		// land in one status patch, so both are read from the same observed
		// object.
		var phase, message string
		Eventually(func(g Gomega) bool {
			experiment := &experimentalpha4.SimulationExperiment{}
			g.Expect(k8sClient.Get(ctx, redKey, experiment)).To(Succeed())
			if experiment.Status.Phase != "Error" {
				return false
			}
			phase = experiment.Status.Phase
			message = experiment.Status.Message
			return true
		}, 2*time.Minute, 2*time.Second).Should(BeTrue(),
			"the Validation-Error experiment did not reach Error within 2 minutes")

		Expect(message).To(ContainSubstring("translator.image"),
			"the Error message must name the translator.image validation; got %q", message)
		Expect(message).To(ContainSubstring(errValImage),
			"the Error message must name the offending reference; got %q", message)
		Expect(message).To(ContainSubstring("must be an OCI digest reference in the exact form name@sha256:<64 lowercase hex>"),
			"the Error message must carry the digest-form rejection; got %q", message)

		// 2. Zero children: the validation failed before any component was
		// created. Enumerate the owned-suffix set the way the InProgress
		// spec does (per kind, per suffix) and assert every owned name -
		// including the PPS Deployment and Service and the deterministic
		// runner ServiceAccount - is absent.
		states := observeOwnedChildren(ctx, k8sClient, namespace, redName, red.UID)
		for _, state := range states {
			Expect(state.state).To(Equal("absent"),
				"owned %s %s must not exist: the validation gate failed before any component was created", state.kind, state.name)
		}

		// 3. Stickiness: an annotation-triggered reconcile (the same trigger
		// as the idempotent-metadata spec) parks on the Error phase - the
		// operator never re-transitions a parked phase - and no child
		// appears.
		Expect(k8sClient.Get(ctx, redKey, red)).To(Succeed())
		if red.Annotations == nil {
			red.Annotations = map[string]string{}
		}
		red.Annotations["cbse.terministic.de/error-validation-stickiness"] = time.Now().UTC().Format(time.RFC3339Nano)
		Expect(k8sClient.Update(ctx, red)).To(Succeed())

		Consistently(func(g Gomega) {
			experiment := &experimentalpha4.SimulationExperiment{}
			g.Expect(k8sClient.Get(ctx, redKey, experiment)).To(Succeed())
			g.Expect(experiment.Status.Phase).To(Equal("Error"),
				"the Error phase regressed under a follow-up reconcile")
			for _, state := range observeOwnedChildren(ctx, k8sClient, namespace, redName, red.UID) {
				g.Expect(state.state).To(Equal("absent"),
					"owned %s %s appeared under a follow-up reconcile", state.kind, state.name)
			}
		}, 30*time.Second, time.Second).Should(Succeed())

		// 4. Diagnostics artifact: persist the terminal evidence (phase,
		// message, the children inventory) under CBSE_ARTIFACT_DIR per the
		// suite's triage discipline.
		writeExperimentStatusArtifact("experiment-error-validation-status.txt", fmt.Sprintf(
			"experiment=%s\nphase=%s\nmessage=%s\nowned children:\n%s\n",
			redName, phase, message, ownedChildrenText(states),
		))

		// 5. Cleanup: the user deletes the red experiment and the CR goes
		// away (there are no children to cascade - the gate failed before
		// creation).
		Expect(k8sClient.Delete(ctx, red)).To(Succeed())
		Eventually(func() bool {
			err := k8sClient.Get(ctx, redKey, &experimentalpha4.SimulationExperiment{})
			return apierrors.IsNotFound(err)
		}, 90*time.Second, 2*time.Second).Should(BeTrue(),
			"the deleted Validation-Error experiment did not disappear within 90 seconds")
	})

	// Proves the mid-sequence provisioning failure live (FEATURE.md D1,
	// Error flavor 2, creation variant): a spec-created blocker Service
	// first holds a constant NodePort, then the builder deep-copies the live
	// green experiment's CR with exactly one red delta -
	// postProcessingService serviceType NodePort requesting that same port -
	// so the API server hard-rejects the PPS Service creation mid-sequence
	// ("provided port is already allocated") and reconcilePPS fails. The
	// spec asserts the Error phase with the rejection named, the partial
	// children persisting exactly per provisionComponents' order (detaildb
	// -> resultdb -> translator -> PPS: everything before the failing PPS
	// Service, report-only semantics with no auto-teardown), stickiness
	// across a follow-up reconcile, the GC cascade over the partial set on
	// user deletion, and the blocker fixture's own teardown. The green
	// experiment is read by the builder and never touched.
	It("lands a PPS NodePort conflict in Error with the partial child set persisting", func() {
		redName := project + "-errprov"
		redKey := types.NamespacedName{Namespace: namespace, Name: redName}

		// Fixture: the blocker Service holds the constant NodePort before the
		// red experiment requests it, so the conflict pre-exists the
		// provisioning attempt (FEATURE.md design pattern 2).
		blocker := &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{
				Name:      redName + "-blocker",
				Namespace: namespace,
			},
			Spec: corev1.ServiceSpec{
				Type:     corev1.ServiceTypeNodePort,
				Selector: map[string]string{"app": redName + "-blocker"},
				Ports: []corev1.ServicePort{{
					Name:     "blocker",
					Protocol: corev1.ProtocolTCP,
					Port:     8080,
					NodePort: errProvBlockerNodePort,
				}},
			},
		}
		Expect(k8sClient.Create(ctx, blocker)).To(Succeed())
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: blocker.Name}, blocker)).To(Succeed())
		Expect(blocker.Spec.Ports).To(HaveLen(1))
		Expect(blocker.Spec.Ports[0].NodePort).To(Equal(errProvBlockerNodePort),
			"the blocker Service must hold the constant NodePort %d", errProvBlockerNodePort)

		// Builder: deep-copy the live green experiment, rename, apply the
		// single red delta (the PPS requests the blocker's NodePort), create.
		red := buildRedExperiment(ctx, k8sClient, types.NamespacedName{Namespace: namespace, Name: project}, redName)
		nodePort := errProvBlockerNodePort
		red.Spec.PostProcessingService.ServiceType = experimentalpha4.ServiceTypeNodePort
		red.Spec.PostProcessingService.NodePort = &nodePort
		Expect(k8sClient.Create(ctx, red)).To(Succeed())

		// The expected partial state: provisionComponents reconciles
		// detaildb -> resultdb -> translator -> PPS -> EDS -> runner
		// ServiceAccount, and reconcilePPS creates the PPS Deployment before
		// its Service - so everything before the failing PPS Service exists
		// and everything after it (the EDS Deployment and Service, the runner
		// ServiceAccount) was never created.
		wantState := func(state ownedChildState) string {
			if state.name == redName+"-pps-svc" ||
				state.name == redName+"-eds" || state.name == redName+"-eds-svc" ||
				state.kind == "ServiceAccount" {
				return "absent"
			}
			return "present"
		}

		// 1. The mid-sequence failure: the API server rejects the PPS
		// Service creation and reconcilePPS fails, so the phase is Error
		// with the rejection named.
		var phase, message string
		Eventually(func(g Gomega) bool {
			experiment := &experimentalpha4.SimulationExperiment{}
			g.Expect(k8sClient.Get(ctx, redKey, experiment)).To(Succeed())
			if experiment.Status.Phase != "Error" {
				return false
			}
			phase = experiment.Status.Phase
			message = experiment.Status.Message
			return true
		}, 2*time.Minute, 2*time.Second).Should(BeTrue(),
			"the Provisioning-Error experiment did not reach Error within 2 minutes")

		Expect(message).To(ContainSubstring("reconcile PPS Service"),
			"the Error message must name the failing step; got %q", message)
		Expect(message).To(ContainSubstring("provided port is already allocated"),
			"the Error message must carry the API server's NodePort rejection; got %q", message)

		// 2. The partial child set persists (report-only semantics: no
		// auto-teardown): the two databases' Deployments, Services, and
		// Secrets, the translator ConfigMap, Deployment, and Service, and
		// the PPS Deployment all exist; the PPS Service and the runner
		// ServiceAccount were never created.
		states := observeOwnedChildren(ctx, k8sClient, namespace, redName, red.UID)
		for _, state := range states {
			Expect(state.state).To(Equal(wantState(state)),
				"owned %s %s is %s, want %s: the partial set is everything before the failing PPS Service",
				state.kind, state.name, state.state, wantState(state))
		}

		// 3. Stickiness: an annotation-triggered reconcile (the same trigger
		// as the idempotent-metadata spec) parks on the Error phase and
		// leaves the partial set untouched.
		Expect(k8sClient.Get(ctx, redKey, red)).To(Succeed())
		if red.Annotations == nil {
			red.Annotations = map[string]string{}
		}
		red.Annotations["cbse.terministic.de/error-provisioning-stickiness"] = time.Now().UTC().Format(time.RFC3339Nano)
		Expect(k8sClient.Update(ctx, red)).To(Succeed())

		Consistently(func(g Gomega) {
			experiment := &experimentalpha4.SimulationExperiment{}
			g.Expect(k8sClient.Get(ctx, redKey, experiment)).To(Succeed())
			g.Expect(experiment.Status.Phase).To(Equal("Error"),
				"the Error phase regressed under a follow-up reconcile")
			for _, state := range observeOwnedChildren(ctx, k8sClient, namespace, redName, red.UID) {
				g.Expect(state.state).To(Equal(wantState(state)),
					"owned %s %s changed to %s across a follow-up reconcile; the partial set must stay untouched",
					state.kind, state.name, state.state)
			}
		}, 30*time.Second, time.Second).Should(Succeed())

		// 4. Diagnostics artifact: persist the terminal evidence (phase,
		// message, the partial-children inventory) under CBSE_ARTIFACT_DIR
		// per the suite's triage discipline.
		writeExperimentStatusArtifact("experiment-error-provisioning-status.txt", fmt.Sprintf(
			"experiment=%s\nphase=%s\nmessage=%s\nowned children:\n%s\n",
			redName, phase, message, ownedChildrenText(states),
		))

		// 5. The GC cascade over the partial set: the user deletes the red
		// experiment and every owned child - the partial set included -
		// disappears via the owner-reference cascade.
		Expect(k8sClient.Delete(ctx, red)).To(Succeed())
		Eventually(func() bool {
			err := k8sClient.Get(ctx, redKey, &experimentalpha4.SimulationExperiment{})
			if !apierrors.IsNotFound(err) {
				return false
			}
			for _, state := range observeOwnedChildren(ctx, k8sClient, namespace, redName, red.UID) {
				if state.state != "absent" {
					return false
				}
			}
			return true
		}, 90*time.Second, 2*time.Second).Should(BeTrue(),
			"the GC cascade did not remove the red experiment and its partial child set within 90 seconds")

		// 6. Teardown the blocker Service: the spec's own fixture, never an
		// owned child - the cascade above must not have touched it.
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: blocker.Name}, blocker)).To(Succeed())
		Expect(k8sClient.Delete(ctx, blocker)).To(Succeed())
		Eventually(func() bool {
			err := k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: blocker.Name}, &corev1.Service{})
			return apierrors.IsNotFound(err)
		}, 90*time.Second, 2*time.Second).Should(BeTrue(),
			"the blocker Service fixture did not disappear within 90 seconds")
	})

	// Proves the readiness watchdog live (FEATURE.md D1, flavor 3; ruling R):
	// the builder deep-copies the live green experiment's CR with exactly one
	// red delta - translator.image as a well-formed digest reference that
	// does not exist (a syntactically valid name@sha256:<64 hex> pointing at
	// an unreachable registry) - so the validation gate passes, provisioning
	// completes (the full child set exists), the translator image pull fails
	// observably, and the bounded-retry watchdog collects the per-retry
	// not-ready inventory across three counted retries spaced ~60s before
	// transitioning the experiment to Error with the aggregated per-retry
	// message. The spec asserts the Error phase with the aggregated message
	// (naming the translator and its observed failure, each retry labeled),
	// the full-but-not-ready child set (the databases healthy and probed
	// ready on the green images), stickiness across a follow-up reconcile,
	// the GC cascade over the complete owned set, and terminal-evidence
	// persistence. The green experiment is read by the builder and never
	// touched.
	It("drives an image-pull failure through the readiness watchdog to an aggregated Error", func() {
		redName := project + "-errready"
		redKey := types.NamespacedName{Namespace: namespace, Name: redName}

		// Builder: deep-copy the live green experiment, rename, apply the
		// single red delta (a well-formed digest that does not exist),
		// create.
		red := buildRedExperiment(ctx, k8sClient, types.NamespacedName{Namespace: namespace, Name: project}, redName)
		red.Spec.Translator.Image = errReadyImage
		Expect(k8sClient.Create(ctx, red)).To(Succeed())

		// 1. The watchdog budget: the initial not-ready evaluation starts
		// the watchdog, the three counted retries are spaced ~60s apart
		// (production defaults), and the third still-not-ready counted retry
		// transitions to Error - ~3 minutes after the first not-ready
		// evaluation, plus pod-scheduling and pull-failure latency, so a
		// 6-minute bound is generous for the live chain.
		var phase, message string
		Eventually(func(g Gomega) bool {
			experiment := &experimentalpha4.SimulationExperiment{}
			g.Expect(k8sClient.Get(ctx, redKey, experiment)).To(Succeed())
			if experiment.Status.Phase != "Error" {
				return false
			}
			phase = experiment.Status.Phase
			message = experiment.Status.Message
			return true
		}, 6*time.Minute, 5*time.Second).Should(BeTrue(),
			"the readiness-watchdog experiment did not reach Error within 6 minutes (watchdog: 3 counted retries at ~60s spacing)")

		// The final message aggregates the per-retry inventories: each
		// counted retry is labeled, and the not-ready translator is named
		// with its observed failure at each retry.
		Expect(message).To(ContainSubstring("translator"),
			"the Error message must name the translator component; got %q", message)
		Expect(message).To(ContainSubstring("retry 1:"),
			"the Error message must label the first counted retry; got %q", message)
		Expect(message).To(ContainSubstring("retry 2:"),
			"the Error message must label the second counted retry; got %q", message)
		Expect(message).To(ContainSubstring("retry 3:"),
			"the Error message must label the third counted retry; got %q", message)

		// 2. The full-but-not-ready child set: provisioning completed
		// (every owned child exists - the databases, the translator, the
		// PPS, the EDS, and the runner ServiceAccount), the databases (the
		// green images) are healthy and probed ready, and the translator is
		// stuck not-ready on the failing image pull.
		states := observeOwnedChildren(ctx, k8sClient, namespace, redName, red.UID)
		for _, state := range states {
			Expect(state.state).To(Equal("present"),
				"owned %s %s must exist: provisioning completed before the readiness failure", state.kind, state.name)
		}
		for _, suffix := range []string{"detaildb", "resultdb"} {
			Eventually(func() int32 {
				deployment := &appsv1.Deployment{}
				Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: redName + "-" + suffix}, deployment)).To(Succeed())
				return deployment.Status.ReadyReplicas
			}, 2*time.Minute, 5*time.Second).Should(BeNumerically(">=", 1),
				"the %s Deployment (the green image) must be ready: the databases are healthy and probed", suffix)
		}
		translatorDep := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: redName + "-translator"}, translatorDep)).To(Succeed())
		Expect(translatorDep.Status.ReadyReplicas).To(BeNumerically("<", 1),
			"the translator Deployment must stay not-ready: its image pull fails on the nonexistent digest")

		// 3. Stickiness: an annotation-triggered reconcile (the same
		// trigger as the idempotent-metadata spec) parks on the Error phase
		// and leaves the full child set untouched.
		Expect(k8sClient.Get(ctx, redKey, red)).To(Succeed())
		if red.Annotations == nil {
			red.Annotations = map[string]string{}
		}
		red.Annotations["cbse.terministic.de/error-readiness-stickiness"] = time.Now().UTC().Format(time.RFC3339Nano)
		Expect(k8sClient.Update(ctx, red)).To(Succeed())

		Consistently(func(g Gomega) {
			experiment := &experimentalpha4.SimulationExperiment{}
			g.Expect(k8sClient.Get(ctx, redKey, experiment)).To(Succeed())
			g.Expect(experiment.Status.Phase).To(Equal("Error"),
				"the Error phase regressed under a follow-up reconcile")
			for _, state := range observeOwnedChildren(ctx, k8sClient, namespace, redName, red.UID) {
				g.Expect(state.state).To(Equal("present"),
					"owned %s %s disappeared across a follow-up reconcile; the full set must stay untouched", state.kind, state.name)
			}
		}, 30*time.Second, time.Second).Should(Succeed())

		// 4. Diagnostics artifact: persist the terminal evidence (phase,
		// message, the full-children inventory) under CBSE_ARTIFACT_DIR per
		// the suite's triage discipline.
		writeExperimentStatusArtifact("experiment-error-readiness-status.txt", fmt.Sprintf(
			"experiment=%s\nphase=%s\nmessage=%s\nowned children:\n%s\n",
			redName, phase, message, ownedChildrenText(states),
		))

		// 5. The GC cascade over the complete owned set: the user deletes
		// the red experiment and every owned child disappears via the
		// owner-reference cascade.
		Expect(k8sClient.Delete(ctx, red)).To(Succeed())
		Eventually(func() bool {
			err := k8sClient.Get(ctx, redKey, &experimentalpha4.SimulationExperiment{})
			if !apierrors.IsNotFound(err) {
				return false
			}
			for _, state := range observeOwnedChildren(ctx, k8sClient, namespace, redName, red.UID) {
				if state.state != "absent" {
					return false
				}
			}
			return true
		}, 90*time.Second, 2*time.Second).Should(BeTrue(),
			"the GC cascade did not remove the red experiment and its complete child set within 90 seconds")
	})

	// Proves the live Failed chain end-to-end (FEATURE.md D4, ruling F - the
	// single observed-failure route; the trigger is zero component changes):
	// the builder deep-copies the live green experiment's CR with exactly two
	// deltas - the name and a runner jobTemplate carrying
	// activeDeadlineSeconds 1 (the JobTemplate policy's allow-listed Job-level
	// field, validated > 0; the SM's effective-Job builder passes it through
	// to every created runner Job). The reference EDS the red CR inherits
	// from the green clone serves the red batch through the same API helper
	// the green spec drives (design -> Save -> Start; never finishing - the
	// fail-fast invariant: Failed never awaits final). Every runner Job is
	// killed one second
	// after it becomes active, so the Job's own Failed condition
	// (DeadlineExceeded) is the observed failure the state machine consumes:
	// ObservationFailed -> the guarded InProcessing -> Failed -> the
	// scenario-aggregate verdict Failed (fail-fast: any scenario Failed) ->
	// the operator's terminal-phase derivation with the D7 PhaseTransition
	// Event. The spec asserts the verdict at or before the phase (the report
	// precedes the derivation - the Finished-chain spec's ordering idiom),
	// the D7 PhaseTransition Event, stickiness under an annotation-triggered
	// reconcile, the GC cascade over the complete owned set including the
	// runner Jobs on user deletion, and terminal-evidence persistence (the
	// runner Job's DeadlineExceeded condition as triage). The green
	// experiment is read by the builder and never touched.
	It("drives a deadline-exceeded runner Job through the live Failed chain", func() {
		redName := project + "-fcrash"
		redKey := types.NamespacedName{Namespace: namespace, Name: redName}

		// Builder: deep-copy the live green experiment, rename, apply the
		// single red delta - a runner jobTemplate with activeDeadlineSeconds
		// 1. The JobTemplate policy (validator) admits exactly the Job-level
		// ActiveDeadlineSeconds plus the Pod template, and the Pod template
		// requires exactly one regular container named runner with no image
		// (CBSE supplies the runner image: the SM's effective-Job builder
		// replaces it with the accepted Translator digest), so the minimal
		// valid jobTemplate is the name-only runner container plus the
		// one-second deadline.
		red := buildRedExperiment(ctx, k8sClient, types.NamespacedName{Namespace: namespace, Name: project}, redName)
		deadlineSeconds := int64(1)
		red.Spec.Runner.JobTemplate = &batchv1.JobTemplateSpec{
			Spec: batchv1.JobSpec{
				ActiveDeadlineSeconds: &deadlineSeconds,
				Template: corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{{Name: "runner"}},
					},
				},
			},
		}
		Expect(k8sClient.Create(ctx, red)).To(Succeed())

		// The red experiment must reach InProgress before the API drive: the
		// readiness gate guarantees the reference EDS (and its Service) is
		// provisioned and ready - the port-forward helper's 90-second window
		// races the child provisioning otherwise (the fcrash-eds pod
		// restart-fail-fasts until its detail DB is up, stretching the
		// timeline past the window; settlement-smoke discovery 6).
		Eventually(func(g Gomega) string {
			experiment := &experimentalpha4.SimulationExperiment{}
			g.Expect(k8sClient.Get(ctx, redKey, experiment)).To(Succeed())
			g.Expect(experiment.Status.Phase).NotTo(Equal("Error"), experiment.Status.Message)
			return experiment.Status.Phase
		}, 5*time.Minute, 2*time.Second).Should(Equal("InProgress"))

		// Batch: drive the red experiment's reference EDS through the same
		// API helper the green spec uses (the red CR inherits the reference
		// EDS from the green clone): the same fixed design (two entries per
		// parameter, the two recipes, two scenarios), Save, and Start. The
		// experiment is InProgress by the time the handshake runs, so the
		// batch publishes on the first attempt.
		base, done := portForwardEDS(ctx, k8sClient, redName, edsRedLocalPort)
		defer done()
		ids5, ids6 := map[string]int{}, map[string]int{}
		for _, pair := range []struct {
			parameter string
			value     int
		}{
			{"arrival_rate", 4}, {"service_rate", 8}, {"run_duration", 100}, {"scenario_seed", 1005},
		} {
			ids5[pair.parameter] = edsAddEntry(base, pair.parameter, pair.value)
			Expect(ids5[pair.parameter]).To(Equal(5))
		}
		for _, pair := range []struct {
			parameter string
			value     int
		}{
			{"arrival_rate", 5}, {"service_rate", 9}, {"run_duration", 120}, {"scenario_seed", 1006},
		} {
			ids6[pair.parameter] = edsAddEntry(base, pair.parameter, pair.value)
			Expect(ids6[pair.parameter]).To(Equal(6))
		}
		recipe5 := edsAddRecipe(base, ids5["arrival_rate"], ids5["service_rate"], ids5["run_duration"], ids5["scenario_seed"])
		recipe6 := edsAddRecipe(base, ids6["arrival_rate"], ids6["service_rate"], ids6["run_duration"], ids6["scenario_seed"])
		Expect(recipe5).To(Equal(5))
		Expect(recipe6).To(Equal(6))
		edsAddScenario(base, 1, 40, 0.91, recipe5)
		edsAddScenario(base, 2, 1, 0.92, recipe6)
		savedEntries, savedRecipes := edsSave(base)
		Expect(savedEntries).To(Equal(8))
		Expect(savedRecipes).To(Equal(2))
		_, published := edsStart(base)
		Expect(published).To(Equal(2))

		// 1. The readiness gate passes (the standard image-form profile):
		// the experiment reaches InProgress, so its scenarios are admitted
		// and the chain below is the standard run.
		Eventually(func(g Gomega) string {
			experiment := &experimentalpha4.SimulationExperiment{}
			g.Expect(k8sClient.Get(ctx, redKey, experiment)).To(Succeed())
			return experiment.Status.Phase
		}, 4*time.Minute, 2*time.Second).Should(Equal("InProgress"),
			"the Failed-chain experiment did not reach InProgress within 4 minutes")

		// 2. The red project's batch intake is in: the two scenarios are
		// persisted with their design and the parameterset_id recipe_info.
		Eventually(func() string {
			return queryDatabase(fmt.Sprintf(
				"SELECT COUNT(*), COUNT(*) FILTER (WHERE ss.recipe_info ? 'parameterset_id') FROM scenario_status ss JOIN project p ON p.id=ss.project_id WHERE p.project_name='%s'",
				redName,
			))
		}, 3*time.Minute, 2*time.Second).Should(Equal("2|2"))
		Eventually(func() string {
			return queryDatabase(fmt.Sprintf(
				"SELECT ss.priority, ss.number_of_reps FROM scenario_status ss JOIN project p ON p.id=ss.project_id WHERE p.project_name='%s' ORDER BY ss.priority, ss.id",
				redName,
			))
		}, 3*time.Minute, 2*time.Second).Should(Equal("1|40\n2|1"))

		// 3. The chain. Every runner Job is killed one second after it
		// becomes active (the jobTemplate's activeDeadlineSeconds 1), so the
		// Job's own Failed condition (DeadlineExceeded) is the observed
		// failure the state machine consumes: ObservationFailed -> the
		// guarded InProcessing -> Failed -> the scenario-aggregate verdict
		// Failed (fail-fast: any scenario Failed - no final required, and
		// none was published: the fail-fast invariant) -> the operator
		// derives the absorbing terminal phase. The bound covers provisioning
		// (~1 min) + the batch + the Translator build/push + the deadline
		// kill + the observation and aggregation ticks; 10 minutes is
		// generous. Both
		// values are observed in this single poll loop (the Finished-chain
		// spec's ordering idiom): the poll on which the verdict first reads
		// "Failed" is recorded, likewise for the phase, so the
		// report-precedes-derivation ordering is asserted from what the spec
		// actually observed.
		var poll int
		var verdictSeenAtPoll int
		var phaseSeenAtPoll int
		Eventually(func(g Gomega) bool {
			poll++
			experiment := &experimentalpha4.SimulationExperiment{}
			g.Expect(k8sClient.Get(ctx, redKey, experiment)).To(Succeed())
			if verdictSeenAtPoll == 0 && experiment.Status.ScenarioManagerVerdict == "Failed" {
				verdictSeenAtPoll = poll
			}
			if phaseSeenAtPoll == 0 && experiment.Status.Phase == "Failed" {
				phaseSeenAtPoll = poll
			}
			return verdictSeenAtPoll != 0 && phaseSeenAtPoll != 0
		}, 10*time.Minute, 5*time.Second).Should(BeTrue(),
			"the scenario-aggregate verdict and the derived terminal phase did not both read Failed within 10 minutes (inspect the runner Jobs and the SM/PPS logs)")

		Expect(verdictSeenAtPoll).To(BeNumerically("<=", phaseSeenAtPoll),
			"the scenarioManagerVerdict report (first observed at poll %d) must appear at or before the derived phase (poll %d): the report precedes the derivation",
			verdictSeenAtPoll, phaseSeenAtPoll)

		// The derivation's message names the report.
		terminal := &experimentalpha4.SimulationExperiment{}
		Expect(k8sClient.Get(ctx, redKey, terminal)).To(Succeed())
		Expect(terminal.Status.Message).To(Equal("A scenario failed (scenarioManagerVerdict report)"),
			"the Failed phase message must carry the operator's derivation text; got %q", terminal.Status.Message)

		// 4. The D7 PhaseTransition Event: a Normal Event on the red
		// experiment with reason PhaseTransition and the Failed transition
		// named in the message.
		Eventually(func(g Gomega) bool {
			events := &corev1.EventList{}
			g.Expect(k8sClient.List(ctx, events, client.InNamespace(namespace))).To(Succeed())
			for i := range events.Items {
				event := &events.Items[i]
				if event.InvolvedObject.Name != redName {
					continue
				}
				if event.Reason == "PhaseTransition" && strings.Contains(event.Message, "Failed") {
					return true
				}
			}
			return false
		}, 2*time.Minute, 2*time.Second).Should(BeTrue(),
			"no PhaseTransition Event naming the Failed transition was found on the red experiment within 2 minutes")

		// 5. Stickiness under a follow-up reconcile. A metadata-only
		// annotation update (the idempotent-metadata spec's reconcile
		// trigger) forces a fresh reconcile after the terminal phase is
		// reached; the absorbing verdict (the aggregation pass no-ops once
		// written) and the parked terminal case (the reconcile parks without
		// re-deriving) guarantee neither value can regress. The window spans
		// several of the aggregation pass's 5-second ticks.
		fresh := &experimentalpha4.SimulationExperiment{}
		Expect(k8sClient.Get(ctx, redKey, fresh)).To(Succeed())
		if fresh.Annotations == nil {
			fresh.Annotations = map[string]string{}
		}
		fresh.Annotations["cbse.terministic.de/failed-stickiness"] = time.Now().UTC().Format(time.RFC3339Nano)
		Expect(k8sClient.Update(ctx, fresh)).To(Succeed())

		Consistently(func(g Gomega) {
			probe := &experimentalpha4.SimulationExperiment{}
			g.Expect(k8sClient.Get(ctx, redKey, probe)).To(Succeed())
			g.Expect(probe.Status.ScenarioManagerVerdict).To(Equal("Failed"),
				"the absorbing scenarioManagerVerdict regressed from Failed")
			g.Expect(probe.Status.Phase).To(Equal("Failed"),
				"the terminal phase regressed from Failed under a follow-up reconcile")
		}, 30*time.Second, time.Second).Should(Succeed())

		// 6. The complete owned set is present before deletion (the
		// image-form profile owns everything: the two databases'
		// Deployments/Services/Secrets, the translator ConfigMap/Deployment/
		// Service, the PPS Deployment/Service, the EDS Deployment/Service, and
		// the deterministic runner ServiceAccount) - so the GC cascade below
		// has the full set to cascade over.
		states := observeOwnedChildren(ctx, k8sClient, namespace, redName, red.UID)
		for _, state := range states {
			Expect(state.state).To(Equal("present"),
				"owned %s %s must exist before deletion: the full owned set is provisioned", state.kind, state.name)
		}

		// 7. The terminal action's cleanup: once the experiment went Failed,
		// the SM's terminal action removes the red project's runner Jobs (the
		// Error/Failed cancellation semantics - the completed action for Finished
		// is a documented no-op, which is why the green experiment's Jobs persist
		// while the red ones must vanish). The DeadlineExceeded failure the
		// observation consumed is recorded in the SM's operation log and the
		// harness diagnostics; the Job object itself is deliberately
		// short-lived past the transition.
		Eventually(func(g Gomega) bool {
			jobs := &batchv1.JobList{}
			g.Expect(k8sClient.List(ctx, jobs,
				client.InNamespace(namespace),
				client.MatchingLabels{"experiment.cbse.terministic.de/project": redName},
			)).To(Succeed())
			for i := range jobs.Items {
				if strings.HasPrefix(jobs.Items[i].Name, "simrun-") {
					return false
				}
			}
			return true
		}, 2*time.Minute, 2*time.Second).Should(BeTrue(),
			"the red project's simrun-* runner Jobs persisted after the Failed transition (the terminal action's cleanup did not run)")

		// 8. Diagnostics artifact: persist the terminal evidence (phase,
		// message, verdict, and the scenario states via the suite's Core DB
		// query helper) under CBSE_ARTIFACT_DIR per the suite's triage
		// discipline; the runner Jobs' DeadlineExceeded failure is already
		// recorded in the SM's operation log captured by the harness.
		var scenarioRows string
		Eventually(func(g Gomega) string {
			scenarioRows = queryDatabase(fmt.Sprintf(
				"SELECT ss.id, ss.state, ss.priority, ss.number_of_reps, ss.runner_round, ss.number_of_computed_reps FROM scenario_status ss JOIN project p ON p.id=ss.project_id WHERE p.project_name='%s' ORDER BY ss.id",
				redName,
			))
			g.Expect(scenarioRows).NotTo(HavePrefix("query-error"))
			return scenarioRows
		}, 2*time.Minute, 2*time.Second).ShouldNot(BeEmpty(),
			"the red project's scenario rows did not appear in the Core DB within 2 minutes")
		writeExperimentStatusArtifact("experiment-failed-status.txt", fmt.Sprintf(
			"experiment=%s\nphase=%s\nmessage=%s\nscenarioManagerVerdict=%s\nscenario states:\n%s\nrunner jobs: removed by the terminal action (Error/Failed cancellation semantics)\n",
			redName, terminal.Status.Phase, terminal.Status.Message, terminal.Status.ScenarioManagerVerdict, scenarioRows,
		))

		// 9. The GC cascade over the complete owned set: the user deletes
		// the red experiment and every owned child - the databases' and
		// translator's and PPS's Deployments/Services/Secrets, the
		// translator ConfigMap, the runner ServiceAccount, and the runner
		// Jobs - disappears (owner-reference cascade plus the SM's
		// verified-Job cleanup), and the red project's persisted rows are
		// removed by the SM's deletion cleanup.
		Expect(k8sClient.Delete(ctx, red)).To(Succeed())
		Eventually(func() bool {
			err := k8sClient.Get(ctx, redKey, &experimentalpha4.SimulationExperiment{})
			if !apierrors.IsNotFound(err) {
				return false
			}
			for _, state := range observeOwnedChildren(ctx, k8sClient, namespace, redName, red.UID) {
				if state.state != "absent" {
					return false
				}
			}
			jobs := &batchv1.JobList{}
			if err := k8sClient.List(ctx, jobs, client.InNamespace(namespace), client.MatchingLabels{
				"experiment.cbse.terministic.de/project": redName,
			}); err != nil {
				return false
			}
			return len(jobs.Items) == 0
		}, 90*time.Second, 2*time.Second).Should(BeTrue(),
			"the GC cascade did not remove the red experiment, its complete child set, and its runner Jobs within 90 seconds")

		Eventually(func() string {
			return queryDatabase(fmt.Sprintf("SELECT COUNT(*) FROM project WHERE project_name='%s'", redName))
		}, 90*time.Second, 2*time.Second).Should(Equal("0"),
			"the red project's persisted project row did not disappear within 90 seconds")
		Expect(queryDatabase(fmt.Sprintf(
			"SELECT COUNT(*) FROM scenario_status ss JOIN project p ON p.id=ss.project_id WHERE p.project_name='%s'",
			redName,
		))).To(Equal("0"), "the red project's scenario rows must be cascade-deleted with the project row")
	})

	// Verifies garbage collection: deleting the SimulationExperiment removes
	// the owned translator Deployment via owner-reference cascade and cascades
	// to the persisted database rows so the project and scenario_status tables
	// are empty. Skipped when CBSE_RETAIN_RESOURCES=1 leaves the run intact for
	// inspection.
	It("garbage-collects owned resources and cascades persisted state", func() {
		if os.Getenv("CBSE_RETAIN_RESOURCES") == "1" {
			Skip("retained E2E run requested; leaving SimulationExperiment, owned resources, and database rows intact")
		}
		key := types.NamespacedName{Namespace: namespace, Name: project}
		experiment := &experimentalpha4.SimulationExperiment{}
		Expect(k8sClient.Get(ctx, key, experiment)).To(Succeed())
		Expect(k8sClient.Delete(ctx, experiment)).To(Succeed())

		Eventually(func() bool {
			err := k8sClient.Get(ctx, key, &experimentalpha4.SimulationExperiment{})
			return apierrors.IsNotFound(err)
		}, 90*time.Second, 2*time.Second).Should(BeTrue())

		Eventually(func() bool {
			err := k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: project + "-translator"}, &appsv1.Deployment{})
			return apierrors.IsNotFound(err)
		}, 90*time.Second, 2*time.Second).Should(BeTrue())

		Eventually(func() string {
			return queryDatabase(fmt.Sprintf("SELECT COUNT(*) FROM project WHERE project_name='%s'", project))
		}, 90*time.Second, 2*time.Second).Should(Equal("0"))
		Expect(queryDatabase("SELECT COUNT(*) FROM scenario_status")).To(Equal("0"))
	})
})

// requiredEnv returns a required environment variable trimmed of surrounding
// whitespace, failing the spec at the caller's line when it is unset or empty.
// The smoke harness sets every CBSE_* variable before running the suite.
func requiredEnv(name string) string {
	value := strings.TrimSpace(os.Getenv(name))
	ExpectWithOffset(1, value).NotTo(BeEmpty(), "%s must be set", name)
	return value
}

// coreDBExecTarget resolves the exact one Ready Pod of the shared Core DB by
// the stable label app=core-db and returns the kubectl exec target
// "pod/<name>". The Core DB workload is a Deployment under the manifest
// installer and a one-replica StatefulSet under the Helm installer; both
// carry the identical label on their Pods, so the lookup is
// installer-independent. The Pod-level Ready condition is evaluated from the
// Pod list JSON in Go (kubectl jsonpath cannot express a nested condition
// filter), so the lookup is exact and deterministic. It returns "" when zero
// or multiple Pods are Ready so the caller can report a query error and keep
// polling until the workload settles (a transient double-Ready during a
// rolling update must not fail an Eventually-driven assertion immediately).
func coreDBExecTarget() string {
	kubectl := requiredEnv("KUBECTL")
	namespace := requiredEnv("CBSE_TEST_NAMESPACE")
	cmd := exec.Command(
		kubectl,
		"--kubeconfig", requiredEnv("KUBECONFIG"),
		"get", "pods", "-n", namespace, "-l", "app=core-db", "-o", "json",
	)
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return ""
	}
	var list corev1.PodList
	if err := json.Unmarshal(stdout.Bytes(), &list); err != nil {
		return ""
	}
	var ready []string
	for _, pod := range list.Items {
		for _, cond := range pod.Status.Conditions {
			if cond.Type == corev1.PodReady && cond.Status == corev1.ConditionTrue {
				ready = append(ready, pod.Name)
				break
			}
		}
	}
	if len(ready) != 1 {
		return ""
	}
	return "pod/" + ready[0]
}

// queryDatabase executes a SQL query against the shared Core DB (exactly one
// Ready Pod with the stable label app=core-db — a Deployment under the
// manifest installer, a one-replica StatefulSet under the Helm installer —
// database scenarios) via kubectl exec + psql, returning the trimmed
// pipe-separated stdout. The psql user is taken from the workload's own
// POSTGRES_USER environment (supplied from the fixed-name
// core-db-credentials Secret in both installer modes), so the helper stays
// installer-independent without reading any credential. On any failure it
// returns a "query-error: ..." string rather than failing the spec, so
// Eventually callers can keep polling; assertions check for that prefix where
// relevant.
func queryDatabase(query string) string {
	kubectl := requiredEnv("KUBECTL")
	namespace := requiredEnv("CBSE_TEST_NAMESPACE")
	target := coreDBExecTarget()
	if target == "" {
		return "query-error: expected exactly one Ready Pod with the stable label app=core-db"
	}
	cmd := exec.Command(
		kubectl,
		"--kubeconfig", requiredEnv("KUBECONFIG"),
		"exec", "-n", namespace, target, "--",
		"sh", "-c", `psql -U "$POSTGRES_USER" -d scenarios -At -F '|' -c `+shQuote(query),
	)
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err != nil {
		return "query-error: " + strings.TrimSpace(stdout.String()+stderr.String())
	}
	return strings.TrimSpace(stdout.String())
}

// queryResultDatabase executes a SQL query against the experiment's Result DB
// (the deployment/<project>-resultdb Deployment). It mirrors queryDatabase but
// targets the Result DB instead of the Core DB: the alpha4 smoke fixture
// configures the Result DB with dbname=result_db, user=smoke, password=smoke.
// PGPASSWORD is exported so psql authenticates without a TTY prompt. It is used
// by the reference end-to-end smoke to query scenario_<id>_results.
func queryResultDatabase(query string) string {
	kubectl := requiredEnv("KUBECTL")
	namespace := requiredEnv("CBSE_TEST_NAMESPACE")
	project := requiredEnv("CBSE_TEST_PROJECT")
	cmd := exec.Command(
		kubectl,
		"--kubeconfig", requiredEnv("KUBECONFIG"),
		"exec", "-n", namespace, "deployment/"+project+"-resultdb", "--",
		"sh", "-c", "PGPASSWORD=smoke psql -U smoke -d result_db -At -F '|' -c "+shQuote(query),
	)
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err != nil {
		return "query-error: " + strings.TrimSpace(stdout.String()+stderr.String())
	}
	return strings.TrimSpace(stdout.String())
}

// queryDetailDatabase executes a SQL query against the experiment's Scenario
// Detail DB (the repository-built deployment/<project>-detaildb Deployment that
// initializes public.simulation_parameters). It mirrors queryDatabase but
// targets the Detail DB: the alpha4 smoke fixture configures the Detail DB with
// dbname=simulation_db, user=smoke, password=smoke. It is used by the reference
// end-to-end smoke to look up the fixed parameter row identified by
// recipe_info.parameterset_id.
func queryDetailDatabase(query string) string {
	kubectl := requiredEnv("KUBECTL")
	namespace := requiredEnv("CBSE_TEST_NAMESPACE")
	project := requiredEnv("CBSE_TEST_PROJECT")
	cmd := exec.Command(
		kubectl,
		"--kubeconfig", requiredEnv("KUBECONFIG"),
		"exec", "-n", namespace, "deployment/"+project+"-detaildb", "--",
		"sh", "-c", "PGPASSWORD=smoke psql -U smoke -d simulation_db -At -F '|' -c "+shQuote(query),
	)
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err != nil {
		return "query-error: " + strings.TrimSpace(stdout.String()+stderr.String())
	}
	return strings.TrimSpace(stdout.String())
}

// shQuote single-quotes a string for safe interpolation into a sh -c command.
// It escapes embedded single quotes with the standard '\” sequence so the
// query passed to psql -c is preserved verbatim.
func shQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'"
}

// writeDatabaseArtifact writes the given query result to database.txt under
// CBSE_ARTIFACT_DIR so a run's persisted scenario rows are captured alongside
// the JUnit artifacts. It is a no-op when CBSE_ARTIFACT_DIR is unset.
func writeDatabaseArtifact(contents string) {
	directory := strings.TrimSpace(os.Getenv("CBSE_ARTIFACT_DIR"))
	if directory == "" {
		return
	}
	Expect(os.MkdirAll(directory, 0o755)).To(Succeed())
	Expect(os.WriteFile(filepath.Join(directory, "database.txt"), []byte(contents+"\n"), 0o644)).To(Succeed())
}

// writeExperimentStatusArtifact persists an experiment status snapshot to the
// named file under CBSE_ARTIFACT_DIR so a run's terminal phase, message, and
// scenario-aggregate verdict can be triaged alongside the JUnit artifacts.
// It mirrors writeDatabaseArtifact's discipline: a no-op when
// CBSE_ARTIFACT_DIR is unset.
func writeExperimentStatusArtifact(name, contents string) {
	directory := strings.TrimSpace(os.Getenv("CBSE_ARTIFACT_DIR"))
	if directory == "" {
		return
	}
	Expect(os.MkdirAll(directory, 0o755)).To(Succeed())
	Expect(os.WriteFile(filepath.Join(directory, name), []byte(contents+"\n"), 0o644)).To(Succeed())
}

// ---- D5 deterministic replication-stream acceptance helpers ----
//
// These helpers carry the independent test-only seed derivation (the exact
// FEATURE.md section 7.5 algorithm, standard library only), the reference
// PPS logical-observation normalization applied to live attempt rows, the
// harness-owned synthetic same-index insertion for the live normalization
// exercise, and the seed-manifest artifact writer. They run only inside the
// live suite; the derivation helper additionally has a targeted plain-Go
// test (TestExpectedEffectiveSeed) that needs no cluster.

// expectedEffectiveSeed calculates the exact cbse-sha256-u63-v1 effective
// seed for one replication coordinate, independently of the production
// Python derivation: the payload is exactly 24 bytes of unsigned 64-bit
// big-endian root_seed || scenario_seed || replication_index, the digest is
// its SHA-256, and the effective seed is the first eight digest bytes read
// as an unsigned big-endian integer masked into 0..MaxInt64. It uses only
// the Go standard library; it never invokes Python production code and never
// copies production output fixtures at runtime.
func expectedEffectiveSeed(rootSeed, scenarioSeed, replicationIndex int64) uint64 {
	var payload [24]byte
	binary.BigEndian.PutUint64(payload[0:8], uint64(rootSeed))
	binary.BigEndian.PutUint64(payload[8:16], uint64(scenarioSeed))
	binary.BigEndian.PutUint64(payload[16:24], uint64(replicationIndex))
	digest := sha256.Sum256(payload[:])
	return binary.BigEndian.Uint64(digest[0:8]) & 0x7fffffffffffffff
}

// TestExpectedEffectiveSeed pins the test-only derivation helper against the
// normative golden vectors (FEATURE.md section 7.5). It is a plain Go test
// (no cluster, no Ginkgo) and runs targeted as
// `go test -tags=e2e -run TestExpectedEffectiveSeed`.
func TestExpectedEffectiveSeed(t *testing.T) {
	golden := []struct {
		root, scenario, index, want uint64
	}{
		{0, 0, 0, 2130359646520760030},
		{1, 1, 0, 7250125374388564390},
		{123456789, 1001, 0, 1087958744799771484},
		{123456789, 1001, 1, 7762809590106769675},
		{123456789, 1001, 37, 9222561881609104404},
		{9223372036854775807, 9223372036854775807, 9223372036854775807, 7357627685591214610},
	}
	for _, g := range golden {
		if got := expectedEffectiveSeed(int64(g.root), int64(g.scenario), int64(g.index)); got != g.want {
			t.Fatalf("derivation mismatch for (%d, %d, %d): got %d, want %d", g.root, g.scenario, g.index, got, g.want)
		}
	}
}

// attemptRow is one physical execution-attempt row read from a scenario's
// Result DB attempt table: the database id (the attempt identity the
// normalization orders by), the global replication index table column, and
// the JSONB payload as rendered by psql. PostgreSQL renders JSONB in its
// canonical text form, so byte equality of the rendered payload is JSONB
// value equality.
type attemptRow struct {
	id               int64
	replicationIndex int64
	resultText       string
}

// attemptConflict is one rejected later attempt row whose complete
// scientific/provenance payload differs from the canonical payload of the
// same replication index (the reference PPS diagnostic's identity fields).
type attemptConflict struct {
	replicationIndex int64
	canonicalID      int64
	rejectedID       int64
}

// parseAttemptRows parses the pipe-separated psql rows of
// `SELECT id, replication_index, result FROM scenario_<id>_results
// ORDER BY replication_index ASC, id ASC`.
func parseAttemptRows(rows string) ([]attemptRow, error) {
	if rows == "" {
		return nil, nil
	}
	if strings.HasPrefix(rows, "query-error") {
		return nil, fmt.Errorf("%s", rows)
	}
	parsed := make([]attemptRow, 0, strings.Count(rows, "\n")+1)
	for _, line := range strings.Split(rows, "\n") {
		cols := strings.SplitN(line, "|", 3)
		if len(cols) != 3 {
			return nil, fmt.Errorf("malformed attempt row %q", line)
		}
		id, err := strconv.ParseInt(cols[0], 10, 64)
		if err != nil {
			return nil, fmt.Errorf("malformed attempt id %q: %v", cols[0], err)
		}
		index, err := strconv.ParseInt(cols[1], 10, 64)
		if err != nil {
			return nil, fmt.Errorf("malformed replication index %q: %v", cols[1], err)
		}
		parsed = append(parsed, attemptRow{id: id, replicationIndex: index, resultText: cols[2]})
	}
	return parsed, nil
}

// index0AttemptGroup selects the index-0 (round-1) attempts from a
// pre-insert snapshot that may already carry natural attempts written by
// the observed second round; the full snapshot remains the caller's
// no-mutation reference, and only this group is eligible for the
// canonical-payload selection of the synthetic inserts.
func index0AttemptGroup(snapshot []attemptRow) []attemptRow {
	group := make([]attemptRow, 0, len(snapshot))
	for _, row := range snapshot {
		if row.replicationIndex == 0 {
			group = append(group, row)
		}
	}
	return group
}

// TestIndex0AttemptGroup is the bounded regression coverage for the spec-5
// pre-insert snapshot: by the time the second round is observed in flight,
// natural round-2 attempts may already sit in the table alongside the
// round-1 index-0 group. The full snapshot stays the no-mutation reference;
// only the index-0 group is eligible for the canonical-payload selection.
func TestIndex0AttemptGroup(t *testing.T) {
	snapshot := []attemptRow{
		{id: 12, replicationIndex: 1, resultText: "round-2 attempt"},
		{id: 10, replicationIndex: 0, resultText: `{"a":1}`},
		{id: 13, replicationIndex: 2, resultText: "round-2 attempt"},
		{id: 11, replicationIndex: 0, resultText: `{"a":1}`}, // same-index retry
	}
	if got := len(snapshot); got != 4 {
		t.Fatalf("snapshot len = %d, want 4 (full state preserved)", got)
	}
	group := index0AttemptGroup(snapshot)
	if len(group) != 2 {
		t.Fatalf("group len = %d, want 2 (index-0 attempts only)", len(group))
	}
	wantIDs := []int64{10, 11}
	for i, row := range group {
		if row.replicationIndex != 0 {
			t.Fatalf("group[%d] carries index %d, want only index-0 attempts", i, row.replicationIndex)
		}
		if row.id != wantIDs[i] {
			t.Fatalf("group[%d].id = %d, want %d (snapshot order kept)", i, row.id, wantIDs[i])
		}
		if row.resultText != `{"a":1}` {
			t.Fatalf("group[%d] payload = %q, want the identical index-0 payload", i, row.resultText)
		}
	}
	// Edge cases: empty input and a snapshot with only natural round-2
	// attempts (the live spec must fail its nonempty-group requirement in
	// that state, so the group must be empty).
	if got := index0AttemptGroup(nil); len(got) != 0 {
		t.Fatalf("nil snapshot group = %v, want empty", got)
	}
	if got := index0AttemptGroup([]attemptRow{{id: 20, replicationIndex: 1, resultText: "x"}}); len(got) != 0 {
		t.Fatalf("round-2-only group = %v, want empty", got)
	}
}

// normalizeAttemptRows applies the reference PPS logical-observation
// normalization (the D4 append-only attempt contract) to a set of physical
// attempt rows: it groups rows by replication index, makes the lowest-id row
// per index the canonical logical observation, excludes later rows whose
// complete scientific/provenance payload equals the canonical payload
// (harmless duplicates), and reports each later row differing in any field
// as a conflict naming the replication index and both attempt ids (the
// credential-free diagnostic shape). The selection does not depend on
// arrival order, and the input is never modified.
func normalizeAttemptRows(rows []attemptRow) (canonical []attemptRow, conflicts []attemptConflict) {
	type group struct {
		canonical attemptRow
		key       string
	}
	groups := make(map[int64]*group)
	for _, row := range rows {
		g, seen := groups[row.replicationIndex]
		if !seen {
			groups[row.replicationIndex] = &group{canonical: row, key: row.resultText}
			continue
		}
		if row.id < g.canonical.id {
			if row.resultText == g.key {
				g.canonical = row
				continue
			}
			conflicts = append(conflicts, attemptConflict{
				replicationIndex: row.replicationIndex,
				canonicalID:      row.id,
				rejectedID:       g.canonical.id,
			})
			g.canonical, g.key = row, row.resultText
			continue
		}
		if row.resultText != g.key {
			conflicts = append(conflicts, attemptConflict{
				replicationIndex: row.replicationIndex,
				canonicalID:      g.canonical.id,
				rejectedID:       row.id,
			})
		}
	}
	indices := make([]int64, 0, len(groups))
	for index := range groups {
		indices = append(indices, index)
	}
	sort.Slice(indices, func(i, j int) bool { return indices[i] < indices[j] })
	canonical = make([]attemptRow, 0, len(indices))
	for _, index := range indices {
		canonical = append(canonical, groups[index].canonical)
	}
	return canonical, conflicts
}

// insertResultAttemptRow appends one harness-owned synthetic execution-attempt
// row to the scenario's Result DB attempt table and returns the new row's
// database id. The payload is passed as a single-quoted SQL literal with
// embedded single quotes doubled; PostgreSQL JSONB-normalizes it on insert.
func insertResultAttemptRow(table string, replicationIndex int64, resultText string) (int64, error) {
	kubectl := requiredEnv("KUBECTL")
	namespace := requiredEnv("CBSE_TEST_NAMESPACE")
	project := requiredEnv("CBSE_TEST_PROJECT")
	literal := strings.ReplaceAll(resultText, "'", "''")
	query := fmt.Sprintf(
		"INSERT INTO %s (replication_index, result) VALUES (%d, '%s') RETURNING id",
		table, replicationIndex, literal,
	)
	cmd := exec.Command(
		kubectl,
		"--kubeconfig", requiredEnv("KUBECONFIG"),
		"exec", "-n", namespace, "deployment/"+project+"-resultdb", "--",
		"sh", "-c", "PGPASSWORD=smoke psql -U smoke -d result_db -Atq -c "+shQuote(query),
	)
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return 0, fmt.Errorf("synthetic attempt insert into %s failed: %s", table, strings.TrimSpace(stdout.String()+stderr.String()))
	}
	// psql prints the RETURNING value on its own line (with -q the command
	// tag is suppressed, but take the first line regardless).
	firstLine := strings.TrimRight(stdout.String(), "\n")
	if idx := strings.IndexByte(firstLine, '\n'); idx >= 0 {
		firstLine = firstLine[:idx]
	}
	id, err := strconv.ParseInt(strings.TrimSpace(firstLine), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("malformed insert RETURNING id %q: %v", stdout.String(), err)
	}
	return id, nil
}

// ppsLogs returns the reference PPS Deployment's logs. The actual service
// logs its credential-free structured conflict diagnostics and its per-round
// verdict lines (including the pooled observation count) there.
func ppsLogs() string {
	kubectl := requiredEnv("KUBECTL")
	namespace := requiredEnv("CBSE_TEST_NAMESPACE")
	project := requiredEnv("CBSE_TEST_PROJECT")
	cmd := exec.Command(
		kubectl,
		"--kubeconfig", requiredEnv("KUBECONFIG"),
		"logs", "deployment/"+project+"-pps", "-n", namespace,
	)
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stdout
	_ = cmd.Run()
	return stdout.String()
}

// resultEffectiveSeed extracts the integer effective_seed provenance field
// from a canonical JSONB payload text.
func resultEffectiveSeed(resultText string) (uint64, error) {
	dec := json.NewDecoder(strings.NewReader(resultText))
	dec.UseNumber()
	var record map[string]any
	if err := dec.Decode(&record); err != nil {
		return 0, fmt.Errorf("payload is not a JSON object: %v", err)
	}
	raw, ok := record["effective_seed"].(json.Number)
	if !ok {
		return 0, fmt.Errorf("effective_seed field is missing or not a JSON number")
	}
	seed, err := strconv.ParseUint(string(raw), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("effective_seed %q is not an integer: %v", raw, err)
	}
	return seed, nil
}

// seedManifest is the stable, schema-limited scientific seed manifest the
// suite writes at the terminal successful point (D5.3). It carries only
// non-secret scientific data: no run or cluster identity, no namespace,
// experiment name or UID, Scenario Manager row id, Job/Pod names,
// timestamps, database endpoints, image repositories, or credentials. The
// scenario ordinal is the deterministic Core DB insertion order (scenario
// status id order) within the suite's fixed EDS sequence, and replications
// are sorted by index.
type seedManifest struct {
	RootSeed       int64                  `json:"root_seed"`
	SeedDerivation string                 `json:"seed_derivation"`
	Scenarios      []seedManifestScenario `json:"scenarios"`
}

type seedManifestScenario struct {
	Ordinal        int                       `json:"ordinal"`
	Priority       int                       `json:"priority"`
	ParametersetID int                       `json:"parameterset_id"`
	ScenarioSeed   int64                     `json:"scenario_seed"`
	Replications   []seedManifestReplication `json:"replications"`
}

type seedManifestReplication struct {
	ReplicationIndex int64  `json:"replication_index"`
	EffectiveSeed    uint64 `json:"effective_seed"`
}

// writeSeedManifest assembles and persists the seed manifest at the terminal
// successful point. It reads the persisted project root seed, each scenario's
// persisted seed and design, and the canonical effective seed per replication
// index (the lowest-id attempt per index) from the Result DB. It is a no-op
// when CBSE_ARTIFACT_DIR is unset (the suite's artifact discipline).
func writeSeedManifest() {
	directory := strings.TrimSpace(os.Getenv("CBSE_ARTIFACT_DIR"))
	if directory == "" {
		return
	}
	project := requiredEnv("CBSE_TEST_PROJECT")
	rootSeedRaw := queryDatabase(fmt.Sprintf("SELECT root_seed FROM project WHERE project_name='%s'", project))
	Expect(rootSeedRaw).NotTo(HavePrefix("query-error"))
	rootSeed, err := strconv.ParseInt(rootSeedRaw, 10, 64)
	Expect(err).NotTo(HaveOccurred())
	Expect(rootSeed).To(BeNumerically("==", 123456789),
		"the seed manifest root seed must be the canonical fixture root seed")

	scenarioRows := queryDatabase(fmt.Sprintf(
		"SELECT ss.id, ss.priority, ss.recipe_info->>'parameterset_id', ss.scenario_seed FROM scenario_status ss JOIN project p ON p.id=ss.project_id WHERE p.project_name='%s' ORDER BY ss.id",
		project))
	Expect(scenarioRows).NotTo(HavePrefix("query-error"))
	lines := strings.Split(scenarioRows, "\n")
	Expect(lines).To(HaveLen(4), "the suite shape fixes the four EDS scenarios")

	manifest := seedManifest{RootSeed: rootSeed, SeedDerivation: "cbse-sha256-u63-v1"}
	for ordinal, line := range lines {
		cols := strings.Split(line, "|")
		Expect(cols).To(HaveLen(4), "malformed scenario manifest row %q", line)
		scenarioID, err := strconv.ParseInt(cols[0], 10, 64)
		Expect(err).NotTo(HaveOccurred())
		priority, err := strconv.Atoi(cols[1])
		Expect(err).NotTo(HaveOccurred())
		parametersetID, err := strconv.Atoi(cols[2])
		Expect(err).NotTo(HaveOccurred())
		scenarioSeed, err := strconv.ParseInt(cols[3], 10, 64)
		Expect(err).NotTo(HaveOccurred())

		attemptRows, err := parseAttemptRows(queryResultDatabase(fmt.Sprintf(
			"SELECT id, replication_index, result FROM scenario_%d_results ORDER BY replication_index ASC, id ASC",
			scenarioID)))
		Expect(err).NotTo(HaveOccurred())
		canonical, _ := normalizeAttemptRows(attemptRows)
		Expect(canonical).NotTo(BeEmpty(),
			"scenario %d: the canonical observations must exist before the manifest is written", scenarioID)
		replications := make([]seedManifestReplication, 0, len(canonical))
		for i, row := range canonical {
			Expect(row.replicationIndex).To(BeNumerically("==", i),
				"scenario %d: the canonical replication indices must be exactly contiguous 0..N-1 before the manifest is written", scenarioID)
			seed, err := resultEffectiveSeed(row.resultText)
			Expect(err).NotTo(HaveOccurred(), "scenario %d index %d", scenarioID, row.replicationIndex)
			replications = append(replications, seedManifestReplication{
				ReplicationIndex: row.replicationIndex,
				EffectiveSeed:    seed,
			})
		}
		manifest.Scenarios = append(manifest.Scenarios, seedManifestScenario{
			Ordinal:        ordinal,
			Priority:       priority,
			ParametersetID: parametersetID,
			ScenarioSeed:   scenarioSeed,
			Replications:   replications,
		})
	}

	encoded, err := json.Marshal(manifest)
	Expect(err).NotTo(HaveOccurred())
	Expect(os.MkdirAll(directory, 0o755)).To(Succeed())
	Expect(os.WriteFile(filepath.Join(directory, "seed-manifest.json"), append(encoded, '\n'), 0o644)).To(Succeed())
}

// ---- reference EDS API driver (the non-interactive client mode, ruling R1) ----
//
// The API-driven specs port-forward the experiment's EDS Service and issue
// the same JSON calls the embedded UI page is a thin Facade over (the green
// experiment's flow: design -> Save -> Start -> re-arm -> Finish; the red
// fcrash experiment's batch: the same helper, Save + Start, never finishing).
// Every request body matches the EDS server package's API byte-for-byte;
// every response is decoded into a typed shape with a strict status
// assertion. Per W1 settlement erratum 1 the specs assert the Detail DB
// rows, the Core DB scenario rows, and the CR state - never an ack payload
// on the wire (the e2e publishes without a reply subject).

// edsGreenLocalPort and edsRedLocalPort are the fixed deterministic local
// ports the API-driven specs bind for the green and the red experiment's
// EDS Service respectively. The Ordered container runs the specs
// sequentially and each defers its own port-forward kill, so the two fixed
// ports never collide.
const (
	edsGreenLocalPort = 18082
	edsRedLocalPort   = 18083
)

// processExit is the completion handle for one started command: a non-
// consuming completion signal with a published wait result. Its waiter
// goroutine calls cmd.Wait exactly once (the os/exec contract: Wait must
// be called exactly once per command), stores the exit error, and then
// closes done. The close is a broadcast, not a delivery: the wait loops
// and the cleanup may each observe it any number of times without
// consuming it (a closed channel stays ready for every later select and
// receive, and closing itself never blocks, so the waiter can leak
// neither a blocked send nor a goroutine), and observing the close is a
// happens-before edge over the stored error, so the error is race-free to
// read immediately after selecting on done - no extra lock is needed.
// cleanup kills the process if it is still running and waits for the
// completion to settle exactly once; later calls are no-ops, so it is
// safe for the fail paths and the caller's deferred call alike. This
// replaces the one-shot buffered exit channel the fail-fast paths used:
// there the wait loop consumed the only value before fail's cleanup
// drained the channel, so an exited port-forward deadlocked the very
// error branch the wait exists to report promptly.
type processExit struct {
	cmd  *exec.Cmd
	done chan struct{}
	err  error // stored by the waiter, then published by close(done)
	once sync.Once
}

// startProcessExit arms the waiter goroutine for an already-started
// command and returns its completion handle.
func startProcessExit(cmd *exec.Cmd) *processExit {
	pe := &processExit{cmd: cmd, done: make(chan struct{})}
	go func() {
		pe.err = cmd.Wait() // called exactly once, owned here
		close(pe.done)
	}()
	return pe
}

// wait blocks until the process has exited and returns the stored exit
// error.
func (pe *processExit) wait() error {
	<-pe.done
	return pe.err
}

// cleanup kills the process if it is still running and blocks until the
// exit wait has completed. It acts exactly once; later calls return
// immediately.
func (pe *processExit) cleanup() {
	pe.once.Do(func() {
		_ = pe.cmd.Process.Kill()
		<-pe.done
	})
}

// portForwardEDS backgrounds `kubectl port-forward svc/<exp>-eds-svc
// <localPort>:<crPort>` (the CR's spec.experimentalDesignService.port, 8082
// in the smoke profile), waits until the local endpoint accepts TCP
// connections, then waits until the remote EDS HTTP API is actually ready,
// and returns the local base URL plus a cleanup func the caller defers (the
// port-forward kill). On failure it persists a named readiness artifact
// with the port-forward output to the artifact directory before failing
// the spec.
//
// The remote-readiness phase is mandatory: kubectl port-forward binds the
// local socket before the remote endpoint listens, so a local TCP accept
// alone can hand the suite an endpoint whose first request fails with EOF
// (the EDS container has not finished booting; with warm images the local
// bind leads the remote listen by seconds). The base URL is returned only
// after the EDS server's safe, idempotent, read-only GET /api/state
// endpoint answers a probe through the established forward with a
// successful (2xx) HTTP response. Probes that get a connection error
// (refused, reset, EOF) or a non-2xx response keep waiting within the
// overall 90-second deadline; each probe carries its own bounded timeout,
// so a broken tunnel cannot stall the wait. If the port-forward process
// exits at any point, the wait fails promptly with the captured output
// instead of hanging.
func portForwardEDS(ctx context.Context, k8sClient client.Client, expName string, localPort int) (string, func()) {
	namespace := requiredEnv("CBSE_TEST_NAMESPACE")
	experiment := &experimentalpha4.SimulationExperiment{}
	Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: expName}, experiment)).To(Succeed())
	crPort := int(experiment.Spec.ExperimentalDesignService.Port)
	cmd := exec.Command(
		requiredEnv("KUBECTL"),
		"--kubeconfig", requiredEnv("KUBECONFIG"),
		"port-forward", "-n", namespace,
		fmt.Sprintf("svc/%s-eds-svc", expName),
		fmt.Sprintf("%d:%d", localPort, crPort),
	)
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	Expect(cmd.Start()).To(Succeed(), "kubectl port-forward for %s-eds-svc failed to start", expName)
	// exit is the port-forward process's broadcast completion handle (see
	// processExit): the waiter goroutine owns cmd.Wait exactly once,
	// stores the exit error, and closes done, so the wait loops below and
	// the cleanup may each observe completion without consuming it. A
	// dead port-forward fails the wait promptly instead of hanging until
	// the deadline, and cleanup stays idempotent: the first call kills
	// the process (if still running) and waits for the completion to
	// settle, later calls are no-ops.
	exit := startProcessExit(cmd)
	cleanup := exit.cleanup
	fail := func(phase, lastProbeErr, artifact, message string) {
		cleanup()
		writeExperimentStatusArtifact(artifact, fmt.Sprintf(
			"experiment: %s\nlocal base: http://127.0.0.1:%d\nforwarded port: %d (CR spec.experimentalDesignService.port)\nphase: %s\nlast probe error: %s\nport-forward output:\n%s",
			expName, localPort, crPort, phase, lastProbeErr, buf.String()))
		Fail(message)
	}
	deadline := time.Now().Add(90 * time.Second)
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	// Phase 1: the local port-forward socket must accept TCP connections.
	for {
		conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", localPort), time.Second)
		if err == nil {
			_ = conn.Close()
			break
		}
		select {
		case <-exit.done:
			fail("local-socket-wait", "",
				fmt.Sprintf("eds-port-forward-%s.txt", expName),
				fmt.Sprintf("kubectl port-forward for %s-eds-svc exited before the local socket accepted connections (exit status %v). Readiness artifact: eds-port-forward-%s.txt. Output: %s",
					expName, exit.wait(), expName, buf.String()))
		case <-ticker.C:
		}
		if time.Now().After(deadline) {
			fail("local-socket-wait", "",
				fmt.Sprintf("eds-port-forward-%s.txt", expName),
				fmt.Sprintf("kubectl port-forward for %s-eds-svc did not accept connections within 90 seconds. Readiness artifact: eds-port-forward-%s.txt. Output: %s",
					expName, expName, buf.String()))
		}
	}
	// Phase 2: the remote EDS HTTP API must actually accept requests. A
	// local TCP accept proves only that kubectl bound the socket; the EDS
	// container may still be booting. Probe the read-only state endpoint
	// until it answers with a valid successful response.
	httpClient := &http.Client{Timeout: 2 * time.Second}
	base := fmt.Sprintf("http://127.0.0.1:%d", localPort)
	lastProbeErr := ""
	for {
		ready, probeErr := edsStateReady(httpClient, base)
		if ready {
			return base, cleanup
		}
		lastProbeErr = probeErr
		select {
		case <-exit.done:
			fail("remote-api-readiness", lastProbeErr,
				fmt.Sprintf("eds-api-ready-%s.txt", expName),
				fmt.Sprintf("kubectl port-forward for %s-eds-svc exited while the EDS HTTP API was still not ready (exit status %v; last probe error: %s). Readiness artifact: eds-api-ready-%s.txt. Output: %s",
					expName, exit.wait(), lastProbeErr, expName, buf.String()))
		case <-ticker.C:
		}
		if time.Now().After(deadline) {
			fail("remote-api-readiness", lastProbeErr,
				fmt.Sprintf("eds-api-ready-%s.txt", expName),
				fmt.Sprintf("the reference EDS HTTP API of %s did not become ready before the 90-second port-forward deadline: GET /api/state through %s returned no successful response (last probe error: %s); the EDS container likely has not finished booting. Readiness artifact: eds-api-ready-%s.txt. Output: %s",
					expName, base, lastProbeErr, expName, buf.String()))
		}
	}
}

// edsStateReady issues one GET /api/state (the EDS server's safe,
// idempotent, read-only status endpoint - it mutates no design, DB, or
// publish state) and reports whether the remote EDS process answered with
// a valid successful HTTP response: a 2xx status whose body is valid
// JSON. It is the readiness probe portForwardEDS's remote phase polls; a
// connection error (refused, reset, EOF from a container that has not
// started listening yet) and a non-2xx response (for example the API
// server's "no endpoints available" 503) are reported as not ready so the
// caller keeps waiting. The client's timeout bounds every probe, so a
// broken tunnel cannot stall the wait.
func edsStateReady(client *http.Client, base string) (bool, string) {
	req, err := http.NewRequest(http.MethodGet, base+"/api/state", nil)
	if err != nil {
		return false, err.Error()
	}
	resp, err := client.Do(req)
	if err != nil {
		return false, err.Error()
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return false, fmt.Sprintf("HTTP %d (body read error: %v)", resp.StatusCode, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return false, fmt.Sprintf("HTTP %d", resp.StatusCode)
	}
	if !json.Valid(body) {
		return false, fmt.Sprintf("HTTP %d with a non-JSON body", resp.StatusCode)
	}
	return true, ""
}

// TestEDSStateReady pins the remote-readiness probe portForwardEDS polls
// (GET /api/state) against the shapes it must accept and reject: a
// successful 2xx JSON response is ready; a refused connection, a mid-body
// EOF (the warm-boot failure mode the review reproduced), a non-2xx
// response, and a 2xx response with a non-JSON body are all not ready, so
// the wait keeps polling. It is a plain Go test (no cluster, no Ginkgo)
// and runs targeted as `go test -tags=e2e -run TestEDSStateReady`.
func TestEDSStateReady(t *testing.T) {
	client := &http.Client{Timeout: 2 * time.Second}

	// A closed server's address refuses connections (the remote endpoint
	// is not listening yet).
	dead := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	deadURL := dead.URL
	dead.Close()
	if ready, errText := edsStateReady(client, deadURL); ready {
		t.Fatalf("a refused connection must not report ready (error %q)", errText)
	}

	// A server that cuts the connection mid-body (the EOF failure mode the
	// review reproduced on warm clusters).
	eof := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		conn, _, hijackErr := w.(http.Hijacker).Hijack()
		if hijackErr != nil {
			return
		}
		_, _ = fmt.Fprint(conn, "HTTP/1.1 200 OK\r\nContent-Length: 32\r\n\r\npartial")
		_ = conn.Close()
	}))
	defer eof.Close()
	if ready, errText := edsStateReady(client, eof.URL); ready {
		t.Fatalf("a mid-body EOF must not report ready (error %q)", errText)
	}

	// A non-2xx response keeps the wait going.
	notSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "no endpoints available", http.StatusServiceUnavailable)
	}))
	defer notSrv.Close()
	if ready, _ := edsStateReady(client, notSrv.URL); ready {
		t.Fatal("a 503 response must not report ready")
	}

	// A 2xx response whose body is not JSON is not the EDS state endpoint.
	nonJSON := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, "not json")
	}))
	defer nonJSON.Close()
	if ready, _ := edsStateReady(client, nonJSON.URL); ready {
		t.Fatal("a 200 response with a non-JSON body must not report ready")
	}

	// The successful shape: GET /api/state answered with 2xx JSON.
	state := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/state" {
			http.NotFound(w, r)
			return
		}
		_, _ = fmt.Fprint(w, `{"design":{"entries":[]},"flow":{}}`)
	}))
	defer state.Close()
	if ready, errText := edsStateReady(client, state.URL); !ready {
		t.Fatalf("a successful 2xx JSON response must report ready (error %q)", errText)
	}
}

// TestProcessExitCleanup pins the completion/cleanup lifecycle
// portForwardEDS shares: the wait loops and the cleanup observe one
// process through the same broadcast completion signal. The first case is
// the exact sequence the former one-shot exit channel deadlocked on - the
// process exits, the wait loop's select observes the exit, and fail's
// cleanup drains the channel - expressed here as: observe completion,
// then cleanup must still return promptly. The remaining cases cover
// cleanup while the process is still running, repeated cleanup, and exit-
// status availability. Every cleanup call is bounded: under the old
// consuming pattern the first case blocks until the bound and the test
// fails; under the broadcast-done pattern every case passes, also under
// -race.
func TestProcessExitCleanup(t *testing.T) {
	// The process exits, an observer detects completion without consuming
	// it, and cleanup returns promptly with the exit status still
	// available.
	cmd := exec.Command("sh", "-c", "exit 3")
	if err := cmd.Start(); err != nil {
		t.Fatalf("starting the short-lived process: %v", err)
	}
	exit := startProcessExit(cmd)
	awaitProcessCompletion(t, exit, "an already-exited process")
	boundedCleanup(t, exit.cleanup, "after the observer detected completion")
	// Repeated cleanup is a no-op and returns promptly.
	boundedCleanup(t, exit.cleanup, "on the second call")
	// Exit-status availability: the stored error reports exit code 3.
	waitErr, ok := exit.wait().(*exec.ExitError)
	if !ok || waitErr.ExitCode() != 3 {
		t.Fatalf("the stored exit status must report exit code 3; got %v", exit.wait())
	}

	// Cleanup while the process is still running kills it and returns
	// promptly; completion is still observable afterwards and a further
	// repeated call stays a no-op.
	long := exec.Command("sh", "-c", "sleep 30")
	if err := long.Start(); err != nil {
		t.Fatalf("starting the long-lived process: %v", err)
	}
	live := startProcessExit(long)
	boundedCleanup(t, live.cleanup, "while the process is still running")
	awaitProcessCompletion(t, live, "after cleanup killed the process")
	boundedCleanup(t, live.cleanup, "on the third call")
}

// awaitProcessCompletion blocks until the process's completion is
// observable, bounded so a missing completion fails the test instead of
// hanging it.
func awaitProcessCompletion(t *testing.T, exit *processExit, context string) {
	t.Helper()
	select {
	case <-exit.done:
	case <-time.After(10 * time.Second):
		t.Fatalf("completion of %s was not observed within the bound", context)
	}
}

// boundedCleanup runs cleanup and fails the test if it does not return
// within the bound - the old one-shot channel pattern blocked here
// forever on the already-consumed exit value.
func boundedCleanup(t *testing.T, cleanup func(), context string) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		cleanup()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatalf("cleanup %s did not return within the bound", context)
	}
}

// edsDo runs one request against the EDS API base URL and returns the
// response status and body; it is the single transport seam for the
// API-driven specs.
func edsDo(base, method, path string, payload any) (int, []byte) {
	var body io.Reader
	if payload != nil {
		encoded, err := json.Marshal(payload)
		Expect(err).NotTo(HaveOccurred())
		body = bytes.NewReader(encoded)
	}
	req, err := http.NewRequest(method, base+path, body)
	Expect(err).NotTo(HaveOccurred())
	resp, err := http.DefaultClient.Do(req)
	Expect(err).NotTo(HaveOccurred(), "the EDS API %s %s did not transport", method, path)
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	Expect(err).NotTo(HaveOccurred())
	return resp.StatusCode, data
}

// edsAddEntry posts POST /api/entries and returns the EDS-assigned entry id
// (>= 5; the baseline ids 1-4 are refused as read-only).
func edsAddEntry(base, parameter string, value int) int {
	code, data := edsDo(base, http.MethodPost, "/api/entries", map[string]any{"parameter": parameter, "value": value})
	Expect(code).To(Equal(http.StatusOK), "POST /api/entries (%s=%d) refused (HTTP %d): %s", parameter, value, code, data)
	var out struct {
		ID int `json:"id"`
	}
	Expect(json.Unmarshal(data, &out)).To(Succeed())
	Expect(out.ID).To(BeNumerically(">=", 5), "the EDS must assign ids >= 5 (the baseline 1-4 is read-only); got %d", out.ID)
	return out.ID
}

// edsAddRecipe posts POST /api/recipes and returns the EDS-assigned
// parameterset_id (>= 5).
func edsAddRecipe(base string, arrivalRateID, serviceRateID, runDurationID, scenarioSeedID int) int {
	code, data := edsDo(base, http.MethodPost, "/api/recipes", map[string]any{
		"arrival_rate_id":  arrivalRateID,
		"service_rate_id":  serviceRateID,
		"run_duration_id":  runDurationID,
		"scenario_seed_id": scenarioSeedID,
	})
	Expect(code).To(Equal(http.StatusOK), "POST /api/recipes (%d,%d,%d,%d) refused (HTTP %d): %s", arrivalRateID, serviceRateID, runDurationID, scenarioSeedID, code, data)
	var out struct {
		ParametersetID int `json:"parameterset_id"`
	}
	Expect(json.Unmarshal(data, &out)).To(Succeed())
	Expect(out.ParametersetID).To(BeNumerically(">=", 5))
	return out.ParametersetID
}

// edsAddScenario posts POST /api/scenarios and returns the scenario's
// in-process index.
func edsAddScenario(base string, priority, numberOfReps int, confidenceMetric float64, parametersetID int) int {
	code, data := edsDo(base, http.MethodPost, "/api/scenarios", map[string]any{
		"priority":          priority,
		"number_of_reps":    numberOfReps,
		"confidence_metric": confidenceMetric,
		"parameterset_id":   parametersetID,
	})
	Expect(code).To(Equal(http.StatusOK), "POST /api/scenarios (priority=%d, parameterset_id=%d) refused (HTTP %d): %s", priority, parametersetID, code, data)
	var out struct {
		Index int `json:"index"`
	}
	Expect(json.Unmarshal(data, &out)).To(Succeed())
	return out.Index
}

// edsSave posts POST /api/save (the Save Experiment action) and returns the
// persisted entry and recipe counts.
func edsSave(base string) (int, int) {
	code, data := edsDo(base, http.MethodPost, "/api/save", nil)
	Expect(code).To(Equal(http.StatusOK), "POST /api/save refused (HTTP %d): %s", code, data)
	var out struct {
		SavedEntries int `json:"saved_entries"`
		SavedRecipes int `json:"saved_recipes"`
	}
	Expect(json.Unmarshal(data, &out)).To(Succeed())
	return out.SavedEntries, out.SavedRecipes
}

// edsStart posts POST /api/start (the Start Experiment action) and returns
// the batch id and the number of published scenarios (the delta).
func edsStart(base string) (string, int) {
	code, data := edsDo(base, http.MethodPost, "/api/start", nil)
	Expect(code).To(Equal(http.StatusOK), "POST /api/start refused (HTTP %d): %s", code, data)
	var out struct {
		BatchID   string `json:"batch_id"`
		Status    string `json:"status"`
		Published int    `json:"published"`
	}
	Expect(json.Unmarshal(data, &out)).To(Succeed())
	Expect(out.Status).To(Equal("inserted"), "the Start publish must report inserted; got %q", out.Status)
	Expect(out.BatchID).NotTo(BeEmpty())
	return out.BatchID, out.Published
}

// edsFinish posts POST /api/finish (the Finish Experiment action - the
// finalization batch, irrevocable) and returns the finalization batch id.
func edsFinish(base string) string {
	code, data := edsDo(base, http.MethodPost, "/api/finish", nil)
	Expect(code).To(Equal(http.StatusOK), "POST /api/finish refused (HTTP %d): %s", code, data)
	var out struct {
		BatchID string `json:"batch_id"`
		Status  string `json:"status"`
	}
	Expect(json.Unmarshal(data, &out)).To(Succeed())
	Expect(out.Status).To(Equal("inserted"), "the Finish publish must report inserted; got %q", out.Status)
	Expect(out.BatchID).NotTo(BeEmpty())
	return out.BatchID
}

// errValImage is the single red delta of the Validation-Error spec: a
// tag-form image reference without a digest, which the operator's
// validateExperiment rejects at the pre-creation gate (FEATURE.md D1,
// flavor 1). The unresolvable host keeps the reference unmistakably
// tag-form without needing a live registry.
const errValImage = "registry.example.invalid/translator:v1"

// errProvBlockerNodePort is the constant NodePort the Provisioning-Error
// spec's blocker Service holds before the red experiment requests the same
// port (FEATURE.md D1, flavor 2, creation variant). A fixed value in the
// valid 30000-32767 NodePort range keeps the API server's allocation
// conflict deterministic.
const errProvBlockerNodePort = int32(32700)

// errReadyImage is the single red delta of the readiness-watchdog spec
// (FEATURE.md D1, flavor 3): a well-formed OCI digest reference that does not
// exist in any registry - syntactically valid name@sha256:<64 lowercase hex>
// (so the operator's validation gate passes and provisioning completes),
// unresolvable (so the translator image pull fails observably and the
// readiness watchdog eventually drives the experiment to Error).
const errReadyImage = "registry.example.invalid/translator@sha256:" +
	"0000000000000000000000000000000000000000000000000000000000000000"

// buildRedExperiment is the red-experiment builder (FEATURE.md design
// pattern 1): it Gets the live green experiment, deep-copies the CR, renames
// the copy to name, and strips the live object's identity and status so the
// copy is a fresh CR. The caller applies exactly one red delta to the
// returned spec. The copy keeps the green databases, translator, and PPS
// contracts verbatim, so the delta alone drives the failure and the specs
// never hand-write a CR apart from the live profile. The name must satisfy
// the operator's lowercase DNS-label rule (<= 63 chars), which the red names
// inherit from the green name the cluster already admitted.
func buildRedExperiment(ctx context.Context, k8sClient client.Client, greenKey types.NamespacedName, name string) *experimentalpha4.SimulationExperiment {
	Expect(len(name)).To(BeNumerically("<=", 63),
		"the red experiment name %q must satisfy the operator's lowercase DNS-label rule (<= 63 chars)", name)
	green := &experimentalpha4.SimulationExperiment{}
	Expect(k8sClient.Get(ctx, greenKey, green)).To(Succeed())
	red := green.DeepCopy()
	red.Name = name
	red.ResourceVersion = ""
	red.UID = ""
	red.CreationTimestamp = metav1.Time{}
	red.Status = experimentalpha4.SimulationExperimentStatus{}
	return red
}

// ownedChild pairs one operator-owned resource kind with the name it carries
// for an experiment.
type ownedChild struct {
	kind string
	obj  client.Object
	name string
}

// ownedChildren enumerates every owned resource name the operator provisions
// for an experiment named name, in provisionComponents order (detaildb ->
// resultdb -> translator -> PPS -> EDS): the five component Deployments, the
// five Services, the two database connection Secrets, and the translator
// ConfigMap. The runner ServiceAccount is named from the experiment UID
// rather than the experiment name and is appended by observeOwnedChildren
// through runnerServiceAccountName.
func ownedChildren(name string) []ownedChild {
	return []ownedChild{
		{kind: "Deployment", obj: &appsv1.Deployment{}, name: name + "-detaildb"},
		{kind: "Service", obj: &corev1.Service{}, name: name + "-detaildb-svc"},
		{kind: "Secret", obj: &corev1.Secret{}, name: name + "-detaildb-sct"},
		{kind: "Deployment", obj: &appsv1.Deployment{}, name: name + "-resultdb"},
		{kind: "Service", obj: &corev1.Service{}, name: name + "-resultdb-svc"},
		{kind: "Secret", obj: &corev1.Secret{}, name: name + "-resultdb-sct"},
		{kind: "ConfigMap", obj: &corev1.ConfigMap{}, name: name + "-translator-cfg"},
		{kind: "Deployment", obj: &appsv1.Deployment{}, name: name + "-translator"},
		{kind: "Service", obj: &corev1.Service{}, name: name + "-translator-svc"},
		{kind: "Deployment", obj: &appsv1.Deployment{}, name: name + "-pps"},
		{kind: "Service", obj: &corev1.Service{}, name: name + "-pps-svc"},
		{kind: "Deployment", obj: &appsv1.Deployment{}, name: name + "-eds"},
		{kind: "Service", obj: &corev1.Service{}, name: name + "-eds-svc"},
	}
}

// runnerServiceAccountName derives the deterministic runner ServiceAccount
// name simrunner-<12-char-UID-prefix> the operator provisions last in
// provisionComponents: the lowercased UID with hyphens stripped, truncated
// to 12 characters. The operator and the Scenario Manager derive the same
// name from the experiment UID by contract.
func runnerServiceAccountName(uid types.UID) string {
	prefix := strings.ToLower(strings.ReplaceAll(string(uid), "-", ""))
	if len(prefix) > 12 {
		prefix = prefix[:12]
	}
	return "simrunner-" + prefix
}

// ownedChildState is one owned child's observed state in the namespace.
type ownedChildState struct {
	kind  string
	name  string
	state string // "present", "absent", or "error: ..."
}

// observeOwnedChildren Gets every owned child of the experiment named name -
// the provisionComponents set (detaildb, resultdb, translator, PPS) plus the
// deterministic runner ServiceAccount, in that order - and reports each
// child's observed state. An unexpected Get failure is reported as
// "error: ..." rather than "absent" so the inventory never hides a client
// error behind an absence.
func observeOwnedChildren(ctx context.Context, k8sClient client.Client, namespace, name string, uid types.UID) []ownedChildState {
	children := ownedChildren(name)
	children = append(children, ownedChild{kind: "ServiceAccount", obj: &corev1.ServiceAccount{}, name: runnerServiceAccountName(uid)})
	states := make([]ownedChildState, 0, len(children))
	for _, child := range children {
		state := "present"
		err := k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: child.name}, child.obj)
		switch {
		case err == nil:
		case apierrors.IsNotFound(err):
			state = "absent"
		default:
			state = "error: " + err.Error()
		}
		states = append(states, ownedChildState{kind: child.kind, name: child.name, state: state})
	}
	return states
}

// ownedChildrenText renders the observed inventory as one
// "<kind> <name>=<state>" line per owned child: the children-inventory
// evidence the Error-flavor specs persist to the artifact directory.
func ownedChildrenText(states []ownedChildState) string {
	lines := make([]string, 0, len(states))
	for _, state := range states {
		lines = append(lines, state.kind+" "+state.name+"="+state.state)
	}
	return strings.Join(lines, "\n")
}
