package receiptcutover

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
)

func cutoverWindow() time.Duration { return timescale.D(3 * time.Second) }

// Keep exactly one run. Capture its entire committed replacement, including
// xmin, from the queued UPDATE itself. No other difference in runs is allowed.
type waitingRun struct {
	oldRun
	write *pendingSQL
	image string
}

func (w *waitingRun) queue(t *testing.T, ctx context.Context, db *fixture, reader *pgx.Conn, pid uint32, lock lockSample) {
	t.Helper()
	ctx, cancel := context.WithCancel(ctx)
	w.write = startSQL(func() error {
		return db.writer.QueryRow(ctx, `UPDATE public.runs r SET state='failed' WHERE id=$1 AND state='running'
			RETURNING json_build_array(json_build_array(tableoid,xmin,r))::text, updated_at`, w.ID).Scan(&w.image, &w.UpdatedAt)
	})
	t.Cleanup(func() { cancel(); w.write.join(t) })
	wait := waitForLock(t, ctx, reader, pid, lock.mode, w.write.done)
	if wait.pid != db.writer.PgConn().PID() || wait.mode != "RowExclusiveLock" || wait.relation != lock.relation {
		t.Fatalf("wrong run writer or relation behind %d: %+v", pid, wait)
	}
}

func (w *waitingRun) check(t *testing.T, db *fixture, before dbSnapshot, installed bool) {
	t.Helper()
	if err := w.write.join(t); err != nil {
		t.Fatalf("queued transition failed: %v", err)
	}
	w.State = "failed"
	crossReadRun(t, db, w.oldRun)
	after := snapshot(t, db)
	if after["runs"] != w.image || before["runs"] == w.image {
		t.Fatal("durable runs differ from the one witnessed transition")
	}
	if installed {
		before.requireChanges(t, after, "constraints", "dependencies", "receipt_cutover_observation", "run_terminal_clocks", "runs", "triggers")
		if !value[bool](t, db.reader, `SELECT count(*)=1 AND bool_and(k.run_id=$1 AND k.xmin=r.xmin)
			FROM public.run_terminal_clocks k JOIN public.runs r ON r.id=k.run_id`, w.ID) {
			t.Fatal("queued transition did not commit its terminal clock")
		}
		return
	}
	before.requireChanges(t, after, "runs")
	if !after.empty("run_terminal_clocks") || !after.empty("receipt_cutover_observation") {
		t.Fatal("aborted cutover published a clock or observation")
	}
}

func timedDriver(t *testing.T, db *fixture, acquisition, total time.Duration) *driverTrial {
	t.Helper()
	a := newDriverTrial(t, db)
	a.want.Acquisition, a.want.Total = acquisition, total
	a.input.Acquisition, a.input.Total = acquisition.String(), total.String()
	a.authorize(t)
	if !cleanJournal(t, db.reader, int(a.want.Release.Migration)) {
		t.Fatal("expected a clean journal at the release tip")
	}
	return a
}

const lastHeapLock = "LOCK TABLE ONLY public.receipt_cutover_observation IN ACCESS EXCLUSIVE MODE"

// A server timeout can precede elapsed expiry (waits round down to ms).
// Observe the actual replies independently of the driver's outcome.
type timeoutTrace struct {
	*sessionProbe
	lock, rollback pgx.TraceQueryEndData
	inserted       chan struct{}
	resume         <-chan struct{}
	stop           <-chan struct{}
}

func (p *timeoutTrace) TraceQueryEnd(_ context.Context, _ *pgx.Conn, d pgx.TraceQueryEndData) {
	switch lastQuery(p.queries) {
	case lastHeapLock:
		p.lock = d
	case "rollback":
		p.rollback = d
	case insertObservation:
		if p.inserted != nil && d.Err == nil && d.CommandTag.String() == "INSERT 0 1" {
			close(p.inserted)
			select {
			case <-p.resume:
			case <-p.stop:
			}
		}
	}
}

// The slot covers the blocking t.Run call, including all child cleanups.
// Join even unselected calls before the parent returns.
func runTimeouts(n int, run func(int)) {
	slots := make(chan struct{}, 4)
	var group sync.WaitGroup
	for i := range n {
		slots <- struct{}{}
		group.Go(func() {
			defer func() { <-slots }()
			run(i)
		})
	}
	group.Wait()
}

type timeoutScenario struct {
	name string
	run  func(*testing.T)
}

