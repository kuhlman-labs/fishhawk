package captainrequest

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/jackc/pgx/v5"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
)

// RebuildOptions tunes Rebuild.
type RebuildOptions struct {
	// Truncate deletes the captain_requests rows the caller can see first
	// (Store.Truncate), inside the SAME transaction as the replay, so a
	// failed rebuild rolls back to the prior index. Under row-level security
	// that is exactly the set the replay re-creates, so a tenant-scoped call
	// never touches another account's rows.
	Truncate bool
	// PageSize bounds each chain read; <= 0 selects 500.
	PageSize int
	// Logger receives one WARN per skipped entry; nil selects slog.Default().
	Logger *slog.Logger
}

// RebuildStats counts what one Rebuild did.
type RebuildStats struct {
	EntriesRead  int
	RowsUpserted int
	// Undecodable counts entries whose payload did not decode or named no
	// valid request.
	Undecodable int
	// OrphanTerminals counts terminal entries with no raised entry (or one in
	// another repository).
	OrphanTerminals int
	// IgnoredTerminals counts second and later terminal entries of one
	// request: the first in chain order wins, as in live processing.
	IgnoredTerminals int
}

// Rebuild replays every captain-request entry the caller can see, in
// ascending sequence order, through the SAME fold and the SAME row builder
// (Request.Row) the Desk uses, and writes each row with Store.Upsert. The
// replay runs in one transaction opened on db. A duplicate ID
// (ErrDuplicateID) aborts it, so the transaction rolls back and the prior
// index is unchanged. Undecodable entries and orphan or later terminal entries
// are counted and skipped with a WARN.
//
// Rebuild runs in the caller's tenancy context: under FORCE row-level
// security a non-superuser without app.account_id sees only untenanted rows,
// so a cross-account rebuild needs the admin connection or one call per
// account. Truncate is safe in both: its delete is filtered by the same
// policy as the chain read, so each per-account call deletes and re-creates
// only its own and the untenanted rows.
func Rebuild(ctx context.Context, db DBTX, opts RebuildOptions) (RebuildStats, error) {
	pageSize := opts.PageSize
	if pageSize <= 0 {
		pageSize = 500
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	var stats RebuildStats
	err := pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
		store := NewStore(tx)
		if opts.Truncate {
			if err := store.Truncate(ctx); err != nil {
				return err
			}
		}
		var (
			entries []*audit.Entry
			after   int64
		)
		for {
			page, err := readChainPage(ctx, tx, after, pageSize)
			if err != nil {
				return err
			}
			entries = append(entries, page...)
			if len(page) > 0 {
				after = page[len(page)-1].Sequence
			}
			if len(page) < pageSize {
				break
			}
		}
		stats.EntriesRead = len(entries)
		folded, err := fold(entries)
		if err != nil {
			return err
		}
		for _, s := range folded.Skipped {
			switch s.Reason {
			case SkipUndecodable:
				stats.Undecodable++
			case SkipOrphan:
				stats.OrphanTerminals++
			case SkipIgnored:
				stats.IgnoredTerminals++
			}
			logger.Warn("captainrequest: rebuild skipped entry",
				"sequence", s.Sequence, "category", s.Category, "reason", s.Reason)
		}
		for _, r := range folded.Requests {
			if err := store.Upsert(ctx, r.Row()); err != nil {
				return err
			}
			stats.RowsUpserted++
		}
		return nil
	})
	if err != nil {
		return RebuildStats{}, fmt.Errorf("captainrequest: rebuild: %w", err)
	}
	return stats, nil
}

// readChainPage reads up to limit captain-request entries after sequence
// after, across every account the caller can see.
func readChainPage(ctx context.Context, q queryer, after int64, limit int) ([]*audit.Entry, error) {
	return readEntries(ctx, q, fmt.Sprintf("read chain page after %d", after), `SELECT `+chainColumns+` FROM audit_entries
		WHERE run_id IS NULL
		  AND `+categoryIn+`
		  AND sequence > $1
		ORDER BY sequence
		LIMIT $2`, after, limit)
}
