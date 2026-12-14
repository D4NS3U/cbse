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

// Package recipestore is the reference ExperimentalDesignService's design
// layer writer over the experiment's Scenario Detail Database. It owns the
// startup self-provision of the canonical six-object schema (the four
// per-parameter entry tables, the recipes locator table, and the
// simulation_parameters view — the ruled R2/R3 DDL, run verbatim), the entry
// CRUD and recipe locator rows, the single-transaction save, the EDS id
// assignment (MAX(id)+1 with the floor 5; ids 1-4 are the read-only
// reference baseline and are refused on every write), and the view reads the
// API surfaces.
//
// The store is the EDS's only write surface: it writes exactly the entry
// tables and the recipes table, never the view (it is a view), never ids
// 1-4, and never any other schema or table. The Result DB is out of reach
// entirely.
//
// The fetch and write paths are transport-agnostic: the caller supplies a
// Connector that returns a query-capable Conn so the package is
// independently testable without a real PostgreSQL driver. The real pgx
// connector lives in pgx.go in this package.
package recipestore

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/D4NS3U/cbse/component-templates/experimental-design-service/internal/wire"
)

// The four varyable parameters of the reference simulation, by their literal
// table names (ruled R2).
const (
	ParamArrivalRate  = "arrival_rate"
	ParamServiceRate  = "service_rate"
	ParamRunDuration  = "run_duration"
	ParamScenarioSeed = "scenario_seed"
)

// allParameters is the fixed parameter set, in canonical order.
var allParameters = []string{ParamArrivalRate, ParamServiceRate, ParamRunDuration, ParamScenarioSeed}

// ErrReservedID is the clean refusal for any write targeting ids 1-4: the
// seeded reference baseline is read-only in all five tables and the EDS
// id-space starts at 5 in every table.
var ErrReservedID = errors.New("ids 1-4 are the read-only reference baseline; the EDS id-space starts at 5")

// The canonical six-object DDL (ruled R2/R3, pinned in FEATURE.md). E1's
// startup self-provision runs exactly these statements; against a
// pre-created matching schema (the seeded reference image, or a
// user-pre-created host schema) every statement is idempotent: the tables
// by the IF NOT EXISTS form, the view by OR REPLACE (the only valid
// idempotent view form in PostgreSQL — CREATE VIEW IF NOT EXISTS does not
// exist; verified live against the locked postgres image).
//
// The scenario_seed entry table is BIGINT end to end (id and value):
// the accepted scenario-seed range is 0..9223372036854775807, so the
// locator FK and the view projection are BIGINT as well.
const (
	ddlArrivalRate  = "CREATE TABLE IF NOT EXISTS public.arrival_rate (id INTEGER PRIMARY KEY CHECK (id > 0), value INTEGER NOT NULL CHECK (value > 0));"
	ddlServiceRate  = "CREATE TABLE IF NOT EXISTS public.service_rate (id INTEGER PRIMARY KEY CHECK (id > 0), value INTEGER NOT NULL CHECK (value > 0));"
	ddlRunDuration  = "CREATE TABLE IF NOT EXISTS public.run_duration (id INTEGER PRIMARY KEY CHECK (id > 0), value INTEGER NOT NULL CHECK (value > 0));"
	ddlScenarioSeed = "CREATE TABLE IF NOT EXISTS public.scenario_seed (id BIGINT PRIMARY KEY CHECK (id > 0), value BIGINT NOT NULL CHECK (value >= 0));"
	ddlRecipes      = "CREATE TABLE IF NOT EXISTS public.recipes (\n" +
		"    parameterset_id INTEGER PRIMARY KEY CHECK (parameterset_id > 0),\n" +
		"    arrival_rate_id INTEGER NOT NULL REFERENCES public.arrival_rate(id),\n" +
		"    service_rate_id INTEGER NOT NULL REFERENCES public.service_rate(id),\n" +
		"    run_duration_id INTEGER NOT NULL REFERENCES public.run_duration(id),\n" +
		"    scenario_seed_id BIGINT NOT NULL REFERENCES public.scenario_seed(id),\n" +
		"    artifact_mode TEXT NOT NULL DEFAULT 'image' CHECK (artifact_mode IN ('image', 'configmap', 'both'))\n" +
		");"
	ddlView = "CREATE OR REPLACE VIEW public.simulation_parameters AS\n" +
		"    SELECT r.parameterset_id,\n" +
		"           a.value AS arrival_rate,\n" +
		"           s.value AS service_rate,\n" +
		"           d.value AS run_duration,\n" +
		"           p.value AS scenario_seed\n" +
		"    FROM public.recipes r\n" +
		"    JOIN public.arrival_rate a ON a.id = r.arrival_rate_id\n" +
		"    JOIN public.service_rate  s ON s.id = r.service_rate_id\n" +
		"    JOIN public.run_duration  d ON d.id = r.run_duration_id\n" +
		"    JOIN public.scenario_seed p ON p.id = r.scenario_seed_id;"
)

