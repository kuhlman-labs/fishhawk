package postgres_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

const (
	cutoverTracker        = "0139 down: missing or attached fishhawk_track_run_terminal_clock()"
	cutoverRuns           = "0139 down: unexpected public.runs triggers"
	cutoverRelation       = "0139 down: unexpected receipt_cutover_observation relation or row types"
	cutoverColumns        = "0139 down: unexpected receipt_cutover_observation columns"
	cutoverInvalidBarrier = "0139 down: missing or invalid receipt_cutover_observation_inert barrier"
	cutoverRLS            = "0139 down: receipt_cutover_observation requires forced RLS without policies"
	cutoverACL            = "0139 down: receipt_cutover_observation requires owner-only table and column ACLs"
	cutoverInvalidValues  = "0139 down: missing or invalid receipt_cutover_observation value checks"
	cutoverInvalidPK      = "0139 down: missing or invalid receipt_cutover_observation_pkey"
	cutoverInvalidRoutine = "0139 down: missing or altered fishhawk_reject_cutover_observation_change()"
	cutoverInvalidGuard   = "0139 down: missing or invalid receipt_cutover_observation_immutable trigger"
	cutoverDependency     = "0139 down: unexpected dependency on receipt_cutover_observation"
	cutoverAttr           = " FROM pg_attribute WHERE attrelid='public.receipt_cutover_observation'::regclass AND attnum="
	cutoverDropGuard      = "DROP TRIGGER " + cutoverTrigger + " ON " + cutoverTable
	cutoverGuardWhere     = " FROM pg_trigger WHERE tgrelid='public.receipt_cutover_observation'::regclass AND tgname='receipt_cutover_observation_immutable'"
)

// Keep the planted state outside the inner savepoint. A wrong refusal,
// a no-op and all three successful drops must be distinguishable.
func cutoverDirect(t *testing.T, w *pgx.Conn, reason string) {
	t.Helper()
	journal := receiptJournalIdentity(t, w)
	op137Savepoint(t, w, func() {
		_, err := w.Exec(t.Context(), string(cutoverPairs(t)[cutoverDown].Data)+cutoverAbort)
		var pg *pgconn.PgError
		if !errors.As(err, &pg) || pg.Code != "P0001" || pg.Message != reason || pg.Detail != opDownAdvice {
			t.Errorf("want P0001 %q with recovery detail, got %v", reason, err)
		}
	})
	if got := receiptJournalIdentity(t, w); got != journal {
		t.Errorf("direct down changed journal %s to %s", journal, got)
	}
}

func TestReceiptCutoverMarker(t *testing.T) {
	timer := pg16StartTiming(t)
	defer timer.done()
	db := cutoverClone(t, timer)
	before := cutoverCheck(t, db.reader)
	w := db.writer
	repositoryExec(t, w, "BEGIN")
	defer op137Rollback(t, w, "ROLLBACK")
	for _, tc := range []struct{ name, setup, journal string }{
		{"clean-139", "SELECT 1", "139/false"},
		{"clean-138", "UPDATE public.schema_migrations SET version=138", "138/false"},
		{"dirty-other", "UPDATE public.schema_migrations SET dirty=true", "139/true"},
		{"empty", "DELETE FROM public.schema_migrations", ""},
		{"multiple", "INSERT INTO public.schema_migrations VALUES(138,true)", "138/true,139/false"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			op137Savepoint(t, w, func() {
				repositoryExec(t, w, tc.setup)
				if got := receiptJournal(t, w); got != tc.journal {
					t.Fatalf("journal %q, want %q", got, tc.journal)
				}
				cutoverDirect(t, w, cutoverMarker)
			})
			if opCatSnapshot(t, clockRead(t, db.url)) != before {
				t.Error("direct down changed committed prefix or journal")
			}
		})
	}
}

type cutoverDefect struct{ name, setup, witness, reason string }

