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

// Package core is the Scenario Manager composition entry point.
// RunScenarioManager is the active binary entry point invoked by cmd/main.go:
// it performs startup validation in the exact order and
// classification required by the SM startup failure class, connects to NATS and
// JetStream, reconciles streams and consumers, constructs the experiment
// informer, the four NATS adapters, the selection loop, the evaluation-request
// publication loop, the PPS-evaluation consumer, and the runner-start,
// observation, and aggregate schedulers, starts them, flips the explicit
// readiness reporter to ready at the same point immediately before emitting
// the existing "Scenario Manager is ready" log, blocks on the context, flips
// the reporter back to not ready, and joins every started component on
// shutdown.
//
// It owns no domain logic; it only constructs and starts the components owned by
// the informer, natsadapter, selection, ready, evaluationpub, verdict,
// runnerstart, observation, and aggregate packages.
package core

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"net/url"
	"os"
	"sync"
	"time"

	experimentalpha4 "github.com/D4NS3U/cbse/experiment-operator/api/alpha4"
	"github.com/D4NS3U/cbse/scenario-manager/internal/aggregate"
	"github.com/D4NS3U/cbse/scenario-manager/internal/config"
	"github.com/D4NS3U/cbse/scenario-manager/internal/evaluationpub"
	"github.com/D4NS3U/cbse/scenario-manager/internal/eventlog"
	"github.com/D4NS3U/cbse/scenario-manager/internal/informer"
	"github.com/D4NS3U/cbse/scenario-manager/internal/jobadapter"
	"github.com/D4NS3U/cbse/scenario-manager/internal/nats"
	"github.com/D4NS3U/cbse/scenario-manager/internal/observation"
	"github.com/D4NS3U/cbse/scenario-manager/internal/persistence"
	"github.com/D4NS3U/cbse/scenario-manager/internal/rbac"
	"github.com/D4NS3U/cbse/scenario-manager/internal/ready"
	"github.com/D4NS3U/cbse/scenario-manager/internal/runnerstart"
	"github.com/D4NS3U/cbse/scenario-manager/internal/selection"
	"github.com/D4NS3U/cbse/scenario-manager/internal/translatorconfig"
	"github.com/D4NS3U/cbse/scenario-manager/internal/verdict"
	_ "github.com/jackc/pgx/v5/stdlib" // pgx driver for database/sql
	natsgo "github.com/nats-io/nats.go"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	clientcmd "k8s.io/client-go/tools/clientcmd" //nolint:staticcheck // kubeconfig path fallback is intentional for local dev
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Env var names for the Core DB connection and the NATS broker URL.
const (
	coreDBDSNEnv      = "SCENARIO_MANAGER_CORE_DB_DSN"
	coreDBUserEnv     = "SCENARIO_MANAGER_CORE_DB_USER"
	coreDBPasswordEnv = "SCENARIO_MANAGER_CORE_DB_PASSWORD"
	natsURLEnv        = "SCENARIO_MANAGER_NATS_URL"
	natsUserEnv       = "SCENARIO_MANAGER_NATS_USER"
	natsPasswordEnv   = "SCENARIO_MANAGER_NATS_PASSWORD"
	// kubeconfigEnv optionally overrides the in-cluster REST config for local
	// development; production uses the in-cluster service account.
	kubeconfigEnv = "SCENARIO_MANAGER_KUBECONFIG"
)

// startupConfig carries the validated pure-configuration values that
// RunScenarioManager uses to construct components.
type startupConfig struct {
	workers                int
	watchNamespace         string
	natsURL                string
	maxAttempts            int
	publishRecoveryTimeout time.Duration
}

// readinessReporter is the explicit-dependency readiness state that
// RunScenarioManager transitions at the ready and shutdown boundaries. The
// production value is the internal/health.Readiness wired by cmd/main.go; a
// nil reporter disables the transition (tests that do not exercise the
// readiness endpoint). There is deliberately no package-global mutable
// readiness state.
type readinessReporter interface {
	Ready()
	NotReady()
}

