package run

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	rundb "github.com/kuhlman-labs/fishhawk/backend/internal/run/db"
)

// ErrRecoveryDrift means the authorized snapshot is stale. Abort and
// re-evaluate on a fresh request. Never extend the lock set in place.
var ErrRecoveryDrift = errors.New("recovery target or lineage changed")

// RecoveryTarget identifies the requested run and first implement stage.
// Lineage starts at RunID and includes exactly the authorized parent walk.
type RecoveryTarget struct {
	RunID, ImplementID uuid.UUID
	Lineage            []RecoveryIdentity
}

// RecoveryIdentity is a value snapshot of one authorized hop. Empty AccountID
// means accountless. An absent local plan has zero ID and empty state. A
// present plan retains its actual state, including any non-success state.
type RecoveryIdentity struct {
	ID                          uuid.UUID
	ParentRunID, DecomposedFrom sql.Null[uuid.UUID]
	SliceIndex                  sql.Null[int]
	Repo, AccountID             string
	PlanID                      uuid.UUID
	PlanState                   StageState
}

func recoveryValue[T any](p *T) sql.Null[T] {
	if p == nil {
		return sql.Null[T]{}
	}
	return sql.Null[T]{V: *p, Valid: true}
}

// RecoveryIdentityOf snapshots a run and its sequence-ordered stages without
// retaining pointers to the caller's rows.
func RecoveryIdentityOf(r *Run, stages []*Stage) RecoveryIdentity {
	id := RecoveryIdentity{
		ID: r.ID, Repo: r.Repo, AccountID: r.AccountID,
		ParentRunID: recoveryValue(r.ParentRunID), DecomposedFrom: recoveryValue(r.DecomposedFrom),
		SliceIndex: recoveryValue(r.SliceIndex),
	}
	for _, s := range stages {
		if s.Type == StageTypePlan {
			id.PlanID, id.PlanState = s.ID, s.State
			break
		}
	}
	return id
}

// LockedRecovery contains the reloaded target rows and verified lineage.
// The caller resolves approval on the same transaction, starting at
// Lineage[0] for the local plan and using only the verified parent hops.
type LockedRecovery struct {
	Run       *Run
	Implement *Stage
	Lineage   []RecoveryIdentity
}

// LockRecoveryTx takes the stage order locks, then locks stages before runs on a fresh READ COMMITTED transaction.
// The caller owns postgres.SetTenant before use, commit and rollback on any
// error. Do not acquire run locks (including audit appends) before calling.
func LockRecoveryTx(ctx context.Context, tx pgx.Tx, target RecoveryTarget) (*LockedRecovery, error) {
	if err := requireRunTx(tx, "lock recovery"); err != nil {
		return nil, err
	}
	// Pin the caller's expectations across all the statement snapshots.
	target.Lineage = slices.Clone(target.Lineage)
	if len(target.Lineage) == 0 || target.Lineage[0].ID != target.RunID {
		return nil, fmt.Errorf("%w: wrong target", ErrRecoveryDrift)
	}
	runs := make(map[uuid.UUID]*Run, len(target.Lineage))
	owners := make(map[uuid.UUID]uuid.UUID)
	for i, want := range target.Lineage {
		if i > 0 && target.Lineage[i-1].ParentRunID != recoveryValue(&want.ID) {
			return nil, fmt.Errorf("%w: unexpected parent hop", ErrRecoveryDrift)
		}
		r, err := GetRunTx(ctx, tx, want.ID)
		if err != nil {
			return nil, recoveryReadError("discover run", err)
		}
		stages, err := ListStagesForRunTx(ctx, tx, r.ID)
		if err != nil {
			return nil, err
		}
		if RecoveryIdentityOf(r, stages) != want {
			return nil, fmt.Errorf("%w: discovery for %s", ErrRecoveryDrift, want.ID)
		}
		runs[r.ID] = r
		for _, s := range stages {
			// A stage can move between two discovery statements at READ
			// COMMITTED. Do not let the second observation erase the first.
			if _, seen := owners[s.ID]; seen {
				return nil, fmt.Errorf("%w: duplicate stage %s", ErrRecoveryDrift, s.ID)
			}
			owners[s.ID] = r.ID
		}
	}
	if err := lockRecoveryRows(ctx, tx, owners, runs); err != nil {
		return nil, err
	}

	// Each statement gets a new snapshot. Run locks now fence stage inserts
	// via the FK, and the stage locks fence updates and deletes.
	locked := &LockedRecovery{Run: runs[target.RunID], Lineage: target.Lineage}
	reloaded := make(map[uuid.UUID]uuid.UUID, len(owners))
	for _, want := range target.Lineage {
		stages, err := ListStagesForRunTx(ctx, tx, want.ID)
		if err != nil {
			return nil, err
		}
		if RecoveryIdentityOf(runs[want.ID], stages) != want {
			return nil, fmt.Errorf("%w: locked identity for %s", ErrRecoveryDrift, want.ID)
		}
		for _, s := range stages {
			reloaded[s.ID] = s.RunID
			if s.RunID == target.RunID && s.Type == StageTypeImplement && locked.Implement == nil {
				locked.Implement = s
			}
		}
	}
	if !maps.Equal(owners, reloaded) {
		return nil, fmt.Errorf("%w: stage membership", ErrRecoveryDrift)
	}
	if locked.Implement == nil || locked.Implement.ID != target.ImplementID {
		return nil, fmt.Errorf("%w: first implement stage", ErrRecoveryDrift)
	}
	return locked, nil
}

