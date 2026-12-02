// Copyright 2025-2026 Daniel Seufferth
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Package resultdb implements the reference PostProcessingService's read-only
// Scenario Result Database client. It owns the mounted connection Secret
// parsing (host, port, dbname, user, password — always sslmode=disable, no
// sslmode key), the single schema-qualified parameterized-free SQL statement
// that selects a scenario's cumulative attempt rows across every completed
// Job/wave, the 30-second statement timeout, and the typed attempt record
// (row identity, global replication index, complete JSONB payload) that the
// evaluation package normalizes into logical observations before KPI
// extraction.
//
// The PPS is the sole Result DB reader and only ever issues SELECTs: it
// never writes the Result DB and never touches the Core DB.
//
// The fetch is transport-agnostic: the caller supplies a Connector that
// returns a query-capable Conn so the package is independently testable
// without a real PostgreSQL driver. The real pgx connector lives in pgx.go in
// this package. Fetch failures are returned to the caller, which leaves the
// evaluation request unacknowledged (NAK) for JetStream redelivery; there is
// no built-in retry, mirroring the translator's taxonomy where the transport
// retry is the message redelivery.
package resultdb

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// DatabaseConfig is the exact set of PostgreSQL connection fields the PPS
// reads from the mounted Result DB connection Secret: host, port, dbname,
// user, and password. The PPS always sets sslmode=disable when connecting;
// the Secret carries no sslmode field.
type DatabaseConfig struct {
	Host     string
	Port     int
	DBName   string
	User     string
	Password string
}

// Validate reports whether all five fields are present and the port is in the
// valid TCP range. The PPS calls this at startup before handling any request
// and rejects missing or malformed values.
func (c DatabaseConfig) Validate() error {
	if c.Host == "" {
		return fmt.Errorf("result database connection field host is empty")
	}
	if c.Port < 1 || c.Port > 65535 {
		return fmt.Errorf("result database connection field port %d is outside 1..65535", c.Port)
	}
	if c.DBName == "" {
		return fmt.Errorf("result database connection field dbname is empty")
	}
	if c.User == "" {
		return fmt.Errorf("result database connection field user is empty")
	}
	if c.Password == "" {
		return fmt.Errorf("result database connection field password is empty")
	}
	return nil
}

// LoadSecret reads the five connection files from dir (the mounted Result DB
// connection Secret) and returns the validated DatabaseConfig. An empty file
// or a missing file is an error.
func LoadSecret(dir string) (DatabaseConfig, error) {
	var c DatabaseConfig
	if dir == "" {
		return c, fmt.Errorf("result database connection directory is empty")
	}
	host, err := readKey(dir, "host")
	if err != nil {
		return c, err
	}
	portStr, err := readKey(dir, "port")
	if err != nil {
		return c, err
	}
	dbname, err := readKey(dir, "dbname")
	if err != nil {
		return c, err
	}
	user, err := readKey(dir, "user")
	if err != nil {
		return c, err
	}
	password, err := readKey(dir, "password")
	if err != nil {
		return c, err
	}
	port, err := strconv.Atoi(strings.TrimSpace(portStr))
	if err != nil {
		return c, fmt.Errorf("result database port %q is not an integer", portStr)
	}
	c = DatabaseConfig{Host: host, Port: port, DBName: dbname, User: user, Password: password}
	if err := c.Validate(); err != nil {
		return c, err
	}
	return c, nil
}

// readKey reads and trims a single connection file. An empty value is an
// error.
func readKey(dir, key string) (string, error) {
	data, err := os.ReadFile(filepath.Join(dir, key))
	if err != nil {
		return "", fmt.Errorf("read %s: %w", key, err)
	}
	v := strings.TrimSpace(string(data))
	if v == "" {
		return "", fmt.Errorf("%s is empty", key)
	}
	return v, nil
}

// Conn is the query-capable PostgreSQL connection the fetch uses for one
// evaluation.
type Conn interface {
	// Exec executes a statement that does not return rows.
	Exec(ctx context.Context, sql string, args ...any) error
	// Query executes a statement that returns rows.
	Query(ctx context.Context, sql string, args ...any) (Rows, error)
	// Close releases the connection.
	Close(ctx context.Context) error
}

