# Implementation handoff — Deterministic replication streams

This is the durable routing ledger for [FEATURE.md](FEATURE.md). Slice states use
`complete`, `incomplete`, or `verification-blocked`. Specifications are
normative and read-only to implementation/review workers.

## Current state

**Package status:** complete on feature branch under Orca Run
`run_d673b64c601e`. W1 D1/D3, W2 D2, W3 D4, W4 D5, and W5 D6 are
independently approved, landed, and verified. Merge to `main` remains separately
gated.

| Slice | Wave | Dependencies | State | Landing / evidence | Next owner |
|---|---:|---|---|---|---|
| D1 — root-seed API and scenario-seed contract | W1 | none | **complete** | landed `6c443d9` + `244e80d`; implementation/fix/review receipts below | none; unblocks D2 |
| D3 — runner-base derivation Facade | W1 | none | **complete** | landed `7582ff0`; implementation/review receipts below | none; unblocks D4 after D2 |
| D2 — Scenario Manager replication coordinates | W2 | D1 | **complete** | landed `ccdb72a`; implementation/review receipts below | none; unblocks D4 |
| D4 — reference runner, append-only attempts, and PPS normalization | W3 | D2, D3 | **complete** | landed `8ac9005` + `05d4fa5`; implementation/fix/review receipts below | none; unblocks D5 |
| D5 — dual-installer reproducibility acceptance | W4 | D4 | **complete** | landed `177205c` + `c3f42d7` + `ecaa7c4` + `a1a6f02`; CI portability follow-up `0a9e9c5`; three-round GLM review receipts below | none; unblocks D6 |
| D6 — reproducibility documentation | W5 | D5 | **complete** | landed `1a01667` + `6858947`; two-round GLM review receipts below | none; feature settlement complete |

## W1 evidence

### D1 — complete

- Implementation Task/Dispatch: `task_e2051083e1c7` / `ctx_164f81c35768`.
- Original implementation commit: `bd54f85fc40a8be6c348d60a9cd841f63d25de27`
  with the required orchestration trailer; runtime
  `<provider>/qwen3.8-27b-nvfp4 thinking=off`.
- Manager transition ruling: `msg_a5e124c5ecc0` permits only the temporary
  W1/W2 `scenario_id + hostname` effective seed; D4 must remove it.
- Implementation verification: `make test-fast`, generated/chart CRD parity,
  and manifest smoke `20261130123307-5cb657` at 15/15 with Core DB seed
  assertions and clean teardown.
- First review Task/Dispatch: `task_1c3a0da19269` / `ctx_986c0cbf44a0` used
  `mistral/mistral-large-4 thinking=high` but self-authorized reviewer smoke
  before the coordinator replied. Its technically clean verdict was rejected
  for orchestration noncompliance and is retained as negative reviewer-trial
  evidence.
- Compliant rereview Task/Dispatch: `task_94a8e9e6d81e` /
  `ctx_29af52fcea42`; runtime `mistral/mistral-large-4 thinking=high`; verdict
  **REQUEST_CHANGES**. It found nine failing DB-backed persistence cases caused
  by raw helpers omitting `scenario_seed`, plus missing direct
  `ErrRootSeedMismatch` coverage. Smoke was correctly denied for that round.
- Fix Task/Dispatch: `task_8933844dc67d` / `ctx_c0284e7dc921`; corrected commit
  `6ec32575a0a3a7dba376db4ccea1e0a363337510` with required trailer. All 15
  DB-backed persistence tests and `make test-fast` passed.
- Final review Task/Dispatch: `task_aa8e21ffde5c` / `ctx_91511e6795e9`;
  `mistral/mistral-large-4 thinking=high`, **APPROVE**, no new findings. It
  independently ran 48 DB-backed cases, all local/fast gates, and exact-HEAD
  smoke `20261130143241-1a9269` at 15/15 with Core DB seed assertions and clean
  teardown under explicit gate receipt `msg_bc1200b43d5f`.
- Feature-branch landing: original implementation `6c443d9`, fixes `244e80d`;
  landed-tree `make test-fast` passed.
- Reports are local ignored evidence under `artifacts/orchestration/`:
  implementation report, noncompliant first review, compliant request-changes
  rereview, and corrected-HEAD approval report.

### D3 — complete

