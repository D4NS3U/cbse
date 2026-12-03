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

"""Deterministic replication stream derivation for CBSE alpha4 runners.

This module is the single implementation of the CBSE replication-stream
contract (slice D3 of the experiment-replicatability change) and is
installed by the digest-pinned runner base image at a fixed, root-owned,
world-readable location. A generated non-root runner imports it through the
base image's fixed ``PYTHONPATH`` as::

    import cbse_random
    stream = cbse_random.derive_stream()

The derivation depends only on the four framework runtime coordinates
(``CBSE_ROOT_SEED``, ``CBSE_SCENARIO_SEED``, ``CBSE_REPLICATION_OFFSET``,
``CBSE_COMPLETION_INDEX``). It never reads hostnames, wall-clock time,
process or filesystem identity, or any other environment entry; there is no
fallback and no algorithm, version, hostname, or Job-name selection. The
derived effective seed is in ``0..9223372036854775807``; choosing a local RNG
from it is the generated runner's responsibility, not this module's.
"""

from __future__ import annotations

import hashlib
import os
import struct
from collections.abc import Mapping as _Mapping
from dataclasses import dataclass

__all__ = (
    "DERIVATION_ID",
    "StreamContractError",
    "StreamDescriptor",
    "derive_stream",
)

#: Provenance constant for the derivation algorithm shipped in this base.
#: It identifies the algorithm for result provenance; it is not
#: configuration and is never selected by callers.
DERIVATION_ID = "cbse-sha256-u63-v1"

#: Upper bound of the shared signed-63-bit coordinate domain (MaxInt64).
_MAX_COORDINATE = 9223372036854775807

#: Mask that keeps the unsigned 64-bit digest prefix inside 0..MaxInt64.
_U63_MASK = 0x7FFFFFFFFFFFFFFF

#: The four framework runtime coordinates as (environment name, field name),
#: in the order in which they are parsed.
_COORDINATES = (
    ("CBSE_ROOT_SEED", "root_seed"),
    ("CBSE_SCENARIO_SEED", "scenario_seed"),
    ("CBSE_REPLICATION_OFFSET", "replication_offset"),
    ("CBSE_COMPLETION_INDEX", "completion_index"),
)


class StreamContractError(ValueError):
    """A replication stream coordinate is missing, malformed, or overflows.

    The message names the offending field and condition only. It never
    includes environment values or a dump of the environment mapping.
    """


@dataclass(frozen=True)
class StreamDescriptor:
    """The resolved, immutable replication stream coordinates.

    ``replication_index`` is the global replication index (offset plus
    completion index); ``effective_seed`` is the deterministic seed derived
    from the root seed, scenario seed, and replication index;
    ``seed_derivation`` is the fixed algorithm provenance constant.
    """

    root_seed: int
    scenario_seed: int
    replication_index: int
    effective_seed: int
    seed_derivation: str


def _parse_coordinate(name: str, environ: _Mapping[str, str]) -> int:
    """Parse one framework coordinate as a canonical unsigned decimal value.

    Accepts exactly ``"0"`` or a non-zero digit followed by digits, in
    0..MaxInt64. Raises :class:`StreamContractError` for missing, empty,
    non-string (including boolean), sign-prefixed, whitespace-padded,
    fractional, hexadecimal, leading-zero, or out-of-range values.
    """
    try:
        raw = environ[name]
    except KeyError:
        raise StreamContractError(f"{name} is missing") from None
    if not isinstance(raw, str) or raw == "":
        raise StreamContractError(f"{name} must be a non-empty string")
    canonical = raw == "0" or (
        raw[0] in "123456789" and all("0" <= char <= "9" for char in raw)
    )
    if not canonical:
        raise StreamContractError(
            f"{name} is not a canonical unsigned decimal string"
        )
    value = int(raw)
    if value > _MAX_COORDINATE:
        raise StreamContractError(
            f"{name} is out of range (must be 0..{_MAX_COORDINATE})"
        )
    return value


def _effective_seed(
    root_seed: int, scenario_seed: int, replication_index: int
) -> int:
    """Derive the effective seed from the exact 24-byte coordinate payload.

    The payload encodes the three coordinates as exactly 24 bytes of
    unsigned 64-bit big-endian data. Its SHA-256 digest is taken; the first
    eight digest bytes are interpreted as one unsigned 64-bit big-endian
    integer and masked into 0..MaxInt64.
    """
    payload = struct.pack(">QQQ", root_seed, scenario_seed, replication_index)
    digest = hashlib.sha256(payload).digest()
    return int.from_bytes(digest[:8], "big") & _U63_MASK


def derive_stream(environ: _Mapping[str, str] | None = None) -> StreamDescriptor:
    """Derive the effective seed for the current replication stream.

    Reads exactly the four framework runtime variables from ``environ`` (or
    from ``os.environ`` when ``environ`` is ``None``; a supplied mapping is
    used exclusively, with no fallback), validates each as a canonical
    unsigned decimal value in 0..MaxInt64, calculates
    ``replication_index = offset + completion_index`` with explicit
    MaxInt64 overflow rejection, and derives the effective seed with the
    fixed ``cbse-sha256-u63-v1`` algorithm. Any contract violation raises
    :class:`StreamContractError`; there is no fallback.
    """
    if environ is None:
        environ = os.environ
    if not isinstance(environ, _Mapping):
        raise StreamContractError("environ must be a string-keyed mapping")
    values = {field: _parse_coordinate(name, environ) for name, field in _COORDINATES}
    offset = values["replication_offset"]
    completion = values["completion_index"]
    if completion > _MAX_COORDINATE - offset:
        raise StreamContractError(
            "CBSE_REPLICATION_OFFSET + CBSE_COMPLETION_INDEX exceeds the "
            "maximum replication index (addition overflow)"
        )
    replication_index = offset + completion
    return StreamDescriptor(
        root_seed=values["root_seed"],
        scenario_seed=values["scenario_seed"],
        replication_index=replication_index,
        effective_seed=_effective_seed(
            values["root_seed"], values["scenario_seed"], replication_index
        ),
        seed_derivation=DERIVATION_ID,
    )
