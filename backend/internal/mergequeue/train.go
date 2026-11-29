package mergequeue

// train.go is the speculative train's train-level state (ADR-150 D1, D2, D6,
// D7; #5646): the persisted D6 stop and the operator resume record, the D1
// candidate-pass capability outcome, the D4 rebuild (invalidate every
// unreserved live candidate) and the D2 train barrier. Persistence only:
// nothing here builds a candidate, reads the forge or pages anyone. Every
// write holds the base's advisory lock and is scoped by account (IS NOT
// DISTINCT FROM), so an untenanted train is its own row, distinct from every
// tenanted one. README.md § "Train" is the contract.

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// TrainCapability is a merge_queue_trains.capability_outcome (0122): whether
// the base's most recent candidate pass came from a runner advertising ADR-150
// D3's capability. D1 clamps the repository to depth 1 on absent.
type TrainCapability string

const (
	// CapabilityPresent records a candidate pass from a runner with the capability.
	CapabilityPresent TrainCapability = "present"
	// CapabilityAbsent records a candidate pass reported not-executed with
	// cause capability_absent.
	CapabilityAbsent TrainCapability = "absent"
)

func (c TrainCapability) valid() bool { return c == CapabilityPresent || c == CapabilityAbsent }

// TrainBarrier is a merge_candidate_queue_entries.train_barrier (0122): the
// D2 reason an entry truncates the train. "" clears it.
type TrainBarrier string

const (
	// BarrierNoVerifyCommand bars an entry whose repository declares no
	// verify command, so no candidate is built for or across it (D2).
	BarrierNoVerifyCommand TrainBarrier = "no_verify_command"
)

func (b TrainBarrier) valid() bool { return b == "" || b == BarrierNoVerifyCommand }

// StopReasonLandedTreeMismatch is D6's stop reason: a landing's post-check
// found an unverified tree may have reached the base.
const StopReasonLandedTreeMismatch = "landed_tree_mismatch"

// StopRequest asks to stop the base's train (D6). Reason is required; Detail
// is optional free text.
type StopRequest struct {
	Base   Base
	Reason string
	Detail string
}

// StopResult is Stop's verdict.
type StopResult struct {
	// Train is the row after the call.
	Train Train
	// Changed is false when the base was already stopped: the FIRST stop is
	// kept and nothing was written.
	Changed bool
	// Invalidated is every candidate the stop invalidated (train_stopped);
	// nil when none. A reserved candidate is never among them.
	Invalidated []Invalidation
}

// ResumeRequest asks to resume the base's stopped train: the operator act
// D6 requires. StoppedAt is the stop the operator read (Train.StoppedAt), so
// a stale resume never clears a newer stop.
type ResumeRequest struct {
	Base      Base
	StoppedAt time.Time
	Actor     string
	Reason    string
	// Record is REQUIRED. It runs inside the resume transaction after the
	// write and before COMMIT; a non-nil error rolls the resume back. The
	// caller appends merge_queue_train_resumed through it, so a resume
	// never commits unaudited.
	Record func(ctx context.Context, tx pgx.Tx, r TrainResumed) error
}

// TrainResumed is Resume's verdict and Record's argument.
type TrainResumed struct {
	// Train is the row after the resume: not stopped, the resume record set,
	// the stop columns RETAINED as history of the stop it cleared.
	Train Train
}

// CapabilityReading is the newest recorded capability outcome across one
// repository's bases in one account (D1's per-repository clamp input).
type CapabilityReading struct {
	Outcome    TrainCapability
	RecordedAt time.Time
	// BaseRef is the base whose train recorded it.
	BaseRef string
}

// BarrierResult is SetTrainBarrier's verdict.
type BarrierResult struct {
	// Entry is the row after the call.
	Entry Entry
	// Changed is false when the entry already carried reason (nothing written).
	Changed bool
	// Invalidated is every candidate the barrier change invalidated
	// (barrier_changed); nil when none.
	Invalidated []Invalidation
}

