package receiptcutover

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"testing"
	"time"
)

// Characterize ineffective cancellation, not the outcome of a socket race.
// The deferred trigger is a test latch, not itself an irreversible operation.
// TestCutoverLostReply and TestCutoverTotalTimeout exercise the actual driver.
func TestCutoverLateCommit(t *testing.T) {
	db := newFixture(t)
	locks := expectedLocks(t, db)
	writer := waitingRun{oldRun: createOldRun(t, db.writer, "running")}
	holder := db.connect(t)
	execSQL(t, holder, `
		CREATE TABLE public.commit_latch (key bigint);
		CREATE FUNCTION public.wait_at_commit() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			PERFORM pg_catalog.pg_advisory_xact_lock(NEW.key);
			RETURN NULL;
		END $$;
		CREATE CONSTRAINT TRIGGER wait_at_commit AFTER INSERT ON public.commit_latch
			DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.wait_at_commit()`)
	const key int64 = -1
	_, release := peerTransaction(t, holder)
	execSQL(t, holder, "SELECT pg_advisory_xact_lock($1::bigint)", key)
	before := snapshot(t, db)
	total := cutoverWindow()
	a := timedDriver(t, db, 2*total, total)
	ctx, cancel := context.WithTimeout(t.Context(), 5*total)
	defer cancel()
	owner := lockedPreflight(t, db, a.claimFixture)
	s := owner.s
	ev := s.budget.acquisitionEvidence()
	requireLocks(t, db.reader, s.identity.PID, locks...)
	checked, err := s.preflight(owner.tx, a.src)
	if err != nil {
		t.Fatal(err)
	}
	// Pin the top-level transaction before installation. Its runs grant
	// cannot be released and reacquired within this transaction.
	var xid string
	if err := s.checkedStatement(checked.tx, func(ctx context.Context) error {
		return checked.tx.QueryRow(ctx, "INSERT INTO public.commit_latch VALUES ($1) RETURNING xmin::text", key).Scan(&xid)
	}); err != nil {
		t.Fatal(err)
	}
	writer.queue(t, ctx, db, db.reader, s.identity.PID, locks[2])
	offset := len(owner.queries)
	if err := checked.install(); err != nil {
		t.Fatal(err)
	}
	requireInstallTrace(t, &owner.sessionProbe, offset, installedQuery)

	boundary := len(owner.queries)
	commit := submitLatchedCommit(t, ctx, checked, 4*total)
	defer commit.join(t)
	defer release()
	wait := waitForLock(t, ctx, db.reader, holder.PgConn().PID(), "ExclusiveLock", commit.done)
	if wait.pid != s.identity.PID || wait.key != key || wait.mode != "ExclusiveLock" {
		t.Fatalf("wrong COMMIT latch wait: %+v", wait)
	}

	// Require the same uninterrupted writer wait behind the same
	// transaction twice. The reader never opens a protected heap.
	sample := func() time.Time {
		var since time.Time
		err := db.reader.QueryRow(ctx, `WITH locks AS MATERIALIZED (SELECT * FROM pg_catalog.pg_locks)
			SELECT w.waitstart FROM locks h JOIN locks w USING (database,locktype,relation)
			JOIN pg_catalog.pg_stat_activity a ON a.pid=h.pid AND a.datid=h.database
			WHERE a.datname=current_database() AND a.pid=$1 AND a.backend_start=$2
			  AND a.backend_xid::text=$3 AND a.state='active' AND a.query='COMMIT'
			  AND h.locktype='relation' AND h.relation=$4 AND h.granted AND h.mode='ShareRowExclusiveLock'
			  AND w.pid=$5 AND NOT w.granted AND w.mode='RowExclusiveLock'
			  AND h.pid=ANY(pg_catalog.pg_blocking_pids(w.pid))
			  AND $6=ANY(pg_catalog.pg_blocking_pids(h.pid))`,
			s.identity.PID, s.identity.BackendStart, xid, locks[2].relation,
			db.writer.PgConn().PID(), holder.PgConn().PID()).Scan(&since)
		if err != nil {
			t.Fatalf("missing COMMIT exclusion for pid=%d xid=%s: %v", s.identity.PID, xid, err)
		}
		return since
	}
	since := sample()
	submittedBy := time.Since(ev.Started)
	if !ev.Complete || ev.Elapsed <= 0 || ev.Elapsed >= submittedBy || submittedBy >= total {
		t.Fatalf("missing timely acquisition and COMMIT: %+v witnessed=%s total=%s", ev, submittedBy, total)
	}
	select {
	case <-s.budget.done:
		if s.budget.failure != errTotal {
			t.Fatalf("expected original total expiry, got %v", s.budget.failure)
		}
	case <-commit.done:
		t.Fatalf("COMMIT escaped the latch: %v", commit.err)
	case <-ctx.Done():
		t.Fatal("watchdog did not expire during COMMIT")
	}
	// The budget also charges wall time. Independently reach the original
	// monotonic deadline and timestamp BEFORE the confirming lock read.
	time.Sleep(time.Until(ev.Started.Add(total)))
	heldAt := time.Since(ev.Started)
	if heldAt < total || !sample().Equal(since) {
		t.Fatalf("writer exclusion not continuous through %s at %s", total, heldAt)
	}
	release()
	if err := commit.join(t); err != nil {
		t.Fatal(err)
	}
	owner.tx = nil
	s.close()
	requireSessionExit(t, db, s)
	requireLocks(t, db.reader, s.identity.PID)
	releasedBy := time.Since(ev.Started)
	t.Logf("owner=%d start=%s xid=%s runs=%d writer=%d acquired=%s in COMMIT by=%s total=%s held at=%s released by=%s",
		s.identity.PID, s.identity.BackendStart, xid, locks[2].relation, db.writer.PgConn().PID(),
		ev.Elapsed, submittedBy, total, heldAt, releasedBy)
	if owner.dials.Load() != 1 || !slices.Equal(owner.queries[boundary:], []string{refreshQuery, sessionQuery, "COMMIT"}) {
		t.Fatal("expected one owner and one COMMIT immediately after the fuse and cutoff checks")
	}
	writer.check(t, db, before, true)
	a.checkPublished(t, db, s.server.sample)
	if got := value[string](t, db.reader, "SELECT xmin::text FROM public.receipt_cutover_observation"); got != xid {
		t.Fatalf("observation xid=%s, witnessed %s", got, xid)
	}
	// A real commit after the deadline supplies no admission evidence.
	state, err := a.auth.ledger(nil)
	r := state.Consumed[a.want.ObservationID]
	if err != nil || !r.Consumed || !r.Unresolved || r.Attempt != a.want || state.Aborted[a.want.ObservationID] {
		t.Fatalf("late installation lost unresolved reservation: %v", err)
	}
	replayDenied(t, db, a, a.want.ObservationID)
}

