// Package pglock shares ONE holder budget per Postgres pool (#4591).
//
// Store lock helpers such as mergequeue.(*PostgresStore).WithMergeIntentLock use the
// WithSessionLock contract: the dedicated lock connection runs no
// transaction while fn runs on other connections.
//
// WithTxAttempt owns a local transaction and takes no lock of its own.
// The caller chooses locks in try and uses the same Tx in effect.
//
// The session-lock hazard: a holder keeps its lock connection for as long as fn
// runs, and fn acquires further connections from the SAME pool. With enough
// concurrent holders the lock connections alone exhaust the pool and every fn
// waits forever for a connection only another waiting fn could release
// (hold-and-wait). A per-helper bound does not close it, because two helpers
// with independent bounds can together fill the pool; the budget must be
// shared by every helper on the pool, which BudgetFor provides.
//
// # Budget sizing
//
// HolderLimit(pool) = max(1, (MaxConns - ReservedConns) / 2), with
// ReservedConns = 2. Holders together hold at most HolderLimit lock
// connections plus HolderLimit fn connections, so at least ReservedConns
// connections stay free for non-lock work (health checks, the boot sweep,
// tickers, handlers) even when every holder slot is taken. A pool smaller
// than MinPoolConns (ReservedConns + one lock connection + one fn connection)
// cannot run a holder without eating into that headroom, so both helpers
// refuse it with ErrPoolTooSmall.
//
// The sizing is deadlock-free only under two invariants:
//
//  1. At most ONE extra connection per session fn. It holds at most one
//     further pool connection at a time (sequential queries, or one
//     transaction at a time). A fn that holds a transaction open while it
//     acquires a second connection reopens hold-and-wait. Transaction
//     callbacks use only the supplied Tx.
//  2. No nesting. A fn never takes another pglock lock. This is ENFORCED: fn
//     runs on a context marked by this package, and either helper refuses a
//     marked context with ErrNestedLock before it takes a slot or a
//     connection.
//
// Goroutines detached from a session fn (for example the server's
// pumpMergeCandidateQueueDetached) are ordinary NON-lock load bounded by their
// own contexts; they are NOT fn's one extra connection. Such work must start
// from Detach(ctx), which drops fn's cancellation and clears the nesting
// marker, so a lock it legitimately takes later is not refused as nested.
//
// # Session acquisition
//
// Each attempt takes a budget slot, then a pooled connection, then TRIES the
// lock (pg_try_advisory_lock). A held lock releases both the slot and the
// connection and the call re-tries every Poll, so a waiter holds nothing
// between tries; the wait is bounded only by the caller's ctx, and a canceled
// ctx returns its error with fn never run. A ctx that ends mid-query returns
// its error even when pgx reports the interrupted write as a net timeout
// (both are wrapped).
//
// # Session fn deadline, unlock, lapse
//
// fn runs on a context bounded by Options.FnTimeout (required, and applied
// even when the caller's ctx has no deadline). The bound is cooperative: it
// reaches fn only through the ctx fn is handed, and WithSessionLock never
// abandons a running fn, because releasing the lock under it would break the
// exclusion. The unlock is deferred, so a panic in fn still unlocks, releases
// the connection and the slot, then propagates. The unlock runs on a context
// that ignores the caller's cancellation (bounded by UnlockTimeout). When it
// errors or finds no lock held, the connection is CLOSED before release, so a
// lock-holding session never returns to the pool, and if fn returned nil the
// call returns an error wrapping ErrLockLapsed (the session died mid-fn, so
// the exclusion may have lapsed). fn's own error always wins.
package pglock

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"runtime"
	"sync"
	"time"
	"weak"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	// ReservedConns is the number of pool connections the holder budget
	// leaves to non-lock work when every holder slot is taken.
	ReservedConns = 2
	// MinPoolConns is the smallest pool a holder may run on: the reserve
	// plus one lock connection and one fn connection.
	MinPoolConns = ReservedConns + 2
	// Poll is the session retry interval and the base transaction retry delay.
	Poll = 25 * time.Millisecond
	// UnlockTimeout bounds session unlock or transaction cleanup.
	UnlockTimeout = 5 * time.Second
)

