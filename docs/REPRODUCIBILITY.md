# Deterministic Replication Streams

This is the canonical guide to CBSE's deterministic replication-stream
contract: how every replication of a scenario gets a distinct,
deterministically reproducible random-number stream, who owns each part of
the pipeline, and how you recreate an experiment or perform an independent
statistical replication. It documents the landed `alpha4` behavior only;
named model substreams and a public replay API remain future work and are not
available today.

Related reading:

- [Designing Custom CBSE Components](COMPONENT_DESIGN_GOALS.md) — component ownership boundaries, including the deterministic-stream ownership matrix.
- [Helm installation guide](HELM_INSTALLATION.md) — the `SimulationExperiment` shape, including the required root seed, for a chart-installed control plane.
- [Experiment Operator README](../experiment-operator/README.md) — the `spec.randomness` API contract.
- [Reference Translator README](../component-templates/translator/README.md) — the runner-base module contract for custom Translators.
- [Reference PostProcessingService README](../component-templates/post-processing-service/README.md) — attempt normalization and custom-PPS conformance.

## Terminology

Three distinct properties are easy to conflate. CBSE supports the first two
directly and leaves the third to the researcher's design:

- **Computational repeatability** — running the same software artifacts with
  the same stream identity produces the same computational result. A
  replacement runner Pod for the same replication index derives the same
  effective seed and, with the same image, re-executes the same simulation
  draw.
- **Computational reproducibility** — an exported experiment definition (CR,
  EDS design, image digests) can reconstruct the same model, parameters,
  images, and random streams in a new execution, including on a different
  cluster or after the original experiment objects are gone.
- **Independent statistical replication** — a new experiment that
  intentionally uses a new root seed so that the study's conclusions can be
  supported without reproducing identical observations. CBSE makes the stream
  hierarchy explicit so this is a deliberate design choice, not an accident
  of infrastructure identity.

The repository's working directory name `experiment-replicatability` is
historical; this guide uses the three terms above consistently.

## The stream hierarchy

Every logical replication of a scenario is identified by three scientific
coordinates, combined into one effective seed by the immutable runner base
image, which the generated model runner then feeds to its local RNG:

```text
required experiment root seed      (the SimulationExperiment CR, spec.randomness.rootSeed)
    + required scenario seed       (EDS design, persisted per scenario)
    + global replication index     (cumulative across PPS waves)
    -> effective seed              (derived at runtime, cbse-sha256-u63-v1)
    -> local model RNG             (chosen and initialized by the generated runner)
```

Nothing else enters the derivation: no Pod name, hostname, node identity,
wall-clock time, scheduling order, or shared random-number service. There is
no central RNG in CBSE; the platform distributes stable identity coordinates,
not random values.

### Ownership

| Component | Owns |
| --- | --- |
| `SimulationExperiment` CR | the required immutable experiment root seed (`spec.randomness.rootSeed`) |
| Experiment Operator | CR admission (requiredness, range, immutability via CEL) and runner-template validation that reserves the framework variable names |
| Experimental Design Service (EDS) | the required per-scenario `scenario_seed` through the entry/recipe workflow; publishes it resolved in every scenario batch |
| Scenario Manager (SM) | persisting the root seed in the Core DB `project` row and each scenario seed in its `scenario_status` row; injecting the three literal persisted coordinates and the cumulative round offset into the effective Job |
| Kubernetes | the per-Pod `batch.kubernetes.io/job-completion-index` via the Downward API |
| Runner base image | the single derivation implementation (`cbse_random`, derivation id `cbse-sha256-u63-v1`) in a digest-pinned layer |
| Translator (reference or custom) | generating a runner that imports the base module, chooses and initializes the local RNG from the effective seed, and writes result provenance |
| Result DB (user-owned, append-only) | physical attempt rows; one row per execution attempt, no CBSE logic |
| PostProcessingService (reference or custom) | reading all attempts, normalizing them to one canonical logical observation per replication index, and evaluating |

## The experiment root seed

New `SimulationExperiment` objects must supply the required root seed:

