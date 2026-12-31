package postgres_test

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"testing"
	"time"

	"github.com/golang-migrate/migrate/v4/database"
	"github.com/jackc/pgx/v5"

	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
)

// Keep the operator guidance tied to the observed behavior, not its wording.
const cutoverGuides = "check backend/internal/postgres/docs/0139-receipt-cutover-observation.md, backend/README.md and deploy/helm/fishhawk/README.md"

const cutoverRunsLock = "LOCK TABLE ONLY public.runs IN SHARE UPDATE EXCLUSIVE MODE"

func TestReceiptCutoverSettings(t *testing.T) {
	cutoverBoundary().settings(t, []lockLimit{{0, 2000}, {3500, 2000}, {750, 750}})
}

func TestReceiptCutoverLocks(t *testing.T) {
	cases := []opLockCase{
		{name: "up-default", up: true},
		{name: "up-loose", up: true, inherited: 3500},
		{name: "up-tight", up: true, inherited: 750},
		{name: "up-statement", up: true, statement: 750},
		{name: "up-free", up: true, free: true},
		{name: "down-default"},
		{name: "down-runs"},
		{name: "down-loose", inherited: 3500},
		{name: "down-tight", inherited: 750},
		{name: "down-statement", statement: 750},
		{name: "down-free", free: true},
		{name: "late-index", late: true},
		{name: "late-attachment", late: true},
	}
	runLockCases(len(cases), func(i int) {
		tc := cases[i]
		tc.boundary = cutoverBoundary()
		t.Run(tc.name, tc.checkCutover)
	})
}

func (tc opLockCase) checkCutover(t *testing.T) {
	timer := pg16StartTiming(t)
	defer timer.done()
	db := clockClone(t, timer)
	populateProgressHistory(t, db)
	db.boundRun(t)
	prefix := opCatSnapshot(t, db.reader)
	before := prefix
	if !tc.up {
		if err := op137Step(db.url, cutoverPairs(t), true); err != nil {
			t.Fatal(err)
		}
		checkReceiptVersion(t, db.url, db.reader, 139, false)
		before = cutoverCheck(t, db.reader)
	}
	u, err := url.Parse(db.url)
	if err != nil {
		t.Fatal("invalid fixture URL")
	}
	q := u.Query()
	q.Set("lock_timeout", fmt.Sprint(tc.inherited))
	q.Set("statement_timeout", fmt.Sprint(tc.statement))
	q.Set("application_name", "cutover_migration")
	u.RawQuery = q.Encode()
	key, err := database.GenerateAdvisoryLockId(u.Path, "public", "schema_migrations")
	if err != nil {
		t.Fatal(err)
	}
	pairs := tc.boundary.pairs(t)
	migrate := func() error { return op137Step(u.String(), pairs, tc.up) }
	observe := func() *pgx.Conn { return clockRead(t, db.url) }
	if tc.free {
		err = migrate()
		cutoverRelease(t, db, 0, key)
		if err != nil {
			t.Fatalf("uncontended migration failed: %s", pg16ErrorCode(err))
		}
		read := observe()
		checkReceiptVersion(t, db.url, read, tc.target(), false)
		if tc.up {
			cutoverPrevious(t, read, prefix)
		} else {
			cutoverCheck138(t, read, prefix)
		}
		return
	}

	runs := repositoryValue[uint32](t, db.reader, "SELECT 'public.runs'::regclass::oid")
	repositoryExec(t, db.writer, "BEGIN")
	switch {
	case tc.up:
		repositoryExec(t, db.writer, "CREATE TABLE "+cutoverTable+" (peer int)")
	case tc.name == "down-runs":
		repositoryExec(t, db.writer, cutoverRunsLock)
	case tc.late:
		ddl := "CREATE INDEX cutover_peer ON " + cutoverTable + " (observed_at)"
		witness := "SELECT EXISTS (SELECT FROM pg_index WHERE indexrelid=to_regclass('public.cutover_peer') AND indrelid=$1 AND indisvalid)"
		oid := before.cutoverOID
		if tc.name == "late-attachment" {
			ddl, oid = clockAttach, runs
			witness = "SELECT EXISTS (SELECT FROM pg_trigger WHERE tgrelid=$1 AND tgfoid='public.fishhawk_track_run_terminal_clock()'::regprocedure AND tgenabled='O')"
		}
		repositoryExec(t, db.writer, ddl)
		if !repositoryValue[bool](t, db.writer, witness, oid) || repositoryValue[bool](t, db.reader, witness, oid) {
			t.Fatal("expected competing DDL visible only to its creator")
		}
		// Predict the committed peer state, then release the witness's
		// journal and heap read locks without releasing the DDL lock.
		repositoryExec(t, db.writer, "SAVEPOINT witness")
		before = opCatSnapshot(t, db.writer)
		repositoryExec(t, db.writer, "ROLLBACK TO witness")
	default:
		repositoryExec(t, db.writer, "SELECT * FROM "+cutoverTable)
	}
	pid, err := tc.cutoverWait(t, db, migrate, key, runs, before.cutoverOID)
	cutoverRelease(t, db, pid, key)
	want := migrationRefusal{code: "55P03", reason: "canceling statement due to lock timeout"}
	if tc.statement != 0 {
		want.code, want.reason = "57014", "canceling statement due to statement timeout"
	}
	if tc.late {
		want.code, want.reason = "P0001", cutoverDependency
		if tc.name == "late-attachment" {
			want.reason = cutoverTracker
		}
	} else if tc.up {
		want.statement = "pg_type_typname_nsp_index"
	} else if tc.name == "down-runs" {
		want.statement = cutoverRunsLock
	} else {
		want.statement = "LOCK TABLE ONLY " + cutoverTable + " IN ACCESS EXCLUSIVE MODE"
	}
	want.check(t, db.url, observe, before, tc.target(), err)
}

