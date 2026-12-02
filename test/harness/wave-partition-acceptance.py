#!/usr/bin/env python3
# Copyright 2025-2026 Daniel Seufferth
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

"""Cluster-free wave-partition acceptance for the deterministic replication
stream contract (slice D5.4).

This helper runs without a cluster, registry, or database. It invokes the
actual D3 runner-base ``cbse_random`` facade (imported through the
repository's fixed PYTHONPATH, never a copied fixture) and proves:

1. one wave and equivalent partitions assign byte-identical normalized
   (replication index, effective seed) sequences - the partitioning is
   transparent to stream assignment;
2. a same-index retry reconstruction from identical coordinates reproduces
   the identical stream descriptor;
3. the reference PPS normalization semantics hold over synthetic same-index
   attempts built from the facade's real payloads: the lowest-id attempt is
   canonical, an identical later payload is excluded from the sample without
   a conflict, a differing later payload is rejected from the sample with a
   credential-free diagnostic naming the replication index and both attempt
   ids, evaluation continues with the first payload, and no stored row is
   modified;
4. missing or malformed coordinates fail closed (StreamContractError, no
   hostname/time/default fallback), including the offset+completion-index
   addition overflow.

The published FEATURE.md section 7.5 golden vectors anchor the derivation
byte-exactness. Exit code 0 means every section passed; any failure exits
non-zero naming the failed case.
"""

from __future__ import annotations

import json
import sys

import cbse_random
from cbse_random import DERIVATION_ID, StreamContractError, derive_stream

#: The fixed scientific coordinates for this acceptance (public fixture
#: values; the root seed is the canonical experiment root seed).
ROOT_SEED = 123456789
SCENARIO_SEED = 1001

#: The 24-byte-payload golden vectors for (ROOT_SEED, SCENARIO_SEED, index)
#: from the normative specification (FEATURE.md section 7.5).
GOLDEN = {
    0: 1087958744799771484,
    1: 7762809590106769675,
    37: 9222561881609104404,
}
#: The MaxInt64-boundary golden vector (FEATURE.md section 7.5).
MAX_COORDINATE = 9223372036854775807
BOUNDARY_GOLDEN_SEED = 7357627685591214610


def _coordinates(offset: int, completion: int) -> dict:
    return {
        "CBSE_ROOT_SEED": str(ROOT_SEED),
        "CBSE_SCENARIO_SEED": str(SCENARIO_SEED),
        "CBSE_REPLICATION_OFFSET": str(offset),
        "CBSE_COMPLETION_INDEX": str(completion),
    }


def _sequence(entries) -> str:
    """The normalized (replication index, effective seed) sequence as a
    canonical JSON byte string, the form compared for byte identity."""
    return json.dumps(
        sorted((index, seed) for index, seed in entries), separators=(",", ":")
    )


def check_wave_partition_identity() -> None:
    # One wave: offset 0, completion indices 0..69.
    one_wave = []
    for completion in range(70):
        stream = derive_stream(_coordinates(0, completion))
        one_wave.append((stream.replication_index, stream.effective_seed))
    # Partitioned: offset 0, indices 0..29; then offset 30, indices 0..39.
    partitioned = []
    for completion in range(30):
        stream = derive_stream(_coordinates(0, completion))
        partitioned.append((stream.replication_index, stream.effective_seed))
    for completion in range(40):
        stream = derive_stream(_coordinates(30, completion))
        partitioned.append((stream.replication_index, stream.effective_seed))

    for stream_entries, label in ((one_wave, "one-wave"), (partitioned, "partitioned")):
        indices = [index for index, _ in stream_entries]
        if indices != list(range(70)):
            raise AssertionError(
                f"{label} normalized sequence must cover exactly indices 0..69, "
                f"got {indices[:5]}...{indices[-3:]}"
            )
    if _sequence(one_wave) != _sequence(partitioned):
        raise AssertionError(
            "one-wave and partitioned normalized "
            "(replication_index, effective_seed) sequences are not byte-identical"
        )
    # Golden-vector anchors: the derivation is byte-exact against the
    # published vectors for the coordinates this acceptance uses.
    by_index = dict(one_wave)
    for index, expected in GOLDEN.items():
        actual = by_index[index]
        if actual != expected:
            raise AssertionError(
                f"golden vector violated at index {index}: "
                f"effective_seed {actual} != {expected}"
            )
    print(
        "PASS wave-partition identity: one-wave (offset 0, indices 0..69) and "
        "partitioned (offset 0, indices 0..29; offset 30, indices 0..39) "
        "normalized sequences are byte-identical; golden vectors hold"
    )