var (
	// ErrLockLapsed is a call whose fn RAN and returned nil, but whose lock
	// could not be confirmed held through its release (the lock session
	// failed, or the unlock found no lock), so another holder may have
	// overlapped fn. fn's writes stand; the caller decides.
	ErrLockLapsed = errors.New("pglock: advisory lock lapsed")
	// ErrInvalidOptions is a call refused before any slot or connection is
	// taken: a nil pool, non-positive FnTimeout or nil transaction callback.
	ErrInvalidOptions = errors.New("pglock: invalid lock options")
	// ErrBudgetMismatch is a nil budget, or one BudgetFor built for another
	// pool. fn never ran.
	ErrBudgetMismatch = errors.New("pglock: budget does not belong to the pool")
	// ErrPoolTooSmall is a pool with fewer than MinPoolConns connections.
	// fn never ran.
	ErrPoolTooSmall = errors.New("pglock: pool too small for a lock holder")
	// ErrNestedLock is a lock requested on a context marked as inside
	// another pglock fn (invariant 2). fn never ran.
	ErrNestedLock = errors.New("pglock: nested lock refused")
)

// Budget is one pool's holder budget: at most HolderLimit concurrent lock
// holders across every helper built on that pool. It keeps no strong
// reference to the pool, so the registry never keeps a closed pool alive.
type Budget struct {
	pool     weak.Pointer[pgxpool.Pool]
	maxConns int
	slots    chan struct{}
}

// HolderLimit is max(1, (MaxConns - ReservedConns) / 2); 1 for a nil pool.
func HolderLimit(pool *pgxpool.Pool) int {
	if pool == nil {
		return 1
	}
	return holderLimit(int(pool.Config().MaxConns))
}

func holderLimit(maxConns int) int {
	return max(1, (maxConns-ReservedConns)/2)
}

var (
	registryMu sync.Mutex
	registry   = map[weak.Pointer[pgxpool.Pool]]*Budget{}
)

// BudgetFor returns the ONE budget every caller on pool shares. The entry is
// dropped once the pool is garbage collected. A nil pool gets a fresh,
// unregistered 1-slot budget (WithSessionLock refuses a nil pool anyway).
func BudgetFor(pool *pgxpool.Pool) *Budget {
	if pool == nil {
		return &Budget{slots: make(chan struct{}, 1)}
	}
	key := weak.Make(pool)
	registryMu.Lock()
	defer registryMu.Unlock()
	if b, ok := registry[key]; ok {
		return b
	}
	n := int(pool.Config().MaxConns)
	b := &Budget{pool: key, maxConns: n, slots: make(chan struct{}, holderLimit(n))}
	registry[key] = b
	// The cleanup arg is the weak key, never the pool, so it cannot keep the
	// pool reachable.
	runtime.AddCleanup(pool, forget, key)
	return b
}

// forget drops a collected pool's budget.
func forget(key weak.Pointer[pgxpool.Pool]) {
	registryMu.Lock()
	defer registryMu.Unlock()
	delete(registry, key)
}

// Options configures one lock helper.
type Options struct {
	// Name prefixes every error and names the lock in an ErrNestedLock.
	Name string
	// FnTimeout bounds the session fn or the combined transaction callbacks.
	// Required (> 0).
	FnTimeout time.Duration
	// JitterTxPoll adds a fresh uniform [0, Poll) delay to Poll after each
	// clean busy transaction. WithSessionLock ignores it.
	JitterTxPoll bool
}

// heldKey is the context key marking a context as inside a pglock fn.
type heldKey struct{}

// held is the marker value; a nil *held (set by Detach) clears it.
type held struct{ name string }

