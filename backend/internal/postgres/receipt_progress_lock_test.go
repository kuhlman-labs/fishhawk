package postgres_test

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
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

// Sample the blocked request, the driver's granted bigint advisory lock,
// and the committed journal together. MigrateVersion itself would queue.
func progressWaiter(t *testing.T, ctx context.Context, db historicalDB, up bool, key string, target uint) (int, time.Time) {
	t.Helper()
	const sample = `SELECT w.pid,w.waitstart,w.locktype,w.mode,a.objid::text,
		(SELECT string_agg(version||'/'||dirty,',') FROM public.schema_migrations),
		EXISTS (SELECT FROM pg_locks r WHERE r.pid=w.pid AND r.relation=w.relation
			AND r.granted AND r.mode='AccessShareLock')
		FROM pg_locks w JOIN pg_locks a USING (pid)
		WHERE NOT w.granted AND w.waitstart IS NOT NULL AND $1=ANY(pg_blocking_pids(w.pid))
		  AND a.locktype='advisory' AND a.granted AND a.mode='ExclusiveLock'
		  AND a.classid=0 AND a.objsubid=1 AND a.database=(SELECT oid FROM pg_database WHERE datname=current_database())
		  AND CASE WHEN $2 THEN w.locktype='transactionid' AND w.mode='ShareLock' AND EXISTS (
				SELECT FROM pg_locks held WHERE held.pid=$1 AND held.granted AND held.transactionid=w.transactionid)
			  ELSE w.locktype='relation' AND w.mode='AccessExclusiveLock'
				AND w.relation=to_regclass('public.receipt_expiry_progress') END`
	blocker := db.writer.PgConn().PID()
	for {
		var pid int
		var alreadyRead bool
		var since time.Time
		var kind, mode, advisory, journal string
		err := db.reader.QueryRow(ctx, sample, blocker, up).Scan(&pid, &since, &kind, &mode, &advisory, &journal, &alreadyRead)
		if errors.Is(err, pgx.ErrNoRows) {
			time.Sleep(20 * time.Millisecond)
			continue
		}
		if err != nil {
			t.Fatalf("no live numbered DDL wait behind %d: %v", blocker, err)
		}
		t.Logf("blocker=%d waiter=%d %s/%s advisory=%s journal=%s priorAccessShare=%t", blocker, pid, kind, mode, advisory, journal, alreadyRead)
		if alreadyRead {
			t.Error("waiter already read progress before requesting exclusive access")
		}
		if advisory != key || journal != fmt.Sprintf("%d/true", target) {
			t.Fatalf("want advisory=%s dirty %d", key, target)
		}
		return pid, since
	}
}

