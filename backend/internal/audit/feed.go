package audit

// feed.go is the repository audit feed (ADR-151 D3, #5716): a gapless,
// resumable read of one repository's audit rows in commit-horizon order. The
// watch events read (GET /v0/repos/{owner}/{name}/watch-events) is its only
// caller. The contract, including why the horizon makes the cursor gapless,
// is in README.md, "Repository feed".
//
// The SQL is hand-written pgx, not sqlc, by the same rule as
// campaign/expedite_postgres.go: the generated audit/db output intentionally
// omits the migration-0125 xact_id column, which only this file reads.

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	auditdb "github.com/kuhlman-labs/fishhawk/backend/internal/audit/db"
)

// RepositoryFeedMaxLimit is the largest page a feed read may request. The
// watch events read caps its limit query parameter at the same value.
const RepositoryFeedMaxLimit = 500

// ErrInvalidFeedParams is returned, wrapped with the reason, when a
// RepositoryFeedParams is refused before any database access: an empty Repo,
// no categories, a non-positive or over-cap Limit, or a non-empty AccountID
// that is not a UUID.
var ErrInvalidFeedParams = errors.New("audit: invalid repository feed params")

// ErrFeedPositionAhead is returned when the After position names a
// transaction beyond the cluster's current transaction horizon (the xmax of
// the reading statement's snapshot). No cursor this cluster issued can be
// there. It happens after a logical dump/restore onto a new cluster, whose
// transaction counter restarts lower (README.md, "Repository feed"). The
// caller must re-initialize without a cursor; the read is never restarted
// silently.
var ErrFeedPositionAhead = errors.New("audit: repository feed position is ahead of the cluster's transaction horizon")

// FeedPosition is a position in the repository feed: the writing
// transaction's id (audit_entries.xact_id, an xid8) and the row's sequence.
// Rows are ordered by (Xact, Seq). The zero position means "no cursor": a
// read from it returns only the current horizon.
type FeedPosition struct {
	Xact uint64
	Seq  int64
}

// IsZero reports whether p is the zero position (no cursor).
func (p FeedPosition) IsZero() bool { return p.Xact == 0 && p.Seq == 0 }

// Less reports whether p orders strictly before o in (Xact, Seq) order.
func (p FeedPosition) Less(o FeedPosition) bool {
	if p.Xact != o.Xact {
		return p.Xact < o.Xact
	}
	return p.Seq < o.Seq
}

// RepositoryFeedParams selects one page of the repository feed.
type RepositoryFeedParams struct {
	// AccountID is the caller's tenant account as a UUID string. A set
	// account selects that account's rows plus untenanted (NULL account)
	// rows, the ListAll NULL-allow semantics. EMPTY selects untenanted rows
	// ONLY: unlike ListAll it never means "no constraint".
	AccountID string
	// Repo is the repository ("owner/name"). A row belongs to it when its
	// run's repo matches, or when it is run-less and its payload campaign_id
	// names a campaign of the repository. Any other row is never delivered.
	Repo string
	// After is the position to read after. The zero position returns no
	// entries and only the current Horizon.
	After FeedPosition
	// Categories is the closed set of audit categories to deliver.
	Categories []string
	// Limit is the page size, 1..RepositoryFeedMaxLimit.
	Limit int
}

// FeedEntry is one delivered row and its feed position.
type FeedEntry struct {
	Entry    *Entry
	Position FeedPosition
}

// RepositoryFeedPage is one page of the feed.
type RepositoryFeedPage struct {
	// Entries are the delivered rows in (Xact, Seq) order, at most Limit.
	Entries []FeedEntry
	// Horizon is (xmin of the reading statement's snapshot, 0). Every row the
	// feed will ever deliver after this page orders after the last entry or,
	// when the page is not truncated, after max(After, Horizon).
	Horizon FeedPosition
	// Truncated reports that more rows past the last entry were eligible; the
	// next read must resume from the last entry's Position, not the Horizon.
	Truncated bool
}

// RepositoryFeedReader is the optional feed capability. It is kept off
// Repository so no fake or decorator of the audit log has to implement it.
type RepositoryFeedReader interface {
	ReadRepositoryFeed(ctx context.Context, p RepositoryFeedParams) (RepositoryFeedPage, error)
}

// feedQuerier is the pgx surface the reader uses; *pgxpool.Pool satisfies it.
type feedQuerier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

type repositoryFeedReader struct {
	db feedQuerier
}

