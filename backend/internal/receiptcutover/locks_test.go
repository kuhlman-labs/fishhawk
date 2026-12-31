package receiptcutover

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/golang-migrate/migrate/v4/database"
	"github.com/jackc/pgx/v5"

	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
)

// Independent of the owner's SQL and startup search path. Resolve OIDs
// before introducing contention, as in postgres/receipt_cutover_lock_test.go.
func expectedLocks(t *testing.T, db *fixture) []lockSample {
	t.Helper()
	id, err := database.GenerateAdvisoryLockId("/"+db.reader.Config().Database, "public", "schema_migrations")
	if err != nil {
		t.Fatal(err)
	}
	key, err := strconv.ParseInt(id, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	oid := func(table string) uint32 {
		return value[uint32](t, db.reader, "SELECT $1::text::regclass::oid", "public."+table)
	}
	return []lockSample{
		{key: key, mode: "ExclusiveLock"},
		{relation: oid("schema_migrations"), mode: "ShareLock"},
		{relation: oid("runs"), mode: "ShareRowExclusiveLock"},
		{relation: oid("operator_action_receipts"), mode: "ShareRowExclusiveLock"},
		{relation: oid("run_terminal_clocks"), mode: "AccessExclusiveLock"},
		{relation: oid("receipt_cutover_observation"), mode: "AccessExclusiveLock"},
	}
}

type lockTrial struct {
	sessionProbe
	s            *ownerSession
	tx           pgx.Tx
	cancelAt     int
	clock        trialClock
	installation *trialCompletion
}

// Cancel only the selected pgx operation, leaving the budget and the
// underlying server live so a forbidden next statement would be observable.
func (a *lockTrial) TraceQueryStart(ctx context.Context, c *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	ctx = a.sessionProbe.TraceQueryStart(ctx, c, d)
	if len(a.queries) == a.cancelAt {
		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(ctx)
		cancel()
	}
	return ctx
}

func newLockTrial(t *testing.T, db *fixture, read func() clockSample) *lockTrial {
	t.Helper()
	_, c := sessionClaim(t, db)
	return openLockTrial(t, db, c, read)
}

func openLockTrial(t *testing.T, db *fixture, c claimedAttempt, read func() clockSample) *lockTrial {
	t.Helper()
	a := &lockTrial{clock: trialClock{read: read}}
	b := a.clock.start(t.Context(), c.attempt)
	a.configure = func(cfg *pgx.ConnConfig) { cfg.Tracer = a }
	s, err := a.factory().open(migrationURL(t, db), c, b)
	if err != nil {
		t.Fatalf("%v%s", err, a.clock.diagnostic(b))
	}
	a.s = s
	t.Cleanup(func() {
		cleanupSession(t, s.conn.IsClosed(), func() error { return s.release(a.tx) })
		if t.Failed() {
			if a.installation != nil {
				t.Log(a.installation)
			}
			if detail := a.clock.diagnostic(b); detail != "" {
				t.Logf("%v%s", errClock, detail)
			}
		}
	})
	return a
}

type cleanupReporter interface {
	Failed() bool
	Error(...any)
	Log(...any)
}

func cleanupSession(t cleanupReporter, closed bool, release func() error) {
	if closed {
		return
	}
	failed := t.Failed()
	if err := release(); err != nil {
		if failed {
			t.Log("follow-up rollback after earlier failure:", err)
		} else {
			t.Error(err)
		}
	}
}

func (a *lockTrial) acquire() error {
	var err error
	a.tx, err = a.s.acquire()
	return err
}

func (a *lockTrial) finish(t *testing.T, db *fixture) {
	t.Helper()
	err := a.s.release(a.tx)
	requireSessionExit(t, db, a.s)
	if err != nil || a.tx == nil || lastQuery(a.queries) != "rollback" {
		t.Fatalf("expected explicit owner rollback, got %v statements=%d", err, len(a.queries))
	}
	requireLocks(t, db.reader, a.s.identity.PID)
}

// Release the blocker and join even if the live assertion fails.
func acquireBehind(t *testing.T, db *fixture, a *lockTrial, blocker uint32, held string, release func(), inspect func(lockWait)) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), timescale.D(5*time.Second))
	defer cancel()
	p := startSQL(a.acquire)
	defer p.join(t)
	defer release()
	inspect(waitForLock(t, ctx, db.reader, blocker, held, p.done))
	release()
	if err := p.join(t); err != nil {
		t.Fatalf("acquisition after release: %v", err)
	}
}

