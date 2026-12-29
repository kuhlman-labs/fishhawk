package run

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kuhlman-labs/fishhawk/backend/internal/pglock"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
)

// Leave the pool cold so the first checkout goes through the dial hook.
func receiptDialPool(t *testing.T, url string, tr *receiptTrace, configure func(*pgx.ConnConfig)) *pgxpool.Pool {
	t.Helper()
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		t.Fatal(err)
	}
	cfg.MaxConns = 4
	cfg.ConnConfig.Tracer = tr
	cfg.BeforeConnect = func(_ context.Context, c *pgx.ConnConfig) error {
		configure(c)
		return nil
	}
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// A four-connection pool has just one pglock slot. Prove both the slot
// and checkout were returned, without adding another marker.
func checkReceiptRecovery(t *testing.T, pool *pgxpool.Pool, discarded uint32) {
	t.Helper()
	// pgxpool destroys discarded connections asynchronously.
	deadline := time.Now().Add(timescale.D(5 * time.Second))
	for pool.Stat().AcquiredConns() != 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if n := pool.Stat().AcquiredConns(); n != 0 {
		t.Errorf("checkouts still held: %d", n)
	}
	ctx, cancel := context.WithTimeout(t.Context(), timescale.D(5*time.Second))
	defer cancel()
	var pid uint32
	err := WithReceiptLocks(ctx, pool, receiptRequest(ReceiptRecover), func(work context.Context, l ReceiptLockedTx) error {
		return l.Tx().QueryRow(work, "SELECT pg_backend_pid()").Scan(&pid)
	})
	if err != nil || pid == 0 || pid == discarded {
		t.Errorf("recovery PID %d, discarded PID %d, err %v", pid, discarded, err)
	}
}

// Like receiptcutover's commitWire, with pgx's lowercase simple Query.
// Only the first connection loses a reply. A replay would reach the server.
type receiptCommitWire struct {
	net.Conn
	query                        []byte
	pending, forwarded, withheld atomic.Bool
}

func (w *receiptCommitWire) Write(p []byte) (int, error) {
	if !bytes.Equal(p, w.query) {
		return w.Conn.Write(p)
	}
	w.pending.Store(true)
	n, err := w.Conn.Write(p)
	w.forwarded.Store(n == len(p))
	return n, err
}

func (w *receiptCommitWire) Read(p []byte) (int, error) {
	// Force a fragmented reply even on a local server.
	if w.pending.Load() && len(p) > 1 {
		p = p[:1]
	}
	n, err := w.Conn.Read(p)
	if n == 0 || !w.pending.Swap(false) {
		return n, err
	}
	// Decode the entire reply across arbitrary read boundaries, without
	// handing even the first byte of CommandComplete back to pgx.
	f := pgproto3.NewFrontend(io.MultiReader(bytes.NewReader(p[:n]), w.Conn), io.Discard)
	msg, err := f.Receive()
	tag, ok := msg.(*pgproto3.CommandComplete)
	if err != nil || !ok || string(tag.CommandTag) != "COMMIT" {
		return 0, io.ErrUnexpectedEOF
	}
	msg, err = f.Receive()
	ready, ok := msg.(*pgproto3.ReadyForQuery)
	if err != nil || !ok || ready.TxStatus != 'I' {
		return 0, io.ErrUnexpectedEOF
	}
	w.withheld.Store(true)
	return 0, io.EOF
}

func TestReceiptLockLostCommitReply(t *testing.T) {
	url := pgtest.NewURL(t)
	observer := receiptObserver(t, url)
	receiptMarkers(t, observer)
	query, err := (&pgproto3.Query{String: "commit"}).Encode(nil)
	if err != nil {
		t.Fatal(err)
	}
	wire := &receiptCommitWire{query: query}
	tr := &receiptTrace{}
	var wrapped atomic.Bool
	pool := receiptDialPool(t, url, tr, func(c *pgx.ConnConfig) {
		dial := c.DialFunc
		c.DialFunc = func(ctx context.Context, network, address string) (net.Conn, error) {
			conn, err := dial(ctx, network, address)
			if err != nil || wrapped.Swap(true) {
				return conn, err
			}
			wire.Conn = conn
			return wire, nil
		}
	})
	calls := 0
	err = WithReceiptLocks(t.Context(), pool, receiptRequest(ReceiptRecover), func(ctx context.Context, l ReceiptLockedTx) error {
		calls++
		return insertReceiptMarker(ctx, l)
	})
	n, qs := tr.snapshot()
	if !wire.forwarded.Load() || !wire.withheld.Load() {
		t.Errorf("COMMIT forwarded=%t, swallowed COMMIT and idle=%t", wire.forwarded.Load(), wire.withheld.Load())
	}
	if calls != 1 || n != 1 {
		t.Errorf("lost reply: effects=%d checkouts=%d, want one each", calls, n)
	}
	checkReceiptMarkers(t, observer, 1)
	checkReceiptError(t, err, ErrReceiptCompletion)
	checkReceiptFree(t, observer, []receiptLockPair{{1379532565, 1976958324}, {1104557186, 1745548860}}, true)
	if len(qs) == 0 || qs[0].pid == 0 {
		t.Fatal("missing transaction trace")
	}
	checkReceiptRecovery(t, pool, qs[0].pid)
}

