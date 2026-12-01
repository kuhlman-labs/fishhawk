package server

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
	"github.com/kuhlman-labs/fishhawk/backend/internal/issuecomment"
	"github.com/kuhlman-labs/fishhawk/backend/internal/mergequeue"
)

// Slice 3 of ADR-152 D1-D3 (#4832): the queue's base-bound claim, the single
// ender, its endings, the orphan release's uncertain mark and the crash-left
// inline sweep, over the real Postgres store (mqmWorld / the slice-2
// overdue fixture). Helpers carry the baseOwn prefix.

// baseOwnHookLedger is the real D1 ledger with a hook run before each claim
// (the seam between SetPhase(merging) and the claim) and after it.
type baseOwnHookLedger struct {
	mergeQueueDispatchLedger
	before, after func()
}

func (l baseOwnHookLedger) run(f func()) {
	if f != nil {
		f()
	}
}

func (l baseOwnHookLedger) ClaimMergeDispatch(ctx context.Context, runID uuid.UUID, path, head string) (mergequeue.DispatchClaim, bool, error) {
	l.run(l.before)
	c, ok, err := l.mergeQueueDispatchLedger.ClaimMergeDispatch(ctx, runID, path, head)
	l.run(l.after)
	return c, ok, err
}

func (l baseOwnHookLedger) ClaimMergeDispatchAt(ctx context.Context, req mergequeue.ClaimRequest) (mergequeue.DispatchClaim, bool, error) {
	l.run(l.before)
	c, ok, err := l.mergeQueueDispatchLedger.ClaimMergeDispatchAt(ctx, req)
	l.run(l.after)
	return c, ok, err
}

// baseOwnFaultStore injects an error into one occupancy method.
type baseOwnFaultStore struct {
	*mergequeue.PostgresStore
	markErr, endErr error
}

func (s baseOwnFaultStore) MarkMergeBaseOccupancyUncertain(ctx context.Context, runID uuid.UUID) error {
	if s.markErr != nil {
		return s.markErr
	}
	return s.PostgresStore.MarkMergeBaseOccupancyUncertain(ctx, runID)
}

func (s baseOwnFaultStore) EndMergeBaseOccupancy(ctx context.Context, req mergequeue.EndRequest) (mergequeue.EndedOccupancy, bool, error) {
	if s.endErr != nil {
		return mergequeue.EndedOccupancy{}, false, s.endErr
	}
	return s.PostgresStore.EndMergeBaseOccupancy(ctx, req)
}

// baseOwnOcc reads r's occupancy: found, and whether it is uncertain.
func (w *mqmWorld) baseOwnOcc(r *mcqRun) (found, uncertain bool) {
	w.t.Helper()
	var n, u int
	if err := w.pool.QueryRow(context.Background(),
		`SELECT count(*), count(uncertain_at) FROM merge_base_occupancies WHERE run_id = $1`, r.id).Scan(&n, &u); err != nil {
		w.t.Fatalf("read occupancy: %v", err)
	}
	return n == 1, u == 1
}

// baseOwnClaimInline takes r's base-bound inline claim on mcqBase.
func (w *mqmWorld) baseOwnClaimInline(r *mcqRun, head string) mergequeue.DispatchClaim {
	w.t.Helper()
	c, err := w.store.ClaimMergeDispatchAt(context.Background(), mergequeue.ClaimRequest{RunID: r.id,
		Path: mergequeue.DispatchPathInline, HeadSHA: head, BaseRef: mcqBase})
	if err != nil {
		w.t.Fatalf("inline claim: %v", err)
	}
	return c
}

var errBaseOwnTypedRefusal = fmt.Errorf("pinned merge: %w", forge.ErrPullRequestNotMergeable)

