package captainrequest

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// DBTX is the query surface the store runs against. *pgxpool.Pool and pgx.Tx
// both satisfy it, so the Desk projects inside its WithTenant transaction and
// Rebuild opens its own.
//
// The store is hand-written pgx rather than sqlc-generated, as crewmessage's
// is: a local `sqlc generate` regenerates every package in backend/sqlc.yaml.
// The pgtest-backed store tests cover the queries.
type DBTX interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Begin(ctx context.Context) (pgx.Tx, error)
}

// Row is one captain_requests row (migration 0128): the DERIVED projection of
// a request's raised entry and, once closed, its first terminal entry. Every
// field is reconstructable from the chain through Request.Row, and no request
// prose is copied. There is no operational-metadata field, because one would
// break full-row rebuild equality.
type Row struct {
	// RaisedSequence is the chain sequence of the captain_request_raised
	// entry: the primary key.
	RaisedSequence    int64
	RaisedEntryHash   string
	AccountID         *uuid.UUID
	Kind              Kind
	Number            int64
	Repository        string
	RaisedBySubject   string
	RaisedByActorKind string
	Topic             string
	Supersedes        string
	State             State
	// TerminalSequence is the FIRST terminal entry in chain order; nil while
	// open.
	TerminalSequence *int64
	RetirePredicate  string
	SupersededBy     string
	RaisedAt         time.Time
	ClosedAt         *time.Time
	// LastAppliedSequence is the newest chain entry folded into the row.
	// Upsert only ever moves it forward.
	LastAppliedSequence int64
}

// ID returns the row's request ID.
func (r Row) ID() ID { return ID{Kind: r.Kind, Number: r.Number} }

// Store reads and writes captain_requests rows. It is an index: no control in
// this package reads it to refuse or admit an operation.
type Store struct {
	db DBTX
}

// NewStore returns a Store over db.
func NewStore(db DBTX) *Store { return &Store{db: db} }

// rowColumns is the full column list in Row field order. Every read and write
// names it, so a column cannot be written but not read.
const rowColumns = `raised_sequence, raised_entry_hash, account_id, kind, number, repository,
	raised_by_subject, raised_by_actor_kind, topic, supersedes, state, terminal_sequence,
	retire_predicate, superseded_by, raised_at, closed_at, last_applied_sequence`

const rowValues = `$1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17`

func rowArgs(r Row) []any {
	return []any{
		r.RaisedSequence, r.RaisedEntryHash, r.AccountID, string(r.Kind), r.Number, r.Repository,
		r.RaisedBySubject, r.RaisedByActorKind, r.Topic, r.Supersedes, string(r.State), r.TerminalSequence,
		r.RetirePredicate, r.SupersededBy, r.RaisedAt.UTC(), utcPtr(r.ClosedAt), r.LastAppliedSequence,
	}
}

func utcPtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC()
	return &u
}

// Insert writes a new row. A row already at r.RaisedSequence, or another row
// with r's ID, is a unique violation and returns an error: Insert never
// overwrites.
func (s *Store) Insert(ctx context.Context, r Row) error {
	if _, err := s.db.Exec(ctx, `INSERT INTO captain_requests (`+rowColumns+`) VALUES (`+rowValues+`)`, rowArgs(r)...); err != nil {
		return fmt.Errorf("captainrequest: insert %s at sequence %d: %w", r.ID(), r.RaisedSequence, err)
	}
	return nil
}

// upsertSQL is the MONOTONIC guarded upsert. Its WHERE clause is the control:
// an existing row is overwritten ONLY by a projection of a strictly newer
// chain entry, so a stale projection (an open row written after the terminal
// one) is a no-op rather than a regression, and a replay is idempotent.
const upsertSQL = `INSERT INTO captain_requests (` + rowColumns + `) VALUES (` + rowValues + `)
ON CONFLICT (raised_sequence) DO UPDATE SET
	raised_entry_hash     = EXCLUDED.raised_entry_hash,
	account_id            = EXCLUDED.account_id,
	kind                  = EXCLUDED.kind,
	number                = EXCLUDED.number,
	repository            = EXCLUDED.repository,
	raised_by_subject     = EXCLUDED.raised_by_subject,
	raised_by_actor_kind  = EXCLUDED.raised_by_actor_kind,
	topic                 = EXCLUDED.topic,
	supersedes            = EXCLUDED.supersedes,
	state                 = EXCLUDED.state,
	terminal_sequence     = EXCLUDED.terminal_sequence,
	retire_predicate      = EXCLUDED.retire_predicate,
	superseded_by         = EXCLUDED.superseded_by,
	raised_at             = EXCLUDED.raised_at,
	closed_at             = EXCLUDED.closed_at,
	last_applied_sequence = EXCLUDED.last_applied_sequence
WHERE captain_requests.last_applied_sequence < EXCLUDED.last_applied_sequence`