// Rows is the row-set returned by Conn.Query.
type Rows interface {
	Next() bool
	Scan(dest ...any) error
	Close() error
	Err() error
}

// Connector opens a query-capable PostgreSQL connection to the configured
// Result DB endpoint.
type Connector interface {
	Connect(ctx context.Context, host string, port int32, user, password, dbname string) (Conn, error)
}

// Attempt is one stored execution attempt of the scenario's result table:
// the row identity, the global replication index, and the complete JSONB
// payload.
type Attempt struct {
	// ID is the row identity (BIGSERIAL). It orders and audits attempts;
	// it is never a statistical identity or a winner-selection rule.
	ID int64
	// ReplicationIndex is the global replication index the runner
	// persisted (>= 0); it is the logical identity of the observation.
	ReplicationIndex int64
	// Result is the attempt's complete JSONB payload, verbatim.
	Result []byte
}

// FetchResult is the validated observation set of a successful fetch.
type FetchResult struct {
	// Attempts are every stored execution attempt of the scenario across
	// all completed Jobs/waves (the cumulative sample), in exact
	// (replication_index ASC, id ASC) order.
	Attempts []Attempt
}

// statementTimeout is the per-statement timeout applied before the result
// query, mirroring the runner's 30-second statement-timeout discipline.
const statementTimeout = 30 * time.Second

// ResultTableName returns the scenario's result table name:
// scenario_<scenario-id>_results. scenarioID must be positive; the caller
// validates the request scenario id before calling.
func ResultTableName(scenarioID int64) string {
	return fmt.Sprintf("scenario_%d_results", scenarioID)
}

// Fetch reads every stored execution attempt of the scenario's result table
// from the Scenario Result Database, cumulatively across all completed
// Jobs/waves (it never filters to the most recently finished Job or current
// round). It connects through the supplied connector (the mounted Secret's
// endpoint), sets the 30-second statement timeout, and selects the attempt
// identity and logical identity with
//
//	SELECT id, replication_index, result
//	FROM public.scenario_<id>_results
//	ORDER BY replication_index ASC, id ASC
//
// exposing the typed attempt records to the evaluation package. An empty
// table returns an empty-attempt result without error.
func Fetch(ctx context.Context, ep DatabaseConfig, scenarioID int64, connector Connector) (FetchResult, error) {
	if scenarioID <= 0 {
		return FetchResult{}, fmt.Errorf("result db fetch: scenario id %d must be > 0", scenarioID)
	}
	conn, err := connector.Connect(ctx, ep.Host, int32(ep.Port), ep.User, ep.Password, ep.DBName)
	if err != nil {
		return FetchResult{}, fmt.Errorf("result db connect: %w", err)
	}
	defer conn.Close(ctx)

	if err := conn.Exec(ctx, fmt.Sprintf("SET statement_timeout = '%d'", int(statementTimeout/time.Millisecond))); err != nil {
		return FetchResult{}, fmt.Errorf("result db set statement_timeout: %w", err)
	}

	sql := "SELECT id, replication_index, result FROM " + "public." + ResultTableName(scenarioID) +
		" ORDER BY replication_index ASC, id ASC"
	rows, err := conn.Query(ctx, sql)
	if err != nil {
		return FetchResult{}, fmt.Errorf("result db query: %w", err)
	}
	defer rows.Close()

	res := FetchResult{Attempts: []Attempt{}}
	for rows.Next() {
		var attempt Attempt
		if err := rows.Scan(&attempt.ID, &attempt.ReplicationIndex, &attempt.Result); err != nil {
			return FetchResult{}, fmt.Errorf("result db scan: %w", err)
		}
		res.Attempts = append(res.Attempts, attempt)
	}
	if err := rows.Err(); err != nil {
		return FetchResult{}, fmt.Errorf("result db rows: %w", err)
	}
	return res, nil
}
