package postgres_test

import (
	"errors"
	"io/fs"
	"testing"
	"testing/fstest"
	"time"

	"github.com/golang-migrate/migrate/v4/database"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/postgres"
)

const (
	clockUp            = "0138_run_terminal_clocks.up.sql"
	clockDown          = "0138_run_terminal_clocks.down.sql"
	clockTable         = "public.run_terminal_clocks"
	clockRoutine       = "public.fishhawk_track_run_terminal_clock()"
	clockBarrier       = "run_terminal_clocks_inert"
	clockRemoveBarrier = "ALTER TABLE " + clockTable + " DROP CONSTRAINT " + clockBarrier
	clockAttach        = "CREATE TRIGGER track_terminal AFTER INSERT OR UPDATE ON public.runs FOR EACH ROW EXECUTE FUNCTION " + clockRoutine
	clockInsertRun     = `INSERT INTO public.runs(id,repo,workflow_id,workflow_sha,trigger_source,state)
		VALUES ($1,'Owner/Repo','wf','sha','cli',$2)`
	clockUpdateRun = "UPDATE public.runs SET state=$2 WHERE id=$1"
	clockInsert    = "INSERT INTO public.run_terminal_clocks VALUES ($1, '2001-01-01 UTC')"
	clockMarker    = "0138 down: expected exactly one dirty 137 migration marker"
)

func clockRead(t *testing.T, dsn string) *pgx.Conn {
	t.Helper()
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	return pg16Open(t, t.Context(), cfg)
}

func clockPairs(t *testing.T) fstest.MapFS {
	t.Helper()
	pairs := op137Pairs(t)
	for _, name := range []string{clockUp, clockDown} {
		data, err := fs.ReadFile(postgres.Migrations(), name)
		if err != nil {
			t.Fatal(err)
		}
		pairs[name] = &fstest.MapFile{Data: data}
	}
	return pairs
}

// Leave FORCE, the ACLs and the barrier intact. Only attachment fixtures
// explicitly remove the barrier on their own disposable copy.
func clockClone(t *testing.T, timer *pg16Timing) historicalDB {
	t.Helper()
	dsn := pgtest.NewURL(t)
	downThrough(t, dsn, "0139")
	db := historicalOpen(t, timer, dsn, 138)
	checkReceiptVersion(t, dsn, db.reader, 138, false)
	clockCheck(t, db.reader)
	return db
}

func clockPrefix(t *testing.T, db historicalDB) opCatState {
	t.Helper()
	checkReceiptVersion(t, db.url, db.reader, 137, false)
	populateProgressHistory(t, db)
	db.boundRun(t)
	repositoryExec(t, db.writer, clockInsertRun, uuid.New(), "succeeded")
	opCatCheck(t, db.reader)
	before := opCatSnapshot(t, db.reader)
	if before.clockOID != 0 || before.trackerOID != 0 {
		t.Fatal("clock or tracker already present at clean 137")
	}
	return before
}

func TestRunTerminalClockBarrier(t *testing.T) {
	timer := pg16StartTiming(t)
	defer timer.done()
	db := clockClone(t, timer)
	w := db.writer
	id, other := uuid.New(), uuid.New()
	for _, key := range []uuid.UUID{id, other} {
		repositoryExec(t, w, clockInsertRun, key, "failed")
	}
	repositoryExec(t, w, "BEGIN")
	defer op137Rollback(t, w, "ROLLBACK")
	op137Savepoint(t, w, func() {
		repositoryReject(t, w, "23514", clockBarrier, clockInsert, id)
	})
	if repositoryValue[int](t, db.reader, "SELECT count(*) FROM "+clockTable) != 0 {
		t.Error("durable clocks after denial")
	}
	repositoryExec(t, w, clockRemoveBarrier)
	repositoryExec(t, w, clockInsert, other)
	for _, tc := range []struct {
		name, query, code, constraint string
		key                           uuid.UUID
	}{
		{"null", "INSERT INTO public.run_terminal_clocks VALUES ($1,NULL)", "23502", "", id},
		{"positive", "INSERT INTO public.run_terminal_clocks VALUES ($1,'infinity')", "23514", "run_terminal_clocks_finite", id},
		{"negative", "INSERT INTO public.run_terminal_clocks VALUES ($1,'-infinity')", "23514", "run_terminal_clocks_finite", id},
		{"duplicate", clockInsert, "23505", "run_terminal_clocks_pkey", other},
		{"orphan", clockInsert, "23503", "run_terminal_clocks_run_id_fkey", uuid.New()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			op137Savepoint(t, w, func() {
				repositoryReject(t, w, tc.code, tc.constraint, tc.query, tc.key)
			})
		})
	}
	repositoryExec(t, w, clockInsert, id)
	if repositoryValue[int](t, w, "SELECT count(*) FROM "+clockTable) != 2 {
		t.Fatal("missing valid clocks")
	}
	repositoryExec(t, w, "DELETE FROM public.runs WHERE id=$1", id)
	if !repositoryValue[bool](t, w, "SELECT count(*)=1 AND bool_and(run_id=$1) FROM "+clockTable, other) {
		t.Error("cascade did not leave exactly the unrelated clock")
	}
}

