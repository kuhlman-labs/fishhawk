package server

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
)

// holdSweepCountEvaluate replaces the sweep's per-run evaluation with a
// counter that delegates to the real evaluator, and optionally runs extra (a
// stand-in for a release the shared evaluator commits).
func holdSweepCountEvaluate(t *testing.T, extra func(runID uuid.UUID)) map[uuid.UUID]int {
	t.Helper()
	var mu sync.Mutex
	calls := map[uuid.UUID]int{}
	prev := holdSweepEvaluate
	holdSweepEvaluate = func(s *Server, ctx context.Context, runID uuid.UUID) (*runDispatchHoldPayload, error) {
		mu.Lock()
		calls[runID]++
		mu.Unlock()
		if extra != nil {
			extra(runID)
		}
		return prev(s, ctx, runID)
	}
	t.Cleanup(func() { holdSweepEvaluate = prev })
	return calls
}

// S1 (R6): a watch episode older than any window is still swept: 600 newer
// operator set rows on other runs land after it, and one tick delivers its
// notice.
func TestHoldSweep_CoversRowsOlderThanAnyWindow(t *testing.T) {
	f := newHoldNoticeFixture(t)
	target := f.newRun()
	f.aud.seed(t, target.ID, CategoryRunDispatchHoldSet, f.clock().Add(-48*time.Hour), "watch/o/r", holdNoticeWatchSet("r", "campaign:c", 60, nil))
	for i := 0; i < 600; i++ {
		f.aud.seed(t, uuid.New(), CategoryRunDispatchHoldSet, f.clock(), "github:op", map[string]any{"action": "set", "reason": "r", "actor": "github:op"})
	}
	f.s.sweepWatchHolds(context.Background(), newHoldSweepState())
	if p := holdNoticePhases(f.aud.rows(target.ID, CategoryRunDispatchHoldNotice)); p["sent/operator"] != 1 {
		t.Errorf("old episode's notice rows = %v, want one sent", p)
	}
}

// S2 (R6): a TERMINAL run with an expired-release row and a failed notice is
// retried by one tick. The run's terminal instant comes from the fixture
// clock, not seedRun's wall-clock UpdatedAt: the delay evaluator caps a
// terminal run's episode at UpdatedAt, so a wall-clock instant past the
// release would count a full threshold of delay and add an escalation send.
func TestHoldSweep_TerminalRunOutstandingNoticeRetried(t *testing.T) {
	f := newHoldNoticeFixture(t)
	r := f.newRun()
	f.rr.mu.Lock()
	r.State, r.UpdatedAt = "cancelled", f.clock().Add(-90*time.Minute)
	f.rr.mu.Unlock()
	set := f.aud.seed(t, r.ID, CategoryRunDispatchHoldSet, f.clock().Add(-2*time.Hour), "watch/o/r", holdNoticeWatchSet("r", "campaign:c", 60, nil))
	rel := f.aud.seed(t, r.ID, CategoryRunDispatchHoldCleared, f.clock().Add(-time.Hour), runDispatchHoldSystemActor,
		holdNoticeClear(set.Sequence, "expired", runDispatchHoldSystemActor, dispatchHoldReleaseExpired))
	for _, act := range []int64{set.Sequence, rel.Sequence} {
		c := f.aud.seed(t, r.ID, CategoryRunDispatchHoldNotice, f.clock().Add(-time.Hour), runDispatchHoldSystemActor,
			dispatchHoldNoticePayload{Phase: holdNoticePhaseClaimed, ActSequence: act, Recipient: holdNoticeRecipientOperator, Attempt: 1})
		f.aud.seed(t, r.ID, CategoryRunDispatchHoldNotice, f.clock().Add(-time.Hour), runDispatchHoldSystemActor,
			dispatchHoldNoticePayload{Phase: holdNoticePhaseFailed, ActSequence: act, Recipient: holdNoticeRecipientOperator, ClaimSequence: c.Sequence, ErrorClass: "send_failed"})
	}
	f.s.sweepWatchHolds(context.Background(), newHoldSweepState())
	if p := holdNoticePhases(f.aud.rows(r.ID, CategoryRunDispatchHoldNotice)); p["sent/operator"] != 2 {
		t.Errorf("terminal run notice rows = %v, want both obligations sent", p)
	}
	if n := len(f.sender.all()); n != 2 {
		t.Errorf("crew sends = %d, want 2", n)
	}
}

// S3: the sweep escalates a crossed delay with no client read of any held run
// (no handler is called; the tick alone).
func TestHoldSweep_EscalatesWithoutTraffic(t *testing.T) {
	f := newHoldNoticeFixture(t)
	a := f.newRun()
	holdDelaySeedEpisode(t, f, a.ID, "campaign:c", 60, f.clock().Add(-3*time.Hour), 70*time.Minute)
	tick := f.s.sweepWatchHolds(context.Background(), newHoldSweepState())
	if tick.KeysEvaluated != 1 || len(holdDelayEscalations(f)) != 1 {
		t.Errorf("tick = %+v escalations = %d; want one key evaluated and one escalation", tick, len(holdDelayEscalations(f)))
	}
}

// S4: rows of every account are swept, and each key is evaluated in its own
// account's partition.
func TestHoldSweep_CrossAccountRows(t *testing.T) {
	f := newHoldNoticeFixture(t)
	a, b := f.newRun(), f.newRun()
	accA, accB := uuid.New(), uuid.New()
	for _, c := range []struct {
		run *uuid.UUID
		acc uuid.UUID
	}{{&a.ID, accA}, {&b.ID, accB}} {
		e := holdDelaySeedEpisode(t, f, *c.run, "campaign:c", 60, f.clock().Add(-3*time.Hour), 70*time.Minute)
		f.aud.mu.Lock()
		acc := c.acc
		e.AccountID = &acc
		f.aud.mu.Unlock()
	}
	tick := f.s.sweepWatchHolds(context.Background(), newHoldSweepState())
	if tick.RunsEvaluated != 2 || tick.KeysEvaluated != 2 {
		t.Errorf("tick = %+v, want both accounts' runs and keys", tick)
	}
	if n := len(holdDelayEscalations(f)); n != 2 {
		t.Errorf("escalations = %d, want one per account's key", n)
	}
}

// S5: a settled run is not re-read; a new set row on it unsettles it.
func TestHoldSweep_SettledRunSkippedUntilNewSet(t *testing.T) {
	f := newHoldNoticeFixture(t)
	r := f.newRun()
	set := f.aud.seed(t, r.ID, CategoryRunDispatchHoldSet, f.clock(), "watch/o/r", holdNoticeWatchSet("r", "campaign:c", 60, nil))
	f.aud.seed(t, r.ID, CategoryRunDispatchHoldCleared, f.clock(), "watch/o/r", holdNoticeClear(set.Sequence, "done", "watch/o/r", ""))
	calls := holdSweepCountEvaluate(t, nil)
	st := newHoldSweepState()
	f.s.sweepWatchHolds(context.Background(), st)
	f.advance(time.Minute)
	f.s.sweepWatchHolds(context.Background(), st)
	if calls[r.ID] != 1 {
		t.Fatalf("settled run evaluated %d times over two ticks, want 1", calls[r.ID])
	}
	f.aud.seed(t, r.ID, CategoryRunDispatchHoldSet, f.clock(), "watch/o/r", holdNoticeWatchSet("r2", "campaign:c", 60, nil))
	f.s.sweepWatchHolds(context.Background(), st)
	if calls[r.ID] != 2 {
		t.Errorf("a new set row did not unsettle the run: %d evaluations, want 2", calls[r.ID])
	}
}