// T3a (Q1): the run is cancelled between SetPhase(merging) and the claim, so
// its entry settles and B is admitted: the queue claim confirms its entry is
// still the base's live entry, holds entry_changed, and the forge is never
// called. CF: mergeOnPassClaim's capability branch removed (legacy claim)
// → the merger is called, RED.
func TestBaseOwnMergeOnPass_ClaimRequiresOwnLiveEntry(t *testing.T) {
	w := newMQMWorld(t)
	ctx := context.Background()
	a, req := w.ready("a", "h1", mcvUndelegatedSpecYAML)
	b := w.seed("b", "b1", []byte(mcvUndelegatedSpecYAML))
	w.mqpHeldIntent(b, "b1", false)
	e := req.Entry
	req.Ledger = baseOwnHookLedger{mergeQueueDispatchLedger: mergeQueueDispatchLedger{q: w.store}, before: func() {
		if _, err := w.store.Settle(ctx, e.ID, mergequeue.StateDropped, mergeCandidateQueueReasonRunTerminal); err != nil {
			t.Errorf("settle A: %v", err)
		}
		if adm, err := w.store.AdmitNext(ctx, e.Base()); err != nil || !adm.Admitted {
			t.Errorf("admit B: %+v %v", adm, err)
		}
	}}
	requireOutcome(t, w.decide(req), mergeOnPassHeld, mergeOnPassReasonEntryChanged)
	w.requireMerges(0)
	if n := w.claims(a); n != 0 {
		t.Fatalf("A claims = %d, want 0 (nothing written)", n)
	}
	if found, _ := w.baseOwnOcc(a); found {
		t.Fatal("A occupies the base after a refused claim")
	}
}

// T3c: a merged tail ends the occupancy the queue claim created.
// CF: the ender call in mergeOnPassMerged removed → the occupancy stands, RED.
func TestBaseOwnMergeOnPass_MergedEndsOccupancy(t *testing.T) {
	w := newMQMWorld(t)
	a, req := w.ready("a", "h1", mcvUndelegatedSpecYAML)
	occupied := false
	req.Ledger = baseOwnHookLedger{mergeQueueDispatchLedger: mergeQueueDispatchLedger{q: w.store}, after: func() {
		occupied, _ = w.baseOwnOcc(a)
	}}
	requireOutcome(t, w.decide(req), mergeOnPassMerged, mergeCandidateQueueReasonMergedByQueue)
	if !occupied {
		t.Fatal("the queue claim did not occupy its base")
	}
	if found, _ := w.baseOwnOcc(a); found {
		t.Fatal("the occupancy stands after the merged tail")
	}
}

// T3c: a typed refusal of a FIRST dispatch ends the occupancy; a typed
// refusal of a re-armed retry (uncertain_at set) keeps it.
// CF: the ender call in settleMergeDispatchClaim's release branch removed →
// the first-dispatch occupancy stands, RED.
func TestBaseOwnSettle_TypedReleaseEndsOnlyCertain(t *testing.T) {
	w := newMQMWorld(t)
	ctx := context.Background()
	a := w.seed("a", "h1", []byte(mcvUndelegatedSpecYAML))
	claim := w.baseOwnClaimInline(a, "h1")
	if got := w.srv.settleMergeDispatchClaim(ctx, w.srv.mergeDispatchLedger(), claim, errBaseOwnTypedRefusal); got != mergeDispatchRelease {
		t.Fatalf("outcome = %s, want release", got)
	}
	w.srv.bgMergeQueuePump.Wait()
	if found, _ := w.baseOwnOcc(a); found {
		t.Fatal("a first dispatch's typed refusal left the occupancy standing")
	}
	w.baseOwnClaimInline(a, "h1") // the claim MarkMergeDispatchFailed marks
	if err := w.store.MarkMergeDispatchFailed(ctx, a.id, "github: 502"); err != nil {
		t.Fatalf("mark failed: %v", err)
	}
	w.exec(`DELETE FROM merge_dispatch_claims WHERE run_id = $1`, a.id) // the operator re-arm
	claim = w.baseOwnClaimInline(a, "h1")
	if got := w.srv.settleMergeDispatchClaim(ctx, w.srv.mergeDispatchLedger(), claim, errBaseOwnTypedRefusal); got != mergeDispatchRelease {
		t.Fatalf("retry outcome = %s, want release", got)
	}
	if found, uncertain := w.baseOwnOcc(a); !found || !uncertain {
		t.Fatalf("re-armed retry's refusal: occupancy found=%v uncertain=%v, want an uncertain standing occupancy", found, uncertain)
	}
}

