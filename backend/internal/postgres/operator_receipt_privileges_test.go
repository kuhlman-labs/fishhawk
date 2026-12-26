package postgres_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/golang-migrate/migrate/v4/database"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/kuhlman-labs/fishhawk/backend/internal/postgres"
	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
)

func opPrivRoles(t *testing.T, run func(context.Context, *pg16Roles, func() *pgx.Conn)) {
	t.Helper()
	err := pg16WithRoles(t, func(_ context.Context, f *pg16Roles) error {
		ctx, cancel := context.WithTimeout(t.Context(), timescale.D(time.Minute))
		defer cancel()
		run(ctx, f, func() *pgx.Conn { return f.connect(t, ctx, f.admin.Config()) })
		return ctx.Err()
	})
	if err != nil {
		t.Fatal(err)
	}
}

func opPrivLogin(t *testing.T, ctx context.Context, f *pg16Roles, kind string) *pgx.Conn {
	t.Helper()
	cfg, err := f.newLogin(ctx, kind)
	if err != nil {
		t.Fatalf("create %s login: %s", kind, pg16ErrorCode(err))
	}
	db := f.connect(t, ctx, cfg)
	flags := pg16ReadFlags(t, ctx, db)
	t.Logf("%s flags=%+v", kind, flags)
	if flags != (pg16Flags{login: true}) {
		t.Fatalf("%s login flags=%+v", kind, flags)
	}
	return db
}

func opPrivRewind(t *testing.T, f *pg16Roles) string {
	t.Helper()
	dsn := f.admin.Config().ConnString()
	downThrough(t, dsn, "0137")
	checkReceiptVersion(t, dsn, f.observer, 136, false)
	return dsn
}

// Even an unexpected successful write must never escape the probe.
func opPrivDenied(t *testing.T, db *pgx.Conn, reason, sql string, args ...any) {
	t.Helper()
	repositoryExec(t, db, "BEGIN")
	defer op137Rollback(t, db, "ROLLBACK")
	tag, err := db.Exec(t.Context(), sql, args...)
	var pg *pgconn.PgError
	verb, _, _ := strings.Cut(sql, " ")
	if !errors.As(err, &pg) || pg.Code != pgInsufficientPrivilege || pg.Message != reason {
		t.Errorf("%s: want 42501 %q, got %v tag=%s", verb, reason, err, tag)
		return
	}
	t.Logf("%s: %s %s", verb, pg.Code, pg.Message)
}

func opPrivCreator(t *testing.T, ctx context.Context, f *pg16Roles) *pgx.Conn {
	t.Helper()
	return opPrivCreateFor(t, ctx, f, "creator", op137Table, "", "public.accounts", "public.runs", "public.audit_entries")
}