// Fault only the first connection attempt, including any address fallbacks.
// A second checkout has a real, healthy database to talk to.
func receiptFailedCheckout(t *testing.T, url string, tr *receiptTrace, fault error, fired *atomic.Bool) *pgxpool.Pool {
	t.Helper()
	var first atomic.Bool
	return receiptDialPool(t, url, tr, func(c *pgx.ConnConfig) {
		if !first.Swap(true) {
			c.DialFunc = func(context.Context, string, string) (net.Conn, error) {
				fired.Store(true)
				return nil, fault
			}
		}
	})
}

func receiptStep(q receiptQuery) string {
	switch {
	case q.sql == "begin isolation level read committed":
		return "begin"
	case strings.HasPrefix(q.sql, "SET LOCAL "):
		return "setup"
	case receiptProbeMatches(q, receiptLockPair{1379532565, 1976958324}):
		return "R"
	case receiptProbeMatches(q, receiptLockPair{1104557186, 1745548860}):
		return "A"
	case q.sql == "INSERT INTO receipt_markers VALUES (1)":
		return "insert"
	default:
		return q.sql
	}
}

func TestReceiptLockOutcome(t *testing.T) {
	url := pgtest.NewURL(t)
	fixture := receiptObserver(t, url)
	receiptMarkers(t, fixture)
	pairs := []receiptLockPair{{1379532565, 1976958324}, {1104557186, 1745548860}}
	req := receiptRequest(ReceiptRecover)
	unavailable := ErrReceiptLockUnavailable
	const write = "begin setup R A insert "
	const busy = "begin setup R A rollback"
	panicValue := errors.New("private panic")
	for _, tc := range []struct {
		name            string
		steps           string // ! marks the only query allowed to fail
		category, cause error
		calls           int
	}{
		{"checkout", "", unavailable, nil, 0},
		{"begin", "begin!", unavailable, nil, 0},
		{"setup", "begin setup! rollback", unavailable, nil, 0},
		{"R", "begin setup R! rollback", unavailable, nil, 0},
		{"A", "begin setup R A! rollback", unavailable, nil, 0},
		{"rollback", busy + "!", unavailable, nil, 0},
		{"internal-limit", "begin setup R! rollback", unavailable, nil, 0},
		{"deadline", busy, unavailable, context.DeadlineExceeded, 0},
		{"cancel-after-rollback", busy, unavailable, context.Canceled, 0},
		{"cancel-after-probes", busy, unavailable, context.Canceled, 0},
		{"callback", write + "rollback", ErrReceiptEffect, nil, 1},
		{"callback-canceled", write + "rollback", ErrReceiptEffect, nil, 1},
		{"panic", write + "rollback", nil, nil, 1},
		{"cancel-at-tail", write + "rollback", ErrReceiptCompletion, nil, 1},
		{"rejected", write + "commit!", ErrReceiptCompletion, nil, 1},
		{"commit", write + "commit", nil, nil, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := fixture.Exec(t.Context(), "DELETE FROM receipt_markers"); err != nil {
				t.Fatal(err)
			}
			if tc.name == "rejected" {
				_, err := fixture.Exec(t.Context(), `CREATE TABLE valid_markers (v integer PRIMARY KEY);
ALTER TABLE receipt_markers ADD CONSTRAINT valid_marker FOREIGN KEY (v)
REFERENCES valid_markers(v) DEFERRABLE INITIALLY DEFERRED`)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					if _, err := fixture.Exec(context.Background(), "ALTER TABLE receipt_markers DROP CONSTRAINT valid_marker"); err != nil {
						t.Error(err)
					}
				})
			}
			tr := &receiptTrace{}
			var dialFailed atomic.Bool
			var pool *pgxpool.Pool
			if tc.name == "checkout" {
				pool = receiptFailedCheckout(t, url, tr, errors.New("checkout failure"), &dialFailed)
			} else {
				pool = receiptPool(t, url, 4, tr)
			}
			release := func() {}
			switch tc.name {
			case "deadline", "cancel-after-rollback", "rollback":
				release = blockReceiptPair(t, fixture, pairs[1])
			}
			timeout := timescale.D(12 * time.Second)
			if tc.name == "deadline" {
				timeout = min(timescale.D(250*time.Millisecond), 2*time.Second)
			}
			ctx, cancel := context.WithTimeout(t.Context(), timeout)
			defer cancel()
			n, before := tr.snapshot()
			fired := false
			tr.start = func(work context.Context, q receiptQuery) context.Context {
				if fired {
					return work
				}
				step := receiptStep(q)
				if tc.name == "internal-limit" && step == "R" {
					select {
					case <-work.Done():
						fired = work.Err() == context.DeadlineExceeded && ctx.Err() == nil
					case <-ctx.Done():
						t.Error("caller expired before internal pglock limit")
					}
				} else if tc.name == step && tc.calls == 0 {
					if work.Err() != nil || ctx.Err() != nil {
						t.Error("context already done before query fault")
					}
					fired = true
					child, stop := context.WithCancel(work)
					stop()
					return child
				}
				return work
			}
			tr.end = func(q receiptQuery) {
				if q.sql == "rollback" && tc.name == "rollback" {
					release()
				}
				if !fired && q.err == nil && ((tc.name == "cancel-after-rollback" && q.sql == "rollback") ||
					(tc.name == "cancel-after-probes" && receiptProbeMatches(q, pairs[1]))) {
					fired = true
					cancel()
				}
			}
			calls := 0
			var got error
			var caught any
			func() {
				defer func() { caught = recover() }()
				got = WithReceiptLocks(ctx, pool, req, func(work context.Context, l ReceiptLockedTx) error {
					calls++
					if err := insertReceiptMarker(work, l); err != nil {
						t.Errorf("marker insert: %v", err)
						return err
					}
					if calls > 1 {
						return nil // A replay after a callback fault could commit.
					}
					switch tc.name {
					case "callback":
						return errors.New("private callback failure")
					case "callback-canceled":
						return context.Canceled
					case "panic":
						panic(panicValue)
					case "cancel-at-tail":
						cancel()
					}
					return nil
				})
			}()
			release()
			tr.start, tr.end = nil, nil
			after, all := tr.snapshot()
			qs := all[len(before):]
			if calls != tc.calls {
				t.Errorf("effects=%d want %d", calls, tc.calls)
			}
			if tc.calls == 0 && tc.name != "deadline" && !fired && !dialFailed.Load() {
				t.Error("pre-effect fault did not fire")
			}
			if tc.name == "panic" {
				if caught != panicValue {
					t.Errorf("panic=%v, want original panic", caught)
				}
			} else if caught != nil {
				t.Errorf("unexpected panic: %v", caught)
			}
			switch {
			case tc.cause != nil:
				if ctx.Err() != tc.cause {
					t.Errorf("caller error %v, want %v", ctx.Err(), tc.cause)
				}
				checkReceiptError(t, got, tc.category, tc.cause)
			case tc.category != nil:
				if tc.name != "cancel-at-tail" && ctx.Err() != nil {
					t.Errorf("caller expired: %v", ctx.Err())
				}
				checkReceiptError(t, got, tc.category)
			case got != nil:
				t.Errorf("unexpected result: %v", got)
			}
			var steps []string
			for _, q := range qs {
				step := receiptStep(q)
				if !q.done {
					t.Errorf("unfinished query %v", q)
				}
				if q.err != nil {
					step += "!"
				}
				steps = append(steps, step)
			}
			if tc.name == "deadline" {
				// The deadline may interrupt a later attempt or its backoff.
				checkReceiptMiss(t, qs, pairs)
			} else if after-n != 1 || strings.Join(steps, " ") != tc.steps {
				t.Errorf("checkouts=%d steps=%v, want one checkout and %q", after-n, steps, tc.steps)
			}
			if tc.name == "rejected" && len(qs) > 0 {
				var pgErr *pgconn.PgError
				if !errors.As(qs[len(qs)-1].err, &pgErr) || pgErr.Code != "23503" || pgErr.ConstraintName != "valid_marker" {
					t.Errorf("expected deferred FK rejection at COMMIT, got %v", qs[len(qs)-1].err)
				}
			}
			wantRows := 0
			if tc.name == "commit" {
				wantRows = 1
			}
			reader := receiptObserver(t, url)
			checkReceiptMarkers(t, reader, wantRows)
			checkReceiptFree(t, reader, pairs, true)
			var discarded uint32
			if tc.name == "rollback" && len(qs) > 0 {
				discarded = qs[0].pid
			}
			checkReceiptRecovery(t, pool, discarded)
		})
	}
}