def check_same_index_retry_identity() -> None:
    # Same-index retry reconstruction: identical coordinates must derive the
    # identical stream descriptor, from independent environ mappings.
    first = derive_stream(_coordinates(5, 3))
    second = derive_stream(_coordinates(5, 3))
    third = derive_stream(dict(_coordinates(5, 3)))
    for other in (second, third):
        if (first.root_seed, first.scenario_seed, first.replication_index,
            first.effective_seed, first.seed_derivation) != (
            other.root_seed, other.scenario_seed, other.replication_index,
            other.effective_seed, other.seed_derivation,
        ):
            raise AssertionError(
                "same-index retry reconstruction did not reproduce the "
                "identical stream descriptor"
            )
    if first.replication_index != 8:
        raise AssertionError(
            f"replication_index must be offset+completion = 8, got {first.replication_index}"
        )
    if first.seed_derivation != DERIVATION_ID or DERIVATION_ID != "cbse-sha256-u63-v1":
        raise AssertionError(
            f"seed_derivation must be cbse-sha256-u63-v1, got {first.seed_derivation}"
        )
    # The retry's seed equals the original single-wave derivation for the
    # same global index 8.
    original = derive_stream(_coordinates(0, 8))
    if first.effective_seed != original.effective_seed:
        raise AssertionError(
            "same-index retry seed differs from the single-wave seed for the "
            "same global index"
        )
    print(
        "PASS same-index retry identity: identical coordinates reproduce the "
        "identical stream descriptor (replication_index 8) from independent "
        "environ mappings"
    )


def _payload(effective_seed: int, index: int, mean_wait_time: str) -> str:
    """A synthetic scientific/provenance payload in the reference result
    record's field set, rendered as canonical JSON."""
    record = {
        "parameterset_id": 5,
        "arrival_rate": 4,
        "service_rate": 8,
        "run_duration": 100,
        "root_seed": ROOT_SEED,
        "scenario_seed": SCENARIO_SEED,
        "replication_index": index,
        "effective_seed": effective_seed,
        "seed_derivation": DERIVATION_ID,
        "rng_algorithm": "python-random-mt19937",
        "completed_customers": 42,
        "mean_wait_time": mean_wait_time,
    }
    return json.dumps(record, sort_keys=True, separators=(",", ":"))


def _normalize_attempts(attempts: list) -> tuple:
    """Apply the reference PPS logical-observation normalization rules to a
    synthetic attempt list (the D4 contract): group by replication index;
    the lowest-id attempt is canonical; a later identical complete payload
    is a harmless duplicate excluded from the sample; a later differing
    payload is rejected from the sample and reported as a credential-free
    conflict naming the replication index and both attempt ids; exactly one
    canonical observation per index is returned in ascending index order.
    The input list is never modified (pure selection).
    """
    groups: dict[int, dict] = {}
    conflicts = []
    for attempt in attempts:
        group = groups.get(attempt["replication_index"])
        if group is None:
            groups[attempt["replication_index"]] = {
                "canonical": attempt,
                "key": attempt["payload"],
            }
            continue
        if attempt["id"] < group["canonical"]["id"]:
            if attempt["payload"] == group["key"]:
                group["canonical"] = attempt
                continue
            conflicts.append(
                {
                    "replication_index": attempt["replication_index"],
                    "canonical_id": attempt["id"],
                    "rejected_id": group["canonical"]["id"],
                }
            )
            group["canonical"] = attempt
            group["key"] = attempt["payload"]
            continue
        if attempt["payload"] != group["key"]:
            conflicts.append(
                {
                    "replication_index": attempt["replication_index"],
                    "canonical_id": group["canonical"]["id"],
                    "rejected_id": attempt["id"],
                }
            )
    canonical = [
        groups[index]["canonical"] for index in sorted(groups)
    ]
    return canonical, conflicts


def _conflict_warning(conflict: dict) -> str:
    """The credential-free diagnostic the reference PPS emits for a rejected
    differing later attempt."""
    return (
        "attempt conflict: "
        f"replication_index={conflict['replication_index']} "
        f"canonical_attempt_id={conflict['canonical_id']} "
        f"rejected_attempt_id={conflict['rejected_id']}"
    )


