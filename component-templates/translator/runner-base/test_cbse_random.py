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

"""Direct stdlib unit tests for the runner-base cbse_random facade (D3).

These tests need only the Python standard library: no SimPy, Psycopg,
Docker, network, or cluster access. The expected digests and effective
seeds are literal fixtures from FEATURE.md section 7.5. Expected digests
are recomputed inside the tests from independently constructed 24-byte
payloads, and expected effective seeds from the literal digests; neither
uses the production ``derive_stream`` to generate expected values.
"""

import dataclasses
import hashlib
import inspect
import os
import struct
import threading
import unittest

import cbse_random
from cbse_random import (
    DERIVATION_ID,
    StreamContractError,
    StreamDescriptor,
    derive_stream,
)

MAX_INT64 = 9223372036854775807
U63_MASK = 0x7FFFFFFFFFFFFFFF

COORDINATE_NAMES = (
    "CBSE_ROOT_SEED",
    "CBSE_SCENARIO_SEED",
    "CBSE_REPLICATION_OFFSET",
    "CBSE_COMPLETION_INDEX",
)

# (root_seed, scenario_seed, replication_index, digest hex, effective seed)
# Literal golden vectors from FEATURE.md section 7.5.
GOLDEN_VECTORS = (
    (
        0,
        0,
        0,
        "9d908ecfb6b256def8b49a7c504e6c889c4b0e41fe6ce3e01863dd7b61a20aa0",
        2130359646520760030,
    ),
    (
        1,
        1,
        0,
        "649d9e9d7d79f1a6a4c08b34ff2a4170c589a88972690dd2a89ec8c8faa3fc68",
        7250125374388564390,
    ),
    (
        123456789,
        1001,
        0,
        "0f1934b6d211fb5c92ad094ac5da5bdd670902c435d5b15539afdc4cdc697954",
        1087958744799771484,
    ),
    (
        123456789,
        1001,
        1,
        "6bbb0a316d4f490b605a11c367c0d4413f967c1f7a86ed8d4203afd8055a53a2",
        7762809590106769675,
    ),
    (
        123456789,
        1001,
        37,
        "fffd1f2b085e6c14f531bf9dbc36a25f06a4fa47b74ce119797b0441f7563dbc",
        9222561881609104404,
    ),
    (
        MAX_INT64,
        MAX_INT64,
        MAX_INT64,
        "661b8b65cd3e6a12c5a1eea222d8f74c23b8060f27cef0ded6b1117802684c66",
        7357627685591214610,
    ),
)


def make_environ(root_seed, scenario_seed, offset, completion):
    return {
        "CBSE_ROOT_SEED": str(root_seed),
        "CBSE_SCENARIO_SEED": str(scenario_seed),
        "CBSE_REPLICATION_OFFSET": str(offset),
        "CBSE_COMPLETION_INDEX": str(completion),
    }


def independent_payload(root_seed, scenario_seed, replication_index):
    """Build the exact 24-byte payload independently of the module under test."""
    payload = (
        root_seed.to_bytes(8, "big")
        + scenario_seed.to_bytes(8, "big")
        + replication_index.to_bytes(8, "big")
    )
    return payload


