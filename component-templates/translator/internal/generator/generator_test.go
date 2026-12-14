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

package generator

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/D4NS3U/cbse/component-templates/translator/internal/dbconfig"
	"github.com/D4NS3U/cbse/component-templates/translator/internal/detaildb"
	"github.com/D4NS3U/cbse/component-templates/translator/internal/wire"
)

// fakeRows serves scripted rows of four ints.
type fakeRows struct {
	rows [][]int
	idx  int
}

func (r *fakeRows) Next() bool {
	if r.idx < len(r.rows) {
		r.idx++
		return true
	}
	return false
}
func (r *fakeRows) Scan(dest ...any) error {
	row := r.rows[r.idx-1]
	for i := range dest {
		*(dest[i].(*int)) = row[i]
	}
	return nil
}
func (r *fakeRows) Close() error { return nil }
func (r *fakeRows) Err() error   { return nil }

type fakeConn struct {
	q func() (detaildb.Rows, error)
}

func (c *fakeConn) Exec(context.Context, string, ...any) error { return nil }
func (c *fakeConn) Query(context.Context, string, ...any) (detaildb.Rows, error) {
	return c.q()
}
func (c *fakeConn) Close(context.Context) error { return nil }

type fakeConnector struct {
	conn func() (detaildb.Rows, error)
}

func (f fakeConnector) Connect(ctx context.Context, host string, port int32, user, password, dbname string) (detaildb.Conn, error) {
	return &fakeConn{q: f.conn}, nil
}

func TestValidateRecipe(t *testing.T) {
	g := NewExampleGenerator()
	cases := []struct {
		name   string
		raw    string
		wantID int
		wantMo string
		err    bool
	}{
		{"valid", `{"parameterset_id": 1}`, 1, "image", false},
		{"valid larger", `{"parameterset_id": 42}`, 42, "image", false},
		{"missing", ``, 0, "", true},
		{"null", `null`, 0, "", true},
		{"malformed", `{not json}`, 0, "", true},
		{"non-object", `5`, 0, "", true},
		{"array", `[1,2]`, 0, "", true},
		{"missing key", `{"other": 1}`, 0, "", true},
		{"null id", `{"parameterset_id": null}`, 0, "", true},
		{"non-int id", `{"parameterset_id": "1"}`, 0, "", true},
		{"zero", `{"parameterset_id": 0}`, 0, "", true},
		{"negative", `{"parameterset_id": -1}`, 0, "", true},
		{"unknown field", `{"parameterset_id": 1, "other": 2}`, 0, "", true},
		{"explicit image mode", `{"parameterset_id": 5, "artifact_mode": "image"}`, 5, "image", false},
		{"explicit configmap mode", `{"parameterset_id": 5, "artifact_mode": "configmap"}`, 5, "configmap", false},
		{"explicit both mode", `{"parameterset_id": 5, "artifact_mode": "both"}`, 5, "both", false},
		{"mode only, no id", `{"artifact_mode": "image"}`, 0, "", true},
		{"explicit null mode", `{"parameterset_id": 1, "artifact_mode": null}`, 0, "", true},
		{"number mode", `{"parameterset_id": 1, "artifact_mode": 1}`, 0, "", true},
		{"object mode", `{"parameterset_id": 1, "artifact_mode": {"m": "image"}}`, 0, "", true},
		{"unknown mode string", `{"parameterset_id": 1, "artifact_mode": "banana"}`, 0, "", true},
		{"empty mode string", `{"parameterset_id": 1, "artifact_mode": ""}`, 0, "", true},
		{"capitalized mode", `{"parameterset_id": 1, "artifact_mode": "Image"}`, 0, "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			id, mode, err := g.ValidateRecipe(json.RawMessage(tc.raw))
			if tc.err {
				if err == nil {
					t.Fatalf("ValidateRecipe(%q) = %d %q, want error", tc.raw, id, mode)
				}
				return
			}
			if err != nil {
				t.Fatalf("ValidateRecipe(%q) err = %v", tc.raw, err)
			}
			if id != tc.wantID {
				t.Fatalf("ValidateRecipe(%q) id = %d, want %d", tc.raw, id, tc.wantID)
			}
			if mode != tc.wantMo {
				t.Fatalf("ValidateRecipe(%q) mode = %q, want %q", tc.raw, mode, tc.wantMo)
			}
		})
	}
}