func heldBy(ctx context.Context) *held {
	h, _ := ctx.Value(heldKey{}).(*held)
	return h
}

// InLock reports whether ctx is (derived from) a context a pglock fn was
// handed and not since passed through Detach.
func InLock(ctx context.Context) bool { return heldBy(ctx) != nil }

// Detach returns a context for work spawned from a session fn that outlives or runs
// beside it: fn's cancellation and deadline are dropped (context values are
// kept) and the nesting marker is cleared. The caller must bound the detached
// work with its own deadline; it is ordinary non-lock load, not fn's extra
// connection.
func Detach(ctx context.Context) context.Context {
	return context.WithValue(context.WithoutCancel(ctx), heldKey{}, (*held)(nil))
}

// WithSessionLock runs fn while holding the session-level advisory lock on
// key, under budget b (which must be BudgetFor(pool)). See the package doc
// for the acquisition, deadline, unlock and lapse contract.
func WithSessionLock(ctx context.Context, pool *pgxpool.Pool, b *Budget, key int64, opts Options, fn func(context.Context) error) error {
	if err := validate(ctx, pool, b, opts); err != nil {
		return err
	}
	for {
		ran, err := attempt(ctx, pool, b, key, opts, fn)
		if ran || err != nil {
			return err
		}
		t := time.NewTimer(Poll)
		select {
		case <-ctx.Done():
			t.Stop()
			return fmt.Errorf("%s: %w", opts.Name, ctx.Err())
		case <-t.C:
		}
	}
}

func validate(ctx context.Context, pool *pgxpool.Pool, b *Budget, opts Options) error {
	if outer := heldBy(ctx); outer != nil {
		return fmt.Errorf("%w: %s requested inside %s's fn (a lock fn must not take another pglock lock)",
			ErrNestedLock, opts.Name, outer.name)
	}
	if pool == nil {
		return fmt.Errorf("%w: %s: nil pool", ErrInvalidOptions, opts.Name)
	}
	if opts.FnTimeout <= 0 {
		return fmt.Errorf("%w: %s: FnTimeout %s must be positive", ErrInvalidOptions, opts.Name, opts.FnTimeout)
	}
	if b == nil || b.pool != weak.Make(pool) {
		return fmt.Errorf("%w: %s", ErrBudgetMismatch, opts.Name)
	}
	if b.maxConns < MinPoolConns {
		return fmt.Errorf("%w: %s: pool MaxConns=%d, need at least %d (%d reserved for non-lock work + one lock connection + one fn connection)",
			ErrPoolTooSmall, opts.Name, b.maxConns, MinPoolConns, ReservedConns)
	}
	return nil
}

// attempt is one try: ran reports fn ran. The slot and the connection are
// released before it returns, panic or not.
func attempt(ctx context.Context, pool *pgxpool.Pool, b *Budget, key int64, opts Options, fn func(context.Context) error) (bool, error) {
	select {
	case b.slots <- struct{}{}:
	case <-ctx.Done():
		return false, fmt.Errorf("%s: %w", opts.Name, ctx.Err())
	}
	defer func() { <-b.slots }()
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return false, fmt.Errorf("%s: acquire connection: %w", opts.Name, err)
	}
	defer conn.Release()
	var got bool
	if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, key).Scan(&got); err != nil {
		// The lock may have been granted before the error: never return a
		// possibly lock-holding session to the pool.
		_ = conn.Conn().Close(context.Background())
		return false, fmt.Errorf("%s: %w", opts.Name, ctxTimeoutErr(ctx, err))
	}
	if !got {
		return false, nil
	}
	return true, runLocked(ctx, conn, key, opts, fn)
}