- Implementation Task/Dispatch: `task_91dea4398e96` / `ctx_6ff6b23215c9`.
- Implementation commit: `597a7f25dd666e44f476ead1b6e9b0ea340178d7`
  with the required orchestration trailer.
- Implementation runtime: `<provider>/qwen3.8-27b-nvfp4 thinking=off`.
- Implementation verification: 38 direct tests, `make test-fast`, pinned-source
  image build/non-root import, and manifest smoke `d3-smoke-261130` at 15/15
  with clean teardown.
- Independent review Task/Dispatch: `task_af7aece2d363` /
  `ctx_36e040c415e3`.
- Review runtime/verdict: `mistral/mistral-large-4 thinking=high`, **APPROVE**,
  zero correctness findings.
- Exact-HEAD review verification: direct/targeted tests, no-cache image build,
  non-root import, `make test-fast`, and manifest smoke
  `d3-review-261130-r3` at 15/15 with clean teardown.
- Reviewed runner-base digest:
  `sha256:6de1bbfe664935bead4ac3dd739a23ad7a720cc5aa3192894fbd8130e9b589b4`.
- Feature-branch landing: `7582ff0dd69df87ba1ebea3484c337f0ef47cda6`;
  landed-tree `make test-fast` passed.
- Reports: `artifacts/orchestration/d3-runner-base-report.md` and
  `artifacts/orchestration/d3-mistral-review.md` (local ignored evidence).

## W2 evidence

### D2 — complete

- Implementation Task/Dispatch: `task_1d49ad95b408` /
  `ctx_a8f8694197b0`.
- Implementation commit: `7dc85ceac7ae21321017d53a0dd92314df9bbc6a`
  with the required orchestration trailer; runtime
  `<provider>/qwen3.8-27b-nvfp4 thinking=off`.
- Scope: eleven files confined to the Operator Job-template policy and Scenario
  Manager scheduler, runner-start, effective-Job, and Job-adapter packages.
  The four runtime-coordinate names are reserved for all regular/init container
  kinds, and persisted root/scenario seeds plus cumulative offset now reach the
  runner Job as the stable four-variable contract. No persistence/API, D3,
  runner, Result DB, PPS, harness, chart, or documentation path changed.
- Implementation verification: targeted package tests, race tests for all five
  changed packages, affected full-module suites, and `make test-fast` passed.
  Manifest smoke runs `20261201085941-5dcc4d` and
  `20261201090926-9e402c` passed 15/15 with immutable exact-HEAD images and
  clean teardown under gate receipt `msg_b71328061cc7`. Retained live evidence
  proved Indexed Jobs, global `backoffLimit: 4`, exact four-variable order,
  explicit initial offset `0`, and cumulative offsets `0/1/3`.
- Independent review Task/Dispatch: `task_937265c0ba1c` /
  `ctx_e793a3e80c5d`; runtime `mistral/mistral-large-4 thinking=high`; verdict
  **APPROVE** for exact implementation HEAD.
- Reviewer verification: all local/race/fast gates passed. Under explicit gate
  receipt `msg_5b2a8dfe6920`, fresh exact-HEAD immutable images passed manifest
  smoke `20261201111822-f7cf55` at 15/15. Retained run
  `20261201112908-96af40` directly inspected all live Job specs and confirmed
  exactly the four CBSE variables, literal persisted values, cumulative
  offsets `0/1/3`, only the completion index using the exact `v1` annotation
  field projection, no Secret exposure, and clean teardown.
- Non-blocking review notes: an unexplained non-reserved
  `JOB_COMPLETION_INDEX` appeared only in implementation-smoke Pod descriptions,
  not exact-HEAD Job specs or repository code; it was classified as a
  low-severity cluster-side evidence inconsistency. The direct projection field
  copy lacks an isolated unit test but is covered compositionally end to end.
- Feature-branch landing: `ccdb72a816946910432d4c2bb3e6ea51501ef183`;
  landed-tree `make test-fast` passed.
- Reports: `artifacts/orchestration/d2-scenario-manager-replication-coordinates-report.md`
  and `artifacts/orchestration/d2-mistral-review.md` (local ignored evidence).

## W3 evidence

### D4 — complete

- Implementation Task/Dispatch: `task_b882bffe4374` /
  `ctx_0d3ccc2bed39`; runtime
  `<provider>/qwen3.8-27b-nvfp4 thinking=off`.
