# Deterministic Replication Seeds in CBSE

## Human-readable thesis background and design explanation

> **Purpose:** This document explains the statistical motivation, pre-feature
> CBSE behavior, and the landed deterministic replication-stream architecture
> in a narrative form intended for thesis writing and human review. The
> normative engineering contract is [`FEATURE.md`](FEATURE.md), and the
> canonical user guide is
> [`docs/REPRODUCIBILITY.md`](../../../docs/REPRODUCIBILITY.md).
>
> **Maintenance rule:** Whenever the accepted API, seed derivation, runtime
> interface, retry behavior, persistence model, or replay semantics change,
> this document and `FEATURE.md` must be updated together. Historical
> pre-feature behavior and landed behavior must remain clearly separated.

## 1. The underlying statistical problem

A stochastic simulation uses a pseudo-random number generator to sample values
such as interarrival times, service durations, customer patience, component
failures, routing decisions, or repair times. A pseudo-random generator is a
deterministic algorithm: once initialized with the same state, it produces the
same sequence.

This makes seed management part of the scientific design rather than a minor
implementation detail.

A simulation study normally executes several independent replications of one
scenario. Those observations are used to estimate a mean, variance, confidence
interval, or another statistic. If every replication initializes the same RNG
with the same seed, each isolated process may produce exactly the same sequence
and result. Thirty identical observations do not provide thirty independent
samples. They may even create an estimated variance of zero and cause a
precision controller to report a misleadingly narrow confidence interval.

Separate containers do not solve this by themselves. The following creates
three physically separate RNG objects but gives all three the same sequence:

```python
# Executed independently in three containers.
rng = random.Random(12345)
```

Asynchronous start times also do not help when time is not part of the RNG
state. The requirement is not merely “a separate RNG object per container.” The
requirement is:

> Every different replication index within a scenario must receive a distinct
> random stream, and that stream must be deterministically reconstructible when
> the replication is retried or replayed. Reusing a scenario seed across
> scenarios may intentionally align their indexed streams.

## 2. Landed CBSE execution flow

CBSE executes one scenario as one or more waves of Kubernetes runner Pods:

1. The **Experimental Design Service (EDS)** describes the scenario, its model
   recipe, and its initial replication count.
2. The **Translator** resolves the recipe and generates an immutable
   scenario-specific runner image.
3. The **Scenario Manager (SM)** creates a Kubernetes Indexed Job.
4. Kubernetes assigns one completion index to each logical Job completion.
5. Each runner Pod executes one model replication and writes one result.
6. The **Post-Processing Service (PPS)** evaluates the accumulated observations.
7. If precision is insufficient, PPS requests an additional runner wave and SM
   creates another round-specific Indexed Job.

The second wave contains only additional replications. If the first wave
contains thirty and PPS asks for forty more, CBSE executes a new forty-completion
Job. It does not rerun a cumulative forty containing the first thirty.

## 3. Pre-feature seed behavior

Before this feature, the reference runner did not use system time. It read the
runtime hostname and derived:

```text
effective_seed = first 63 bits of SHA-256(seed_policy + ":" + hostname)
```

It then constructed a local Python generator:

```python
rng = random.Random(effective_seed)
```

The result included both `seed_policy` and `effective_seed`. This was already a
valuable provenance property: after a successful replication, the seed actually
used was known.

### 3.1 Indexed Job identities

CBSE uses Kubernetes Indexed Jobs. A Job with thirty completions assigns
round-local indices `0–29`. Kubernetes exposes the index through:

```text
metadata.annotations['batch.kubernetes.io/job-completion-index']
```

For an Indexed Job, the Pod name includes a random suffix, while the documented
Pod hostname has the form:

```text
$(job-name)-$(index)
```

This distinction matters. If the Pod for index 7 fails, `restartPolicy: Never`
means Kubernetes creates a replacement Pod rather than restarting the same Pod.
The replacement has another full Pod name, but it retains index 7 and normally
the same indexed hostname. The pre-feature hostname-derived reference seed was
therefore already stable for a replacement of the same index within the same
Job.

### 3.2 Different runner rounds

Scenario Manager gives every later wave a round-specific Job name:

```text
round 1: simrun-<experiment-uid>-s<scenario>-a<attempt>
round 2: simrun-<experiment-uid>-s<scenario>-a<attempt>-r2
round 3: simrun-<experiment-uid>-s<scenario>-a<attempt>-r3
```

