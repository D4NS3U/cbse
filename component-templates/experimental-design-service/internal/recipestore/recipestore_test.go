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

package recipestore

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
)

// recipeFKs is the fake's recipes locator row: one FK per parameter plus the
// artifact output mode. The scenario_seed FK is int64: the scenario_seed
// entry table's id column is BIGINT.
type recipeFKs struct {
	ArrivalRateID  int
	ServiceRateID  int
	RunDurationID  int
	ScenarioSeedID int64
	ArtifactMode   string
}

// fakeModel is the in-memory relation model the fake DB maintains: the four
// per-parameter entry tables (id -> value) and the recipes locator table
// (parameterset_id -> per-parameter FK ids + artifact mode). Values are
// int64 so the scenario_seed domain (0..9223372036854775807) is
// representable. recipesHasArtifactMode tracks the live recipes schema
// generation: the canonical DDL (and the updated seeded reference image)
// carry the artifact_mode column; the legacy pre-created schema does not.
type fakeModel struct {
	objects                map[string]bool
	entries                map[string]map[int]int64
	recipes                map[int]recipeFKs
	recipesHasArtifactMode bool
	recipesExtraColumn     string
}

func newFakeModel() *fakeModel {
	return &fakeModel{
		objects: map[string]bool{},
		entries: map[string]map[int]int64{
			ParamArrivalRate: {}, ParamServiceRate: {},
			ParamRunDuration: {}, ParamScenarioSeed: {},
		},
		recipes: map[int]recipeFKs{},
	}
}

// precreatedSchema models the updated seeded reference image branch (or a
// user-pre-created host schema): all six objects exist, the recipes table
// carries the artifact_mode column, and — when seed is true — the baseline
// rows 1-4 are present in all five tables (image mode, the legacy default).
func precreatedSchema(seed bool) *fakeModel {
	m := newFakeModel()
	for _, obj := range []string{ParamArrivalRate, ParamServiceRate, ParamRunDuration, ParamScenarioSeed, "recipes", "simulation_parameters"} {
		m.objects[obj] = true
	}
	m.recipesHasArtifactMode = true
	if !seed {
		return m
	}
	m.entries[ParamArrivalRate] = map[int]int64{1: 2, 2: 3, 3: 4, 4: 5}
	m.entries[ParamServiceRate] = map[int]int64{1: 4, 2: 5, 3: 7, 4: 8}
	m.entries[ParamRunDuration] = map[int]int64{1: 100, 2: 120, 3: 150, 4: 180}
	m.entries[ParamScenarioSeed] = map[int]int64{1: 1001, 2: 1002, 3: 1003, 4: 1004}
	m.recipes = map[int]recipeFKs{
		1: {1, 1, 1, 1, "image"}, 2: {2, 2, 2, 2, "image"}, 3: {3, 3, 3, 3, "image"}, 4: {4, 4, 4, 4, "image"},
	}
	return m
}

// legacyPrecreatedSchema models the pre-artifact-mode seeded reference image:
// all six objects exist, but the recipes table lacks the artifact_mode
// column — the canonical incompatible storage the parity check refuses.
func legacyPrecreatedSchema() *fakeModel {
	m := precreatedSchema(true)
	m.recipesHasArtifactMode = false
	return m
}

func (m *fakeModel) clone() *fakeModel {
	c := newFakeModel()
	for k, v := range m.objects {
		c.objects[k] = v
	}
	c.recipesHasArtifactMode = m.recipesHasArtifactMode
	c.recipesExtraColumn = m.recipesExtraColumn
	for table, rows := range m.entries {
		cp := map[int]int64{}
		for id, val := range rows {
			cp[id] = val
		}
		c.entries[table] = cp
	}
	for id, fks := range m.recipes {
		c.recipes[id] = fks
	}
	return c
}

// viewRows derives the simulation_parameters projection (inner-join
// semantics: a recipe projects only when all four FK targets exist).
func (m *fakeModel) viewRows() []ViewRow {
	var out []ViewRow
	for id, fks := range m.recipes {
		a, ok1 := m.entries[ParamArrivalRate][fks.ArrivalRateID]
		s, ok2 := m.entries[ParamServiceRate][fks.ServiceRateID]
		d, ok3 := m.entries[ParamRunDuration][fks.RunDurationID]
		p, ok4 := m.entries[ParamScenarioSeed][int(fks.ScenarioSeedID)]
		if !ok1 || !ok2 || !ok3 || !ok4 {
			continue
		}
		out = append(out, ViewRow{ParametersetID: id, ArrivalRate: int(a), ServiceRate: int(s), RunDuration: int(d), ScenarioSeed: p})
	}
	// Deterministic order by parameterset_id (mirrors ORDER BY).
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j-1].ParametersetID > out[j].ParametersetID; j-- {
			out[j-1], out[j] = out[j], out[j-1]
		}
	}
	return out
}

// fakeDB is the transport-agnostic fake PostgreSQL backend the recipestore
// tests run against. It executes exactly the statements the store issues,
// enforces the PG constraint semantics (value-domain CHECKs, primary-key
// uniqueness, foreign keys) and buffers writes in the open transaction until
// commit.
type fakeDB struct {
	mu     sync.Mutex
	model  *fakeModel
	tx     *fakeModel // non-nil while a transaction is open
	log    []string
	failOn func(sql string) bool
}

