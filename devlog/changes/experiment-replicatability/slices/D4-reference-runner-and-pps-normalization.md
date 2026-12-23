# Slice D4 — Reference runner, append-only attempts, and PPS normalization

Normative and self-contained. Read order: [../FEATURE.md](../FEATURE.md) §§7.2,
7.4–7.7; settled D2 and D3 implementations; root `AGENTS.md`; then this slice.
Specs are read-only. Stop and ask on unresolved contradiction.

This is wave W3 and depends on D2 and D3.

## Target

Sole ownership of:

- `component-templates/translator/internal/generator/runnermod/` runner source
  and tests;
- `component-templates/translator/internal/generator/` generation/conformance
  tests and only the generator code necessary to preserve scenario JSON and
  build-context behavior;
- narrow Translator test wiring needed to run generated-runner tests against
  the D3 base module;
- `component-templates/post-processing-service/internal/resultdb/` attempt-row
  query/shape and tests;
- `component-templates/post-processing-service/internal/evaluation/` logical
  observation normalization and tests before existing KPI extraction;
- no other component.

Delete the obsolete generated `seed.py` and its hostname-based tests if no
longer referenced. No operator, Scenario Manager, EDS, runner-base, e2e,
harness, manifest, chart, docs, or `devlog/**` edits.

## Change

### D4.1 Consume the base Facade

Replace hostname-derived seeding in generated `main.py` with:

```python
stream = cbse_random.derive_stream()
rng = random.Random(stream.effective_seed)
```

Remove `socket.gethostname()` and all local hash derivation. The generated build
context must not contain a private copy of `cbse_random`; import comes from the
immutable base image.

Keep the reference model's simulation parameters and `random.Random` use
otherwise unchanged.

### D4.2 Result provenance

Extend `result.build_result` and `RESULT_FIELDS` with exact fields:

```text
root_seed
scenario_seed
replication_index
effective_seed
seed_derivation
rng_algorithm
```

Preserve existing non-seed model fields. The only scenario-seed result field is
`scenario_seed`, sourced from the runtime `StreamDescriptor`. Set:

```text
seed_derivation = stream.seed_derivation
rng_algorithm   = python-random-mt19937
```

Use integer JSON values, not strings. Do not include hostname, Pod/Job name,
offset, completion index, database configuration, environment dump, or Secret
material. Offset and completion index are execution inputs; the global
replication index is the scientific identity persisted in results.

### D4.3 Append-only attempt table

Change the dynamic Result DB table to:

```sql
CREATE TABLE IF NOT EXISTS scenario_<id>_results (
    id BIGSERIAL PRIMARY KEY,
    replication_index BIGINT NOT NULL CHECK (replication_index >= 0),
    result JSONB NOT NULL
)
```

Continue using the existing validated table-name construction,
`statement_timeout`, scenario advisory transaction lock, endpoint dispatcher,
and one transaction. Every runner attempt performs a plain append-only insert
of `(replication_index, result)`. It does not select a prior row, update,
overwrite, use `ON CONFLICT`, or require a replication-index uniqueness
constraint, trigger, or stored procedure.

After create, verify that an existing table exposes the exact primary-key,
non-null `replication_index BIGINT`, and non-null `result JSONB` shape. A legacy
or incompatible table causes an actionable error and no insert. Do not run
`ALTER TABLE`, backfill legacy rows, drop/recreate, or silently continue.

### D4.4 Cumulative attempt read

For the statistical/scientific policy, PPS runs after a runner Job finishes and
reads every attempt for the scenario across all completed Jobs/waves; it must
not filter to the most recently finished Job or current round. Preserve the
existing deterministic test/demo policy's deliberate no-Result-DB-query path;
that policy does not claim to evaluate scientific result data.

Change the Result DB query to return attempt identity and logical identity:

```sql
SELECT id, replication_index, result
FROM public.scenario_<id>_results
ORDER BY replication_index ASC, id ASC
```

Expose a typed attempt record to evaluation. `id` orders/audits attempts but is
never a statistical identity or winner-selection rule.

### D4.5 PPS logical-observation normalization

Before existing statistical-policy KPI extraction, group attempt rows by
`replication_index`:

1. the lowest-`id` row becomes the canonical logical observation;
2. later rows with equal complete scientific/provenance JSONB payloads are
   excluded as harmless duplicates;
3. later rows with any differing scientific result or provenance field are
   rejected from the sample and produce a credential-free structured warning
   log naming the replication index and attempt IDs; evaluation continues with
   the canonical first row; no new response field or wire/API shape is added;
4. no normalization step updates or deletes Result DB rows.