Because the Job-name component changes, the indexed hostname changes. The
pre-feature mechanism therefore normally produced new seeds in later waves
despite indices restarting at zero.

## 4. What was wrong with the pre-feature mechanism

The pre-feature mechanism created practical variation, but its scientific
identity was still derived from Kubernetes infrastructure.

If an experiment was recreated, it received a new Kubernetes object UID and new
Job names. The same model design and `seed_policy` then produced different
hostnames and streams. The old effective seeds were visible afterward, but the
normal production path could not request those seeds for the recreated
experiment.

The pre-feature result therefore answered:

```text
Which seed did this Pod happen to use?
```

The landed design answers:

```text
Which stream belongs to this experiment, scenario, and replication?
```

This was the central architectural change: statistical identity must not be an
accidental consequence of infrastructure identity. The hierarchy has three
scientific coordinates, but the global replication index is delivered as two
runtime values—SM's round offset and Kubernetes' completion index—so the runner
receives four framework inputs in total.

## 5. The landed hierarchy

The landed stream assignment uses three scientific coordinates:

```text
experiment root seed
        + scenario seed
        + global replication index
        -> effective seed
```

### 5.1 Experiment root seed

The root seed identifies the randomization of the complete experiment. It lives
in the `SimulationExperiment` CR, conceptually:

```yaml
spec:
  randomness:
    rootSeed: 123456789
```

The landed API contract makes this field required, accepts values
from zero through `9223372036854775807`, and makes the complete `randomness`
object immutable after creation. There is no server-generated mode. A pointer
in the Go API lets runtime code distinguish an absent legacy stored value from
an explicit zero and fail closed. When SM registers the experiment, it copies
the root seed into that experiment's Core DB `project.root_seed` column so the
runtime coordinate is durable and directly auditable. Re-registration accepts
only the same value; it never overwrites scientific identity. Because CBSE is
not yet a public product, this schema break deliberately has no migration path:
old SM/Core DB installations are destroyed and recreated.

The root seed is scientific provenance, not a password.

### 5.2 Scenario seed

The scenario seed separates the random streams of different scenarios. Users
provide it through the same EDS seed-entry and recipe-reference workflow used
by the pre-feature `seed_policy` field.

The landed implementation performs a breaking rename from `seed_policy` to
`scenario_seed` in the EDS API/UI, Detail DB entry table, recipe foreign key,
and parameter view.
The accepted range becomes `0..9223372036854775807` and PostgreSQL storage uses
`BIGINT`. The seed is required; Scenario Manager does not generate a missing
one. EDS resolves the saved recipe value and includes it explicitly in the
scenario batch. SM persists it in `scenario_status.scenario_seed`; the linked
`project` row holds the experiment root seed.

Scenario-seed uniqueness is not required. If two scenarios intentionally use
the same scenario seed, equal replication indices receive equal effective seeds.
This is the platform's common-random-number mechanism. Scenarios that require
independent streams must use different scenario seeds.

The scenario seed is not inferred from a Core DB row ID, Pod, Job, or Scenario
Manager generator. It remains part of the persistent EDS design so a recreated
experiment can reconstruct the same streams.

### 5.3 Global replication index

Every logical replication of one scenario receives a stable ordinal:

```text
0, 1, 2, 3, ...
```

This index continues across PPS waves. It does not restart at zero from the
statistical point of view even though each Kubernetes Job has local indices
starting at zero.

## 6. How the global replication index is obtained

Scenario Manager already persists two pieces of accounting:

- the cumulative successful count, `number_of_computed_reps`;
- the current round's requested and completed counts.

Before a new runner round starts, the cumulative count is the offset for that
round:

```text
replication_offset = number_of_computed_reps before the round
```

Kubernetes supplies the current Pod's local completion index:

```text
completion_index = Indexed Job annotation value
```

The runner base image calculates:

```text
global_replication_index = replication_offset + completion_index
```

Example:

| Runner round | Completed before round | Local Job indices | Global replication indices |
|---:|---:|---:|---:|
| 1 | 0 | 0–29 | 0–29 |
| 2 | 30 | 0–39 | 30–69 |
| 3 | 70 | 0–9 | 70–79 |

This provides wave-partition invariance. If a fixed study eventually executes
seventy replications, indices `0–69` are assigned whether Kubernetes executes
all seventy in one wave or PPS requests thirty and then forty.

## 7. How the values reach each Pod

