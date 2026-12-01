package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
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

	// d12cdbff: the kept occupancy's read error is logged at WARN naming
	// the run and base. CF: the self-heal's WARN log call deleted → no log
	// line, RED.
	t.Run("read error keeps and is logged", func(t *testing.T) {
		w := newMQMWorld(t)
		logs := &syncBuffer{}
		w.srv.cfg.Logger = slog.New(slog.NewTextHandler(logs, nil))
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
		var line string
		for _, l := range strings.Split(logs.String(), "\n") {
			if strings.Contains(l, "merge-base occupancy self-heal: the occupancy was kept") {
				line = l
			}
		}
		if !strings.Contains(line, "level=WARN") || !strings.Contains(line, "run_id="+r.id.String()) ||
			!strings.Contains(line, "base_ref="+mcqBase) || !strings.Contains(line, "could not be read") {
			t.Fatalf("self-heal log line = %q, want a WARN naming the run, the base and the read error", line)
		}
	})
}

// T3g (P1, P2): the crash-left inline sweep.
// CF-P1: the dc.Occupancy == nil skip removed → the no-occupancy claim gains
// a dispatch_failed row, RED. CF-P2: the per-tick heal call removed → the
// claim young at boot is never marked, RED. CF-guard (1b78801d): the sweep's
// merged-or-closed branch deleted → the merged PR's claim is marked
// dispatch_failed, RED (the sweep runs BEFORE the self-heal, so its own guard
// is what sees the merged PR; the ending's source is crash_sweep).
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
		logs := &syncBuffer{}
		w.srv.cfg.Logger = slog.New(slog.NewTextHandler(logs, nil))
		w.srv.PumpMergeCandidateQueues(ctx)
		w.requireClaim(r, mergequeue.DispatchDispatched)
		if found, _ := w.baseOwnOcc(r); found {
			t.Fatal("merged PR: occupancy stands")
		}
		if got := w.settledOutcomes(r); len(got) != 0 {
			t.Fatalf("settled rows = %v, want none", got)
		}
		if l := logs.String(); !strings.Contains(l, `msg="merge-base occupancy: ended" run_id=`+r.id.String()) ||
			!strings.Contains(l, "reason=pr_merged source="+mergeBaseEndSourceCrashSweep) || strings.Contains(l, "source="+mergeBaseEndSourceSelfHeal) {
			t.Fatalf("ender log = %q, want the merged PR ended by the sweep's own guard (source %s)", l, mergeBaseEndSourceCrashSweep)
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
// occupancy; a moved base (the head no longer contains the base tip) is
// advanced at admission and forces a new pass at the new head, merging
// nothing. CF (run): mergeCandidateStatePassed dropped from
// applyMergeCandidateStartToEntry's passed case (the already_passed arm:
// phase passed, no new pass) → the level head is never merged, RED on the
// level row. Dropping it only from admitMergeCandidateEntry's case list stays
// green: beginMergeCandidateVerifyPass answers passed for the same head and
// re-enters the same arm.
func TestBaseOwnD3_LevelHeadMergesOnExistingPass(t *testing.T) {
	t.Run("level head merges on its existing pass", func(t *testing.T) {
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
	})
	t.Run("a moved base forces a new pass", func(t *testing.T) {
		w := newMQMWorld(t)
		r := w.seed("a", "h1", []byte(mcvUndelegatedSpecYAML))
		w.mqpHeldIntent(r, "h1", false)
		w.behind(r, "h1", "h2") // the base moved past h1 after its pass
		w.pumpBase(r)
		w.requireMerges(0)
		e := w.storeEntry(r)
		if e.State != mergequeue.StateLive || e.Phase != mergequeue.PhaseVerifying || e.AnchoredHeadSHA != "h2" {
			t.Fatalf("entry = %s/%s at %s, want live verifying a new pass at the advanced head h2", e.State, e.Phase, e.AnchoredHeadSHA)
		}
		for _, row := range w.rows(r, CategoryMergeQueueVerified) {
			if w.payload(row)["source"] == mergeQueueVerifiedSourceAlreadyPassed {
				t.Fatal("a moved base was admitted already_passed")
			}
		}
	})
}

// baseOwnListedStore closes listed once DispatchedClaims has answered (the
// sweep's unlocked listing), so a test can act between the listing and the
// sweep's merge-intent lock.
type baseOwnListedStore struct {
	*mergequeue.PostgresStore
	listed chan struct{}
	once   *sync.Once
}

func (s baseOwnListedStore) DispatchedClaims(ctx context.Context, path string) ([]mergequeue.DispatchedClaim, error) {
	out, err := s.PostgresStore.DispatchedClaims(ctx, path)
	s.once.Do(func() { close(s.listed) })
	return out, err
}

// baseOwnHoldLock holds r's merge-intent lock on a goroutine (an in-flight
// handler) and returns once it is held. release ends the hold (idempotent,
// also run at cleanup); wait returns the lock call's error.
func (w *mqmWorld) baseOwnHoldLock(r *mcqRun) (release func(), wait func() error) {
	w.t.Helper()
	held, rel, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	var once sync.Once
	release = func() { once.Do(func() { close(rel) }) }
	w.t.Cleanup(release)
	go func() {
		done <- w.srv.withRunMergeLock(context.Background(), r.id, func(context.Context) error {
			close(held)
			<-rel
			return nil
		})
	}()
	select {
	case <-held:
	case err := <-done:
		w.t.Fatalf("hold the merge-intent lock: %v", err)
	case <-time.After(10 * time.Second):
		w.t.Fatal("the merge-intent lock was not taken")
	}
	return release, func() error { return <-done }
}

// baseOwnPumpAsync runs one pump tick on a goroutine; the channel closes
// when it returns.
func (w *mqmWorld) baseOwnPumpAsync() <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		w.srv.PumpMergeCandidateQueues(context.Background())
	}()
	return done
}

