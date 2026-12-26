package postgres_test

import (
	"context"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

func TestReceiptCutoverPrivileges(t *testing.T) {
	opPrivRoles(t, func(ctx context.Context, f *pg16Roles, observe func() *pgx.Conn) {
		downThrough(t, f.admin.Config().ConnString(), "0140")
		before := cutoverCheck(t, f.observer)
		for _, name := range []string{"app", "reader", "maintenance"} {
			t.Run(name, func(t *testing.T) {
				probe := opPrivLogin(t, ctx, f, name)
				login := probe.Config().User
				if !repositoryValue[bool](t, probe, `SELECT has_schema_privilege('public','USAGE')
					AND NOT pg_has_role(relowner,'SET') AND NOT pg_has_role(relowner,'USAGE')
					AND NOT pg_has_role(relowner,'MEMBER') AND relowner=proowner
					FROM pg_class c, pg_proc p WHERE c.oid=$1 AND p.oid=$2`, before.cutoverOID, before.guardOID) {
					t.Fatal("expected schema USAGE and no path to the observation or guard owner")
				}
				opPrivInventory(t, probe, cutoverTable, login, progressRights{}, 0)
				cutoverAccess(t, probe, login, false, false)
				const denied = "permission denied for table receipt_cutover_observation"
				opPrivDenied(t, probe, denied, "SELECT * FROM "+cutoverTable)
				opPrivDenied(t, probe, denied, cutoverInsert, cutoverValid(t, probe))
				opPrivDenied(t, probe, denied, "UPDATE "+cutoverTable+" SET database_service='probe'")
				opPrivDenied(t, probe, denied, "DELETE FROM "+cutoverTable)
				opPrivDenied(t, probe, denied, "TRUNCATE "+cutoverTable)
				opPrivDenied(t, probe, "permission denied for function fishhawk_reject_cutover_observation_change", "SELECT "+cutoverRoutine)
				repositoryExec(t, probe, "CREATE TEMP TABLE probe (id integer)")
				opPrivDenied(t, probe, "permission denied for function public.fishhawk_reject_cutover_observation_change",
					"CREATE TRIGGER probe_guard BEFORE DELETE ON pg_temp.probe FOR EACH STATEMENT EXECUTE FUNCTION "+cutoverRoutine)
				if name == "app" {
					cutoverPrivilegeDrift(t, f.admin, login)
				}
				if opCatSnapshot(t, observe()) != before {
					t.Error("denials or rolled-back grants changed the committed prefix")
				}
			})
		}
	})
}

func cutoverAccess(t *testing.T, db *pgx.Conn, login string, execute, public bool) {
	t.Helper()
	var effective, granted bool
	err := db.QueryRow(t.Context(), `SELECT has_function_privilege($1::name,p.oid,'EXECUTE'),
		EXISTS (SELECT FROM aclexplode(coalesce(proacl,acldefault('f',proowner)))
			WHERE grantee=0 AND privilege_type='EXECUTE')
		FROM pg_proc p WHERE oid=$2::regprocedure`, login, cutoverRoutine).Scan(&effective, &granted)
	if err != nil || effective != execute || granted != public {
		t.Errorf("guard EXECUTE effective=%t PUBLIC=%t, want %t/%t: %v", effective, granted, execute, public, err)
	}
}

// Measure the permissions in the granting transaction. A denied write
// alone cannot distinguish missing privileges from FORCE or the guard.
func cutoverPrivilegeDrift(t *testing.T, admin *pgx.Conn, login string) {
	t.Helper()
	repositoryExec(t, admin, "BEGIN")
	defer op137Rollback(t, admin, "ROLLBACK")
	for _, name := range []string{"table", "column", "public", "execute", "execute-public"} {
		t.Run(name, func(t *testing.T) {
			op137Savepoint(t, admin, func() {
				if name != "execute" && name != "execute-public" {
					opPrivPlant(t, admin, cutoverTable, "database_service", login, name)
					return
				}
				to := pgx.Identifier{login}.Sanitize()
				public := name == "execute-public"
				if public {
					to = "PUBLIC"
				}
				cutoverAccess(t, admin, login, false, false)
				repositoryExec(t, admin, "GRANT EXECUTE ON FUNCTION "+cutoverRoutine+" TO "+to)
				cutoverAccess(t, admin, login, true, public)
			})
		})
	}
}

func TestReceiptCutoverDefaults(t *testing.T) {
	const tableACL = "0139 up: receipt_cutover_observation requires owner-only table and column ACLs"
	const execACL = "0139 up: fishhawk_reject_cutover_observation_change requires owner-only EXECUTE"
	for _, tc := range []struct{ name, reason string }{
		{"ordinary", ""}, {"private", ""},
		{"public-global", tableACL}, {"public-schema", tableACL},
		{"named-global", tableACL}, {"named-schema", tableACL}, {"owner-table-loss", tableACL},
		{"execute-global", execACL}, {"execute-schema", execACL}, {"owner-execute-loss", execACL},
		{"column", tableACL},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opPrivRoles(t, func(_ context.Context, f *pg16Roles, observe func() *pgx.Conn) {
				dsn := f.admin.Config().ConnString()
				downThrough(t, dsn, "0139")
				checkReceiptVersion(t, dsn, f.observer, 138, false)
				fixture := tc.name
				switch tc.name {
				case "owner-table-loss":
					fixture = "truncate"
				case "owner-execute-loss":
					fixture = "owner-execute"
				}
				clockDefaultsFor(t, f, fixture, cutoverTable, cutoverRoutine)
				before := opCatSnapshot(t, f.observer)
				pairs := cutoverPairs(t)
				switch tc.name {
				case "ordinary":
					// Inspect the actual revoke before the ACL guard can mask its loss.
					prefix, _, ok := strings.Cut(string(pairs[cutoverUp].Data), "DO $$")
					if !ok {
						t.Fatal("missing creation ACL block")
					}
					repositoryExec(t, f.admin, "BEGIN")
					defer clockRollbackOpen(t, f.admin)
					repositoryExec(t, f.admin, prefix)
					cutoverAccess(t, f.admin, f.writer.Config().User, false, false)
					repositoryExec(t, f.admin, "ROLLBACK")
				case "column":
					// PostgreSQL has no column default. Add just one grant.
					probe := opDownProbe("GRANT SELECT(database_service) ON "+cutoverTable+" TO PUBLIC",
						`SELECT EXISTS (SELECT FROM pg_attribute a, aclexplode(a.attacl) x
							WHERE a.attrelid='public.receipt_cutover_observation'::regclass
							AND a.attname='database_service' AND x.grantee=0 AND x.privilege_type='SELECT')`)
					migrationVariant(t, pairs, cutoverUp, "DO $$", probe+"DO $$")
				}
				err := op137Step(dsn, pairs, true)
				if tc.reason != "" {
					migrationRefusal{code: "P0001", reason: tc.reason}.check(t, dsn, observe, before, 139, err)
					return
				}
				if err != nil {
					t.Fatalf("install with %s defaults: %v", tc.name, err)
				}
				read := observe()
				checkReceiptVersion(t, dsn, read, 139, false)
				cutoverPrevious(t, read, before)
				cutoverCheck(t, read)
			})
		})
	}
}