```yaml
apiVersion: experiment.cbse.terministic.de/alpha4
kind: SimulationExperiment
metadata:
  name: example-experiment
  namespace: simulations
spec:
  randomness:
    rootSeed: 123456789
  # ... detailDatabase, resultDatabase, translator, postProcessingService,
  # ... experimentalDesignService
```

- `spec.randomness` and `spec.randomness.rootSeed` are **required** for newly
  admitted objects; both are rejected when missing.
- Accepted range: integer `0..9223372036854775807` (0..MaxInt64). Zero and
  MaxInt64 are valid.
- The complete `randomness` object is **immutable after creation** (enforced
  by CEL); the intended update path is to delete and recreate the
  `SimulationExperiment`.
- There is **no server-generated root-seed mode** and **no derivation
  selector** in the CR. The derivation algorithm is part of the immutable
  runner base image, and the `seed_derivation` value in results is provenance
  emitted by that artifact, not a user setting.
- There is **no compatibility alias** for the retired `seed_policy` concept.

When the Scenario Manager registers the experiment it snapshots the root seed
into the experiment's Core DB `project.root_seed BIGINT NOT NULL` row, and
later registration or intake verifies the same value rather than overwriting
it. The immutable CR remains the API source of truth; the project row is the
SM's durable runtime snapshot.

## The scenario seed

Each scenario carries a required `scenario_seed` provided by the EDS. The
current `alpha4` reference flow is the same entry/recipe workflow the retired
`seed_policy` name used to describe, renamed end to end with no
compatibility alias:

- create a `scenario_seed` **entry** (a non-negative integer in
  `0..9223372036854775807`, stored as PostgreSQL `BIGINT`);
- reference that entry from a **recipe** (`recipes.scenario_seed_id`);
- the EDS resolves the recipe through the saved `simulation_parameters` view
  and publishes the resolved integer `scenario_seed` explicitly in every
  scenario record;
- the Scenario Manager validates the range and persists it in
  `scenario_status.scenario_seed BIGINT NOT NULL` in the same atomic batch
  insert as the scenario's other fields.

Neither the EDS nor the Scenario Manager invents a missing scenario seed;
absence, null, string, fractional, negative, or out-of-range forms are
permanent batch validation failures.

The scenario seed is the explicit **common-random-number (CRN) mechanism**:

- Reusing the same scenario seed across scenarios gives equal replication
  indices equal effective seeds, so paired scenarios draw aligned streams at
  matched indices. That is intentional, and it is the only stream relationship
  CBSE guarantees.
