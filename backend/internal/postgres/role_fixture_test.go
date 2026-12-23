package postgres_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
)

type pg16Flags struct {
	login, super, createDB, createRole, replication, bypassRLS, readAllStats bool
}

type pg16Roles struct {
	admin, owner, writer *pgx.Conn
	observer             *pgx.Conn
	schema, route        string
	attempted            []string
	schemaCreated        bool
	sessions             []*pgx.Conn
}

func pg16Context() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), timescale.D(15*time.Second))
}

// Config() on each live connection returns a copy for reconnects. Keep the
// original database, socket and transport options even for the probe logins.
func pg16Open(t *testing.T, ctx context.Context, cfg *pgx.ConnConfig) *pgx.Conn {
	t.Helper()
	conn, err := pgx.ConnectConfig(ctx, cfg.Copy())
	if err != nil {
		t.Fatalf("connect PG16 login %q: %s", cfg.User, pg16ErrorCode(err))
	}
	t.Cleanup(func() {
		ctx, cancel := pg16Context()
		defer cancel()
		if err := conn.Close(ctx); err != nil {
			t.Errorf("close PG16 session %d: %v", conn.PgConn().PID(), err)
		}
	})
	return conn
}

// Use connect for additional sessions in the callback so their PIDs are
// included in the independent post-cleanup check.
func (f *pg16Roles) connect(t *testing.T, ctx context.Context, cfg *pgx.ConnConfig) *pgx.Conn {
	t.Helper()
	conn := pg16Open(t, ctx, cfg)
	f.sessions = append(f.sessions, conn)
	var session, current, db string
	var pid uint32
	if err := conn.QueryRow(ctx, `SELECT session_user, current_user, current_database(), pg_backend_pid()`).
		Scan(&session, &current, &db, &pid); err != nil {
		t.Fatalf("read PG16 session identity: %v", err)
	}
	if session != cfg.User || current != cfg.User || db != cfg.Database || pid != conn.PgConn().PID() {
		t.Fatalf("session_user=%q current_user=%q database=%q pid=%d, want login=%q database=%q pid=%d",
			session, current, db, pid, cfg.User, cfg.Database, conn.PgConn().PID())
	}
	for _, other := range f.sessions[:len(f.sessions)-1] {
		if other.PgConn().PID() == pid {
			t.Fatalf("PG16 sessions share PID %d", pid)
		}
	}
	if live, err := pg16SessionLive(ctx, f.observer, conn); err != nil || !live {
		t.Fatalf("observer expected live %s PID %d, got live=%t err=%v", session, pid, live, err)
	}
	return conn
}

func pg16ReadFlags(t *testing.T, ctx context.Context, conn *pgx.Conn) pg16Flags {
	t.Helper()
	var flags pg16Flags
	err := conn.QueryRow(ctx, `
		SELECT rolcanlogin, rolsuper, rolcreatedb, rolcreaterole, rolreplication, rolbypassrls,
		       pg_has_role(current_user, 'pg_read_all_stats', 'USAGE')
		FROM pg_catalog.pg_roles WHERE rolname = current_user`).Scan(
		&flags.login, &flags.super, &flags.createDB, &flags.createRole,
		&flags.replication, &flags.bypassRLS, &flags.readAllStats)
	if err != nil {
		t.Fatalf("read PG16 role flags: %v", err)
	}
	return flags
}

func (f *pg16Roles) checkPrincipal(t *testing.T, ctx context.Context, timer *pg16Timing) {
	t.Helper()
	var version uint
	var dirty bool
	if err := f.admin.QueryRow(ctx, `
		SELECT current_setting('server_version_num')::int, version, dirty FROM public.schema_migrations`).
		Scan(&timer.version, &version, &dirty); err != nil {
		t.Fatalf("read PostgreSQL version and migration: %v", err)
	}
	if want := highestEmbeddedMigration(t); version != want || dirty {
		t.Fatalf("PG16 clone migration=%d dirty=%t, want clean %d", version, dirty, want)
	}
	if timer.version < 160000 {
		t.Fatalf("server_version_num=%d, need PostgreSQL 16 or newer", timer.version)
	}
	user := f.admin.Config().User
	got := pg16ReadFlags(t, ctx, f.admin)
	t.Logf("route=%s server_version_num=%d login=%q flags=%+v", f.route, timer.version, user, got)

	// The host and runner both log in as fishhawk. Only the host is the
	// bootstrap superuser (runner/internal/gateiso/service.go).
	want := pg16Flags{login: true, createDB: true, createRole: true, bypassRLS: true}
	switch f.route {
	case pg16Bootstrap:
		want.super, want.replication, want.readAllStats = true, true, true
	case pg16External:
		// Other supplied servers need the fixture capabilities, but are
		// never evidence for either of the two required profiles.
		if !got.login || !got.createDB || !got.createRole || (!got.bypassRLS && !got.super) {
			t.Fatalf("external login lacks fixture capabilities: %+v", got)
		}
		return
	}
	if user != "fishhawk" || got != want {
		t.Fatalf("%s profile mismatch: login=%q flags=%+v, want fishhawk %+v", f.route, user, got, want)
	}
}