// Sample the actual blocker and held locks without opening either relation.
// A late DROP wait after a read must not pass for the initial heap lock.
func (tc opLockCase) cutoverWaiter(t *testing.T, ctx context.Context, db historicalDB, key string, runs, heap uint32) (int, time.Time) {
	t.Helper()
	if tc.up {
		// The same-name CREATE conflicts on the peer's transaction ID.
		return progressWaiter(t, ctx, db, true, key, tc.target())
	}
	relation, mode, held := heap, "AccessExclusiveLock", "AccessShareLock"
	switch tc.name {
	case "late-index":
		held = "ShareLock"
	case "late-attachment":
		relation, mode, held = runs, "ShareUpdateExclusiveLock", "ShareRowExclusiveLock"
	case "down-runs":
		relation, mode, held = runs, "ShareUpdateExclusiveLock", "ShareUpdateExclusiveLock"
	}
	const sample = `WITH locks AS MATERIALIZED (SELECT * FROM pg_locks)
		SELECT w.pid,w.waitstart,w.mode,b.mode,a.objid::text,
			(SELECT string_agg(version||'/'||dirty,',') FROM public.schema_migrations),
			EXISTS (SELECT FROM locks r WHERE r.pid=w.pid AND r.granted AND r.relation=$3
				AND (r.relation=$2 OR r.mode='ShareUpdateExclusiveLock')),
			EXISTS (SELECT FROM locks r WHERE r.pid=w.pid AND r.granted AND r.relation=$4)
		FROM locks w JOIN locks b USING (database,relation,locktype)
		JOIN locks a ON a.pid=w.pid AND a.database=w.database
		WHERE w.locktype='relation' AND w.relation=$2 AND NOT w.granted AND w.waitstart IS NOT NULL
		  AND w.database=(SELECT oid FROM pg_database WHERE datname=current_database())
		  AND b.pid=$1 AND b.granted AND b.pid=ANY(pg_blocking_pids(w.pid))
		  AND a.locktype='advisory' AND a.granted AND a.mode='ExclusiveLock' AND a.classid=0 AND a.objsubid=1`
	blocker := db.writer.PgConn().PID()
	for {
		var pid int
		var since time.Time
		var pending, peer, advisory, journal string
		var lockedRuns, touchedHeap bool
		err := db.reader.QueryRow(ctx, sample, blocker, relation, runs, heap).Scan(
			&pid, &since, &pending, &peer, &advisory, &journal, &lockedRuns, &touchedHeap)
		if errors.Is(err, pgx.ErrNoRows) {
			time.Sleep(20 * time.Millisecond)
			continue
		}
		if err != nil {
			t.Fatalf("missing live %s wait on %d behind %d: %v. "+cutoverGuides, mode, relation, blocker, err)
		}
		t.Logf("blocker=%d/%s waiter=%d/%s oid=%d waitstart=%s advisory=%s journal=%s runs=%t heap=%t",
			blocker, peer, pid, pending, relation, since, advisory, journal, lockedRuns, touchedHeap)
		if pending != mode || peer != held || advisory != key || journal != fmt.Sprintf("%d/true", tc.target()) {
			t.Fatalf("want %s behind %s with advisory=%s dirty=%d", mode, held, key, tc.target())
		}
		if lockedRuns != (relation == heap) || touchedHeap {
			t.Fatalf("wrong lock order at %s: runs locked=%t heap already accessed=%t. "+cutoverGuides, mode, lockedRuns, touchedHeap)
		}
		return pid, since
	}
}

