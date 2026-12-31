package receiptcutover

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/kuhlman-labs/fishhawk/backend/internal/postgres"
	rundb "github.com/kuhlman-labs/fishhawk/backend/internal/run/db"
	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
)

// Keep the returned pair intact, including any deferred rollback error.
// A driver publishes this once. Cleanup may run after a failed live witness,
// so it must never consult a partially populated trial.
type trialCompletion struct {
	outcome outcome
	err     error
	clock   string
}

func (c trialCompletion) String() string {
	return fmt.Sprintf("outcome=%s error=%v%s", c.outcome, c.err, c.clock)
}

// After the first sample, budget.mu serializes reads by owner and watchdog.
// A failed budget takes no more samples. Report monotonic offsets from the
// first instant since Go does not expose an absolute monotonic timestamp.
type trialClock struct {
	read, underlying func() clockSample
	prev, last       clockSample
}

func (c *trialClock) start(ctx context.Context, v attempt) *budget {
	project := newTestReader(c.underlying, nil)
	return startBudgetWithClock(ctx, v, func() clockSample {
		// An explicit script can take over even after the initial read.
		read := c.read
		if read == nil {
			read = project
		}
		now := read()
		c.prev, c.last = c.last, now
		return now
	})
}

// Keep scripted advances inside the same recorder as ordinary reads.
func (c *trialClock) atElapsed(b *budget, elapsed time.Duration) {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.evidence.Started.Add(elapsed)
	c.read = func() clockSample { return clockSample{certain: true, instant: now, wall: now.Round(0)} }
}

