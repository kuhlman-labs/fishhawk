package server

// ADR-156 operator merge window, slice 3 (#5753): the restart resume's
// crash-split return to place and its no-row-under-a-window redispatch
// precondition (X2), the boot pass's window tick (W4) and merge-on-pass's
// in-effect hold at its top plus the in-lock re-check (X6). Every fixture is
// pg-backed (the mcqFixture / mqmWorld shared pool); seeded state is written
// BY CONSTRUCTION so each RED lands on a behavioural assertion.

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
	"github.com/kuhlman-labs/fishhawk/backend/internal/mergequeue"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// mwpForgePR points the lifecycle tick's PR read at pr for every window
// (restored on cleanup), so no fixture depends on the fake forge's PR map.
func mwpForgePR(t *testing.T, pr *forge.PullRequest) *forge.PullRequest {
	t.Helper()
	mergeWindowReadPR = func(context.Context, *Server, mergequeue.MergeWindow) (*forge.PullRequest, error) {
		cp := *pr
		return &cp, nil
	}
	t.Cleanup(func() { mergeWindowReadPR = defaultMergeWindowReadPR })
	return pr
}

// mwpWindowVerdict appends a not_executed merge_candidate_verified row at head
// carrying merge_window_id on r's implement stage BY CONSTRUCTION: no queue
// hook runs, exactly the persisted state a crash between the W1 verdict and
// its return to place leaves.
func mwpWindowVerdict(f *mcqFixture, r *mcqRun, head string, win mergequeue.MergeWindow) {
	f.t.Helper()
	id := win.ID
	raw, _ := json.Marshal(mergeCandidateVerifiedPayload{HeadSHA: head, Cause: mergeCandidateCauseBaseAdvance,
		VerifyCommand: "scripts/test verify", Result: mergeCandidateResultNotExecuted,
		Reason: mergeWindowReasonBarrier + ": operator merge window " + win.ID.String(), OutputUntrusted: true,
		MergeWindowID: &id})
	kind, subj := audit.ActorSystem, "test"
	stage := r.impl.ID
	if _, err := f.audit.AppendChained(context.Background(), audit.ChainAppendParams{RunID: r.id, StageID: &stage,
		Timestamp: time.Now().UTC(), Category: CategoryMergeCandidateVerified, ActorKind: &kind, ActorSubject: &subj, Payload: raw}); err != nil {
		f.t.Fatalf("seed the window-refusal verdict: %v", err)
	}
}

// mwpResumed decodes r's merge_queue_resumed rows.
func mwpResumed(f *mcqFixture, r *mcqRun) []map[string]any {
	f.t.Helper()
	var out []map[string]any
	for _, e := range f.rows(r, CategoryMergeQueueResumed) {
		var p map[string]any
		if err := json.Unmarshal(e.Payload, &p); err != nil {
			f.t.Fatalf("decode merge_queue_resumed: %v", err)
		}
		out = append(out, p)
	}
	return out
}

// mwpRestarted is a NEW Server over the fixture's stores and pool: a restart.
func mwpRestarted(f *mcqFixture) *Server {
	f.t.Helper()
	s := New(f.srv.cfg)
	if s.mergeWindows == nil || s.MergeWindowWiringError() != nil {
		f.t.Fatalf("restarted server: window capability %v, wiring error %v", s.mergeWindows, s.MergeWindowWiringError())
	}
	s.postMergeHeadReadBackoff = testPostMergeHeadReadBackoff()
	return s
}

// --- X2: the crash-split return to place ---

