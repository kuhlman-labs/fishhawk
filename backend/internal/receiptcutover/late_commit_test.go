package receiptcutover

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
)

// Characterize ineffective cancellation, not the outcome of a socket race.
// The deferred trigger is a test latch, not itself an irreversible operation.
// TestCutoverLostReply and TestCutoverTimeouts/total exercise the actual driver.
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
	obs, accepted := receiptObsPrepare(t, db, a)
	ctx, cancel := context.WithTimeout(t.Context(), 5*total)
	deadline, _ := ctx.Deadline()
	defer cancel()
	owner := lockedPreflight(t, db, a.claimFixture)
	s := owner.s
	ev := s.budget.acquisitionEvidence()
	obs.ready <- receiptObsHandoff{receiptObsBinding{*accepted, s.identity, ev.Started}, receiptObsLiveClock(ev.Started).read().clockSample}
	obs.open(t)
	lead := ev.Started.Sub(deadline.Add(-5 * total))
	if lead < 0 || lead >= total || !ev.Started.Before(owner.firstDial) {
		t.Fatalf("context lead=%s epoch=%v dial=%v", lead, ev.Started, owner.firstDial)
	}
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
	if err := owner.recordInstall(checked.install()); err != nil {
		t.Fatal(owner.installation)
	}
	requireInstallTrace(t, &owner.sessionProbe, offset, installedQuery, owner.installation)

	boundary := len(owner.queries)
	commit := submitLatchedCommit(t, ctx, checked, 4*total)
	t.Cleanup(func() {
		if t.Failed() {
			select {
			case <-commit.done:
				t.Logf("latched COMMIT: %s", trialCompletion{commit.outcome, commit.err, owner.clock.diagnostic(s.budget)})
			default:
				t.Log("latched COMMIT still pending")
			}
		}
	})
	defer commit.join(t)
	defer release()
	wait := waitForLock(t, ctx, db.reader, holder.PgConn().PID(), "ExclusiveLock", commit.done)
	if wait.pid != s.identity.PID || wait.key != key || wait.mode != "ExclusiveLock" {
		t.Fatalf("wrong COMMIT latch wait: %+v", wait)
	}

	// Require the same uninterrupted writer wait behind the same
	// transaction twice. The reader never opens a protected heap.
	type witness struct {
		since    time.Time
		database uint32
		virtual  string
	}
	sample := func() witness {
		var w witness
		err := db.reader.QueryRow(ctx, `WITH locks AS MATERIALIZED (SELECT * FROM pg_catalog.pg_locks)
			SELECT w.waitstart, h.database, h.virtualtransaction FROM locks h JOIN locks w USING (database,locktype,relation)
			JOIN pg_catalog.pg_stat_activity a ON a.pid=h.pid AND a.datid=h.database
			WHERE a.datname=current_database() AND a.pid=$1 AND a.backend_start=$2
			  AND a.backend_xid::text=$3 AND a.state='active' AND a.query='COMMIT'
			  AND h.locktype='relation' AND h.relation=$4 AND h.granted AND h.mode='ShareRowExclusiveLock'
			  AND w.pid=$5 AND NOT w.granted AND w.mode='RowExclusiveLock'
			  AND h.pid=ANY(pg_catalog.pg_blocking_pids(w.pid))
			  AND $6=ANY(pg_catalog.pg_blocking_pids(h.pid))`,
			s.identity.PID, s.identity.BackendStart, xid, locks[2].relation,
			db.writer.PgConn().PID(), holder.PgConn().PID()).Scan(&w.since, &w.database, &w.virtual)
		if err != nil {
			t.Fatalf("missing COMMIT exclusion for pid=%d xid=%s: %v", s.identity.PID, xid, err)
		}
		return w
	}
	live := sample()
	submittedBy := time.Since(ev.Started)
	if !ev.Complete || ev.Elapsed <= 0 || ev.Elapsed >= submittedBy || submittedBy >= total {
		t.Fatalf("missing timely acquisition and COMMIT: %+v witnessed=%s total=%s", ev, submittedBy, total)
	}
	grant := receiptObsGrant{
		backend: receiptObsBackend{s.identity.PID, live.database, s.identity.SessionUser, s.identity.BackendStart.UTC()},
		lock: receiptObsLock{pid: s.identity.PID, kind: "relation", database: live.database, relation: locks[2].relation,
			mode: locks[2].mode, granted: true, virtual: live.virtual},
		xid: xid,
	}
	if err := sampleReceiptObserver(obs.o); err != nil {
		t.Fatal(err)
	}
	first := obs.o.held
	if first.grant != grant || first.confirmed || first.firstUpper < submittedBy || first.firstUpper >= total {
		t.Fatalf("first runs grant=%+v upper=%s submitted by=%s total=%s", first.grant, first.firstUpper, submittedBy, total)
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
	time.Sleep(time.Until(ev.Started.Add(total + timescale.D(100*time.Millisecond))))
	heldAt := time.Since(ev.Started)
	if heldAt < total || sample() != live {
		t.Fatalf("writer exclusion not continuous through %s at %s", total, heldAt)
	}
	// The confirming activity statement follows two inventory stamps.
	n := len(obs.stamps) + 2
	if err := sampleReceiptObserver(obs.o); err != nil {
		t.Fatal(err)
	}
	held := obs.o.held
	confirmed := time.Since(ev.Started)
	if !held.confirmed || held.grant != grant || held.firstUpper != first.firstUpper ||
		held.confirmingLower < total || held.confirmingLower > confirmed || confirmed >= 2*total {
		t.Fatalf("confirmation=%t lower=%s total=%s completed=%s grant=%+v", held.confirmed, held.confirmingLower, total, confirmed, held.grant)
	}
	obs.checkLower(t, n, held.confirmingLower)
	release()
	unlatched := time.Since(ev.Started)
	if err := commit.join(t); err != nil {
		t.Fatal(err)
	}
	joined := time.Since(ev.Started)
	owner.tx = nil
	armed := commit.armed.Sub(ev.Started)
	t.Logf("context lead=%s fuse arm=%s fuse=%s confirmed=%s unlatched=%s joined=%s", lead, armed, 4*total, confirmed, unlatched, joined)
	if armed <= 0 || armed >= submittedBy || unlatched >= 3*total || joined >= 3*total || joined >= armed+4*total || ctx.Err() != nil {
		t.Fatal("late COMMIT outside original test fuses")
	}
	terminal := receiptObsTerminal{result{commit.outcome, s.identity.PID, s.identity.BackendStart, ev}, owner.observed}
	a.checkPublished(t, db, s.server.sample)
	requireLocks(t, db.reader, s.identity.PID, locks[0])
	pending := finishReceiptObserver(obs.o, obs.binding, terminal)
	if terminal.result.Outcome != committed || !pending.pending || pending.released || pending.held != held ||
		slices.Contains(obs.probe.queries, receiptObsVisibilitySQL) || slices.Contains(obs.probe.queries, receiptObsObservationSQL) {
		t.Fatalf("tag outcome=%q pending=%t released=%t observer queries=%d", terminal.result.Outcome, pending.pending, pending.released, len(obs.probe.queries))
	}
	t.Logf("pending before close with migration key=%d and visible observation", locks[0].key)
	s.close()
	requireSessionExit(t, db, s)
	requireLocks(t, db.reader, s.identity.PID)
	releasedBy := receiptObsExit(t, db.reader, s.identity.PID, ev.Started)
	final := finishReceiptObserver(obs.o, obs.binding, terminal)
	finished := time.Since(ev.Started)
	obs.gaps(t)
	if !final.released || final.pending || final.held != held || final.binding != obs.binding ||
		final.readback.status != receiptObsMatched || final.readback.xmin != xid ||
		terminal.inserted.IsZero() || !final.readback.row.Observed.Equal(terminal.inserted) ||
		final.releaseUpper < releasedBy || final.releaseUpper < held.confirmingLower || finished >= 4*total || ctx.Err() != nil {
		t.Fatalf("final released=%t readback=%s xmin=%q exit=%s upper=%s finished=%s", final.released, final.readback.status, final.readback.xmin, releasedBy, final.releaseUpper, finished)
	}
	t.Logf("first upper=%s confirming lower=%s release upper=%s finished=%s status=%s", held.firstUpper, held.confirmingLower, final.releaseUpper, finished, final.readback.status)
	t.Logf("owner=%d start=%s xid=%s runs=%d writer=%d acquired=%s in COMMIT by=%s total=%s held at=%s released by=%s",
		s.identity.PID, s.identity.BackendStart, xid, locks[2].relation, db.writer.PgConn().PID(),
		ev.Elapsed, submittedBy, total, heldAt, releasedBy)
	if owner.dials.Load() != 1 || owner.closes.Load() != 1 || a.auth.claims.Load() != 1 || a.auth.reads.Load() != 1 || a.proofs != 2 || !slices.Equal(owner.queries[boundary:], []string{refreshQuery, sessionQuery, "COMMIT"}) {
		t.Fatal("expected one owner and one COMMIT immediately after the fuse and cutoff checks")
	}
	writer.check(t, db, before, true)
	if got := value[string](t, db.reader, "SELECT xmin::text FROM public.receipt_cutover_observation"); got != xid {
		t.Fatalf("observation xid=%s, witnessed %s", got, xid)
	}
	// A real commit after the deadline supplies no admission evidence.
	state, err := a.auth.ledger(nil)
	r := state.Consumed[a.want.ObservationID]
	if err != nil || r != final.binding.reservation || !r.Consumed || !r.Unresolved || r.Attempt != a.want || state.Aborted[a.want.ObservationID] {
		t.Fatalf("late installation lost unresolved reservation: %v", err)
	}
	replayDenied(t, db, a, a.want.ObservationID)
}