// canonicalDDL is the self-provision statement list in dependency order.
var canonicalDDL = []string{
	ddlArrivalRate,
	ddlServiceRate,
	ddlRunDuration,
	ddlScenarioSeed,
	ddlRecipes,
	ddlView,
}

// Entry is one design entry: a value in one of the four per-parameter
// tables, addressed by its EDS-assigned id. Value is int64 so the
// scenario_seed domain (0..9223372036854775807) is representable.
type Entry struct {
	Parameter string
	ID        int
	Value     int64
}

// Recipe is one recipe locator row: one FK per parameter locating the entry
// rows the scenario resolves against. ScenarioSeedID is int64: the
// scenario_seed entry table's id column is BIGINT. ArtifactMode is the
// recipe's artifact output mode (image, configmap, or both; the EDS API
// resolves an omitted value to image at creation, and the store refuses
// anything outside the three-value domain).
type Recipe struct {
	ParametersetID int
	ArrivalRateID  int
	ServiceRateID  int
	RunDurationID  int
	ScenarioSeedID int64
	ArtifactMode   string
}

// ViewRow is one row of the simulation_parameters view projection:
// parameterset_id, arrival_rate, service_rate, run_duration, scenario_seed.
// ScenarioSeed is int64: the view projects the BIGINT scenario_seed value.
type ViewRow struct {
	ParametersetID int
	ArrivalRate    int
	ServiceRate    int
	RunDuration    int
	ScenarioSeed   int64
}

// Rows is the row-set returned by Conn.Query and Tx.Query.
type Rows interface {
	Next() bool
	Scan(dest ...any) error
	Close() error
	Err() error
}

// Tx is the transactional scope the single-transaction save runs in.
type Tx interface {
	Exec(ctx context.Context, sql string, args ...any) error
	Query(ctx context.Context, sql string, args ...any) (Rows, error)
	Commit(ctx context.Context) error
	Rollback(ctx context.Context) error
}

// Conn is the query-capable PostgreSQL connection the store uses.
type Conn interface {
	Exec(ctx context.Context, sql string, args ...any) error
	Query(ctx context.Context, sql string, args ...any) (Rows, error)
	Begin(ctx context.Context) (Tx, error)
	Close(ctx context.Context) error
}

// Connector opens a query-capable PostgreSQL connection.
type Connector interface {
	Connect(ctx context.Context, host string, port int32, user, password, dbname string) (Conn, error)
}

// Store is the design layer writer bound to a Detail DB endpoint and
// connector.
type Store struct {
	Host      string
	Port      int32
	User      string
	Password  string
	DBName    string
	connector Connector
}

// New returns a Store over the given endpoint fields and connector.
func New(host string, port int32, user, password, dbname string, connector Connector) *Store {
	return &Store{Host: host, Port: port, User: user, Password: password, DBName: dbname, connector: connector}
}

