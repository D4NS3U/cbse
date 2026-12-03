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

"""Unit tests for the runner Result DB client SQL/transaction structure.

These validate the validated table-name derivation, the 30-second statement
timeout, the advisory-lock + CREATE TABLE IF NOT EXISTS with the exact
append-only attempt shape, the post-CREATE shape verification, the plain
append-only insert of (replication_index, result) that creates a new row per
attempt (including a same-index retry), the single-transaction structure,
and connection close -- all against a fake connection, so no psycopg or
PostgreSQL is required. The concurrent advisory-lock serialization is
verified against a real database in the smoke tier.
"""

import json
import unittest

import resultdb

DB_CONFIG = {"host": "h", "port": 5432, "user": "u", "password": "p", "dbname": "d"}

# The exact required attempt-table shape for scenario_7_results, as the
# information_schema / pg_catalog shape queries report it.
REQUIRED_SHAPE_ROWS = [
    ("id", "bigint", "NO", "nextval('scenario_7_results_id_seq'::regclass)"),
    ("replication_index", "bigint", "NO", None),
    ("result", "jsonb", "NO", None),
]
REQUIRED_PRIMARY_KEY_ROWS = [("id",)]
# PostgreSQL renders the CHECK definition from the exact DDL with redundant
# parentheses; the verification reduces it to the bare predicate.
REQUIRED_CHECK_ROWS = [("CHECK ((replication_index >= 0))",)]

# The pre-D4 legacy table: id + result only, no replication_index.
LEGACY_SHAPE_ROWS = [
    ("id", "bigint", "NO", "nextval('scenario_7_results_id_seq'::regclass)"),
    ("result", "jsonb", "NO", None),
]


class FakeCursor:
    def __init__(self, conn):
        self.conn = conn

    def execute(self, sql, params=None):
        self.conn.all_executed.append((sql, params))
        self.conn.last_sql = sql

    def fetchall(self):
        sql = self.conn.last_sql
        if "information_schema.columns" in sql:
            return self.conn.shape_rows
        if "indisprimary" in sql:
            return self.conn.primary_key_rows
        if "pg_get_constraintdef" in sql:
            return self.conn.check_rows
        return []

    def __enter__(self):
        return self

    def __exit__(self, *a):
        return False


class FakeConn:
    """A connection whose shape queries serve the configured (or the exact
    required) table shape."""

    def __init__(
        self,
        shape_rows=None,
        primary_key_rows=None,
        check_rows=None,
    ):
        self.all_executed = []
        self.last_sql = None
        self.closed = False
        self.transactions = 0
        self.shape_rows = (
            list(REQUIRED_SHAPE_ROWS) if shape_rows is None else shape_rows
        )
        self.primary_key_rows = (
            list(REQUIRED_PRIMARY_KEY_ROWS) if primary_key_rows is None else primary_key_rows
        )
        self.check_rows = (
            list(REQUIRED_CHECK_ROWS) if check_rows is None else check_rows
        )

    def cursor(self):
        return FakeCursor(self)

    def close(self):
        self.closed = True

    def __enter__(self):
        self.transactions += 1
        return self

    def __exit__(self, *a):
        return False


def _record(replication_index):
    return {
        "parameterset_id": 5,
        "arrival_rate": 10,
        "service_rate": 12,
        "run_duration": 100,
        "root_seed": 123456789,
        "scenario_seed": 1001,
        "replication_index": replication_index,
        "effective_seed": 9222561881609104404,
        "seed_derivation": "cbse-sha256-u63-v1",
        "rng_algorithm": "python-random-mt19937",
        "completed_customers": 8,
        "mean_wait_time": 0.25,
    }