Scenario Manager constructs the Kubernetes Job and therefore controls the Pod
template. It can inject shared values as ordinary environment variables and the
per-Pod completion index through the Kubernetes Downward API.

Conceptually:

```yaml
env:
  - name: CBSE_ROOT_SEED
    value: "123456789"
  - name: CBSE_SCENARIO_SEED
    value: "7001"
  - name: CBSE_REPLICATION_OFFSET
    value: "30"
  - name: CBSE_COMPLETION_INDEX
    valueFrom:
      fieldRef:
        fieldPath: metadata.annotations['batch.kubernetes.io/job-completion-index']
```

Every Pod in the round receives the same persisted root seed, persisted
scenario seed, and round offset. The first Job receives offset zero. Kubernetes
resolves a different completion index for each logical Job completion.

The EDS supplies the scenario seed to SM in the scenario batch. SM stores the
root seed once in the experiment's `project` row and stores each scenario seed
in its `scenario_status` row before translation or runner execution. The
Translator-generated image does not bake a second seed copy. Scenario Manager
does not parse model-specific recipe JSON; it injects the joined persisted
project/scenario values.

The environment names are framework-owned. Custom Job templates must not be
able to override them.

## 8. Why the base image derives the seed

The digest-pinned runner base image is the best home for the derivation
implementation.

Scenario Manager knows which logical replication is running, but it should not
contain model-runtime seed code. The Translator knows the model, but it does not
know future PPS wave sizes or cumulative offsets when the image is translated.
The base image executes inside every runner Pod and can combine both sources of
information.

The base facility exposes an immutable `StreamDescriptor` through:

```python
stream = cbse_random.derive_stream()
```

Internally it performs:

```python
root_seed = read_root_seed()
scenario_seed = read_scenario_seed()
offset = read_replication_offset()
completion_index = read_completion_index()

replication_index = checked_add(offset, completion_index)
effective_seed = derive(root_seed, scenario_seed, replication_index)
```

The generated model runner then adapts `stream.effective_seed` to its local RNG.

The base facility must fail if required values are missing or malformed. It must
never silently return to hostname- or time-based seeding.

## 9. Why there is no selectable derivation version in the CR

An earlier design considered a field such as:

```yaml
derivationVersion: cbse-v1
```

This was rejected.

If a base image implements only one algorithm, the field gives the user no real
choice. If several values are accepted, every base image must implement every
historical algorithm or fail on unsupported combinations. That makes the API
and artifact compatibility unnecessarily complicated.

Instead, the derivation implementation is part of the immutable base image. A
new algorithm is released in a new image digest:

```text
base image digest A -> old derivation
base image digest B -> new derivation
```

An old experiment retains its generated runner/base-image digest and therefore
its original algorithm. The landed runner-base module
`component-templates/translator/runner-base/cbse_random.py`, installed as
`/opt/cbse/lib/cbse_random.py`, emits the readable constant
`cbse-sha256-u63-v1` in the result. This is provenance produced by the artifact,
not user-selectable configuration.

The image digest remains the authoritative record of the executable behavior.

## 10. Effective-seed derivation

The approved derivation is a direct byte-exact SHA-256 construction. Root seed,
scenario seed, and global replication index are each encoded as unsigned 64-bit
big-endian and concatenated into one fixed 24-byte payload. The first eight
digest bytes are interpreted unsigned big-endian and masked with
`0x7fffffffffffffff`.

```text
payload = uint64be(root_seed)
          || uint64be(scenario_seed)
          || uint64be(global_replication_index)
digest  = SHA-256(payload)
effective_seed = uint64be(digest[0:8]) AND 0x7fffffffffffffff
```

HMAC is unnecessary because the root seed is scientific provenance rather than
secret key material. Fixed-width encoding keeps the implementation simple and
avoids textual concatenation ambiguity.

The normative feature specification contains literal cross-language golden
vectors. A truncated hash has a theoretical collision probability. The landed
contract accepts that negligible risk for ordinary experiment sizes, tests
observed seeds for uniqueness, and retains the replication index—not the effective
seed—as the primary logical identity.

## 11. Retry behavior under the landed design

Assume round 2 has offset 30 and Kubernetes executes completion index 7:

```text
global replication index = 30 + 7 = 37
```

If that Pod fails, Kubernetes creates a replacement for index 7. The replacement
receives the same offset and completion index and therefore reconstructs:

