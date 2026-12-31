package postgres_test

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/golang-migrate/migrate/v4/database"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/postgres"
	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
)

type opLockCase struct {
	boundary             rollbackBoundary
	name, parent         string
	up, late, free       bool
	inherited, statement int
}

func (tc opLockCase) target() uint {
	if tc.up {
		return tc.boundary.version
	}
	return tc.boundary.version - 1
}

// Sample only lock metadata and the committed journal. Resolving a blocked
// relation here, or calling MigrateVersion, could queue behind the migrator.
func (tc opLockCase) waiter(t *testing.T, ctx context.Context, db historicalDB, key string, relation, heap uint32) (int, time.Time) {
	t.Helper()
	const sample = `WITH locks AS MATERIALIZED (SELECT * FROM pg_locks)
		SELECT w.pid,w.waitstart,w.mode,b.mode,a.objid::text,
			(SELECT string_agg(version||'/'||dirty,',') FROM public.schema_migrations),
			EXISTS (SELECT FROM locks r WHERE r.pid=w.pid AND r.granted AND r.relation=$3
				AND r.mode='AccessExclusiveLock'),
			EXISTS (SELECT FROM locks r WHERE r.pid=w.pid AND r.granted AND r.relation=$3
				AND r.mode='AccessShareLock')
		FROM locks w JOIN locks b ON b.pid=$1 AND b.granted AND b.relation=w.relation AND b.database=w.database
		JOIN locks a ON a.pid=w.pid AND a.database=w.database
		WHERE w.locktype='relation' AND w.relation=$2 AND NOT w.granted AND w.waitstart IS NOT NULL
		  AND w.database=(SELECT oid FROM pg_database WHERE datname=current_database())
		  AND b.locktype='relation' AND b.pid=ANY(pg_blocking_pids(w.pid))
		  AND a.locktype='advisory' AND a.granted AND a.mode='ExclusiveLock' AND a.classid=0 AND a.objsubid=1`
	blocker := db.writer.PgConn().PID()
	for {
		var pid int
		var since time.Time
		var mode, held, advisory, journal string
		var exclusive, read bool
		err := db.reader.QueryRow(ctx, sample, blocker, relation, heap).Scan(
			&pid, &since, &mode, &held, &advisory, &journal, &exclusive, &read)
		if errors.Is(err, pgx.ErrNoRows) {
			time.Sleep(20 * time.Millisecond)
			continue
		}
		if err != nil {
			t.Errorf("missing live wait on OID %d behind %d: %v", relation, blocker, err)
			return 0, time.Time{}
		}
		t.Logf("blocker=%d/%s waiter=%d/%s oid=%d waitstart=%s advisory=%s journal=%s heap=%d exclusive=%t read=%t",
			blocker, held, pid, mode, relation, since, advisory, journal, heap, exclusive, read)
		want, peer := "AccessExclusiveLock", "AccessShareLock"
		if tc.up {
			want, peer = "ShareRowExclusiveLock", "RowExclusiveLock"
		} else if tc.late {
			peer = "ShareLock"
		}
		if mode != want || held != peer || advisory != key || journal != fmt.Sprintf("%d/true", tc.target()) {
			t.Errorf("want %s behind %s with advisory=%s dirty=%d", want, peer, key, tc.target())
		}
		if exclusive != (tc.parent != "") || (relation == heap && read) {
			t.Errorf("heap lock order: exclusive=%t prior AccessShare=%t while waiting on %d", exclusive, read, relation)
		}
		return pid, since
	}
}

func (tc opLockCase) opLockRelease(t *testing.T, db historicalDB, pid int, key string) {
	t.Helper()
	ctx, cancel := pg16Context()
	defer cancel()
	if err := db.writer.Close(ctx); err != nil {
		t.Fatal(err)
	}
	pg16WaitForExit(t, db.reader, []*pgx.Conn{db.writer})
	for pid != 0 && repositoryValue[bool](t, db.reader, "SELECT EXISTS (SELECT FROM pg_stat_activity WHERE pid=$1 AND datname=current_database())", pid) {
		select {
		case <-ctx.Done():
			t.Fatal("migration backend survived", pid)
		case <-time.After(20 * time.Millisecond):
		}
	}
	probe := migrationConn(t, db.url)
	repositoryExec(t, probe, "BEGIN")
	defer op137Rollback(t, probe, "ROLLBACK")
	if !repositoryValue[bool](t, probe, "SELECT pg_try_advisory_xact_lock($1::text::bigint)", key) {
		t.Error("journal advisory lock survived migration")
	}
	parents := "public.accounts, public.runs, public.audit_entries"
	if tc.boundary.table == clockTable {
		parents = "public.runs"
	}
	repositoryExec(t, probe, "LOCK TABLE "+parents+" IN ACCESS EXCLUSIVE MODE NOWAIT")
	if repositoryValue[bool](t, probe, "SELECT to_regclass($1) IS NOT NULL", tc.boundary.table) {
		repositoryExec(t, probe, "LOCK TABLE ONLY "+tc.boundary.table+" IN ACCESS EXCLUSIVE MODE NOWAIT")
	}
	t.Logf("reacquired advisory=%s and exclusive relation locks", key)
}