func runProgressWait(t *testing.T, db historicalDB, up, late bool, inherited int, target uint) error {
	t.Helper()
	u, err := url.Parse(db.url)
	if err != nil {
		t.Fatal("invalid migration fixture URL")
	}
	q := u.Query()
	q.Set("lock_timeout", fmt.Sprint(inherited))
	q.Set("statement_timeout", fmt.Sprint(timescale.D(5*time.Second).Milliseconds()))
	u.RawQuery = q.Encode()
	name := u.Path
	if name == "" {
		name = repositoryValue[string](t, db.reader, "SELECT current_database()")
	}
	key, err := database.GenerateAdvisoryLockId(name, "public", "schema_migrations")
	if err != nil {
		t.Fatal(err)
	}
	migrate := postgres.MigrateDown
	if up {
		pairs := progressPairs(t)
		migrate = func(dsn string) error { return postgres.MigrateUpFS(pairs, dsn) }
	}
	repositoryExec(t, db.writer, "BEGIN")
	finished := make(chan error, 1)
	started, joined := false, false
	defer func() {
		ctx, cancel := pg16Context()
		defer cancel()
		if db.writer.PgConn().TxStatus() != 'I' {
			if _, err := db.writer.Exec(ctx, "ROLLBACK"); err != nil {
				t.Errorf("release peer: %v", err)
			}
		}
		if started && !joined {
			select {
			case <-finished:
			case <-ctx.Done():
				t.Error("migration did not exit after peer release")
			}
		}
	}()
	switch {
	case up:
		repositoryExec(t, db.writer, "CREATE TABLE public.receipt_expiry_progress (peer int)")
	case late:
		if repositoryValue[string](t, db.writer, "SHOW transaction_isolation") != "read committed" {
			t.Fatal("expected READ COMMITTED")
		}
		if !repositoryValue[bool](t, db.writer, "DELETE FROM public.receipt_expiry_progress RETURNING singleton AND cursor_id IS NULL") {
			t.Fatal("peer did not delete the seed")
		}
		receiptSeed(t, db.reader)
	default:
		repositoryExec(t, db.writer, "LOCK TABLE public.receipt_expiry_progress IN ACCESS SHARE MODE")
	}
	ctx, cancel := context.WithTimeout(t.Context(), timescale.D(6*time.Second))
	defer cancel()
	start := time.Now()
	started = true
	go func() { finished <- migrate(u.String()) }()
	pid, since := progressWaiter(t, ctx, db, up, key, target)
	if late {
		repositoryExec(t, db.writer, "COMMIT")
	}
	// Release an overlong wait before the independent statement timeout.
	// Even a disabled limit should yield a committed result to inspect.
	select {
	case err = <-finished:
	case <-time.After(timescale.D(4 * time.Second)):
		t.Error("wait exceeded peer hold interval")
		if !late {
			repositoryExec(t, db.writer, "ROLLBACK")
		}
		select {
		case err = <-finished:
		case <-ctx.Done():
			t.Fatal("migration harness expired", ctx.Err())
		}
	case <-ctx.Done():
		t.Fatal("migration harness expired", ctx.Err())
	}
	joined = true
	elapsed := time.Since(start)
	wait := repositoryValue[time.Time](t, db.reader, "SELECT clock_timestamp()").Sub(since)
	t.Logf("waiter=%d inherited=%dms wait through return=%s elapsed=%s", pid, inherited, wait, elapsed)
	if !late {
		want := 2 * time.Second
		if inherited > 0 && inherited < 2000 {
			want = time.Duration(inherited) * time.Millisecond
		}
		if wait < want-50*time.Millisecond || wait > want+timescale.D(600*time.Millisecond) {
			t.Errorf("DDL wait %s outside lock_timeout budget %s", wait, want)
		}
		if db.writer.PgConn().TxStatus() != 'I' {
			repositoryExec(t, db.writer, "ROLLBACK")
		}
	}
	checkProgressRelease(t, ctx, db, pid)
	return err
}

func checkProgressRelease(t *testing.T, ctx context.Context, db historicalDB, pid int) {
	t.Helper()
	if errClose := db.writer.Close(ctx); errClose != nil {
		t.Fatal(errClose)
	}
	pg16WaitForExit(t, db.reader, []*pgx.Conn{db.writer})
	for repositoryValue[bool](t, db.reader, "SELECT EXISTS(SELECT FROM pg_stat_activity WHERE datname=current_database() AND pid=$1)", pid) {
		select {
		case <-ctx.Done():
			t.Fatal("migration backend survived", pid)
		case <-time.After(20 * time.Millisecond):
		}
	}
	// Independently reacquire the DDL lock after both backends exit.
	probe := migrationConn(t, db.url)
	repositoryExec(t, probe, fmt.Sprintf("BEGIN; SET LOCAL lock_timeout=%d", timescale.D(time.Second).Milliseconds()))
	if repositoryValue[bool](t, probe, "SELECT to_regclass('public.receipt_expiry_progress') IS NULL") {
		repositoryExec(t, probe, "CREATE TABLE public.receipt_expiry_progress (probe int)")
	} else {
		repositoryExec(t, probe, "LOCK TABLE public.receipt_expiry_progress IN ACCESS EXCLUSIVE MODE NOWAIT")
	}
	repositoryExec(t, probe, "ROLLBACK")
}