func baseOwnAwait(t *testing.T, ch <-chan struct{}, within time.Duration, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(within):
		t.Fatalf("%s did not happen within %s", what, within)
	}
}

// baseOwnShortLockBound shortens the sweep and self-heal lock-acquire bound
// for the test (package var: such a test must not run in parallel).
func baseOwnShortLockBound(t *testing.T, d time.Duration) {
	t.Helper()
	prev := mergeBaseSweepLockAcquireBound
	mergeBaseSweepLockAcquireBound = d
	t.Cleanup(func() { mergeBaseSweepLockAcquireBound = prev })
}

// T3g lock legs (c0d2e28d, 35b8b487, 79d6b5b9, R10): the crash-left sweep
// against a handler holding the run's merge-intent lock.
func TestBaseOwnCrashSweep_HandlerLock(t *testing.T) {
	agedClaim := func(t *testing.T) (*mqmWorld, *mcqRun, chan struct{}) {
		w := newMQMWorld(t)
		r := w.seed("l", "h1", []byte(mcvUndelegatedSpecYAML))
		w.baseOwnClaimInline(r, "h1")
		w.exec(`UPDATE merge_dispatch_claims SET claimed_at = `+mqrAged+` WHERE run_id = $1`, r.id)
		listed := make(chan struct{})
		w.srv.cfg.MergeQueue = baseOwnListedStore{PostgresStore: w.store, listed: listed, once: &sync.Once{}}
		return w, r, listed
	}

	// Nothing is written while the handler holds the lock; the claim is
	// judged once it is released. Deterministic: with a short acquire bound
	// the locked tick COMPLETES (lock timeout) while the handler still holds
	// the lock, and only then is the claim inspected; no sleep. CF: the
	// sweep's lock dropped (the locked half called directly) → that tick
	// writes dispatch_failed while the handler holds the lock, RED.
	t.Run("judged only after the handler releases the lock", func(t *testing.T) {
		baseOwnShortLockBound(t, 200*time.Millisecond)
		w, r, listed := agedClaim(t)
		release, wait := w.baseOwnHoldLock(r)
		done := w.baseOwnPumpAsync()
		baseOwnAwait(t, listed, 10*time.Second, "the sweep's listing")
		baseOwnAwait(t, done, 10*time.Second, "the tick bounded by the held lock")
		w.requireClaim(r, mergequeue.DispatchDispatched)
		if got := w.settledOutcomes(r); len(got) != 0 {
			t.Fatalf("settled rows while the handler holds the lock = %v, want none", got)
		}
		release()
		if err := wait(); err != nil {
			t.Fatalf("handler lock: %v", err)
		}
		w.srv.PumpMergeCandidateQueues(context.Background())
		w.srv.bgMergeQueuePump.Wait()
		w.requireClaim(r, mergequeue.DispatchFailed)
		if got := w.settledOutcomes(r); fmt.Sprint(got) != "[dispatch_failed]" {
			t.Fatalf("settled rows after the release = %v, want [dispatch_failed]", got)
		}
	})

	// The handler settles its own claim while the sweep waits: the locked
	// re-read sees it changed and writes nothing. CF: the re-read's state /
	// ClaimedAt comparison dropped → the sweep appends its own
	// dispatch_failed row, RED.
	t.Run("a claim the handler settled meanwhile is left to it", func(t *testing.T) {
		w, r, listed := agedClaim(t)
		release, wait := w.baseOwnHoldLock(r)
		done := w.baseOwnPumpAsync()
		baseOwnAwait(t, listed, 10*time.Second, "the sweep's listing")
		if err := w.store.MarkMergeDispatchFailed(context.Background(), r.id, "github: 502"); err != nil {
			t.Fatalf("the handler's own settlement: %v", err)
		}
		release()
		if err := wait(); err != nil {
			t.Fatalf("handler lock: %v", err)
		}
		baseOwnAwait(t, done, 30*time.Second, "the pump tick")
		w.requireClaim(r, mergequeue.DispatchFailed)
		if got := w.settledOutcomes(r); len(got) != 0 {
			t.Fatalf("settled rows = %v, want none from the sweep", got)
		}
	})

	// 35b8b487 / 79d6b5b9: the webhook ends the occupancy (it takes no
	// merge-intent lock and leaves the claim dispatched) while the forge
	// still reads the PR open; the sweep, judging under the lock, never
	// touches a claim whose occupancy is gone (P1). CF: the locked
	// occupancy re-check (mergeBaseOccupancyStands) dropped → a
	// dispatch_failed row and a dispatch_failed claim on a resolved run, RED.
	t.Run("an occupancy ended while the sweep waits is never touched", func(t *testing.T) {
		w, r, listed := agedClaim(t)
		release, wait := w.baseOwnHoldLock(r)
		done := w.baseOwnPumpAsync()
		baseOwnAwait(t, listed, 10*time.Second, "the sweep's listing")
		w.srv.endMergeBaseOccupancyOnPRResolved(context.Background(), r.id, true)
		w.srv.bgMergeQueuePump.Wait()
		release()
		if err := wait(); err != nil {
			t.Fatalf("handler lock: %v", err)
		}
		baseOwnAwait(t, done, 30*time.Second, "the pump tick")
		w.requireClaim(r, mergequeue.DispatchDispatched)
		if got := w.settledOutcomes(r); len(got) != 0 {
			t.Fatalf("settled rows = %v, want none (P1: no occupancy, never touched)", got)
		}
		if found, _ := w.baseOwnOcc(r); found {
			t.Fatal("the webhook's ending did not hold")
		}
	})

	// R10: a lock held past the bound leaves the claim unchanged and the
	// tick returns. CF: the bounded acquire removed (withRunMergeLock on the
	// tick's own context) → the tick blocks until the handler releases, RED.
	t.Run("a lock held past the bound leaves the claim unchanged", func(t *testing.T) {
		baseOwnShortLockBound(t, 200*time.Millisecond)
		w, r, _ := agedClaim(t)
		release, wait := w.baseOwnHoldLock(r)
		done := w.baseOwnPumpAsync()
		baseOwnAwait(t, done, 10*time.Second, "the bounded tick")
		w.requireClaim(r, mergequeue.DispatchDispatched)
		if got := w.settledOutcomes(r); len(got) != 0 {
			t.Fatalf("settled rows = %v, want none after a lock timeout", got)
		}
		if found, uncertain := w.baseOwnOcc(r); !found || uncertain {
			t.Fatalf("occupancy found=%v uncertain=%v, want it standing and certain", found, uncertain)
		}
		release()
		if err := wait(); err != nil {
			t.Fatalf("handler lock: %v", err)
		}
	})
}