func (c *trialClock) diagnostic(b *budget) string {
	if b == nil {
		return ""
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if !errors.Is(b.failure, errClock) {
		return ""
	}
	sample := func(s clockSample) string {
		return fmt.Sprintf("wall=%+dns monotonic=%+dns certain=%t", s.wall.UnixNano(), s.instant.Sub(b.evidence.Started).Nanoseconds(), s.certain)
	}
	return fmt.Sprintf(" previous=(%s) current=(%s) delta=(wall=%+dns monotonic=%+dns)",
		sample(c.prev), sample(c.last), c.last.wall.Sub(c.prev.wall).Nanoseconds(), c.last.instant.Sub(c.prev.instant).Nanoseconds())
}

// As in trialBudget, synctest supplies one virtual clock for both domains.
func virtualReading() clockSample {
	now := time.Now()
	return clockSample{certain: true, instant: now, wall: now}
}

func lastQuery(queries []string) string {
	if len(queries) == 0 {
		return ""
	}
	return queries[len(queries)-1]
}

// Treat a missing deadline like the zero deadline recorded for an
// unbounded context. Never index a trace on the strength of its SQL alone.
func (p *sessionProbe) deadlineAt(i int) time.Time {
	if i < 0 || i >= len(p.deadlines) {
		return time.Time{}
	}
	return p.deadlines[i]
}

type traceReporter interface {
	Helper()
	Fatalf(string, ...any)
}

// Keep all wiring local to a single call, including the external ledger,
// transport counters and independent witness of the connected backend.
type driverTrial struct {
	*claimFixture
	sessionProbe
	completed atomic.Pointer[trialCompletion]
	clock     trialClock
	driver    driver
	dsn       string
	b         *budget
	id        sessionIdentity
	proofs    int
	started   time.Time
	verified  func(sessionIdentity, time.Time)
}

func newDriverTrial(t *testing.T, db *fixture) *driverTrial {
	t.Helper()
	_, tip := migrationSource(t)
	a := &driverTrial{claimFixture: newClaimFixture(t, db, tip), driver: newDriver(), dsn: migrationURL(t, db)}
	a.driver.start = a.clock.start
	t.Cleanup(func() {
		if done := a.completed.Load(); t.Failed() && done != nil {
			t.Logf("driver trial %p: %s", a, done)
		}
	})
	a.driver.source = a.src
	a.driver.sessions = a.factory()
	a.proof.Owner = a
	return a
}

func (a *driverTrial) History(ctx context.Context, service string) (history, error) {
	return a.owner.History(ctx, service)
}

func (a *driverTrial) VerifyService(ctx context.Context, service string, id sessionIdentity) error {
	if err := a.owner.VerifyService(ctx, service, id); err != nil {
		return err
	}
	a.id = id
	a.proofs++
	if a.verified != nil {
		a.verified(id, a.started)
		a.verified = nil // The locked recheck is a separate proof.
	}
	return nil
}

func (a *driverTrial) run(ctx context.Context) (result, error) {
	d := a.driver
	start := d.start
	d.start = func(ctx context.Context, v attempt) *budget {
		a.b = start(ctx, v)
		a.started = a.b.acquisitionEvidence().Started
		return a.b
	}
	r, err := d.run(ctx, a.dsn, a.input, a.proof)
	a.completed.Store(&trialCompletion{r.Outcome, err, a.clock.diagnostic(a.b)})
	return r, err
}

func (a *driverTrial) exitSession(t traceReporter) *ownerSession {
	t.Helper()
	if a.b == nil {
		t.Fatalf("driver returned without a budget: %s", a.completed.Load())
	}
	return &ownerSession{budget: a.b, identity: a.id}
}

func (a *driverTrial) checkExit(t *testing.T, db *fixture, r result, complete bool, commits, rollbacks int) {
	t.Helper()
	requireSessionExit(t, db, a.exitSession(t))
	requireLocks(t, db.reader, a.id.PID)
	a.checkCounters(t)
	ev := r.Acquisition
	if r.PID == 0 || r.PID != a.id.PID || r.BackendStart.IsZero() || !r.BackendStart.Equal(a.id.BackendStart) ||
		ev.Started.IsZero() || ev != a.b.acquisitionEvidence() || ev.Complete != complete ||
		(complete && (ev.Elapsed <= 0 || ev.Elapsed >= min(a.want.Total, a.want.Acquisition))) {
		t.Fatalf("lost connection or acquisition evidence: pid=%d start=%v acquisition=%+v, %s", r.PID, r.BackendStart, ev, a.completed.Load())
	}
	state, err := a.auth.ledger(nil)
	stored := state.Consumed[a.want.ObservationID]
	if err != nil || !stored.Consumed || !stored.Unresolved || stored.Attempt != a.want || state.Last[a.want.Service] != a.want.ObservationID {
		t.Fatalf("missing durable unresolved consumption: %v, %s", err, a.completed.Load())
	}
	a.checkTerminal(t, ev.Started.Add(a.want.Total), commits, rollbacks)
}

func (a *driverTrial) checkCounters(t traceReporter) {
	t.Helper()
	if a.dials.Load() != 1 || a.closes.Load() != 1 || a.auth.claims.Load() != 1 || a.auth.grants.Load() != 1 {
		t.Fatalf("dials=%d closes=%d claims=%d grants=%d, %s", a.dials.Load(), a.closes.Load(), a.auth.claims.Load(), a.auth.grants.Load(), a.completed.Load())
	}
}

func (a *driverTrial) checkTerminal(t traceReporter, deadline time.Time, commits, rollbacks int) {
	t.Helper()
	var sent, undone int
	for i, q := range a.queries {
		switch strings.ToUpper(q) {
		case "COMMIT":
			sent++
			if i != len(a.queries)-1 || i < 2 || a.queries[i-2] != installedQuery || a.queries[i-1] != refreshQuery ||
				a.deadlineAt(i).IsZero() || a.deadlineAt(i).After(deadline) {
				t.Fatalf("COMMIT must follow bounded final check and be the last call on the original deadline: index=%d of %d, %s", i+1, len(a.queries), a.completed.Load())
			}
		case "ROLLBACK":
			undone++
		}
	}
	if sent != commits || undone != rollbacks {
		t.Fatalf("COMMIT calls=%d ROLLBACK calls=%d, want %d/%d, %s", sent, undone, commits, rollbacks, a.completed.Load())
	}
}

func requireOutcome(t *testing.T, r result, err error, want outcome, problem string) {
	t.Helper()
	checkOutcome(t, r, err, want, problem)
}

func checkOutcome(t traceReporter, r result, err error, want outcome, problem string) {
	t.Helper()
	got := ""
	if err != nil {
		got = err.Error()
	}
	if r.Outcome != want || got != problem {
		t.Fatalf("%s, want %s %q", trialCompletion{outcome: r.Outcome, err: err}, want, problem)
	}
}

// The observer reads only committed state. Bracket the observation with
// database time and compare both xmins to exclude two separate commits.
func (a *driverTrial) checkPublished(t *testing.T, db *fixture, lower time.Time) {
	t.Helper()
	c := db.connect(t)
	if !value[bool](t, c, `SELECT (SELECT count(*) FROM public.receipt_cutover_observation)=1
		AND count(*)=1 AND bool_and(o.singleton AND o.database_service=$1 AND o.migration_version=$2
		 AND o.observation_id=$3 AND o.backend_pid=$4 AND o.backend_start=$5
		 AND o.observed_at BETWEEN $6 AND clock_timestamp() AND o.xmin=g.xmin
		 AND g.tgtype=21 AND g.tgenabled='O' AND g.tgqual IS NULL AND g.tgattr::text=''
		 AND g.tgnargs=0 AND NOT g.tgisinternal
		 AND g.tgfoid='public.fishhawk_track_run_terminal_clock()'::regprocedure)
		FROM public.receipt_cutover_observation o CROSS JOIN pg_trigger g
		WHERE g.tgrelid='public.runs'::regclass AND g.tgname='track_terminal'`,
		a.want.Service, a.want.Release.Migration, a.want.ObservationID, a.id.PID, a.id.BackendStart, lower) {
		t.Fatal("expected one matching observation and origin tracker committed together")
	}
}

func TestCutoverAbort(t *testing.T) {
	db := newFixture(t)
	a := newDriverTrial(t, db)
	obs := receiptObsFollow(t, db, a)
	files, tip := migrationSource(t)
	args := seedProbes(t, db.writer, createOldRun(t, db.writer, "failed").ID, tip)
	before := snapshot(t, db)
	p := &installProbe{after: insertObservation}
	p.witness = func() error {
		if !value[bool](t, p.Conn(), `SELECT count(*)=1 AND bool_and(observation_id=$1 AND backend_pid=pg_backend_pid())
			FROM public.receipt_cutover_observation`, a.want.ObservationID) {
			t.Fatal("fault missed successful insert")
		}
		return errors.New("injected after insert")
	}
	a.driver.transaction = func(tx pgx.Tx) pgx.Tx {
		p.Tx = tx
		return p
	}
	r, err := a.run(t.Context())

	if !p.witnessed || slices.Contains(a.queries, permitClocks) || slices.Contains(a.queries, createTracker) {
		t.Fatalf("installation did not stop at completed insert: %s", a.completed.Load())
	}
	a.checkExit(t, db, r, true, 0, 1)
	requireOutcome(t, r, err, aborted, "install: cutover observation insert failed")
	obs.open(t)
	ev := finishReceiptObserver(obs.o, obs.binding, receiptObsTerminal{result: r})
	obs.check(t, db, a, r, ev, receiptObsMissing)
	before.requireChanges(t, checkInert(t, db, args, tip))
	replayDenied(t, db, a, a.want.ObservationID)
	name := fmt.Sprintf("%04d_after_abort", tip+1)
	files[name+".up.sql"] = &fstest.MapFile{Data: []byte("CREATE TABLE public.after_abort(id integer)")}
	files[name+".down.sql"] = &fstest.MapFile{Data: []byte("DROP TABLE public.after_abort")}
	if err := postgres.MigrateUpFS(files, db.dsn); err != nil {
		t.Fatal(err)
	}
	if !cleanJournal(t, db.reader, tip+1) || !value[bool](t, db.reader, "SELECT to_regclass('public.after_abort') IS NOT NULL") {
		t.Fatal("migration did not advance after abort")
	}
}

// Only arm faults at the selected pgx call. No network, address or packet
// framing assumptions. The later lost-reply test examines the wire itself.
type outcomeSocket struct {
	net.Conn
	mode                    string
	commit, wrote, received atomic.Bool
	closedAfterTag          bool
	serverError             bool
}

func (c *outcomeSocket) Write(p []byte) (int, error) {
	if c.commit.Load() {
		c.wrote.Store(true)
		if c.mode == "ambiguous-send" {
			return 0, io.ErrUnexpectedEOF
		}
	}
	return c.Conn.Write(p)
}

func (c *outcomeSocket) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if c.commit.Load() && n > 0 {
		c.received.Store(true)
		if c.mode == "missing-reply" {
			return 0, io.ErrUnexpectedEOF
		}
	}
	return n, err
}

