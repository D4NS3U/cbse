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

"""Strict seed-manifest validation and comparison for the D5 dual-installer
reproducibility acceptance.

A seed manifest is the stable, schema-limited scientific artifact the smoke
suite writes at the terminal successful point
(``${CBSE_ARTIFACT_DIR}/seed-manifest.json``). It carries only non-secret
scientific data: the experiment root seed, the fixed derivation id, and one
entry per scenario (deterministic ordinal, priority, parameterset id,
scenario seed, and the sorted (replication index, effective seed)
assignments). It never carries run or cluster identity (no namespace,
experiment name/UID, row ids, Job/Pod names, timestamps, endpoints, image
repositories, or credentials), so two manifests from different runs compare
on scientific stream assignment alone.

Subcommands:

    validate <path>
        Strict schema/type/order/contiguity validation. Exits 0 and prints
        one credential-free receipt line when the manifest is valid; exits 2
        with a structural error description otherwise.

    compare <path-a> <path-b>
        Validates both manifests (exit 2 on any validation failure) and
        reports exit 0 only when their normalized scientific stream
        assignments are identical. Any difference in root seed, derivation
        id, scenario seed, ordinal, replication index, or effective seed
        exits 1 and prints only a credential-free structural diff.

Exit codes:
    0  valid (validate) / identical (compare)
    1  a meaningful scientific difference (compare)
    2  malformed, missing, or schema-violating input (both)
    3  usage error
"""

from __future__ import annotations

import json
import sys

#: The fixed derivation id the manifest must carry (FEATURE.md section 7.5).
REQUIRED_DERIVATION_ID = "cbse-sha256-u63-v1"

#: Upper bound of the signed 63-bit coordinate domain (MaxInt64).
MAX_COORDINATE = 9223372036854775807

TOP_LEVEL_KEYS = ("root_seed", "seed_derivation", "scenarios")
SCENARIO_KEYS = ("ordinal", "priority", "parameterset_id", "scenario_seed", "replications")
REPLICATION_KEYS = ("replication_index", "effective_seed")


class ManifestError(Exception):
    """A structural (schema/type/order/contiguity) manifest violation."""


def _reject_float(value: str) -> float:
    """parse_float hook: any non-integer JSON number is a schema violation."""
    raise ManifestError(f"expected an integer, got the non-integer number {value}")


def _reject_constant(name: str) -> float:
    """parse_constant hook: NaN/Infinity literals are not JSON values here."""
    raise ManifestError(f"the JSON literal {name} is not allowed")


def _load_strict(path: str) -> dict:
    """Load exactly one strict-JSON object document from path."""
    try:
        with open(path, "r", encoding="utf-8") as handle:
            text = handle.read()
    except OSError as exc:
        raise ManifestError(f"unreadable manifest: {path}") from exc

    def reject_duplicates(pairs):
        seen = set()
        for key, _ in pairs:
            if key in seen:
                raise ManifestError(f"duplicate JSON object key {key!r}")
            seen.add(key)
        return dict(pairs)

    try:
        document = json.loads(
            text,
            parse_int=int,
            parse_float=_reject_float,
            parse_constant=_reject_constant,
            object_pairs_hook=reject_duplicates,
        )
    except json.JSONDecodeError as exc:
        raise ManifestError(f"not a single valid JSON document: {exc}") from exc
    if not isinstance(document, dict):
        raise ManifestError(
            f"top level must be a JSON object, got {type(document).__name__}"
        )
    return document


def _is_int(value) -> bool:
    """True for JSON integers only (bool is excluded: bool is not an int here)."""
    return isinstance(value, int) and not isinstance(value, bool)


def _check_keys(object_: dict, keys, where: str) -> None:
    actual = set(object_.keys())
    expected = set(keys)
    if actual != expected:
        missing = sorted(expected - actual)
        unknown = sorted(actual - expected)
        detail = []
        if missing:
            detail.append(f"missing {missing}")
        if unknown:
            detail.append(f"unknown {unknown}")
        raise ManifestError(f"{where}: {'; '.join(detail)}")