func newFakeDB(m *fakeModel) *fakeDB {
	return &fakeDB{model: m}
}

// fresh is the dynamic branch: an empty database with no schema objects.
func fresh() *fakeDB { return newFakeDB(newFakeModel()) }

// seeded models the image branch: pre-created schema with the baseline rows.
func seeded() *fakeDB { return newFakeDB(precreatedSchema(true)) }

func (f *fakeDB) modelFor() *fakeModel {
	if f.tx != nil {
		return f.tx
	}
	return f.model
}

// record stores the executed statement for assertions.
func (f *fakeDB) record(sql string) { f.log = append(f.log, strings.TrimSpace(sql)) }

func (f *fakeDB) executed() []string { return f.log }

// injectFail makes every statement containing needle fail until reset.
func (f *fakeDB) injectFail(needle string) {
	f.failOn = func(sql string) bool { return strings.Contains(sql, needle) }
}

// ---- statement execution (PG-faithful for the store's statement set) ----

// exec dispatches one statement against the active model. Queries return the
// result rows as []map entries (one any per column).
func (f *fakeDB) exec(sql string, args []any) ([][]any, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failOn != nil && f.failOn(sql) {
		f.record(sql)
		return nil, fmt.Errorf("fake: injected failure on %q", sql)
	}
	m := f.modelFor()
	sql = strings.TrimSpace(sql)

	// Self-provision DDL (tables: IF NOT EXISTS create-or-no-op; the view:
	// OR REPLACE idempotent — CREATE VIEW IF NOT EXISTS is invalid PG).
	switch {
	case sql == ddlArrivalRate:
		f.record(sql)
		m.objects[ParamArrivalRate] = true
		return nil, nil
	case sql == ddlServiceRate:
		f.record(sql)
		m.objects[ParamServiceRate] = true
		return nil, nil
	case sql == ddlRunDuration:
		f.record(sql)
		m.objects[ParamRunDuration] = true
		return nil, nil
	case sql == ddlScenarioSeed:
		f.record(sql)
		m.objects[ParamScenarioSeed] = true
		return nil, nil
	case sql == ddlRecipes:
		f.record(sql)
		// CREATE TABLE IF NOT EXISTS: a pre-existing table keeps its schema
		// generation (the legacy table stays legacy); a freshly created one
		// carries the artifact_mode column.
		if !m.objects["recipes"] {
			m.objects["recipes"] = true
			m.recipesHasArtifactMode = true
		}
		return nil, nil
	case sql == ddlView:
		f.record(sql)
		m.objects["simulation_parameters"] = true
		return nil, nil
	}

	// Next-id per table: MAX(id)+1 with the floor 5.
	if strings.HasPrefix(sql, "SELECT GREATEST(COALESCE(MAX(id), 0) + 1, 5) FROM public.") {
		table := strings.TrimPrefix(sql, "SELECT GREATEST(COALESCE(MAX(id), 0) + 1, 5) FROM public.")
		f.record(sql)
		next := 5
		for id := range m.entries[table] {
			if id+1 > next {
				next = id + 1
			}
		}
		return [][]any{{next}}, nil
	}
	if sql == "SELECT GREATEST(COALESCE(MAX(parameterset_id), 0) + 1, 5) FROM public.recipes" {
		f.record(sql)
		next := 5
		for id := range m.recipes {
			if id+1 > next {
				next = id + 1
			}
		}
		return [][]any{{next}}, nil
	}

	// Parity catalog read: the live recipes columns (name, type, notnull).
	// A missing table returns no rows (to_regclass NULL); a pre-artifact_mode
	// table returns the five legacy columns only.
	if sql == recipesColumnsSQL {
		f.record(sql)
		if !m.objects["recipes"] {
			return nil, nil
		}
		cols := [][]any{
			{"parameterset_id", "int4", true},
			{"arrival_rate_id", "int4", true},
			{"service_rate_id", "int4", true},
			{"run_duration_id", "int4", true},
			{"scenario_seed_id", "int8", true},
		}
		if m.recipesHasArtifactMode {
			cols = append(cols, []any{"artifact_mode", "text", true})
		}
		if m.recipesExtraColumn != "" {
			cols = append(cols, []any{m.recipesExtraColumn, "text", false})
		}
		return cols, nil
	}

	// Entry existence check.
	if strings.HasPrefix(sql, "SELECT 1 FROM public.") && strings.HasSuffix(sql, " WHERE id = $1") {
		table := strings.TrimSuffix(strings.TrimPrefix(sql, "SELECT 1 FROM public."), " WHERE id = $1")
		f.record(sql)
		if _, ok := m.entries[table][toInt(args[0])]; ok {
			return [][]any{{1}}, nil
		}
		return nil, nil
	}
	if sql == "SELECT 1 FROM public.recipes WHERE parameterset_id = $1" {
		f.record(sql)
		if _, ok := m.recipes[toInt(args[0])]; ok {
			return [][]any{{1}}, nil
		}
		return nil, nil
	}

	// Entry insert (CHECK value-domain, PRIMARY KEY uniqueness).
	if strings.HasPrefix(sql, "INSERT INTO public.") && strings.HasSuffix(sql, " (id, value) VALUES ($1, $2)") {
		table := strings.TrimSuffix(strings.TrimPrefix(sql, "INSERT INTO public."), " (id, value) VALUES ($1, $2)")
		id, value := toInt(args[0]), toInt64(args[1])
		f.record(sql)
		if id <= 0 {
			return nil, fmt.Errorf("fake: check constraint failed (id > 0)")
		}
		if err := domainErr(table, value); err != nil {
			return nil, err
		}
		if _, dup := m.entries[table][id]; dup {
			return nil, fmt.Errorf("fake: duplicate key value violates unique constraint (id)")
		}
		m.entries[table][id] = value
		return nil, nil
	}
	// Entry update (CHECK value-domain on the new value).
	if strings.HasPrefix(sql, "UPDATE public.") && strings.HasSuffix(sql, " SET value = $2 WHERE id = $1") {
		table := strings.TrimSuffix(strings.TrimPrefix(sql, "UPDATE public."), " SET value = $2 WHERE id = $1")
		id, value := toInt(args[0]), toInt64(args[1])
		f.record(sql)
		if err := domainErr(table, value); err != nil {
			return nil, err
		}
		if _, ok := m.entries[table][id]; !ok {
			return nil, nil // UPDATE matches no row
		}
		m.entries[table][id] = value
		return nil, nil
	}

	// Recipe insert (PRIMARY KEY, FOREIGN KEYs, artifact_mode CHECK).
	if sql == "INSERT INTO public.recipes (parameterset_id, arrival_rate_id, service_rate_id, run_duration_id, scenario_seed_id, artifact_mode) VALUES ($1, $2, $3, $4, $5, $6)" {
		id := toInt(args[0])
		fks := recipeFKs{toInt(args[1]), toInt(args[2]), toInt(args[3]), toInt64(args[4]), toString(args[5])}
		f.record(sql)
		if id <= 0 {
			return nil, fmt.Errorf("fake: check constraint failed (parameterset_id > 0)")
		}
		if err := modeErr(fks.ArtifactMode); err != nil {
			return nil, err
		}
		if _, dup := m.recipes[id]; dup {
			return nil, fmt.Errorf("fake: duplicate key value violates unique constraint (parameterset_id)")
		}
		if err := fksOK(m, fks); err != nil {
			return nil, err
		}
		m.recipes[id] = fks
		return nil, nil
	}
	// Recipe update (FOREIGN KEYs, artifact_mode CHECK).
	if sql == "UPDATE public.recipes SET arrival_rate_id = $2, service_rate_id = $3, run_duration_id = $4, scenario_seed_id = $5, artifact_mode = $6 WHERE parameterset_id = $1" {
		id := toInt(args[0])
		fks := recipeFKs{toInt(args[1]), toInt(args[2]), toInt(args[3]), toInt64(args[4]), toString(args[5])}
		f.record(sql)
		if _, ok := m.recipes[id]; !ok {
			return nil, nil
		}
		if err := modeErr(fks.ArtifactMode); err != nil {
			return nil, err
		}
		if err := fksOK(m, fks); err != nil {
			return nil, err
		}
		m.recipes[id] = fks
		return nil, nil
	}

	// View projection (inner-join semantics, ORDER BY parameterset_id).
	if sql == viewSelectSQL {
		f.record(sql)
		var out [][]any
		for _, v := range m.viewRows() {
			out = append(out, []any{v.ParametersetID, v.ArrivalRate, v.ServiceRate, v.RunDuration, v.ScenarioSeed})
		}
		return out, nil
	}

	// Pre-flight resolve: the referenced ids present in the view.
	if sql == resolveSQL {
		f.record(sql)
		want := toIntSlice(args[0])
		var out [][]any
		for _, id := range want {
			for _, v := range m.viewRows() {
				if v.ParametersetID == id {
					out = append(out, []any{id})
					break
				}
			}
		}
		return out, nil
	}

	f.record(sql)
	return nil, fmt.Errorf("fake: unrecognized statement %q", sql)
}