// Install through the real driver as an independent login. Reversal fixtures
// can withhold the runs lock privilege without changing the journal grants.
// Return the exact 138 state including fixture grants for post-drop comparison.
func cutoverRestrictedCreator(t *testing.T, ctx context.Context, f *pg16Roles, kind string, lock bool) (*pgx.Conn, string, opCatState) {
	t.Helper()
	adminURL := f.admin.Config().ConnString()
	downThrough(t, adminURL, "0139")
	checkReceiptVersion(t, adminURL, f.observer, 138, false)
	owner := opPrivCreateFor(t, ctx, f, kind, cutoverTable, cutoverRoutine)
	if lock {
		role := pgx.Identifier{owner.Config().User}.Sanitize()
		t.Cleanup(func() { pg16Drop(t, f.admin, "REVOKE UPDATE ON public.runs FROM "+role) })
		repositoryExec(t, f.admin, "GRANT UPDATE ON public.runs TO "+role)
	}
	if !repositoryValue[bool](t, owner, `SELECT has_language_privilege('plpgsql','USAGE')
		AND NOT has_column_privilege('public.runs','id','REFERENCES')
		AND has_table_privilege('public.runs','UPDATE')=$1`, lock) {
		t.Fatal("unexpected creator language or runs privileges")
	}
	before := opCatSnapshot(t, f.observer)
	dsn := progressCreatorURL(t, owner.Config())
	if err := op137Step(dsn, cutoverPairs(t), true); err != nil {
		t.Fatalf("restricted creator up: %s journal=%s", pg16ErrorCode(err), receiptJournal(t, f.observer))
	}
	checkReceiptVersion(t, adminURL, owner, 139, false)
	cutoverRestrictedPrevious(t, f.observer, owner, before)
	return owner, dsn, before
}

