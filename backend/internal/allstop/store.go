package allstop

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/postgres"
)

// Store is the all-stop record's serialization domain. Apply runs
// read -> derive -> decide -> append inside ONE postgres.WithTenant
// transaction holding pg_advisory_xact_lock on a domain-separated
// (stop partition, repo) key, so two releases of one stop cannot both
// append. Read, ReadAdmission, ReadVisible and Related are lock-free reads.
type Store struct {
	pool *pgxpool.Pool
	// afterRead is a TEST-ONLY seam, called immediately after Apply reads and
	// derives the state and before decide/append. The concurrency test parks
	// every caller on a barrier here to force overlapping reads when the read
	// is (wrongly) outside the lock. nil in production.
	afterRead func()
}

// NewStore returns a Store over pool.
func NewStore(pool *pgxpool.Pool) *Store {
	return &Store{pool: pool}
}

var (
	// ErrDecideRequired refuses an Apply with no verb.
	ErrDecideRequired = errors.New("allstop: a verb (decide) is required")
	// ErrEventRepoMismatch is returned when the verb produced an event for a different
	// repository than the one Apply locked and read.
	ErrEventRepoMismatch = errors.New("allstop: event names a different repo than the one applied")
	// ErrEventPartitionMismatch is returned when the verb produced an event for a different
	// partition than the one Apply locked and read. A release is written into
	// the STOP's partition, so the caller must Apply there.
	ErrEventPartitionMismatch = errors.New("allstop: event names a different partition than the one applied")
	// ErrTxTenantMismatch refuses an Apply on a caller's transaction (ApplyParams.Tx)
	// whose app.account_id setting is not the stop's partition: the append
	// would be written, and the record read, under another tenant's scope.
	// Nothing is appended.
	ErrTxTenantMismatch = errors.New("allstop: the caller's transaction is not scoped to the stop's partition")
)

// ApplyParams scopes one Apply: the STOP's partition and repository whose
// record is read and appended to, and the acting identity recorded as the
// entry's actor.
//
// Tx, when set, is the caller's open transaction (the mergequeue
// PromoteRequest.Tx precedent): Apply takes NO second connection, refuses
// with ErrTxTenantMismatch unless the transaction's app.account_id is the
// stop's partition, and runs its whole body inside a savepoint of Tx. The
// append then commits or rolls back with the caller's transaction, and the
// record lock is held until that transaction ends. The watch verbs pass the
// seat transaction WithLiveSeat holds (#6185).
//
// InLock, when set, runs UNDER the record lock, after the fold is read and
// derived and BEFORE decide: the watch verbs compute their notice audience
// there. An InLock error rolls back with nothing appended and is returned
// wrapped (errors.Is finds it). InLock may open its own nested savepoint on
// the tx it is given; rolling that back keeps the record lock, which was
// taken before it.
type ApplyParams struct {
	Partition *uuid.UUID
	Repo      string
	Actor     string
	ActorKind audit.ActorKind
	Timestamp time.Time
	Tx        pgx.Tx
	InLock    func(ctx context.Context, tx pgx.Tx) error
}

// Applied is the outcome of a successful Apply: the event recorded, the
// persisted chain entry, and the partition's State re-derived with that
// entry folded in.
type Applied struct {
	Event Event
	Entry *audit.Entry
	State State
}

// AdmissionScope is the partition an admission point enforces for: the
// run's, base's, campaign's, job's or caller's account (nil = untenanted).
type AdmissionScope struct {
	AccountID *uuid.UUID
	Repo      string
}

// VisibleStop is a stop GET lists, tagged with the scopes it binds:
// BindsAccount when it binds the caller's own account's runs, and
// BindsUntenanted when it binds the untenanted runs (always true).
type VisibleStop struct {
	Stop
	BindsAccount    bool
	BindsUntenanted bool
}

// Visible is the GET read: every stop an admission point enforces against a
// run the caller can see, plus the releases those reads returned.
type Visible struct {
	Stops    []VisibleStop
	Released []ReleasedStop
}

// allStopLockKey is the pg_advisory_xact_lock key serializing one
// repository's all-stop record within one partition: the first 8 bytes of a
// sha256 over the domain prefix "fishhawk:allstop:", the partition UUID (or
// an untenanted marker), a separator and the repo. The prefix keeps the key
// space disjoint from the captain record's and audit's chain keys; a residual
// 1-in-2^64 collision only serializes two unrelated writers.
func allStopLockKey(partition *uuid.UUID, repo string) int64 {
	h := sha256.New()
	h.Write([]byte("fishhawk:allstop:"))
	if partition != nil {
		h.Write(partition[:])
	} else {
		h.Write([]byte("untenanted"))
	}
	h.Write([]byte{0})
	h.Write([]byte(repo))
	sum := h.Sum(nil)
	return int64(binary.BigEndian.Uint64(sum[:8])) //nolint:gosec // deliberate wrap: advisory-lock keys are opaque int64s
}