// TestGenerateExplicitImageModeReachesGeneration proves the A1 correction:
// the updated image-only recipe locator (parameterset_id plus an explicit
// artifact_mode of image) reaches normal image generation — the same build
// context the legacy one-field locator produces.
func TestGenerateExplicitImageModeReachesGeneration(t *testing.T) {
	g := NewExampleGenerator()
	g.Connector = fakeConnector{conn: func() (detaildb.Rows, error) {
		return &fakeRows{rows: [][]int{{2, 4, 100}}}, nil
	}}
	ws := t.TempDir()
	err := g.Generate(context.Background(), GenerationInput{
		ScenarioID:         7,
		TranslationAttempt: 1,
		RecipeInfo:         json.RawMessage(`{"parameterset_id": 1, "artifact_mode": "image"}`),
		BaseImage:          "registry.example.com/proj/runner-base@sha256:" + strings.Repeat("a", 64),
		Workspace:          ws,
		DetailDatabase:     dbconfig.DatabaseConfig{Host: "127.0.0.1", Port: 5432, DBName: "detaildb", User: "du", Password: "dpswd"},
		ResultDatabase:     dbconfig.DatabaseConfig{Host: "result.example.com", Port: 5433, DBName: "resultdb", User: "ru", Password: "rpswd"},
	})
	if err != nil {
		t.Fatalf("Generate (explicit image mode) err = %v", err)
	}
	sj, err := os.ReadFile(filepath.Join(ws, "runner", "scenario.json"))
	if err != nil {
		t.Fatal(err)
	}
	var sm map[string]int
	if err := json.Unmarshal(sj, &sm); err != nil {
		t.Fatal(err)
	}
	if sm["parameterset_id"] != 1 || sm["arrival_rate"] != 2 || sm["service_rate"] != 4 || sm["run_duration"] != 100 {
		t.Fatalf("scenario.json model parameters = %v", sm)
	}
}

// TestGenerateNonImageModeRefusedBeforeLookup pins the A1 boundary: a
// configmap or both recipe is a permanent generator-input failure, NOT a
// valid image-only outcome — no lookup runs and no build input is written.
func TestGenerateNonImageModeRefusedBeforeLookup(t *testing.T) {
	for _, mode := range []string{"configmap", "both"} {
		t.Run(mode, func(t *testing.T) {
			calls := 0
			g := NewExampleGenerator()
			g.Connector = fakeConnector{conn: func() (detaildb.Rows, error) {
				calls++
				return &fakeRows{rows: [][]int{{2, 4, 100}}}, nil
			}}
			ws := t.TempDir()
			err := g.Generate(context.Background(), GenerationInput{
				ScenarioID:         1,
				TranslationAttempt: 1,
				RecipeInfo:         json.RawMessage(`{"parameterset_id": 1, "artifact_mode": "` + mode + `"}`),
				BaseImage:          "img@sha256:" + strings.Repeat("a", 64),
				Workspace:          ws,
				DetailDatabase:     dbconfig.DatabaseConfig{Host: "127.0.0.1", Port: 5432, DBName: "d", User: "u", Password: "p"},
				ResultDatabase:     dbconfig.DatabaseConfig{Host: "127.0.0.1", Port: 5432, DBName: "d", User: "u", Password: "p"},
			})
			if err == nil {
				t.Fatalf("mode %q must be refused by the A1 reference generator", mode)
			}
			if !strings.HasPrefix(err.Error(), "recipe_info:") || !strings.Contains(err.Error(), "not supported by the reference generator") {
				t.Fatalf("mode %q error = %v; want the RecipeError mode-support refusal", mode, err)
			}
			if calls != 0 {
				t.Fatalf("mode %q: lookup must not run; connector calls = %d", mode, calls)
			}
			if _, err := os.Stat(filepath.Join(ws, "Dockerfile")); !os.IsNotExist(err) {
				t.Fatalf("mode %q: no build input may be written", mode)
			}
		})
	}
}

