package postgres_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Abort even a permissive migration, but distinguish a no-op from both drops.
const clockAbort = `
DO $abort$
BEGIN
    IF to_regclass('public.run_terminal_clocks') IS NOT NULL OR
       to_regprocedure('public.fishhawk_track_run_terminal_clock()') IS NOT NULL THEN
        RAISE EXCEPTION 'clock or tracker survived';
    END IF;
    RAISE EXCEPTION 'witnessed both clock drops' USING ERRCODE = 'P0138';
END
$abort$;`

func TestRunTerminalClockMarker(t *testing.T) {
	timer := pg16StartTiming(t)
	defer timer.done()
	db := clockClone(t, timer)
	before := opCatSnapshot(t, db.reader)
	w := db.writer
	repositoryExec(t, w, "BEGIN")
	defer op137Rollback(t, w, "ROLLBACK")
	for _, tc := range []struct{ name, setup, journal string }{
		{"clean-138", "", "138/false"},
		{"clean-137", "UPDATE public.schema_migrations SET version=137", "137/false"},
		{"dirty-138", "UPDATE public.schema_migrations SET dirty=true", "138/true"},
		{"empty", "DELETE FROM public.schema_migrations", ""},
		{"multiple", "INSERT INTO public.schema_migrations VALUES (137,true)", "137/true,138/false"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			op137Savepoint(t, w, func() {
				if tc.setup != "" {
					repositoryExec(t, w, tc.setup)
				}
				if got := receiptJournal(t, w); got != tc.journal {
					t.Fatalf("journal %q, want %q", got, tc.journal)
				}
				journal := receiptJournalIdentity(t, w)
				op137Savepoint(t, w, func() {
					_, err := w.Exec(t.Context(), string(clockPairs(t)[clockDown].Data)+clockAbort)
					var pg *pgconn.PgError
					if !errors.As(err, &pg) || pg.Code != "P0001" || pg.Message != clockMarker || pg.Detail != opDownAdvice {
						t.Errorf("want marker P0001 with recovery detail, got %v", err)
					}
				})
				if got := receiptJournalIdentity(t, w); got != journal {
					t.Errorf("direct down changed marker %s to %s", journal, got)
				}
			})
			if opCatSnapshot(t, clockRead(t, db.url)) != before {
				t.Error("direct down changed the committed prefix or journal")
			}
		})
	}
}

const (
	clockAlter          = "ALTER TABLE " + clockTable + " "
	clockAlterRoutine   = "ALTER FUNCTION " + clockRoutine + " "
	clockDropRoutine    = "DROP FUNCTION " + clockRoutine
	clockRelation       = "0138 down: unexpected run_terminal_clocks relation or row types"
	clockColumns        = "0138 down: unexpected run_terminal_clocks columns"
	clockInvalidPK      = "0138 down: missing or invalid run_terminal_clocks_pkey"
	clockInvalidFK      = "0138 down: missing or invalid run_terminal_clocks_run_id_fkey or RI triggers"
	clockInvalidBarrier = "0138 down: missing or invalid run_terminal_clocks_inert barrier"
	clockInvalidRoutine = "0138 down: missing or altered fishhawk_track_run_terminal_clock()"
	clockRLS            = "0138 down: run_terminal_clocks requires forced RLS without policies"
	clockACL            = "0138 down: run_terminal_clocks requires owner-only table and column ACLs"
	clockDependency     = "0138 down: unexpected dependency on run_terminal_clocks"
	clockProc           = " FROM pg_proc WHERE oid='public.fishhawk_track_run_terminal_clock()'::regprocedure"
	clockRel            = " FROM pg_class WHERE oid='public.run_terminal_clocks'::regclass"
	clockAttr           = " FROM pg_attribute WHERE attrelid='public.run_terminal_clocks'::regclass AND attnum="
	clockConstraints    = " FROM pg_constraint WHERE conrelid='public.run_terminal_clocks'::regclass AND "
	clockTrackerDDL     = "CREATE FUNCTION " + clockRoutine + ` RETURNS trigger LANGUAGE plpgsql VOLATILE SECURITY DEFINER
		SET search_path = pg_catalog, pg_temp SET row_security = off AS $body$` + clockBody + `$body$;
		REVOKE EXECUTE ON FUNCTION ` + clockRoutine + " FROM PUBLIC"
)