type queryer interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// The three entry reads. category = ANY is served by
// audit_entries_category_idx (migration 0002); payload->>'repo' is a JSON
// filter over those rows. Repo keys are exact text (see README, ADR-105).
const (
	selectEntries = `SELECT sequence, entry_hash, category, ts, account_id, payload
FROM audit_entries
WHERE run_id IS NULL
  AND category = ANY($1)
  AND payload->>'repo' = $2`
	// partitionEntriesSQL reads exactly one partition.
	partitionEntriesSQL = selectEntries + `
  AND account_id IS NOT DISTINCT FROM $3
ORDER BY sequence ASC`
	// tenantedAdmissionSQL reads an account's own partition plus the
	// untenanted one: the stops that bind that account's runs.
	tenantedAdmissionSQL = selectEntries + `
  AND (account_id = $3 OR account_id IS NULL)
ORDER BY sequence ASC`
	// untenantedAdmissionSQL reads every partition: every stop binds the
	// untenanted runs.
	untenantedAdmissionSQL = selectEntries + `
ORDER BY sequence ASC`
)

func readEntries(ctx context.Context, q queryer, sql string, args ...any) ([]ChainEntry, error) {
	rows, err := q.Query(ctx, sql, args...)
	if err != nil {
		return nil, fmt.Errorf("allstop: read entries: %w", err)
	}
	defer rows.Close()
	var out []ChainEntry
	for rows.Next() {
		var e ChainEntry
		var payload []byte
		if err := rows.Scan(&e.Sequence, &e.EntryHash, &e.Category, &e.Timestamp, &e.AccountID, &payload); err != nil {
			return nil, fmt.Errorf("allstop: read entries: scan: %w", err)
		}
		e.Payload = payload
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("allstop: read entries: %w", err)
	}
	return out, nil
}

func tenantString(p *uuid.UUID) string {
	if p == nil {
		return ""
	}
	return p.String()
}

// Read is the lock-free read of ONE partition's record for repo: the fold a
// release resolves against. A read racing an Apply sees the record before or
// after that Apply commits, never a partial state.
func (s *Store) Read(ctx context.Context, partition *uuid.UUID, repo string) (State, error) {
	if repo == "" {
		return State{}, ErrRepoRequired
	}
	var entries []ChainEntry
	err := postgres.WithTenant(ctx, s.pool, tenantString(partition), func(tx pgx.Tx) error {
		var err error
		entries, err = readEntries(ctx, tx, partitionEntriesSQL, Categories(), repo, partition)
		return err
	})
	if err != nil {
		return State{}, err
	}
	return Derive(repo, entries), nil
}

