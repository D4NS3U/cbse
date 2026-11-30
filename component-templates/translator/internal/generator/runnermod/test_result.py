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

"""Unit tests for the pure result-record builder (runs without simpy/psycopg)."""

import unittest

import result


class TestResult(unittest.TestCase):
    def _scenario(self):
        # The baked scenario.json no longer carries a seed
        # (transitional W1/W2 state, decision msg_a5e124c5ecc0).
        return {
            "scenario_id": 7,
            "parameterset_id": 5,
            "arrival_rate": 10,
            "service_rate": 12,
            "run_duration": 100,
        }

    def test_build_result_has_exact_fields(self):
        rec = result.build_result(self._scenario(), 8, 0.25, 12345)
        self.assertEqual(set(rec.keys()), set(result.RESULT_FIELDS))

    def test_build_result_values(self):
        rec = result.build_result(self._scenario(), 8, 0.25, 12345)
        self.assertEqual(rec["parameterset_id"], 5)
        self.assertEqual(rec["arrival_rate"], 10)
        self.assertEqual(rec["service_rate"], 12)
        self.assertEqual(rec["run_duration"], 100)
        self.assertEqual(rec["effective_seed"], 12345)
        self.assertEqual(rec["completed_customers"], 8)
        self.assertEqual(rec["mean_wait_time"], 0.25)

    def test_build_result_excludes_scenario_id_and_credentials(self):
        rec = result.build_result(self._scenario(), 0, 0.0, 1)
        self.assertNotIn("scenario_id", rec)
        self.assertNotIn("host", rec)
        self.assertNotIn("password", rec)

    def test_build_result_carries_no_seed_fields(self):
        # The retired seed_policy field and any scenario/root seed field are
        # absent from the transitional record; only effective_seed remains.
        rec = result.build_result(self._scenario(), 0, 0.0, 1)
        seed_like = [k for k in rec if "seed" in k]
        self.assertEqual(seed_like, ["effective_seed"])


if __name__ == "__main__":
    unittest.main()