func timeoutScenarios() []timeoutScenario {
	return []timeoutScenario{
		{"acquisition/deadline", func(t *testing.T) { blockLastHeap(t, false)(t) }},
		{"acquisition/tighter-lock-timeout", func(t *testing.T) { blockLastHeap(t, true)(t) }},
		{"total", func(t *testing.T) { waitAfterObservation(t, false) }},
		{"past-acquisition", func(t *testing.T) { waitAfterObservation(t, true) }},
	}
}

func TestCutoverTimeouts(t *testing.T) {
	cases := timeoutScenarios()
	var mu sync.Mutex
	var seen, active, peak int
	runTimeouts(len(cases), func(i int) {
		tc := cases[i]
		t.Run(tc.name, func(t *testing.T) {
			mu.Lock()
			seen++
			active++
			peak = max(peak, active)
			mu.Unlock()
			// Register first so the count includes dropping the clone.
			t.Cleanup(func() {
				mu.Lock()
				active--
				mu.Unlock()
			})
			tc.run(t)
		})
	})
	t.Logf("timeout cases=%d active=%d peak=%d", seen, active, peak)
	requireTimeoutCounts(t, active, peak)
}

func requireTimeoutCounts(t traceReporter, active, peak int) {
	t.Helper()
	if active != 0 || peak > 4 {
		t.Fatalf("timeout cases still active=%d peak=%d, want zero active and at most four live (see README.md timeout isolation)", active, peak)
	}
}

func TestCutoverTimeoutSchedule(t *testing.T) {
	t.Run("accounting", func(t *testing.T) {
		requireTimeoutCounts(t, 0, 0)
		requireTimeoutCounts(t, 0, 4)
		requireDiagnostic(t, "active=1", "peak=4", func(f traceReporter) { requireTimeoutCounts(f, 1, 4) })
		requireDiagnostic(t, "active=0", "peak=5", func(f traceReporter) { requireTimeoutCounts(f, 0, 5) })
	})
	t.Run("names", func(t *testing.T) {
		var names []string
		for _, tc := range timeoutScenarios() {
			names = append(names, tc.name)
		}
		want := []string{"acquisition/deadline", "acquisition/tighter-lock-timeout", "total", "past-acquisition"}
		if !slices.Equal(names, want) {
			t.Errorf("timeout scenarios %v, want %v (review README.md filter map and both selectors, late_commit_test.go)", names, want)
		}
	})
	t.Run("bound", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			release := make(chan struct{}, 1)
			done := make(chan struct{}, 1)
			var started, finished atomic.Int32
			go func() {
				runTimeouts(5, func(int) {
					started.Add(1)
					<-release // child cleanup still running
					finished.Add(1)
				})
				done <- struct{}{}
			}()
			for i := range 2 {
				synctest.Wait()
				if started.Load() != int32(4+i) || finished.Load() != int32(i) || len(done) != 0 {
					t.Errorf("after %d releases: started=%d finished=%d returned=%t, want four held (see README.md timeout isolation)",
						i, started.Load(), finished.Load(), len(done) != 0)
				}
				if i == 0 {
					release <- struct{}{}
				}
			}
			close(release)
			<-done
			if finished.Load() != 5 {
				t.Errorf("scheduler returned with %d finished, want five", finished.Load())
			}
		})
	})
}