func TestReceiptCutoverDown(t *testing.T) {
	t.Run("owner", func(t *testing.T) { cutoverWrongOwner(t, true) })
	t.Run("routine-owner", func(t *testing.T) { cutoverWrongOwner(t, false) })
	// Finish owner, then routine-owner, including child role cleanup, before
	// pausing without a parent fixture. On resume run read-uncommitted,
	// repeatable-read, serializable and nonempty in order. Only then acquire
	// the shared fixture for tracking, shape, protection and guard, in order.
	t.Parallel()

	for _, level := range []string{"read uncommitted", "repeatable read", "serializable"} {
		t.Run("isolation-"+strings.ReplaceAll(level, " ", "-"), func(t *testing.T) {
			timer := pg16StartTiming(t)
			defer timer.done()
			db := cutoverClone(t, timer)
			probe := opDownProbe("SET TRANSACTION ISOLATION LEVEL "+level,
				"current_setting('transaction_isolation')='"+level+"' AND (SELECT version=138 AND dirty FROM public.schema_migrations)")
			cutoverBoundary().refuse(t, db, probe, migrationRefusal{code: "P0001", reason: "0139 down: requires READ COMMITTED"},
				func(read *pgx.Conn) string { return cutoverCheck(t, read).cutoverRows })
		})
	}
	t.Run("nonempty", func(t *testing.T) {
		timer := pg16StartTiming(t)
		defer timer.done()
		db := cutoverClone(t, timer)
		populateProgressHistory(t, db)
		row := cutoverValid(t, db.writer)
		repositoryExec(t, db.writer, cutoverRemoveBarrier)
		repositoryExec(t, db.writer, cutoverInsert, row)
		cutoverBoundary().refuse(t, db, "", migrationRefusal{code: "P0001", reason: "0139 down: receipt_cutover_observation is not empty"},
			func(read *pgx.Conn) string { return cutoverCheckRow(t, read, row) })
	})

	// Commit one representative of each diagnostic on its own database.
	// Related characteristics share only a pristine, rollback-only prefix.
	timer := pg16StartTiming(t)
	defer timer.done()
	db := cutoverClone(t, timer)
	populateProgressHistory(t, db)
	before := opCatSnapshot(t, db.reader)
	w := db.writer
	repositoryExec(t, w, "BEGIN; "+cutoverDirty)
	defer op137Rollback(t, w, "ROLLBACK")
	seen := make(map[string]bool)
	cases := append(cutoverTrackingDefects(), cutoverShapeDefects(t)...)
	cases = append(cases, cutoverProtectionDefects()...)
	cases = append(cases, cutoverGuardDefects(t, pg16ReadFlags(t, t.Context(), w).super)...)
	for _, tc := range cases {
		committed := !seen[tc.reason]
		seen[tc.reason] = true
		t.Run(tc.name, func(t *testing.T) {
			check := func(read *pgx.Conn, guard uint32) string {
				if !repositoryValue[bool](t, read, tc.witness, pgx.NamedArgs{"guard": guard}) {
					t.Fatalf("missing %s defect: %s", tc.name, tc.witness)
				}
				return tc.name
			}
			if committed {
				timer := pg16StartTiming(t)
				defer timer.done()
				private := cutoverClone(t, timer)
				populateProgressHistory(t, private)
				guard := repositoryValue[uint32](t, private.reader, "SELECT oid"+cutoverProc)
				repositoryExec(t, private.writer, tc.setup)
				want := migrationRefusal{code: "P0001", reason: tc.reason}
				if tc.name == "absent" {
					want = migrationRefusal{code: "42P01", reason: `relation "public.receipt_cutover_observation" does not exist`,
						statement: "LOCK TABLE ONLY public.receipt_cutover_observation IN ACCESS EXCLUSIVE MODE"}
				}
				cutoverBoundary().refuse(t, private, "", want, func(read *pgx.Conn) string { return check(read, guard) })
				return
			}
			op137Savepoint(t, w, func() {
				repositoryExec(t, w, tc.setup)
				check(w, before.guardOID)
				cutoverDirect(t, w, tc.reason)
				check(w, before.guardOID)
			})
			if opCatSnapshot(t, clockRead(t, db.url)) != before {
				t.Error("catalog trial changed committed evidence or marker")
			}
		})
	}
}