// Q1 (expiry): a run examined BEFORE its expiry is settled only until that
// expiry; once the clock passes it the next tick re-evaluates the run, and the
// release the shared evaluator commits there is noticed in the same tick.
// (The stand-in below commits the release; the evaluator's own expiry branch
// is slice 3's and is pinned there.)
func TestHoldSweep_SettledUntilExpiryThenReleased(t *testing.T) {
	f := newHoldNoticeFixture(t)
	r := f.newRun()
	exp := f.clock().Add(30 * time.Minute)
	set := f.aud.seed(t, r.ID, CategoryRunDispatchHoldSet, f.clock(), "watch/o/r", holdNoticeWatchSet("r", "campaign:c", 600, map[string]any{"expires_at": exp}))
	released := false
	calls := holdSweepCountEvaluate(t, func(runID uuid.UUID) {
		if runID == r.ID && !f.clock().Before(exp) && !released {
			released = true
			f.aud.seed(t, r.ID, CategoryRunDispatchHoldCleared, f.clock(), runDispatchHoldSystemActor,
				holdNoticeClear(set.Sequence, "expired", runDispatchHoldSystemActor, dispatchHoldReleaseExpired))
		}
	})
	st := newHoldSweepState()
	f.s.sweepWatchHolds(context.Background(), st)
	f.advance(10 * time.Minute)
	f.s.sweepWatchHolds(context.Background(), st)
	if calls[r.ID] != 1 {
		t.Fatalf("before expiry: %d evaluations, want 1 (settled until expiry)", calls[r.ID])
	}
	f.advance(25 * time.Minute) // past expiry
	f.s.sweepWatchHolds(context.Background(), st)
	if calls[r.ID] != 2 || !released {
		t.Fatalf("after expiry: %d evaluations, released %v; want the next tick to re-evaluate and release", calls[r.ID], released)
	}
	if p := holdNoticePhases(f.aud.rows(r.ID, CategoryRunDispatchHoldNotice)); p["sent/operator"] != 2 {
		t.Errorf("notice rows = %v, want the set and the expiry release noticed", p)
	}
}

// Q1 (delay): a key examined BEFORE its threshold is crossed escalates on the
// first tick after the projected crossing, not never.
func TestHoldSweep_DelayThresholdCrossedAfterFirstExamination(t *testing.T) {
	f := newHoldNoticeFixture(t)
	a := f.newRun()
	f.aud.seed(t, a.ID, CategoryRunDispatchHoldSet, f.clock().Add(-40*time.Minute), "watch/o/r", holdNoticeWatchSet("r", "campaign:c", 60, nil))
	st := newHoldSweepState()
	f.s.sweepWatchHolds(context.Background(), st)
	if n := len(holdDelayEscalations(f)); n != 0 {
		t.Fatalf("escalated below threshold: %d", n)
	}
	f.advance(10 * time.Minute) // 50 minutes: still below; the key stays cached
	if tick := f.s.sweepWatchHolds(context.Background(), st); tick.KeysSkipped != 1 {
		t.Errorf("tick before the crossing = %+v, want the key skipped", tick)
	}
	f.advance(11 * time.Minute) // 61 minutes
	f.s.sweepWatchHolds(context.Background(), st)
	if n := len(holdDelayEscalations(f)); n != 1 {
		t.Errorf("escalations after the crossing = %d, want 1", n)
	}
}

// A listing failure skips the tick and changes nothing.
func TestHoldSweep_ListingFailureSkipsTick(t *testing.T) {
	f := newHoldNoticeFixture(t)
	f.s.cfg.AuditRepo = &holdSweepFailingList{f.aud}
	if tick := f.s.sweepWatchHolds(context.Background(), newHoldSweepState()); tick != (holdSweepTick{}) {
		t.Errorf("tick = %+v, want nothing evaluated", tick)
	}
}

type holdSweepFailingList struct{ *holdNoticeAudit }

func (h *holdSweepFailingList) ListAll(context.Context, audit.ListAllParams) ([]*audit.Entry, error) {
	return nil, context.DeadlineExceeded
}

// A cleared- or renewed-row listing failure also skips the tick: the cache
// key is never computed from a partial listing.
func TestHoldSweep_ActListingFailureSkipsTick(t *testing.T) {
	for _, category := range holdSweepKeyCategories {
		t.Run(category, func(t *testing.T) {
			f := newHoldNoticeFixture(t)
			r := f.newRun()
			f.aud.seed(t, r.ID, CategoryRunDispatchHoldSet, f.clock(), "watch/o/r", holdNoticeWatchSet("r", "campaign:c", 600, nil))
			f.s.cfg.AuditRepo = &holdSweepFailingCategory{f.aud, category}
			if tick := f.s.sweepWatchHolds(context.Background(), newHoldSweepState()); tick != (holdSweepTick{}) {
				t.Errorf("tick = %+v, want nothing evaluated", tick)
			}
		})
	}
}

type holdSweepFailingCategory struct {
	*holdNoticeAudit
	category string
}

func (h *holdSweepFailingCategory) ListAll(ctx context.Context, p audit.ListAllParams) ([]*audit.Entry, error) {
	if p.Category != nil && *p.Category == h.category {
		return nil, context.DeadlineExceeded
	}
	return h.holdNoticeAudit.ListAll(ctx, p)
}

// holdSweepStubEvaluate replaces the sweep's per-run evaluation with a no-op
// returning err, so a test sees the sweep's own settle logic.
func holdSweepStubEvaluate(t *testing.T, err error) *int {
	t.Helper()
	var mu sync.Mutex
	calls := 0
	prev := holdSweepEvaluate
	holdSweepEvaluate = func(*Server, context.Context, uuid.UUID) (*runDispatchHoldPayload, error) {
		mu.Lock()
		defer mu.Unlock()
		calls++
		return nil, err
	}
	t.Cleanup(func() { holdSweepEvaluate = prev })
	return &calls
}

// The loop sweeps at boot and on each tick. This direct launch is outside
// the notice group, so join it before draining work and restoring the hooks.
func TestHoldSweep_RunLoopTicksUntilCancelled(t *testing.T) {
	f := newHoldNoticeFixture(t)
	r := f.newRun()
	f.aud.seed(t, r.ID, CategoryRunDispatchHoldSet, f.clock(), "watch/o/r", holdNoticeWatchSet("r", "campaign:c", 60, nil))
	var mu sync.Mutex
	calls := 0
	ticked := make(chan struct{})
	prev := holdSweepEvaluate
	holdSweepEvaluate = func(*Server, context.Context, uuid.UUID) (*runDispatchHoldPayload, error) {
		mu.Lock()
		defer mu.Unlock()
		calls++
		if calls == 2 {
			close(ticked)
		}
		return nil, errors.New("never settled")
	}
	t.Cleanup(func() { holdSweepEvaluate = prev })
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { f.s.runWatchHoldSweep(ctx, time.Millisecond); close(done) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(timescale.D(10 * time.Second)):
			t.Error("the sweep did not return after cancel")
			<-done
		}
		f.s.waitHoldNotices()
	})
	select {
	case <-ticked:
	case <-time.After(timescale.D(10 * time.Second)):
		t.Fatal("the sweep never ran a tick after its boot sweep")
	}
}

// No audit repository, and junk listing rows (nil, run-less, other
// category), sweep nothing.
func TestHoldSweep_NothingToSweep(t *testing.T) {
	f := newHoldNoticeFixture(t)
	f.s.cfg.AuditRepo = nil
	if tick := f.s.sweepWatchHolds(context.Background(), newHoldSweepState()); tick != (holdSweepTick{}) {
		t.Errorf("tick with no audit repository = %+v, want nothing", tick)
	}
	f.s.cfg.AuditRepo = &holdSweepJunkList{f.aud}
	if tick := f.s.sweepWatchHolds(context.Background(), newHoldSweepState()); tick != (holdSweepTick{}) {
		t.Errorf("tick over junk rows = %+v, want nothing", tick)
	}
	if holdSweepEnded(&audit.Entry{Sequence: 1}, []*audit.Entry{nil}) {
		t.Error("a nil cleared row ended a set")
	}
}

