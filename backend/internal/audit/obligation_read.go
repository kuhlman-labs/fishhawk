package audit

// Bounded notice-obligation read (#6184, plan step 4; ADR-002: hand-written
// SQL beside tx_read.go, not sqlc).
//
// A notice obligation (a watch act notice or a dispatch-hold notice) is a run
// of claim and outcome rows on one run's chain, all naming the obligation's
// act_sequence (and, for a hold notice, its recipient). ReadObligationRows
// returns the NEWEST Limit of those rows, in sequence-ascending order, so a
// per-obligation read is bounded no matter how long the obligation has been
// retried. Every such row is appended after its act committed, so the read is
// FLOORED at the act: sequence > ActSequence.
//
// PINNED PHASES. A fold may depend on a row the newest-Limit window can push
// out (a notice fold's newest exhausted marker and newest failed row, #6184
// approval condition C2). PinPhases names such payload phases: the read ALSO
// returns the newest row of each, wherever it lies, so a bounded read and a
// full read fold the same result. The result holds at most Limit +
// len(PinPhases) rows, still ascending and without duplicates.
//
// The read rides audit_entries_run_seq_idx (run_id, sequence): no migration.
//
// On postgresRepo it is a plain per-run POOL read, exactly like the
// ListForRunByCategory it replaces: no row_security change and no tenant GUC.
// Under an RLS-enforced runtime role it is subject to the policy like every
// other pool read (H2, #6191). On the guarded append's tx-bound reader
// (txChainReader) it reads the LOCKED run only: any other run is refused with
// ErrGuardReaderRunScope before any query.

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	auditdb "github.com/kuhlman-labs/fishhawk/backend/internal/audit/db"
)

// ObligationQuery names one notice obligation's rows.
type ObligationQuery struct {
	// RunID is the chain the obligation's rows live on. Required.
	RunID uuid.UUID
	// Category is the obligation's notice category. Required.
	Category string
	// ActSequence is the act the obligation is owed for: it is both the
	// payload's act_sequence and the read's floor (sequence > ActSequence).
	// Must be positive.
	ActSequence int64
	// Recipient, when non-empty, also requires payload recipient = Recipient.
	Recipient string
	// Limit bounds the rows returned (the newest Limit), 1..SequenceReadMaxLimit.
	Limit int
	// PinPhases (at most ObligationPinMax, none empty) are payload phases whose
	// NEWEST row is also returned, whatever the Limit window holds.
	PinPhases []string
}

// ObligationPinMax bounds ObligationQuery.PinPhases.
const ObligationPinMax = 4

// ObligationReader is an OPTIONAL capability on the concrete audit Repository
// and on the guarded append's tx-bound reader (#6184). It is kept OFF the
// Repository interface like the *Appender capabilities.
type ObligationReader interface {
	// ReadObligationRows returns the newest q.Limit rows of q's obligation,
	// in sequence-ascending order.
	ReadObligationRows(ctx context.Context, q ObligationQuery) ([]*Entry, error)
}

// ErrInvalidObligationQuery is returned before any query for a nil run id, an
// empty category, a non-positive act sequence, a Limit outside
// 1..SequenceReadMaxLimit, or more than ObligationPinMax (or an empty) pinned
// phase.
var ErrInvalidObligationQuery = errors.New("audit: invalid obligation query")

// ValidateObligationQuery reports whether q may be read. It is exported so a
// caller's in-memory fallback refuses exactly what the store refuses.
func ValidateObligationQuery(q ObligationQuery) error {
	switch {
	case q.RunID == uuid.Nil:
		return fmt.Errorf("%w: nil run id", ErrInvalidObligationQuery)
	case q.Category == "":
		return fmt.Errorf("%w: empty category", ErrInvalidObligationQuery)
	case q.ActSequence <= 0:
		return fmt.Errorf("%w: act sequence %d must be positive", ErrInvalidObligationQuery, q.ActSequence)
	case q.Limit < 1 || q.Limit > SequenceReadMaxLimit:
		return fmt.Errorf("%w: limit %d outside 1..%d", ErrInvalidObligationQuery, q.Limit, SequenceReadMaxLimit)
	case len(q.PinPhases) > ObligationPinMax:
		return fmt.Errorf("%w: %d pinned phases, at most %d", ErrInvalidObligationQuery, len(q.PinPhases), ObligationPinMax)
	case slices.Contains(q.PinPhases, ""):
		return fmt.Errorf("%w: empty pinned phase", ErrInvalidObligationQuery)
	}
	return nil
}

