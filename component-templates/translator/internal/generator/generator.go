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

// Package generator defines the replaceable model-generator boundary for the
// reference Translator framework. The framework owns request consumption,
// BuildKit, registry, ready publication, and acknowledgement; the generator
// owns only model-specific decisions: validating recipe_info, performing the
// predefined Scenario Detail Database parameter lookup, and writing the
// generated input into the attempt workspace.
//
// The package ships the reference example generator: a small parameterizable
// SimPy single-server queue whose parameters are looked up from the Scenario
// Detail Database by a positive integer parameterset_id carried in recipe_info.
// A user-defined generator may replace this package without reimplementing
// the handoff protocol, provided it preserves the Generator interface and the
// dependency direction (the generator never consumes NATS messages, calls
// BuildKit, pushes images, publishes ready messages, or acknowledges
// deliveries).
//
// Artifact output modes. The recipe locator carries an optional
// artifact_mode (image, configmap, both; omitted is the image default):
//
//   - image: Generate writes the complete Docker build context (the runner
//     modules, the baked scenario parameters and Result DB connection, and
//     the Dockerfile). No map data.
//   - configmap: Generate writes only the flat map data files under
//     configmap/ (the Python entrypoint, the required local modules, and the
//     scenario parameters). No build context: no Dockerfile, no runner
//     directory, no Result DB connection material of any kind.
//   - both: Generate writes the Docker build context WITHOUT a baked
//     scenario.json (the generated image reads the mounted scenario.json;
//     no competing baked copy) plus the flat map data (scenario.json only)
//     under configmap/. The image and the map carry the same scenario bytes
//     for the same attempt.
//
// The map data is generated from trusted templates and typed values only —
// recipe strings are never interpolated into code — and is validated against
// the accepted file-data contract (flat UTF-8 names, safe keys, and the
// inclusive 512 KiB decoded-size ceiling) before the files are written. The
// map never carries resultdb.json, database connection material, registry
// material, or credentials.
package generator

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/D4NS3U/cbse/component-templates/translator/internal/databaseendpoint"
	"github.com/D4NS3U/cbse/component-templates/translator/internal/dbconfig"
	"github.com/D4NS3U/cbse/component-templates/translator/internal/detaildb"
	"github.com/D4NS3U/cbse/component-templates/translator/internal/wire"
)

// DatabaseConfig is the exact set of PostgreSQL connection fields the framework
// passes to the generator. It mirrors dbconfig.DatabaseConfig so the generator
// package does not export a second type.
type DatabaseConfig = dbconfig.DatabaseConfig

// GenerationInput is the data the framework passes to the generator for one
// scenario attempt. The generator performs the Detail DB lookup using
// DetailDatabase and bakes only ResultDatabase into the generated runner image
// (image and both modes); it must not bake DetailDatabase credentials into the
// image and must never write Result DB connection material into the map data.
type GenerationInput struct {
	ScenarioID         int
	TranslationAttempt int
	RecipeInfo         json.RawMessage
	ConfidenceMetric   *float64
	BaseImage          string
	Workspace          string
	DetailDatabase     DatabaseConfig
	ResultDatabase     DatabaseConfig
}

// Generator is the replaceable model-generator boundary. Mode resolves the
// recipe's artifact output mode without performing any other generation work
// (the framework branches its workflow on the mode before generating).
// Generate writes the mode's generated input into in.Workspace and returns
// the resolved mode. It must not consume NATS messages, call BuildKit, push
// images, publish ready messages, or acknowledge deliveries.
type Generator interface {
	// Mode resolves the artifact output mode (image, configmap, both) for
	// recipeInfo. An invalid recipe is a RecipeError (a permanent
	// generator-input failure).
	Mode(ctx context.Context, recipeInfo json.RawMessage) (string, error)
	// Generate writes the generated input for one attempt into in.Workspace
	// and returns the resolved artifact output mode.
	Generate(ctx context.Context, in GenerationInput) (string, error)
}

// ExampleGenerator is the reference SimPy single-server-queue generator.
type ExampleGenerator struct {
	// Connector opens the Scenario Detail Database connection. It defaults to
	// the real pgx connector; tests inject a fake.
	Connector detaildb.Connector
	// Resolver resolves DNS hosts for the Detail DB dial. It defaults to the
	// process net.Resolver; tests inject a fake.
	Resolver databaseendpoint.Resolver
}

// NewExampleGenerator returns the reference generator with the real pgx
// connector and process default resolver.
func NewExampleGenerator() *ExampleGenerator {
	return &ExampleGenerator{Connector: detaildb.PgxConnector{}}
}