type outcomeTx struct {
	pgx.Tx
	trial  *driverTrial
	socket *outcomeSocket
}

func (p *outcomeTx) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	a, c := p.trial, p.socket
	if sql != "COMMIT" {
		return p.Tx.Exec(ctx, sql, args...)
	}
	if c.mode == "server-rollback" {
		// Leave a real failed transaction for the server to roll back.
		_, _ = p.Conn().PgConn().Exec(ctx, "SELECT 1/0").ReadAll()
	}
	if c.mode == "server-error" {
		// Violate a deferred constraint so COMMIT itself returns an error.
		_, _ = p.Conn().PgConn().Exec(ctx, "CREATE TEMP TABLE conflict (n int UNIQUE DEFERRABLE INITIALLY DEFERRED); INSERT INTO conflict VALUES (1),(1)").ReadAll()
	}
	c.commit.Store(true)
	tag, err := p.Tx.Exec(ctx, sql, args...)
	var pgErr *pgconn.PgError
	c.serverError = errors.As(err, &pgErr) && pgErr.Code == "23505"
	if err == nil && tag.String() == "COMMIT" {
		switch c.mode {
		case "wrong-tag":
			return pgconn.NewCommandTag("SELECT 1"), nil
		case "watchdog-scheduled-first":
			// Hold the reply at the transaction boundary until the original
			// watchdog has closed the underlying socket.
			time.Sleep(a.want.Total)
			synctest.Wait()
			c.closedAfterTag = a.closes.Load() == 1 && errors.Is(a.b.ctx.Err(), context.Canceled)
		case "reply-first":
			// The transport has supplied the positive reply. Advance only
			// the reading, keeping timer dispatch frozen until acceptance.
			a.clock.atElapsed(a.b, a.want.Total+time.Second)
		}
	}
	return tag, err
}

