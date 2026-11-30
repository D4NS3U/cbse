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

"""Unit tests for the transitional seed-derivation module
(runs without simpy/psycopg).

TRANSITIONAL W1/W2 COMPATIBILITY (orchestration decision msg_a5e124c5ecc0,
2026-11-30): the derivation input is the baked scenario_id (not a seed policy
and not the scenario/root seed); the derivation is replaced by the base-image
cbse_random facade in the later runner slice.
"""

import unittest

import seed


class TestSeed(unittest.TestCase):
    def test_stable_for_one_hostname(self):
        a = seed.derive_seed(7, "host-1")
        b = seed.derive_seed(7, "host-1")
        self.assertEqual(a, b)

    def test_different_for_different_hostnames(self):
        a = seed.derive_seed(7, "host-1")
        b = seed.derive_seed(7, "host-2")
        self.assertNotEqual(a, b)

    def test_scenario_id_changes_seed(self):
        self.assertNotEqual(
            seed.derive_seed(1, "h"), seed.derive_seed(2, "h")
        )

    def test_63bit_nonnegative(self):
        s = seed.derive_seed(7, "host-1")
        self.assertGreaterEqual(s, 0)
        self.assertLess(s, 2 ** 63)

    def test_empty_hostname_raises(self):
        with self.assertRaises(SystemExit):
            seed.derive_seed(7, "")

    def test_absent_scenario_id_raises(self):
        with self.assertRaises(SystemExit):
            seed.derive_seed(None, "host-1")

    def test_non_integer_scenario_id_raises(self):
        with self.assertRaises(SystemExit):
            seed.derive_seed("7", "host-1")

    def test_nonpositive_scenario_id_raises(self):
        with self.assertRaises(SystemExit):
            seed.derive_seed(0, "host-1")


if __name__ == "__main__":
    unittest.main()
