package receiptcutover

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
)

const (
	wantLocked  = "expected locked cutover heaps"
	wantJournal = "expected one clean cutover journal row at release"
	wantRelease = "cutover release mismatch"
)

func preflightTrial(t *testing.T, db *fixture, f *claimFixture) *lockTrial {
	t.Helper()
	c, err := claimAttempt(t.Context(), f.input, f.src, f.proof)
	if err != nil {
		t.Fatal(err)
	}
	a := &lockTrial{}
	a.configure = func(cfg *pgx.ConnConfig) { cfg.Tracer = a }
	a.s, err = a.factory().open(migrationURL(t, db), c, startBudget(t.Context(), c.attempt))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if !a.s.conn.IsClosed() {
			if err := a.s.release(a.tx); err != nil {
				t.Error(err)
			}
		}
	})
	return a
}

func lockedPreflight(t *testing.T, db *fixture, f *claimFixture) *lockTrial {
	t.Helper()
	a := preflightTrial(t, db, f)
	if err := a.acquire(); err != nil {
		t.Fatal(err)
	}
	return a
}

// Record the first forbidden operation even when rollback would mask it.
// All checks after the session read must have their own bounded refresh.
func checkPreflight(t *testing.T, db *fixture, a *lockTrial, before dbSnapshot, src releaseSource, want, last string) {
	t.Helper()
	offset := len(a.queries)
	start := time.Now()
	checked, err := a.s.preflight(a.tx, src)
	t.Logf("preflight=%s", time.Since(start))
	queries := a.queries[offset:]
	got := ""
	if err != nil {
		got = err.Error()
	}
	var final string
	if len(queries) != 0 {
		final = queries[len(queries)-1]
	}
	if got != want || (checked != nil) != (want == "") || !strings.Contains(final, last) {
		t.Fatalf("want %q through %.38q, got %q checked=%t statements=%d last=%.55q",
			want, last, got, checked != nil, len(queries), final)
	}
	steps := []string{sessionQuery, lockedHeapsQuery, "has_table_privilege", "row_security_active", journalQuery,
		"FROM ONLY public.receipt_cutover_observation", "FROM ONLY public.operator_action_receipts",
		"FROM ONLY public.run_terminal_clocks", relationQuery, keyQuery, trackingQuery}
	for i, query := range queries {
		if a.deadlines[offset+i].IsZero() || i/2 >= len(steps) ||
			(i%2 == 1 && query != refreshQuery) || (i%2 == 0 && !strings.Contains(query, steps[i/2])) {
			t.Fatalf("unexpected or unbounded preflight statement %d: %.60q", i, query)
		}
	}
	if checked != nil {
		// Changing upstream values must not retarget the handoff. Exercise
		// the actual transaction and independently witness its live locks.
		s := a.s
		id, authorized := s.identity, s.claim.attempt
		s.identity, s.claim.attempt = sessionIdentity{}, attempt{}
		var pid uint32
		err := checked.tx.QueryRow(t.Context(), "SELECT pg_backend_pid()").Scan(&pid)
		if err != nil || pid != id.PID || checked.session != s || checked.tx != a.tx ||
			checked.attempt != authorized || checked.identity != id || len(queries) != len(steps)*2-1 {
			t.Fatalf("lost checked transaction or observation inputs: pid=%d err=%v", pid, err)
		}
		s.identity, s.claim.attempt = id, authorized
		checkGranted(t, db.reader, pid, true, expectedLocks(t, db))
	}
	if errors.Is(err, errTotal) {
		// Wait for the live watchdog to close the socket before attempting
		// rollback. No positive rollback reply can arrive on this path.
		select {
		case <-a.s.budget.done:
		case <-time.After(timescale.D(5 * time.Second)):
			t.Fatal("deadline did not close transport")
		}
		if err := a.s.release(a.tx); err == nil || err.Error() != "cutover rollback unconfirmed" ||
			a.queries[len(a.queries)-1] != "rollback" || a.closes.Load() != 1 {
			t.Fatalf("expected unconfirmed rollback on the expired socket, got %v", err)
		}
		requireSessionExit(t, db, a.s)
		requireLocks(t, db.reader, a.s.identity.PID)
	} else {
		a.finish(t, db)
	}
	before.requireChanges(t, snapshot(t, db))
}

