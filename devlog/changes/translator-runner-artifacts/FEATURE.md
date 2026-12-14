# Translator outputs: image, ConfigMap, or both

**Draft for decision, based on `bdf87b7`. No implementation dispatch yet.** The Translator describes a runner by publishing an image digest, non-secret file data for a ConfigMap, or both in its ready message. Scenario Manager (SM) accepts the translation, persists the data with the scenario, and materializes and mounts the ConfigMap when starting the Job. The Translator does not call the Kubernetes API. An image is published to the registry; only its reference travels in the message.

## Scope

Kubernetes ≥1.30, alpha4, both installers. Preserve the existing image-only wire shape, repository checks, Indexed Jobs, retries, adaptive waves, deterministic stream coordinates, and Result DB/PPS contracts. This is not a general Kubernetes manifest renderer, Secret delivery protocol, or mechanism for mutating running Jobs. Do not confuse the runner ConfigMap with the Operator's existing Translator configuration.

## Workflow decisions (proposed)

| Translator result | Image executed by every runner Pod | Files mounted |
|---|---|---|
| Image only | Accepted Translator digest, as today | None from this feature |
| ConfigMap only | Exact digest from `spec.translator.baseimage`; no scenario image is built or pushed | Accepted ConfigMap data |
| Both | Accepted Translator digest | Accepted ConfigMap data |

- **Selection:** EDS records the requested output mode in each scenario recipe: image only, ConfigMap only, or both. SM passes that recipe to the Translator; the Translator selects the corresponding generation path. SM does not choose the mode, silently downgrade it, or infer the requested mode from missing outputs. Validate the returned artifacts against the request for the same attempt. Preserve the existing image-only path; settle the wire spelling and treatment of legacy recipes before dispatch. Keep the existing ready subject and `translation_attempt`. Add optional `configmap` as a flat JSON object of UTF-8 filenames to text. Omit it for image only. No caller-supplied object metadata, namespace, volume path or Secret references. Reject empty maps, invalid/unsafe keys, invalid types, and payloads exceeding a documented byte budget below both broker and Kubernetes limits (measure the serialized envelope as well as file bytes). Neither artifact is not a success; preserve the existing empty-image recovery when no map is supplied. Invalid supplied artifacts must not silently downgrade to the other mode.
- **Runner source:** reuse `spec.translator.baseimage` for ConfigMap-only; no second image field. The Operator validates that digest and exposes it to the Translator as `BASEIMAGE` through the Operator-managed Translator settings ConfigMap. In this mode SM uses the exact experiment base digest as the effective Job image; it does not treat the base as a newly published artifact or require it to belong to the generated-image repository. Image-only and combined mode retain the repository check for generated images. The current reference base contains the runtime and seed library but no model entrypoint. For the reference ConfigMap-only path the Translator emits the generated SimPy Python script and scenario parameters as files. The runner container invokes Python on a fixed entrypoint in the read-only mount; no executable bit, image rebuild or package install is required. Test actual model execution, not just volume creation. In both mode the generated image must actually consume the mounted data; specify which files are external rather than layering two competing copies. Keep credentials, particularly the Result DB connection, out of the map and broker; specify the narrow Secret mount needed by a prebuilt runner.
- **Persistence:** add nullable `scenario_status.configmap JSONB` containing the accepted data, not a Kubernetes object name. SQL NULL means no mount. Store the effective image digest, config data and `StartingRunners` transition atomically under the matching scheduled scenario/translation attempt. An obsolete ready message may not replace either artifact. Define schema upgrade handling before dispatch; an additive nullable column can represent all existing image-only rows without inventing data.
- **Job startup:** use one immutable, experiment-owned ConfigMap per accepted scenario translation, in the Job namespace. SM creates or verifies it *before* submitting any Job referencing it. Use a deterministic name from the experiment UID, scenario and translation attempt, not a Pod or round. Retry after a crash between the two API calls by checking owner and exact contents; never overwrite or adopt a foreign or mismatched object. Reuse it for replacement Pods and later waves. Mount read-only in the `runner` container of every Pod at one reserved directory (proposed `/opt/cbse/config`); reject template collisions. Do not grant the runner Kubernetes API access. Remove owned maps on experiment deletion, including maps created before a Job existed.

## Design patterns (Gang of Four)

| Concern | Pattern | Application and reason |
|---|---|---|
| Assemble default and custom Jobs consistently | Builder | Extend `effectivejob.Build` with the validated config volume/mount alongside the effective image. Keeping this assembly here avoids duplicating the security and collision checks in schedulers. |

## Global constraints

Follow root `AGENTS.md` and `MANAGER.md`; normative specs are read-only to workers. Do not log file bodies, credentials or private infrastructure. Translator ready redelivery must replay the same image reference **and** file data without rebuilding or regenerating a different result. No insecure registry flags, mutable image tags, widened template permissions or `go work sync`. No worker may weaken a test or implement beyond its assigned paths; stop and ask on unresolved contradictions.

## Draft implementation slices

| Slice | Depends on |
|---|---|
| [A1 — Recipe and accepted outcome](slices/A1-recipe-and-accepted-outcome.md) | Agreed wire, size and schema contracts |
| [A2 — ConfigMap and Job](slices/A2-configmap-and-job.md) | A1; runner file contract shared with A3 |
| [A3 — Translator generation and replay](slices/A3-translator-generation-and-replay.md) | A1; runner file contract shared with A2 |
| [A4 — Acceptance and documentation](slices/A4-acceptance-and-documentation.md) | A2 and A3 |

Scope summary:

1. **EDS recipe, wire and persistence:** expose mode at EDS recipe creation, carry it in SM's translation request, test all three modes end to end through recipe decoding, and define shared examples and strict decoders, attempt-guarded accept/store/load, schema compatibility and DB-backed stale/duplicate tests. Confirm old image-only producers remain valid.
2. **Runner and workload contract (after 1):** resolve the existing base digest for ConfigMap-only and define its startup, mount and Secret boundary; SM ConfigMap reconciliation, Job Builder, scoped RBAC in both installers and cleanup. Exercise collisions and a restart between ConfigMap and Job creation.
3. **Translator outputs (after 1, against agreed runner contract):** implement map-only without BuildKit build/push, image-only unchanged, and combined output. Persist the complete ready outcome for replay; prove the reference model can execute in all three modes without embedding credentials in config data.
4. **Acceptance and docs (after 2–3):** document the wire, file, image and DB contracts. Exercise real Pods in all three modes, compare map contents to persisted data, check read-only mounts and results, adaptive-wave reuse and clean teardown. Retain the existing image-only and replication acceptance.

## Verification gates

`make test-fast` for every slice. Negative tests cover invalid payloads/digests, neither output, stale attempts, template collisions and mismatched existing resources. Deployment-affecting changes require authorized smoke using explicit `KUBECONFIG`, `CBSE_EXPECTED_CONTEXT=<test-cluster-context>`, immutable digests and harness-owned namespaces; validate both manifest and Helm RBAC. No cluster or registry mutations without coordinator authorization. Unavailable mandatory verification is `verification-blocked`, not success.

## Completion and handoff

State: **incomplete — design review**. Mode ownership, image source and the mounted Python execution model are settled. Before dispatch, settle the recipe encoding/default, exact filenames and mount path, schema rollout and payload budget, then publish self-contained slice acceptance criteria. Use dedicated Orca child branches, Qwen implementation, independent exact-HEAD GLM high review, task/dispatch trailers and recorded test receipts before landing. Merge to `main` and pushing `origin/main` remain separate decisions.