// TestEDSImageModeRecipeShapeReachesGeneration is the regression for the
// r1 smoke failure: the exact two-field recipe locator the reference EDS
// publishes for an image recipe (parameterset_id plus an explicit
// artifact_mode of image) is routed through the real Translator request
// decode (wire.DecodeRequest) and the real ExampleGenerator validation and
// generation — not an opaque decoder or a mock generator.
func TestEDSImageModeRecipeShapeReachesGeneration(t *testing.T) {
	// The exact request payload shape the Scenario Manager publishes with the
	// EDS-published recipe locator (image mode).
	payload := []byte(`{"id":7,"translation_attempt":1,"recipe_info":{"parameterset_id":5,"artifact_mode":"image"},"confidence_metric":null}`)
	req, err := wire.DecodeRequest(payload)
	if err != nil {
		t.Fatalf("DecodeRequest (EDS image-mode shape) err = %v", err)
	}
	if !req.HasUsableIdentity() {
		t.Fatalf("decoded request lacks usable identity: %+v", req)
	}

	g := NewExampleGenerator()
	g.Connector = fakeConnector{conn: func() (detaildb.Rows, error) {
		return &fakeRows{rows: [][]int{{2, 4, 100}}}, nil
	}}
	ws := t.TempDir()
	err = g.Generate(context.Background(), GenerationInput{
		ScenarioID:         req.ID,
		TranslationAttempt: req.TranslationAttempt,
		RecipeInfo:         req.RecipeInfo,
		ConfidenceMetric:   req.ConfidenceMetric,
		BaseImage:          "registry.example.com/proj/runner-base@sha256:" + strings.Repeat("a", 64),
		Workspace:          ws,
		DetailDatabase:     dbconfig.DatabaseConfig{Host: "127.0.0.1", Port: 5432, DBName: "detaildb", User: "du", Password: "dpswd"},
		ResultDatabase:     dbconfig.DatabaseConfig{Host: "result.example.com", Port: 5433, DBName: "resultdb", User: "ru", Password: "rpswd"},
	})
	if err != nil {
		t.Fatalf("Generate (decoded EDS image-mode recipe) err = %v", err)
	}
	sj, err := os.ReadFile(filepath.Join(ws, "runner", "scenario.json"))
	if err != nil {
		t.Fatal(err)
	}
	var sm map[string]int
	if err := json.Unmarshal(sj, &sm); err != nil {
		t.Fatal(err)
	}
	if sm["parameterset_id"] != 5 || sm["scenario_id"] != 7 {
		t.Fatalf("scenario.json = %v; want the decoded recipe locator and scenario identity", sm)
	}

	// The legacy one-field locator (pre-mode EDS shape) must keep working.
	legacy := []byte(`{"id":7,"translation_attempt":2,"recipe_info":{"parameterset_id":5},"confidence_metric":null}`)
	reqLegacy, err := wire.DecodeRequest(legacy)
	if err != nil {
		t.Fatalf("DecodeRequest (legacy shape) err = %v", err)
	}
	ws2 := t.TempDir()
	err = g.Generate(context.Background(), GenerationInput{
		ScenarioID:         reqLegacy.ID,
		TranslationAttempt: reqLegacy.TranslationAttempt,
		RecipeInfo:         reqLegacy.RecipeInfo,
		BaseImage:          "registry.example.com/proj/runner-base@sha256:" + strings.Repeat("a", 64),
		Workspace:          ws2,
		DetailDatabase:     dbconfig.DatabaseConfig{Host: "127.0.0.1", Port: 5432, DBName: "detaildb", User: "du", Password: "dpswd"},
		ResultDatabase:     dbconfig.DatabaseConfig{Host: "result.example.com", Port: 5433, DBName: "resultdb", User: "ru", Password: "rpswd"},
	})
	if err != nil {
		t.Fatalf("Generate (legacy recipe shape) err = %v", err)
	}
}