// NewRepositoryFeedReader returns the Postgres repository feed reader.
func NewRepositoryFeedReader(pool *pgxpool.Pool) RepositoryFeedReader {
	return &repositoryFeedReader{db: pool}
}

// feedHorizonSQL reads the horizon alone, for a read with no cursor.
const feedHorizonSQL = `SELECT pg_snapshot_xmin(pg_current_snapshot())::text`

// The page read is ONE statement, so the snapshot whose xmin is the horizon
// (pg_current_snapshot() is the statement's active snapshot) is the snapshot
// the scan reads under. Every transaction below that xmin has completed, so
// the rows below it are fixed: a later commit can never add one behind the
// cursor. The LEFT JOIN LATERAL yields one null-extended row when nothing
// matches, so the horizon is read even on an empty page. The horizon bound
// sits inside the lateral scan, before its LIMIT, so truncation counts only
// deliverable rows. "xact_id IS NOT NULL" matches the partial index
// audit_entries_xact_seq_idx; a legacy NULL row is also excluded by the row
// comparison, which is NULL for it.
const feedPageSQLHead = `WITH h AS (
    SELECT pg_snapshot_xmin(pg_current_snapshot()) AS horizon,
           pg_snapshot_xmax(pg_current_snapshot()) AS next_xact
)
SELECT h.horizon::text, h.next_xact::text,
       f.id, f.sequence, f.run_id, f.stage_id, f.ts, f.category, f.actor_kind,
       f.actor_subject, f.payload, f.prev_hash, f.entry_hash, f.account_id,
       f.xact_text
  FROM h
  LEFT JOIN LATERAL (
    SELECT e.id, e.sequence, e.run_id, e.stage_id, e.ts, e.category, e.actor_kind,
           e.actor_subject, e.payload, e.prev_hash, e.entry_hash, e.account_id,
           e.xact_id, e.xact_id::text AS xact_text
      FROM audit_entries e
     WHERE e.xact_id IS NOT NULL
       AND (e.xact_id, e.sequence) > ($1::text::xid8, $2::bigint)
       AND e.xact_id < h.horizon
       AND e.category = ANY($3::text[])
       AND (e.run_id IN (SELECT r.id FROM runs r WHERE r.repo = $4::text)
            OR (e.run_id IS NULL
                AND e.payload->>'campaign_id' IN (SELECT c.id::text FROM campaigns c WHERE c.repo = $4::text)))
`

// The account predicates. A set account binds $6; an empty account binds no
// account parameter and so never casts the empty string to uuid.
const (
	feedPageSQLAccountSet        = "       AND (e.account_id = $6::uuid OR e.account_id IS NULL)\n"
	feedPageSQLAccountUntenanted = "       AND e.account_id IS NULL\n"
)

const feedPageSQLTail = `     ORDER BY e.xact_id, e.sequence
     LIMIT $5::int
  ) f ON true
 ORDER BY f.xact_id, f.sequence`

// feedPageSQL builds the page statement for a set or an empty account.
func feedPageSQL(accountSet bool) string {
	acct := feedPageSQLAccountUntenanted
	if accountSet {
		acct = feedPageSQLAccountSet
	}
	return feedPageSQLHead + acct + feedPageSQLTail
}

// validateRepositoryFeedParams refuses a malformed read before any database
// access. It returns the parsed account (nil when untenanted).
func validateRepositoryFeedParams(p RepositoryFeedParams) (*uuid.UUID, error) {
	if p.Repo == "" {
		return nil, fmt.Errorf("%w: repo is empty", ErrInvalidFeedParams)
	}
	if len(p.Categories) == 0 {
		return nil, fmt.Errorf("%w: no categories", ErrInvalidFeedParams)
	}
	if p.Limit <= 0 {
		return nil, fmt.Errorf("%w: limit %d is not positive", ErrInvalidFeedParams, p.Limit)
	}
	if p.Limit > RepositoryFeedMaxLimit {
		return nil, fmt.Errorf("%w: limit %d exceeds %d", ErrInvalidFeedParams, p.Limit, RepositoryFeedMaxLimit)
	}
	if p.AccountID == "" {
		return nil, nil
	}
	id, err := uuid.Parse(p.AccountID)
	if err != nil {
		return nil, fmt.Errorf("%w: account id %q is not a UUID", ErrInvalidFeedParams, p.AccountID)
	}
	return &id, nil
}

