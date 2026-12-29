package run

import (
	"context"
	"crypto/sha256"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kuhlman-labs/fishhawk/backend/internal/pglock"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/postgres"
	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
)

const receiptProbeSQL = "SELECT pg_catalog.pg_try_advisory_xact_lock($1::integer, $2::integer)"

func receiptRequest(kind ReceiptLockKind) ReceiptLockRequest {
	return ReceiptLockRequest{Kind: kind, Repo: "acme/widgets", Key: "build-41", AccountID: uuid.MustParse("01234567-89ab-cdef-0123-456789abcdef")}
}

type receiptQuery struct {
	sql  string
	args []any
	pid  uint32
	done bool
	err  error
}

type receiptQueryIndex struct{}

// Hooks run outside the mutex so a test can observe a parked query.
// Configure them before starting the operation.
type receiptTrace struct {
	mu       sync.Mutex
	acquires int
	queries  []receiptQuery
	start    func(context.Context, receiptQuery) context.Context
	end      func(receiptQuery)
}

func (tr *receiptTrace) TraceAcquireStart(ctx context.Context, _ *pgxpool.Pool, _ pgxpool.TraceAcquireStartData) context.Context {
	tr.mu.Lock()
	tr.acquires++
	tr.mu.Unlock()
	return ctx
}

func (*receiptTrace) TraceAcquireEnd(context.Context, *pgxpool.Pool, pgxpool.TraceAcquireEndData) {}

func (tr *receiptTrace) TraceQueryStart(ctx context.Context, c *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	q := receiptQuery{sql: d.SQL, args: slices.Clone(d.Args), pid: c.PgConn().PID()}
	tr.mu.Lock()
	i := len(tr.queries)
	tr.queries = append(tr.queries, q)
	tr.mu.Unlock()
	if tr.start != nil {
		ctx = tr.start(ctx, q)
	}
	return context.WithValue(ctx, receiptQueryIndex{}, i)
}

func (tr *receiptTrace) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryEndData) {
	i := ctx.Value(receiptQueryIndex{}).(int)
	tr.mu.Lock()
	tr.queries[i].done = true
	tr.queries[i].err = d.Err
	q := tr.queries[i]
	tr.mu.Unlock()
	if tr.end != nil {
		tr.end(q)
	}
}

func (tr *receiptTrace) snapshot() (int, []receiptQuery) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	return tr.acquires, slices.Clone(tr.queries)
}

func receiptPool(t *testing.T, url string, maxConns int32, tr *receiptTrace) *pgxpool.Pool {
	t.Helper()
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		t.Fatal(err)
	}
	cfg.MaxConns = maxConns
	cfg.ConnConfig.Tracer = tr
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if err := pool.Ping(t.Context()); err != nil {
		t.Fatal(err)
	}
	return pool
}

