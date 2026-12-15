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

"""Unit tests for the generated runner entrypoints (the D4.1/D4.2 contract).

Covers all three entrypoint variants the reference generator emits:

- ``main_baked`` (image-only mode): scenario parameters and Result DB
  connection from the baked image files under /runner.
- ``main_mounted`` (both mode): scenario parameters from the mounted
  /opt/cbse/config/scenario.json (no competing baked copy), Result DB
  connection from the baked /runner/resultdb.json.
- ``main_map`` (ConfigMap-only mode): scenario parameters from the mounted
  /opt/cbse/config/scenario.json, Result DB connection from the mounted
  experiment Secret files under /resultdb-connection (never from any
  resultdb.json).

These prove that each entrypoint derives the replication stream exclusively
through the base-image ``cbse_random`` facade (imported from the D3
runner-base source via PYTHONPATH, never from a private copy or duplicate
fixture), passes the exact effective seed to ``random.Random``, consults
neither a hostname nor any local hash derivation, and appends the exact
provenance fields sourced from the runtime descriptor, not the baked
scenario data. The Result DB insert and the SimPy model are stubbed, so the
suite runs without simpy or psycopg and without a live database.
"""

import json
import os
import socket
import sys
import tempfile
import types
import unittest

# SimPy is optional for the entrypoint tests: model.run is stubbed below, but
# the model module imports simpy at module level. When simpy is not
# installed, a bare stub module is installed only for the duration of the
# entrypoint imports and removed again so the SimPy suite (test_model) still
# skips cleanly.
try:
    import simpy  # noqa: F401
    _SIMPY_AVAILABLE = True
except ImportError:
    _SIMPY_AVAILABLE = False

if _SIMPY_AVAILABLE:
    import main_baked
    import main_map
    import main_mounted
else:
    _simpy_stub = types.ModuleType("simpy")
    sys.modules["simpy"] = _simpy_stub
    try:
        import main_baked
        import main_map
        import main_mounted
    finally:
        del sys.modules["simpy"]

from cbse_random import StreamContractError, derive_stream  # noqa: E402  (the D3 base module via PYTHONPATH)

COORDINATE_NAMES = (
    "CBSE_ROOT_SEED",
    "CBSE_SCENARIO_SEED",
    "CBSE_REPLICATION_OFFSET",
    "CBSE_COMPLETION_INDEX",
)

# Placeholder Result DB connection for the stubbed insert path; these are
# not credentials of any real deployment.
FAKE_DB_CONFIG = {
    "host": "db.example.com",
    "port": 5432,
    "dbname": "result_db",
    "user": "runner",
    "password": "runner",
}

# The exact (module, scenario-path, db-source-path) triples per entrypoint
# variant; the path constants are the production mount points the generator
# templates carry.
ENTRYPOINTS = (
    (main_baked, "/runner/scenario.json", "/runner/resultdb.json", "baked"),
    (main_mounted, "/opt/cbse/config/scenario.json", "/runner/resultdb.json", "mounted"),
    (main_map, "/opt/cbse/config/scenario.json", "/resultdb-connection", "map"),
)


def _import_main(module):
    """Return the entrypoint module for the production main.py file name.

    The generated runner ships the selected template under the fixed file
    name main.py; the unit suites import the templates by their template
    names. This helper keeps the tests bound to the template constants the
    generator writes.
    """
    return module


