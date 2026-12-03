package captainrequest

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/postgres"
)

// SystemSubject is the actor subject of a system-actor retirement (ADR-159 D4:
// "each retirement is a system-actor captain_request_retired entry").
const SystemSubject = "system:captain-request"

// Options configures a Desk.
type Options struct {
	// Limits bounds raises, answers, closes and the Retire recheck. The zero
	// value selects DefaultLimits().
	Limits Limits
	// Now stamps every appended entry. nil selects time.Now.
	Now func() time.Time
}

// Actor is who performs an operation. Subject and Kind ride the appended
// entry's actor columns; CredentialKind is recorded on answers and dismissals
// (ADR-159 D3). The Desk does NOT authorize the actor: the caller (#5934)
// derives all three server-side and refuses ineligible subjects first.
type Actor struct {
	Subject        string
	Kind           audit.ActorKind
	CredentialKind string
}

// Desk is the captain-request domain layer over the audit chain. Every
// mutation runs in ONE tenant-scoped transaction that takes its advisory
// locks, re-reads the chain, appends, and writes the projection with the
// monotonic Store.Upsert of the row the shared fold derives after the append.
// Every lock is held through commit (pg_advisory_xact_lock).
//
// Lock order (global, ADR-159 D4 and D1): subject lock -> target request lock
// -> account-and-kind allocation lock -> the audit global-chain partition lock
// (taken inside audit.AppendGlobalChainedTx). The terminal operations take
// request lock -> partition lock. No path takes them in another order.
type Desk struct {
	pool   *pgxpool.Pool
	limits Limits
	now    func() time.Time

	// Test hooks; nil in production.
	//
	// afterTerminalCheck runs in a terminal operation after the chain check
	// admitted it, under the request lock, before the op's own checks.
	afterTerminalCheck func(ctx context.Context, op string)
	// afterChainRead runs in a raise after the subject-scoped chain read.
	afterChainRead func(ctx context.Context)
	// afterCounterRead runs in a raise after the counter MAX read, under the
	// allocation lock.
	afterCounterRead func(ctx context.Context)
	// afterRaisedAppend runs in a raise after the raised append; an error
	// fails (and rolls back) the raise.
	afterRaisedAppend func(ctx context.Context) error

	// observer is the post-commit request-terminal observer NewEvaluator
	// installs (ADR-159 D4 Cascade); nil fires nothing.
	observer atomic.Pointer[terminalObserver]
}

// terminalObserver is told, AFTER the transaction that closed a request
// committed, which request closed. It runs synchronously on the caller's
// goroutine, returns nothing and owns its own error handling.
type terminalObserver func(ctx context.Context, account *uuid.UUID, repository string, id ID)

// setTerminalObserver installs (or, with nil, clears) the observer.
func (d *Desk) setTerminalObserver(fn terminalObserver) {
	if fn == nil {
		d.observer.Store(nil)
		return
	}
	d.observer.Store(&fn)
}

// notifyTerminal fires the observer for a request whose terminal entry has
// COMMITTED. Callers invoke it only after their transaction returned nil, so
// the cascade never runs inside, or holds a lock of, the closing transaction.
func (d *Desk) notifyTerminal(ctx context.Context, account *uuid.UUID, repository string, id ID) {
	if fn := d.observer.Load(); fn != nil {
		(*fn)(ctx, account, repository, id)
	}
}