class TestPublicAPI(unittest.TestCase):
    """The public surface is exactly the contract; nothing more."""

    def test_derivation_id_is_the_fixed_constant(self):
        self.assertEqual(DERIVATION_ID, "cbse-sha256-u63-v1")

    def test_public_api_surface_is_exact(self):
        # Exactly the four contract names are importable public API... the
        # module additionally imports stdlib helpers, but defines nothing
        # else.
        contract = {
            "DERIVATION_ID",
            "StreamContractError",
            "StreamDescriptor",
            "derive_stream",
        }
        public = {name for name in vars(cbse_random) if not name.startswith("_")}
        self.assertTrue(contract <= public)
        defined = {
            name
            for name, value in vars(cbse_random).items()
            if (
                not name.startswith("_")
                and getattr(value, "__module__", None) == "cbse_random"
            )
        }
        self.assertEqual(defined, {"StreamContractError", "StreamDescriptor", "derive_stream"})

    def test_derive_stream_has_only_the_optional_environ_argument(self):
        parameters = inspect.signature(derive_stream).parameters
        self.assertEqual(list(parameters), ["environ"])
        self.assertIsNone(parameters["environ"].default)

    def test_stream_descriptor_is_frozen_with_exactly_five_fields(self):
        stream = StreamDescriptor(0, 0, 0, 0, DERIVATION_ID)
        with self.assertRaises(dataclasses.FrozenInstanceError):
            stream.root_seed = 1
        self.assertEqual(
            [field.name for field in dataclasses.fields(StreamDescriptor)],
            ["root_seed", "scenario_seed", "replication_index", "effective_seed", "seed_derivation"],
        )

    def test_stream_contract_error_is_a_value_error(self):
        self.assertTrue(issubclass(StreamContractError, ValueError))

    def test_no_public_rng_constructor_or_selector(self):
        module_source = inspect.getsource(cbse_random)
        for forbidden in (
            "random.Random",
            "import random",
            "gethostname",
            "socket.",
            "uuid",
            "time.",
            "os.environb",
            "derivationVersion",
            "derivation_version",
        ):
            self.assertNotIn(forbidden, module_source)


class TestGoldenVectors(unittest.TestCase):
    """All six literal FEATURE.md vectors, with independent recomputation."""

    def test_independent_payload_digests_match_literals(self):
        for root, scenario, replication, literal_digest, _ in GOLDEN_VECTORS:
            with self.subTest(vector=(root, scenario, replication)):
                payload = independent_payload(root, scenario, replication)
                self.assertEqual(len(payload), 24)
                self.assertEqual(
                    hashlib.sha256(payload).hexdigest(), literal_digest
                )

    def test_independent_effective_seeds_match_literals(self):
        for root, scenario, replication, literal_digest, literal_effective in GOLDEN_VECTORS:
            with self.subTest(vector=(root, scenario, replication)):
                digest = bytes.fromhex(literal_digest)
                self.assertEqual(len(digest), 32)
                self.assertEqual(
                    int.from_bytes(digest[:8], "big") & U63_MASK,
                    literal_effective,
                )

    def test_exact_payload_bytes_for_boundary_vectors(self):
        # Vector 1 encodes three zeros; vector 6 encodes three MaxInt64
        # values (0x7fffffffffffffff each).
        self.assertEqual(independent_payload(0, 0, 0), b"\x00" * 24)
        self.assertEqual(
            independent_payload(MAX_INT64, MAX_INT64, MAX_INT64),
            (b"\x7f" + b"\xff" * 7) * 3,
        )

    def test_payload_layout_matches_big_endian_uint64(self):
        for root, scenario, replication, _digest, _effective in GOLDEN_VECTORS:
            with self.subTest(vector=(root, scenario, replication)):
                self.assertEqual(
                    struct.pack(">QQQ", root, scenario, replication),
                    independent_payload(root, scenario, replication),
                )

    def test_derive_stream_returns_all_six_literal_vectors(self):
        for root, scenario, replication, _digest, literal_effective in GOLDEN_VECTORS:
            with self.subTest(vector=(root, scenario, replication)):
                # offset=0, completion=replication yields exactly the vector's
                # global replication index.
                stream = derive_stream(
                    make_environ(root, scenario, 0, replication)
                )
                self.assertEqual(
                    stream,
                    StreamDescriptor(
                        root_seed=root,
                        scenario_seed=scenario,
                        replication_index=replication,
                        effective_seed=literal_effective,
                        seed_derivation="cbse-sha256-u63-v1",
                    ),
                )

    def test_effective_seed_range_and_replication_index_arithmetic(self):
        for root, scenario, replication, _digest, literal_effective in GOLDEN_VECTORS:
            with self.subTest(vector=(root, scenario, replication)):
                stream = derive_stream(make_environ(root, scenario, 0, replication))
                self.assertGreaterEqual(stream.effective_seed, 0)
                self.assertLessEqual(stream.effective_seed, MAX_INT64)
                self.assertEqual(stream.replication_index, replication)
        # A non-zero offset plus completion composes into the global index.
        stream = derive_stream(make_environ(123456789, 1001, 36, 1))
        self.assertEqual(stream.replication_index, 37)
        self.assertEqual(stream.effective_seed, 9222561881609104404)