// c9c51388: the self-heal judges each occupancy inside the run's
// merge-intent lock. A's PR is closed while A's handler is mid-dispatch: the
// tick's bounded acquire times out, so the occupancy stands and B is not
// admitted; A's PR is then reopened before the handler finishes, and the next
// tick reads it open under the lock and keeps it. CF: the self-heal's lock
// dropped (judged on the unlocked read) → the first tick ends A's occupancy
// on the closed read and admits B during A's dispatch, RED.
func TestBaseOwnPumpSelfHeal_WaitsForInFlightHandler(t *testing.T) {
	baseOwnShortLockBound(t, 200*time.Millisecond)
	w := newMQMWorld(t)
	ctx := context.Background()
	a := w.seed("a", "h1", []byte(mcvUndelegatedSpecYAML))
	w.baseOwnClaimInline(a, "h1") // young: the crash sweep never judges it
	b := w.seed("b", "b1", []byte(mcvUndelegatedSpecYAML))
	w.mqpHeldIntent(b, "b1", false)
	w.mqrPR(a, false, "closed")
	release, wait := w.baseOwnHoldLock(a)

	w.srv.PumpMergeCandidateQueues(ctx)
	w.srv.bgMergeQueuePump.Wait()
	if found, _ := w.baseOwnOcc(a); !found {
		t.Fatal("the self-heal ended A's occupancy while A's handler held its lock")
	}
	if e := w.storeEntry(b); e.State != mergequeue.StateHeld {
		t.Fatalf("B = %s, want held while A's dispatch is in flight", e.State)
	}

	w.mqrPR(a, false, "open") // reopened before the dispatch finished
	release()
	if err := wait(); err != nil {
		t.Fatalf("handler lock: %v", err)
	}
	w.srv.PumpMergeCandidateQueues(ctx)
	w.srv.bgMergeQueuePump.Wait()
	if found, _ := w.baseOwnOcc(a); !found {
		t.Fatal("a reopened PR's occupancy ended")
	}
	if e := w.storeEntry(b); e.State != mergequeue.StateHeld {
		t.Fatalf("B = %s, want held while A's occupancy stands", e.State)
	}
	w.requireMerges(0)
}