// Upsert writes r keyed on its raised sequence through the monotonic guard.
// An existing row whose LastAppliedSequence is already >= r's is left
// untouched, and that is not an error. The Desk projects every operation with
// Upsert of the row the fold derives from the chain, so a missing or stale
// projection row never refuses a chain-valid operation (approval condition
// C2): there is deliberately no pending-only Close.
func (s *Store) Upsert(ctx context.Context, r Row) error {
	if _, err := s.db.Exec(ctx, upsertSQL, rowArgs(r)...); err != nil {
		return fmt.Errorf("captainrequest: upsert %s at sequence %d: %w", r.ID(), r.RaisedSequence, err)
	}
	return nil
}

// Get returns the row for (account, id), or ErrNotFound. A nil account selects
// the untenanted row. Row-level security bounds what the caller can see.
func (s *Store) Get(ctx context.Context, account *uuid.UUID, id ID) (Row, error) {
	rows, err := s.db.Query(ctx, `SELECT `+rowColumns+` FROM captain_requests
		WHERE account_id IS NOT DISTINCT FROM $1 AND kind = $2 AND number = $3`,
		account, string(id.Kind), id.Number)
	if err != nil {
		return Row{}, fmt.Errorf("captainrequest: get %s: %w", id, err)
	}
	r, err := pgx.CollectExactlyOneRow(rows, scanRow)
	if errors.Is(err, pgx.ErrNoRows) {
		return Row{}, fmt.Errorf("captainrequest: get %s: %w", id, ErrNotFound)
	}
	if err != nil {
		return Row{}, fmt.Errorf("captainrequest: get %s: %w", id, err)
	}
	return r, nil
}

// ListFilter narrows List. The account is a tri-state, as it is for Get and
// the chain readers: a nil Account selects ONLY the untenanted rows, a
// non-nil Account selects that account's rows, and AnyAccount drops the
// account predicate. An empty string field matches any value; Limit <= 0 is
// unbounded. Row-level security still bounds the rows.
type ListFilter struct {
	Account *uuid.UUID
	// AnyAccount lists every row the caller can see, in every account. It
	// is for admin and rebuild paths only: isolation then rests wholly on
	// row-level security, which the superuser runtime role bypasses
	// (postgres/tenant.go), so a route caller (#5934) must never set it for
	// a request-scoped identity. It cannot be combined with Account.
	AnyAccount bool
	Repository string
	State      State
	Kind       Kind
	RaisedBy   string
	Limit      int
}

// List returns the rows matching f in raised-sequence order.
func (s *Store) List(ctx context.Context, f ListFilter) ([]Row, error) {
	if f.AnyAccount && f.Account != nil {
		return nil, errors.New("captainrequest: list: AnyAccount and Account are exclusive")
	}
	var limit *int
	if f.Limit > 0 {
		limit = &f.Limit
	}
	rows, err := s.db.Query(ctx, `SELECT `+rowColumns+` FROM captain_requests
		WHERE ($1::bool OR account_id IS NOT DISTINCT FROM $2::uuid)
		  AND ($3 = '' OR repository = $3)
		  AND ($4 = '' OR state = $4)
		  AND ($5 = '' OR kind = $5)
		  AND ($6 = '' OR raised_by_subject = $6)
		ORDER BY raised_sequence
		LIMIT $7`, f.AnyAccount, f.Account, f.Repository, string(f.State), string(f.Kind), f.RaisedBy, limit)
	if err != nil {
		return nil, fmt.Errorf("captainrequest: list: %w", err)
	}
	out, err := pgx.CollectRows(rows, scanRow)
	if err != nil {
		return nil, fmt.Errorf("captainrequest: list: %w", err)
	}
	return out, nil
}

// Truncate empties the index rows the caller can see: the from-scratch
// rebuild path. It is safe because the table is derived and the chain still
// holds every fact. It is a DELETE, not a TRUNCATE: row-level security
// filters a DELETE but never a TRUNCATE, so a tenant-scoped caller deletes
// only its own and the untenanted rows (the rows its Rebuild re-creates)
// and never another account's. On the admin connection it empties the table.
func (s *Store) Truncate(ctx context.Context) error {
	if _, err := s.db.Exec(ctx, `DELETE FROM captain_requests`); err != nil {
		return fmt.Errorf("captainrequest: truncate: %w", err)
	}
	return nil
}

func scanRow(row pgx.CollectableRow) (Row, error) {
	var (
		r           Row
		kind, state string
	)
	if err := row.Scan(
		&r.RaisedSequence, &r.RaisedEntryHash, &r.AccountID, &kind, &r.Number, &r.Repository,
		&r.RaisedBySubject, &r.RaisedByActorKind, &r.Topic, &r.Supersedes, &state, &r.TerminalSequence,
		&r.RetirePredicate, &r.SupersededBy, &r.RaisedAt, &r.ClosedAt, &r.LastAppliedSequence,
	); err != nil {
		return Row{}, err
	}
	r.Kind = Kind(kind)
	r.State = State(state)
	r.RaisedAt = r.RaisedAt.UTC()
	r.ClosedAt = utcPtr(r.ClosedAt)
	return r, nil
}