// TrainStore is the speculative train's train-level persistence
// (README.md § "Train"): the reads builders build against plus the stop,
// resume, capability, rebuild and barrier writes.
type TrainStore interface {
	// Train reads the base's train row (found=false: none).
	Train(ctx context.Context, base Base) (Train, bool, error)
	// TrainOrder reads the base's derived train and its revision.
	TrainOrder(ctx context.Context, base Base) (int64, []TrainSlot, error)
	// Stop persists the D6 stop, invalidating every unreserved live
	// candidate (train_stopped) and bumping the revision; a repeat keeps the
	// first stop.
	Stop(ctx context.Context, req StopRequest) (StopResult, error)
	// Resume clears a stop by compare-and-swap on its stopped_at, recording
	// the operator resume through req.Record before COMMIT.
	Resume(ctx context.Context, req ResumeRequest) (TrainResumed, error)
	// RecordCapabilityOutcome stamps the base's capability outcome on the
	// database clock; changed reports the outcome differs from the stored one.
	RecordCapabilityOutcome(ctx context.Context, base Base, outcome TrainCapability) (bool, error)
	// CapabilityOutcome reads the newest outcome across the repository's
	// bases in the account (found=false: none recorded).
	CapabilityOutcome(ctx context.Context, accountID, repo string) (CapabilityReading, bool, error)
	// Rebuild invalidates every unreserved live candidate with cause
	// (base_tree_changed or depth_changed) and bumps the revision.
	Rebuild(ctx context.Context, base Base, cause InvalidationCause) ([]Invalidation, error)
	// SetTrainBarrier sets ("" clears) the entry's D2 train barrier
	// (barrier_changed).
	SetTrainBarrier(ctx context.Context, entryID uuid.UUID, reason TrainBarrier) (BarrierResult, error)
}

var _ TrainStore = (*PostgresStore)(nil)

// withBase runs fn in one transaction holding the base's advisory lock.
func (s *PostgresStore) withBase(ctx context.Context, base Base, fn func(tx pgx.Tx) error) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := lockTx(ctx, tx, lockKey(base.AccountID, base.Repo, base.BaseRef)); err != nil {
			return err
		}
		return fn(tx)
	})
}

// Stop persists the base's D6 stop. It ensures the train row, stamps stopped,
// stopped_at (database clock), stop_reason and stop_detail, then invalidates
// every unreserved live candidate (train_stopped) and bumps the revision,
// handing the set to the hook before COMMIT. A repeat on a stopped base keeps
// the FIRST stop and writes nothing (Changed=false). The stop is a row, so it
// survives restart (Train reads it back).
func (s *PostgresStore) Stop(ctx context.Context, req StopRequest) (StopResult, error) {
	if err := req.Base.validate(); err != nil {
		return StopResult{}, err
	}
	if req.Reason == "" { // Stop reason-required refusal
		return StopResult{}, fmt.Errorf("%w: a stop reason is required", ErrInvalidRequest)
	}
	var out StopResult
	err := s.withBase(ctx, req.Base, func(tx pgx.Tx) error {
		t, err := ensureTrainTx(ctx, tx, req.Base)
		if err != nil {
			return err
		}
		if t.Stopped { // Stop keeps the first stop
			out.Train = t
			return nil
		}
		if _, err := tx.Exec(ctx, `UPDATE merge_queue_trains
SET stopped = true, stopped_at = clock_timestamp(), stop_reason = $2, stop_detail = NULLIF($3, '')
WHERE id = $1 AND account_id IS NOT DISTINCT FROM $4`, t.ID, req.Reason, req.Detail, acctArg(req.Base.AccountID)); err != nil {
			return fmt.Errorf("mergequeue: stop train: %w", err)
		}
		r, err := invalidateAllTx(ctx, tx, req.Base, CauseTrainStopped)
		if err != nil {
			return err
		}
		var steps trainSteps
		steps.add(req.Base, r)
		if err := s.recordInvalidations(ctx, tx, &steps); err != nil {
			return err
		}
		t, _, err = trainRowTx(ctx, tx, req.Base)
		out = StopResult{Train: t, Changed: true, Invalidated: r.Invalidated}
		return err
	})
	if err != nil {
		return StopResult{}, err
	}
	return out, nil
}

