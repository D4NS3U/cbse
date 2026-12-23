# Deterministic replication streams

**Status: COMPLETE ON FEATURE BRANCH — D1–D6 are independently approved, landed, and verified; merge to `main` remains separately gated.**

Companion thesis explanation:
[`THESIS_EXPLANATION.md`](THESIS_EXPLANATION.md). Any accepted change to the
randomness API, derivation bytes, ownership boundaries, retry semantics,
persistence identity, or replay behavior must update both documents together.

## 1. Mission

CBSE shall assign every logical replication index within a scenario a distinct,
deterministically reproducible random-number stream without depending on Pod
names, hostnames, wall-clock time, node identity, scheduling order, or a shared
random-number service. `SimulationExperiment` owns an explicit experiment root
seed, EDS recipe information owns a required scenario seed, Scenario Manager
stores the root seed in the Core DB `project` row and the scenario seed in each
`scenario_status` row, and Scenario Manager plus Kubernetes identify the global
replication index. At scenario runtime, the
digest-pinned runner base-image library derives the effective seed and the
generated model runner initializes its local RNG. Named model substreams and a
general replay API remain future work.

## 2. Scope and compatibility

### 2.1 In scope

- an explicit immutable experiment root seed in the alpha4 CR and the
  experiment's Core DB `project` row;
- replacement of `seed_policy` with required `scenario_seed`, supplied through
  the same EDS entry/recipe mechanism and persisted in every scenario row;
- a wave-invariant global replication index;
- framework-owned runtime-coordinate injection into Indexed Job Pods;
- one byte-exact seed derivation in the immutable runner base image;
- reference Translator/runner integration and expanded result provenance;
- append-only execution-attempt storage with PPS normalization by logical
  replication identity;
- deterministic cumulative PPS validation and observation ordering by global
  replication index;
- deterministic-stream acceptance through manifest and Helm installers;
- user, operator, and thesis documentation.

### 2.2 Out of scope

- a central RNG or seed-allocation service;
- user-selectable seed-derivation algorithms;
- a `derivationVersion` CR field;
- changing PPS confidence-interval mathematics or wave-size policy;
- formal guarantees that arbitrary downstream RNG subsequences never overlap;
- mandatory named substreams inside a model;
- a public single-replication replay controller/API;
- support for alpha2/alpha3 APIs;
- changing Kubernetes feature gates or cluster configuration.

### 2.3 Breaking changes

- New alpha4 `SimulationExperiment` objects must supply
  `spec.randomness.rootSeed`.
- A generated runner expects four framework runtime variables. Running a new
  generated image outside CBSE without those variables fails closed.
- This pre-release Core DB schema change has no migration or backfill path. An
  old Scenario Manager/Core DB installation must be destroyed and recreated;
  startup against old tables fails closed.
- Newly created per-scenario result tables record `replication_index` on every
  append-only attempt row. Legacy tables without the required column/shape are
  not silently migrated; a new runner encountering one fails with an actionable
  incompatible-schema error.
- The EDS/Detail DB/API names `seed_policy` and `seed_policy_id` are replaced by
  `scenario_seed` and `scenario_seed_id`; no compatibility alias is retained.
- The hostname-derived effective-seed algorithm is retired for new generated
  runners. Historical results remain interpretable through their recorded
  effective seed and image digest.

### 2.4 Preserved boundaries

- Kubernetes >= 1.30 and alpha4-only API.
- Existing non-seed scenario parameters and PPS KPI `mean_wait_time` are
  preserved.
- `scenario_seed` is required; Scenario Manager does not generate a missing
  scenario seed.
- Indexed Jobs remain the execution primitive; global `backoffLimit: 4` remains
  unchanged in this feature.
- The user-provided Translator remains the model/RNG integration boundary.
- The manifest and Helm installation modes run one unchanged smoke suite.
- Images remain digest-pinned; no insecure registry or TLS bypass is introduced.

## 3. Pre-feature behavior and defect

Before this feature, the reference generated runner calculated:

```text
effective_seed = first 63 bits of SHA-256(seed_policy + ":" + hostname)
```

and constructed `random.Random(effective_seed)`. The result persisted
`seed_policy` and `effective_seed`.

