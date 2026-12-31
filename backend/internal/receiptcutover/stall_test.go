package receiptcutover

import (
	"context"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

type stallTrial struct {
	name, code  string
	beforeBegin bool
	watchdog    error

	db     *fixture
	locks  []lockSample
	writer waitingRun
	before dbSnapshot
	holder *pgx.Conn
}

func TestCutoverStalledClient(t *testing.T) {
	// Prepare separate databases before arming any timers. Overlap only
	// the independent waits, including the second idle timeout needed
	// to reap a backend left in an aborted transaction after ERROR.
	trials := []stallTrial{
		{name: "lock_timeout", code: "55P03"},
		{name: "statement_timeout", code: "57014"},
		{name: "idle_session_timeout", code: "57P05", beforeBegin: true},
		{name: "idle_in_transaction_session_timeout", code: "25P03"},
		{name: "watchdog-advisory", watchdog: errAcquisition, beforeBegin: true},
		{name: "watchdog-runs", watchdog: errTotal},
	}
	for i := range trials {
		a := &trials[i]
		a.db = newFixture(t)
		a.locks = expectedLocks(t, a.db)
		if !a.beforeBegin {
			a.writer.oldRun = createOldRun(t, a.db.writer, "running")
		}
		a.before = snapshot(t, a.db)
		if a.name == "lock_timeout" {
			a.holder = a.db.connect(t)
			peerTransaction(t, a.holder)
			execSQL(t, a.holder, "SELECT * FROM public.receipt_cutover_observation")
		}
	}
	var checks []func(*testing.T)
	for i := range trials {
		checks = append(checks, trials[i].stall(t))
	}
	for i, check := range checks {
		t.Run(trials[i].name, check)
	}
}

// Use the production startup packet with no refresh statements. In server
// trials retain pgx's own dialer, without binding any client budget. In
// watchdog trials bind the real socket but make all server fuses much longer.
func (a *stallTrial) connect(t *testing.T, ctx context.Context) (*pgx.Conn, *budget, *sessionProbe) {
	t.Helper()
	cfg, key, err := migrationConfig(migrationURL(t, a.db))
	if err != nil || key != a.locks[0].key {
		t.Fatalf("wrong migration configuration or key: %v", err)
	}
	p := &sessionProbe{}
	p.factory().configure(cfg)
	dial := cfg.DialFunc
	s := &ownerSession{}
	window := cutoverWindow()
	server := window
	if a.watchdog != nil {
		server = 6 * window
		s.budget = startTestBudget(ctx, attempt{Acquisition: window, Total: 2 * window})
		t.Cleanup(s.close)
	}
	if err := s.arm(cfg, budgetWindow{remaining: server}); err != nil {
		t.Fatal(err)
	}
	if a.watchdog == nil {
		cfg.DialFunc = dial
	}
	// An equal statement timeout can mask lock_timeout. Give that one
	// competing timer a long fuse, leaving the setting under test intact.
	if a.name == "lock_timeout" {
		cfg.RuntimeParams["statement_timeout"] = strconv.FormatInt((6 * window).Milliseconds(), 10)
	}
	c, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("stall connection: %T", err)
	}
	if s.budget == nil {
		t.Cleanup(func() { closeSession(t, c) })
	} else {
		s.conn = c
	}
	row, err := readSession(ctx, c)
	want := int32(server.Milliseconds())
	waits := [4]int32{want, want, want, want}
	if a.name == "lock_timeout" {
		waits[3] *= 6
	}
	if err != nil || row.PID != c.PgConn().PID() || row.Waits != waits {
		t.Fatalf("%s first query: pid=%d waits=%v want=%v err=%v", a.name, row.PID, row.Waits, waits, err)
	}
	return c, s.budget, p
}