func blockLastHeap(t *testing.T, serverFirst bool) func(*testing.T) {
	t.Helper()
	db := newFixture(t)
	reader := db.connect(t)
	locks := expectedLocks(t, db)
	writer := waitingRun{oldRun: createOldRun(t, db.writer, "running")}
	window := cutoverWindow()
	limit := window
	if serverFirst {
		limit = 3 * window
	}
	a := timedDriver(t, db, limit, 6*window)
	if serverFirst {
		a.dsn = migrationURL(t, db, "lock_timeout", strconv.FormatInt(window.Milliseconds(), 10))
	}
	trace := &timeoutTrace{sessionProbe: &a.sessionProbe}
	a.configure = func(cfg *pgx.ConnConfig) { cfg.Tracer = trace }
	before := snapshot(t, db)
	holder := db.connect(t)
	_, release := peerTransaction(t, holder)
	execSQL(t, holder, "SELECT * FROM public.receipt_cutover_observation")
	ctx, cancel := context.WithTimeout(t.Context(), 2*window)
	var r result
	var elapsed time.Duration
	call := startSQL(func() error {
		var err error
		r, err = a.run(ctx)
		elapsed = time.Since(r.Acquisition.Started)
		return err
	})
	t.Cleanup(func() { cancel(); call.join(t) })
	w := waitForLock(t, ctx, reader, holder.PgConn().PID(), "AccessShareLock", call.done)
	if w.lockSample != locks[5] {
		t.Fatalf("owner not waiting on the last heap: %+v", w)
	}
	requireLocks(t, reader, w.pid, locks[:5]...)
	writer.queue(t, ctx, db, reader, w.pid, locks[2])
	queued := time.Now()
	return func(t *testing.T) {
		err := call.join(t)
		if ctx.Err() != nil || r.PID != w.pid || r.Acquisition.Elapsed != 0 ||
			queued.Sub(r.Acquisition.Started) >= window || elapsed < window-time.Millisecond || elapsed >= 2*window {
			t.Fatalf("wrong acquisition stop: pid=%d elapsed=%s evidence=%+v err=%v", r.PID, elapsed, r.Acquisition, err)
		}
		refusalTrace(t, a, lastHeapLock, sessionQuery)
		a.checkExit(t, db, r, false, 0, 1)
		requireLocks(t, reader, holder.PgConn().PID(), lockSample{relation: locks[5].relation, mode: "AccessShareLock"})
		release()
		problem := "acquire: " + errAcquisition.Error()
		if serverFirst || !errors.Is(err, errAcquisition) {
			var pg *pgconn.PgError
			code := "55P03"
			if !serverFirst && errors.As(trace.lock.Err, &pg) && pg.Code == "57014" {
				code = "57014"
			}
			requireTimeoutCode(t, trace.lock.Err, "ERROR", code)
			problem = "acquire: cutover lock failed: " + lastHeapLock
		}
		if !serverFirst && trace.rollback.Err != nil {
			requireOutcome(t, r, err, unknown, problem+"\ncutover rollback unconfirmed")
		} else {
			if trace.rollback.Err != nil || trace.rollback.CommandTag.String() != "ROLLBACK" {
				t.Fatalf("missing positive rollback: %+v", trace.rollback)
			}
			requireOutcome(t, r, err, aborted, problem)
		}
		t.Logf("acquisition stop=%s outcome=%s cause=%v", elapsed, r.Outcome, err)
		writer.check(t, db, before, false)
	}
}

// budgetCharge adds up the budget's clock readings independently of the budget:
// the longer of the wall and the monotonic step at each one. The budget reads
// under its mutex and never again once it has failed, so sum is safe to use
// after the driver returned.
type budgetCharge struct {
	last clockSample
	sum  time.Duration
}

func chargeBudget(a *driverTrial) *budgetCharge {
	c, start := &budgetCharge{}, a.driver.start
	a.driver.start = func(ctx context.Context, v attempt) *budget {
		b := start(ctx, v)
		b.mu.Lock()
		defer b.mu.Unlock()
		c.last, c.sum = b.last, b.elapsed
		read := b.read
		b.read = func() clockSample {
			now := read()
			c.sum += max(now.instant.Sub(c.last.instant), now.wall.Sub(c.last.wall))
			c.last = now
			return now
		}
		return b
	}
	return c
}

// The lower bound of waitAfterObservation, without a database: a wall clock that
// runs slightly ahead ends the budget early in monotonic time and still meets
// it. A budget that ends before its total does not.
func TestCutoverBudgetCharge(t *testing.T) {
	const total = 3 * time.Second
	for _, tc := range []struct {
		name  string
		ahead time.Duration // wall gain per second
		early time.Duration
	}{
		{name: "wall ahead", ahead: time.Millisecond},
		{name: "ends early", early: time.Millisecond},
	} {
		budgetTrial(t, tc.name, func(t *testing.T) {
			a := &driverTrial{}
			a.driver.start = func(ctx context.Context, v attempt) *budget {
				v.Total -= tc.early
				start := time.Now()
				return startBudgetWithClock(ctx, v, func() clockSample {
					now := time.Now()
					gain := time.Duration(now.Sub(start).Seconds() * float64(tc.ahead))
					return clockSample{certain: true, instant: now, wall: now.Add(gain)}
				})
			}
			charge := chargeBudget(a)
			b := a.driver.start(t.Context(), attempt{Acquisition: 4 * total, Total: total})
			defer b.stop()
			<-b.done
			elapsed := time.Since(b.evidence.Started)
			if !errors.Is(b.failure, errTotal) || elapsed >= total || (charge.sum >= total) != (tc.early == 0) {
				t.Fatalf("elapsed=%s charged=%s total=%s err=%v", elapsed, charge.sum, total, b.failure)
			}
		})
	}
}