func TestCutoverLockOrder(t *testing.T) {
	db := newFixture(t)
	want := expectedLocks(t, db)
	before := snapshot(t, db)
	for i, tc := range []struct{ name, hold, held string }{
		{"migration", "SELECT pg_advisory_xact_lock($1::bigint)", "ExclusiveLock"},
		{"schema_migrations", "LOCK TABLE ONLY public.schema_migrations IN ROW EXCLUSIVE MODE", "RowExclusiveLock"},
		{"runs", "LOCK TABLE ONLY public.runs IN ROW EXCLUSIVE MODE", "RowExclusiveLock"},
		{"operator_action_receipts", "LOCK TABLE ONLY public.operator_action_receipts IN ROW EXCLUSIVE MODE", "RowExclusiveLock"},
		{"run_terminal_clocks", "LOCK TABLE ONLY public.run_terminal_clocks IN ACCESS SHARE MODE", "AccessShareLock"},
		{"receipt_cutover_observation", "LOCK TABLE ONLY public.receipt_cutover_observation IN ACCESS SHARE MODE", "AccessShareLock"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newLockTrial(t, db, readClock)
			pid := a.s.identity.PID
			peer, release := peerTransaction(t, db.writer)
			var args []any
			if i == 0 {
				args = []any{want[0].key}
			}
			if _, err := peer.Exec(t.Context(), tc.hold, args...); err != nil {
				t.Fatal(err)
			}
			acquireBehind(t, db, a, db.writer.PgConn().PID(), tc.held, release, func(w lockWait) {
				if w.pid != pid || w.lockSample != want[i] {
					t.Fatalf("wrong wait %+v, want pid=%d %+v behind %s", w, pid, want[i], tc.held)
				}
				requireLocks(t, db.reader, pid, want[:i]...)
				if a.s.budget.acquisitionEvidence().Complete {
					t.Fatal("completed acquisition with a lock pending")
				}
			})
			requireLocks(t, db.reader, pid, want...)
			if err := a.s.recheck(a.tx); err != nil {
				t.Fatal(err)
			}
			a.finish(t, db)
		})
	}
	t.Run("covered-install", func(t *testing.T) {
		a := newLockTrial(t, db, readClock)
		start := time.Now()
		if err := a.acquire(); err != nil {
			t.Fatal(err)
		}
		t.Logf("uncontended acquisition=%s", time.Since(start))
		// Every operation has a fresh wait refresh and a bounded context.
		q := a.queries
		if len(q) != 15 || q[2] != "SELECT pg_catalog.pg_advisory_lock($1::bigint)" || q[4] != "begin isolation level read committed" {
			t.Fatalf("expected session lock before READ COMMITTED, got %v", q)
		}
		for i := 1; i < len(q); i += 2 {
			if q[i] != refreshQuery || a.deadlineAt(i).IsZero() || a.deadlineAt(i+1).IsZero() ||
				(i > 3 && !strings.HasPrefix(q[i+1], "LOCK TABLE ONLY public.")) {
				t.Fatalf("missing bounded refresh or ONLY at step %d: %v", i, q)
			}
		}
		pid := a.s.identity.PID
		requireLocks(t, db.reader, pid, want...)
		// Exercise the actual lock requirements without depending on a
		// later installer. These changes must never escape this transaction.
		start = time.Now()
		for _, sql := range []string{
			"ALTER TABLE public.receipt_cutover_observation DROP CONSTRAINT receipt_cutover_observation_inert",
			barrierProbes()[2].insert,
			"ALTER TABLE public.run_terminal_clocks DROP CONSTRAINT run_terminal_clocks_inert",
			`CREATE TRIGGER track_terminal AFTER INSERT OR UPDATE ON public.runs
			 FOR EACH ROW EXECUTE FUNCTION public.fishhawk_track_run_terminal_clock()`,
		} {
			if _, err := a.tx.Exec(t.Context(), sql, pgx.NamedArgs{"tip": a.s.claim.Release.Migration}); err != nil {
				t.Fatal(err)
			}
			checkGranted(t, db.reader, pid, true, want)
		}
		t.Logf("rollback-only install SQL including lock samples=%s", time.Since(start))
		if err := rollbackSession(a.tx); err != nil {
			t.Fatal(err)
		}
		a.tx = nil
		requireLocks(t, db.reader, pid, want[0])
		if err := a.s.release(nil); err != nil {
			t.Fatal(err)
		}
		requireSessionExit(t, db, a.s)
	})
	t.Run("errors", func(t *testing.T) { checkLockFailures(t, db) })
	before.requireChanges(t, snapshot(t, db))
}

