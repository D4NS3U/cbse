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

"""Runner entrypoint for the reference example generator.

Reads the baked scenario parameters and Result DB connection, runs the
single-server queue, and inserts one JSONB result. It starts the baked
scenario without command, arguments, or environment variables from SM and
obtains its Pod hostname from the container runtime with socket.gethostname().

TRANSITIONAL W1/W2 COMPATIBILITY (orchestration decision msg_a5e124c5ecc0,
2026-11-30): the generated scenario.json no longer carries a seed - the
canonical scenario seed is persisted by the Scenario Manager and delivered to
the runner Job in a later slice, with the effective seed derived by the
base-image ``cbse_random`` facade (cbse-sha256-u63-v1). Until that path
exists, this runner derives its local PRNG seed from the baked scenario_id
and the runtime hostname (see seed.py). This is a narrowly scoped W1/W2
compatibility measure, not scientific provenance and not a new seed contract;
the final provenance fields (root seed, scenario seed, replication index,
derivation, RNG algorithm) are added by the later runner slice.
"""

import json
import random
import socket
import sys

import model
import result
import resultdb
from seed import derive_seed

SCENARIO_PATH = "/runner/scenario.json"
RESULTDB_PATH = "/runner/resultdb.json"


def load_json(path):
    with open(path, "r", encoding="utf-8") as fh:
        return json.load(fh)


def main():
    scenario = load_json(SCENARIO_PATH)
    db_config = load_json(RESULTDB_PATH)

    # The baked scenario_id is the runner's own identity for the
    # transitional derivation; its absence is a permanent failure.
    if "scenario_id" not in scenario:
        sys.stderr.write("baked scenario_id must not be absent\n")
        sys.exit(1)

    hostname = socket.gethostname()
    effective_seed = derive_seed(scenario["scenario_id"], hostname)
    rng = random.Random(effective_seed)

    completed, mean_wait = model.run(
        scenario["arrival_rate"],
        scenario["service_rate"],
        scenario["run_duration"],
        rng,
    )

    result_record = result.build_result(scenario, completed, mean_wait, effective_seed)

    try:
        resultdb.insert(scenario["scenario_id"], result_record, db_config)
    except Exception as exc:  # noqa: BLE001 - any DB failure must fail the Pod
        sys.stderr.write("result db insert failed: {}\n".format(exc))
        sys.exit(1)


if __name__ == "__main__":
    main()
