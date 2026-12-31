// Package stagepin ties the writes of one request to one attempt of a stage.
//
// A runner that was given up for lost can still send its result after the stage
// was reopened. The request that takes such a result carries a Pin in its
// context: the attempt number (stages.execution, migration 0144) the result
// belongs to. The repositories compare it under the stage row lock in every
// write that counts for the stage, and refuse the write when the stage has moved
// on. Reopening a stage takes the same lock, so a result is either stored before
// the stage is reopened or not at all.
//
// The pin travels in the context because the writes are spread over many
// functions, some of which run detached from the request. A context without a
// pin, or with a pin for another stage, changes nothing.
//
// The package is a leaf so that artifact, audit and run can all import it.
package stagepin

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// SupersededError refuses a write for an attempt that is no longer current.
type SupersededError struct {
	StageID  uuid.UUID
	Expected int
	Actual   int
}

func (e SupersededError) Error() string {
	return fmt.Sprintf("stage %s is in attempt %d, not in attempt %d", e.StageID, e.Actual, e.Expected)
}

// ErrNotPinned is returned by LockTx when the context carries no pin for the
// stage: a caller that asks for the comparison must not go on without it.
var ErrNotPinned = errors.New("stagepin: the context names no attempt of this stage")

// Pin is the attempt a request belongs to.
type Pin struct {
	stageID    uuid.UUID
	execution  int
	superseded atomic.Pointer[SupersededError]
}

type pinKey struct{}

// With returns a context whose writes for stageID apply to attempt execution
// only.
func With(ctx context.Context, stageID uuid.UUID, execution int) context.Context {
	return context.WithValue(ctx, pinKey{}, &Pin{stageID: stageID, execution: execution})
}

// Without returns a context that carries no pin: for the steps that follow the
// request's own reopening of the stage, and for work that outlives the request.
func Without(ctx context.Context) context.Context {
	return context.WithValue(ctx, pinKey{}, (*Pin)(nil))
}

func from(ctx context.Context, stageID uuid.UUID) *Pin {
	p, _ := ctx.Value(pinKey{}).(*Pin)
	if p == nil || p.stageID != stageID {
		return nil
	}
	return p
}

// Execution returns the attempt ctx is pinned to for stageID.
func Execution(ctx context.Context, stageID uuid.UUID) (int, bool) {
	if p := from(ctx, stageID); p != nil {
		return p.execution, true
	}
	return 0, false
}

// Superseded returns the refusal an earlier write under this pin met, or nil.
// Callers that only log a failed write use it to end the request.
func Superseded(ctx context.Context, stageID uuid.UUID) *SupersededError {
	if p := from(ctx, stageID); p != nil {
		return p.superseded.Load()
	}
	return nil
}

// Check compares the stage's current attempt, read under the stage row lock,
// with the pin. It returns a SupersededError when they differ and nil when they
// match or ctx carries no pin for the stage.
func Check(ctx context.Context, stageID uuid.UUID, actual int) error {
	p := from(ctx, stageID)
	if p == nil || p.execution == actual {
		return nil
	}
	err := SupersededError{StageID: stageID, Expected: p.execution, Actual: actual}
	p.superseded.CompareAndSwap(nil, &err)
	return err
}

// lockStage takes the stage lock in the strength that lets a concurrent audit
// append pass: such an append holds the run row and takes KEY SHARE on the stage
// through its foreign key, so FOR UPDATE here could close a cycle.
const lockStage = `SELECT state, execution FROM stages WHERE id = $1 FOR NO KEY UPDATE`

// LockTx locks the stage row for the rest of tx, compares its attempt with the
// pin and returns the stage's state. The caller locks the run row, if it needs
// it, after this call.
func LockTx(ctx context.Context, tx pgx.Tx, stageID uuid.UUID) (string, error) {
	if from(ctx, stageID) == nil {
		return "", ErrNotPinned
	}
	var (
		state     string
		execution int
	)
	if err := tx.QueryRow(ctx, lockStage, stageID).Scan(&state, &execution); err != nil {
		return "", fmt.Errorf("lock stage: %w", err)
	}
	return state, Check(ctx, stageID, execution)
}
