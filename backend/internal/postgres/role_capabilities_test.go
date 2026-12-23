package postgres_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

const pg16OwnActivity = `
	SELECT a.pid, session_user, current_user, a.backend_start
	FROM pg_catalog.pg_stat_activity AS a
	WHERE a.pid = pg_catalog.pg_backend_pid()`

type pg16Activity struct {
	PID              uint32
	Login, Effective string
	Start            *time.Time
}

func pg16ReadActivity(t *testing.T, ctx context.Context, conn *pgx.Conn, query, effective string, masked bool) *time.Time {
	t.Helper()
	rows, err := conn.Query(ctx, query)
	if err != nil {
		t.Fatalf("query backend activity: %v", err)
	}
	got, err := pgx.CollectExactlyOneRow(rows, pgx.RowToStructByPos[pg16Activity])
	if err != nil {
		t.Fatalf("expected exactly one backend row: %v", err)
	}
	pid, login := conn.PgConn().PID(), conn.Config().User
	if got.PID != pid || got.Login != login || got.Effective != effective || (got.Start == nil) != masked {
		t.Fatalf("pid=%d session_user=%q current_user=%q backend_start=%v, want pid=%d session_user=%q current_user=%q backend_start NULL=%t",
			got.PID, got.Login, got.Effective, got.Start, pid, login, effective, masked)
	}
	t.Logf("pid=%d session_user=%q current_user=%q backend_start NULL=%t", pid, login, effective, masked)
	return got.Start
}

func pg16RequireDenied(t *testing.T, statement string, err error) {
	t.Helper()
	var pg *pgconn.PgError
	if !errors.As(err, &pg) || pg.Code != pgInsufficientPrivilege {
		t.Errorf("%s returned %v, want SQLSTATE 42501", statement, err)
		return
	}
	t.Logf("%s refused with SQLSTATE %s", statement, pg.Code)
}