func receiptObserver(t *testing.T, url string) *pgx.Conn {
	t.Helper()
	conn, err := pgx.Connect(t.Context(), url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	return conn
}

// Require the exact canonical leaves. Even a wrapper containing only safe
// sentinels could leak the diagnostic name in its own text.
func checkReceiptError(t *testing.T, err error, want ...error) {
	t.Helper()
	for _, category := range []error{
		ErrReceiptLockInvalid, ErrReceiptLockNested, ErrReceiptLockNilPool,
		ErrReceiptLockInvalidOptions, ErrReceiptLockBudgetMismatch, ErrReceiptLockPoolTooSmall,
		ErrReceiptLockUnavailable, ErrReceiptEffect, ErrReceiptCompletion,
	} {
		if !slices.Contains(want, category) && errors.Is(err, category) {
			t.Errorf("unexpected category %v in %v", category, err)
		}
	}
	for _, target := range want {
		if !errors.Is(err, target) {
			t.Errorf("got %v, missing %v", err, target)
		}
	}
	if len(want) == 1 {
		if err != want[0] {
			t.Errorf("got %v, want only %v", err, want[0])
		}
		return
	}
	joined, ok := err.(interface{ Unwrap() []error })
	if !ok || !slices.Equal(joined.Unwrap(), want) || err.Error() != errors.Join(want...).Error() {
		t.Errorf("got %v, want only join of %v", err, want)
	}
}

func checkReceiptIdle(t *testing.T, tr *receiptTrace, before, sql, calls int) {
	t.Helper()
	n, queries := tr.snapshot()
	if n != before || len(queries) != sql || calls != 0 {
		t.Errorf("refused call made %d acquisitions, %d queries, %d effects", n-before, len(queries)-sql, calls)
	}
}

func TestReceiptLockValidation(t *testing.T) {
	tr := &receiptTrace{}
	pool := receiptPool(t, pgtest.NewURL(t), 6, tr)
	for _, tc := range []struct {
		name   string
		change func(*ReceiptLockRequest)
	}{
		{"repo", func(r *ReceiptLockRequest) { r.Repo = "" }},
		{"omitted-key", func(r *ReceiptLockRequest) { *r = ReceiptLockRequest{Kind: ReceiptStart, Repo: r.Repo} }},
		{"empty-key", func(r *ReceiptLockRequest) { r.Key = "" }},
		{"ascii", func(r *ReceiptLockRequest) { r.Key = " \t " }},
		{"unicode", func(r *ReceiptLockRequest) { r.Key = "\u2003" }},
		{"leading", func(r *ReceiptLockRequest) { r.Key = " padded" }},
		{"trailing", func(r *ReceiptLockRequest) { r.Key = "padded\u00a0" }},
		{"zero", func(r *ReceiptLockRequest) { r.Kind = 0 }},
		{"unknown", func(r *ReceiptLockRequest) { r.Kind = 255 }},
		{"unresolved", func(r *ReceiptLockRequest) { r.AccountID = uuid.Nil }},
		{"contradiction", func(r *ReceiptLockRequest) { r.Local = true }},
		{"nil-effect", func(*ReceiptLockRequest) {}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := receiptRequest(ReceiptRecover)
			tc.change(&req)
			calls := 0
			effect := func(context.Context, ReceiptLockedTx) error { calls++; return nil }
			if tc.name == "nil-effect" {
				effect = nil
			}
			n, qs := tr.snapshot()
			if _, err := prepareReceiptLocks(req, effect, sha256.Sum256); err != ErrReceiptLockInvalid {
				t.Fatalf("preparation returned %v, want ErrReceiptLockInvalid", err)
			}
			checkReceiptError(t, WithReceiptLocks(t.Context(), pool, req, effect), ErrReceiptLockInvalid)
			checkReceiptIdle(t, tr, n, len(qs), calls)
		})
	}
}