type holdSweepJunkList struct{ *holdNoticeAudit }

func (h *holdSweepJunkList) ListAll(context.Context, audit.ListAllParams) ([]*audit.Entry, error) {
	id := uuid.New()
	return []*audit.Entry{nil, {Sequence: 1, Category: CategoryRunDispatchHoldSet}, {Sequence: 2, RunID: &id, Category: CategoryRunDispatchHoldCleared}}, nil
}

// A run whose evaluation or notice delivery fails, or whose notice is due
// now (a claim append that failed), is never settled: the next tick
// evaluates it again.
func TestHoldSweep_FailedRunNotSettled(t *testing.T) {
	for _, c := range []struct {
		name  string
		setup func(f *holdNoticeFixture)
		evErr error
	}{
		{"evaluation fails", func(*holdNoticeFixture) {}, errors.New("evaluation failed")},
		{"no mailbox", func(*holdNoticeFixture) { holdNoticeMailbox = func(*Server) holdNoticeSender { return nil } }, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newHoldNoticeFixture(t)
			r := f.newRun()
			f.aud.seed(t, r.ID, CategoryRunDispatchHoldSet, f.clock(), "watch/o/r", holdNoticeWatchSet("r", "campaign:c", 600, nil))
			c.setup(f)
			calls := holdSweepStubEvaluate(t, c.evErr)
			st := newHoldSweepState()
			f.s.sweepWatchHolds(context.Background(), st)
			tick := f.s.sweepWatchHolds(context.Background(), st)
			if *calls != 2 || tick.RunsEvaluated != 1 || tick.RunsSkipped != 0 {
				t.Errorf("evaluations = %d, second tick %+v; want the run re-evaluated", *calls, tick)
			}
			if _, ok := st.runs[r.ID]; ok {
				t.Error("an unsettled run is cached")
			}
		})
	}
}

// A notice whose pre-read fails is never claimed: it stays owed and is PARKED
// (D74 item v), so the run is cached only until the park's due, never past
// it, and the tick at that due re-evaluates the run and reads it again. Each
// tick reads the run's notices for its candidates (call 1), the obligation's
// pre-read (call 2: failed) and the settle (call 3).
func TestHoldSweep_PreReadFailureParksUntilDue(t *testing.T) {
	f := newHoldNoticeFixture(t)
	r := f.newRun()
	f.aud.seed(t, r.ID, CategoryRunDispatchHoldSet, f.clock(), "watch/o/r", holdNoticeWatchSet("r", "campaign:c", 600, nil))
	f.fault(func(c string, n int) bool { return c == CategoryRunDispatchHoldNotice && n == 2 }, nil)
	calls := holdSweepStubEvaluate(t, nil)
	st := newHoldSweepState()
	if tick := f.s.sweepWatchHolds(context.Background(), st); tick.Parked != 1 || tick.Claims != 0 {
		t.Fatalf("tick 1 = %+v, want the pre-read failure parked and nothing claimed", tick)
	}
	due := f.clock().Add(noticeRetryBackoff(1))
	if c, ok := st.runs[r.ID]; !ok || !c.until.Equal(due) {
		t.Fatalf("run cache = %+v %v, want cached only until the park due %v", c, ok, due)
	}
	f.advance(noticeRetryBackoff(1))
	if tick := f.s.sweepWatchHolds(context.Background(), st); *calls != 2 || tick.RunsEvaluated != 1 || tick.Claims != 1 {
		t.Errorf("evaluations = %d, tick at the due %+v; want the run re-evaluated and the notice claimed", *calls, tick)
	}
}

// #5714 concern 0a59b183: a FAILED notice inside its retry backoff stays owed
// and makes the backoff's end the run's cache deadline: a tick before it
// skips the run and spends no attempt (not hammered); the tick at it
// re-evaluates the run and spends exactly the next attempt.
func TestHoldSweep_FailedNoticeBackoffIsTheDeadline(t *testing.T) {
	f := newHoldNoticeFixture(t)
	f.sender.fail = 100
	r := f.newRun()
	f.aud.seed(t, r.ID, CategoryRunDispatchHoldSet, f.clock(), "watch/o/r", holdNoticeWatchSet("r", "campaign:c", 600, nil))
	holdSweepStubEvaluate(t, nil)
	claims := func() int {
		return holdNoticePhases(f.aud.rows(r.ID, CategoryRunDispatchHoldNotice))["claimed/operator"]
	}
	st := newHoldSweepState()
	f.s.sweepWatchHolds(context.Background(), st)
	due := f.clock().Add(holdNoticeRetryBackoff(1))
	if e, ok := st.runs[r.ID]; claims() != 1 || !ok || !e.until.Equal(due) {
		t.Fatalf("after the first tick: claims = %d, cache = %+v %v; want one attempt and the run cached only until %v", claims(), e, ok, due)
	}
	if owed, at := holdNoticesOwed(f.aud.rows(r.ID, CategoryRunDispatchHoldSet), nil, nil, f.aud.rows(r.ID, CategoryRunDispatchHoldNotice), f.clock()); !owed || !at.Equal(due) {
		t.Fatalf("holdNoticesOwed = %v, %v; want owed, due %v", owed, at, due)
	}
	f.advance(holdNoticeRetryBackoff(1) - time.Second)
	if tick := f.s.sweepWatchHolds(context.Background(), st); tick.RunsSkipped != 1 || claims() != 1 {
		t.Fatalf("tick inside the backoff = %+v, claims = %d; want the run skipped and no attempt spent", tick, claims())
	}
	f.advance(time.Second)
	if tick := f.s.sweepWatchHolds(context.Background(), st); tick.RunsEvaluated != 1 || claims() != 2 {
		t.Fatalf("tick at the backoff's end = %+v, claims = %d; want the run re-evaluated and exactly one more attempt", tick, claims())
	}
	if e := st.runs[r.ID]; !e.until.Equal(f.clock().Add(holdNoticeRetryBackoff(2))) {
		t.Errorf("cache after attempt 2 = %+v; want until %v", e, f.clock().Add(holdNoticeRetryBackoff(2)))
	}
}

// holdSweepRunSettled runs one tick on a fresh state and reports whether
// runID was cached settled, and until when.
func holdSweepRunSettled(f *holdNoticeFixture, runID uuid.UUID) (bool, time.Time) {
	st := newHoldSweepState()
	f.s.sweepWatchHolds(context.Background(), st)
	e, ok := st.runs[runID]
	return ok, e.until
}

// A notice in flight on another caller (a claim with no outcome) is OWED: the
// run is never settled PAST it (#5714 bb0b3641). Under #6184 the cache
// deadline is the claim's wakeAt (stamp + backoff, D74 item iii), at or
// before its lease end, and no attempt is spent inside the lease.
func TestHoldSweep_NoticeInFlightNotSettled(t *testing.T) {
	f := newHoldNoticeFixture(t)
	r := f.newRun()
	set := f.aud.seed(t, r.ID, CategoryRunDispatchHoldSet, f.clock(), "watch/o/r", holdNoticeWatchSet("r", "campaign:c", 600, nil))
	f.aud.seed(t, r.ID, CategoryRunDispatchHoldNotice, f.clock(), runDispatchHoldSystemActor,
		dispatchHoldNoticePayload{Phase: holdNoticePhaseClaimed, ActSequence: set.Sequence, Recipient: holdNoticeRecipientOperator, Attempt: 1})
	holdSweepStubEvaluate(t, nil)
	want := f.clock().Add(holdNoticeClaimLease)
	if settled, until := holdSweepRunSettled(f, r.ID); settled && (until.IsZero() || until.After(want)) {
		t.Errorf("= settled until %v; want an in-flight notice to cap the cache at its lease end %v", until, want)
	}
	if n := len(f.sender.all()); n != 0 {
		t.Errorf("sent %d inside the in-flight claim's lease, want 0", n)
	}
}