// All object names are schema-qualified fixture constants. Grant only
// column REFERENCES on the parents used by this migration.
func opPrivCreateFor(t *testing.T, ctx context.Context, f *pg16Roles, kind, table, routine string, parentTables ...string) *pgx.Conn {
	t.Helper()
	creator := opPrivLogin(t, ctx, f, kind)
	role := pgx.Identifier{creator.Config().User}.Sanitize()
	parents := strings.Join(parentTables, ", ")
	// Run before the creator session closes and before pg16WithRoles drops
	// the login. The independent observer remains open through both phases.
	t.Cleanup(func() {
		// Drop the relation first in case a trigger depends on the routine.
		pg16Drop(t, creator, "DROP TABLE IF EXISTS "+table)
		if routine != "" {
			pg16Drop(t, creator, "DROP FUNCTION IF EXISTS "+routine)
		}
		if len(parentTables) > 0 {
			pg16Drop(t, f.admin, "REVOKE REFERENCES(id) ON "+parents+" FROM "+role)
		}
		pg16Drop(t, f.admin, "REVOKE SELECT, TRUNCATE, INSERT ON public.schema_migrations FROM "+role)
		pg16Drop(t, f.admin, "REVOKE USAGE, CREATE ON SCHEMA public FROM "+role)
		ctx, cancel := pg16Context()
		defer cancel()
		var clean bool
		err := f.observer.QueryRow(ctx, `SELECT to_regclass($2) IS NULL AND to_regprocedure(NULLIF($3::text,'')) IS NULL
			AND NOT EXISTS (SELECT FROM pg_shdepend WHERE refclassid='pg_authid'::regclass
				AND refobjid=$1::regrole AND dbid=(SELECT oid FROM pg_database WHERE datname=current_database()))`, role, table, routine).Scan(&clean)
		if err != nil || !clean {
			t.Errorf("creator objects or grants survived cleanup: clean=%t err=%v", clean, err)
		}
	})
	repositoryExec(t, f.admin, "GRANT USAGE, CREATE ON SCHEMA public TO "+role)
	repositoryExec(t, f.admin, "GRANT SELECT, TRUNCATE, INSERT ON public.schema_migrations TO "+role)
	if len(parentTables) > 0 {
		repositoryExec(t, f.admin, "GRANT REFERENCES(id) ON "+parents+" TO "+role)
	}
	if !repositoryValue[bool](t, creator, `SELECT NOT pg_has_role(relowner,'MEMBER')
		AND has_schema_privilege('public','USAGE') AND has_schema_privilege('public','CREATE')
		AND has_table_privilege(oid,'SELECT') AND has_table_privilege(oid,'TRUNCATE') AND has_table_privilege(oid,'INSERT')
		AND (SELECT count(*)=0 OR bool_and(has_column_privilege(p,'id','REFERENCES') AND NOT has_table_privilege(p,'REFERENCES'))
			FROM unnest($1::text[]) p)
		FROM pg_class WHERE oid='public.schema_migrations'::regclass`, parentTables) {
		t.Fatal("expected separate journal owner and restricted creator with REFERENCES(id) on each FK parent")
	}
	return creator
}

func opPrivOwnerOnly(t *testing.T, db *pgx.Conn, table string) {
	t.Helper()
	if !repositoryValue[bool](t, db, `SELECT pg_get_userbyid(relowner)=current_user
		AND coalesce(relacl,acldefault('r',relowner))=acldefault('r',relowner)
		AND NOT EXISTS (SELECT FROM pg_attribute WHERE attrelid=c.oid AND attacl IS NOT NULL)
		AND NOT EXISTS (SELECT FROM pg_policy WHERE polrelid=c.oid)
		FROM pg_class c WHERE oid=$1::regclass`, table) {
		t.Fatal("expected creator ownership, default owner-only ACL, no column grants or policies")
	}
}

// BYPASSRLS does not imply SELECT. Use the same explicit grant on both
// profiles, outside the migration and the durable ACL/retry observations.
func opPrivCount(t *testing.T, owner, read *pgx.Conn) {
	t.Helper()
	opPrivOwnerOnly(t, owner, op137Table)
	role := pgx.Identifier{read.Config().User}.Sanitize()
	defer opPrivOwnerOnly(t, owner, op137Table)
	defer pg16Drop(t, owner, "REVOKE SELECT ON "+op137Table+" FROM "+role)
	repositoryExec(t, owner, "GRANT SELECT ON "+op137Table+" TO "+role)
	if !repositoryValue[bool](t, read, `SELECT NOT row_security_active(c.oid) AND EXISTS (
		SELECT FROM aclexplode(c.relacl) a WHERE a.grantor=c.relowner AND a.grantee=current_user::regrole
		AND a.privilege_type='SELECT') FROM pg_class c WHERE oid='public.operator_action_receipts'::regclass`) {
		t.Fatal("observer lacks explicit SELECT and complete visibility")
	}
	op137CheckInert(t, read)
}