// open connects to the Detail DB.
func (s *Store) open(ctx context.Context) (Conn, error) {
	if s.connector == nil {
		return nil, errors.New("recipestore: nil connector")
	}
	return s.connector.Connect(ctx, s.Host, s.Port, s.User, s.Password, s.DBName)
}

// parameterTable maps a parameter name to its entry table.
func parameterTable(parameter string) (string, error) {
	for _, p := range allParameters {
		if p == parameter {
			return p, nil
		}
	}
	return "", fmt.Errorf("parameter %q must be one of %s", parameter, strings.Join(allParameters, ", "))
}

// ValueDomain applies the DDL CHECKs as the API-level domain rule:
// arrival_rate/service_rate/run_duration are positive integers, scenario_seed
// is an integer in 0..9223372036854775807 (BIGINT). It also rejects an
// unknown parameter name.
func ValueDomain(parameter string, value int64) error {
	if _, err := parameterTable(parameter); err != nil {
		return err
	}
	if parameter == ParamScenarioSeed {
		if value < 0 {
			return fmt.Errorf("scenario_seed value %d must be >= 0", value)
		}
		return nil
	}
	if value <= 0 {
		return fmt.Errorf("%s value %d must be > 0", parameter, value)
	}
	return nil
}

// writableID refuses any write targeting ids 1-4 in any of the five tables
// (the read-only reference baseline).
func writableID(id int) error {
	if id < 5 {
		return fmt.Errorf("%w: id %d", ErrReservedID, id)
	}
	return nil
}

// EnsureSchema executes the canonical six-object DDL at startup and then
// verifies the recipes table against the canonical column contract (the
// parity check). Against a pre-created matching schema every statement is a
// no-op (both delivery branches — the seeded reference image and a
// user-pre-created host schema — work); the Result DB is never touched.
//
// Fresh development installs only: the recipes table is born with the
// artifact_mode column from this DDL. There is deliberately no ALTER
// migration or destructive reset: a pre-existing recipes table that lacks
// the column (or otherwise deviates from the canonical contract) fails
// startup with an actionable diagnostic. The operator reinstalls the Detail
// DB with fresh storage; this store never mutates incompatible storage.
func (s *Store) EnsureSchema(ctx context.Context) error {
	conn, err := s.open(ctx)
	if err != nil {
		return fmt.Errorf("recipestore: connect: %w", err)
	}
	defer conn.Close(ctx)
	for _, ddl := range canonicalDDL {
		if err := conn.Exec(ctx, ddl); err != nil {
			return fmt.Errorf("recipestore: self-provision %q: %w", ddl, err)
		}
	}
	return s.validateRecipesTable(ctx, conn)
}

// canonicalRecipesColumns is the exact recipes column contract the parity
// check enforces: the five locator columns plus the artifact output mode,
// in the canonical order.
var canonicalRecipesColumns = []struct {
	name    string
	typ     string
	notNull bool
}{
	{"parameterset_id", "int4", true},
	{"arrival_rate_id", "int4", true},
	{"service_rate_id", "int4", true},
	{"run_duration_id", "int4", true},
	{"scenario_seed_id", "int8", true},
	{"artifact_mode", "text", true},
}

// recipesColumnsSQL is the catalog read the parity check uses: the live
// column names, PostgreSQL types, and nullability of the recipes table.
const recipesColumnsSQL = "SELECT a.attname, t.typname, a.attnotnull FROM pg_attribute a JOIN pg_type t ON t.oid = a.atttypid WHERE a.attrelid = to_regclass($1) AND a.attnum > 0 AND NOT a.attisdropped ORDER BY a.attnum"

