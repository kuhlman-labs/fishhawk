package postgres_test

import (
	"fmt"
	"testing"
	"testing/fstest"

	"github.com/jackc/pgx/v5"
)

// A successful no-op must not look like a successful reversal. Always
// abort a direct probe, even if the file removed all three objects.
const cutoverAbsent = `to_regclass('public.receipt_cutover_observation') IS NULL
	AND to_regprocedure('public.fishhawk_reject_cutover_observation_change()') IS NULL
	AND NOT EXISTS (SELECT FROM pg_trigger WHERE tgname='receipt_cutover_observation_immutable')`

const cutoverAbort = `
DO $abort$
BEGIN
	IF NOT (` + cutoverAbsent + `) THEN
		RAISE EXCEPTION '0139 observation, guard trigger or routine survived';
	END IF;
	RAISE EXCEPTION 'witnessed all three 0139 drops' USING ERRCODE = 'P0139';
END
$abort$;`

func cutoverBoundary() rollbackBoundary {
	return rollbackBoundary{
		version: 139, up: cutoverUp, down: cutoverDown, table: cutoverTable, routine: cutoverRoutine, abort: cutoverAbort,
		clone: cutoverClone, pairs: cutoverPairs, previous: cutoverPrevious,
	}
}

func TestReceiptCutoverRecovery(t *testing.T) {
	b := cutoverBoundary()
	// faults checks the heap and routine. Include the bound trigger in
	// the same message, before the injected fault or clean-marker write.
	b.pairs = func(t *testing.T) fstest.MapFS {
		pairs := cutoverPairs(t)
		const end = "END\n$$;\n"
		for file, witness := range map[string]string{
			cutoverUp: `EXISTS (SELECT FROM pg_trigger WHERE tgname='receipt_cutover_observation_immutable'
				AND tgrelid='public.receipt_cutover_observation'::regclass AND tgenabled='A'
				AND tgfoid='public.fishhawk_reject_cutover_observation_change()'::regprocedure)`,
			cutoverDown: cutoverAbsent,
		} {
			migrationVariant(t, pairs, file, end, "IF NOT ("+witness+") THEN RAISE EXCEPTION 'unexpected 0139 DDL result'; END IF;\n"+end)
		}
		return pairs
	}
	b.previous = func(t *testing.T, read *pgx.Conn, before opCatState) {
		cutoverPrevious(t, read, before)
		cutoverCheck(t, read)
	}
	b.faults(t)
}

func TestReceiptCutoverNamespace(t *testing.T) {
	b := cutoverBoundary()
	for _, tc := range []struct{ name, setup, collision, witness, code, reason string }{
		{"table", "CREATE TABLE public.occupied (LIKE " + cutoverTable + ")",
			"ALTER TABLE public.occupied RENAME TO receipt_cutover_observation",
			"SELECT relkind='r' AND NOT EXISTS(SELECT FROM " + cutoverTable + ")" + cutoverRel,
			"42P07", `relation "receipt_cutover_observation" already exists`},
		{"row-type", "", "CREATE TYPE public.receipt_cutover_observation AS ENUM ('occupied')",
			`SELECT typtype='e' AND typrelid=0 AND to_regclass('public.receipt_cutover_observation') IS NULL
			 FROM pg_type WHERE oid='public.receipt_cutover_observation'::regtype`,
			"42710", `type "receipt_cutover_observation" already exists`},
		{"array-type", "", "CREATE TYPE public._receipt_cutover_observation AS ENUM ('occupied')",
			`SELECT typtype='e' AND typrelid=0 FROM pg_type WHERE oid='public._receipt_cutover_observation'::regtype`,
			"P0001", "0139 up: public._receipt_cutover_observation type name collision"},
		{"pk-name", "", "CREATE INDEX receipt_cutover_observation_pkey ON public.runs(id)",
			`SELECT indisvalid AND indrelid='public.runs'::regclass FROM pg_index WHERE indexrelid='public.receipt_cutover_observation_pkey'::regclass`,
			"42P07", `relation "receipt_cutover_observation_pkey" already exists`},
		{"function", "", "CREATE FUNCTION " + cutoverRoutine + " RETURNS trigger LANGUAGE plpgsql AS 'BEGIN RETURN OLD; END'",
			"SELECT prosrc='BEGIN RETURN OLD; END'" + cutoverProc,
			"42723", `function "fishhawk_reject_cutover_observation_change" already exists with same argument types`},
	} {
		t.Run(tc.name, func(t *testing.T) { b.collision(t, tc.setup, tc.collision, tc.witness, tc.code, tc.reason) })
	}
	t.Run("shadow", func(t *testing.T) { cutoverNamespace(t, "shadow") })
	t.Run("temporary", func(t *testing.T) { cutoverNamespace(t, "pg_temp") })
}

