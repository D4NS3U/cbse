# Simulation Runner (generated)

> Seed- and attempt-related claims on this page were manually updated for the
> deterministic replication-streams feature; updated source links reference
> feature-branch HEAD `0a9e9c5` instead of the original generation pin
> `c993397`.

The Simulation Runner is not a checked-in component: it is a container image the [Translator](translator.md) generates once per (scenario, translation attempt) and the Scenario Manager (SM) runs as one Kubernetes Job per (scenario, attempt, runner round). Each Pod of the Job is one independent simulation repetition: it starts the baked scenario, runs the SimPy model to the horizon, and appends exactly one JSONB result row (one physical attempt row) into the experiment's Result DB. The model and connection configuration are baked into the image at generation time; the four deterministic stream coordinates (`CBSE_ROOT_SEED`, `CBSE_SCENARIO_SEED`, `CBSE_REPLICATION_OFFSET`, `CBSE_COMPLETION_INDEX`) are injected by SM into the `runner` container as environment variables and are the only runtime inputs the runner receives (see the [reproducibility guide](../../REPRODUCIBILITY.md)).

## Image composition

The generated Dockerfile (written by `internal/generator/generator.go` in the Translator) is: `FROM <digest-pinned runner base image>`, `WORKDIR /runner`, `COPY --chown=1000:1000 runner/ /runner/`, `USER 1000:1000`, `ENTRYPOINT ["python3", "/runner/main.py"]`.