class TestStrictParsing(unittest.TestCase):
    """The negative matrix: every malformed category, per field."""

    def _assert_rejected(self, name, value, message_fragment):
        environ = make_environ(123456789, 1001, 0, 0)
        environ[name] = value
        with self.assertRaises(StreamContractError) as caught:
            derive_stream(environ)
        message = str(caught.exception)
        self.assertIn(name, message, f"error must name the field: {message}")
        self.assertIn(message_fragment, message)

    def _assert_missing_rejected(self, name):
        environ = make_environ(123456789, 1001, 0, 0)
        del environ[name]
        with self.assertRaises(StreamContractError) as caught:
            derive_stream(environ)
        self.assertIn(name, str(caught.exception))
        self.assertIn("missing", str(caught.exception))

    def test_all_four_fields_missing(self):
        for name in COORDINATE_NAMES:
            with self.subTest(field=name):
                self._assert_missing_rejected(name)

    def test_missing_field_error_never_dumps_the_environment(self):
        sentinels = {
            "CBSE_ROOT_SEED": "111222333444555",
            "CBSE_SCENARIO_SEED": "555444333222111",
            "CBSE_REPLICATION_OFFSET": "123123123123123",
            "CBSE_COMPLETION_INDEX": "999888777666555",
        }
        for name in COORDINATE_NAMES:
            with self.subTest(field=name):
                environ = dict(sentinels)
                del environ[name]
                with self.assertRaises(StreamContractError) as caught:
                    derive_stream(environ)
                message = str(caught.exception)
                for other_name, other_value in sentinels.items():
                    if other_name != name:
                        self.assertNotIn(other_value, message)

    def test_empty_strings(self):
        for name in COORDINATE_NAMES:
            with self.subTest(field=name):
                self._assert_rejected(name, "", "non-empty")

    def test_sign_prefixed_values(self):
        for value in ("-0", "-1", "+1", "-9223372036854775807"):
            for name in COORDINATE_NAMES:
                with self.subTest(field=name, value=value):
                    self._assert_rejected(name, value, "canonical")

    def test_whitespace_padded_values(self):
        for value in (" 1", "1 ", "\t1", "1\t", "\n1", "1\n", "1 1"):
            for name in COORDINATE_NAMES:
                with self.subTest(field=name, value=repr(value)):
                    self._assert_rejected(name, value, "canonical")

    def test_fractional_values(self):
        for value in ("1.0", "0.5", ".5", "-.5"):
            for name in COORDINATE_NAMES:
                with self.subTest(field=name, value=value):
                    self._assert_rejected(name, value, "canonical")

    def test_exponent_notation(self):
        for name in COORDINATE_NAMES:
            with self.subTest(field=name):
                self._assert_rejected(name, "1e3", "canonical")

    def test_hexadecimal_values(self):
        for value in ("0x10", "0X10"):
            for name in COORDINATE_NAMES:
                with self.subTest(field=name, value=value):
                    self._assert_rejected(name, value, "canonical")

    def test_leading_zeroes(self):
        for value in ("00", "01", "007", "00000000000000000001"):
            for name in COORDINATE_NAMES:
                with self.subTest(field=name, value=value):
                    self._assert_rejected(name, value, "canonical")

    def test_non_ascii_digit_lookalikes(self):
        # Arabic-Indic and superscript digits are not ASCII digits.
        for value in ("\u0661", "\u00b91"):
            for name in COORDINATE_NAMES:
                with self.subTest(field=name, value=repr(value)):
                    self._assert_rejected(name, value, "canonical")

    def test_boolean_values(self):
        for value in (True, False):
            for name in COORDINATE_NAMES:
                with self.subTest(field=name, value=value):
                    self._assert_rejected(name, value, "non-empty")

    def test_other_non_string_values(self):
        for value in (0, 1, 1.0, None, b"1", [1]):
            for name in COORDINATE_NAMES:
                with self.subTest(field=name, value=repr(value)):
                    self._assert_rejected(name, value, "non-empty")

    def test_out_of_range_values(self):
        above_max = str(MAX_INT64 + 1)
        for value in (above_max, "99999999999999999999", str(MAX_INT64 + 2**64)):
            for name in COORDINATE_NAMES:
                with self.subTest(field=name, value=value):
                    self._assert_rejected(name, value, "out of range")

    def test_each_field_range_boundaries(self):
        for name in COORDINATE_NAMES:
            with self.subTest(field=name):
                environ = make_environ(0, 0, 0, 0)
                environ[name] = str(MAX_INT64)
                stream = derive_stream(environ)
                self.assertLessEqual(stream.effective_seed, MAX_INT64)
                environ[name] = str(MAX_INT64 + 1)
                with self.assertRaises(StreamContractError):
                    derive_stream(environ)

    def test_zero_is_a_valid_canonical_value(self):
        stream = derive_stream(make_environ(0, 0, 0, 0))
        self.assertEqual(stream.root_seed, 0)
        self.assertEqual(stream.scenario_seed, 0)
        self.assertEqual(stream.replication_index, 0)

    def test_error_messages_are_value_free(self):
        environ = make_environ(123456789, 1001, 0, 0)
        environ["CBSE_ROOT_SEED"] = "-1"
        with self.assertRaises(StreamContractError) as caught:
            derive_stream(environ)
        message = str(caught.exception)
        self.assertNotIn("123456789", message)
        self.assertNotIn("1001", message)