// validateRecipesTable verifies the live recipes table against the canonical
// column contract. A missing table after self-provision, a missing or
// mis-typed column (a pre-artifact_mode schema is the canonical incompatible
// case), a nullability mismatch, or any unexpected extra column fails startup
// with an actionable diagnostic. No data or schema is mutated.
func (s *Store) validateRecipesTable(ctx context.Context, conn Conn) error {
	rows, err := conn.Query(ctx, recipesColumnsSQL, "public.recipes")
	if err != nil {
		return fmt.Errorf("recipestore: inspect recipes table: %w", err)
	}
	defer rows.Close()
	got := map[string]struct {
		typ     string
		notNull bool
	}{}
	for rows.Next() {
		var name, typ string
		var notNull bool
		if err := rows.Scan(&name, &typ, &notNull); err != nil {
			return fmt.Errorf("recipestore: inspect recipes table: %w", err)
		}
		got[name] = struct {
			typ     string
			notNull bool
		}{typ: typ, notNull: notNull}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("recipestore: inspect recipes table: %w", err)
	}
	if len(got) == 0 {
		return fmt.Errorf("recipestore: recipes table is missing after self-provision; incompatible Detail DB storage — reinstall with a fresh database (no in-place migration is performed)")
	}
	for _, c := range canonicalRecipesColumns {
		g, ok := got[c.name]
		if !ok {
			return fmt.Errorf("recipestore: recipes table is incompatible (column %s missing, e.g. a pre-artifact_mode schema); no in-place migration is performed — reinstall the Detail DB with fresh storage", c.name)
		}
		if g.typ != c.typ {
			return fmt.Errorf("recipestore: recipes table is incompatible (column %s has PostgreSQL type %s, expected %s); reinstall the Detail DB with fresh storage", c.name, g.typ, c.typ)
		}
		if g.notNull != c.notNull {
			return fmt.Errorf("recipestore: recipes table is incompatible (column %s nullability mismatch); reinstall the Detail DB with fresh storage", c.name)
		}
	}
	if len(got) != len(canonicalRecipesColumns) {
		extras := make([]string, 0, len(got))
		for name := range got {
			canonical := false
			for _, c := range canonicalRecipesColumns {
				if c.name == name {
					canonical = true
					break
				}
			}
			if !canonical {
				extras = append(extras, name)
			}
		}
		return fmt.Errorf("recipestore: recipes table is incompatible (unexpected extra columns %v); reinstall the Detail DB with fresh storage", extras)
	}
	return nil
}

// nextIDSQL is the per-table next-id statement: MAX(id)+1 with the floor 5
// (an empty table, or one holding only the baseline 1-4, assigns 5).
func nextIDSQL(table string) string {
	return "SELECT GREATEST(COALESCE(MAX(id), 0) + 1, 5) FROM public." + table
}

// NextID returns the next EDS-assigned id in the parameter's entry table
// (MAX(id)+1, floor 5).
func (s *Store) NextID(ctx context.Context, parameter string) (int, error) {
	table, err := parameterTable(parameter)
	if err != nil {
		return 0, err
	}
	conn, err := s.open(ctx)
	if err != nil {
		return 0, fmt.Errorf("recipestore: connect: %w", err)
	}
	defer conn.Close(ctx)
	rows, err := conn.Query(ctx, nextIDSQL(table))
	if err != nil {
		return 0, fmt.Errorf("recipestore: next id: %w", err)
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return 0, fmt.Errorf("recipestore: next id: %w", err)
		}
		return 0, errors.New("recipestore: next id returned no row")
	}
	var id int
	if err := rows.Scan(&id); err != nil {
		return 0, fmt.Errorf("recipestore: next id: %w", err)
	}
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("recipestore: next id: %w", err)
	}
	return id, nil
}

// NextRecipeID returns the next EDS-assigned parameterset_id in the recipes
// table (MAX(parameterset_id)+1, floor 5).
func (s *Store) NextRecipeID(ctx context.Context) (int, error) {
	conn, err := s.open(ctx)
	if err != nil {
		return 0, fmt.Errorf("recipestore: connect: %w", err)
	}
	defer conn.Close(ctx)
	rows, err := conn.Query(ctx, "SELECT GREATEST(COALESCE(MAX(parameterset_id), 0) + 1, 5) FROM public.recipes")
	if err != nil {
		return 0, fmt.Errorf("recipestore: next recipe id: %w", err)
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return 0, fmt.Errorf("recipestore: next recipe id: %w", err)
		}
		return 0, errors.New("recipestore: next recipe id returned no row")
	}
	var id int
	if err := rows.Scan(&id); err != nil {
		return 0, fmt.Errorf("recipestore: next recipe id: %w", err)
	}
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("recipestore: next recipe id: %w", err)
	}
	return id, nil
}