// The independent observer can compare all earlier evidence but may lack
// SELECT on the new heap. Keep its ACL intact and check the row as creator.
func cutoverRestrictedPrevious(t *testing.T, read, owner *pgx.Conn, before opCatState) {
	t.Helper()
	opPrivOwnerOnly(t, owner, cutoverTable)
	after := opCatSnapshot(t, read)
	cutoverGuard(t, owner, after)
	cutoverInspect(t, owner, nil, "")
	opCatDeltaWithTrigger(t, read, before, after, after.cutoverOID, after.guardOID, after.triggerOID)
	before.catalog, before.edges, before.journal = after.catalog, after.edges, after.journal
	before.cutoverOID, before.guardOID, before.triggerOID = after.cutoverOID, after.guardOID, after.triggerOID
	before.cutoverVisibility, before.cutoverRows = after.cutoverVisibility, after.cutoverRows
	if before != after {
		t.Error("restricted installation changed earlier evidence or defaults")
	}
}

// Restore FORCE before any other session can see the new row. Retain
// the original tuple xmin to catch replacement even with identical values.
func cutoverSeedHidden(t *testing.T, owner *pgx.Conn, row pgx.StrictNamedArgs) string {
	t.Helper()
	repositoryExec(t, owner, "BEGIN; "+cutoverRemoveBarrier+"; "+cutoverAlter+"NO FORCE ROW LEVEL SECURITY")
	defer clockRollbackOpen(t, owner)
	repositoryExec(t, owner, cutoverInsert, row)
	xmin := cutoverCheckRow(t, owner, row)
	repositoryExec(t, owner, cutoverAlter+"FORCE ROW LEVEL SECURITY; COMMIT")
	return xmin
}

// BYPASSRLS alone does not grant SELECT. Inspect on a fresh owner session,
// lifting FORCE only inside a rolled-back transaction. SET LOCAL makes
// incomplete visibility an error, including in the empty case.
func cutoverInspect(t *testing.T, read *pgx.Conn, row pgx.StrictNamedArgs, xmin string) {
	t.Helper()
	repositoryExec(t, read, "BEGIN; SET LOCAL row_security=off; "+cutoverAlter+"NO FORCE ROW LEVEL SECURITY")
	defer op137Rollback(t, read, "ROLLBACK")
	if row == nil {
		if !repositoryValue[bool](t, read, `SELECT NOT row_security_active('public.receipt_cutover_observation')
			AND NOT EXISTS (SELECT FROM public.receipt_cutover_observation)`) {
			t.Error("expected a visible empty observation")
		}
		return
	}
	if got := cutoverCheckRow(t, read, row); got != xmin {
		t.Errorf("hidden observation xmin=%s, want %s", got, xmin)
	}
}