// RecipeError is a permanent generator-input failure: recipe_info is missing,
// null, malformed, a non-object, lacks a positive integer parameterset_id,
// carries an unknown field, carries an explicit invalid artifact_mode, or the
// resolved artifact mode is not supported by this generator. The framework
// treats it as a generator failure and follows the confirmed empty-image
// workflow.
type RecipeError struct{ msg string }

func (e *RecipeError) Error() string { return "recipe_info: " + e.msg }

// Artifact output mode values carried by recipe_info.artifact_mode (the
// reference recipe locator the EDS publishes). The three-value domain matches
// the EDS wire contract; an omitted field is the legacy image default.
const (
	// ArtifactModeImage requests only the Translator-generated runner image.
	ArtifactModeImage = "image"
	// ArtifactModeConfigMap requests only the accepted ConfigMap file data
	// (the effective runner image is the experiment base digest; no image
	// generation, build, push, or generated-image lookup).
	ArtifactModeConfigMap = "configmap"
	// ArtifactModeBoth requests the accepted runner image and the ConfigMap
	// file data.
	ArtifactModeBoth = "both"
)

// MapDirName is the generated map-data directory name within the attempt
// workspace (the exact file bytes the framework publishes as the accepted
// ConfigMap data for the map-bearing modes).
const MapDirName = "configmap"

// ValidateRecipe validates the strict reference-recipe locator contract:
// exactly one JSON object with a positive integer parameterset_id and, when
// present, an artifact_mode that is one of image, configmap, or both. An
// omitted artifact_mode is the legacy image default; an explicit null,
// a non-string value, and an unknown string are rejected (an invalid value
// is never a default), and any other unknown field is rejected. It returns
// the validated parameterset_id and the resolved artifact mode.
func (g *ExampleGenerator) ValidateRecipe(recipeInfo json.RawMessage) (int, string, error) {
	if len(recipeInfo) == 0 || string(recipeInfo) == "null" {
		return 0, "", &RecipeError{msg: "missing or null"}
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(recipeInfo, &obj); err != nil {
		return 0, "", &RecipeError{msg: "malformed JSON"}
	}
	for key := range obj {
		switch key {
		case "parameterset_id", "artifact_mode":
		default:
			return 0, "", &RecipeError{msg: "unknown field " + key + " (allowed: parameterset_id, artifact_mode)"}
		}
	}
	raw, ok := obj["parameterset_id"]
	if !ok {
		return 0, "", &RecipeError{msg: "missing parameterset_id"}
	}
	if string(raw) == "null" {
		return 0, "", &RecipeError{msg: "parameterset_id is null"}
	}
	var id int
	if err := json.Unmarshal(raw, &id); err != nil {
		return 0, "", &RecipeError{msg: "parameterset_id is not an integer"}
	}
	if id <= 0 {
		return 0, "", &RecipeError{msg: "parameterset_id must be a positive integer"}
	}
	mode := ArtifactModeImage
	if modeRaw, ok := obj["artifact_mode"]; ok {
		if string(modeRaw) == "null" {
			return 0, "", &RecipeError{msg: "artifact_mode is null (an explicit null is not an omission)"}
		}
		var modeString string
		if err := json.Unmarshal(modeRaw, &modeString); err != nil {
			return 0, "", &RecipeError{msg: "artifact_mode is not a string"}
		}
		switch modeString {
		case ArtifactModeImage, ArtifactModeConfigMap, ArtifactModeBoth:
			mode = modeString
		default:
			return 0, "", &RecipeError{msg: "artifact_mode " + modeString + " must be one of image, configmap, both"}
		}
	}
	return id, mode, nil
}

// Mode resolves the recipe's artifact output mode without performing any
// other generation work. An invalid recipe is a RecipeError.
func (g *ExampleGenerator) Mode(ctx context.Context, recipeInfo json.RawMessage) (string, error) {
	_, mode, err := g.ValidateRecipe(recipeInfo)
	if err != nil {
		return "", err
	}
	return mode, nil
}

// Generate validates the recipe, performs the predefined Scenario Detail
// Database parameter lookup, and writes the mode's generated input into
// in.Workspace. It returns the resolved artifact output mode.
//
//   - image: the complete Docker build context (runner modules, baked
//     scenario.json, baked resultdb.json, Dockerfile).
//   - configmap: the flat map data files under configmap/ (entrypoint,
//     required local modules, scenario.json). No build context and no Result
//     DB connection material: the runner base executes the mounted entrypoint
//     and the Result DB connection arrives through the mounted experiment
//     Secret, never through the map.
//   - both: the Docker build context without a baked scenario.json (the
//     generated image reads the mounted scenario.json; no competing baked
//     copy) plus the flat map data (scenario.json only) under configmap/.
//
// The map data is generated from trusted templates and typed values (recipe
// strings are never interpolated into code) and is validated against the
// accepted file-data contract before any file is written.
func (g *ExampleGenerator) Generate(ctx context.Context, in GenerationInput) (string, error) {
	if in.Workspace == "" {
		return "", fmt.Errorf("generator: workspace is empty")
	}
	if in.BaseImage == "" {
		return "", fmt.Errorf("generator: base image is empty")
	}
	parametersetID, mode, err := g.ValidateRecipe(in.RecipeInfo)
	if err != nil {
		return "", err
	}

	connector := g.Connector
	if connector == nil {
		connector = detaildb.PgxConnector{}
	}
	res, err := detaildb.Lookup(ctx, in.DetailDatabase, parametersetID, g.Resolver, connector)
	if err != nil {
		return "", err
	}

	// The exact scenario.json bytes for this attempt (typed values only, no
	// seed): shared by the baked image copy (image mode) and the map data
	// (configmap and both modes). The same attempt always produces the same
	// bytes, so the image and the map are consistent.
	scenarioBytes, err := scenarioJSONBytes(in.ScenarioID, parametersetID, res)
	if err != nil {
		return "", err
	}

	switch mode {
	case ArtifactModeImage:
		return mode, g.generateImageContext(in, scenarioBytes)
	case ArtifactModeConfigMap:
		return mode, g.generateMapOnly(in, scenarioBytes)
	case ArtifactModeBoth:
		return mode, g.generateBoth(in, scenarioBytes)
	}
	return "", &RecipeError{msg: "artifact mode " + mode + " is not supported by the reference generator"}
}

// generateImageContext writes the existing image-only Docker build context:
// the runner modules, the baked scenario.json, the baked resultdb.json, and
// the Dockerfile. No map data.
func (g *ExampleGenerator) generateImageContext(in GenerationInput, scenarioBytes []byte) error {
	runnerDir := filepath.Join(in.Workspace, "runner")
	if err := os.MkdirAll(runnerDir, 0o755); err != nil {
		return fmt.Errorf("generator: create runner dir: %w", err)
	}
	if err := copySharedRunnerModules(runnerDir); err != nil {
		return err
	}
	if err := copyMainTemplate(runnerDir, "main_baked.py"); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(runnerDir, "scenario.json"), scenarioBytes, 0o644); err != nil {
		return fmt.Errorf("generator: write scenario.json: %w", err)
	}
	if err := writeResultDBConfig(runnerDir, in.ResultDatabase); err != nil {
		return err
	}
	return writeDockerfile(in.Workspace, in.BaseImage)
}