For an Indexed Job the full Pod name has a random suffix, while the documented
Pod hostname is `$(job-name)-$(index)`. A replacement Pod for the same index in
the same Job therefore normally kept the same pre-feature reference seed. The
principal defect was not same-Job retry instability. Statistical identity was
coupled to Kubernetes Job identity, changed when an experiment was recreated,
and could not be reconstructed from explicit scientific coordinates. The
landed D4 runner replaced this behavior with the explicit coordinate hierarchy
specified below; old and new effective seeds are intentionally not compatible.

Additional PPS waves create new Jobs whose local completion indices restart at
zero. Before D2, Scenario Manager already persisted `number_of_computed_reps`,
the cross-round successful total, and the runner-start projection loaded it,
but the request dropped it before effective-Job construction. D2 now carries
that value into the effective Job as the cumulative replication offset.

## 4. Workflow decisions

| # | Concern | Decision for this feature |
|---|---|---|
| D1 | Experiment identity | Required `spec.randomness.rootSeed`, integer `0..9223372036854775807`, immutable after creation; SM snapshots it into `project.root_seed BIGINT NOT NULL` during project registration and verifies the same value on later intake. |
| D2 | Scenario identity | Replace `seed_policy` with required `scenario_seed`, supplied through the same EDS entry/recipe workflow and published explicitly to SM; persist it as `scenario_status.scenario_seed BIGINT NOT NULL`. SM does not generate it. Reuse intentionally creates common random numbers across scenarios. |
| D3 | Replication identity | `global_replication_index = number_of_computed_reps_before_round + batch.kubernetes.io/job-completion-index`. |
| D4 | Wave partitioning | The first N replications use indices `0..N-1` regardless of PPS wave boundaries. |
| D5 | Retry identity | Replacement Pods for one Indexed Job index reuse the same global index and effective seed. |
| D6 | Runtime ownership | SM injects persisted root seed, persisted scenario seed, and round offset; Kubernetes projects completion index; the base-image library derives the effective seed at runtime. |
| D7 | Derivation ownership | One algorithm lives in the digest-pinned runner base image. The CR has no derivation selector. |
| D8 | Derivation provenance | The base emits constant `cbse-sha256-u63-v1`; the runner image digest remains authoritative. |
| D9 | RNG ownership | Generated model runner chooses and initializes its local RNG from the effective seed. |
| D10 | Result identity | Every runner attempt appends a physical row; the logical scientific observation key is `(scenario result table, global replication index)`. |
| D11 | Duplicate execution | PPS groups attempt rows by replication index and accepts the lowest-`id` row as the canonical observation. Later equal payloads are harmless duplicates; any later differing scientific result or provenance field is rejected from the sample and reported through a credential-free structured warning log. Evaluation continues with the unchanged first row; no wire/API change is added. |
| D12 | Existing tables | No implicit legacy-table migration in a runner Pod; missing required attempt columns produce an incompatible-schema failure. No uniqueness constraint is required on replication index. |
| D13 | PPS observation set/order | After each Job, PPS reads all attempt rows across all completed waves, normalizes each replication-index group to its lowest-`id` canonical row with duplicate/conflict diagnostics, then evaluates one logical observation per index in ascending order. |
| D14 | Replay | v0.1 proves reconstruction from exported CR/recipe/image provenance; no new replay API. |
| D15 | Installation | The same deterministic-stream assertions pass through both manifest and Helm installers. |
| D16 | Security | Seeds are non-secret provenance; database/registry credentials remain secret and never enter result provenance. |

## 5. Design patterns (Gang of Four)

| # | Concern | Pattern | Concrete application | Why simpler composition is insufficient |
|---|---|---|---|---|
| 1 | Effective Job assembly must merge a validated custom template with framework-owned random-stream coordinates | **Builder** | Existing `scenario-manager/internal/effectivejob.Build` adds the four exact runtime variables to the single `runner` container after template validation | Scattered mutation in the scheduler/adapter would make ownership and default/custom-template parity difficult to test |
| 2 | Generated runners need one stable API over environment parsing, index calculation, fixed-width encoding, and SHA-256 | **Facade** | Base-image module `cbse_random` exposes `derive_stream(environ=None) -> StreamDescriptor` | Every Translator reimplementing parsing and derivation would destroy byte-level portability |
| 3 | Framework stream identity must feed model-specific RNG APIs | **Adapter** | Reference `main.py` adapts `StreamDescriptor.effective_seed` to `random.Random`; other Translators may adapt it to NumPy/R/Java/counter-based generators | CBSE cannot force one RNG object or language API on all user models |
| 4 | Physical execution attempts must become a validated scientific sample | **Strategy** | The reference PPS groups by replication index, keeps the lowest-`id` attempt as canonical, rejects later attempts from the sample, reports differing payloads, then orders canonical observations | Runners and a user-owned Result DB should remain simple append-only producers/storage and must not own statistical sample semantics |