class TestAdditionOverflow(unittest.TestCase):
    """offset + completion overflow is rejected with an explicit error."""

    def _assert_overflow(self, offset, completion):
        environ = make_environ(123456789, 1001, offset, completion)
        with self.assertRaises(StreamContractError) as caught:
            derive_stream(environ)
        message = str(caught.exception)
        self.assertIn("CBSE_REPLICATION_OFFSET", message)
        self.assertIn("CBSE_COMPLETION_INDEX", message)
        self.assertIn("overflow", message)

    def test_overflow_cases(self):
        for offset, completion in (
            (MAX_INT64, 1),
            (MAX_INT64, MAX_INT64),
            (MAX_INT64 - 1, 2),
            (MAX_INT64 - 2, 3),
            (MAX_INT64 - 3, 4),
        ):
            with self.subTest(offset=offset, completion=completion):
                self._assert_overflow(offset, completion)

    def test_boundary_without_overflow(self):
        # offset + completion == MaxInt64 is the largest valid sum.
        for offset, completion in ((MAX_INT64, 0), (MAX_INT64 - 1, 1)):
            with self.subTest(offset=offset, completion=completion):
                stream = derive_stream(make_environ(123456789, 1001, offset, completion))
                self.assertEqual(stream.replication_index, MAX_INT64)