// ctxTimeoutErr returns err, or, when ctx has ended and err is a net timeout
// that does not already carry ctx's error, an error wrapping BOTH ctx.Err()
// and err. pgconn reports a deadline that interrupts a read as the ctx error,
// but one that interrupts a write (its context watcher sets the net.Conn
// deadline) as "write failed: ... i/o timeout" (#5159), which
// errors.Is(err, context.DeadlineExceeded) would miss. Both stay reachable
// through errors.Is and errors.As. The guard keys on net.Error, and
// context.DeadlineExceeded is itself one, so an error carrying a DeadlineExceeded
// from a different ctx would also be relabelled with a canceled ctx's error;
// callers use the same context for the operation and this check.
func ctxTimeoutErr(ctx context.Context, err error) error {
	cerr := ctx.Err()
	var nerr net.Error
	if cerr == nil || errors.Is(err, cerr) || !errors.As(err, &nerr) || !nerr.Timeout() {
		return err
	}
	return fmt.Errorf("%w (%w)", cerr, err)
}

// runLocked runs fn on its bounded, marked context and unlocks in a defer, so
// a panic still unlocks. err is named so endLock can report a lapse.
func runLocked(ctx context.Context, conn *pgxpool.Conn, key int64, opts Options, fn func(context.Context) error) (err error) {
	fnCtx, cancel := context.WithTimeout(ctx, opts.FnTimeout)
	defer cancel()
	defer endLock(ctx, conn, key, opts.Name, &err)
	return fn(context.WithValue(fnCtx, heldKey{}, &held{name: opts.Name}))
}

// endLock releases the lock on a context that ignores the caller's
// cancellation. A failed or empty unlock closes the connection and, when fn
// returned nil, turns the result into ErrLockLapsed.
func endLock(ctx context.Context, conn *pgxpool.Conn, key int64, name string, err *error) {
	uctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), UnlockTimeout)
	defer cancel()
	var unlocked bool
	uerr := conn.QueryRow(uctx, `SELECT pg_advisory_unlock($1)`, key).Scan(&unlocked)
	if uerr == nil && unlocked {
		return
	}
	_ = conn.Conn().Close(context.Background())
	if *err != nil {
		return
	}
	if uerr == nil {
		uerr = errors.New("the unlock found no lock held")
	}
	*err = fmt.Errorf("%w: %s: %v", ErrLockLapsed, name, uerr)
}

// WithTxAttempt runs a lock-only try and at most one effect on the same
// READ COMMITTED transaction under BudgetFor(pool). Only (false, nil) from
// try followed by clean rollback retries. A commit error may mean the
// effect committed. Never infer that replay is safe from the error.
//
// Trusted internal callbacks must use only the supplied context and Tx,
// sequentially. Choose and order transaction locks in try. No session locks,
// nested transactions, commit, rollback, extra checkout, detached work or
// external calls. The 10s overall, 3s attempt and shorter FnTimeout bounds
// are cooperative. See README.md for the ownership and cleanup contract.
func WithTxAttempt(ctx context.Context, pool *pgxpool.Pool, b *Budget, opts Options,
	try func(context.Context, pgx.Tx) (bool, error), effect func(context.Context, pgx.Tx) error,
) error {
	return withTxAttempt(ctx, pool, b, opts, try, effect, defaultTxOps())
}

// Per-call dependencies let tests wrap a real checkout and transaction
// without installing hooks on a pool, its shared budget or Options.
type txConn interface {
	BeginTx(context.Context, pgx.TxOptions) (pgx.Tx, error)
	Conn() *pgx.Conn
	Release()
}

type txOps struct {
	acquire func(context.Context, *pgxpool.Pool) (txConn, error)
	draw    func() time.Duration
	wait    func(context.Context, time.Duration) error
	close   func(*pgx.Conn, context.Context) error
}

func defaultTxOps() txOps {
	return txOps{
		acquire: func(ctx context.Context, pool *pgxpool.Pool) (txConn, error) {
			return pool.Acquire(ctx)
		},
		draw: func() time.Duration { return time.Duration(rand.Int64N(int64(Poll))) },
		wait: func(ctx context.Context, d time.Duration) error {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(d):
				return nil
			}
		},
		close: (*pgx.Conn).Close,
	}
}

