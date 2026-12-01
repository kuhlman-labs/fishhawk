package mergequeue

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// OccupancyStore is the ADR-152 D2 occupancy lifecycle capability (README.md
// § "Base ownership"): the single ending, the uncertain mark, the reads the
// overdue page, the pump self-heal and the crash-left sweep need, and the
// standing-occupancy transaction. Callers reach it through a type assertion.
type OccupancyStore interface {
	// EndMergeBaseOccupancy ends the run's occupancy, recording through
	// req.Record before COMMIT.
	EndMergeBaseOccupancy(ctx context.Context, req EndRequest) (EndedOccupancy, bool, error)
	// MarkMergeBaseOccupancyUncertain marks the run's occupancy uncertain.
	MarkMergeBaseOccupancyUncertain(ctx context.Context, runID uuid.UUID) error
	// OccupiedBases lists every base with an occupancy.
	OccupiedBases(ctx context.Context) ([]Base, error)
	// OccupanciesForBase lists the base's occupancies.
	OccupanciesForBase(ctx context.Context, base Base) ([]OccupancyStatus, error)
	// OccupanciesOlderThan lists the occupancies older than bound.
	OccupanciesOlderThan(ctx context.Context, bound time.Duration) ([]OccupancyStatus, error)
	// DispatchedClaims lists path's claims still 'dispatched'.
	DispatchedClaims(ctx context.Context, path string) ([]DispatchedClaim, error)
	// WithStandingOccupancy runs fn while the exact occupancy stands.
	WithStandingOccupancy(ctx context.Context, runID uuid.UUID, occupiedSince time.Time, fn func(ctx context.Context, tx pgx.Tx) error) error
}

var _ OccupancyStore = (*PostgresStore)(nil)

// EndReason is why an occupancy ended: the dispatch was observed merged or
// closed, or a first dispatch's typed refusal released it.
type EndReason string

// The closed EndReason set.
const (
	// EndReasonPRMerged is the run's PR observed merged.
	EndReasonPRMerged EndReason = "pr_merged"
	// EndReasonPRClosed is the run's PR observed closed unmerged.
	EndReasonPRClosed EndReason = "pr_closed"
	// EndReasonReleased is a first dispatch's typed refusal (nothing applied).
	EndReasonReleased EndReason = "released"
)

// EndRequest is one EndMergeBaseOccupancy. OnlyIfCertain keeps an uncertain
// occupancy (a typed refusal of a re-armed retry proves nothing about the
// first dispatch). Record, when set, runs in the delete's transaction before
// COMMIT; its error rolls the delete back.
type EndRequest struct {
	RunID         uuid.UUID
	Reason        EndReason
	OnlyIfCertain bool
	Record        func(ctx context.Context, tx pgx.Tx, ended EndedOccupancy) error
}

// EndedOccupancy is the occupancy an EndMergeBaseOccupancy deleted, with its
// reason and the database-clock instant it ended.
type EndedOccupancy struct {
	Occupancy Occupancy
	Reason    EndReason
	EndedAt   time.Time
}

// OccupancyStatus is one occupancy with its run's dispatch claim state (""
// when the run has no claim) and stored failure cause, and its age on the
// database clock.
type OccupancyStatus struct {
	Occupancy
	ClaimState   DispatchState
	FailureCause string
	Age          time.Duration
}

// DispatchedClaim is one claim still 'dispatched', with its occupancy (nil
// when it has none) and its age on the database clock.
type DispatchedClaim struct {
	Claim     DispatchClaim
	Occupancy *Occupancy
	Age       time.Duration
}

// afterOccupancyPeekHook is a TEST-ONLY seam, nil in production: it runs
// between an ender's unlocked occupancy read and its base lock. Tests set it
// and reset it with t.Cleanup; a test that sets it must not run in parallel.
var afterOccupancyPeekHook func()

// occupantsTx lists the runs occupying base, scoped to its account.
func occupantsTx(ctx context.Context, tx pgx.Tx, base Base) ([]uuid.UUID, error) {
	var ids []uuid.UUID
	err := tx.QueryRow(ctx, `SELECT COALESCE(array_agg(run_id ORDER BY occupied_since, run_id), '{}')
FROM merge_base_occupancies WHERE repo = $1 AND base_ref = $2 AND account_id IS NOT DISTINCT FROM $3`,
		base.Repo, base.BaseRef, acctArg(base.AccountID)).Scan(&ids)
	if err != nil {
		return nil, fmt.Errorf("mergequeue: read base occupants: %w", err)
	}
	return ids, nil
}

