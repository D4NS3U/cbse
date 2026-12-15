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

"""Three-mode runner acceptance: execute the actual reference model in each
artifact output mode from read-only mounted files with non-root semantics.

Runs every generated entrypoint variant against the same golden coordinates
and the same scenario parameters:

- image-only (``main_baked``): scenario parameters and Result DB connection
  from the baked image files.
- both (``main_mounted``): scenario parameters from the read-only mounted
  scenario.json, Result DB connection from the baked protected path.
- ConfigMap-only (``main_map``): the complete shipped file set (entrypoint
  plus required local modules plus scenario.json) imported from a read-only
  directory, Result DB connection from the read-only mounted experiment
  Secret files — no resultdb.json, no baked duplicate of scenario.json.

The SimPy model, the base-image ``cbse_random`` derivation, and the
database_endpoint module run unstubbed; only the Result DB insert is stubbed
(no live database at this tier). With identical coordinates the three modes
must produce byte-identical result records (same effective seed, same model
output, same provenance), and the read-only directories must be untouched
(no __pycache__, no credential fixtures in the public file set).
"""

import importlib
import json
import os
import random
import sys
import tempfile
import unittest

try:
    import simpy  # noqa: F401

    _SIMPY_AVAILABLE = True
except ImportError:
    _SIMPY_AVAILABLE = False


def _non_root():
    return hasattr(os, "geteuid") and os.geteuid() != 0


def _skip_unless_runnable():
    if not _SIMPY_AVAILABLE:
        return unittest.skip("simpy not available; the three-mode acceptance runs the actual model")
    if not _non_root():
        return unittest.skip("read-only mount semantics require a non-root process (root bypasses file permissions)")
    return lambda f: f


# The golden vector from FEATURE.md section 7.5 (root 123456789, scenario
# 1001, offset 0, completion 37 -> replication index 37).
COORDINATES = {
    "CBSE_ROOT_SEED": "123456789",
    "CBSE_SCENARIO_SEED": "1001",
    "CBSE_REPLICATION_OFFSET": "0",
    "CBSE_COMPLETION_INDEX": "37",
}
EXPECTED_EFFECTIVE_SEED = 9222561881609104404

SCENARIO = {
    "scenario_id": 7,
    "parameterset_id": 5,
    "arrival_rate": 10,
    "service_rate": 12,
    "run_duration": 100,
}

FAKE_SECRET = {
    "host": "mapdb.internal.example",
    "port": 15432,
    "dbname": "mapresdb",
    "user": "mapdbuser",
    "password": "mapdbpassword",
}

# The shared runner modules the generator ships beside every entrypoint.
SHARED_MODULES = ("model.py", "result.py", "resultdb.py", "database_endpoint.py")


def _write_files(dirpath, files):
    for name, data in files.items():
        with open(os.path.join(dirpath, name), "w", encoding="utf-8") as fh:
            fh.write(data)


def _write_secret(dirpath, values):
    for key, value in values.items():
        with open(os.path.join(dirpath, key), "w", encoding="utf-8") as fh:
            fh.write("{}\n".format(value))


def _read_only(dirpath):
    os.chmod(dirpath, 0o555)


def _runnermod_dir():
    return os.path.dirname(os.path.abspath(__file__))


def _shipped_file(name):
    with open(os.path.join(_runnermod_dir(), name), "r", encoding="utf-8") as fh:
        return fh.read()


