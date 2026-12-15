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

// Package workspace owns the per-attempt on-disk workspace and the single
// credential-free durable outcome marker (ready-outcome.json) for the
// reference Translator.
//
// The attempt workspace is /workspace/scenario-<scenario-id>/attempt-<attempt>.
// The framework checks for a retained outcome before removing or recreating
// build input: only an attempt with no retained outcome and no recoverable
// registry tag has its build directory recreated. It retains the workspace
// until ready publication and server-confirmed request acknowledgement both
// succeed, then removes the attempt workspace.
//
// The whole translation attempt is the replay unit. ready-outcome.json
// contains outcome (success|empty_failure), scenario ID, translation attempt,
// ready subject, full experiment UID, and the artifact output mode
// (image, configmap, both; empty for a legacy image-only marker or an
// empty-failure marker written when the recipe mode was unresolvable). A
// success additionally contains the deterministic tag and digest for the
// image-bearing modes and the exact accepted ConfigMap file bytes for the
// map-bearing modes; an empty failure contains an empty image and a short
// non-sensitive failure class. The complete file is written to a temporary
// file in the same directory and renamed over the marker before publishing
// ready, so a crash never leaves a partial marker. Redelivery of an attempt
// with a valid retained marker republishes the identical ready message — the
// same image reference and the same file data — without regeneration or
// rebuild.
package workspace

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/D4NS3U/cbse/component-templates/translator/internal/wire"
)

const (
	markerName     = "ready-outcome.json"
	markerTmpName  = ".ready-outcome.json.tmp"
	buildDirName   = "runner"
	mapDirName     = "configmap"
	dockerfileName = "Dockerfile"
)

// Outcome values.
const (
	OutcomeSuccess      = "success"
	OutcomeEmptyFailure = "empty_failure"
)

// Marker is the single credential-free durable outcome format. The map data
// carries only the accepted non-secret file bytes (UTF-8 filename to text);
// it never carries result database configuration, connection details,
// registry material, or any credential.
type Marker struct {
	Outcome       string `json:"outcome"`
	ScenarioID    int    `json:"scenario_id"`
	Attempt       int    `json:"translation_attempt"`
	ReadySubject  string `json:"ready_subject"`
	ExperimentUID string `json:"experiment_uid"`
	// Mode is the artifact output mode of the accepted outcome (image,
	// configmap, both). It is empty for a legacy image-only marker written
	// before the mode existed and for an empty-failure marker written when
	// the recipe mode was unresolvable.
	Mode string `json:"mode,omitempty"`
	// Success-only fields.
	Tag    string `json:"tag,omitempty"`
	Digest string `json:"digest,omitempty"`
	// ConfigMap carries the exact accepted file bytes for the map-bearing
	// success outcomes (configmap and both); it is empty for image-only
	// outcomes and every empty failure.
	ConfigMap map[string]string `json:"configmap,omitempty"`
	// Empty-failure-only fields.
	EmptyImage   bool   `json:"empty_image,omitempty"`
	FailureClass string `json:"failure_class,omitempty"`
}

// Workspace manages the per-attempt directories under a base workspace root.
type Workspace struct {
	Root string
}

// New returns a Workspace rooted at root (typically /workspace).
func New(root string) *Workspace {
	return &Workspace{Root: root}
}

// AttemptDir returns the absolute attempt directory path for the given
// scenario ID and translation attempt.
func (w *Workspace) AttemptDir(scenarioID, attempt int) string {
	return filepath.Join(w.Root, fmt.Sprintf("scenario-%d", scenarioID), fmt.Sprintf("attempt-%d", attempt))
}

// EnsureAttemptDir creates the attempt directory with 0755 permissions and
// returns its path.
func (w *Workspace) EnsureAttemptDir(scenarioID, attempt int) (string, error) {
	dir := w.AttemptDir(scenarioID, attempt)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("create attempt dir: %w", err)
	}
	return dir, nil
}

// RemoveAttemptDir removes the attempt workspace after a terminal
// acknowledged outcome. A missing directory is success.
func (w *Workspace) RemoveAttemptDir(scenarioID, attempt int) error {
	dir := w.AttemptDir(scenarioID, attempt)
	if err := os.RemoveAll(dir); err != nil {
		return fmt.Errorf("remove attempt dir: %w", err)
	}
	// Best-effort: remove the now-empty scenario directory.
	_ = os.Remove(filepath.Dir(dir))
	return nil
}

