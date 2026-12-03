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

package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// ProjectIDByNamespaceAndName resolves the project id for the exact
// (namespace, name) pair. It returns ErrProjectNotFound (wrapping
// sql.ErrNoRows) when no row matches, so callers can distinguish "not yet
// registered" from a database error.
func ProjectIDByNamespaceAndName(ctx context.Context, db DB, namespace, project string) (int, error) {
	if err := validateIdentPair(namespace, project); err != nil {
		return 0, err
	}
	var id int
	query := fmt.Sprintf(`SELECT id FROM %s WHERE project_namespace = $1 AND project_name = $2`, ProjectTable())
	err := db.QueryRowContext(ctx, query, namespace, project).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrProjectNotFound
	}
	if err != nil {
		return 0, fmt.Errorf("resolve project %s/%s: %w", namespace, project, err)
	}
	return id, nil
}

// ErrRootSeedMismatch is returned when an idempotent project registration or
// intake verification finds an existing project row whose stored root_seed
// differs from the supplied live-CR value. The scientific identity is never
// overwritten: the caller fails closed.
var ErrRootSeedMismatch = errors.New("project root seed mismatch")

// RegisterProject idempotently registers the exact (namespace, name) pair with
// the experiment's root seed and returns its project id. If the row already
// exists, registration succeeds only when the stored root_seed equals the
// supplied rootSeed (idempotent re-registration of the same scientific
// identity); a mismatch fails closed with ErrRootSeedMismatch without
// overwriting the stored value. project_namespace and project_name are copied
// without normalization from the experiment's metadata.namespace and
// metadata.name; rootSeed is the live experiment's spec.randomness.rootSeed
// (0..9223372036854775807), read and validated by the caller.
//
// RegisterProject does not manage the SM finalizer; the caller adds the
// finalizer before registering and re-gets the object after the patch. If the
// experiment has begun deletion between the finalizer patch and registration,
// the caller enters deletion cleanup instead of registering.
func RegisterProject(ctx context.Context, db DB, namespace, project string, rootSeed int64) (int, error) {
	if err := validateIdentPair(namespace, project); err != nil {
		return 0, err
	}
	if rootSeed < 0 {
		return 0, fmt.Errorf("root seed %d must be in 0..9223372036854775807", rootSeed)
	}
	table := ProjectTable()
	// INSERT ... ON CONFLICT DO NOTHING; if the conflict suppressed the insert,
	// RETURNING yields no row, so verify the stored root seed against the
	// supplied one and return the existing id.
	query := fmt.Sprintf(`INSERT INTO %s (project_namespace, project_name, root_seed) VALUES ($1, $2, $3)
ON CONFLICT (project_namespace, project_name) DO NOTHING
RETURNING id`, table)
	var id int
	err := db.QueryRowContext(ctx, query, namespace, project, rootSeed).Scan(&id)
	if err == nil {
		return id, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("register project %s/%s: %w", namespace, project, err)
	}
	// Conflict suppressed the insert: the row pre-exists. Idempotent only when
	// the stored root seed equals the supplied one; a mismatch is a scientific
	// identity conflict and fails closed.
	var stored int64
	verify := fmt.Sprintf(`SELECT root_seed FROM %s WHERE project_namespace = $1 AND project_name = $2`, table)
	err = db.QueryRowContext(ctx, verify, namespace, project).Scan(&stored)
	if errors.Is(err, sql.ErrNoRows) {
		// The row vanished between the conflict and the verify (concurrent
		// deletion): fall through to the plain resolution, which reports the
		// absent or re-created row to the caller.
		return ProjectIDByNamespaceAndName(ctx, db, namespace, project)
	}
	if err != nil {
		return 0, fmt.Errorf("verify project root seed %s/%s: %w", namespace, project, err)
	}
	if stored != rootSeed {
		return 0, fmt.Errorf("%w: project %s/%s stores root seed %d, supplied %d", ErrRootSeedMismatch, namespace, project, stored, rootSeed)
	}
	id, err = ProjectIDByNamespaceAndName(ctx, db, namespace, project)
	if err != nil {
		return 0, err
	}
	return id, nil
}

// DeleteProjectByNamespaceAndName deletes the project row for the exact
// (namespace, name) pair. Deleting the project row cascades to its scenario
// rows via the scenario_status.project_id ON DELETE CASCADE foreign key. A
// missing row is success (cleanup is already satisfied).
func DeleteProjectByNamespaceAndName(ctx context.Context, db DB, namespace, project string) error {
	if err := validateIdentPair(namespace, project); err != nil {
		return err
	}
	query := fmt.Sprintf(`DELETE FROM %s WHERE project_namespace = $1 AND project_name = $2`, ProjectTable())
	if _, err := db.ExecContext(ctx, query, namespace, project); err != nil {
		return fmt.Errorf("delete project %s/%s: %w", namespace, project, err)
	}
	return nil
}

func validateIdentPair(namespace, project string) error {
	namespace = strings.TrimSpace(namespace)
	project = strings.TrimSpace(project)
	if namespace == "" {
		return fmt.Errorf("project namespace must not be empty")
	}
	if project == "" {
		return fmt.Errorf("project name must not be empty")
	}
	return nil
}