// L1/2: without zero handling the peer release permits success. L3/4:
// preserving 3500ms exceeds the ceiling. L5/6: forcing 2000ms stretches
// 750ms waits, including the parent at DROP. L15: resetting just before
// DROP lets the parent wait outlive the cap and the reversal commit.
func (tc opLockCase) run(t *testing.T, db historicalDB, key string, migrate func() error, relation, heap uint32) error {
	t.Helper()
	if tc.free {
		err := migrate()
		tc.opLockRelease(t, db, 0, key)
		return err
	}
	finished := make(chan error, 1)
	release := time.After(timescale.D(4 * time.Second))
	go func() { finished <- migrate() }()
	ctx, cancel := context.WithTimeout(t.Context(), timescale.D(3*time.Second))
	defer cancel()
	pid, since := tc.waiter(t, ctx, db, key, relation, heap)
	if tc.late {
		if _, err := db.writer.Exec(ctx, "COMMIT"); err != nil {
			t.Errorf("commit competing index: %v", err)
		}
	}

	// Bound even a missing SQL deadline. Release a stuck wait independently
	// and still collect the actual driver result and committed state.
	var err error
	select {
	case err = <-finished:
	case <-release:
		t.Error("migration exceeded peer hold interval")
		if !tc.late {
			op137Rollback(t, db.writer, "ROLLBACK")
		}
		select {
		case err = <-finished:
		case <-time.After(timescale.D(3 * time.Second)):
			t.Fatal("migration did not exit after release")
		}
	}
	if pid != 0 && !tc.late {
		wait := repositoryValue[time.Time](t, db.reader, "SELECT clock_timestamp()").Sub(since)
		if !repositoryValue[bool](t, db.reader, `SELECT EXISTS (SELECT FROM pg_locks
			WHERE pid=$1 AND locktype='relation' AND relation=$2 AND granted)`, db.writer.PgConn().PID(), relation) {
			t.Error("peer released before migration returned")
		}
		want := 2 * time.Second
		if tc.inherited > 0 && tc.inherited < 2000 {
			want = time.Duration(tc.inherited) * time.Millisecond
		}
		if tc.statement != 0 {
			want = time.Duration(tc.statement) * time.Millisecond
		}
		t.Logf("waiter=%d lock=%dms statement=%dms wait through return=%s", pid, tc.inherited, tc.statement, wait)
		if wait < want-50*time.Millisecond || wait > want+timescale.D(600*time.Millisecond) {
			t.Errorf("DDL wait %s outside budget %s", wait, want)
		}
	}
	if db.writer.PgConn().TxStatus() != 'I' {
		op137Rollback(t, db.writer, "ROLLBACK")
	}
	tc.opLockRelease(t, db, pid, key)
	return err
}

