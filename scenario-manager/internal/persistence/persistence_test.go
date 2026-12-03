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
	"errors"
	"testing"
	"time"
)

// The validation guards run before any database access, so a nil DB exercises
// them without panicking.

func TestClaimScenarioForTranslationValidation(t *testing.T) {
	var store Store
	if _, err := ClaimScenarioForTranslation(context.Background(), store, 0); !errors.Is(err, errPositiveID) {
		t.Fatalf("err = %v; want errPositiveID", err)
	}
	if _, err := ClaimScenarioForTranslation(context.Background(), store, -1); !errors.Is(err, errPositiveID) {
		t.Fatalf("err = %v; want errPositiveID", err)
	}
}

func TestMarkTranslationPublishStartedValidation(t *testing.T) {
	var db DB
	if _, err := MarkTranslationPublishStarted(context.Background(), db, 0, 1); !errors.Is(err, errPositiveID) {
		t.Fatalf("id: %v", err)
	}
	if _, err := MarkTranslationPublishStarted(context.Background(), db, 1, 0); !errors.Is(err, errPositiveAttempt) {
		t.Fatalf("attempt: %v", err)
	}
}

func TestMarkScenarioTranslationRequestPublishedValidation(t *testing.T) {
	var db DB
	if _, err := MarkScenarioTranslationRequestPublished(context.Background(), db, 0, 1); !errors.Is(err, errPositiveID) {
		t.Fatalf("id: %v", err)
	}
	if _, err := MarkScenarioTranslationRequestPublished(context.Background(), db, 1, 0); !errors.Is(err, errPositiveAttempt) {
		t.Fatalf("attempt: %v", err)
	}
}

func TestCancelUnpublishedTranslationClaimValidation(t *testing.T) {
	var db DB
	if _, err := CancelUnpublishedTranslationClaim(context.Background(), db, 0, 1); !errors.Is(err, errPositiveID) {
		t.Fatalf("id: %v", err)
	}
	if _, err := CancelUnpublishedTranslationClaim(context.Background(), db, 1, 0); !errors.Is(err, errPositiveAttempt) {
		t.Fatalf("attempt: %v", err)
	}
}

func TestRecoverUnpublishedTranslationClaimValidation(t *testing.T) {
	var db DB
	ctx := context.Background()
	before := time.Now()
	if _, _, err := RecoverUnpublishedTranslationClaim(ctx, db, 0, 1, before, 3); !errors.Is(err, errPositiveID) {
		t.Fatalf("id: %v", err)
	}
	if _, _, err := RecoverUnpublishedTranslationClaim(ctx, db, 1, 0, before, 3); !errors.Is(err, errPositiveAttempt) {
		t.Fatalf("attempt: %v", err)
	}
	if _, _, err := RecoverUnpublishedTranslationClaim(ctx, db, 1, 1, time.Time{}, 3); err == nil {
		t.Fatal("zero claimedBefore: want error")
	}
	if _, _, err := RecoverUnpublishedTranslationClaim(ctx, db, 1, 1, before, 0); err == nil {
		t.Fatal("zero maxAttempts: want error")
	}
}

func TestMarkScenarioTranslationPublishFailedValidation(t *testing.T) {
	var db DB
	ctx := context.Background()
	if _, _, err := MarkScenarioTranslationPublishFailed(ctx, db, 0, 1, 3); !errors.Is(err, errPositiveID) {
		t.Fatalf("id: %v", err)
	}
	if _, _, err := MarkScenarioTranslationPublishFailed(ctx, db, 1, 0, 3); !errors.Is(err, errPositiveAttempt) {
		t.Fatalf("attempt: %v", err)
	}
	if _, _, err := MarkScenarioTranslationPublishFailed(ctx, db, 1, 1, 0); err == nil {
		t.Fatal("zero maxAttempts: want error")
	}
}

func TestMarkScenarioFinishedValidation(t *testing.T) {
	var db DB
	if _, err := MarkScenarioFinished(context.Background(), db, 0); err == nil {
		t.Fatal("zero id: want error")
	}
	if _, err := MarkScenarioFinished(context.Background(), db, -1); err == nil {
		t.Fatal("negative id: want error")
	}
}

func TestScenarioStateCountsByProjectValidation(t *testing.T) {
	var db DB
	if _, err := ScenarioStateCountsByProject(context.Background(), db, 0); err == nil {
		t.Fatal("zero project id: want error")
	}
	if _, err := ScenarioStateCountsByProject(context.Background(), db, -1); err == nil {
		t.Fatal("negative project id: want error")
	}
}

func TestClaimScenarioForEvaluationValidation(t *testing.T) {
	var store Store
	if _, _, err := ClaimScenarioForEvaluation(context.Background(), store, 0); !errors.Is(err, errPositiveID) {
		t.Fatalf("err = %v; want errPositiveID", err)
	}
	if _, _, err := ClaimScenarioForEvaluation(context.Background(), store, -1); !errors.Is(err, errPositiveID) {
		t.Fatalf("err = %v; want errPositiveID", err)
	}
}