func TestRunTerminalClockSmoke(t *testing.T) {
	timer := pg16StartTiming(t)
	defer timer.done()
	db := clockClone(t, timer)
	before := opCatSnapshot(t, db.reader)
	w := db.writer
	repositoryExec(t, w, "BEGIN")
	op137Savepoint(t, w, func() {
		_, err := w.Exec(t.Context(), string(clockPairs(t)[clockDown].Data))
		var pg *pgconn.PgError
		if !errors.As(err, &pg) || pg.Code != "P0001" || pg.Message != clockMarker || pg.Detail != opDownAdvice {
			t.Errorf("want marker refusal with recovery advice, got %v", err)
		}
	})
	op137Rollback(t, w, "ROLLBACK")
	if opCatSnapshot(t, clockRead(t, db.url)) != before {
		t.Fatal("direct down changed objects, data or journal")
	}

	repositoryExec(t, w, clockRemoveBarrier+"; "+clockAttach)
	id := uuid.New()
	repositoryExec(t, w, clockInsertRun, id, "failed")
	const tuple = "SELECT jsonb_build_array(run_id,terminal_since,xmin)::text FROM public.run_terminal_clocks WHERE run_id=$1"
	first := repositoryValue[string](t, db.reader, tuple, id)
	repositoryExec(t, w, "UPDATE public.runs SET trigger_ref='edit' WHERE id=$1", id)
	if repositoryValue[string](t, db.reader, tuple, id) != first {
		t.Error("edit replaced terminal evidence")
	}
	repositoryExec(t, w, clockUpdateRun, id, "running")
	if repositoryValue[int](t, db.reader, "SELECT count(*) FROM "+clockTable) != 0 {
		t.Fatal("reopen left a clock")
	}
	bound := repositoryValue[time.Time](t, db.reader, "SELECT clock_timestamp()")
	repositoryExec(t, w, clockUpdateRun, id, "cancelled")
	if !repositoryValue[bool](t, db.reader, "SELECT terminal_since >= $2 FROM "+clockTable+" WHERE run_id=$1", id, bound) {
		t.Error("re-entry did not start a new terminal interval")
	}

	// Seed inconsistent evidence. Plain INSERT must abort the run update.
	bad := uuid.New()
	repositoryExec(t, w, clockInsertRun, bad, "running")
	repositoryExec(t, w, clockInsert, bad)
	seeded := opCatSnapshot(t, db.reader)
	_, err := w.Exec(t.Context(), clockUpdateRun, bad, "succeeded")
	var pg *pgconn.PgError
	if !errors.As(err, &pg) || pg.Code != "23505" || pg.ConstraintName != "run_terminal_clocks_pkey" {
		t.Errorf("want clock PK collision, got %v", err)
	}
	if opCatSnapshot(t, clockRead(t, db.url)) != seeded {
		t.Error("failed clock write changed committed run or clock")
	}
}

