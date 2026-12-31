package receiptcutover

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
)

// Include a keyed historical terminal and audit evidence. A rollback
// alone would hide a backfill, rewrite or premature publication.
func TestCutoverInstall(t *testing.T) {
	db := newFixture(t)
	_, tip := migrationSource(t)
	run := createOldRun(t, db.writer, "failed")
	seedProbes(t, db.writer, run.ID, tip)
	createOldRun(t, db.writer, "running")
	wantLocks := expectedLocks(t, db)
	before := snapshot(t, db)
	f := newClaimFixture(t, db, tip)
	f.seedService(t, "primary 'EU' $1 東京")
	a := lockedPreflight(t, db, f)
	checked, err := a.s.preflight(a.tx, f.src)
	if err != nil {
		t.Fatal(err)
	}
	s := a.s
	id := s.identity
	// A second lookup on the session would now supply plausible but
	// different observation inputs. Only the checked values may be used.
	s.claim.Service, s.claim.ObservationID = "secondary", uuid.New()
	s.claim.Release.Migration++
	s.identity.PID++
	s.identity.BackendStart = id.BackendStart.Add(-time.Second)
	lower := value[time.Time](t, db.reader, "SELECT clock_timestamp()")
	offset := len(a.queries)
	start := time.Now()
	err = a.recordInstall(checked.install())
	t.Logf("checked installation=%s", time.Since(start))
	s.identity = id
	requireInstallTrace(t, &a.sessionProbe, offset, installedQuery, a.installation)
	if err != nil {
		t.Fatal(err)
	}
	upper := value[time.Time](t, db.reader, "SELECT clock_timestamp()")
	if s.budget.ctx.Err() != nil || s.conn.PgConn().TxStatus() != 'T' {
		t.Fatal("installation must leave the transaction and watchdog active")
	}
	checkGranted(t, db.reader, id.PID, true, wantLocks)
	if problem := baselineProblem(t, db.reader, tip); problem != "" {
		t.Fatalf("published before commit: %s", problem)
	}

	// Read independently of RETURNING and the release projections.
	if !value[bool](t, s.conn, `SELECT count(*)=1 AND bool_and(
		o.singleton AND o.database_service=$1 AND o.migration_version=$2 AND o.observation_id=$3
		AND o.observed_at BETWEEN $4 AND $5 AND o.backend_pid=pg_backend_pid()
		AND o.backend_start=(SELECT backend_start FROM pg_stat_activity WHERE pid=pg_backend_pid())
		AND o.xmin=g.xmin AND g.tgtype=21 AND g.tgenabled='O' AND g.tgqual IS NULL
		AND g.tgattr::text='' AND g.tgnargs=0 AND NOT g.tgisinternal)
		FROM public.receipt_cutover_observation o CROSS JOIN pg_trigger g
		WHERE g.tgrelid='public.runs'::regclass AND g.tgname='track_terminal'
		AND g.tgfoid='public.fishhawk_track_run_terminal_clock()'::regprocedure`,
		f.want.Service, tip, f.want.ObservationID, lower, upper) {
		t.Fatal("missing exact observation and tracker in the same transaction")
	}
	if !value[bool](t, s.conn, `SELECT count(*)=1 AND bool_and(
		conrelid='public.operator_action_receipts'::regclass AND conname='operator_action_receipts_inert'
		AND convalidated AND pg_get_constraintdef(oid)='CHECK (false)')
		FROM pg_constraint WHERE conname IN ('operator_action_receipts_inert',
			'run_terminal_clocks_inert','receipt_cutover_observation_inert')`) {
		t.Fatal("expected only the original receipt barrier")
	}
	if value[string](t, s.conn, catalogSQL) != before["catalog"] {
		t.Fatal("changed protected definitions, ownership or permissions")
	}
	for _, name := range []string{"runs", "audit_entries", "receipt_expiry_progress", "operator_action_receipts",
		"run_terminal_clocks", "schema_migrations"} {
		table := pgx.Identifier{"public", name}.Sanitize()
		if value[string](t, s.conn, `SELECT coalesce(json_agg(json_build_array(tableoid,xmin,r)
			ORDER BY tableoid,ctid)::text,'[]') FROM `+table+` r`) != before[name] {
			t.Fatalf("installation touched %s rows", name)
		}
	}
	a.finish(t, db)
	before.requireChanges(t, snapshot(t, db))
	crossReadRun(t, db, run)
}

