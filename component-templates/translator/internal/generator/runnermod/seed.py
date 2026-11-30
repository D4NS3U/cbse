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

"""Transitional local-PRNG seed derivation for the reference runner.

TRANSITIONAL W1/W2 COMPATIBILITY (orchestration decision msg_a5e124c5ecc0,
2026-11-30): the canonical scenario seed is published by the EDS on the wire,
persisted by the Scenario Manager, and delivered to the runner Job in a later
slice; the final derivation is the base-image ``cbse_random`` facade
(cbse-sha256-u63-v1 over root seed, scenario seed, and global replication
index). Until that path exists, the reference runner derives a local PRNG seed
from the baked ``scenario_id`` and the runtime hostname so the same hostname
produces a stable seed and different hostnames produce different seeds. This
is a narrowly scoped W1/W2 compatibility measure, not scientific provenance
and not a new seed contract: it carries no root or scenario seed and must be
replaced by the base-image derivation. The seed is a non-negative 63-bit
integer suitable for ``random.Random``. This module has no third-party
dependencies so it can be unit-tested without simpy or psycopg.
"""

import hashlib


def derive_seed(scenario_id, hostname):
    """Return a stable 63-bit seed derived from scenario_id and hostname.

    Raises ``SystemExit`` when the baked scenario_id is absent or not a
    positive integer, or when the hostname is empty. The seed is the first
    eight bytes of sha256("<scenario_id>:<hostname>") interpreted big-endian
    and masked to 63 bits.
    """
    if not isinstance(scenario_id, int) or isinstance(scenario_id, bool) or scenario_id <= 0:
        raise SystemExit("baked scenario_id must be a positive integer (transitional derivation)")
    if not hostname:
        raise SystemExit("runtime hostname must not be empty")
    digest = hashlib.sha256("{}:{}".format(scenario_id, hostname).encode("utf-8")).digest()
    return int.from_bytes(digest[:8], "big") & 0x7FFF_FFFF_FFFF_FFFF