func (tc opLockCase) check(t *testing.T) {
	timer := pg16StartTiming(t)
	defer timer.done()
	dsn := pgtest.NewURL(t)
	b := tc.boundary
	from := b.version
	if tc.up {
		from--
	}
	downThrough(t, dsn, fmt.Sprintf("%04d", from+1))
	db := historicalOpen(t, timer, dsn, from)
	checkReceiptVersion(t, dsn, db.reader, from, false)
	populateProgressHistory(t, db)
	run := db.boundRun(t)
	before := opCatSnapshot(t, db.reader)
	heap, column := before.oid, "verb"
	if b.table == clockTable {
		heap, column = before.clockOID, "terminal_since"
		if !tc.up {
			clockCheck(t, db.reader)
		}
	} else if !tc.up {
		opCatCheck(t, db.reader)
	}
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal("invalid migration fixture URL")
	}
	q := u.Query()
	q.Set("lock_timeout", fmt.Sprint(tc.inherited))
	q.Set("statement_timeout", fmt.Sprint(tc.statement))
	u.RawQuery = q.Encode()
	key, err := database.GenerateAdvisoryLockId(u.Path, "public", "schema_migrations")
	if err != nil {
		t.Fatal(err)
	}
	migrate := func() error { return postgres.MigrateDown(u.String()) }
	if tc.up {
		pairs := b.pairs(t)
		migrate = func() error { return op137Step(u.String(), pairs, true) }
	}

	relation := heap
	if !tc.free {
		repositoryExec(t, db.writer, "BEGIN")
		switch {
		case tc.up:
			relation = repositoryValue[uint32](t, db.reader, "SELECT 'public.runs'::regclass::oid")
			if repositoryValue[uint32](t, db.writer, "UPDATE public.runs SET state=state WHERE id=$1 RETURNING tableoid", run.ID) != relation {
				t.Fatal("conflicting DML missed runs")
			}
		case tc.parent != "":
			parent := pgx.Identifier{"public", tc.parent}.Sanitize()
			relation = repositoryValue[uint32](t, db.reader, "SELECT $1::regclass::oid", parent)
			repositoryExec(t, db.writer, "LOCK TABLE ONLY "+parent+" IN ACCESS SHARE MODE")
		case tc.late:
			// L14: without early locking, DROP queues after a heap
			// read and can silently remove the newly committed index.
			repositoryExec(t, db.writer, "CREATE INDEX op_lock_peer ON "+b.table+" ("+column+")")
			t.Logf("uncommitted index oid=%d on heap=%d", repositoryValue[uint32](t, db.writer,
				"SELECT indexrelid FROM pg_index WHERE indexrelid='public.op_lock_peer'::regclass AND indrelid=$1 AND indisvalid", heap), heap)
			// Predict the durable catalog from the creating session. Release
			// the snapshot's journal read lock before dirty marking.
			repositoryExec(t, db.writer, "SAVEPOINT witness")
			before = opCatSnapshot(t, db.writer)
			repositoryExec(t, db.writer, "ROLLBACK TO witness")
			if repositoryValue[bool](t, db.reader, "SELECT to_regclass('public.op_lock_peer') IS NOT NULL") {
				t.Fatal("peer index visible before commit")
			}
		default:
			repositoryExec(t, db.writer, "LOCK TABLE ONLY "+b.table+" IN ACCESS SHARE MODE")
		}
	}
	err = tc.run(t, db, key, migrate, relation, heap)
	observe := func() *pgx.Conn { return migrationConn(t, dsn) }
	if tc.free {
		if err != nil {
			t.Fatalf("uncontended migration failed: %s", pg16ErrorCode(err))
		}
		read := observe()
		checkReceiptVersion(t, dsn, read, tc.target(), false)
		if tc.up {
			b.previous(t, read, before)
		} else {
			after := opCatSnapshot(t, read)
			if b.table == clockTable {
				opCatCheck(t, read)
				if after.clockOID != 0 || after.trackerOID != 0 || after.oid != before.oid || after.rows != before.rows {
					t.Error("uncontended DROP left clock objects or changed receipts")
				}
			} else if after.oid != 0 {
				t.Error("uncontended DROP left receipts")
			}
			if after.legacy != before.legacy || after.seed != before.seed || after.identities != before.identities {
				t.Error("uncontended DROP changed earlier data")
			}
		}
		return
	}

	want := migrationRefusal{code: "55P03", reason: "canceling statement due to lock timeout"}
	switch {
	case tc.late:
		want.code = "P0001"
		want.reason = fmt.Sprintf("%04d down: unexpected dependency on %s", b.version, strings.TrimPrefix(b.table, "public."))
	case tc.statement != 0:
		want.code, want.reason = "57014", "canceling statement due to statement timeout"
	}
	if !tc.up && !tc.late {
		want.statement = "LOCK TABLE ONLY " + b.table + " IN ACCESS EXCLUSIVE MODE"
		if tc.parent != "" {
			want.statement = "DROP TABLE " + b.table + " RESTRICT"
		}
	}
	want.check(t, dsn, observe, before, tc.target(), err)
}