func TestCutoverOutcome(t *testing.T) {
	t.Run("no-submission", func(t *testing.T) {
		db := newFixture(t)
		a := newDriverTrial(t, db)
		before := snapshot(t, db)
		a.auth.reply = func(*reservation) error { return errors.New("secret") }
		r, err := a.run(t.Context())
		if a.b != nil || a.dials.Load() != 0 || len(a.queries) != 0 || a.auth.claims.Load() != 1 || r != (result{Outcome: refused}) {
			t.Fatalf("uncertain claim reached the database or claimed prior evidence: dials=%d queries=%d", a.dials.Load(), len(a.queries))
		}
		requireOutcome(t, r, err, refused, "claim: authority claim failed")
		before.requireChanges(t, snapshot(t, db))
	})
	t.Run("invalid-target", func(t *testing.T) {
		db := newFixture(t)
		a := newDriverTrial(t, db)
		before := snapshot(t, db)
		a.dsn = "postgres://secret@localhost/"
		r, err := a.run(t.Context())
		requireOutcome(t, r, err, refused, "connect: "+errTarget.Error())
		requireSessionExit(t, db, a.exitSession(t))
		if a.dials.Load() != 0 || len(a.queries) != 0 || r.PID != 0 || r.Acquisition.Started.IsZero() || r.Acquisition.Complete {
			t.Fatal("invalid target reached a backend or lost the original start")
		}
		before.requireChanges(t, snapshot(t, db))
	})
	for _, tc := range []struct {
		name      string
		want      outcome
		problem   string
		complete  bool
		rollbacks int
	}{
		{"startup", aborted, "connect: unverified database service", false, 0},
		{"partial", aborted, "acquire: cutover lock failed: LOCK TABLE ONLY public.runs IN SHARE ROW EXCLUSIVE MODE", false, 1},
		{"preflight", aborted, "preflight: " + wantJournal, true, 1},
		{"explicit-rollback", aborted, "install: cutover final query failed", true, 1},
		{"rollback-failure", unknown, "install: cutover final query failed\ncutover rollback unconfirmed", true, 1},
		{"cancel", unknown, "install: context canceled\ncutover rollback unconfirmed", true, 1},
		{"disconnect", unknown, "install: cutover final query failed\ncutover rollback unconfirmed", true, 1},
		{"before-commit", aborted, "before commit: cutover wait refresh failed", true, 1},
		{"expired", unknown, "before commit: " + errTotal.Error() + "\ncutover rollback unconfirmed", true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := newFixture(t)
			a := newDriverTrial(t, db)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var startup sessionIdentity
			var tracer *lockTrial
			var advanced bool
			switch tc.name {
			case "startup":
				a.owner.reader = newFixture(t).reader
				// VerifyService will fail. Witness exit independently of its handoff.
				a.configure = func(cfg *pgx.ConnConfig) {
					cfg.AfterConnect = func(ctx context.Context, c *pgconn.PgConn) error {
						startup.PID = c.PID()
						return db.reader.QueryRow(ctx, "SELECT backend_start FROM pg_stat_activity WHERE pid=$1", c.PID()).Scan(&startup.BackendStart)
					}
				}
			case "partial":
				tracer = &lockTrial{cancelAt: 9}
				a.configure = func(cfg *pgx.ConnConfig) { cfg.Tracer = tracer }
				a.driver.transaction = func(tx pgx.Tx) pgx.Tx { advanced = true; return tx }
			case "preflight":
				execSQL(t, db.writer, "UPDATE public.schema_migrations SET dirty=true")
			case "before-commit":
				a.driver.transaction = func(tx pgx.Tx) pgx.Tx { return &failRefresh{tx, a} }
			case "expired":
				a.afterQuery = func() {
					if len(a.queries) < 2 || a.queries[len(a.queries)-2] != installedQuery || a.queries[len(a.queries)-1] != refreshQuery {
						return
					}
					a.clock.atElapsed(a.b, a.want.Total)
					select {
					case <-a.b.done:
					case <-time.After(timescale.D(5 * time.Second)):
						t.Fatal("watchdog failed to expire")
					}
				}
			case "rollback-failure":
				a.driver.transaction = failRollback
			default:
				a.driver.transaction = func(tx pgx.Tx) pgx.Tx {
					return &installProbe{Tx: tx, beforeFinal: func() error {
						switch tc.name {
						case "cancel":
							cancel()
							<-a.b.done
						case "disconnect":
							if err := tx.Conn().PgConn().Conn().Close(); err != nil {
								t.Fatal(err)
							}
						}
						return errors.New("injected refusal")
					}}
				}
			}
			before := snapshot(t, db)
			r, err := a.run(ctx)
			if tc.name == "startup" {
				if a.id != (sessionIdentity{}) || a.proofs != 0 {
					t.Fatalf("published unverified owner pid=%d proofs=%d", a.id.PID, a.proofs)
				}
				a.id = startup
			}
			if tracer != nil {
				if advanced || len(tracer.queries) != 10 || tracer.queries[9] != "rollback" {
					t.Fatalf("continued after partial acquisition: %s", a.completed.Load())
				}
				a.queries = tracer.queries
				a.deadlines = tracer.deadlines
			}
			if (tc.name == "startup" && len(a.queries) != 1) || (tc.name == "preflight" && slices.Contains(a.queries, permitObservation)) {
				t.Fatalf("crossed refused startup or preflight: statements=%d, %s", len(a.queries), a.completed.Load())
			}
			a.checkExit(t, db, r, tc.complete, 0, tc.rollbacks)
			requireOutcome(t, r, err, tc.want, tc.problem)
			before.requireChanges(t, snapshot(t, db))
		})
	}

	for _, tc := range []struct {
		name      string
		want      outcome
		problem   string
		published bool
	}{
		{"confirmed", committed, "", true},
		{"server-rollback", aborted, "commit: " + pgx.ErrTxCommitRollback.Error(), false},
		{"server-error", unknown, "commit: unconfirmed submission or reply", false},
		{"ambiguous-send", unknown, "commit: unconfirmed submission or reply", false},
		{"missing-reply", unknown, "commit: unconfirmed submission or reply", true},
		{"wrong-tag", unknown, "commit: missing positive acknowledgment", true},
		{"watchdog-scheduled-first", committed, "", true},
		{"reply-first", committed, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := newFixture(t)
			a := newDriverTrial(t, db)
			before := snapshot(t, db)
			lower := value[time.Time](t, db.reader, "SELECT clock_timestamp()")
			var socket *outcomeSocket
			a.configure = func(cfg *pgx.ConnConfig) {
				dial := cfg.DialFunc
				cfg.DialFunc = func(ctx context.Context, network, address string) (net.Conn, error) {
					c, err := dial(ctx, network, address)
					if err != nil {
						return nil, err
					}
					// A forbidden redial has a healthy destination. Never replace
					// the first stream while pgx may still be closing it.
					if socket != nil {
						return c, nil
					}
					socket = &outcomeSocket{Conn: c, mode: tc.name}
					return socket, nil
				}
			}
			a.driver.transaction = func(tx pgx.Tx) pgx.Tx { return &outcomeTx{tx, a, socket} }
			run := func(t *testing.T) {
				r, err := a.run(t.Context())
				requireOutcome(t, r, err, tc.want, tc.problem)
				if !socket.wrote.Load() || socket.received.Load() != (tc.name != "ambiguous-send") || socket.closedAfterTag != (tc.name == "watchdog-scheduled-first") ||
					socket.serverError != (tc.name == "server-error") {
					t.Fatal("missing distinct commit transport evidence")
				}
				a.checkExit(t, db, r, true, 1, 0)
			}
			if strings.HasSuffix(tc.name, "-first") {
				a.clock.read = virtualReading
				a.afterConnect = func() { time.Sleep(timescale.D(time.Second)) }
				synctest.Test(t, run)
			} else {
				run(t)
			}
			if tc.published {
				a.checkPublished(t, db, lower)
				before.requireChanges(t, snapshot(t, db), "constraints", "dependencies", "receipt_cutover_observation", "triggers")
			} else {
				before.requireChanges(t, snapshot(t, db))
			}
		})
	}
}

func failRollback(tx pgx.Tx) pgx.Tx {
	return &lostRollback{&installProbe{Tx: tx, beforeFinal: func() error { return errors.New("secret") }}}
}

type lostRollback struct{ pgx.Tx }

func (p *lostRollback) Rollback(ctx context.Context) error {
	if err := p.Tx.Rollback(ctx); err != nil {
		return err
	}
	return io.ErrUnexpectedEOF
}

type failRefresh struct {
	pgx.Tx
	a *driverTrial
}

func (p *failRefresh) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if sql == refreshQuery && lastQuery(p.a.queries) == installedQuery {
		return pgconn.CommandTag{}, errors.New("secret")
	}
	return p.Tx.Exec(ctx, sql, args...)
}

