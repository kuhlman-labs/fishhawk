package mergequeue

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// QueueEntryRef names the queue entry a queue-path claim is made for, at the
// admission epoch the caller decided against.
type QueueEntryRef struct {
	ID    uuid.UUID
	Epoch int64
}

// ClaimRequest is one ClaimMergeDispatchAt. BaseRef binds the claim to a base
// and occupies it ("" is the legacy base-less claim, which occupies nothing).
// RequireBaseFree refuses with *BaseOwnedError when another run owns the base
// (OwnershipSnapshot.Owned). QueueEntry is required on path queue.
type ClaimRequest struct {
	RunID           uuid.UUID
	Path            string
	HeadSHA         string
	BaseRef         string
	RequireBaseFree bool
	QueueEntry      *QueueEntryRef
}

func (r ClaimRequest) validate() error {
	if r.RunID == uuid.Nil || r.HeadSHA == "" {
		return fmt.Errorf("%w: run id and head sha are required", ErrInvalidRequest)
	}
	switch r.Path {
	case DispatchPathInline, DispatchPathDelegated, DispatchPathQueue:
	default:
		return fmt.Errorf("%w: dispatch path %q is not inline, delegated or queue", ErrInvalidRequest, r.Path)
	}
	if r.Path == DispatchPathQueue && r.QueueEntry == nil {
		return fmt.Errorf("%w: a queue-path claim names its queue entry", ErrInvalidRequest)
	}
	if r.Path == DispatchPathQueue && r.BaseRef == "" {
		return fmt.Errorf("%w: a queue-path claim names its base", ErrInvalidRequest)
	}
	return nil
}

// ClaimMergeDispatchAt claims the run's ONE merge dispatch bound to a base,
// in ONE transaction under the base's advisory lock (README.md § "Base
// ownership"): the run's existing claim answers ErrAlreadyDispatched with
// that claim; an operator merge window in effect on the base refuses every
// base-bound claim (ADR-156 D5: *BaseOwnedError with RequireBaseFree, else
// ErrMergeWindowInEffect); a queue-path claim whose entry is not the base's
// live entry at its epoch is ErrClaimEntryNotLive; with RequireBaseFree an owned base is
// *BaseOwnedError; then the claim INSERT and the occupancy UPSERT commit
// together. An uncertain occupancy never moves: a claim on another repo or
// base, or a base-less one, is ErrOccupancyBaseMismatch and rolls the whole
// claim back. Every refusal writes nothing. An unknown run is ErrNotFound.
func (s *PostgresStore) ClaimMergeDispatchAt(ctx context.Context, req ClaimRequest) (DispatchClaim, error) {
	if err := req.validate(); err != nil {
		return DispatchClaim{}, err
	}
	var out DispatchClaim
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		c, err := claimAtTx(ctx, tx, req)
		out = c
		return err
	})
	return out, err
}