func withTxAttempt(ctx context.Context, pool *pgxpool.Pool, b *Budget, opts Options,
	try func(context.Context, pgx.Tx) (bool, error), effect func(context.Context, pgx.Tx) error, ops txOps,
) error {
	if err := validate(ctx, pool, b, opts); err != nil {
		return err
	}
	if try == nil || effect == nil {
		return fmt.Errorf("%w: %s: try and effect are required", ErrInvalidOptions, opts.Name)
	}
	overall, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	for {
		busy, err := attemptTx(overall, pool, b, opts, try, effect, ops)
		if err != nil {
			return fmt.Errorf("%s: %w", opts.Name, err)
		}
		if !busy {
			return nil
		}
		delay := Poll
		if opts.JitterTxPoll {
			delay += ops.draw()
		}
		if err := ops.wait(overall, delay); err != nil {
			return fmt.Errorf("%s: wait: %w", opts.Name, err)
		}
	}
}

// All defers run before a busy result can start a wait. In particular a
// rollback error turns even a clean miss into a terminal failure.
func attemptTx(overall context.Context, pool *pgxpool.Pool, b *Budget, opts Options,
	try func(context.Context, pgx.Tx) (bool, error), effect func(context.Context, pgx.Tx) error, ops txOps,
) (busy bool, err error) {
	ctx, cancel := context.WithTimeout(overall, 3*time.Second)
	defer cancel()
	select {
	case b.slots <- struct{}{}:
	case <-ctx.Done():
		return false, fmt.Errorf("slot: %w", ctx.Err())
	}
	defer func() { <-b.slots }()
	conn, err := ops.acquire(ctx, pool)
	if err != nil {
		return false, fmt.Errorf("acquire connection: %w", ctxTimeoutErr(ctx, err))
	}
	defer conn.Release()
	tx, err := conn.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return false, fmt.Errorf("begin: %w", ctxTimeoutErr(ctx, err))
	}
	var committing, committed bool
	defer func() {
		if committed {
			return
		}
		cleanup, stop := context.WithTimeout(context.WithoutCancel(ctx), UnlockTimeout)
		defer stop()
		rb := tx.Rollback(cleanup)
		// pgx closes the Tx even on a failed commit. A missing reply
		// leaves the outcome unknown regardless of the rollback result.
		if rb != nil && (!committing || rb != pgx.ErrTxClosed) {
			err = errors.Join(err, fmt.Errorf("rollback: %w", rb))
		}
		if committing || rb != nil {
			if cerr := ops.close(conn.Conn(), cleanup); cerr != nil {
				err = errors.Join(err, fmt.Errorf("discard: %w", cerr))
			}
		}
	}()

	if _, err := tx.Exec(ctx, "SET LOCAL lock_timeout = '500ms'; SET LOCAL statement_timeout = '2s'"); err != nil {
		return false, fmt.Errorf("setup: %w", ctxTimeoutErr(ctx, err))
	}
	work, stop := context.WithTimeout(context.WithValue(ctx, heldKey{}, &held{name: opts.Name}), opts.FnTimeout)
	defer stop()
	if err := work.Err(); err != nil {
		return false, fmt.Errorf("before try: %w", err)
	}
	ready, err := try(work, tx)
	if err != nil {
		return false, fmt.Errorf("try: %w", ctxTimeoutErr(work, err))
	}
	if err := work.Err(); err != nil {
		return false, fmt.Errorf("after try: %w", err)
	}
	if !ready {
		return true, nil
	}
	if err := effect(work, tx); err != nil {
		return false, fmt.Errorf("effect: %w", ctxTimeoutErr(work, err))
	}
	if err := work.Err(); err != nil {
		return false, fmt.Errorf("before commit: %w", err)
	}
	committing = true
	if err := tx.Commit(work); err != nil {
		return false, fmt.Errorf("commit: %w", ctxTimeoutErr(work, err))
	}
	committed = true
	return false, nil
}