// admitOccupiedTx is admit's occupancy gate, inside its base lock after the
// live check (README.md § "Base ownership"). An unoccupied base returns
// false: today's held select runs. An occupied base admits only its ONE
// occupant's own UNMARKED held entry, ahead of the line (operator ruling: the
// occupant exemption, since only the occupant can end its occupancy); it
// never clears a yield marker. Only an admission that actually jumps another
// unmarked held entry reorders through trainStep (cause promoted); an entry
// already first is admitted plainly and invalidates nothing. Otherwise
// nothing is admitted and Occupied names the occupants.
func (s *PostgresStore) admitOccupiedTx(ctx context.Context, tx pgx.Tx, base Base, out *Admission) (bool, error) {
	occupants, err := occupantsTx(ctx, tx, base)
	if err != nil || len(occupants) == 0 {
		return false, err
	}
	*out = Admission{Occupied: occupants}
	if len(occupants) != 1 {
		return true, nil
	}
	next, err := scanEntry(tx.QueryRow(ctx, `SELECT `+entryCols+entryFrom+`
WHERE `+basePredicate+` AND e.state = 'held' AND e.yielded_at IS NULL AND e.run_id = $4
ORDER BY `+effectiveKeySQL+`, e.id
LIMIT 1
FOR UPDATE OF e`, base.Repo, base.BaseRef, acctArg(base.AccountID), occupants[0]))
	if errors.Is(err, pgx.ErrNoRows) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("mergequeue: read occupant held entry: %w", err)
	}
	ahead, err := heldEntryAheadTx(ctx, tx, base, next.ID)
	if err != nil {
		return false, err
	}
	if !ahead {
		// Already first unmarked held entry: exactly today's plain admission,
		// which changes no order, so no candidate is invalidated and the
		// train revision is untouched (as Promote records nothing for an
		// entry already first).
		e, err := admitHeldTx(ctx, tx, next.ID)
		if err != nil {
			return false, err
		}
		*out = Admission{Admitted: true, Occupant: true, Entry: &e}
		return true, nil
	}
	// Admitted ahead of the line, the occupant's entry changes the train's
	// order like a promotion (ADR-152 Amendment A2 item 1). A PROTECTED held
	// entry ahead (promoteTarget: a busy position 1, the derived train's head
	// holding a live candidate, or an entry a landing reservation names) is
	// never displaced: the occupant's entry is then placed directly behind
	// the last protected one, as a promotion would place it, and is NOT
	// admitted; the base waits for D2's End or Bound.
	var steps trainSteps
	var e Entry
	admitted := false
	if err := trainStep(ctx, tx, &steps, base, next.ID, CausePromoted, func(old trainSnapshot) (bool, error) {
		switch behind, target := promoteTarget(old, next.ID); {
		case behind == uuid.Nil:
			e, err = admitHeldTx(ctx, tx, next.ID)
			admitted = err == nil
			return true, err
		case target == next.ID:
			return false, nil // already directly behind the protected entries
		default:
			var written uuid.UUID
			werr := tx.QueryRow(ctx, promoteBehindSQL, behind, target, next.ID).Scan(&written)
			if errors.Is(werr, pgx.ErrNoRows) {
				return false, nil // no key room: the order stands, the base waits
			}
			if werr != nil {
				return false, fmt.Errorf("mergequeue: place occupant entry behind the protected entry: %w", werr)
			}
			return true, nil
		}
	}); err != nil {
		return false, err
	}
	if err := s.recordInvalidations(ctx, tx, &steps); err != nil {
		return false, err
	}
	if !admitted {
		return true, nil // Occupied names the occupant; nothing admitted
	}
	*out = Admission{Admitted: true, Occupant: true, Entry: &e}
	return true, nil
}