// Resume clears the base's stop: one guarded UPDATE on stopped AND
// stopped_at = req.StoppedAt (so a stale resume never clears a newer stop),
// recording resumed_at (database clock), resumed_by and resume_reason,
// RETAINING the stop columns as history and bumping the revision. req.Record
// runs before COMMIT; its error rolls the resume back. A base that is not
// stopped, or stopped at another instant, is ErrStateConflict with nothing
// written.
func (s *PostgresStore) Resume(ctx context.Context, req ResumeRequest) (TrainResumed, error) {
	if err := req.Base.validate(); err != nil {
		return TrainResumed{}, err
	}
	switch {
	case req.Record == nil:
		return TrainResumed{}, fmt.Errorf("%w: a Record callback is required (a resume never commits unaudited)", ErrInvalidRequest)
	case req.StoppedAt.IsZero():
		return TrainResumed{}, fmt.Errorf("%w: the stop being resumed (stopped_at) is required", ErrInvalidRequest)
	case req.Actor == "" || req.Reason == "":
		return TrainResumed{}, fmt.Errorf("%w: a resume names its actor and reason", ErrInvalidRequest)
	}
	var out TrainResumed
	err := s.withBase(ctx, req.Base, func(tx pgx.Tx) error {
		t, found, err := trainRowTx(ctx, tx, req.Base)
		if err != nil {
			return err
		}
		if !found {
			return fmt.Errorf("train %s %s: %w", req.Base.Repo, req.Base.BaseRef, ErrNotFound)
		}
		tag, err := tx.Exec(ctx, `UPDATE merge_queue_trains
SET stopped = false, resumed_at = clock_timestamp(), resumed_by = $3, resume_reason = $4, revision = revision + 1
WHERE id = $1 AND account_id IS NOT DISTINCT FROM $5 AND stopped AND stopped_at = $2`,
			t.ID, req.StoppedAt, req.Actor, req.Reason, acctArg(req.Base.AccountID)) // Resume stopped_at CAS
		if err != nil {
			return fmt.Errorf("mergequeue: resume train: %w", err)
		}
		if tag.RowsAffected() != 1 {
			if !t.Stopped {
				return fmt.Errorf("%w: train %s %s is not stopped", ErrStateConflict, req.Base.Repo, req.Base.BaseRef)
			}
			return fmt.Errorf("%w: train %s %s stopped at %s, the resume names %s", ErrStateConflict,
				req.Base.Repo, req.Base.BaseRef, t.StoppedAt.Format(time.RFC3339Nano), req.StoppedAt.Format(time.RFC3339Nano))
		}
		if t, _, err = trainRowTx(ctx, tx, req.Base); err != nil {
			return err
		}
		out = TrainResumed{Train: t}
		return req.Record(ctx, tx, out)
	})
	if err != nil {
		return TrainResumed{}, err
	}
	return out, nil
}