func pg16CreateRole(ctx context.Context, db interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
}, name string, password uuid.UUID) error {
	// Passwords are generated UUIDs. Never print this statement or a DSN.
	_, err := db.Exec(ctx, "CREATE ROLE "+pgx.Identifier{name}.Sanitize()+
		" LOGIN NOSUPERUSER NOBYPASSRLS NOREPLICATION NOCREATEROLE NOCREATEDB PASSWORD '"+password.String()+"'")
	if err != nil {
		return fmt.Errorf("create PG16 role %q: %w", name, err)
	}
	return nil
}

func (f *pg16Roles) checkProbe(t *testing.T, ctx context.Context, conn *pgx.Conn, peer string, wantCreate bool) {
	t.Helper()
	got := pg16ReadFlags(t, ctx, conn)
	t.Logf("probe=%q flags=%+v", conn.Config().User, got)
	if got != (pg16Flags{login: true}) {
		t.Fatalf("restricted login has unexpected flags: %+v", got)
	}
	var member, usage, create bool
	err := conn.QueryRow(ctx, `
		SELECT pg_has_role(current_user, $1::name, 'MEMBER'),
		       has_schema_privilege(current_user, $2::name, 'USAGE'),
		       has_schema_privilege(current_user, $2::name, 'CREATE')`, peer, f.schema).
		Scan(&member, &usage, &create)
	if err != nil {
		t.Fatalf("read peer membership and schema privileges: %v", err)
	}
	if member || !usage || create != wantCreate {
		t.Fatalf("peer membership=%t usage=%t create=%t, want false/true/%t", member, usage, create, wantCreate)
	}
}

func pg16StartOwner(t *testing.T, ctx context.Context, timer *pg16Timing, url string) (*pg16Roles, *pgx.ConnConfig) {
	t.Helper()
	cfg, err := pgx.ParseConfig(url)
	if err != nil {
		t.Fatalf("parse PG16 fixture URL: %T", err)
	}
	f := &pg16Roles{schema: "fh_pg16_" + uuid.NewString(), route: timer.route}
	// LIFO: close probes, drop objects, close admin, observe, close observer,
	// drop clone, log time. Register before the first acquisition in each phase.
	f.observer = pg16Open(t, ctx, cfg)
	t.Cleanup(func() { f.observeCleanup(t) })
	f.admin = f.connect(t, ctx, cfg)
	f.checkPrincipal(t, ctx, timer)
	t.Cleanup(func() {
		pg16WaitForExit(t, f.admin, f.sessions[1:])
		f.drop(t, f.admin)
	})
	owner, err := f.newLogin(ctx, "owner")
	if err != nil {
		t.Fatalf("provision owner: %s", pg16ErrorCode(err))
	}
	return f, owner
}

func (f *pg16Roles) newLogin(ctx context.Context, kind string) (*pgx.ConnConfig, error) {
	login := f.admin.Config()
	password := uuid.New()
	login.User, login.Password = "fh_pg16_"+kind+"_"+uuid.NewString(), password.String()
	// The server may commit CREATE ROLE even if the client loses the response.
	f.attempted = append(f.attempted, login.User)
	return login, pg16CreateRole(ctx, f.admin, login.User, password)
}