func TestPG16BackendStart(t *testing.T) {
	err := pg16WithRoles(t, func(ctx context.Context, f *pg16Roles) error {
		writer, owner := f.writer.Config().User, f.owner.Config().User
		before := pg16ReadActivity(t, ctx, f.writer, pg16OwnActivity, writer, false)

		fn := pgx.Identifier{f.schema, "read_backend_start"}.Sanitize() + "()"
		err := pgx.BeginFunc(ctx, f.owner, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `CREATE FUNCTION `+fn+`
				RETURNS TABLE (pid pg_catalog.int4, login_name pg_catalog.name,
				               effective_name pg_catalog.name, backend_start pg_catalog.timestamptz)
				LANGUAGE sql SECURITY DEFINER SET search_path = pg_catalog, pg_temp
				AS $$`+pg16OwnActivity+`$$`)
			if err != nil {
				return err
			}
			_, err = tx.Exec(ctx, "REVOKE EXECUTE ON FUNCTION "+fn+" FROM PUBLIC")
			return err
		})
		if err != nil {
			return fmt.Errorf("create private activity function: %w", err)
		}

		// The fixture already verified USAGE. Change only EXECUTE between calls.
		call := "SELECT * FROM " + fn
		_, err = f.writer.Exec(ctx, call)
		pg16RequireDenied(t, "writer call before EXECUTE", err)
		if _, err := f.owner.Exec(ctx, "GRANT EXECUTE ON FUNCTION "+fn+" TO "+pgx.Identifier{writer}.Sanitize()); err != nil {
			return fmt.Errorf("owner grant EXECUTE: %w", err)
		}
		pg16ReadActivity(t, ctx, f.writer, call, owner, true)
		pg16ReadActivity(t, ctx, f.owner, call, owner, false)
		after := pg16ReadActivity(t, ctx, f.writer, pg16OwnActivity, writer, false)
		if !after.Equal(*before) {
			t.Errorf("writer backend_start changed from %v to %v", before, after)
		}

		var actualOwner string
		var definer, fixedPath bool
		if err := f.owner.QueryRow(ctx, `
			SELECT pg_catalog.pg_get_userbyid(proowner), prosecdef,
			       COALESCE('search_path=pg_catalog, pg_temp' = ANY(proconfig), false)
			FROM pg_catalog.pg_proc WHERE oid = $1::pg_catalog.regprocedure`, fn).Scan(&actualOwner, &definer, &fixedPath); err != nil {
			return fmt.Errorf("read function metadata: %w", err)
		}
		if actualOwner != owner || !definer || !fixedPath {
			t.Errorf("function owner=%q security definer=%t fixed search_path=%t, want %q/true/true", actualOwner, definer, fixedPath, owner)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestPG16CommitDelay(t *testing.T) {
	pg16TestParameter(t, "commit_delay", "1", "0")
}

func TestPG16SessionReplicationRole(t *testing.T) {
	pg16TestParameter(t, "session_replication_role", "replica", "origin")
}

func pg16TestParameter(t *testing.T, name, value, alternate string) {
	t.Helper()
	err := pg16WithRoles(t, func(ctx context.Context, f *pg16Roles) error {
		for _, conn := range []*pgx.Conn{f.admin, f.owner, f.writer} {
			pg16SetLocal(t, ctx, f, conn, name, value, alternate)
			if conn != f.admin {
				pg16SetLocal(t, ctx, f, conn, "application_name", "pg16_probe", "pg16_alternate")
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func pg16SetLocal(t *testing.T, ctx context.Context, f *pg16Roles, conn *pgx.Conn, name, value, alternate string) {
	t.Helper()
	cfg := conn.Config()
	var baseline string
	var allowed bool
	if err := conn.QueryRow(ctx, `
		SELECT pg_catalog.current_setting($1), pg_catalog.has_parameter_privilege(current_user, $1, 'SET')`,
		name).Scan(&baseline, &allowed); err != nil {
		t.Fatalf("%s read %s baseline and SET privilege: %v", cfg.User, name, err)
	}
	// application_name is user-settable without an explicit parameter ACL.
	// For both privileged settings, also pin the stock profiles independently
	// of the ACL. External administrators may have either privilege.
	externalAdmin := conn == f.admin && f.route == pg16External
	want := conn == f.admin && f.route == pg16Bootstrap
	if name != "application_name" && !externalAdmin && allowed != want {
		t.Errorf("%s has_parameter_privilege(%s, SET)=%t, want %t", cfg.User, name, allowed, want)
	}

	// Names and both candidate values are test literals. A no-op must never
	// pass the readback check, including on a server with a custom baseline.
	if value == baseline {
		value = alternate
	}
	stmt := fmt.Sprintf("SET LOCAL %s = '%s'", name, value)
	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatalf("%s begin %s: %v", cfg.User, name, err)
	}
	_, setErr := tx.Exec(ctx, stmt)
	const read = "SELECT pg_catalog.current_setting($1)"
	effective := "<not read>"
	var readErr error
	if setErr == nil {
		readErr = tx.QueryRow(ctx, read, name).Scan(&effective)
	}
	// Roll back even an aborted transaction, before making any assertions.
	rollbackCtx, cancel := pg16Context()
	defer cancel()
	if err := tx.Rollback(rollbackCtx); err != nil {
		t.Fatalf("%s rollback %s: %v", cfg.User, name, err)
	}
	if allowed || name == "application_name" {
		if setErr != nil || readErr != nil || effective != value {
			t.Errorf("%s %s: set=%v read=%v effective=%q, want %q", cfg.User, stmt, setErr, readErr, effective, value)
		}
	} else {
		pg16RequireDenied(t, cfg.User+" "+stmt, setErr)
	}

	var restored, fresh string
	if err := conn.QueryRow(ctx, read, name).Scan(&restored); err != nil {
		t.Fatalf("%s read %s after rollback: %v", cfg.User, name, err)
	}
	reconnected := f.connect(t, ctx, cfg)
	if err := reconnected.QueryRow(ctx, read, name).Scan(&fresh); err != nil {
		t.Fatalf("%s read %s after reconnect: %v", cfg.User, name, err)
	}
	if restored != baseline || fresh != baseline {
		t.Errorf("%s %s baseline=%q after rollback=%q new login=%q", cfg.User, name, baseline, restored, fresh)
	}
	t.Logf("login=%q %s SET ACL=%t baseline=%q effective=%q rollback=%q reconnect=%q",
		cfg.User, name, allowed, baseline, effective, restored, fresh)
}