// As in postgres_test.populateProgressHistory, retain pre-0136 evidence
// across the install. The independent snapshot includes each row's xmin.
func seedDriverHistory(t *testing.T, c *pgx.Conn, parent uuid.UUID) {
	t.Helper()
	child, stage := uuid.New(), uuid.New()
	execSQL(t, c, `INSERT INTO runs(id,repo,workflow_id,workflow_sha,trigger_source,decomposed_from,slice_index)
		VALUES ($1,'example/demo','wf','sha','cli',$2,0)`, child, parent)
	execSQL(t, c, `INSERT INTO stages(id,run_id,sequence,stage_type,executor_kind,executor_ref)
		VALUES ($1,$2,0,'implement','agent','claude-code')`, stage, child)
	execSQL(t, c, `INSERT INTO mcp_tokens(id,run_id,token_hash,expires_at,scopes,stage_id,stage_attempt,base_sha)
		VALUES (gen_random_uuid(),$1,gen_random_uuid()::text,now()+interval '1 hour',
		ARRAY['write:plan-defects'],$2,'attempt',repeat('a',40))`, child, stage)
	execSQL(t, c, `INSERT INTO api_tokens(id,subject,token_hash) VALUES(gen_random_uuid(),'fixture',gen_random_uuid()::text)`)
	execSQL(t, c, `WITH e AS (INSERT INTO audit_entries(id,run_id,stage_id,category,payload,entry_hash)
		VALUES(gen_random_uuid(),$1,$2,'plan_defect','{}','report') RETURNING *)
		INSERT INTO plan_defects(source_sequence,source_entry_hash,run_id,stage_id,stage_attempt,plan_artifact_id,base_sha)
		SELECT sequence,entry_hash,run_id,stage_id,'attempt',gen_random_uuid(),repeat('a',40) FROM e`, child, stage)
	execSQL(t, c, `WITH e AS (INSERT INTO audit_entries(id,run_id,stage_id,category,payload,entry_hash)
		VALUES(gen_random_uuid(),$1,$2,'trace_uploaded','{"variant":"redacted"}','upload') RETURNING *)
		INSERT INTO child_pr_evidence(entry_id,entry_hash,run_id,stage_id,role,attempt,bundle_sha256,body_sha256)
		SELECT id,entry_hash,run_id,stage_id,'upload','attempt',decode(repeat('aa',32),'hex'),
			decode(repeat('bb',32),'hex') FROM e`, child, stage)
}

func TestCutoverAtomic(t *testing.T) {
	db := newFixture(t)
	a := newDriverTrial(t, db)
	obs := receiptObsFollow(t, db, a)
	observe := db.connect(t)
	want := expectedLocks(t, db)
	tip := int(a.want.Release.Migration)
	older := createOldRun(t, db.writer, "running")
	historical := createOldRun(t, db.writer, "succeeded")
	queued := createOldRun(t, db.writer, "running")
	one, two, repo := uuid.New(), uuid.New(), uuid.New()
	execSQL(t, db.writer, "INSERT INTO accounts(id,account_key) VALUES($1,'mine'),($2,'other')", one, two)
	execSQL(t, db.writer, `INSERT INTO repositories(id,provider,forge_host,forge_repo_id,display_name)
		VALUES ($1,'github','github.com','42',$2)`, repo, queued.Repo)
	execSQL(t, db.writer, "UPDATE runs SET account_id=$2,repository_id=$3 WHERE id=$1", queued.ID, one, repo)
	execSQL(t, db.writer, "UPDATE runs SET account_id=$2 WHERE id=$1", historical.ID, two)
	seedDriverHistory(t, db.writer, older.ID)
	args := seedProbes(t, db.writer, older.ID, tip)
	const readRun = "SELECT " + oldRunColumns + " FROM runs WHERE id=$1"
	historical = queryOldRun(t, db.writer, readRun, historical.ID)
	queued = queryOldRun(t, db.writer, readRun, queued.ID)
	crossReadRun(t, db, historical)
	crossReadRun(t, db, queued)
	before := snapshot(t, db)

	// Drain the old client's uncommitted transition. Preserve the exact
	// expected post-drain image, before giving the owner any chance to write.
	execSQL(t, db.writer, "BEGIN")
	execSQL(t, db.writer, "UPDATE runs SET state='failed' WHERE id=$1", older.ID)
	const retained = `SELECT json_agg(json_build_array(xmin,r) ORDER BY id)::text FROM runs r WHERE id<>$1`
	unchanged := value[string](t, db.writer, retained, queued.ID)
	ctx, cancel := context.WithTimeout(t.Context(), timescale.D(15*time.Second))
	defer cancel()
	ready, gate := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	a.afterQuery = func() {
		if lastQuery(a.queries) == installedQuery {
			close(ready)
			select {
			case <-gate:
			case <-ctx.Done():
			}
		}
	}
	var r result
	lower := value[time.Time](t, observe, "SELECT clock_timestamp()")
	call := startSQL(func() error {
		var err error
		r, err = a.run(ctx)
		return err
	})
	defer call.join(t)
	defer release()
	defer func() {
		if db.writer.PgConn().TxStatus() != 'I' {
			execSQL(t, db.writer, "ROLLBACK")
		}
	}()
	w := waitForLock(t, ctx, observe, db.writer.PgConn().PID(), "RowExclusiveLock", call.done)
	if w.lockSample != want[2] || value[string](t, observe, "SELECT state FROM runs WHERE id=$1", older.ID) != "running" {
		t.Fatalf("missing drain on older run writer: %+v", w)
	}
	start := value[time.Time](t, observe, "SELECT backend_start FROM pg_stat_activity WHERE pid=$1", w.pid)
	execSQL(t, db.writer, "COMMIT")
	select {
	case <-ready:
	case <-call.done:
		t.Fatalf("driver exited before final check: %s", a.completed.Load())
	case <-ctx.Done():
		t.Fatal("missing final installation check")
	}
	// Never hold the writer barrier for observer I/O. The live sample
	// can race COMMIT, so the independent grant witness stays mandatory.
	live := startSQL(func() error {
		if err := obs.connect(t); err != nil {
			return err
		}
		return sampleReceiptObserver(obs.o)
	})
	defer live.join(t)
	checkGranted(t, observe, w.pid, true, want)
	var transitioned rundb.Run
	writer := startSQL(func() error {
		var err error
		transitioned, err = rundb.New(db.reader).UpdateRunState(ctx, rundb.UpdateRunStateParams{ID: queued.ID, State: "cancelled"})
		return err
	})
	defer writer.join(t)
	defer release()
	wait := waitForLock(t, ctx, observe, w.pid, w.mode, writer.done)
	if wait.pid != db.reader.PgConn().PID() || wait.relation != want[2].relation || wait.mode != "RowExclusiveLock" {
		t.Fatalf("independent writer did not queue on installing owner: %+v", wait)
	}
	passive := db.connect(t)
	if problem := baselineProblem(t, passive, tip); problem != "" {
		t.Fatalf("published before COMMIT: %s", problem)
	}
	if !value[bool](t, passive, `SELECT count(*)=3 FROM pg_constraint
		WHERE conname IN ('receipt_cutover_observation_inert','operator_action_receipts_inert','run_terminal_clocks_inert')`) {
		t.Fatal("published a barrier change before COMMIT")
	}
	if value[string](t, observe, retained, queued.ID) != unchanged || value[string](t, observe, "SELECT state FROM runs WHERE id=$1", queued.ID) != "running" {
		t.Fatal("missing old commit or premature writer progress")
	}
	release()
	err := call.join(t)
	requireOutcome(t, r, err, committed, "")
	if err := writer.join(t); err != nil {
		t.Fatal(err)
	}
	if r.PID != w.pid || !r.BackendStart.Equal(start) || transitioned.ID != queued.ID || transitioned.State != "cancelled" {
		t.Fatal("wrong installing session or queued transition")
	}
	a.checkExit(t, db, r, true, 1, 0)
	exit := receiptObsExit(t, observe, w.pid, r.Acquisition.Started)
	if err := live.join(t); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(obs.probe.queries, receiptObsLocksSQL) {
		t.Fatal("missing passive lock sample before finish")
	}
	terminal := receiptObsTerminal{r, a.observed}
	status := obs.publishedStatus()
	ev := finishReceiptObserver(obs.o, obs.binding, terminal)
	obs.check(t, db, a, r, ev, status)
	if ev.released && (!ev.readback.row.Observed.Equal(terminal.inserted) || ev.releaseUpper < exit || ev.releaseUpper >= a.want.Total) {
		t.Fatalf("insert=%v observed=%v exit=%s release=%s total=%s", terminal.inserted, ev.readback.row.Observed, exit, ev.releaseUpper, a.want.Total)
	}
	a.checkPublished(t, db, lower)
	before.requireChanges(t, snapshot(t, db), "constraints", "dependencies", "receipt_cutover_observation", "run_terminal_clocks", "runs", "triggers")
	c := db.connect(t)
	if value[string](t, c, retained, queued.ID) != unchanged || !cleanJournal(t, c, tip) ||
		!value[bool](t, c, `SELECT count(*)=1 AND bool_and(k.run_id=$1 AND k.xmin=r.xmin AND k.terminal_since>=o.observed_at
			AND k.terminal_since<=clock_timestamp()) FROM run_terminal_clocks k JOIN runs r ON k.run_id=r.id
			CROSS JOIN receipt_cutover_observation o`, queued.ID) {
		t.Fatal("expected unchanged prior rows and journal, with only the queued writer's clock")
	}
	crossReadRun(t, db, historical)
	queued.State, queued.UpdatedAt = "cancelled", transitioned.UpdatedAt
	crossReadRun(t, db, queued)
	t.Run("transitions", func(t *testing.T) { checkTransitions(t, db, c, historical.ID) })
	t.Run("protections", func(t *testing.T) { checkProtections(t, db, args) })
}

