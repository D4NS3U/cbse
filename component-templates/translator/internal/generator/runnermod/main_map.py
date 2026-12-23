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

"""Runner entrypoint for the reference example generator (ConfigMap-only mode).

All runner files — this entrypoint, the required local modules (model,
result, resultdb, database_endpoint), and the scenario parameters in
/opt/cbse/config/scenario.json — are the accepted ConfigMap file data,
mounted read-only by the Scenario Manager at /opt/cbse/config. The runner
base image supplies the Python runtime, SimPy, and the ``cbse_random``
derivation facade at its fixed root-owned path on the base ``PYTHONPATH``;
no executable bit, image rebuild, or package install is required.

The Result DB connection is NEVER part of the map, the ready message, or any
baked file: it arrives as the experiment's Result DB connection Secret
mounted read-only at /resultdb-connection as the five connection files
(host, port, dbname, user, password) — the same protected Secret layout the
Translator and post-processing service already mount. There is no
single-file Result DB connection document in this mode.

Derives the replication stream through the base-image ``cbse_random``
facade, runs the single-server queue from the descriptor's effective seed,
and appends one JSONB attempt row (the global replication index plus the
complete scientific/provenance result record) to the scenario result table.

The Scenario Manager persists the scenario seed and delivers all four
framework runtime coordinates (root seed, scenario seed, replication offset,
completion index) as Job environment variables. This runner contains no
private copy of the derivation and no second derivation or compatibility
branch: the stream is derived exactly once, from the runtime coordinates,
with no fallback.

Every execution attempt appends its own row; a Kubernetes replacement retry
of the same replication index appends another row (the reference PPS
normalizes the cumulative attempts). A contract violation or Result DB
failure exits non-zero and consumes the current attempt; the runner performs
no inner retry.

``sys.dont_write_bytecode`` keeps the entrypoint write-free: a read-only
filesystem suffices and no __pycache__ is created beside the mounted files.
"""

import json
import os
import random
import sys

sys.dont_write_bytecode = 1

import cbse_random
import model
import result
import resultdb

SCENARIO_PATH = "/opt/cbse/config/scenario.json"
RESULTDB_SECRET_DIR = "/resultdb-connection"

# The five connection files the experiment Result DB connection Secret is
# materialized as (the protected Secret layout, read-only).
_SECRET_KEYS = ("host", "port", "dbname", "user", "password")


def load_json(path):
    with open(path, "r", encoding="utf-8") as fh:
        return json.load(fh)


def load_secret_connection(secret_dir):
    """Read the Result DB connection from the five mounted Secret files.

    Returns the db_config mapping the Result DB client consumes (host,
    port, dbname, user, password) with port as an int. A missing file,
    empty value, or non-integer port is a permanent failure (the runner
    fails the Pod; there is no fallback and no inner retry).
    """
    cfg = {}
    for key in _SECRET_KEYS:
        try:
            with open(os.path.join(secret_dir, key), "r", encoding="utf-8") as fh:
                value = fh.read().strip()
        except OSError as exc:
            raise ValueError("result db connection file {!r} is missing: {}".format(key, exc))
        if value == "":
            raise ValueError("result db connection file {!r} is empty".format(key))
        cfg[key] = value
    try:
        cfg["port"] = int(cfg["port"])
    except ValueError:
        raise ValueError("result db connection file 'port' is not an integer")
    return cfg


def main():
    scenario = load_json(SCENARIO_PATH)

    # The mounted scenario_id is the runner's own result-table identity; its
    # absence is a permanent failure.
    if "scenario_id" not in scenario:
        sys.stderr.write("mounted scenario_id must not be absent\n")
        sys.exit(1)

    # The Result DB connection arrives exclusively through the mounted
    # experiment Secret (the protected path); no file-map data and no baked
    # configuration carries connection material in this mode.
    db_config = load_secret_connection(RESULTDB_SECRET_DIR)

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
