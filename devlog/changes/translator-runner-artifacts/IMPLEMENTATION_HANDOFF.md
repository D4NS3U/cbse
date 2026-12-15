# Implementation handoff — Translator runner artifacts

Durable routing ledger for [FEATURE.md](FEATURE.md). Slice states:
`complete`, `incomplete`, `verification-blocked`. The feature specification and
slices are normative and read-only to workers.

## Current state

**Package status:** in progress under Orca Run `run_ef1d66217fb7`. A1 is
implemented, verified, independently approved, and landed. A2 and A3 are
dispatchable in parallel; A4 waits for both.

| Slice | Dependencies | State | Landing / evidence |
|---|---|---|---|
| A1 — recipe mode and accepted translation outcome | none | **complete** | landed `1cc6553` + `65a8824`; receipts below |
| A2 — ConfigMap and Job | A1 | **incomplete** | ready for dispatch |
| A3 — Translator generation and replay | A1 | **incomplete** | ready for dispatch |
| A4 — acceptance and documentation | A2, A3 | **incomplete** | blocked on A2 and A3 |

## A1 — complete

- Implementation Task/Dispatch: `task_759d5bd360e4` / `ctx_44caf3089879`;
  runtime `ai.forge/qwen3.8-27b-nvfp4 thinking=off`.
- Implementation commit `662f13337e35bc301d739b860d95e9d54c38c3e8` with the
  required trailer: EDS recipe `artifact_mode` (API/UI/storage/publication,
  omitted = image, invalid refused), Detail DB recipe parity, SM strict intake,
  mode-matched ready workflow, attempt-guarded atomic
  `Scheduled -> StartingRunners` transition storing the effective digest and
  nullable `scenario_status.configmap JSONB`, reload projections, the
  1,048,576-byte serialized-envelope limit and the independent 524,288-byte
  decoded-data limit, and the Translator request-decoder coordination.
- Verification: `make test-fast`, SM/EDS/Translator race suites, and 50
  DB-backed persistence integration tests (boundary sizes, stale/duplicate
  ready, unsafe filenames, legacy decoding, fresh-schema creation, old-schema
  rejection without data mutation).
- Gated smoke r1 (`a1-artifact-manifest-r1`, Task/Dispatch `task_7212fd0ace88`
  / `ctx_833728f09b19`) failed 3/15: the Translator generator still rejected
  the two-field recipe locator. Fix Task/Dispatch `task_de5cbfec47d4` /
  `ctx_507a47275dd1`; commit `01a912461c68a15d5990f647b2bbc44c5a0cee4f`
  implements the full locator contract in `ValidateRecipe` (unknown fields,
  explicit null/non-string/unknown mode refused; omitted = image;
  configmap/both refused before lookup as permanent generator-input failures)
  with the r1 regression test through the real wire decode and generator.
- Registry interruption saga (documented for the operator): r2/r2-continuation
  and r3 aborted with `403 Forbidden` on `eds-mock` blob-HEAD pushes while
  exop/sm pushed fine; the same blob HEAD succeeded in manual `docker push`
  tests the next morning. r4 was stopped twice at the read-side prerequisite
  gate on HTML error pages tracking the tail of request bursts. Resolution:
  staged single-component publishes with 5-minute zero-registry cooldowns
  (coordinator-authorized, run `a1-artifact-manifest-r5`, Task/Dispatch
  `task_e1d0e39d140d` / `ctx_8083ef3b9d58`) published six components at
  `26.12.19` with zero 403/HTML responses; exop/sm were reused from r3's
  verified exact-HEAD digests; one `SKIP_BUILD=1` manifest smoke then passed
  **15/15, zero skips** with verified clean teardown at exact HEAD `01a9124`.
  Root cause remains operator-side (proxy/WAF rate behavior returning HTML
  instead of 429); the staged-pacing workaround is the sanctioned mitigation.
- Independent review Task/Dispatch: `task_d866bde5f4a9` / `ctx_9bb99aab75f3`;
  exact runtime `simaicloud1/zai-org/GLM-5.3-Flash thinking=high`; **APPROVE**
  with zero blocking findings. Line-by-line audit, fresh `make test-fast` and
  race suites, hygiene scan, and read-only re-verification of all eight r5
  digest references.
- Non-blocking review observations (carry into A4 documentation or later
  slices): configmap-only mode ignores rather than poisons an unexpected extra
  image digest (pin the intended reading in A4 docs); misleading test name
  `TestHandleConfigMapReadyMissingDataIsPoison` (assertion correct); EDS recipe
  parity check does not verify the `DEFAULT 'image'`/`CHECK` constraint;
  empty-value asymmetry between the two artifact-mode decoders; envelope limit
  measures the serialized payload excluding subject bytes (state in A4 docs);
  pre-existing integration flake `TestNextStaleUnpublishedTranslationClaimDiscovery`
  (clock skew, unrelated).
- Feature-branch landing: `1cc6553` + `65a8824`; landed-tree `make test-fast`
  passed.
- Reports are local ignored evidence under `artifacts/orchestration/` in the
  A1 child worktree: implementation report, validator-correction report,
  r1–r5 smoke reports, and `a1-glm-review.md`.

## Lane policy

- Implementation: `ai.forge/qwen3.8-27b-nvfp4` (thinking level recorded).
- Independent review: `simaicloud1/zai-org/GLM-5.3-Flash`, Pi thinking `high`,
  exact-HEAD, fresh-shell acceptance rerun, one verdict.
- Cluster/registry mutation only on explicit coordinator gates. The sanctioned
  registry mitigation is staged single-component publishes with 5-minute
  cooldowns plus `SKIP_BUILD=1` smoke on verified digest sets; stop at the
  first 403/HTML/ambiguity, no probabilistic retries.
- Three review rounds per slice is the escalation limit.

## Dispatch rules

- A2 and A3 may dispatch in parallel in separate child worktrees; both share
  the runner file contract in FEATURE.md (`/opt/cbse/config/main.py`,
  `scenario.json`, read-only mount, separate Result DB Secret) which is
  already settled.
- A4 dispatches only after both land.
- Every commit carries `[orchestration: task … dispatch …]` trailers; workers
  never edit `devlog/**`; no merge to local `main` and no push to
  `origin/main` without separate explicit user approval.
