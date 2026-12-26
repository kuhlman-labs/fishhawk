package postgres_test

import (
	"testing"
	"testing/fstest"
	"time"

	"github.com/google/uuid"
)

func clockBoundary() rollbackBoundary {
	return rollbackBoundary{
		version: 138, up: clockUp, down: clockDown, table: clockTable, routine: clockRoutine, abort: clockAbort,
		clone: clockClone, pairs: clockPairs, previous: clockPrevious,
	}
}

func TestRunTerminalClockRecovery(t *testing.T) {
	clockBoundary().faults(t)
}

const clockShadow = `
	CREATE TABLE shadow.run_terminal_clocks (LIKE public.run_terminal_clocks);
	REVOKE TRUNCATE ON shadow.run_terminal_clocks FROM CURRENT_USER;
	INSERT INTO shadow.run_terminal_clocks VALUES ('11111111-1111-1111-1111-111111111111','2000-01-01 UTC');
	CREATE FUNCTION shadow.fishhawk_track_run_terminal_clock() RETURNS trigger LANGUAGE plpgsql AS
		'BEGIN RAISE EXCEPTION ''shadow firing''; END';
	CREATE FUNCTION shadow.clock_timestamp() RETURNS timestamptz LANGUAGE sql AS
		$$SELECT '2000-01-01 UTC'::timestamptz$$;`

func TestRunTerminalClockNamespace(t *testing.T) {
	t.Run("temporary", clockTemporary)
	t.Run("firing", clockNamespaceFire)
	b := clockBoundary()
	t.Run("shadow", func(t *testing.T) { b.opRollbackShadow(t, clockShadow, "clocks") })
	for _, tc := range []struct{ name, setup, collision, witness, code, reason string }{
		{"table", "CREATE TABLE public.occupied (LIKE public.run_terminal_clocks)",
			"ALTER TABLE public.occupied RENAME TO run_terminal_clocks",
			"SELECT relkind='r' AND NOT EXISTS(SELECT FROM public.run_terminal_clocks)" + clockRel,
			"42P07", `relation "run_terminal_clocks" already exists`},
		{"row-type", "", "CREATE TYPE public.run_terminal_clocks AS ENUM ('occupied')",
			`SELECT typtype='e' AND typrelid=0 AND to_regclass('public.run_terminal_clocks') IS NULL
			FROM pg_type WHERE oid='public.run_terminal_clocks'::regtype`,
			"42710", `type "run_terminal_clocks" already exists`},
		{"index", "", "CREATE INDEX run_terminal_clocks_pkey ON public.runs (id)",
			`SELECT indisvalid AND indrelid='public.runs'::regclass FROM pg_index WHERE indexrelid='public.run_terminal_clocks_pkey'::regclass`,
			"42P07", `relation "run_terminal_clocks_pkey" already exists`},
		{"routine", "", "CREATE FUNCTION " + clockRoutine + " RETURNS trigger LANGUAGE plpgsql AS 'BEGIN RETURN OLD; END'",
			"SELECT prosrc='BEGIN RETURN OLD; END'" + clockProc,
			"42723", `function "fishhawk_track_run_terminal_clock" already exists with same argument types`},
	} {
		t.Run(tc.name, func(t *testing.T) { b.collision(t, tc.setup, tc.collision, tc.witness, tc.code, tc.reason) })
	}
}

const clockTemp = `
	CREATE TEMP TABLE schema_migrations(version bigint,dirty boolean);
	INSERT INTO pg_temp.schema_migrations VALUES(138,false);
	CREATE TEMP TABLE runs(id uuid PRIMARY KEY);
	CREATE TEMP TABLE run_terminal_clocks(run_id uuid PRIMARY KEY,terminal_since timestamptz NOT NULL);
	INSERT INTO pg_temp.run_terminal_clocks VALUES('11111111-1111-1111-1111-111111111111','2000-01-01 UTC');
	CREATE FUNCTION pg_temp.fishhawk_track_run_terminal_clock() RETURNS trigger LANGUAGE plpgsql AS
		'BEGIN RAISE EXCEPTION ''temporary firing''; END';
	CREATE FUNCTION pg_temp.clock_timestamp() RETURNS timestamptz LANGUAGE sql AS
		$$SELECT '2000-01-01 UTC'::timestamptz$$;`