// This test temporarily replaces both process-wide log sinks.
func TestReceiptLockPrivacy(t *testing.T) {
	url := pgtest.NewURL(t)
	tr := &receiptTrace{}
	pool := receiptPool(t, url, 6, tr)
	req := ReceiptLockRequest{Kind: ReceiptRecover, Repo: "private/repo-" + uuid.NewString(), Key: "key-" + uuid.NewString(), AccountID: uuid.New()}
	outer := "outer-" + uuid.NewString()
	canaries := []string{req.Repo, req.Key, req.AccountID.String(), outer}
	raw := errors.New(strings.Join(canaries, " "))
	dialErr := errors.Join(raw, context.Canceled)
	callbackErr := errors.Join(fmt.Errorf("%w: %w", pglock.ErrNestedLock, raw), context.Canceled)
	var fired atomic.Bool
	badPool := receiptFailedCheckout(t, url, tr, dialErr, &fired)
	var logs bytes.Buffer
	oldLogger, oldWriter, oldFlags := slog.Default(), log.Writer(), log.Flags()
	defer func() {
		slog.SetDefault(oldLogger)
		log.SetOutput(oldWriter)
		log.SetFlags(oldFlags)
	}()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))

	checkText := func(text string) {
		for _, token := range canaries {
			if strings.Contains(text, token) {
				t.Errorf("private canary %q disclosed in %q", token, text)
			}
		}
	}
	var inspect func(error)
	inspect = func(err error) {
		if err == nil {
			return
		}
		checkText(err.Error())
		if err == raw || err == dialErr || err == callbackErr {
			t.Error("raw error reachable via unwrap")
		}
		switch e := err.(type) {
		case interface{ Unwrap() []error }:
			for _, child := range e.Unwrap() {
				inspect(child)
			}
		case interface{ Unwrap() error }:
			inspect(e.Unwrap())
		}
	}
	calls := 0
	effect := func(context.Context, ReceiptLockedTx) error {
		calls++
		return callbackErr
	}
	check := func(err error, want ...error) {
		t.Helper()
		checkReceiptError(t, err, want...)
		inspect(err)
	}
	invalid := req
	invalid.Local = true
	n, initial := tr.snapshot()
	check(WithReceiptLocks(t.Context(), pool, invalid, effect), ErrReceiptLockInvalid)
	checkReceiptIdle(t, tr, n, len(initial), calls)
	opts := pglock.Options{Name: outer, FnTimeout: timescale.D(5 * time.Second)}
	err := pglock.WithSessionLock(t.Context(), pool, pglock.BudgetFor(pool), 91, opts, func(ctx context.Context) error {
		n, before := tr.snapshot()
		check(WithReceiptLocks(ctx, pool, req, effect), ErrReceiptLockNested, pglock.ErrNestedLock)
		checkReceiptIdle(t, tr, n, len(before), calls)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	// Exclude the outer session helper's own bigint statements.
	_, before := tr.snapshot()
	check(WithReceiptLocks(t.Context(), badPool, req, effect), ErrReceiptLockUnavailable)
	if !fired.Load() || calls != 0 {
		t.Errorf("dial fault=%t, premature effects=%d", fired.Load(), calls)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	completed := 0
	tr.end = func(q receiptQuery) {
		if strings.Contains(q.sql, "advisory") && q.err == nil {
			completed++
			if completed == 2 {
				cancel()
			}
		}
	}
	check(WithReceiptLocks(ctx, pool, req, effect), ErrReceiptLockUnavailable, context.Canceled)
	tr.end = nil
	if ctx.Err() != context.Canceled || calls != 0 {
		t.Errorf("caller error=%v, premature effects=%d", ctx.Err(), calls)
	}
	check(WithReceiptLocks(t.Context(), pool, req, effect), ErrReceiptEffect)
	if calls != 1 {
		t.Errorf("callback entries=%d, want one", calls)
	}

	_, all := tr.snapshot()
	probes := 0
	for _, q := range all[len(before):] {
		checkText(q.sql)
		checkText(fmt.Sprint(q.args))
		if !strings.Contains(q.sql, "advisory") {
			continue
		}
		probes++
		if q.sql != receiptProbeSQL || len(q.args) != 2 {
			t.Errorf("unexpected receipt lock SQL or arguments: %q %v", q.sql, q.args)
			continue
		}
		for _, arg := range q.args {
			if _, ok := arg.(int32); !ok {
				t.Errorf("lock argument type %T, want int32", arg)
			}
		}
	}
	if probes != 4 {
		t.Errorf("got %d probes, want two pairs per request", probes)
	}
	if logs.Len() != 0 {
		t.Errorf("unexpected helper logs: %s", logs.String())
	}
}