class MainRunnerTestBase(unittest.TestCase):
    """Shared entrypoint test base; subclasses bind one entrypoint variant."""

    entrypoint = None  # set by subclasses

    @classmethod
    def _baked_paths(cls):
        for mod, scen, db, _name in ENTRYPOINTS:
            if mod is cls.entrypoint:
                return scen, db
        raise AssertionError("unbound entrypoint")

    def _write_baked_files(self, dirpath, scenario=None):
        if scenario is None:
            scenario = {
                "scenario_id": 7,
                "parameterset_id": 5,
                "arrival_rate": 10,
                "service_rate": 12,
                "run_duration": 100,
            }
        with open(os.path.join(dirpath, "scenario.json"), "w", encoding="utf-8") as fh:
            json.dump(scenario, fh)
        with open(os.path.join(dirpath, "resultdb.json"), "w", encoding="utf-8") as fh:
            json.dump(FAKE_DB_CONFIG, fh)

    def _write_secret_files(self, dirpath):
        for key, value in FAKE_DB_CONFIG.items():
            with open(os.path.join(dirpath, key), "w", encoding="utf-8") as fh:
                fh.write("{}\n".format(value))

    def _run_main(self, environ, scenario=None, model_output=(7, 0.5)):
        """Run the entrypoint's main() with the scenario files in a temp dir
        and the supplied coordinates; stub resultdb.insert and model.run.
        Returns a dict with the recorded random.Random seed, the model rng,
        the inserted record, and the scenario id passed to the insert.
        """
        captured = {"seed": None, "model_rng": None, "record": None, "scenario_id": None, "db_config": None}
        main = self.entrypoint
        with tempfile.TemporaryDirectory() as dirpath:
            if main is main_map:
                # ConfigMap-only mode: scenario parameters in the mounted
                # config dir, Result DB connection from the mounted Secret
                # files — no resultdb.json anywhere.
                self._write_baked_files(dirpath, scenario)
                os.remove(os.path.join(dirpath, "resultdb.json"))
                self._write_secret_files(dirpath)
                real_scen, real_secret = main.SCENARIO_PATH, main.RESULTDB_SECRET_DIR
                main.SCENARIO_PATH = os.path.join(dirpath, "scenario.json")
                main.RESULTDB_SECRET_DIR = dirpath
            else:
                self._write_baked_files(dirpath, scenario)
                real_scen, real_db = main.SCENARIO_PATH, main.RESULTDB_PATH
                main.SCENARIO_PATH = os.path.join(dirpath, "scenario.json")
                main.RESULTDB_PATH = os.path.join(dirpath, "resultdb.json")

            real_random = main.random.Random
            real_model_run = main.model.run
            real_insert = main.resultdb.insert
            real_env = {name: os.environ.get(name) for name in COORDINATE_NAMES}
            try:
                def fake_random(seed):
                    captured["seed"] = seed
                    return real_random(seed)

                def fake_model_run(arrival, service, duration, rng):
                    captured["model_rng"] = rng
                    return model_output

                def fake_insert(scenario_id, record, db_config):
                    captured["scenario_id"] = scenario_id
                    captured["record"] = record
                    captured["db_config"] = db_config
                    if main is main_map:
                        self.assertEqual(
                            db_config,
                            {"host": FAKE_DB_CONFIG["host"], "port": FAKE_DB_CONFIG["port"],
                             "dbname": FAKE_DB_CONFIG["dbname"], "user": FAKE_DB_CONFIG["user"],
                             "password": FAKE_DB_CONFIG["password"]},
                            "map entrypoint must read the Result DB connection from the mounted Secret files",
                        )
                    else:
                        self.assertEqual(db_config, FAKE_DB_CONFIG)

                main.random.Random = fake_random
                main.model.run = fake_model_run
                main.resultdb.insert = fake_insert
                for name in COORDINATE_NAMES:
                    os.environ.pop(name, None)
                os.environ.update({name: str(value) for name, value in environ.items()})

                main.main()
            finally:
                main.SCENARIO_PATH = real_scen
                if main is main_map:
                    main.RESULTDB_SECRET_DIR = real_secret
                else:
                    main.RESULTDB_PATH = real_db
                main.random.Random = real_random
                main.model.run = real_model_run
                main.resultdb.insert = real_insert
                for name, value in real_env.items():
                    if value is None:
                        os.environ.pop(name, None)
                    else:
                        os.environ[name] = value
        return captured


