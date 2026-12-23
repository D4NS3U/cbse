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
	"bytes"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestPythonRunnerConformance runs the embedded Python runner test suites:
//
//   - test_database_endpoint: the S05-A3 cross-client endpoint conformance
//     suite (the generated runner leg, now on the flat database_endpoint
//     module that ships both baked and as ConfigMap data).
//   - test_main, test_result, test_resultdb: pure-logic runner unit tests
//     (entrypoint stream consumption and exact provenance across all three
//     entrypoint variants, result-record fields, append-only Result DB
//     SQL/transaction structure and shape verification) that run without
//     simpy or psycopg.
//   - test_model: the SimPy queue-horizon, no-completion, and PRNG tests, which
//     skip when simpy is not installed.
//   - test_runner_modes: the three-mode acceptance — the actual reference
//     model executed in image-only, both, and ConfigMap-only mode from
//     read-only mounted files with non-root semantics, skipped when simpy
//     or a non-root process is unavailable.
//
// The suites run against the shipped modules written from the embed.FS, with
// the D3 runner-base cbse_random source directory on PYTHONPATH so the
// generated-runner tests import the real base module instead of a duplicate
// fixture implementation. The whole test is skipped when python3 is
// unavailable.
func TestPythonRunnerConformance(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not available; skipping Python runner conformance")
	}
	// Guard: the shipped flat endpoint module must declare the 10-second
	// shared deadline.
	data, err := runnerFS.ReadFile("runnermod/database_endpoint.py")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "RESOLUTION_DEADLINE_SECONDS = 10.0") {
		t.Fatalf("embedded database_endpoint.py must declare RESOLUTION_DEADLINE_SECONDS = 10.0")
	}
	// The old package layout must be gone: the accepted file data is a flat
	// map of filename to text and cannot express a package directory.
	if _, err := runnerFS.ReadFile("runnermod/database_endpoint/__init__.py"); err == nil {
		t.Fatal("the database_endpoint package layout must not ship in the generated runner (flat module only)")
	}

	// The D3 runner-base source directory (component-templates/translator/
	// runner-base) as an absolute path relative to this package; the
	// entrypoint tests import cbse_random from exactly this path through
	// PYTHONPATH.
	runnerBaseDir := filepath.Join("..", "..", "runner-base")
	if info, err := os.Stat(filepath.Join(runnerBaseDir, "cbse_random.py")); err != nil || !info.Mode().IsRegular() {
		t.Fatalf("D3 runner-base source cbse_random.py must exist for the generated-runner tests: %v", err)
	}
	absRunnerBaseDir, err := filepath.Abs(runnerBaseDir)
	if err != nil {
		t.Fatalf("abs runner-base dir: %v", err)
	}
	t.Setenv("PYTHONPATH", absRunnerBaseDir)

	dir := t.TempDir()
	// Write the entire shipped runnermod (modules + test files), excluding
	// __pycache__, so the suites run against the shipped code.
	if err := writeRunnermod(t, dir); err != nil {
		t.Fatal(err)
	}

	// Guard: every shipped entrypoint template consumes the base-image
	// facade and the shipped context carries no private derivation module.
	for _, template := range []string{"main_baked.py", "main_mounted.py", "main_map.py"} {
		mainSrc, err := runnerFS.ReadFile("runnermod/" + template)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(mainSrc), "cbse_random.derive_stream()") ||
			!strings.Contains(string(mainSrc), "random.Random(stream.effective_seed)") {
			t.Fatalf("embedded %s must consume the base-image cbse_random facade:\n%s", template, mainSrc)
		}
	}
	if _, err := runnerFS.ReadFile("runnermod/seed.py"); err == nil {
		t.Fatal("the transitional seed.py must not ship in the generated runner")
	}

	// Runner unit suites: endpoint conformance (flat module), entrypoints for
	// all three modes, pure-logic result/DB tests, the SimPy model (skips
	// without simpy), and the three-mode actual-model acceptance (skips
	// without simpy or under root).
	if out, err := runPython(t, dir, "python3", "-m", "unittest",
		"test_database_endpoint", "test_main", "test_result", "test_resultdb", "test_model", "test_runner_modes"); err != nil {
		t.Fatalf("runner unit tests failed: %v\n%s", err, out)
	} else if !strings.Contains(out, "OK") {
		t.Fatalf("runner unit tests did not report OK:\n%s", out)
	}
}

func writeRunnermod(t *testing.T, dir string) error {
	return fs.WalkDir(runnerFS, "runnermod", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if strings.Contains(path, "__pycache__") {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}
		rel := strings.TrimPrefix(path, "runnermod/")
		dest := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
			return err
		}
		b, err := runnerFS.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(dest, b, 0o644)
	})
}

func runPython(t *testing.T, dir string, name string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		return out.String(), err
	}
	return out.String(), nil
}