def check_pps_normalization_semantics() -> None:
    stream = derive_stream(_coordinates(0, 8))
    payload = _payload(stream.effective_seed, 8, "1.25")
    differing_payload = _payload(stream.effective_seed, 8, "2.75")
    # Three stored same-index attempts: the first (id 10) is canonical; id 11
    # carries the identical payload (harmless duplicate); id 12 carries a
    # differing scientific payload (must be rejected).
    attempts = [
        {"id": 10, "replication_index": 8, "payload": payload},
        {"id": 11, "replication_index": 8, "payload": payload},
        {"id": 12, "replication_index": 8, "payload": differing_payload},
    ]
    stored_snapshot = json.dumps(attempts, sort_keys=True)

    canonical, conflicts = _normalize_attempts(attempts)
    if [row["id"] for row in canonical] != [10]:
        raise AssertionError(
            "the lowest-id same-index attempt must be the canonical "
            f"observation, got ids {[row['id'] for row in canonical]}"
        )
    if canonical[0]["payload"] != payload:
        raise AssertionError(
            "evaluation must continue with the first (canonical) payload"
        )
    if len(conflicts) != 1:
        raise AssertionError(
            f"exactly one differing later attempt must be rejected, got "
            f"{len(conflicts)} conflicts"
        )
    conflict = conflicts[0]
    if (conflict["replication_index"], conflict["canonical_id"],
            conflict["rejected_id"]) != (8, 10, 12):
        raise AssertionError(
            "conflict must name replication_index 8 with canonical id 10 and "
            f"rejected id 12, got {conflict}"
        )
    warning = _conflict_warning(conflict)
    if "attempt conflict: replication_index=8 canonical_attempt_id=10 " \
            "rejected_attempt_id=12" not in warning:
        raise AssertionError(
            f"the diagnostic is not the credential-free structured form: {warning}"
        )
    # The identical later attempt (id 11) produced no conflict: it is
    # excluded from the sample as a harmless duplicate.
    if any(conflict["rejected_id"] == 11 for conflict in conflicts):
        raise AssertionError(
            "an identical later payload must be excluded without a conflict"
        )
    # No stored row was modified by the normalization (pure selection).
    if json.dumps(attempts, sort_keys=True) != stored_snapshot:
        raise AssertionError("the normalization modified a stored attempt row")
    # Arrival order does not change the selection: shuffled input keeps the
    # lowest-id canonical.
    shuffled = [attempts[2], attempts[0], attempts[1]]
    canonical_shuffled, conflicts_shuffled = _normalize_attempts(shuffled)
    if [row["id"] for row in canonical_shuffled] != [10] or len(conflicts_shuffled) != 1:
        raise AssertionError(
            "the canonical selection must not depend on arrival order"
        )
    print(
        "PASS PPS normalization semantics: lowest-id same-index attempt kept "
        "canonical, identical later payload excluded without conflict, "
        "differing later payload rejected with a credential-free diagnostic, "
        "sample continues with the first payload, no stored row modified, "
        "selection independent of arrival order"
    )


def _expect_contract_error(environ: dict, case: str) -> None:
    try:
        derive_stream(environ)
    except StreamContractError as exc:
        print(f"PASS fail-closed {case}: {exc}")
        return
    raise AssertionError(f"missing/malformed coordinate must fail closed: {case}")


def check_fail_closed() -> None:
    base = _coordinates(0, 0)
    for name in (
        "CBSE_ROOT_SEED",
        "CBSE_SCENARIO_SEED",
        "CBSE_REPLICATION_OFFSET",
        "CBSE_COMPLETION_INDEX",
    ):
        missing = dict(base)
        del missing[name]
        _expect_contract_error(missing, f"missing {name}")
    malformed = {
        "empty string": "",
        "sign-prefixed": "-1",
        "plus-prefixed": "+1",
        "leading zero": "01",
        "fractional": "1.0",
        "left whitespace": " 1",
        "right whitespace": "1 ",
        "hexadecimal": "0x1",
        "overflow MaxInt64": str(MAX_COORDINATE + 1),
        "embedded underscore": "1_0",
    }
    for label, value in malformed.items():
        bad = dict(base)
        bad["CBSE_ROOT_SEED"] = value
        _expect_contract_error(bad, f"malformed root seed ({label})")
    # The addition overflow: offset + completion beyond MaxInt64 fails closed.
    overflow = dict(base)
    overflow["CBSE_REPLICATION_OFFSET"] = str(MAX_COORDINATE)
    overflow["CBSE_COMPLETION_INDEX"] = "1"
    _expect_contract_error(overflow, "offset+completion addition overflow")
    # The boundary value itself is accepted and byte-exact against the
    # published golden vector.
    boundary = {
        "CBSE_ROOT_SEED": str(MAX_COORDINATE),
        "CBSE_SCENARIO_SEED": str(MAX_COORDINATE),
        "CBSE_REPLICATION_OFFSET": str(MAX_COORDINATE),
        "CBSE_COMPLETION_INDEX": "0",
    }
    stream = derive_stream(boundary)
    if stream.effective_seed != BOUNDARY_GOLDEN_SEED:
        raise AssertionError(
            f"boundary golden vector violated: effective_seed "
            f"{stream.effective_seed} != {BOUNDARY_GOLDEN_SEED}"
        )
    print(
        f"PASS boundary coordinate: MaxInt64 root/scenario/offset derives "
        f"the published golden seed {BOUNDARY_GOLDEN_SEED}"
    )
    print("PASS fail-closed: every missing or malformed coordinate raises")


def main() -> int:
    print(
        "wave-partition acceptance: cbse_random module "
        f"{cbse_random.__file__} (derivation {DERIVATION_ID})"
    )
    check_wave_partition_identity()
    check_same_index_retry_identity()
    check_pps_normalization_semantics()
    check_fail_closed()
    print("Wave-partition acceptance passed.")
    return 0


if __name__ == "__main__":
    sys.exit(main())