func (tc opLockCase) cutoverWait(t *testing.T, db historicalDB, migrate func() error, key string, runs, heap uint32) (int, error) {
	t.Helper()
	finished := make(chan error, 1)
	joined := false
	defer func() {
		if db.writer.PgConn().TxStatus() != 'I' {
			op137Rollback(t, db.writer, "ROLLBACK")
		}
		if !joined {
			select {
			case <-finished:
			case <-time.After(timescale.D(3 * time.Second)):
				t.Error("migration did not exit after peer release")
			}
		}
	}()
	ctx, cancel := context.WithTimeout(t.Context(), timescale.D(4*time.Second))
	defer cancel()
	go func() { finished <- migrate() }()
	pid, since := tc.cutoverWaiter(t, ctx, db, key, runs, heap)
	if tc.late {
		if _, err := db.writer.Exec(ctx, "COMMIT"); err != nil {
			t.Fatalf("commit competing DDL: %v", err)
		}
	}
	select {
	case err := <-finished:
		joined = true
		if !tc.late {
			wait := repositoryValue[time.Time](t, db.reader, "SELECT clock_timestamp()").Sub(since)
			want := 2 * time.Second
			if tc.inherited == 750 || tc.statement == 750 {
				want = 750 * time.Millisecond
			}
			t.Logf("waiter=%d waitstart=%s wait through return=%s budget=%s", pid, since, wait, want)
			if wait < want-50*time.Millisecond || wait > want+timescale.D(600*time.Millisecond) {
				t.Errorf("DDL wait %s outside budget %s. "+cutoverGuides, wait, want)
			}
			relation, held := heap, "AccessShareLock"
			if tc.name == "down-runs" {
				relation, held = runs, "ShareUpdateExclusiveLock"
			}
			if !repositoryValue[bool](t, db.reader, `SELECT EXISTS (SELECT FROM pg_locks WHERE pid=$1 AND granted AND
				CASE WHEN $2 THEN locktype='transactionid' AND mode='ExclusiveLock'
				ELSE relation=$3 AND mode=$4 END)`, db.writer.PgConn().PID(), tc.up, relation, held) {
				t.Error("peer released before migration returned")
			}
		}
		return pid, err
	case <-ctx.Done():
		t.Fatal("migration exceeded peer hold interval. " + cutoverGuides)
		return pid, ctx.Err()
	}
}

func cutoverRelease(t *testing.T, db historicalDB, pid int, key string) {
	t.Helper()
	ctx, cancel := pg16Context()
	defer cancel()
	if err := db.writer.Close(ctx); err != nil {
		t.Fatal(err)
	}
	pg16WaitForExit(t, db.reader, []*pgx.Conn{db.writer})
	// Free cases have no sampled PID. Check the driver session by name too.
	for repositoryValue[bool](t, db.reader, `SELECT EXISTS (SELECT FROM pg_stat_activity
		WHERE datname=current_database() AND (pid=$1 OR application_name='cutover_migration'))`, pid) {
		select {
		case <-ctx.Done():
			t.Fatal("migration session survived")
		case <-time.After(20 * time.Millisecond):
		}
	}
	probe := clockRead(t, db.url)
	repositoryExec(t, probe, fmt.Sprintf("BEGIN; SET LOCAL lock_timeout=%d", timescale.D(time.Second).Milliseconds()))
	defer op137Rollback(t, probe, "ROLLBACK")
	if !repositoryValue[bool](t, probe, "SELECT pg_try_advisory_xact_lock($1::text::bigint)", key) {
		t.Error("journal advisory lock survived migration")
	}
	repositoryExec(t, probe, "LOCK TABLE ONLY public.runs IN ACCESS EXCLUSIVE MODE NOWAIT")
	if repositoryValue[bool](t, probe, "SELECT to_regclass($1) IS NULL", cutoverTable) {
		// No heap OID remains to lock NOWAIT. Reacquire the name instead.
		repositoryExec(t, probe, "CREATE TABLE "+cutoverTable+" (probe int)")
	} else {
		repositoryExec(t, probe, "LOCK TABLE ONLY "+cutoverTable+" IN ACCESS EXCLUSIVE MODE NOWAIT")
	}
	t.Logf("verified backend exit and reacquired advisory=%s, runs and observation", key)
}