// heldEntryAheadTx reports whether another UNMARKED held entry of base sorts
// ahead of entry id by (effective key, id): the order today's admission
// takes, under the caller's base lock.
func heldEntryAheadTx(ctx context.Context, tx pgx.Tx, base Base, id uuid.UUID) (bool, error) {
	var first uuid.UUID
	err := tx.QueryRow(ctx, `SELECT e.id`+entryFrom+`
WHERE `+basePredicate+` AND e.state = 'held' AND e.yielded_at IS NULL
ORDER BY `+effectiveKeySQL+`, e.id
LIMIT 1`, base.Repo, base.BaseRef, acctArg(base.AccountID)).Scan(&first)
	if err != nil {
		return false, fmt.Errorf("mergequeue: read first held entry: %w", err)
	}
	return first != id, nil
}

// MarkMergeBaseOccupancyUncertain marks the run's occupancy uncertain (the
// dispatch outcome is unknown, so it never moves and a typed release cannot
// end it). Idempotent: the first instant is kept; a run with no occupancy is
// a no-op.
func (s *PostgresStore) MarkMergeBaseOccupancyUncertain(ctx context.Context, runID uuid.UUID) error {
	if runID == uuid.Nil {
		return fmt.Errorf("%w: run id is required", ErrInvalidRequest)
	}
	if _, err := s.pool.Exec(ctx, `UPDATE merge_base_occupancies
SET uncertain_at = COALESCE(uncertain_at, clock_timestamp()) WHERE run_id = $1`, runID); err != nil {
		return fmt.Errorf("mergequeue: mark occupancy uncertain: %w", err)
	}
	return nil
}

func (r EndRequest) validate() error {
	if r.RunID == uuid.Nil {
		return fmt.Errorf("%w: run id is required", ErrInvalidRequest)
	}
	switch r.Reason {
	case EndReasonPRMerged, EndReasonPRClosed, EndReasonReleased:
		return nil
	}
	return fmt.Errorf("%w: end reason %q is not pr_merged, pr_closed or released", ErrInvalidRequest, r.Reason)
}

// EndMergeBaseOccupancy is the ONE occupancy ending (README.md § "Base
// ownership"): in one transaction it takes the occupancy's base lock,
// DELETEs it (only a certain one with OnlyIfCertain) and calls req.Record
// before COMMIT, so a failed record keeps the occupancy standing. ended=false
// with no error when there is nothing to end. Idempotent.
func (s *PostgresStore) EndMergeBaseOccupancy(ctx context.Context, req EndRequest) (EndedOccupancy, bool, error) {
	if err := req.validate(); err != nil {
		return EndedOccupancy{}, false, err
	}
	var out EndedOccupancy
	var ended bool
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var err error
		out, ended, err = endTx(ctx, tx, req)
		return err
	})
	if err != nil {
		return EndedOccupancy{}, false, err
	}
	return out, ended, nil
}

// endTx is EndMergeBaseOccupancy's transaction body.
func endTx(ctx context.Context, tx pgx.Tx, req EndRequest) (EndedOccupancy, bool, error) {
	occ, err := lockOccupancyTx(ctx, tx, req.RunID)
	if err != nil || occ == nil {
		return EndedOccupancy{}, false, err
	}
	var endedAt time.Time
	err = tx.QueryRow(ctx, `DELETE FROM merge_base_occupancies
WHERE run_id = $1 AND occupied_since = $2 AND (NOT $3 OR uncertain_at IS NULL)
RETURNING clock_timestamp()`, req.RunID, occ.OccupiedSince, req.OnlyIfCertain).Scan(&endedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return EndedOccupancy{}, false, nil
	}
	if err != nil {
		return EndedOccupancy{}, false, fmt.Errorf("mergequeue: end occupancy: %w", err)
	}
	ended := EndedOccupancy{Occupancy: *occ, Reason: req.Reason, EndedAt: endedAt}
	if req.Record != nil {
		if err := req.Record(ctx, tx, ended); err != nil { // EndMergeBaseOccupancy record-before-commit
			return EndedOccupancy{}, false, fmt.Errorf("mergequeue: end occupancy: record: %w", err)
		}
	}
	return ended, true, nil
}