// Commit one change on each private clone. Unlike marker probes these leave
// a real dirty journal, so the driver and both retries must see the same drift.
func clockDrift(t *testing.T, setup, witness, reason string) {
	t.Helper()
	timer := pg16StartTiming(t)
	defer timer.done()
	db := clockClone(t, timer)
	populateProgressHistory(t, db)
	tracker := repositoryValue[uint32](t, db.reader, "SELECT $1::regprocedure::oid", clockRoutine)
	repositoryExec(t, db.writer, setup)
	want := migrationRefusal{code: "P0001", reason: reason}
	if reason == "" {
		want = migrationRefusal{code: "42P01", reason: `relation "public.run_terminal_clocks" does not exist`,
			statement: "LOCK TABLE ONLY public.run_terminal_clocks IN ACCESS EXCLUSIVE MODE"}
	}
	clockBoundary().refuse(t, db, "", want, func(read *pgx.Conn) string {
		if !repositoryValue[bool](t, read, witness, pgx.NamedArgs{"tracker": tracker}) {
			t.Fatalf("missing committed drift: %s", witness)
		}
		return witness
	})
}

func TestRunTerminalClockDown(t *testing.T) {
	t.Run("owner", clockWrongOwner)
	t.Run("visibility", clockDownVisibility)
	// Finish owner/{table,routine}, then visibility/{empty,hidden}, including
	// child role cleanup, before pausing without any parent fixture. On resume
	// run every clockDrift case (absent through nonempty) in table order,
	// then routine (absent through execute) in order.
	t.Parallel()

	const (
		drop           = "DROP TABLE " + clockTable
		timeColumn     = clockAlter + "ALTER COLUMN terminal_since "
		pk             = clockAlter + "DROP CONSTRAINT run_terminal_clocks_pkey, ADD CONSTRAINT run_terminal_clocks_pkey PRIMARY KEY "
		dropFK         = clockAlter + "DROP CONSTRAINT run_terminal_clocks_run_id_fkey"
		replaceFK      = dropFK + "; " + clockAlter + "ADD CONSTRAINT run_terminal_clocks_run_id_fkey FOREIGN KEY(run_id) REFERENCES public."
		fk             = clockConstraints + "contype='f'"
		barrier        = clockConstraints + "conname='run_terminal_clocks_inert'"
		replaceBarrier = clockRemoveBarrier + "; " + clockAlter + "ADD CONSTRAINT " + clockBarrier
	)
	for _, tc := range []struct{ name, setup, witness, reason string }{
		{"absent", drop, "SELECT to_regclass('public.run_terminal_clocks') IS NULL", ""},
		{"wrong-kind", drop + "; CREATE VIEW " + clockTable + " AS SELECT NULL::uuid AS run_id WHERE false",
			"SELECT relkind='v' AND relam=0" + clockRel, clockRelation},
		{"array", clockAlter + "RENAME TO moved; CREATE TYPE public._run_terminal_clocks AS ENUM ('occupied'); ALTER TABLE public.moved RENAME TO run_terminal_clocks",
			`SELECT a.typname<>'_run_terminal_clocks' AND a.typelem=r.oid FROM pg_type r JOIN pg_type a ON a.oid=r.typarray
			 WHERE r.typrelid='public.run_terminal_clocks'::regclass`, clockRelation},
		{"unlogged", clockAlter + "SET UNLOGGED", "SELECT relpersistence='u'" + clockRel, clockRelation},
		{"parent", "CREATE TABLE public.clock_child () INHERITS (" + clockTable + ")",
			"SELECT count(*)=1 FROM pg_inherits WHERE inhparent='public.run_terminal_clocks'::regclass AND inhrelid='public.clock_child'::regclass", clockRelation},
		{"child", "CREATE TABLE public.clock_parent (); " + clockAlter + "INHERIT public.clock_parent",
			"SELECT count(*)=1 FROM pg_inherits WHERE inhrelid='public.run_terminal_clocks'::regclass AND inhparent='public.clock_parent'::regclass", clockRelation},
		{"added", clockAlter + "ADD COLUMN extra integer NOT NULL", "SELECT attname='extra'" + clockAttr + "3", clockColumns},
		{"renamed", clockAlter + "RENAME terminal_since TO other_time", "SELECT attname='other_time'" + clockAttr + "2", clockColumns},
		{"dropped", clockAlter + "ADD COLUMN extra int; " + clockAlter + "DROP COLUMN extra", "SELECT attisdropped" + clockAttr + "3", clockColumns},
		{"nullable", timeColumn + "DROP NOT NULL", "SELECT NOT attnotnull" + clockAttr + "2", clockColumns},
		{"retyped", timeColumn + "TYPE timestamp", "SELECT atttypid='timestamp'::regtype" + clockAttr + "2", clockColumns},
		{"precision", timeColumn + "TYPE timestamptz(3)", "SELECT atttypmod=3" + clockAttr + "2", clockColumns},
		{"default", timeColumn + "SET DEFAULT now()", "SELECT atthasdef" + clockAttr + "2", clockColumns},
		{"pk", pk + "(terminal_since)", "SELECT conkey::text='{2}'" + clockConstraints + "contype='p'", clockInvalidPK},
		{"index", pk + "(run_id) INCLUDE (terminal_since)",
			"SELECT indnkeyatts=1 AND indkey::text='1 2' FROM pg_index WHERE indexrelid='public.run_terminal_clocks_pkey'::regclass", clockInvalidPK},
		{"fk-parent", replaceFK + "accounts(id) ON DELETE CASCADE", "SELECT confrelid='public.accounts'::regclass" + fk, clockInvalidFK},
		{"fk-column", "ALTER TABLE public.runs ADD COLUMN other_id uuid UNIQUE; " + replaceFK + "runs(other_id) ON DELETE CASCADE",
			"SELECT confkey=ARRAY[(SELECT attnum FROM pg_attribute WHERE attrelid=confrelid AND attname='other_id')]" + fk, clockInvalidFK},
		{"fk-delete", replaceFK + "runs(id) ON DELETE RESTRICT", "SELECT confdeltype='r'" + fk, clockInvalidFK},
		{"fk-update", replaceFK + "runs(id) ON DELETE CASCADE ON UPDATE CASCADE", "SELECT confupdtype='c'" + fk, clockInvalidFK},
		{"fk-validation", replaceFK + "runs(id) ON DELETE CASCADE NOT VALID", "SELECT NOT convalidated" + fk, clockInvalidFK},
		{"fk-absent", dropFK, "SELECT NOT EXISTS(SELECT" + fk + `) AND NOT EXISTS(SELECT FROM pg_trigger WHERE tgisinternal
			AND 'public.run_terminal_clocks'::regclass IN (tgrelid,tgconstrrelid))`, clockInvalidFK},
		{"fk-deferrable", clockAlter + "ALTER CONSTRAINT run_terminal_clocks_run_id_fkey DEFERRABLE",
			`SELECT condeferrable AND NOT condeferred AND (SELECT count(*)=4 AND count(*) FILTER (WHERE tgdeferrable AND NOT tginitdeferred)=3
			 FROM pg_trigger WHERE tgisinternal AND tgconstraint=pg_constraint.oid)` + fk, clockInvalidFK},
		{"fk-deferred", clockAlter + "ALTER CONSTRAINT run_terminal_clocks_run_id_fkey DEFERRABLE INITIALLY DEFERRED",
			`SELECT condeferrable AND condeferred AND (SELECT count(*)=4 AND count(*) FILTER (WHERE tgdeferrable AND tginitdeferred)=3
			 FROM pg_trigger WHERE tgisinternal AND tgconstraint=pg_constraint.oid)` + fk, clockInvalidFK},
		{"finite", clockAlter + "DROP CONSTRAINT run_terminal_clocks_finite, ADD CONSTRAINT run_terminal_clocks_finite CHECK (NOT isfinite(terminal_since))",
			"SELECT pg_get_expr(conbin,conrelid)='(NOT isfinite(terminal_since))'" + clockConstraints + "conname='run_terminal_clocks_finite'",
			"0138 down: missing or invalid run_terminal_clocks_finite check"},
		{"missing-barrier", clockRemoveBarrier, "SELECT NOT EXISTS(SELECT" + barrier + ")", clockInvalidBarrier},
		{"renamed-barrier", clockAlter + "RENAME CONSTRAINT " + clockBarrier + " TO other_check",
			"SELECT pg_get_expr(conbin,conrelid)='false'" + clockConstraints + "conname='other_check'", clockInvalidBarrier},
		{"decoy-barrier", clockRemoveBarrier + "; CREATE TABLE public.decoy(CONSTRAINT " + clockBarrier + " CHECK(false))",
			"SELECT conrelid='public.decoy'::regclass AND pg_get_expr(conbin,conrelid)='false' FROM pg_constraint WHERE conname='run_terminal_clocks_inert'", clockInvalidBarrier},
		{"true-barrier", replaceBarrier + " CHECK(true)", "SELECT pg_get_expr(conbin,conrelid)='true'" + barrier, clockInvalidBarrier},
		{"invalid-barrier", replaceBarrier + " CHECK(false) NOT VALID", "SELECT NOT convalidated" + barrier, clockInvalidBarrier},
		{"disabled", clockAlter + "DISABLE ROW LEVEL SECURITY", "SELECT NOT relrowsecurity AND relforcerowsecurity" + clockRel, clockRLS},
		{"no-force", clockAlter + "NO FORCE ROW LEVEL SECURITY", "SELECT relrowsecurity AND NOT relforcerowsecurity" + clockRel, clockRLS},
		{"policy", "CREATE POLICY extra ON " + clockTable + " USING (false)",
			"SELECT count(*)=1 FROM pg_policy WHERE polrelid='public.run_terminal_clocks'::regclass AND polname='extra'", clockRLS},
		{"table-acl", "GRANT SELECT ON " + clockTable + " TO PUBLIC",
			"SELECT EXISTS(SELECT FROM aclexplode(relacl) WHERE grantee=0 AND privilege_type='SELECT')" + clockRel, clockACL},
		{"column-acl", "GRANT SELECT(run_id) ON " + clockTable + " TO PUBLIC",
			"SELECT EXISTS(SELECT FROM aclexplode(attacl) WHERE grantee=0 AND privilege_type='SELECT')" + clockAttr + "1", clockACL},
		{"owner-loss", "REVOKE TRUNCATE ON " + clockTable + " FROM CURRENT_USER",
			"SELECT relacl IS NOT NULL AND NOT EXISTS(SELECT FROM aclexplode(relacl) WHERE grantee=relowner AND privilege_type='TRUNCATE')" + clockRel, clockACL},
		{"nonempty", clockRemoveBarrier + "; INSERT INTO " + clockTable + " SELECT id,'2001-01-01 UTC' FROM public.runs LIMIT 1",
			"SELECT count(*)=1 AND bool_and(terminal_since='2001-01-01 UTC') FROM " + clockTable, "0138 down: run_terminal_clocks is not empty"},
	} {
		t.Run(tc.name, func(t *testing.T) { clockDrift(t, tc.setup, tc.witness, tc.reason) })
	}
	t.Run("routine", clockRoutineDrift)
}