Workers may not introduce additional named patterns without a manager amendment.

## 6. Global constraints

1. Obey repository-root `AGENTS.md` in every slice.
2. Specifications under `devlog/**` are normative and read-only to workers.
3. Implement exactly the assigned slice; no unrelated cleanup, speculative
   compatibility layer, or redesign of preserved contracts.
4. Never weaken, delete, skip, or rewrite tests to conceal a failure.
5. Every Go, CRD, Dockerfile, test-harness, or runner-image change runs
   `make test-fast`; reconciliation, API/CRD, image, manifest, or integration
   changes also run the slice's required smoke gate.
6. Cluster mutation requires explicit `KUBECONFIG` and
   `CBSE_EXPECTED_CONTEXT=<test-cluster-context>`; the harness owns its run namespace.
7. Never deploy test resources to `default` or `kube-system`, delete the shared
   CRD, or delete resources the harness did not create.
8. Images remain immutable digest references. Never add an insecure-registry or
   TLS-verification bypass.
9. Never expose credentials, registry hosts, cluster endpoints, kubeconfig
   paths, Secret payloads, tokens, or private infrastructure in tracked files,
   reports, or artifacts.
10. `go work sync` remains forbidden.
11. Framework-owned variable names cannot be supplied by custom runner
    templates.
12. Missing/malformed stream inputs fail closed; no hostname/time fallback.
13. All arithmetic and encodings are deterministic and locale-independent.
14. Result provenance contains no database credentials or Secret material.
15. Every implementation commit stays on its dispatched child branch and
    carries `[orchestration: task … dispatch …]` trailers.
16. Implementation uses `<provider>/qwen3.8-27b-nvfp4`; independent review uses
    `simaicloud1/zai-org/GLM-5.3-Flash` with Pi thinking level `high`; both
    attest with `PI_PROVIDER`/`PI_MODEL`/`PI_REASONING_LEVEL`. Historical D1–D4
    reviews used `mistral/mistral-large-4`; D5 onward uses the GLM review lane.

## 7. Normative contracts

### 7.1 Root-seed API

Add:

```yaml
spec:
  randomness:
    rootSeed: 123456789
```

Go shape:

```go
type RandomnessSpec struct {
    // Required; 0..math.MaxInt64.
    RootSeed *int64 `json:"rootSeed"`
}
```

`spec.randomness` and `rootSeed` are required for newly admitted objects.
`randomness` is immutable after creation through CEL. A pointer permits the
runtime to detect a legacy stored object whose field is absent and fail closed
rather than treating absence as explicit zero.

When SM registers an observed experiment, it reads the root seed from the live,
non-deleting `SimulationExperiment` and writes it into the experiment's
`project.root_seed BIGINT NOT NULL` row. Registration is idempotent only when an
existing row has the same root seed; a mismatch fails closed. The EDS batch gate
also carries the validated live-CR value into persistence so an informer/intake
race can create or verify the same project row transactionally. The immutable CR
remains the API source of truth and the project row is SM's durable runtime
snapshot. Runner startup loads it through the scenario-to-project join. There
is deliberately no ALTER/backfill path for old Core DBs: this pre-release
feature requires destroying and recreating the old SM/Core DB installation.

No server-generated root-seed mode and no derivation-version field ship in
v0.1.

### 7.2 Scenario-seed contract

The current EDS/Detail DB concept named `seed_policy` is renamed to
`scenario_seed` everywhere. Users provide it through the same reference EDS
workflow as today: create a non-negative seed entry and reference that entry
from the recipe. The renamed persistent shape is:

```text
public.scenario_seed(id, value BIGINT)
public.recipes.scenario_seed_id
public.simulation_parameters.scenario_seed
```