// generateMapOnly writes the ConfigMap-only map data files under configmap/:
// the Python entrypoint, the required local modules, and scenario.json. No
// Docker build context, no runner directory, and no Result DB connection
// material of any kind (the connection arrives through the mounted
// experiment Secret, never through the map).
func (g *ExampleGenerator) generateMapOnly(in GenerationInput, scenarioBytes []byte) error {
	files := map[string][]byte{
		"scenario.json":        scenarioBytes,
		"main.py":              mustEmbeddedFile("main_map.py"),
		"model.py":             mustEmbeddedFile("model.py"),
		"result.py":            mustEmbeddedFile("result.py"),
		"resultdb.py":          mustEmbeddedFile("resultdb.py"),
		"database_endpoint.py": mustEmbeddedFile("database_endpoint.py"),
	}
	if err := writeValidatedMap(in.Workspace, files); err != nil {
		return err
	}
	return nil
}

// generateBoth writes the combined-mode input: the Docker build context
// WITHOUT a baked scenario.json (the generated image reads the mounted
// scenario.json; no competing baked copy) plus the flat map data
// (scenario.json only) under configmap/.
func (g *ExampleGenerator) generateBoth(in GenerationInput, scenarioBytes []byte) error {
	runnerDir := filepath.Join(in.Workspace, "runner")
	if err := os.MkdirAll(runnerDir, 0o755); err != nil {
		return fmt.Errorf("generator: create runner dir: %w", err)
	}
	if err := copySharedRunnerModules(runnerDir); err != nil {
		return err
	}
	if err := copyMainTemplate(runnerDir, "main_mounted.py"); err != nil {
		return err
	}
	// The Result DB connection stays on its baked protected path in the
	// generated image; the map carries only the non-secret scenario data.
	if err := writeResultDBConfig(runnerDir, in.ResultDatabase); err != nil {
		return err
	}
	if err := writeDockerfile(in.Workspace, in.BaseImage); err != nil {
		return err
	}
	return writeValidatedMap(in.Workspace, map[string][]byte{"scenario.json": scenarioBytes})
}

