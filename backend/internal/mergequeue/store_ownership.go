package mergequeue

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// BaseOwnershipStore is the ADR-152 D1-D2 capability: the read-only base
// pre-check and the base-bound merge-dispatch claim (README.md § "Base
// ownership"). Callers reach it through a type assertion, so a store without
// it keeps the legacy, base-less ClaimMergeDispatch.
type BaseOwnershipStore interface {
	// BaseOwnership reads, under the base lock and writing nothing, who owns
	// the run's base.
	BaseOwnership(ctx context.Context, req OwnershipRequest) (OwnershipSnapshot, error)
	// ClaimMergeDispatchAt claims the run's one merge dispatch bound to a
	// base, occupying it in the same transaction.
	ClaimMergeDispatchAt(ctx context.Context, req ClaimRequest) (DispatchClaim, error)
}

var _ BaseOwnershipStore = (*PostgresStore)(nil)

// afterOwnershipReadHook is a TEST-ONLY seam, nil in production: it runs
// inside ClaimMergeDispatchAt after every ownership read and before the first
// write, while the base lock is held. Tests set it and reset it with
// t.Cleanup; a test that sets it must not run in parallel.
var afterOwnershipReadHook func()

// OwnershipRequest names the run whose base ownership is read. BaseRef ""
// reads every base of the run's repository without a base lock; that form is
// used only to refuse.
type OwnershipRequest struct {
	RunID   uuid.UUID
	BaseRef string
}

// Owned is the ONE ownership decision the pre-check and the claim share, in
// this order (README.md § "Base ownership"):
//
//  1. the run's own claim in any state: not owned (the claim's UNIQUE run_id
//     answers, so a dispatch_failed claim is merge_already_dispatched);
//  2. the run's own live entry on this base: not owned (operator ruling: a
//     run is never owned by its own live entry);
//  3. another run's live entry: owned;
//  4. another run's unresolved landing reservation: owned;
//  5. another run's occupancy: owned;
//  6. another run's held entry, yielded included: owned, UNLESS the run
//     occupies this base itself (operator ruling: the occupant exemption,
//     because only the occupant can end its occupancy);
//  7. otherwise not owned.
func (s OwnershipSnapshot) Owned() bool {
	switch {
	case s.OwnClaim != nil:
		return false
	case s.OwnLive:
		return false
	case len(s.OtherLive) > 0:
		return true
	case len(s.OtherReservations) > 0:
		return true
	case len(s.OtherOccupancies) > 0:
		return true
	case len(s.OtherHeld) > 0:
		return s.OwnOccupancy == nil
	}
	return false
}

// BaseOwnership is the READ-ONLY base pre-check: one transaction that reads
// the run's scope, takes the base lock (BaseRef "": none) and snapshots the
// base. It writes nothing. An unknown run is ErrNotFound.
func (s *PostgresStore) BaseOwnership(ctx context.Context, req OwnershipRequest) (OwnershipSnapshot, error) {
	if req.RunID == uuid.Nil {
		return OwnershipSnapshot{}, fmt.Errorf("%w: run id is required", ErrInvalidRequest)
	}
	var out OwnershipSnapshot
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		sc, err := runScopeTx(ctx, tx, req.RunID)
		if err != nil {
			return err
		}
		if req.BaseRef != "" {
			if err := lockTx(ctx, tx, lockKey(sc.account, sc.repo, req.BaseRef)); err != nil {
				return err
			}
		}
		out, err = snapshotTx(ctx, tx, sc, req.BaseRef)
		return err
	})
	if err != nil {
		return OwnershipSnapshot{}, err
	}
	return out, nil
}

// runScope is a run's account ("" untenanted) and repository, read from runs.
type runScope struct {
	runID   uuid.UUID
	account string
	repo    string
}

func runScopeTx(ctx context.Context, tx pgx.Tx, runID uuid.UUID) (runScope, error) {
	sc := runScope{runID: runID}
	err := tx.QueryRow(ctx, `SELECT COALESCE(account_id::text, ''), repo FROM runs WHERE id = $1`, runID).
		Scan(&sc.account, &sc.repo)
	if errors.Is(err, pgx.ErrNoRows) {
		return runScope{}, fmt.Errorf("run %s: %w", runID, ErrNotFound)
	}
	if err != nil {
		return runScope{}, fmt.Errorf("mergequeue: read run scope: %w", err)
	}
	return sc, nil
}

// snapshotTx reads every ownership leg for sc on baseRef ("" any base), each
// scoped to sc's account.
func snapshotTx(ctx context.Context, tx pgx.Tx, sc runScope, baseRef string) (OwnershipSnapshot, error) {
	snap := OwnershipSnapshot{RunID: sc.runID, AccountID: sc.account, Repo: sc.repo, BaseRef: baseRef}
	claim, found, err := ownClaimTx(ctx, tx, sc.runID)
	if err != nil {
		return OwnershipSnapshot{}, err
	}
	if found {
		snap.OwnClaim = &claim
	}
	occ, err := occupancyTx(ctx, tx, sc.runID)
	if err != nil {
		return OwnershipSnapshot{}, err
	}
	if occ != nil && occ.AccountID == sc.account && occ.Repo == sc.repo && (baseRef == "" || occ.BaseRef == baseRef) {
		snap.OwnOccupancy = occ
	}
	if snap.OwnLive, err = ownLiveTx(ctx, tx, sc, baseRef); err != nil {
		return OwnershipSnapshot{}, err
	}
	if snap.OtherLive, snap.OtherHeld, snap.OtherYielded, err = otherEntriesTx(ctx, tx, sc, baseRef); err != nil {
		return OwnershipSnapshot{}, err
	}
	if snap.OtherOccupancies, err = otherOccupanciesTx(ctx, tx, sc, baseRef); err != nil {
		return OwnershipSnapshot{}, err
	}
	if snap.OtherReservations, err = otherReservationsTx(ctx, tx, sc, baseRef); err != nil {
		return OwnershipSnapshot{}, err
	}
	return snap, nil
}