// readObligationRowsSQL: the newest $6 rows of one obligation above its act,
// plus (UNION ALL) the newest row of each pinned phase in $7; the caller
// drops the duplicates. $3 is the floor (bigint) and $4 the same act sequence
// as text for the payload compare (one parameter cannot carry two deduced
// types). Each pinned lookup is a LIMIT 1 walk down the run's sequence index.
const readObligationRowsSQL = `(SELECT id, sequence, run_id, stage_id, ts, category, actor_kind, actor_subject, payload, prev_hash, entry_hash, account_id
FROM audit_entries
WHERE run_id = $1 AND category = $2 AND sequence > $3
  AND payload->>'act_sequence' = $4
  AND ($5 = '' OR payload->>'recipient' = $5)
ORDER BY sequence DESC
LIMIT $6)
UNION ALL
(SELECT p.id, p.sequence, p.run_id, p.stage_id, p.ts, p.category, p.actor_kind, p.actor_subject, p.payload, p.prev_hash, p.entry_hash, p.account_id
FROM unnest($7::text[]) AS ph(phase)
CROSS JOIN LATERAL (
  SELECT * FROM audit_entries
  WHERE run_id = $1 AND category = $2 AND sequence > $3
    AND payload->>'act_sequence' = $4
    AND ($5 = '' OR payload->>'recipient' = $5)
    AND payload->>'phase' = ph.phase
  ORDER BY sequence DESC
  LIMIT 1) p)`

// obligationQuerier is the query surface shared by a pool and a transaction.
type obligationQuerier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// readObligationRows validates q, runs the bounded read on db and returns the
// rows ascending.
func readObligationRows(ctx context.Context, db obligationQuerier, q ObligationQuery) ([]*Entry, error) {
	if err := ValidateObligationQuery(q); err != nil {
		return nil, err
	}
	rid := q.RunID
	pins := append([]string{}, q.PinPhases...)
	rows, err := db.Query(ctx, readObligationRowsSQL, &rid, q.Category, q.ActSequence,
		strconv.FormatInt(q.ActSequence, 10), q.Recipient, q.Limit, pins)
	if err != nil {
		return nil, fmt.Errorf("audit: obligation read: %w", err)
	}
	defer rows.Close()
	out := make([]*Entry, 0, min(q.Limit, 64)+len(q.PinPhases))
	seen := map[int64]bool{}
	for rows.Next() {
		var r auditdb.AuditEntry
		if err := rows.Scan(&r.ID, &r.Sequence, &r.RunID, &r.StageID, &r.Ts, &r.Category,
			&r.ActorKind, &r.ActorSubject, &r.Payload, &r.PrevHash, &r.EntryHash, &r.AccountID); err != nil {
			return nil, fmt.Errorf("audit: obligation read: %w", err)
		}
		if seen[r.Sequence] {
			continue // a pinned row already inside the window
		}
		seen[r.Sequence] = true
		out = append(out, rowToEntry(r))
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("audit: obligation read: %w", err)
	}
	slices.SortFunc(out, func(a, b *Entry) int { return cmp.Compare(a.Sequence, b.Sequence) })
	return out, nil
}

// ReadObligationRows implements ObligationReader on the pool.
func (r *postgresRepo) ReadObligationRows(ctx context.Context, q ObligationQuery) ([]*Entry, error) {
	return readObligationRows(ctx, r.pool, q)
}

// ReadObligationRows implements ObligationReader on the guarded append's
// transaction. It refuses any run other than the locked one.
func (r txChainReader) ReadObligationRows(ctx context.Context, q ObligationQuery) ([]*Entry, error) {
	if q.RunID != r.runID {
		return nil, fmt.Errorf("%w: locked %s, asked for %s", ErrGuardReaderRunScope, r.runID, q.RunID)
	}
	return readObligationRows(ctx, r.tx, q)
}

// Compile-time proof both readers carry the capability.
var (
	_ ObligationReader = (*postgresRepo)(nil)
	_ ObligationReader = txChainReader{}
)