class TestResultDBSQL(unittest.TestCase):
    def setUp(self):
        self.conn = FakeConn()
        self._orig_connect = resultdb._connect
        resultdb._connect = lambda db_config, deadline=None: self.conn

    def tearDown(self):
        resultdb._connect = self._orig_connect

    def _inserts(self):
        return [
            e
            for e in self.conn.all_executed
            if e[0].startswith("INSERT INTO scenario_7_results")
        ]

    def test_table_name(self):
        self.assertEqual(resultdb._table_name(7), "scenario_7_results")
        self.assertEqual(resultdb._table_name("7"), "scenario_7_results")

    def test_insert_sets_statement_timeout(self):
        resultdb.insert(7, _record(0), DB_CONFIG)
        sqls = [s for s, _ in self.conn.all_executed]
        self.assertIn("SET statement_timeout = 30000", sqls)

    def test_insert_advisory_lock_and_exact_create_table_one_transaction(self):
        resultdb.insert(7, _record(0), DB_CONFIG)
        lock = [
            e
            for e in self.conn.all_executed
            if e[0].startswith("SELECT pg_advisory_xact_lock")
        ]
        self.assertEqual(len(lock), 1)
        self.assertEqual(lock[0][1], (7,))
        create = [
            e
            for e in self.conn.all_executed
            if e[0].startswith("CREATE TABLE IF NOT EXISTS scenario_7_results")
        ]
        self.assertEqual(len(create), 1)
        sql = create[0][0]
        self.assertIn("id BIGSERIAL PRIMARY KEY", sql)
        self.assertIn("replication_index BIGINT NOT NULL CHECK (replication_index >= 0)", sql)
        self.assertIn("result JSONB NOT NULL", sql)
        # No uniqueness constraint, trigger, or stored-procedure construct.
        for forbidden in ("UNIQUE", "ON CONFLICT", "CREATE TRIGGER", "CREATE FUNCTION"):
            self.assertNotIn(forbidden, sql)

    def test_insert_uses_single_transaction(self):
        resultdb.insert(7, _record(0), DB_CONFIG)
        # The statement timeout, advisory lock, CREATE TABLE, shape
        # verification, and INSERT run in a SINGLE `with conn:` transaction.
        # psycopg 3 closes the connection when a second `with conn:` block
        # opens after the first commits against PostgreSQL 18.6, so a single
        # transaction keeps the connection alive across the whole write
        # while the pg_advisory_xact_lock still releases at that
        # transaction's commit.
        self.assertEqual(self.conn.transactions, 1)

    def test_insert_appends_replication_index_and_result(self):
        resultdb.insert(7, _record(37), DB_CONFIG)
        ins = self._inserts()
        self.assertEqual(len(ins), 1)
        self.assertEqual(ins[0][1], (37, json.dumps(_record(37))))

    def test_same_index_retry_appends_another_row(self):
        # Two attempts of the same replication index (a Kubernetes
        # replacement retry) each perform a plain append-only insert; no
        # select-before-insert, update, delete, or ON CONFLICT anywhere.
        resultdb.insert(7, _record(37), DB_CONFIG)
        resultdb.insert(7, _record(37), DB_CONFIG)
        self.assertEqual(len(self._inserts()), 2)
        for sql, _ in self.conn.all_executed:
            for forbidden in ("UPDATE ", "DELETE ", "ON CONFLICT"):
                self.assertNotIn(forbidden, sql, sql)
        # The insert never consults prior rows: the only SELECTs are the
        # advisory lock and the read-only shape verification.
        selects = [
            s for s, _ in self.conn.all_executed if s.strip().upper().startswith("SELECT")
        ]
        self.assertEqual(len(selects), 2 * (1 + 3))  # lock + 3 shape queries x 2
        for sql in selects:
            self.assertTrue(
                sql.startswith("SELECT pg_advisory_xact_lock")
                or "information_schema.columns" in sql
                or "indisprimary" in sql
                or "pg_get_constraintdef" in sql,
                sql,
            )

    def test_different_indices_create_distinct_attempt_inserts(self):
        resultdb.insert(7, _record(0), DB_CONFIG)
        resultdb.insert(7, _record(1), DB_CONFIG)
        resultdb.insert(7, _record(2), DB_CONFIG)
        self.assertEqual([i[1][0] for i in self._inserts()], [0, 1, 2])

    def test_insert_closes_connection(self):
        resultdb.insert(7, _record(0), DB_CONFIG)
        self.assertTrue(self.conn.closed)

    # -- replication_index input validation ---------------------------------

    def test_negative_index_rejected_before_any_statement(self):
        with self.assertRaises(ValueError) as caught:
            resultdb.insert(7, _record(-1), DB_CONFIG)
        self.assertIn("non-negative", str(caught.exception))
        self.assertEqual(self.conn.all_executed, [])

    def test_non_integer_index_rejected_before_any_statement(self):
        for bad in ("37", None, 3.5, True):
            with self.subTest(bad=bad):
                with self.assertRaises(ValueError):
                    resultdb.insert(7, _record(bad), DB_CONFIG)
                self.assertEqual(self.conn.all_executed, [])

    def test_missing_index_rejected_before_any_statement(self):
        rec = _record(0)
        del rec["replication_index"]
        with self.assertRaises(ValueError) as caught:
            resultdb.insert(7, rec, DB_CONFIG)
        self.assertIn("replication_index", str(caught.exception))
        self.assertEqual(self.conn.all_executed, [])

    # -- post-CREATE shape verification --------------------------------------

    def test_verifies_exact_shape_after_create(self):
        resultdb.insert(7, _record(0), DB_CONFIG)
        shape_selects = [
            s
            for s, _ in self.conn.all_executed
            if "information_schema.columns" in s
            or "indisprimary" in s
            or "pg_get_constraintdef" in s
        ]
        self.assertEqual(len(shape_selects), 3)
        # The shape verification runs after the CREATE and before the INSERT.
        order = [
            "CREATE TABLE IF NOT EXISTS scenario_7_results",
            "information_schema.columns",
            "INSERT INTO scenario_7_results",
        ]
        positions = []
        for marker in order:
            positions.append(
                next(
                    i
                    for i, (s, _) in enumerate(self.conn.all_executed)
                    if marker in s
                )
            )
        self.assertEqual(positions, sorted(positions))

    def test_legacy_table_fails_without_insert_or_alteration(self):
        self.conn.shape_rows = list(LEGACY_SHAPE_ROWS)
        with self.assertRaises(RuntimeError) as caught:
            resultdb.insert(7, _record(0), DB_CONFIG)
        message = str(caught.exception)
        self.assertIn("scenario_7_results", message)
        self.assertIn("incompatible shape", message)
        # Actionable: no insert was attempted, and nothing altered, backfilled,
        # dropped, or recreated the table.
        self.assertEqual(self._inserts(), [])
        for sql, _ in self.conn.all_executed:
            for forbidden in ("ALTER TABLE", "UPDATE ", "DELETE ", "DROP TABLE", "TRUNCATE"):
                self.assertNotIn(forbidden, sql, sql)

    def test_incompatible_column_type_fails(self):
        self.conn.shape_rows = [
            ("id", "bigint", "NO", "nextval('scenario_7_results_id_seq'::regclass)"),
            ("replication_index", "integer", "NO", None),
            ("result", "jsonb", "NO", None),
        ]
        with self.assertRaises(RuntimeError) as caught:
            resultdb.insert(7, _record(0), DB_CONFIG)
        self.assertIn("incompatible shape", str(caught.exception))
        self.assertEqual(self._inserts(), [])

    def test_nullable_replication_index_fails(self):
        self.conn.shape_rows = [
            ("id", "bigint", "NO", "nextval('scenario_7_results_id_seq'::regclass)"),
            ("replication_index", "bigint", "YES", None),
            ("result", "jsonb", "NO", None),
        ]
        with self.assertRaises(RuntimeError):
            resultdb.insert(7, _record(0), DB_CONFIG)
        self.assertEqual(self._inserts(), [])

    def test_result_column_must_be_jsonb_not_null(self):
        for variant in (
            [("id", "bigint", "NO", "nextval('scenario_7_results_id_seq'::regclass)"),
             ("replication_index", "bigint", "NO", None),
             ("result", "json", "NO", None)],
            [("id", "bigint", "NO", "nextval('scenario_7_results_id_seq'::regclass)"),
             ("replication_index", "bigint", "NO", None),
             ("result", "jsonb", "YES", None)],
        ):
            with self.subTest(variant=variant[2][1]):
                self.conn.shape_rows = [tuple(c) for c in variant]
                with self.assertRaises(RuntimeError):
                    resultdb.insert(7, _record(0), DB_CONFIG)
                self.assertEqual(self._inserts(), [])

    def test_extra_column_fails(self):
        self.conn.shape_rows = [
            ("id", "bigint", "NO", "nextval('scenario_7_results_id_seq'::regclass)"),
            ("replication_index", "bigint", "NO", None),
            ("result", "jsonb", "NO", None),
            ("hostname", "text", "YES", None),
        ]
        with self.assertRaises(RuntimeError):
            resultdb.insert(7, _record(0), DB_CONFIG)
        self.assertEqual(self._inserts(), [])

    def test_missing_primary_key_fails(self):
        self.conn.primary_key_rows = []
        with self.assertRaises(RuntimeError) as caught:
            resultdb.insert(7, _record(0), DB_CONFIG)
        self.assertIn("primary key", str(caught.exception))
        self.assertEqual(self._inserts(), [])

    def test_wrong_primary_key_column_fails(self):
        self.conn.primary_key_rows = [("result",)]
        with self.assertRaises(RuntimeError):
            resultdb.insert(7, _record(0), DB_CONFIG)
        self.assertEqual(self._inserts(), [])

    def test_id_without_sequence_default_fails(self):
        self.conn.shape_rows = [
            ("id", "bigint", "NO", None),
            ("replication_index", "bigint", "NO", None),
            ("result", "jsonb", "NO", None),
        ]
        with self.assertRaises(RuntimeError) as caught:
            resultdb.insert(7, _record(0), DB_CONFIG)
        self.assertIn("BIGSERIAL", str(caught.exception))
        self.assertEqual(self._inserts(), [])

    def test_missing_non_negative_check_fails(self):
        self.conn.check_rows = []
        with self.assertRaises(RuntimeError) as caught:
            resultdb.insert(7, _record(0), DB_CONFIG)
        self.assertIn("replication_index", str(caught.exception))
        self.assertEqual(self._inserts(), [])

    def test_single_parenthesis_check_rendering_is_accepted(self):
        # The same constraint definition without the catalog's redundant
        # parentheses reduces to the same required predicate.
        self.conn.check_rows = [("CHECK (replication_index >= 0)",)]
        resultdb.insert(7, _record(0), DB_CONFIG)
        self.assertEqual(len(self._inserts()), 1)

    def test_wrong_check_constraint_fails(self):
        self.conn.check_rows = [("CHECK ((replication_index > 0))",)]
        with self.assertRaises(RuntimeError):
            resultdb.insert(7, _record(0), DB_CONFIG)
        self.assertEqual(self._inserts(), [])


if __name__ == "__main__":
    unittest.main()