// lockOccupancyTx reads the run's occupancy unlocked, takes its base lock,
// then re-reads it FOR UPDATE (base lock before row lock, as the claim
// takes them); nil when it has none. An occupancy that moved between the two
// reads is ErrStateConflict: nothing was written, and the caller retries.
func lockOccupancyTx(ctx context.Context, tx pgx.Tx, runID uuid.UUID) (*Occupancy, error) {
	peek, err := scanOccupancy(tx.QueryRow(ctx, `SELECT `+occupancyCols+` FROM merge_base_occupancies WHERE run_id = $1`, runID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("mergequeue: read occupancy: %w", err)
	}
	if afterOccupancyPeekHook != nil {
		afterOccupancyPeekHook()
	}
	if err := lockTx(ctx, tx, lockKey(peek.AccountID, peek.Repo, peek.BaseRef)); err != nil {
		return nil, err
	}
	occ, err := occupancyTx(ctx, tx, runID)
	if err != nil || occ == nil {
		return nil, err
	}
	if occ.AccountID != peek.AccountID || occ.Repo != peek.Repo || occ.BaseRef != peek.BaseRef {
		return nil, fmt.Errorf("%w: run %s's occupancy moved from %s %s to %s %s", ErrStateConflict,
			runID, peek.Repo, peek.BaseRef, occ.Repo, occ.BaseRef)
	}
	return occ, nil
}

// WithStandingOccupancy runs fn in one transaction holding the occupancy's
// base lock and row lock, only while the run's occupancy with exactly
// occupiedSince stands; otherwise ErrOccupancyGone and fn is not run. fn's
// error rolls the transaction back.
func (s *PostgresStore) WithStandingOccupancy(ctx context.Context, runID uuid.UUID, occupiedSince time.Time,
	fn func(ctx context.Context, tx pgx.Tx) error) error {
	if runID == uuid.Nil || occupiedSince.IsZero() || fn == nil {
		return fmt.Errorf("%w: run id, occupied_since and fn are required", ErrInvalidRequest)
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		occ, err := lockOccupancyTx(ctx, tx, runID)
		if err != nil {
			return err
		}
		if occ == nil || !occ.OccupiedSince.Equal(occupiedSince) {
			return fmt.Errorf("run %s occupied since %s: %w", runID, occupiedSince.Format(time.RFC3339Nano), ErrOccupancyGone)
		}
		return fn(ctx, tx)
	})
}

// OccupiedBases lists every (account, repo, base) with an occupancy, in
// (account, repo, base) order. An occupied base may have no active entry.
func (s *PostgresStore) OccupiedBases(ctx context.Context) ([]Base, error) {
	var out []Base
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var err error
		out, err = occupiedBasesTx(ctx, tx)
		return err
	})
	return out, err
}

func occupiedBasesTx(ctx context.Context, tx pgx.Tx) ([]Base, error) {
	rows, err := tx.Query(ctx, `SELECT DISTINCT COALESCE(account_id::text, ''), repo, base_ref
FROM merge_base_occupancies ORDER BY 1, 2, 3`)
	if err != nil {
		return nil, fmt.Errorf("mergequeue: list occupied bases: %w", err)
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (Base, error) {
		var b Base
		return b, row.Scan(&b.AccountID, &b.Repo, &b.BaseRef)
	})
	if err != nil {
		return nil, fmt.Errorf("mergequeue: scan occupied bases: %w", err)
	}
	return out, nil
}

// OccupanciesForBase lists base's occupancies with their claim states.
func (s *PostgresStore) OccupanciesForBase(ctx context.Context, base Base) ([]OccupancyStatus, error) {
	if err := base.validate(); err != nil {
		return nil, err
	}
	return s.listOccupancies(ctx, `o.repo = $1 AND o.base_ref = $2 AND o.account_id IS NOT DISTINCT FROM $3`,
		base.Repo, base.BaseRef, acctArg(base.AccountID))
}

// OccupanciesOlderThan lists every occupancy occupied for longer than bound
// on the database clock. A non-positive bound is ErrInvalidRequest.
func (s *PostgresStore) OccupanciesOlderThan(ctx context.Context, bound time.Duration) ([]OccupancyStatus, error) {
	if bound <= 0 {
		return nil, fmt.Errorf("%w: the occupancy age bound must be positive", ErrInvalidRequest)
	}
	return s.listOccupancies(ctx, `o.occupied_since < clock_timestamp() - make_interval(secs => $1::float8)`, bound.Seconds())
}

func (s *PostgresStore) listOccupancies(ctx context.Context, where string, args ...any) ([]OccupancyStatus, error) {
	var out []OccupancyStatus
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var err error
		out, err = listOccupanciesTx(ctx, tx, where, args...)
		return err
	})
	return out, err
}

