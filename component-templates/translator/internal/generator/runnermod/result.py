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

"""Pure result-record construction for the reference runner.

Builds the JSONB result record the runner appends to the scenario result
table. The record carries the baked scenario model parameters, the queue-
model outputs, and the exact replication-stream provenance read from the
runtime StreamDescriptor: the integer root seed, scenario seed, global
replication index, and effective seed, the descriptor's seed_derivation
string, and the fixed rng_algorithm constant.

The seeds come only from the runtime descriptor, never from the baked
scenario data. No hostname, Pod/Job name, offset, completion index,
database configuration, environment dump, or Secret material is persisted:
the offset and completion index are execution inputs, and the global
replication index is the scientific identity persisted in results. This
module has no third-party dependencies so the exact result fields can be
unit-tested without simpy or psycopg.
"""

#: The RNG the reference runner draws from: Python's Mersenne Twister
#: (random.Random).
RNG_ALGORITHM = "python-random-mt19937"

RESULT_FIELDS = (
    "parameterset_id",
    "arrival_rate",
    "service_rate",
    "run_duration",
    "root_seed",
    "scenario_seed",
    "replication_index",
    "effective_seed",
    "seed_derivation",
    "rng_algorithm",
    "completed_customers",
    "mean_wait_time",
)


def build_result(scenario, stream, completed_customers, mean_wait_time):
    """Return the result dict appended to the scenario result table.

    scenario is the baked scenario.json dict (scenario_id, parameterset_id,
    arrival_rate, service_rate, run_duration); stream is the runtime
    StreamDescriptor returned by ``cbse_random.derive_stream``. The record
    excludes scenario_id (it is the table/partition key) and any database
    credentials. The seed provenance fields are the descriptor's integer
    coordinates and strings; they never come from the baked scenario data
    (the generated scenario file carries no seed field at all).
    """
    return {
        "parameterset_id": scenario["parameterset_id"],
        "arrival_rate": scenario["arrival_rate"],
        "service_rate": scenario["service_rate"],
        "run_duration": scenario["run_duration"],
        "root_seed": stream.root_seed,
        "scenario_seed": stream.scenario_seed,
        "replication_index": stream.replication_index,
        "effective_seed": stream.effective_seed,
        "seed_derivation": stream.seed_derivation,
        "rng_algorithm": RNG_ALGORITHM,
        "completed_customers": completed_customers,
        "mean_wait_time": mean_wait_time,
    }