// D74 item iii (hold): an inline caller's claim is in flight when the sweep
// discovers it, and its FAILED outcome lands AFTER discovery (and after the
// tick's settle read). The run is cached only until the claim's wakeAt
// (stamp + backoff(1) = 30 s), so the first tick after the durable retry_at
// (+65 s) retries it and sends. Counterfactual: cache until stamp + lease
// (wakeAt = stamp + max(lease, backoff)) -> the run is skipped until +2 m and
// nothing is sent at +65 s: RED.
func TestHoldSweep_FailureAfterDiscoveryRetriedAtDurableDue(t *testing.T) {
	f := newHoldNoticeFixture(t)
	r := f.newRun()
	set := f.aud.seed(t, r.ID, CategoryRunDispatchHoldSet, f.clock(), "watch/o/r", holdNoticeWatchSet("r", "", 0, nil))
	holdSweepStubEvaluate(t, nil)
	stamp := f.clock()
	claim := f.aud.seed(t, r.ID, CategoryRunDispatchHoldNotice, stamp, runDispatchHoldSystemActor,
		dispatchHoldNoticePayload{Phase: holdNoticePhaseClaimed, ActSequence: set.Sequence, Recipient: holdNoticeRecipientOperator, Attempt: 1})
	f.advance(5 * time.Second)
	st := newHoldSweepState()
	if tick := f.s.sweepWatchHolds(context.Background(), st); tick.Attempts != 0 || len(f.sender.all()) != 0 {
		t.Fatalf("tick 1 = %+v, sends %d; want no attempt inside the claim's lease", tick, len(f.sender.all()))
	}
	if c, ok := st.runs[r.ID]; ok && (c.until.IsZero() || c.until.After(stamp.Add(noticeRetryBackoff(1)))) {
		t.Fatalf("run cached until %v, past the claim's wakeAt %v", c.until, stamp.Add(noticeRetryBackoff(1)))
	}
	retry := stamp.Add(noticeRetryBackoff(1))
	f.aud.seed(t, r.ID, CategoryRunDispatchHoldNotice, stamp.Add(6*time.Second), runDispatchHoldSystemActor,
		dispatchHoldNoticePayload{Phase: holdNoticePhaseFailed, ActSequence: set.Sequence, Recipient: holdNoticeRecipientOperator, Attempt: 1,
			ClaimSequence: claim.Sequence, ErrorClass: holdNoticeErrorClassSend, RetryAt: &retry})
	f.advance(time.Minute) // stamp + 65 s: the first tick after retry_at
	tick := f.s.sweepWatchHolds(context.Background(), st)
	if len(f.sender.all()) != 1 || tick.Claims != 1 {
		t.Fatalf("tick 2 = %+v, sends %d; want the retry sent on the first tick after its retry_at", tick, len(f.sender.all()))
	}
}

// D74 item iii (hold): a returned row with an EARLIER retry_at overrides a
// LATER park deadline. The sweep parked the obligation until +30 m having
// seen no rows; an inline caller then claimed and failed it (retry_at in the
// past). The next tick's discovery returns those newer rows, drops the park
// (refresh) and retries at once. Counterfactual: refresh never drops (return
// false) -> the park holds until +30 m and nothing is sent: RED.
func TestHoldSweep_NewerRowOverridesLaterPark(t *testing.T) {
	f := newHoldNoticeFixture(t)
	r := f.newRun()
	set := f.aud.seed(t, r.ID, CategoryRunDispatchHoldSet, f.clock(), "watch/o/r", holdNoticeWatchSet("r", "", 0, nil))
	holdSweepStubEvaluate(t, nil)
	st := newHoldSweepState()
	key := holdNoticeKey(r.ID, set.Sequence, holdNoticeRecipientOperator)
	st.park.parkUntil(context.Background(), nil, key, noticeParkClaimAppendFailed, f.clock().Add(30*time.Minute), nil)
	st.park.see(key, 0)
	st.parkOwner[key] = r.ID
	holdSweepSeedFailedNotice(t, f, r.ID, set.Sequence, holdNoticeRecipientOperator)
	f.advance(time.Minute) // past the failed attempt's 30 s backoff
	tick := f.s.sweepWatchHolds(context.Background(), st)
	if len(f.sender.all()) != 1 || tick.Claims != 1 {
		t.Fatalf("tick = %+v, sends %d; want the newer failed row's earlier retry_at to override the park", tick, len(f.sender.all()))
	}
}

// D74 pass 2 item 1 (hold settle, concern 40027ba6): a pre-read failure parks
// the obligation for minutes (its fourth consecutive failure: due +4 m); an
// inline caller then claims and fails it BEFORE the tick's settle, so the
// settle read returns that failure (retry_at +30 s). The run is cached only
// until that retry_at, not the park's due, and the first tick at it delivers.
// Without the control the settle keeps the later park due: the run is cached
// until +4 m and the tick at +30 s skips it. Counterfactual: holdNoticesOwedParked
// uses park.lookup (keep the later park due) -> cached until +4 m: RED.
func TestHoldSweep_SettleReadOverridesLaterPark(t *testing.T) {
	f := newHoldNoticeFixture(t)
	r := f.newRun()
	set := f.aud.seed(t, r.ID, CategoryRunDispatchHoldSet, f.clock(), "watch/o/r", holdNoticeWatchSet("r", "", 0, nil))
	// Notice reads per tick: 1 the candidates, 2 the pre-read (fails), 3 the
	// settle.
	f.fault(holdFaultOnCall(CategoryRunDispatchHoldNotice, 2), nil)
	holdSweepStubEvaluate(t, nil)
	st := newHoldSweepState()
	key := holdNoticeKey(r.ID, set.Sequence, holdNoticeRecipientOperator)
	// Three earlier pre-read failures, BY CONSTRUCTION: the entry is due now
	// and the next failure is the ladder's fourth step (4 m).
	st.park.entries[key] = noticeParkEntry{due: f.clock(), failures: 3}
	st.parkOwner[key] = r.ID
	t0 := f.clock()
	retry := t0.Add(noticeRetryBackoff(1))
	inline := false
	prev := holdSweepAfterDeliver
	holdSweepAfterDeliver = func(context.Context, uuid.UUID) {
		if inline {
			return
		}
		inline = true
		c := f.aud.seed(t, r.ID, CategoryRunDispatchHoldNotice, t0, runDispatchHoldSystemActor,
			dispatchHoldNoticePayload{Phase: holdNoticePhaseClaimed, ActSequence: set.Sequence, Recipient: holdNoticeRecipientOperator, Attempt: 1})
		f.aud.seed(t, r.ID, CategoryRunDispatchHoldNotice, t0, runDispatchHoldSystemActor,
			dispatchHoldNoticePayload{Phase: holdNoticePhaseFailed, ActSequence: set.Sequence, Recipient: holdNoticeRecipientOperator, Attempt: 1,
				ClaimSequence: c.Sequence, ErrorClass: holdNoticeErrorClassSend, RetryAt: &retry})
	}
	t.Cleanup(func() { holdSweepAfterDeliver = prev })
	if tick := f.s.sweepWatchHolds(context.Background(), st); tick.Parked != 1 || tick.Claims != 0 {
		t.Fatalf("tick 1 = %+v, want the pre-read failure parked", tick)
	}
	if e, ok := st.park.lookup(key); !ok || e.failures != 4 || !e.due.Equal(t0.Add(noticeRetryBackoff(4))) {
		t.Fatalf("park entry = %+v %v, want the fourth failure due %v (later than the inline retry_at)", e, ok, t0.Add(noticeRetryBackoff(4)))
	}
	if c, ok := st.runs[r.ID]; !ok || !c.until.Equal(retry) {
		t.Fatalf("run cache = %+v %v, want cached only until the settle read's retry_at %v (not the park due)", c, ok, retry)
	}
	f.advance(noticeRetryBackoff(1)) // the first eligible tick: at the durable retry_at
	tick := f.s.sweepWatchHolds(context.Background(), st)
	if tick.RunsEvaluated != 1 || tick.Claims != 1 || len(f.sender.all()) != 1 {
		t.Fatalf("tick at the retry_at = %+v, sends %d; want the run re-evaluated and the notice delivered", tick, len(f.sender.all()))
	}
}