// MarkerPath returns the marker file path within dir.
func MarkerPath(dir string) string {
	return filepath.Join(dir, markerName)
}

// WriteMarker atomically writes the outcome marker to dir: it writes the
// complete file to a temporary file in the same directory and renames it over
// the marker. A crash therefore never leaves a partial marker.
func WriteMarker(dir string, m Marker) error {
	if err := validateMarkerFields(m); err != nil {
		return err
	}
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal marker: %w", err)
	}
	tmp := filepath.Join(dir, markerTmpName)
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return fmt.Errorf("write marker temp: %w", err)
	}
	if err := os.Rename(tmp, MarkerPath(dir)); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("rename marker: %w", err)
	}
	return nil
}

// ReadMarker reads the marker from dir. If no marker exists it returns
// (nil, false, nil).
func ReadMarker(dir string) (*Marker, bool, error) {
	data, err := os.ReadFile(MarkerPath(dir))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("read marker: %w", err)
	}
	var m Marker
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, false, fmt.Errorf("unmarshal marker: %w", err)
	}
	return &m, true, nil
}

// MarkerExists reports whether a marker file exists in dir.
func MarkerExists(dir string) bool {
	_, err := os.Stat(MarkerPath(dir))
	return err == nil
}

// ValidateMarker reports whether m is a well-formed marker that belongs to the
// given experiment UID, scenario ID, attempt, and ready subject, with
// outcome-specific fields consistent with its outcome and artifact mode. A
// valid marker is authoritative for that attempt: it republishes the exact
// accepted ready message. requestedMode is the artifact mode resolved from
// the redelivered request recipe ("" when the recipe does not resolve); a
// marker whose recorded mode conflicts with a resolvable requested mode is
// invalid rather than reusable.
func ValidateMarker(m *Marker, uid string, scenarioID, attempt int, readySubject, requestedMode string) error {
	if m == nil {
		return errors.New("nil marker")
	}
	if err := validateMarkerFields(*m); err != nil {
		return err
	}
	if m.ExperimentUID != uid {
		return fmt.Errorf("marker experiment UID %q != %q", m.ExperimentUID, uid)
	}
	if m.ScenarioID != scenarioID {
		return fmt.Errorf("marker scenario ID %d != %d", m.ScenarioID, scenarioID)
	}
	if m.Attempt != attempt {
		return fmt.Errorf("marker attempt %d != %d", m.Attempt, attempt)
	}
	if m.ReadySubject != readySubject {
		return fmt.Errorf("marker ready subject %q != %q", m.ReadySubject, readySubject)
	}
	// Cross-check the recorded mode against the redelivered request. A marker
	// with an empty mode is a legacy image-only marker (success) or an
	// empty-failure marker written when the mode was unresolvable; it can
	// only satisfy an image request (or no resolvable request at all).
	if requestedMode != "" {
		switch {
		case m.Mode == "":
			if m.Outcome == OutcomeSuccess && requestedMode != "image" {
				return fmt.Errorf("marker mode %q does not satisfy request mode %q", m.Mode, requestedMode)
			}
		case m.Mode != requestedMode:
			return fmt.Errorf("marker mode %q != request mode %q", m.Mode, requestedMode)
		}
	}
	return nil
}