func TestOperatorReceiptLockTiming(t *testing.T) {
	cases := []opLockCase{
		{name: "down-drop-runs", parent: "runs"},
		{name: "late-index", late: true},
		{name: "down-drop-accounts", parent: "accounts"},
		{name: "down-drop-audit_entries", parent: "audit_entries"},
		{name: "down-drop-runs-tight", parent: "runs", inherited: 750},
		{name: "up-default", up: true},
		{name: "up-loose", up: true, inherited: 3500},
		{name: "up-tight", up: true, inherited: 750},
		{name: "up-statement", up: true, statement: 750},
		{name: "down-default"},
		{name: "down-loose", inherited: 3500},
		{name: "down-tight", inherited: 750},
		{name: "down-statement", statement: 750},
		{name: "free-up", up: true, free: true},
		{name: "free-down", free: true},
	}
	runLockCases(len(cases), func(i int) {
		tc := cases[i]
		tc.boundary = receiptBoundary()
		t.Run(tc.name, tc.check)
	})
}

// L1–6 pin the sampled budgets independently of elapsed time. L7/8
// (session lock timeout), L11/12 (session path) and L13 (session RLS)
// leak on success but roll back on error. L9/10 leave the inherited path
// visible inside the message. Odd/even pairs exercise up/down respectively.
func TestOperatorReceiptSettings(t *testing.T) {
	receiptBoundary().settings(t, []lockLimit{{0, 2000}, {30000, 2000}, {125, 125}})
}

type lockLimit struct{ inherited, effective int }

func (b rollbackBoundary) settings(t *testing.T, cases []lockLimit) {
	t.Helper()
	const settings = `SELECT concat_ws('|', (SELECT setting FROM pg_settings WHERE name='lock_timeout'),
		(SELECT setting FROM pg_settings WHERE name='statement_timeout'),current_setting('search_path'),
		current_setting('row_security')) AS observed_settings;`
	for _, tc := range []struct {
		dir, file, boundary, security string
		version                       uint
	}{
		{"up", b.up, "CREATE TABLE " + b.table, "on", b.version - 1},
		{"down", b.down, "DO $$", "off", b.version},
	} {
		t.Run(tc.dir, func(t *testing.T) {
			timer := pg16StartTiming(t)
			defer timer.done()
			dsn := pgtest.NewURL(t)
			downThrough(t, dsn, fmt.Sprintf("%04d", tc.version+1))
			db := historicalOpen(t, timer, dsn, tc.version)
			before := opCatSnapshot(t, db.reader)
			prefix, _, ok := strings.Cut(string(b.pairs(t)[tc.file].Data), tc.boundary)
			if !ok {
				t.Fatalf("missing protected statement %q", tc.boundary)
			}
			for _, limits := range cases {
				for _, fault := range []string{"", "SELECT 1/0;"} {
					repositoryExec(t, db.writer, fmt.Sprintf(`SET search_path=public, pg_catalog; SET row_security=on;
						SET statement_timeout=9000; SET lock_timeout=%d`, limits.inherited))
					original := repositoryValue[string](t, db.writer, settings)
					if original != fmt.Sprintf("%d|9000|public, pg_catalog|on", limits.inherited) {
						t.Fatal("unexpected inherited settings", original)
					}
					// One simple query keeps the observation inside the same
					// implicit transaction even when the last statement aborts.
					results, err := db.writer.PgConn().Exec(t.Context(), prefix+settings+fault).ReadAll()
					var pg *pgconn.PgError
					if fault == "" && err != nil || fault != "" && (!errors.As(err, &pg) || pg.Code != "22012" || pg.Message != "division by zero") {
						t.Errorf("unexpected settings probe result: %s", pg16ErrorCode(err))
					}
					var got string
					for _, r := range results {
						if len(r.FieldDescriptions) == 1 && r.FieldDescriptions[0].Name == "observed_settings" && len(r.Rows) == 1 {
							got = string(r.Rows[0][0])
						}
					}
					after := repositoryValue[string](t, db.writer, settings)
					t.Logf("inherited=%s in-message=%s result=%s restored=%s", original, got, pg16ErrorCode(err), after)
					want := fmt.Sprintf("%d|9000|pg_catalog, pg_temp|%s", limits.effective, tc.security)
					if got != want || after != original {
						t.Errorf("want local %q then %q, got %q then %q", want, original, got, after)
					}
				}
			}
			read := migrationConn(t, dsn)
			checkReceiptVersion(t, dsn, read, tc.version, false)
			if opCatSnapshot(t, read) != before {
				t.Error("settings probe changed committed state or journal identity")
			}
		})
	}
}
