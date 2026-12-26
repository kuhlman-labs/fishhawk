package audit

// sequence_read.go is the ascending sequence-cursor system read (#6019,
// ADR-151 D2(c)): every audit row of a closed set of categories, over BOTH
// chains and EVERY account partition, in sequence order. The watch act-notice
// sweep is its caller. The contract, including the fail-closed row_security
// rule and why a caller must never persist a watermark, is in README.md,
// "Sequence read".
//
// The SQL is hand-written pgx, not sqlc, by the feed.go rule: it needs SET
// LOCAL row_security in its own read-only transaction, which the generated
// queries do not model. No migration.

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	auditdb "github.com/kuhlman-labs/fishhawk/backend/internal/audit/db"
)

// SequenceReadMaxLimit is the largest page a sequence read may request.
const SequenceReadMaxLimit = 1000

// SequenceReadMaxCategories is the largest category set a sequence read may
// name.
const SequenceReadMaxCategories = 16

// ErrInvalidSequenceParams is returned, wrapped with the reason, when a
// SequenceReadParams is refused before any database access: no categories,
// more than SequenceReadMaxCategories, an empty category, a negative After,
// or a Limit outside 1..SequenceReadMaxLimit.
var ErrInvalidSequenceParams = errors.New("audit: invalid sequence read params")

// SequenceReadParams selects one ascending page.
type SequenceReadParams struct {
	// Categories is the closed set of categories to read, 1..16.
	Categories []string
	// ActorSubjectPrefix, when set, keeps only rows whose actor_subject
	// starts with it (starts_with, so LIKE metacharacters are literal).
	ActorSubjectPrefix string
	// After is the exclusive sequence cursor, >= 0. 0 reads from the start.
	After int64
	// Limit is the page size, 1..SequenceReadMaxLimit.
	Limit int
}

// SequenceReader is the optional sequence-read capability. It is kept off
// Repository so no fake or decorator of the audit log has to implement it.
//
// ReadAfterSequence returns at most Limit rows with sequence > After, in
// ascending sequence order, across every account partition and both chains.
// A page shorter than Limit is the last one at the time of the read. It runs
// in a read-only transaction that first runs SET LOCAL row_security = off:
// under a role the audit_entries policy applies to (NOSUPERUSER NOBYPASSRLS)
// PostgreSQL then RAISES instead of filtering, so the read fails closed with
// an error and never returns a silently filtered list.
type SequenceReader interface {
	ReadAfterSequence(ctx context.Context, p SequenceReadParams) ([]*Entry, error)
}

// sequenceBeginner is the pgx surface the reader uses; *pgxpool.Pool
// satisfies it.
type sequenceBeginner interface {
	BeginTx(ctx context.Context, opts pgx.TxOptions) (pgx.Tx, error)
}

type sequenceReader struct {
	db sequenceBeginner
}

// NewSequenceReader returns the Postgres sequence reader.
func NewSequenceReader(pool *pgxpool.Pool) SequenceReader {
	return &sequenceReader{db: pool}
}

// sequenceReadSQL is the page read. $1 categories, $2 After, $3 Limit; the
// prefixed form adds $4 (sequenceReadPrefixSQL).
const (
	sequenceReadSQLHead = `SELECT id, sequence, run_id, stage_id, ts, category, actor_kind,
       actor_subject, payload, prev_hash, entry_hash, account_id
  FROM audit_entries
 WHERE category = ANY($1::text[])
   AND sequence > $2::bigint
`
	sequenceReadPrefixSQL = "   AND starts_with(actor_subject, $4::text)\n"
	sequenceReadSQLTail   = ` ORDER BY sequence ASC
 LIMIT $3::int`
)

// validateSequenceReadParams refuses a malformed read before any database
// access.
func validateSequenceReadParams(p SequenceReadParams) error {
	switch {
	case len(p.Categories) == 0:
		return fmt.Errorf("%w: no categories", ErrInvalidSequenceParams)
	case len(p.Categories) > SequenceReadMaxCategories:
		return fmt.Errorf("%w: %d categories exceed %d", ErrInvalidSequenceParams, len(p.Categories), SequenceReadMaxCategories)
	case p.After < 0:
		return fmt.Errorf("%w: after %d is negative", ErrInvalidSequenceParams, p.After)
	case p.Limit <= 0:
		return fmt.Errorf("%w: limit %d is not positive", ErrInvalidSequenceParams, p.Limit)
	case p.Limit > SequenceReadMaxLimit:
		return fmt.Errorf("%w: limit %d exceeds %d", ErrInvalidSequenceParams, p.Limit, SequenceReadMaxLimit)
	}
	for _, c := range p.Categories {
		if c == "" {
			return fmt.Errorf("%w: empty category", ErrInvalidSequenceParams)
		}
	}
	return nil
}

// ReadAfterSequence reads one ascending page (SequenceReader).
func (r *sequenceReader) ReadAfterSequence(ctx context.Context, p SequenceReadParams) ([]*Entry, error) {
	if err := validateSequenceReadParams(p); err != nil {
		return nil, err
	}
	tx, err := r.db.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, fmt.Errorf("audit: sequence read: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// Fail closed: with row_security off, a role the policy applies to gets
	// an ERROR, never a silently filtered page (README.md, "Sequence read").
	if _, err := tx.Exec(ctx, "SET LOCAL row_security = off"); err != nil {
		return nil, fmt.Errorf("audit: sequence read: row_security off: %w", err)
	}
	sql := sequenceReadSQLHead
	args := []any{p.Categories, p.After, p.Limit}
	if p.ActorSubjectPrefix != "" {
		sql += sequenceReadPrefixSQL
		args = append(args, p.ActorSubjectPrefix)
	}
	sql += sequenceReadSQLTail
	rows, err := tx.Query(ctx, sql, args...)
	if err != nil {
		return nil, fmt.Errorf("audit: sequence read: %w", err)
	}
	out := make([]*Entry, 0, p.Limit)
	for rows.Next() {
		var row auditdb.AuditEntry
		if err := rows.Scan(&row.ID, &row.Sequence, &row.RunID, &row.StageID, &row.Ts, &row.Category, &row.ActorKind,
			&row.ActorSubject, &row.Payload, &row.PrevHash, &row.EntryHash, &row.AccountID); err != nil {
			rows.Close()
			return nil, fmt.Errorf("audit: sequence read: scan: %w", err)
		}
		out = append(out, rowToEntry(row))
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("audit: sequence read: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("audit: sequence read: commit: %w", err)
	}
	return out, nil
}

// Compile-time check that the reader satisfies the capability.
var _ SequenceReader = (*sequenceReader)(nil)