class EntrypointTestBase(MainRunnerTestBase):
    entrypoint = None

    @classmethod
    def setUpClass(cls):
        # The base class is not a runnable entrypoint variant; only the
        # concrete per-variant subclasses are instantiated.
        super().setUpClass()
        if cls.entrypoint is None:
            raise unittest.SkipTest("abstract entrypoint test base")

    def test_exact_effective_seed_reaches_random(self):
        # The literal golden vector (root 123456789, scenario 1001,
        # replication index 37) from FEATURE.md section 7.5: offset 0,
        # completion 37.
        captured = self._run_main(
            {
                "CBSE_ROOT_SEED": "123456789",
                "CBSE_SCENARIO_SEED": "1001",
                "CBSE_REPLICATION_OFFSET": "0",
                "CBSE_COMPLETION_INDEX": "37",
            }
        )
        stream = derive_stream(
            {
                "CBSE_ROOT_SEED": "123456789",
                "CBSE_SCENARIO_SEED": "1001",
                "CBSE_REPLICATION_OFFSET": "0",
                "CBSE_COMPLETION_INDEX": "37",
            }
        )
        self.assertEqual(captured["seed"], 9222561881609104404)
        self.assertEqual(captured["seed"], stream.effective_seed)
        # The model received the very rng seeded from the effective seed.
        self.assertIsNotNone(captured["model_rng"])
        self.assertEqual(captured["model_rng"].randint(0, 10**6), random_reference_rng().randint(0, 10**6))

    def test_offset_plus_completion_composes_the_replication_index(self):
        # offset 36 + completion 1 = global index 37 (the same golden
        # vector as above through the cumulative coordinate path).
        captured = self._run_main(
            {
                "CBSE_ROOT_SEED": "123456789",
                "CBSE_SCENARIO_SEED": "1001",
                "CBSE_REPLICATION_OFFSET": "36",
                "CBSE_COMPLETION_INDEX": "1",
            }
        )
        self.assertEqual(captured["seed"], 9222561881609104404)
        self.assertEqual(captured["record"]["replication_index"], 37)

    def test_hostname_neither_consulted_nor_imported(self):
        real_gethostname = socket.gethostname

        def boom():
            raise AssertionError("the entrypoint must not consult the hostname")

        socket.gethostname = boom
        try:
            self._run_main(
                {
                    "CBSE_ROOT_SEED": "1",
                    "CBSE_SCENARIO_SEED": "1",
                    "CBSE_REPLICATION_OFFSET": "0",
                    "CBSE_COMPLETION_INDEX": "0",
                }
            )
        finally:
            socket.gethostname = real_gethostname
        # And the source carries no hostname, local hash, or retired
        # derivation reference at all.
        with open(self.entrypoint.__file__, "r", encoding="utf-8") as fh:
            source = fh.read()
        for forbidden in ("gethostname", "socket", "hashlib", "derive_seed", "seed_policy"):
            self.assertNotIn(forbidden, source)

    def test_unrelated_environment_entries_do_not_affect_the_stream(self):
        noisy = {
            "CBSE_ROOT_SEED": "123456789",
            "CBSE_SCENARIO_SEED": "1001",
            "CBSE_REPLICATION_OFFSET": "0",
            "CBSE_COMPLETION_INDEX": "37",
            "HOSTNAME": "a-very-different-pod-name",
            "POD_NAME": "job-uid-randomsuffix-37",
            "RANDOM_SEED": "42",
            "PATH": "/usr/bin",
        }
        captured = self._run_main(noisy)
        self.assertEqual(captured["seed"], 9222561881609104404)

    def test_same_coordinates_repeat_to_the_same_seed(self):
        environ = {
            "CBSE_ROOT_SEED": "123456789",
            "CBSE_SCENARIO_SEED": "1001",
            "CBSE_REPLICATION_OFFSET": "0",
            "CBSE_COMPLETION_INDEX": "37",
        }
        first = self._run_main(environ)
        second = self._run_main(environ)
        self.assertEqual(first["seed"], second["seed"])
        self.assertEqual(first["record"], second["record"])

    def test_different_completion_index_changes_the_stream(self):
        base = {
            "CBSE_ROOT_SEED": "123456789",
            "CBSE_SCENARIO_SEED": "1001",
            "CBSE_REPLICATION_OFFSET": "0",
        }
        first = self._run_main(dict(base, **{"CBSE_COMPLETION_INDEX": "0"}))
        second = self._run_main(dict(base, **{"CBSE_COMPLETION_INDEX": "1"}))
        self.assertEqual(first["record"]["replication_index"], 0)
        self.assertEqual(second["record"]["replication_index"], 1)
        self.assertNotEqual(first["seed"], second["seed"])
        self.assertEqual(first["seed"], 1087958744799771484)
        self.assertEqual(second["seed"], 7762809590106769675)

    def test_missing_coordinate_fails_without_fallback(self):
        for name in COORDINATE_NAMES:
            with self.subTest(missing=name):
                environ = {
                    "CBSE_ROOT_SEED": "1",
                    "CBSE_SCENARIO_SEED": "1",
                    "CBSE_REPLICATION_OFFSET": "0",
                    "CBSE_COMPLETION_INDEX": "0",
                }
                del environ[name]
                with self.assertRaises(StreamContractError):
                    self._run_main(environ)

    def test_absent_scenario_id_is_a_permanent_failure(self):
        scenario = {
            "parameterset_id": 5,
            "arrival_rate": 10,
            "service_rate": 12,
            "run_duration": 100,
        }
        with self.assertRaises(SystemExit):
            self._run_main(
                {
                    "CBSE_ROOT_SEED": "1",
                    "CBSE_SCENARIO_SEED": "1",
                    "CBSE_REPLICATION_OFFSET": "0",
                    "CBSE_COMPLETION_INDEX": "0",
                },
                scenario=scenario,
            )

    def test_record_carries_exact_runtime_descriptor_provenance(self):
        environ = {
            "CBSE_ROOT_SEED": "123456789",
            "CBSE_SCENARIO_SEED": "1001",
            "CBSE_REPLICATION_OFFSET": "3",
            "CBSE_COMPLETION_INDEX": "34",
        }
        captured = self._run_main(environ)
        stream = derive_stream(environ)
        rec = captured["record"]
        self.assertEqual(captured["scenario_id"], 7)
        # The scenario values stay the model fields...
        self.assertEqual(rec["parameterset_id"], 5)
        self.assertEqual(rec["arrival_rate"], 10)
        self.assertEqual(rec["service_rate"], 12)
        self.assertEqual(rec["run_duration"], 100)
        # ...and the provenance is exactly the runtime descriptor.
        self.assertEqual(rec["root_seed"], stream.root_seed)
        self.assertEqual(rec["scenario_seed"], stream.scenario_seed)
        self.assertEqual(rec["replication_index"], stream.replication_index)
        self.assertEqual(rec["effective_seed"], stream.effective_seed)
        self.assertEqual(rec["seed_derivation"], stream.seed_derivation)
        self.assertEqual(rec["rng_algorithm"], "python-random-mt19937")
        for field in ("root_seed", "scenario_seed", "replication_index", "effective_seed"):
            self.assertIsInstance(rec[field], int)
            self.assertNotIsInstance(rec[field], bool)
        self.assertIsInstance(rec["seed_derivation"], str)

    def test_seeds_never_come_from_the_scenario_data(self):
        # The scenario.json carries no seed field at all; the record's
        # seed provenance must equal the environment-derived values even
        # though the scenario values differ from every coordinate.
        scenario = {
            "scenario_id": 99,
            "parameterset_id": 3,
            "arrival_rate": 7,
            "service_rate": 11,
            "run_duration": 50,
        }
        environ = {
            "CBSE_ROOT_SEED": "42",
            "CBSE_SCENARIO_SEED": "77",
            "CBSE_REPLICATION_OFFSET": "0",
            "CBSE_COMPLETION_INDEX": "2",
        }
        captured = self._run_main(environ, scenario=scenario)
        stream = derive_stream(environ)
        rec = captured["record"]
        self.assertEqual(rec["root_seed"], 42)
        self.assertEqual(rec["scenario_seed"], 77)
        self.assertEqual(rec["replication_index"], 2)
        self.assertEqual(rec["effective_seed"], stream.effective_seed)
        # No seed field was read from, or added on, the scenario data.
        self.assertNotIn("scenario_id", rec)
        seed_like = sorted(k for k in rec if k.endswith("_seed"))
        self.assertEqual(seed_like, ["effective_seed", "root_seed", "scenario_seed"])