// RunScenarioManager is the Scenario Manager composition entry point invoked
// by cmd/main.go. It performs startup validation in the SM startup
// failure-class order (runner-start worker count, messaging subject/stream
// canonicality, single release/experiment watch namespace, Core DB schema,
// namespaced Kubernetes authorization, authentication-free NATS), connects to
// NATS and JetStream and reconciles streams and consumers, constructs and
// starts the experiment informer (scoped to the watch namespace), the four
// NATS adapters, the selection loop, the evaluation-request publication loop,
// the PPS-evaluation consumer, and the runner-start, observation, and
// aggregate schedulers, and only after every component has started flips the
// explicit readiness reporter to ready at the same point immediately before
// emitting the ready log. It blocks on ctx, flips the reporter back to not
// ready before the shutdown join, and joins every started component on
// shutdown. Any startup configuration failure is fatal and terminates the
// process before any informer, consumer, selector, or scheduler starts.
func RunScenarioManager(ctx context.Context, readiness readinessReporter) {
	cfg, err := validatePureConfig(os.Getenv)
	if err != nil {
		log.Fatalf("Scenario Manager startup configuration error: %v", err)
	}
	cfg.maxAttempts = translatorconfig.LoadMaxAttempts()
	cfg.publishRecoveryTimeout = translatorconfig.LoadPublishRecoveryTimeout()

	// Core DB: open from the DSN, then validate the schema before any business
	// processing starts. A malformed DSN or an incompatible schema is a fatal
	// startup error.
	store, db, err := openCoreDB(ctx)
	if err != nil {
		log.Fatalf("Scenario Manager startup: core DB: %v", err)
	}
	defer func() { _ = db.Close() }()
	if err := persistence.EnsureSchema(ctx, store); err != nil {
		log.Fatalf("Scenario Manager startup: core DB schema: %v", err)
	}

	// Kubernetes: build the in-cluster REST config, the controller-runtime
	// client, and the client-go clientset. rbac.Verify rejects a denied
	// required namespaced authorization check before any component starts.
	restCfg, err := loadRESTConfig()
	if err != nil {
		log.Fatalf("Scenario Manager startup: kubernetes config: %v", err)
	}
	k8sScheme, err := buildK8sScheme()
	if err != nil {
		log.Fatalf("Scenario Manager startup: kubernetes scheme: %v", err)
	}
	k8sClient, err := client.New(restCfg, client.Options{Scheme: k8sScheme})
	if err != nil {
		log.Fatalf("Scenario Manager startup: kubernetes client: %v", err)
	}
	clientset, err := kubernetes.NewForConfig(restCfg)
	if err != nil {
		log.Fatalf("Scenario Manager startup: kubernetes clientset: %v", err)
	}
	if _, err := rbac.Verify(ctx, clientset, cfg.watchNamespace); err != nil {
		log.Fatalf("Scenario Manager startup: authorization: %v", err)
	}

	// NATS: validate the URL and legacy credentials, then connect with no
	// credentials and reconcile the three streams and three SM-owned consumers.
	natsURL, err := validateNATSConfig(os.Getenv)
	if err != nil {
		log.Fatalf("Scenario Manager startup: NATS config: %v", err)
	}
	cfg.natsURL = natsURL
	nc, js, err := connectNATS(cfg.natsURL)
	if err != nil {
		log.Fatalf("Scenario Manager startup: NATS: %v", err)
	}
	defer nc.Close()
	if err := nats.ReconcileStreamsAndConsumers(js); err != nil {
		log.Fatalf("Scenario Manager startup: reconcile streams and consumers: %v", err)
	}

	// Construct the components.
	msgCleaner := nats.NewNATSDeletionClient(js)
	dispatch := informer.NewProductionDispatcher(k8sClient, store, msgCleaner)
	inf, err := informer.NewInformer(informer.Config{RESTConfig: restCfg, Scheme: k8sScheme, Namespace: cfg.watchNamespace}, dispatch)
	if err != nil {
		log.Fatalf("Scenario Manager startup: informer: %v", err)
	}

	readyHandler := ready.NewHandler(k8sClient, store, cfg.maxAttempts)
	adapters := nats.NewAdapters(nc, js, k8sClient, db, readyHandler.Handle)
	publisher := nats.NewTranslationRequestPublisher(js)
	verdictHandler := verdict.NewHandler(k8sClient, db)
	evalRequestPublisher := nats.NewEvaluationRequestPublisher(js)
	availability := nats.NewEDSAvailabilityResponder(adapters)
	edsBatch := nats.NewEDSBatchConsumer(adapters)
	translatorReady := nats.NewTranslatorReadyConsumer(adapters)
	ppsEvaluation := nats.NewPPSEvaluationConsumer(adapters)

	selDeps, err := selection.NewProductionDependencies(selection.ProductionDeps{
		K8s:         k8sClient,
		Store:       store,
		Publisher:   publisher,
		MaxAttempts: cfg.maxAttempts,
	})
	if err != nil {
		log.Fatalf("Scenario Manager startup: selection dependencies: %v", err)
	}
	selector, err := selection.NewSelector(publisher, cfg.publishRecoveryTimeout, selDeps)
	if err != nil {
		log.Fatalf("Scenario Manager startup: selection: %v", err)
	}
	evalDeps, err := evaluationpub.NewProductionDependencies(evaluationpub.ProductionDeps{
		K8s:       k8sClient,
		Store:     store,
		JS:        js,
		Publisher: evalRequestPublisher,
	})
	if err != nil {
		log.Fatalf("Scenario Manager startup: evaluation-publication dependencies: %v", err)
	}
	evalPublisher, err := evaluationpub.NewPublisher(evalRequestPublisher, evalDeps)
	if err != nil {
		log.Fatalf("Scenario Manager startup: evaluation-publication loop: %v", err)
	}

	adapter := jobadapter.NewControllerRuntimeAdapter(k8sClient)
	runnerStartScheduler, err := runnerstart.NewScheduler(
		&runnerstart.PersistenceStore{DB: store},
		adapter,
		runnerstart.Config{Workers: cfg.workers},
	)
	if err != nil {
		log.Fatalf("Scenario Manager startup: runner-start scheduler: %v", err)
	}
	// Production scenario-observability wiring: attach the process logger to the
	// runner-start scheduler before Start so its allowlisted eventlog records
	// (creation, adoption, and the terminal failure with the failing step)
	// reach the SM log instead of being discarded by the NopLogger default.
	// Records carry only the allowlisted scenario fields and the adapter's
	// bounded short reason — never credentials or recipe payloads.
	runnerStartScheduler.SetLogger(eventRecordLogger{})
	observationScheduler, err := observation.NewScheduler(
		&observation.PersistenceStore{DB: store},
		adapter,
		observation.Config{Workers: 4},
	)
	if err != nil {
		log.Fatalf("Scenario Manager startup: observation scheduler: %v", err)
	}
	// The aggregate verdict pass reports the SM-owned scenarioManagerVerdict
	// through the status subresource; it reads only Core DB and Kubernetes.
	// Its experiment list is bound to the validated watch namespace: the
	// one-release/one-watched-namespace contract and the namespaced Role
	// grant no cluster-scope list, so the pass never falls back to one.
	aggregateKube, err := aggregate.NewKube(k8sClient, cfg.watchNamespace)
	if err != nil {
		log.Fatalf("Scenario Manager startup: aggregate kube: %v", err)
	}
	aggregateScheduler, err := aggregate.NewScheduler(
		&aggregate.PersistenceStore{DB: store},
		aggregateKube,
		aggregate.Config{},
	)
	if err != nil {
		log.Fatalf("Scenario Manager startup: aggregate scheduler: %v", err)
	}

	// Start the components in dependency order: the informer registers projects
	// and installs finalizers; the NATS consumers then consume on the
	// reconciled durables; the selection and evaluation-publication loops and
	// schedulers then discover DB rows. Only after every component has started
	// is the ready transition performed and the ready log emitted.
	if err := inf.Start(ctx); err != nil {
		log.Fatalf("Scenario Manager startup: informer start: %v", err)
	}
	if err := availability.Start(ctx); err != nil {
		log.Fatalf("Scenario Manager startup: EDS availability: %v", err)
	}
	if err := edsBatch.Start(ctx); err != nil {
		log.Fatalf("Scenario Manager startup: EDS batch consumer: %v", err)
	}
	if err := translatorReady.StartTranslatorReadyConsumer(ctx, readyHandler.Handle); err != nil {
		log.Fatalf("Scenario Manager startup: translator-ready consumer: %v", err)
	}
	if err := ppsEvaluation.StartPPSEvaluationConsumer(ctx, verdictHandler.Handle); err != nil {
		log.Fatalf("Scenario Manager startup: pps-evaluation consumer: %v", err)
	}
	selectorDone, err := selector.Start(ctx)
	if err != nil {
		log.Fatalf("Scenario Manager startup: selection loop: %v", err)
	}
	evalPublisherDone, err := evalPublisher.Start(ctx)
	if err != nil {
		log.Fatalf("Scenario Manager startup: evaluation-publication loop: %v", err)
	}
	runnerStartScheduler.Start()
	observationScheduler.Start()
	aggregateScheduler.Start()

	// The readiness endpoint flips to 200 at exactly this point — the same
	// point immediately before the ready log, after every component start —
	// and no earlier. markReady is the single transition point shared by the
	// /readyz answer and the ready log.
	markReady(readiness)

	<-ctx.Done()

	// The readiness endpoint returns to 503 before the shutdown join so the
	// Pod is not ready while components are joining.
	if readiness != nil {
		readiness.NotReady()
	}

	// Join every started component that owns a join handle. The NATS consumers
	// stop when the connection closes; the informer and schedulers have explicit
	// shutdown joins.
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer shutdownCancel()
	var wg sync.WaitGroup
	wg.Add(4)
	go func() { defer wg.Done(); inf.Shutdown() }()
	go func() { defer wg.Done(); _ = runnerStartScheduler.Shutdown(shutdownCtx) }()
	go func() { defer wg.Done(); _ = observationScheduler.Shutdown(shutdownCtx) }()
	go func() { defer wg.Done(); _ = aggregateScheduler.Shutdown(shutdownCtx) }()
	if selectorDone != nil {
		<-selectorDone
	}
	if evalPublisherDone != nil {
		<-evalPublisherDone
	}
	wg.Wait()
	log.Printf("Scenario Manager shutdown complete: %v", ctx.Err())
}