// ReadAdmission is the read every admission point enforces: the fold of
// every stop that binds scope (Binds). A tenanted scope reads its own
// partition plus the untenanted one inside WithTenant(account). An untenanted
// scope reads EVERY partition in a read-only transaction that first runs
// SET LOCAL row_security = off. The SET itself succeeds under any role; under
// a role the audit_entries policy applies to (NOSUPERUSER NOBYPASSRLS) the
// subsequent QUERY on that policy-bearing table raises (SQLSTATE 42501)
// instead of returning a silently filtered list, so the admission point
// fails closed. The read is lock-free: an admission already past this read
// when an engage commits can still complete.
func (s *Store) ReadAdmission(ctx context.Context, scope AdmissionScope) (State, error) {
	if scope.Repo == "" {
		return State{}, ErrRepoRequired
	}
	var entries []ChainEntry
	if scope.AccountID != nil {
		err := postgres.WithTenant(ctx, s.pool, scope.AccountID.String(), func(tx pgx.Tx) error {
			var err error
			entries, err = readEntries(ctx, tx, tenantedAdmissionSQL, Categories(), scope.Repo, *scope.AccountID)
			return err
		})
		if err != nil {
			return State{}, err
		}
	} else {
		tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
		if err != nil {
			return State{}, fmt.Errorf("allstop: admission read: begin: %w", err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if _, err := tx.Exec(ctx, "SET LOCAL row_security = off"); err != nil {
			return State{}, fmt.Errorf("allstop: admission read: row_security off: %w", err)
		}
		entries, err = readEntries(ctx, tx, untenantedAdmissionSQL, Categories(), scope.Repo)
		if err != nil {
			return State{}, err
		}
		if err := tx.Commit(ctx); err != nil {
			return State{}, fmt.Errorf("allstop: admission read: commit: %w", err)
		}
	}
	// Every stop the SQL returns binds scope: the tenanted read is exactly
	// Binds(stop, A) (own partition or NULL), and every stop binds the
	// untenanted runs.
	return Derive(scope.Repo, entries), nil
}

// ReadVisible is the GET read for a caller in accountID: the union of
// ReadAdmission for the caller's own scope and for the untenanted scope,
// whose runs every caller can see. Each stop is tagged with the scopes it
// binds. For an untenanted caller the two scopes are the same read.
func (s *Store) ReadVisible(ctx context.Context, accountID *uuid.UUID, repo string) (*Visible, error) {
	untenanted, err := s.ReadAdmission(ctx, AdmissionScope{Repo: repo})
	if err != nil {
		return nil, err
	}
	own := map[string]bool{}
	if accountID != nil {
		st, err := s.ReadAdmission(ctx, AdmissionScope{AccountID: accountID, Repo: repo})
		if err != nil {
			return nil, err
		}
		for _, stop := range st.Engaged {
			own[stopKey(stop.Partition, stop.StopID)] = true
		}
	}
	v := &Visible{Released: untenanted.Released}
	for _, stop := range untenanted.Engaged {
		bindsAccount := accountID != nil && own[stopKey(stop.Partition, stop.StopID)]
		v.Stops = append(v.Stops, VisibleStop{Stop: stop, BindsAccount: bindsAccount, BindsUntenanted: true})
	}
	return v, nil
}

// relatedSQL is the strict relation read: a run or campaign of repo whose
// account_id IS NOT DISTINCT FROM the partition (the predicate
// specialistjob/store.go already uses on runs). It deliberately does NOT use
// the account-scoped list contract, which keeps NULL rows visible to every
// account. runs_repo_state_idx and campaigns_repo_state_idx serve it.
const relatedSQL = `SELECT EXISTS (SELECT 1 FROM runs WHERE repo = $1 AND account_id IS NOT DISTINCT FROM $2)
    OR EXISTS (SELECT 1 FROM campaigns WHERE repo = $1 AND account_id IS NOT DISTINCT FROM $2)`

// Related reports whether partition itself holds a run or campaign of repo,
// with no NULL-row visibility. It is NOT an engage check (ADR-151 D5 as
// ratified lets any human credential engage). The server uses it on release
// to tell a captain-tier claim resolved in the caller's own partition from an
// unverified trivial claim resolved only through another partition's NULL
// rows (ReleaseInput.UnverifiedViaForeignNullRow).
func (s *Store) Related(ctx context.Context, partition *uuid.UUID, repo string) (bool, error) {
	if repo == "" {
		return false, ErrRepoRequired
	}
	var related bool
	err := postgres.WithTenant(ctx, s.pool, tenantString(partition), func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, relatedSQL, repo, partition).Scan(&related)
	})
	if err != nil {
		return false, fmt.Errorf("allstop: related read: %w", err)
	}
	return related, nil
}

// Apply runs one verb atomically: inside ONE WithTenant(stop partition)
// transaction (or a savepoint of p.Tx) it (a) takes the record's advisory
// lock, (b) reads the partition's entries, (c) derives State, (d) runs
// p.InLock under the lock, (e) calls decide on state that cannot change
// before the append, (f) returns an InLock or decide error so the
// transaction ROLLS BACK with nothing appended, and (g) appends the event via
// audit.AppendGlobalChainedTx into the stop's partition in the SAME
// transaction. Lock order is fixed (the all-stop key, then the global-chain
// partition key inside AppendGlobalChainedTx) and no other path takes the
// all-stop key, so no deadlock cycle exists. The only caller passing p.Tx
// (WithLiveSeat) takes its seat FOR SHARE lock before both.
func (s *Store) Apply(ctx context.Context, p ApplyParams, decide func(State) (Event, error)) (*Applied, error) {
	if p.Repo == "" {
		return nil, ErrRepoRequired
	}
	if decide == nil {
		return nil, ErrDecideRequired
	}
	var applied *Applied
	body := func(tx pgx.Tx) error {
		var err error
		applied, err = s.applyLocked(ctx, tx, p, decide)
		return err
	}
	var err error
	if p.Tx != nil {
		err = applyInTx(ctx, p.Tx, p.Partition, body)
	} else {
		err = postgres.WithTenant(ctx, s.pool, tenantString(p.Partition), body)
	}
	if err != nil {
		return nil, err
	}
	return applied, nil
}

