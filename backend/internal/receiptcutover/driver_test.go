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

// Keep all wiring local to a single call, including the external ledger,
// transport counters and independent witness of the connected backend.
type driverTrial struct {
	*claimFixture
	sessionProbe
	driver   driver
	dsn      string
	b        *budget
	id       sessionIdentity
	proofs   int
	started  time.Time
	verified func(sessionIdentity, time.Time)
}

func newDriverTrial(t *testing.T, db *fixture) *driverTrial {
	t.Helper()
	_, tip := migrationSource(t)
	a := &driverTrial{claimFixture: newClaimFixture(t, db, tip), driver: newDriver(), dsn: migrationURL(t, db)}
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
	return d.run(ctx, a.dsn, a.input, a.proof)
}

func (a *driverTrial) checkExit(t *testing.T, db *fixture, r result, complete bool, commits, rollbacks int) {
	t.Helper()
	requireSessionExit(t, db, &ownerSession{budget: a.b, identity: a.id})
	requireLocks(t, db.reader, a.id.PID)
	if a.dials.Load() != 1 || a.closes.Load() != 1 || a.auth.claims.Load() != 1 || a.auth.grants.Load() != 1 {
		t.Fatalf("dials=%d closes=%d claims=%d grants=%d", a.dials.Load(), a.closes.Load(), a.auth.claims.Load(), a.auth.grants.Load())
	}
	ev := r.Acquisition
	if r.PID == 0 || r.PID != a.id.PID || r.BackendStart.IsZero() || !r.BackendStart.Equal(a.id.BackendStart) ||
		ev.Started.IsZero() || ev != a.b.acquisitionEvidence() || ev.Complete != complete ||
		(complete && (ev.Elapsed <= 0 || ev.Elapsed >= min(a.want.Total, a.want.Acquisition))) {
		t.Fatalf("lost connection or acquisition evidence: pid=%d start=%v acquisition=%+v", r.PID, r.BackendStart, ev)
	}
	state, err := a.auth.ledger(nil)
	stored := state.Consumed[a.want.ObservationID]
	if err != nil || !stored.Consumed || !stored.Unresolved || stored.Attempt != a.want || state.Last[a.want.Service] != a.want.ObservationID {
		t.Fatalf("missing durable unresolved consumption: %v", err)
	}
	var sent, undone int
	for i, q := range a.queries {
		switch strings.ToUpper(q) {
		case "COMMIT":
			sent++
			if i != len(a.queries)-1 || i < 2 || a.queries[i-2] != installedQuery || a.queries[i-1] != refreshQuery ||
				a.deadlines[i].IsZero() || a.deadlines[i].After(ev.Started.Add(a.want.Total)) {
				t.Fatalf("COMMIT must follow bounded final check and be the last call on the original deadline: index=%d of %d", i+1, len(a.queries))
			}
		case "ROLLBACK":
			undone++
		}
	}
	if sent != commits || undone != rollbacks {
		t.Fatalf("COMMIT calls=%d ROLLBACK calls=%d, want %d/%d", sent, undone, commits, rollbacks)
	}
}

func requireOutcome(t *testing.T, r result, err error, want outcome, problem string) {
	t.Helper()
	got := ""
	if err != nil {
		got = err.Error()
	}
	if r.Outcome != want || got != problem {
		t.Fatalf("outcome=%s error=%q, want %s %q", r.Outcome, got, want, problem)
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
		t.Fatal("installation did not stop at completed insert")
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
			atElapsed(a.b, a.want.Total+time.Second)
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
		requireSessionExit(t, db, &ownerSession{budget: a.b})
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
					atElapsed(a.b, a.want.Total)
					select {
					case <-a.b.done:
					case <-time.After(timescale.D(5 * time.Second)):
						t.Fatal("watchdog failed to expire")
					}
				}
			case "rollback-failure":
				a.driver.transaction = func(tx pgx.Tx) pgx.Tx {
					return &lostRollback{&installProbe{Tx: tx, beforeFinal: func() error { return errors.New("secret") }}}
				}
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
					t.Fatal("continued after partial acquisition")
				}
				a.queries = tracer.queries
				a.deadlines = tracer.deadlines
			}
			if (tc.name == "startup" && len(a.queries) != 1) || (tc.name == "preflight" && slices.Contains(a.queries, permitObservation)) {
				t.Fatalf("crossed refused startup or preflight: statements=%d", len(a.queries))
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
				a.driver.start = trialBudget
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
	if sql == refreshQuery && p.a.queries[len(p.a.queries)-1] == installedQuery {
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
		if a.queries[len(a.queries)-1] == installedQuery {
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
		t.Fatalf("driver exited before final check: %v", call.err)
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