func listOccupanciesTx(ctx context.Context, tx pgx.Tx, where string, args ...any) ([]OccupancyStatus, error) {
	rows, err := tx.Query(ctx, `SELECT o.run_id, COALESCE(o.account_id::text, ''), o.repo, o.base_ref, o.path, o.head_sha,
  o.occupied_since, o.claimed_at, o.uncertain_at, COALESCE(c.state, ''), COALESCE(c.failure_cause, ''),
  EXTRACT(EPOCH FROM clock_timestamp() - o.occupied_since)::float8
FROM merge_base_occupancies o LEFT JOIN merge_dispatch_claims c ON c.run_id = o.run_id
WHERE `+where+`
ORDER BY o.occupied_since, o.run_id`, args...)
	if err != nil {
		return nil, fmt.Errorf("mergequeue: list occupancies: %w", err)
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (OccupancyStatus, error) {
		var st OccupancyStatus
		var state string
		var age float64
		o := &st.Occupancy
		err := row.Scan(&o.RunID, &o.AccountID, &o.Repo, &o.BaseRef, &o.Path, &o.HeadSHA, &o.OccupiedSince, &o.ClaimedAt,
			&o.UncertainAt, &state, &st.FailureCause, &age)
		st.ClaimState, st.Age = DispatchState(state), secondsDuration(age)
		return st, err
	})
	if err != nil {
		return nil, fmt.Errorf("mergequeue: scan occupancies: %w", err)
	}
	return out, nil
}

// DispatchedClaims lists path's claims still 'dispatched', each with its
// occupancy or nil, oldest first. An unknown path is ErrInvalidRequest.
func (s *PostgresStore) DispatchedClaims(ctx context.Context, path string) ([]DispatchedClaim, error) {
	switch path {
	case DispatchPathInline, DispatchPathDelegated, DispatchPathQueue:
	default:
		return nil, fmt.Errorf("%w: dispatch path %q is not inline, delegated or queue", ErrInvalidRequest, path)
	}
	var out []DispatchedClaim
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var err error
		out, err = dispatchedClaimsTx(ctx, tx, path)
		return err
	})
	return out, err
}

func dispatchedClaimsTx(ctx context.Context, tx pgx.Tx, path string) ([]DispatchedClaim, error) {
	rows, err := tx.Query(ctx, `SELECT c.run_id, c.state, c.path, c.head_sha, c.claimed_at, c.failed_at, COALESCE(c.failure_cause, ''),
  EXTRACT(EPOCH FROM clock_timestamp() - c.claimed_at)::float8,
  o.run_id, COALESCE(o.account_id::text, ''), o.repo, o.base_ref, o.path, o.head_sha, o.occupied_since, o.claimed_at, o.uncertain_at
FROM merge_dispatch_claims c LEFT JOIN merge_base_occupancies o ON o.run_id = c.run_id
WHERE c.state = 'dispatched' AND c.path = $1
ORDER BY c.claimed_at, c.run_id`, path)
	if err != nil {
		return nil, fmt.Errorf("mergequeue: list dispatched claims: %w", err)
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (DispatchedClaim, error) {
		var d DispatchedClaim
		var state string
		var age float64
		var oRun *uuid.UUID
		var o Occupancy
		var repo, baseRef, oPath, head *string
		var since, claimed *time.Time
		c := &d.Claim
		err := row.Scan(&c.RunID, &state, &c.Path, &c.HeadSHA, &c.ClaimedAt, &c.FailedAt, &c.FailureCause, &age,
			&oRun, &o.AccountID, &repo, &baseRef, &oPath, &head, &since, &claimed, &o.UncertainAt)
		c.State, d.Age = DispatchState(state), secondsDuration(age)
		if err == nil && oRun != nil {
			o.RunID, o.Repo, o.BaseRef, o.Path, o.HeadSHA, o.OccupiedSince, o.ClaimedAt = *oRun, *repo, *baseRef, *oPath, *head, *since, *claimed
			d.Occupancy = &o
		}
		return d, err
	})
	if err != nil {
		return nil, fmt.Errorf("mergequeue: scan dispatched claims: %w", err)
	}
	return out, nil
}

func secondsDuration(s float64) time.Duration { return time.Duration(s * float64(time.Second)) }