// pg16WithRoles returns only the callback error. Setup and cleanup failures
// fail the test independently, including when the callback calls Fatal.
func pg16WithRoles(t *testing.T, body func(context.Context, *pg16Roles) error) error {
	t.Helper()
	timer := pg16StartTiming(t)
	defer timer.done()
	url := pgtest.NewURL(t)
	ctx, cancel := pg16Context()
	defer cancel()
	f, owner := pg16StartOwner(t, ctx, timer, url)
	writer, err := f.newLogin(ctx, "writer")
	if err != nil {
		t.Fatalf("provision writer: %s", pg16ErrorCode(err))
	}
	schema := pgx.Identifier{f.schema}.Sanitize()
	if _, err := f.admin.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatalf("create private schema: %v", err)
	}
	f.schemaCreated = true
	if _, err := f.admin.Exec(ctx, "REVOKE ALL ON SCHEMA "+schema+" FROM PUBLIC; "+
		"GRANT USAGE, CREATE ON SCHEMA "+schema+" TO "+pgx.Identifier{owner.User}.Sanitize()+"; "+
		"GRANT USAGE ON SCHEMA "+schema+" TO "+pgx.Identifier{writer.User}.Sanitize()); err != nil {
		t.Fatalf("grant private schema privileges: %v", err)
	}
	f.owner = f.connect(t, ctx, owner)
	f.writer = f.connect(t, ctx, writer)
	f.checkProbe(t, ctx, f.owner, writer.User, true)
	f.checkProbe(t, ctx, f.writer, owner.User, false)
	timer.ready()
	return body(ctx, f)
}

func pg16ErrorCode(err error) string {
	var pg *pgconn.PgError
	if errors.As(err, &pg) {
		return "SQLSTATE " + pg.Code
	}
	return fmt.Sprintf("%T", err)
}

func pg16SessionLive(ctx context.Context, observer, conn *pgx.Conn) (bool, error) {
	cfg := conn.Config()
	var live bool
	err := observer.QueryRow(ctx, `SELECT EXISTS (
		SELECT FROM pg_catalog.pg_stat_activity
		WHERE datname = $1 AND pid = $2 AND usename = $3)`,
		cfg.Database, conn.PgConn().PID(), cfg.User).Scan(&live)
	return live, err
}

// Client Close can return before the backend exits. Check the login and
// database as well as the PID, before removing the role from the catalog.
func pg16WaitForExit(t *testing.T, observer *pgx.Conn, sessions []*pgx.Conn) {
	t.Helper()
	ctx, cancel := pg16Context()
	defer cancel()
	for _, conn := range sessions {
		pid, user := conn.PgConn().PID(), conn.Config().User
		for {
			live, err := pg16SessionLive(ctx, observer, conn)
			if err != nil {
				t.Errorf("check exit of %s PID %d: %v", user, pid, err)
				return
			}
			if !live {
				break
			}
			select {
			case <-ctx.Done():
				t.Errorf("session %s PID %d survived Close: %v", user, pid, ctx.Err())
				return
			case <-time.After(20 * time.Millisecond):
			}
		}
	}
}

func pg16Drop(t *testing.T, conn *pgx.Conn, stmt string) {
	t.Helper()
	ctx, cancel := pg16Context()
	defer cancel()
	if _, err := conn.Exec(ctx, stmt); err != nil {
		t.Errorf("%s: %v", stmt, err)
	}
}

func (f *pg16Roles) drop(t *testing.T, admin *pgx.Conn) {
	if f.schemaCreated {
		pg16Drop(t, admin, "DROP SCHEMA "+pgx.Identifier{f.schema}.Sanitize()+" CASCADE")
	}
	for _, name := range f.attempted {
		pg16Drop(t, admin, "DROP ROLE IF EXISTS "+pgx.Identifier{name}.Sanitize())
	}
}