// eventRecordLogger is the production scenario-observability logger attached
// to the runner-start scheduler. It emits one eventlog.Record as one process
// log line carrying exactly the record's allowlisted fields: the event kind,
// the scenario identity, the deterministic Job name, the repetition counts,
// the stable outcome, the allowlisted failing step (fail records only), and
// the adapter's bounded short reason. It formats no object contents, ConfigMap
// data, or credential material beyond the record's fields.
type eventRecordLogger struct{}

// Log implements eventlog.Logger for the production process logger. The
// standard log package serializes concurrent worker emissions.
func (eventRecordLogger) Log(rec eventlog.Record) {
	log.Printf("runner-start scenario-observability: event=%s namespace=%s experiment=%s scenario_id=%d attempt=%d job=%s requested_reps=%d computed_reps=%d outcome=%s stage=%s reason=%s",
		rec.Event, rec.Namespace, rec.Experiment, rec.ScenarioID, rec.Attempt,
		rec.JobName, rec.RequestedReps, rec.ComputedReps, rec.Outcome, rec.Stage, rec.Reason)
}

// markReady flips the explicit readiness state to ready and emits the
// existing "Scenario Manager is ready" log. It is the single point where the
// /readyz 200 transition and the ready log agree: RunScenarioManager calls
// it only after the last component start, so both become true at exactly the
// same point, and the log never leads the readiness answer.
func markReady(readiness readinessReporter) {
	if readiness != nil {
		readiness.Ready()
	}
	log.Println("Scenario Manager is ready")
}

