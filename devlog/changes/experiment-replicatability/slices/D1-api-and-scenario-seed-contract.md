# Slice D1 — Root/scenario seed API, wire, and persistence contract

Normative and self-contained for its worker. Read order:
[../FEATURE.md](../FEATURE.md) §§1–7, especially D1/D2 and §§7.1–7.2;
repository-root `AGENTS.md`; then this slice. Specifications are read-only. On a
contradiction that repository inspection cannot resolve, stop and ask through
the orchestration ask channel.

This is wave W1 and may run in parallel with D3. D2 cannot start until D1 is
reviewed and landed because D2 consumes the two persisted seed columns.

## Target

Sole ownership of the cross-component seed data contract:

- `experiment-operator/api/alpha4/` root-seed API and tests;
- generated alpha4 deepcopy/CRD artifacts and the byte-identical Helm CRD copy;
- alpha4 fixtures/manifests that construct a `SimulationExperiment`;
- reference Scenario Detail DB schema;
- reference EDS recipe storage, API/UI, scenario-batch wire, and tests;
- Scenario Manager project registration, EDS scenario-record wire validation,
  admitted-batch mapping, `project`/`scenario_status` schema, intake,
  projections, and tests required to persist the two seeds;
- Translator Detail DB lookup/generator contract only to consume the renamed
  model-parameter view and stop baking a second seed copy;
- mock EDS/wire fixtures and generated-verification tests directly affected by
  the renamed contract.

No effective Job/runtime environment injection, runner-base derivation,
generated runner execution/result persistence, PPS, Helm templates, product
documentation, or `devlog/**` edits.

## Change

### D1.1 Required immutable experiment root seed

Add required API shape:

```yaml
spec:
  randomness:
    rootSeed: 123456789
```

```go
type RandomnessSpec struct {
    // Required; 0..math.MaxInt64.
    RootSeed *int64 `json:"rootSeed"`
}
```

`spec.randomness` and `rootSeed` are required. The complete randomness object is
immutable through CEL. Zero and MaxInt64 are valid. Missing legacy data remains
observable as nil and fails closed. There is no generated-root mode and no
derivation selector.

Regenerate artifacts through repository entry points and keep the chart CRD copy
byte-identical. Update the canonical e2e CR with root seed `123456789`.

### D1.2 Rename `seed_policy` to `scenario_seed`

This is a breaking rename with no alias or dual-write period. Preserve the same
reference EDS user workflow—create a seed entry and reference it from a recipe—
but rename every public/storage concept:

```text
seed_policy               -> scenario_seed
seed_policy_id            -> scenario_seed_id
public.seed_policy        -> public.scenario_seed
simulation_parameters.seed_policy -> simulation_parameters.scenario_seed
```

Use PostgreSQL `BIGINT` and Go `int64`, accepted range
`0..9223372036854775807`. The four baseline values remain `1001..1004` under the
new names. Update EDS API/UI JSON, in-memory design types, recipe locator SQL,
view projection, grants, tests, and Translator SQL documentation accordingly.

The scenario seed is required. EDS and SM do not generate one. Reusing a seed is
allowed and intentionally aligns indexed streams across scenarios.

### D1.3 Publish the resolved scenario seed explicitly

The EDS resolves each scenario's recipe before publishing and adds required
integer field:

```json
{
  "priority": 1,
  "number_of_reps": 40,
  "recipe_info": {"parameterset_id": 5},
  "scenario_seed": 7001,
  "confidence_metric": 0.5
}
```

Both EDS and SM wire types validate the exact field and signed-63-bit range.
Unknown/missing/null/string/negative/out-of-range forms are permanent batch
validation failures. `recipe_info` remains the model recipe locator; SM does not
query the Scenario Detail DB.

The EDS must publish the value resolved from the saved Detail DB view, not trust
an unsaved UI-only value. A changed recipe after an earlier published scenario
affects only later scenario records; each accepted SM row retains its snapshot.

### D1.4 Persist each seed at its correct Core DB scope

Add the exact Core DB columns:

```sql
-- project table: one value per experiment
root_seed BIGINT NOT NULL CHECK (root_seed >= 0)

-- scenario_status table: one value per scenario
scenario_seed BIGINT NOT NULL CHECK (scenario_seed >= 0)
```

The informer project-registration path reads and validates the live CR root
seed and calls a root-seed-aware registration operation. A new project row
stores `(project_namespace, project_name, root_seed)`. Conflict on namespace and
name is idempotent only when the stored and supplied root seeds are equal; a
mismatch fails closed without overwriting scientific identity.