// Outside driver.run only. Take ownership of the connection at the commit
// boundary so the original watchdog can expire but cannot interrupt this
// backend. Only the test uses the independent context and finite safety fuses.
func submitLatchedCommit(t *testing.T, ctx context.Context, c *checkedCutover, fuse time.Duration) *pendingSQL {
	t.Helper()
	b := c.session.budget
	b.mu.Lock()
	b.transport = nil
	b.mu.Unlock()
	ms := strconv.FormatInt(fuse.Milliseconds(), 10)
	if _, err := c.tx.Exec(ctx, refreshQuery, ms, ms, ms, ms); err != nil {
		t.Fatal(err)
	}
	row, err := readSession(ctx, c.tx)
	want := int32(fuse.Milliseconds())
	if err != nil || row.Waits != [4]int32{want, want, want, want} {
		t.Fatalf("missing finite COMMIT fuses: %v %v", row.Waits, err)
	}
	window := c.session.server
	if !row.Now.Valid || row.Now.Time.Before(window.sample) || !row.Now.Time.Before(window.cutoff) {
		t.Fatalf("outside original server window: %v", row.Now)
	}
	return startSQL(func() error {
		if _, err := b.installing(); err != nil {
			return err
		}
		tag, err := c.tx.Exec(ctx, "COMMIT")
		if err != nil || tag.String() != "COMMIT" {
			return fmt.Errorf("late COMMIT tag=%q error=%v", tag, err)
		}
		b.stop()
		if b.failure != errTotal {
			return fmt.Errorf("late reply lost watchdog expiry: %v", b.failure)
		}
		return nil
	})
}