func TestCutoverPreflight(t *testing.T) {
	_, tip := migrationSource(t)
	for _, tc := range preflightDrifts() {
		t.Run(tc.name, func(t *testing.T) {
			db := newFixture(t)
			if tc.sql != "" {
				execSQL(t, db.writer, tc.sql)
			}
			before := snapshot(t, db)
			f := newClaimFixture(t, db, tip)
			a := lockedPreflight(t, db, f)
			checkPreflight(t, db, a, before, f.src, tc.want, tc.last)
			if f.auth.claims.Load() != 1 || f.auth.reads.Load() != 1 {
				t.Fatal("expected one consumption and one locked recheck")
			}
		})
	}

	t.Run("missing", func(t *testing.T) {
		db := newFixture(t)
		execSQL(t, db.writer, "DROP TABLE public.schema_migrations")
		before := snapshot(t, db)
		a := newLockTrial(t, db, readClock)
		const lock = "LOCK TABLE ONLY public.schema_migrations IN SHARE MODE"
		if err := a.acquire(); err == nil || err.Error() != "cutover lock failed: "+lock ||
			a.queries[len(a.queries)-1] != lock || a.s.budget.acquisitionEvidence().Complete {
			t.Fatalf("missing journal crossed lock boundary: %v", err)
		}
		a.finish(t, db)
		before.requireChanges(t, snapshot(t, db))
	})

	for _, name := range []string{"version", "sha", "invalid", "matching-other-journal"} {
		t.Run("release/"+name, func(t *testing.T) {
			db := newFixture(t)
			f := newClaimFixture(t, db, tip)
			src := f.src
			switch name {
			case "version":
				src.version = "v2.0.0"
			case "sha":
				src.gitSHA = strings.Repeat("1", 40)
			case "invalid":
				src.files = nil
			case "matching-other-journal":
				// A real grant for another binary, with its own clean
				// journal. Both agree independently of the running build.
				f = newClaimFixture(t, db, tip+1)
				next := fmt.Sprintf("%04d_other", tip+1)
				f.src.files = migrationFiles(next+".up.sql", next+".down.sql")
				execSQL(t, db.writer, "UPDATE public.schema_migrations SET version=version+1")
				if !cleanJournal(t, db.reader, tip+1) {
					t.Fatal("wrong peer journal")
				}
			}
			before := snapshot(t, db)
			a := lockedPreflight(t, db, f)
			checkPreflight(t, db, a, before, src, wantRelease, sessionQuery)
		})
	}

	t.Run("evidence", func(t *testing.T) {
		for _, probe := range barrierProbes() {
			t.Run(probe.table, func(t *testing.T) {
				db := newFixture(t)
				plantEvidence(t, db, probe, tip)
				before := snapshot(t, db)
				f := newClaimFixture(t, db, tip)
				a := lockedPreflight(t, db, f)
				want := map[string]string{
					"operator_action_receipts":    "existing operator receipts",
					"run_terminal_clocks":         "existing terminal clocks",
					"receipt_cutover_observation": "existing cutover observation",
				}
				checkPreflight(t, db, a, before, f.src, want[probe.table], "FROM ONLY public."+probe.table)
			})
		}
	})
	t.Run("session", func(t *testing.T) { checkPreflightSession(t, tip) })
	t.Run("visibility", func(t *testing.T) { checkVisibility(t, tip) })
	t.Run("faults", func(t *testing.T) { checkPreflightFaults(t, tip) })
}

type preflightDrift struct {
	name, sql, want, last string
}