// NewDesk returns a Desk over pool.
func NewDesk(pool *pgxpool.Pool, opts Options) *Desk {
	limits := opts.Limits
	if limits == (Limits{}) {
		limits = DefaultLimits()
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	return &Desk{pool: pool, limits: limits, now: now}
}

// Limits returns the Desk's bounds.
func (d *Desk) Limits() Limits { return d.limits }

// tenantOf is the app.account_id value for account; "" leaves the GUC unset
// (the untenanted view).
func tenantOf(account *uuid.UUID) string {
	if account == nil {
		return ""
	}
	return account.String()
}

// withTenant runs fn in one postgres.WithTenant transaction (READ COMMITTED,
// the default) scoped to account. Every Desk mutation uses it.
func (d *Desk) withTenant(ctx context.Context, account *uuid.UUID, fn func(pgx.Tx) error) error {
	return postgres.WithTenant(ctx, d.pool, tenantOf(account), fn)
}

// withTenantReadOnly runs fn in a READ ONLY transaction scoped to account, so
// a read path cannot write even by mistake (ADR-159 D4: admitted reads write
// nothing).
func (d *Desk) withTenantReadOnly(ctx context.Context, account *uuid.UUID, fn func(pgx.Tx) error) error {
	return pgx.BeginTxFunc(ctx, d.pool, pgx.TxOptions{AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		if err := postgres.SetTenant(ctx, tx, tenantOf(account)); err != nil {
			return err
		}
		return fn(tx)
	})
}

// The lock-key domains. Each is a distinct sha256 prefix, so the three key
// spaces are disjoint from each other and from every other advisory lock in
// the codebase (captain's "fishhawk:captain:", audit's partition lock); a
// residual 1-in-2^64 collision only serializes two unrelated writers.
const (
	subjectLockDomain = "fishhawk:captain-request:subject:"
	requestLockDomain = "fishhawk:captain-request:request:"
	allocLockDomain   = "fishhawk:captain-request:alloc:"
)

// lockKey hashes domain, then the account (or an untenanted marker), then each
// part length-prefixed, so no two part lists encode the same bytes.
func lockKey(domain string, account *uuid.UUID, parts ...string) int64 {
	h := sha256.New()
	h.Write([]byte(domain))
	if account != nil {
		h.Write(account[:])
	} else {
		h.Write([]byte("untenanted"))
	}
	var n [8]byte
	for _, p := range parts {
		binary.BigEndian.PutUint64(n[:], uint64(len(p)))
		h.Write(n[:])
		h.Write([]byte(p))
	}
	sum := h.Sum(nil)
	return int64(binary.BigEndian.Uint64(sum[:8])) //nolint:gosec // deliberate wrap: advisory-lock keys are opaque int64s
}

// subjectLockKey serializes one raising subject's raises in one account and
// repository (ADR-159 D4 Raise serialization).
func subjectLockKey(account *uuid.UUID, repository, subject string) int64 {
	return lockKey(subjectLockDomain, account, repository, subject)
}

// requestLockKey serializes every terminal transition of one request (ADR-159
// D4 Terminal ordering). It is keyed on the account and ID, not the
// repository, because the ID alone names the request within an account.
func requestLockKey(account *uuid.UUID, id ID) int64 {
	return lockKey(requestLockDomain, account, string(id.Kind), strconv.FormatInt(id.Number, 10))
}

// allocLockKey serializes ID allocation for one account and kind (ADR-159 D1):
// one counter per account and kind, across every repository and subject.
func allocLockKey(account *uuid.UUID, kind Kind) int64 {
	return lockKey(allocLockDomain, account, string(kind))
}

// lockXact takes a transaction-scoped advisory lock, held to commit or
// rollback.
func lockXact(ctx context.Context, tx pgx.Tx, key int64, what string) error {
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, key); err != nil {
		return fmt.Errorf("captainrequest: take %s lock: %w", what, err)
	}
	return nil
}

// loadRequest reads one request's entries from the CHAIN and folds them. An
// unknown ID and an ID whose repository differs from the qualifier return the
// same ErrNotFound (ADR-159 D5), so the refusal discloses nothing about other
// repositories.
func loadRequest(ctx context.Context, q queryer, account *uuid.UUID, repository string, id ID) (*Request, error) {
	if !id.Kind.Valid() || id.Number < 1 {
		return nil, fmt.Errorf("%w: %s", ErrNotFound, id)
	}
	entries, err := readRequestEntries(ctx, q, account, id)
	if err != nil {
		return nil, err
	}
	r, err := foldOne(entries, account, id)
	if err != nil {
		return nil, err
	}
	if r.Repository() != repository {
		return nil, fmt.Errorf("%w: %s", ErrNotFound, id)
	}
	return r, nil
}

// project re-reads the request's entries from the chain AFTER an append,
// folds them, and writes the derived row with the monotonic Store.Upsert. A
// missing or stale projection row is simply overwritten: the projection never
// refuses a chain-valid operation (approval condition C2).
func project(ctx context.Context, tx pgx.Tx, account *uuid.UUID, repository string, id ID) (*Request, error) {
	r, err := loadRequest(ctx, tx, account, repository, id)
	if err != nil {
		return nil, fmt.Errorf("captainrequest: project %s: %w", id, err)
	}
	if err := NewStore(tx).Upsert(ctx, r.Row()); err != nil {
		return nil, err
	}
	return r, nil
}

// Get returns the request as the chain fold derives it. It is a lock-free
// chain read in a READ ONLY transaction and writes nothing. An unknown ID and
// an ID in another repository both return ErrNotFound.
func (d *Desk) Get(ctx context.Context, account *uuid.UUID, repository string, id ID) (*Request, error) {
	var out *Request
	err := d.withTenantReadOnly(ctx, account, func(tx pgx.Tx) error {
		r, err := loadRequest(ctx, tx, account, repository, id)
		out = r
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}
