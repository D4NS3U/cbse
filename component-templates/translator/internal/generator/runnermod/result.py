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

Builds the JSONB result record the runner inserts into the Result DB. The
record carries the baked scenario parameters, the effective seed, and the
queue-model outputs. This module has no third-party dependencies so the exact
result fields can be unit-tested without simpy or psycopg.

TRANSITIONAL W1/W2 COMPATIBILITY (orchestration decision msg_a5e124c5ecc0,
2026-11-30): the record no longer carries a seed policy - the retired
``seed_policy`` result field is gone and no scenario or root seed field is
added yet; the only seed-provenance field is the transitional
``effective_seed``. The final provenance fields (root seed, scenario seed,
replication index, derivation, RNG algorithm) are added by the later runner
slice.
"""


def build_result(scenario, completed_customers, mean_wait_time, effective_seed):
    """Return the result dict inserted into the scenario result table.

    scenario is the baked scenario.json dict (scenario_id, parameterset_id,
    arrival_rate, service_rate, run_duration). The record excludes
    scenario_id (it is the table/partition key) and any database credentials.
    """
    return {
        "parameterset_id": scenario["parameterset_id"],
        "arrival_rate": scenario["arrival_rate"],
        "service_rate": scenario["service_rate"],
        "run_duration": scenario["run_duration"],
        "effective_seed": effective_seed,
        "completed_customers": completed_customers,
        "mean_wait_time": mean_wait_time,
    }


RESULT_FIELDS = (
    "parameterset_id",
    "arrival_rate",
    "service_rate",
    "run_duration",
    "effective_seed",
    "completed_customers",
    "mean_wait_time",
)