// RecordCapabilityOutcome stamps the base's capability outcome and
// capability_recorded_at on the database clock, ensuring the train row. Every
// call restamps (the newest pass decides D1's clamp); changed reports the
// outcome differs from the stored one. It changes no order and invalidates
// nothing: a D1 input change is a Rebuild(depth_changed) by the caller.
func (s *PostgresStore) RecordCapabilityOutcome(ctx context.Context, base Base, outcome TrainCapability) (bool, error) {
	if err := base.validate(); err != nil {
		return false, err
	}
	if !outcome.valid() { // RecordCapabilityOutcome closed outcome set
		return false, fmt.Errorf("%w: capability outcome %q, want present or absent", ErrInvalidRequest, outcome)
	}
	var changed bool
	err := s.withBase(ctx, base, func(tx pgx.Tx) error {
		t, err := ensureTrainTx(ctx, tx, base)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE merge_queue_trains
SET capability_outcome = $2, capability_recorded_at = clock_timestamp()
WHERE id = $1 AND account_id IS NOT DISTINCT FROM $3`, t.ID, string(outcome), acctArg(base.AccountID)); err != nil {
			return fmt.Errorf("mergequeue: record capability outcome: %w", err)
		}
		changed = t.CapabilityOutcome != string(outcome)
		return nil
	})
	return changed, err
}

// CapabilityOutcome reads the newest capability outcome recorded across the
// repository's bases in the account ("" is the untenanted scope, IS NOT
// DISTINCT FROM): ADR-150 D1 clamps "for the repository".
func (s *PostgresStore) CapabilityOutcome(ctx context.Context, accountID, repo string) (CapabilityReading, bool, error) {
	if err := (Base{AccountID: accountID, Repo: repo, BaseRef: "-"}).validate(); err != nil {
		return CapabilityReading{}, false, err
	}
	var r CapabilityReading
	var outcome string
	err := s.pool.QueryRow(ctx, `SELECT capability_outcome, capability_recorded_at, base_ref FROM merge_queue_trains
WHERE repo = $1 AND account_id IS NOT DISTINCT FROM $2 AND capability_outcome IS NOT NULL
ORDER BY capability_recorded_at DESC, base_ref, id LIMIT 1`, repo, acctArg(accountID)).Scan(&outcome, &r.RecordedAt, &r.BaseRef)
	if errors.Is(err, pgx.ErrNoRows) {
		return CapabilityReading{}, false, nil
	}
	if err != nil {
		return CapabilityReading{}, false, fmt.Errorf("mergequeue: read capability outcome: %w", err)
	}
	r.Outcome = TrainCapability(outcome)
	return r, true, nil
}

// Rebuild invalidates every unreserved live candidate of the base's train
// with cause and bumps the revision (D4: the base tip's tree differs from
// C₀'s, or the effective depth or a D1 input changed), handing the set to
// the hook before COMMIT. A base with no train row is a no-op.
func (s *PostgresStore) Rebuild(ctx context.Context, base Base, cause InvalidationCause) ([]Invalidation, error) {
	if err := base.validate(); err != nil {
		return nil, err
	}
	if cause != CauseBaseTreeChanged && cause != CauseDepthChanged { // Rebuild closed cause set
		return nil, fmt.Errorf("%w: rebuild cause %q, want %s or %s", ErrInvalidRequest, cause, CauseBaseTreeChanged, CauseDepthChanged)
	}
	var out []Invalidation
	err := s.withBase(ctx, base, func(tx pgx.Tx) error {
		r, err := invalidateAllTx(ctx, tx, base, cause)
		if err != nil {
			return err
		}
		var steps trainSteps
		steps.add(base, r)
		out = r.Invalidated
		return s.recordInvalidations(ctx, tx, &steps)
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// SetTrainBarrier sets the entry's D2 train barrier to reason ("" clears it)
// through reorderStep (barrier_changed): a barrier truncates the derived
// train, so the entry's own candidate and every one behind it are
// invalidated, and clearing it lets the train extend again. An unchanged
// barrier writes nothing; a settled entry is ErrStateConflict.
func (s *PostgresStore) SetTrainBarrier(ctx context.Context, entryID uuid.UUID, reason TrainBarrier) (BarrierResult, error) {
	if !reason.valid() { // SetTrainBarrier closed reason set
		return BarrierResult{}, fmt.Errorf("%w: train barrier %q, want %s or empty", ErrInvalidRequest, reason, BarrierNoVerifyCommand)
	}
	var out BarrierResult
	err := s.withEntry(ctx, entryID, func(tx pgx.Tx, cur Entry) error {
		if !cur.State.Active() { // SetTrainBarrier active-entry refusal
			return stateConflict(cur, "held or live")
		}
		var steps trainSteps
		var changed bool
		if err := trainStep(ctx, tx, &steps, cur.Base(), cur.ID, CauseBarrierChanged, func(trainSnapshot) (bool, error) {
			tag, err := tx.Exec(ctx, `UPDATE merge_candidate_queue_entries SET train_barrier = NULLIF($2, '')
WHERE id = $1 AND train_barrier IS DISTINCT FROM NULLIF($2, '')`, cur.ID, string(reason))
			if err != nil {
				return false, fmt.Errorf("mergequeue: set train barrier: %w", err)
			}
			changed = tag.RowsAffected() == 1
			return changed, nil
		}); err != nil {
			return err
		}
		if err := s.recordInvalidations(ctx, tx, &steps); err != nil {
			return err
		}
		e, err := getEntryTx(ctx, tx, cur.ID)
		out = BarrierResult{Entry: e, Changed: changed, Invalidated: steps.invalidated()}
		return err
	})
	if err != nil {
		return BarrierResult{}, err
	}
	return out, nil
}
