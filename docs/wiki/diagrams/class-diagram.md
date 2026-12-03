# Domain Class Diagram

> Seed-related claims on this page were manually updated for the
> deterministic replication-streams feature; updated source links reference
> feature-branch HEAD `0a9e9c5` instead of the original generation pin
> `c993397`.

One class diagram over the alpha4 domain types the EDS/PPS docs and the
Scenario Manager share: the Detail DB design-layer objects, the
[SimulationExperiment](https://github.com/D4NS3U/cbse/blob/c993397/experiment-operator/api/alpha4/simulationexperiment_types.go)
CR, the SBO wire types the EDS publishes
([`scenario-manager/internal/nats/edsbatch.go`](https://github.com/D4NS3U/cbse/blob/c993397/scenario-manager/internal/nats/edsbatch.go)
consumes `communication.ScenarioBatch` / `communication.ScenarioBatchAck`),
the Core DB `scenario_status` row, and the runner's JSONB result row.

Conventions: database classes use column names, the SBO wire classes use their
JSON field names (byte-pinned on the wire), and `SimulationExperiment` uses
Go field names — fields 1–8 are `spec.*` (`detailDatabase` through
`defaultServiceType`), fields 9–12 are `status.*`. `simulation_parameters` is
the Detail DB **view** (one of the canonical six self-provisioned objects); it
appears as a class because it is a persisted object with a fixed five-column
projection that both the EDS pre-flight and the Translator query.
[modules/experimental-design-service.md](../modules/experimental-design-service.md)
documents the EDS side;
[modules/post-processing-service.md](../modules/post-processing-service.md)
documents the PPS side.

```mermaid
classDiagram
    direction LR

    class arrival_rate {
        +int id
        +int value
    }
    class service_rate {
        +int id
        +int value
    }
    class run_duration {
        +int id
        +int value
    }
    class scenario_seed {
        +bigint id
        +bigint value
    }
    class recipes {
        +int parameterset_id
        +int arrival_rate_id
        +int service_rate_id
        +int run_duration_id
        +bigint scenario_seed_id
    }
    class simulation_parameters {
        +int parameterset_id
        +int arrival_rate
        +int service_rate
        +int run_duration
        +bigint scenario_seed
    }
    class SimulationExperiment {
        +DatabaseSpec detailDatabase
        +RandomnessSpec randomness
        +DatabaseSpec resultDatabase
        +TranslatorSpec translator
        +PostProcessingSpec postProcessingService
        +ExperimentalDesignServiceSpec experimentalDesignService
        +RunnerSpec runner
        +ServiceType defaultServiceType
        +string phase
        +string message
        +string scenarioManagerVerdict
        +int64 scenarioCount
    }
    class ScenarioBatch {
        +string batch_id
        +string project
        +ScenarioRecord scenarios
        +bool final
    }
    class ScenarioRecord {
        +int priority
        +int number_of_reps
        +int recipe_info.parameterset_id
        +int64 scenario_seed
        +float64 confidence_metric
    }
    class ScenarioBatchAck {
        +string status
        +string batch_id
        +int received
        +int inserted
        +int failed
        +string reason
    }
    class scenario_status {
        +int id
        +int project_id
        +string state
        +timestamptz created_at
        +timestamptz updated_at
        +int priority
        +int64 scenario_seed
        +int number_of_reps
        +int number_of_computed_reps
        +int translation_attempts
        +timestamptz translation_publish_started_at
        +timestamptz translation_request_published_at
        +jsonb recipe_info
        +string container_image
        +float confidence_metric
        +int runner_round
        +int round_reps
        +int round_computed_reps
        +int evaluation_attempts
        +timestamptz evaluation_publish_started_at
        +timestamptz evaluation_request_published_at
    }
    class ResultRecord {
        +int parameterset_id
        +int arrival_rate
        +int service_rate
        +int run_duration
        +int64 root_seed
        +int64 scenario_seed
        +int64 replication_index
        +int64 effective_seed
        +string seed_derivation
        +string rng_algorithm
        +int completed_customers
        +float mean_wait_time
    }

    recipes "*" --> "1" arrival_rate : "arrival_rate_id FK"
    recipes "*" --> "1" service_rate : "service_rate_id FK"
    recipes "*" --> "1" run_duration : "run_duration_id FK"
    recipes "*" --> "1" scenario_seed : "scenario_seed_id FK"
    simulation_parameters "1" --> "1" recipes : "projects r plus the four entry tables"
    ScenarioBatch "1" *-- "0..*" ScenarioRecord : "scenarios - the final batch carries a present empty array and final true"
    ScenarioBatchAck "1" ..> "1" ScenarioBatch : "batch_id echoes the delivered batch"
    ScenarioRecord "1" ..> "1" simulation_parameters : "recipe_info.parameterset_id resolves via the view at Start pre-flight"
    ScenarioRecord "1" ..> "1" scenario_status : "InsertScenarioBatch maps the Created row"
    scenario_status "1" --> "*" ResultRecord : "one scenario_<id>_results row per completed replication"
    SimulationExperiment ..> scenario_status : "status.scenarioManagerVerdict derives from scenario-state counts"
    SimulationExperiment ..> recipes : "spec.experimentalDesignService provisions the EDS, which writes the design layer"
```

## The classes

### Detail DB design layer

Pinned in
[`component-templates/scenario-detail-database/10-simulation-parameters.sql`](https://github.com/D4NS3U/cbse/blob/c993397/component-templates/scenario-detail-database/10-simulation-parameters.sql)
(the reference seeded image) and restated verbatim as `canonicalDDL` in
[`component-templates/experimental-design-service/internal/recipestore/recipestore.go`](https://github.com/D4NS3U/cbse/blob/c993397/component-templates/experimental-design-service/internal/recipestore/recipestore.go).

| Class | Definition |
|---|---|
| `arrival_rate` | `id INTEGER PRIMARY KEY CHECK (id > 0)`, `value INTEGER NOT NULL CHECK (value > 0)` |
| `service_rate` | same shape as `arrival_rate` |
| `run_duration` | same shape as `arrival_rate` |
| `scenario_seed` | `id BIGINT PRIMARY KEY CHECK (id > 0)`, `value BIGINT NOT NULL CHECK (value >= 0)` (the renamed `seed_policy` concept, no compatibility alias; the only entry table allowing 0, now `BIGINT` end to end) |
| `recipes` | `parameterset_id INTEGER PRIMARY KEY CHECK (parameterset_id > 0)` plus `arrival_rate_id`/`service_rate_id`/`run_duration_id` `INTEGER NOT NULL REFERENCES public.<table>(id)` and `scenario_seed_id BIGINT NOT NULL REFERENCES public.scenario_seed(id)` |
| `simulation_parameters` | view: `SELECT r.parameterset_id, a.value AS arrival_rate, s.value AS service_rate, d.value AS run_duration, p.value AS scenario_seed FROM public.recipes r JOIN ... (all four entry tables)` |

Baseline ids 1–4 are read-only in all five tables (seeded with the values
listed in the EDS doc); the EDS id-space starts at 5.

### SimulationExperiment CR

From
[`experiment-operator/api/alpha4/simulationexperiment_types.go`](https://github.com/D4NS3U/cbse/blob/0a9e9c5/experiment-operator/api/alpha4/simulationexperiment_types.go):
`SimulationExperimentSpec` requires `detailDatabase` and `resultDatabase`
(`DatabaseSpec`, immutable after creation via CEL), `randomness`
(`RandomnessSpec` — required `rootSeed` integer in `0..9223372036854775807`,
the whole object immutable via CEL, no generated mode, no derivation selector),
`translator`
(`TranslatorSpec`), `postProcessingService` (`PostProcessingSpec`),
`experimentalDesignService` (`ExperimentalDesignServiceSpec` — `design`,
`image`, `command`, `args`, `serviceType`, `nodePort`, `port`), and optionally
`runner` (`RunnerSpec`, immutable `jobTemplate`) and
`defaultServiceType` (default `ClusterIP`). `SimulationExperimentStatus`
carries `phase` (`Pending|Provisioning|InProgress|Completed|Failed|Error|Finished`),
`message`, `metrics.scenarioCount`, and `scenarioManagerVerdict`
(`Finished|Failed`) — written by the Scenario Manager, consumed by the
operator as the sole input to terminal-phase derivation.

### SBO wire types

From [`scenario-manager/internal/communication/communication.go`](https://github.com/D4NS3U/cbse/blob/c993397/scenario-manager/internal/communication/communication.go)
(the EDS's own byte-identical copies live in
[`component-templates/experimental-design-service/internal/wire/wire.go`](https://github.com/D4NS3U/cbse/blob/c993397/component-templates/experimental-design-service/internal/wire/wire.go)):

| Class | JSON fields |
|---|---|
| `ScenarioBatch` | `batch_id`, `project`, `scenarios` (`[]ScenarioRecord`), `final` (omitempty; absent on non-final batches, `true` only on the finalization batch, which also carries the present empty `scenarios` array). The SM-side struct additionally carries non-JSON `ProjectNamespace`/`ProjectName` (`json:"-"`) populated from the batch subject |
| `ScenarioRecord` | `priority`, `number_of_reps` (1..100000), `recipe_info` (the `{"parameterset_id": N}` locator; `json.RawMessage` SM-side, a typed `RecipeInfo` EDS-side), `scenario_seed` (required integer in `0..9223372036854775807` — a missing, null, string, fractional, negative, or out-of-range value is permanent batch validation failure), `confidence_metric` |
| `ScenarioBatchAck` | `status` (`inserted`/`poison`/`error`), `batch_id`, `received`, `inserted`, `failed`, `reason` |

### scenario_status row

The per-scenario Core DB row, DDL in
[`scenario-manager/internal/persistence/schema.go`](https://github.com/D4NS3U/cbse/blob/c993397/scenario-manager/internal/persistence/schema.go).
All twenty-one columns appear above: the lifecycle `state` (constants
`Created|Scheduled|StartingRunners|InProcessing|PostProcessing|Finished|Failed`
in `internal/persistence/db.go`), the EDS-supplied
`priority`/`scenario_seed`/`number_of_reps`/`recipe_info`/`confidence_metric`, the round
bookkeeping (`runner_round`, `round_reps`, `round_computed_reps`,
`number_of_computed_reps`), the translation attempt/publication-guard columns
(`translation_attempts`, `translation_publish_started_at`,
`translation_request_published_at`, `container_image`), and the evaluation
attempt/publication-guard columns (`evaluation_attempts`,
`evaluation_publish_started_at`, `evaluation_request_published_at`).

### Result row

The runner's JSONB record built by `build_result` in
[`component-templates/translator/internal/generator/runnermod/result.py`](https://github.com/D4NS3U/cbse/blob/0a9e9c5/component-templates/translator/internal/generator/runnermod/result.py)
(`RESULT_FIELDS`): the four baked scenario parameters
(`parameterset_id`, `arrival_rate`, `service_rate`, `run_duration`), the six
runtime seed-provenance fields (`root_seed`, `scenario_seed`,
`replication_index`, `effective_seed`, `seed_derivation`, `rng_algorithm` —
sourced from the base-image `StreamDescriptor`, never from baked scenario
data), `completed_customers`, and `mean_wait_time` — the reference KPI the
PPS extracts from the canonical logical observations of
`public.scenario_<id>_results` (one row per execution attempt, `id
BIGSERIAL` plus `replication_index BIGINT NOT NULL` plus `result JSONB
NOT NULL`). `scenario_id` is excluded from the record (it
is the table key). The full contract is in the
[reproducibility guide](../../REPRODUCIBILITY.md).

## The relationships, as used in the code

| Edge | Code basis |
|---|---|
| `recipes → <entry table>` (×4) | the four `REFERENCES public.<table>(id)` constraints in the DDL |
| `simulation_parameters → recipes` | the view's `FROM public.recipes r JOIN` over all four entry tables; one view row per `recipes` row |
| `ScenarioBatch ↔ ScenarioRecord` | `Scenarios []ScenarioRecord`; the finalization batch is the present empty array with `final: true` (golden-pinned in `wire_test.go`) |
| `ScenarioBatchAck → ScenarioBatch` | the ack's `batch_id` echoes the delivered batch; the EDS's `publisher.SetAck` refuses a mismatched `batch_id` as poison; the SM delivers the ack on the delivery's reply subject (`respondBatchAck` in `edsbatch.go`) |
| `ScenarioRecord → simulation_parameters` | the EDS Start pre-flight (`Store.Resolve`: `SELECT parameterset_id FROM public.simulation_parameters WHERE parameterset_id = ANY($1)`) and the SM's `RecipeError` path for unresolved ids |
| `ScenarioRecord → scenario_status` | `InsertScenarioBatch` (`internal/persistence/eds_intake.go`) maps each record to an INSERT of `(project_id, state=Created, priority, scenario_seed, number_of_reps, round_reps=number_of_reps, recipe_info, confidence_metric)` in one multi-row statement |
| `scenario_status → ResultRecord` | one `public.scenario_<id>_results` table per scenario; one append-only JSONB row per execution attempt (`id`, `replication_index`, `result`); the PPS reads it with `SELECT id, replication_index, result FROM public.scenario_<id>_results ORDER BY replication_index ASC, id ASC` and normalizes to one canonical observation per replication index |
| `SimulationExperiment → scenario_status` | the SM aggregates `ScenarioStateCountsByProject` over `scenario_status` and writes the result to `status.scenarioManagerVerdict`, which the operator uses for terminal-phase derivation |
| `SimulationExperiment → recipes` | `spec.experimentalDesignService` provisions the EDS deployment; the EDS self-provisions (ruled R3) and writes the entry tables and `recipes` |