func clockRoutineDrift(t *testing.T) {
	const (
		replace     = clockDropRoutine + "; CREATE FUNCTION "
		intArg      = "public.fishhawk_track_run_terminal_clock(integer)"
		wrongReturn = replace + clockRoutine + " RETURNS integer SECURITY DEFINER SET search_path=pg_catalog, pg_temp SET row_security=off LANGUAGE "
		private     = "; REVOKE EXECUTE ON FUNCTION " + clockRoutine + " FROM PUBLIC"
	)
	for _, tc := range []struct{ name, setup, witness string }{
		{"absent", clockDropRoutine, "SELECT to_regprocedure('" + clockRoutine + "') IS NULL"},
		{"procedure", clockDropRoutine + "; CREATE PROCEDURE " + clockRoutine + " LANGUAGE plpgsql AS 'BEGIN RETURN; END'",
			"SELECT prokind='p'" + clockProc},
		{"overload-only", replace + intArg + " RETURNS integer LANGUAGE sql AS 'SELECT $1'",
			"SELECT to_regprocedure('" + clockRoutine + "') IS NULL AND to_regprocedure('" + intArg + "') IS NOT NULL"},
		{"return", wrongReturn + "plpgsql AS 'BEGIN RETURN 1; END'" + private, "SELECT prorettype='int'::regtype" + clockProc},
		// SQL cannot return trigger. Witness both changes on the SQL decoy.
		{"language", wrongReturn + "sql AS 'SELECT 1'" + private, "SELECT prolang=(SELECT oid FROM pg_language WHERE lanname='sql') AND prorettype='int'::regtype" + clockProc},
		{"body", strings.Replace(strings.Replace(clockTrackerDDL, "CREATE FUNCTION", "CREATE OR REPLACE FUNCTION", 1),
			"RETURN NEW;", "RETURN OLD;", 1), "SELECT oid=@tracker AND prosrc LIKE '%RETURN OLD;%'" + clockProc},
		{"stable", clockAlterRoutine + "STABLE", "SELECT provolatile='s'" + clockProc},
		{"invoker", clockAlterRoutine + "SECURITY INVOKER", "SELECT NOT prosecdef" + clockProc},
		{"path", clockAlterRoutine + "SET search_path=public", "SELECT 'search_path=public'=ANY(proconfig)" + clockProc},
		{"row-security", clockAlterRoutine + "SET row_security=on", "SELECT 'row_security=on'=ANY(proconfig)" + clockProc},
		{"strict", clockAlterRoutine + "STRICT", "SELECT proisstrict" + clockProc},
		{"parallel", clockAlterRoutine + "PARALLEL SAFE", "SELECT proparallel='s'" + clockProc},
	} {
		t.Run(tc.name, func(t *testing.T) { clockDrift(t, tc.setup, tc.witness, clockInvalidRoutine) })
	}
	t.Run("execute", func(t *testing.T) {
		clockDrift(t, "GRANT EXECUTE ON FUNCTION "+clockRoutine+" TO PUBLIC",
			"SELECT EXISTS(SELECT FROM aclexplode(proacl) WHERE grantee=0 AND privilege_type='EXECUTE')"+clockProc,
			"0138 down: fishhawk_track_run_terminal_clock requires owner-only EXECUTE")
	})
}