The base is the repository-built `runner-base` image ([`component-templates/translator/runner-base/Dockerfile`](https://github.com/D4NS3U/cbse/blob/0a9e9c5/component-templates/translator/runner-base/Dockerfile)): locked `PYTHON_BASE_IMAGE` (Python 3.14.6-slim, linux/amd64) with exactly `simpy==4.1.2`, `psycopg==3.3.4`, and the precompiled `psycopg-binary==3.3.4` cp314 manylinux x86_64 wheel, installed through `pip --require-hashes` from the hash-locked [`requirements.lock`](https://github.com/D4NS3U/cbse/blob/c993397/component-templates/translator/runner-base/requirements.lock) (these three entries are the complete dependency closure on CPython 3.14 / linux). The base additionally installs the deterministic replication-stream facade [`cbse_random.py`](https://github.com/D4NS3U/cbse/blob/0a9e9c5/component-templates/translator/runner-base/cbse_random.py) at the fixed root-owned, world-readable path `/opt/cbse/lib/cbse_random.py` with a fixed `PYTHONPATH=/opt/cbse/lib`, and the build imports the facade and executes one literal golden-vector check before the layer is committed. The base contains no model, no scenario parameters, no database configuration, and no credentials; Psycopg is the client used to reach the Result DB — there is no PostgreSQL server in the runner image.

The generated `/runner/` directory therefore contains:

| File | Origin |
| --- | --- |
| `main.py`, `model.py`, `result.py`, `resultdb.py`, `database_endpoint/` (`__init__.py`, `dispatcher.py`, `dns.py`, `ipv4.py`, `ipv6.py`) | copied verbatim from the Translator's embedded `runnermod/` tree (`//go:embed all:runnermod`); `test_*` files and `__pycache__` are excluded from generated images; the derivation facade is **not** copied — it comes from the base layer |
| `scenario.json` | written by the generator: `scenario_id`, `parameterset_id`, `arrival_rate`, `service_rate`, `run_duration` — no seed field; the stream coordinates arrive as SM-injected runtime variables |
| `resultdb.json` | written by the generator (mode 0600): Result DB `host`, `port`, `dbname`, `user`, `password` |

## File by file

### `main.py` — entrypoint

[`runnermod/main.py`](https://github.com/D4NS3U/cbse/blob/c993397/component-templates/translator/internal/generator/runnermod/main.py):

1. Loads the baked `/runner/scenario.json` and `/runner/resultdb.json`.
2. Derives the stream coordinates through the base-image facade: `stream = cbse_random.derive_stream()` — the facade reads the four SM-injected framework variables and fails closed (`StreamContractError`) on any missing, malformed, or overflowing coordinate; there is no hostname read and no environment fallback.
3. Initializes the local RNG: `rng = random.Random(stream.effective_seed)`.
4. Runs the model: `completed, mean_wait = model.run(arrival_rate, service_rate, run_duration, rng)`.
5. Builds the result record: `result.build_result(scenario, stream, completed, mean_wait)`.
6. Inserts it: `resultdb.insert(scenario["scenario_id"], result_record, db_config)` — one append-only `(replication_index, result)` row. Any exception (any database failure) writes to stderr and exits with status 1, failing the Pod — the comment states the intent: "any DB failure must fail the Pod."

### `model.py` — the simulation

[`runnermod/model.py`](https://github.com/D4NS3U/cbse/blob/c993397/component-templates/translator/internal/generator/runnermod/model.py) is a single-server queue built on SimPy:

- A `source` process accumulates interarrival times sampled with `rng.expovariate(arrival_rate)` and spawns a `customer` process at each arrival time `t` while `t < run_duration` (when `t >= run_duration` it stops).
- Each `customer` waits for the single `simpy.Resource(env, capacity=1)`, records `wait = env.now - arrival_time`, samples its service time with `rng.expovariate(service_rate)`, and increments the completed count only if `finish = env.now + service_time <= run_duration`. Customers whose service would finish after the horizon are neither completed nor included in the mean.
- The environment runs until `run_duration`. A non-positive horizon returns `(0, 0.0)` directly because SimPy requires `env.run(until)` to be greater than the current time (0).
- `mean_wait_time` is the arithmetic mean of the wait times of completed customers, and `0.0` when no customer completes.

### Runner-base `cbse_random` — effective seed derivation

[`runner-base/cbse_random.py`](https://github.com/D4NS3U/cbse/blob/0a9e9c5/component-templates/translator/runner-base/cbse_random.py) (pure stdlib, no third-party dependencies, installed by the base layer): the facade reads exactly the four framework runtime variables (`CBSE_ROOT_SEED`, `CBSE_SCENARIO_SEED`, `CBSE_REPLICATION_OFFSET`, `CBSE_COMPLETION_INDEX`) as canonical unsigned decimal strings in `0..9223372036854775807`, calculates `replication_index = offset + completion_index` with explicit overflow rejection, and derives the effective seed with derivation id `cbse-sha256-u63-v1`:

```python
payload = struct.pack(">QQQ", root_seed, scenario_seed, replication_index)
digest = hashlib.sha256(payload).digest()
effective_seed = int.from_bytes(digest[:8], "big") & 0x7FFF_FFFF_FFFF_FFFF
```

The payload is exactly 24 bytes of unsigned 64-bit big-endian data; the first eight digest bytes are interpreted big-endian and masked to a non-negative 63-bit integer suitable for `random.Random`. The normative cross-language golden vectors are pinned in [`devlog/changes/experiment-replicatability/FEATURE.md`](https://github.com/D4NS3U/cbse/blob/0a9e9c5/devlog/changes/experiment-replicatability/FEATURE.md) (section 7.5). There is no algorithm selector, hostname argument, or Job-name argument; the derivation depends on nothing in the Pod's infrastructure identity, so a replacement Pod for the same completion index reconstructs the same effective seed. The properties are: the same `(root_seed, scenario_seed, replication_index)` yields the same effective seed, and different replication indices within a scenario yield different effective seeds — the acceptance suite asserts distinctness across all tested indices, and scenarios that intentionally reuse a scenario seed reproduce equal indexed streams. The facade emits a frozen `StreamDescriptor` (`root_seed`, `scenario_seed`, `replication_index`, `effective_seed`, `seed_derivation`); choosing the local RNG from it is the generated runner's responsibility, not the facade's.

### `result.py` — result record construction

[`runnermod/result.py`](https://github.com/D4NS3U/cbse/blob/0a9e9c5/component-templates/translator/internal/generator/runnermod/result.py) builds the JSONB record with exactly twelve fields, pinned by the `RESULT_FIELDS` tuple: `parameterset_id`, `arrival_rate`, `service_rate`, `run_duration`, `root_seed`, `scenario_seed`, `replication_index`, `effective_seed`, `seed_derivation`, `rng_algorithm`, `completed_customers`, `mean_wait_time`. The seed provenance fields are sourced from the runtime `StreamDescriptor` (never from the baked scenario data, which carries no seed field at all); `rng_algorithm` is the fixed constant `python-random-mt19937`. The record deliberately excludes `scenario_id` (the table is the scenario's key), any Pod/Job identity, and any credentials.

### `resultdb.py` — the result write

[`runnermod/resultdb.py`](https://github.com/D4NS3U/cbse/blob/c993397/component-templates/translator/internal/generator/runnermod/resultdb.py):

- `_connect` supplies a `psycopg.connect(host=..., port=..., user=..., password=..., dbname=..., sslmode="disable", connect_timeout=<remaining seconds>)` callable to the `database_endpoint.dispatcher.dial` shared endpoint contract (10-second shared deadline, candidate addresses in resolver order).
- `insert(scenario_id, result_obj, db_config)` sets the table name `scenario_<scenario_id>_results`, requires the record to carry a non-negative integer `replication_index` provenance field, and executes, in a **single** psycopg transaction, in order: `SET statement_timeout = 30000`; `SELECT pg_advisory_xact_lock(0, <scenario_id>)`; `CREATE TABLE IF NOT EXISTS scenario_<id>_results (id BIGSERIAL PRIMARY KEY, replication_index BIGINT NOT NULL CHECK (replication_index >= 0), result JSONB NOT NULL)`; then it verifies an existing table exposes exactly that shape (`id BIGSERIAL` primary key, non-null `replication_index BIGINT` with the `replication_index >= 0` check, non-null `result JSONB`, no other columns — a legacy or incompatible table is an actionable error with no insert, and the runner never alters, backfills, drops, or recreates); finally `INSERT INTO scenario_<id>_results (replication_index, result) VALUES (%s, %s)` with the record's `replication_index` and `json.dumps(result_obj)` as parameters. Every execution attempt appends a new row — including a retry for the same replication index — and never updates or deletes a prior row.

- The statement timeout, advisory lock, schema check, and insert share one transaction because psycopg 3 closes the connection when a second `with conn:` transaction block opens after the first commits against PostgreSQL 18.6 — the original two-transaction shape (lock+CREATE, then a separate INSERT) fails with `OperationalError("the connection is closed")`. The `pg_advisory_xact_lock(0, <scenario_id>)` still releases at the single transaction's commit, so concurrent first-use table creation for the same scenario is serialized.
- The runner performs **no inner retry**: a timeout or permission failure exits non-zero via `main.py` and consumes the Pod attempt (the retry budget is the Job's `backoffLimit`, owned by SM).

### `database_endpoint/` — the shared endpoint contract

The Python port of the same contract the Operator probe and the Translator's `internal/databaseendpoint` implement, so all three clients classify, order, de-duplicate, time-bound, and fall back identically:

- `__init__.py` declares `RESOLUTION_DEADLINE_SECONDS = 10.0`.
- `dispatcher.classify_host`: trims and classifies a host as `HOST_DNS`, `HOST_IPV4`, or `HOST_IPV6`; rejects empty, bracketed, zone-scoped (`%`), URL-scheme/path/query/fragment, and embedded-port hosts; rejects IPv4-mapped IPv6 addresses.
- `dispatcher.resolve_addresses`: a literal yields one canonical address (via `ipv4.addresses` / `ipv6.addresses`); a DNS host is resolved anew through `dns.resolve` (process `getaddrinfo` for A and AAAA, resolver order retained, duplicate normalized addresses dropped by first occurrence, empty result is a failure).
- `dispatcher.dial`: dials the candidate addresses in resolver order under a shared 10-second monotonic deadline, passing the remaining time as each connection's `connect_timeout`; the first successful connection owns the dial (`{"conn", "host", "kind"}`) and the connection is not closed by `dial`.

## How it runs as a Kubernetes Job

SM schedules the runner; this section covers only the runner-visible side of that contract (scheduling internals live in [scenario-manager.md](scenario-manager.md)).

### Job creation

SM's runner-start scheduler discovers `scenario_status` rows in `StartingRunners` state (Core DB), and for each scenario validates the live experiment, the persisted runner digest (its normalized repository must equal the live `spec.translator.repository`), the `cbse-registry-auth` Secret (it must resolve credentials for the digest's authority), and the deterministic runner ServiceAccount `simrunner-<12-char-UID-prefix>`. It then builds the effective Job (`scenario-manager/internal/effectivejob/effectivejob.go`) and creates it:

- **Name** (`lifecycle.RunnerJobName`): `simrun-<uid12>-s<scenario-id>-a<attempt>` for round 1 (byte-identical to the pre-round form) and `simrun-<uid12>-s<scenario-id>-a<attempt>-r<round>` for rounds ≥ 2, so every round's Job name never collides with an earlier round's completed Job. The name is stable across SM replicas and restarts.
- **Spec**: `completionMode: Indexed` with `completions = parallelism = round_reps` (the round's requested repetition count, validated 1–100000), a single shared `backoffLimit: 4` across all completion indexes, and the optional `activeDeadlineSeconds` from a custom `spec.runner.jobTemplate`.
- **Ownership and identity**: owner reference to the `SimulationExperiment` (controller: true), and five reserved labels on the Job and Pod under `experiment.cbse.terministic.de/`: `project`, `experiment-uid`, `scenario-id`, `translation-attempt`, `runner-round` (always set, "1" for round 1).
- **Pod contract** (applied to the default template — one container named `runner` with the digest-pinned image — or merged over an Operator-validated custom `spec.runner.jobTemplate`, which must contain exactly one container named `runner`): ServiceAccount `simrunner-<uid12>`, `automountServiceAccountToken: false`, `restartPolicy: Never`, `RuntimeDefault` seccomp, and per container `runAsNonRoot`, `allowPrivilegeEscalation: false`, `capabilities.drop: [ALL]`; `cbse-registry-auth` is always present in `imagePullSecrets`. SM appends the four framework stream coordinates to the `runner` container's environment in stable order — `CBSE_ROOT_SEED` and `CBSE_SCENARIO_SEED` as the persisted decimal seeds, `CBSE_REPLICATION_OFFSET` as the persisted decimal offset (explicit `0` in round 1), and `CBSE_COMPLETION_INDEX` as a Downward-API projection of `metadata.annotations['batch.kubernetes.io/job-completion-index']` (API version `v1`) — and fails closed on a missing/duplicate `runner` container or an existing reserved name (the Operator's template validation already rejects custom templates that define them).

A successful `AlreadyExists` at the deterministic name is confirmed by exact ownership verification (a mismatch is a collision and a permanent scenario failure). On success SM applies the guarded `StartingRunners → InProcessing` transition; a lost guard (lifecycle gate closed between create and transition) deletes the just-created Job using the returned UID as the sole precondition.

### Per-Pod execution

Each completion index runs one Pod of the generated image, executing `main.py` in order: load `/runner/scenario.json` + `/runner/resultdb.json`; `stream = cbse_random.derive_stream()` from the four injected framework variables; `rng = random.Random(stream.effective_seed)`; `model.run(...)` to the `run_duration` horizon; `resultdb.insert(scenario_id, record)` (one append-only JSONB row, single transaction); exit 0.

Consequences of the contract:

- One row per attempt: an indexed Job with `completions = N` produces exactly N rows in `scenario_<id>_results` on the no-failure path; a retry appends a further row for the same replication index, so the physical row count can exceed `number_of_computed_reps` while the canonical logical indices remain exactly `0..N-1`.
- Deterministic stream per index: the effective seed is a pure function of the persisted root seed, persisted scenario seed, and the global replication index (offset + completion index); a replacement Pod for the same index derives the same seed, and the index continues across rounds, so round 2's pods pick up where round 1's indices left off.
- Any database failure makes the Pod exit 1; Kubernetes replaces failed Pods while the global `backoffLimit: 4` remains, and marks the Job `Failed` when the budget is exhausted — there is no in-runner retry.
- All rounds of a scenario insert into the *same* `scenario_<id>_results` table; attempt rows accumulate across rounds.

### Observation and the per-round lifecycle

SM's observation queue (fixed 5-second discovery interval) GETs the deterministic Job, verifies its ownership identity, and parses `status.completedIndexes` against the valid index range `0..round_reps-1` (a malformed or out-of-range server-owned string fails the scenario):

- `JobFailed` condition → guarded `InProcessing → Failed` transition.
- `JobComplete` condition → the full repetition count is recorded and the guarded `InProcessing → PostProcessing` transition is applied.
- Active/pending → the monotonic partial count is stored (`round_computed_reps` clamped to the round's requested count; `number_of_computed_reps` accumulates only the round's newly completed reps) and the scenario stays `InProcessing` until the next tick.

The round loop around the runner:

```mermaid
flowchart LR
    SR1["StartingRunners (round 1, round_reps = number_of_reps)"] --> J1["Job simrun-<uid12>-s<sid>-a<att> created/confirmed"]
    J1 --> IP1["InProcessing; observation every 5s"]
    IP1 --> PP1["PostProcessing on JobComplete"]
    PP1 --> V{"PPS verdict"}
    V -->|met| FIN["Finished"]
    V -->|stop_unmet| FAIL["Failed"]
    V -->|additional_runners| SRN["StartingRunners (round N+1, round_reps = additional_runners)"]
    SRN --> JN["Job simrun-<uid12>-s<sid>-a<att>-r<N+1>"]
    JN --> IPN["InProcessing; rows accumulate in scenario_<sid>_results"]
    IPN --> PP1
    IP1 -->|JobFailed / malformed completedIndexes| FAIL
```

- Round 1's `round_reps` is the scenario's intake `number_of_reps`.
- A PPS `additional_runners` verdict claims the next round (`runner_round + 1`, `round_reps` set to the requested additional-runner count, `round_computed_reps` reset to zero) via the guarded `PostProcessing → StartingRunners` transition; the new round's Job carries the `-r<round>` name suffix and a `runner-round` label while writing into the same result table.
- `met` finishes the scenario; `stop_unmet` (the maximum-replications stop criterion) fails it.

Failure semantics end at the Job: a failed Job (budget exhausted) or a permanent startup failure (ownership collision, forbidden, invalid projection) moves the scenario to `Failed`; the runner itself has no recovery path.

## Effective seed derivation (summary)

`effective_seed = int.from_bytes(SHA-256(uint64be(root_seed) || uint64be(scenario_seed) || uint64be(replication_index))[:8], "big") & 0x7FFF_FFFF_FFFF_FFFF` — a non-negative 63-bit integer, deterministic per `(root_seed, scenario_seed, replication_index)`, with no third-party dependencies. The root seed is the CR's required immutable `spec.randomness.rootSeed` (persisted in the Core DB `project` row); the scenario seed is the EDS-designed value persisted in the scenario row; the global replication index is the cumulative completed count before the round plus the Kubernetes completion index. The obsolete hostname-derived form (`sha256("<seed_policy>:<hostname>")`) is retired and incompatible — no new runner computes it, and historical results are interpreted through their recorded `effective_seed` and image digest. The result record persists all six provenance fields (`root_seed`, `scenario_seed`, `replication_index`, `effective_seed`, `seed_derivation`, `rng_algorithm`) per row so every attempt is reproducible from its stored coordinates; the full contract, including common-random-number semantics and custom-PPS conformance, is in the [reproducibility guide](../../REPRODUCIBILITY.md).

## Related

- [translator.md](translator.md) — how this image is generated, pushed, and verified.
- [scenario-databases.md](scenario-databases.md) — the Result DB layout this runner creates and writes into.
- [scenario-manager.md](scenario-manager.md) — the runner-start and observation schedulers, the Core DB state machine, and Job cleanup.