func cutoverTrackingDefects() []cutoverDefect {
	const (
		runs     = " FROM pg_trigger WHERE tgrelid='public.runs'::regclass AND "
		tracker  = "tgfoid='public.fishhawk_track_run_terminal_clock()'::regprocedure"
		attached = runs + tracker + " AND tgname='track_terminal'"
		update   = "runs_set_updated_at"
		baseline = runs + "tgname='runs_set_updated_at'"
		replace  = "DROP TRIGGER " + update + " ON public.runs; CREATE TRIGGER " + update + " BEFORE UPDATE "
		fire     = " EXECUTE FUNCTION public.fishhawk_set_updated_at()"
	)
	return []cutoverDefect{
		{"tracking-present", clockAttach, "SELECT tgtype=21 AND tgenabled='O' AND tgattr=''::int2vector AND tgqual IS NULL" + attached, cutoverTracker},
		{"tracking-disabled", clockAttach + "; ALTER TABLE public.runs DISABLE TRIGGER track_terminal", "SELECT tgenabled='D'" + attached, cutoverTracker},
		{"tracking-renamed", clockAttach + "; ALTER TRIGGER track_terminal ON public.runs RENAME TO disguised",
			"SELECT tgname='disguised'" + runs + tracker, cutoverTracker},
		{"tracking-other-table", "CREATE TABLE public.other(id uuid); CREATE TRIGGER track_terminal AFTER INSERT OR UPDATE ON public.other FOR EACH ROW EXECUTE FUNCTION " + clockRoutine,
			"SELECT tgrelid='public.other'::regclass AND tgtype=21 FROM pg_trigger WHERE " + tracker, cutoverTracker},
		{"tracking-wrong-routine", "CREATE TRIGGER track_terminal AFTER INSERT OR UPDATE ON public.runs FOR EACH ROW" + fire,
			"SELECT tgtype=21 AND tgfoid='public.fishhawk_set_updated_at()'::regprocedure" + runs + "tgname='track_terminal'", cutoverRuns},
		{"tracking-missing-tracker", clockDropRoutine, "SELECT to_regprocedure('" + clockRoutine + "') IS NULL", cutoverTracker},
		{"tracking-wrong-event", strings.Replace(clockAttach, "INSERT OR UPDATE", "INSERT", 1), "SELECT tgtype=5" + attached, cutoverTracker},
		{"tracking-column-filter", strings.Replace(clockAttach, "UPDATE ON", "UPDATE OF state ON", 1),
			"SELECT tgattr::text=(SELECT attnum::text FROM pg_attribute WHERE attrelid=tgrelid AND attname='state')" + attached, cutoverTracker},
		{"tracking-when", strings.Replace(clockAttach, "EXECUTE", "WHEN (NEW.id IS NOT NULL) EXECUTE", 1), "SELECT tgqual IS NOT NULL" + attached, cutoverTracker},
		{"tracking-missing-baseline", "DROP TRIGGER " + update + " ON public.runs", "SELECT count(*)=0" + baseline, cutoverRuns},
		{"tracking-changed-baseline", "ALTER TABLE public.runs ENABLE ALWAYS TRIGGER " + update, "SELECT tgenabled='A'" + baseline, cutoverRuns},
		{"baseline-binding", replace + "ON public.runs FOR EACH ROW EXECUTE FUNCTION public.fishhawk_keep_repo_bind_time()",
			"SELECT tgfoid='public.fishhawk_keep_repo_bind_time()'::regprocedure" + baseline, cutoverRuns},
		{"baseline-event", replace + "OR INSERT ON public.runs FOR EACH ROW" + fire, "SELECT tgtype=23" + baseline, cutoverRuns},
		{"baseline-column", replace + "OF id ON public.runs FOR EACH ROW" + fire, "SELECT tgattr<>''::int2vector" + baseline, cutoverRuns},
		{"repo-bind-column", `CREATE OR REPLACE TRIGGER zz_repo_bind_time BEFORE UPDATE OF id ON public.runs
			FOR EACH ROW EXECUTE FUNCTION public.fishhawk_keep_repo_bind_time()`,
			`SELECT tgtype=19 AND tgenabled='O' AND tgfoid='public.fishhawk_keep_repo_bind_time()'::regprocedure
			 AND tgattr::text=(SELECT attnum::text FROM pg_attribute WHERE attrelid=tgrelid AND attname='id')` + runs + "tgname='zz_repo_bind_time'", cutoverRuns},
		{"baseline-when", replace + "ON public.runs FOR EACH ROW WHEN (NEW.id IS NOT NULL)" + fire, "SELECT tgqual IS NOT NULL" + baseline, cutoverRuns},
		{"baseline-arguments", replace + "ON public.runs FOR EACH ROW EXECUTE FUNCTION public.fishhawk_set_updated_at('extra')", "SELECT tgnargs=1" + baseline, cutoverRuns},
	}
}