func recoveryReadError(op string, err error) error {
	if errors.Is(err, ErrNotFound) || errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("%w: %s: %w", ErrRecoveryDrift, op, err)
	}
	return fmt.Errorf("%s: %w", op, err)
}

func orderedRecoveryIDs[V any](rows map[uuid.UUID]V) []uuid.UUID {
	return slices.SortedFunc(maps.Keys(rows), func(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) })
}

// Keep FOR NO KEY UPDATE even on the stage we reset. A concurrent audit
// writer holding the run lock still needs FK key share on that stage.
func lockRecoveryRows(ctx context.Context, tx pgx.Tx, owners map[uuid.UUID]uuid.UUID, runs map[uuid.UUID]*Run) error {
	for _, id := range orderedRecoveryIDs(runs) {
		if err := lockRunStageOrder(ctx, tx, id); err != nil {
			return err
		}
	}
	for _, id := range orderedRecoveryIDs(owners) {
		var owner uuid.UUID
		var dispatchedAt *time.Time
		if err := tx.QueryRow(ctx, lockStageForGuardedEdge, id).Scan(&owner, &dispatchedAt); err != nil {
			return recoveryReadError("lock recovery stage", err)
		}
		if owner != owners[id] {
			return fmt.Errorf("%w: stage owner for %s", ErrRecoveryDrift, id)
		}
	}
	q := rundb.New(tx)
	for _, id := range orderedRecoveryIDs(runs) {
		row, err := q.LockRunForUpdate(ctx, id)
		if err != nil {
			return recoveryReadError("lock recovery run", err)
		}
		runs[id] = rowToRun(row)
	}
	return nil
}

// RedriveChildTx reopens only a category-B decomposition child. It takes
// LockRecoveryTx's locks itself. The caller owns postgres.SetTenant before
// use, approval resolution, commit and rollback on every error (including
// after a successful stage reset). It must advance only after commit.
func RedriveChildTx(ctx context.Context, tx pgx.Tx, target RecoveryTarget) (*RedriveDecision, error) {
	locked, err := LockRecoveryTx(ctx, tx, target)
	if err != nil {
		return nil, err
	}
	if err := validateRedriveRun(locked.Run); err != nil {
		return nil, err
	}
	stage := locked.Implement
	if stage.State != StageStateFailed {
		return nil, fmt.Errorf("%w: first implement stage is not failed", ErrRedriveNotApplicable)
	}
	decision, err := redriveDecision(stage)
	if err != nil {
		return nil, err
	}
	if decision.PriorCategory != FailureB {
		return nil, fmt.Errorf("%w: first implement failure is not category B", ErrRedriveNotApplicable)
	}
	q := rundb.New(tx)
	decision.Stage, err = retryLockedStage(ctx, tx, stage.ID, stage.Type, stage.State, StageStatePending)
	if err != nil {
		return nil, fmt.Errorf("RedriveChild: reset implement stage failed → pending: %w", err)
	}
	decision.Run, err = retryLockedRun(ctx, q, locked.Run.ID, locked.Run.State, StateRunning)
	if err != nil {
		return nil, fmt.Errorf("RedriveChild: reopen run failed → running: %w", err)
	}
	return decision, nil
}