func preflightDrifts() []preflightDrift {
	const update = "UPDATE public.schema_migrations SET "
	return []preflightDrift{
		{"tip", "", "", trackingQuery},
		{"unrelated", "ALTER TABLE public.runs ADD COLUMN extra text", "", trackingQuery},
		{"lower", update + "version=version-1", wantJournal, journalQuery},
		{"higher", update + "version=version+1", wantJournal, journalQuery},
		{"dirty", update + "dirty=true", wantJournal, journalQuery},
		{"empty", "DELETE FROM public.schema_migrations", wantJournal, journalQuery},
		{"multiple", "INSERT INTO public.schema_migrations VALUES (138,false)", wantJournal, journalQuery},
		{"null-dirty", "ALTER TABLE public.schema_migrations ALTER dirty DROP NOT NULL; " + update + "dirty=NULL", wantJournal, journalQuery},
		{"inheritance", "CREATE TABLE public.hidden () INHERITS(public.schema_migrations)", wantLocked, lockedHeapsQuery},
		{"unlogged", "ALTER TABLE public.schema_migrations SET UNLOGGED", wantLocked, lockedHeapsQuery},
		{"view", `ALTER TABLE public.schema_migrations RENAME TO saved;
			CREATE VIEW public.schema_migrations AS SELECT * FROM public.saved`, wantLocked, lockedHeapsQuery},
		{"relations", "ALTER TABLE public.run_terminal_clocks NO FORCE ROW LEVEL SECURITY",
			"cutover relations: catalog mismatch at heap row 173", relationQuery},
		{"keys", `ALTER TABLE public.run_terminal_clocks DROP CONSTRAINT run_terminal_clocks_inert,
			ADD CONSTRAINT run_terminal_clocks_inert CHECK(true)`, "cutover keys: " + keyMismatch("constraint", 48), keyQuery},
		{"tracking", attachTracker, "cutover tracking: " + trackingCount(1), trackingQuery},
	}
}

func plantEvidence(t *testing.T, db *fixture, probe barrierProbe, tip int) {
	t.Helper()
	args := seedProbes(t, db.writer, createOldRun(t, db.writer, "failed").ID, tip)
	table := pgx.Identifier{"public", probe.table}.Sanitize()
	execSQL(t, db.writer, "ALTER TABLE "+table+" DROP CONSTRAINT "+pgx.Identifier{probe.table + "_inert"}.Sanitize())
	execSQL(t, db.writer, probe.insert, args)
	if value[int](t, db.reader, "SELECT count(*) FROM "+table) != 1 {
		t.Fatalf("unfiltered observer did not see one committed %s row", probe.table)
	}
}

// PostgreSQL won't change isolation after the first read. Replay the
// captured lock statements in a new transaction, varying only isolation
// or the selected lock mode. The session advisory lock survives rollback.
func replayLocks(t *testing.T, db *fixture, a *lockTrial, level pgx.TxIsoLevel, weak int) {
	t.Helper()
	locks := slices.Clone(a.queries)
	if err := rollbackSession(a.tx); err != nil {
		t.Fatal(err)
	}
	var err error
	a.tx, err = a.s.conn.BeginTx(t.Context(), pgx.TxOptions{IsoLevel: level})
	if err != nil {
		t.Fatal(err)
	}
	want := expectedLocks(t, db)
	if weak == 0 {
		// Keep the previous completion evidence but no table locks.
		want = want[:1]
		if _, err := a.s.before(a.tx, a.s.budget.installing); err != nil {
			t.Fatal(err)
		}
	} else {
		index := 0
		for i, sql := range locks {
			if !strings.HasPrefix(sql, "LOCK TABLE") {
				continue
			}
			index++
			if index == weak {
				table, _, _ := strings.Cut(sql, " IN ")
				sql = table + " IN ACCESS SHARE MODE"
				want[index].mode = "AccessShareLock"
			}
			if err := a.s.takeLock(a.tx, sql, i == len(locks)-1); err != nil {
				t.Fatal(err)
			}
		}
	}
	requireLocks(t, db.reader, a.s.identity.PID, want...)
	if value[string](t, a.s.conn, "SHOW transaction_isolation") != string(level) {
		t.Fatal("failed to establish actual isolation")
	}
}