def _check_int_field(object_: dict, key: str, where: str, minimum: int, maximum: int) -> int:
    value = object_[key]
    if not _is_int(value):
        raise ManifestError(
            f"{where}: {key} must be an integer, got {type(value).__name__}"
        )
    if value < minimum or value > maximum:
        raise ManifestError(
            f"{where}: {key}={value} is outside the required range {minimum}..{maximum}"
        )
    return value


def _validate_manifest(document: dict) -> None:
    """Apply the full schema/type/order/contiguity validation."""
    _check_keys(document, TOP_LEVEL_KEYS, "top level")
    _check_int_field(document, "root_seed", "top level", 0, MAX_COORDINATE)
    derivation = document["seed_derivation"]
    if not isinstance(derivation, str):
        raise ManifestError(
            f"top level: seed_derivation must be a string, got {type(derivation).__name__}"
        )
    if derivation != REQUIRED_DERIVATION_ID:
        raise ManifestError(
            f"top level: seed_derivation must be {REQUIRED_DERIVATION_ID!r}, got {derivation!r}"
        )
    scenarios = document["scenarios"]
    if not isinstance(scenarios, list):
        raise ManifestError(
            f"top level: scenarios must be an array, got {type(scenarios).__name__}"
        )
    for position, scenario in enumerate(scenarios):
        if not isinstance(scenario, dict):
            raise ManifestError(
                f"scenario ordinal {position}: must be an object, "
                f"got {type(scenario).__name__}"
            )
        where = f"scenario ordinal {position}"
        _check_keys(scenario, SCENARIO_KEYS, where)
        ordinal = _check_int_field(scenario, "ordinal", where, 0, MAX_COORDINATE)
        if ordinal != position:
            raise ManifestError(
                f"{where}: ordinal must equal the array position {position}, got {ordinal}"
            )
        _check_int_field(scenario, "priority", where, 1, MAX_COORDINATE)
        _check_int_field(scenario, "parameterset_id", where, 1, MAX_COORDINATE)
        _check_int_field(scenario, "scenario_seed", where, 0, MAX_COORDINATE)
        replications = scenario["replications"]
        if not isinstance(replications, list):
            raise ManifestError(
                f"{where}: replications must be an array, "
                f"got {type(replications).__name__}"
            )
        previous_index = -1
        for replication in replications:
            if not isinstance(replication, dict):
                raise ManifestError(
                    f"{where}: each replication must be an object, "
                    f"got {type(replication).__name__}"
                )
            rwhere = f"{where}: replication"
            _check_keys(replication, REPLICATION_KEYS, rwhere)
            index = _check_int_field(
                replication, "replication_index", rwhere, 0, MAX_COORDINATE
            )
            _check_int_field(
                replication, "effective_seed", rwhere, 0, MAX_COORDINATE
            )
            if index <= previous_index:
                raise ManifestError(
                    f"{where}: replications must be sorted strictly ascending by "
                    f"replication_index (previous {previous_index}, got {index})"
                )
            previous_index = index
        if previous_index != len(replications) - 1:
            raise ManifestError(
                f"{where}: replication indices must be exactly contiguous 0..{len(replications) - 1}, "
                f"got highest index {previous_index} for {len(replications)} entries"
            )


def _manifest_fingerprint(document: dict) -> tuple:
    """The normalized scientific stream assignment the comparator compares."""
    scenarios = []
    for scenario in document["scenarios"]:
        replications = [
            (replication["replication_index"], replication["effective_seed"])
            for replication in scenario["replications"]
        ]
        scenarios.append(
            (
                scenario["ordinal"],
                scenario["priority"],
                scenario["parameterset_id"],
                scenario["scenario_seed"],
                tuple(replications),
            )
        )
    return (
        document["root_seed"],
        document["seed_derivation"],
        tuple(scenarios),
    )


