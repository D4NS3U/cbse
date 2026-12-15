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

"""Runner entrypoint for the reference example generator (both mode).

The generated image owns the model code and the Result DB connection; the
Scenario Manager mounts the accepted ConfigMap read-only at
/opt/cbse/config and this entrypoint reads the scenario parameters from the
mounted /opt/cbse/config/scenario.json. The image bakes NO competing copy of
scenario.json: the mounted file is the single source of scenario parameters
for this attempt, and the same generated scenario.json bytes travel in the
accepted ready message.

Reads the Result DB connection from the baked /runner/resultdb.json (the
protected path kept unchanged from image-only operation), derives the
replication stream through the base-image ``cbse_random`` facade, runs the
single-server queue from the descriptor's effective seed, and appends one
JSONB attempt row (the global replication index plus the complete
scientific/provenance result record) to the scenario result table.

The Scenario Manager persists the scenario seed and delivers all four
framework runtime coordinates (root seed, scenario seed, replication offset,
completion index) as Job environment variables; the base image supplies the
single ``cbse_random`` derivation module at its fixed root-owned path on the
base ``PYTHONPATH``. This generated runner contains no private copy of the
derivation and no second derivation or compatibility branch: the stream is
derived exactly once, from the runtime coordinates, with no fallback.

Every execution attempt appends its own row; a Kubernetes replacement retry
of the same replication index appends another row (the reference PPS
normalizes the cumulative attempts). A contract violation or Result DB
failure exits non-zero and consumes the current attempt; the runner performs
no inner retry.

``sys.dont_write_bytecode`` keeps the entrypoint write-free so the read-only
mounted config directory suffices (no __pycache__ is created beside the
mounted files).
"""

import json
import random
import sys

sys.dont_write_bytecode = 1

import cbse_random
import model
import result
import resultdb

SCENARIO_PATH = "/opt/cbse/config/scenario.json"
RESULTDB_PATH = "/runner/resultdb.json"


def load_json(path):
    with open(path, "r", encoding="utf-8") as fh:
        return json.load(fh)


def main():
    scenario = load_json(SCENARIO_PATH)
    db_config = load_json(RESULTDB_PATH)

    # The mounted scenario_id is the runner's own result-table identity; its
    # absence is a permanent failure.
    if "scenario_id" not in scenario:
        sys.stderr.write("mounted scenario_id must not be absent\n")
        sys.exit(1)

    # The single derivation path: the base-image facade reads the four
    # framework runtime coordinates and derives the effective seed
    # (cbse-sha256-u63-v1). There is no hostname, local hash, or environment
    # fallback; a coordinate contract violation propagates and fails the Pod.
    stream = cbse_random.derive_stream()
    rng = random.Random(stream.effective_seed)

    completed, mean_wait = model.run(
        scenario["arrival_rate"],
        scenario["service_rate"],
        scenario["run_duration"],
        rng,
    )

    result_record = result.build_result(scenario, stream, completed, mean_wait)

    try:
        resultdb.insert(scenario["scenario_id"], result_record, db_config)
    except Exception as exc:  # noqa: BLE001 - any DB failure must fail the Pod
        sys.stderr.write("result db insert failed: {}\n".format(exc))
        sys.exit(1)


if __name__ == "__main__":
    main()