func (trial *receiptObsTrial) checkLower(t *testing.T, n int, lower time.Duration) {
	t.Helper()
	var divergence time.Duration
	for i, next := range trial.stamps[1 : n+1] {
		prev := trial.stamps[i]
		divergence += max(0, next.instant.Sub(prev.instant)-next.wall.Sub(prev.wall))
	}
	elapsed := trial.stamps[n].instant.Sub(trial.binding.started)
	floor := elapsed - divergence - time.Duration(n)*2*time.Millisecond
	t.Logf("pre-confirmation N=%d D=%s monotonic=%s floor=%s", n, divergence, elapsed, floor)
	if n > 32 || lower < floor || lower > elapsed {
		t.Fatalf("confirmation lower=%s outside [%s,%s] N=%d", lower, floor, elapsed, n)
	}
}

type latchedCommit struct {
	*pendingSQL
	armed   time.Time
	outcome outcome
}

// Outside driver.run only. Take ownership of the connection at the commit
// boundary so the original watchdog can expire but cannot interrupt this
// backend. Only the test uses the independent context and finite safety fuses.
func submitLatchedCommit(t *testing.T, ctx context.Context, c *checkedCutover, fuse time.Duration) *latchedCommit {
	t.Helper()
	b := c.session.budget
	b.mu.Lock()
	b.transport = nil
	b.mu.Unlock()
	ms := strconv.FormatInt(fuse.Milliseconds(), 10)
	commit := &latchedCommit{armed: time.Now(), outcome: unknown}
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
	commit.pendingSQL = startSQL(func() error {
		if _, err := b.installing(); err != nil {
			return err
		}
		tag, err := c.tx.Exec(ctx, "COMMIT")
		if err != nil || tag.String() != "COMMIT" {
			return fmt.Errorf("late COMMIT tag=%q error=%v", tag, err)
		}
		commit.outcome = committed
		b.stop()
		if b.failure != errTotal {
			return fmt.Errorf("late reply lost watchdog expiry: %v", b.failure)
		}
		return nil
	})
	return commit
}