```text
(root seed, scenario seed, replication index 37)
```

It derives the same effective seed. This is desirable: an infrastructure retry
should repeat the same statistical replication, not substitute an unplanned new
observation.

## 12. Duplicate result risk

A Pod might successfully insert its result and then fail before Kubernetes
records completion. A replacement Pod can rerun the same logical replication
and attempt another insert.

The approved design keeps the Result DB append-only. Every runner attempt
inserts a new row containing non-null `replication_index BIGINT` and the
complete scientific/provenance JSONB payload. There is no uniqueness constraint,
overwrite, trigger, or retry-specific stored procedure in the user-owned Result
DB. This preserves the attempt history and keeps runners as direct producers.

After each runner Job finishes, the reference PPS reads all attempt rows
available for the scenario across all completed Jobs/waves and groups them by
replication index. The lowest database `id` becomes the canonical logical
observation. Equal later JSONB payloads are harmless duplicates and are excluded
from the sample. If a later scientific result or provenance field differs, PPS
rejects that later row from the sample, reports the discrepancy, preserves all
rows unchanged for audit, and continues with the canonical first result.

This first-result rule reflects transaction semantics. Once the runner's final
result transaction commits, a later Pod death does not make that result known to
be wrong; it only means Kubernetes did not record successful completion. Had
the Pod remained alive, the committed result would have been evaluated without
a retry. Replacing it with a later attempt would therefore make retry timing
change the scientific sample. A malformed canonical payload still fails under
the existing malformed-result rules rather than falling through to a later row.

This normalization is part of the template PPS's best-practice contract and is
the conformance guidance for a user-provided PPS. It prevents retries from
inflating the statistical sample while keeping storage concerns separate from
scientific observation semantics. Canonical logical observations are ordered by
ascending `replication_index` before KPI extraction. Adaptive evaluation
therefore uses the cumulative sample, and floating-point aggregation remains
stable even when concurrent Pods finish in a different order. A legacy table
without the required attempt columns is rejected rather than altered by a
runner Pod.

## 13. Local RNG and user flexibility

The base image derives the replication's effective seed, while the generated
runner remains responsible for selecting and using the model's RNG.

The reference Python model may use:

```python
rng = random.Random(effective_seed)
```

Another Translator may use:

```python
rng = numpy.random.Generator(
    numpy.random.PCG64DXSM(effective_seed)
)
```

or a counter-based generator such as Philox.

This separation preserves the user-provided Translator as the model-integration
boundary. CBSE standardizes logical replication identity and deterministic seed
assignment; it does not require every simulation language to expose the same
RNG object.

Distinct derived seeds do not prove that every possible downstream RNG has
formally non-overlapping subsequences. Stronger guarantees depend on the chosen
RNG and may require explicit splitting, jump-ahead, or counter-based semantics.

## 14. Why a central RNG service is not used

A service distributing random values to all runner Pods would make results
depend on concurrent request order. Network retries could duplicate or skip
values. The service would become a bottleneck and an additional availability
dependency, and replaying the precise ordering of concurrent requests would be
difficult.

Independent local RNGs are therefore retained. The platform distributes stable
identity coordinates, not random values.

## 15. Result provenance

A result should record enough information to audit and reconstruct the stream:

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

The result bundle must also retain the generated runner image digest, model and
dependency versions, scenario parameters, and experimental design.

The effective seed could theoretically be recomputed from the inputs and image,
but recording it remains useful. It proves what the runner actually used,
simplifies single-replication replay, and makes derivation defects easier to
detect.

The landed reference runner defines the twelve-field result record in
`component-templates/translator/internal/generator/runnermod/result.py`; the six
stream-provenance fields above accompany the four model parameters and the two
KPI fields. Each attempt is appended to
`scenario_<id>_results (id BIGSERIAL PRIMARY KEY, replication_index BIGINT NOT
NULL CHECK (replication_index >= 0), result JSONB NOT NULL)`. The reference PPS
reads attempts in
`component-templates/post-processing-service/internal/resultdb/resultdb.go` and
applies `NormalizeAttempts` plus `AttemptConflict.Warning` from
`internal/evaluation/normalization.go`. Legacy result tables fail closed rather
than being altered or backfilled.

## 16. Reproducibility terminology

Terminology differs between research fields. A useful thesis distinction is:

- **computational repeatability:** the same image and stream identity produce
  the same computational result;