// ownClaimTx reads the run's dispatch claim in the caller's transaction.
func ownClaimTx(ctx context.Context, tx pgx.Tx, runID uuid.UUID) (DispatchClaim, bool, error) {
	c, err := scanClaim(tx.QueryRow(ctx, `SELECT `+claimCols+` FROM merge_dispatch_claims WHERE run_id = $1`, runID))
	if errors.Is(err, pgx.ErrNoRows) {
		return DispatchClaim{}, false, nil
	}
	if err != nil {
		return DispatchClaim{}, false, fmt.Errorf("mergequeue: read own dispatch claim: %w", err)
	}
	return c, true, nil
}

const occupancyCols = `run_id, COALESCE(account_id::text, ''), repo, base_ref, path, head_sha, occupied_since, claimed_at, uncertain_at`

func scanOccupancy(row pgx.Row) (Occupancy, error) {
	var o Occupancy
	err := row.Scan(&o.RunID, &o.AccountID, &o.Repo, &o.BaseRef, &o.Path, &o.HeadSHA, &o.OccupiedSince, &o.ClaimedAt, &o.UncertainAt)
	return o, err
}

// occupancyTx reads (and row-locks) the run's occupancy on any base; nil when
// it has none.
func occupancyTx(ctx context.Context, tx pgx.Tx, runID uuid.UUID) (*Occupancy, error) {
	o, err := scanOccupancy(tx.QueryRow(ctx, `SELECT `+occupancyCols+` FROM merge_base_occupancies WHERE run_id = $1 FOR UPDATE`, runID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("mergequeue: read own occupancy: %w", err)
	}
	return &o, nil
}

// anyBaseSQL matches base_ref column c against $2, where "" is any base.
func anyBaseSQL(c string) string { return `($2 = '' OR ` + c + ` = $2)` }

// ownLiveTx reports the run's own live entry on baseRef (R5: base-scoped).
func ownLiveTx(ctx context.Context, tx pgx.Tx, sc runScope, baseRef string) (bool, error) {
	var live bool
	err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1`+entryFrom+`
WHERE e.repo = $1 AND `+anyBaseSQL("e.base_ref")+` AND r.account_id IS NOT DISTINCT FROM $3
  AND e.state = 'live' AND e.run_id = $4)`, sc.repo, baseRef, acctArg(sc.account), sc.runID).Scan(&live)
	if err != nil {
		return false, fmt.Errorf("mergequeue: read own live entry: %w", err)
	}
	return live, nil
}

// otherEntriesTx lists other runs' live, held and yielded-held entries.
func otherEntriesTx(ctx context.Context, tx pgx.Tx, sc runScope, baseRef string) (live, held, yielded []uuid.UUID, err error) {
	err = tx.QueryRow(ctx, `SELECT
  COALESCE(array_agg(e.run_id ORDER BY e.admitted_at, e.id) FILTER (WHERE e.state = 'live'), '{}'),
  COALESCE(array_agg(e.run_id ORDER BY `+effectiveKeySQL+`, e.id) FILTER (WHERE e.state = 'held'), '{}'),
  COALESCE(array_agg(e.run_id ORDER BY `+effectiveKeySQL+`, e.id) FILTER (WHERE e.state = 'held' AND e.yielded_at IS NOT NULL), '{}')`+entryFrom+`
WHERE e.repo = $1 AND `+anyBaseSQL("e.base_ref")+` AND r.account_id IS NOT DISTINCT FROM $3
  AND e.state IN ('live', 'held') AND e.run_id <> $4`, sc.repo, baseRef, acctArg(sc.account), sc.runID).
		Scan(&live, &held, &yielded)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("mergequeue: read other entries: %w", err)
	}
	return live, held, yielded, nil
}

// otherOccupanciesTx lists the other runs occupying the base.
func otherOccupanciesTx(ctx context.Context, tx pgx.Tx, sc runScope, baseRef string) ([]uuid.UUID, error) {
	var ids []uuid.UUID
	err := tx.QueryRow(ctx, `SELECT COALESCE(array_agg(run_id ORDER BY occupied_since, run_id), '{}')
FROM merge_base_occupancies
WHERE repo = $1 AND `+anyBaseSQL("base_ref")+` AND account_id IS NOT DISTINCT FROM $3 AND run_id <> $4`,
		sc.repo, baseRef, acctArg(sc.account), sc.runID).Scan(&ids)
	if err != nil {
		return nil, fmt.Errorf("mergequeue: read other occupancies: %w", err)
	}
	return ids, nil
}

// otherReservationsTx lists the other runs holding an unresolved landing
// reservation on the base's train.
func otherReservationsTx(ctx context.Context, tx pgx.Tx, sc runScope, baseRef string) ([]uuid.UUID, error) {
	var ids []uuid.UUID
	err := tx.QueryRow(ctx, `SELECT COALESCE(array_agg(res.run_id ORDER BY res.reserved_at, res.id), '{}')
FROM merge_queue_landing_reservations res JOIN merge_queue_trains t ON t.id = res.train_id
WHERE t.repo = $1 AND `+anyBaseSQL("t.base_ref")+` AND t.account_id IS NOT DISTINCT FROM $3
  AND res.resolved_at IS NULL AND res.run_id <> $4`, sc.repo, baseRef, acctArg(sc.account), sc.runID).Scan(&ids)
	if err != nil {
		return nil, fmt.Errorf("mergequeue: read other landing reservations: %w", err)
	}
	return ids, nil
}