func cutoverShapeDefects(t *testing.T) []cutoverDefect {
	const (
		drop     = "DROP TABLE " + cutoverTable
		observed = cutoverAlter + "ALTER COLUMN observed_at "
		pk       = cutoverAlter + "DROP CONSTRAINT receipt_cutover_observation_pkey, ADD CONSTRAINT receipt_cutover_observation_pkey PRIMARY KEY "
		key      = cutoverConstraints + "contype='p'"
	)
	// PG16 cannot add a stored generation expression in place. Rebuild
	// this fixture alone to keep every column number and type intact.
	generated := migrationVariant(t, cutoverPairs(t), cutoverUp, "backend_pid integer NOT NULL",
		"backend_pid integer GENERATED ALWAYS AS (1) STORED NOT NULL")
	return []cutoverDefect{
		{"absent", drop, "SELECT to_regclass('" + cutoverTable + "') IS NULL", ""},
		{"wrong-kind", drop + "; CREATE VIEW " + cutoverTable + " AS SELECT true AS singleton WHERE false", "SELECT relkind='v'" + cutoverRel, cutoverRelation},
		{"unlogged", cutoverAlter + "SET UNLOGGED", "SELECT relpersistence='u'" + cutoverRel, cutoverRelation},
		{"parent", "CREATE TABLE public.child () INHERITS (" + cutoverTable + ")",
			"SELECT count(*)=1 FROM pg_inherits WHERE inhparent='" + cutoverTable + "'::regclass AND inhrelid='public.child'::regclass", cutoverRelation},
		{"child", "CREATE TABLE public.parent (); " + cutoverAlter + "INHERIT public.parent",
			"SELECT count(*)=1 FROM pg_inherits WHERE inhrelid='" + cutoverTable + "'::regclass AND inhparent='public.parent'::regclass", cutoverRelation},
		{"row-type", `CREATE TYPE public.other_row AS (singleton boolean,database_service text,migration_version bigint,
			observation_id uuid,observed_at timestamptz,backend_pid integer,backend_start timestamptz); ` + cutoverAlter + "OF public.other_row",
			"SELECT reloftype='public.other_row'::regtype AND reltype<>reloftype" + cutoverRel, cutoverRelation},
		{"array-type", cutoverAlter + "RENAME TO moved; CREATE TYPE public._receipt_cutover_observation AS ENUM ('occupied'); ALTER TABLE public.moved RENAME TO receipt_cutover_observation",
			`SELECT a.typname<>'_receipt_cutover_observation' AND a.typelem=r.oid FROM pg_type r JOIN pg_type a ON a.oid=r.typarray
			 WHERE r.typrelid='public.receipt_cutover_observation'::regclass`, cutoverRelation},
		{"added", cutoverAlter + "ADD COLUMN extra int NOT NULL", "SELECT attname='extra'" + cutoverAttr + "8", cutoverColumns},
		{"dropped", cutoverAlter + "ADD COLUMN extra int; " + cutoverAlter + "DROP COLUMN extra", "SELECT attisdropped" + cutoverAttr + "8", cutoverColumns},
		{"renamed", cutoverAlter + "RENAME observed_at TO stamp", "SELECT attname='stamp'" + cutoverAttr + "5", cutoverColumns},
		{"retyped", observed + "TYPE timestamp", "SELECT atttypid='timestamp'::regtype" + cutoverAttr + "5", cutoverColumns},
		{"nullable", observed + "DROP NOT NULL", "SELECT NOT attnotnull" + cutoverAttr + "5", cutoverColumns},
		{"defaulted", observed + "SET DEFAULT now()", "SELECT atthasdef" + cutoverAttr + "5", cutoverColumns},
		{"precision", observed + "TYPE timestamptz(3)", "SELECT atttypmod=3" + cutoverAttr + "5", cutoverColumns},
		{"identity", cutoverAlter + "ALTER COLUMN backend_pid ADD GENERATED ALWAYS AS IDENTITY", "SELECT attidentity='a'" + cutoverAttr + "6", cutoverColumns},
		{"generated", drop + "; DROP FUNCTION " + cutoverRoutine + "; " + string(generated[cutoverUp].Data),
			"SELECT attgenerated='s' AND atthasdef" + cutoverAttr + "6", cutoverColumns},
		{"collation", cutoverAlter + `ALTER COLUMN database_service TYPE text COLLATE "C"`,
			`SELECT attcollation='"C"'::regcollation` + cutoverAttr + "2", cutoverColumns},
		{"wrong-pk", pk + "(backend_pid)", "SELECT conkey::text='{6}'" + key, cutoverInvalidPK},
		{"include", pk + "(singleton) INCLUDE (backend_pid)",
			"SELECT indnkeyatts=1 AND indkey::text='1 6' FROM pg_index WHERE indexrelid='public.receipt_cutover_observation_pkey'::regclass", cutoverInvalidPK},
		{"deferred", pk + "(singleton) DEFERRABLE INITIALLY DEFERRED", "SELECT condeferrable AND condeferred" + key, cutoverInvalidPK},
	}
}