func TestMarkEvaluationPublishStartedValidation(t *testing.T) {
	var db DB
	if _, err := MarkEvaluationPublishStarted(context.Background(), db, 0, 1); !errors.Is(err, errPositiveID) {
		t.Fatalf("id: %v", err)
	}
	if _, err := MarkEvaluationPublishStarted(context.Background(), db, 1, 0); !errors.Is(err, errPositiveAttempt) {
		t.Fatalf("attempt: %v", err)
	}
}

func TestMarkEvaluationRequestPublishedValidation(t *testing.T) {
	var db DB
	if _, err := MarkEvaluationRequestPublished(context.Background(), db, 0, 1); !errors.Is(err, errPositiveID) {
		t.Fatalf("id: %v", err)
	}
	if _, err := MarkEvaluationRequestPublished(context.Background(), db, 1, 0); !errors.Is(err, errPositiveAttempt) {
		t.Fatalf("attempt: %v", err)
	}
}

func TestClaimScenarioForEvaluationRoundValidation(t *testing.T) {
	var db DB
	ctx := context.Background()
	if _, _, err := ClaimScenarioForEvaluationRound(ctx, db, 0, 2); !errors.Is(err, errPositiveID) {
		t.Fatalf("id: %v", err)
	}
	// additionalRunners < 1 is rejected with the typed error, no SQL round-trip.
	if _, _, err := ClaimScenarioForEvaluationRound(ctx, db, 1, 0); !errors.Is(err, ErrInvalidAdditionalRunners) {
		t.Fatalf("zero additional runners: err = %v; want ErrInvalidAdditionalRunners", err)
	}
	if _, _, err := ClaimScenarioForEvaluationRound(ctx, db, 1, -3); !errors.Is(err, ErrInvalidAdditionalRunners) {
		t.Fatalf("negative additional runners: err = %v; want ErrInvalidAdditionalRunners", err)
	}
}

func TestMarkScenariosFailedForProjectValidation(t *testing.T) {
	var store Store
	if _, err := MarkScenariosFailedForProject(context.Background(), store, 0); err == nil {
		t.Fatal("zero projectID: want error")
	}
}

func TestProjectIdentValidation(t *testing.T) {
	var db DB
	ctx := context.Background()
	if _, err := ProjectIDByNamespaceAndName(ctx, db, "", "p"); err == nil {
		t.Fatal("empty namespace: want error")
	}
	if _, err := ProjectIDByNamespaceAndName(ctx, db, "ns", ""); err == nil {
		t.Fatal("empty project: want error")
	}
	if _, err := RegisterProject(ctx, db, "", "p", 123456789); err == nil {
		t.Fatal("empty namespace: want error")
	}
	if _, err := RegisterProject(ctx, db, "ns", "", 123456789); err == nil {
		t.Fatal("empty project: want error")
	}
	if err := DeleteProjectByNamespaceAndName(ctx, db, "", "p"); err == nil {
		t.Fatal("empty namespace: want error")
	}
	if err := DeleteProjectByNamespaceAndName(ctx, db, "ns", ""); err == nil {
		t.Fatal("empty project: want error")
	}
}

// TestRegisterProjectRootSeedGuards proves the root-seed guard that runs before
// any database access and that the mismatch sentinel is a distinct, stable
// error. A negative root seed is rejected up front (the range is
// 0..9223372036854775807). The stored-versus-supplied mismatch comparison is
// inherently DB-backed and is covered by
// TestRegisterProjectRootSeedMismatchFailsClosed.
func TestRegisterProjectRootSeedGuards(t *testing.T) {
	var db DB
	ctx := context.Background()
	if _, err := RegisterProject(ctx, db, "ns", "p", -1); err == nil {
		t.Fatal("negative root seed: want error before DB access")
	}
	if ErrRootSeedMismatch == nil {
		t.Fatal("ErrRootSeedMismatch must be a non-nil sentinel")
	}
	if errors.Is(ErrRootSeedMismatch, ErrProjectNotFound) {
		t.Fatal("ErrRootSeedMismatch must be distinct from ErrProjectNotFound")
	}
}

func TestEnsureSchemaValidation(t *testing.T) {
	if err := EnsureSchema(nil, nil); err == nil {
		t.Fatal("nil ctx: want error")
	}
	if err := EnsureSchema(context.Background(), nil); err == nil {
		t.Fatal("nil db: want error")
	}
}

func TestTableNameDefaults(t *testing.T) {
	// Env vars are unset in unit tests; defaults must be canonical.
	if got := ProjectTable(); got != ProjectTableDefault {
		t.Fatalf("ProjectTable = %q; want %q", got, ProjectTableDefault)
	}
	if got := ScenarioStatusTable(); got != ScenarioStatusTableDefault {
		t.Fatalf("ScenarioStatusTable = %q; want %q", got, ScenarioStatusTableDefault)
	}
}