class TestDeterminismAndIsolation(unittest.TestCase):
    """Repeated and parallel calls; separate mappings; no shared state."""

    def test_repeated_calls_are_deterministic(self):
        environ = make_environ(123456789, 1001, 5, 2)
        first = derive_stream(environ)
        for _ in range(100):
            self.assertEqual(derive_stream(environ), first)
        # Same descriptor fields recomputed from an independent digest.
        payload = independent_payload(123456789, 1001, 7)
        expected = (
            int.from_bytes(hashlib.sha256(payload).digest()[:8], "big") & U63_MASK
        )
        self.assertEqual(first.effective_seed, expected)
        self.assertEqual(first.replication_index, 7)

    def test_unrelated_environment_entries_do_not_affect_derivation(self):
        base = make_environ(123456789, 1001, 0, 37)
        reference = derive_stream(base)
        noisy = dict(base)
        noisy.update(
            {
                "HOSTNAME": "pod-with-a-very-different-name-37",
                "POD_NAME": "job-uid-randomsuffix-37",
                "NODE_NAME": "node-7",
                "START_TIME": "2026-11-30T00:00:00Z",
                "RANDOM_SEED": "42",
                "PATH": "/usr/bin",
            }
        )
        self.assertEqual(derive_stream(noisy), reference)

    def test_parallel_calls_with_separate_mappings_share_no_state(self):
        workers = 16
        rounds = 25
        results = [None] * workers
        errors = []

        def worker(index):
            try:
                # Distinct coordinates per worker; the mapping is private.
                environ = make_environ(123456789, 1001 + index, 3 * index, 2)
                for _ in range(rounds):
                    stream = derive_stream(environ)
                    expected = derive_stream(environ)
                    payload = independent_payload(
                        123456789, 1001 + index, 3 * index + 2
                    )
                    expected_seed = (
                        int.from_bytes(
                            hashlib.sha256(payload).digest()[:8], "big"
                        )
                        & U63_MASK
                    )
                    assert stream == expected
                    assert stream.effective_seed == expected_seed
                    assert stream.seed_derivation == "cbse-sha256-u63-v1"
                results[index] = stream
            except Exception as exc:  # noqa: BLE001 - surfaced by the test
                errors.append(exc)

        threads = [threading.Thread(target=worker, args=(i,)) for i in range(workers)]
        for thread in threads:
            thread.start()
        for thread in threads:
            thread.join()
        self.assertEqual(errors, [])
        # Every worker's result depends only on its own mapping.
        for index in range(workers):
            stream = results[index]
            self.assertEqual(stream.scenario_seed, 1001 + index)
            self.assertEqual(stream.replication_index, 3 * index + 2)

    def test_module_global_state_is_unchanged_by_derivation(self):
        before = {
            name: value
            for name, value in vars(cbse_random).items()
            if not name.startswith("__")
        }
        for _ in range(10):
            derive_stream(make_environ(7, 8, 9, 10))
        after = {
            name: value
            for name, value in vars(cbse_random).items()
            if not name.startswith("__")
        }
        self.assertEqual(before, after)

    def test_descriptor_cannot_be_mutated(self):
        stream = derive_stream(make_environ(1, 1, 0, 0))
        for field in (
            "root_seed",
            "scenario_seed",
            "replication_index",
            "effective_seed",
            "seed_derivation",
        ):
            with self.subTest(field=field):
                with self.assertRaises(dataclasses.FrozenInstanceError):
                    setattr(stream, field, 0)


class TestEnvironHandling(unittest.TestCase):
    """environ=None reads os.environ; a supplied mapping is used exclusively."""

    def test_environ_none_reads_os_environ(self):
        saved = {name: os.environ.get(name) for name in COORDINATE_NAMES}
        try:
            os.environ.update(make_environ(123456789, 1001, 0, 37))
            stream = derive_stream()
            self.assertEqual(stream.effective_seed, 9222561881609104404)
            self.assertEqual(stream.replication_index, 37)
            for name in COORDINATE_NAMES:
                os.environ.pop(name, None)
            with self.assertRaises(StreamContractError):
                derive_stream()
        finally:
            for name, value in saved.items():
                if value is None:
                    os.environ.pop(name, None)
                else:
                    os.environ[name] = value

    def test_supplied_mapping_does_not_fall_back_to_os_environ(self):
        saved = {name: os.environ.get(name) for name in COORDINATE_NAMES}
        try:
            # os.environ carries an out-of-range root seed. A supplied
            # mapping must win for every field it provides and must never
            # fall back to os.environ for fields it lacks.
            os.environ["CBSE_ROOT_SEED"] = str(MAX_INT64 + 1)
            stream = derive_stream(make_environ(1, 1, 0, 0))
            self.assertEqual(stream.root_seed, 1)
            partial = make_environ(1, 1, 0, 0)
            del partial["CBSE_ROOT_SEED"]
            with self.assertRaises(StreamContractError) as caught:
                derive_stream(partial)
            self.assertIn("CBSE_ROOT_SEED is missing", str(caught.exception))
        finally:
            for name, value in saved.items():
                if value is None:
                    os.environ.pop(name, None)
                else:
                    os.environ[name] = value

    def test_non_mapping_environ_is_rejected(self):
        for environ in (
            [make_environ(1, 1, 0, 0)[n] for n in COORDINATE_NAMES],
            42,
            "CBSE_ROOT_SEED=1",
        ):
            with self.subTest(environ=type(environ).__name__):
                with self.assertRaises(StreamContractError):
                    derive_stream(environ)


if __name__ == "__main__":
    unittest.main(verbosity=2)