func TestGenerateWritesBuildContext(t *testing.T) {
	g := NewExampleGenerator()
	g.Connector = fakeConnector{conn: func() (detaildb.Rows, error) {
		return &fakeRows{rows: [][]int{{2, 4, 100}}}, nil
	}}
	ws := t.TempDir()
	detail := dbconfig.DatabaseConfig{Host: "127.0.0.1", Port: 5432, DBName: "detaildb", User: "du", Password: "dpswd"}
	result := dbconfig.DatabaseConfig{Host: "result.example.com", Port: 5433, DBName: "resultdb", User: "ru", Password: "rpswd"}
	err := g.Generate(context.Background(), GenerationInput{
		ScenarioID:         7,
		TranslationAttempt: 1,
		RecipeInfo:         json.RawMessage(`{"parameterset_id": 1}`),
		BaseImage:          "registry.example.com/proj/runner-base@sha256:" + strings.Repeat("a", 64),
		Workspace:          ws,
		DetailDatabase:     detail,
		ResultDatabase:     result,
	})
	if err != nil {
		t.Fatalf("Generate err = %v", err)
	}
	df, err := os.ReadFile(filepath.Join(ws, "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(df), "FROM registry.example.com/proj/runner-base@sha256:") {
		t.Fatalf("Dockerfile missing digest-pinned FROM: %s", df)
	}
	if !strings.Contains(string(df), "USER 1000:1000") {
		t.Fatalf("Dockerfile missing non-root user: %s", df)
	}
	if !strings.Contains(string(df), `ENTRYPOINT ["python3", "/runner/main.py"]`) {
		t.Fatalf("Dockerfile missing entrypoint: %s", df)
	}
	// The generated Dockerfile inherits the supplied digest-pinned base as-is
	// and neither copies nor reinstalls the derivation module: the base image
	// supplies cbse_random at its fixed root-owned path on the base
	// PYTHONPATH, so the generated context adds no Python packages, no
	// requirements lock, and no copy of the module.
	for _, forbidden := range []string{"cbse_random", "pip install", "requirements", "RUN "} {
		if strings.Contains(string(df), forbidden) {
			t.Fatalf("Dockerfile must only inherit the digest base and copy the runner context, found %q in:\n%s", forbidden, df)
		}
	}
	sj, err := os.ReadFile(filepath.Join(ws, "runner", "scenario.json"))
	if err != nil {
		t.Fatal(err)
	}
	var sm map[string]int
	if err := json.Unmarshal(sj, &sm); err != nil {
		t.Fatal(err)
	}
	if sm["scenario_id"] != 7 || sm["parameterset_id"] != 1 || sm["arrival_rate"] != 2 || sm["service_rate"] != 4 || sm["run_duration"] != 100 {
		t.Fatalf("scenario.json model parameters = %v", sm)
	}
	// The generated scenario file carries model parameters but no seed:
	// the scenario seed travels on the EDS wire, is persisted by the
	// Scenario Manager, and is delivered to the runner by SM; the generated
	// image must not bake a second seed copy.
	if len(sm) != 5 {
		t.Fatalf("scenario.json must carry exactly the five model fields: %v", sm)
	}
	for key := range sm {
		if strings.Contains(key, "seed") {
			t.Fatalf("scenario.json must not carry a seed field, got %q", key)
		}
	}
	rj, err := os.ReadFile(filepath.Join(ws, "runner", "resultdb.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rj), "rpswd") {
		t.Fatalf("resultdb.json missing ResultDB password")
	}
	if strings.Contains(string(rj), "dpswd") {
		t.Fatalf("resultdb.json must not contain DetailDB password")
	}
	for _, p := range []string{"main.py", "model.py", "result.py", "resultdb.py", "database_endpoint/dns.py", "database_endpoint/ipv4.py", "database_endpoint/ipv6.py", "database_endpoint/dispatcher.py"} {
		if _, err := os.Stat(filepath.Join(ws, "runner", p)); err != nil {
			t.Fatalf("missing embedded runner file %s: %v", p, err)
		}
	}
	// The obsolete local-derivation module is gone: the derivation ships in
	// the immutable base image, and no private copy may be generated.
	if _, err := os.Stat(filepath.Join(ws, "runner", "seed.py")); err == nil {
		t.Fatal("seed.py must not ship in the generated runner (the derivation lives in the base image)")
	}
	// The entrypoint consumes the base-image facade and carries no hostname,
	// local hash, or retired seed-contract reference.
	mainSrc, err := os.ReadFile(filepath.Join(ws, "runner", "main.py"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"cbse_random.derive_stream()", "random.Random(stream.effective_seed)"} {
		if !strings.Contains(string(mainSrc), want) {
			t.Fatalf("main.py must contain %q:\n%s", want, mainSrc)
		}
	}
	for _, forbidden := range []string{"gethostname", "seed_policy", "derive_seed"} {
		if strings.Contains(string(mainSrc), forbidden) {
			t.Fatalf("main.py must not reference %q:\n%s", forbidden, mainSrc)
		}
	}
	if _, err := os.Stat(filepath.Join(ws, "runner", "database_endpoint", "test_dispatcher.py")); err == nil {
		t.Fatal("test_dispatcher.py must not be embedded in the runner")
	}
}

func TestGenerateBadRecipeFailsBeforeLookup(t *testing.T) {
	calls := 0
	g := NewExampleGenerator()
	g.Connector = fakeConnector{conn: func() (detaildb.Rows, error) {
		calls++
		return &fakeRows{rows: [][]int{{2, 4, 100}}}, nil
	}}
	err := g.Generate(context.Background(), GenerationInput{
		ScenarioID:         1,
		TranslationAttempt: 1,
		RecipeInfo:         json.RawMessage(`{"parameterset_id": 0}`),
		BaseImage:          "img@sha256:" + strings.Repeat("a", 64),
		Workspace:          t.TempDir(),
		DetailDatabase:     dbconfig.DatabaseConfig{Host: "127.0.0.1", Port: 5432, DBName: "d", User: "u", Password: "p"},
		ResultDatabase:     dbconfig.DatabaseConfig{Host: "127.0.0.1", Port: 5432, DBName: "d", User: "u", Password: "p"},
	})
	if err == nil {
		t.Fatal("bad recipe must fail")
	}
	if calls != 0 {
		t.Fatalf("lookup must not run on a bad recipe; connector calls = %d", calls)
	}
}