func checkPreflightSession(t *testing.T, tip int) {
	db := newFixture(t)
	for i, name := range []string{"new-transaction", "weak/schema_migrations", "weak/runs", "weak/operator_action_receipts",
		"weak/run_terminal_clocks", "weak/receipt_cutover_observation"} {
		t.Run(name, func(t *testing.T) {
			before := snapshot(t, db)
			f := newClaimFixture(t, db, tip)
			a := lockedPreflight(t, db, f)
			replayLocks(t, db, a, pgx.ReadCommitted, i)
			checkPreflight(t, db, a, before, f.src, wantLocked, lockedHeapsQuery)
		})
	}
	for _, tc := range []struct {
		name, problem string
	}{
		{"read uncommitted", "cutover requires read committed"},
		{"repeatable read", "cutover requires read committed"},
		{"serializable", "cutover requires read committed"},
		{"settings", "unsafe cutover session settings"},
		{"service", "unverified database service"},
		{"lost-exclusion", wantLocked},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := snapshot(t, db)
			f := newClaimFixture(t, db, tip)
			a := lockedPreflight(t, db, f)
			last := sessionQuery
			switch tc.name {
			case "settings":
				execSQL(t, a.s.conn, "SET LOCAL row_security=on")
			case "service":
				a.s.claim.trust.Owner = missingService{f.owner}
			case "lost-exclusion":
				if !value[bool](t, a.s.conn, "SELECT pg_advisory_unlock($1::bigint)", a.s.key) {
					t.Fatal("missing original exclusion")
				}
				last = lockedHeapsQuery
			default:
				replayLocks(t, db, a, pgx.TxIsoLevel(tc.name), -1)
			}
			checkPreflight(t, db, a, before, f.src, tc.problem, last)
		})
	}
	for _, tc := range evidenceDefects() {
		t.Run(tc.name, func(t *testing.T) {
			before := snapshot(t, db)
			f := newClaimFixture(t, db, tip)
			a := lockedPreflight(t, db, f)
			tc.apply(f)
			checkPreflight(t, db, a, before, f.src, tc.problem, sessionQuery)
		})
	}
}

// As in postgres_test.pg16CreateRole, retain the clone's socket and
// connection options. The admin remains an independent, unfiltered reader.
func restrictedOwner(t *testing.T, db *fixture, missingSelect bool) *fixture {
	t.Helper()
	login, password := "cutover-"+uuid.NewString(), uuid.NewString()
	role := pgx.Identifier{login}.Sanitize()
	if _, err := db.writer.Exec(t.Context(), "CREATE ROLE "+role+" LOGIN NOBYPASSRLS NOSUPERUSER PASSWORD '"+password+"'"); err != nil {
		t.Fatalf("create restricted login: %T", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), timescale.D(10*time.Second))
		defer cancel()
		if _, err := db.writer.Exec(ctx, "REASSIGN OWNED BY "+role+" TO CURRENT_USER; DROP OWNED BY "+role+"; DROP ROLE "+role); err != nil {
			t.Errorf("remove restricted owner: %v", err)
		}
	})
	execSQL(t, db.writer, "GRANT "+role+" TO CURRENT_USER WITH INHERIT TRUE, SET TRUE; "+
		"GRANT USAGE,CREATE ON SCHEMA public TO "+role+"; "+
		"GRANT UPDATE ON public.schema_migrations TO "+role+"; "+
		"ALTER TABLE public.runs OWNER TO "+role+"; "+
		"ALTER TABLE public.operator_action_receipts OWNER TO "+role+"; "+
		"ALTER TABLE public.run_terminal_clocks OWNER TO "+role+"; "+
		"ALTER TABLE public.receipt_cutover_observation OWNER TO "+role)
	if !missingSelect {
		execSQL(t, db.writer, "GRANT SELECT ON public.schema_migrations TO "+role)
	}
	u, err := url.Parse(db.dsn)
	if err != nil {
		t.Fatal("invalid clone URL")
	}
	u.User = url.UserPassword(login, password)
	q := u.Query()
	q.Del("user")
	q.Del("password")
	u.RawQuery = q.Encode()
	owner := &fixture{dsn: u.String()}
	owner.reader = owner.connect(t)
	if owner.reader.Config().User != login {
		t.Fatal("restricted login did not take effect")
	}
	return owner
}