func cutoverProtectionDefects() []cutoverDefect {
	const (
		barrier = cutoverConstraints + "conname='receipt_cutover_observation_inert'"
		replace = cutoverRemoveBarrier + "; " + cutoverAlter + "ADD CONSTRAINT " + cutoverBarrier
	)
	cases := []cutoverDefect{
		{"missing-barrier", cutoverRemoveBarrier, "SELECT NOT EXISTS(SELECT" + barrier + ")", cutoverInvalidBarrier},
		{"renamed-barrier", cutoverAlter + "RENAME CONSTRAINT " + cutoverBarrier + " TO alternate",
			"SELECT pg_get_expr(conbin,conrelid)='false'" + cutoverConstraints + "conname='alternate'", cutoverInvalidBarrier},
		{"lookalike-barrier", cutoverRemoveBarrier + "; CREATE TABLE public.other(CONSTRAINT " + cutoverBarrier + " CHECK(false))",
			"SELECT conrelid='public.other'::regclass AND pg_get_expr(conbin,conrelid)='false' FROM pg_constraint WHERE conname='" + cutoverBarrier + "'", cutoverInvalidBarrier},
		{"true-barrier", replace + " CHECK(true)", "SELECT pg_get_expr(conbin,conrelid)='true'" + barrier, cutoverInvalidBarrier},
		{"unvalidated-barrier", replace + " CHECK(false) NOT VALID", "SELECT NOT convalidated AND pg_get_expr(conbin,conrelid)='false'" + barrier, cutoverInvalidBarrier},
		{"no-inherit-barrier", replace + " CHECK(false) NO INHERIT", "SELECT connoinherit" + barrier, cutoverInvalidBarrier},
		{"disabled-rls", cutoverAlter + "DISABLE ROW LEVEL SECURITY", "SELECT NOT relrowsecurity AND relforcerowsecurity" + cutoverRel, cutoverRLS},
		{"lost-force", cutoverAlter + "NO FORCE ROW LEVEL SECURITY", "SELECT relrowsecurity AND NOT relforcerowsecurity" + cutoverRel, cutoverRLS},
		{"policy", "CREATE POLICY extra ON " + cutoverTable + " USING(false)",
			"SELECT count(*)=1 FROM pg_policy WHERE polrelid='" + cutoverTable + "'::regclass AND polname='extra'", cutoverRLS},
		{"table-grant", "GRANT SELECT ON " + cutoverTable + " TO PUBLIC",
			"SELECT EXISTS(SELECT FROM aclexplode(relacl) WHERE grantee=0 AND privilege_type='SELECT')" + cutoverRel, cutoverACL},
		{"column-grant", "GRANT SELECT(observed_at) ON " + cutoverTable + " TO PUBLIC",
			"SELECT EXISTS(SELECT FROM aclexplode(attacl) WHERE grantee=0 AND privilege_type='SELECT')" + cutoverAttr + "5", cutoverACL},
		{"lost-owner-right", "REVOKE TRUNCATE ON " + cutoverTable + " FROM CURRENT_USER",
			"SELECT relacl IS NOT NULL AND NOT EXISTS(SELECT FROM aclexplode(relacl) WHERE grantee=relowner AND privilege_type='TRUNCATE')" + cutoverRel, cutoverACL},
	}
	for i, check := range []struct{ suffix, column string }{
		{"singleton", "singleton"}, {"service", "database_service"}, {"version", "migration_version"},
		{"id", "observation_id"}, {"instant", "observed_at"}, {"pid", "backend_pid"}, {"start", "backend_start"},
	} {
		name := "receipt_cutover_observation_" + check.suffix
		drop := cutoverAlter + "DROP CONSTRAINT " + name
		where := cutoverConstraints + "conname='" + name + "'"
		cases = append(cases,
			cutoverDefect{"missing-" + check.suffix, drop, "SELECT NOT EXISTS(SELECT" + where + ")", cutoverInvalidValues},
			cutoverDefect{"altered-" + check.suffix, drop + ", ADD CONSTRAINT " + name + " CHECK(" + check.column + " IS NOT NULL)",
				fmt.Sprintf("SELECT convalidated AND conkey::text='{%d}' AND pg_get_expr(conbin,conrelid)='(%s IS NOT NULL)'", i+1, check.column) + where, cutoverInvalidValues})
	}
	// All seven value checks share the same validation and inheritance predicates.
	const singleton = "receipt_cutover_observation_singleton"
	const readd = cutoverAlter + "DROP CONSTRAINT " + singleton + ", ADD CONSTRAINT " + singleton + " CHECK (singleton IS TRUE) "
	const exact = " AND contype='c' AND conislocal AND conkey::text='{1}' AND pg_get_expr(conbin,conrelid)='(singleton IS TRUE)'" +
		cutoverConstraints + "conname='" + singleton + "'"
	return append(cases,
		cutoverDefect{"unvalidated-singleton", readd + "NOT VALID", "SELECT NOT convalidated AND NOT connoinherit" + exact, cutoverInvalidValues},
		cutoverDefect{"no-inherit-singleton", readd + "NO INHERIT", "SELECT convalidated AND connoinherit" + exact, cutoverInvalidValues})
}