// validateMarkerFields validates the outcome value, the artifact mode, and the
// outcome-specific fields without comparing against a request identity.
func validateMarkerFields(m Marker) error {
	switch m.Outcome {
	case OutcomeSuccess:
		if m.EmptyImage {
			return errors.New("success marker must not set empty_image")
		}
		if m.FailureClass != "" {
			return errors.New("success marker must not set failure_class")
		}
		switch m.Mode {
		case "":
			// Legacy image-only marker: image artifacts, no file data.
			if m.Tag == "" {
				return errors.New("success marker missing tag")
			}
			if m.Digest == "" {
				return errors.New("success marker missing digest")
			}
			if len(m.ConfigMap) != 0 {
				return errors.New("legacy image-only success marker must not carry configmap data")
			}
		case "image":
			if m.Tag == "" {
				return errors.New("image success marker missing tag")
			}
			if m.Digest == "" {
				return errors.New("image success marker missing digest")
			}
			if len(m.ConfigMap) != 0 {
				return errors.New("image-only success marker must not carry configmap data")
			}
		case "configmap":
			if m.Tag != "" || m.Digest != "" {
				return errors.New("configmap-only success marker must not set tag or digest")
			}
			if err := validMapData(m.ConfigMap); err != nil {
				return err
			}
		case "both":
			if m.Tag == "" {
				return errors.New("both-mode success marker missing tag")
			}
			if m.Digest == "" {
				return errors.New("both-mode success marker missing digest")
			}
			if err := validMapData(m.ConfigMap); err != nil {
				return err
			}
		default:
			return fmt.Errorf("unknown marker mode %q", m.Mode)
		}
	case OutcomeEmptyFailure:
		if !m.EmptyImage {
			return errors.New("empty_failure marker must set empty_image")
		}
		if m.FailureClass == "" {
			return errors.New("empty_failure marker missing failure_class")
		}
		if m.Tag != "" || m.Digest != "" {
			return errors.New("empty_failure marker must not set tag or digest")
		}
		if len(m.ConfigMap) != 0 {
			return errors.New("empty_failure marker must not carry configmap data")
		}
		if m.Mode != "" {
			switch m.Mode {
			case "image", "configmap", "both":
			default:
				return fmt.Errorf("unknown marker mode %q", m.Mode)
			}
		}
	default:
		return fmt.Errorf("unknown outcome %q", m.Outcome)
	}
	if m.ScenarioID <= 0 {
		return errors.New("marker scenario ID must be positive")
	}
	if m.Attempt <= 0 {
		return errors.New("marker attempt must be positive")
	}
	if m.ReadySubject == "" {
		return errors.New("marker ready subject is empty")
	}
	if m.ExperimentUID == "" {
		return errors.New("marker experiment UID is empty")
	}
	return nil
}

// validMapData validates the accepted file bytes of a map-bearing success
// marker: a nonempty flat map of safe UTF-8 filenames to text within the
// decoded-size ceiling (no partial success is ever durable).
func validMapData(m map[string]string) error {
	if len(m) == 0 {
		return errors.New("map-bearing success marker missing configmap data")
	}
	if err := wire.ValidateConfigMap(m); err != nil {
		return err
	}
	return nil
}

// MapDir returns the generated map-data directory path within an attempt
// workspace (the exact file bytes the generator emits for the map-bearing
// modes).
func MapDir(dir string) string {
	return filepath.Join(dir, mapDirName)
}

// ReadMap reads the generated map-data directory in dir into a flat map of
// filename to file bytes. A missing directory is (nil, nil). A directory
// that contains subdirectories or non-UTF-8 content is an error (a partial
// or corrupted generation is never reusable).
func ReadMap(dir string) (map[string]string, error) {
	entries, err := os.ReadDir(MapDir(dir))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read configmap dir: %w", err)
	}
	out := make(map[string]string, len(entries))
	for _, e := range entries {
		if e.IsDir() {
			return nil, fmt.Errorf("configmap dir contains subdirectory %q (flat files only)", e.Name())
		}
		data, err := os.ReadFile(filepath.Join(MapDir(dir), e.Name()))
		if err != nil {
			return nil, fmt.Errorf("read configmap file %s: %w", e.Name(), err)
		}
		out[e.Name()] = string(data)
	}
	return out, nil
}

// BuildInputExists reports whether any generated input (runner/ dir,
// Dockerfile, or generated configmap/ map data) exists in dir.
func BuildInputExists(dir string) bool {
	if _, err := os.Stat(filepath.Join(dir, buildDirName)); err == nil {
		return true
	}
	if _, err := os.Stat(filepath.Join(dir, dockerfileName)); err == nil {
		return true
	}
	if _, err := os.Stat(MapDir(dir)); err == nil {
		return true
	}
	return false
}

// RemoveBuildInput removes all generated input (runner/ dir, Dockerfile, and
// generated configmap/ map data) from dir so a fresh generation writes a
// complete context and stale map bytes can never be paired with a new
// outcome. A missing input is success.
func RemoveBuildInput(dir string) error {
	for _, name := range []string{buildDirName, dockerfileName, mapDirName} {
		if err := os.RemoveAll(filepath.Join(dir, name)); err != nil {
			return fmt.Errorf("remove build input %s: %w", name, err)
		}
	}
	return nil
}