func (a *lockTrial) recordInstall(err error) error {
	status := outcome("install-succeeded")
	if err != nil {
		status = "install-failed"
	}
	a.installation = &trialCompletion{status, err, a.clock.diagnostic(a.s.budget)}
	return err
}

// Every operation, including the last read, needs a bounded refresh.
// Check the exact prefix on failure, even when all writes rolled back.
func requireInstallTrace(t traceReporter, a *sessionProbe, offset int, last string, installation *trialCompletion) {
	t.Helper()
	if offset > len(a.queries) {
		t.Fatalf("missing installation trace at offset %d, %s", offset, installation)
	}
	got := a.queries[offset:]
	for i, query := range []string{permitObservation, insertObservation, permitClocks, createTracker,
		relationQuery, keyQuery, trackingQuery, installedQuery} {
		j := i * 2
		if len(got) < j+2 || got[j] != refreshQuery || got[j+1] != query ||
			a.deadlineAt(offset+j).IsZero() || a.deadlineAt(offset+j+1).IsZero() {
			t.Fatalf("missing or unbounded installation operation %d, saw %d statements, %s", i+1, len(got), installation)
		}
		if query == last {
			if len(got) != j+2 {
				t.Fatalf("continued past %.30q with %.40q, %s", last, got[j+2], installation)
			}
			return
		}
	}
	t.Fatalf("unknown installation step, %s", installation)
}

// Wrap just this transaction. Record the request before fault injection,
// excluding the test's own SQL witnesses on the underlying connection.
type installProbe struct {
	pgx.Tx
	sessionProbe
	after       string
	witnessed   bool
	witness     func() error
	change      func(string) string
	tag         string
	beforeFinal func() error
}

func (p *installProbe) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	p.TraceQueryStart(ctx, p.Conn(), pgx.TraceQueryStartData{SQL: sql})
	tag, err := p.Tx.Exec(ctx, sql, args...)
	if err == nil && sql == p.after {
		err = p.witness()
		p.witnessed = true
	}
	return tag, err
}

type insertTag struct {
	pgx.Rows
	tag string
}

func (r insertTag) CommandTag() pgconn.CommandTag {
	return pgconn.NewCommandTag(r.tag)
}

func (p *installProbe) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	p.TraceQueryStart(ctx, p.Conn(), pgx.TraceQueryStartData{SQL: sql})
	if sql == installedQuery && p.beforeFinal != nil {
		if err := p.beforeFinal(); err != nil {
			return nil, err
		}
	}
	query := sql
	if p.change != nil {
		query = p.change(sql)
	}
	rows, err := p.Tx.Query(ctx, query, args...)
	if err != nil || sql != insertObservation {
		return rows, err
	}
	if sql == p.after {
		// Drain the actual RETURNING reply before observing the write.
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
		err = p.witness()
		p.witnessed = true
		return nil, err
	}
	if p.tag != "" {
		return insertTag{rows, p.tag}, nil
	}
	return rows, nil
}

