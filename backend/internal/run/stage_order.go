package run

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// The stages of one run keep their order (ADR-115 D1: "Within ONE run, stages
// keep their dependency order. That is a dependency, not serialization"). For an
// implement stage that means two things:
//
//   - a stage starts only when no implement stage before it is unfinished;
//   - a finished implement stage goes back to work only when no stage after it is
//     at work.
//
// Unlike a plan stage, an implement stage can be reopened after it succeeded, so
// neither check is enough alone: a start and a reopening at the same moment would
// each read the other's old state. Both therefore run under lockStageOrder.

// ImplementNotFinishedError refuses to start a stage while an implement stage
// sequenced before it is unfinished. Waiting for its own approval counts as
// unfinished. The stage is not failed: it starts once that stage has finished.
type ImplementNotFinishedError struct {
	StageID          uuid.UUID
	ImplementStageID uuid.UUID
	ImplementState   StageState
}

// Is makes a retry or a revive that resumes child runs answer like any other that
// does not apply now.
func (ImplementNotFinishedError) Is(target error) bool {
	return target == ErrRetryNotApplicable || target == ErrReviveNotApplicable
}

func (e ImplementNotFinishedError) Error() string {
	return fmt.Sprintf("stage %s is held: implement stage %s is %s, not finished", e.StageID, e.ImplementStageID, e.ImplementState)
}

// LaterStageAtWorkError refuses to reopen an implement stage while a stage
// sequenced after it is at work. Nothing has failed: the same call goes through
// once that stage has ended.
type LaterStageAtWorkError struct {
	ImplementStageID uuid.UUID
	StageID          uuid.UUID
	StageType        StageType
	StageState       StageState
}

func (e LaterStageAtWorkError) Error() string {
	remedy := "wait until it ends, then try again; if its runner is gone, end it with fishhawk_reap_stage first"
	switch e.StageState {
	case StageStateAwaitingDeployment:
		remedy = "wait until the deployment has ended, then try again"
	case StageStateAwaitingChildren:
		remedy = "wait until its child runs have ended, then try again"
	}
	return fmt.Sprintf("the implement stage is not reopened while the %s stage %s after it is %s: %s", e.StageType, e.StageID, e.StageState, remedy)
}

// Is makes every caller that already handles a reopening that does not apply
// treat this one the same way: nothing was changed. A caller that acts by itself
// checks for LaterStageAtWorkError first and tries again later.
func (LaterStageAtWorkError) Is(target error) bool {
	return target == ErrFixupNotApplicable || target == ErrRetryNotApplicable || target == ErrRedriveNotApplicable || target == ErrReviveNotApplicable
}

// atWork reports whether something works for a stage in this state: a runner, its
// child runs or a deployment. A stage that waits for its turn or for a person is
// not at work.
func atWork(s StageState) bool {
	switch s {
	case StageStateDispatched, StageStateRunning, StageStateAwaitingChildren, StageStateAwaitingDeployment:
		return true
	}
	return false
}

// reopensWork reports whether from→to puts a finished stage back to work.
func reopensWork(from, to StageState) bool {
	return from.IsTerminal() && (to == StageStatePending || to == StageStateAwaitingChildren)
}

// UnfinishedImplementAhead returns the first implement stage before target that
// is unfinished. A failed or cancelled one is finished; what may follow it is
// decided elsewhere.
func UnfinishedImplementAhead(stages []*Stage, target *Stage) *Stage {
	var first *Stage
	for _, s := range stages {
		if target != nil && s != nil && s.Type == StageTypeImplement && s.Sequence < target.Sequence && !s.State.IsTerminal() &&
			(first == nil || s.Sequence < first.Sequence) {
			first = s
		}
	}
	return first
}

// RefuseReopenBeforeWork is the reopening half on stages the caller has read. An
// implement stage that is not finished may go back to work.
func RefuseReopenBeforeWork(stages []*Stage, implement *Stage) error {
	if !implement.State.IsTerminal() {
		return nil
	}
	for _, s := range stages {
		if s.Sequence > implement.Sequence && atWork(s.State) {
			return LaterStageAtWorkError{ImplementStageID: implement.ID, StageID: s.ID, StageType: s.Type, StageState: s.State}
		}
	}
	return nil
}