- Original implementation commit:
  `be75048d5c870e9b6777b48a611b62ea94e0a2a7` with the required trailer.
  The generated runner now consumes the D3 Facade, persists the six provenance
  fields, appends physical Result DB attempt rows, and PPS normalizes cumulative
  attempts to lowest-`id` logical observations before unchanged KPI extraction.
  The narrow `internal/messaging/` call-site wiring was independently ruled
  necessary to compose Result DB attempts, normalization, extraction, and the
  existing evaluation path without changing wire/API policy.
- Implementation verification: 45 generated-runner tests using the real D3
  module, generator/conformance tests, PPS Result DB/evaluation/messaging
  tests, affected race suites, generated-image UID-1000/golden-vector proof,
  live append-only PostgreSQL proof, and `make test-fast` passed. Under gate
  `msg_c913c3cb703c`, smoke `d4-smoke-261202` passed 15/15; retained run
  `d4-retained-261202` proved exact Result table/provenance shape, per-index
  coverage, cumulative cross-wave PPS counts `40/20/40/19`, and clean teardown.
- First independent review Task/Dispatch: `task_d510017c802c` /
  `ctx_5908a92043a5`; `mistral/mistral-large-4 thinking=high`; exact-HEAD
  **APPROVE**. Under gate `msg_1764ce37c012`, reviewer smoke
  `d4r-smoke-261208` passed 15/15 and retained run `d4r-ret-261208` reproduced
  the Result DB/PPS evidence with clean teardown.
- Coordinator correction: the first review classified spelling-sensitive JSON
  number comparison as non-blocking, but the normative PostgreSQL JSONB
  equality contract requires `1`, `1.0`, and `1e0` to compare equal. D4 was not
  landed until this mismatch was corrected.
- Fix Task/Dispatch: `task_0b9d5edf53c8` / `ctx_f3cc7e2c6acf`; commit
  `0df39ed544ae84e954dd6cf8dbf1afda97e33171` with required trailer. The exact
  decoded comparator is precision-safe for decimal/exponent numbers, negative
  zero, nested objects/arrays, duplicate keys, and trailing-token rejection.
  Targeted/race/full PPS tests, a live PostgreSQL semantic cross-check, and
  `make test-fast` passed. Under gate `msg_c5b8cd8c7113`, corrected smoke
  `d4fix-smoke-261202` passed 15/15 with clean teardown.
- Corrected-HEAD review Task/Dispatch: `task_87c7baf46791` /
  `ctx_32e5b0690ca3`; `mistral/mistral-large-4 thinking=high`; **APPROVE** with
  no blocking findings. Under gate `msg_5276518f92db`, exact corrected-HEAD
  smoke `d4fixr-smoke-261202` passed 15/15 with fresh immutable images and
  clean teardown.
- Feature-branch landing: original implementation `8ac9005`, JSONB correction
  `05d4fa5`; landed-tree `make test-fast` passed.
- Reports are local ignored evidence under `artifacts/orchestration/`:
  `d4-reference-runner-pps-report.md`, `d4-mistral-review.md`, and
  `d4-corrected-mistral-review.md`.

## W4 evidence

### D5 — complete

- Implementation Task/Dispatch: `task_016c17e311b0` /
  `ctx_7d9ceef63626`; runtime
  `<provider>/qwen3.8-27b-nvfp4 thinking=off`.
- Original implementation commits:
  `1de92defcfb44def69baa095588cf3d01a1f0f26` and
  `8335240cda736b2d80d629c9a2b6977f420a1eb0`, both with the required trailer.
  D5 added independent Go derivation, exact live seed/provenance assertions,
  synthetic reference-PPS normalization acceptance, stable seed-manifest
  artifacts, strict comparison, and actual-D3 wave-partition acceptance while
  preserving the fifteen-spec suite.
- Initial implementation proof used one `26.12.11` digest set for manifest
  `d5-manifest-261203` and Helm `d5-helm-261203`; both passed 15/15 and the
  normalized seed manifests matched. The final test-code commit followed image
  publication, so this evidence was retained but not treated as exact-final-HEAD
  image provenance by review.