func checkVisibility(t *testing.T, tip int) {
	for _, missing := range []bool{false, true} {
		name := "filtered"
		if missing {
			name = "no-select"
		}
		t.Run(name, func(t *testing.T) {
			db := newFixture(t)
			if !missing {
				plantEvidence(t, db, barrierProbes()[2], tip)
			}
			owner := restrictedOwner(t, db, missing)
			const observation = "SELECT count(*) FROM public.receipt_cutover_observation"
			query, want, last := observation, "filtered cutover evidence", "row_security_active"
			if missing {
				query, want, last = "SELECT count(*) FROM public.schema_migrations", "missing cutover SELECT privilege", "has_table_privilege"
			} else {
				execSQL(t, owner.reader, "SET row_security=on")
				if value[int](t, owner.reader, observation) != 0 || value[int](t, db.reader, observation) != 1 {
					t.Fatal("expected a hidden row visible only to the independent observer")
				}
			}
			execSQL(t, owner.reader, "SET row_security=off")
			_, err := owner.reader.Exec(t.Context(), query)
			var pg *pgconn.PgError
			if !errors.As(err, &pg) || pg.Code != "42501" || strings.Contains(pg.Message, "row-level security") == missing {
				t.Fatalf("expected the specific access refusal for %s: %v", name, err)
			}
			before := snapshot(t, db)
			f := newClaimFixture(t, owner, tip)
			a := lockedPreflight(t, owner, f)
			checkPreflight(t, db, a, before, f.src, want, last)
		})
	}
}

// Supply a faulty result for one otherwise real statement, on the locked
// transaction. The tracer still sees the attempted read and any later SQL.
type preflightRows struct {
	pgx.Tx
	replacement string
}

func (p preflightRows) Query(ctx context.Context, query string, args ...any) (pgx.Rows, error) {
	if query == journalQuery {
		return p.Tx.Query(ctx, query+p.replacement, args...)
	}
	return p.Tx.Query(ctx, query, args...)
}

func checkPreflightFaults(t *testing.T, tip int) {
	db := newFixture(t)
	for _, tc := range []struct {
		name, replacement, want, last string
	}{
		{"null", " HAVING false UNION ALL SELECT NULL::boolean", "unreadable cutover preflight result", journalQuery},
		{"missing", " OFFSET 1", "unreadable cutover preflight result", journalQuery},
		{"extra", " UNION ALL SELECT true", "unreadable cutover preflight result", journalQuery},
		{"query", "", "cutover preflight query failed", lockedHeapsQuery},
		{"refresh", "", "cutover wait refresh failed", refreshQuery},
		{"late", "", errTotal.Error(), trackingQuery},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := snapshot(t, db)
			f := newClaimFixture(t, db, tip)
			a := lockedPreflight(t, db, f)
			switch tc.name {
			case "refresh":
				a.cancelAt = len(a.queries) + 2
			case "query":
				a.cancelAt = len(a.queries) + 3
			case "late":
				a.afterQuery = func() {
					if a.queries[len(a.queries)-1] == trackingQuery {
						atElapsed(a.s.budget, f.want.Total)
					}
				}
			default:
				a.tx = preflightRows{a.tx, tc.replacement}
			}
			checkPreflight(t, db, a, before, f.src, tc.want, tc.last)
		})
	}
}

