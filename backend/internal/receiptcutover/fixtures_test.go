package receiptcutover

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/golang-migrate/migrate/v4"
	"github.com/golang-migrate/migrate/v4/source/iofs"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/postgres"
	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
)

type fixture struct {
	dsn            string
	writer, reader *pgx.Conn
}

// As in postgres/fixture_timing_test.go, register first to include clone drop
// in teardown. The cleanup registered after setup runs before session close.
func newFixture(t *testing.T) *fixture {
	t.Helper()
	start := time.Now()
	var ready, exit time.Time
	t.Cleanup(func() {
		if ready.IsZero() {
			t.Logf("incomplete setup after %s", time.Since(start))
			return
		}
		t.Logf("scale=%d setup=%s body=%s teardown=%s total=%s", timescale.Factor(),
			ready.Sub(start), exit.Sub(ready), time.Since(exit), time.Since(start))
	})
	db := &fixture{dsn: pgtest.NewURL(t)}
	db.writer = db.connect(t)
	db.reader = db.connect(t)
	t.Logf("server=%s writer=%d reader=%d", value[string](t, db.reader, "SHOW server_version_num"),
		db.writer.PgConn().PID(), db.reader.PgConn().PID())
	ready = time.Now()
	t.Cleanup(func() { exit = time.Now() })
	return db
}

// Preserve pgtest's full URL, including socket and startup options. Verify
// identity on the same connections used by the clients and observers.
func (db *fixture) connect(t *testing.T) *pgx.Conn {
	t.Helper()
	start := time.Now()
	c, err := pgx.Connect(t.Context(), db.dsn)
	if err != nil {
		t.Fatalf("connect to clone: %T", err)
	}
	t.Cleanup(func() { closeSession(t, c) })
	pid := c.PgConn().PID()
	cfg := c.Config()
	if !value[bool](t, c, `SELECT pg_backend_pid()=$1 AND session_user=$2 AND current_user=$2
		AND current_database()=$3`, int32(pid), cfg.User, cfg.Database) ||
		(db.writer != nil && pid == db.writer.PgConn().PID()) ||
		(db.reader != nil && pid == db.reader.PgConn().PID()) {
		t.Fatalf("expected independent clone session, pid=%d", pid)
	}
	t.Logf("connected pid=%d elapsed=%s", pid, time.Since(start))
	return c
}

func closeSession(t *testing.T, c *pgx.Conn) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timescale.D(10*time.Second))
	defer cancel()
	if err := c.Close(ctx); err != nil {
		t.Errorf("close clone connection: %v", err)
	}
}

