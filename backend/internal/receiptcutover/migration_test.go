package receiptcutover

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kuhlman-labs/fishhawk/backend/internal/postgres"
	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
)

// Keep sentinels outside public so the entire public snapshot (except the
// journal) can be compared across a migration. Record what the up itself
// saw, including the PID that got past the migration lock.
func nextMigration(t *testing.T, latch string) (fstest.MapFS, int) {
	t.Helper()
	files, tip := migrationSource(t)
	name := fmt.Sprintf("%04d_first", tip+1)
	files[name+".up.sql"] = &fstest.MapFile{Data: []byte(latch + `
		CREATE SCHEMA cutover_next;
		CREATE TABLE cutover_next.first_step AS SELECT pg_backend_pid() AS pid,
			current_setting('lock_timeout') AS lock_limit, current_setting('statement_timeout') AS statement_limit,
			(SELECT count(*) FROM public.receipt_cutover_observation) AS observations,
			(SELECT count(*) FROM pg_trigger WHERE tgrelid='public.runs'::regclass AND tgname='track_terminal') AS trackers`)}
	files[name+".down.sql"] = &fstest.MapFile{Data: []byte("DROP TABLE cutover_next.first_step; DROP SCHEMA cutover_next")}
	return files, tip
}

func TestCutoverMigrationOrder(t *testing.T) {
	t.Run("migration-first", migrationFirst)
	t.Run("cutover-first", cutoverFirst)
}

const migratorName = "cutover_migration_order"

// pgx5 Open takes the key in ensureVersionTable before Migrate.lock's
// separate 15s timer exists. Keep these connection fuses fixed even at
// scale 5, with headroom beyond the maximum deliberate overlap.
func orderedMigration(t *testing.T, db *fixture, files fstest.MapFS) func() error {
	t.Helper()
	dsn := migrationURL(t, db, "application_name", migratorName,
		"connect_timeout", "12", "lock_timeout", "12s", "statement_timeout", "12s")
	return func() error { return postgres.MigrateUpFS(files, dsn) }
}

func checkMigrated(t *testing.T, db *fixture, version int, pid uint32, installed int) {
	t.Helper()
	if !cleanJournal(t, db.reader, version) || !value[bool](t, db.reader, `SELECT count(*)=1 AND
		bool_and(pid=$1 AND lock_limit='12s' AND statement_limit='12s' AND observations=$2 AND trackers=$2)
		FROM cutover_next.first_step`, pid, installed) {
		t.Fatalf("expected clean %d and migration PID %d observing %d cutovers with fixed startup limits", version, pid, installed)
	}
}

// The deadline releases the blocker independently of both the observer
// and the waiter. Include startup and the last passive sample in the cap.
// The peer rollback and channel close are both safe to repeat.
func witnessOverlap(t *testing.T, reader *pgx.Conn, blocker uint32, key lockSample, release func(),
	waiter func() error, version int, dirty bool) (uint32, error) {
	t.Helper()
	xmin := value[string](t, reader, `SELECT xmin::text FROM public.schema_migrations WHERE version=$1 AND dirty=$2`, version, dirty)
	limit := min(timescale.D(5*time.Second), 8*time.Second)
	start := time.Now()
	ctx, cancel := context.WithDeadline(t.Context(), start.Add(limit))
	defer cancel()
	stop := context.AfterFunc(ctx, release)
	defer stop()
	call := startSQL(waiter)
	defer call.join(t)
	defer release()
	w := waitForLock(t, ctx, reader, blocker, key.mode, call.done)
	migrator := w.pid
	phase := "pgx5 Open/ensureVersionTable (inferred from golang-migrate v4.20.1 call order)"
	if dirty {
		migrator = blocker
		phase = "cutover behind Migrate.lock during up"
	}
	var intact bool
	err := reader.QueryRow(ctx, `SELECT
		(SELECT count(*)=1 AND bool_and(version=$1 AND dirty=$2 AND xmin::text=$3) FROM public.schema_migrations)
		AND to_regnamespace('cutover_next') IS NULL
		AND EXISTS (SELECT FROM pg_stat_activity WHERE pid=$4 AND datname=current_database()
			AND application_name=$5 AND state='active' AND wait_event='advisory')
		AND $6::int=ANY(pg_blocking_pids($7::int))`,
		version, dirty, xmin, migrator, migratorName, blocker, w.pid).Scan(&intact)
	release()
	elapsed := time.Since(start)
	if err != nil || !intact || w.lockSample != key || elapsed >= limit || ctx.Err() != nil {
		t.Fatalf("missing %s exclusion within %s: wait=%+v want=%+v intact=%t elapsed=%s err=%v",
			phase, limit, w, key, intact, elapsed, err)
	}
	t.Logf("%s migrator=%d journal=%d dirty=%t xmin=%s sentinel absent overlap=%s cap=%s",
		phase, migrator, version, dirty, xmin, elapsed, limit)
	return w.pid, call.join(t)
}