// validatePureConfig performs the startup configuration checks that need no
// external dependency: the runner-start worker count, the messaging subject
// template / stream name canonicality, and the single release/experiment
// watch namespace (v0.1 has no cluster-wide fallback). It is factored out so
// the configuration failure classes can be tested in isolation without a DB,
// Kubernetes, or NATS.
func validatePureConfig(getenv func(string) string) (startupConfig, error) {
	workers, err := config.ParseRunnerStartWorkers(getenv(config.RunnerStartWorkersEnv))
	if err != nil {
		return startupConfig{}, err
	}
	if err := nats.ValidateTemplates(getenv); err != nil {
		return startupConfig{}, err
	}
	if err := nats.ValidateStreamNames(getenv); err != nil {
		return startupConfig{}, err
	}
	watchNamespace, err := config.ParseWatchNamespace(getenv(config.WatchNamespaceEnv))
	if err != nil {
		return startupConfig{}, err
	}
	return startupConfig{workers: workers, watchNamespace: watchNamespace}, nil
}

// validateNATSConfig validates the NATS URL and legacy credential env vars. The
// alpha4 NATS contract is authentication-free: the URL must not contain user
// information, and the legacy SCENARIO_MANAGER_NATS_USER/PASSWORD env vars must
// be empty. A non-empty legacy credential or a credential-bearing URL is a
// fatal startup configuration error.
func validateNATSConfig(getenv func(string) string) (string, error) {
	natsURL := getenv(natsURLEnv)
	if natsURL == "" {
		return "", fmt.Errorf("%s is not set", natsURLEnv)
	}
	if u, err := url.Parse(natsURL); err != nil {
		return "", fmt.Errorf("%s is malformed: %w", natsURLEnv, err)
	} else if u.User != nil {
		return "", fmt.Errorf("%s must not contain user information", natsURLEnv)
	}
	if getenv(natsUserEnv) != "" {
		return "", fmt.Errorf("legacy %s must be empty; alpha4 NATS is authentication-free", natsUserEnv)
	}
	if getenv(natsPasswordEnv) != "" {
		return "", fmt.Errorf("legacy %s must be empty; alpha4 NATS is authentication-free", natsPasswordEnv)
	}
	return natsURL, nil
}