func TestCutoverInstallFaults(t *testing.T) {
	db := newFixture(t)
	_, tip := migrationSource(t)
	args := seedProbes(t, db.writer, createOldRun(t, db.writer, "failed").ID, tip)
	trial := func(name, last, want string, inject func(*testing.T, *installProbe, *lockTrial)) {
		t.Run(name, func(t *testing.T) {
			before := snapshot(t, db)
			f := newClaimFixture(t, db, tip)
			a := lockedPreflight(t, db, f)
			p := &installProbe{Tx: a.tx}
			checked, err := a.s.preflight(p, f.src)
			if err != nil {
				t.Fatal(err)
			}
			offset := len(p.queries)
			inject(t, p, a)
			err = a.recordInstall(checked.install())
			if err == nil || err.Error() != want {
				t.Fatalf("want %q, got %v (ready=%t, statements=%d)", want, err, err == nil, len(p.queries)-offset)
			}
			requireInstallTrace(t, &p.sessionProbe, offset, last, a.installation)
			if p.witness != nil && !p.witnessed {
				t.Fatal("fault did not reach the completed write")
			}
			if errors.Is(err, errTotal) {
				select {
				case <-a.s.budget.done:
				case <-time.After(timescale.D(5 * time.Second)):
					t.Fatal("watchdog did not close expired connection")
				}
				if err := a.s.release(a.tx); err == nil || err.Error() != "cutover rollback unconfirmed" || a.closes.Load() != 1 {
					t.Fatalf("expected lost rollback on expired socket: %v", err)
				}
				requireSessionExit(t, db, a.s)
				requireLocks(t, db.reader, a.s.identity.PID)
			} else {
				if a.s.conn.PgConn().TxStatus() != 'T' || a.s.budget.ctx.Err() != nil {
					t.Fatal("server error or client timeout masked the installation refusal")
				}
				a.finish(t, db)
			}
			before.requireChanges(t, snapshot(t, db))
		})
	}

	for _, name := range []string{"before-start", "at-cutoff", "null", "infinite", "regression"} {
		t.Run("recheck/"+name, func(t *testing.T) {
			before := snapshot(t, db)
			f := newClaimFixture(t, db, tip)
			a := lockedPreflight(t, db, f)
			if name == "null" || name == "infinite" {
				// pgx leaves Time zero for both. Put that instant inside
				// the window so the bounds cannot mask the validity check.
				var zero time.Time
				a.s.server = serverWindow{sample: zero.Add(-time.Second), cutoff: zero.Add(time.Second)}
			}
			window := a.s.server
			stamp := func(v time.Time) string { return "'" + v.Format(time.RFC3339Nano) + "'::timestamptz" }
			locked := map[string]string{
				"before-start": stamp(window.sample.Add(-time.Microsecond)),
				"at-cutoff":    stamp(window.cutoff),
				"null":         "NULL::timestamptz",
				"infinite":     "'infinity'::timestamptz",
				"regression":   stamp(window.sample.Add(4 * time.Second)),
			}
			p := &installProbe{Tx: a.tx}
			p.change = func(sql string) string {
				// Return the actual inserted instant. Keep the final read
				// healthy so it cannot mask a lost intermediate sample.
				var instant string
				switch sql {
				case sessionQuery:
					instant = locked[name]
				case insertObservation:
					instant = stamp(window.sample.Add(3 * time.Second))
				case installedQuery:
					instant = stamp(window.sample.Add(5 * time.Second))
				default:
					return sql
				}
				return strings.Replace(sql, "pg_catalog.clock_timestamp()", instant, 1)
			}
			checked, err := a.s.preflight(p, f.src)
			if name == "regression" {
				if err != nil || a.s.server.cutoff != window.cutoff {
					t.Fatalf("locked reading failed or extended cutoff: %v", err)
				}
				offset := len(p.queries)
				if err = a.recordInstall(checked.install()); !errors.Is(err, errServerTime) {
					t.Fatalf("expected server time refusal at insert, got %v", err)
				}
				requireInstallTrace(t, &p.sessionProbe, offset, insertObservation, a.installation)
			} else if !errors.Is(err, errServerTime) || checked != nil || len(p.queries) != 1 || p.queries[0] != sessionQuery || f.auth.reads.Load() != 0 {
				t.Fatalf("expected server time refusal before preflight, got %v after %d statements", err, len(p.queries))
			}
			a.finish(t, db)
			before.requireChanges(t, snapshot(t, db))
		})
	}

	for _, tc := range []struct{ name, sql, witness, want string }{
		{"observation", permitObservation, `SELECT NOT EXISTS (SELECT FROM pg_constraint
			WHERE conname='receipt_cutover_observation_inert')`, "cutover observation barrier change failed"},
		{"insert", insertObservation, `SELECT count(*)=1 AND bool_and(singleton AND backend_pid=pg_backend_pid())
			FROM public.receipt_cutover_observation`, "cutover observation insert failed"},
		{"clocks", permitClocks, `SELECT NOT EXISTS (SELECT FROM pg_constraint
			WHERE conname='run_terminal_clocks_inert')`, "cutover clock barrier change failed"},
		{"tracker", createTracker, `SELECT count(*)=1 FROM pg_trigger WHERE tgrelid='public.runs'::regclass
			AND tgname='track_terminal' AND tgtype=21`, "cutover tracker creation failed"},
	} {
		trial("after/"+tc.name, tc.sql, tc.want, func(t *testing.T, p *installProbe, _ *lockTrial) {
			p.after = tc.sql
			p.witness = func() error {
				if !value[bool](t, p.Conn(), tc.witness) {
					t.Fatalf("fault before completed %s write", tc.name)
				}
				return errors.New("injected after successful write")
			}
		})
	}

	for _, tag := range []string{"INSERT 0 0", "INSERT 0 2", "UPDATE 1"} {
		trial("count/"+tag, insertObservation, "unexpected cutover insert count", func(_ *testing.T, p *installProbe, _ *lockTrial) {
			p.tag = tag
		})
	}
	const (
		mismatch     = "cutover observation mismatch"
		unreadable   = "expected one readable cutover observation"
		dataMismatch = "cutover installed data mismatch"
	)
	for _, tc := range []struct{ name, column, expression, want string }{
		{"singleton", "singleton", "FALSE", mismatch},
		{"service", "database_service", "'other'::text", mismatch},
		{"version", "migration_version", "migration_version+1", mismatch},
		{"id", "observation_id", "gen_random_uuid()", mismatch},
		{"pid", "backend_pid", "backend_pid+1", mismatch},
		{"start", "backend_start", "backend_start-interval '1 second'", mismatch},
		{"null", "observed_at", "NULL::timestamptz", unreadable},
		{"early", "observed_at", "observed_at-interval '1 day'", errServerTime.Error()},
		{"late", "observed_at", "observed_at+interval '1 day'", errServerTime.Error()},
		{"readback", "observed_at", "observed_at-interval '1 microsecond'", dataMismatch},
	} {
		last := insertObservation
		if tc.want == dataMismatch {
			last = installedQuery
		}
		trial("returning/"+tc.name, last, tc.want, func(_ *testing.T, p *installProbe, _ *lockTrial) {
			p.change = func(sql string) string {
				if sql != insertObservation {
					return sql
				}
				insert, fields, _ := strings.Cut(sql, "RETURNING ")
				return insert + "RETURNING " + strings.Replace(fields, tc.column, tc.expression, 1)
			}
		})
	}
	for _, tc := range []struct{ name, suffix string }{
		{"missing", " LIMIT 0"}, {"extra", " UNION ALL SELECT * FROM written"},
	} {
		trial("returning/"+tc.name, insertObservation, unreadable, func(_ *testing.T, p *installProbe, _ *lockTrial) {
			// The CTE reports SELECT. Preserve the successful insert tag
			// so only the cardinality of RETURNING can reject this reply.
			p.tag = "INSERT 0 1"
			p.change = func(sql string) string {
				if sql == insertObservation {
					return "WITH written AS (" + sql + ") SELECT * FROM written" + tc.suffix
				}
				return sql
			}
		})
	}
	trial("observation/regression", insertObservation, errServerTime.Error(), func(_ *testing.T, p *installProbe, _ *lockTrial) {
		// Store the same early instant we return. The final readback and
		// a later, healthy server clock would otherwise accept this row.
		p.change = func(sql string) string {
			if sql == insertObservation {
				return strings.Replace(sql, "pg_catalog.clock_timestamp()", "pg_catalog.clock_timestamp()-interval '1 day'", 1)
			}
			return sql
		}
	})

	for _, tc := range []struct{ name, ddl, witness, last, want string }{
		{"force", "ALTER TABLE public.run_terminal_clocks NO FORCE ROW LEVEL SECURITY",
			"SELECT NOT relforcerowsecurity FROM pg_class WHERE oid='public.run_terminal_clocks'::regclass",
			relationQuery, "cutover relations: catalog mismatch at heap row 173"},
		{"receipt-barrier", `ALTER TABLE public.operator_action_receipts DROP CONSTRAINT operator_action_receipts_inert,
			ADD CONSTRAINT operator_action_receipts_inert CHECK(true)`,
			"SELECT pg_get_expr(conbin,conrelid)='true' FROM pg_constraint WHERE conname='operator_action_receipts_inert'",
			keyQuery, "cutover keys: " + keyMismatch("constraint", 21)},
		{"tracker", `CREATE OR REPLACE TRIGGER track_terminal AFTER INSERT ON public.runs
			FOR EACH ROW EXECUTE FUNCTION public.fishhawk_track_run_terminal_clock()`,
			"SELECT tgtype=5 FROM pg_trigger WHERE tgrelid='public.runs'::regclass AND tgname='track_terminal'",
			trackingQuery, "cutover tracking: " + keyMismatch("binding", 3)},
	} {
		trial("installed/"+tc.name, tc.last, tc.want, func(t *testing.T, p *installProbe, _ *lockTrial) {
			p.after = createTracker
			p.witness = func() error {
				execSQL(t, p.Conn(), tc.ddl)
				if !value[bool](t, p.Conn(), tc.witness) {
					t.Fatal("missing installed defect")
				}
				return nil
			}
		})
	}

	for _, name := range []string{"journal", "clock", "receipt", "observation", "extra", "missing"} {
		trial("data/"+name, installedQuery, dataMismatch, func(t *testing.T, p *installProbe, _ *lockTrial) {
			// Plant only after the catalog checks to isolate the data read.
			p.beforeFinal = func() error {
				switch name {
				case "journal":
					execSQL(t, p.Conn(), "UPDATE public.schema_migrations SET dirty=true")
				case "clock":
					execSQL(t, p.Conn(), barrierProbes()[1].insert, args)
				case "receipt":
					execSQL(t, p.Conn(), "ALTER TABLE public.operator_action_receipts DROP CONSTRAINT operator_action_receipts_inert")
					execSQL(t, p.Conn(), barrierProbes()[0].insert, args)
				case "extra":
					execSQL(t, p.Conn(), "ALTER TABLE public.receipt_cutover_observation DROP CONSTRAINT receipt_cutover_observation_pkey")
					execSQL(t, p.Conn(), barrierProbes()[2].insert, args)
				case "missing":
					execSQL(t, p.Conn(), `ALTER TABLE public.receipt_cutover_observation DISABLE TRIGGER receipt_cutover_observation_immutable;
						DELETE FROM public.receipt_cutover_observation;
						ALTER TABLE public.receipt_cutover_observation ENABLE ALWAYS TRIGGER receipt_cutover_observation_immutable`)
				case "observation":
					execSQL(t, p.Conn(), `ALTER TABLE public.receipt_cutover_observation DISABLE TRIGGER receipt_cutover_observation_immutable;
						UPDATE public.receipt_cutover_observation SET database_service='other';
						ALTER TABLE public.receipt_cutover_observation ENABLE ALWAYS TRIGGER receipt_cutover_observation_immutable`)
				}
				return nil
			}
		})
	}

	trial("final/query", installedQuery, "cutover final query failed", func(_ *testing.T, p *installProbe, _ *lockTrial) {
		p.beforeFinal = func() error { return errors.New("injected final query failure") }
	})
	const unreadableFinal = "unreadable cutover final result"
	withInstant := func(sql, expression string) string {
		return "WITH reply(intact,timely,stamp) AS (" + sql + ") SELECT intact,timely," + expression + " FROM reply"
	}
	for _, tc := range []struct{ name, expr, suffix, want string }{
		{"missing", "", " LIMIT 0", unreadableFinal},
		{"extra", "", " UNION ALL SELECT true,true,clock_timestamp()", unreadableFinal},
		{"uncertain", "NULL::timestamptz", "", unreadableFinal},
		{"infinite", "'infinity'::timestamptz", "", unreadableFinal},
		{"backwards", "$6::timestamptz-interval '1 microsecond'", "", errServerTime.Error()},
		{"equal", "$7::timestamptz", "", errServerTime.Error()},
		{"late", "$7::timestamptz+interval '1 microsecond'", "", errServerTime.Error()},
	} {
		// Vary the returned instant while preserving a true server verdict.
		trial("final/"+tc.name, installedQuery, tc.want, func(_ *testing.T, p *installProbe, _ *lockTrial) {
			p.change = func(sql string) string {
				if sql != installedQuery {
					return sql
				}
				if tc.expr == "" {
					return sql + tc.suffix
				}
				return withInstant(sql, tc.expr)
			}
		})
	}
	// Conversely, force the real SQL predicate to reject while the
	// returned instant alone would pass the client comparison.
	for _, tc := range []struct{ name, sample string }{
		{"backwards", "$6::timestamptz-interval '1 microsecond'"},
		{"equal", "$7::timestamptz"},
		{"late", "$7::timestamptz+interval '1 microsecond'"},
	} {
		trial("server/"+tc.name, installedQuery, errServerTime.Error(), func(_ *testing.T, p *installProbe, _ *lockTrial) {
			p.change = func(sql string) string {
				if sql != installedQuery {
					return sql
				}
				sql = strings.Replace(sql, "pg_catalog.clock_timestamp()", tc.sample, 1)
				return withInstant(sql, "$6::timestamptz")
			}
		})
	}
	trial("client/expired", installedQuery, errTotal.Error(), func(_ *testing.T, _ *installProbe, a *lockTrial) {
		a.afterQuery = func() {
			if lastQuery(a.queries) == installedQuery {
				a.clock.atElapsed(a.s.budget, a.s.claim.Total+time.Second)
			}
		}
	})
}
