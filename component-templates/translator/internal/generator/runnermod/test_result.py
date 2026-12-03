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

"""Unit tests for the pure result-record builder (runs without simpy/psycopg).

The StreamDescriptor comes from the D3 runner-base cbse_random module
(imported through PYTHONPATH by the conformance harness, never from a
duplicate fixture), so the provenance tests exercise the real descriptor
type the runtime produces.
"""

import unittest

from cbse_random import StreamDescriptor

import result


class TestResult(unittest.TestCase):
    def _scenario(self):
        # The baked scenario.json carries only the model parameters; it
        # carries no seed field of any kind.
        return {
            "scenario_id": 7,
            "parameterset_id": 5,
            "arrival_rate": 10,
            "service_rate": 12,
            "run_duration": 100,
        }

    def _stream(self):
        # A runtime descriptor whose coordinates differ from every baked
        # scenario value, so an implementation that accidentally reads the
        # scenario data fails.
        return StreamDescriptor(
            root_seed=9223372036854775807,
            scenario_seed=9223372036854775806,
            replication_index=37,
            effective_seed=424242,
            seed_derivation="cbse-sha256-u63-v1",
        )

    def test_build_result_has_exact_fields(self):
        rec = result.build_result(self._scenario(), self._stream(), 8, 0.25)
        self.assertEqual(set(rec.keys()), set(result.RESULT_FIELDS))
        self.assertEqual(
            set(result.RESULT_FIELDS),
            {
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
            },
        )

    def test_build_result_model_fields_come_from_the_baked_scenario(self):
        rec = result.build_result(self._scenario(), self._stream(), 8, 0.25)
        self.assertEqual(rec["parameterset_id"], 5)
        self.assertEqual(rec["arrival_rate"], 10)
        self.assertEqual(rec["service_rate"], 12)
        self.assertEqual(rec["run_duration"], 100)
        self.assertEqual(rec["completed_customers"], 8)
        self.assertEqual(rec["mean_wait_time"], 0.25)

    def test_build_result_provenance_comes_from_the_runtime_descriptor(self):
        stream = self._stream()
        rec = result.build_result(self._scenario(), stream, 8, 0.25)
        self.assertEqual(rec["root_seed"], stream.root_seed)
        self.assertEqual(rec["scenario_seed"], stream.scenario_seed)
        self.assertEqual(rec["replication_index"], stream.replication_index)
        self.assertEqual(rec["effective_seed"], stream.effective_seed)
        self.assertEqual(rec["seed_derivation"], stream.seed_derivation)
        self.assertEqual(rec["rng_algorithm"], "python-random-mt19937")

    def test_build_result_provenance_values_are_json_integers_and_strings(self):
        rec = result.build_result(self._scenario(), self._stream(), 8, 0.25)
        for field in ("root_seed", "scenario_seed", "replication_index", "effective_seed"):
            value = rec[field]
            self.assertIsInstance(value, int, field)
            self.assertNotIsInstance(value, bool, field)
            self.assertNotIsInstance(value, str, field)
        self.assertIsInstance(rec["seed_derivation"], str)
        self.assertIsInstance(rec["rng_algorithm"], str)

    def test_build_result_feature_spec_example_values(self):
        # The FEATURE.md section 7.6 example: the descriptor of the literal
        # golden vector (root 123456789, scenario 1001, replication 37) must
        # land in the record as the exact integer values shown there.
        stream = StreamDescriptor(
            root_seed=123456789,
            scenario_seed=1001,
            replication_index=37,
            effective_seed=9222561881609104404,
            seed_derivation="cbse-sha256-u63-v1",
        )
        rec = result.build_result(self._scenario(), stream, 8, 0.25)
        self.assertEqual(rec["root_seed"], 123456789)
        self.assertEqual(rec["scenario_seed"], 1001)
        self.assertEqual(rec["replication_index"], 37)
        self.assertEqual(rec["effective_seed"], 9222561881609104404)
        self.assertEqual(rec["seed_derivation"], "cbse-sha256-u63-v1")
        self.assertEqual(rec["rng_algorithm"], "python-random-mt19937")

    def test_build_result_excludes_scenario_id_and_credentials(self):
        rec = result.build_result(self._scenario(), self._stream(), 0, 0.0)
        for key in ("scenario_id", "host", "port", "dbname", "user", "password"):
            self.assertNotIn(key, rec)

    def test_build_result_carries_no_retired_or_execution_metadata_fields(self):
        # The retired seed_policy field, the offset/completion index
        # execution inputs, and any operational metadata are absent; the
        # only seed-like provenance fields are the descriptor's.
        rec = result.build_result(self._scenario(), self._stream(), 0, 0.0)
        seed_like = sorted(k for k in rec if k.endswith("_seed"))
        self.assertEqual(seed_like, ["effective_seed", "root_seed", "scenario_seed"])
        for key in (
            "seed_policy",
            "offset",
            "completion_index",
            "hostname",
            "pod_name",
            "job_name",
            "timestamp",
        ):
            self.assertNotIn(key, rec)


if __name__ == "__main__":
    unittest.main()