// txTenantSQL reads the caller transaction's tenant setting; NULL when the
// setting was never defined on the session.
const txTenantSQL = `SELECT current_setting('` + postgres.TenantGUC + `', true)`

// applyCleanupTimeout bounds applyInTx's savepoint rollback after a body
// error. The rollback runs on a context detached from the caller's
// cancellation (a body that failed at the caller's deadline still rolls
// back) that carries this short deadline of its own, so a PostgreSQL that
// stops answering cannot hold the caller, and the record lock its
// transaction holds, past it. A package variable so tests can shorten it.
var applyCleanupTimeout = 5 * time.Second

// applyInTx runs body in a savepoint of the caller's transaction after
// checking that the transaction is scoped to partition: app.account_id
// equal to the partition, or unset (empty or NULL) for the untenanted
// partition. A body error rolls the savepoint back (bounded by
// applyCleanupTimeout) and is returned as is, winning over a failing or
// timed-out savepoint rollback (a connection closed at a deadline), so
// errors.Is still finds it.
func applyInTx(ctx context.Context, tx pgx.Tx, partition *uuid.UUID, body func(pgx.Tx) error) error {
	var guc *string
	if err := tx.QueryRow(ctx, txTenantSQL).Scan(&guc); err != nil {
		return fmt.Errorf("allstop: read the transaction's tenant: %w", err)
	}
	got := ""
	if guc != nil {
		got = *guc
	}
	if got != tenantString(partition) {
		return fmt.Errorf("%w: %s is %q, stop partition %q", ErrTxTenantMismatch, postgres.TenantGUC, got, tenantString(partition))
	}
	sp, err := tx.Begin(ctx)
	if err != nil {
		return fmt.Errorf("allstop: savepoint: %w", err)
	}
	if err := body(sp); err != nil {
		cleanup, done := context.WithTimeout(context.WithoutCancel(ctx), applyCleanupTimeout)
		defer done()
		if rbErr := sp.Rollback(cleanup); rbErr != nil {
			return fmt.Errorf("%w (savepoint rollback also failed: %v)", err, rbErr)
		}
		return err
	}
	if err := sp.Commit(ctx); err != nil {
		return fmt.Errorf("allstop: release savepoint: %w", err)
	}
	return nil
}

// applyLocked is Apply's body on tx: lock, read, derive, InLock, decide,
// append.
func (s *Store) applyLocked(ctx context.Context, tx pgx.Tx, p ApplyParams, decide func(State) (Event, error)) (*Applied, error) {
	var applied *Applied
	err := func() error {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", allStopLockKey(p.Partition, p.Repo)); err != nil {
			return fmt.Errorf("allstop: acquire record lock: %w", err)
		}
		entries, err := readEntries(ctx, tx, partitionEntriesSQL, Categories(), p.Repo, p.Partition)
		if err != nil {
			return err
		}
		state := Derive(p.Repo, entries)
		if s.afterRead != nil {
			s.afterRead()
		}
		if p.InLock != nil {
			if err := p.InLock(ctx, tx); err != nil {
				return fmt.Errorf("allstop: in-lock step: %w", err)
			}
		}
		ev, err := decide(state)
		if err != nil {
			return err
		}
		if ev.Repo != p.Repo {
			return fmt.Errorf("%w: event %q, applied %q", ErrEventRepoMismatch, ev.Repo, p.Repo)
		}
		if !SamePartition(ev.Partition, p.Partition) {
			return fmt.Errorf("%w: event %q, applied %q", ErrEventPartitionMismatch, tenantString(ev.Partition), tenantString(p.Partition))
		}
		body, err := ev.Payload()
		if err != nil {
			return err
		}
		params := audit.GlobalChainAppendParams{
			Timestamp: p.Timestamp,
			Category:  ev.Kind,
			Payload:   body,
			AccountID: p.Partition,
		}
		if p.ActorKind != "" {
			kind := p.ActorKind
			params.ActorKind = &kind
		}
		if p.Actor != "" {
			subj := p.Actor
			params.ActorSubject = &subj
		}
		entry, err := audit.AppendGlobalChainedTx(ctx, tx, params)
		if err != nil {
			return err
		}
		entries = append(entries, ChainEntry{
			Sequence:  entry.Sequence,
			EntryHash: entry.EntryHash,
			Category:  entry.Category,
			Timestamp: entry.Timestamp,
			AccountID: copyUUID(p.Partition),
			Payload:   entry.Payload,
		})
		applied = &Applied{Event: ev, Entry: entry, State: Derive(p.Repo, entries)}
		return nil
	}()
	if err != nil {
		return nil, err
	}
	return applied, nil
}
