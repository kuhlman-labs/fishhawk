package run

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	rundb "github.com/kuhlman-labs/fishhawk/backend/internal/run/db"
	"github.com/kuhlman-labs/fishhawk/backend/internal/stagepin"
)

// Attempt is the number of the attempt the stage is in, starting at 1.
func (s *Stage) Attempt() int { return max(s.Execution, 1) }

// PinnedStageReopener is an OPTIONAL capability on the concrete postgres repo:
// it spends one entry of a bounded retry budget and reopens the stage in one
// transaction, for the attempt the context is pinned to (package stagepin).
// Spending the entry first and reopening afterwards let an upload that was
// overtaken in between use up the next attempt's retry.
type PinnedStageReopener interface {
	// ReopenStageUnderBudget fails the stage with cat and reason, reopens it to
	// pending and appends p under the budget of maxEntries
	// (audit.AppendChainedUnderBudgetTx). Either all of it is committed or
	// nothing. The error is audit.ErrRetryBudgetExhausted when the budget is
	// spent and a stagepin.SupersededError when the stage is in another attempt. A
	// stage FailStage does not fail is refused with the same error, and so is one
	// that has failed already.
	ReopenStageUnderBudget(ctx context.Context, stageID uuid.UUID, cat FailureCategory, reason string, p audit.ChainAppendParams, maxEntries int, stamp func(attempt int) (json.RawMessage, error)) (*Stage, error)

	// ParkAwaitingInputAndAppend parks a running stage at awaiting_input and
	// appends p in one transaction.
	ParkAwaitingInputAndAppend(ctx context.Context, stageID uuid.UUID, p audit.ChainAppendParams) (*Stage, error)
}

var _ PinnedStageReopener = (*postgresRepo)(nil)

// inPinnedStageTx runs fn under the stage order lock with the stage row and then
// the run row locked, after comparing the attempt. This is the documented order; see
// TransitionStageFromAttemptGuarded for why the first lock is the weaker one.
func (r *postgresRepo) inPinnedStageTx(ctx context.Context, stageID, runID uuid.UUID, fn func(tx pgx.Tx, from StageState) error) error {
	return pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		if err := lockStageOrder(ctx, tx, stageID); err != nil {
			return err
		}
		state, err := stagepin.LockTx(ctx, tx, stageID)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if _, err := rundb.New(tx).LockRunForUpdate(ctx, runID); err != nil {
			return fmt.Errorf("lock run: %w", err)
		}
		return fn(tx, StageState(state))
	})
}

func (r *postgresRepo) ReopenStageUnderBudget(ctx context.Context, stageID uuid.UUID, cat FailureCategory, reason string, p audit.ChainAppendParams, maxEntries int, stamp func(attempt int) (json.RawMessage, error)) (*Stage, error) {
	var out *Stage
	err := r.inPinnedStageTx(ctx, stageID, p.RunID, func(tx pgx.Tx, from StageState) error {
		if err := refuseFail(stageID, from); err != nil {
			return err
		}
		// Somebody else has failed the attempt since the upload was read, for
		// example by rejecting the plan. Only their retry may reopen it.
		if from == StageStateFailed {
			return InvalidTransitionError{Kind: "stage", From: string(from), To: string(StageStatePending)}
		}
		if _, err := audit.AppendChainedUnderBudgetTx(ctx, tx, p, maxEntries, stamp); err != nil {
			return err
		}
		// FailStage's walk, under the lock and therefore without its re-anchoring.
		if from == StageStateAwaitingHostDispatch {
			if _, err := transitionStageTx(ctx, tx, stageID, StageStateDispatched, nil, &from, ""); err != nil {
				return err
			}
			from = StageStateDispatched
		}
		if from == StageStateDispatched {
			if _, err := transitionStageTx(ctx, tx, stageID, StageStateRunning, nil, &from, ""); err != nil {
				return err
			}
			from = StageStateRunning
		}
		failed, err := transitionStageTx(ctx, tx, stageID, StageStateFailed,
			&StageCompletion{FailureCategory: &cat, FailureReason: &reason}, &from, "")
		if err != nil {
			return err
		}
		out, err = retryLockedStage(ctx, tx, stageID, failed.Type, StageStateFailed, StageStatePending)
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

var _ StageRejecter = (*postgresRepo)(nil)

func (r *postgresRepo) RejectStage(ctx context.Context, stageID uuid.UUID, reason string) (*Stage, error) {
	var out *Stage
	err := pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		if err := lockStageOrder(ctx, tx, stageID); err != nil {
			return err
		}
		row, err := rundb.New(tx).LockStageForUpdate(ctx, stageID)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("lock stage: %w", err)
		}
		if err := refuseFail(stageID, StageState(row.State)); err != nil {
			return err
		}
		if StageState(row.State) == StageStateDispatched { // as FailStage does
			if _, err := transitionStageTx(ctx, tx, stageID, StageStateRunning, nil, nil, ""); err != nil {
				return err
			}
		}
		cat := FailureD
		out, err = transitionStageTx(ctx, tx, stageID, StageStateFailed, &StageCompletion{FailureCategory: &cat, FailureReason: &reason}, nil, "")
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("RejectStage: %w", err)
	}
	r.notifyStageTerminal(ctx, out)
	return out, nil
}

func (r *postgresRepo) ParkAwaitingInputAndAppend(ctx context.Context, stageID uuid.UUID, p audit.ChainAppendParams) (*Stage, error) {
	var out *Stage
	err := r.inPinnedStageTx(ctx, stageID, p.RunID, func(tx pgx.Tx, _ StageState) error {
		if _, err := audit.AppendChainedTx(ctx, tx, p); err != nil {
			return err
		}
		var err error
		out, err = transitionStageTx(ctx, tx, stageID, StageStateAwaitingInput, nil, nil, "")
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}
