# Understanding CBSE and its test pipeline

This guide is the human-facing entry point for the current CBSE implementation and its test system. It is intentionally practical: it explains what works today, where the important code lives, how to run the two test tiers, and how to interpret a smoke-test run.

## The two test tiers

- **Module tier (fully public).** Pure Go toolchain, with no cluster and no registry involved. `make test-fast` — which includes `make verify-generated` — is the gate for every code change; the required-tier contract lives in [`AGENTS.md`](../AGENTS.md).
- **Cluster tier (environment-gated).** The full-stack smoke suite is complete, but it runs only on infrastructure you provide: a conformant cluster ([`CLUSTER_REQUIREMENTS.md`](CLUSTER_REQUIREMENTS.md)), a registry you control (`CBSE_REGISTRY` — required, environment-provided, never defaulted in this repository), a dedicated Docker auth config (`CBSE_REGISTRY_AUTH_FILE`), and an explicit `KUBECONFIG`. The smoke run additionally requires `CBSE_EXPECTED_APISERVER` (the expected API server endpoint for the harness's fail-closed cluster identity check) and `CBSE_RUNNER_REPOSITORY` (the test-runner image repository); neither is defaulted in this repository. The harness owns its ephemeral `cbse-e2e-<run-id>` namespace lifecycle and cleanup; it never deploys test resources to `default` or `kube-system`.

> **Cluster requirements**: CBSE needs Kubernetes >= 1.30 with the `UserNamespacesSupport` feature gate enabled (for the reference Translator's rootless BuildKit sidecar) and experiment namespaces that permit the sidecar's unconfined seccomp/AppArmor profiles (Pod Security enforce `privileged`). See [`CLUSTER_REQUIREMENTS.md`](CLUSTER_REQUIREMENTS.md) for the exact enablement steps, prerequisites, and verification; it is the source the `cbse` Helm chart's prerequisites reference, and [`HELM_INSTALLATION.md`](HELM_INSTALLATION.md) is the user-facing install guide.

## 1. What CBSE currently does

CBSE is a Kubernetes-native research prototype for preparing simulation experiments. The tested path is:

```text
SimulationExperiment (alpha4 custom resource)
                 |
                 v
Experiment Operator -----> Kubernetes workloads for the experiment
                 |
                 v
Scenario Manager <----> PostgreSQL (Core, Result, Scenario Detail)
                 |
                 +----> NATS / JetStream <----> EDS mock
                 |
                 +----> NATS / JetStream <----> reference Translator
                 (builds and runs the scenario's generated runner image
                  via runner-base and publishes the results)
```

In the smoke profile, the Experiment Operator provisions the experiment's owned Kubernetes resources, and the Scenario Manager drives the experiment lifecycle through NATS/JetStream messaging with the EDS mock and the reference Translator. PostgreSQL and NATS/JetStream are real services; the EDS is a deterministic mock; the reference Translator, runner base, and Scenario Detail Database are built from `component-templates/`.

### Implemented and validated

- The active `SimulationExperiment` API is `experiment.cbse.terministic.de/alpha4` — the only served and stored version.
- The operator provisions and removes experiment-owned Kubernetes resources.
- Scenario Manager watches experiment lifecycle changes, persists project, scenario, and result state in PostgreSQL, and handles EDS and Translator messaging through NATS/JetStream.
- The smoke suite proves owned-resource reconciliation, deterministic EDS intake, the full reference Translator build/run/publish chain, idempotent re-reconciliation, and garbage collection of owned resources and persisted rows — together, on a conformant test cluster.

### Still deliberately incomplete

- The EDS component is a deterministic mock: it supplies fixed batches and keep-alives the components that are not implemented yet.
- Replication scheduling and production hardening are not part of the validated smoke path.
- Scenario Manager is temporarily run as UID 0 in the smoke manifest because its image uses a symbolic user. Converting that image to a numeric non-root user is a follow-up hardening task.

## 2. Where to start reading

| Question | Start here | Then read |
| --- | --- | --- |
| What commands are available? | [`Makefile`](../Makefile) | [`AGENTS.md`](../AGENTS.md) |
| What is deployed in a smoke run? | [`test/e2e/manifests/base/stack.yaml`](../test/e2e/manifests/base/stack.yaml) | [`test/e2e/manifests/experiment.yaml`](../test/e2e/manifests/experiment.yaml) |
| What does the smoke suite prove? | [`test/e2e/smoke_test.go`](../test/e2e/smoke_test.go) | [`test/e2e/README.md`](../test/e2e/README.md) |
| How is cluster safety enforced? | [`test/harness/preflight.sh`](../test/harness/preflight.sh) | [`test/harness/smoke.sh`](../test/harness/smoke.sh) |
| How does the operator reconcile an experiment? | [`experiment-operator/internal/controller/simulationexperiment_alpha4_controller.go`](../experiment-operator/internal/controller/simulationexperiment_alpha4_controller.go) | [`experiment-operator/cmd/main.go`](../experiment-operator/cmd/main.go) |
| How does Scenario Manager start? | [`scenario-manager/cmd/main.go`](../scenario-manager/cmd/main.go) | [`scenario-manager/internal/core/app.go`](../scenario-manager/internal/core/app.go) |
| How does EDS intake work? | [`scenario-manager/internal/nats/consumers.go`](../scenario-manager/internal/nats/consumers.go) | [`test/mocks/eds/eds_mock.py`](../test/mocks/eds/eds_mock.py) |
| How does the reference Translator work? | [`scenario-manager/internal/communication/communication.go`](../scenario-manager/internal/communication/communication.go) | [`component-templates/translator/README.md`](../component-templates/translator/README.md) |

## 3. Test directory map

All shared test infrastructure is contained below [`test/`](../test/):

```text
test/
├── harness/       Shell orchestration: preflight, lock, build, diagnose, cleanup
├── e2e/           Kustomize manifests, Go/Ginkgo smoke suite, source-image lock
├── mocks/         EDS mock source plus Dockerfile (and the retained translator mock)
└── README.md
```

The alpha4 reference components live under `component-templates/`:
`component-templates/translator/` (the reference Translator Go module, its
Dockerfile, and the `runner-base/` Python/SimPy/Psycopg base) and
`component-templates/scenario-detail-database/` (the reference Detail Database
image and initialization SQL). See those directories' README files for the
component contracts. The shared source-image lock is `test/e2e/images.lock.env`;
`test/harness/image-lock.sh` loads and validates it for both `build-images.sh`
and `preflight.sh`.

Component-local Go tests remain under `experiment-operator/test/` because that is the conventional Go package layout. They are still run by the root commands below.

## 4. Which command to run

| Command | Use it when | What it does not do |
| --- | --- | --- |
| `make test-fast` | Any Go, CRD, Dockerfile, manifest, or test-harness change | Does not contact a cluster or build/push images |
| `make helm-lint` | Any chart template, values, or schema change | Does not contact a cluster or render to a file |
| `make helm-render` | Any chart template change (render with `--include-crds` into a temp file) | Does not contact a cluster |
| `make test-helm-chart` | Chart logic, values, schema, helper, or chart contract-test change | Does not contact a cluster or mutate anything |
| `make publish-test-images` | You need new component test images in your `CBSE_REGISTRY` | Does not deploy to a cluster |
| `make test-smoke` | Operator, Scenario Manager, mock, image, or Kubernetes integration change | Does not retain a namespace unless asked |
| `make test-helm-smoke` | The full suite must run against a chart-installed shared stack | Is `test-smoke` with `CBSE_STACK_INSTALLER=helm`; same retention rules |
| `make test-e2e-retained` | You need a smoke run retained unconditionally for active debugging | Retains its namespace by design — clean it with `make test-clean RUN_ID=<id>` |
| `make test-helm-lifecycle` | You need chart install → upgrade → guarded-uninstall acceptance evidence | Does not build images; consumes digest-pinned images from `HELM_IMAGES_ENV` |
| `make test-diagnose RUN_ID=<id>` | A retained failure needs fresh diagnostics | Does not change workloads |
| `make test-clean RUN_ID=<id>` | `CBSE_KEEP_ON_FAILURE=1` retained a failed namespace | Does not delete the shared CRD or the harness's helper namespaces |

`CBSE_REGISTRY` is required and environment-provided for `publish-test-images`, `test-smoke`, `test-helm-smoke`, and `test-e2e-retained`; those targets fail fast when it is unset. `CBSE_EXPECTED_APISERVER` and `CBSE_RUNNER_REPOSITORY` are likewise required and environment-provided for `test-smoke`, `test-helm-smoke`, and `test-e2e-retained`, which fail fast when either is unset. Set `CBSE_KEEP_NAMESPACE=1` on `make test-smoke` to retain a successful run's namespace for manual inspection. To reuse already-published images instead of building, set `SKIP_BUILD=1` and supply every `*_IMAGE` reference as an immutable digest; a mutable (floating-tag) reference is rejected by preflight. Clean a retained namespace with the ownership-checked `make test-clean RUN_ID=<id>` command when finished.

### Helm chart tiers

The `cbse` chart (`charts/cbse/`) has its own verification tiers, all run with
the repository's pinned Helm binary (`make helm-tools` installs it under the
ignored root `bin/` directory):

- **Static (hermetic):** `make helm-lint`, `make helm-render`, and
  `make test-helm-chart` lint, render, and assert the chart contract (values
  schema, fixed names, digest-only images, CRD lockstep, Secret hygiene)
  against the public `example.invalid` fixture values — no cluster, no
  network, no credentials.
- **Lifecycle acceptance (dedicated cluster):**
  ```bash
  make test-helm-lifecycle \
    KUBECONFIG=/path/to/kubeconfig \
    HELM_IMAGES_ENV=/path/to/digest-images.env \
    CBSE_EXPECTED_CONTEXT=<your-context>
  ```
  proves the expected missing-Secret install failure, a successful
  `--wait --atomic` install, marker survival across NATS/Core DB Pod restarts,
  credential/PVC stability across upgrade, the expected blocked uninstall while
  an experiment remains, the CRs-first final uninstall, and the retained
  CRD/PVC/credential-Secret behavior.
- **Chart-installed smoke:** `make test-helm-smoke` runs the unchanged
  15-spec suite with `CBSE_STACK_INSTALLER=helm` (the harness generates the
  private digest values, installs the release with the pinned Helm, and never
  creates `core-db-credentials` or patches the default ServiceAccount in Helm
  mode). The same suite runs in `manifest` mode by default; any other
  `CBSE_STACK_INSTALLER` value fails before cluster mutation. A retained
  Helm-installed interactive stack is produced the same way as the manifest
  one:
  ```bash
  CBSE_STACK_INSTALLER=helm make test-e2e-retained \
    KUBECONFIG=/path/to/kubeconfig \
    CBSE_REGISTRY=<your-registry> \
    CBSE_EXPECTED_APISERVER=<your-apiserver> \
    CBSE_RUNNER_REPOSITORY=<your-runner-repository> \
    CBSE_REGISTRY_AUTH_FILE=<protected-docker-config>
  ```

Teardown is installer-aware and CRs-first in both modes: `SimulationExperiment`
resources are deleted with wait while the Scenario Manager is alive, the Helm
release is then uninstalled in Helm mode, then the namespace is deleted and
the Lease released. `make test-clean RUN_ID=<id>` performs the same order for
a retained or failed run and surfaces a failed release uninstall instead of
ignoring it. Every example above uses placeholders; `KUBECONFIG` must point at
the dedicated test cluster and the harness refuses any other cluster
identity.

The fast suite checks generated code, formatting, harness self-tests, vetting
(operator, Scenario Manager, and the isolated Translator module), Scenario
Manager and Translator race tests, and the operator's `envtest` suite. The
Translator is an independent Go module inside the root `go.work` workspace;
the workspace pins the `k8s.io` dependencies so the Translator's buildkit
transitive dependencies do not affect the operator or Scenario Manager
module versions.

The smoke suite uses a pinned Kubernetes `kubectl` (version pinned in the root
[`Makefile`](../Makefile)), verifies the API server and context the run
expects and refuses a different cluster, requires Kubernetes 1.30 or newer
with a `linux/amd64` `Ready` schedulable Node and the `UserNamespacesSupport`
gate (see [`CLUSTER_REQUIREMENTS.md`](CLUSTER_REQUIREMENTS.md)), acquires a
`cbse-smoke-lock` Lease, creates the unique `cbse-e2e-<run-id>` namespace, and
deploys images by digest. Test images are published by
`test/harness/build-images.sh` from the locked source images in
`test/e2e/images.lock.env`.

### Component build and image contract

All six component images use the **nested** repository layout
`${CBSE_REGISTRY}/<component>:<version>` (for example
`${CBSE_REGISTRY}/sm:26.9.16`); there is no flat
`${CBSE_REGISTRY}:<component>.test.<version>` form. The version tag is the
build date in `YY.M.D` form (no leading zeros; overridable via
`TEST_IMAGE_VERSION`). The reference Scenario Detail Database uses the same
nested layout under `${CBSE_REGISTRY}/scenario-detail-database:<version>`.
Generated runner images are published to `${CBSE_REGISTRY}/cbse-test-runner`.
It never deploys test resources to `default` or `kube-system`.

The exact component tokens and their repository layouts are:

| Token | Layout | Canonical tag | Digest output |
| --- | --- | --- | --- |
| `exop`, `sm`, `eds-mock`, `translator`, `runner-base`, `scenario-detail-database` | nested | `${CBSE_REGISTRY}/<token>:<version>` | `${CBSE_REGISTRY}/<token>@sha256:<hex>` |

`TEST_IMAGE_VERSION` defaults to the build date (`$(date -u +%-y.%-m.%-d)`) when
unset, and uses a non-normalizing `YY.M.D` format validated against
`^[0-9]{2}\.[0-9]{1,2}\.[0-9]{1,2}$`; single-digit month/day are accepted
as-is and never rewritten (optional zero-padding is permitted by the regex, but
the harness does not normalize). `build-images.sh` records `DETAIL_DB_IMAGE` in
`images.env` as the immutable nested digest reference; with `SKIP_BUILD=1`,
`DETAIL_DB_IMAGE` must be supplied already as an immutable digest reference and a
mutable (floating-tag) value is rejected by preflight. All CR, manifest, and
smoke references use the immutable digest form, never a floating tag.
Generated-runner cleanup targets only `${CBSE_REGISTRY}/cbse-test-runner`; it must
never delete or prune the reference Detail Database repository
(`${CBSE_REGISTRY}/scenario-detail-database`) or any other shared reference
repository.

## 5. How to read a smoke-test result

Every run creates `artifacts/test/<run-id>/`. The first place to look is always `summary.json`:

```bash
RUN_ID=$(basename "$(ls -1dt artifacts/test/* | head -n 1)")
cat "artifacts/test/${RUN_ID}/summary.json"
```

Read artifacts in this order:

1. `summary.json` — run ID, namespace, project name, result, and timing.
2. `junit.xml` — exact test/spec outcome for CI or an IDE.
3. `preflight.txt` — selected context, API server, server version, and safety checks.
4. `images.env` — the exact digest-pinned images used by that run.
5. `database.txt` — captured scenario rows before the final deletion assertion. A successful smoke run should show four deterministic `Created` scenario rows.
6. `simulationexperiments.yaml`, `stack.yaml`, and `experiment.yaml` — sanitized resources used in the run; Secrets are intentionally excluded. In Helm mode the safe Helm artifacts replace `stack.yaml`: `stack-installer.txt`, `helm-values.yaml` (the generated private digest values), `helm-status.txt`, `helm-history.txt`, and `objects-inventory.txt` — never `helm get manifest` output or Secret data.
7. `events.txt`, `cluster-state.txt`, and `pod-descriptions.txt` — the fastest way to locate scheduling, readiness, or image-pull failures.
8. `logs/` — component logs, including Scenario Manager, operator, NATS, PostgreSQL, and experiment-owned workload logs.

On a successful run, the final assertion deletes the experiment and verifies that its owned Kubernetes resources and PostgreSQL rows are gone. Therefore, use `database.txt` rather than querying the deleted namespace when reviewing the persisted rows.

## 6. Understanding a failure

Run the smoke suite with retention only while diagnosing a real failure:

```bash
CBSE_KEEP_ON_FAILURE=1 \
make test-smoke \
  KUBECONFIG=/path/to/kubeconfig \
  TEST_IMAGE_VERSION=26.7.16 \
  CBSE_REGISTRY=<your-registry> \
  CBSE_EXPECTED_APISERVER=<your-apiserver> \
  CBSE_RUNNER_REPOSITORY=<your-runner-repository> \
  CBSE_REGISTRY_AUTH_FILE=<protected-docker-config>
```

The run ID is the `artifacts/test/<run-id>/` directory name and is recorded in that run's `summary.json`. Then inspect and clean a retained run explicitly:

```bash
make test-diagnose RUN_ID=<run-id> KUBECONFIG=/path/to/kubeconfig
make test-clean RUN_ID=<run-id> KUBECONFIG=/path/to/kubeconfig
```

Common starting points:

| Symptom | First files to inspect | Likely layer |
| --- | --- | --- |
| Preflight failure | `preflight.txt` | kubeconfig, API server, permissions, registry authentication |
| `ImagePullBackOff` | `events.txt`, `pod-descriptions.txt` | digest/reference or the registry pull Secret |
| `CrashLoopBackOff` | `pod-descriptions.txt`, affected `logs/*.log` | application startup, permissions, database, or NATS configuration |
| CR phase is `Error` | `simulationexperiments.yaml`, operator log | reconciliation or experiment specification |
| Database assertion fails | `database.txt`, Scenario Manager and EDS logs | NATS subject, JetStream processing, or persistence |
| Cleanup assertion fails | operator log, `cluster-state.txt` | owner references, finalizer, or Scenario Manager delete handling |

## 7. Suggested learning path

1. Read the root [`README.md`](../README.md) and this guide.
2. Read [`test/e2e/smoke_test.go`](../test/e2e/smoke_test.go) before changing integration behavior; it is the executable acceptance criterion.
3. Follow one test run from [`test/harness/smoke.sh`](../test/harness/smoke.sh) to the rendered manifests and then the Ginkgo assertions.
4. Study the operator reconciler to understand Kubernetes resource ownership and cleanup.
5. Study Scenario Manager's EDS and translator adapters to understand the message flow and persistence boundary.
6. When adding a real service to replace a mock, first update the smoke manifest and assertions, then retain the mock only where it still provides useful deterministic coverage.

## 8. Local run history and artifact hygiene

`artifacts/test/` is git-ignored local diagnostics, not repository content. To find the latest run, list `artifacts/test/` by modification time and start from that run's `summary.json`. Artifacts must never contain Secret payloads and must never be committed.