// TestMergeWindowResume_CrashSplitReturnsToPlace: A is live verifying; its
// trigger is followed by a not_executed verdict carrying merge_window_id (the
// W1 settle committed) but the return to place was lost to a crash; B is held
// behind A and a window stands. A restarted server's boot pass appends ONE
// merge_queue_resumed return_to_place (step verifying) and returns A to held
// at its ORIGINAL place, ahead of B. Once the named PR is reported merged, the
// next pump's tick closes the window and the pump admits A (not B) and starts
// its pass. Counterfactual: delete the merge_window_id arm in
// decideMergeQueueResumeVerifying and the decision falls to record_unverified,
// so A reads live unverified with a record_unverified row: RED.
func TestMergeWindowResume_CrashSplitReturnsToPlace(t *testing.T) {
	f := newMCQFixture(t)
	a, b := f.wave()
	before := f.requireState(a, mergequeue.StateLive, "")
	if before.Phase != mergequeue.PhaseVerifying {
		t.Fatalf("A phase = %q, want verifying", before.Phase)
	}
	open := mwpForgePR(t, &forge.PullRequest{State: "open", HeadSHA: "w1"})
	win := f.openWindow(f.windowBase(a), 700)
	mwpWindowVerdict(f, a, before.AnchoredHeadSHA, win)
	// The settle's FailStage and restore ran before the crash: the implement
	// stage is back at its review gate (implement succeeded, review awaiting
	// approval), so only the window gates A's pass.
	f.setStage(a.impl.ID, run.StageStateSucceeded)
	f.setStage(a.review.ID, run.StageStateAwaitingApproval)
	triggersBefore := len(f.triggers(a))

	boot := mwpRestarted(f)
	boot.resumeMergeCandidateQueues(context.Background())
	boot.bgMergeQueuePump.Wait()

	rows := mwpResumed(f, a)
	if len(rows) != 1 || rows[0]["action"] != mergeQueueResumeActionReturnToPlace ||
		rows[0]["step"] != string(mergequeue.PhaseVerifying) || rows[0]["reason"] != mergeQueueResumeReasonLostWindowRefusalHook {
		t.Fatalf("merge_queue_resumed rows = %v, want exactly one return_to_place (step verifying, %s)",
			rows, mergeQueueResumeReasonLostWindowRefusalHook)
	}
	f.requireReturnedToPlace(a, b, win, before)
	if n := len(f.triggers(a)); n != triggersBefore {
		t.Fatalf("A triggers = %d, want %d (no pass starts while the window stands)", n, triggersBefore)
	}

	// The named PR merges: the tick closes the window, and admission resumes
	// with A first.
	open.State, open.Merged, open.MergeCommitSHA = "closed", true, "m700"
	mwpForgePR(t, open)
	f.srv.PumpMergeCandidateQueues(context.Background())
	f.srv.bgMergeQueuePump.Wait()
	if got, err := f.store.MergeWindowForBase(context.Background(), win.Base()); err != nil || got != nil {
		t.Fatalf("window after the PR merged = %+v, %v; want closed", got, err)
	}
	ea := f.requireState(a, mergequeue.StateLive, "")
	if ea.Phase != mergequeue.PhaseVerifying {
		t.Fatalf("A after close = live/%s, want live/verifying (its pass started)", ea.Phase)
	}
	if n := len(f.triggers(a)); n != triggersBefore+1 {
		t.Fatalf("A triggers after close = %d, want %d (a new pass)", n, triggersBefore+1)
	}
	f.requireState(b, mergequeue.StateHeld, "")
}

// TestMergeWindowResume_NoRowsWhileWindowStands: a live UNVERIFIED entry
// with merge intent, exactly one runner_failed not_executed verdict at the
// anchored head, the implement stage succeeded, no live trigger and the PR
// open at the head (every redispatch precondition met) plus a standing
// window. Two pump ticks append ZERO merge_queue_resumed rows and start no
// pass. Counterfactual: delete the window precondition in
// mergeQueueRedispatchEligible and each tick appends redispatch_pass before
// begin refuses at the barrier: two rows, RED.
func TestMergeWindowResume_NoRowsWhileWindowStands(t *testing.T) {
	w := newMQMWorld(t)
	mwpForgePR(t, &forge.PullRequest{State: "open", HeadSHA: "w1"})
	r, e := mqrvSeed(w, "a", "a1", mergequeue.PhaseUnverified, true)
	mqrvVerdict(w, r, "a1", mergeCandidateResultNotExecuted, "runner_failed: the runner crashed")
	w.openWindow(e.Base(), 701)

	for i := 0; i < 2; i++ {
		w.srv.PumpMergeCandidateQueues(context.Background())
		w.srv.bgMergeQueuePump.Wait()
	}
	if rows := mwpResumed(w.mcqFixture, r); len(rows) != 0 {
		t.Fatalf("merge_queue_resumed rows = %v, want none while the window stands", rows)
	}
	if n := len(w.triggers(r)); n != 0 {
		t.Fatalf("triggers = %d, want 0", n)
	}
	mqrvRequirePhase(w, r, mergequeue.PhaseUnverified)
}

// --- W4: the boot pass ticks windows ---