// domainErr mirrors the DDL CHECKs (PG enforces them on INSERT and UPDATE).
func domainErr(table string, value int64) error {
	if table == ParamScenarioSeed {
		if value < 0 {
			return fmt.Errorf("fake: check constraint failed (value >= 0)")
		}
		return nil
	}
	if value <= 0 {
		return fmt.Errorf("fake: check constraint failed (value > 0)")
	}
	return nil
}

// fksOK mirrors the recipes FK constraints.
func fksOK(m *fakeModel, fks recipeFKs) error {
	if _, ok := m.entries[ParamArrivalRate][fks.ArrivalRateID]; !ok {
		return fmt.Errorf("fake: insert or update on table \"recipes\" violates foreign key constraint (arrival_rate_id=%d)", fks.ArrivalRateID)
	}
	if _, ok := m.entries[ParamServiceRate][fks.ServiceRateID]; !ok {
		return fmt.Errorf("fake: insert or update on table \"recipes\" violates foreign key constraint (service_rate_id=%d)", fks.ServiceRateID)
	}
	if _, ok := m.entries[ParamRunDuration][fks.RunDurationID]; !ok {
		return fmt.Errorf("fake: insert or update on table \"recipes\" violates foreign key constraint (run_duration_id=%d)", fks.RunDurationID)
	}
	if _, ok := m.entries[ParamScenarioSeed][int(fks.ScenarioSeedID)]; !ok {
		return fmt.Errorf("fake: insert or update on table \"recipes\" violates foreign key constraint (scenario_seed_id=%d)", fks.ScenarioSeedID)
	}
	return nil
}