// lockStageOrder takes the lock of the stage's run under which stages start and
// reopen. A transaction that can do either takes it before it locks a stage or a
// run row.
//
// LOCK ORDER: this lock, stage row, run row. An audit append takes the run row
// and then needs KEY SHARE on the stage; it never takes this lock, so it cannot
// close a cycle with it.
func lockStageOrder(ctx context.Context, tx pgx.Tx, stageID uuid.UUID) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('fishhawk:stage-order:' || run_id::text, 0)) FROM stages WHERE id = $1`, stageID)
	if err != nil {
		return fmt.Errorf("lock stage order: %w", err)
	}
	return nil
}

// lockRunStageOrder is lockStageOrder for a caller that knows the run. With
// several runs the caller takes them in the order of their ids.
func lockRunStageOrder(ctx context.Context, tx pgx.Tx, runID uuid.UUID) error {
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('fishhawk:stage-order:' || $1::text, 0))`, runID.String()); err != nil {
		return fmt.Errorf("lock stage order: %w", err)
	}
	return nil
}

// AdmitStart refuses, in the caller's transaction, what refuseOutOfOrder would
// refuse if the stage started now. It takes the stage order lock, so the caller
// must not hold a stage or a run row yet.
func AdmitStart(ctx context.Context, tx pgx.Tx, stageID uuid.UUID) error {
	if err := lockStageOrder(ctx, tx, stageID); err != nil {
		return err
	}
	return refuseStartBehindUnfinished(ctx, tx, stageID)
}

// LockStageOrder is lockStageOrder for a transaction outside this package that
// locks the stage row before it moves the stage with one of the functions here.
func LockStageOrder(ctx context.Context, tx pgx.Tx, stageID uuid.UUID) error {
	return lockStageOrder(ctx, tx, stageID)
}

const unfinishedImplementAhead = `
SELECT p.id, p.state FROM stages p
  JOIN stages s ON s.run_id = p.run_id AND p.sequence < s.sequence
 WHERE s.id = $1 AND p.stage_type = 'implement' AND p.state NOT IN ('succeeded', 'failed', 'cancelled', 'superseded')
 ORDER BY p.sequence
 LIMIT 1`

const laterStageAtWork = `
SELECT l.id, l.stage_type, l.state FROM stages l
  JOIN stages s ON s.run_id = l.run_id AND l.sequence > s.sequence
 WHERE s.id = $1 AND l.state IN ('dispatched', 'running', 'awaiting_children', 'awaiting_deployment')
 ORDER BY l.sequence
 LIMIT 1`

// refuseOutOfOrder is the one check of the order between stages. Every write that
// can start or reopen a stage calls it in its transaction, under lockStageOrder.
func refuseOutOfOrder(ctx context.Context, tx pgx.Tx, id uuid.UUID, typ StageType, from, to StageState) error {
	if startsStage(from, to) {
		if err := refuseStartBehindUnfinished(ctx, tx, id); err != nil {
			return err
		}
	}
	if typ == StageTypeImplement && reopensWork(from, to) {
		busy := LaterStageAtWorkError{ImplementStageID: id}
		err := tx.QueryRow(ctx, laterStageAtWork, id).Scan(&busy.StageID, &busy.StageType, &busy.StageState)
		if err == nil {
			return busy
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("read the stages after the implement stage: %w", err)
		}
	}
	return nil
}

func refuseStartBehindUnfinished(ctx context.Context, tx pgx.Tx, id uuid.UUID) error {
	if err := refuseStartBehindPlan(ctx, tx, id); err != nil {
		return err
	}
	held := ImplementNotFinishedError{StageID: id}
	err := tx.QueryRow(ctx, unfinishedImplementAhead, id).Scan(&held.ImplementStageID, &held.ImplementState)
	if err == nil {
		return held
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("read the implement stage ahead: %w", err)
	}
	return nil
}