- A shared scenario seed does **not** by itself give each runner a different
  stream, and it does not imply that any particular pair of RNG
  implementations has independent or non-overlapping subsequences. Distinct
  effective seeds are derived per replication index; whether downstream RNG
  subsequences of two distinct seeds are statistically independent is a
  property of the chosen RNG, not of the derivation (see
  [Limitations](#limitations)).
- Scenarios that require independent streams use different scenario seeds.

## The global replication index

Each logical replication of one scenario receives a stable ordinal that
continues across PPS waves. Each Kubernetes Indexed Job has local completion
indices starting at zero, so the index is the sum of a persisted cumulative
offset and the Job's local completion index:

```text
global_replication_index = number_of_computed_reps_before_round
                         + batch.kubernetes.io/job-completion-index
```

- The first round carries an explicit offset of `0`.
- Every later round carries the cumulative successful count
  (`number_of_computed_reps`) persisted before that round starts. The offset
  is never inferred from the round number, the requested reps, or Pod/Job
  names.

This makes wave partitioning irrelevant. If a study eventually executes
seventy replications, the indices `0..69` are assigned whether one Job runs
all seventy or PPS requests thirty and then forty:

| Runner round | Completed before round | Local Job indices | Global replication indices |
| ---: | ---: | ---: | ---: |
| 1 | 0 | 0–29 | 0–29 |
| 2 | 30 | 0–39 | 30–69 |

## Runtime coordinates

The Scenario Manager places exactly four framework-owned environment variables
into the effective Job template, injected only into the regular container
named `runner`:

| Variable | Source |
| --- | --- |
| `CBSE_ROOT_SEED` | persisted decimal `project.root_seed` |
| `CBSE_SCENARIO_SEED` | persisted decimal `scenario_status.scenario_seed` |
| `CBSE_REPLICATION_OFFSET` | persisted decimal cumulative offset, including an explicit `0` for the first round |
| `CBSE_COMPLETION_INDEX` | Kubernetes Downward API projection of `metadata.annotations['batch.kubernetes.io/job-completion-index']` (API version `v1`) |

Custom runner templates may not define any of these names in any regular or
init container; the Operator rejects such a template before the experiment
reaches `InProgress`, and the Scenario Manager fails closed on any conflict
at effective-Job construction. The runner never queries the Core DB or the
Kubernetes API for seed coordinates.

## Effective seed derivation: `cbse-sha256-u63-v1`

The digest-pinned runner base image installs the importable module
`cbse_random` at a fixed, root-owned, world-readable location with a fixed
`PYTHONPATH`, so a generated non-root runner simply does `import
cbse_random`. The module is the single implementation of the contract:

```python
DERIVATION_ID = "cbse-sha256-u63-v1"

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

`derive_stream` reads and strictly parses the four framework variables from
the environment (or an explicitly supplied mapping), validates each as a
canonical unsigned decimal value in `0..9223372036854775807`, calculates
`replication_index = offset + completion_index` with explicit overflow
rejection, and derives the effective seed. Any missing, malformed,
out-of-range, or overflowing input raises `StreamContractError` — there is no
hostname, time, or any other fallback.

The byte-exact derivation (one algorithm per base-image digest):

```text
payload = root_seed as unsigned 64-bit big-endian
          || scenario_seed as unsigned 64-bit big-endian
          || replication_index as unsigned 64-bit big-endian
digest  = SHA-256(payload)
raw     = first 8 digest bytes interpreted unsigned big-endian
effective_seed = raw AND 0x7fffffffffffffff
```

The payload is always exactly 24 bytes; fixed-width encoding avoids textual or
delimiter ambiguity. The effective seed is always in `0..9223372036854775807`.
HMAC is intentionally not used because the root seed is scientific provenance,
not secret key material.

The normative cross-language golden vectors are pinned in the feature
specification at
[`devlog/changes/experiment-replicatability/FEATURE.md`](../devlog/changes/experiment-replicatability/FEATURE.md)
(section 7.5). They are reference test vectors for implementation
conformance; they are not a selection surface. There is no user-selectable
derivation algorithm, no `derivationVersion` field, and no hostname or
Job-name argument. A new derivation algorithm ships in a new base-image
digest; an experiment's generated runner keeps the digest it was built from.

The 63-bit truncation has a theoretical collision probability. The contract
accepts that negligible risk for ordinary experiment sizes; logical identity
remains the replication index, not the effective seed.

## Retry behavior

A replacement Pod for the same Indexed Job completion index receives the same
offset and the same completion index, reconstructs the same
`(root_seed, scenario_seed, replication_index)`, and derives the same
effective seed. An infrastructure retry therefore repeats the same
statistical replication instead of substituting an unplanned new observation.

## Result storage: append-only attempts

Each generated runner owns one per-scenario table in the user-owned Result
DB:

```sql
CREATE TABLE scenario_<id>_results (
    id BIGSERIAL PRIMARY KEY,
    replication_index BIGINT NOT NULL CHECK (replication_index >= 0),
    result JSONB NOT NULL
)
```

Every execution attempt performs an ordinary append-only insert of
`(replication_index, result)` in a single transaction (statement timeout,
per-scenario advisory lock, then insert). The runner never updates or deletes
an existing row, never checks for a prior attempt, and requires no uniqueness
constraint, trigger, or stored procedure in the Result DB. A retry therefore
appends a second physical row for the same replication index rather than
overwriting the first.

Before writing, the runner verifies that an existing table exposes exactly
the `id BIGSERIAL` primary key, the non-null `replication_index BIGINT` with
the `replication_index >= 0` check, and the non-null `result JSONB`. A legacy
or otherwise incompatible table produces an actionable
incompatible-schema error and no insert; the runner never runs `ALTER
TABLE`, backfills, drops, or recreates.

## Result provenance

The reference runner's JSONB record carries the existing model fields plus
six seed-provenance fields:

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

- `root_seed` and `scenario_seed` are the runtime coordinates from the
  `StreamDescriptor` — never a second baked copy from the scenario file (the
  generated `scenario.json` carries no seed field at all).
- `replication_index` is the global scientific identity; the per-round offset
  and local completion index are execution inputs and are not persisted as
  separate result fields.
- `effective_seed` is the value the local RNG was actually initialized with;
  recording it proves what the runner used and simplifies single-replication
  inspection.
- `seed_derivation` is the base image's constant provenance identifier.
- `rng_algorithm` names the local RNG the generated runner uses (the
  reference uses Python's Mersenne Twister, `python-random-mt19937`).

All seed values are JSON integers. The record deliberately excludes
`scenario_id` (the table is the scenario's key), Pod/Job names, hostnames,
timestamps, database configuration, and any credentials or Secret material.

## Reference runner integration

The reference generated runner performs the single derivation path at
startup:

```python
stream = cbse_random.derive_stream()
rng = random.Random(stream.effective_seed)
```

There is no hostname read, no local hash derivation, and no environment
fallback; a coordinate contract violation fails the Pod. The reference model
draws its interarrival and service times from that single `random.Random`
instance.

## Custom Translators

A custom Translator owns the model and the local RNG; it does not own stream
identity. The contract:

1. **Consume the base module, never re-derive.** The generated build context
   must import `cbse_random` from the immutable runner base image layer. Do
   not copy the module into the generated image, do not reimplement the
   parsing or the SHA-256 encoding locally, and do not add a second
   derivation algorithm or a compatibility hostname branch. One algorithm per
   base-image digest is the portability guarantee.
2. **Respect the framework variables.** The four `CBSE_*` runtime variables
   are owned by the Scenario Manager. A custom runner template must not
   define them (any container kind); the Operator's validation rejects
   conflicts.
3. **Adapt the effective seed to the model's RNG.** The base module stops at
   the effective seed and does not construct a model RNG. The generated
   runner chooses and initializes its own RNG from
   `stream.effective_seed` — the reference uses `random.Random`; another
   Translator may adapt the same integer to NumPy, R, Java, or a
   counter-based generator. Record which one in `rng_algorithm`.
4. **Write the provenance.** The result record must carry the six
   provenance fields above (integers for the seeds, the descriptor's
   `seed_derivation`, and the runner's own `rng_algorithm`), sourced from the
   runtime `StreamDescriptor`, and must append `(replication_index, result)`
   without update/delete semantics or uniqueness constraints.
5. **Keep operational metadata out of the scientific payload.** Pod names,
   timestamps, and attempt identifiers do not belong in the JSONB result;
   they are execution metadata, not science.

## Custom PostProcessingServices

The reference PPS implements a required best-practice contract between its
Result DB read and its KPI extraction. A custom PPS that evaluates scientific
result data must conform to the same logical-observation semantics:

1. **Read cumulatively.** After a runner Job finishes, read **all** attempt
   rows for the scenario across **all** completed Jobs/waves — not only the
   latest Job or round:

   ```sql
   SELECT id, replication_index, result
   FROM public.scenario_<id>_results
   ORDER BY replication_index ASC, id ASC
   ```

2. **Normalize per replication index.** Group rows by `replication_index`;
   the lowest-`id` row is the canonical logical observation for that index.
3. **Exclude equal duplicates.** Later rows whose complete scientific and
   provenance payload equals the canonical payload (PostgreSQL JSONB value
   semantics: key order irrelevant, array order and values significant,
   numerically equal numbers equal) are harmless duplicates; exclude them
   from the sample.
4. **Reject and report differing payloads.** A later row that differs in any
   scientific result or provenance field is rejected from the sample and
   reported through a credential-free structured warning naming the
   replication index and the attempt identities. Evaluation continues with
   the canonical first row; no stored row is mutated or deleted.
5. **Evaluate in ascending index order.** Pass exactly one canonical
   observation per replication index, in ascending `replication_index` order,
   to the statistical evaluation.

Why the obvious shortcuts are invalid:

- **First-row-only / latest-row-only selection** both change the sample with
  retry timing. A committed first row is not known to be wrong merely because
  its Pod later failed to be observed as completed, so the stable lowest-`id`
  rule preserves the observation that would have been evaluated had no retry
  occurred. Taking the latest row instead substitutes the retry's result and
  makes the sample depend on when the replacement Pod finished.
- **Blind `DISTINCT`** hides a genuine conflict: if two attempts for the same
  index produced *different* scientific payloads, a set operation silently
  keeps both (inflating the sample) or silently drops one without a
  diagnostic. The lowest-`id` rule plus an explicit conflict diagnostic is
  what keeps the failure visible and the sample size equal to the number of
  logical replications.
- **KPI-only or partial-provenance comparison** is insufficient: a later row
  that matches on `mean_wait_time` but differs on, say, `effective_seed` is a
  conflict, not a duplicate.

The normalization is a pure selection over already-stored rows: it never
updates or deletes Result DB rows, never substitutes a later row for a
malformed canonical payload (a malformed canonical row still fails under the
existing malformed-result behavior), and never changes KPI extraction,
confidence calculations, or wave-size policy.

## Recreation (computational reproducibility)

An experiment can be recreated — a new `SimulationExperiment`, a fresh
namespace, even a different cluster — and reconstruct the identical stream
assignments when three inputs are unchanged:

1. the **same root seed** in `spec.randomness.rootSeed`;
2. the **same EDS design** — the same entries and recipes, so every scenario
   resolves to the same scenario seed and the same model parameters;
3. the **same image digests** — runner base, generated runner, and the rest
   of the component set, referenced by immutable digest.

Image references are digests, never tags: for example,
`example.invalid/runner-base@sha256:<64-hex-digest>` (the placeholder form
this repository's documentation uses in place of a private registry). The
digest is the immutable identity of the executable derivation behavior; a
mutable tag can move the algorithm out from under the recreation.

The recreation receives different operational identities (new CR UID, new
Job/Pod names, new database rows), but the `(root_seed, scenario_seed,
replication_index) → effective_seed` mapping is pure, so every replication
index derives the same effective seed as in the original run. The derivation
depends on nothing in the recreated infrastructure.

Recreation is the supported mechanism for reconstructing stream assignments
after the original experiment objects are gone; the result provenance
(fields above) plus the image digests are the audit trail. There is no
replay controller or replay API in the current release.

## Independent statistical replication

To perform an independent statistical replication of a study, create a new
experiment with a **new root seed** (a different `spec.randomness.rootSeed`),
keeping the scenario design otherwise as intended for the replication. The
new root seed re-randomizes every effective seed in the hierarchy, so the
replication's observations are not identical to the original's. The root
seed is deliberate provenance: choose it as any other experimental design
constant, record it with the study, and do not treat it as a secret.

## Failure and diagnostic modes

| Condition | Behavior |
| --- | --- |
| Missing or malformed runtime variable (any of the four `CBSE_*` names: absent, empty, sign-prefixed, whitespace-padded, fractional, hexadecimal, leading-zero, or out of range) | `cbse_random.derive_stream` raises `StreamContractError` naming the field and condition; the runner Pod fails at startup. There is no fallback. |
| Replication-index addition overflow | `StreamContractError`; the Pod fails at startup. |
| Legacy or incompatible result table (missing the `replication_index` column or the required shape) | The runner reports an actionable incompatible-schema error and inserts nothing. No `ALTER TABLE`, backfill, drop, or recreate. |
| Malformed canonical payload | The existing malformed-result behavior applies: the row is counted as malformed and enters no computation. PPS does not fall through to a later attempt row. |
| Differing later attempt payload for the same replication index | PPS rejects the later row from the sample, emits a credential-free structured warning naming the replication index and the canonical/rejected attempt ids, and continues with the unchanged canonical first row. All stored rows remain intact for audit. |

## Historical hostname-derived behavior

Before this contract, the reference generated runner derived

```text
effective_seed = first 63 bits of SHA-256(seed_policy + ":" + hostname)
```

from the Pod hostname and persisted `seed_policy` and `effective_seed` in
the result. That algorithm is **retired and incompatible**: new generated
runners do not compute it, no runtime accepts it, and it has no migration,
alias, or compatibility mode in the new contract. The new and old effective
seeds are not interchangeable — the same scenario seed produces different
effective seeds under the two algorithms, and a historical result cannot be
re-derived by the new runner base.

Historical results remain interpretable through their recorded provenance:
the stored `effective_seed` and the image digest of the runner that produced
the row identify the exact stream that was used. The `seed_policy` /
`seed_policy_id` names in the EDS API, Detail DB, and wire are retired
renamed to `scenario_seed` / `scenario_seed_id` with no compatibility alias.

## Limitations

Deterministic seed assignment does not, by itself, guarantee:

- **RNG subsequence independence.** The derivation produces distinct
  effective seeds for distinct replication indices (and, for the acceptance
  runs, distinct tested seeds), but it makes no claim that arbitrary
  downstream RNG algorithms have formally non-overlapping or independent
  subsequences. Whether two distinct seeds yield statistically independent
  streams is a property of the chosen RNG; stronger guarantees may require
  explicit splitting, jump-ahead, or counter-based semantics. Named model
  substreams are future work.
- **Model and dependency changes.** A different model implementation,
  different model or library versions, or a different architecture may
  produce different results from the same seed and the same image is the
  only artifact-level guarantee: pin digests and dependency locks.
- **Floating-point determinism.** Results that depend on floating-point
  evaluation are only as deterministic as the arithmetic they perform;
  compiler flags, CPU architecture, and library implementations can change
  rounding. The normalization order guarantees the *sample* is aggregated
  independently of Pod completion/insertion order, not that any individual
  observation is bit-identical across architectures.
- **External inputs.** External files, services, or clocks consulted by the
  model are outside the stream contract and must be controlled by the
  experiment design if their stability matters.
- **Internal model concurrency.** A model that uses internal parallelism or
  nondeterministic iteration order may not be deterministic from a fixed
  seed; CBSE standardizes the seed, not the model's internal execution.

These limitations belong in the methodology of any study that relies on the
feature, alongside the CRN design choices made through scenario seeds.

## Security

Seeds are **public provenance**, not secrets. The root seed, scenario seed,
replication index, and effective seed are recorded in results and may be
shared with anyone who needs to audit or reconstruct a stream; the root seed
is not secret key material, which is also why the derivation uses plain
SHA-256 instead of HMAC.

Credentials are **not** provenance. Database and registry credentials never
enter result provenance, never enter the runtime coordinate variables, and
never appear in logs, diagnostics, or the warnings described above. The
Result DB connection is baked into the generated runner image only as the
documented trusted-prototype exception; no component prints or logs it.

## Verified behavior

The contract above is the behavior verified by the repository's acceptance
suite for this feature. Stable, repeatable properties established by the
dual-installer acceptance (one immutable image set through both the manifest
and the Helm installers, each passing the full 15-spec smoke suite with
clean teardown):

- the persisted root seed and scenario seeds match the CR and the EDS design
  end to end, and every derived effective seed equals an independent
  implementation of the byte-exact derivation;
- effective seeds are distinct across different replication indices within a
  scenario, and scenarios that intentionally reuse a scenario seed have equal
  effective seeds at equal replication indices;
- adaptive waves continue the global index from the cumulative completed
  count (for example, a 30 + 40 split assigns `0..69`, byte-identical to a
  single 70-completion wave);
- the recreated/second-installer seed manifests are byte-identical to the
  first after normalizing away operational identities (namespace, CR UID,
  Job/Pod names, timestamps), while those operational identities differ;
- every execution attempt appends a physical attempt row, and the reference
  PPS normalizes to one canonical logical observation per replication index
  (lowest `id` canonical, equal later payloads excluded, differing later
  payloads rejected with a diagnostic and no stored row mutated).

## Related

- [Designing Custom CBSE Components](COMPONENT_DESIGN_GOALS.md) — component design goals and the deterministic-stream ownership matrix.
- [Testing guide](CBSE_TESTING_GUIDE.md) — how the acceptance suite and its artifacts are produced and read.
- [Code wiki](wiki/README.md) — generated reference documentation for the component chain.