// TestMergeWindow_BootPathTicksWindows (C11 clocks-survive-restart): through
// a NEW Server over the same pool, resumeMergeCandidateQueues ALONE (no
// periodic pump) evaluates both stored clocks: a window past its wait bound
// on a base with NO queue entry records one merge_window_wait_overdue row
// and still stands; an in-effect window past its open bound closes
// open_bound_expired once. A second boot pass writes nothing more.
// Counterfactual: delete the tick call from resumeMergeCandidateQueues and no
// row is written (the bases have no entry and the periodic pump never runs):
// RED.
func TestMergeWindow_BootPathTicksWindows(t *testing.T) {
	f := newMCQFixture(t)
	mergeWindowReadPR = func(context.Context, *Server, mergequeue.MergeWindow) (*forge.PullRequest, error) {
		return nil, errors.New("GET /repos/x/y/pulls: 502 bad gateway")
	}
	t.Cleanup(func() { mergeWindowReadPR = defaultMergeWindowReadPR })
	w1 := f.openWindow(mergequeue.Base{Repo: "x/y", BaseRef: "window-only"}, 710)
	w2 := f.openWindow(mergequeue.Base{Repo: "x/y", BaseRef: "release-boot"}, 711)
	f.exec(`UPDATE merge_windows SET opened_at = clock_timestamp() - interval '2 hours' WHERE id = $1`, w1.ID)
	f.exec(`UPDATE merge_windows SET opened_at = clock_timestamp() - interval '3 hours', effective_at = clock_timestamp() - interval '2 hours' WHERE id = $1`, w2.ID)

	for i := 0; i < 2; i++ {
		boot := mwpRestarted(f)
		boot.resumeMergeCandidateQueues(context.Background())
		boot.bgMergeQueuePump.Wait()
		if n := f.globalRows(CategoryMergeWindowWaitOverdue); n != 1 {
			t.Fatalf("boot pass %d: overdue rows = %d, want exactly 1", i+1, n)
		}
		if n := f.globalRows(CategoryMergeWindowClosed); n != 1 {
			t.Fatalf("boot pass %d: closed rows = %d, want exactly 1 (open_bound_expired)", i+1, n)
		}
	}
	if got, err := f.store.MergeWindowForBase(context.Background(), w1.Base()); err != nil || got == nil || got.ID != w1.ID || got.WaitPagedAt == nil {
		t.Fatalf("W1 = %+v, %v; want still standing with wait_paged_at set", got, err)
	}
	var reason string
	if err := f.pool.QueryRow(context.Background(), `SELECT COALESCE(close_reason,'') FROM merge_windows WHERE id = $1`, w2.ID).Scan(&reason); err != nil ||
		reason != mergequeue.WindowCloseOpenBoundExpired {
		t.Fatalf("W2 close reason = %q, %v; want open_bound_expired", reason, err)
	}
}

// --- X6 / W3: merge-on-pass holds at its top ---

// mwpStampInEffect stamps base's standing window in effect BY CONSTRUCTION
// (the D4 blockers are the store's tested contract; here the entry holding
// the line is passed with intent, which would block take-effect).
func mwpStampInEffect(f *mcqFixture, id uuid.UUID) {
	f.t.Helper()
	f.exec(`UPDATE merge_windows SET effective_at = clock_timestamp() WHERE id = $1 AND closed_at IS NULL`, id)
}

// mwpRequireNoMergeWrites asserts the merge-on-pass decision wrote nothing:
// no authorization or merge verdict row, no merge call, no ledger claim, no
// yield, the entry live passed at its place, no gate-wait anchor, and no
// in-flight mark.
func mwpRequireNoMergeWrites(t *testing.T, w *mqmWorld, r *mcqRun) {
	t.Helper()
	for _, cat := range []string{CategoryMergeQueueAuthorized, CategoryMergeVerdictRecorded, CategoryMergeQueueYielded, CategoryMergeQueueMerged} {
		if n := len(w.rows(r, cat)); n != 0 {
			t.Fatalf("%s rows = %d, want 0 while the window is in effect", cat, n)
		}
	}
	w.requireMerges(0)
	if len(w.ledger.claims) != 0 {
		t.Fatalf("ledger claims = %v, want none", w.ledger.claims)
	}
	e := w.active(r)
	if e.State != mergequeue.StateLive || e.Phase != mergequeue.PhasePassed || e.MergeIntentAt == nil ||
		e.YieldedAt != nil || e.GateWaitStartedAt != nil || e.ApprovalWaitStartedAt != nil {
		t.Fatalf("entry = %s/%s intent=%v yielded=%v gate_wait=%v approval_wait=%v; want live/passed, intent kept, no yield and no wait anchor",
			e.State, e.Phase, e.MergeIntentAt, e.YieldedAt, e.GateWaitStartedAt, e.ApprovalWaitStartedAt)
	}
	if w.srv.mergeInFlight.has(r.id) {
		t.Fatal("the run is marked in flight")
	}
}