// T3d (Q2): the orphan release marks the occupancy uncertain BEFORE it
// releases, so a later typed refusal of the re-claim cannot end it; a mark
// failure holds orphaned_claim_release_failed with the claim standing.
// CF: the mark call removed → the later typed refusal ends the occupancy, RED.
func TestBaseOwnOrphanRelease_MarksUncertainFirst(t *testing.T) {
	w := newMQMWorld(t)
	ctx := context.Background()
	a, _ := w.ready("a", "h1", mcvUndelegatedSpecYAML)
	e := w.active(a)
	ref := &mergequeue.QueueEntryRef{ID: e.ID, Epoch: e.AdmissionEpoch}
	claimQueue := func() mergequeue.DispatchClaim {
		c, err := w.store.ClaimMergeDispatchAt(ctx, mergequeue.ClaimRequest{RunID: a.id, Path: mergequeue.DispatchPathQueue,
			HeadSHA: "h1", BaseRef: mcqBase, QueueEntry: ref})
		if err != nil {
			t.Fatalf("queue claim: %v", err)
		}
		return c
	}
	claimQueue()
	w.exec(`UPDATE merge_dispatch_claims SET claimed_at = `+mqrAged+` WHERE run_id = $1`, a.id)
	claim := w.mqrClaim(a)

	w.srv.cfg.MergeQueue = baseOwnFaultStore{PostgresStore: w.store, markErr: errors.New("injected mark failure")}
	released, reason, _ := w.srv.mergeOnPassReleaseOrphanedClaim(ctx, w.srv.mergeDispatchLedger(), claim, "unrecorded")
	if released || reason != mergeOnPassReasonOrphanReleaseFailed {
		t.Fatalf("mark failure: released=%v reason=%q, want held %s", released, reason, mergeOnPassReasonOrphanReleaseFailed)
	}
	w.requireClaim(a, mergequeue.DispatchDispatched)

	w.srv.cfg.MergeQueue = w.store
	released, reason, _ = w.srv.mergeOnPassReleaseOrphanedClaim(ctx, w.srv.mergeDispatchLedger(), claim, "unrecorded")
	if !released || reason != "" {
		t.Fatalf("release: released=%v reason=%q", released, reason)
	}
	if found, uncertain := w.baseOwnOcc(a); !found || !uncertain {
		t.Fatalf("after the orphan release: found=%v uncertain=%v, want uncertain", found, uncertain)
	}
	reclaim := claimQueue()
	w.srv.settleMergeDispatchClaim(ctx, w.srv.mergeDispatchLedger(), reclaim, errBaseOwnTypedRefusal)
	if found, _ := w.baseOwnOcc(a); !found {
		t.Fatal("a typed refusal of the re-claim ended the orphan's uncertain occupancy")
	}
}

// T3b (ADR-152 validation, depth 1): an uncertain queue dispatch, then the
// run's cancellation: dropping its entry admits no other entry and starts no
// pass until the occupancy ends; the merged webhook ends it and B is
// admitted. CF: the queue claim made base-less (mergeOnPassClaim's legacy
// branch) → B is admitted right after A's drop, RED.
func TestBaseOwnMergeOnPass_UncertainKeepsOccupancyAfterCancel(t *testing.T) {
	w := newMQMWorld(t)
	ctx := context.Background()
	a, req := w.ready("a", "h1", mcvUndelegatedSpecYAML)
	b := w.seed("b", "b1", []byte(mcvUndelegatedSpecYAML))
	w.mqpHeldIntent(b, "b1", false)
	w.merger.err = errors.New("github: 502 bad gateway")
	requireOutcome(t, w.decide(w.realLedger(req)), mergeOnPassHeld, mergeOnPassReasonTransient)
	w.merger.err = nil
	w.srv.mergeInFlight.clear(a.id)
	w.requireClaim(a, mergequeue.DispatchFailed)
	if found, uncertain := w.baseOwnOcc(a); !found || !uncertain {
		t.Fatalf("uncertain dispatch: found=%v uncertain=%v", found, uncertain)
	}
	w.srv.releaseMergeCandidateQueueForRun(ctx, a.id, mergeCandidateQueueReasonRunTerminal)
	w.srv.bgMergeQueuePump.Wait()
	w.srv.PumpMergeCandidateQueues(ctx)
	if e := w.storeEntry(b); e.State != mergequeue.StateHeld || e.Phase != "" {
		t.Fatalf("B = %s/%s, want held with no pass while A's uncertain occupancy stands", e.State, e.Phase)
	}
	if n := w.mqrCount("b1"); n != 0 {
		t.Fatalf("B merges = %d, want 0", n)
	}
	w.srv.endMergeBaseOccupancyOnPRResolved(ctx, a.id, true)
	w.srv.bgMergeQueuePump.Wait()
	if e := w.storeEntry(b); e.State != mergequeue.StateLive && e.State != mergequeue.StateMerged {
		t.Fatalf("B = %s, want admitted once A's occupancy ended", e.State)
	}
}

