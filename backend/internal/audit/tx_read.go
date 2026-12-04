package audit

// ListForRunByCategoryTx is the cross-run, transaction-bound chain read the
// watch clearance commit (E5717.1, #6036) runs inside its locked section: it
// re-reads peer runs' dispatch-hold chains on the watch seat's OWN
// transaction, so the locked section never acquires a second pool connection
// (ADR-108 invariant 1). guarded.go's txChainReader is the single-run reader
// of a guarded append and is deliberately left untouched: it refuses every
// run but the locked one.
//
// TENANCY is the CALLER's: pass only run ids the caller selected through
// exact-account reads before it took the transaction. The read also runs
// under whatever tenant setting the caller's transaction carries
// (postgres.WithTenant's SET LOCAL), which the audit_entries row-level
// security policy applies once the runtime role stops bypassing RLS
// (backend/internal/postgres/tenant.go). Today's runtime superuser bypasses
// it, so the caller's run selection is the operative control and RLS is
// defense in depth. TestListForRunByCategoryTx_MatchesPoolRead's probe-role
// row pins the RLS half.

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	auditdb "github.com/kuhlman-labs/fishhawk/backend/internal/audit/db"
)

// ErrTxReadRefused is a ListForRunByCategoryTx call refused before any
// query: a nil transaction, an empty category list or a non-positive limit.
var ErrTxReadRefused = errors.New("audit: transaction-bound read refused")

// listForRunByCategoriesTxSQL is ListAuditEntriesByCategory (queries.sql)
// widened to a category set and bounded by a row limit: the same columns, in
// the same scan order, and the same sequence-ascending order. Hand-written,
// not sqlc: a local `sqlc generate` regenerates every package in
// backend/sqlc.yaml.
const listForRunByCategoriesTxSQL = `SELECT id, sequence, run_id, stage_id, ts, category, actor_kind, actor_subject, payload, prev_hash, entry_hash, account_id
FROM audit_entries
WHERE run_id = $1 AND category = ANY($2::text[])
ORDER BY sequence ASC
LIMIT $3`

// ListForRunByCategoryTx returns runID's entries whose category is one of
// categories, ordered by sequence ascending (the ordering and row decoding of
// ListForRunByCategory), at most limit of them, read on tx. A result of
// exactly limit rows may be truncated; a caller that needs the whole chain
// treats a full page as unreadable. It never touches a pool.
func ListForRunByCategoryTx(ctx context.Context, tx pgx.Tx, runID uuid.UUID, categories []string, limit int) ([]*Entry, error) {
	if tx == nil {
		return nil, fmt.Errorf("%w: nil transaction", ErrTxReadRefused)
	}
	if len(categories) == 0 {
		return nil, fmt.Errorf("%w: no categories", ErrTxReadRefused)
	}
	if limit <= 0 {
		return nil, fmt.Errorf("%w: limit %d must be positive", ErrTxReadRefused, limit)
	}
	rid := runID
	rows, err := tx.Query(ctx, listForRunByCategoriesTxSQL, &rid, categories, limit)
	if err != nil {
		return nil, fmt.Errorf("audit: transaction-bound read: %w", err)
	}
	defer rows.Close()
	out := make([]*Entry, 0, min(limit, 64))
	for rows.Next() {
		var r auditdb.AuditEntry
		if err := rows.Scan(&r.ID, &r.Sequence, &r.RunID, &r.StageID, &r.Ts, &r.Category,
			&r.ActorKind, &r.ActorSubject, &r.Payload, &r.PrevHash, &r.EntryHash, &r.AccountID); err != nil {
			return nil, fmt.Errorf("audit: transaction-bound read: %w", err)
		}
		out = append(out, rowToEntry(r))
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("audit: transaction-bound read: %w", err)
	}
	return out, nil
}
