package postgres_test

import (
	"context"
	"errors"
	"maps"
	"strings"
	"testing"

	"github.com/golang-migrate/migrate/v4/database"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

const (
	clockTableDenied = "permission denied for table run_terminal_clocks"
	clockExecDenied  = "permission denied for function fishhawk_track_run_terminal_clock"
	clockFiltered    = `query would be affected by row-level security policy for table "run_terminal_clocks"`
)

// Start at the real 137 prefix. The restricted login creates both
// objects through the driver. Leave the barrier in place for
// callers testing denial or down, and register cleanup before migration.
func clockRestrictedCreator(t *testing.T, ctx context.Context, f *pg16Roles, kind string) (*pgx.Conn, string) {
	t.Helper()
	adminURL := f.admin.Config().ConnString()
	downThrough(t, adminURL, "0138")
	checkReceiptVersion(t, adminURL, f.observer, 137, false)
	creator := opPrivCreateFor(t, ctx, f, kind, clockTable, clockRoutine, "public.runs")
	dsn := progressCreatorURL(t, creator.Config())
	if err := op137Step(dsn, clockPairs(t), true); err != nil {
		t.Fatalf("restricted creator up: %s journal=%s", pg16ErrorCode(err), receiptJournal(t, f.observer))
	}
	checkReceiptVersion(t, adminURL, creator, 138, false)
	opPrivOwnerOnly(t, creator, clockTable)
	if !repositoryValue[bool](t, creator, `SELECT pg_get_userbyid(proowner)=current_user AND
		coalesce(proacl,acldefault('f',proowner))=ARRAY[makeaclitem(proowner,proowner,'EXECUTE',false)]
		FROM pg_proc WHERE oid=$1::regprocedure`, clockRoutine) {
		t.Fatal("expected creator ownership and exclusive EXECUTE")
	}
	return creator, dsn
}

func clockAccess(t *testing.T, db *pgx.Conn, login string, execute, public bool) {
	t.Helper()
	var effective, granted bool
	err := db.QueryRow(t.Context(), `SELECT has_function_privilege($1::name,p.oid,'EXECUTE'),
		EXISTS (SELECT FROM aclexplode(coalesce(proacl,acldefault('f',proowner)))
			WHERE grantee=0 AND privilege_type='EXECUTE')
		FROM pg_proc p WHERE oid=$2::regprocedure`, login, clockRoutine).Scan(&effective, &granted)
	if err != nil || effective != execute || granted != public {
		t.Errorf("EXECUTE effective=%t PUBLIC=%t, want %t/%t: %v", effective, granted, execute, public, err)
	}
}

func clockPrivate(t *testing.T, db *pgx.Conn) {
	t.Helper()
	if !repositoryValue[bool](t, db, `SELECT has_schema_privilege('public','USAGE')
		AND NOT pg_has_role(relowner,'SET') AND NOT pg_has_role(relowner,'USAGE')
		AND NOT pg_has_role(relowner,'MEMBER') AND relowner=proowner
		FROM pg_class c, pg_proc p WHERE c.oid=$1::regclass AND p.oid=$2::regprocedure`, clockTable, clockRoutine) {
		t.Fatal("expected schema USAGE and no path to the clock or function owner")
	}
	login := db.Config().User
	opPrivInventory(t, db, clockTable, login, progressRights{}, 0)
	clockAccess(t, db, login, false, false)
	opPrivDenied(t, db, clockTableDenied, "SELECT * FROM "+clockTable)
	opPrivDenied(t, db, clockExecDenied, "SELECT "+clockRoutine)
}

func TestRunTerminalClockPrivileges(t *testing.T) {
	opPrivRoles(t, func(ctx context.Context, f *pg16Roles, observe func() *pgx.Conn) {
		downThrough(t, f.admin.Config().ConnString(), "0139")
		clockCheck(t, f.observer)
		id := uuid.New()
		repositoryExec(t, f.admin, clockInsertRun, id, "failed")
		before := opCatSnapshot(t, f.observer)
		for _, name := range []string{"app", "reader", "maintenance"} {
			t.Run(name, func(t *testing.T) {
				probe := opPrivLogin(t, ctx, f, name)
				clockPrivate(t, probe)
				opPrivDenied(t, probe, clockTableDenied, clockInsert, id)
				opPrivDenied(t, probe, clockTableDenied, "UPDATE "+clockTable+" SET terminal_since=now()")
				opPrivDenied(t, probe, clockTableDenied, "DELETE FROM "+clockTable)
				opPrivDenied(t, probe, clockTableDenied, "TRUNCATE "+clockTable)
				repositoryExec(t, probe, "CREATE TEMP TABLE probe (id uuid, state text)")
				opPrivDenied(t, probe, "permission denied for function public.fishhawk_track_run_terminal_clock",
					"CREATE TRIGGER probe_clock AFTER INSERT ON pg_temp.probe FOR EACH ROW EXECUTE FUNCTION "+clockRoutine)
				if name == "app" {
					clockPrivilegeDrift(t, f.admin, probe.Config().User)
				}
			})
		}
		if opCatSnapshot(t, observe()) != before {
			t.Fatal("denials or rolled-back grants changed the committed prefix")
		}
	})
}

func clockPrivilegeDrift(t *testing.T, admin *pgx.Conn, login string) {
	t.Helper()
	repositoryExec(t, admin, "BEGIN")
	defer op137Rollback(t, admin, "ROLLBACK")
	for _, name := range []string{"table", "column", "public", "policy", "execute", "execute-public"} {
		t.Run(name, func(t *testing.T) {
			op137Savepoint(t, admin, func() {
				if name != "execute" && name != "execute-public" {
					opPrivPlant(t, admin, clockTable, "terminal_since", login, name)
					return
				}
				to := pgx.Identifier{login}.Sanitize()
				public := name == "execute-public"
				if public {
					to = "PUBLIC"
				}
				clockAccess(t, admin, login, false, false)
				repositoryExec(t, admin, "GRANT EXECUTE ON FUNCTION "+clockRoutine+" TO "+to)
				clockAccess(t, admin, login, true, public)
			})
		})
	}
}

// The caller lifts the barrier before seeding. Restore FORCE in the same
// transaction, before any other session can see the clock.
func clockSeedHidden(t *testing.T, owner *pgx.Conn, id uuid.UUID) clockStamp {
	t.Helper()
	repositoryExec(t, owner, "BEGIN; ALTER TABLE "+clockTable+" NO FORCE ROW LEVEL SECURITY")
	defer clockRollbackOpen(t, owner)
	repositoryExec(t, owner, clockInsert, id)
	stamps := clockSet(t, owner)
	repositoryExec(t, owner, "ALTER TABLE "+clockTable+" FORCE ROW LEVEL SECURITY; COMMIT")
	if len(stamps) != 1 || stamps[id].xmin == "" {
		t.Fatal("expected one seeded clock")
	}
	clockFilteredZero(t, owner)
	return stamps[id]
}

func clockFilteredZero(t *testing.T, owner *pgx.Conn) {
	t.Helper()
	if !repositoryValue[bool](t, owner, `SELECT current_setting('row_security')='on'
		AND row_security_active('public.run_terminal_clocks')
		AND NOT EXISTS (SELECT FROM public.run_terminal_clocks)`) {
		t.Fatal("expected forced RLS and a filtered zero")
	}
}

// A new session as the owner can inspect hidden evidence on both profiles.
// Never commit the visibility change or grant the observer permanent access.
func clockInspectHidden(t *testing.T, owner *pgx.Conn) map[uuid.UUID]clockStamp {
	t.Helper()
	repositoryExec(t, owner, "BEGIN; SET LOCAL row_security=off; ALTER TABLE "+clockTable+" NO FORCE ROW LEVEL SECURITY")
	defer op137Rollback(t, owner, "ROLLBACK")
	return clockSet(t, owner)
}

func TestRunTerminalClockOwners(t *testing.T) {
	t.Run("barrier", func(t *testing.T) {
		opPrivRoles(t, func(ctx context.Context, f *pg16Roles, _ func() *pgx.Conn) {
			owner, _ := clockRestrictedCreator(t, ctx, f, "creator")
			id := uuid.New()
			repositoryExec(t, f.admin, clockInsertRun, id, "failed")
			opPrivDenied(t, owner, `new row violates row-level security policy for table "run_terminal_clocks"`, clockInsert, id)
			clockFilteredZero(t, owner)
			if !repositoryValue[bool](t, owner, `SELECT EXISTS(SELECT FROM pg_constraint WHERE conrelid=$1::regclass
				AND conname=$2 AND convalidated AND pg_get_expr(conbin,conrelid)='false')`, clockTable, clockBarrier) {
				t.Fatal("owner denial requires the shipped false check")
			}
			if len(clockInspectHidden(t, f.connect(t, ctx, owner.Config()))) != 0 {
				t.Fatal("owner denial left a durable clock")
			}
		})
	})
	for _, name := range []string{"visible", "restricted"} {
		t.Run(name, func(t *testing.T) {
			opPrivRoles(t, func(ctx context.Context, f *pg16Roles, _ func() *pgx.Conn) {
				owner := f.admin
				if name == "restricted" {
					owner, _ = clockRestrictedCreator(t, ctx, f, "creator")
				} else {
					downThrough(t, f.admin.Config().ConnString(), "0139")
					clockCheck(t, f.observer)
					if repositoryValue[bool](t, owner, "SELECT row_security_active($1::regclass)", clockTable) {
						t.Fatal("expected fully visible owner")
					}
				}
				clockWriter(t, ctx, f, owner)
			})
		})
	}
}

func clockWriter(t *testing.T, ctx context.Context, f *pg16Roles, owner *pgx.Conn) {
	t.Helper()
	writer := f.writer
	role := pgx.Identifier{writer.Config().User}.Sanitize()
	const rights = "SELECT(id), UPDATE(state) ON public.runs"
	t.Cleanup(func() {
		pg16Drop(t, f.admin, "DROP TRIGGER IF EXISTS track_terminal ON public.runs")
		pg16Drop(t, f.admin, "REVOKE "+rights+" FROM "+role)
	})
	repositoryExec(t, f.admin, "GRANT "+rights+" TO "+role)
	account, other, id, neighbor, terminal := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	repositoryExec(t, f.admin, "INSERT INTO public.accounts(id,account_key) VALUES ($1,'mine'),($2,'other')", account, other)
	repositoryExec(t, f.admin, `INSERT INTO public.runs(id,account_id,repo,workflow_id,workflow_sha,trigger_source,state)
		VALUES ($1,$2,'Owner/Repo','wf','sha','cli','pending'),($3,$4,'Owner/Repo','wf','sha','cli','failed'),
			($5,$2,'Owner/Repo','wf','sha','cli','succeeded')`, id, account, neighbor, other, terminal)
	repositoryExec(t, writer, "SELECT set_config('app.account_id',$1,false)", account.String())
	const settings = `SELECT jsonb_build_array(session_user,current_user,current_setting('app.account_id'),
		current_setting('row_security'),current_setting('search_path'))::text`
	initial := repositoryValue[string](t, writer, settings)
	caller := func() {
		t.Helper()
		if got := repositoryValue[string](t, writer, settings); got != initial {
			t.Fatalf("writer settings changed from %s to %s", initial, got)
		}
		clockPrivate(t, writer)
	}
	update := func(key uuid.UUID, state string, n int64) {
		t.Helper()
		tag, err := writer.Exec(ctx, clockUpdateRun, key, state)
		if err != nil || tag.RowsAffected() != n {
			t.Fatalf("writer update to %s: want %d rows, got %s %v", state, n, tag, err)
		}
	}
	caller()
	update(id, "running", 1)
	clockRunState(t, f.observer, id, "running")
	repositoryExec(t, owner, clockRemoveBarrier)
	if owner != f.admin {
		clockAttachRestricted(t, f.admin, owner)
		clockRestrictedWrites(t, ctx, f, owner, id, terminal, caller)
		return
	}
	repositoryExec(t, owner, clockAttach)
	repositoryExec(t, owner, clockInsert, neighbor)
	before := clockSnapshot(t, f.observer)
	update(neighbor, "running", 0)
	if clockSnapshot(t, f.observer) != before {
		t.Fatal("another account's run or clock changed")
	}
	survivors := clockSet(t, f.observer)
	lower := clockNow(t, f.observer)
	update(id, "failed", 1)
	clockRunState(t, f.observer, id, "failed")
	clockInterval(t, clockSet(t, f.observer)[id], lower, clockNow(t, f.observer))
	caller()
	update(id, "pending", 1)
	clockRunState(t, f.observer, id, "pending")
	if !maps.Equal(clockSet(t, f.observer), survivors) {
		t.Fatal("reopen did not clear exactly the writer's clock")
	}
	caller()
}

// Scope the extra TRIGGER privilege to attachment alone.
func clockAttachRestricted(t *testing.T, admin, owner *pgx.Conn) {
	t.Helper()
	grantee := pgx.Identifier{owner.Config().User}.Sanitize()
	defer pg16Drop(t, admin, "REVOKE TRIGGER ON public.runs FROM "+grantee)
	repositoryExec(t, admin, "GRANT TRIGGER ON public.runs TO "+grantee)
	repositoryExec(t, owner, clockAttach)
}

func clockRestrictedWrites(t *testing.T, ctx context.Context, f *pg16Roles, owner *pgx.Conn, id, terminal uuid.UUID, caller func()) {
	t.Helper()
	inspect := f.connect(t, ctx, owner.Config())
	// Seed the reopen case on a separate, already-terminal run in the
	// writer's account. A filtered DELETE would silently lose continuity.
	seed := clockSeedHidden(t, owner, terminal)
	for _, tc := range []struct {
		id         uuid.UUID
		state, dml string
	}{
		{id, "failed", "INSERT INTO public.run_terminal_clocks"},
		{terminal, "running", "DELETE FROM public.run_terminal_clocks"},
	} {
		before := opCatSnapshot(t, f.observer)
		tag, err := f.writer.Exec(ctx, clockUpdateRun, tc.id, tc.state)
		var pg *pgconn.PgError
		if !errors.As(err, &pg) || pg.Code != pgInsufficientPrivilege || pg.Message != clockFiltered || !strings.Contains(pg.Where, tc.dml) {
			t.Errorf("want 42501 at %s, got %v tag=%s", tc.dml, err, tag)
		}
		if opCatSnapshot(t, f.observer) != before {
			t.Error("failed clock DML changed committed run or schema")
		}
		clockFilteredZero(t, owner)
		stamps := clockInspectHidden(t, inspect)
		if len(stamps) != 1 || stamps[terminal] != seed {
			t.Errorf("hidden clock changed: %v, want %s %+v", stamps, terminal, seed)
		}
		caller()
	}
}

func TestRunTerminalClockDefaultACL(t *testing.T) {
	const tableACL = "0138 up: run_terminal_clocks requires owner-only table and column ACLs"
	const execACL = "0138 up: fishhawk_track_run_terminal_clock requires owner-only EXECUTE"
	for _, tc := range []struct{ name, reason string }{
		{"ordinary", ""}, {"private", ""},
		{"public-global", tableACL}, {"public-schema", tableACL},
		{"named-global", tableACL}, {"named-schema", tableACL}, {"truncate", tableACL},
		{"execute-global", execACL}, {"execute-schema", execACL}, {"owner-execute", execACL},
		{"column", tableACL},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opPrivRoles(t, func(_ context.Context, f *pg16Roles, observe func() *pgx.Conn) {
				dsn := f.admin.Config().ConnString()
				downThrough(t, dsn, "0138")
				checkReceiptVersion(t, dsn, f.observer, 137, false)
				clockDefaults(t, f, tc.name)
				pairs := clockPairs(t)
				if tc.name == "column" {
					// No column default exists. Plant just this grant after
					// creation and before the embedded catalog comparison.
					migrationVariant(t, pairs, clockUp, "DO $$", "GRANT SELECT(run_id) ON "+clockTable+" TO PUBLIC;\nDO $$")
				}
				before := opCatSnapshot(t, f.observer)
				err := op137Step(dsn, pairs, true)
				if tc.reason == "" {
					if err != nil {
						t.Fatalf("install with %s defaults: %v", tc.name, err)
					}
					read := observe()
					checkReceiptVersion(t, dsn, read, 138, false)
					if clockCheck(t, read).defaults != before.defaults {
						t.Error("installation changed creator defaults")
					}
					return
				}
				var body database.Error
				var pg *pgconn.PgError
				if !errors.As(err, &body) || !errors.As(body.OrigErr, &pg) || pg.Message != tc.reason || pg.Detail != opDownAdvice {
					t.Errorf("want exact %q and recovery detail, got %v", tc.reason, pg)
				}
				opCatFailure(t, dsn, observe, before, 138, err, "P0001", tc.reason)
			})
		})
	}
}