// T3e: the PR-resolution webhook's merged and closed observations end it.
// CF: endMergeBaseOccupancyOnPRResolved's body returned early → stands, RED.
func TestBaseOwnWebhook_EndsOccupancy(t *testing.T) {
	w := newMQMWorld(t)
	for _, merged := range []bool{true, false} {
		r := w.seed(fmt.Sprintf("w%v", merged), "h1", []byte(mcvUndelegatedSpecYAML))
		w.baseOwnClaimInline(r, "h1")
		w.srv.endMergeBaseOccupancyOnPRResolved(context.Background(), r.id, merged)
		w.srv.bgMergeQueuePump.Wait()
		if found, _ := w.baseOwnOcc(r); found {
			t.Fatalf("merged=%v: the occupancy stands after the webhook", merged)
		}
	}
}

// baseOwnCountPRReads counts GET /pulls/{n} per PR number.
func (w *mqmWorld) baseOwnCountPRReads() func(pr int) int {
	var mu sync.Mutex
	reads := map[string]int{}
	w.mu.Lock()
	w.onResponse = func(path string) {
		if mqmPullPath.MatchString(path) {
			mu.Lock()
			reads[path]++
			mu.Unlock()
		}
	}
	w.mu.Unlock()
	return func(pr int) int {
		mu.Lock()
		defer mu.Unlock()
		n := 0
		for p, c := range reads {
			if m := mqmPullPath.FindStringSubmatch(p); m != nil && m[1] == fmt.Sprint(pr) {
				n += c
			}
		}
		return n
	}
}

// T3f: the pump self-heal walks every occupied base (here no entry exists at
// all), ends a merged or closed PR's occupancy, keeps an open one, and reads
// each occupying run's PR at most once per tick, shared with the sweep.
// CF: the healMergeBaseOccupancies call in PumpMergeCandidateQueues removed →
// the merged occupancy stands, RED.
func TestBaseOwnPumpSelfHeal(t *testing.T) {
	w := newMQMWorld(t)
	ctx := context.Background()
	merged := w.seed("m", "h1", []byte(mcvUndelegatedSpecYAML))
	closed := w.seed("c", "h2", []byte(mcvUndelegatedSpecYAML))
	open := w.seed("o", "h3", []byte(mcvUndelegatedSpecYAML))
	for _, r := range []*mcqRun{merged, closed, open} {
		w.baseOwnClaimInline(r, "h-"+r.branch)
	}
	w.exec(`UPDATE merge_dispatch_claims SET claimed_at = `+mqrAged+` WHERE run_id = $1`, open.id) // the sweep judges it too
	w.mqrPR(merged, true, "closed")
	w.mqrPR(closed, false, "closed")
	reads := w.baseOwnCountPRReads()
	w.srv.PumpMergeCandidateQueues(ctx)
	if found, _ := w.baseOwnOcc(merged); found {
		t.Error("merged PR: occupancy stands")
	}
	if found, _ := w.baseOwnOcc(closed); found {
		t.Error("closed PR: occupancy stands")
	}
	if found, _ := w.baseOwnOcc(open); !found {
		t.Error("open PR: occupancy ended")
	}
	for _, r := range []*mcqRun{merged, closed, open} {
		if n := reads(r.pr); n != 1 {
			t.Errorf("%s: PR reads this tick = %d, want 1 (one shared read per occupying run)", r.branch, n)
		}
	}

	t.Run("read error keeps", func(t *testing.T) {
		w := newMQMWorld(t)
		r := w.seed("e", "h1", []byte(mcvUndelegatedSpecYAML))
		w.baseOwnClaimInline(r, "h1")
		w.mqrPR(r, true, "closed")
		w.mu.Lock()
		w.prReadFail = true
		w.mu.Unlock()
		w.srv.PumpMergeCandidateQueues(context.Background())
		if found, _ := w.baseOwnOcc(r); !found {
			t.Fatal("a PR read error ended the occupancy")
		}
	})
}