func toInt(v any) int {
	switch n := v.(type) {
	case int:
		return n
	case int64:
		return int(n)
	}
	panic(fmt.Sprintf("fake: unexpected arg type %T", v))
}

func toInt64(v any) int64 {
	switch n := v.(type) {
	case int:
		return int64(n)
	case int64:
		return n
	}
	panic(fmt.Sprintf("fake: unexpected arg type %T", v))
}

func toString(v any) string {
	s, ok := v.(string)
	if !ok {
		panic(fmt.Sprintf("fake: unexpected arg type %T", v))
	}
	return s
}

// modeErr mirrors the recipes artifact_mode CHECK (PG enforces it on INSERT
// and UPDATE): only the three-value domain is admitted.
func modeErr(mode string) error {
	switch mode {
	case "image", "configmap", "both":
		return nil
	}
	return fmt.Errorf("fake: new row for column \"artifact_mode\" violates check constraint (artifact_mode IN ('image', 'configmap', 'both')): %q", mode)
}

func toIntSlice(v any) []int {
	switch s := v.(type) {
	case []int:
		return s
	case []any:
		out := make([]int, 0, len(s))
		for _, e := range s {
			out = append(out, toInt(e))
		}
		return out
	}
	panic(fmt.Sprintf("fake: unexpected arg type %T", v))
}

// ---- the Conn / Tx / Rows adapters ----

type fakeConn struct{ db *fakeDB }

type fakeTx struct {
	db *fakeDB
}

type fakeRows struct {
	rows [][]any
	idx  int
}

func (f *fakeDB) Connect(ctx context.Context, host string, port int32, user, password, dbname string) (Conn, error) {
	return &fakeConn{db: f}, nil
}

func (c *fakeConn) Exec(ctx context.Context, sql string, args ...any) error {
	_, err := c.db.exec(sql, args)
	return err
}

func (c *fakeConn) Query(ctx context.Context, sql string, args ...any) (Rows, error) {
	rows, err := c.db.exec(sql, args)
	if err != nil {
		return nil, err
	}
	return &fakeRows{rows: rows}, nil
}

func (c *fakeConn) Begin(ctx context.Context) (Tx, error) {
	c.db.mu.Lock()
	defer c.db.mu.Unlock()
	if c.db.tx != nil {
		return nil, fmt.Errorf("fake: transaction already open")
	}
	c.db.tx = c.db.model.clone()
	return &fakeTx{db: c.db}, nil
}

func (c *fakeConn) Close(ctx context.Context) error { return nil }

func (t *fakeTx) Exec(ctx context.Context, sql string, args ...any) error {
	_, err := t.db.exec(sql, args)
	return err
}

func (t *fakeTx) Query(ctx context.Context, sql string, args ...any) (Rows, error) {
	rows, err := t.db.exec(sql, args)
	if err != nil {
		return nil, err
	}
	return &fakeRows{rows: rows}, nil
}

func (t *fakeTx) Commit(ctx context.Context) error {
	t.db.mu.Lock()
	defer t.db.mu.Unlock()
	if t.db.tx == nil {
		return fmt.Errorf("fake: no open transaction")
	}
	t.db.model = t.db.tx
	t.db.tx = nil
	return nil
}

func (t *fakeTx) Rollback(ctx context.Context) error {
	t.db.mu.Lock()
	defer t.db.mu.Unlock()
	if t.db.tx == nil {
		return fmt.Errorf("fake: no open transaction")
	}
	t.db.tx = nil
	return nil
}

func (r *fakeRows) Next() bool {
	if r.idx >= len(r.rows) {
		return false
	}
	r.idx++
	return true
}

func (r *fakeRows) Scan(dest ...any) error {
	if r.idx == 0 || r.idx > len(r.rows) {
		return fmt.Errorf("fake: no row")
	}
	row := r.rows[r.idx-1]
	for i, d := range dest {
		if i >= len(row) {
			return fmt.Errorf("fake: not enough columns")
		}
		switch p := d.(type) {
		case *int:
			*p = toInt(row[i])
		case *int64:
			*p = toInt64(row[i])
		case *string:
			*p = toString(row[i])
		case *bool:
			b, ok := row[i].(bool)
			if !ok {
				return fmt.Errorf("fake: unsupported bool source %T", row[i])
			}
			*p = b
		default:
			return fmt.Errorf("fake: unsupported scan target %T", d)
		}
	}
	return nil
}

func (r *fakeRows) Close() error { return nil }
func (r *fakeRows) Err() error   { return nil }

// ---- the tests ----