// D74 item iv: a run whose evaluation fails for one tick keeps its park
// entries. The obligation's claim append fails (parked: 1 failure, due +30 s);
// at +10 s the run's evaluation fails; at +20 s the entry still holds its
// failure count and due, so the obligation is NOT re-attempted as fresh; at
// +31 s it is a due retry and the ladder continues (2 failures, due +1 m).
// Counterfactual: drop failed from the prune predicate -> the entry is pruned
// at +10 s and the obligation is attempted as fresh at +20 s: RED.
func TestHoldSweep_FailedRunKeepsParkEntries(t *testing.T) {
	f := newHoldNoticeFixture(t)
	r := f.newRun()
	set := f.aud.seed(t, r.ID, CategoryRunDispatchHoldSet, f.clock(), "watch/o/r", holdNoticeWatchSet("r", "", 0, nil))
	f.s.cfg.AuditRepo = &holdRunFaultAudit{holdNoticeAudit: f.aud, fail: map[uuid.UUID]bool{r.ID: true}}
	var evalErr error
	prev := holdSweepEvaluate
	holdSweepEvaluate = func(*Server, context.Context, uuid.UUID) (*runDispatchHoldPayload, error) { return nil, evalErr }
	t.Cleanup(func() { holdSweepEvaluate = prev })
	key := holdNoticeKey(r.ID, set.Sequence, holdNoticeRecipientOperator)
	st := newHoldSweepState()
	t0 := f.clock()
	if tick := f.s.sweepWatchHolds(context.Background(), st); tick.Parked != 1 {
		t.Fatalf("tick 1 = %+v, want the failed claim parked", tick)
	}
	due := t0.Add(noticeRetryBackoff(1))
	f.advance(10 * time.Second)
	evalErr = errors.New("evaluation failed")
	// The run is cached until the park's due; drop that entry (as any new act
	// on the run would) so this tick evaluates it, and the evaluation fails.
	delete(st.runs, r.ID)
	if tick := f.s.sweepWatchHolds(context.Background(), st); tick.RunsEvaluated != 1 {
		t.Fatalf("tick at +10 s = %+v, want the run evaluated (and failing)", tick)
	}
	if e, ok := st.park.lookup(key); !ok || e.failures != 1 || !e.due.Equal(due) {
		t.Fatalf("after the failed tick: entry = %+v %v, want 1 failure due %v kept", e, ok, due)
	}
	f.advance(10 * time.Second)
	evalErr = nil
	if tick := f.s.sweepWatchHolds(context.Background(), st); tick.Attempts != 0 {
		t.Fatalf("tick at +20 s = %+v; want the parked obligation not attempted (not classified fresh)", tick)
	}
	f.advance(11 * time.Second)
	if tick := f.s.sweepWatchHolds(context.Background(), st); tick.Attempts != 1 {
		t.Fatalf("tick at +31 s = %+v; want the due retry attempted", tick)
	}
	if e, _ := st.park.lookup(key); e.failures != 2 || !e.due.Equal(f.clock().Add(noticeRetryBackoff(2))) {
		t.Errorf("entry = %+v, want the ladder's second step", e)
	}
}

// holdSweepSeedFailedNotice records, BY CONSTRUCTION, one claimed attempt and
// its failed outcome for (act, recipient): an inline send that failed.
func holdSweepSeedFailedNotice(t *testing.T, f *holdNoticeFixture, runID uuid.UUID, act int64, recipient string) {
	t.Helper()
	c := f.aud.seed(t, runID, CategoryRunDispatchHoldNotice, f.clock(), runDispatchHoldSystemActor,
		dispatchHoldNoticePayload{Phase: holdNoticePhaseClaimed, ActSequence: act, Recipient: recipient, Attempt: 1})
	f.aud.seed(t, runID, CategoryRunDispatchHoldNotice, f.clock(), runDispatchHoldSystemActor,
		dispatchHoldNoticePayload{Phase: holdNoticePhaseFailed, ActSequence: act, Recipient: recipient, Attempt: 1,
			ClaimSequence: c.Sequence, ErrorClass: holdNoticeErrorClassSend})
}

// holdSweepActPhases counts act's notice rows by phase/recipient.
func holdSweepActPhases(f *holdNoticeFixture, runID uuid.UUID, act int64) map[string]int {
	var rows []*audit.Entry
	for _, e := range f.aud.rows(runID, CategoryRunDispatchHoldNotice) {
		var p dispatchHoldNoticePayload
		if decodeHoldPayload(e, &p) && p.ActSequence == act {
			rows = append(rows, e)
		}
	}
	return holdNoticePhases(rows)
}

// f886e33e (a) and (b): a clear or a renewal landing on a run the cache holds
// SETTLED with no deadline (an indefinite episode) unsettles it, so the act's
// failed inline notice is retried and delivered by the first tick at its
// retry backoff's end (#5714 concern 0a59b183; a tick inside it sends
// nothing): no new set row, no client traffic (only the ticks run), no
// restart (the same cache).
func TestHoldSweep_ActOnSettledRunRetriesFailedNotice(t *testing.T) {
	for _, c := range []struct {
		name       string
		act        func(f *holdNoticeFixture, runID uuid.UUID, set *audit.Entry) *audit.Entry
		recipients []string
	}{
		{"clear", func(f *holdNoticeFixture, id uuid.UUID, set *audit.Entry) *audit.Entry {
			return f.aud.seed(t, id, CategoryRunDispatchHoldCleared, f.clock(), "github:op", holdNoticeClear(set.Sequence, "human clear", "github:op", ""))
		}, []string{holdNoticeRecipientOperator, holdNoticeRecipientWatch}},
		{"renew", func(f *holdNoticeFixture, id uuid.UUID, set *audit.Entry) *audit.Entry {
			return f.aud.seed(t, id, CategoryRunDispatchHoldRenewed, f.clock(), "watch/o/r", dispatchHoldRenewedPayload{
				RenewsSetSequence: set.Sequence, Reason: "renewed", ExpiresAt: f.clock().Add(time.Hour), Actor: "watch/o/r"})
		}, []string{holdNoticeRecipientOperator}},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newHoldNoticeFixture(t)
			r := f.newRun()
			set := f.aud.seed(t, r.ID, CategoryRunDispatchHoldSet, f.clock(), "watch/o/r", holdNoticeWatchSet("r", "campaign:c", 600, nil))
			st := newHoldSweepState()
			f.s.sweepWatchHolds(context.Background(), st)
			if e, ok := st.runs[r.ID]; !ok || !e.until.IsZero() {
				t.Fatalf("after the first tick cache = %+v, %v; want the indefinite episode settled with no deadline", e, ok)
			}
			f.advance(time.Minute)
			act := c.act(f, r.ID, set)
			for _, rcpt := range c.recipients {
				holdSweepSeedFailedNotice(t, f, r.ID, act.Sequence, rcpt)
			}
			sends := len(f.sender.all())
			f.s.sweepWatchHolds(context.Background(), st)
			if n := len(f.sender.all()) - sends; n != 0 {
				t.Fatalf("crew sends inside the failed attempt's backoff = %d, want 0", n)
			}
			if e, ok := st.runs[r.ID]; !ok || !e.until.Equal(f.clock().Add(holdNoticeRetryBackoff(1))) {
				t.Fatalf("cache inside the backoff = %+v, %v; want the run cached until the backoff's end", e, ok)
			}
			f.advance(holdNoticeRetryBackoff(1))
			f.s.sweepWatchHolds(context.Background(), st)
			p := holdSweepActPhases(f, r.ID, act.Sequence)
			for _, rcpt := range c.recipients {
				if p["sent/"+rcpt] != 1 {
					t.Errorf("%s notice rows = %v; want the failed %s notice delivered by the next tick", c.name, p, rcpt)
				}
			}
			if n := len(f.sender.all()) - sends; n != len(c.recipients) {
				t.Errorf("crew sends at the backoff's end = %d, want %d", n, len(c.recipients))
			}
			if n := len(f.aud.rows(r.ID, CategoryRunDispatchHoldSet)); n != 1 {
				t.Errorf("set rows = %d, want the one seeded (no new set unsettled the run)", n)
			}
		})
	}
}