// writeValidatedMap enforces the accepted file-data contract on the map
// before any file is written: a nonempty flat map of safe UTF-8 names to
// text within the inclusive 512 KiB decoded-size ceiling. Diagnostics report
// sizes, not file bodies.
func writeValidatedMap(workspace string, files map[string][]byte) error {
	asStrings := make(map[string]string, len(files))
	for name, data := range files {
		asStrings[name] = string(data)
	}
	if err := wire.ValidateConfigMap(asStrings); err != nil {
		return fmt.Errorf("generator: generated map data: %w", err)
	}
	mapDir := filepath.Join(workspace, MapDirName)
	if err := os.MkdirAll(mapDir, 0o755); err != nil {
		return fmt.Errorf("generator: create map dir: %w", err)
	}
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(mapDir, name), data, 0o644); err != nil {
			return fmt.Errorf("generator: write map file %s: %w", name, err)
		}
	}
	return nil
}

// mustEmbeddedFile returns the content of one shipped runner template. The
// templates are embedded at build time and always present; a missing entry is
// a generator bug, not a runtime condition.
func mustEmbeddedFile(name string) []byte {
	data, err := runnerFS.ReadFile("runnermod/" + name)
	if err != nil {
		panic(fmt.Sprintf("generator: embedded runner template %s: %v", name, err))
	}
	return data
}

// scenarioJSONBytes marshals the scenario identity and the looked-up model
// parameters (typed values only) into the exact scenario.json bytes.
//
// The generated scenario file carries no seed: the scenario seed is published
// by the EDS on the scenario-batch wire, persisted by the Scenario Manager,
// and delivered to the runner by SM; the generated image must not bake a
// second seed copy (the renamed Detail DB view stays available to the EDS).
func scenarioJSONBytes(scenarioID, parametersetID int, res detaildb.LookupResult) ([]byte, error) {
	scenario := map[string]int{
		"scenario_id":     scenarioID,
		"parameterset_id": parametersetID,
		"arrival_rate":    res.ArrivalRate,
		"service_rate":    res.ServiceRate,
		"run_duration":    res.RunDuration,
	}
	data, err := json.MarshalIndent(scenario, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("generator: marshal scenario.json: %w", err)
	}
	return data, nil
}

// writeResultDBConfig bakes the Result DB connection configuration into the
// runner image. This is the trusted-prototype assumption that the generated
// image contains Result DB credentials; the framework never prints or annotates
// these values, and the connection material never enters the map data.
func writeResultDBConfig(runnerDir string, db DatabaseConfig) error {
	cfg := map[string]any{
		"host":     db.Host,
		"port":     db.Port,
		"dbname":   db.DBName,
		"user":     db.User,
		"password": db.Password,
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return fmt.Errorf("generator: marshal resultdb.json: %w", err)
	}
	return writeFile(filepath.Join(runnerDir, "resultdb.json"), data, 0o600)
}

// writeDockerfile writes the generated Dockerfile. It uses the digest-pinned
// runner smoke base image, copies only the generated runner files and baked
// Result DB configuration, sets a numeric non-root user, and defines the model
// launcher as its entrypoint. It does not reinstall unversioned dependencies.
func writeDockerfile(workspace, baseImage string) error {
	dockerfile := fmt.Sprintf(`# Generated by the CBSE reference Translator framework. Do not edit.
FROM %s
WORKDIR /runner
COPY --chown=1000:1000 runner/ /runner/
USER 1000:1000
ENTRYPOINT ["python3", "/runner/main.py"]
`, baseImage)
	return writeFile(filepath.Join(workspace, "Dockerfile"), []byte(dockerfile), 0o644)
}

// writeFile writes data to path with the given permissions and ensures the
// parent directory exists.
func writeFile(path string, data []byte, mode os.FileMode) error {
	if err := os.WriteFile(path, data, mode); err != nil {
		return fmt.Errorf("generator: write %s: %w", filepath.Base(path), err)
	}
	return nil
}