// TestEnsureSchemaNoOpOnPreCreatedSchema is the self-provision no-op test:
// against a pre-created matching schema (the seeded reference image branch)
// the startup DDL runs, is a no-op, and leaves the baseline rows intact.
func TestEnsureSchemaNoOpOnPreCreatedSchema(t *testing.T) {
	db := seeded()
	store := New("h", 5432, "u", "p", "d", db)
	if err := store.EnsureSchema(context.Background()); err != nil {
		t.Fatalf("ensure schema: %v", err)
	}
	got := db.executed()
	// Six canonical DDL statements plus the recipes parity catalog read.
	if len(got) != 7 {
		t.Fatalf("self-provision must issue the six canonical DDL statements plus the parity read, got %d: %v", len(got), got)
	}
	for i, want := range canonicalDDL {
		if got[i] != strings.TrimSpace(want) {
			t.Fatalf("statement %d mismatch:\n got  %s\n want %s", i, got[i], want)
		}
	}
	if got[6] != recipesColumnsSQL {
		t.Fatalf("statement 6 = %q; want the recipes parity read", got[6])
	}
	// The baseline rows are untouched (the no-op): the view still projects
	// exactly the seeded ids 1-4 with the seeded values.
	rows, err := store.ViewRows(context.Background())
	if err != nil {
		t.Fatalf("view rows: %v", err)
	}
	want := []ViewRow{
		{1, 2, 4, 100, 1001}, {2, 3, 5, 120, 1002}, {3, 4, 7, 150, 1003}, {4, 5, 8, 180, 1004},
	}
	if len(rows) != len(want) {
		t.Fatalf("baseline view rows = %v, want %v", rows, want)
	}
	for i := range want {
		if rows[i] != want[i] {
			t.Fatalf("baseline row %d = %v, want %v (the self-provision must be a no-op)", i, rows[i], want[i])
		}
	}
}

// TestEnsureSchemaFreshDB is the dynamic branch: an empty host-based DB
// gains all six objects from the startup DDL, with no baseline INSERTs.
func TestEnsureSchemaFreshDB(t *testing.T) {
	db := fresh()
	store := New("h", 5432, "u", "p", "d", db)
	if err := store.EnsureSchema(context.Background()); err != nil {
		t.Fatalf("ensure schema: %v", err)
	}
	for _, obj := range []string{ParamArrivalRate, ParamServiceRate, ParamRunDuration, ParamScenarioSeed, "recipes", "simulation_parameters"} {
		if !db.model.objects[obj] {
			t.Fatalf("object %q not created", obj)
		}
	}
	// R3: no baseline INSERTs on the dynamic branch.
	if len(db.model.recipes) != 0 {
		t.Fatalf("dynamic branch must not seed baseline recipes: %v", db.model.recipes)
	}
}

// TestNextIDFloorAndAssignment covers the id rules: an empty table (or one
// holding only the baseline 1-4) assigns 5; subsequent ids grow from
// MAX(id)+1.
func TestNextIDFloorAndAssignment(t *testing.T) {
	empty := fresh()
	// Simulate a self-provisioned empty schema (no rows).
	for _, obj := range []string{ParamArrivalRate, ParamServiceRate, ParamRunDuration, ParamScenarioSeed, "recipes", "simulation_parameters"} {
		empty.model.objects[obj] = true
	}
	store := New("h", 5432, "u", "p", "d", empty)
	ctx := context.Background()
	for _, p := range allParameters {
		id, err := store.NextID(ctx, p)
		if err != nil {
			t.Fatalf("next id %s: %v", p, err)
		}
		if id != 5 {
			t.Fatalf("empty table %s next id = %d, want floor 5", p, id)
		}
	}
	id, err := store.NextRecipeID(ctx)
	if err != nil {
		t.Fatalf("next recipe id: %v", err)
	}
	if id != 5 {
		t.Fatalf("empty recipes next id = %d, want floor 5", id)
	}

	// Baseline-only tables assign 5 as well (ids 1-4 are not EDS space).
	seededDB := seeded()
	s2 := New("h", 5432, "u", "p", "d", seededDB)
	for _, p := range allParameters {
		id, err := s2.NextID(ctx, p)
		if err != nil {
			t.Fatalf("seeded next id %s: %v", p, err)
		}
		if id != 5 {
			t.Fatalf("baseline-only table %s next id = %d, want 5", p, id)
		}
	}

	// Growth: after ids 5 and 7 are assigned, the next is 8.
	empty.model.entries[ParamArrivalRate][5] = 2
	empty.model.entries[ParamArrivalRate][7] = 4
	id, err = store.NextID(ctx, ParamArrivalRate)
	if err != nil {
		t.Fatalf("growth next id: %v", err)
	}
	if id != 8 {
		t.Fatalf("next id after 5,7 = %d, want 8", id)
	}
}

// TestSaveRefusedReservedID covers the 1-4 write refusal in every table:
// an attempted write of an id below the floor is a clean refusal and never
// reaches the database.
func TestSaveRefusedReservedID(t *testing.T) {
	db := fresh()
	for _, obj := range []string{ParamArrivalRate, ParamServiceRate, ParamRunDuration, ParamScenarioSeed, "recipes", "simulation_parameters"} {
		db.model.objects[obj] = true
	}
	store := New("h", 5432, "u", "p", "d", db)
	ctx := context.Background()

	_, _, err := store.Save(ctx,
		[]Entry{{Parameter: ParamArrivalRate, ID: 4, Value: 9}},
		nil)
	if err == nil {
		t.Fatalf("entry id 4 must be refused")
	}
	if !strings.Contains(err.Error(), "read-only reference baseline") {
		t.Fatalf("refusal must be descriptive: %v", err)
	}

	_, _, err = store.Save(ctx,
		nil,
		[]Recipe{{ParametersetID: 2, ArrivalRateID: 5, ServiceRateID: 5, RunDurationID: 5, ScenarioSeedID: 5}})
	if err == nil {
		t.Fatalf("recipe id 2 must be refused")
	}

	// Nothing reached the database: no statements were executed.
	if got := len(db.executed()); got != 0 {
		t.Fatalf("refused save must not reach the database, executed %d statements", got)
	}
}

