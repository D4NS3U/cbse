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

"""Runner Result DB client.

Connects to PostgreSQL through the database_endpoint dispatcher (shared
endpoint contract: classify, resolve, de-dup, fallback, 10-second shared
deadline, separate host/port, sslmode=disable), uses a 30-second statement
timeout, and in a SINGLE transaction obtains pg_advisory_xact_lock(0,
<scenario-id>), creates the scenario attempt table with IF NOT EXISTS,
verifies the exact required table shape, and appends one JSONB attempt row.

The table is append-only storage: every runner execution attempt performs a
plain insert of (replication_index, result) and creates a new row, including
a retry of the same replication index. The runner never selects a prior row,
updates, deletes, or requires a uniqueness constraint, trigger, stored
procedure, or other CBSE logic inside the user-owned Result DB; the
replication-index CHECK is the only table-level guard and Kubernetes
replacement is the execution retry.

After the CREATE, the existing table's shape is verified: id must be the
sequence-defaulted bigint primary key (the BIGSERIAL shape),
replication_index a non-null BIGINT carrying the exact non-negative CHECK,
and result a non-null JSONB, with no other columns. A legacy or
incompatible table is an actionable error with no insert; the runner never
runs ALTER TABLE, backfills legacy rows, or drops/recreates the table, and
it never silently continues.

The statement timeout, advisory lock, shape verification, and append insert
share one transaction because psycopg 3 closes the connection when a second
``with conn:`` transaction block opens after the first commits against
PostgreSQL 18.6, so the original two-transaction shape (lock+CREATE, then a
separate INSERT) fails with OperationalError("the connection is closed").
The pg_advisory_xact_lock still releases at the single transaction's commit,
so it continues to serialize concurrent first-use table creation for the
same scenario. A timeout or permission failure exits non-zero and consumes
the current Pod attempt. The runner performs no inner retry.
"""

import json

from database_endpoint import dispatcher

# Exact required attempt-table column shape, in ordinal position:
# (column_name, data_type, is_nullable, column_default predicate).
# The id column's default must be a sequence (the BIGSERIAL shape) so the
# plain append insert can omit it.
_SHAPE_QUERY = (
    "SELECT column_name, data_type, is_nullable, column_default "
    "FROM information_schema.columns "
    "WHERE table_schema = 'public' AND table_name = %s "
    "ORDER BY ordinal_position"
)
_PRIMARY_KEY_QUERY = (
    "SELECT a.attname "
    "FROM pg_index i "
    "JOIN pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = ANY(i.indkey) "
    "WHERE i.indisprimary AND i.indrelid = %s::regclass "
    "ORDER BY a.attnum"
)
_CHECK_CONSTRAINT_QUERY = (
    "SELECT pg_get_constraintdef(con.oid) "
    "FROM pg_constraint con "
    "WHERE con.conrelid = %s::regclass AND con.contype = 'c' "
    "ORDER BY con.conname"
)

# The exact required non-negative replication-index CHECK predicate. The
# catalog renders the constraint definition with redundant parentheses
# (e.g. "CHECK ((replication_index >= 0))"), so the definition is reduced
# to its predicate before the exact comparison.
_REQUIRED_CHECK_PREDICATE = "replication_index >= 0"


def _check_predicate(definition):
    """Reduce a pg_get_constraintdef CHECK definition to its bare predicate.

    "CHECK ((replication_index >= 0))" -> "replication_index >= 0". Returns
    None when the definition is not a CHECK definition.
    """
    if not definition.startswith("CHECK (") or not definition.endswith(")"):
        return None
    inner = definition[len("CHECK ("):-1]
    while inner.startswith("(") and inner.endswith(")"):
        inner = inner[1:-1]
    return inner.strip()


def _connect(db_config, deadline=None):
    """Dial the Result DB through the shared endpoint contract and return a psycopg connection."""
    import psycopg  # imported lazily so the module's SQL/table logic is testable without the driver

    def connector(host, port, user, password, dbname, timeout):
        connect_timeout = int(timeout) if int(timeout) >= 1 else 1
        return psycopg.connect(
            host=host,
            port=port,
            user=user,
            password=password,
            dbname=dbname,
            sslmode="disable",
            connect_timeout=connect_timeout,
        )

    ep = {
        "host": db_config["host"],
        "port": int(db_config["port"]),
        "user": db_config["user"],
        "password": db_config["password"],
        "dbname": db_config["dbname"],
    }
    result = dispatcher.dial(ep, connector=connector, deadline=deadline)
    return result["conn"]


