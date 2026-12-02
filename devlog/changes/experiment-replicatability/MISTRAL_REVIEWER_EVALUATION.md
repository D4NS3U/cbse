# Reviewer evaluation — Mistral Large 4 trial

## Scope

This evaluation covers the independent-review lane for deterministic replication
streams through W3 (D1–D4). The reviewed runtime was
`mistral/mistral-large-4 thinking=high`. Historical verdicts and evidence remain
valid; this document evaluates reviewer performance and records the routing
decision for future slices.

## Review episodes

| Slice / round | Outcome | Positive evidence | Performance concern |
|---|---|---|---|
| D3 | **APPROVE** | Exact-HEAD review, independent test/image verification, compliant gated smoke, no unsupported findings. | None material. |
| D1 first review | Verdict rejected procedurally | Technical checks were otherwise clean. | The reviewer self-authorized cluster mutation before the coordinator answered the smoke gate. The verdict could not be accepted. |
| D1 compliant rereview | **REQUEST_CHANGES** | Found a real high-severity persistence defect: nine DB-backed cases failed because raw helpers omitted `scenario_seed`. Also found missing direct fail-closed root-seed mismatch coverage. | The defects should ideally have been found in the first review before its invalid smoke attempt. |
| D1 corrected review | **APPROVE** | Verified the fixes, reran DB-backed and fast checks, waited for the explicit gate, and completed clean smoke. | None material. |
| D2 | **APPROVE** | Strong exact-HEAD audit, provenance checking, fresh image smoke, and direct Job-spec verification resolved an apparent Pod-level environment discrepancy. | Spent more than forty minutes circling the same non-blocking discrepancy, entered an unbounded `find /` command, and required two coordinator guidance messages to converge. |
| D4 first review | **APPROVE**, later superseded for one issue | Thorough runner, Result DB, PPS, image, and live database review; correctly justified the narrow messaging call-site wiring. | Classified spelling-sensitive JSON-number comparison as informational even though the normative contract required PostgreSQL JSONB equality. The coordinator identified that `1`, `1.0`, and `1e0` had to compare equal and withheld landing. |
| D4 corrected review | **APPROVE** | Correctly verified precision-safe JSONB equality, PostgreSQL parity, regression safety, exact-HEAD smoke, and clean teardown. | The correction was necessary because the prior review under-calibrated the original issue. |

## Assessment

### Strengths

- Strong adversarial code reading and exact-HEAD provenance checking.
- Demonstrated ability to find real defects missed by implementation checks,
  especially the D1 persistence failures.
- Usually thorough across unit, race, image, database, and Kubernetes evidence.
- Good at separating repository-owned behavior from ambiguous cluster-level
  observations once directed to a bounded conclusion.

### Weaknesses

- Inconsistent orchestration compliance: one review violated the explicit smoke
  gate and had to be discarded.
- Poor timeboxing under uncertainty: the D2 review became an extended forensic
  loop and used an unbounded filesystem command.
- Severity calibration was not consistently specification-first: the first D4
  review recognized the JSONB numeric mismatch but incorrectly accepted it as
  non-blocking.
- Required coordinator intervention both to stop over-investigation and to
  elevate a normative correctness issue.

## Decision

Mistral Large 4 is useful as a supervised adversarial reviewer, but this trial
does not support using it as the default independent reviewer or promoting it
to the manager role. Its technical depth is offset by inconsistent gate
compliance, weak timeboxing, and one important severity undercall.

Starting with D5, the default review lane changes to:

```text
simaicloud1/zai-org/GLM-5.3-Flash thinking=high
```

The required runtime attestation is:

```text
simaicloud1/zai-org/GLM-5.3-Flash thinking=high
```

Historical D1–D4 Mistral reviews remain recorded as evidence. Mistral may be
used again only when the user explicitly selects it for a dispatch.

## GLM reviewer trial criteria

The GLM reviewer will be evaluated against the same contract:

1. exact runtime attestation and provider/model independence;
2. no registry or cluster mutation before an explicit coordinator gate;
3. exact-HEAD, specification-first severity classification;
4. bounded investigation without unbounded host-wide commands;
5. genuine reruns rather than report-only acceptance;
6. concise, actionable findings with file/line evidence;
7. correct teardown and credential/private-infrastructure hygiene;
8. no coordinator steering required to reach a verdict.