- First GLM review Task: `task_c56a4fed9fe2`. After local Pi provider routing
  was corrected to the OpenWebUI transport, its advertised 262K context, and
  the working upstream model alias while preserving exact runtime attestation,
  accepted Dispatch `ctx_6c3273c49e1f` returned **REQUEST_CHANGES**. It found a
  warm-image race where the helper returned after the local port-forward socket
  opened but before the remote EDS HTTP process listened. Two exact-HEAD
  manifest attempts reproduced the EOF failure; no probabilistic pass was
  accepted.
- Readiness fix Task/Dispatch: `task_ab09e09147a0` /
  `ctx_c08d28103a14`; commit
  `196e496fbd7a4de39bd5fb4592d7c6958e2e49e3`. The helper now waits on the
  read-only EDS state API with bounded probes and detects port-forward exit.
  Local/race/fast checks passed. Exact-head `26.12.13` proof passed manifest
  `d5fx-manifest-261203` and Helm `d5fx-helm-261204` at 15/15 with identical
  manifests and clean teardown; the first Helm attempt was cleaned after an
  explicitly bounded local-socket infrastructure failure.
- Second GLM review Task/Dispatch: `task_7b503b5dee96` /
  `ctx_b5fda5ab153a`; runtime
  `simaicloud1/zai-org/GLM-5.3-Flash thinking=high`; **REQUEST_CHANGES**. It
  found that the fail-fast branch consumed a one-shot exit channel and then
  cleanup attempted a second receive, deadlocking instead of writing the
  readiness artifact.
- Process-lifecycle fix Task/Dispatch: `task_4ebd18ae84d3` /
  `ctx_5a8be2502c2c`; commit
  `288ad105cd56fce36cc306c3db29da4f89bc3fa5`. A single `cmd.Wait` owner now
  publishes the result and closes a broadcast completion channel; all observers
  are non-consuming and cleanup is idempotent. Focused old-pattern reproduction,
  race tests, harness tests, and `make test-fast` passed. Exact-head `26.12.14`
  proof passed manifest `d5fx2-manifest-261205` and Helm
  `d5fx2-helm-261204` at 15/15 with identical manifests and clean teardown. An
  authorized manifest rerun followed a documented cluster port-forward stream
  drop; the new fail-fast artifact proved the correction without hanging.
- Third/final GLM review Task/Dispatch: `task_6d46ef0acc93` /
  `ctx_cae49feeca3b`; exact runtime
  `simaicloud1/zai-org/GLM-5.3-Flash thinking=high`; **APPROVE** with no
  blocking finding. Under gate `msg_290b142d77b2`, one fresh exact-HEAD
  `26.12.15` image set passed manifest `d5r3-manifest-261205` and Helm
  `d5r3-helm-261205` at 15/15; manifests were byte-identical, operational
  identities differed, and teardown left no e2e namespace, lock, or experiment.
  The private registry/repository names are intentionally omitted; the immutable
  component digests were:
  `exop@sha256:3a0051874b4c838d0447e7097d25d70e8583677ad3c6651548d9474025dd33a4`,
  `sm@sha256:d561498f4feb5ec6df1da8b3d36c560d0349b5de7056ef73f3394c8de11d3a22`,
  `eds-mock@sha256:2a8c2e30314337e7df5dc4c188715c140511ae369a95a2d879c6b853bee3f008`,
  `eds@sha256:3023c2f99666e26ff82bc284acb01720447590c3b82f130be1118d5965d8f782`,
  `translator@sha256:ca5430db8a012d5b7e6322b76b023959c7441505b1f5d7ba9bc189b92734e9ce`,
  `runner-base@sha256:8dbc69677d0f34dba0a25a587e21b80e6596062caae2314244964009f47de600`,
  `scenario-detail-database@sha256:3607d20234b39c269b0fef857be9439b6c0dde6ef71326c9d3460f88416e3c8a`,
  and `pps@sha256:66fd99d49c6b89a82bfdf64798c5f5a04865f16947410c8012f9cb50beef2537`.
- Registry bot-protection interruptions in implementation/review were handled
  only by explicit coordinator-approved cooldowns and single filtered retries;
  no insecure registry, TLS bypass, tag replacement, or retry loop was used.
- Feature-branch landing: implementation `177205c`, live-gate test fixes
  `c3f42d7`, remote-readiness fix `ecaa7c4`, and process-exit fix `a1a6f02`;
  landed-tree `make test-fast` passed.