// Inspect temporary objects before the driver session closes.
func clockTemporary(t *testing.T) {
	timer := pg16StartTiming(t)
	defer timer.done()
	b := clockBoundary()
	db := b.opRollbackStart(t, timer, "")
	clockTempState := opRollbackDecoyState("pg_temp", "run_terminal_clocks")
	temporary := func(file string) fstest.MapFS {
		const path = "SET LOCAL search_path = pg_catalog, pg_temp;"
		start := opDownProbe(clockTemp+"SELECT set_config('probe.initial',("+clockTempState+"),true)", `
			'schema_migrations'::regclass='pg_temp.schema_migrations'::regclass AND 'runs'::regclass='pg_temp.runs'::regclass
			AND 'run_terminal_clocks'::regclass='pg_temp.run_terminal_clocks'::regclass`)
		pairs := migrationVariant(t, clockPairs(t), file, path, path+start)
		end := `
DO $check_temp$
BEGIN
    IF current_setting('probe.initial') IS DISTINCT FROM (` + clockTempState + `) THEN
        RAISE EXCEPTION 'migration changed temporary objects or rows';
    END IF;
END
$check_temp$;`
		pairs[file].Data = append(pairs[file].Data, end...)
		return pairs
	}
	b.namespaceWalk(t, db, temporary(clockUp), temporary(clockDown), "")
}

// Plan the state comparisons for the first time under the caller's path.
// The decoy operator disagrees on a genuine terminal state. Both decoy
// heaps accept the same row as the public heap.
func clockNamespaceFire(t *testing.T) {
	timer := pg16StartTiming(t)
	defer timer.done()
	db := clockClone(t, timer)
	w := db.writer
	id := uuid.New()
	repositoryExec(t, w, `CREATE SCHEMA shadow;
		CREATE TABLE shadow.runs (id uuid PRIMARY KEY);
		CREATE TABLE shadow.schema_migrations (version bigint,dirty boolean);
		INSERT INTO shadow.schema_migrations VALUES(137,true);
		CREATE FUNCTION shadow.never_equal(text,text) RETURNS boolean LANGUAGE sql AS 'SELECT false';
		CREATE OPERATOR shadow.= (LEFTARG=text,RIGHTARG=text,FUNCTION=shadow.never_equal);`+clockShadow+clockTemp+
		clockRemoveBarrier+"; "+clockAttach)
	shadow := opRollbackDecoys(t, w, "run_terminal_clocks")
	clockTempState := opRollbackDecoyState("pg_temp", "run_terminal_clocks")
	temp := repositoryValue[string](t, w, clockTempState)
	repositoryExec(t, w, "SET search_path=shadow,pg_catalog,public,pg_temp")
	if !repositoryValue[bool](t, w, `SELECT NOT ('succeeded'::text='succeeded'::text)
		AND clock_timestamp()='2000-01-01 UTC'::timestamptz
		AND 'fishhawk_track_run_terminal_clock()'::regprocedure='shadow.fishhawk_track_run_terminal_clock()'::regprocedure
		AND 'run_terminal_clocks'::regclass='shadow.run_terminal_clocks'::regclass`) {
		t.Fatal("expected the caller to resolve the shadow operator, time, routine and clock")
	}
	start := repositoryValue[time.Time](t, w, "SELECT pg_catalog.clock_timestamp()")
	repositoryExec(t, w, clockInsertRun, id, "succeeded")
	end := repositoryValue[time.Time](t, w, "SELECT pg_catalog.clock_timestamp()")
	if clocks := clockSet(t, db.reader); len(clocks) != 1 || clocks[id].since.Before(start) || clocks[id].since.After(end) {
		t.Errorf("public clock %v outside the firing interval [%s,%s]", clocks, start, end)
	}
	repositoryExec(t, w, clockUpdateRun, id, "running")
	if len(clockSet(t, db.reader)) != 0 {
		t.Error("reopen did not clear the public clock")
	}
	if got := repositoryValue[string](t, w, "SHOW search_path"); got != "shadow, pg_catalog, public, pg_temp" {
		t.Errorf("caller path after firing: %q", got)
	}
	repositoryExec(t, w, "RESET search_path")
	if opRollbackDecoys(t, w, "run_terminal_clocks") != shadow || repositoryValue[string](t, w, clockTempState) != temp {
		t.Error("firing changed a shadow or temporary object")
	}
}