// T3g (P1, P2): the crash-left inline sweep.
// CF-P1: the dc.Occupancy == nil skip removed → the no-occupancy claim gains
// a dispatch_failed row, RED. CF-P2: the per-tick heal call removed → the
// claim young at boot is never marked, RED.
func TestBaseOwnCrashSweep(t *testing.T) {
	w := newMQMWorld(t)
	ctx := context.Background()
	noOcc := w.seed("n", "h1", []byte(mcvUndelegatedSpecYAML))
	if _, err := w.store.ClaimMergeDispatch(ctx, noOcc.id, mergequeue.DispatchPathInline, "h1"); err != nil {
		t.Fatalf("legacy claim: %v", err)
	}
	w.exec(`UPDATE merge_dispatch_claims SET claimed_at = `+mqrAged+` WHERE run_id = $1`, noOcc.id)
	young := w.seed("y", "h2", []byte(mcvUndelegatedSpecYAML))
	w.baseOwnClaimInline(young, "h2")
	w.exec(`UPDATE merge_dispatch_claims SET claimed_at = `+mqrYoung+` WHERE run_id = $1`, young.id)

	w.srv.resumeMergeCandidateQueues(ctx) // boot
	w.requireClaim(young, mergequeue.DispatchDispatched)
	w.exec(`UPDATE merge_dispatch_claims SET claimed_at = `+mqrAged+` WHERE run_id = $1`, young.id)
	w.srv.PumpMergeCandidateQueues(ctx) // a later tick

	w.requireClaim(noOcc, mergequeue.DispatchDispatched)
	if got := w.settledOutcomes(noOcc); len(got) != 0 {
		t.Fatalf("no-occupancy claim settled rows = %v, want none (P1)", got)
	}
	w.requireClaim(young, mergequeue.DispatchFailed)
	if got := w.settledOutcomes(young); fmt.Sprint(got) != "[dispatch_failed]" {
		t.Fatalf("swept claim settled rows = %v, want [dispatch_failed]", got)
	}
	if found, uncertain := w.baseOwnOcc(young); !found || !uncertain {
		t.Fatalf("swept occupancy found=%v uncertain=%v, want uncertain", found, uncertain)
	}

	t.Run("append failure, read error and merged PR change nothing else", func(t *testing.T) {
		w := newMQMWorld(t)
		ctx := context.Background()
		r := w.seed("f", "h1", []byte(mcvUndelegatedSpecYAML))
		w.baseOwnClaimInline(r, "h1")
		w.exec(`UPDATE merge_dispatch_claims SET claimed_at = `+mqrAged+` WHERE run_id = $1`, r.id)
		w.audit.failCategory = categoryMergeDispatchSettled
		w.srv.PumpMergeCandidateQueues(ctx)
		w.requireClaim(r, mergequeue.DispatchDispatched) // the row comes FIRST
		w.audit.failCategory = ""
		w.mu.Lock()
		w.prReadFail = true
		w.mu.Unlock()
		w.srv.PumpMergeCandidateQueues(ctx)
		w.requireClaim(r, mergequeue.DispatchDispatched)
		w.mu.Lock()
		w.prReadFail = false
		w.mu.Unlock()
		w.mqrPR(r, true, "closed")
		w.srv.PumpMergeCandidateQueues(ctx)
		w.requireClaim(r, mergequeue.DispatchDispatched)
		if found, _ := w.baseOwnOcc(r); found {
			t.Fatal("merged PR: occupancy stands")
		}
		if got := w.settledOutcomes(r); len(got) != 0 {
			t.Fatalf("settled rows = %v, want none", got)
		}
	})
}