func (f *pg16Roles) observeCleanup(t *testing.T) {
	observer := f.observer
	pg16WaitForExit(t, observer, f.sessions)
	ctx, cancel := pg16Context()
	defer cancel()
	var roles, schemas int
	err := observer.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM pg_catalog.pg_roles WHERE rolname = ANY($1::text[])),
		(SELECT count(*) FROM pg_catalog.pg_namespace WHERE nspname = $2)`, f.attempted, f.schema).
		Scan(&roles, &schemas)
	if err == nil && roles == 0 && schemas == 0 {
		return
	}
	t.Errorf("PG16 cleanup left roles=%d schemas=%d, want zero: %v", roles, schemas, err)
	// Independent last resort, restricted to this fixture's schema and attempted logins.
	// Preserve the failure above even when this succeeds.
	if f.schemaCreated {
		pg16Drop(t, observer, "DROP SCHEMA IF EXISTS "+pgx.Identifier{f.schema}.Sanitize()+" CASCADE")
	}
	for _, name := range f.attempted {
		pg16Drop(t, observer, "DROP ROLE IF EXISTS "+pgx.Identifier{name}.Sanitize())
	}
}

func TestPG16PrincipalProfile(t *testing.T) {
	err := pg16WithRoles(t, func(ctx context.Context, f *pg16Roles) error {
		var roles int
		var owner string
		if err := f.observer.QueryRow(ctx, `SELECT
			(SELECT count(*) FROM pg_catalog.pg_roles WHERE rolname = ANY($1::text[])),
			pg_get_userbyid(nspowner) FROM pg_catalog.pg_namespace WHERE nspname = $2`,
			f.attempted, f.schema).Scan(&roles, &owner); err != nil {
			return err
		}
		if roles != 2 {
			t.Fatalf("before cleanup found %d probe roles, want two", roles)
		}
		if owner != f.admin.Config().User {
			t.Fatalf("private schema owner=%q, want administrator %q", owner, f.admin.Config().User)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestPG16RoleCreationDenied(t *testing.T) {
	err := pg16WithRoles(t, func(ctx context.Context, f *pg16Roles) error {
		tx, err := f.writer.Begin(ctx)
		if err != nil {
			t.Fatalf("begin writer transaction: %v", err)
		}
		name := "fh_pg16_denied_" + uuid.NewString()
		createErr := pg16CreateRole(ctx, tx, name, uuid.New())
		if err := tx.Rollback(ctx); err != nil {
			t.Fatalf("rollback writer transaction: %v", err)
		}
		var exists bool
		if err := f.admin.QueryRow(ctx, "SELECT EXISTS (SELECT FROM pg_catalog.pg_roles WHERE rolname = $1)", name).
			Scan(&exists); err != nil {
			t.Fatalf("check rolled-back role: %v", err)
		}
		if exists {
			t.Errorf("refused role %q exists after rollback", name)
		}
		var pg *pgconn.PgError
		if !errors.As(createErr, &pg) || pg.Code != pgInsufficientPrivilege ||
			!strings.HasPrefix(createErr.Error(), fmt.Sprintf("create PG16 role %q: ", name)) {
			t.Fatalf("writer CREATE ROLE returned %s, want contextual setup error wrapping SQLSTATE 42501", pg16ErrorCode(createErr))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestPG16RoleCleanupOnPartialSetup(t *testing.T) {
	timer := pg16StartTiming(t)
	defer timer.done()
	url := pgtest.NewURL(t)
	ctx, cancel := pg16Context()
	defer cancel()
	f, owner := pg16StartOwner(t, ctx, timer, url)
	timer.ready()
	// Fail the second CREATE on the server without rolling back the owner.
	if _, err := f.admin.Exec(ctx, "BEGIN READ ONLY"); err != nil {
		t.Fatal(err)
	}
	writer, createErr := f.newLogin(ctx, "writer")
	if _, err := f.admin.Exec(ctx, "ROLLBACK"); err != nil {
		t.Fatal(err)
	}
	if pg16ErrorCode(createErr) != "SQLSTATE 25006" {
		t.Fatalf("writer CREATE ROLE returned %s, want read-only transaction (SQLSTATE 25006)", pg16ErrorCode(createErr))
	}
	if len(f.attempted) != 2 || f.attempted[0] != owner.User || f.attempted[1] != writer.User {
		t.Fatalf("cleanup tracks %q, want both attempted logins %q and %q", f.attempted, owner.User, writer.User)
	}
	// observeCleanup checks these same names again after the primary drops.
	var live []string
	err := f.observer.QueryRow(ctx, `
		SELECT ARRAY(SELECT rolname::text FROM pg_catalog.pg_roles WHERE rolname = ANY($1::text[]))`,
		f.attempted).Scan(&live)
	if err != nil || len(live) != 1 || live[0] != owner.User {
		t.Fatalf("before cleanup found roles %q, want only owner %q: %v", live, owner.User, err)
	}
}

func TestPG16RoleCleanupOnError(t *testing.T) {
	err := pg16WithRoles(t, func(ctx context.Context, f *pg16Roles) error {
		tx, err := f.writer.Begin(ctx)
		if err != nil {
			t.Fatalf("begin writer transaction: %v", err)
		}
		// Leave the failed transaction open for fixture cleanup.
		_, err = tx.Exec(ctx, "SELECT 1/0")
		return err
	})
	var pg *pgconn.PgError
	if !errors.As(err, &pg) || pg.Code != "22012" {
		t.Fatalf("fixture callback returned %v, want division by zero (SQLSTATE 22012)", err)
	}
}