// R4 (ADR-112 R3/A1.3), server level: X occupies the base and X's own held
// entry re-yields at admission (a red required check). Each pump admits X at
// most once per yield: three ticks record ONE admission and ONE
// merge_queue_yielded row, X stays marked with no merge_queue_yield_cleared
// row (the store admit never clears a marker), B, held ahead of X, is never
// admitted while X occupies, and each later tick logs the occupied base with
// X as its occupant (R11) and never an admit failure. CF: the occupant
// select's `yielded_at IS NULL` dropped (store_occupancy.go) → the marked X
// entry is selected again and its admission fails the yield_live check
// every tick ("admit failed" logged), RED; CF: the occupant admission also
// clearing the marker → X readmitted with no re-probe row, RED.
func TestBaseOwnPump_OccupantReyieldIsBounded(t *testing.T) {
	w := newMQMWorld(t)
	ctx := context.Background()
	logs := &syncBuffer{}
	w.srv.cfg.Logger = slog.New(slog.NewTextHandler(logs, nil))
	b := w.seed("b", "b1", []byte(mcvUndelegatedSpecYAML))
	x := w.seed("x", "x1", []byte(mcvUndelegatedSpecYAML))
	w.mqpHeldIntent(b, "b1", false)
	w.mqpHeldIntent(x, "x1", false)
	w.baseOwnClaimInline(x, "x1") // X's own dispatch occupies the base (PR open, young claim)
	w.exec(`UPDATE runs SET required_checks_snapshot = '{"contexts":["ci"]}' WHERE id = $1`, x.id)
	w.gh.set(func() {
		w.gh.checks["x1"] = `[{"id":1,"name":"ci","status":"completed","conclusion":"failure","started_at":"2026-01-01T00:00:00Z","completed_at":"2026-01-01T00:01:00Z","check_suite":{"id":1},"app":{"slug":"github-actions"}}]`
	})
	for i := 0; i < 3; i++ {
		w.srv.PumpMergeCandidateQueues(ctx)
		w.srv.bgMergeQueuePump.Wait()
		if n := len(w.rows(x, CategoryMergeCandidateQueueAdmitted)); n != 1 {
			t.Fatalf("tick %d: X admissions = %d, want exactly 1 (bounded)", i+1, n)
		}
	}
	w.requireYielded(x, mergeQueueYieldMergeChecksRed, mergeQueueYieldNextRetriggerCI, mergeQueueYieldSiteAdmission)
	if n := len(w.rows(x, CategoryMergeQueueYieldCleared)); n != 0 {
		t.Fatalf("merge_queue_yield_cleared rows = %d, want 0 (no clear without a re-probe)", n)
	}
	if e := w.storeEntry(b); e.State != mergequeue.StateHeld || len(w.rows(b, CategoryMergeCandidateQueueAdmitted)) != 0 {
		t.Fatalf("B = %s, want held and never admitted while X occupies", e.State)
	}
	w.requireMerges(0)
	l := logs.String()
	if strings.Contains(l, "admit failed") {
		t.Fatalf("pump log carries an admit failure, want none:\n%s", l)
	}
	if n := strings.Count(l, "the base is occupied by another run's merge dispatch"); n < 2 || !strings.Contains(l, "occupants=["+x.id.String()+"]") {
		t.Fatalf("occupied-base log lines = %d, want one per later tick naming X as the occupant:\n%s", n, l)
	}
}