// TestSaveOutOfDomainValue covers the API-level domain rule (mirroring the
// DDL CHECKs): zero/negative values are refused before any write.
func TestSaveOutOfDomainValue(t *testing.T) {
	db := fresh()
	for _, obj := range []string{ParamArrivalRate, ParamServiceRate, ParamRunDuration, ParamScenarioSeed, "recipes", "simulation_parameters"} {
		db.model.objects[obj] = true
	}
	store := New("h", 5432, "u", "p", "d", db)
	ctx := context.Background()
	if _, _, err := store.Save(ctx, []Entry{{Parameter: ParamArrivalRate, ID: 5, Value: 0}}, nil); err == nil {
		t.Fatalf("zero arrival_rate must be refused")
	}
	if _, _, err := store.Save(ctx, []Entry{{Parameter: ParamScenarioSeed, ID: 5, Value: -1}}, nil); err == nil {
		t.Fatalf("negative scenario_seed must be refused")
	}
	if _, _, err := store.Save(ctx, []Entry{{Parameter: "bogus", ID: 5, Value: 1}}, nil); err == nil {
		t.Fatalf("unknown parameter must be refused")
	}
	if got := len(db.executed()); got != 0 {
		t.Fatalf("refused save must not reach the database, executed %d statements", got)
	}
}

// TestSaveScenarioSeedRange covers the scenario_seed BIGINT domain: zero and
// MaxInt64 are admitted, and the value round-trips the saved view at full
// width.
func TestSaveScenarioSeedRange(t *testing.T) {
	for _, seed := range []int64{0, 9223372036854775807} {
		db := fresh()
		for _, obj := range []string{ParamArrivalRate, ParamServiceRate, ParamRunDuration, ParamScenarioSeed, "recipes", "simulation_parameters"} {
			db.model.objects[obj] = true
		}
		store := New("h", 5432, "u", "p", "d", db)
		ctx := context.Background()
		if _, _, err := store.Save(ctx, []Entry{{Parameter: ParamScenarioSeed, ID: 5, Value: seed}}, nil); err != nil {
			t.Fatalf("scenario_seed %d must be admitted: %v", seed, err)
		}
		if db.model.entries[ParamScenarioSeed][5] != seed {
			t.Fatalf("saved scenario_seed = %d, want %d", db.model.entries[ParamScenarioSeed][5], seed)
		}
	}
}

// TestSaveSingleTransactionUpserts is the single-transaction save test:
// entries are INSERTed when new and UPDATEd when the process assigned them
// before (the live-locators ruling); recipes are INSERTed for new
// parameterset_ids and their locator columns UPDATEd for owned ids — all in
// one transaction.
func TestSaveSingleTransactionUpserts(t *testing.T) {
	db := fresh()
	for _, obj := range []string{ParamArrivalRate, ParamServiceRate, ParamRunDuration, ParamScenarioSeed, "recipes", "simulation_parameters"} {
		db.model.objects[obj] = true
	}
	store := New("h", 5432, "u", "p", "d", db)
	ctx := context.Background()

	// First save: four fresh entries + one fresh recipe (all INSERTs).
	n, m, err := store.Save(ctx,
		[]Entry{
			{Parameter: ParamArrivalRate, ID: 5, Value: 2},
			{Parameter: ParamServiceRate, ID: 5, Value: 4},
			{Parameter: ParamRunDuration, ID: 5, Value: 100},
			{Parameter: ParamScenarioSeed, ID: 5, Value: 1001},
		},
		[]Recipe{{ParametersetID: 5, ArrivalRateID: 5, ServiceRateID: 5, RunDurationID: 5, ScenarioSeedID: 5}})
	if err != nil {
		t.Fatalf("first save: %v", err)
	}
	if n != 4 || m != 1 {
		t.Fatalf("first save counts = %d/%d, want 4/1", n, m)
	}
	if db.model.entries[ParamArrivalRate][5] != 2 || db.model.recipes[5] != (recipeFKs{5, 5, 5, 5, "image"}) {
		t.Fatalf("first save did not land: %+v", db.model)
	}

	// Second save: the same owned ids with edited values and an edited
	// locator, plus one new recipe — the entries UPDATE, the owned recipe
	// UPDATEs its FKs, the new recipe INSERTs.
	n, m, err = store.Save(ctx,
		[]Entry{
			{Parameter: ParamArrivalRate, ID: 5, Value: 3},
			{Parameter: ParamServiceRate, ID: 5, Value: 5},
			{Parameter: ParamRunDuration, ID: 5, Value: 120},
			{Parameter: ParamScenarioSeed, ID: 5, Value: 1002},
		},
		[]Recipe{
			{ParametersetID: 5, ArrivalRateID: 5, ServiceRateID: 5, RunDurationID: 5, ScenarioSeedID: 5},
			{ParametersetID: 6, ArrivalRateID: 5, ServiceRateID: 5, RunDurationID: 5, ScenarioSeedID: 5},
		})
	if err != nil {
		t.Fatalf("second save: %v", err)
	}
	if n != 4 || m != 2 {
		t.Fatalf("second save counts = %d/%d, want 4/2", n, m)
	}
	// The live-locators ruling: the saved design's resolved values track the
	// edited entries until the next save.
	rows, err := store.ViewRows(ctx)
	if err != nil {
		t.Fatalf("view rows: %v", err)
	}
	want := []ViewRow{{5, 3, 5, 120, 1002}, {6, 3, 5, 120, 1002}}
	if len(rows) != len(want) || rows[0] != want[0] || rows[1] != want[1] {
		t.Fatalf("view after live-locator update = %v, want %v", rows, want)
	}
}