class TestBakedEntrypoint(EntrypointTestBase):
    entrypoint = main_baked
    def test_baked_paths_are_the_image_files(self):
        self.assertEqual(main_baked.SCENARIO_PATH, "/runner/scenario.json")
        self.assertEqual(main_baked.RESULTDB_PATH, "/runner/resultdb.json")
        with open(main_baked.__file__, "r", encoding="utf-8") as fh:
            source = fh.read()
        self.assertNotIn("/opt/cbse/config", source)
        self.assertNotIn("/resultdb-connection", source)


class TestMountedEntrypoint(EntrypointTestBase):
    entrypoint = main_mounted

    def test_mounted_paths_use_the_mounted_scenario_and_baked_resultdb(self):
        self.assertEqual(main_mounted.SCENARIO_PATH, "/opt/cbse/config/scenario.json")
        self.assertEqual(main_mounted.RESULTDB_PATH, "/runner/resultdb.json")
        with open(main_mounted.__file__, "r", encoding="utf-8") as fh:
            source = fh.read()
        # The both-mode entrypoint reads the mounted scenario parameters and
        # keeps the Result DB connection on its baked protected path; it
        # must not reference the map-only Secret mount.
        self.assertNotIn("/resultdb-connection", source)


class TestMapEntrypoint(EntrypointTestBase):
    entrypoint = main_map

    def test_map_paths_use_mounted_scenario_and_secret_mount(self):
        self.assertEqual(main_map.SCENARIO_PATH, "/opt/cbse/config/scenario.json")
        self.assertEqual(main_map.RESULTDB_SECRET_DIR, "/resultdb-connection")
        with open(main_map.__file__, "r", encoding="utf-8") as fh:
            source = fh.read()
        # The map-only entrypoint carries no baked resultdb.json path and no
        # RESULTDB_PATH constant: the connection arrives exclusively through
        # the mounted Secret directory.
        self.assertNotIn("RESULTDB_PATH", source)
        self.assertNotIn("/runner/resultdb", source)

    def test_map_missing_secret_file_fails(self):
        main = main_map
        with tempfile.TemporaryDirectory() as dirpath:
            with open(os.path.join(dirpath, "scenario.json"), "w", encoding="utf-8") as fh:
                json.dump(
                    {
                        "scenario_id": 7,
                        "parameterset_id": 5,
                        "arrival_rate": 10,
                        "service_rate": 12,
                        "run_duration": 100,
                    },
                    fh,
                )
            self._write_secret_files(dirpath)
            os.remove(os.path.join(dirpath, "password"))
            real_scen, real_secret = main.SCENARIO_PATH, main.RESULTDB_SECRET_DIR
            try:
                main.SCENARIO_PATH = os.path.join(dirpath, "scenario.json")
                main.RESULTDB_SECRET_DIR = dirpath
                with self.assertRaises(ValueError):
                    main.main()
            finally:
                main.SCENARIO_PATH, main.RESULTDB_SECRET_DIR = real_scen, real_secret

    def test_map_empty_secret_value_fails(self):
        main = main_map
        with tempfile.TemporaryDirectory() as dirpath:
            self._write_baked_files(dirpath)
            os.remove(os.path.join(dirpath, "resultdb.json"))
            self._write_secret_files(dirpath)
            with open(os.path.join(dirpath, "host"), "w", encoding="utf-8") as fh:
                fh.write("   \n")
            real_scen, real_secret = main.SCENARIO_PATH, main.RESULTDB_SECRET_DIR
            try:
                main.SCENARIO_PATH = os.path.join(dirpath, "scenario.json")
                main.RESULTDB_SECRET_DIR = dirpath
                with self.assertRaises(ValueError):
                    main.load_secret_connection(dirpath)
            finally:
                main.SCENARIO_PATH, main.RESULTDB_SECRET_DIR = real_scen, real_secret


def random_reference_rng():
    import random

    return random.Random(9222561881609104404)


if __name__ == "__main__":
    unittest.main()
