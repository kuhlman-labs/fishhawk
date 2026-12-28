package pglock

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	"weak"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
)

// newPool builds a pool of maxConns connections on url and closes it at test
// end. A test whose RED run could strand a holder registers its caller-ctx
// cancel AFTER this, so the cancel runs first and pool.Close cannot hang.
func newPool(t *testing.T, url string, maxConns int32) *pgxpool.Pool {
	t.Helper()
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		t.Fatalf("parse url: %v", err)
	}
	cfg.MaxConns = maxConns
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatalf("pool: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// callerCtx is a deadline-free caller context canceled at test end (after
// every earlier cleanup is registered, so it unwinds first).
func callerCtx(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	return ctx
}

// waitRelease parks a holder until release closes or its fn ctx ends, so a
// RED run's cleanup (which cancels the caller ctx) unwinds it.
func waitRelease(fctx context.Context, release <-chan struct{}) {
	select {
	case <-release:
	case <-fctx.Done():
	}
}

func opts(name string) Options { return Options{Name: name, FnTimeout: timescale.D(30 * time.Second)} }

func TestHolderLimit(t *testing.T) {
	if got := HolderLimit(nil); got != 1 {
		t.Errorf("HolderLimit(nil) = %d, want 1", got)
	}
	for _, tc := range []struct{ maxConns, want int }{
		{1, 1}, {2, 1}, {3, 1}, {4, 1}, {5, 1}, {6, 2}, {10, 4}, {12, 5},
	} {
		if got := holderLimit(tc.maxConns); got != tc.want {
			t.Errorf("holderLimit(MaxConns=%d) = %d, want %d (ReservedConns=%d)", tc.maxConns, got, tc.want, ReservedConns)
		}
	}
	url := pgtest.NewURL(t)
	if got := HolderLimit(newPool(t, url, 10)); got != 4 {
		t.Errorf("HolderLimit(10-connection pool) = %d, want 4", got)
	}
	if ReservedConns < 2 || MinPoolConns != ReservedConns+2 {
		t.Errorf("ReservedConns=%d MinPoolConns=%d, want ReservedConns >= 2 and MinPoolConns = ReservedConns+2", ReservedConns, MinPoolConns)
	}
}

func TestBudgetFor_OneBudgetPerPool(t *testing.T) {
	url := pgtest.NewURL(t)
	p1, p2 := newPool(t, url, 10), newPool(t, url, 6)
	b1 := BudgetFor(p1)
	if BudgetFor(p1) != b1 {
		t.Fatal("BudgetFor(pool) returned two budgets for one pool")
	}
	b2 := BudgetFor(p2)
	if b2 == b1 {
		t.Fatal("two pools share one budget")
	}
	if cap(b1.slots) != HolderLimit(p1) || cap(b2.slots) != HolderLimit(p2) {
		t.Fatalf("budget caps = %d, %d, want HolderLimit = %d, %d", cap(b1.slots), cap(b2.slots), HolderLimit(p1), HolderLimit(p2))
	}
	if nb := BudgetFor(nil); nb == nil || cap(nb.slots) != 1 || BudgetFor(nil) == nb {
		t.Fatal("BudgetFor(nil) must be a fresh, unregistered 1-slot budget")
	}
}

func TestBudgetFor_ForgetDropsEntry(t *testing.T) {
	pool := newPool(t, pgtest.NewURL(t), 6)
	b1 := BudgetFor(pool)
	key := weak.Make(pool)
	forget(key)
	registryMu.Lock()
	_, ok := registry[key]
	registryMu.Unlock()
	if ok {
		t.Fatal("forget left the pool's registry entry")
	}
	if BudgetFor(pool) == b1 {
		t.Fatal("BudgetFor after forget returned the forgotten budget")
	}
}

func TestWithSessionLock_RefusesInvalidCalls(t *testing.T) {
	url := pgtest.NewURL(t)
	pool := newPool(t, url, 6)
	other := newPool(t, url, 6)
	small := newPool(t, url, MinPoolConns-1)
	for _, tc := range []struct {
		name string
		pool *pgxpool.Pool
		b    *Budget
		opts Options
		want error
	}{
		{"nil pool", nil, BudgetFor(nil), opts("nil pool"), ErrInvalidOptions},
		{"zero FnTimeout", pool, BudgetFor(pool), Options{Name: "zero"}, ErrInvalidOptions},
		{"negative FnTimeout", pool, BudgetFor(pool), Options{Name: "neg", FnTimeout: -time.Second}, ErrInvalidOptions},
		{"nil budget", pool, nil, opts("nil budget"), ErrBudgetMismatch},
		{"foreign budget", pool, BudgetFor(other), opts("foreign"), ErrBudgetMismatch},
		{"pool too small", small, BudgetFor(small), opts("small"), ErrPoolTooSmall},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ran := false
			err := WithSessionLock(callerCtx(t), tc.pool, tc.b, 1, tc.opts, func(context.Context) error { ran = true; return nil })
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			if ran {
				t.Fatal("fn ran on a refused call")
			}
		})
	}
}

func TestWithSessionLock_SerializesOneKey(t *testing.T) {
	pool := newPool(t, pgtest.NewURL(t), 6)
	ctx := callerCtx(t)
	b := BudgetFor(pool)
	held, release := make(chan struct{}), make(chan struct{})
	aDone := make(chan error, 1)
	go func() {
		aDone <- WithSessionLock(ctx, pool, b, 7, opts("A"), func(fctx context.Context) error {
			close(held)
			waitRelease(fctx, release)
			return nil
		})
	}()
	<-held
	var bRan atomic.Bool
	bDone := make(chan error, 1)
	go func() {
		bDone <- WithSessionLock(ctx, pool, b, 7, opts("B"), func(context.Context) error { bRan.Store(true); return nil })
	}()
	time.Sleep(timescale.D(200 * time.Millisecond))
	if bRan.Load() {
		t.Fatal("B ran while A held the key")
	}
	close(release)
	if err := <-aDone; err != nil {
		t.Fatalf("A: %v", err)
	}
	if err := <-bDone; err != nil || !bRan.Load() {
		t.Fatalf("B = %v ran=%v, want it to run once A released", err, bRan.Load())
	}
}

func TestWithSessionLock_DistinctKeysDoNotBlock(t *testing.T) {
	pool := newPool(t, pgtest.NewURL(t), 6)
	ctx := callerCtx(t)
	b := BudgetFor(pool)
	held, release := make(chan struct{}), make(chan struct{})
	aDone := make(chan error, 1)
	go func() {
		aDone <- WithSessionLock(ctx, pool, b, 11, opts("A"), func(fctx context.Context) error {
			close(held)
			waitRelease(fctx, release)
			return nil
		})
	}()
	<-held
	bctx, cancel := context.WithTimeout(ctx, timescale.D(2*time.Second))
	defer cancel()
	ran := false
	err := WithSessionLock(bctx, pool, b, 12, opts("B"), func(context.Context) error { ran = true; return nil })
	close(release)
	if err != nil || !ran {
		t.Fatalf("distinct key while A held = %v ran=%v, want it to run", err, ran)
	}
	if err := <-aDone; err != nil {
		t.Fatalf("A: %v", err)
	}
}