// da0b0c67 (c): a clear committed BETWEEN the tick's notice delivery and the
// sweep's own chain read is absent from the delivery report, so the run is not
// cached settled over it, and the next tick delivers its notices.
func TestHoldSweep_ClearAfterDeliveryDeliveredNextTick(t *testing.T) {
	f := newHoldNoticeFixture(t)
	r := f.newRun()
	set := f.aud.seed(t, r.ID, CategoryRunDispatchHoldSet, f.clock(), "watch/o/r", holdNoticeWatchSet("r", "campaign:c", 600, nil))
	var clear *audit.Entry
	holdSweepAfterDeliver = func(_ context.Context, runID uuid.UUID) {
		if runID == r.ID && clear == nil {
			clear = f.aud.seed(t, r.ID, CategoryRunDispatchHoldCleared, f.clock(), "github:op", holdNoticeClear(set.Sequence, "human clear", "github:op", ""))
		}
	}
	t.Cleanup(func() { holdSweepAfterDeliver = nil })
	st := newHoldSweepState()
	f.s.sweepWatchHolds(context.Background(), st)
	if clear == nil {
		t.Fatal("the seam never ran")
	}
	if p := holdSweepActPhases(f, r.ID, clear.Sequence); len(p) != 0 {
		t.Fatalf("the interleaved clear's notice rows after the first tick = %v; want none (delivery never saw it)", p)
	}
	if e, ok := st.runs[r.ID]; ok {
		t.Errorf("cache = %+v; a run owing the interleaved clear's notices was cached settled", e)
	}
	f.s.sweepWatchHolds(context.Background(), st)
	p := holdSweepActPhases(f, r.ID, clear.Sequence)
	if p["sent/"+holdNoticeRecipientOperator] != 1 || p["sent/"+holdNoticeRecipientWatch] != 1 {
		t.Errorf("the interleaved clear's notice rows after the next tick = %v; want both delivered", p)
	}
}

// fbae072f (sweep side): a run whose FIRST supersede lost its release is never
// settled, even though the latest set's predecessor has its release.
func TestHoldSweep_EarlierSupersedeOwedReleaseNotSettled(t *testing.T) {
	f := newHoldNoticeFixture(t)
	r := f.newRun()
	s1, s2, _ := holdSeedDoubleSupersedeLostFirst(t, f, r.ID)
	holdSweepStubEvaluate(t, nil)
	if settled, _ := holdSweepRunSettled(f, r.ID); settled {
		t.Errorf("settled; want S1 (%d, superseded by %d) owing its release to keep the run unsettled", s1.Sequence, s2.Sequence)
	}
}

// An owed release or repair, an until_merged wait and a failed chain read
// each leave the run unsettled.
func TestHoldSweep_OwedWorkNotSettled(t *testing.T) {
	for _, c := range []struct {
		name string
		seed func(f *holdNoticeFixture, runID uuid.UUID)
		fail func(string, int) bool
	}{
		{"supersede release missing", func(f *holdNoticeFixture, id uuid.UUID) {
			s := f.aud.seed(t, id, CategoryRunDispatchHoldSet, f.clock(), "watch/o/r", holdNoticeWatchSet("r", "campaign:c", 600, nil))
			f.aud.seed(t, id, CategoryRunDispatchHoldSet, f.clock(), "github:op", map[string]any{
				"action": "set", "reason": "fo", "actor": "github:op", "supersedes_watch_set_sequence": s.Sequence,
				"setter": dispatchHoldSetter{Kind: dispatchHoldSetterOperator, Subject: "github:op"}})
		}, nil},
		{"until_merged active", func(f *holdNoticeFixture, id uuid.UUID) {
			f.aud.seed(t, id, CategoryRunDispatchHoldSet, f.clock(), "watch/o/r", holdNoticeWatchSet("r", "campaign:c", 600, map[string]any{
				"until_merged": []untilMergedTarget{{RunID: uuid.NewString(), Ref: "#1", PRNumber: 1}}}))
		}, nil},
		{"lapsed with no release", func(f *holdNoticeFixture, id uuid.UUID) {
			f.aud.seed(t, id, CategoryRunDispatchHoldSet, f.clock().Add(-time.Hour), "watch/o/r", holdNoticeWatchSet("r", "campaign:c", 600, map[string]any{
				"expires_at": f.clock().Add(-time.Minute)}))
		}, nil},
		{"set read", nil, holdFaultOnCall(CategoryRunDispatchHoldSet, 2)},
		{"notice read", func(f *holdNoticeFixture, id uuid.UUID) {
			s := f.aud.seed(t, id, CategoryRunDispatchHoldSet, f.clock(), "watch/o/r", holdNoticeWatchSet("r", "campaign:c", 600, nil))
			c := f.aud.seed(t, id, CategoryRunDispatchHoldNotice, f.clock(), runDispatchHoldSystemActor,
				dispatchHoldNoticePayload{Phase: holdNoticePhaseClaimed, ActSequence: s.Sequence, Recipient: holdNoticeRecipientOperator, Attempt: 1})
			f.aud.seed(t, id, CategoryRunDispatchHoldNotice, f.clock(), runDispatchHoldSystemActor,
				dispatchHoldNoticePayload{Phase: holdNoticePhaseSent, ActSequence: s.Sequence, Recipient: holdNoticeRecipientOperator, Attempt: 1, ClaimSequence: c.Sequence, CrewSequence: 1})
		}, holdFaultOnCall(CategoryRunDispatchHoldNotice, 2)},
		{"cleared read", nil, holdFaultOnCall(CategoryRunDispatchHoldCleared, 2)},
		{"renewed read", nil, holdFaultOnCall(CategoryRunDispatchHoldRenewed, 2)},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newHoldNoticeFixture(t)
			r := f.newRun()
			if c.seed != nil {
				c.seed(f, r.ID)
			} else {
				f.aud.seed(t, r.ID, CategoryRunDispatchHoldSet, f.clock(), "watch/o/r", holdNoticeWatchSet("r", "campaign:c", 600, nil))
			}
			if c.fail != nil {
				f.fault(c.fail, nil)
			}
			holdSweepStubEvaluate(t, nil)
			if settled, _ := holdSweepRunSettled(f, r.ID); settled {
				t.Error("the run settled, want it re-evaluated next tick")
			}
		})
	}
}