// Keep one real dirty destination per failed install. Inject grants only
// after REVOKE, so each probe isolates one effective ACL comparison.
func TestRunTerminalClockInstallGuards(t *testing.T) {
	const tableACL = "0138 up: run_terminal_clocks requires owner-only table and column ACLs"
	for _, tc := range []struct{ name, drift, reason string }{
		{"table", "GRANT SELECT ON " + clockTable + " TO PUBLIC", tableACL},
		{"column", "GRANT SELECT(run_id) ON " + clockTable + " TO PUBLIC", tableACL},
		{"function", "REVOKE EXECUTE ON FUNCTION " + clockRoutine + " FROM CURRENT_USER", "0138 up: fishhawk_track_run_terminal_clock requires owner-only EXECUTE"},
		{"array", "", "0138 up: public._run_terminal_clocks type name collision"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			timer := pg16StartTiming(t)
			defer timer.done()
			db := op137Clone(t, timer)
			pairs := clockPairs(t)
			if tc.drift == "" {
				repositoryExec(t, db.writer, "CREATE TYPE public._run_terminal_clocks AS (decoy int)")
			} else {
				migrationVariant(t, pairs, clockUp, "DO $$", tc.drift+";\nDO $$")
			}
			observe := func() *pgx.Conn { return clockRead(t, db.url) }
			before := opCatSnapshot(t, observe())
			err := op137Step(db.url, pairs, true)
			var body database.Error
			var pg *pgconn.PgError
			if !errors.As(err, &body) || !errors.As(body.OrigErr, &pg) || pg.Message != tc.reason || pg.Detail != opDownAdvice {
				t.Errorf("want exact %q and recovery detail, got %v", tc.reason, pg)
			}
			opCatFailure(t, db.url, observe, before, 138, err, "P0001", tc.reason)
		})
	}
}

// Exercise each custom guard in isolation before the more expensive
// driver-level recovery tests. Even an unexpectedly successful DROP is
// rolled back to the savepoint before the next case.
func TestRunTerminalClockReversalGuards(t *testing.T) {
	timer := pg16StartTiming(t)
	defer timer.done()
	db := clockClone(t, timer)
	w := db.writer
	repositoryExec(t, w, insertRepositoryRun, uuid.New())
	repositoryExec(t, w, "BEGIN; UPDATE public.schema_migrations SET version=137,dirty=true")
	defer op137Rollback(t, w, "ROLLBACK")
	const alter = "ALTER TABLE " + clockTable + " "
	const acl = "run_terminal_clocks requires owner-only table and column ACLs"
	for _, tc := range []struct{ name, drift, reason string }{
		{"relation", alter + "SET UNLOGGED", "unexpected run_terminal_clocks relation or row types"},
		{"columns", alter + "ALTER COLUMN terminal_since TYPE timestamptz(3)", "unexpected run_terminal_clocks columns"},
		{"nonempty", clockRemoveBarrier + "; INSERT INTO " + clockTable + " SELECT id,now() FROM public.runs", "run_terminal_clocks is not empty"},
		{"barrier", clockRemoveBarrier, "missing or invalid run_terminal_clocks_inert barrier"},
		{"force", alter + "NO FORCE ROW LEVEL SECURITY", "run_terminal_clocks requires forced RLS without policies"},
		{"enable", alter + "DISABLE ROW LEVEL SECURITY", "run_terminal_clocks requires forced RLS without policies"},
		{"policy", "CREATE POLICY fixture ON " + clockTable + " USING (false)", "run_terminal_clocks requires forced RLS without policies"},
		{"table", "REVOKE TRUNCATE ON " + clockTable + " FROM CURRENT_USER", acl},
		{"column", "GRANT SELECT(run_id) ON " + clockTable + " TO PUBLIC", acl},
		{"finite", alter + "DROP CONSTRAINT run_terminal_clocks_finite", "missing or invalid run_terminal_clocks_finite check"},
		{"pk", alter + "DROP CONSTRAINT run_terminal_clocks_pkey", "missing or invalid run_terminal_clocks_pkey"},
		{"fk", alter + "ALTER CONSTRAINT run_terminal_clocks_run_id_fkey DEFERRABLE", "missing or invalid run_terminal_clocks_run_id_fkey or RI triggers"},
		{"routine", "ALTER FUNCTION " + clockRoutine + " SECURITY INVOKER", "missing or altered fishhawk_track_run_terminal_clock()"},
		{"execute", "GRANT EXECUTE ON FUNCTION " + clockRoutine + " TO PUBLIC", "fishhawk_track_run_terminal_clock requires owner-only EXECUTE"},
		{"dependency", "CREATE SEQUENCE public.extra OWNED BY public.run_terminal_clocks.run_id", "unexpected dependency on run_terminal_clocks"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			op137Savepoint(t, w, func() {
				repositoryExec(t, w, tc.drift)
				_, err := w.Exec(t.Context(), string(clockPairs(t)[clockDown].Data))
				var pg *pgconn.PgError
				if !errors.As(err, &pg) || pg.Code != "P0001" || pg.Message != "0138 down: "+tc.reason || pg.Detail != opDownAdvice {
					t.Errorf("want %q and recovery detail, got %v", tc.reason, err)
				}
			})
		})
	}
}