def _diff_fingerprints(
    left: tuple, right: tuple, left_name: str, right_name: str
) -> list:
    """Render the credential-free structural differences between two validated
    manifests. Only field names and scientific values appear in the output."""
    differences = []
    left_root, left_derivation, left_scenarios = left
    right_root, right_derivation, right_scenarios = right
    if left_root != right_root:
        differences.append(
            f"root_seed: {left_name}={left_root} {right_name}={right_root}"
        )
    if left_derivation != right_derivation:
        differences.append(
            f"seed_derivation: {left_name}={left_derivation!r} {right_name}={right_derivation!r}"
        )
    if len(left_scenarios) != len(right_scenarios):
        differences.append(
            f"scenario count: {left_name}={len(left_scenarios)} "
            f"{right_name}={len(right_scenarios)}"
        )
        return differences
    for left_scenario, right_scenario in zip(left_scenarios, right_scenarios):
        left_ordinal = left_scenario[0]
        label = f"scenario ordinal {left_ordinal}"
        if left_scenario[:4] != right_scenario[:4]:
            for field, left_value, right_value in zip(
                ("ordinal", "priority", "parameterset_id", "scenario_seed"),
                left_scenario[:4],
                right_scenario[:4],
            ):
                if left_value != right_value:
                    differences.append(
                        f"{label}: {field}: {left_name}={left_value} {right_name}={right_value}"
                    )
        left_replications = dict(left_scenario[4])
        right_replications = dict(right_scenario[4])
        if set(left_replications) != set(right_replications):
            missing = sorted(set(left_replications) - set(right_replications))
            extra = sorted(set(right_replications) - set(left_replications))
            if missing:
                differences.append(
                    f"{label}: replication indices only in {left_name}: {missing}"
                )
            if extra:
                differences.append(
                    f"{label}: replication indices only in {right_name}: {extra}"
                )
        for index in sorted(set(left_replications) & set(right_replications)):
            left_seed = left_replications[index]
            right_seed = right_replications[index]
            if left_seed != right_seed:
                differences.append(
                    f"{label}: replication_index {index} effective_seed: "
                    f"{left_name}={left_seed} {right_name}={right_seed}"
                )
    return differences


def cmd_validate(path: str) -> int:
    document = _load_strict(path)
    _validate_manifest(document)
    scenario_count = len(document["scenarios"])
    replication_total = sum(
        len(scenario["replications"]) for scenario in document["scenarios"]
    )
    print(
        "seed manifest valid: "
        f"root_seed={document['root_seed']} "
        f"derivation={document['seed_derivation']} "
        f"scenarios={scenario_count} "
        f"total_replications={replication_total}"
    )
    return 0


def cmd_compare(path_left: str, path_right: str) -> int:
    left = _load_strict(path_left)
    _validate_manifest(left)
    right = _load_strict(path_right)
    _validate_manifest(right)
    left_fp = _manifest_fingerprint(left)
    right_fp = _manifest_fingerprint(right)
    if left_fp == right_fp:
        print(
            "seed manifests identical: "
            f"root_seed={left_fp[0]} scenarios={len(left_fp[2])} "
            "normalized scientific stream assignments match"
        )
        return 0
    differences = _diff_fingerprints(left_fp, right_fp, "A", "B")
    for difference in differences:
        print(f"seed manifest mismatch: {difference}", file=sys.stderr)
    return 1


def main(argv: list) -> int:
    if len(argv) < 1 or argv[0] not in ("validate", "compare"):
        print(
            "usage: compare-seed-manifests.py validate <path>\n"
            "       compare-seed-manifests.py compare <path-a> <path-b>",
            file=sys.stderr,
        )
        return 3
    command, rest = argv[0], argv[1:]
    if (command == "validate" and len(rest) != 1) or (
        command == "compare" and len(rest) != 2
    ):
        print(
            "usage: compare-seed-manifests.py validate <path>\n"
            "       compare-seed-manifests.py compare <path-a> <path-b>",
            file=sys.stderr,
        )
        return 3
    try:
        if command == "validate":
            return cmd_validate(rest[0])
        return cmd_compare(rest[0], rest[1])
    except ManifestError as exc:
        print(f"seed manifest invalid: {exc}", file=sys.stderr)
        return 2


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