func cutoverGuardDefects(t *testing.T, super bool) []cutoverDefect {
	t.Helper()
	const (
		alter    = "ALTER FUNCTION " + cutoverRoutine + " "
		drop     = cutoverDropGuard + "; DROP FUNCTION " + cutoverRoutine
		gone     = "NOT EXISTS(SELECT" + cutoverGuardWhere + ")"
		function = "public.fishhawk_reject_cutover_observation_change"
	)
	cases := []cutoverDefect{
		{"guard-missing", cutoverDropGuard, "SELECT " + gone, cutoverInvalidGuard},
		{"guard-disabled", cutoverAlter + "DISABLE TRIGGER " + cutoverTrigger, "SELECT tgenabled='D'" + cutoverGuardWhere, cutoverInvalidGuard},
		{"guard-ordinary", cutoverAlter + "ENABLE TRIGGER " + cutoverTrigger, "SELECT tgenabled='O'" + cutoverGuardWhere, cutoverInvalidGuard},
		{"routine-missing", drop, "SELECT " + gone + " AND to_regprocedure('" + cutoverRoutine + "') IS NULL", cutoverInvalidRoutine},
		{"routine-signature", drop + "; CREATE FUNCTION " + function + "(integer) RETURNS integer LANGUAGE sql AS 'SELECT $1'",
			"SELECT " + gone + " AND to_regprocedure('" + cutoverRoutine + "') IS NULL AND to_regprocedure('" + function + "(integer)') IS NOT NULL", cutoverInvalidRoutine},
		{"routine-language-or-return", drop + "; CREATE FUNCTION " + cutoverRoutine + " RETURNS integer LANGUAGE sql AS 'SELECT 1'; REVOKE EXECUTE ON FUNCTION " + cutoverRoutine + " FROM PUBLIC",
			"SELECT " + gone + " AND prolang=(SELECT oid FROM pg_language WHERE lanname='sql') AND prorettype='int'::regtype" + cutoverProc, cutoverInvalidRoutine},
		{"routine-body", "CREATE OR REPLACE FUNCTION " + cutoverRoutine + " RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog,pg_temp AS 'BEGIN RETURN NULL; END'",
			"SELECT oid=@guard AND prosrc='BEGIN RETURN NULL; END' AND EXISTS(SELECT" + cutoverGuardWhere + " AND tgfoid=@guard)" + cutoverProc, cutoverInvalidRoutine},
		{"routine-security", alter + "SECURITY DEFINER", "SELECT prosecdef" + cutoverProc, cutoverInvalidRoutine},
		{"routine-settings", alter + "SET search_path=public", "SELECT proconfig=ARRAY['search_path=public']" + cutoverProc, cutoverInvalidRoutine},
		{"routine-volatility", alter + "IMMUTABLE", "SELECT provolatile='i'" + cutoverProc, cutoverInvalidRoutine},
		{"routine-strict", alter + "STRICT", "SELECT proisstrict" + cutoverProc, cutoverInvalidRoutine},
		{"routine-parallel", alter + "PARALLEL SAFE", "SELECT proparallel='s'" + cutoverProc, cutoverInvalidRoutine},
		{"routine-execute", "GRANT EXECUTE ON FUNCTION " + cutoverRoutine + " TO PUBLIC",
			"SELECT EXISTS(SELECT FROM aclexplode(proacl) WHERE grantee=0 AND privilege_type='EXECUTE')" + cutoverProc,
			"0139 down: fishhawk_reject_cutover_observation_change requires owner-only EXECUTE"},
	}
	if super {
		cases = append(cases, cutoverDefect{"routine-leakproof", alter + "LEAKPROOF",
			"SELECT oid=@guard AND proleakproof" + cutoverProc, cutoverInvalidRoutine})
	} else {
		t.Log("routine-leakproof not run: ALTER FUNCTION LEAKPROOF requires a superuser")
	}
	const events = "BEFORE UPDATE OR DELETE OR TRUNCATE"
	// TRUNCATE cannot fire per row. Compare level with the same event
	// mask as guard-event and prove both facts in tgtype.
	for _, tc := range []struct{ name, events, level, routine, condition string }{
		{"wrong-function", events, "STATEMENT", "public.decoy()", "tgtype=58 AND tgfoid<>@guard"},
		{"event", "BEFORE UPDATE OR DELETE", "STATEMENT", cutoverRoutine, "tgtype=26"},
		{"timing", "AFTER UPDATE OR DELETE OR TRUNCATE", "STATEMENT", cutoverRoutine, "tgtype=56"},
		{"level", "BEFORE UPDATE OR DELETE", "ROW", cutoverRoutine, "tgtype=27"},
		{"arguments", events, "STATEMENT", function + "('extra')", "tgtype=58 AND tgnargs=1 AND length(tgargs)>0"},
		{"column", "BEFORE UPDATE OF backend_pid OR DELETE OR TRUNCATE", "STATEMENT", cutoverRoutine, "tgtype=58 AND tgattr::text='6'"},
		{"when", events, "STATEMENT WHEN (true)", cutoverRoutine, "tgtype=58 AND tgqual IS NOT NULL"},
	} {
		setup := cutoverDropGuard + "; "
		if tc.name == "wrong-function" {
			setup += "CREATE FUNCTION public.decoy() RETURNS trigger LANGUAGE plpgsql AS 'BEGIN RETURN NULL; END'; "
		}
		setup += "CREATE TRIGGER " + cutoverTrigger + " " + tc.events + " ON " + cutoverTable + " FOR EACH " + tc.level + " EXECUTE FUNCTION " + tc.routine +
			"; " + cutoverAlter + "ENABLE ALWAYS TRIGGER " + cutoverTrigger
		routine, _, _ := strings.Cut(tc.routine, "(")
		cases = append(cases, cutoverDefect{"guard-" + tc.name, setup,
			"SELECT tgenabled='A' AND tgfoid='" + routine + "()'::regprocedure AND " + tc.condition + cutoverGuardWhere, cutoverInvalidGuard})
	}
	return cases
}

