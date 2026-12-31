package audit_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/stagepin"
)

// An entry marked CurrentAttemptOnly is appended only while its stage is in the
// attempt the context names. Without a stage or an attempt it is refused, not
// appended unchecked.
func TestPostgres_AppendChained_CurrentAttemptOnly(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo, runID := audit.NewPostgresRepository(pool), makeRun(t, pool)
	stage := makeStageInRun(t, pool, runID)
	add := func(ctx context.Context, stageID *uuid.UUID, only bool) error {
		system := audit.ActorKind("system")
		_, err := repo.AppendChained(ctx, audit.ChainAppendParams{RunID: runID, StageID: stageID, Timestamp: time.Now().UTC(),
			Category: "plan_generated", ActorKind: &system, Payload: []byte(`{}`), CurrentAttemptOnly: only})
		return err
	}
	entries := func(want int) {
		t.Helper()
		if got, err := repo.ListForRunByCategory(t.Context(), runID, "plan_generated"); err != nil || len(got) != want {
			t.Errorf("entries = %d, %v; want %d", len(got), err, want)
		}
	}
	first, second := stagepin.With(t.Context(), stage, 1), stagepin.With(t.Context(), stage, 2)

	var superseded stagepin.SupersededError
	if err := add(second, &stage, true); !errors.As(err, &superseded) || superseded.Actual != 1 {
		t.Errorf("another attempt = %v, want SupersededError", err)
	}
	if err := add(t.Context(), &stage, true); !errors.Is(err, stagepin.ErrNotPinned) {
		t.Errorf("no attempt named = %v, want ErrNotPinned", err)
	}
	if err := add(first, nil, true); err == nil {
		t.Error("an entry without a stage was accepted")
	}
	entries(0)
	if err := add(first, &stage, true); err != nil {
		t.Errorf("the current attempt: %v", err)
	}
	// The mark decides, not the context: most entries of a request are records
	// of what happened and are kept.
	if err := add(second, &stage, false); err != nil {
		t.Errorf("an unmarked entry: %v", err)
	}
	entries(2)
}