// TestSaveRollbackOnMidTransactionFailure proves atomicity: a failure on a
// late statement rolls back the whole transaction — the earlier entry
// writes in the same save do not land.
func TestSaveRollbackOnMidTransactionFailure(t *testing.T) {
	db := fresh()
	for _, obj := range []string{ParamArrivalRate, ParamServiceRate, ParamRunDuration, ParamScenarioSeed, "recipes", "simulation_parameters"} {
		db.model.objects[obj] = true
	}
	db.injectFail("INSERT INTO public.recipes")
	store := New("h", 5432, "u", "p", "d", db)
	ctx := context.Background()

	_, _, err := store.Save(ctx,
		[]Entry{{Parameter: ParamArrivalRate, ID: 5, Value: 2}},
		[]Recipe{{ParametersetID: 5, ArrivalRateID: 5, ServiceRateID: 5, RunDurationID: 5, ScenarioSeedID: 5}})
	if err == nil {
		t.Fatalf("injected failure must surface")
	}
	if db.tx != nil {
		t.Fatalf("transaction must be closed after the failed save")
	}
	if v, ok := db.model.entries[ParamArrivalRate][5]; ok && v != 0 {
		t.Fatalf("the entry write must roll back with the recipe failure, got %d", v)
	}
	if len(db.model.recipes) != 0 {
		t.Fatalf("the recipe write must not land, got %v", db.model.recipes)
	}
}

// TestViewRowsProjection covers the view read: the full projection, all
// rows, baseline included, sorted by parameterset_id.
func TestViewRowsProjection(t *testing.T) {
	db := seeded()
	store := New("h", 5432, "u", "p", "d", db)
	ctx := context.Background()
	rows, err := store.ViewRows(ctx)
	if err != nil {
		t.Fatalf("view rows: %v", err)
	}
	want := []ViewRow{
		{1, 2, 4, 100, 1001}, {2, 3, 5, 120, 1002}, {3, 4, 7, 150, 1003}, {4, 5, 8, 180, 1004},
	}
	if len(rows) != len(want) {
		t.Fatalf("rows = %v, want %v", rows, want)
	}
	for i := range want {
		if rows[i] != want[i] {
			t.Fatalf("row %d = %v, want %v", i, rows[i], want[i])
		}
	}
}

// TestResolvePreflight covers the pre-flight read: resolvable ids return
// empty, unresolvable ids are reported in the requested order (deduped).
func TestResolvePreflight(t *testing.T) {
	db := seeded()
	store := New("h", 5432, "u", "p", "d", db)
	ctx := context.Background()
	if missing, err := store.Resolve(ctx, []int{1, 4}); err != nil || len(missing) != 0 {
		t.Fatalf("baseline ids must resolve: missing %v err %v", missing, err)
	}
	if missing, err := store.Resolve(ctx, []int{99, 7, 99}); err != nil {
		t.Fatalf("resolve: %v", err)
	} else if len(missing) != 2 || missing[0] != 99 || missing[1] != 7 {
		t.Fatalf("missing = %v, want [99 7]", missing)
	}
	if missing, err := store.Resolve(ctx, nil); err != nil || missing != nil {
		t.Fatalf("empty resolve: %v %v", missing, err)
	}
}

// TestEnsureSchemaLegacyRecipesFailsClosed is the parity fail-closed test: a
// pre-existing recipes table created before the artifact_mode column exists
// is incompatible. EnsureSchema refuses with an actionable diagnostic, issues
// no ALTER or destructive statement, and leaves the pre-existing data
// intact.
func TestEnsureSchemaLegacyRecipesFailsClosed(t *testing.T) {
	db := newFakeDB(legacyPrecreatedSchema())
	store := New("h", 5432, "u", "p", "d", db)
	err := store.EnsureSchema(context.Background())
	if err == nil {
		t.Fatalf("legacy recipes table must fail startup")
	}
	if !strings.Contains(err.Error(), "artifact_mode") {
		t.Fatalf("diagnostic must name the missing column: %v", err)
	}
	if !strings.Contains(err.Error(), "reinstall") {
		t.Fatalf("diagnostic must be actionable (reinstall): %v", err)
	}
	// No mutation: the DDL ran as no-ops (the table pre-existed) and the
	// baseline rows are untouched.
	if db.model.recipesHasArtifactMode {
		t.Fatalf("the legacy table must not be migrated by the parity check")
	}
	if len(db.model.recipes) != 4 {
		t.Fatalf("pre-existing recipe rows must be untouched: %v", db.model.recipes)
	}
	for _, stmt := range db.executed() {
		upper := strings.ToUpper(strings.TrimSpace(stmt))
		if strings.HasPrefix(upper, "ALTER") || strings.HasPrefix(upper, "DROP") || strings.HasPrefix(upper, "TRUNCATE") {
			t.Fatalf("parity check must not issue a destructive or migration statement: %s", stmt)
		}
	}
}