// openCoreDB opens the Core DB from the DSN, user, and password env vars and
// returns a persistence.Store over the pool plus the raw *sql.DB (for shutdown).
// A missing or malformed DSN, user, or password is a fatal startup error.
func openCoreDB(ctx context.Context) (persistence.Store, *sql.DB, error) {
	baseDSN := os.Getenv(coreDBDSNEnv)
	if baseDSN == "" {
		return nil, nil, fmt.Errorf("%s is not set", coreDBDSNEnv)
	}
	user := os.Getenv(coreDBUserEnv)
	if user == "" {
		return nil, nil, fmt.Errorf("%s is not set", coreDBUserEnv)
	}
	password := os.Getenv(coreDBPasswordEnv)
	if password == "" {
		return nil, nil, fmt.Errorf("%s is not set", coreDBPasswordEnv)
	}
	finalDSN, err := buildCoreDBConnString(baseDSN, user, password)
	if err != nil {
		return nil, nil, fmt.Errorf("malformed core DB DSN: %w", err)
	}
	db, err := sql.Open("pgx", finalDSN)
	if err != nil {
		return nil, nil, fmt.Errorf("open core DB: %w", err)
	}
	pingCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := db.PingContext(pingCtx); err != nil {
		_ = db.Close()
		return nil, nil, fmt.Errorf("ping core DB: %w", err)
	}
	return persistence.NewStore(db), db, nil
}

// buildCoreDBConnString merges the base DSN with the provided credentials so
// the pgx driver receives a fully-qualified connection string.
func buildCoreDBConnString(base, username, password string) (string, error) {
	parsed, err := url.Parse(base)
	if err != nil {
		return "", err
	}
	parsed.User = url.UserPassword(username, password)
	return parsed.String(), nil
}

// loadRESTConfig returns the in-cluster REST config, or a kubeconfig-based
// config when SCENARIO_MANAGER_KUBECONFIG is set (local development). A
// syntactically valid but unavailable API server is a retryable dependency
// failure surfaced by the caller.
func loadRESTConfig() (*rest.Config, error) {
	if kubeconfig := os.Getenv(kubeconfigEnv); kubeconfig != "" {
		return clientcmd.BuildConfigFromFlags("", kubeconfig)
	}
	return rest.InClusterConfig()
}

// buildK8sScheme returns a scheme that knows the alpha4 SimulationExperiment
// and the built-in Kubernetes types so the informer cache and the
// controller-runtime client can decode objects.
func buildK8sScheme() (*runtime.Scheme, error) {
	s := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(s); err != nil {
		return nil, err
	}
	if err := experimentalpha4.AddToScheme(s); err != nil {
		return nil, err
	}
	return s, nil
}

// connectNATS connects to the NATS broker with no credentials and returns the
// connection and a JetStream context. A syntactically valid but unavailable
// NATS server is a retryable dependency failure surfaced to the caller.
func connectNATS(natsURL string) (*natsgo.Conn, natsgo.JetStreamContext, error) {
	nc, err := natsgo.Connect(natsURL, natsgo.Name("Scenario Manager"))
	if err != nil {
		return nil, nil, fmt.Errorf("connect NATS %s: %w", natsURL, err)
	}
	js, err := nc.JetStream()
	if err != nil {
		nc.Close()
		return nil, nil, fmt.Errorf("JetStream context: %w", err)
	}
	return nc, js, nil
}