// Inherit the creator's rights to lock and read the heap without an
// extra ACL. Transfer exactly one object, leaving the trigger bound.
func cutoverWrongOwner(t *testing.T, table bool) {
	opPrivRoles(t, func(ctx context.Context, f *pg16Roles, observe func() *pgx.Conn) {
		creator, _, _ := cutoverRestrictedCreator(t, ctx, f, "creator", true)
		role := pgx.Identifier{creator.Config().User}.Sanitize()
		repositoryExec(t, f.admin, "GRANT "+role+" TO CURRENT_USER WITH INHERIT TRUE, SET TRUE")
		t.Cleanup(func() {
			pg16Drop(t, f.admin, "DROP TABLE IF EXISTS "+cutoverTable)
			pg16Drop(t, f.admin, "DROP FUNCTION IF EXISTS "+cutoverRoutine)
			pg16Drop(t, f.admin, "REVOKE "+role+" FROM CURRENT_USER")
		})
		change, reason := cutoverAlter, cutoverInvalidRoutine
		if table {
			change, reason = "ALTER FUNCTION "+cutoverRoutine+" ", "0139 down: unexpected receipt_cutover_observation owner"
		}
		repositoryExec(t, f.admin, change+"OWNER TO CURRENT_USER")
		verify := func() *pgx.Conn {
			read := observe()
			if !repositoryValue[bool](t, read, `SELECT (c.relowner=$1::regrole)=$2 AND (p.proowner=$1::regrole)<>$2
				AND c.relowner<>p.proowner AND (c.relowner=current_user::regrole OR p.proowner=current_user::regrole)
				AND p.prosrc=$3 AND NOT row_security_active(c.oid) AND NOT EXISTS(SELECT FROM public.receipt_cutover_observation)
				FROM pg_class c JOIN pg_trigger t ON t.tgrelid=c.oid JOIN pg_proc p ON p.oid=t.tgfoid
				WHERE c.oid=$4::regclass AND p.oid=$5::regprocedure AND t.tgname=$6`, role, table, cutoverBody, cutoverTable, cutoverRoutine, cutoverTrigger) {
				t.Fatal("expected one foreign owner and an intact binding on a visible empty heap")
			}
			return read
		}
		before := opCatSnapshot(t, verify())
		dsn := f.admin.Config().ConnString()
		err := op137Step(dsn, cutoverPairs(t), false)
		migrationRefusal{code: "P0001", reason: reason}.check(t, dsn, verify, before, 138, err)
	})
}