// A key whose delay evaluation fails is never cached. One whose escalation
// send failed is cached only until that attempt's retry backoff ends
// (#5714 concern 0a59b183): the tick inside it skips the key and spends no
// attempt, the tick at its end re-evaluates it.
func TestHoldSweep_DelayKeyNotSettledOnFailure(t *testing.T) {
	setup := func(t *testing.T) (*holdNoticeFixture, uuid.UUID) {
		f := newHoldNoticeFixture(t)
		a := f.newRun()
		holdDelaySeedEpisode(t, f, a.ID, "campaign:c", 60, f.clock().Add(-3*time.Hour), 70*time.Minute)
		holdSweepStubEvaluate(t, nil)
		return f, a.ID
	}
	t.Run("evaluation fails", func(t *testing.T) {
		f, _ := setup(t)
		f.fault(holdFaultOn(CategoryRunDispatchHoldDelayEscalated), nil)
		st := newHoldSweepState()
		f.s.sweepWatchHolds(context.Background(), st)
		if tick := f.s.sweepWatchHolds(context.Background(), st); tick.KeysEvaluated != 1 || tick.KeysSkipped != 0 {
			t.Errorf("second tick = %+v, want the key re-evaluated", tick)
		}
		if len(st.keys) != 0 {
			t.Errorf("cached keys = %v, want none", st.keys)
		}
	})
	t.Run("send failed", func(t *testing.T) {
		f, anchor := setup(t)
		f.sender.fail = 100
		st := newHoldSweepState()
		f.s.sweepWatchHolds(context.Background(), st)
		k := holdSweepKey{delayKey: "campaign:c"}
		due := f.clock().Add(holdNoticeRetryBackoff(1))
		if e, ok := st.keys[k]; !ok || !e.until.Equal(due) {
			t.Fatalf("cached key = %+v, %v; want cached only until the backoff's end %v", e, ok, due)
		}
		if tick := f.s.sweepWatchHolds(context.Background(), st); tick.KeysSkipped != 1 || holdDelayRowsByPhase(f, anchor)["claimed/1"] != 1 {
			t.Fatalf("tick inside the backoff = %+v, rows %v; want the key skipped and one claim", tick, holdDelayRowsByPhase(f, anchor))
		}
		f.advance(holdNoticeRetryBackoff(1))
		if tick := f.s.sweepWatchHolds(context.Background(), st); tick.KeysEvaluated != 1 || holdDelayRowsByPhase(f, anchor)["claimed/1"] != 2 {
			t.Errorf("tick at the backoff's end = %+v, rows %v; want the key re-evaluated and a second claim", tick, holdDelayRowsByPhase(f, anchor))
		}
	})
}

// holdSweepListObserver records whether the sweep's set-row listing ran.
type holdSweepListObserver struct {
	audit.Repository
	mu     sync.Mutex
	listed bool
}

func (o *holdSweepListObserver) ListAll(ctx context.Context, p audit.ListAllParams) ([]*audit.Entry, error) {
	o.mu.Lock()
	o.listed = true
	o.mu.Unlock()
	return o.Repository.ListAll(ctx, p)
}

// StartWatchHoldSweep registers with bgHoldNotices before its goroutine
// starts, so a drain that follows at once (serve.go's Shutdown after an early
// cancel) waits for the boot sweep instead of racing an Add from zero.
// Counterfactual: an Add inside the goroutine lets the drain return before the
// boot sweep lists, and the race detector flags the Add/Wait pair.
func TestHoldSweep_StartRegistersBeforeDrain(t *testing.T) {
	for i := 0; i < 100; i++ {
		f := newHoldNoticeFixture(t)
		obs := &holdSweepListObserver{Repository: f.s.cfg.AuditRepo}
		f.s.cfg.AuditRepo = obs
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		f.s.StartWatchHoldSweep(ctx, time.Hour)
		f.s.waitHoldNotices()
		obs.mu.Lock()
		listed := obs.listed
		obs.mu.Unlock()
		if !listed {
			t.Fatalf("iteration %d: the drain returned before the boot sweep listed set rows", i)
		}
	}
}

// holdRunFaultAudit fails every guarded append (claims and outcomes) on the
// runs in fail; other runs append normally (the fallback claim path).
type holdRunFaultAudit struct {
	*holdNoticeAudit
	fail map[uuid.UUID]bool
}

func (h *holdRunFaultAudit) AppendChainedGuarded(ctx context.Context, p audit.ChainAppendParams, guard audit.AppendGuard) (*audit.Entry, error) {
	if h.fail[p.RunID] {
		return nil, errHoldFault
	}
	return h.holdNoticeAudit.AppendChainedGuarded(ctx, p, guard)
}

// holdSweepSeedWatchRuns seeds n runs, each with one indefinite watch set
// (no delay key) owing one operator notice, and returns them oldest first.
func holdSweepSeedWatchRuns(t *testing.T, f *holdNoticeFixture, n int, extra map[string]any) []uuid.UUID {
	t.Helper()
	out := make([]uuid.UUID, 0, n)
	for i := 0; i < n; i++ {
		r := f.newRun()
		f.aud.seed(t, r.ID, CategoryRunDispatchHoldSet, f.clock(), "watch/o/r", holdNoticeWatchSet("r", "", 0, extra))
		out = append(out, r.ID)
	}
	return out
}

// (9 hold) FreshNotStarved (approval condition C3, instantaneous failures;
// D74 item vi): 250 older obligations whose CLAIM APPEND fails, plus one
// newer healthy one, observed as PER-TICK deltas. Tick 1 (t0): 200 fresh
// attempts (fresh share 100 + the unused retry share 100), 200 parked, 50
// older and the newer deferred, 0 sent. Tick 2 (t0 + 60 s, the sweep
// interval): the 200 parked are due retries (park step 30 s), the 51 fresh
// fit the fresh share, the retries take the other 149 slots (100 + the 49 the
// fresh class leaves unused), and exactly the newer is sent: on tick 2, with
// the 200 retries due, not earlier. CF7 (no parkFailure call) re-attempts the
// 200 as fresh on tick 2 and the newer is never reached.
func TestHoldSweep_FreshNotStarvedByFailingClaims(t *testing.T) {
	f := newHoldNoticeFixture(t)
	holdSweepStubEvaluate(t, nil)
	older := holdSweepSeedWatchRuns(t, f, 250, nil)
	newer := holdSweepSeedWatchRuns(t, f, 1, nil)[0]
	fail := map[uuid.UUID]bool{}
	for _, id := range older {
		fail[id] = true
	}
	f.s.cfg.AuditRepo = &holdRunFaultAudit{holdNoticeAudit: f.aud, fail: fail}
	st := newHoldSweepState()
	sends := func() int { return len(f.sender.all()) }
	tick := f.s.sweepWatchHolds(context.Background(), st)
	if tick.Attempts != noticeTickBudget || tick.Parked != 200 || tick.Deferred != 51 || sends() != 0 {
		t.Fatalf("tick 1 = %+v, sends %d; want 200 fresh attempts, 200 parked, 51 deferred, nothing sent", tick, sends())
	}
	if e, ok := st.park.lookup(holdNoticeKey(older[0], 1, holdNoticeRecipientOperator)); !ok || e.failures != 1 {
		t.Errorf("oldest park entry = %+v %v, want one failure", e, ok)
	}
	// A run whose only owed obligation is parked is cached until the park's
	// due, never past it; a run with a deferred (never-claimed) one is not.
	if c, ok := st.runs[older[0]]; !ok || !c.until.Equal(f.clock().Add(noticeRetryBackoff(1))) {
		t.Errorf("parked run cache = %+v %v, want until the park due", c, ok)
	}
	if _, ok := st.runs[newer]; ok {
		t.Error("a run owing a deferred fresh notice was cached")
	}
	f.advance(WatchHoldSweepInterval)
	// Each lookup is keyed by the run's OWN set sequence (the fixture numbers
	// rows globally) and the entry must exist: a missing key is not "due".
	due := 0
	for _, id := range older[:200] {
		sets := f.aud.rows(id, CategoryRunDispatchHoldSet)
		if len(sets) != 1 {
			t.Fatalf("run %s has %d set rows, want 1", id, len(sets))
		}
		e, ok := st.park.lookup(holdNoticeKey(id, sets[0].Sequence, holdNoticeRecipientOperator))
		if !ok {
			t.Fatalf("run %s (set %d) has no park entry, want it parked at tick 1", id, sets[0].Sequence)
		}
		if !f.clock().Before(e.due) {
			due++
		}
	}
	if due != 200 {
		t.Errorf("at tick 2, %d of the 200 parked obligations are due, want all 200", due)
	}
	before := sends()
	tick = f.s.sweepWatchHolds(context.Background(), st)
	sent := f.sender.all()[before:]
	if len(sent) != 1 || !strings.Contains(sent[0].msg.Payload.Detail, newer.String()) {
		t.Fatalf("tick 2 = %+v, sent %d this tick; want exactly the newer obligation sent", tick, len(sent))
	}
	// 51 fresh (50 failing, the newer sent) + 149 due retries (failing).
	if tick.Attempts != noticeTickBudget || tick.Claims != 1 || tick.Parked != 50+149 || tick.Deferred != 51 {
		t.Fatalf("tick 2 = %+v; want 200 attempts: 51 fresh and 149 of the 200 due retries", tick)
	}
	if e, _ := st.park.lookup(holdNoticeKey(older[0], 1, holdNoticeRecipientOperator)); e.failures != 2 || !e.due.Equal(f.clock().Add(noticeRetryBackoff(2))) {
		t.Errorf("oldest park entry = %+v, want the ladder's second step", e)
	}
}