func checkTransitions(t *testing.T, db *fixture, read *pgx.Conn, historical uuid.UUID) {
	t.Helper()
	const clock = `SELECT coalesce((SELECT json_build_array(xmin,terminal_since)::text FROM run_terminal_clocks WHERE run_id=$1),'')`
	const sameWrite = `SELECT count(*)=1 FROM run_terminal_clocks k JOIN runs r ON k.run_id=r.id WHERE k.run_id=$1 AND k.xmin=r.xmin`
	terminal := createOldRun(t, db.writer, "failed")
	crossReadRun(t, db, terminal)
	first := value[string](t, read, clock, terminal.ID)
	if first == "" || !value[bool](t, read, sameWrite, terminal.ID) {
		t.Fatal("terminal INSERT lacks a new clock")
	}
	current := rundb.New(db.reader)
	setState := func(id uuid.UUID, state string) {
		t.Helper()
		r, err := current.UpdateRunState(t.Context(), rundb.UpdateRunStateParams{ID: id, State: state})
		if err != nil || r.State != state {
			t.Fatalf("current transition to %s: %v", state, err)
		}
		crossReadRun(t, db, oldRun(r))
	}
	t.Run("edit", func(t *testing.T) {
		setState(terminal.ID, "succeeded")
		setState(historical, "failed")
		if value[string](t, read, clock, terminal.ID) != first || value[string](t, read, clock, historical) != "" {
			t.Fatal("terminal edit rewrote a clock or backfilled history")
		}
	})
	t.Run("rollback", func(t *testing.T) {
		before := snapshot(t, db)
		_, rollback := peerTransaction(t, db.writer)
		execSQL(t, db.writer, "UPDATE runs SET state='running' WHERE id=$1", terminal.ID)
		if value[string](t, db.writer, clock, terminal.ID) != "" || value[string](t, read, clock, terminal.ID) != first {
			t.Fatal("uncommitted reopen did not isolate clock deletion")
		}
		rollback()
		before.requireChanges(t, snapshot(t, db))
	})
	t.Run("reopen", func(t *testing.T) {
		setState(terminal.ID, "running")
		if value[string](t, read, clock, terminal.ID) != "" {
			t.Fatal("reopen retained a clock")
		}
	})
	t.Run("re-entry", func(t *testing.T) {
		setState(terminal.ID, "running")
		lower := value[time.Time](t, read, "SELECT clock_timestamp()")
		setState(terminal.ID, "failed")
		if value[string](t, read, clock, terminal.ID) == first || !value[bool](t, read, sameWrite, terminal.ID) ||
			!value[bool](t, read, "SELECT terminal_since BETWEEN $2 AND clock_timestamp() FROM run_terminal_clocks WHERE run_id=$1", terminal.ID, lower) {
			t.Fatal("re-entry did not start a new interval")
		}
	})
	// #6508 depends on the order of the immediate FK and tracker on runs.
	for _, tc := range []struct {
		name          string
		id            uuid.UUID
		state         string
		denied, entry bool
	}{
		{"terminal-id-only", terminal.ID, "", true, false},
		{"id-and-reopen", terminal.ID, "running", true, false},
		{"nonterminal-id-only", createOldRun(t, db.writer, "running").ID, "", false, false},
		{"id-and-enter", createOldRun(t, db.writer, "running").ID, "succeeded", false, true},
		{"historical-id-only", historical, "", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			newID := uuid.New()
			sql := "UPDATE runs SET id=$2"
			args := []any{tc.id, newID}
			state := value[string](t, read, "SELECT state FROM runs WHERE id=$1", tc.id)
			if tc.state != "" {
				sql += ",state=$3"
				args = append(args, tc.state)
				state = tc.state
			}
			before := snapshot(t, db)
			tag, err := db.writer.Exec(t.Context(), sql+" WHERE id=$1", args...)
			if tc.denied {
				var e *pgconn.PgError
				if !errors.As(err, &e) || e.Code != "23503" || e.ConstraintName != "run_terminal_clocks_run_id_fkey" {
					t.Fatalf("expected immediate run clock FK refusal: %v", err)
				}
				before.requireChanges(t, snapshot(t, db))
				return
			}
			if err != nil || tag.RowsAffected() != 1 || value[string](t, read, "SELECT state FROM runs WHERE id=$1", newID) != state ||
				value[bool](t, read, "SELECT EXISTS(SELECT FROM runs WHERE id=$1)", tc.id) ||
				value[string](t, read, clock, tc.id) != "" || (value[string](t, read, clock, newID) != "") != tc.entry ||
				(tc.entry && !value[bool](t, read, sameWrite, newID)) {
				t.Fatalf("wrong run or clock after allowed ID change: %v", err)
			}
		})
	}
}