func TestCutoverAfterWait(t *testing.T) {
	_, tip := migrationSource(t)
	// Only the blocking transaction may change the before image. Capture
	// its exact catalog or row delta (including OIDs and xmin) on the peer
	// and witness publication independently, without reading locked heaps.
	const triggers = `SELECT json_agg(g ORDER BY oid)::text FROM pg_trigger g
		WHERE tgrelid IN (SELECT oid FROM pg_class WHERE relnamespace='public'::regnamespace)
		OR tgfoid IN (SELECT oid FROM pg_proc WHERE pronamespace='public'::regnamespace)`
	const journal = `SELECT json_agg(json_build_array(tableoid,xmin,r)
		ORDER BY tableoid,ctid)::text FROM public.schema_migrations r`
	for _, tc := range []struct {
		name, sql, held, want, last string
		lock                        int
		changes                     map[string]string
	}{
		{"attachment", attachTracker, "ShareRowExclusiveLock", "cutover tracking: " + trackingCount(1),
			trackingQuery, 2, map[string]string{"triggers": triggers, "dependencies": dependencySQL}},
		{"last-heap", "ALTER TABLE public.receipt_cutover_observation NO FORCE ROW LEVEL SECURITY",
			"AccessExclusiveLock", "cutover relations: catalog mismatch at heap row 172",
			relationQuery, 5, map[string]string{"catalog": catalogSQL}},
		{"journal", "UPDATE public.schema_migrations SET version=version+1", "RowExclusiveLock",
			wantJournal, journalQuery, 1, map[string]string{"schema_migrations": journal}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := newFixture(t)
			f := newClaimFixture(t, db, tip)
			before := snapshot(t, db)
			want := expectedLocks(t, db)
			a := preflightTrial(t, db, f)
			execSQL(t, db.reader, "SET search_path=pg_catalog, pg_temp")
			execSQL(t, db.writer, "BEGIN; SET LOCAL search_path=pg_catalog, pg_temp")
			execSQL(t, db.writer, tc.sql)
			ctx, cancel := context.WithTimeout(t.Context(), timescale.D(5*time.Second))
			defer cancel()
			p := startSQL(a.acquire)
			defer p.join(t)
			defer func() {
				if db.writer.PgConn().TxStatus() != 'I' {
					release, stop := context.WithTimeout(context.Background(), timescale.D(10*time.Second))
					defer stop()
					if _, err := db.writer.Exec(release, "ROLLBACK"); err != nil {
						t.Errorf("release peer: %v", err)
					}
				}
			}()
			wait := waitForLock(t, ctx, db.reader, db.writer.PgConn().PID(), tc.held, p.done)
			if wait.pid != a.s.identity.PID || wait.lockSample != want[tc.lock] || f.auth.reads.Load() != 0 {
				t.Fatalf("wrong blocker or premature recheck: %+v reads=%d", wait, f.auth.reads.Load())
			}
			requireLocks(t, db.reader, wait.pid, want[:tc.lock]...)
			for name, sql := range tc.changes {
				peer := value[string](t, db.writer, sql)
				if peer == before[name] || value[string](t, db.reader, sql) != before[name] {
					t.Fatalf("expected private peer change in %s", name)
				}
				before[name] = peer
			}
			execSQL(t, db.writer, "COMMIT")
			if err := p.join(t); err != nil {
				t.Fatal(err)
			}
			for name, sql := range tc.changes {
				if value[string](t, db.reader, sql) != before[name] {
					t.Fatalf("did not see committed peer %s", name)
				}
			}
			if len(a.queries) != 15 || a.queries[14] != "LOCK TABLE ONLY public.receipt_cutover_observation IN ACCESS EXCLUSIVE MODE" {
				t.Fatal("expected only acquisition before fresh reads")
			}
			checkPreflight(t, db, a, before, f.src, tc.want, tc.last)
		})
	}
}