// a868d0d2 (queue caller): the run's own UNCERTAIN occupancy stands on
// another base, so merge-on-pass's base-bound claim is refused: it holds the
// distinct occupancy_uncertain reason (not transient), naming the occupied
// base, with no claim and no forge call. CF: the ErrOccupancyBaseMismatch arm
// in mergeOnPassLocked dropped → held transient, RED.
func TestBaseOwnMergeOnPass_OccupancyMismatchHolds(t *testing.T) {
	w := newMQMWorld(t)
	a, req := w.ready("a", "h1", mcvUndelegatedSpecYAML)
	w.exec(`INSERT INTO merge_base_occupancies (run_id, account_id, repo, base_ref, path, head_sha, claimed_at, uncertain_at)
SELECT id, account_id, repo, 'release', 'inline', 'h0', clock_timestamp(), clock_timestamp() FROM runs WHERE id = $1`, a.id)
	out := w.decide(w.realLedger(req))
	requireOutcome(t, out, mergeOnPassHeld, mergeOnPassReasonOccupancyUncertain)
	if !strings.Contains(out.Detail, "release") || out.ExpiryYield != nil {
		t.Fatalf("detail = %q expiry yield %v, want the occupied base named and no expiry yield", out.Detail, out.ExpiryYield)
	}
	w.requireMerges(0)
	if n := w.claims(a); n != 0 {
		t.Fatalf("claims = %d, want 0 (rolled back)", n)
	}
}