func TestReceiptLockSetup(t *testing.T) {
	url := pgtest.NewURL(t)
	tr := &receiptTrace{}
	pool := receiptPool(t, url, 6, tr)
	small := receiptPool(t, url, 3, tr)
	req := receiptRequest(ReceiptRecover)
	calls := 0
	effect := func(context.Context, ReceiptLockedTx) error { calls++; return nil }
	prepared, err := prepareReceiptLocks(req, effect, sha256.Sum256)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name            string
		category, cause error
	}{
		{"nested", ErrReceiptLockNested, pglock.ErrNestedLock},
		{"nested-canceled", ErrReceiptLockNested, pglock.ErrNestedLock},
		{"nil-pool", ErrReceiptLockNilPool, pglock.ErrInvalidOptions},
		{"zero-timeout", ErrReceiptLockInvalidOptions, pglock.ErrInvalidOptions},
		{"negative-timeout", ErrReceiptLockInvalidOptions, pglock.ErrInvalidOptions},
		{"nil-budget", ErrReceiptLockBudgetMismatch, pglock.ErrBudgetMismatch},
		{"foreign-budget", ErrReceiptLockBudgetMismatch, pglock.ErrBudgetMismatch},
		{"small", ErrReceiptLockPoolTooSmall, pglock.ErrPoolTooSmall},
	} {
		t.Run(tc.name, func(t *testing.T) {
			check := func(ctx context.Context) error {
				n, qs := tr.snapshot()
				p := prepared
				var got error
				switch tc.name {
				case "nested":
					got = WithReceiptLocks(ctx, pool, req, effect)
				case "nested-canceled":
					canceled, cancel := context.WithCancel(ctx)
					cancel()
					got = WithReceiptLocks(canceled, nil, req, effect)
				case "nil-pool":
					got = WithReceiptLocks(ctx, nil, req, effect)
				case "small":
					got = WithReceiptLocks(ctx, small, req, effect)
				case "nil-budget":
					got = executeReceiptLocks(ctx, pool, nil, p)
				case "foreign-budget":
					got = executeReceiptLocks(ctx, pool, pglock.BudgetFor(small), p)
				default:
					p.opts.FnTimeout = 0
					if tc.name == "negative-timeout" {
						p.opts.FnTimeout = -time.Second
					}
					got = executeReceiptLocks(ctx, pool, pglock.BudgetFor(pool), p)
				}
				checkReceiptError(t, got, tc.category, tc.cause)
				checkReceiptIdle(t, tr, n, len(qs), calls)
				return nil
			}
			if strings.HasPrefix(tc.name, "nested") {
				opts := pglock.Options{Name: "outer-name-canary", FnTimeout: timescale.D(5 * time.Second)}
				if err := pglock.WithSessionLock(t.Context(), pool, pglock.BudgetFor(pool), 55, opts, check); err != nil {
					t.Fatal(err)
				}
			} else {
				_ = check(t.Context())
			}
		})
	}
}

func receiptMarkers(t *testing.T, c *pgx.Conn) {
	t.Helper()
	if _, err := c.Exec(t.Context(), "CREATE TABLE receipt_markers (v integer)"); err != nil {
		t.Fatal(err)
	}
}

func insertReceiptMarker(ctx context.Context, l ReceiptLockedTx) error {
	_, err := l.Tx().Exec(ctx, "INSERT INTO receipt_markers VALUES (1)")
	return err
}

func checkReceiptMarkers(t *testing.T, c *pgx.Conn, want int) {
	t.Helper()
	var got int
	if err := c.QueryRow(t.Context(), "SELECT count(*) FROM receipt_markers").Scan(&got); err != nil || got != want {
		t.Errorf("durable markers = %d, err %v, want %d", got, err, want)
	}
}

// Each observer statement runs in its own implicit transaction.
func checkReceiptFree(t *testing.T, c *pgx.Conn, pairs []receiptLockPair, free bool) {
	t.Helper()
	for _, p := range pairs {
		var got bool
		if err := c.QueryRow(t.Context(), receiptProbeSQL, p.hi, p.lo).Scan(&got); err != nil || got != free {
			t.Errorf("independent probe %v = %t, err %v, want %t", p, got, err, free)
		}
	}
}

func checkReceiptGrants(t *testing.T, ctx context.Context, tx pgx.Tx, want []receiptLockPair) {
	t.Helper()
	rows, err := tx.Query(ctx, `
SELECT classid, objid, objsubid, mode FROM pg_catalog.pg_locks
WHERE locktype = 'advisory' AND granted AND pid = pg_backend_pid()
  AND database = (SELECT oid FROM pg_catalog.pg_database WHERE datname = current_database())`)
	if err != nil {
		t.Fatal(err)
	}
	got, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (receiptLockPair, error) {
		var hi, lo uint32
		var sub int16
		var mode string
		err := r.Scan(&hi, &lo, &sub, &mode)
		if sub != 2 || mode != "ExclusiveLock" {
			t.Errorf("unexpected grant subid %d, mode %q", sub, mode)
		}
		return receiptLockPair{int32(hi), int32(lo)}, err
	})
	if err != nil || len(got) != len(want) {
		t.Errorf("grants %v, err %v, want %v", got, err, want)
	}
	for _, p := range want {
		if !slices.Contains(got, p) {
			t.Errorf("missing grant %v", p)
		}
	}
}