func value[T any](t *testing.T, c *pgx.Conn, sql string, args ...any) T {
	t.Helper()
	var v T
	if err := c.QueryRow(t.Context(), sql, args...).Scan(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

func execSQL(t *testing.T, c *pgx.Conn, sql string, args ...any) {
	t.Helper()
	if _, err := c.Exec(t.Context(), sql, args...); err != nil {
		t.Fatal(err)
	}
}

// Copy the release before adding a disposable sentinel. The release validation
// belongs to the driver, independent of this test's numeric inventory.
func migrationSource(t *testing.T) (fstest.MapFS, int) {
	t.Helper()
	embedded := postgres.Migrations()
	entries, err := fs.ReadDir(embedded, ".")
	if err != nil {
		t.Fatal(err)
	}
	files := fstest.MapFS{}
	var tip int
	for _, e := range entries {
		name := e.Name()
		data, err := fs.ReadFile(embedded, name)
		if err != nil {
			t.Fatal(err)
		}
		files[name] = &fstest.MapFile{Data: data}
		if strings.HasSuffix(name, ".up.sql") {
			prefix, _, _ := strings.Cut(name, "_")
			n, err := strconv.Atoi(prefix)
			if err != nil {
				t.Fatal(err)
			}
			tip = max(tip, n)
		}
	}
	return files, tip
}

// postgres.MigrateDown uses the embedded source. Follow postgres_test's
// op137Step for one reversal that must use the same extended source as up.
func downFromSource(files fstest.MapFS, dsn string) error {
	u, err := url.Parse(dsn)
	if err != nil {
		return errors.New("invalid clone URL")
	}
	u.Scheme = "pgx5"
	src, err := iofs.New(files, ".")
	if err != nil {
		return err
	}
	m, err := migrate.NewWithSourceInstance("iofs", src, u.String())
	if err != nil {
		return errors.Join(err, src.Close())
	}
	err = m.Steps(-1)
	sourceErr, dbErr := m.Close()
	return errors.Join(err, sourceErr, dbErr)
}

func cleanJournal(t *testing.T, c *pgx.Conn, version int) bool {
	t.Helper()
	return value[bool](t, c, `SELECT count(*)=1 AND bool_and(version=$1 AND NOT dirty)
		FROM public.schema_migrations`, version)
}

func baselineProblem(t *testing.T, c *pgx.Conn, version int) string {
	t.Helper()
	if !cleanJournal(t, c, version) {
		return "journal"
	}
	if !value[bool](t, c, `SELECT count(*)=1 AND bool_and(singleton IS TRUE AND cursor_id IS NULL)
		FROM public.receipt_expiry_progress`) {
		return "0136 TRUE/NULL seed"
	}
	if !value[bool](t, c, `SELECT NOT EXISTS (SELECT FROM pg_trigger
		WHERE tgfoid='public.fishhawk_track_run_terminal_clock()'::regprocedure
		OR (tgrelid='public.runs'::regclass AND tgname='track_terminal'))`) {
		return "tracker attached"
	}
	return ""
}

// Use a real run and audit anchor. The same three inserts must also succeed
// with just their own barrier removed in TestCutoverSnapshot.
func seedProbes(t *testing.T, c *pgx.Conn, run uuid.UUID, tip int) pgx.NamedArgs {
	t.Helper()
	audit := uuid.New()
	seq := value[int64](t, c, `INSERT INTO public.audit_entries(id,run_id,category,payload,entry_hash)
		VALUES ($1,$2,'stage_started','{}','fixture') RETURNING sequence`, audit, run)
	return pgx.NamedArgs{"run": run, "audit": audit, "seq": seq, "tip": tip}
}

type barrierProbe struct {
	table, insert string
}

func (probe barrierProbe) rejected(err error, constraint string) bool {
	var pg *pgconn.PgError
	return errors.As(err, &pg) && pg.Code == "23514" && pg.SchemaName == "public" &&
		pg.TableName == probe.table && pg.ConstraintName == constraint
}

func barrierProbes() []barrierProbe {
	return []barrierProbe{
		{"operator_action_receipts", `INSERT INTO public.operator_action_receipts
			(id,decided_at,target_run_id,verb,actor_kind,actor_subject,fingerprint_version,
			 payload_fingerprint,audit_entry_id,audit_sequence,disposition,refusal_code,outcome)
			VALUES (gen_random_uuid(),clock_timestamp(),@run,'recover','user','owner',1,
			 decode(repeat('ab',32),'hex'),@audit,@seq,'refused','recovery_not_eligible','none')`},
		{"run_terminal_clocks", `INSERT INTO public.run_terminal_clocks VALUES (@run,clock_timestamp())`},
		{"receipt_cutover_observation", `INSERT INTO public.receipt_cutover_observation
			SELECT true,'primary EU',@tip,gen_random_uuid(),clock_timestamp(),pid,backend_start
			FROM pg_stat_activity WHERE pid=pg_backend_pid()`},
	}
}

func checkInert(t *testing.T, db *fixture, args pgx.NamedArgs, version int) dbSnapshot {
	t.Helper()
	if problem := baselineProblem(t, db.reader, version); problem != "" {
		t.Fatalf("expected inert schema at %d: %s", version, problem)
	}
	before := snapshot(t, db)
	for _, probe := range barrierProbes() {
		t.Run(probe.table, func(t *testing.T) {
			if !before.empty(probe.table) {
				t.Fatalf("expected visible empty %s", probe.table)
			}
			_, err := db.writer.Exec(t.Context(), probe.insert, args)
			if !probe.rejected(err, probe.table+"_inert") {
				t.Fatalf("expected 23514 on public.%s inert barrier, got %v", probe.table, err)
			}
		})
	}
	before.requireChanges(t, snapshot(t, db))
	return before
}

func TestCutoverBaseline(t *testing.T) {
	files, tip := migrationSource(t)
	t.Logf("embedded tip=%d", tip)
	t.Run("repeat", func(t *testing.T) {
		db := newFixture(t)
		execSQL(t, db.writer, "BEGIN")
		start := time.Now()
		execSQL(t, db.writer, "LOCK TABLE ONLY public.runs IN SHARE ROW EXCLUSIVE MODE")
		t.Logf("uncontended runs lock=%s", time.Since(start))
		execSQL(t, db.writer, "ROLLBACK")
		run := createOldRun(t, db.writer, "succeeded")
		p := seedProbes(t, db.writer, run.ID, tip)
		crossReadRun(t, db, run)
		before := checkInert(t, db, p, tip)
		if err := postgres.MigrateUp(db.dsn); err != nil {
			t.Fatal(err)
		}
		before.requireChanges(t, checkInert(t, db, p, tip))
		crossReadRun(t, db, run)
	})
	t.Run("upgrade", func(t *testing.T) {
		db := newFixture(t)
		for version := tip; version > 139; version-- {
			if !cleanJournal(t, db.reader, version) {
				t.Fatalf("expected clean %d before down", version)
			}
			if err := postgres.MigrateDown(db.dsn); err != nil {
				t.Fatal(err)
			}
		}
		if !cleanJournal(t, db.reader, 139) {
			t.Fatal("expected clean 139 before client writes")
		}
		run := createOldRun(t, db.writer, "running")
		repo := uuid.New()
		execSQL(t, db.writer, `INSERT INTO public.repositories(id,provider,forge_host,forge_repo_id,display_name)
			VALUES ($1,'github','github.com','42',$2)`, repo, run.Repo)
		execSQL(t, db.writer, "UPDATE public.runs SET repository_id=$1 WHERE id=$2", repo, run.ID)
		run.RepositoryID = &repo
		crossReadRun(t, db, run)
		p := seedProbes(t, db.writer, run.ID, tip)
		before := checkInert(t, db, p, 139)
		if err := postgres.MigrateUp(db.dsn); err != nil {
			t.Fatal(err)
		}
		after := checkInert(t, db, p, tip)
		crossReadRun(t, db, run)
		// 0140 adds the stages trigger and 0141 adds the token check.
		// Neither may change previously committed rows or sequences.
		before.requireChanges(t, after, "catalog", "constraints", "dependencies", "schema_migrations", "triggers")
	})
	t.Run("tip-plus-one", func(t *testing.T) {
		db := newFixture(t)
		p := seedProbes(t, db.writer, createOldRun(t, db.writer, "failed").ID, tip)
		before := checkInert(t, db, p, tip)
		name := fmt.Sprintf("%04d_cutover_probe", tip+1)
		files[name+".up.sql"] = &fstest.MapFile{Data: []byte("CREATE TABLE public.cutover_probe (id integer)")}
		files[name+".down.sql"] = &fstest.MapFile{Data: []byte("DROP TABLE public.cutover_probe")}
		start := time.Now()
		if err := postgres.MigrateUpFS(files, db.dsn); err != nil {
			t.Fatal(err)
		}
		t.Logf("synthetic migration=%s", time.Since(start))
		if !value[bool](t, db.reader, "SELECT to_regclass('public.cutover_probe') IS NOT NULL") {
			t.Fatal("synthetic up missing sentinel")
		}
		before.requireChanges(t, checkInert(t, db, p, tip+1), "catalog", "dependencies", "schema_migrations")
		if err := downFromSource(files, db.dsn); err != nil {
			t.Fatal(err)
		}
		if value[bool](t, db.reader, "SELECT to_regclass('public.cutover_probe') IS NOT NULL") {
			t.Fatal("synthetic down retained sentinel")
		}
		after := checkInert(t, db, p, tip)
		before.requireChanges(t, after, "schema_migrations")
	})
	t.Run("defects", func(t *testing.T) {
		db := newFixture(t)
		for _, tc := range []struct{ name, change, want string }{
			{"version", "UPDATE public.schema_migrations SET version=version-1", "journal"},
			{"dirty", "UPDATE public.schema_migrations SET dirty=true", "journal"},
			{"empty", "DELETE FROM public.schema_migrations", "journal"},
			{"multiple", "INSERT INTO public.schema_migrations VALUES (138,false)", "journal"},
			{"seed", "DELETE FROM public.receipt_expiry_progress", "0136 TRUE/NULL seed"},
			{"tracker", `CREATE TRIGGER unexpected AFTER INSERT OR UPDATE ON public.runs
				FOR EACH ROW EXECUTE FUNCTION public.fishhawk_track_run_terminal_clock()`, "tracker attached"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				execSQL(t, db.writer, "BEGIN")
				defer execSQL(t, db.writer, "ROLLBACK")
				execSQL(t, db.writer, tc.change)
				if got := baselineProblem(t, db.writer, tip); got != tc.want {
					t.Fatalf("reported %q, want %q", got, tc.want)
				}
			})
		}
	})
}