// Save upserts the design's entries and recipe locator rows in one
// transaction (ruled R2: the persistence is a step in the flow, one
// transaction). Entries are INSERTed when the row is new and UPDATEd when
// the id was assigned earlier (the live-locators ruling: a saved design's
// resolved values track its entries until the next save); recipes are
// INSERTed for new parameterset_ids and their four FK columns UPDATEd for
// ids this process assigned. Every write targets an id >= 5: ids 1-4 are
// refused with ErrReservedID. It returns the number of entries and recipes
// written.
func (s *Store) Save(ctx context.Context, entries []Entry, recipes []Recipe) (int, int, error) {
	// Pre-validate every write before touching the database: a refused id or
	// an out-of-domain value must not open a partial transaction.
	for _, e := range entries {
		if _, err := parameterTable(e.Parameter); err != nil {
			return 0, 0, err
		}
		if err := ValueDomain(e.Parameter, e.Value); err != nil {
			return 0, 0, err
		}
		if err := writableID(e.ID); err != nil {
			return 0, 0, err
		}
	}
	for i := range recipes {
		if err := writableID(recipes[i].ParametersetID); err != nil {
			return 0, 0, err
		}
		mode, err := wire.NormalizeArtifactMode(recipes[i].ArtifactMode)
		if err != nil {
			return 0, 0, fmt.Errorf("recipe %d: %w", recipes[i].ParametersetID, err)
		}
		recipes[i].ArtifactMode = mode
	}

	conn, err := s.open(ctx)
	if err != nil {
		return 0, 0, fmt.Errorf("recipestore: connect: %w", err)
	}
	defer conn.Close(ctx)

	tx, err := conn.Begin(ctx)
	if err != nil {
		return 0, 0, fmt.Errorf("recipestore: begin: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback(ctx)
		}
	}()

	for _, e := range entries {
		table, _ := parameterTable(e.Parameter)
		if err := upsertEntry(ctx, tx, table, e); err != nil {
			return 0, 0, fmt.Errorf("recipestore: save entry %s/%d: %w", e.Parameter, e.ID, err)
		}
	}
	for _, r := range recipes {
		if err := upsertRecipe(ctx, tx, r); err != nil {
			return 0, 0, fmt.Errorf("recipestore: save recipe %d: %w", r.ParametersetID, err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, 0, fmt.Errorf("recipestore: commit: %w", err)
	}
	committed = true
	return len(entries), len(recipes), nil
}

// upsertEntry INSERTs a new entry row or UPDATEs the value of an existing
// row (the live-locators ruling).
func upsertEntry(ctx context.Context, tx Tx, table string, e Entry) error {
	rows, err := tx.Query(ctx, "SELECT 1 FROM public."+table+" WHERE id = $1", e.ID)
	if err != nil {
		return fmt.Errorf("check entry: %w", err)
	}
	exists := false
	if rows.Next() {
		var one int
		if err := rows.Scan(&one); err != nil {
			rows.Close()
			return fmt.Errorf("check entry: %w", err)
		}
		exists = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("check entry: %w", err)
	}
	if exists {
		if err := tx.Exec(ctx, "UPDATE public."+table+" SET value = $2 WHERE id = $1", e.ID, e.Value); err != nil {
			return fmt.Errorf("update entry: %w", err)
		}
		return nil
	}
	if err := tx.Exec(ctx, "INSERT INTO public."+table+" (id, value) VALUES ($1, $2)", e.ID, e.Value); err != nil {
		return fmt.Errorf("insert entry: %w", err)
	}
	return nil
}

// upsertRecipe INSERTs a new locator row or UPDATEs the four FK columns of
// an existing row.
func upsertRecipe(ctx context.Context, tx Tx, r Recipe) error {
	rows, err := tx.Query(ctx, "SELECT 1 FROM public.recipes WHERE parameterset_id = $1", r.ParametersetID)
	if err != nil {
		return fmt.Errorf("check recipe: %w", err)
	}
	exists := false
	if rows.Next() {
		var one int
		if err := rows.Scan(&one); err != nil {
			rows.Close()
			return fmt.Errorf("check recipe: %w", err)
		}
		exists = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("check recipe: %w", err)
	}
	if exists {
		if err := tx.Exec(ctx,
			"UPDATE public.recipes SET arrival_rate_id = $2, service_rate_id = $3, run_duration_id = $4, scenario_seed_id = $5, artifact_mode = $6 WHERE parameterset_id = $1",
			r.ParametersetID, r.ArrivalRateID, r.ServiceRateID, r.RunDurationID, r.ScenarioSeedID, r.ArtifactMode); err != nil {
			return fmt.Errorf("update recipe: %w", err)
		}
		return nil
	}
	if err := tx.Exec(ctx,
		"INSERT INTO public.recipes (parameterset_id, arrival_rate_id, service_rate_id, run_duration_id, scenario_seed_id, artifact_mode) VALUES ($1, $2, $3, $4, $5, $6)",
		r.ParametersetID, r.ArrivalRateID, r.ServiceRateID, r.RunDurationID, r.ScenarioSeedID, r.ArtifactMode); err != nil {
		return fmt.Errorf("insert recipe: %w", err)
	}
	return nil
}

const viewSelectSQL = "SELECT parameterset_id, arrival_rate, service_rate, run_duration, scenario_seed FROM public.simulation_parameters ORDER BY parameterset_id"

// ViewRows returns the full simulation_parameters view projection — all
// rows, baseline included — for the API's db_rows surface.
func (s *Store) ViewRows(ctx context.Context) ([]ViewRow, error) {
	conn, err := s.open(ctx)
	if err != nil {
		return nil, fmt.Errorf("recipestore: connect: %w", err)
	}
	defer conn.Close(ctx)
	rows, err := conn.Query(ctx, viewSelectSQL)
	if err != nil {
		return nil, fmt.Errorf("recipestore: view rows: %w", err)
	}
	defer rows.Close()
	var out []ViewRow
	for rows.Next() {
		var v ViewRow
		if err := rows.Scan(&v.ParametersetID, &v.ArrivalRate, &v.ServiceRate, &v.RunDuration, &v.ScenarioSeed); err != nil {
			return nil, fmt.Errorf("recipestore: view rows: %w", err)
		}
		out = append(out, v)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("recipestore: view rows: %w", err)
	}
	return out, nil
}

const resolveSQL = "SELECT parameterset_id FROM public.simulation_parameters WHERE parameterset_id = ANY($1)"

// Resolve reports which of the given parameterset_ids do NOT resolve in the
// simulation_parameters view (the Start pre-flight: every batch-referenced
// id must resolve, else the scenario would reach the Translator's
// RecipeError path — a silent stall). It returns the missing ids in the
// requested order (deduplicated).
func (s *Store) Resolve(ctx context.Context, ids []int) ([]int, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	conn, err := s.open(ctx)
	if err != nil {
		return nil, fmt.Errorf("recipestore: connect: %w", err)
	}
	defer conn.Close(ctx)
	rows, err := conn.Query(ctx, resolveSQL, ids)
	if err != nil {
		return nil, fmt.Errorf("recipestore: resolve: %w", err)
	}
	defer rows.Close()
	resolved := map[int]bool{}
	for rows.Next() {
		var id int
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("recipestore: resolve: %w", err)
		}
		resolved[id] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("recipestore: resolve: %w", err)
	}
	var missing []int
	seen := map[int]bool{}
	for _, id := range ids {
		if !resolved[id] && !seen[id] {
			missing = append(missing, id)
			seen[id] = true
		}
	}
	return missing, nil
}