// Hold the successful INSERT reply on the client. In the positive control
// only acquisition expires. Otherwise wait for the watchdog to close
// the transport before returning control to the driver.
func waitAfterObservation(t *testing.T, pastAcquisition bool) {
	t.Helper()
	db := newFixture(t)
	reader := db.connect(t)
	locks := expectedLocks(t, db)
	writer := waitingRun{oldRun: createOldRun(t, db.writer, "running")}
	window := cutoverWindow()
	acquisition, total := 4*window, window
	if pastAcquisition {
		acquisition, total = total, acquisition
	}
	a := timedDriver(t, db, acquisition, total)
	var obs *receiptObsTrial
	if !pastAcquisition {
		obs = receiptObsFollow(t, db, a)
	}
	resume := make(chan struct{})
	trace := &timeoutTrace{sessionProbe: &a.sessionProbe, inserted: make(chan struct{}), resume: resume}
	a.configure = func(cfg *pgx.ConnConfig) { cfg.Tracer = trace }
	before := snapshot(t, db)
	lower := value[time.Time](t, reader, "SELECT clock_timestamp()")
	ctx, cancel := context.WithTimeout(t.Context(), 3*window)
	trace.stop = ctx.Done()
	charge := chargeBudget(a)
	var r result
	call := startSQL(func() error {
		var err error
		r, err = a.run(ctx)
		return err
	})
	defer call.join(t)
	defer cancel()
	select {
	case <-trace.inserted:
	case <-call.done:
		t.Fatalf("stopped before INSERT returned one observation: %s", a.completed.Load())
	case <-ctx.Done():
		t.Fatal("no observation reply")
	}
	ev := a.b.acquisitionEvidence()
	if !ev.Complete || ev.Elapsed <= 0 || ev.Elapsed >= window {
		t.Fatalf("observation without timely acquisition: %+v", ev)
	}
	checkGranted(t, reader, a.id.PID, true, locks)
	writer.queue(t, ctx, db, reader, a.id.PID, locks[2])
	if time.Since(ev.Started) >= window {
		t.Fatal("writer did not queue before expiry")
	}
	if pastAcquisition {
		select {
		case <-time.After(time.Until(ev.Started.Add(acquisition))):
		case <-call.done:
			t.Fatalf("stopped while holding INSERT: %s", a.completed.Load())
		}
		checkGranted(t, reader, a.id.PID, true, locks)
	} else {
		pause := obs.stall(t)
		obs.outstanding(t, pause, reader)
		if a.closes.Load() != 0 || time.Since(ev.Started) >= window {
			t.Fatal("observer read started too late to witness watchdog expiry")
		}
		select {
		case <-a.b.done:
			if a.closes.Load() != 1 || !errors.Is(a.b.failure, errTotal) {
				t.Fatalf("missing independent total expiry: closes=%d err=%v", a.closes.Load(), a.b.failure)
			}
		case <-ctx.Done():
			t.Fatal("watchdog did not stop stalled installation")
		}
		obs.outstanding(t, pause, reader)
		pause.resume <- nil
		if err := pause.call.join(t); err != nil {
			t.Fatal(err)
		}
	}
	close(resume)
	err := call.join(t)
	elapsed := time.Since(ev.Started)
	// The budget charges the longer of wall and monotonic time at every reading,
	// so it may expire a little before elapsed, which is monotonic, reaches the
	// total (#6644). Hold it to what its own readings add up to.
	reached := elapsed
	if !pastAcquisition {
		reached = charge.sum
	}
	if r.Acquisition != ev || ctx.Err() != nil || reached < window || elapsed >= 3*window {
		t.Fatalf("lost acquisition or wrong stop time: elapsed=%s charged=%s evidence=%+v err=%v", elapsed, charge.sum, r.Acquisition, err)
	}
	t.Logf("acquired=%s returned=%s outcome=%s", ev.Elapsed, elapsed, r.Outcome)
	if pastAcquisition {
		requireOutcome(t, r, err, committed, "")
		refusalTrace(t, a, "COMMIT", sessionQuery)
		a.checkExit(t, db, r, true, 1, 0)
		a.checkPublished(t, db, lower)
	} else {
		requireOutcome(t, r, err, unknown, "install: "+errTotal.Error()+"\ncutover rollback unconfirmed")
		refusalTrace(t, a, insertObservation, sessionQuery)
		a.checkExit(t, db, r, true, 0, 1)
		ev := finishReceiptObserver(obs.o, obs.binding, receiptObsTerminal{result: r})
		obs.check(t, db, a, r, ev, receiptObsMissing)
		if trace.rollback.Err == nil {
			t.Fatal("unknown despite successful rollback")
		}
	}
	writer.check(t, db, before, pastAcquisition)
}