func migrationFirst(t *testing.T) {
	files, tip := nextMigration(t, "SELECT pg_advisory_xact_lock(-1::bigint);")
	db := newFixture(t)
	migrate := orderedMigration(t, db, files)
	a := timedDriver(t, db, 4*cutoverWindow(), 8*cutoverWindow())
	reader := db.connect(t) // the independent owner verifier uses db.reader
	key := expectedLocks(t, db)[0]
	before := snapshot(t, db)
	_, release := peerTransaction(t, db.writer)
	execSQL(t, db.writer, "SELECT pg_advisory_xact_lock(-1::bigint)")
	ctx, cancel := context.WithTimeout(t.Context(), cutoverWindow())
	defer cancel()
	up := startSQL(migrate)
	defer up.join(t)
	defer release()
	latch := waitForLock(t, ctx, reader, db.writer.PgConn().PID(), "ExclusiveLock", up.done)
	if latch.lockSample != (lockSample{key: -1, mode: "ExclusiveLock"}) {
		t.Fatalf("wrong synthetic up latch: %+v", latch)
	}
	var r result
	pid, err := witnessOverlap(t, reader, latch.pid, key, release, func() error {
		var runErr error
		r, runErr = a.run(t.Context())
		return runErr
	}, tip+1, true)
	if errUp := up.join(t); errUp != nil {
		t.Fatal(errUp)
	}
	checkMigrated(t, db, tip+1, latch.pid, 0)
	if r.PID != pid || a.auth.reads.Load() != 1 {
		t.Fatalf("waiting owner %d did not recheck after migration", pid)
	}
	refusalTrace(t, a, journalQuery, sessionQuery)
	a.checkExit(t, db, r, true, 0, 1)
	before.requireChanges(t, snapshot(t, db), "schema_migrations")
	requireOutcome(t, r, err, aborted, "preflight: "+wantJournal)
}

func cutoverFirst(t *testing.T) {
	files, tip := nextMigration(t, "")
	db := newFixture(t)
	migrate := orderedMigration(t, db, files)
	a := newDriverTrial(t, db)
	locks := expectedLocks(t, db)
	before := snapshot(t, db)
	lower := value[time.Time](t, db.reader, "SELECT clock_timestamp()")
	ready, gate := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	a.afterQuery = func() {
		n := len(a.queries)
		if n >= 2 && a.queries[n-2] == installedQuery && a.queries[n-1] == refreshQuery {
			close(ready)
			<-gate
		}
	}
	var r result
	owner := startSQL(func() error {
		var err error
		r, err = a.run(t.Context())
		return err
	})
	defer owner.join(t)
	defer release()
	select {
	case <-ready:
	case <-owner.done:
		t.Fatalf("owner returned before commit boundary: %v", owner.err)
	case <-time.After(2 * cutoverWindow()):
		t.Fatal("owner did not reach commit boundary")
	}
	checkGranted(t, db.reader, a.id.PID, true, locks)
	pid, err := witnessOverlap(t, db.reader, a.id.PID, locks[0], release, migrate, tip, false)
	if err != nil {
		t.Fatal(err)
	}
	ownerErr := owner.join(t)
	requireOutcome(t, r, ownerErr, committed, "")
	refusalTrace(t, a, "COMMIT", sessionQuery)
	a.checkExit(t, db, r, true, 1, 0)
	a.checkPublished(t, db, lower)
	checkMigrated(t, db, tip+1, pid, 1)
	before.requireChanges(t, snapshot(t, db), "constraints", "dependencies", "receipt_cutover_observation", "schema_migrations", "triggers")
}