def _table_name(scenario_id):
    return "scenario_{}_results".format(int(scenario_id))


def _shape_error(table, reason):
    return RuntimeError(
        "result table {} has an incompatible shape: {}. The runner does not "
        "alter, backfill, drop, or recreate legacy or incompatible result "
        "tables; destroy and recreate the Result DB installation (the "
        "pre-release schema break has no migration path) and re-run the "
        "scenario.".format(table, reason)
    )


def _verify_table_shape(cur, table):
    """Verify the exact required attempt-table shape after CREATE.

    The table must expose exactly:

    - ``id BIGSERIAL PRIMARY KEY`` (a sequence-defaulted, non-null bigint
      primary key),
    - ``replication_index BIGINT NOT NULL CHECK (replication_index >= 0)``,
    - ``result JSONB NOT NULL``.

    A legacy or incompatible table raises an actionable RuntimeError; no
    statement other than these read-only shape queries is issued and no
    ALTER/backfill/drop/recreate is ever performed.
    """
    cur.execute(_SHAPE_QUERY, (table,))
    columns = []
    for name, data_type, nullable, default in cur.fetchall():
        if name == "id":
            if not (default or "").startswith("nextval("):
                raise _shape_error(
                    table,
                    "id is not the BIGSERIAL shape (missing sequence default; "
                    "got default {!r})".format(default),
                )
            default = "sequence"
        columns.append((name, data_type, nullable, default))
    expected_columns = [
        ("id", "bigint", "NO", "sequence"),
        ("replication_index", "bigint", "NO", None),
        ("result", "jsonb", "NO", None),
    ]
    if columns != expected_columns:
        raise _shape_error(
            table,
            "columns {} do not match the required shape (id bigint NOT NULL "
            "with a sequence default, replication_index bigint NOT NULL, "
            "result jsonb NOT NULL)".format(
                [(c[0], c[1], c[2]) for c in columns]
            ),
        )

    cur.execute(_PRIMARY_KEY_QUERY, (table,))
    primary_key = [row[0] for row in cur.fetchall()]
    if primary_key != ["id"]:
        raise _shape_error(
            table, "primary key {} is not exactly the id column".format(primary_key)
        )

    cur.execute(_CHECK_CONSTRAINT_QUERY, (table,))
    predicates = []
    for (definition,) in cur.fetchall():
        predicate = _check_predicate(definition)
        if predicate is None:
            predicates.append(definition)
        else:
            predicates.append(predicate)
    if predicates != [_REQUIRED_CHECK_PREDICATE]:
        raise _shape_error(
            table,
            "check constraints {} are not exactly the non-negative "
            "replication_index CHECK".format(predicates),
        )


def insert(scenario_id, result_obj, db_config):
    """Append one attempt row to the scenario result table.

    Connects, sets the statement timeout, creates the scenario table under
    the advisory lock, verifies the exact required table shape, and performs
    a plain append-only insert of (replication_index, result). Every call
    creates a new row; a retry of the same replication index appends another
    row. The statement timeout, advisory lock, shape verification, and
    insert run in a SINGLE transaction (see the module docstring for the
    psycopg 3 / PostgreSQL 18.6 single-transaction rationale).

    The record's replication_index must be a non-negative integer (the
    global replication index from the runtime StreamDescriptor); anything
    else fails before any statement runs.
    """
    if "replication_index" not in result_obj:
        raise ValueError(
            "result record is missing the replication_index provenance field"
        )
    replication_index = result_obj["replication_index"]
    if type(replication_index) is not int or replication_index < 0:
        raise ValueError(
            "replication_index must be a non-negative integer, got {!r}".format(
                replication_index
            )
        )
    conn = _connect(db_config)
    try:
        table = _table_name(scenario_id)
        with conn:
            with conn.cursor() as cur:
                cur.execute("SET statement_timeout = 30000")
                cur.execute("SELECT pg_advisory_xact_lock(0, %s)", (int(scenario_id),))
                cur.execute(
                    "CREATE TABLE IF NOT EXISTS {table} ("
                    "id BIGSERIAL PRIMARY KEY, "
                    "replication_index BIGINT NOT NULL CHECK (replication_index >= 0), "
                    "result JSONB NOT NULL)".format(table=table)
                )
                _verify_table_shape(cur, table)
                cur.execute(
                    "INSERT INTO {table} (replication_index, result) VALUES (%s, %s)".format(
                        table=table
                    ),
                    (replication_index, json.dumps(result_obj)),
                )
    finally:
        conn.close()