func TestCutoverDrain(t *testing.T) {
	db := newFixture(t)
	want := expectedLocks(t, db)
	run := createOldRun(t, db.writer, "running")
	before := snapshot(t, db)
	older := db.connect(t)
	a := newLockTrial(t, db, readClock)
	ctx, cancel := context.WithTimeout(t.Context(), timescale.D(10*time.Second))
	defer cancel()

	// Stop the older autocommit UPDATE in RETURNING after it wrote the
	// tuple. Its natural completion commits the edit. All explicit
	// transactions, including the cutover and queued writer, roll back.
	latch := db.connect(t)
	_, unlock := peerTransaction(t, latch)
	execSQL(t, latch, "SELECT pg_advisory_xact_lock(-1::bigint)")
	first := startSQL(func() error {
		_, err := older.Exec(ctx, `UPDATE public.runs SET state='succeeded' WHERE id=$1
			RETURNING pg_advisory_xact_lock(-1::bigint)`, run.ID)
		return err
	})
	defer first.join(t)
	defer unlock()
	w := waitForLock(t, ctx, db.reader, latch.PgConn().PID(), "ExclusiveLock", first.done)
	if w.pid != older.PgConn().PID() || w.key != -1 || w.mode != "ExclusiveLock" {
		t.Fatalf("missing older writer at RETURNING: %+v", w)
	}
	const state = "SELECT state FROM public.runs WHERE id=$1"
	acquireBehind(t, db, a, older.PgConn().PID(), "RowExclusiveLock", unlock, func(w lockWait) {
		if w.pid != a.s.identity.PID || w.lockSample != want[2] ||
			value[string](t, db.reader, state, run.ID) != "running" {
			t.Fatalf("did not drain uncommitted writer: %+v", w)
		}
		requireLocks(t, db.reader, w.pid, want[:2]...)
	})
	if err := first.join(t); err != nil {
		t.Fatal(err)
	}
	if value[string](t, a.s.conn, state, run.ID) != "succeeded" {
		t.Fatal("locked transaction missed committed peer change")
	}
	const visible = "SELECT json_build_array(xmin,r)::text FROM public.runs r WHERE id=$1"
	committed := value[string](t, db.reader, visible, run.ID)
	younger, rollback := peerTransaction(t, db.writer)
	next := startSQL(func() error {
		_, err := younger.Exec(ctx, "UPDATE public.runs SET state='running' WHERE id=$1", run.ID)
		return err
	})
	defer next.join(t)
	defer func() {
		if !a.s.conn.IsClosed() {
			a.finish(t, db)
		}
	}()
	w = waitForLock(t, ctx, db.reader, a.s.identity.PID, want[2].mode, next.done)
	if w.pid != db.writer.PgConn().PID() || w.relation != want[2].relation || w.mode != "RowExclusiveLock" {
		t.Fatalf("new writer did not queue on cutover: %+v", w)
	}
	a.finish(t, db)
	if err := next.join(t); err != nil {
		t.Fatal(err)
	}
	if value[string](t, db.writer, state, run.ID) != "running" {
		t.Fatal("queued writer made no progress after rollback")
	}
	rollback()
	if value[string](t, db.reader, visible, run.ID) != committed {
		t.Fatal("queued writer changed the committed run or its xmin")
	}
	before.requireChanges(t, snapshot(t, db), "runs")
}