// ReadRepositoryFeed reads one page of the repository feed.
func (r *repositoryFeedReader) ReadRepositoryFeed(ctx context.Context, p RepositoryFeedParams) (RepositoryFeedPage, error) {
	acct, err := validateRepositoryFeedParams(p)
	if err != nil {
		return RepositoryFeedPage{}, err
	}
	if p.After.IsZero() {
		var horizonText string
		if err := r.db.QueryRow(ctx, feedHorizonSQL).Scan(&horizonText); err != nil {
			return RepositoryFeedPage{}, fmt.Errorf("read repository feed horizon: %w", err)
		}
		horizon, err := parseXid8(horizonText)
		if err != nil {
			return RepositoryFeedPage{}, fmt.Errorf("read repository feed horizon: %w", err)
		}
		return RepositoryFeedPage{Entries: []FeedEntry{}, Horizon: FeedPosition{Xact: horizon}}, nil
	}

	args := []any{formatXid8(p.After.Xact), p.After.Seq, p.Categories, p.Repo, p.Limit + 1}
	if acct != nil {
		args = append(args, *acct)
	}
	rows, err := r.db.Query(ctx, feedPageSQL(acct != nil), args...)
	if err != nil {
		return RepositoryFeedPage{}, fmt.Errorf("read repository feed: %w", err)
	}
	defer rows.Close()

	page := RepositoryFeedPage{Entries: []FeedEntry{}}
	var nextXact uint64
	sawHorizon := false
	for rows.Next() {
		var (
			horizonText, nextText string
			id                    *uuid.UUID
			seq                   *int64
			row                   auditdb.AuditEntry
			category, entryHash   *string
			xactText              *string
		)
		if err := rows.Scan(&horizonText, &nextText,
			&id, &seq, &row.RunID, &row.StageID, &row.Ts, &category, &row.ActorKind,
			&row.ActorSubject, &row.Payload, &row.PrevHash, &entryHash, &row.AccountID,
			&xactText); err != nil {
			return RepositoryFeedPage{}, fmt.Errorf("scan repository feed row: %w", err)
		}
		if !sawHorizon {
			horizon, err := parseXid8(horizonText)
			if err != nil {
				return RepositoryFeedPage{}, fmt.Errorf("read repository feed horizon: %w", err)
			}
			if nextXact, err = parseXid8(nextText); err != nil {
				return RepositoryFeedPage{}, fmt.Errorf("read repository feed horizon: %w", err)
			}
			page.Horizon = FeedPosition{Xact: horizon}
			sawHorizon = true
		}
		if id == nil {
			continue // the null-extended row of an empty page
		}
		if seq == nil || category == nil || entryHash == nil || xactText == nil {
			return RepositoryFeedPage{}, fmt.Errorf("scan repository feed row %s: a required column is null", *id)
		}
		xact, err := parseXid8(*xactText)
		if err != nil {
			return RepositoryFeedPage{}, fmt.Errorf("scan repository feed row %s: %w", *id, err)
		}
		row.ID, row.Sequence, row.Category, row.EntryHash = *id, *seq, *category, *entryHash
		page.Entries = append(page.Entries, FeedEntry{
			Entry:    rowToEntry(row),
			Position: FeedPosition{Xact: xact, Seq: *seq},
		})
	}
	if err := rows.Err(); err != nil {
		return RepositoryFeedPage{}, fmt.Errorf("read repository feed: %w", err)
	}
	if !sawHorizon {
		return RepositoryFeedPage{}, errors.New("read repository feed: the statement returned no horizon row")
	}
	if p.After.Xact > nextXact {
		return RepositoryFeedPage{}, fmt.Errorf("%w: position transaction %d, cluster horizon %d",
			ErrFeedPositionAhead, p.After.Xact, nextXact)
	}
	if len(page.Entries) > p.Limit {
		page.Entries = page.Entries[:p.Limit]
		page.Truncated = true
	}
	return page, nil
}

// parseXid8 parses the decimal text form of an xid8.
func parseXid8(s string) (uint64, error) {
	v, err := strconv.ParseUint(s, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("parse xid8 %q: %w", s, err)
	}
	return v, nil
}

// formatXid8 renders an xid8 in the decimal text form Postgres casts from.
func formatXid8(v uint64) string { return strconv.FormatUint(v, 10) }

// Compile-time check that the reader satisfies the capability.
var _ RepositoryFeedReader = (*repositoryFeedReader)(nil)