func TestReceiptCutoverOwner(t *testing.T) {
	for _, name := range []string{"filtered-empty", "filtered-hidden", "lock-rights"} {
		t.Run(name, func(t *testing.T) {
			opPrivRoles(t, func(ctx context.Context, f *pg16Roles, observe func() *pgx.Conn) {
				owner, dsn, _ := cutoverRestrictedCreator(t, ctx, f, "creator", name != "lock-rights")
				var row pgx.StrictNamedArgs
				var xmin string
				if name == "filtered-hidden" {
					row = cutoverValid(t, owner)
					xmin = cutoverSeedHidden(t, owner, row)
				}
				verify := func() *pgx.Conn {
					read := f.connect(t, ctx, owner.Config())
					opPrivOwnerOnly(t, read, cutoverTable)
					if !repositoryValue[bool](t, read, `SELECT current_setting('row_security')='on'
						AND row_security_active('public.receipt_cutover_observation')
						AND NOT EXISTS (SELECT FROM public.receipt_cutover_observation)`) {
						t.Fatal("expected a filtered zero as the creator")
					}
					cutoverInspect(t, read, row, xmin)
					return observe()
				}
				want := migrationRefusal{code: pgInsufficientPrivilege,
					reason:    `query would be affected by row-level security policy for table "receipt_cutover_observation"`,
					statement: "EXISTS (SELECT FROM public.receipt_cutover_observation)"}
				if name == "lock-rights" {
					want.reason = "permission denied for table runs"
					want.statement = "LOCK TABLE ONLY public.runs IN SHARE UPDATE EXCLUSIVE MODE"
				}
				before := opCatSnapshot(t, verify())
				err := op137Step(dsn, cutoverPairs(t), false)
				want.check(t, dsn, verify, before, 138, err)
			})
		})
	}
	t.Run("force", func(t *testing.T) {
		opPrivRoles(t, func(ctx context.Context, f *pg16Roles, observe func() *pgx.Conn) {
			owner, _, _ := cutoverRestrictedCreator(t, ctx, f, "creator", true)
			repositoryExec(t, owner, cutoverRemoveBarrier)
			before := opCatSnapshot(t, observe())
			opPrivDenied(t, owner, `new row violates row-level security policy for table "receipt_cutover_observation"`,
				cutoverInsert, cutoverValid(t, owner))
			cutoverInspect(t, f.connect(t, ctx, owner.Config()), nil, "")
			if opCatSnapshot(t, observe()) != before {
				t.Error("denied owner insert changed committed state")
			}
		})
	})
	t.Run("enable", func(t *testing.T) {
		opPrivRoles(t, func(ctx context.Context, f *pg16Roles, observe func() *pgx.Conn) {
			owner, _, _ := cutoverRestrictedCreator(t, ctx, f, "creator", true)
			row := cutoverValid(t, owner)
			xmin := cutoverSeedHidden(t, owner, row)
			role := pgx.Identifier{f.writer.Config().User}.Sanitize()
			repositoryExec(t, owner, "GRANT SELECT ON "+cutoverTable+" TO "+role)
			opPrivInventory(t, f.writer, cutoverTable, f.writer.Config().User, progressRights{table: "SELECT", column: "SELECT"}, 0)
			before := opCatSnapshot(t, observe())
			if count := repositoryValue[int](t, f.writer, "SELECT count(*) FROM "+cutoverTable); count != 0 {
				t.Errorf("nonowner saw %d hidden observations with only SELECT", count)
			}
			cutoverInspect(t, f.connect(t, ctx, owner.Config()), row, xmin)
			if opCatSnapshot(t, observe()) != before {
				t.Error("nonowner read changed committed state")
			}
		})
	})
	for _, tc := range []struct{ name, kind string }{{"quoted-mixed", "MixedOwner"}, {"quoted-dot", "a.b"}} {
		t.Run(tc.name, func(t *testing.T) {
			opPrivRoles(t, func(ctx context.Context, f *pg16Roles, observe func() *pgx.Conn) {
				owner, dsn, prefix := cutoverRestrictedCreator(t, ctx, f, tc.kind, true)
				repositoryExec(t, f.admin, "ALTER ROLE "+pgx.Identifier{owner.Config().User}.Sanitize()+" BYPASSRLS")
				visible := func() *pgx.Conn {
					read := f.connect(t, ctx, owner.Config())
					opPrivOwnerOnly(t, read, cutoverTable)
					if !repositoryValue[bool](t, read, `SELECT NOT row_security_active('public.receipt_cutover_observation')
						AND NOT EXISTS (SELECT FROM public.receipt_cutover_observation)`) {
						t.Fatal("quoted creator lacks complete visibility of empty observation")
					}
					return read
				}
				visible()
				if err := op137Step(dsn, cutoverPairs(t), false); err != nil {
					t.Fatal(err)
				}
				read := observe()
				checkReceiptVersion(t, dsn, read, 138, false)
				prefix.journal = receiptJournalIdentity(t, read)
				if opCatSnapshot(t, read) != prefix {
					t.Fatal("quoted owner reversal did not restore the exact 138 prefix")
				}
				if err := op137Step(dsn, cutoverPairs(t), true); err != nil {
					t.Fatal(err)
				}
				reapplied := visible()
				checkReceiptVersion(t, dsn, reapplied, 139, false)
				cutoverRestrictedPrevious(t, observe(), reapplied, prefix)
				repositoryExec(t, owner, cutoverRemoveBarrier)
				verify := func() *pgx.Conn {
					if repositoryValue[bool](t, visible(), `SELECT EXISTS (SELECT FROM pg_constraint
						WHERE conrelid=$1::regclass AND conname=$2)`, cutoverTable, cutoverBarrier) {
						t.Fatal("barrier still present")
					}
					return observe()
				}
				before := opCatSnapshot(t, verify())
				err := op137Step(dsn, cutoverPairs(t), false)
				migrationRefusal{code: "P0001", reason: "0139 down: missing or invalid receipt_cutover_observation_inert barrier"}.
					check(t, dsn, verify, before, 138, err)
			})
		})
	}
}