// TestWithSessionLock_WaiterHoldsNoSlot: on a 6-connection pool (budget 2) A
// holds key k and B waits on k; C on a distinct key must still enter fn,
// because a waiter releases its slot between tries. Counterfactual: a
// blocking pg_advisory_lock keeps B's slot, so C never gets one, RED.
func TestWithSessionLock_WaiterHoldsNoSlot(t *testing.T) {
	pool := newPool(t, pgtest.NewURL(t), 6)
	ctx := callerCtx(t)
	b := BudgetFor(pool)
	if cap(b.slots) != 2 {
		t.Fatalf("budget = %d, want 2 on a 6-connection pool", cap(b.slots))
	}
	held, release := make(chan struct{}), make(chan struct{})
	aDone := make(chan error, 1)
	go func() {
		aDone <- WithSessionLock(ctx, pool, b, 21, opts("A"), func(fctx context.Context) error {
			close(held)
			waitRelease(fctx, release)
			return nil
		})
	}()
	<-held
	var bRan atomic.Bool
	bDone := make(chan error, 1)
	go func() {
		bDone <- WithSessionLock(ctx, pool, b, 21, opts("B"), func(context.Context) error { bRan.Store(true); return nil })
	}()
	time.Sleep(timescale.D(100 * time.Millisecond)) // B is waiting on k
	cDone := make(chan error, 1)
	go func() {
		cDone <- WithSessionLock(ctx, pool, b, 22, opts("C"), func(context.Context) error { return nil })
	}()
	select {
	case err := <-cDone:
		if err != nil {
			t.Fatalf("C: %v", err)
		}
	case <-time.After(timescale.D(2 * time.Second)):
		t.Fatal("C on a distinct key never entered fn while B waited on a held key: the waiter keeps its budget slot")
	}
	if bRan.Load() {
		t.Fatal("B ran while A held the key")
	}
	close(release)
	if err := <-aDone; err != nil {
		t.Fatalf("A: %v", err)
	}
	if err := <-bDone; err != nil || !bRan.Load() {
		t.Fatalf("B = %v ran=%v", err, bRan.Load())
	}
}

// TestWithSessionLock_CanceledWaitNeverRunsFn: the waiter's deadline may fire
// while the try-lock query is mid-WRITE, which pgx reports as "write failed:
// ... i/o timeout" rather than the ctx error (#5159); ctxTimeoutErr keeps the
// strict DeadlineExceeded assertion valid, and it is NOT relaxed.
func TestWithSessionLock_CanceledWaitNeverRunsFn(t *testing.T) {
	pool := newPool(t, pgtest.NewURL(t), 6)
	ctx := callerCtx(t)
	b := BudgetFor(pool)
	held, release := make(chan struct{}), make(chan struct{})
	aDone := make(chan error, 1)
	go func() {
		aDone <- WithSessionLock(ctx, pool, b, 31, opts("A"), func(fctx context.Context) error {
			close(held)
			waitRelease(fctx, release)
			return nil
		})
	}()
	<-held
	wctx, cancel := context.WithTimeout(ctx, timescale.D(100*time.Millisecond))
	defer cancel()
	ran := false
	err := WithSessionLock(wctx, pool, b, 31, opts("waiter"), func(context.Context) error { ran = true; return nil })
	close(release)
	if !errors.Is(err, context.DeadlineExceeded) || ran {
		t.Fatalf("waiter past its deadline = %v ran=%v, want DeadlineExceeded and fn not run", err, ran)
	}
	if err := <-aDone; err != nil {
		t.Fatalf("A: %v", err)
	}
	canceled, cancelNow := context.WithCancel(ctx)
	cancelNow()
	if err := WithSessionLock(canceled, pool, b, 31, opts("canceled"), func(context.Context) error { ran = true; return nil }); !errors.Is(err, context.Canceled) || ran {
		t.Fatalf("canceled ctx = %v ran=%v, want context.Canceled and fn not run", err, ran)
	}
}

// TestWithSessionLock_BoundsFnWithDeadline: a caller ctx with NO deadline;
// fn blocks on its ctx, so only FnTimeout ends it. Counterfactual: fn on a
// plain WithCancel of the caller ctx never returns, RED.
func TestWithSessionLock_BoundsFnWithDeadline(t *testing.T) {
	pool := newPool(t, pgtest.NewURL(t), 6)
	ctx := callerCtx(t)
	b := BudgetFor(pool)
	done := make(chan error, 1)
	var hasDeadline bool
	go func() {
		done <- WithSessionLock(ctx, pool, b, 41, Options{Name: "bounded", FnTimeout: timescale.D(200 * time.Millisecond)},
			func(fctx context.Context) error {
				_, hasDeadline = fctx.Deadline()
				<-fctx.Done()
				return fctx.Err()
			})
	}()
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("fn past FnTimeout = %v, want DeadlineExceeded", err)
		}
	case <-time.After(timescale.D(5 * time.Second)):
		t.Fatal("fn ran past FnTimeout under a deadline-free caller ctx")
	}
	if !hasDeadline {
		t.Fatal("fn's ctx carried no deadline")
	}
	nctx, cancel := context.WithTimeout(ctx, timescale.D(time.Second))
	defer cancel()
	ran := false
	if err := WithSessionLock(nctx, pool, b, 41, opts("next"), func(context.Context) error { ran = true; return nil }); err != nil || !ran {
		t.Fatalf("same-key holder after the bounded fn = %v ran=%v", err, ran)
	}
}

// TestWithSessionLock_PanicInFnReleasesLock: a panic propagates after the
// unlock, the connection release and the slot release. The probe is a
// SEPARATE non-pooled session: advisory locks are re-entrant per session, so
// a pooled probe could reuse a leaked one. Counterfactual: an inline (not
// deferred) unlock leaks the lock, RED.
func TestWithSessionLock_PanicInFnReleasesLock(t *testing.T) {
	url := pgtest.NewURL(t)
	pool := newPool(t, url, 6)
	b := BudgetFor(pool)
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("fn's panic did not propagate")
			}
		}()
		_ = WithSessionLock(callerCtx(t), pool, b, 51, opts("panics"), func(context.Context) error { panic("boom") })
	}()
	probe, err := pgx.Connect(context.Background(), url)
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	defer func() { _ = probe.Close(context.Background()) }()
	var took bool
	if err := probe.QueryRow(context.Background(), `SELECT pg_try_advisory_lock(51)`).Scan(&took); err != nil {
		t.Fatalf("probe lock: %v", err)
	}
	if !took {
		t.Fatal("a separate session cannot take the key after fn panicked: the lock leaked")
	}
	if _, err := probe.Exec(context.Background(), `SELECT pg_advisory_unlock(51)`); err != nil {
		t.Fatalf("probe unlock: %v", err)
	}
	if n := len(b.slots); n != 0 {
		t.Fatalf("budget slots in use after the panic = %d, want 0", n)
	}
}

// lockSessionPID is the backend pid holding the session advisory lock key.
func lockSessionPID(ctx context.Context, pool *pgxpool.Pool, key int64) (int32, error) {
	k := uint64(key)
	var pid int32
	err := pool.QueryRow(ctx, `SELECT pid FROM pg_locks WHERE locktype = 'advisory'
  AND classid = $1::bigint::oid AND objid = $2::bigint::oid AND objsubid = 1 AND granted`,
		int64(k>>32), int64(k&0xffffffff)).Scan(&pid)
	return pid, err
}