// Use separate logins to create replacements. Neither profile needs to
// transfer ownership or change internal triggers.
func clockWrongOwner(t *testing.T) {
	for _, name := range []string{"table", "routine"} {
		t.Run(name, func(t *testing.T) {
			opPrivRoles(t, func(ctx context.Context, f *pg16Roles, observe func() *pgx.Conn) {
				dsn := f.admin.Config().ConnString()
				downThrough(t, dsn, "0139")
				clockCheck(t, f.observer)
				creator := f.owner
				tableOwner, routineOwner := f.admin, creator
				reason := clockInvalidRoutine
				if name == "table" {
					reason = clockRelation
					creator, _ = clockRestrictedCreator(t, ctx, f, "creator")
					tableOwner, routineOwner = creator, f.admin
					// TRUNCATE permits the initial ACCESS EXCLUSIVE lock.
					repositoryExec(t, creator, "GRANT TRUNCATE ON "+clockTable+" TO "+pgx.Identifier{f.admin.Config().User}.Sanitize())
					repositoryExec(t, creator, clockDropRoutine)
					t.Cleanup(func() { pg16Drop(t, f.admin, "DROP FUNCTION IF EXISTS "+clockRoutine) })
					repositoryExec(t, f.admin, clockTrackerDDL)
				} else {
					role := pgx.Identifier{creator.Config().User}.Sanitize()
					t.Cleanup(func() {
						pg16Drop(t, creator, "DROP FUNCTION IF EXISTS "+clockRoutine)
						pg16Drop(t, f.admin, "REVOKE USAGE, CREATE ON SCHEMA public FROM "+role)
					})
					repositoryExec(t, f.admin, clockDropRoutine+"; GRANT USAGE, CREATE ON SCHEMA public TO "+role)
					repositoryExec(t, creator, clockTrackerDDL)
				}
				verify := func() *pgx.Conn {
					read := observe()
					if !repositoryValue[bool](t, read, `SELECT (relowner,proowner)=(($1::name)::regrole,($2::name)::regrole) AND prosrc=$3
						FROM pg_class c,pg_proc p WHERE c.oid=$4::regclass AND p.oid=$5::regprocedure`,
						tableOwner.Config().User, routineOwner.Config().User, clockBody, clockTable, clockRoutine) {
						t.Fatal("wrong replacement owner or body")
					}
					return read
				}
				before := opCatSnapshot(t, verify())
				err := op137Step(dsn, clockPairs(t), false)
				migrationRefusal{code: "P0001", reason: reason}.check(t, dsn, verify, before, 137, err)
			})
		})
	}
}