// Witness the effective defaults on sibling objects created by the actual
// migration login. Global revocations and schema additions compose differently.
func clockDefaults(t *testing.T, f *pg16Roles, name string) {
	t.Helper()
	clockDefaultsFor(t, f, name, clockTable, clockRoutine)
}

func clockDefaultsFor(t *testing.T, f *pg16Roles, name, table, routine string) {
	t.Helper()
	alter := "ALTER DEFAULT PRIVILEGES "
	if strings.HasSuffix(name, "-schema") {
		alter += "IN SCHEMA public "
	}
	role := pgx.Identifier{f.writer.Config().User}.Sanitize()
	change, undo := "", ""
	switch name {
	case "public-global", "public-schema":
		change, undo = "GRANT SELECT ON TABLES TO PUBLIC", "REVOKE SELECT ON TABLES FROM PUBLIC"
	case "named-global", "named-schema":
		change, undo = "GRANT SELECT ON TABLES TO "+role, "REVOKE SELECT ON TABLES FROM "+role
	case "truncate":
		change, undo = "REVOKE TRUNCATE ON TABLES FROM CURRENT_USER", "GRANT TRUNCATE ON TABLES TO CURRENT_USER"
	case "execute-global", "execute-schema":
		change, undo = "GRANT EXECUTE ON FUNCTIONS TO "+role, "REVOKE EXECUTE ON FUNCTIONS FROM "+role
	case "owner-execute":
		change, undo = "REVOKE EXECUTE ON FUNCTIONS FROM CURRENT_USER", "GRANT EXECUTE ON FUNCTIONS TO CURRENT_USER"
	case "private":
		change, undo = "REVOKE EXECUTE ON FUNCTIONS FROM PUBLIC", "GRANT EXECUTE ON FUNCTIONS TO PUBLIC"
	}
	const defaults = "SELECT coalesce(jsonb_agg(d ORDER BY oid)::text,'[]') FROM pg_default_acl d"
	original := repositoryValue[string](t, f.observer, defaults)
	t.Cleanup(func() {
		// A committed grant in an unexpectedly successful install can
		// otherwise keep the named probe login alive.
		pg16Drop(t, f.admin, "DROP TABLE IF EXISTS "+table+", public.acl_witness")
		pg16Drop(t, f.admin, "DROP FUNCTION IF EXISTS "+routine+", public.acl_witness()")
		if undo != "" {
			pg16Drop(t, f.admin, alter+undo)
		}
		ctx, cancel := pg16Context()
		defer cancel()
		var clean bool
		err := f.observer.QueryRow(ctx, `SELECT to_regclass('public.acl_witness') IS NULL
			AND to_regprocedure('public.acl_witness()') IS NULL AND to_regclass($1) IS NULL
			AND to_regprocedure($2) IS NULL AND (`+defaults+`)=$3`, table, routine, original).Scan(&clean)
		if err != nil || !clean {
			t.Errorf("creator defaults cleanup: clean=%t err=%v", clean, err)
		}
	})
	if change != "" {
		repositoryExec(t, f.admin, alter+change)
	}
	repositoryExec(t, f.admin, `CREATE TABLE public.acl_witness (id integer);
		CREATE FUNCTION public.acl_witness() RETURNS integer LANGUAGE sql AS 'SELECT 1'`)
	// Superuser access survives revocation. Inspect the actual owner entry.
	if !repositoryValue[bool](t, f.observer, `SELECT relowner=current_user::regrole
		AND EXISTS(SELECT FROM aclexplode(coalesce(relacl,acldefault('r',relowner)))
			WHERE grantee=relowner AND privilege_type='TRUNCATE')=$1
		AND EXISTS(SELECT FROM aclexplode(coalesce(relacl,acldefault('r',relowner)))
			WHERE grantee=0 AND privilege_type='SELECT')=$2
		AND EXISTS(SELECT FROM aclexplode(coalesce(relacl,acldefault('r',relowner)))
			WHERE grantee=$3::regrole AND privilege_type='SELECT')=$4
		FROM pg_class c WHERE oid='public.acl_witness'::regclass`,
		name != "truncate", strings.HasPrefix(name, "public-"), role, strings.HasPrefix(name, "named-")) {
		t.Fatal("sibling table did not inherit expected owner, PUBLIC and named grants")
	}
	if !repositoryValue[bool](t, f.observer, `SELECT proowner=current_user::regrole
		AND EXISTS(SELECT FROM aclexplode(coalesce(proacl,acldefault('f',proowner))) WHERE grantee=proowner)=$1
		AND EXISTS(SELECT FROM aclexplode(coalesce(proacl,acldefault('f',proowner))) WHERE grantee=0)=$2
		AND EXISTS(SELECT FROM aclexplode(coalesce(proacl,acldefault('f',proowner))) WHERE grantee=$3::regrole)=$4
		FROM pg_proc WHERE oid='public.acl_witness()'::regprocedure`,
		name != "owner-execute", name != "private", role, strings.HasPrefix(name, "execute-")) {
		t.Fatal("sibling routine did not inherit expected owner, PUBLIC and named EXECUTE")
	}
}
