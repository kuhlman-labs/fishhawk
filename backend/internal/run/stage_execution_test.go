package run

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/stagepin"
)

// attemptStage is a plan stage in its first attempt, put into state.
type attemptStage struct {
	t       *testing.T
	repo    *postgresRepo
	audit   audit.Repository
	run, id uuid.UUID
}

func newAttemptStage(t *testing.T, state StageState) *attemptStage {
	t.Helper()
	pool := pgtest.NewPool(t)
	id, _ := planHoldRun(t, pool, state, StageTypeImplement, StageStatePending)
	f := &attemptStage{t: t, repo: NewPostgresRepository(pool).(*postgresRepo), audit: audit.NewPostgresRepository(pool), id: id}
	f.run = f.stage().RunID
	return f
}

func (f *attemptStage) stage() *Stage {
	f.t.Helper()
	st, err := f.repo.GetStage(f.t.Context(), f.id)
	if err != nil {
		f.t.Fatal(err)
	}
	return st
}

func (f *attemptStage) want(state StageState, attempt, entries int) {
	f.t.Helper()
	rows, err := f.audit.ListForRunByCategory(f.t.Context(), f.run, "plan_scope_retry")
	if st := f.stage(); err != nil || st.State != state || st.Attempt() != attempt || len(rows) != entries {
		f.t.Errorf("stage %s in attempt %d with %d entries (%v), want %s, %d, %d", st.State, st.Attempt(), len(rows), err, state, attempt, entries)
	}
}

func (f *attemptStage) entry() audit.ChainAppendParams {
	system := audit.ActorKind("system")
	return audit.ChainAppendParams{RunID: f.run, StageID: &f.id, Timestamp: time.Now().UTC(),
		Category: "plan_scope_retry", ActorKind: &system, Payload: []byte(`{}`)}
}

func (f *attemptStage) reopen(attempt, budget int) (*Stage, error) {
	return f.repo.ReopenStageUnderBudget(stagepin.With(f.t.Context(), f.id, attempt), f.id, FailureB, "scope", f.entry(), budget,
		func(n int) (json.RawMessage, error) { return json.Marshal(map[string]int{"attempt": n}) })
}

func TestReopenStageUnderBudget(t *testing.T) {
	for _, from := range []StageState{StageStateAwaitingHostDispatch, StageStateDispatched, StageStateRunning, StageStateAwaitingApproval} {
		t.Run(string(from), func(t *testing.T) {
			f := newAttemptStage(t, from)
			st, err := f.reopen(1, 1)
			if err != nil || st.State != StageStatePending || st.Attempt() != 2 {
				t.Fatalf("ReopenStageUnderBudget = %+v, %v; want pending in attempt 2", st, err)
			}
			f.want(StageStatePending, 2, 1)
		})
	}

	t.Run("another attempt", func(t *testing.T) {
		f := newAttemptStage(t, StageStateRunning)
		var superseded stagepin.SupersededError
		if _, err := f.reopen(2, 1); !errors.As(err, &superseded) || superseded.Actual != 1 {
			t.Errorf("err = %v, want SupersededError", err)
		}
		f.want(StageStateRunning, 1, 0)
	})
	t.Run("the budget is spent", func(t *testing.T) {
		f := newAttemptStage(t, StageStateRunning)
		if _, err := f.reopen(1, 1); err != nil {
			t.Fatal(err)
		}
		if _, err := f.repo.pool.Exec(t.Context(), "UPDATE stages SET state = 'running' WHERE id = $1", f.id); err != nil {
			t.Fatal(err)
		}
		if _, err := f.reopen(2, 1); !errors.Is(err, audit.ErrRetryBudgetExhausted) {
			t.Errorf("err = %v, want ErrRetryBudgetExhausted", err)
		}
		f.want(StageStateRunning, 2, 1)
	})
	// Only the retry of whoever ended the attempt may reopen it.
	for _, from := range []StageState{StageStateFailed, StageStateCancelled, StageStateSucceeded, StageStateSuperseded} {
		t.Run("ended "+string(from), func(t *testing.T) {
			f := newAttemptStage(t, from)
			var invalid InvalidTransitionError
			if _, err := f.reopen(1, 1); !errors.As(err, &invalid) || invalid.From != string(from) {
				t.Errorf("err = %v, want InvalidTransitionError from %s", err, from)
			}
			f.want(from, 1, 0)
		})
	}
	t.Run("parked on its children", func(t *testing.T) {
		f := newAttemptStage(t, StageStateAwaitingChildren)
		if _, err := f.reopen(1, 1); !errors.Is(err, ErrStageParked) {
			t.Errorf("err = %v, want ErrStageParked", err)
		}
		f.want(StageStateAwaitingChildren, 1, 0)
	})
	t.Run("no such stage", func(t *testing.T) {
		f := newAttemptStage(t, StageStateRunning)
		f.id = uuid.New()
		if _, err := f.reopen(1, 1); !errors.Is(err, ErrNotFound) {
			t.Errorf("err = %v, want ErrNotFound", err)
		}
	})
}

func TestParkAwaitingInputAndAppend(t *testing.T) {
	f := newAttemptStage(t, StageStateRunning)
	var superseded stagepin.SupersededError
	if _, err := f.repo.ParkAwaitingInputAndAppend(stagepin.With(t.Context(), f.id, 2), f.id, f.entry()); !errors.As(err, &superseded) {
		t.Errorf("another attempt = %v, want SupersededError", err)
	}
	f.want(StageStateRunning, 1, 0)
	st, err := f.repo.ParkAwaitingInputAndAppend(stagepin.With(t.Context(), f.id, 1), f.id, f.entry())
	if err != nil || st.State != StageStateAwaitingInput {
		t.Fatalf("ParkAwaitingInputAndAppend = %+v, %v; want awaiting_input", st, err)
	}
	f.want(StageStateAwaitingInput, 1, 1)

	// The entry and the move are one transaction.
	f = newAttemptStage(t, StageStateSucceeded)
	if _, err := f.repo.ParkAwaitingInputAndAppend(stagepin.With(t.Context(), f.id, 1), f.id, f.entry()); err == nil {
		t.Error("a finished stage was parked")
	}
	f.want(StageStateSucceeded, 1, 0)
}

// Every stage change of a request that names an earlier attempt is refused.
func TestStageChange_OfAnEarlierAttempt(t *testing.T) {
	f := newAttemptStage(t, StageStateFailed)
	if _, err := f.repo.RetryStage(t.Context(), f.id, StageStatePending); err != nil {
		t.Fatal(err)
	}
	late := stagepin.With(t.Context(), f.id, 1)
	refused := func(what string, err error) {
		t.Helper()
		var superseded stagepin.SupersededError
		if !errors.As(err, &superseded) || superseded.Actual != 2 {
			t.Errorf("%s = %v, want SupersededError by attempt 2", what, err)
		}
		f.want(StageStatePending, 2, 0)
	}
	_, err := f.repo.TransitionStage(late, f.id, StageStateDispatched, nil)
	refused("TransitionStage", err)
	_, err = f.repo.RetryStage(late, f.id, StageStatePending)
	refused("RetryStage", err)
	_, err = FailStage(late, f.repo, f.id, FailureC, "late")
	refused("FailStage", err)
}
