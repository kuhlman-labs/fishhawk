package stagepin_test

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/stagepin"
)

func TestCheck(t *testing.T) {
	stage, other := uuid.New(), uuid.New()
	pinned := stagepin.With(t.Context(), stage, 2)
	for name, c := range map[string]struct {
		ctx     context.Context
		stage   uuid.UUID
		actual  int
		refused bool
	}{
		"no pin":              {t.Context(), stage, 3, false},
		"another stage's pin": {pinned, other, 3, false},
		"the pin taken off":   {stagepin.Without(pinned), stage, 3, false},
		"the current attempt": {stagepin.With(t.Context(), stage, 2), stage, 2, false},
		"an earlier attempt":  {stagepin.With(t.Context(), stage, 2), stage, 3, true},
	} {
		err := stagepin.Check(c.ctx, c.stage, c.actual)
		want := stagepin.SupersededError{StageID: stage, Expected: 2, Actual: 3}
		var got stagepin.SupersededError
		if errors.As(err, &got) != c.refused || (c.refused && got != want) || (!c.refused && err != nil) {
			t.Errorf("%s: err = %v, refused = %v", name, err, c.refused)
		}
		if by := stagepin.Superseded(c.ctx, c.stage); (by != nil) != c.refused {
			t.Errorf("%s: recorded refusal = %v, want %v", name, by, c.refused)
		}
	}
	if n, ok := stagepin.Execution(pinned, stage); n != 2 || !ok {
		t.Errorf("Execution = %d, %v; want 2", n, ok)
	}
	for name, ctx := range map[string]context.Context{"none": t.Context(), "taken off": stagepin.Without(pinned)} {
		if n, ok := stagepin.Execution(ctx, stage); n != 0 || ok {
			t.Errorf("%s: Execution = %d, %v; want no attempt", name, n, ok)
		}
	}
}

// The first refusal stays on record, also for contexts derived from the pinned
// one: callers that only log a failed write end the request by it.
func TestSuperseded_KeepsTheFirstRefusal(t *testing.T) {
	stage := uuid.New()
	ctx := stagepin.With(t.Context(), stage, 1)
	child, cancel := context.WithCancel(ctx)
	defer cancel()
	for _, actual := range []int{2, 3} {
		if stagepin.Check(child, stage, actual) == nil {
			t.Fatalf("attempt %d was accepted", actual)
		}
	}
	by := stagepin.Superseded(ctx, stage)
	if by == nil || by.Actual != 2 {
		t.Fatalf("Superseded = %v, want the refusal by attempt 2", by)
	}
	if want := "stage " + stage.String() + " is in attempt 2, not in attempt 1"; by.Error() != want {
		t.Errorf("Error() = %q, want %q", by.Error(), want)
	}
}

func TestLockTx(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)
	r, err := repo.CreateRun(t.Context(), run.CreateRunParams{Repo: "x/y", WorkflowID: "w", WorkflowSHA: "abc", TriggerSource: run.TriggerCLI})
	if err != nil {
		t.Fatal(err)
	}
	st, err := repo.CreateStage(t.Context(), run.CreateStageParams{RunID: r.ID, Type: run.StageTypePlan, ExecutorKind: run.ExecutorAgent, ExecutorRef: "x"})
	if err != nil {
		t.Fatal(err)
	}
	lock := func(ctx context.Context, id uuid.UUID) (state string, err error) {
		tx, berr := pool.Begin(t.Context())
		if berr != nil {
			t.Fatal(berr)
		}
		defer func() { _ = tx.Rollback(context.Background()) }()
		if state, err = stagepin.LockTx(ctx, tx, id); err != nil {
			return state, err
		}
		// The row is locked until the end of tx.
		var free int
		if serr := pool.QueryRow(t.Context(), "SELECT count(*) FROM (SELECT 1 FROM stages WHERE id = $1 FOR NO KEY UPDATE SKIP LOCKED) x", id).Scan(&free); serr != nil || free != 0 {
			t.Errorf("rows another writer could lock = %d, %v; want none", free, serr)
		}
		return state, nil
	}

	if state, err := lock(stagepin.With(t.Context(), st.ID, 1), st.ID); err != nil || state != string(run.StageStatePending) {
		t.Errorf("LockTx = %q, %v; want pending", state, err)
	}
	var superseded stagepin.SupersededError
	if _, err := lock(stagepin.With(t.Context(), st.ID, 2), st.ID); !errors.As(err, &superseded) || superseded.Actual != 1 {
		t.Errorf("another attempt: %v, want SupersededError", err)
	}
	if _, err := lock(t.Context(), st.ID); !errors.Is(err, stagepin.ErrNotPinned) {
		t.Errorf("no pin: %v, want ErrNotPinned", err)
	}
	missing := uuid.New()
	if _, err := lock(stagepin.With(t.Context(), missing, 1), missing); !errors.Is(err, pgx.ErrNoRows) {
		t.Errorf("no stage: %v, want ErrNoRows", err)
	}
}