// T3h (P5): a cancelled caller context still ends the occupancy; a store
// error is logged and the occupancy stands; no capability is a no-op.
// CF: ctx used instead of context.WithoutCancel → the occupancy stands, RED.
func TestBaseOwnEnder_CancelledContext(t *testing.T) {
	f := newBaseOwnOverdueFixture(t)
	id := f.occupy(time.Minute)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if !f.srv.endMergeBaseOccupancy(ctx, id, mergequeue.EndReasonPRMerged, mergeBaseEndSourceWebhook, false) {
		t.Fatal("a cancelled caller context did not end the occupancy")
	}
	f.srv.bgMergeQueuePump.Wait()
	other := f.occupy(time.Minute)
	f.srv.cfg.MergeQueue = baseOwnFaultStore{PostgresStore: f.store, endErr: errors.New("boom")}
	if f.srv.endMergeBaseOccupancy(context.Background(), other, mergequeue.EndReasonPRMerged, mergeBaseEndSourceWebhook, false) {
		t.Fatal("a store error reported ended")
	}
	var n int
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM merge_base_occupancies WHERE run_id = $1`, other).Scan(&n); err != nil || n != 1 {
		t.Fatalf("occupancy after a store error: n=%d err=%v, want standing", n, err)
	}
	f.srv.cfg.MergeQueue = nil
	if f.srv.endMergeBaseOccupancy(context.Background(), other, mergequeue.EndReasonPRMerged, mergeBaseEndSourceWebhook, false) {
		t.Fatal("no queue reported ended")
	}
}

// P4 (named slice-3 end to end): the REAL scanner pages, the REAL single
// ender ends, and issuecomment's page projection resolves the page; a
// cancelled or succeeded occupying run's page stays unresolved while its
// occupancy stands. CF: the ender's Record callback dropped → no ended row
// and the page stays unresolved, RED.
func TestBaseOwnOverdue_RealEnderResolvesPageE2E(t *testing.T) {
	f := newBaseOwnOverdueFixture(t)
	ctx := context.Background()
	cancelled := f.occupy(20 * time.Minute)
	succeeded := f.occupy(20 * time.Minute)
	f.scan()
	f.exec(`UPDATE runs SET state = 'cancelled' WHERE id = $1`, cancelled)
	f.exec(`UPDATE runs SET state = 'succeeded' WHERE id = $1`, succeeded)
	unresolved := func(runID uuid.UUID) string {
		t.Helper()
		r, err := f.repo.GetRun(ctx, runID)
		if err != nil {
			t.Fatalf("get run: %v", err)
		}
		entries, err := f.audit.ListForRun(ctx, runID)
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		return fmt.Sprint(issuecomment.UnresolvedPageClassEventKindsForRun(r, entries, nil))
	}
	for _, id := range []uuid.UUID{cancelled, succeeded} {
		if got := unresolved(id); got != "[merge_base_overdue]" {
			t.Fatalf("standing occupancy of a terminal run: unresolved = %s, want the page", got)
		}
	}
	f.srv.endMergeBaseOccupancy(ctx, cancelled, mergequeue.EndReasonPRClosed, mergeBaseEndSourceWebhook, false)
	f.srv.bgMergeQueuePump.Wait()
	if got := unresolved(cancelled); got != "[]" {
		t.Fatalf("after the real ender: unresolved = %s, want none", got)
	}
	if got := unresolved(succeeded); got != "[merge_base_overdue]" {
		t.Fatalf("the other run's page resolved: %s", got)
	}
	ended := f.rows(cancelled, CategoryMergeBaseOccupancyEnded)
	if len(ended) != 1 || ended[0]["reason"] != "pr_closed" || ended[0]["source"] != mergeBaseEndSourceWebhook {
		t.Fatalf("ended rows = %v", ended)
	}
}

// T3i (ADR-152 D3, depth 1): an entry reaching the head still level, with a
// passed verdict for its exact head, is admitted passed with source
// already_passed, starts no pass, and merge-on-pass merges it, ending its
// occupancy. CF: the already_passed admission arm dropped → a pass is
// started instead of a merge, RED.
func TestBaseOwnD3_LevelHeadMergesOnExistingPass(t *testing.T) {
	w := newMQMWorld(t)
	r := w.seed("a", "h1", []byte(mcvUndelegatedSpecYAML))
	w.mqpHeldIntent(r, "h1", false)
	w.pumpBase(r)
	if got := w.merger.calls(); fmt.Sprint(got) != "[h1]" {
		t.Fatalf("pinned merges = %v, want [h1] with no new pass", got)
	}
	verified := w.rows(r, CategoryMergeQueueVerified)
	if len(verified) != 1 || w.payload(verified[0])["source"] != mergeQueueVerifiedSourceAlreadyPassed {
		t.Fatalf("merge_queue_verified rows = %d, want one already_passed", len(verified))
	}
	if found, _ := w.baseOwnOcc(r); found {
		t.Fatal("the merged level head's occupancy stands")
	}
}