- Post-review CI portability follow-up `0a9e9c5` changed only the two harness
  permission assertions to try GNU `stat -c` before BSD `stat -f`. The generated
  files were already mode `0600`; this corrected Ubuntu's interpretation of
  BSD-style `stat -f`. Harness self-tests and `make test-fast` passed locally,
  and GitHub `Verify` run `47111968912` passed. No runtime, scientific, API,
  image, or deployment contract changed.
- Reports are local ignored evidence under `artifacts/orchestration/`:
  implementation report, first/second/final GLM review reports, and manifest
  comparison receipts.

## W5 evidence

### D6 — complete

- Implementation Task/Dispatch: `task_e8b42df9dde4` /
  `ctx_c970701d5f4e`; exact runtime
  `<provider>/qwen3.8-27b-nvfp4 thinking=off`.
- Original implementation commit:
  `3f6feca0e5c0e16d9d66d481593f968f089c9f52` with the required trailer. It
  created canonical `docs/REPRODUCIBILITY.md` and updated the root, Operator,
  EDS, Translator, PPS, component-design, Helm, and bounded wiki documentation.
  The 19-file diff was documentation-only. Link, anchor, YAML/JSON, source-name,
  concept, and hygiene checks passed; `make test-fast` passed twice; no smoke
  was required or run.
- First independent review Task/Dispatch: `task_bffd17a50a69` /
  `ctx_1d16710acfdb`; exact runtime
  `simaicloud1/zai-org/GLM-5.3-Flash thinking=high`; **REQUEST_CHANGES**. All
  deterministic-stream content passed, but the reviewer found a blocking
  contradiction in the D6-changed `docs/COMPONENT_DESIGN_GOALS.md`: old prose
  still claimed that PPS was not provisioned or called and that no transition
  to `Finished` existed, contradicting landed Operator/SM/PPS behavior and the
  new ownership matrix in the same file.
- Fix Task/Dispatch: `task_27db67b54021` / `ctx_423520d34fe2`; commit
  `8ec856ce4a50e0cb5230a3901ded855037f5da52` with the required trailer. The
  correction was confined to `docs/COMPONENT_DESIGN_GOALS.md` and documented
  the exact provisioned PPS, JetStream request/verdict, guarded lifecycle, and
  cleanup contracts. Source validation, 22 links/anchors, hygiene,
  `git diff --check`, and `make test-fast` passed; no smoke was run.
- Corrected-HEAD review Task/Dispatch: `task_f67b4bd0742b` /
  `ctx_1614bf0c9a1d`; exact runtime
  `simaicloud1/zai-org/GLM-5.3-Flash thinking=high`; **APPROVE**, no blocking
  findings. It independently validated every corrected PPS identity, subject,
  payload, Secret mount, durable consumer, transition, retry, and cleanup claim;
  reran full D6 acceptance and `make test-fast`; and left unrelated pre-existing
  wiki anchor observations non-blocking and out of scope.
- Feature-branch landing: original documentation `1a01667`, corrected lifecycle
  documentation `6858947`; landed-tree `make test-fast` passed.
- Reports are local ignored evidence under `artifacts/orchestration/`:
  `d6-reproducibility-documentation-report.md`, `d6-glm-review.md`, and
  `d6-corrected-glm-review.md`.

## Reviewer transition after W3

The user retired `mistral/mistral-large-4 thinking=high` as the default review
lane after the D1–D4 trial. The trial assessment is recorded in
[`MISTRAL_REVIEWER_EVALUATION.md`](MISTRAL_REVIEWER_EVALUATION.md). Historical
Mistral verdicts remain evidence; they are not rewritten.

Starting with D5, independent review uses
`simaicloud1/zai-org/GLM-5.3-Flash thinking=high`. Every review task must attest
that exact runtime before proceeding. The same exact-HEAD, fresh-shell,
serialized smoke-gate, hygiene, and review-only rules continue unchanged.

## Pinned contracts

1. Required immutable `spec.randomness.rootSeed`, range `0..MaxInt64`, no
   generated mode; SM snapshots it once in `project.root_seed` and verifies the
   same value on idempotent registration/intake.
2. `seed_policy`/`seed_policy_id` are retired and renamed to required
   `scenario_seed`/`scenario_seed_id` in the same EDS entry/recipe workflow. EDS
   publishes the resolved seed explicitly and SM persists it in
   `scenario_status.scenario_seed`; SM does not generate a missing scenario
   seed. Reuse remains the explicit common-random-number mechanism.