func TestRunTerminalClockQuotedOwner(t *testing.T) {
	for _, kind := range []string{"MixedOwner", "a.b"} {
		t.Run(kind, func(t *testing.T) {
			opPrivRoles(t, func(ctx context.Context, f *pg16Roles, observe func() *pgx.Conn) {
				repositoryExec(t, f.admin, clockInsertRun, uuid.New(), "failed")
				rows := receiptLegacyRows(t, f.observer)
				owner, dsn := clockRestrictedCreator(t, ctx, f, kind)
				// FORCE requires unfiltered visibility for the down emptiness check.
				repositoryExec(t, f.admin, "ALTER ROLE "+pgx.Identifier{owner.Config().User}.Sanitize()+" BYPASSRLS")
				if err := op137Step(dsn, clockPairs(t), false); err != nil {
					t.Fatal(err)
				}
				read := observe()
				checkReceiptVersion(t, dsn, read, 137, false)
				if after := opCatSnapshot(t, read); after.clockOID != 0 || after.trackerOID != 0 || after.legacy != rows {
					t.Fatal("quoted owner reversal left clock objects or changed earlier rows or xmin")
				}

				if err := op137Step(dsn, clockPairs(t), true); err != nil {
					t.Fatal(err)
				}
				checkReceiptVersion(t, dsn, owner, 138, false)
				repositoryExec(t, owner, clockRemoveBarrier)
				verify := func() *pgx.Conn {
					if len(clockSet(t, owner)) != 0 || repositoryValue[bool](t, owner,
						"SELECT EXISTS(SELECT"+clockConstraints+"conname='run_terminal_clocks_inert')") {
						t.Fatal("expected empty clock table without the barrier")
					}
					return observe()
				}
				before := opCatSnapshot(t, verify())
				err := op137Step(dsn, clockPairs(t), false)
				migrationRefusal{code: "P0001", reason: clockInvalidBarrier}.check(t, dsn, verify, before, 137, err)
			})
		})
	}
}