@_skip_unless_runnable()
class TestThreeModeExecution(unittest.TestCase):
    """Execute the actual reference model in all three modes and compare the
    results and provenance fields across modes."""

    def _reference_result(self):
        """Run the actual model directly from the effective seed: the
        ground truth every entrypoint must reproduce."""
        import model

        from cbse_random import derive_stream

        stream = derive_stream(dict(COORDINATES))
        rng = random.Random(stream.effective_seed)
        completed, mean_wait = model.run(
            SCENARIO["arrival_rate"], SCENARIO["service_rate"], SCENARIO["run_duration"], rng
        )
        return stream, completed, mean_wait

    def _assert_record(self, record, stream, completed, mean_wait):
        self.assertNotIn("scenario_id", record,
                         "the result record must exclude scenario_id (the table key)")
        self.assertEqual(record["parameterset_id"], SCENARIO["parameterset_id"])
        self.assertEqual(record["arrival_rate"], SCENARIO["arrival_rate"])
        self.assertEqual(record["service_rate"], SCENARIO["service_rate"])
        self.assertEqual(record["run_duration"], SCENARIO["run_duration"])
        self.assertEqual(record["root_seed"], stream.root_seed)
        self.assertEqual(record["scenario_seed"], stream.scenario_seed)
        self.assertEqual(record["replication_index"], stream.replication_index)
        self.assertEqual(record["effective_seed"], stream.effective_seed)
        self.assertEqual(record["seed_derivation"], stream.seed_derivation)
        self.assertEqual(record["rng_algorithm"], "python-random-mt19937")
        self.assertEqual(record["completed_customers"], completed)
        self.assertEqual(record["mean_wait_time"], mean_wait)

    def _run_entrypoint_with_stub_insert(self, main_module, captured):
        """Run one entrypoint main() with coordinates set; stub only the
        Result DB insert. Returns the captured insert record."""
        import cbse_random

        real_env = {name: os.environ.get(name) for name in COORDINATES}
        real_insert = main_module.resultdb.insert

        def fake_insert(scenario_id, record, db_config):
            captured["scenario_id"] = scenario_id
            captured["record"] = record
            captured["db_config"] = db_config

        main_module.resultdb.insert = fake_insert
        try:
            for name in COORDINATES:
                os.environ.pop(name, None)
            os.environ.update({name: str(value) for name, value in COORDINATES.items()})
            main_module.main()
        finally:
            main_module.resultdb.insert = real_insert
            for name, value in real_env.items():
                if value is None:
                    os.environ.pop(name, None)
                else:
                    os.environ[name] = value
        # The derivation must be the base-image facade from the base
        # PYTHONPATH directory, never a private copy from any file set under
        # test.
        pp = os.environ.get("PYTHONPATH", "")
        first = pp.split(os.pathsep)[0] if pp else ""
        if first:
            self.assertEqual(
                cbse_random.__file__, os.path.join(os.path.abspath(first), "cbse_random.py"),
                "cbse_random must come from the base PYTHONPATH directory",
            )
        else:
            self.assertTrue(cbse_random.__file__.endswith(os.sep + "cbse_random.py"))
        self.assertEqual(captured["scenario_id"], SCENARIO["scenario_id"])

    def test_image_only_mode_executes_actual_model(self):
        import main_baked

        stream, completed, mean_wait = self._reference_result()
        captured = {}
        with tempfile.TemporaryDirectory() as dirpath:
            # The baked image files: writable image filesystem.
            _write_files(
                dirpath,
                {"scenario.json": json.dumps(SCENARIO), "resultdb.json": json.dumps(FAKE_SECRET)},
            )
            real_scen, real_db = main_baked.SCENARIO_PATH, main_baked.RESULTDB_PATH
            main_baked.SCENARIO_PATH = os.path.join(dirpath, "scenario.json")
            main_baked.RESULTDB_PATH = os.path.join(dirpath, "resultdb.json")
            try:
                self._run_entrypoint_with_stub_insert(main_baked, captured)
            finally:
                main_baked.SCENARIO_PATH, main_baked.RESULTDB_PATH = real_scen, real_db
        self._assert_record(captured["record"], stream, completed, mean_wait)
        self.assertEqual(captured["record"]["effective_seed"], EXPECTED_EFFECTIVE_SEED)

    def test_both_mode_reads_mounted_scenario_without_baked_copy(self):
        import main_mounted

        stream, completed, mean_wait = self._reference_result()
        captured = {}
        with tempfile.TemporaryDirectory() as config_dir, tempfile.TemporaryDirectory() as runner_dir:
            # The mounted config directory carries ONLY scenario.json — the
            # generated image bakes no competing copy — and is read-only.
            _write_files(config_dir, {"scenario.json": json.dumps(SCENARIO)})
            _read_only(config_dir)
            # The baked runner files (no scenario.json among them).
            _write_files(runner_dir, {"resultdb.json": json.dumps(FAKE_SECRET)})
            real_scen, real_db = main_mounted.SCENARIO_PATH, main_mounted.RESULTDB_PATH
            main_mounted.SCENARIO_PATH = os.path.join(config_dir, "scenario.json")
            main_mounted.RESULTDB_PATH = os.path.join(runner_dir, "resultdb.json")
            try:
                self._run_entrypoint_with_stub_insert(main_mounted, captured)
            finally:
                main_mounted.SCENARIO_PATH, main_mounted.RESULTDB_PATH = real_scen, real_db
            self.assertEqual(sorted(os.listdir(config_dir)), ["scenario.json"],
                             "the mounted config must carry exactly scenario.json (no baked duplicate)")
        self._assert_record(captured["record"], stream, completed, mean_wait)
        self.assertEqual(captured["record"]["effective_seed"], EXPECTED_EFFECTIVE_SEED)

    def test_configmap_only_mode_executes_from_read_only_mounted_files(self):
        # The complete map file set in a read-only directory, imported the
        # way the runner base invokes it: python3 /opt/cbse/config/main.py.
        map_files = {"scenario.json": json.dumps(SCENARIO)}
        for name in SHARED_MODULES:
            map_files[name] = _shipped_file(name)
        map_files["main.py"] = _shipped_file("main_map.py")

        stream, completed, mean_wait = self._reference_result()
        captured = {}
        with tempfile.TemporaryDirectory() as config_dir, tempfile.TemporaryDirectory() as secret_dir:
            _write_files(config_dir, map_files)
            _read_only(config_dir)
            _write_secret(secret_dir, FAKE_SECRET)
            _read_only(secret_dir)

            saved = {}
            for name in ("main", "model", "result", "resultdb", "database_endpoint"):
                saved[name] = sys.modules.pop(name, None)
            sys.path.insert(0, config_dir)
            try:
                main = importlib.import_module("main")
                real_scen, real_secret = main.SCENARIO_PATH, main.RESULTDB_SECRET_DIR
                main.SCENARIO_PATH = os.path.join(config_dir, "scenario.json")
                main.RESULTDB_SECRET_DIR = secret_dir
                self._run_entrypoint_with_stub_insert(main, captured)
            finally:
                sys.path.pop(0)
                for name, mod in saved.items():
                    if mod is None:
                        sys.modules.pop(name, None)
                    else:
                        sys.modules[name] = mod
            # Read-only semantics: the mount was left untouched — no
            # __pycache__, no new files, no credential material.
            self.assertEqual(sorted(os.listdir(config_dir)), sorted(map_files),
                             "the read-only mounted file set must be untouched (no __pycache__ or writes)")
            joined = "".join(map_files.values())
            self.assertNotIn("resultdb.json", sorted(map_files),
                             "the map must not carry a resultdb.json file")
            for forbidden in (FAKE_SECRET["password"], FAKE_SECRET["user"], FAKE_SECRET["host"],
                              FAKE_SECRET["dbname"], "15432"):
                self.assertNotIn(forbidden, joined,
                                 "the public map file set must carry no credential fixtures")
        self._assert_record(captured["record"], stream, completed, mean_wait)
        self.assertEqual(captured["record"]["effective_seed"], EXPECTED_EFFECTIVE_SEED)
        self.assertEqual(
            captured["db_config"],
            {"host": FAKE_SECRET["host"], "port": FAKE_SECRET["port"], "dbname": FAKE_SECRET["dbname"],
             "user": FAKE_SECRET["user"], "password": FAKE_SECRET["password"]},
            "map-only mode must read the Result DB connection from the mounted Secret files")
        self.assertIsInstance(captured["db_config"]["port"], int)

    def test_all_three_modes_agree_on_identical_coordinates(self):
        # The same coordinates and parameters must yield identical records in
        # every mode: same effective seed, same actual model output, same
        # provenance.
        import main_baked
        import main_map
        import main_mounted

        stream, completed, mean_wait = self._reference_result()
        with tempfile.TemporaryDirectory() as baked_dir, \
                tempfile.TemporaryDirectory() as config_dir, \
                tempfile.TemporaryDirectory() as runner_dir, \
                tempfile.TemporaryDirectory() as secret_dir:
            _write_files(
                baked_dir,
                {"scenario.json": json.dumps(SCENARIO), "resultdb.json": json.dumps(FAKE_SECRET)},
            )
            _write_files(config_dir, {"scenario.json": json.dumps(SCENARIO)})
            _write_files(runner_dir, {"resultdb.json": json.dumps(FAKE_SECRET)})
            _write_secret(secret_dir, FAKE_SECRET)

            cap_baked, cap_mounted, cap_map = {}, {}, {}
            real_baked = (main_baked.SCENARIO_PATH, main_baked.RESULTDB_PATH)
            real_mounted = (main_mounted.SCENARIO_PATH, main_mounted.RESULTDB_PATH)
            real_map = (main_map.SCENARIO_PATH, main_map.RESULTDB_SECRET_DIR)
            main_baked.SCENARIO_PATH = os.path.join(baked_dir, "scenario.json")
            main_baked.RESULTDB_PATH = os.path.join(baked_dir, "resultdb.json")
            main_mounted.SCENARIO_PATH = os.path.join(config_dir, "scenario.json")
            main_mounted.RESULTDB_PATH = os.path.join(runner_dir, "resultdb.json")
            main_map.SCENARIO_PATH = os.path.join(config_dir, "scenario.json")
            main_map.RESULTDB_SECRET_DIR = secret_dir
            try:
                self._run_entrypoint_with_stub_insert(main_baked, cap_baked)
                self._run_entrypoint_with_stub_insert(main_mounted, cap_mounted)
                self._run_entrypoint_with_stub_insert(main_map, cap_map)
            finally:
                main_baked.SCENARIO_PATH, main_baked.RESULTDB_PATH = real_baked
                main_mounted.SCENARIO_PATH, main_mounted.RESULTDB_PATH = real_mounted
                main_map.SCENARIO_PATH, main_map.RESULTDB_SECRET_DIR = real_map
        records = {
            "baked": cap_baked["record"],
            "mounted": cap_mounted["record"],
            "map": cap_map["record"],
        }
        for name, record in records.items():
            self._assert_record(record, stream, completed, mean_wait)
        self.assertEqual(records["baked"], records["mounted"])
        self.assertEqual(records["mounted"], records["map"])
        self.assertEqual(records["baked"]["effective_seed"], EXPECTED_EFFECTIVE_SEED)


if __name__ == "__main__":
    unittest.main()