func (a *stallTrial) stall(t *testing.T) func(*testing.T) {
	t.Helper()
	window := cutoverWindow()
	ctx, cancel := context.WithTimeout(t.Context(), 4*window)
	t.Cleanup(cancel)
	c, b, probe := a.connect(t, ctx)
	pid := c.PgConn().PID()
	reader := a.db.reader
	key := a.locks[0].key
	execSQL(t, c, "SELECT pg_catalog.pg_advisory_lock($1::bigint)", key)
	held := []lockSample{a.locks[0]}
	if !a.beforeBegin {
		execSQL(t, c, "BEGIN")
		execSQL(t, c, "LOCK TABLE ONLY public.runs IN SHARE ROW EXCLUSIVE MODE")
		held = append(held, a.locks[2])
		if b != nil {
			if err := b.acquired(); err != nil {
				t.Fatal(err)
			}
		}
	}
	requireLocks(t, reader, pid, held...)
	var active *pendingSQL
	switch a.name {
	case "lock_timeout":
		active = startSQL(func() error {
			_, err := c.Exec(ctx, lastHeapLock)
			return err
		})
		t.Cleanup(func() { cancel(); active.join(t) })
		wait := waitForLock(t, ctx, reader, a.holder.PgConn().PID(), "AccessShareLock", active.done)
		if wait.pid != pid || wait.lockSample != a.locks[5] {
			t.Fatalf("missing active last-lock stall: %+v", wait)
		}
	case "statement_timeout":
		active = startSQL(func() error {
			_, err := c.Exec(ctx, "SELECT pg_catalog.pg_sleep($1)", (6 * window).Seconds())
			return err
		})
		t.Cleanup(func() { cancel(); active.join(t) })
		for {
			var sleeping bool
			err := reader.QueryRow(ctx, `SELECT state='active' AND wait_event IS NOT DISTINCT FROM 'PgSleep'
				FROM pg_stat_activity WHERE pid=$1`, pid).Scan(&sleeping)
			if err != nil {
				t.Fatalf("no active pg_sleep on %d: %v", pid, err)
			}
			if sleeping {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	var waiter *pendingSQL
	if a.beforeBegin {
		waiter = startSQL(func() error {
			_, err := a.db.writer.Exec(ctx, "SELECT pg_catalog.pg_advisory_xact_lock($1::bigint)", key)
			return err
		})
		t.Cleanup(func() { cancel(); waiter.join(t) })
		wait := waitForLock(t, ctx, reader, pid, "ExclusiveLock", waiter.done)
		if wait.pid != a.db.writer.PgConn().PID() || wait.lockSample != a.locks[0] {
			t.Fatalf("wrong advisory waiter: %+v", wait)
		}
	} else {
		a.writer.queue(t, ctx, a.db, reader, pid, a.locks[2])
		waiter = a.writer.write
	}
	if active == nil {
		want := "idle in transaction"
		if a.beforeBegin {
			want = "idle"
		}
		if got := value[string](t, reader, "SELECT state FROM pg_stat_activity WHERE pid=$1", pid); got != want {
			t.Fatalf("%s backend state=%s, want %s", a.name, got, want)
		}
	}
	// No more commands on the owner, including ROLLBACK or Close. Inspect
	// the unsolicited fatal response only after proving natural release.
	return func(t *testing.T) {
		if active != nil {
			requireTimeoutCode(t, active.join(t), "ERROR", a.code)
		}
		if b != nil {
			select {
			case <-b.done:
			case <-ctx.Done():
				t.Fatal("watchdog did not fire between statements")
			}
			if !errors.Is(b.failure, a.watchdog) || b.ctx.Err() == nil || probe.closes.Load() != 1 {
				t.Fatalf("watchdog cause=%v cancellation=%v closes=%d", b.failure, b.ctx.Err(), probe.closes.Load())
			}
		}
		if err := waiter.join(t); err != nil {
			t.Fatalf("waiter still blocked or failed: %v", err)
		}
		for {
			var gone bool
			err := reader.QueryRow(ctx, "SELECT NOT EXISTS (SELECT FROM pg_stat_activity WHERE pid=$1)", pid).Scan(&gone)
			if err != nil {
				t.Fatalf("backend %d did not exit before cleanup: %v", pid, err)
			}
			if gone {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		requireLocks(t, reader, pid)
		if b == nil {
			if probe.closes.Load() != 0 {
				t.Fatal("client closed the socket before the server timeout was read")
			}
			code := a.code
			if active != nil {
				code = "25P03"
			}
			_, err := c.PgConn().ReceiveMessage(ctx)
			requireTimeoutCode(t, err, "FATAL", code)
		}
		if a.beforeBegin {
			a.before.requireChanges(t, snapshot(t, a.db))
		} else {
			a.writer.check(t, a.db, a.before, false)
		}
	}
}

func requireTimeoutCode(t *testing.T, err error, severity, code string) {
	t.Helper()
	var pg *pgconn.PgError
	reason := map[string]string{
		"55P03": "canceling statement due to lock timeout",
		"57014": "canceling statement due to statement timeout",
		"57P05": "terminating connection due to idle-session timeout",
		"25P03": "terminating connection due to idle-in-transaction timeout",
	}
	if !errors.As(err, &pg) || pg.Severity != severity || pg.Code != code || pg.Message != reason[code] {
		t.Fatalf("expected server %s %s, got %v", severity, code, err)
	}
	t.Logf("server %s %s: %s", pg.Severity, pg.Code, pg.Message)
}