The admitted EDS batch path obtains the same validated root seed from its live
experiment lifecycle gate and passes it into persistence. This lets an
informer/intake race create or verify the project row transactionally. A
finalization-only batch follows the same rule; there is no rootless project-row
creation path.

Each wire `scenario_seed` maps into `ScenarioIntakeRecord`, and
`InsertScenarioBatch` writes it in the same atomic multi-row insert as that
scenario's existing fields. The insert references the root-seed-verified
project row; it does not duplicate `root_seed` into `scenario_status`.

Schema validation requires exact `int8`/not-null shape on both tables. The
`project` table now has exactly `id`, `project_namespace`, `project_name`, and
`root_seed`. Old project/scenario tables without the columns remain
incompatible—no ALTER migration or backfill is introduced. This is an explicit
pre-release reset: destroy the old SM/Core DB installation and recreate it with
the new schema.

Runner-start and other required projections expose `RootSeed int64` from
`project.root_seed` and `ScenarioSeed int64` from
`scenario_status.scenario_seed` through the existing join. Do not store either
seed in the status subresource, labels, annotations, NATS subjects, or Secrets.

### D1.5 Remove the Translator's second seed source

The Translator continues resolving model parameters through
`parameterset_id`, but generated `scenario.json` no longer contains a seed. The
runner will receive the canonical persisted seeds from SM in D2. Remove
`SeedPolicy`/`ScenarioSeed` from the model-parameter lookup result and generated
scenario file while keeping the renamed Detail DB view available to EDS.

This avoids a race where a mutable recipe locator could produce a baked seed
that differs from the scenario seed already accepted and persisted by SM.

## Constraints

- API remains alpha4-only; no conversion webhook or alpha5.
- No compatibility alias for `seed_policy` in API, JSON, SQL, result fields, or
  generated files.
- No old-Core-DB migration path. Do not add nullable transitional columns,
  backfill logic, or schema-version branching.
- No optional scenario seed and no SM seed generator.
- Do not change arrival/service/duration parameters, priorities, confidence
  metric, repetition limits, or PPS semantics.
- The SM lifecycle admission remains authoritative; root-seed retrieval must not
  bypass terminal/deleting experiment behavior.
- Generated CRD files are generated, never manually diverged.
- No private infrastructure or credential material.
- `make test-fast` and manifest smoke are mandatory because API/CRD, wire,
  persistence, image, and experiment manifest paths change.
- Commit only on the dispatched child branch with orchestration trailers.
- FEATURE.md §6 applies verbatim.

## Ownership

D1 owns seed definition, transport, project/scenario persistence, and durable
intake. D2 owns injection of all four values into the effective Job template;
D3 owns effective-seed derivation; D4 owns model RNG/results. If informer or
batch admission cannot expose the live root seed without a new dependency seam,
stop and ask rather than caching it process-locally.

## Observable acceptance

1. First checkpoint attestation:
   `printf '%s/%s thinking=%s\n' "$PI_PROVIDER" "$PI_MODEL" "${PI_REASONING_LEVEL:-unset}"`
   reports provider/model `<provider>/qwen3.8-27b-nvfp4`; implementation thinking
   level is recorded but not constrained.
2. Diff contains only Target paths.
3. API tests prove requiredness, range, zero/MaxInt64 acceptance, and
   immutability; CRD/chart copies are byte-identical.
4. Repository-wide active-contract search finds no `seed_policy` or
   `seed_policy_id` outside explicit historical migration prose/fixtures.
5. EDS tests prove the unchanged entry→recipe user flow under renamed fields,
   exact range, required seed, saved-view resolution, and exact wire bytes.
6. SM tests prove missing/invalid scenario seeds are poison, root seed comes
   from the live CR, project registration is equal-value idempotent and
   mismatch-rejecting, and every scenario seed enters its atomic scenario row.
7. Core DB schema/integration tests prove exact `project.root_seed BIGINT NOT
   NULL` and `scenario_status.scenario_seed BIGINT NOT NULL`, join projections,
   finalization-only registration, informer/intake race behavior, and
   incompatibility of old tables.
8. Translator tests prove generated scenario files contain model parameters but
   no seed and the Detail DB model lookup no longer returns one.
9. Generation is stable on a second run; all targeted race/integration tests
   succeed.
10. `make test-fast` succeeds.
11. Manifest smoke succeeds 15/15 with immutable images and clean teardown;
    Core DB evidence shows one expected root seed in the project row and the
    expected scenario seed in every associated scenario row.
12. Added-line private/credential scan is empty; commit HEAD/trailers reported.

Completion requires one `worker_done` with evidence 1–12, modified files,
smoke run ID, image digests, and report path. Unavailable mandatory smoke is
`verification-blocked`.