func checkProtections(t *testing.T, db *fixture, args pgx.NamedArgs) {
	t.Helper()
	before := snapshot(t, db)
	if !value[bool](t, db.reader, `SELECT count(*)=3 AND bool_and(relrowsecurity AND relforcerowsecurity)
		FROM pg_class WHERE relnamespace='public'::regnamespace AND relname IN
		('receipt_cutover_observation','run_terminal_clocks','operator_action_receipts')`) {
		t.Fatal("lost FORCE or ENABLE ROW LEVEL SECURITY")
	}
	const table = "public.receipt_cutover_observation"
	const immutable = "receipt_cutover_observation is immutable"
	for _, tc := range []struct{ name, sql, code, detail string }{
		{"singleton", barrierProbes()[2].insert, "23505", "receipt_cutover_observation_pkey"},
		{"same-value", "UPDATE " + table + " SET singleton=singleton", "P0001", immutable},
		{"delete", "DELETE FROM " + table, "P0001", immutable},
		{"truncate", "TRUNCATE " + table, "P0001", immutable},
		{"receipt", barrierProbes()[0].insert, "23514", "operator_action_receipts_inert"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := db.writer.Exec(t.Context(), tc.sql, args)
			var e *pgconn.PgError
			if !errors.As(err, &e) || e.Code != tc.code || (e.ConstraintName != tc.detail && e.Message != tc.detail) {
				t.Fatalf("expected %s %s: %v", tc.code, tc.detail, err)
			}
			before.requireChanges(t, snapshot(t, db))
		})
	}
	t.Run("restricted", func(t *testing.T) {
		login, password := "observer-"+uuid.NewString(), uuid.NewString()
		role := pgx.Identifier{login}.Sanitize()
		if _, err := db.writer.Exec(t.Context(), "CREATE ROLE "+role+" LOGIN NOBYPASSRLS NOSUPERUSER PASSWORD '"+password+"'"); err != nil {
			t.Fatalf("create restricted login: %T", err)
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), timescale.D(10*time.Second))
			defer cancel()
			if _, err := db.writer.Exec(ctx, "DROP ROLE "+role); err != nil {
				t.Error(err)
			}
		})
		u, err := url.Parse(db.dsn)
		if err != nil {
			t.Fatal("invalid clone URL")
		}
		q := u.Query()
		q.Del("user")
		q.Del("password")
		u.RawQuery = q.Encode()
		u.User = url.UserPassword(login, password)
		probe := (&fixture{dsn: u.String()}).connect(t)
		if probe.Config().User != login || !value[bool](t, probe, "SELECT has_schema_privilege('public','USAGE')") {
			t.Fatal("missing restricted login or schema USAGE")
		}
		for _, tc := range []struct{ name, sql string }{
			{"read", "SELECT * FROM " + table},
			{"insert", barrierProbes()[2].insert},
			{"update", "UPDATE " + table + " SET singleton=singleton"},
			{"delete", "DELETE FROM " + table},
			{"truncate", "TRUNCATE " + table},
			{"clocks", "SELECT * FROM public.run_terminal_clocks"},
			{"receipts", "SELECT * FROM public.operator_action_receipts"},
			{"guard", "SELECT public.fishhawk_reject_cutover_observation_change()"},
			{"tracker", "SELECT public.fishhawk_track_run_terminal_clock()"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				_, err := probe.Exec(t.Context(), tc.sql, args)
				var e *pgconn.PgError
				if !errors.As(err, &e) || e.Code != "42501" || !strings.HasPrefix(e.Message, "permission denied for ") {
					t.Fatalf("expected object privilege denial: %v", err)
				}
			})
		}
		before.requireChanges(t, snapshot(t, db))
	})
}