The accepted range is `0..9223372036854775807`. The seed is required; neither
EDS nor SM invents a missing value. Before publishing a scenario batch, EDS
resolves the recipe and includes required integer `scenario_seed` directly in
each scenario record alongside `recipe_info`. SM validates the range and writes
it into `scenario_status.scenario_seed BIGINT NOT NULL` in the same atomic batch
insert as the existing scenario fields. The associated project row already
contains, or is transactionally verified against, the experiment root seed.

Reusing a value across scenarios yields the same effective seed for the same
replication index and is the explicit common-random-number mechanism; scenarios
that require independent streams use different scenario seeds. The Translator
continues resolving model parameters by `parameterset_id`, but the runner's
randomness contract uses the SM-persisted scenario seed rather than a second
baked copy. The compatibility names `seed_policy` and `seed_policy_id` are
retired.

### 7.3 Runtime variables

The effective Job injects exactly these variables into the regular container
named `runner`:

```text
CBSE_ROOT_SEED
CBSE_SCENARIO_SEED
CBSE_REPLICATION_OFFSET
CBSE_COMPLETION_INDEX
```

- `CBSE_ROOT_SEED`: decimal `project.root_seed` loaded through the scenario's
  `project_id` relation.
- `CBSE_SCENARIO_SEED`: decimal `scenario_status.scenario_seed`.
- `CBSE_REPLICATION_OFFSET`: decimal `number_of_computed_reps` before the round;
  it is always present and equals zero for the initial Job.
- `CBSE_COMPLETION_INDEX`: Kubernetes Downward API projection of
  `metadata.annotations['batch.kubernetes.io/job-completion-index']` with API
  version `v1`.

Custom templates may not define these names in any regular or init container.
The Operator rejects conflicts before `InProgress`. SM places all four inputs
in the effective Job template—three literal persisted values and one Downward
API field projection—and injects them only into the regular `runner` container
after validation. The runner does not query Core DB or the Kubernetes API for
seed coordinates.

### 7.4 Base-image API

The runner base image installs importable module `cbse_random` with:

```python
@dataclass(frozen=True)
class StreamDescriptor:
    root_seed: int
    scenario_seed: int
    replication_index: int
    effective_seed: int
    seed_derivation: str


def derive_stream(environ=None) -> StreamDescriptor:
    ...
```

`derive_stream` reads and strictly parses the four framework variables,
validates each integer in `0..9223372036854775807`, and calculates
`replication_index = offset + completion_index` with overflow rejection. It
derives the effective seed during scenario execution and does not construct a
model RNG.

### 7.5 Byte-exact derivation

Constant:

```text
derivation id: cbse-sha256-u63-v1
```

Encoding:

```text
payload = root_seed as unsigned 64-bit big-endian
          || scenario_seed as unsigned 64-bit big-endian
          || replication_index as unsigned 64-bit big-endian
digest  = SHA-256(payload)
raw     = first 8 digest bytes interpreted unsigned big-endian
effective_seed = raw AND 0x7fffffffffffffff
```

The payload is always exactly 24 bytes. Fixed-width encoding avoids textual or
delimiter ambiguity. HMAC is intentionally not used because the root seed is
scientific provenance, not secret key material.

Golden vectors:

| Root | Scenario | Replication | Digest hex | Effective seed |
|---:|---:|---:|---|---:|
| 0 | 0 | 0 | `9d908ecfb6b256def8b49a7c504e6c889c4b0e41fe6ce3e01863dd7b61a20aa0` | 2130359646520760030 |
| 1 | 1 | 0 | `649d9e9d7d79f1a6a4c08b34ff2a4170c589a88972690dd2a89ec8c8faa3fc68` | 7250125374388564390 |
| 123456789 | 1001 | 0 | `0f1934b6d211fb5c92ad094ac5da5bdd670902c435d5b15539afdc4cdc697954` | 1087958744799771484 |
| 123456789 | 1001 | 1 | `6bbb0a316d4f490b605a11c367c0d4413f967c1f7a86ed8d4203afd8055a53a2` | 7762809590106769675 |
| 123456789 | 1001 | 37 | `fffd1f2b085e6c14f531bf9dbc36a25f06a4fa47b74ce119797b0441f7563dbc` | 9222561881609104404 |
| 9223372036854775807 | 9223372036854775807 | 9223372036854775807 | `661b8b65cd3e6a12c5a1eea222d8f74c23b8060f27cef0ded6b1117802684c66` | 7357627685591214610 |