// At entry, every statement after BEGIN and SET LOCAL must be a completed
// parameterized try, all on the backend that is now executing the effect.
func checkReceiptEntry(t *testing.T, ctx context.Context, l ReceiptLockedTx, qs []receiptQuery, want []receiptLockPair) {
	t.Helper()
	if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > 3*time.Second || ctx.Err() != nil || !pglock.InLock(ctx) {
		t.Errorf("effect needs live marked context bounded by 3s, deadline %v", deadline)
	}
	var pid uint32
	if err := l.Tx().QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&pid); err != nil {
		t.Fatal(err)
	}
	if len(qs) != 2+len(want) || qs[0].sql != "begin isolation level read committed" || !strings.HasPrefix(qs[1].sql, "SET LOCAL ") {
		t.Errorf("entry trace %v, want BEGIN, SET LOCAL then %v", qs, want)
	}
	var got []receiptLockPair
	for _, q := range qs {
		if q.pid != pid || !q.done || q.err != nil {
			t.Errorf("query %+v, want successful query on effect PID %d", q, pid)
		}
		if q.sql != receiptProbeSQL {
			continue
		}
		if len(q.args) != 2 {
			t.Fatalf("lock args %v, want two int32", q.args)
		}
		hi, hiOK := q.args[0].(int32)
		lo, loOK := q.args[1].(int32)
		if !hiOK || !loOK {
			t.Fatalf("lock args %T, %T, want int32", q.args[0], q.args[1])
		}
		got = append(got, receiptLockPair{hi, lo})
	}
	if !slices.Equal(got, want) {
		t.Errorf("ordered probes %v, want %v", got, want)
	}
	checkReceiptGrants(t, ctx, l.Tx(), want)
}