// P11: without row_security=off a hidden receipt reaches the missing-barrier
// refusal. With that fallback held open the final sentinel witnesses DROP.
// Quote the shared typed row on the server for the driver's single message.
func opPrivHidden(t *testing.T, owner *pgx.Conn, row op137Row) fstest.MapFS {
	t.Helper()
	value := repositoryValue[string](t, owner, "SELECT quote_literal(ROW"+op137Values+"::"+op137Table+"::text)", row)
	setup := op137RemoveBarrier + `;
		ALTER TABLE public.operator_action_receipts NO FORCE ROW LEVEL SECURITY;
		INSERT INTO public.operator_action_receipts SELECT (` + value + `::public.operator_action_receipts).*;
		DO $seed$ BEGIN
			IF row_security_active('public.operator_action_receipts')
				OR (SELECT count(*) FROM public.operator_action_receipts) <> 1
				OR NOT EXISTS (SELECT FROM public.operator_action_receipts r
					WHERE r IS NOT DISTINCT FROM ` + value + `::public.operator_action_receipts) THEN
				RAISE EXCEPTION 'expected one visible decision';
			END IF;
		END $seed$;
		ALTER TABLE public.operator_action_receipts FORCE ROW LEVEL SECURITY;
		DO $filtered$ BEGIN
			IF current_setting('row_security') <> 'on' OR NOT row_security_active('public.operator_action_receipts')
				OR EXISTS (SELECT FROM pg_policy WHERE polrelid='public.operator_action_receipts'::regclass)
				OR EXISTS (SELECT FROM public.operator_action_receipts) THEN
				RAISE EXCEPTION 'expected forced RLS to hide the decision';
			END IF;
		END $filtered$;
	`
	const abort = `
		DO $abort$ BEGIN
			IF to_regclass('public.operator_action_receipts') IS NULL THEN
				RAISE EXCEPTION 'hidden receipt dropped before rollback';
			END IF;
			RAISE EXCEPTION 'hidden receipt survived unexpected down';
		END $abort$;`
	body := string(op137Pairs(t)[op137Down].Data)
	return op137Variant(t, op137Down, body, setup+body+abort)
}

// Check the actual local settings in a successful message and restoration
// on this same restricted connection after both success and error.
func opPrivSettings(t *testing.T, owner *pgx.Conn) {
	t.Helper()
	prefix, _, ok := strings.Cut(string(op137Pairs(t)[op137Down].Data), "DO $$")
	if !ok {
		t.Fatal("missing down body")
	}
	const settings = `SELECT jsonb_build_array(current_setting('search_path'),current_setting('lock_timeout'),
		current_setting('statement_timeout'),current_setting('row_security'))::text`
	before := repositoryValue[string](t, owner, settings)
	for _, fault := range []string{"", "SELECT 1/0;"} {
		_, err := owner.Exec(t.Context(), prefix+`DO $$ BEGIN
			IF current_setting('row_security') <> 'off' THEN RAISE EXCEPTION 'expected row_security off'; END IF;
		END $$;`+fault)
		var pg *pgconn.PgError
		if fault == "" && err != nil || fault != "" && (!errors.As(err, &pg) || pg.Code != "22012" || pg.Message != "division by zero") {
			t.Errorf("down settings probe: %v", err)
		}
		if got := repositoryValue[string](t, owner, settings); got != before {
			t.Errorf("creator settings changed from %s to %s", before, got)
		}
	}
}