// Temporary relations win lookup even on the shipped path, but temporary
// functions never win unqualified lookup. Use shadow for the latter. Save
// temporary identities and rows in the driver session before it disappears.
func cutoverNamespace(t *testing.T, schema string) {
	timer := pg16StartTiming(t)
	defer timer.done()
	b := cutoverBoundary()
	const name = "receipt_cutover_observation"
	decoys := fmt.Sprintf(`
		CREATE TABLE %[1]s.schema_migrations(version bigint, dirty boolean);
		INSERT INTO %[1]s.schema_migrations VALUES(139,false);
		CREATE TABLE %[1]s.runs(id uuid PRIMARY KEY);
		CREATE TABLE %[1]s.receipt_cutover_observation(singleton boolean PRIMARY KEY);
		REVOKE TRUNCATE ON %[1]s.receipt_cutover_observation FROM CURRENT_USER;
		INSERT INTO %[1]s.receipt_cutover_observation VALUES(false);
		CREATE FUNCTION %[1]s.fishhawk_reject_cutover_observation_change() RETURNS trigger
			LANGUAGE plpgsql AS 'BEGIN RETURN OLD; END';`, schema)
	state := opRollbackDecoyState(schema, name)
	const settings = "FROM pg_catalog.pg_settings WHERE name = 'lock_timeout';"
	start := `
DO $settings$
BEGIN
	IF current_setting('search_path') <> 'pg_catalog, pg_temp' THEN
		RAISE EXCEPTION 'unexpected 0139 path: %', current_setting('search_path');
	END IF;
END
$settings$;`
	var setup, end, shadow string
	match := fmt.Sprintf(`'schema_migrations'::regclass='%[1]s.schema_migrations'::regclass
		AND 'runs'::regclass='%[1]s.runs'::regclass
		AND 'receipt_cutover_observation'::regclass='%[1]s.receipt_cutover_observation'::regclass
		AND (SELECT dirty FROM public.schema_migrations) AND NOT (SELECT dirty FROM schema_migrations)
		AND (SELECT NOT singleton FROM receipt_cutover_observation)
		AND (SELECT NOT EXISTS(SELECT FROM aclexplode(relacl) WHERE grantee=relowner AND privilege_type='TRUNCATE')
			FROM pg_class WHERE oid='receipt_cutover_observation'::regclass AND relacl IS NOT NULL)`, schema)
	if schema == "shadow" {
		setup = "CREATE SCHEMA shadow;" + decoys + `
			CREATE FUNCTION shadow.fishhawk_track_run_terminal_clock() RETURNS trigger LANGUAGE plpgsql AS 'BEGIN RETURN NEW; END';
			CREATE TRIGGER decoy AFTER UPDATE ON shadow.runs FOR EACH ROW EXECUTE FUNCTION shadow.fishhawk_track_run_terminal_clock();
			CREATE FUNCTION shadow.fishhawk_set_updated_at() RETURNS trigger LANGUAGE plpgsql AS 'BEGIN RETURN NEW; END';
			CREATE FUNCTION shadow.fishhawk_keep_repo_bind_time() RETURNS trigger LANGUAGE plpgsql AS 'BEGIN RETURN NEW; END';`
		start += "SET LOCAL search_path = shadow, pg_catalog, public, pg_temp;"
		match += ` AND 'fishhawk_reject_cutover_observation_change()'::regprocedure
			= 'shadow.fishhawk_reject_cutover_observation_change()'::regprocedure
			AND EXISTS(SELECT FROM pg_trigger WHERE tgrelid='shadow.runs'::regclass AND tgname='decoy'
				AND tgfoid='fishhawk_track_run_terminal_clock()'::regprocedure)
			AND 'fishhawk_set_updated_at()'::regprocedure='shadow.fishhawk_set_updated_at()'::regprocedure
			AND 'fishhawk_keep_repo_bind_time()'::regprocedure='shadow.fishhawk_keep_repo_bind_time()'::regprocedure`
	} else {
		start += decoys + "SELECT set_config('probe.initial',(" + state + "),true);"
		end = opDownProbe("SELECT 1", "current_setting('probe.initial')=("+state+")")
	}
	db := b.opRollbackStart(t, timer, setup)
	if schema == "shadow" {
		shadow = opRollbackDecoys(t, db.reader, name)
	}
	variant := func(file string) fstest.MapFS {
		pairs := migrationVariant(t, b.pairs(t), file, settings, settings+start+opDownProbe("SELECT 1", match))
		pairs[file].Data = append(pairs[file].Data, end...)
		return pairs
	}
	down := variant(cutoverDown)
	// A later qualified DROP could otherwise mask a lock on a decoy.
	const lookup = "    observation := "
	migrationVariant(t, down, cutoverDown, lookup, `
	IF (SELECT count(*) FROM pg_locks WHERE pid=pg_backend_pid() AND granted AND
		(relation,mode) IN (('public.runs'::regclass,'ShareUpdateExclusiveLock'),
			('public.receipt_cutover_observation'::regclass,'AccessExclusiveLock'))) <> 2 THEN
		RAISE EXCEPTION 'expected locks on both public relations before lookup';
	END IF;
`+lookup)
	// namespaceWalk requires a foreign key target. This heap has none.
	observe := func() *pgx.Conn { return clockRead(t, db.url) }
	prefix := opCatSnapshot(t, db.reader)
	read := b.opRollbackResult(t, observe, prefix, 139, op137Step(db.url, variant(cutoverUp), true))
	if shadow != "" && opRollbackDecoys(t, read, name) != shadow {
		t.Error("up changed shadow objects or rows")
	}
	cutoverPrevious(t, read, prefix)
	installed := cutoverCheck(t, read)
	read = b.opRollbackResult(t, observe, installed, 138, op137Step(db.url, down, false))
	after := opCatSnapshot(t, read)
	prefix.journal = after.journal
	if after != prefix {
		t.Error("down failed to restore the public 138 prefix")
	}
	if shadow != "" && opRollbackDecoys(t, read, name) != shadow {
		t.Error("down changed shadow objects or rows")
	}
}