// TestMergeWindowInEffect_MergeOnPassHolds: an in-effect window and a passed
// entry with merge intent, the PR open at the head and the base unmoved.
// GREEN, PENDING and RED required checks each hold merge_window_in_effect
// with no ExpiryYield and write nothing: no authorization, verdict, merging
// phase, in-flight mark, gate-wait anchor (no GateWait spent) or yield.
// Counterfactual X6: neutralise the top hold, and PENDING stamps the gate-wait
// anchor while RED yields merge_checks_red (step 4 runs before the in-lock
// re-check): RED.
func TestMergeWindowInEffect_MergeOnPassHolds(t *testing.T) {
	cases := []struct {
		name   string
		plant  func(w *mqmWorld, r *mcqRun)
		pumps  int
		checks string
	}{
		{"green", func(*mqmWorld, *mcqRun) {}, 2, ""},
		{"pending checks", func(w *mqmWorld, _ *mcqRun) {
			w.gh.set(func() { w.gh.checks["h1"] = mqmPendingCI })
		}, 2, "pending"},
		{"red checks", func(w *mqmWorld, r *mcqRun) {
			w.mqmRequireCI(r)
			w.gh.set(func() { w.gh.checks["h1"] = mqmRedCI })
		}, 1, "red"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := newMQMWorld(t)
			mwpForgePR(t, &forge.PullRequest{State: "open", HeadSHA: "w1"})
			r, req := w.ready("ip", "h1", mcvUndelegatedSpecYAML)
			win := w.openWindow(req.Entry.Base(), 720)
			mwpStampInEffect(w.mcqFixture, win.ID)
			tc.plant(w, r)

			out := w.decide(req)
			requireOutcome(t, out, mergeOnPassHeld, mergeOnPassReasonMergeWindowInEffect)
			if out.ExpiryYield != nil {
				t.Fatalf("ExpiryYield = %+v, want nil (the window hold is not transient)", *out.ExpiryYield)
			}
			for i := 0; i < tc.pumps; i++ {
				w.srv.PumpMergeCandidateQueues(context.Background())
				w.srv.bgMergeQueuePump.Wait()
			}
			mwpRequireNoMergeWrites(t, w, r)
		})
	}
}

// TestMergeWindowInEffect_InLockRecheckHolds (W3): the window is NOT in
// effect at the top hold and IS in effect at the lock (the
// mergeOnPassBeforeLock seam stamps effective_at between them). The in-lock
// re-check holds merge_window_in_effect and nothing is written. The test's
// ledger is the fake mqmLedger, so the store's step-3 claim refusal (the
// backstop) is absent from the path. Counterfactual: neutralise the in-lock
// re-check and the decision merges (a verdict row and a merge call): RED.
func TestMergeWindowInEffect_InLockRecheckHolds(t *testing.T) {
	w := newMQMWorld(t)
	r, req := w.ready("il", "h1", mcvUndelegatedSpecYAML)
	win := w.openWindow(req.Entry.Base(), 721)
	seamRan := false
	mergeOnPassBeforeLock = func(context.Context) {
		seamRan = true
		mwpStampInEffect(w.mcqFixture, win.ID)
	}
	t.Cleanup(func() { mergeOnPassBeforeLock = nil })

	out := w.decide(req)
	if !seamRan {
		t.Fatal("the before-lock seam never ran; the top hold fired, so the in-lock re-check is not isolated")
	}
	requireOutcome(t, out, mergeOnPassHeld, mergeOnPassReasonMergeWindowInEffect)
	if out.ExpiryYield != nil || out.InFlightMarked {
		t.Fatalf("outcome = %+v, want no ExpiryYield and no in-flight mark", out)
	}
	mwpRequireNoMergeWrites(t, w, r)
}

// TestMergeWindowInEffect_ReadErrorHoldsNonTransient (X6): the window-read
// fault seam fails mergeWindowInEffectFor. The decision holds
// merge_window_unreadable (fail closed) with ExpiryYield nil and writes
// nothing, PENDING checks planted so a fall-through would await the gate.
// Counterfactual: answer mergeOnPassReasonTransient for the read error and
// held() attaches an ExpiryYield: RED.
func TestMergeWindowInEffect_ReadErrorHoldsNonTransient(t *testing.T) {
	w := newMQMWorld(t)
	r, req := w.ready("re", "h1", mcvUndelegatedSpecYAML)
	w.gh.set(func() { w.gh.checks["h1"] = mqmPendingCI })
	mergeWindowInEffectReadFault = func(context.Context) error { return errors.New("injected window read fault") }
	t.Cleanup(func() { mergeWindowInEffectReadFault = nil })

	out := w.decide(req)
	requireOutcome(t, out, mergeOnPassHeld, mergeOnPassReasonMergeWindowUnreadable)
	if out.ExpiryYield != nil {
		t.Fatalf("ExpiryYield = %+v, want nil (a window read error is not an approval-uncertain hold)", *out.ExpiryYield)
	}
	mwpRequireNoMergeWrites(t, w, r)
}

// TestMergeWindow_NoWindowMergeOnPassUnchanged: with no window standing the
// top hold and the in-lock re-check are no-ops: the decision merges as
// before.
func TestMergeWindow_NoWindowMergeOnPassUnchanged(t *testing.T) {
	w := newMQMWorld(t)
	_, req := w.ready("nw", "h1", mcvUndelegatedSpecYAML)
	requireOutcome(t, w.decide(req), mergeOnPassMerged, mergeCandidateQueueReasonMergedByQueue)
	w.requireMerges(1)
}