The 63-bit truncation has a theoretical collision probability. This feature
accepts that negligible risk for ordinary experiment sizes while testing all
assigned effective seeds for uniqueness in acceptance runs. Logical identity
remains the replication index, not the effective seed.

### 7.6 Reference RNG and result provenance

The reference runner uses:

```python
stream = cbse_random.derive_stream()
rng = random.Random(stream.effective_seed)
```

It emits existing model fields plus:

```json
{
  "root_seed": 123456789,
  "scenario_seed": 1001,
  "replication_index": 37,
  "effective_seed": 9222561881609104404,
  "seed_derivation": "cbse-sha256-u63-v1",
  "rng_algorithm": "python-random-mt19937"
}
```

### 7.7 Append-only Result DB and PPS observation contract

New scenario result table shape:

```sql
CREATE TABLE scenario_<id>_results (
    id BIGSERIAL PRIMARY KEY,
    replication_index BIGINT NOT NULL CHECK (replication_index >= 0),
    result JSONB NOT NULL
)
```

Every runner execution attempt performs an ordinary append-only insert of
`(replication_index, result)`. It never updates an existing row, checks for a
prior attempt, or requires a uniqueness constraint, trigger, stored procedure,
or other CBSE logic inside the user-owned Result DB.

After each runner Job finishes, PPS reads all attempt rows for the scenario
across every completed Job/wave, not only the latest Job:

```sql
SELECT id, replication_index, result
FROM public.scenario_<id>_results
ORDER BY replication_index ASC, id ASC
```

Before KPI extraction, the reference PPS groups rows by `replication_index`:

1. the lowest-`id` row becomes the canonical logical observation;
2. later rows whose complete scientific/provenance JSONB payload equals the
   canonical payload are harmless duplicates and are excluded from the sample;
3. if a later scientific result or provenance field differs, PPS rejects that
   later row from the sample, preserves every stored row unchanged for audit,
   emits an actionable credential-free structured warning naming the
   replication/attempt identities, and continues evaluation with the canonical
   first row. No new PPS response field or wire/API shape is introduced.

A successful transaction means the first runner completed and committed a
structurally valid result; a later Pod exists because Kubernetes did not observe
that attempt as successfully completed, not because the committed result is
known to be scientifically wrong. Choosing the stable lowest database `id`
therefore preserves the result that would have been used had no retry occurred.
PPS never replaces it with the latest attempt.

Operational attempt metadata such as Pod names and timestamps does not belong
in the scientific JSONB payload; if needed it is recorded separately. A
malformed canonical payload still fails under the existing malformed-result
rules; PPS does not fall through to a later row. After normalization, PPS passes
exactly one canonical observation per replication index to evaluation in
ascending index order. Thus retries cannot inflate the sample, the sample
remains cumulative across waves, and floating-point aggregation is independent
of Pod completion/insertion order.

## 8. Implementation slices and DAG

| Slice | Wave | Dependencies | Purpose |
|---|---:|---|---|
| [D1](slices/D1-api-and-scenario-seed-contract.md) | W1 | none | Root-seed API/CRD plus EDS/Detail DB/wire rename from `seed_policy` to required `scenario_seed` |
| [D2](slices/D2-scenario-manager-replication-coordinates.md) | W2 | D1 | Carry persisted project/scenario seeds plus cumulative offset and inject all four runtime coordinates into the Job template |
| [D3](slices/D3-runner-base-derivation-facade.md) | W1 | none | Base-image `cbse_random` implementation and golden-vector tests |
| [D4](slices/D4-reference-runner-and-pps-normalization.md) | W3 | D2, D3 | Translator/reference-runner integration, append-only attempts, provenance, and reference-PPS observation normalization |
| [D5](slices/D5-dual-installer-reproducibility-acceptance.md) | W4 | D4 | Full manifest/Helm deterministic-stream and recreation evidence |
| [D6](slices/D6-documentation-and-thesis-settlement.md) | W5 | D5 | User/operator documentation and final thesis synchronization |

