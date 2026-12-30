package allstop

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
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

// Store serializes acts and watch page decisions on the stop's partition
// and exact repository. Apply can additionally order a watch release with
// charter publication (see LockRecord). Reads remain lock-free.
type Store struct {
	pool     *pgxpool.Pool
	lockWait time.Duration
	// The same pool in production. Tests wrap only page transactions to
	// distinguish a rejected commit from a lost acknowledgement.
	pageDB interface {
		BeginTx(context.Context, pgx.TxOptions) (pgx.Tx, error)
	}
	// afterRead is a TEST-ONLY seam, called immediately after Apply reads and
	// derives the state and before decide/append. The concurrency test parks
	// every caller on a barrier here to force overlapping reads when the read
	// is (wrongly) outside the lock. nil in production.
	afterRead func()
}

// NewStore returns a Store over pool.
func NewStore(pool *pgxpool.Pool) *Store {
	return &Store{pool: pool, pageDB: pool, lockWait: 15 * time.Second}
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
	// CheckLocked rejects a stale release target on the fresh fold before
	// InLock checks the lease or scans the audience. decide still checks it.
	CheckLocked func(State) error
	InLock      func(ctx context.Context, tx pgx.Tx) error
	// OrderWithCharter selects LockRecord for watch release, even without
	// a lease reader. Human acts and watch engage leave it false.
	OrderWithCharter bool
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

// lockPartition queues a human behind this record's holder and earlier humans.
func lockPartition(ctx context.Context, tx pgx.Tx, partition *uuid.UUID, repo string) error {
	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", allStopLockKey(partition, repo)); err != nil {
		return fmt.Errorf("allstop: acquire record lock: %w", err)
	}
	return nil
}

// The ordering domain never doubles as the untenanted record.
func charterOrderKey(repo string) int64 {
	sum := sha256.Sum256([]byte("fishhawk:allstop-order:" + repo))
	return int64(binary.BigEndian.Uint64(sum[:8])) //nolint:gosec // signed advisory key
}

// WatchRecordHold bounds the entire record hold. WatchCleanupLimit is the
// shared rollback allowance beyond the act deadline, within that hold.
const (
	WatchRecordHold   = 12 * time.Second
	WatchCleanupLimit = 5 * time.Second
)

type watchBudgetKey struct{}
type watchBudget struct {
	cancel     context.CancelFunc
	timer      *time.Timer
	hold       time.Duration
	cleanupEnd time.Time
}

// WithWatchBudget wraps one outer transaction. Pass this context to the
// transaction owner, including commit, and defer done until it returns.
// The successful record attempt arms cancellation of that same context.
func WithWatchBudget(ctx context.Context, hold time.Duration) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(ctx)
	b := &watchBudget{cancel: cancel, hold: hold}
	if end, ok := ctx.Deadline(); ok {
		b.cleanupEnd = end.Add(WatchCleanupLimit)
	}
	return context.WithValue(ctx, watchBudgetKey{}, b), func() {
		if b.timer != nil {
			b.timer.Stop()
		}
		cancel()
	}
}

// WatchCleanup detaches savepoint rollback from a failed statement. Both
// savepoints share one absolute cutoff, also capped by the record hold.
func WatchCleanup(ctx context.Context, limit time.Duration) (context.Context, context.CancelFunc) {
	end := time.Now().Add(limit)
	if b, ok := ctx.Value(watchBudgetKey{}).(*watchBudget); ok && !b.cleanupEnd.IsZero() && b.cleanupEnd.Before(end) {
		end = b.cleanupEnd
	}
	return context.WithDeadline(context.WithoutCancel(ctx), end)
}