func checkLockFailures(t *testing.T, db *fixture) {
	for _, tc := range []struct {
		name string
		at   int // sessionProbe counts from the first startup read
		want string
	}{
		{"advisory-refresh", 2, "cutover wait refresh failed"},
		{"advisory", 3, "cutover lock failed: SELECT pg_catalog.pg_advisory_lock($1::bigint)"},
		{"begin-refresh", 4, "cutover wait refresh failed"},
		{"begin", 5, "cutover begin failed"},
		{"table-refresh", 6, "cutover wait refresh failed"},
		{"table", 7, "cutover lock failed: LOCK TABLE ONLY public.schema_migrations IN SHARE MODE"},
		{"last", 15, "cutover lock failed: LOCK TABLE ONLY public.receipt_cutover_observation IN ACCESS EXCLUSIVE MODE"},
		{"rollback", 16, "cutover rollback unconfirmed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := snapshot(t, db)
			a := newLockTrial(t, db, readClock)
			a.cancelAt = tc.at
			err := a.acquire()
			if tc.name == "rollback" {
				if err != nil {
					t.Fatal(err)
				}
				err = a.s.release(a.tx)
			} else if err == nil {
				// Witness an incorrectly admitted next query before rollback
				// can hide it, even if the transaction itself is broken.
				_, _ = a.s.conn.Exec(t.Context(), "SELECT 1")
			}
			if err == nil || err.Error() != tc.want || len(a.queries) != tc.at {
				t.Fatalf("want %q at SQL %d, got %v after %d statements", tc.want, tc.at, err, len(a.queries))
			}
			if tc.name != "rollback" {
				if a.s.budget.acquisitionEvidence().Complete || (a.tx != nil) != (tc.at > 5) {
					t.Fatalf("incorrect completion or rollback handle at SQL %d", tc.at)
				}
				if err := a.s.release(a.tx); err != nil {
					t.Fatal(err)
				}
				if a.tx != nil && lastQuery(a.queries) != "rollback" {
					t.Fatal("missing rollback after partial acquisition")
				}
			}
			requireSessionExit(t, db, a.s)
			before.requireChanges(t, snapshot(t, db))
		})
	}
}