func TestReceiptLockProtocol(t *testing.T) {
	url := pgtest.NewURL(t)
	tr := &receiptTrace{}
	pool := receiptPool(t, url, 4, tr)
	observer := receiptObserver(t, url)
	receiptMarkers(t, observer)
	r := receiptLockPair{1379532565, 1976958324}
	a := receiptLockPair{1104557186, 1745548860}
	local := receiptLockPair{1281126035, -1972395246}
	for _, op := range []struct {
		name string
		kind ReceiptLockKind
	}{
		{"start", ReceiptStart}, {"flat", ReceiptRecover}, {"in-place", ReceiptRecover},
		{"retry", ReceiptRetry}, {"dispatch", ReceiptDispatch}, {"continuation", ReceiptContinuation}, {"expiry", ReceiptExpiry},
	} {
		for _, identity := range []string{"named", "local", "absent"} {
			if identity == "absent" && op.kind != ReceiptStart {
				continue
			}
			t.Run(op.name+"-"+identity, func(t *testing.T) {
				req := receiptRequest(op.kind)
				caller := a
				if identity != "named" {
					req.AccountID = uuid.Nil
					req.Local = identity == "local"
					caller = local
				}
				want := []receiptLockPair{r}
				if op.kind != ReceiptStart {
					want = append(want, caller)
				}
				n, before := tr.snapshot()
				calls := 0
				effect := func(ctx context.Context, l ReceiptLockedTx) error {
					calls++
					_, qs := tr.snapshot()
					checkReceiptEntry(t, ctx, l, qs[len(before):], want)
					checkReceiptFree(t, observer, want, false)
					if err := insertReceiptMarker(ctx, l); err != nil {
						return err
					}
					checkReceiptMarkers(t, observer, 0)
					return nil
				}
				p, err := prepareReceiptLocks(req, effect, sha256.Sum256)
				if err != nil || p.opts != (pglock.Options{Name: "receipt", FnTimeout: 3 * time.Second, JitterTxPoll: true}) {
					t.Fatalf("prepared options %+v err %v", p.opts, err)
				}
				err = WithReceiptLocks(t.Context(), pool, req, effect)
				after, qs := tr.snapshot()
				if err != nil || calls != 1 || after != n+1 || qs[len(qs)-1].sql != "commit" {
					t.Errorf("result %v, calls %d, checkouts %d, trace %v", err, calls, after-n, qs[len(before):])
				}
				checkReceiptMarkers(t, observer, 1)
				checkReceiptFree(t, observer, want, true)
				if _, err := observer.Exec(t.Context(), "DELETE FROM receipt_markers"); err != nil {
					t.Fatal(err)
				}
			})
		}
	}
	req := receiptRequest(ReceiptRecover)
	t.Run("prepared-snapshot", func(t *testing.T) {
		// Block R once. A second derivation would now produce different
		// names, even though this call's prepared pairs must stay fixed.
		blocker, err := observer.Begin(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = blocker.Rollback(t.Context()) }()
		var held bool
		if err := blocker.QueryRow(t.Context(), receiptProbeSQL, r.hi, r.lo).Scan(&held); err != nil || !held {
			t.Fatalf("block R: held %v err %v", held, err)
		}
		n, before := tr.snapshot()
		draws, calls, rollbacks := 0, 0, 0
		digest := func(input []byte) [sha256.Size]byte {
			draws++
			if draws > 2 {
				return [sha256.Size]byte{}
			}
			return sha256.Sum256(input)
		}
		tr.end = func(q receiptQuery) {
			if q.sql == "rollback" {
				rollbacks++
				if err := blocker.Rollback(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
		}
		defer func() { tr.end = nil }()
		p, err := prepareReceiptLocks(req, func(ctx context.Context, l ReceiptLockedTx) error {
			calls++
			_, all := tr.snapshot()
			qs := all[len(before):]
			if len(qs) != 8 || qs[2].sql != receiptProbeSQL || !slices.Equal(qs[2].args, []any{r.hi, r.lo}) || qs[2].err != nil || qs[3].sql != "rollback" || qs[3].err != nil {
				t.Errorf("want R miss and rollback before fresh attempt, got %v", qs)
				return nil
			}
			checkReceiptEntry(t, ctx, l, qs[4:], []receiptLockPair{r, a})
			return nil
		}, digest)
		if err != nil || draws != 2 {
			t.Fatalf("preparation drew %d digests, error %v", draws, err)
		}
		err = executeReceiptLocks(t.Context(), pool, pglock.BudgetFor(pool), p)
		after, _ := tr.snapshot()
		if err != nil || draws != 2 || calls != 1 || rollbacks != 1 || after != n+2 {
			t.Errorf("prepared retry: err %v draws %d calls %d rollbacks %d checkouts %d", err, draws, calls, rollbacks, after-n)
		}
	})
	for _, fault := range []string{"cancel-after-final", "probe-error"} {
		t.Run(fault, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			n, before := tr.snapshot()
			fired, calls := false, 0
			tr.start = func(work context.Context, q receiptQuery) context.Context {
				if fault == "probe-error" && !fired && q.sql == receiptProbeSQL {
					fired = true
					child, stop := context.WithCancel(work)
					stop()
					return child
				}
				return work
			}
			tr.end = func(q receiptQuery) {
				if fault == "cancel-after-final" && q.sql == receiptProbeSQL && q.args[0] == a.hi && q.err == nil {
					fired = true
					cancel()
				}
			}
			defer func() { tr.start = nil; tr.end = nil }()
			err := WithReceiptLocks(ctx, pool, req, func(work context.Context, l ReceiptLockedTx) error {
				calls++
				return insertReceiptMarker(work, l)
			})
			after, all := tr.snapshot()
			qs := all[len(before):]
			if !fired || calls != 0 || after != n+1 || len(qs) < 4 || qs[len(qs)-1].sql != "rollback" {
				t.Fatalf("fault fired %t calls %d acquisitions %d trace %v", fired, calls, after-n, qs)
			}
			if fault == "cancel-after-final" {
				checkReceiptError(t, err, ErrReceiptLockUnavailable, context.Canceled)
			} else {
				if ctx.Err() != nil || len(qs) != 4 || qs[2].err == nil {
					t.Errorf("want one failed probe under live caller, got %v", qs)
				}
				checkReceiptError(t, err, ErrReceiptLockUnavailable)
			}
			checkReceiptMarkers(t, observer, 0)
			checkReceiptFree(t, observer, []receiptLockPair{r, a}, true)
		})
	}
	for _, name := range []string{"slot", "internal-limit"} {
		t.Run(name, func(t *testing.T) {
			// Simulate an independent contender synchronously, using the
			// original unmarked context. No goroutine needs parking.
			calls := 0
			effect := func(context.Context, ReceiptLockedTx) error { calls++; return nil }
			opts := pglock.Options{Name: "slot-holder", FnTimeout: timescale.D(8 * time.Second)}
			err := pglock.WithSessionLock(t.Context(), pool, pglock.BudgetFor(pool), 71, opts, func(context.Context) error {
				ctx, cancel := context.WithTimeout(t.Context(), timescale.D(6*time.Second))
				defer cancel()
				if name == "slot" {
					var stop context.CancelFunc
					ctx, stop = context.WithTimeout(ctx, min(timescale.D(50*time.Millisecond), time.Second))
					defer stop()
				}
				n, qs := tr.snapshot()
				start := time.Now()
				err := WithReceiptLocks(ctx, pool, req, effect)
				checkReceiptIdle(t, tr, n, len(qs), calls)
				if name == "slot" {
					checkReceiptError(t, err, ErrReceiptLockUnavailable, context.DeadlineExceeded)
				} else {
					if ctx.Err() != nil || time.Since(start) < 3*time.Second {
						t.Errorf("did not reach internal 3s limit under live caller: %v", ctx.Err())
					}
					checkReceiptError(t, err, ErrReceiptLockUnavailable)
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := WithReceiptLocks(t.Context(), pool, req, effect); err != nil || calls != 1 {
				t.Fatalf("after slot release: calls %d, err %v", calls, err)
			}
		})
	}
}

func TestReceiptLockStoreEquality(t *testing.T) {
	url := pgtest.NewURL(t)
	tr := &receiptTrace{}
	pool := receiptPool(t, url, 6, tr)
	observer := receiptObserver(t, url)
	ids := map[uuid.UUID]bool{}
	for _, tc := range []struct {
		name, repo, key string
		pair            receiptLockPair
	}{
		{"exact", "acme/widgets", "build-41", receiptLockPair{1379532565, 1976958324}},
		{"repo-case", "Acme/widgets", "build-41", receiptLockPair{1389135178, 486333653}},
		{"repo-edges", " acme/widgets ", "build-41", receiptLockPair{1385265689, -722813236}},
		{"key-case", "acme/widgets", "Build-41", receiptLockPair{1381085782, 1499623173}},
		{"composed", "café/雪", "clé 🐟", receiptLockPair{1380193277, -2146426762}},
		{"repo-decomposed", "cafe\u0301/雪", "clé 🐟", receiptLockPair{1386510709, 1872274873}},
		{"key-decomposed", "café/雪", "cle\u0301 🐟", receiptLockPair{1390248779, -1102582096}},
		{"interior-space", "café/雪", "clé  🐟", receiptLockPair{1382921479, -986546141}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := receiptRequest(ReceiptStart)
			req.Repo, req.Key = tc.repo, tc.key
			_, before := tr.snapshot()
			var id uuid.UUID
			err := WithReceiptLocks(t.Context(), pool, req, func(ctx context.Context, l ReceiptLockedTx) error {
				_, qs := tr.snapshot()
				checkReceiptEntry(t, ctx, l, qs[len(before):], []receiptLockPair{tc.pair})
				tx := l.Tx()
				if err := postgres.SetTenant(ctx, tx, req.AccountID.String()); err != nil {
					return err
				}
				if _, err := GetRunByIdempotencyKeyTx(ctx, tx, tc.repo, tc.key); !errors.Is(err, ErrNotFound) {
					t.Fatalf("distinct binding should miss before insert, got %v", err)
				}
				r, err := CreateRunTx(ctx, tx, CreateRunParams{Repo: tc.repo, WorkflowID: "change", WorkflowSHA: "abc", TriggerSource: TriggerCLI, IdempotencyKey: &tc.key})
				if err != nil {
					return err
				}
				id = r.ID
				found, err := GetRunByIdempotencyKeyTx(ctx, tx, tc.repo, tc.key)
				if err != nil || found.ID != id || found.Repo != tc.repo || found.IdempotencyKey == nil || *found.IdempotencyKey != tc.key {
					t.Fatalf("exact lookup failed for %s: %v", id, err)
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			var got uuid.UUID
			err = observer.QueryRow(t.Context(), "SELECT id FROM runs WHERE repo=$1 AND idempotency_key=$2", tc.repo, tc.key).Scan(&got)
			if err != nil || got != id || id == uuid.Nil || ids[got] {
				t.Fatalf("persisted ID %s err %v, want distinct %s", got, err, id)
			}
			ids[got] = true
		})
	}
}

func TestReceiptLockDecisionRollback(t *testing.T) {
	url := pgtest.NewURL(t)
	tr := &receiptTrace{}
	pool := receiptPool(t, url, 6, tr)
	observer := receiptObserver(t, url)
	receiptMarkers(t, observer)
	req := receiptRequest(ReceiptRecover)
	pairs := []receiptLockPair{{1379532565, 1976958324}, {1104557186, 1745548860}}
	type conflict struct{ code string }
	want := &conflict{"idempotency_key_conflict"}
	rollback := errors.New("private deliberate rollback")
	for _, name := range []string{"conflict", "failure", "cancel-at-tail", "commit"} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			n, before := tr.snapshot()
			calls := 0
			writer := func() (*conflict, error) {
				var decision *conflict
				err := WithReceiptLocks(ctx, pool, req, func(work context.Context, l ReceiptLockedTx) error {
					calls++
					if err := insertReceiptMarker(work, l); err != nil {
						t.Fatal(err)
					}
					switch name {
					case "conflict":
						decision = want
						return rollback
					case "failure":
						return errors.Join(errors.New("private failure"), pglock.ErrNestedLock, context.Canceled)
					case "cancel-at-tail":
						cancel()
					}
					return nil
				})
				if name == "conflict" || name == "failure" {
					checkReceiptError(t, err, ErrReceiptEffect)
					if errors.Is(err, rollback) {
						t.Error("private rollback error escaped")
					}
				}
				if decision != nil && errors.Is(err, ErrReceiptEffect) {
					return decision, nil
				}
				return nil, err
			}
			got, err := writer()
			var expected *conflict
			rows := 0
			switch name {
			case "conflict":
				expected = want
			case "failure":
				checkReceiptError(t, err, ErrReceiptEffect)
			case "cancel-at-tail":
				checkReceiptError(t, err, ErrReceiptCompletion)
			case "commit":
				rows = 1
			}
			if got != expected || ((name == "commit" || name == "conflict") && err != nil) {
				t.Errorf("writer decision %v err %v, want %v", got, err, expected)
			}
			after, all := tr.snapshot()
			rollbacks, commits := 0, 0
			for _, q := range all[len(before):] {
				switch q.sql {
				case "rollback":
					rollbacks++
				case "commit":
					commits++
				}
			}
			if after != n+1 || calls != 1 || rollbacks != 1-rows || commits != rows {
				t.Errorf("acquisitions %d calls %d rollbacks %d commits %d, want 1, 1, %d, %d", after-n, calls, rollbacks, commits, 1-rows, rows)
			}
			checkReceiptMarkers(t, observer, rows)
			checkReceiptFree(t, observer, pairs, true)
		})
	}
}