- **computational reproducibility:** an exported experiment definition can
  reconstruct the same model, parameters, images, and random streams in a new
  execution;
- **statistical replication:** a new experiment intentionally uses a new root
  seed and is expected to support the same scientific conclusion without
  reproducing identical observations.

The deterministic replication-seed feature primarily supports the first two. It
must still allow a researcher to choose a different root seed for an independent
statistical replication of the study.

The repository directory retains the historical working name
`experiment-replicatability`; thesis prose should define and use the chosen
terms consistently.

## 17. What the feature guarantees

The implemented and validated feature establishes that:

1. every different replication index within a scenario receives a distinct
   deterministic stream assignment, while equal scenario seeds intentionally
   support common random numbers across scenarios;
2. a recreation with the same root seed, scenario seeds, replication indices,
   and image digests reconstructs the same effective seeds;
3. Pod names, nodes, scheduling order, and wall-clock time do not affect seed
   assignment;
4. a replacement Pod for the same completion index repeats the same stream;
5. additional PPS rounds continue from the cumulative replication count;
6. one large wave and several smaller waves assign the same first N streams;
7. missing stream inputs fail closed;
8. result provenance exposes the actual stream identity and software artifact;
9. duplicate execution attempts cannot inflate the statistical sample size.

D5 validated these claims with one immutable `26.12.15` image set through both
installation modes. Manifest run `d5r3-manifest-261205` and Helm run
`d5r3-helm-261205` each passed all 15 specifications with clean teardown. Their
normalized seed manifests were byte-identical despite different namespaces,
CR UIDs, and Job/Pod identities. The same evidence proved contiguous adaptive
indices for a 30 + 40 partition (`0..69`), append-only physical attempts, and
lowest-`id` logical-observation normalization. The canonical public procedures
and limitations are documented in
[`docs/REPRODUCIBILITY.md`](../../../docs/REPRODUCIBILITY.md).

## 18. What it does not guarantee automatically

The feature alone cannot guarantee that:

- arbitrary RNG algorithms have formally disjoint subsequences;
- different model code produces the same result from the same seed;
- floating-point results are identical across all architectures;
- internal model parallelism is deterministic;
- external files or services remain unchanged;
- a common-random-number design is statistically analyzed correctly;
- deterministic seeds compensate for a biased or invalid simulation model.

These limitations are recorded in the canonical reproducibility guide and
belong in the thesis methodology.

## 19. Landed implementation sequence

The implementation package completed six independently reviewed slices:

1. D1 added the root-seed API, performed the `seed_policy` → `scenario_seed`
   rename, published the required scenario seed, and persisted both seeds;
2. D3 implemented the base-image derivation Facade in parallel with D1;
3. D2 loaded the root seed from the project row and scenario seed from the
   scenario row, carried the cumulative offset, and injected all four runtime
   inputs into the effective Job template;
4. D4 integrated the reference runner, append-only attempt storage,
   provenance, and reference-PPS observation normalization;
5. D5 proved adaptive-wave continuity and recreation through both manifest and
   Helm installation modes;
6. D6 published the canonical and component documentation, followed by this
   manager-owned thesis and handoff settlement.

A post-D5 CI-only correction, `0a9e9c5`, reversed the GNU/BSD `stat` probe
order in harness permission assertions so Ubuntu reads mode `0600` correctly.
It changed no scientific, API, runtime, or deployment contract.

## 20. Thesis-oriented summary

Before this feature, the CBSE reference implementation derived each replication
seed from a scenario seed policy and an Indexed Job hostname. That produced
practical variation but tied the stream to Kubernetes Job identity, so a
recreated experiment could not reconstruct streams from explicit scientific
coordinates.

The landed architecture assigns streams hierarchically. The
`SimulationExperiment` provides an experiment root seed, EDS provides a
required scenario seed, SM stores the root at project scope and the scenario
seed at scenario scope in Core DB, and Scenario Manager plus Kubernetes provide
a global replication index that continues across adaptive PPS waves. The
digest-pinned `cbse_random` runner-base Facade combines those values into an
effective seed, while the user-provided Translator initializes an appropriate
local RNG for the model. The algorithm is part of the immutable base-image
artifact rather than a selectable CR field. Runners append attempt rows, and
the PPS converts those physical attempts into one validated logical observation
per replication index.

The central principle is:

> Kubernetes identifies an execution attempt; CBSE identifies the statistical
> replication that attempt is responsible for computing.