All six slices are complete. D6 landed as `1a01667` with its approved lifecycle
documentation correction `6858947`; the complete per-slice receipts are in
[`IMPLEMENTATION_HANDOFF.md`](IMPLEMENTATION_HANDOFF.md).

D1 and D3 were eligible to run in parallel because their target paths did not
overlap. All later dependencies were enforced as real integration dependencies.

## 9. Verification gates

### 9.1 Fast gate

Every implementation and review slice reruns `make test-fast` from a fresh
shell. Targeted tests named in the slice are additional, never substitutes.

### 9.2 Smoke gate

- D1: manifest smoke because API/CRD and experiment manifest change.
- D2: manifest smoke because reconciliation/Job construction changes.
- D3: manifest smoke because the runner-base container image changes.
- D4: manifest smoke because generated runner/result persistence changes.
- D5: both manifest and Helm smoke, using one unchanged 15-spec suite, plus
  cross-run seed-manifest comparison.
- D6: documentation-only; no cluster smoke.

A required cluster gate that cannot run is `verification-blocked`, not success.

### 9.3 Forbidden shortcuts

- no hostname/time fallback;
- no SM-generated scenario seed and no compatibility `seed_policy` alias;
- no hard-coded effective-seed list;
- no completion index inferred from Pod name;
- no offset inferred from `round * round_reps`;
- no blind `DISTINCT` or latest-row selection that hides differing same-index
  payloads; the lowest-`id` canonical rule and conflict diagnostic are required;
- no mutable/floating runner-base image;
- no CR derivation selector;
- no broadening custom-template Downward API permissions;
- no test-only stream path different from production.

## 10. Required observable properties

Automated evidence must prove:

1. EDS requires and publishes `scenario_seed`; each Core DB `project` row
   contains the CR root-seed snapshot and every associated `scenario_status`
   row contains its EDS scenario-seed snapshot.
2. Golden vectors are byte-exact.
3. Same root/scenario/index yields the same effective seed.
4. Different tested indices within one scenario yield different effective
   seeds; equal scenario seeds intentionally reproduce equal indexed streams
   across scenarios.
5. Pod/Job name, hostname, node, start time, and scheduling order are absent
   from the derivation.
6. Same-index replacement uses the same coordinates.
7. Round 2 begins at the previous cumulative successful count.
8. One wave and several waves totaling N assign indices `0..N-1` and the same
   effective seeds.
9. Recreated experiments with the same root, recipes, and images emit identical
   seed manifests despite different Kubernetes UID/Job names.
10. Missing/malformed/overflow inputs fail closed.
11. Result provenance records all contract fields.
12. Every execution attempt appends a physical result row without overwriting
    an earlier row.
13. PPS keeps the lowest-`id` attempt as the canonical observation and excludes
    identical later same-index payloads from the sample.
14. PPS rejects differing later same-index payloads from the sample, reports a
    diagnostic, mutates no stored row, and continues with the unchanged
    canonical first result.
15. PPS sample size cannot be inflated by duplicate attempts and includes one
    canonical logical observation per replication index from every completed
    wave.
16. PPS observation order is ascending global replication index regardless of
    result insertion order.
17. Manifest and Helm smoke each pass all 15 specs with clean teardown.

## 11. Completion and handoff

Slice states are `complete`, `incomplete`, or `verification-blocked` in
[`IMPLEMENTATION_HANDOFF.md`](IMPLEMENTATION_HANDOFF.md).

A slice is complete only when:

- implementation worker reports the exact branch HEAD, runtime attestation,
  changed files, and all required receipts;
- independent `simaicloud1/zai-org/GLM-5.3-Flash` review at Pi thinking level
  `high` approves that exact HEAD after rerunning acceptance from a fresh shell;
- the merge lane mechanically validates scope, protected paths, tests, and
  commit trailers;
- approved code is landed on the feature branch, not directly on `main`;
- the handoff ledger records implementation, review, landing, and smoke IDs.

Workers never edit this feature, its slices, or the handoff ledger unless a
manager task explicitly assigns ledger settlement. Protected `devlog/**`, CRD,
and API paths require the prescribed manager/user gate. No feature branch merge
to `main` and no push to `origin/main` occurs without explicit user approval.