// claimAtTx is ClaimMergeDispatchAt's transaction body.
func claimAtTx(ctx context.Context, tx pgx.Tx, req ClaimRequest) (DispatchClaim, error) {
	sc, err := runScopeTx(ctx, tx, req.RunID)
	if err != nil {
		return DispatchClaim{}, err
	}
	if req.BaseRef != "" {
		if err := lockTx(ctx, tx, lockKey(sc.account, sc.repo, req.BaseRef)); err != nil {
			return DispatchClaim{}, err
		}
	}
	existing, found, err := ownClaimTx(ctx, tx, req.RunID)
	if err != nil {
		return DispatchClaim{}, err
	}
	if found {
		return existing, fmt.Errorf("run %s: %w", req.RunID, ErrAlreadyDispatched)
	}
	if req.BaseRef != "" {
		win, err := MergeWindowInEffectTx(ctx, tx, Base{AccountID: sc.account, Repo: sc.repo, BaseRef: req.BaseRef})
		if err != nil {
			return DispatchClaim{}, err
		}
		inEffect := win != nil
		if inEffect { // ADR-156 D5 in-effect claim refusal
			if req.RequireBaseFree {
				snap, err := snapshotTx(ctx, tx, sc, req.BaseRef)
				if err != nil {
					return DispatchClaim{}, err
				}
				return DispatchClaim{}, &BaseOwnedError{Snapshot: snap}
			}
			return DispatchClaim{}, fmt.Errorf("window %s on %s %s: %w", win.ID, sc.repo, req.BaseRef, ErrMergeWindowInEffect)
		}
	}
	if req.Path == DispatchPathQueue {
		if err := confirmLiveEntryTx(ctx, tx, sc, req.BaseRef, *req.QueueEntry); err != nil {
			return DispatchClaim{}, err
		}
	}
	if req.RequireBaseFree {
		snap, err := snapshotTx(ctx, tx, sc, req.BaseRef)
		if err != nil {
			return DispatchClaim{}, err
		}
		if snap.Owned() {
			return DispatchClaim{}, &BaseOwnedError{Snapshot: snap}
		}
	}
	if req.BaseRef == "" {
		// A base-less claim occupies nothing, and never drops an uncertain
		// occupancy's base.
		occ, err := occupancyTx(ctx, tx, req.RunID)
		if err != nil {
			return DispatchClaim{}, err
		}
		if occ != nil && occ.UncertainAt != nil {
			return DispatchClaim{}, &OccupancyBaseMismatchError{RunID: req.RunID, Occupied: occ, ClaimRepo: sc.repo}
		}
	}
	if afterOwnershipReadHook != nil {
		afterOwnershipReadHook()
	}
	c, err := insertClaimTx(ctx, tx, req)
	if err != nil {
		return c, err
	}
	if req.BaseRef != "" {
		if err := occupyTx(ctx, tx, sc, req, c); err != nil {
			return DispatchClaim{}, err
		}
	}
	return c, nil
}

// confirmLiveEntryTx confirms, under the base lock, that ref is still the
// base's live entry, owned by sc's run, at ref.Epoch.
func confirmLiveEntryTx(ctx context.Context, tx pgx.Tx, sc runScope, baseRef string, ref QueueEntryRef) error {
	var id, runID uuid.UUID
	var epoch int64
	err := tx.QueryRow(ctx, `SELECT e.id, e.run_id, e.admission_epoch`+entryFrom+`
WHERE `+basePredicate+` AND e.state = 'live'
ORDER BY e.admitted_at, e.id
LIMIT 1`, sc.repo, baseRef, acctArg(sc.account)).Scan(&id, &runID, &epoch)
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("entry %s: the base has no live entry: %w", ref.ID, ErrClaimEntryNotLive)
	}
	if err != nil {
		return fmt.Errorf("mergequeue: read base live entry: %w", err)
	}
	if id != ref.ID || runID != sc.runID || epoch != ref.Epoch {
		return fmt.Errorf("entry %s at epoch %d: the base's live entry is %s at epoch %d: %w",
			ref.ID, ref.Epoch, id, epoch, ErrClaimEntryNotLive)
	}
	return nil
}

// insertClaimTx inserts the run's dispatch claim. The UNIQUE run_id stays the
// backstop: a 23505 is ErrAlreadyDispatched (the claim's fields unknown, as
// the aborted transaction cannot read it back), a 23503 ErrNotFound.
func insertClaimTx(ctx context.Context, tx pgx.Tx, req ClaimRequest) (DispatchClaim, error) {
	c, err := scanClaim(tx.QueryRow(ctx, `INSERT INTO merge_dispatch_claims (run_id, state, path, head_sha)
VALUES ($1, 'dispatched', $2, $3)
RETURNING `+claimCols, req.RunID, req.Path, req.HeadSHA))
	if err == nil {
		return c, nil
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case "23505": // unique_violation: a concurrent claim committed first
			return DispatchClaim{RunID: req.RunID, State: DispatchUnknown, Path: DispatchUnknownField, HeadSHA: DispatchUnknownField},
				fmt.Errorf("run %s: %w", req.RunID, ErrAlreadyDispatched)
		case "23503": // foreign_key_violation: the run is gone
			return DispatchClaim{}, fmt.Errorf("run %s: %w", req.RunID, ErrNotFound)
		}
	}
	return DispatchClaim{}, fmt.Errorf("mergequeue: claim merge dispatch at base: %w", err)
}