// TestEnsureSchemaExtraColumnFailsClosed covers the extra-column parity
// refusal: a recipes table carrying an unexpected column is incompatible and
// fails startup without mutation.
func TestEnsureSchemaExtraColumnFailsClosed(t *testing.T) {
	db := newFakeDB(precreatedSchema(true))
	db.model.recipesExtraColumn = "legacy_note"
	store := New("h", 5432, "u", "p", "d", db)
	err := store.EnsureSchema(context.Background())
	if err == nil {
		t.Fatalf("extra-column recipes table must fail startup")
	}
	if !strings.Contains(err.Error(), "legacy_note") {
		t.Fatalf("diagnostic must name the extra column: %v", err)
	}
	if db.model.recipesExtraColumn == "" || len(db.model.recipes) != 4 {
		t.Fatalf("the pre-existing table must not be mutated: extra=%q rows=%d", db.model.recipesExtraColumn, len(db.model.recipes))
	}
}

// TestSaveArtifactModeRoundTrip covers the artifact_mode persistence: each of
// the three modes is stored verbatim, an omitted (empty) mode resolves to the
// image default before the write, and an invalid mode is refused before any
// database write.
func TestSaveArtifactModeRoundTrip(t *testing.T) {
	db := fresh()
	for _, obj := range []string{ParamArrivalRate, ParamServiceRate, ParamRunDuration, ParamScenarioSeed, "recipes", "simulation_parameters"} {
		db.model.objects[obj] = true
	}
	db.model.recipesHasArtifactMode = true
	store := New("h", 5432, "u", "p", "d", db)
	ctx := context.Background()

	// The locator FK targets: one entry per parameter at id 5.
	if _, _, err := store.Save(ctx,
		[]Entry{
			{Parameter: ParamArrivalRate, ID: 5, Value: 2},
			{Parameter: ParamServiceRate, ID: 5, Value: 4},
			{Parameter: ParamRunDuration, ID: 5, Value: 100},
			{Parameter: ParamScenarioSeed, ID: 5, Value: 1001},
		}, nil); err != nil {
		t.Fatalf("seed entries: %v", err)
	}

	for i, mode := range []string{"image", "configmap", "both"} {
		id := 6 + i
		n, m, err := store.Save(ctx, nil,
			[]Recipe{{ParametersetID: id, ArrivalRateID: 5, ServiceRateID: 5, RunDurationID: 5, ScenarioSeedID: 5, ArtifactMode: mode}})
		if err != nil {
			t.Fatalf("save mode %q: %v", mode, err)
		}
		if n != 0 || m != 1 {
			t.Fatalf("save mode %q counts = %d/%d, want 0/1", mode, n, m)
		}
		if got := db.model.recipes[id].ArtifactMode; got != mode {
			t.Fatalf("mode %q stored as %q", mode, got)
		}
	}

	// An omitted mode resolves to the image default.
	n, m, err := store.Save(ctx, nil,
		[]Recipe{{ParametersetID: 9, ArrivalRateID: 5, ServiceRateID: 5, RunDurationID: 5, ScenarioSeedID: 5}})
	if err != nil {
		t.Fatalf("save omitted mode: %v", err)
	}
	if n != 0 || m != 1 {
		t.Fatalf("omitted mode counts = %d/%d, want 0/1", n, m)
	}
	if got := db.model.recipes[9].ArtifactMode; got != "image" {
		t.Fatalf("omitted mode stored as %q, want image", got)
	}

	// An invalid explicit mode is refused before any write.
	before := len(db.executed())
	_, _, err = store.Save(ctx, nil,
		[]Recipe{{ParametersetID: 10, ArrivalRateID: 5, ServiceRateID: 5, RunDurationID: 5, ScenarioSeedID: 5, ArtifactMode: "banana"}})
	if err == nil {
		t.Fatalf("invalid artifact_mode must be refused")
	}
	if len(db.executed()) != before {
		t.Fatalf("refused mode must not reach the database")
	}
}

// TestSaveArtifactModeUpdate covers the live-locators ruling for the mode: an
// owned recipe's artifact_mode is UPDATEd on a later save.
func TestSaveArtifactModeUpdate(t *testing.T) {
	db := fresh()
	for _, obj := range []string{ParamArrivalRate, ParamServiceRate, ParamRunDuration, ParamScenarioSeed, "recipes", "simulation_parameters"} {
		db.model.objects[obj] = true
	}
	db.model.recipesHasArtifactMode = true
	store := New("h", 5432, "u", "p", "d", db)
	ctx := context.Background()

	if _, _, err := store.Save(ctx,
		[]Entry{
			{Parameter: ParamArrivalRate, ID: 5, Value: 2},
			{Parameter: ParamServiceRate, ID: 5, Value: 4},
			{Parameter: ParamRunDuration, ID: 5, Value: 100},
			{Parameter: ParamScenarioSeed, ID: 5, Value: 1001},
		},
		[]Recipe{{ParametersetID: 6, ArrivalRateID: 5, ServiceRateID: 5, RunDurationID: 5, ScenarioSeedID: 5, ArtifactMode: "image"}}); err != nil {
		t.Fatalf("first save: %v", err)
	}
	if _, _, err := store.Save(ctx, nil,
		[]Recipe{{ParametersetID: 6, ArrivalRateID: 5, ServiceRateID: 5, RunDurationID: 5, ScenarioSeedID: 5, ArtifactMode: "configmap"}}); err != nil {
		t.Fatalf("second save: %v", err)
	}
	if got := db.model.recipes[6].ArtifactMode; got != "configmap" {
		t.Fatalf("mode not updated on re-save: %q", got)
	}
}