3. Global replication index is cumulative completed count before the wave plus
   Kubernetes completion index.
4. SM injects `CBSE_ROOT_SEED`, `CBSE_SCENARIO_SEED`, and
   `CBSE_REPLICATION_OFFSET` into the effective Job template; it injects
   `CBSE_COMPLETION_INDEX` there as a Downward API field projection. The initial
   offset is explicitly zero.
5. Base-image derivation is approved as `cbse-sha256-u63-v1`: SHA-256 over the
   exact 24-byte `uint64be(root) || uint64be(scenario) || uint64be(index)`
   payload, with the first eight digest bytes masked to U63; literal golden
   vectors are in FEATURE.md.
6. Result identity is scenario table plus global replication index.
7. Runners append every execution attempt. The reference PPS groups by
   replication index, keeps the lowest-`id` row as canonical, excludes equal
   later payloads, and rejects/reports differing later scientific/provenance
   payloads from the sample without modifying rows or replacing the first.
8. Legacy result tables missing the required replication-index/provenance shape
   are rejected, not migrated by runner Pods.
9. PPS evaluates all available results across all completed waves, ordered by
   global `replication_index`; it never evaluates only the latest Job's rows.
10. This pre-release schema break has no migration/backfill path: old SM/Core
    DB installations are destroyed and recreated.
11. Final proof uses one immutable image set through manifest and Helm smoke and
    compares normalized seed manifests across different experiment recreations.

## Planned orchestration DAG

```text
W1: D1 ─────┐
             ├─> W2: D2 ──┐
W1: D3 ────────────────────┴─> W3: D4 -> W4: D5 -> W5: D6
```

D1 and D3 have disjoint targets and may dispatch together. D1–D4 received
independent `mistral/mistral-large-4 thinking=high` reviews. D5 onward receives
an independent `simaicloud1/zai-org/GLM-5.3-Flash thinking=high` review on its
exact HEAD before feature-branch landing. Review fixes return to the same
worktree and receive a new review round. Three review rounds on one slice is
the escalation limit.

## Branch and landing policy

- Feature branch: `D4NS3U/experiment-replicatability`.
- Implementation workers use dedicated Orca child worktrees.
- Approved slice branches land only on the feature branch.
- API/CRD and `devlog/**` are protected paths; merge gates require the explicit
  approval captured for this package.
- No merge to local `main` without a separate explicit user instruction.
- No push to `origin/main` without another separate instruction.

## Test policy summary

| Slice | Fast | Manifest smoke | Helm smoke | Special evidence |
|---|---|---|---|---|
| D1 | required | required | no | CRD/chart byte identity |
| D2 | required | required | no | exact Job runtime variables |
| D3 | required | required | no | base image digest + golden vectors |
| D4 | required | required | no | provenance + append-only attempts + PPS normalization |
| D5 | required | required | required | same-image cross-run seed-manifest equality |
| D6 | required | no | no | links/content/hygiene |

All cluster commands require explicit `KUBECONFIG` and
`CBSE_EXPECTED_CONTEXT=<test-cluster-context>`. A required unavailable cluster gate is
`verification-blocked`.

## Resume procedure

1. Confirm branch `D4NS3U/experiment-replicatability` is clean and synchronized
   with its remote.
2. Treat the feature package as complete; do not reopen a slice without a new
   user ruling and a new reviewed specification amendment.
3. Preserve Orca Run `run_d673b64c601e` and the local ignored reports as the
   implementation/review evidence record.
4. Do not merge to local `main` until the user gives separate explicit approval.
5. After a local merge, do not push `origin/main` until another separate explicit
   approval.

## Manager-only final settlement

Completed after D6 approval:

- `FEATURE.md` marks the package complete and the old hostname-derived behavior
  historical;
- `THESIS_EXPLANATION.md` names the landed modules, result-table/PPS behavior,
  dual-installer evidence, canonical guide, and CI portability follow-up;
- this ledger records D1–D6 implementation, reviews, fixes, landings, smoke IDs,
  and comparison evidence;
- `devlog/changes/README.md` records feature-branch completion.

Final landed-tree `make test-fast` passed. No additional cluster smoke was
required: D5's approved dual-installer pair covers the final deployed code, and
the only later changes are the CI-only GNU/BSD permission assertion and
reviewed documentation. The feature remains intentionally unmerged.