// Watch writers stay out of the record wait queue. A queued human takes
// precedence over the next try, even when many watch requests are pending.
func tryPartition(ctx context.Context, tx pgx.Tx, partition *uuid.UUID, repo string) error {
	key := allStopLockKey(partition, repo)
	b, _ := ctx.Value(watchBudgetKey{}).(*watchBudget)
	for {
		// Start before the round trip: the server may have granted the
		// lock even if the reply stalls. Disarm only on a confirmed miss.
		var previous time.Time
		if b != nil {
			previous = b.cleanupEnd
			end := time.Now().Add(b.hold)
			if previous.IsZero() || end.Before(previous) {
				b.cleanupEnd = end
			}
			b.timer = time.AfterFunc(time.Until(end), b.cancel)
		}
		tag, err := tx.Exec(ctx, "SELECT 1 WHERE pg_try_advisory_xact_lock($1)", key)
		if err != nil {
			return fmt.Errorf("allstop: acquire record lock: %w", err)
		}
		if tag.RowsAffected() == 1 {
			return ctx.Err()
		}
		if b != nil {
			b.timer.Stop()
			b.cleanupEnd = previous
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("allstop: acquire record lock: %w", ctx.Err())
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// LockRecord orders watch release with charter lease activation and
// reactivation. Take these locks in order, skipping unused levels, and hold
// through outer commit or rollback. Never acquire them in reverse order.
//
//  1. Captain fencing when required: captainLockKey for the account and repo.
//     Watch release takes no captain lock.
//  2. Watch seat advisory gate, then seat row: shared and FOR SHARE for
//     watch acts, exclusive and FOR UPDATE for retirement.
//  3. Only watch release and lease activation: exact repository ordering
//     key, shared for an account and exclusive for NULL.
//  4. Exclusive record key of the target partition only. Humans queue for
//     up to 15s. Watch acts, pages and future lease writers must retry
//     without queuing and use WithWatchBudget around the outer transaction
//     for a 12s hold including commit, rollback and cleanup.
//  5. Global audit chain partition lock in audit.AppendGlobalChainedTx.
func LockRecord(ctx context.Context, tx pgx.Tx, partition *uuid.UUID, repo string) error {
	sql := "SELECT pg_advisory_xact_lock($1)"
	if partition != nil {
		sql = "SELECT pg_advisory_xact_lock_shared($1)"
	}
	if _, err := tx.Exec(ctx, sql, charterOrderKey(repo)); err != nil {
		return fmt.Errorf("allstop: acquire record lock ordering key: %w", err)
	}
	return tryPartition(ctx, tx, partition, repo)
}

type queryer interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// The entry reads. category = ANY is served by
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
	// stopEntriesSQL restricts both the act fold and page history to one stop.
	stopEntriesSQL = selectEntries + `
  AND account_id IS NOT DISTINCT FROM $3
  AND payload->>'stop_id' = $4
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

// AppendWatchPage serializes one claim or outcome with the stop's release
// and other pages. The callback sees fresh, ordered reads of just this stop
// after acquiring its exclusive key. It must not send under the lock. Only
// a successful commit returns an entry. On an ambiguous error, reconcile
// from persisted history before attempting delivery.
func (s *Store) AppendWatchPage(ctx context.Context, partition *uuid.UUID, repo, stopID string, stamp time.Time,
	decide func(State, []ChainEntry) (json.RawMessage, error),
) (*audit.Entry, error) {
	if repo == "" {
		return nil, ErrRepoRequired
	}
	if stopID == "" {
		return nil, ErrStopIDRequired
	}
	if decide == nil {
		return nil, ErrDecideRequired
	}
	partition = copyUUID(partition)
	ctx, done := WithWatchBudget(ctx, WatchRecordHold)
	defer done()
	var entry *audit.Entry
	err := pgx.BeginTxFunc(ctx, s.pageDB, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SET LOCAL row_security = off"); err != nil {
			return fmt.Errorf("allstop: page row_security off: %w", err)
		}
		if err := tryPartition(ctx, tx, partition, repo); err != nil {
			return err
		}
		acts, err := readEntries(ctx, tx, stopEntriesSQL, Categories(), repo, partition, stopID)
		if err != nil {
			return err
		}
		pages, err := readEntries(ctx, tx, stopEntriesSQL, []string{CategoryWatchPage}, repo, partition, stopID)
		if err != nil {
			return err
		}
		payload, err := decide(Derive(repo, acts), pages)
		if err != nil {
			return err
		}
		// Pin the callback bytes and check the exact JSON keys PostgreSQL reads.
		payload = bytes.Clone(payload)
		var fields map[string]json.RawMessage
		var gotRepo, gotStop string
		if json.Unmarshal(payload, &fields) != nil || json.Unmarshal(fields["repo"], &gotRepo) != nil ||
			json.Unmarshal(fields["stop_id"], &gotStop) != nil || gotRepo != repo || gotStop != stopID {
			return errors.New("allstop: watch page does not name the locked repository and stop")
		}
		kind := audit.ActorSystem
		entry, err = audit.AppendGlobalChainedTx(ctx, tx, audit.GlobalChainAppendParams{
			Timestamp: stamp, Category: CategoryWatchPage, ActorKind: &kind, Payload: payload, AccountID: partition,
		})
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("allstop: append watch page: %w", err)
	}
	return entry, nil
}

// Apply serializes the fold, InLock, decision and chained append inside
// WithTenant(stop partition) or a savepoint of p.Tx. See LockRecord for
// the separate charter ordering key before the exclusive partition key.
// One caller-capped 15s budget covers acquisition, including both waits
// when ordered. Prechecks, pool checkout, work after
// acquisition and rollback are outside it. A lock failure precedes the fold
// and decision and leaves no act. A successful savepoint keeps the locks
// until the caller ends the outer transaction.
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
var applyCleanupTimeout = WatchCleanupLimit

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
		cleanup, done := WatchCleanup(ctx, applyCleanupTimeout)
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
		lock := lockPartition
		if p.OrderWithCharter {
			lock = LockRecord
		} else if p.ActorKind == audit.ActorAgent {
			lock = tryPartition
		}
		wait, cancel := context.WithTimeout(ctx, s.lockWait)
		err := lock(wait, tx, p.Partition, p.Repo)
		cancel()
		if err != nil {
			return err
		}
		entries, err := readEntries(ctx, tx, partitionEntriesSQL, Categories(), p.Repo, p.Partition)
		if err != nil {
			return err
		}
		state := Derive(p.Repo, entries)
		if s.afterRead != nil {
			s.afterRead()
		}
		if p.CheckLocked != nil {
			if err := p.CheckLocked(state); err != nil {
				return err
			}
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