// P8/P9: omitting ENABLE or FORCE lets the owner reach the false CHECK
// (23514). P10: omitting row_security=off lets the empty down commit.
func TestOperatorReceiptVisibility(t *testing.T) {
	for _, name := range []string{"empty", "hidden"} {
		t.Run(name, func(t *testing.T) {
			opPrivRoles(t, func(ctx context.Context, f *pg16Roles, observe func() *pgx.Conn) {
				adminURL := opPrivRewind(t, f)
				row := op137Valid(t, f.admin)
				creator := opPrivCreator(t, ctx, f)
				dsn := progressCreatorURL(t, creator.Config())
				if err := op137Step(dsn, op137Pairs(t), true); err != nil {
					t.Fatalf("restricted creator up: %s journal=%s", pg16ErrorCode(err), receiptJournal(t, observe()))
				}
				owner := f.connect(t, ctx, creator.Config())
				checkReceiptVersion(t, adminURL, owner, 137, false)
				opPrivOwnerOnly(t, owner, op137Table)
				if !repositoryValue[bool](t, owner, `SELECT current_setting('row_security')='on'
					AND row_security_active('public.operator_action_receipts')`) {
					t.Error("owner lacks active row security")
				}
				if repositoryValue[int](t, owner, "SELECT count(*) FROM "+op137Table) != 0 {
					t.Error("expected filtered zero")
				}
				opPrivDenied(t, owner, `new row violates row-level security policy for table "operator_action_receipts"`, op137Insert, row)
				opPrivCount(t, owner, observe())
				opPrivSettings(t, owner)
				before := opCatSnapshot(t, observe())
				var err error
				if name == "hidden" {
					err = op137Step(dsn, opPrivHidden(t, owner, row), false)
				} else {
					err = postgres.MigrateDown(dsn)
				}
				const reason = `query would be affected by row-level security policy for table "operator_action_receipts"`
				opCatFailure(t, dsn, observe, before, 136, err, pgInsufficientPrivilege, reason)
				var body database.Error
				var pg *pgconn.PgError
				if !errors.As(err, &body) || !errors.As(body.OrigErr, &pg) || !strings.Contains(pg.Where, "EXISTS (SELECT FROM public.operator_action_receipts)") {
					t.Error("expected visibility failure at the down completeness query")
				}
				before.journal = receiptJournalIdentity(t, f.observer)
				opPrivCount(t, f.connect(t, ctx, creator.Config()), observe())
				if opCatSnapshot(t, observe()) != before {
					t.Error("observer grant or down left changed state")
				}
			})
		})
	}
}

// P1: skipping the comparison installs each extra grant. P2: accepting
// an owner subset installs without TRUNCATE. P7: losing DETAIL keeps the
// SQLSTATE and rollback but omits the recovery instruction.
func TestOperatorReceiptDefaultACL(t *testing.T) {
	for _, name := range []string{"public-global", "public-schema", "named-global", "named-schema", "owner-loss"} {
		t.Run(name, func(t *testing.T) {
			opPrivRoles(t, func(_ context.Context, f *pg16Roles, observe func() *pgx.Conn) {
				dsn := opPrivRewind(t, f)
				op137Valid(t, f.admin)
				alter := "ALTER DEFAULT PRIVILEGES "
				if strings.HasSuffix(name, "-schema") {
					alter += "IN SCHEMA public "
				}
				grantee := "PUBLIC"
				var granteeID uint32
				if strings.HasPrefix(name, "named-") {
					grantee = pgx.Identifier{f.writer.Config().User}.Sanitize()
					granteeID = repositoryValue[uint32](t, f.writer, "SELECT current_user::regrole::oid")
				}
				change, undo := "GRANT SELECT ON TABLES TO "+grantee, "REVOKE SELECT ON TABLES FROM "+grantee
				if name == "owner-loss" {
					change, undo = "REVOKE TRUNCATE ON TABLES FROM CURRENT_USER", "GRANT TRUNCATE ON TABLES TO CURRENT_USER"
				}
				const defaults = "SELECT coalesce(jsonb_agg(d ORDER BY oid)::text,'[]') FROM pg_default_acl d"
				original := repositoryValue[string](t, f.observer, defaults)
				t.Cleanup(func() {
					// Even an unexpected success can bind the named grantee.
					pg16Drop(t, f.admin, "DROP TABLE IF EXISTS public.operator_action_receipts, public.acl_witness")
					pg16Drop(t, f.admin, alter+undo)
					ctx, cancel := pg16Context()
					defer cancel()
					var clean bool
					err := f.observer.QueryRow(ctx, `SELECT to_regclass('public.operator_action_receipts') IS NULL
						AND to_regclass('public.acl_witness') IS NULL AND (`+defaults+`)=$1`, original).Scan(&clean)
					if err != nil || !clean {
						t.Errorf("ACL cleanup: clean=%t err=%v", clean, err)
					}
				})
				repositoryExec(t, f.admin, alter+change)
				repositoryExec(t, f.admin, "CREATE TABLE public.acl_witness (id integer)")
				if !repositoryValue[bool](t, f.observer, `SELECT bool_and(c.relowner=current_user::regrole
					AND a.grantor=c.relowner AND NOT a.is_grantable)
					AND CASE WHEN $1 THEN count(*)=6 AND bool_and(a.grantee=c.relowner AND privilege_type<>'TRUNCATE')
						ELSE count(*) FILTER (WHERE a.grantee=c.relowner)=7 AND count(*)=8
							AND count(*) FILTER (WHERE a.grantee=$2 AND privilege_type='SELECT')=1 END
					FROM pg_class c, aclexplode(coalesce(c.relacl,acldefault('r',c.relowner))) a
					WHERE c.oid='public.acl_witness'::regclass`, name == "owner-loss", granteeID) {
					t.Fatal("same-creator table did not inherit the intended ACL")
				}
				before := opCatSnapshot(t, f.observer)
				if before.oid != 0 || before.defaults == original {
					t.Fatal("expected clean 136 with altered defaults and no receipt")
				}
				err := op137Step(dsn, op137Pairs(t), true)
				const reason = "0137 up: operator_action_receipts requires the default owner-only ACL"
				opCatFailure(t, dsn, observe, before, 137, err, "P0001", reason)
				var body database.Error
				var pg *pgconn.PgError
				if !errors.As(err, &body) || !errors.As(body.OrigErr, &pg) || pg.Message != reason ||
					pg.Detail != "Stop and check the actual schema and migration journal separately." {
					t.Error("expected exact 0137 owner-only ACL reason and recovery DETAIL")
				}
			})
		})
	}
}