// Stop at the first fatal assertion, just like testing.T. Only intercept
// this reporter's sentinel so an indexing panic still fails the test.
type traceFailure struct{ message string }

func (*traceFailure) Helper() {}
func (f *traceFailure) Fatalf(format string, args ...any) {
	f.message = fmt.Sprintf(format, args...)
	panic(f)
}

func requireDiagnostic(t *testing.T, symptom, pair string, check func(traceReporter)) {
	t.Helper()
	f := &traceFailure{}
	defer func() {
		if v := recover(); v != nil && v != f {
			panic(v)
		}
		if !strings.Contains(f.message, symptom) || !strings.Contains(f.message, pair) {
			t.Errorf("diagnostic %q, want both %q and %q", f.message, symptom, pair)
		}
	}()
	check(f)
	t.Error("expected a fatal assertion")
}

func TestCutoverTraceDiagnostics(t *testing.T) {
	t.Run("rollback", func(t *testing.T) {
		a := newDriverTrial(t, newFixture(t))
		a.driver.transaction = failRollback
		r, err := a.run(t.Context())
		requireOutcome(t, r, err, unknown, "install: cutover final query failed\ncutover rollback unconfirmed")
		if got := a.completed.Load(); got == nil || got.outcome != r.Outcome || got.err != err || got.clock != "" {
			t.Fatalf("lost returned outcome or joined error: %v", got)
		}
	})
	t.Run("clock", func(t *testing.T) {
		a := newDriverTrial(t, newFixture(t))
		start := time.Now()
		first := clockSample{instant: start, wall: time.Unix(0, 100), certain: true}
		second := clockSample{instant: start.Add(3), wall: time.Unix(0, 98), certain: true}
		next := first
		a.clock.read = func() clockSample {
			now := next
			next = second
			return now
		}
		r, err := a.run(t.Context())
		requireOutcome(t, r, err, refused, "connect: "+errClock.Error())
		const want = "outcome=refused error=connect: unreliable cutover clock previous=(wall=+100ns monotonic=+0ns certain=true) current=(wall=+98ns monotonic=+3ns certain=true) delta=(wall=-2ns monotonic=+3ns)"
		if got := a.completed.Load(); got == nil || got.String() != want {
			t.Fatalf("clock diagnostic %v, want %s", got, want)
		}
	})
	t.Run("cleanup", checkTrialCleanup)
	const pair = "outcome=unknown error=preflight: failed\ncutover rollback unconfirmed"
	err := errors.Join(errors.New("preflight: failed"), errors.New("cutover rollback unconfirmed"))
	now := time.Now()
	a := &driverTrial{claimFixture: &claimFixture{auth: &testAuthority{}}}
	a.completed.Store(&trialCompletion{outcome: unknown, err: err})
	for _, tc := range []struct {
		name, second, symptom string
		deadlines             []time.Time
	}{
		{"short", refreshQuery, "stopped after 2 statements", []time.Time{now, now}},
		{"wrong", "unexpected", "unexpected or unbounded statement 2", []time.Time{now, now}},
		{"missing", refreshQuery, "unexpected or unbounded statement 2", []time.Time{now}},
		{"zero", refreshQuery, "unexpected or unbounded statement 2", []time.Time{now, {}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a.queries, a.deadlines = []string{sessionQuery, tc.second}, tc.deadlines
			requireDiagnostic(t, tc.symptom, pair, func(f traceReporter) { refusalTrace(f, a, journalLock, sessionQuery) })
		})
	}
	t.Run("exit", func(t *testing.T) {
		requireDiagnostic(t, "without a budget", pair, func(f traceReporter) { a.exitSession(f) })
		requireDiagnostic(t, "dials=0", pair, a.checkCounters)
	})
	t.Run("empty-trace", func(t *testing.T) {
		var p sessionProbe
		if lastQuery(p.queries) != "" || !p.deadlineAt(0).IsZero() || !p.deadlineAt(-1).IsZero() {
			t.Fatal("empty trace supplied a statement or deadline")
		}
	})
	t.Run("terminal", func(t *testing.T) {
		a.queries = []string{"COMMIT", "rollback"}
		requireDiagnostic(t, "COMMIT must follow", pair, func(f traceReporter) { a.checkTerminal(f, now, 1, 1) })
		a.queries = []string{installedQuery, refreshQuery, "COMMIT"}
		a.deadlines = []time.Time{now, now}
		requireDiagnostic(t, "COMMIT must follow", pair, func(f traceReporter) { a.checkTerminal(f, now, 1, 0) })
		a.deadlines = append(a.deadlines, now)
		requireDiagnostic(t, "COMMIT calls=1 ROLLBACK calls=0", pair, func(f traceReporter) { a.checkTerminal(f, now, 0, 1) })
	})
	t.Run("outcome", func(t *testing.T) {
		requireDiagnostic(t, "want aborted", pair, func(f traceReporter) {
			checkOutcome(f, result{Outcome: unknown}, err, aborted, err.Error())
		})
		requireDiagnostic(t, "want committed", "outcome=committed error=<nil>", func(f traceReporter) {
			checkOutcome(f, result{Outcome: committed}, nil, committed, "expected error")
		})
	})
	t.Run("install", func(t *testing.T) {
		owner := &lockTrial{s: &ownerSession{}}
		probe := &sessionProbe{queries: []string{refreshQuery, permitObservation}, deadlines: []time.Time{now}}
		owner.recordInstall(errors.New("insert failed"))
		requireDiagnostic(t, "unbounded installation operation 1", "outcome=install-failed error=insert failed", func(f traceReporter) {
			requireInstallTrace(f, probe, 0, installedQuery, owner.installation)
		})
		owner.recordInstall(nil)
		requireDiagnostic(t, "missing installation trace", "outcome=install-succeeded error=<nil>", func(f traceReporter) {
			requireInstallTrace(f, probe, 3, installedQuery, owner.installation)
		})
	})
}