Use PostgreSQL JSONB semantics or an equivalently canonical decoded comparison:
object key order is irrelevant; values and array order remain significant. Do
not compare only KPI, effective seed, or a subset of provenance. Do not use
blind `DISTINCT` or latest-row selection. Attempt-specific values such as Pod
name, timestamp, or attempt ID must not be added to the scientific payload; if
ever needed, they belong in separate operational metadata.

The first committed row is not known to be wrong merely because its Pod later
failed. The runner writes only the final, complete payload in one transaction;
a post-commit Pod failure is an execution-acknowledgement failure. The stable
lowest-`id` rule preserves the observation that would have been evaluated had
Kubernetes observed that Pod as successful. A malformed canonical row still
fails under existing malformed-result behavior; do not fall through to a later
row.

After normalization, send exactly one canonical observation per index to the
existing extraction/evaluation path in ascending `replication_index` order. Do
not change KPI extraction, confidence calculations, or wave-size policy. The
full cumulative logical sample across waves is used.

### D4.6 Unit and conformance tests

Tests must prove:

- main passes the exact effective seed to `random.Random`;
- hostname is neither imported nor consulted;
- all provenance fields and types are exact;
- result `root_seed` and `scenario_seed` come from the runtime descriptor, not
  baked scenario data;
- every attempt append creates a new row, including a same-index retry;
- runner inserts never update/delete a prior row and require no uniqueness
  constraint;
- different indices create distinct attempt rows;
- negative index is rejected;
- legacy/incompatible table fails without alteration;
- PPS reads all attempt rows across multiple waves in exact
  `(replication_index, id)` order;
- one attempt becomes one logical observation;
- the lowest-`id` same-index payload becomes canonical and identical later
  payloads are excluded from the sample;
- differing later same-index scientific/provenance payloads are rejected from
  the sample, produce a diagnostic, leave all stored rows unchanged, and do not
  replace the canonical first payload;
- duplicate attempts cannot inflate sample size;
- normalized observations preserve all existing extraction/malformed semantics;
- generated Dockerfile still inherits the supplied digest base and does not
  copy/reinstall the derivation module;
- generated source imports the D3 base module in tests through `PYTHONPATH`, not
  a duplicate fixture implementation.

## Constraints

- Preserve all existing non-seed `scenario.json` model fields; neither
  `seed_policy` nor `scenario_seed` is baked into the generated image.
- Preserve generated image non-root behavior and digest-pinned base.
- Preserve Result DB credential handling; do not print/bake new credentials.
- No inner database retry loop. Kubernetes replacement is the execution retry.
- Result DB remains append-only storage; do not add a uniqueness constraint,
  trigger, stored procedure, or update/delete path for retry handling.
- PPS normalization is required best-practice behavior for the reference
  template; preserve canonical-row malformed handling and do not change KPI
  extraction, confidence calculations, or wave-size policy after normalization.
- Do not add a second derivation algorithm or compatibility hostname branch.
- Translator/generated-image and Result DB integration changes require
  `make test-fast` and manifest smoke with newly built/published Translator and
  runner-base-derived runner images.
- Commit/attestation/hygiene constraints apply.

## Ownership

D4 owns the reference adaptation, append-only Result DB writer, and reference
PPS attempt-to-observation normalization. D2 owns coordinates and D3 owns their
derivation. D5 owns full-system assertions and evidence; D4 may add only local
unit/conformance coverage.

## Observable acceptance

1. The MANAGER.md runtime attestation command reports provider/model
   `<provider>/qwen3.8-27b-nvfp4`; implementation thinking level is recorded.
2. Diff containment is Target paths only, including intentional deletion of old
   seed files.
3. All generated-runner Python unit tests pass with D3 module imported from the
   runner-base source path.
4. Generator Go/conformance tests prove no duplicated derivation source and
   exact result fields.
5. Result DB fake/integration tests prove append-only repeated-index behavior
   and legacy-schema rejection; PPS tests prove lowest-`id` canonical selection,
   identical-duplicate exclusion, differing-later-payload diagnostics,
   cumulative sample use, and ascending-index observation order.
6. `rg -n 'gethostname|socket|seed_policy|derive_seed'` finds no live
   generated-runner production path.
7. `make test-fast` succeeds.
8. Newly built generated runner image imports `cbse_random` as UID 1000 and runs
   a golden-vector dry invocation with supplied coordinate env.
9. Manifest smoke with new immutable Translator/base/generated-runner images
   passes 15/15 and clean teardown; record run ID and relevant digests.
10. Smoke Result DB inspection shows all new provenance fields and at least one
    row per completed replication index; reference-PPS logical observation
    count equals the completed-replication count. Synthetic duplicate/conflict
    behavior is proven by the targeted PPS tests.
11. Added-line private/credential scan empty; commit HEAD/trailers reported.

Completion requires one `worker_done` with evidence 1–11, files, report, smoke
ID, and image digests. Mandatory smoke unavailable means
`verification-blocked`.