func clockDownVisibility(t *testing.T) {
	for _, name := range []string{"empty", "hidden"} {
		t.Run(name, func(t *testing.T) {
			opPrivRoles(t, func(ctx context.Context, f *pg16Roles, observe func() *pgx.Conn) {
				owner, dsn := clockRestrictedCreator(t, ctx, f, "creator")
				want := map[uuid.UUID]clockStamp{}
				if name == "hidden" {
					id := uuid.New()
					repositoryExec(t, f.admin, clockInsertRun, id, "failed")
					repositoryExec(t, owner, clockRemoveBarrier)
					want[id] = clockSeedHidden(t, owner, id)
				}
				verify := func() *pgx.Conn {
					read := f.connect(t, ctx, owner.Config())
					clockFilteredZero(t, read)
					opPrivOwnerOnly(t, read, clockTable)
					clockAccess(t, read, owner.Config().User, true, false)
					if got := clockInspectHidden(t, read); !maps.Equal(got, want) {
						t.Errorf("complete clock set %v, want %v", got, want)
					}
					return observe()
				}
				before := opCatSnapshot(t, verify())
				err := op137Step(dsn, clockPairs(t), false)
				migrationRefusal{code: pgInsufficientPrivilege, reason: clockFiltered,
					statement: "EXISTS (SELECT FROM public.run_terminal_clocks)"}.check(t, dsn, verify, before, 137, err)
			})
		})
	}
}