func TestCutoverLastLock(t *testing.T) {
	// Keep both clock domains fixed from the start, including connect.
	frozenClock := func() func() clockSample {
		initial := readClock()
		return func() clockSample { return initial }
	}
	db := newFixture(t)
	want := expectedLocks(t, db)
	t.Run("reply", func(t *testing.T) {
		before := snapshot(t, db)
		a := newLockTrial(t, db, frozenClock())
		b := a.s.budget
		first := b.acquisitionEvidence()
		// Give the penultimate and final replies distinct readings. A
		// premature sample stays visible even if re-entering acquisition
		// cleared Complete before the observer saw the last wait.
		elapsed := a.s.claim.Acquisition / 2
		a.afterQuery = func() {
			sql := lastQuery(a.queries)
			switch {
			case strings.HasPrefix(sql, "LOCK TABLE ONLY public.run_terminal_clocks "):
				a.clock.atElapsed(b, elapsed/2)
			case strings.HasPrefix(sql, "LOCK TABLE ONLY public.receipt_cutover_observation "):
				a.clock.atElapsed(b, elapsed)
			}
		}
		_, release := peerTransaction(t, db.writer)
		execSQL(t, db.writer, "SELECT * FROM public.receipt_cutover_observation")
		acquireBehind(t, db, a, db.writer.PgConn().PID(), "AccessShareLock", release, func(w lockWait) {
			if w.pid != a.s.identity.PID || w.lockSample != want[5] || b.acquisitionEvidence() != first || first.Complete {
				t.Fatalf("wrong final wait or premature evidence: %+v %+v", w, b.acquisitionEvidence())
			}
			requireLocks(t, db.reader, w.pid, want[:5]...)
		})
		if got := b.acquisitionEvidence(); !got.Complete || got.Started != first.Started || got.Elapsed != elapsed {
			t.Fatalf("missing final reply upper bound: %+v, want %s", got, elapsed)
		}
		requireLocks(t, db.reader, a.s.identity.PID, want...)
		a.finish(t, db)
		before.requireChanges(t, snapshot(t, db))
	})

	for _, name := range []string{"timely-upgrade", "late-request", "late-reply", "late-intermediate"} {
		t.Run(name, func(t *testing.T) {
			before := snapshot(t, db)
			a := newLockTrial(t, db, frozenClock())
			if err := a.acquire(); err != nil {
				t.Fatal(err)
			}
			b := a.s.budget
			previous := b.acquisitionEvidence()
			if !previous.Complete {
				t.Fatal("missing original acquisition evidence")
			}
			const upgrade = "LOCK TABLE ONLY public.runs IN ACCESS EXCLUSIVE MODE"
			count := len(a.queries)
			limit := a.s.claim.Acquisition
			if name == "late-request" {
				a.clock.atElapsed(b, limit)
			}
			a.afterQuery = func() {
				if lastQuery(a.queries) == upgrade {
					if name == "timely-upgrade" {
						a.clock.atElapsed(b, limit/2)
					} else {
						a.clock.atElapsed(b, limit)
					}
				}
			}
			err := a.s.takeLock(a.tx, upgrade, name != "late-intermediate")
			e := b.acquisitionEvidence()
			if name == "timely-upgrade" {
				if err != nil || !e.Complete || e.Started != previous.Started || e.Elapsed != limit/2 || e.Elapsed <= previous.Elapsed {
					t.Fatalf("missing updated upper bound: %+v, err=%v", e, err)
				}
				requireLocks(t, db.reader, a.s.identity.PID, append(want, lockSample{relation: want[2].relation, mode: "AccessExclusiveLock"})...)
				a.finish(t, db)
			} else {
				if name != "late-request" {
					count += 2 // refresh and the upgrade itself
				}
				if !errors.Is(err, errAcquisition) || len(a.queries) != count || e.Complete ||
					e.Started != previous.Started || e.Elapsed != previous.Elapsed {
					t.Fatalf("late upgrade: err=%v SQL=%d want %d evidence=%+v", err, len(a.queries), count, e)
				}
				if _, err := b.installing(); !errors.Is(err, errPhase) {
					t.Fatalf("installation allowed after late upgrade: %v", err)
				}
				// Deadline expiry can close the socket before ROLLBACK.
				t.Logf("rollback after expiry: %v", a.s.release(a.tx))
				requireSessionExit(t, db, a.s)
			}
			before.requireChanges(t, snapshot(t, db))
		})
	}
}

type cleanupLog struct {
	failed          bool
	logged, problem string
}

func (l *cleanupLog) Failed() bool      { return l.failed }
func (l *cleanupLog) Log(args ...any)   { l.logged = strings.TrimSpace(fmt.Sprintln(args...)) }
func (l *cleanupLog) Error(args ...any) { l.problem = fmt.Sprint(args...); l.failed = true }

func checkTrialCleanup(t *testing.T) {
	lost := errors.New("rollback unconfirmed")
	for _, tc := range []struct {
		name            string
		failed          bool
		err             error
		logged, problem string
	}{
		{"follow-up", true, lost, "follow-up rollback after earlier failure: rollback unconfirmed", ""},
		{"standalone", false, lost, "", "rollback unconfirmed"},
		{"success", false, nil, "", ""},
		{"after-failure", true, nil, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log := &cleanupLog{failed: tc.failed}
			calls := 0
			release := func() error { calls++; return tc.err }
			cleanupSession(log, false, release)
			cleanupSession(log, true, release)
			if calls != 1 || log.logged != tc.logged || log.problem != tc.problem || log.failed != (tc.failed || tc.err != nil) {
				t.Errorf("releases=%d report=%+v", calls, log)
			}
		})
	}
}