// OccupancyBaseMismatchError is ErrOccupancyBaseMismatch (errors.Is matches
// it) naming the run's UNCERTAIN occupancy that refused to move: Occupied is
// where it stands (nil only when it could not be read back), ClaimRepo and
// ClaimBaseRef what the refused claim named ("" base: a base-less claim).
// Nothing was written; only an observed merge or close of the run's pull
// request ends that occupancy.
type OccupancyBaseMismatchError struct {
	RunID        uuid.UUID
	Occupied     *Occupancy
	ClaimRepo    string
	ClaimBaseRef string
}

func (e *OccupancyBaseMismatchError) Error() string {
	at := "an unreadable base"
	if e.Occupied != nil {
		at = e.Occupied.Repo + " " + e.Occupied.BaseRef
	}
	claim := "a base-less claim"
	if e.ClaimBaseRef != "" {
		claim = "a claim on " + e.ClaimRepo + " " + e.ClaimBaseRef
	}
	return fmt.Sprintf("run %s's uncertain occupancy of %s refused %s: %v", e.RunID, at, claim, ErrOccupancyBaseMismatch)
}

// Is matches ErrOccupancyBaseMismatch.
func (*OccupancyBaseMismatchError) Is(target error) bool { return target == ErrOccupancyBaseMismatch }

// occupyTx UPSERTs the run's occupancy of req.BaseRef for claim c. The account
// is read from runs inside the statement. occupied_since and uncertain_at are
// kept on the same base (occupied_since restarts on a certain occupancy's
// move); the WHERE guard refuses to move an UNCERTAIN occupancy, which
// returns no row: *OccupancyBaseMismatchError naming the standing occupancy.
func occupyTx(ctx context.Context, tx pgx.Tx, sc runScope, req ClaimRequest, c DispatchClaim) error {
	var runID uuid.UUID
	err := tx.QueryRow(ctx, `INSERT INTO merge_base_occupancies (run_id, account_id, repo, base_ref, path, head_sha, claimed_at)
SELECT r.id, r.account_id, $2, $3, $4, $5, $6 FROM runs r WHERE r.id = $1
ON CONFLICT (run_id) DO UPDATE
SET occupied_since = CASE WHEN merge_base_occupancies.repo = EXCLUDED.repo AND merge_base_occupancies.base_ref = EXCLUDED.base_ref
      THEN merge_base_occupancies.occupied_since ELSE clock_timestamp() END,
    account_id = EXCLUDED.account_id, repo = EXCLUDED.repo, base_ref = EXCLUDED.base_ref,
    path = EXCLUDED.path, head_sha = EXCLUDED.head_sha, claimed_at = EXCLUDED.claimed_at
WHERE merge_base_occupancies.uncertain_at IS NULL
   OR (merge_base_occupancies.repo = EXCLUDED.repo AND merge_base_occupancies.base_ref = EXCLUDED.base_ref)
RETURNING run_id`, req.RunID, sc.repo, req.BaseRef, req.Path, req.HeadSHA, c.ClaimedAt).Scan(&runID)
	if errors.Is(err, pgx.ErrNoRows) {
		cur, _ := occupancyTx(ctx, tx, req.RunID) // best effort: the refusal stands either way
		return &OccupancyBaseMismatchError{RunID: req.RunID, Occupied: cur, ClaimRepo: sc.repo, ClaimBaseRef: req.BaseRef}
	}
	if err != nil {
		return fmt.Errorf("mergequeue: occupy base: %w", err)
	}
	return nil
}