// Effective rights include inheritance. Count PUBLIC independently (grantee
// zero) and policies even when RLS or a missing grant masks their effects.
func opPrivInventory(t *testing.T, db *pgx.Conn, table, login string, want progressRights, wantPolicies int) {
	t.Helper()
	var got progressRights
	var policies int
	err := db.QueryRow(t.Context(), `SELECT
		(SELECT coalesce(string_agg(p,',' ORDER BY p),'')
		 FROM unnest(ARRAY['SELECT','INSERT','UPDATE','DELETE','TRUNCATE','REFERENCES','TRIGGER']) p
		 WHERE has_table_privilege($1::name,c.oid,p)),
		(SELECT coalesce(string_agg(p,',' ORDER BY p),'')
		 FROM unnest(ARRAY['SELECT','INSERT','UPDATE','REFERENCES']) p
		 WHERE has_any_column_privilege($1::name,c.oid,p)),
		(SELECT coalesce(string_agg(privilege_type,',' ORDER BY privilege_type),'') FROM (
			SELECT grantee,privilege_type FROM aclexplode(coalesce(c.relacl,acldefault('r',c.relowner)))
			UNION ALL
			SELECT x.grantee,x.privilege_type FROM pg_attribute a, aclexplode(a.attacl) x WHERE a.attrelid=c.oid
		) grants WHERE grantee=0),
		(SELECT count(*) FROM pg_policy WHERE polrelid=c.oid)
		FROM pg_class c WHERE c.oid=$2::regclass`, login, table).
		Scan(&got.table, &got.column, &got.public, &policies)
	if err != nil {
		t.Fatal(err)
	}
	if got != want || policies != wantPolicies {
		t.Errorf("detected rights=%+v policies=%d, want %+v policies=%d", got, policies, want, wantPolicies)
	}
}

