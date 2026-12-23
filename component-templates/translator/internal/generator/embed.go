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

// embed.go ships the runner runtime modules (the SimPy model, result sink,
// Result DB client, flat database_endpoint contract module, and the three
// entrypoint templates) as embedded files the generator copies into the
// generated runners and map data. The modules contain no credentials and are
// shipped code, not separately deployed services.
//
// The entrypoint templates are selected per artifact mode and written under
// the fixed file name main.py:
//
//   - main_baked.py    — image-only mode: baked scenario.json and resultdb.json.
//   - main_mounted.py  — both mode: mounted scenario.json, baked resultdb.json.
//   - main_map.py      — ConfigMap-only mode: mounted scenario.json and the
//     Result DB connection from the mounted experiment Secret.
package generator

import (
	"embed"
	"fmt"
	"os"
	"path/filepath"
)

//go:embed all:runnermod
var runnerFS embed.FS

// sharedRunnerModules are the flat runner modules shipped beside every
// generated entrypoint (baked in the image for image and both modes, and as
// flat ConfigMap data entries for ConfigMap-only mode). They are identical in
// every mode so the reference model behaves the same wherever it runs.
var sharedRunnerModules = []string{
	"model.py",
	"result.py",
	"resultdb.py",
	"database_endpoint.py",
}

// copySharedRunnerModules copies the shared runner modules into destDir
// (0644). Test files (test_*) and __pycache__ entries never ship.
func copySharedRunnerModules(destDir string) error {
	for _, name := range sharedRunnerModules {
		data, err := runnerFS.ReadFile("runnermod/" + name)
		if err != nil {
			return fmt.Errorf("generator: read embedded %s: %w", name, err)
		}
		if err := os.WriteFile(filepath.Join(destDir, name), data, 0o644); err != nil {
			return fmt.Errorf("generator: write %s: %w", name, err)
		}
	}
	return nil
}

// copyMainTemplate writes the selected entrypoint template (main_baked.py,
// main_mounted.py, or main_map.py) into destDir under the fixed file name
// main.py. The template content is trusted shipped code; the generator never
// interpolates recipe strings into it.
func copyMainTemplate(destDir, template string) error {
	data, err := runnerFS.ReadFile("runnermod/" + template)
	if err != nil {
		return fmt.Errorf("generator: read embedded entrypoint template %s: %w", template, err)
	}
	if err := os.WriteFile(filepath.Join(destDir, "main.py"), data, 0o644); err != nil {
		return fmt.Errorf("generator: write main.py: %w", err)
	}
	return nil
}