// (10) RetriesNotStarvedByFresh: at least 200 new fresh obligations before
// every tick, plus one owed retry due with a healed mailbox: it is sent
// within 2 ticks. CF2b (noticeTickRetryShare = 0) leaves it no slot.
func TestHoldSweep_RetriesNotStarvedByFresh(t *testing.T) {
	f := newHoldNoticeFixture(t)
	holdSweepStubEvaluate(t, nil)
	r := f.newRun()
	set := f.aud.seed(t, r.ID, CategoryRunDispatchHoldSet, f.clock().Add(-time.Hour), "watch/o/r", holdNoticeWatchSet("r", "", 0, nil))
	holdSweepSeedFailedNotice(t, f, r.ID, set.Sequence, holdNoticeRecipientOperator)
	f.advance(time.Hour)
	st := newHoldSweepState()
	for tick := 1; tick <= 2; tick++ {
		holdSweepSeedWatchRuns(t, f, 200, nil)
		f.s.sweepWatchHolds(context.Background(), st)
		if holdSweepActPhases(f, r.ID, set.Sequence)["sent/operator"] == 1 {
			return
		}
		f.advance(time.Minute)
	}
	t.Fatal("the due retry was not sent within 2 ticks of 200+ fresh obligations")
}

// (11) WallBudget: the tick starts at EXECUTE, after discovery. A discovery
// that takes 100 s (the evaluator advances the clock) still leaves full
// shares; a first claim that takes 46 s leaves exactly one fresh and one
// retry attempt (each class's first is unconditional). CF13 (no
// unconditional first) and CF14 (the tick starts at discovery) go RED.
func TestHoldSweep_WallBudget(t *testing.T) {
	seed := func(t *testing.T, f *holdNoticeFixture) {
		holdSweepSeedWatchRuns(t, f, 3, nil) // fresh
		for i := 0; i < 3; i++ {             // due retries
			r := f.newRun()
			set := f.aud.seed(t, r.ID, CategoryRunDispatchHoldSet, f.clock().Add(-time.Hour), "watch/o/r", holdNoticeWatchSet("r", "", 0, nil))
			holdSweepSeedFailedNotice(t, f, r.ID, set.Sequence, holdNoticeRecipientOperator)
		}
	}
	t.Run("slow discovery keeps full shares", func(t *testing.T) {
		f := newHoldNoticeFixture(t)
		seed(t, f)
		f.advance(time.Hour)
		once := false
		prev := holdSweepEvaluate
		holdSweepEvaluate = func(*Server, context.Context, uuid.UUID) (*runDispatchHoldPayload, error) {
			if !once {
				once = true
				f.advance(100 * time.Second)
			}
			return nil, nil
		}
		t.Cleanup(func() { holdSweepEvaluate = prev })
		if tick := f.s.sweepWatchHolds(context.Background(), newHoldSweepState()); tick.Attempts != 6 || tick.Deferred != 0 {
			t.Errorf("tick = %+v, want all 6 attempted", tick)
		}
	})
	t.Run("slow first claim leaves one per class", func(t *testing.T) {
		f := newHoldNoticeFixture(t)
		seed(t, f)
		f.advance(time.Hour)
		holdSweepStubEvaluate(t, nil)
		once := false
		holdNoticeBeforeClaim = func(context.Context, uuid.UUID, int64, string) {
			if !once {
				once = true
				f.advance(46 * time.Second)
			}
		}
		t.Cleanup(func() { holdNoticeBeforeClaim = nil })
		if tick := f.s.sweepWatchHolds(context.Background(), newHoldSweepState()); tick.Attempts != 2 || tick.Deferred != 4 {
			t.Errorf("tick = %+v, want exactly one fresh and one retry attempt", tick)
		}
	})
}

// (13) ReleasesOverBudgetUseScheduler (D67 1; criterion
// sweep-releases-share-tick-budget, approval condition C5): 250 runs with
// lapsed watch episodes (their set notices seeded sent). Tick 1 commits 250
// releases through the real evaluator; after bgHoldNotices drains there are
// exactly 200 release sends (no detached spawn) and 50 runs stay uncached.
// Tick 2 sends the remaining 50. CF11 (no sweep-owned check in
// deliverHoldNoticesDetached) sends 250 in tick 1.
func TestHoldSweep_ReleasesOverBudgetUseScheduler(t *testing.T) {
	f := newHoldNoticeFixture(t)
	var ids []uuid.UUID
	for i := 0; i < 250; i++ {
		r := f.newRun()
		set := f.aud.seed(t, r.ID, CategoryRunDispatchHoldSet, f.clock().Add(-time.Hour), "watch/o/r",
			holdNoticeWatchSet("r", "", 0, map[string]any{"expires_at": f.clock().Add(-time.Minute)}))
		c := f.aud.seed(t, r.ID, CategoryRunDispatchHoldNotice, f.clock().Add(-time.Hour), runDispatchHoldSystemActor,
			dispatchHoldNoticePayload{Phase: holdNoticePhaseClaimed, ActSequence: set.Sequence, Recipient: holdNoticeRecipientOperator, Attempt: 1})
		f.aud.seed(t, r.ID, CategoryRunDispatchHoldNotice, f.clock().Add(-time.Hour), runDispatchHoldSystemActor,
			dispatchHoldNoticePayload{Phase: holdNoticePhaseSent, ActSequence: set.Sequence, Recipient: holdNoticeRecipientOperator,
				Attempt: 1, ClaimSequence: c.Sequence, CrewSequence: 1})
		ids = append(ids, r.ID)
	}
	releases := func() int {
		n := 0
		for _, s := range f.sender.all() {
			if strings.Contains(s.msg.Payload.Summary, holdNoticeActReleaseExpired) {
				n++
			}
		}
		return n
	}
	st := newHoldSweepState()
	tick := f.s.sweepWatchHolds(context.Background(), st)
	f.s.waitHoldNotices()
	if n := releases(); n != noticeTickBudget || tick.Attempts != noticeTickBudget {
		t.Fatalf("tick 1 = %+v, release sends %d; want exactly 200 (the tick budget, no detached spawn)", tick, n)
	}
	cached := 0
	for _, id := range ids {
		if _, ok := st.runs[id]; ok {
			cached++
		}
	}
	if cached != 200 {
		t.Errorf("cached runs after tick 1 = %d, want 200 (50 owe a deferred release notice)", cached)
	}
	f.advance(time.Minute)
	f.s.sweepWatchHolds(context.Background(), st)
	f.s.waitHoldNotices()
	if n := releases(); n != 250 {
		t.Errorf("release sends after tick 2 = %d, want 250", n)
	}
}
