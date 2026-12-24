package postgres_test

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/golang-migrate/migrate/v4/database"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/kuhlman-labs/fishhawk/backend/internal/postgres"
	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
)

// pg16WithRoles has checked the untouched tip. Only a private clone is
// rewound, before changing any privileges or defaults.
func progressClone135(t *testing.T, f *pg16Roles) string {
	t.Helper()
	dsn := f.admin.Config().ConnString()
	downThrough(t, dsn, "0137")
	checkReceiptVersion(t, dsn, f.admin, 136, false)
	if err := postgres.MigrateDown(dsn); err != nil {
		t.Fatalf("remove 0136 from clone: %s", pg16ErrorCode(err))
	}
	checkReceiptVersion(t, dsn, f.admin, 135, false)
	newChildPRFixture(t, f.admin, nil)
	return dsn
}

func TestReceiptProgressDefaultACL(t *testing.T) {
	for _, name := range []string{"public-global", "public-schema", "named-global", "named-schema", "owner-loss"} {
		t.Run(name, func(t *testing.T) {
			err := pg16WithRoles(t, func(_ context.Context, f *pg16Roles) error {
				ctx, cancel := context.WithTimeout(t.Context(), timescale.D(time.Minute))
				defer cancel()
				dsn := progressClone135(t, f)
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
				t.Cleanup(func() {
					// A permissive migration could leave both tables referencing the probe.
					pg16Drop(t, f.admin, "DROP TABLE IF EXISTS public.receipt_expiry_progress, public.acl_witness")
					pg16Drop(t, f.admin, alter+undo)
				})
				repositoryExec(t, f.admin, alter+change)
				repositoryExec(t, f.admin, "CREATE TABLE public.acl_witness (id integer)")
				if !repositoryValue[bool](t, f.observer, `SELECT bool_and(c.relowner=current_user::regrole AND a.grantor=c.relowner)
					AND count(*) FILTER (WHERE a.grantee=c.relowner AND privilege_type='INSERT')=1
					AND CASE WHEN $1 THEN count(*)=6 AND count(*) FILTER (WHERE privilege_type='TRUNCATE')=0
						ELSE count(*)=8 AND count(*) FILTER (WHERE a.grantee=$2 AND privilege_type='SELECT')=1 END
					FROM pg_class c, aclexplode(coalesce(c.relacl,acldefault('r',c.relowner))) a
					WHERE c.oid='public.acl_witness'::regclass`, name == "owner-loss", granteeID) {
					t.Fatal("same-creator witness did not inherit the intended table defaults")
				}
				before := readProgressState(t, f.observer)
				observe := func() *pgx.Conn { return f.connect(t, ctx, f.admin.Config()) }
				checkProgressFailure(t, dsn, observe, before, progressUp136(t, dsn), 136, "P0001",
					"0136 up: receipt_expiry_progress requires the default owner-only ACL")
				return ctx.Err()
			})
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}

type progressRights struct {
	table, column, public string
}

// Effective rights include inherited and PUBLIC grants. Inspect grantee zero
// independently so a PUBLIC leak cannot pass as a direct grant.
func progressPrivileges(t *testing.T, db *pgx.Conn, login string) progressRights {
	t.Helper()
	var got progressRights
	err := db.QueryRow(t.Context(), `WITH target AS (SELECT * FROM pg_class WHERE oid='public.receipt_expiry_progress'::regclass)
		SELECT
			(SELECT coalesce(string_agg(p,',' ORDER BY p),'')
			 FROM unnest(ARRAY['SELECT','INSERT','UPDATE','DELETE','TRUNCATE','REFERENCES','TRIGGER']) p
			 WHERE has_table_privilege($1::name,oid,p)),
			(SELECT coalesce(string_agg(p,',' ORDER BY p),'')
			 FROM unnest(ARRAY['SELECT','INSERT','UPDATE','REFERENCES']) p
			 WHERE has_any_column_privilege($1::name,oid,p)),
			(SELECT coalesce(string_agg(privilege_type,',' ORDER BY privilege_type),'')
			 FROM aclexplode(coalesce(relacl,acldefault('r',relowner))) WHERE grantee=0)
		FROM target`, login).Scan(&got.table, &got.column, &got.public)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestReceiptProgressPrivileges(t *testing.T) {
	for _, name := range []string{"app", "reader", "maintenance", "table-positive", "column-positive", "public-positive"} {
		t.Run(name, func(t *testing.T) {
			err := pg16WithRoles(t, func(_ context.Context, f *pg16Roles) error {
				ctx, cancel := context.WithTimeout(t.Context(), timescale.D(time.Minute))
				defer cancel()
				dsn := f.admin.Config().ConnString()
				downThrough(t, dsn, "0137")
				checkReceiptVersion(t, dsn, f.admin, 136, false)
				checkProgressPrivate(t, f.admin)
				xmin := receiptSeed(t, f.admin)
				cfg, err := f.newLogin(ctx, name)
				if err != nil {
					t.Fatalf("create probe: %s", pg16ErrorCode(err))
				}
				probe := f.connect(t, ctx, cfg)
				if pg16ReadFlags(t, ctx, probe) != (pg16Flags{login: true}) || !repositoryValue[bool](t, probe, `
					SELECT has_schema_privilege('public','USAGE') AND NOT pg_has_role(relowner,'SET')
						AND NOT pg_has_role(relowner,'USAGE') AND NOT pg_has_role(relowner,'MEMBER')
					FROM pg_class WHERE oid='public.receipt_expiry_progress'::regclass`) {
					t.Fatal("expected restricted login with public USAGE and no path to owner")
				}
				if got := progressPrivileges(t, probe, cfg.User); got != (progressRights{}) {
					t.Fatalf("unexpected probe privileges: %+v", got)
				}
				if strings.HasSuffix(name, "-positive") {
					progressGrantProbe(t, f.admin, cfg.User, name)
				} else {
					for _, stmt := range []string{
						"SELECT * FROM public.receipt_expiry_progress",
						"INSERT INTO public.receipt_expiry_progress VALUES (TRUE,NULL)",
						"UPDATE public.receipt_expiry_progress SET cursor_id=NULL",
						"DELETE FROM public.receipt_expiry_progress",
						"TRUNCATE public.receipt_expiry_progress",
					} {
						repositoryReject(t, probe, pgInsufficientPrivilege, "", stmt)
					}
				}
				read := f.connect(t, ctx, f.admin.Config())
				checkProgressPrivate(t, read)
				got := progressPrivileges(t, read, cfg.User)
				if receiptSeed(t, read) != xmin || got != (progressRights{}) {
					t.Fatalf("seed changed or rights remained: %+v", got)
				}
				t.Logf("unchanged TRUE/NULL xmin=%s remaining rights=%+v", xmin, got)
				return ctx.Err()
			})
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}

func progressGrantProbe(t *testing.T, admin *pgx.Conn, login, name string) {
	t.Helper()
	grantee := pgx.Identifier{login}.Sanitize()
	privilege, want := "SELECT", progressRights{table: "SELECT", column: "SELECT"}
	switch name {
	case "column-positive":
		privilege, want = "UPDATE(cursor_id)", progressRights{column: "UPDATE"}
	case "public-positive":
		grantee, want.public = "PUBLIC", "SELECT"
	}
	repositoryExec(t, admin, "BEGIN")
	defer repositoryExec(t, admin, "ROLLBACK")
	repositoryExec(t, admin, "GRANT "+privilege+" ON public.receipt_expiry_progress TO "+grantee)
	// The uncommitted grant is visible only to this session. Witness its
	// precise ACL entry separately from the effective-privilege detectors.
	witness := repositoryValue[bool](t, admin, `SELECT c.relrowsecurity AND CASE WHEN $2 THEN
		EXISTS (SELECT FROM pg_attribute a, aclexplode(a.attacl) x WHERE a.attrelid=c.oid
			AND a.attname='cursor_id' AND x.grantee=$1::regrole AND x.privilege_type='UPDATE')
		ELSE EXISTS (SELECT FROM aclexplode(c.relacl) x WHERE x.privilege_type='SELECT'
			AND x.grantee=CASE WHEN $3 THEN 0::oid ELSE $1::regrole::oid END) END
		FROM pg_class c WHERE c.oid='public.receipt_expiry_progress'::regclass`,
		pgx.Identifier{login}.Sanitize(), name == "column-positive", name == "public-positive")
	if !witness {
		t.Fatal("missing planted ACL under RLS")
	}
	if got := progressPrivileges(t, admin, login); got != want {
		t.Errorf("ACL witness=true, detected %+v, want %+v", got, want)
	}
}

// ConnString retains the original clone URL even after newLogin changes
// Config.User and Password. Replace only credentials, retaining the socket
// query parameter, database, transport and other connection options.
func progressCreatorURL(t *testing.T, cfg *pgx.ConnConfig) string {
	t.Helper()
	u, err := url.Parse(cfg.ConnString())
	if err != nil {
		t.Fatalf("parse clone URL: %T", err)
	}
	u.User = url.UserPassword(cfg.User, cfg.Password)
	q := u.Query()
	q.Del("user")
	q.Del("password")
	u.RawQuery = q.Encode()
	return u.String()
}

func TestReceiptProgressCreator(t *testing.T) {
	for _, name := range []string{"authorized", "filtered"} {
		t.Run(name, func(t *testing.T) {
			err := pg16WithRoles(t, func(_ context.Context, f *pg16Roles) error {
				ctx, cancel := context.WithTimeout(t.Context(), timescale.D(time.Minute))
				defer cancel()
				adminURL := progressClone135(t, f)
				cfg, err := f.newLogin(ctx, "creator")
				if err != nil {
					t.Fatalf("create restricted creator: %s", pg16ErrorCode(err))
				}
				creator := f.connect(t, ctx, cfg)
				dsn := progressCreatorURL(t, cfg)
				role := pgx.Identifier{cfg.User}.Sanitize()
				// Registered after connect, before grants. The creator is still
				// connected when these run, including on Fatal and dirty exits.
				t.Cleanup(func() {
					pg16Drop(t, creator, "DROP TABLE IF EXISTS public.receipt_expiry_progress")
					pg16Drop(t, f.admin, "REVOKE SELECT, TRUNCATE, INSERT ON public.schema_migrations FROM "+role)
					pg16Drop(t, f.admin, "REVOKE CREATE ON SCHEMA public FROM "+role)
				})
				repositoryExec(t, f.admin, "GRANT CREATE ON SCHEMA public TO "+role)
				repositoryExec(t, f.admin, "GRANT SELECT, TRUNCATE, INSERT ON public.schema_migrations TO "+role)
				if pg16ReadFlags(t, ctx, creator) != (pg16Flags{login: true}) || !repositoryValue[bool](t, creator,
					"SELECT relowner<>current_user::regrole FROM pg_class WHERE oid='public.schema_migrations'::regclass") {
					t.Fatal("expected a restricted creator distinct from the journal owner")
				}
				if err := progressUp136(t, dsn); err != nil {
					read := f.connect(t, ctx, f.admin.Config())
					var body database.Error
					var pg *pgconn.PgError
					if errors.As(err, &body) && errors.As(body.OrigErr, &pg) {
						t.Logf("%s %s", pg.Code, pg.Message)
					}
					t.Fatalf("creator up failed: %s journal=%s present=%t", pg16ErrorCode(err), receiptJournal(t, read),
						repositoryValue[bool](t, read, "SELECT to_regclass('public.receipt_expiry_progress') IS NOT NULL"))
				}
				read := f.connect(t, ctx, cfg)
				checkReceiptVersion(t, adminURL, read, 136, false)
				checkProgressPrivate(t, read)
				xmin := receiptSeed(t, read)
				t.Logf("restricted creator owns clean 136 TRUE/NULL xmin=%s", xmin)
				if name == "authorized" {
					if err := postgres.MigrateDown(dsn); err != nil {
						t.Fatalf("creator down: %s", pg16ErrorCode(err))
					}
					after := f.connect(t, ctx, f.admin.Config())
					checkReceiptVersion(t, adminURL, after, 135, false)
					if repositoryValue[bool](t, after, "SELECT to_regclass('public.receipt_expiry_progress') IS NOT NULL") {
						t.Fatal("unforced progress table survived down")
					}
					return ctx.Err()
				}

				// BYPASSRLS alone does not convey SELECT. Check the actual ACL
				// even when the bootstrap administrator is a superuser.
				observer := pgx.Identifier{f.observer.Config().User}.Sanitize()
				t.Cleanup(func() {
					pg16Drop(t, creator, "REVOKE SELECT ON public.receipt_expiry_progress FROM "+observer)
				})
				repositoryExec(t, creator, "GRANT SELECT ON public.receipt_expiry_progress TO "+observer)
				repositoryExec(t, creator, "ALTER TABLE public.receipt_expiry_progress FORCE ROW LEVEL SECURITY")
				if !repositoryValue[bool](t, f.observer, `SELECT EXISTS (SELECT FROM pg_class c, aclexplode(c.relacl) a
					WHERE c.oid='public.receipt_expiry_progress'::regclass AND c.relforcerowsecurity
					AND a.grantor=c.relowner AND a.grantee=current_user::regrole AND a.privilege_type='SELECT')`) ||
					receiptSeed(t, f.observer) != xmin {
					t.Fatal("observer lacks explicit creator grant or original seed")
				}
				repositoryExec(t, read, "SET row_security = on")
				if repositoryValue[int](t, read, "SELECT count(*) FROM public.receipt_expiry_progress") != 0 {
					t.Fatal("expected forced RLS to filter the owner's seed")
				}
				before := readProgressState(t, f.observer)
				observe := func() *pgx.Conn { return f.connect(t, ctx, f.admin.Config()) }
				checkProgressFailure(t, dsn, observe, before, postgres.MigrateDown(dsn), 135, "42501",
					`query would be affected by row-level security policy for table "receipt_expiry_progress"`)
				return ctx.Err()
			})
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}