// The zero subobject of a table is distinct from either checked column.
// Keep the entire edge, not just its name, for comparison after each retry.
func TestRunTerminalClockDependencies(t *testing.T) {
	t.Parallel()
	const edge = `SELECT to_jsonb(d)::text FROM pg_depend d
		WHERE d.refclassid='pg_class'::regclass AND d.refobjid='public.run_terminal_clocks'::regclass AND d.objsubid=0 AND `
	const auto = edge + "d.deptype='a' AND "
	const identity = clockAlter + "ADD COLUMN extra bigint GENERATED ALWAYS AS IDENTITY"
	const internal = edge + `d.deptype='i' AND d.refobjsubid=3 AND d.classid='pg_class'::regclass
			AND d.objid='public.run_terminal_clocks_extra_seq'::regclass`
	for _, tc := range []struct{ name, setup, witness, reason string }{
		{"index", "CREATE INDEX extra ON " + clockTable + " (terminal_since)",
			auto + "d.refobjsubid=2 AND d.classid='pg_class'::regclass AND d.objid='public.extra'::regclass", clockDependency},
		{"constraint", clockAlter + "ADD CONSTRAINT extra CHECK (run_id IS NOT NULL)",
			auto + `d.refobjsubid=1 AND d.classid='pg_constraint'::regclass AND
			d.objid=(SELECT oid FROM pg_constraint WHERE conrelid=d.refobjid AND conname='extra')`, clockDependency},
		{"owned", "CREATE SEQUENCE public.extra OWNED BY " + clockTable + ".terminal_since",
			auto + "d.refobjsubid=2 AND d.classid='pg_class'::regclass AND d.objid='public.extra'::regclass", clockDependency},
		// Column shape must fire first. With just column 3 admitted, its
		// identity sequence must still be caught by the internal edge.
		{"identity", identity, internal, clockColumns},
		{"trigger", `CREATE FUNCTION public.extra() RETURNS trigger LANGUAGE plpgsql AS 'BEGIN RETURN NEW; END';
			CREATE TRIGGER extra AFTER INSERT ON ` + clockTable + " FOR EACH ROW EXECUTE FUNCTION public.extra()",
			auto + `d.refobjsubid=0 AND d.classid='pg_trigger'::regclass AND
			d.objid=(SELECT oid FROM pg_trigger WHERE tgrelid=d.refobjid AND tgname='extra' AND tgfoid='public.extra()'::regprocedure)`, clockDependency},
		{"view", "CREATE VIEW public.clock_view AS SELECT run_id FROM " + clockTable,
			edge + `d.deptype='n' AND d.refobjsubid=1 AND d.classid='pg_rewrite'::regclass AND
			d.objid=(SELECT oid FROM pg_rewrite WHERE ev_class='public.clock_view'::regclass AND rulename='_RETURN')`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want := migrationRefusal{code: "P0001", reason: tc.reason}
			if tc.name == "view" {
				want = migrationRefusal{"2BP01", "cannot drop table public.run_terminal_clocks because other objects depend on it",
					"DROP TABLE " + clockTable + " RESTRICT", "view public.clock_view depends on table " + clockTable}
			}
			clockDependent(t, tc.setup, tc.witness, want)
		})
	}
	t.Run("internal", func(t *testing.T) {
		timer := pg16StartTiming(t)
		defer timer.done()
		db := clockClone(t, timer)
		populateProgressHistory(t, db)
		repositoryExec(t, db.writer, identity)
		// Exempt only this extra identity column from the earlier shape check.
		pairs := migrationVariant(t, clockPairs(t), clockDown, "attnum > 0",
			`attnum > 0 AND NOT (attnum=3 AND attname='extra' AND atttypid='pg_catalog.int8'::regtype AND attidentity='a')`)
		before := opCatSnapshot(t, db.reader)
		witness := repositoryValue[string](t, db.reader, internal)
		verify := func() *pgx.Conn {
			read := clockRead(t, db.url)
			if repositoryValue[string](t, read, internal) != witness {
				t.Error("identity dependency changed")
			}
			return read
		}
		err := op137Step(db.url, pairs, false)
		migrationRefusal{code: "P0001", reason: clockDependency}.check(t, db.url, verify, before, 137, err)
	})
	for _, tc := range []struct{ name, table, enabled string }{
		{"runs", "public.runs", "O"}, {"disabled-runs", "public.runs", "D"},
		{"other", "other.source", "O"}, {"disabled-other", "other.source", "D"},
		{"clock", clockTable, "O"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setup := "CREATE SCHEMA other; CREATE TABLE other.source (id uuid); " +
				"CREATE TRIGGER using_clock AFTER UPDATE ON " + tc.table + " FOR EACH ROW EXECUTE FUNCTION " + clockRoutine
			if tc.enabled == "D" {
				setup += "; ALTER TABLE " + tc.table + " DISABLE TRIGGER using_clock"
			}
			witness := fmt.Sprintf(`SELECT jsonb_build_array(t.oid,t.tgrelid,t.tgfoid,t.tgenabled,d)::text
				FROM pg_trigger t JOIN pg_depend d ON d.classid='pg_trigger'::regclass AND d.objid=t.oid AND d.objsubid=0
				AND d.refclassid='pg_proc'::regclass AND d.refobjid=t.tgfoid AND d.refobjsubid=0 AND d.deptype='n'
				WHERE t.tgname='using_clock' AND t.tgrelid='%s'::regclass AND t.tgenabled='%s'
				AND t.tgfoid='public.fishhawk_track_run_terminal_clock()'::regprocedure AND NOT t.tgisinternal`, tc.table, tc.enabled)
			want := migrationRefusal{"2BP01", "cannot drop function " + clockRoutine + " because other objects depend on it",
				"DROP FUNCTION " + clockRoutine + " RESTRICT", "trigger using_clock on table " + tc.table + " depends on function " + clockRoutine}
			if tc.table == clockTable {
				want = migrationRefusal{code: "P0001", reason: clockDependency}
			}
			clockDependent(t, setup, witness, want)
		})
	}
}

func clockDependent(t *testing.T, setup, witness string, want migrationRefusal) {
	t.Helper()
	timer := pg16StartTiming(t)
	defer timer.done()
	db := clockClone(t, timer)
	populateProgressHistory(t, db)
	repositoryExec(t, db.writer, setup)
	clockBoundary().refuse(t, db, "", want, func(read *pgx.Conn) string {
		return repositoryValue[string](t, read, witness)
	})
}