// P3–P6: each planted change is visible to the inventory in the granting
// transaction, even when an unrelated session would still see a denial.
// The caller rolls back that transaction or the individual savepoint.
func opPrivPlant(t *testing.T, admin *pgx.Conn, table, column, login, name string) {
	t.Helper()
	role := pgx.Identifier{login}.Sanitize()
	var want progressRights
	var policies int
	var stmt, witness string
	switch name {
	case "table":
		stmt = "GRANT SELECT ON " + table + " TO " + role
		witness = "SELECT FROM aclexplode(c.relacl) WHERE grantee=$1::regrole AND privilege_type='SELECT'"
		want.table, want.column = "SELECT", "SELECT"
	case "column":
		stmt = "GRANT UPDATE(" + column + ") ON " + table + " TO " + role
		witness = `SELECT FROM pg_attribute a, aclexplode(a.attacl) x WHERE a.attrelid=c.oid
			AND a.attname='` + column + `' AND x.grantee=$1::regrole AND x.privilege_type='UPDATE'`
		want.column = "UPDATE"
	case "public":
		stmt = "GRANT SELECT ON " + table + " TO PUBLIC"
		witness = "SELECT FROM aclexplode(c.relacl) WHERE grantee=0 AND privilege_type='SELECT'"
		want.table, want.column, want.public = "SELECT", "SELECT", "SELECT"
	case "policy":
		stmt = "CREATE POLICY readable ON " + table + " FOR SELECT USING (true)"
		witness = `SELECT FROM pg_policy WHERE polrelid=c.oid AND polname='readable'
			AND polpermissive AND pg_get_expr(polqual,polrelid)='true'`
		policies = 1
	}
	opPrivInventory(t, admin, table, login, progressRights{}, 0)
	repositoryExec(t, admin, stmt)
	if !repositoryValue[bool](t, admin, `SELECT relrowsecurity AND relforcerowsecurity AND relowner<>$1::regrole
		AND EXISTS (`+witness+`) FROM pg_class c WHERE c.oid=$2::regclass`, role, table) {
		t.Fatalf("missing %s witness under forced RLS", name)
	}
	opPrivInventory(t, admin, table, login, want, policies)
}

func TestOperatorReceiptPrivileges(t *testing.T) {
	for _, name := range []string{"app", "reader", "maintenance"} {
		t.Run(name, func(t *testing.T) {
			opPrivRoles(t, func(ctx context.Context, f *pg16Roles, observe func() *pgx.Conn) {
				dsn := f.admin.Config().ConnString()
				downThrough(t, dsn, "0138")
				checkReceiptVersion(t, dsn, f.observer, 137, false)
				row := op137Valid(t, f.admin)
				before := opCatSnapshot(t, f.observer)
				probe := opPrivLogin(t, ctx, f, name)
				login := probe.Config().User
				if !repositoryValue[bool](t, probe, `SELECT has_schema_privilege('public','USAGE')
					AND NOT pg_has_role(relowner,'SET') AND NOT pg_has_role(relowner,'USAGE')
					AND NOT pg_has_role(relowner,'MEMBER') FROM pg_class WHERE oid='public.operator_action_receipts'::regclass`) {
					t.Fatal("expected public USAGE and no path to owner")
				}
				opPrivInventory(t, probe, op137Table, login, progressRights{}, 0)
				opPrivOwnerOnly(t, f.admin, op137Table)
				const reason = "permission denied for table operator_action_receipts"
				opPrivDenied(t, probe, reason, "SELECT * FROM "+op137Table)
				opPrivDenied(t, probe, reason, op137Insert, row)
				opPrivDenied(t, probe, reason, "UPDATE "+op137Table+" SET actor_subject='probe'")
				opPrivDenied(t, probe, reason, "DELETE FROM "+op137Table)
				opPrivDenied(t, probe, reason, "TRUNCATE "+op137Table)
				if name == "app" {
					for _, kind := range []string{"table", "column", "public", "policy"} {
						t.Run(kind, func(t *testing.T) {
							repositoryExec(t, f.admin, "BEGIN")
							defer op137Rollback(t, f.admin, "ROLLBACK")
							opPrivPlant(t, f.admin, op137Table, "id", login, kind)
						})
					}
				}
				read := observe()
				opPrivInventory(t, read, op137Table, login, progressRights{}, 0)
				op137CheckInert(t, read)
				if opCatSnapshot(t, read) != before {
					t.Error("privilege probes changed durable schema, grants, journal, cursor or data")
				}
			})
		})
	}
}