func TestReceiptProgressLockTiming(t *testing.T) {
	for _, tc := range []struct {
		name      string
		up, late  bool
		inherited int
	}{
		{"up-default", true, false, 0},
		{"up-tight", true, false, 750},
		{"up-loose", true, false, 3500},
		{"down-default", false, false, 0},
		{"down-tight", false, false, 750},
		{"down-loose", false, false, 3500},
		{"late-writer", false, true, 0},
		{"free-up", true, false, 0},
		{"free-down", false, false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			timer := pg16StartTiming(t)
			defer timer.done()
			dsn := startContainer(t)
			from, target := uint(136), uint(135)
			if tc.up {
				from, target = 135, 136
			}
			historicalPrefix(t, dsn, fmt.Sprintf("%04d", from))
			db := historicalOpen(t, timer, dsn, from)
			checkReceiptVersion(t, dsn, db.reader, from, false)
			newChildPRFixture(t, db.writer, nil)
			if !tc.up {
				receiptSeed(t, db.reader)
			}
			if strings.HasPrefix(tc.name, "free-") {
				catalog, legacy := receiptCatalog(t, db.reader, !tc.up), receiptLegacyRows(t, db.reader)
				var err error
				if tc.up {
					err = progressUp136(t, dsn)
				} else {
					err = postgres.MigrateDown(dsn)
				}
				if err != nil {
					t.Fatalf("uncontended migration failed: %v", err)
				}
				read := migrationConn(t, dsn)
				checkReceiptVersion(t, dsn, read, target, false)
				checkProgressBody(t, read, target, catalog, legacy)
				return
			}
			before := reversalSnapshot(t, db.reader)
			err := runProgressWait(t, db, tc.up, tc.late, tc.inherited, target)
			code, reason := "55P03", "canceling statement due to lock timeout"
			if tc.late {
				before.rows = "[]"
				code, reason = "P0001", "0136 down: expected one progress row, found 0"
			}
			checkReversalFailure(t, dsn, before, target, err, code, reason)
		})
	}
}

// Use one simple Query message for the shipped prologue and observation.
// A second message on the same connection sees completion or rollback.
func TestReceiptProgressSettings(t *testing.T) {
	const settings = `SELECT concat_ws('|', (SELECT setting FROM pg_settings WHERE name='lock_timeout'),
		(SELECT setting FROM pg_settings WHERE name='statement_timeout'),current_setting('search_path'),
		current_setting('row_security')) AS observed_settings;`
	for _, tc := range []struct {
		dir, boundary, security string
		version                 uint
	}{
		{"up", "CREATE TABLE public.receipt_expiry_progress", "on", 135},
		{"down", "DO $$", "off", 136},
	} {
		t.Run(tc.dir, func(t *testing.T) {
			timer := pg16StartTiming(t)
			defer timer.done()
			dsn := startContainer(t)
			historicalPrefix(t, dsn, fmt.Sprintf("%04d", tc.version))
			db := historicalOpen(t, timer, dsn, tc.version)
			sql, err := fs.ReadFile(postgres.Migrations(), "0136_receipt_expiry_progress."+tc.dir+".sql")
			if err != nil {
				t.Fatal(err)
			}
			prefix, _, ok := strings.Cut(string(sql), tc.boundary)
			if !ok {
				t.Fatalf("missing protected statement %q", tc.boundary)
			}
			statement := timescale.D(9 * time.Second).Milliseconds()
			for _, limits := range []struct{ inherited, effective int }{{0, 2000}, {30000, 2000}, {125, 125}} {
				for _, fault := range []string{"", "SELECT 1/0;"} {
					repositoryExec(t, db.writer, fmt.Sprintf(`SET search_path=public, pg_catalog; SET row_security=on;
						SET statement_timeout=%d; SET lock_timeout=%d`, statement, limits.inherited))
					original := repositoryValue[string](t, db.writer, settings)
					if original != fmt.Sprintf("%d|%d|public, pg_catalog|on", limits.inherited, statement) {
						t.Fatal("unexpected inherited settings", original)
					}
					results, err := db.writer.PgConn().Exec(t.Context(), prefix+settings+fault).ReadAll()
					var pg *pgconn.PgError
					if fault == "" && err != nil || fault != "" && (!errors.As(err, &pg) || pg.Code != "22012" || pg.Message != "division by zero") {
						t.Fatalf("settings probe: %v", err)
					}
					var got string
					for _, r := range results {
						if len(r.FieldDescriptions) == 1 && r.FieldDescriptions[0].Name == "observed_settings" && len(r.Rows) == 1 {
							got = string(r.Rows[0][0])
						}
					}
					after := repositoryValue[string](t, db.writer, settings)
					t.Logf("inherited=%s in-message=%s result=%s restored=%s", original, got, pg16ErrorCode(err), after)
					want := fmt.Sprintf("%d|%d|pg_catalog, pg_temp|%s", limits.effective, statement, tc.security)
					if got != want || after != original {
						t.Errorf("want local %q then %q, got %q then %q", want, original, got, after)
					}
				}
			}
			checkReceiptVersion(t, dsn, migrationConn(t, dsn), tc.version, false)
		})
	}
}