// killLockSession terminates the session holding key and waits for it to exit.
func killLockSession(ctx context.Context, pool *pgxpool.Pool, key int64) error {
	pid, err := lockSessionPID(ctx, pool, key)
	if err != nil {
		return fmt.Errorf("find the lock session: %w", err)
	}
	if _, err := pool.Exec(ctx, `SELECT pg_terminate_backend($1)`, pid); err != nil {
		return fmt.Errorf("terminate the lock session: %w", err)
	}
	deadline := time.Now().Add(timescale.D(5 * time.Second))
	for time.Now().Before(deadline) {
		var alive bool
		if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE pid = $1)`, pid).Scan(&alive); err != nil {
			return err
		}
		if !alive {
			return nil
		}
		time.Sleep(10 * time.Millisecond)
	}
	return errors.New("the lock session never exited")
}

// TestWithSessionLock_LapsedSessionSurfaces: the lock session dies mid-fn. A
// nil fn becomes ErrLockLapsed; an fn error is returned as is; the key is
// free afterwards. Counterfactual: ignoring the unlock result returns nil, RED.
func TestWithSessionLock_LapsedSessionSurfaces(t *testing.T) {
	pool := newPool(t, pgtest.NewURL(t), 6)
	ctx := callerCtx(t)
	b := BudgetFor(pool)
	err := WithSessionLock(ctx, pool, b, 61, opts("lapses"), func(fctx context.Context) error {
		return killLockSession(Detach(fctx), pool, 61)
	})
	if !errors.Is(err, ErrLockLapsed) {
		t.Fatalf("nil fn after its session died = %v, want ErrLockLapsed", err)
	}
	errFn := errors.New("fn failed")
	err = WithSessionLock(ctx, pool, b, 61, opts("lapses with error"), func(fctx context.Context) error {
		if kerr := killLockSession(Detach(fctx), pool, 61); kerr != nil {
			return kerr
		}
		return errFn
	})
	if !errors.Is(err, errFn) || errors.Is(err, ErrLockLapsed) {
		t.Fatalf("fn error after its session died = %v, want fn's error as is", err)
	}
	nctx, cancel := context.WithTimeout(ctx, timescale.D(time.Second))
	defer cancel()
	ran := false
	if err := WithSessionLock(nctx, pool, b, 61, opts("next"), func(context.Context) error { ran = true; return nil }); err != nil || !ran {
		t.Fatalf("next holder = %v ran=%v, want the key free", err, ran)
	}
}

// TestWithSessionLock_ReservesHeadroom (lock-headroom-reserved): on a
// MinPoolConns pool, saturate every holder slot with fns that each hold one
// extra connection, then a plain non-lock query must still complete within a
// bound. Counterfactual: ReservedConns = 0 lets the holders take every
// connection, so the query times out, RED.
func TestWithSessionLock_ReservesHeadroom(t *testing.T) {
	pool := newPool(t, pgtest.NewURL(t), MinPoolConns)
	ctx := callerCtx(t)
	b := BudgetFor(pool)
	limit := HolderLimit(pool)
	release := make(chan struct{})
	var acquired atomic.Int32
	done := make(chan error, limit+2)
	for i := 0; i < limit+2; i++ {
		key := int64(71 + i)
		go func() {
			done <- WithSessionLock(ctx, pool, b, key, opts("saturating"), func(fctx context.Context) error {
				c, err := pool.Acquire(fctx)
				if err != nil {
					return err
				}
				defer c.Release()
				acquired.Add(1)
				select {
				case <-release:
				case <-fctx.Done():
				}
				return nil
			})
		}()
	}
	deadline := time.Now().Add(timescale.D(5 * time.Second))
	for int(acquired.Load()) < limit && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := int(acquired.Load()); got != limit {
		close(release)
		t.Fatalf("holders inside with their extra connection = %d, want HolderLimit = %d", got, limit)
	}
	qctx, cancel := context.WithTimeout(ctx, timescale.D(time.Second))
	defer cancel()
	var one int
	qerr := pool.QueryRow(qctx, `SELECT 1`).Scan(&one)
	close(release)
	if qerr != nil {
		t.Fatalf("plain non-lock query while every holder slot is taken = %v, want it to complete (ReservedConns=%d headroom)", qerr, ReservedConns)
	}
	for i := 0; i < limit+2; i++ {
		if err := <-done; err != nil {
			t.Fatalf("holder: %v", err)
		}
	}
}

// TestWithSessionLock_RefusesNestedLock (nested-lock-refused): a lock taken
// on fn's ctx, or any ctx derived from it, is refused with ErrNestedLock and
// never runs. Counterfactual: without the marker check the nested call waits
// on the 1-slot budget the outer fn holds until fn's deadline, RED.
func TestWithSessionLock_RefusesNestedLock(t *testing.T) {
	pool := newPool(t, pgtest.NewURL(t), MinPoolConns) // budget 1
	b := BudgetFor(pool)
	ctx := callerCtx(t)
	if InLock(ctx) {
		t.Fatal("a caller ctx reports InLock")
	}
	var nestedErr, derivedErr error
	nestedRan := false
	err := WithSessionLock(ctx, pool, b, 81, Options{Name: "outer", FnTimeout: timescale.D(2 * time.Second)}, func(fctx context.Context) error {
		if !InLock(fctx) {
			return errors.New("fn's ctx is not marked")
		}
		nestedErr = WithSessionLock(fctx, pool, b, 82, opts("inner"), func(context.Context) error { nestedRan = true; return nil })
		derived, cancel := context.WithTimeout(fctx, timescale.D(time.Second))
		defer cancel()
		derivedErr = WithSessionLock(derived, pool, b, 82, opts("inner derived"), func(context.Context) error { nestedRan = true; return nil })
		return nil
	})
	if err != nil {
		t.Fatalf("outer: %v", err)
	}
	if !errors.Is(nestedErr, ErrNestedLock) || !errors.Is(derivedErr, ErrNestedLock) || nestedRan {
		t.Fatalf("nested = %v, derived = %v, ran=%v; want ErrNestedLock twice and fn never run", nestedErr, derivedErr, nestedRan)
	}
}

// TestDetach_ChildCanAcquire: work detached from fn (pglock.Detach) is not
// refused as nested, outlives fn's cancellation, and keeps ctx values.
func TestDetach_ChildCanAcquire(t *testing.T) {
	pool := newPool(t, pgtest.NewURL(t), MinPoolConns)
	b := BudgetFor(pool)
	type valKey struct{}
	ctx := context.WithValue(callerCtx(t), valKey{}, "kept")
	var captured context.Context
	if err := WithSessionLock(ctx, pool, b, 91, opts("parent"), func(fctx context.Context) error {
		captured = fctx
		return nil
	}); err != nil {
		t.Fatalf("parent: %v", err)
	}
	if captured.Err() == nil {
		t.Fatal("fn's ctx is still live after the call returned")
	}
	child := Detach(captured)
	if InLock(child) || child.Err() != nil || child.Value(valKey{}) != "kept" {
		t.Fatalf("Detach: InLock=%v Err=%v value=%v, want unmarked, live, values kept", InLock(child), child.Err(), child.Value(valKey{}))
	}
	cctx, cancel := context.WithTimeout(child, timescale.D(time.Second))
	defer cancel()
	ran := false
	if err := WithSessionLock(cctx, pool, b, 92, opts("detached child"), func(context.Context) error { ran = true; return nil }); err != nil || !ran {
		t.Fatalf("detached child = %v ran=%v, want it to acquire", err, ran)
	}
}

// TestCtxTimeoutErr: one case per branch of ctxTimeoutErr's guard plus the
// wrap. Hermetic (no database).
func TestCtxTimeoutErr(t *testing.T) {
	writeTimeout := fmt.Errorf("write failed: %w", &net.OpError{Op: "write", Net: "tcp", Err: os.ErrDeadlineExceeded})
	expired, cancelExpired := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancelExpired()
	canceled, cancelNow := context.WithCancel(context.Background())
	cancelNow()
	live, cancelLive := context.WithCancel(context.Background())
	defer cancelLive()
	reset := &net.OpError{Op: "write", Net: "tcp", Err: syscall.ECONNRESET}

	t.Run("expired deadline wraps DeadlineExceeded and keeps the timeout", func(t *testing.T) {
		got := ctxTimeoutErr(expired, writeTimeout)
		if !errors.Is(got, context.DeadlineExceeded) || !errors.Is(got, os.ErrDeadlineExceeded) {
			t.Fatalf("got %v, want it to wrap both context.DeadlineExceeded and os.ErrDeadlineExceeded", got)
		}
		// The concrete type: context.DeadlineExceeded is itself a net.Error
		// and is first in the chain, so a net.Error target would be satisfied
		// without the original.
		var oerr *net.OpError
		if !errors.As(got, &oerr) || !oerr.Timeout() {
			t.Fatalf("got %v, want the original *net.OpError timeout reachable through errors.As", got)
		}
	})
	t.Run("canceled ctx wraps Canceled and keeps the timeout", func(t *testing.T) {
		got := ctxTimeoutErr(canceled, writeTimeout)
		if !errors.Is(got, context.Canceled) || !errors.Is(got, os.ErrDeadlineExceeded) {
			t.Fatalf("got %v, want it to wrap both context.Canceled and os.ErrDeadlineExceeded", got)
		}
	})
	unchanged := []struct {
		name string
		ctx  context.Context
		in   error
	}{
		{"live ctx", live, writeTimeout},
		{"plain non-net error", expired, errors.New("boom")},
		{"net error that is not a timeout", expired, reset},
		{"error already wrapping the ctx error", expired, fmt.Errorf("x: %w", expired.Err())},
		{"timeout already carrying the ctx error", expired, fmt.Errorf("%w: %w", expired.Err(), writeTimeout)},
	}
	for _, tc := range unchanged {
		t.Run("unchanged/"+tc.name, func(t *testing.T) {
			if got := ctxTimeoutErr(tc.ctx, tc.in); got != tc.in {
				t.Fatalf("got %v, want the input returned unchanged (%v)", got, tc.in)
			}
		})
	}
	if !errors.As(reset, new(net.Error)) || reset.Timeout() {
		t.Fatal("fixture: ECONNRESET must be a net.Error that is not a timeout")
	}
}

// tripCtx is a context whose deadline the test fires by hand (trip), so the
// deadline lands at an exact point (the armed write) instead of at a wall-clock
// instant a stalled host could reach first. Err is context.DeadlineExceeded
// once tripped, as for a timer-driven deadline.
type tripCtx struct {
	context.Context
	done chan struct{}
	once sync.Once
}

func newTripCtx() *tripCtx {
	return &tripCtx{Context: context.Background(), done: make(chan struct{})}
}

func (c *tripCtx) Done() <-chan struct{} { return c.done }

func (c *tripCtx) Err() error {
	select {
	case <-c.done:
		return context.DeadlineExceeded
	default:
		return nil
	}
}

func (c *tripCtx) trip() { c.once.Do(func() { close(c.done) }) }

// deadlineWriteConn is a net.Conn whose Write, once armed, trips the armed
// ctx and fails the way a net.Conn write deadline does, once: it disarms
// first, so pgx's asynchronous close (which sends Terminate and drains until
// the server closes) is not stalled for its 15s bound. The deadline is
// injected by this wrapper at the write, never by a timer, so it is
// deterministic under -race and host load however long the call took to reach
// the write. fired holds the first byte of the failed write: the pgproto3
// message type, 'P' (Parse) for a Prepare flush, 'B' (Bind) for the flush of
// an already-prepared statement; 0 until the injection lands.
type deadlineWriteConn struct {
	net.Conn
	armed atomic.Pointer[tripCtx]
	fired atomic.Int32
}

func (c *deadlineWriteConn) Write(b []byte) (int, error) {
	ctx := c.armed.Load()
	if ctx == nil || len(b) == 0 {
		return c.Conn.Write(b)
	}
	c.armed.Store(nil)
	c.fired.Store(int32(b[0]))
	ctx.trip()
	return 0, &net.OpError{Op: "write", Net: "tcp", Source: c.LocalAddr(), Addr: c.RemoteAddr(), Err: os.ErrDeadlineExceeded}
}

// TestWithSessionLock_WriteTimeoutAtDeadline: the waiter's deadline fires
// while the try-lock statement is being WRITTEN (#5159). The
// pool's connections are wrapped so that write trips the waiter's ctx and
// fails with a net deadline error. One subtest per pgx write
// path: the first try-lock on a connection flushes Prepare, every later one
// (a polling waiter's second and subsequent attempts) flushes Bind/Execute of
// the cached statement. pgx v5.12 normalizes these errors to the context error
// before returning them, discarding the socket cause. TestCtxTimeoutErr pins
// normalization and cause preservation when the helper receives a raw timeout;
// this test pins deadline attribution and that fn never runs on either path.
func TestWithSessionLock_WriteTimeoutAtDeadline(t *testing.T) {
	for _, tc := range []struct {
		name      string
		warmLock  bool // run one successful try-lock first, caching the statement
		wantFirst byte
	}{
		{"prepare flush", false, 'P'},
		{"cached statement flush", true, 'B'},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := pgxpool.ParseConfig(pgtest.NewURL(t))
			if err != nil {
				t.Fatalf("parse url: %v", err)
			}
			cfg.MaxConns = MinPoolConns
			// No acquire-time ping write: the armed write must be the
			// try-lock's own flush.
			cfg.ShouldPing = func(context.Context, pgxpool.ShouldPingParams) bool { return false }
			// Force TLS off on this pool's own config, whatever an external
			// FISHHAWK_TEST_PG_URL says, so the DialFunc wrapper is always
			// the connection pgconn writes to.
			cfg.ConnConfig.TLSConfig = nil
			cfg.ConnConfig.Fallbacks = nil
			dial := cfg.ConnConfig.DialFunc
			cfg.ConnConfig.DialFunc = func(ctx context.Context, network, addr string) (net.Conn, error) {
				c, err := dial(ctx, network, addr)
				if err != nil {
					return nil, err
				}
				return &deadlineWriteConn{Conn: c}, nil
			}
			pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
			if err != nil {
				t.Fatalf("pool: %v", err)
			}
			t.Cleanup(pool.Close)
			ctx := callerCtx(t)
			b := BudgetFor(pool)

			if tc.warmLock {
				if err := WithSessionLock(ctx, pool, b, 33, opts("warm"), func(context.Context) error { return nil }); err != nil {
					t.Fatalf("warm try-lock: %v", err)
				}
			}
			// The pool has created exactly one connection and reuses it
			// (LIFO) for the waiter below.
			warm, err := pool.Acquire(ctx)
			if err != nil {
				t.Fatalf("warm acquire: %v", err)
			}
			dc, ok := warm.Conn().PgConn().Conn().(*deadlineWriteConn)
			if !ok {
				t.Fatalf("pool connection is %T, want *deadlineWriteConn", warm.Conn().PgConn().Conn())
			}
			warm.Release()

			wctx := newTripCtx()
			dc.armed.Store(wctx)
			ran := false
			err = WithSessionLock(wctx, pool, b, 33, opts("waiter"), func(context.Context) error { ran = true; return nil })
			if got := dc.fired.Load(); got != int32(tc.wantFirst) {
				t.Fatalf("armed write began with message %q, want %q (err=%v): the injection did not land on the intended write path, so this test proves nothing", rune(got), rune(tc.wantFirst), err)
			}
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("waiter whose deadline fired mid-write = %v, want it to wrap context.DeadlineExceeded", err)
			}
			if ran {
				t.Fatal("fn ran although the try-lock write failed")
			}
		})
	}
}

func txReady(context.Context, pgx.Tx) (bool, error) { return true, nil }
func txNoop(context.Context, pgx.Tx) error          { return nil }

func checkCapacity(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	// pgxpool releases a closed connection via puddle.Resource.Destroy,
	// whose goroutine updates the pool statistics after Release returns.
	deadline := time.Now().Add(timescale.D(time.Second))
	for pool.Stat().AcquiredConns() != 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if n, slots := pool.Stat().AcquiredConns(), len(BudgetFor(pool).slots); n != 0 || slots != 0 {
		t.Fatalf("after cleanup: %d checkouts, %d occupied slots", n, slots)
	}
}

func TestWithTxAttemptValidation(t *testing.T) {
	url := pgtest.NewURL(t)
	pool, other, small := newPool(t, url, 6), newPool(t, url, 6), newPool(t, url, 3)
	for _, p := range []*pgxpool.Pool{pool, other, small} {
		if err := p.Ping(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	b := BudgetFor(pool)
	for _, tc := range []struct {
		name    string
		pool    *pgxpool.Pool
		b       *Budget
		timeout time.Duration
		want    error
	}{
		{"nil-pool", nil, BudgetFor(nil), time.Second, ErrInvalidOptions},
		{"nil-budget", pool, nil, time.Second, ErrBudgetMismatch},
		{"other-pool", pool, BudgetFor(other), time.Second, ErrBudgetMismatch},
		{"small-pool", small, BudgetFor(small), time.Second, ErrPoolTooSmall},
		{"zero-timeout", pool, b, 0, ErrInvalidOptions},
		{"negative-timeout", pool, b, -time.Second, ErrInvalidOptions},
		{"nil-try", pool, b, time.Second, ErrInvalidOptions},
		{"nil-effect", pool, b, time.Second, ErrInvalidOptions},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := Options{Name: tc.name, FnTimeout: tc.timeout}
			if tc.b == nil || tc.pool == nil {
				if err := validate(t.Context(), tc.pool, tc.b, o); !errors.Is(err, tc.want) {
					t.Fatalf("validation = %v, want %v", err, tc.want)
				}
			}
			ops := defaultTxOps()
			acquires := 0
			ops.acquire = func(context.Context, *pgxpool.Pool) (txConn, error) {
				acquires++
				return nil, errors.New("unexpected checkout")
			}
			try, effect := txReady, txNoop
			switch tc.name {
			case "nil-try":
				try = nil
			case "nil-effect":
				effect = nil
			}
			err := withTxAttempt(t.Context(), tc.pool, tc.b, o, try, effect, ops)
			if acquires != 0 || !errors.Is(err, tc.want) || !strings.Contains(err.Error(), tc.name) {
				t.Fatalf("acquires=%d error=%v, want no checkout and %v", acquires, err, tc.want)
			}
		})
	}
	for _, name := range []string{"nested-try", "nested-effect", "session-in-tx", "tx-in-session"} {
		t.Run(name, func(t *testing.T) {
			before := pool.Stat().AcquireCount()
			innerCalls := 0
			inner := func(ctx context.Context) error {
				if name == "session-in-tx" {
					return WithSessionLock(ctx, pool, b, 23, opts("inner"), func(context.Context) error {
						innerCalls++
						return nil
					})
				}
				return WithTxAttempt(ctx, pool, b, opts("inner"), func(ctx context.Context, tx pgx.Tx) (bool, error) {
					innerCalls++
					return tryKey(ctx, tx, 23)
				}, txNoop)
			}
			var err error
			if name == "tx-in-session" {
				err = WithSessionLock(t.Context(), pool, b, 17, opts("outer"), inner)
			} else {
				err = WithTxAttempt(t.Context(), pool, b, opts("outer"), func(ctx context.Context, tx pgx.Tx) (bool, error) {
					if name == "nested-try" {
						return true, inner(ctx)
					}
					return tryKey(ctx, tx, 17)
				}, func(ctx context.Context, _ pgx.Tx) error { return inner(ctx) })
			}
			if n := pool.Stat().AcquireCount() - before; !errors.Is(err, ErrNestedLock) || innerCalls != 0 || n != 1 {
				t.Fatalf("nested error=%v inner calls=%d checkouts=%d, want ErrNestedLock, 0, 1", err, innerCalls, n)
			}
			checkCapacity(t, pool)
		})
	}
}

func tryKey(ctx context.Context, tx pgx.Tx, key int64) (bool, error) {
	var got bool
	err := tx.QueryRow(ctx, "SELECT pg_try_advisory_xact_lock($1)", key).Scan(&got)
	return got, err
}

func TestWithTxAttemptLimits(t *testing.T) {
	cfg, err := pgxpool.ParseConfig(pgtest.NewURL(t))
	if err != nil {
		t.Fatal(err)
	}
	cfg.MaxConns = 4
	cfg.ConnConfig.RuntimeParams["default_transaction_isolation"] = "serializable"
	cfg.ConnConfig.RuntimeParams["lock_timeout"] = "0"
	cfg.ConnConfig.RuntimeParams["statement_timeout"] = "0"
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	b := BudgetFor(pool)
	o := opts("limits")
	for _, name := range []string{"one-checkout", "isolation", "local-settings"} {
		t.Run(name, func(t *testing.T) {
			type snapshot struct {
				pid, xid                   int64
				isolation, lock, statement string
			}
			const query = "SELECT pg_backend_pid(), txid_current(), current_setting('transaction_isolation'), current_setting('lock_timeout'), current_setting('statement_timeout')"
			read := func(row pgx.Row) snapshot {
				var s snapshot
				if err := row.Scan(&s.pid, &s.xid, &s.isolation, &s.lock, &s.statement); err != nil {
					t.Fatal(err)
				}
				return s
			}
			before := pool.Stat().AcquireCount()
			var first, second snapshot
			var supplied pgx.Tx
			var deadline time.Time
			err := WithTxAttempt(t.Context(), pool, b, o, func(ctx context.Context, tx pgx.Tx) (bool, error) {
				supplied = tx
				deadline, _ = ctx.Deadline()
				first = read(tx.QueryRow(ctx, query))
				return true, nil
			}, func(ctx context.Context, tx pgx.Tx) error {
				d, _ := ctx.Deadline()
				if tx != supplied || deadline.IsZero() || d != deadline {
					t.Fatal("effect changed transaction or deadline")
				}
				second = read(tx.QueryRow(ctx, query))
				return nil
			})
			if err != nil || first != second || first.pid == 0 || pool.Stat().AcquireCount()-before != 1 {
				t.Fatalf("try=%+v effect=%+v checkouts=%d err=%v", first, second, pool.Stat().AcquireCount()-before, err)
			}
			switch name {
			case "one-checkout":
				checkCapacity(t, pool)
				return
			case "isolation":
				if first.isolation != "read committed" {
					t.Fatalf("isolation=%q, want read committed (pglock.go and pglock/README.md)", first.isolation)
				}
				return
			}
			if first.lock != "500ms" || first.statement != "2s" {
				t.Fatalf("transaction settings = %+v, check pglock.go and pglock/README.md", first)
			}
			reused := read(pool.QueryRow(t.Context(), query))
			if reused.pid != first.pid || reused.xid == first.xid || reused.isolation != "serializable" || reused.lock != "0" || reused.statement != "0" {
				t.Fatalf("settings after reuse = %+v, original %+v", reused, first)
			}
			checkCapacity(t, pool)
		})
	}
	t.Run("lock-timeout", func(t *testing.T) {
		ctx := t.Context()
		if _, err := pool.Exec(ctx, "CREATE TABLE lock_probe (n int); INSERT INTO lock_probe VALUES (1)"); err != nil {
			t.Fatal(err)
		}
		holder, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer holder.Rollback(ctx)
		if _, err := holder.Exec(ctx, "UPDATE lock_probe SET n=2"); err != nil {
			t.Fatal(err)
		}
		checkTxSQLState(t, pool, "UPDATE lock_probe SET n=3", "55P03")
	})
	t.Run("statement-timeout", func(t *testing.T) {
		checkTxSQLState(t, pool, "SELECT pg_sleep(10)", "57014")
	})
	for _, name := range []string{"attempt-deadline", "fn-timeout", "short-request"} {
		t.Run(name, func(t *testing.T) {
			ctx, opt := t.Context(), o
			want := 3 * time.Second
			if name == "fn-timeout" {
				// Sole shorter bound: no caller deadline and a full attempt left.
				want = 500 * time.Millisecond
				opt.FnTimeout = want
			}
			if name == "short-request" {
				want = time.Second
				var stop context.CancelFunc
				ctx, stop = context.WithTimeout(ctx, want)
				defer stop()
			}
			start := time.Now()
			var seen time.Time
			err := WithTxAttempt(ctx, pool, b, opt, func(ctx context.Context, _ pgx.Tx) (bool, error) {
				seen, _ = ctx.Deadline()
				if seen.Before(start.Add(want-100*time.Millisecond)) || seen.After(time.Now().Add(want)) {
					t.Fatalf("callback deadline from start %v, want %v (pglock.go and pglock/README.md)", seen.Sub(start), want)
				}
				return true, nil
			}, func(ctx context.Context, _ pgx.Tx) error {
				if d, _ := ctx.Deadline(); d != seen {
					t.Fatalf("effect deadline changed by %v", d.Sub(seen))
				}
				<-ctx.Done()
				return nil
			})
			if !errors.Is(err, context.DeadlineExceeded) || seen.IsZero() {
				t.Fatalf("deadline=%v error=%v, want callback expiry", seen, err)
			}
			checkCapacity(t, pool)
		})
	}
	for _, name := range []string{"total-deadline", "short-busy-request"} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			start := time.Now()
			want := 10 * time.Second
			if name == "short-busy-request" {
				want = time.Second
				var cancel context.CancelFunc
				ctx, cancel = context.WithDeadline(ctx, start.Add(want))
				defer cancel()
			}
			ops := defaultTxOps()
			wait := ops.wait
			var deadline time.Time
			tries := 0
			ops.wait = func(ctx context.Context, d time.Duration) error {
				got, _ := ctx.Deadline()
				if deadline.IsZero() {
					deadline = got
					if got.Before(start.Add(want)) || got.After(time.Now().Add(want)) {
						t.Fatalf("overall deadline from start %v, want %v (pglock.go and pglock/README.md)", got.Sub(start), want)
					}
				}
				if got != deadline {
					t.Fatalf("busy retry reset deadline by %v", got.Sub(deadline))
				}
				// Let the deadline land in backoff, away from a racing
				// database write, after observing multiple real polls.
				if tries == 3 {
					return wait(ctx, timescale.D(15*time.Second))
				}
				return wait(ctx, d)
			}
			err := withTxAttempt(ctx, pool, b, o, func(context.Context, pgx.Tx) (bool, error) {
				tries++
				return false, nil
			}, func(context.Context, pgx.Tx) error {
				t.Fatal("effect on busy")
				return nil
			}, ops)
			if tries < 2 || !errors.Is(err, context.DeadlineExceeded) || time.Now().Before(deadline) {
				t.Fatalf("tries=%d error=%v, want overall deadline", tries, err)
			}
			checkCapacity(t, pool)
		})
	}
	t.Run("slot-deadline", func(t *testing.T) {
		// Cancellation is deliberately distinct from the attempt timeout.
		b.slots <- struct{}{}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		timer := time.AfterFunc(timescale.D(5*time.Second), cancel)
		defer timer.Stop()
		s := &txTrace{t: t}
		err := withTxAttempt(ctx, pool, b, o, txReady, txNoop, s.ops())
		<-b.slots
		if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "slot:") {
			t.Errorf("slot wait = %v, want attempt deadline before caller cancellation", err)
		}
		s.checkSteps("")
		checkCapacity(t, pool)
	})
	for _, name := range []string{"slot-cancel", "checkout-cancel", "try-cancel", "busy-cancel", "effect-cancel", "backoff-cancel"} {
		t.Run(name, func(t *testing.T) { checkTxCancellation(t, pool, name) })
	}
}

func checkTxSQLState(t *testing.T, pool *pgxpool.Pool, query, state string) {
	t.Helper()
	calls := 0
	err := WithTxAttempt(t.Context(), pool, BudgetFor(pool), opts("timeout"), txReady, func(ctx context.Context, tx pgx.Tx) error {
		calls++
		_, err := tx.Exec(ctx, query)
		return err
	})
	var pgErr *pgconn.PgError
	if calls != 1 || !errors.As(err, &pgErr) || pgErr.Code != state || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("calls=%d error=%v, want one effect and SQLSTATE %s", calls, err, state)
	}
}

// txTrace wraps real checkouts and transactions. Faults fire on the first
// attempt only, so a mistaken retry can succeed and leave a second marker.
type txTrace struct {
	t                            *testing.T
	fault                        string
	cancel                       context.CancelFunc
	cause, rollbackErr, closeErr error
	steps                        []string
	checkouts                    int
	pid                          uint32
	attempt, work, cleanup       context.Context
}

func (s *txTrace) step(name string) { s.steps = append(s.steps, name) }

func (s *txTrace) checkSteps(want string) {
	s.t.Helper()
	if got := strings.Join(s.steps, " "); got != want {
		s.t.Errorf("lifecycle = %q, want %q", got, want)
	}
}

func (s *txTrace) ops() txOps {
	ops := defaultTxOps()
	acquire, wait, closeConn := ops.acquire, ops.wait, ops.close
	ops.acquire = func(ctx context.Context, pool *pgxpool.Pool) (txConn, error) {
		s.step("acquire")
		s.checkouts++
		if len(BudgetFor(pool).slots) != 1 {
			s.t.Error("checkout without shared slot")
		}
		if d, ok := ctx.Deadline(); !ok || time.Until(d) > 3*time.Second {
			s.t.Errorf("checkout deadline %v, want at most 3s", d)
		}
		s.attempt = ctx
		if s.fault == "checkout-cancel" {
			// The harness already holds every connection. Cancel here
			// so the competing wait is the actual pool acquisition.
			timer := time.AfterFunc(timescale.D(20*time.Millisecond), s.cancel)
			defer timer.Stop()
		}
		c, err := acquire(ctx, pool)
		if err != nil {
			return nil, err
		}
		s.pid = c.Conn().PgConn().PID()
		return &tracedConn{c, s, pool}, nil
	}
	ops.wait = func(ctx context.Context, d time.Duration) error {
		s.step("wait")
		if s.fault == "backoff-cancel" {
			s.cancel()
		}
		return wait(ctx, d)
	}
	ops.close = func(conn *pgx.Conn, ctx context.Context) error {
		s.step("close")
		if ctx != s.cleanup || conn.PgConn().PID() != s.pid {
			s.t.Error("discard changed cleanup context or connection")
		}
		return errors.Join(closeConn(conn, ctx), s.closeErr)
	}
	return ops
}

type tracedConn struct {
	txConn
	s    *txTrace
	pool *pgxpool.Pool
}

func (c *tracedConn) Release() {
	c.s.step("release")
	if len(BudgetFor(c.pool).slots) != 1 {
		c.s.t.Error("released slot before connection")
	}
	c.txConn.Release()
}

func (c *tracedConn) BeginTx(ctx context.Context, o pgx.TxOptions) (pgx.Tx, error) {
	s := c.s
	s.step("begin")
	if ctx != s.attempt {
		s.t.Error("begin lost checkout context")
	}
	if s.fault == "begin-error" && s.checkouts == 1 {
		return nil, s.cause
	}
	tx, err := c.txConn.BeginTx(ctx, o)
	if err != nil {
		return nil, err
	}
	return &tracedTx{tx, s}, nil
}

type tracedTx struct {
	pgx.Tx
	s *txTrace
}

func (tx *tracedTx) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	s := tx.s
	if strings.HasPrefix(sql, "SET LOCAL") {
		s.step("setup")
		if ctx != s.attempt {
			s.t.Error("setup lost checkout context")
		}
		if s.checkouts == 1 && s.fault == "setup-error" {
			return pgconn.CommandTag{}, s.cause
		}
		if s.fault == "setup-cancel" {
			defer s.cancel()
		}
	}
	return tx.Tx.Exec(ctx, sql, args...)
}

func (tx *tracedTx) Commit(ctx context.Context) error {
	s := tx.s
	s.step("commit")
	if ctx != s.work {
		s.t.Error("commit lost bounded work context")
	}
	if s.checkouts == 1 && s.fault == "commit-rejected" {
		return s.cause
	}
	if err := tx.Tx.Commit(ctx); err != nil {
		return err
	}
	if s.checkouts == 1 && s.fault == "ambiguous-commit" {
		return s.cause
	}
	return nil
}

func (tx *tracedTx) Rollback(ctx context.Context) error {
	s := tx.s
	s.step("rollback")
	s.cleanup = ctx
	if d, ok := ctx.Deadline(); !ok || time.Until(d) > 5*time.Second || time.Until(d) < 4*time.Second || ctx.Err() != nil {
		s.t.Errorf("cleanup deadline=%v err=%v, want fresh 5s (pglock.go and pglock/README.md)", d, ctx.Err())
	}
	err := tx.Tx.Rollback(ctx)
	if s.checkouts == 1 && s.rollbackErr != nil {
		// Report failure even though the PID is idle. pgxpool's automatic
		// destruction of a non-idle session cannot mask missing discard.
		if err != nil || tx.Conn().PgConn().TxStatus() != 'I' {
			s.t.Fatalf("real rollback before fault: %v, expected idle session", err)
		}
		return s.rollbackErr
	}
	return err
}

func checkTxCancellation(t *testing.T, pool *pgxpool.Pool, name string) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	b := BudgetFor(pool)
	s := &txTrace{t: t, fault: name, cancel: cancel}
	// Registered before the fixture's releases, so even a failing case
	// checks capacity after returning all of its own connections.
	t.Cleanup(func() { checkCapacity(t, pool) })
	want := "acquire begin setup try rollback release"
	switch name {
	case "slot-cancel":
		b.slots <- struct{}{}
		timer := time.AfterFunc(timescale.D(50*time.Millisecond), cancel)
		defer timer.Stop()
		want = ""
	case "checkout-cancel":
		for range pool.Config().MaxConns {
			c, err := pool.Acquire(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer c.Release()
		}
		want = "acquire"
	case "effect-cancel":
		want = "acquire begin setup try effect rollback release"
	case "backoff-cancel":
		want += " wait"
	}
	err := withTxAttempt(ctx, pool, b, opts(name), func(ctx context.Context, _ pgx.Tx) (bool, error) {
		s.step("try")
		s.work = ctx
		if name == "try-cancel" || name == "busy-cancel" {
			cancel()
		}
		return name != "backoff-cancel" && name != "busy-cancel", nil
	}, func(context.Context, pgx.Tx) error {
		s.step("effect")
		cancel()
		return nil
	}, s.ops())
	if name == "slot-cancel" {
		<-b.slots
	}
	// ctxTimeoutErr can wrap both cancellation and an independent timeout.
	// The pool wait must stop on caller cancellation itself.
	if !errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || (name == "backoff-cancel" && !strings.Contains(err.Error(), "wait:")) {
		t.Errorf("error=%v, want caller cancellation at %s", err, name)
	}
	s.checkSteps(want)
}

// PostgreSQL advisory locks are reentrant on one session. Probe from a
// separate connection and let the implicit transaction release the key.
func assertKeyFree(t *testing.T, probe *pgx.Conn, key int64) {
	t.Helper()
	var free bool
	if err := probe.QueryRow(t.Context(), "SELECT pg_try_advisory_xact_lock($1)", key).Scan(&free); err != nil || !free {
		t.Fatalf("key %d free on independent connection=%v err=%v", key, free, err)
	}
}

func TestWithTxAttemptBusy(t *testing.T) {
	url := pgtest.NewURL(t)
	pool := newPool(t, url, 4)
	b := BudgetFor(pool)
	for _, name := range []string{"second-key", "release-order", "poll", "try-error", "busy-error", "rollback-error"} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			probe, err := pgx.Connect(ctx, url)
			if err != nil {
				t.Fatal(err)
			}
			defer probe.Close(ctx)
			if _, err := probe.Exec(ctx, "SELECT pg_advisory_lock(42)"); err != nil {
				t.Fatal(err)
			}
			s := &txTrace{t: t}
			fault := errors.New(name)
			if name == "rollback-error" {
				s.rollbackErr = fault
			}
			ops := s.ops()
			ops.wait = func(ctx context.Context, d time.Duration) error {
				s.step("wait")
				if name == "poll" && d != 25*time.Millisecond {
					t.Fatalf("busy poll=%v, want 25ms (pglock.go and pglock/README.md)", d)
				}
				s.checkSteps("acquire begin setup try rollback release wait")
				if pool.Stat().AcquiredConns() != 0 || len(b.slots) != 0 {
					t.Fatal("busy wait began with a checkout or slot held")
				}
				assertKeyFree(t, probe, 41)
				if name == "release-order" {
					if err := WithSessionLock(ctx, pool, b, 43, opts("free slot"), func(context.Context) error { return nil }); err != nil {
						t.Fatalf("fresh holder during poll: %v", err)
					}
				}
				_, err := probe.Exec(ctx, "SELECT pg_advisory_unlock(42)")
				return err
			}
			err = withTxAttempt(ctx, pool, b, opts(name), func(ctx context.Context, tx pgx.Tx) (bool, error) {
				s.step("try")
				s.work = ctx
				if got, err := tryKey(ctx, tx, 41); err != nil || !got {
					t.Fatalf("first key=%v err=%v", got, err)
				}
				got, err := tryKey(ctx, tx, 42)
				if err != nil || got != (s.checkouts == 2) {
					t.Fatalf("second key=%v err=%v on attempt %d", got, err, s.checkouts)
				}
				if s.checkouts == 1 && (name == "try-error" || name == "busy-error") {
					return name == "try-error", fault
				}
				return got, nil
			}, func(context.Context, pgx.Tx) error {
				s.step("effect")
				return nil
			}, ops)
			const prefix = "acquire begin setup try rollback "
			switch name {
			case "try-error", "busy-error", "rollback-error":
				if !errors.Is(err, fault) {
					t.Errorf("lost %s: %v", name, err)
				}
				if name == "rollback-error" {
					s.checkSteps(prefix + "close release")
				} else {
					s.checkSteps(prefix + "release")
				}
			default:
				if err != nil {
					t.Fatal(err)
				}
				s.checkSteps(prefix + "release wait acquire begin setup try effect commit release")
			}
			checkCapacity(t, pool)
			assertKeyFree(t, probe, 41)
		})
	}
}

func TestWithTxAttemptJitter(t *testing.T) {
	const poll = 25 * time.Millisecond
	draw := defaultTxOps().draw
	for range 100 {
		if d := draw(); d < 0 || d >= poll {
			t.Fatalf("draw = %v, want [0, 25ms) (pglock.go and pglock/README.md)", d)
		}
	}

	url := pgtest.NewURL(t)
	pool := newPool(t, url, 4)
	b := BudgetFor(pool)
	probe, err := pgx.Connect(t.Context(), url)
	if err != nil {
		t.Fatal(err)
	}
	defer probe.Close(t.Context())

	fault := errors.New("injected fault")
	for _, tc := range []struct {
		name   string
		jitter bool
		waits  []time.Duration
		want   error
	}{
		{"jitter", true, []time.Duration{poll, 2*poll - time.Nanosecond}, nil},
		{"default", false, []time.Duration{poll}, nil},
		{"backoff-cancel", true, []time.Duration{poll}, context.Canceled},
		{"wait-error", true, []time.Duration{poll}, fault},
		{"try-error", true, nil, fault},
		{"rollback-error", true, nil, fault},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			s := &txTrace{t: t, fault: tc.name, cancel: cancel}
			if tc.name == "rollback-error" {
				s.rollbackErr = fault
			}
			ops := s.ops()
			ops.draw = func() time.Duration {
				s.step("draw")
				if s.checkouts == 1 {
					return 0
				}
				return poll - time.Nanosecond
			}
			var waits []time.Duration
			wait := ops.wait
			ops.wait = func(overall context.Context, d time.Duration) error {
				waits = append(waits, d)
				if pool.Stat().AcquiredConns() != 0 || len(b.slots) != 0 {
					t.Fatal("busy wait began with a checkout or slot held")
				}
				assertKeyFree(t, probe, 41)
				if tc.name == "backoff-cancel" {
					return wait(overall, d) // trace cancels the caller at wait entry
				}
				s.step("wait")
				if tc.name == "wait-error" && len(waits) == 1 {
					return fault
				}
				return nil
			}
			o := opts(tc.name)
			o.JitterTxPoll = tc.jitter
			err := withTxAttempt(ctx, pool, b, o, func(work context.Context, tx pgx.Tx) (bool, error) {
				s.step("try")
				s.work = work
				if got, err := tryKey(work, tx, 41); err != nil || !got {
					t.Fatalf("first key=%v err=%v", got, err)
				}
				if tc.name == "try-error" && s.checkouts == 1 {
					return false, fault
				}
				// A fresh attempt after any one-shot fault would succeed.
				return s.checkouts > max(1, len(tc.waits)), nil
			}, func(context.Context, pgx.Tx) error {
				s.step("effect")
				return nil
			}, ops)
			if !errors.Is(err, tc.want) || !slices.Equal(waits, tc.waits) {
				t.Errorf("err=%v waits=%v, want %v %v (pglock.go and pglock/README.md)", err, waits, tc.want, tc.waits)
			}
			const miss = "acquire begin setup try rollback "
			retry := miss + "release "
			if tc.jitter {
				retry += "draw "
			}
			switch tc.name {
			case "try-error":
				s.checkSteps(miss + "release")
			case "rollback-error":
				s.checkSteps(miss + "close release")
			case "backoff-cancel", "wait-error":
				if err == nil || !strings.Contains(err.Error(), "wait:") {
					t.Errorf("expected failure at wait, got %v", err)
				}
				s.checkSteps(retry + "wait")
			default:
				s.checkSteps(strings.Repeat(retry+"wait ", len(tc.waits)) + "acquire begin setup try effect commit release")
			}
			checkCapacity(t, pool)
		})
	}
}

func TestWithTxAttemptOutcome(t *testing.T) {
	url := pgtest.NewURL(t)
	pool := newPool(t, url, 4)
	probe, err := pgx.Connect(t.Context(), url)
	if err != nil {
		t.Fatal(err)
	}
	defer probe.Close(t.Context())
	// Deliberately nonunique: replay after a lost commit reply persists twice.
	if _, err := probe.Exec(t.Context(), "CREATE TABLE markers (name text)"); err != nil {
		t.Fatal(err)
	}
	const (
		begun   = "acquire begin "
		setup   = begun + "setup "
		tried   = setup + "try "
		ran     = tried + "effect "
		abort   = "rollback release"
		discard = "rollback close release"
	)
	for _, tc := range []struct {
		name, phase, steps string
	}{
		{"begin-error", "begin", begun + "release"},
		{"setup-error", "setup", setup + abort},
		{"setup-cancel", "before try", setup + abort},
		{"try-panic", "", tried + abort},
		{"effect-panic", "", ran + abort},
		{"cancel-before-commit", "before commit", ran + abort},
		{"effect-error", "effect", ran + abort},
		{"commit-rejected", "commit", ran + "commit " + discard},
		{"ambiguous-commit", "commit", ran + "commit " + discard},
		{"rollback-fault", "effect", ran + discard},
		{"cleanup-timeout", "effect", ran + discard},
		{"unexpected-closed", "effect", ran + discard},
		{"discard-fault", "effect", ran + discard},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			s := &txTrace{t: t, fault: tc.name, cause: errors.New("injected failure"), cancel: cancel}
			switch tc.name {
			case "setup-cancel", "cancel-before-commit":
				s.cause = context.Canceled
			case "unexpected-closed":
				s.rollbackErr = pgx.ErrTxClosed
			case "cleanup-timeout":
				s.rollbackErr = context.DeadlineExceeded
			case "rollback-fault", "discard-fault":
				s.rollbackErr = errors.New("rollback failed")
				if tc.name == "discard-fault" {
					s.closeErr = errors.New("close failed")
				}
			}
			try := func(ctx context.Context, tx pgx.Tx) (bool, error) {
				s.step("try")
				s.work = ctx
				// An erroneously invoked callback after setup cancellation
				// must be observable even without making a canceled query.
				if tc.name == "setup-cancel" {
					return true, nil
				}
				if got, err := tryKey(ctx, tx, 81); err != nil || !got {
					t.Fatalf("try lock=%v err=%v", got, err)
				}
				if tc.name == "try-panic" {
					panic(s.cause)
				}
				return true, nil
			}
			effect := func(ctx context.Context, tx pgx.Tx) error {
				s.step("effect")
				if _, err := tx.Exec(ctx, "INSERT INTO markers VALUES ($1)", tc.name); err != nil {
					t.Fatal(err)
				}
				if s.checkouts == 1 {
					switch tc.name {
					case "effect-panic":
						panic(s.cause)
					case "cancel-before-commit":
						cancel()
					case "effect-error", "rollback-fault", "cleanup-timeout", "unexpected-closed", "discard-fault":
						return s.cause
					}
				}
				return nil
			}
			var result error
			var caught any
			func() {
				defer func() { caught = recover() }()
				result = withTxAttempt(ctx, pool, BudgetFor(pool), opts(tc.name), try, effect, s.ops())
			}()
			s.checkSteps(tc.steps)
			if tc.phase == "" {
				if caught != s.cause {
					t.Errorf("panic=%v, want original value", caught)
				}
			} else if caught != nil || !errors.Is(result, s.cause) || !strings.Contains(result.Error(), tc.name+": "+tc.phase+":") {
				t.Errorf("panic=%v error=%v, want %s wrapping %v", caught, result, tc.phase, s.cause)
			}
			if tc.name == "ambiguous-commit" && errors.Is(result, pgx.ErrTxClosed) {
				t.Errorf("normal pgx closure after commit reported as rollback failure: %v", result)
			}
			for _, fault := range []error{s.rollbackErr, s.closeErr} {
				if fault != nil && !errors.Is(result, fault) {
					t.Errorf("lost cleanup error %v in %v", fault, result)
				}
			}
			checkCapacity(t, pool)
			assertKeyFree(t, probe, 81)
			var count int
			if err := probe.QueryRow(t.Context(), "SELECT count(*) FROM markers WHERE name=$1", tc.name).Scan(&count); err != nil {
				t.Fatal(err)
			}
			want := 0
			if tc.name == "ambiguous-commit" {
				want = 1
			}
			if count != want {
				t.Errorf("committed rows=%d, want %d", count, want)
			}
			if strings.HasSuffix(tc.steps, discard) {
				var pid uint32
				if err := pool.QueryRow(t.Context(), "SELECT pg_backend_pid()").Scan(&pid); err != nil || pid == s.pid {
					t.Errorf("discarded PID %d reused as %d, err=%v", s.pid, pid, err)
				}
			}
		})
	}
}