// Resolve each dependent on the observed database. Keep both catalog
// classes, OIDs, subobjects and the dependency kind across dirty retries.
func TestReceiptCutoverDependencies(t *testing.T) {
	t.Parallel()
	const (
		edge  = `SELECT to_jsonb(d)::text FROM pg_depend d WHERE objsubid=0 AND `
		heap  = edge + `refclassid='pg_class'::regclass AND refobjid='public.receipt_cutover_observation'::regclass AND `
		auto  = heap + "deptype='a' AND "
		extra = "classid='pg_class'::regclass AND objid='public.extra'::regclass"
	)
	for _, tc := range []struct{ name, setup, witness string }{
		{"extra-index", "CREATE INDEX extra ON " + cutoverTable + "(observed_at)", auto + "refobjsubid=5 AND " + extra},
		{"extra-check", cutoverAlter + "ADD CONSTRAINT extra CHECK(backend_pid<>123)",
			auto + `refobjsubid=6 AND classid='pg_constraint'::regclass AND objid=(SELECT oid FROM pg_constraint WHERE conrelid=d.refobjid AND conname='extra')`},
		{"extra-trigger", "CREATE TRIGGER extra AFTER INSERT ON " + cutoverTable + " FOR EACH ROW EXECUTE FUNCTION public.fishhawk_set_updated_at()",
			auto + `refobjsubid=0 AND classid='pg_trigger'::regclass AND objid=(SELECT oid FROM pg_trigger
				WHERE tgrelid=d.refobjid AND tgname='extra' AND tgfoid='public.fishhawk_set_updated_at()'::regprocedure)`},
		{"owned-sequence", "CREATE SEQUENCE public.extra OWNED BY " + cutoverTable + ".migration_version", auto + "refobjsubid=3 AND " + extra},
		{"identity-sequence", cutoverAlter + "ADD COLUMN extra bigint GENERATED ALWAYS AS IDENTITY",
			heap + `deptype='i' AND refobjsubid=8 AND classid='pg_class'::regclass AND objid='public.receipt_cutover_observation_extra_seq'::regclass`},
		{"view", "CREATE VIEW public.observation_view AS SELECT observed_at FROM " + cutoverTable,
			heap + `deptype='n' AND refobjsubid=5 AND classid='pg_rewrite'::regclass AND
				objid=(SELECT oid FROM pg_rewrite WHERE ev_class='public.observation_view'::regclass AND rulename='_RETURN')`},
		{"external-guard-use", "CREATE TABLE public.other(id int); CREATE TRIGGER extra BEFORE UPDATE ON public.other EXECUTE FUNCTION " + cutoverRoutine,
			edge + `deptype='n' AND refclassid='pg_proc'::regclass AND refobjid='public.fishhawk_reject_cutover_observation_change()'::regprocedure
				AND refobjsubid=0 AND classid='pg_trigger'::regclass AND objid=(SELECT oid FROM pg_trigger WHERE
				tgrelid='public.other'::regclass AND tgname='extra' AND tgfoid=d.refobjid)`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			timer := pg16StartTiming(t)
			defer timer.done()
			db := cutoverClone(t, timer)
			populateProgressHistory(t, db)
			repositoryExec(t, db.writer, tc.setup)
			witness := func(read *pgx.Conn) string { return repositoryValue[string](t, read, tc.witness) }
			want := migrationRefusal{code: "P0001", reason: cutoverDependency}
			switch tc.name {
			case "view":
				want = migrationRefusal{"2BP01", "cannot drop table " + cutoverTable + " because other objects depend on it",
					"DROP TABLE " + cutoverTable + " RESTRICT", "view public.observation_view depends on table " + cutoverTable}
			case "external-guard-use":
				want = migrationRefusal{"2BP01", "cannot drop function " + cutoverRoutine + " because other objects depend on it",
					"DROP FUNCTION " + cutoverRoutine + " RESTRICT", "trigger extra on table public.other depends on function " + cutoverRoutine}
			case "identity-sequence":
				// Admit only the eighth identity column. The internal
				// dependency must independently prevent its silent loss.
				pairs := migrationVariant(t, cutoverPairs(t), cutoverDown, "attnum > 0",
					"attnum > 0 AND NOT (attnum=8 AND attname='extra' AND atttypid='pg_catalog.int8'::regtype AND attidentity='a')")
				before := opCatSnapshot(t, db.reader)
				original := witness(db.reader)
				verify := func() *pgx.Conn {
					read := clockRead(t, db.url)
					if witness(read) != original {
						t.Error("identity dependency changed")
					}
					return read
				}
				err := op137Step(db.url, pairs, false)
				want.check(t, db.url, verify, before, 138, err)
				return
			}
			cutoverBoundary().refuse(t, db, "", want, witness)
		})
	}
}
