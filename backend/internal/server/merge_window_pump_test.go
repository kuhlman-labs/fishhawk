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
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
	"github.com/kuhlman-labs/fishhawk/backend/internal/mergequeue"
	"github.com/kuhlman-labs/fishhawk/backend/internal/orchestrator"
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
// carrying merge_window_id on r's implement stage BY CONSTRUCTION, consuming
// the stage's newest trigger (trigger_sequence names it, as the settle's row
// does): no queue hook, FailStage or restore runs, exactly the persisted state
// a crash right after the W1 verdict commits leaves.
func mwpWindowVerdict(f *mcqFixture, r *mcqRun, head string, win mergequeue.MergeWindow) {
	f.t.Helper()
	id := win.ID
	var triggerSeq int64
	if ts := f.rows(r, CategoryStageMergeCandidateVerifyTriggered); len(ts) > 0 {
		triggerSeq = ts[len(ts)-1].Sequence
	}
	raw, _ := json.Marshal(mergeCandidateVerifiedPayload{HeadSHA: head, Cause: mergeCandidateCauseBaseAdvance,
		VerifyCommand: "scripts/test verify", Result: mergeCandidateResultNotExecuted,
		Reason: mergeWindowReasonBarrier + ": operator merge window " + win.ID.String(), OutputUntrusted: true,
		TriggerSequence: triggerSeq, MergeWindowID: &id})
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
// trigger is consumed by a not_executed verdict carrying merge_window_id (the
// W1 settle committed) and the process stopped right there, so the return to
// place, FailStage C and the restore were ALL lost (the hook runs inside the
// verdict record, before them): A's implement stage is still in its pass
// state (dispatched, the post-CAS crash) with no live trigger, and its review
// stage is still re-parked pending. B is held behind A and a window stands. A
// restarted server's boot pass appends ONE merge_queue_resumed return_to_place
// (step verifying), completes the undo (the implement stage back to its
// succeeded gate, the review stage back to awaiting_approval) and returns A to
// held at its ORIGINAL place, ahead of B. Once the named PR is reported
// merged, the next pump's tick closes the window and the pump admits A (not
// B), appends a new trigger and records verifying. Counterfactuals: delete the
// merge_window_id arm in decideMergeQueueResumeVerifying and the decision
// falls to record_unverified (A live unverified): RED; take the plain return
// to place in the resume (no stage restore) and A's implement stage is still
// dispatched after the resume: RED.
func TestMergeWindowResume_CrashSplitReturnsToPlace(t *testing.T) {
	f := newMCQFixture(t)
	a, b := f.wave()
	before := f.requireState(a, mergequeue.StateLive, "")
	if before.Phase != mergequeue.PhaseVerifying {
		t.Fatalf("A phase = %q, want verifying", before.Phase)
	}
	open := mwpForgePR(t, &forge.PullRequest{State: "open", HeadSHA: "w1"})
	win := f.openWindow(f.windowBase(a), 700)
	// The slot grant's CAS committed (dispatched), then its re-check's settle
	// committed the verdict and the process stopped.
	f.setStage(a.impl.ID, run.StageStateDispatched)
	mwpWindowVerdict(f, a, before.AnchoredHeadSHA, win)
	if st := f.stageState(a.review.ID); st != run.StageStatePending {
		t.Fatalf("A review = %s, want re-parked pending (the fixture is not the crash state)", st)
	}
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
	if st := f.stageState(a.impl.ID); st != run.StageStateSucceeded {
		t.Fatalf("A implement after the resume = %s, want restored to succeeded (the undo completed)", st)
	}
	if st := f.stageState(a.review.ID); st != run.StageStateAwaitingApproval {
		t.Fatalf("A review after the resume = %s, want re-parked awaiting_approval", st)
	}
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

// TestMergeWindowAdmission_HeldEntryStageRestoredAfterClose (fix-up F2, the
// neighbouring crash point): the W1 settle's verdict AND its return to place
// committed (A held at its original place) and the process stopped before
// FailStage C ("dispatched") or before the restore ("failed by the settle",
// or "failed by another writer" with a non-window reason, fix-up H1), so the
// restart resume has no verifying entry to act on and A's implement
// stage is not at its gate. Once the window closes, the first admission
// completes the stage undo and re-admits A first: A is live verifying under a
// NEW trigger whose prior_state is the restored gate (succeeded), and B stays
// held. Counterfactual: delete begin's healMergeWindowRefusalForBegin call and
// the admission's prior-state refusal ejects A pass_not_startable: RED.
func TestMergeWindowAdmission_HeldEntryStageRestoredAfterClose(t *testing.T) {
	cases := []struct {
		name string
		seed func(f *mcqFixture, r *mcqRun, win mergequeue.MergeWindow)
	}{
		{"dispatched", func(f *mcqFixture, r *mcqRun, _ mergequeue.MergeWindow) {
			f.setStage(r.impl.ID, run.StageStateDispatched)
		}},
		{"failed by the settle", func(f *mcqFixture, r *mcqRun, win mergequeue.MergeWindow) {
			f.exec(`UPDATE stages SET state = 'failed', failure_category = 'C', failure_reason = $1 WHERE id = $2`,
				mergeWindowReasonBarrier+": operator merge window "+win.ID.String(), r.impl.ID)
		}},
		// Fix-up H1: ANOTHER writer failed the stage after the window-refusal
		// verdict (the dispatched-stale reap of a stage whose spawn the 409
		// stopped), so failure_reason carries no merge_window_barrier prefix.
		// The verdict evidence still says the refusal did not finish.
		// Counterfactual: key the heal on the reason prefix again and A is
		// ejected pass_not_startable at the first post-close admission: RED.
		{"failed by another writer", func(f *mcqFixture, r *mcqRun, _ mergequeue.MergeWindow) {
			f.exec(`UPDATE stages SET state = 'failed', failure_category = 'C', failure_reason = $1 WHERE id = $2`,
				"dispatched_stale: the stage was dispatched but no runner started; reaped", r.impl.ID)
		}},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			f := newMCQFixture(t)
			a, b := f.wave()
			before := f.requireState(a, mergequeue.StateLive, "")
			open := mwpForgePR(t, &forge.PullRequest{State: "open", HeadSHA: "w1"})
			win := f.openWindow(f.windowBase(a), int64(740+i))
			mwpWindowVerdict(f, a, before.AnchoredHeadSHA, win)
			// The W1 hook ran (it runs inside the verdict record, before
			// FailStage and the restore); then the process stopped.
			if err := f.srv.mergeCandidateQueueReturnToPrePass(ctx, a.id, mergeCandidateVerifyTrigger{}); err != nil {
				t.Fatalf("seed the W1 return to place: %v", err)
			}
			tc.seed(f, a, win)
			f.requireReturnedToPlace(a, b, win, before)
			if st := f.stageState(a.review.ID); st != run.StageStatePending {
				t.Fatalf("A review = %s, want re-parked pending (the fixture is not the crash state)", st)
			}
			triggersBefore := len(f.triggers(a))

			open.State, open.Merged, open.MergeCommitSHA = "closed", true, "m"+itoa64(int64(740+i))
			mwpForgePR(t, open)
			f.srv.PumpMergeCandidateQueues(ctx)
			f.srv.bgMergeQueuePump.Wait()
			if got, err := f.store.MergeWindowForBase(ctx, win.Base()); err != nil || got != nil {
				t.Fatalf("window after the PR merged = %+v, %v; want closed", got, err)
			}
			ea := f.requireState(a, mergequeue.StateLive, "")
			if ea.Phase != mergequeue.PhaseVerifying || !ea.EnqueuedAt.Equal(before.EnqueuedAt) {
				t.Fatalf("A after close = live/%s enqueued %v, want live/verifying at its original %v", ea.Phase, ea.EnqueuedAt, before.EnqueuedAt)
			}
			ts := f.triggers(a)
			if len(ts) != triggersBefore+1 || ts[len(ts)-1].PriorState != string(run.StageStateSucceeded) {
				t.Fatalf("A triggers after close = %+v, want one new trigger with prior_state succeeded (the restored gate)", ts)
			}
			f.requireState(b, mergequeue.StateHeld, "")
		})
	}
}

// TestHealMergeWindowRefusalForBegin_FenceIsBounded (fix-up F2): begin's heal
// takes the implement stage's admission fence only when an unfinished window
// refusal exists, and bounded. With the fence HELD by another holder it
// answers a TRANSIENT refusal and leaves the stage dispatched; once released
// the same call restores the stage to its gate (succeeded). The no-refusal
// half (the heal never touches the fence) is pinned by
// TestBeginSupersededFixupArm_OtherStageFenceIsBounded. Counterfactual: take
// the fence unbounded and the held case deadlocks past the bound: RED.
func TestHealMergeWindowRefusalForBegin_FenceIsBounded(t *testing.T) {
	ctx := context.Background()
	f := newMCQFixture(t)
	a, _ := f.wave()
	before := f.requireState(a, mergequeue.StateLive, "")
	win := f.openWindow(f.windowBase(a), 750)
	mwpWindowVerdict(f, a, before.AnchoredHeadSHA, win)
	f.setStage(a.impl.ID, run.StageStateDispatched)
	orch := &orchestrator.Orchestrator{Runs: f.repo}
	f.srv.cfg.Orchestrator = orch
	runRow, err := f.repo.GetRun(ctx, a.id)
	if err != nil {
		t.Fatalf("get run: %v", err)
	}
	impl, err := f.repo.GetStage(ctx, a.impl.ID)
	if err != nil {
		t.Fatalf("get stage: %v", err)
	}

	release := orch.LockStageAdmission(a.impl.ID)
	type answer struct {
		stage   *run.Stage
		refusal *mergeCandidateVerifyRefusal
	}
	done := make(chan answer, 1)
	go func() {
		st, refusal := f.srv.healMergeWindowRefusalForBegin(ctx, runRow, impl)
		done <- answer{st, refusal}
	}()
	select {
	case got := <-done:
		if got.refusal == nil || !got.refusal.Transient || !strings.Contains(got.refusal.Reason, "admission fence is busy") {
			release()
			t.Fatalf("held fence: stage %+v, refusal %+v; want a transient busy-fence refusal", got.stage, got.refusal)
		}
	case <-time.After(stageAdmissionTryWait + 10*time.Second):
		release()
		t.Fatal("the heal did not return within its bound while the stage's fence was held")
	}
	release()
	if st := f.stageState(a.impl.ID); st != run.StageStateDispatched {
		t.Fatalf("implement after the refused heal = %s, want dispatched (nothing changed)", st)
	}

	st, refusal := f.srv.healMergeWindowRefusalForBegin(ctx, runRow, impl)
	if refusal != nil || st == nil || st.State != run.StageStateSucceeded {
		t.Fatalf("released fence: stage %+v, refusal %+v; want the stage restored to succeeded", st, refusal)
	}
}

// TestMergeWindowResume_CompletesFromTheStepReached (fix-up F2): the resume's
// completion is idempotent from the step the settle reached and leaves a
// stage another writer moved out of the refused pass's state (running)
// alone; a FAILED stage is restored whatever its reason (fix-up H1, pinned by
// TestMergeWindowAdmission_HeldEntryStageRestoredAfterClose's "failed by
// another writer" case). "failed by the settle": FailStage C landed
// (reason merge_window_barrier) but the restore did not, so the resume only
// restores (implement succeeded, review awaiting_approval). "running": the
// stage is neither in the refused pass's state nor at its gate, so nothing is
// failed or restored (it stays running) and A still returns to its place.
// Counterfactual: make mergeWindowRefusalUnfinished answer true for every
// state and the running stage is failed and restored: RED; make it answer
// false for a failed stage and the failed case is not restored: RED.
func TestMergeWindowResume_CompletesFromTheStepReached(t *testing.T) {
	cases := []struct {
		name string
		seed func(f *mcqFixture, r *mcqRun, win mergequeue.MergeWindow)
		want run.StageState
	}{
		{"failed by the settle", func(f *mcqFixture, r *mcqRun, win mergequeue.MergeWindow) {
			f.exec(`UPDATE stages SET state = 'failed', failure_category = 'C', failure_reason = $1 WHERE id = $2`,
				mergeWindowReasonBarrier+": operator merge window "+win.ID.String(), r.impl.ID)
		}, run.StageStateSucceeded},
		{"running", func(f *mcqFixture, r *mcqRun, _ mergequeue.MergeWindow) {
			f.setStage(r.impl.ID, run.StageStateRunning)
		}, run.StageStateRunning},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newMCQFixture(t)
			a, b := f.wave()
			before := f.requireState(a, mergequeue.StateLive, "")
			mwpForgePR(t, &forge.PullRequest{State: "open", HeadSHA: "w1"})
			win := f.openWindow(f.windowBase(a), int64(730+i))
			mwpWindowVerdict(f, a, before.AnchoredHeadSHA, win)
			tc.seed(f, a, win)

			boot := mwpRestarted(f)
			boot.resumeMergeCandidateQueues(context.Background())
			boot.bgMergeQueuePump.Wait()

			f.requireReturnedToPlace(a, b, win, before)
			if st := f.stageState(a.impl.ID); st != tc.want {
				t.Fatalf("A implement after the resume = %s, want %s", st, tc.want)
			}
		})
	}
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

// TestMergeWindowInEffect_InlineMergeRunBaseOwned (fix-up G4(ii),
// in-effect-claim-refused, the inline path): with an operator merge window IN
// EFFECT on the base and no queue entry, a level inline merge_run of a
// verified run is answered base_owned (202, queued with merge intent) naming
// the window, and nothing merges: no merge verdict, no merge dispatch claim,
// no merge_base_occupancy row, no forge merge call. Counterfactuals: drop the
// MergeWindowInEffect arm from OwnershipSnapshot.Owned() and the pre-check
// passes, so the inline path records a verdict and the claim backstop answers
// 409 instead: RED; drop baseOwnedWhy's window case and the window id is
// absent from the answer: RED.
func TestMergeWindowInEffect_InlineMergeRunBaseOwned(t *testing.T) {
	w, m := newMQEWorld(t)
	a := w.verified("iw", "ha")
	win := w.openWindow(mergequeue.Base{Repo: "x/y", BaseRef: mcqBase}, 730)
	mwpStampInEffect(w.mcqFixture, win.ID)

	resp := w.mergeRun(a)
	if resp.Code != http.StatusAccepted {
		t.Fatalf("merge = %d %s, want 202 base_owned (the window owns the base)", resp.Code, resp.Body.String())
	}
	body := baseOwnBody(t, resp)
	if body["base_owned"] != true || body["queued"] != true {
		t.Fatalf("body = %v, want base_owned queued", body)
	}
	if msg, _ := body["message"].(string); !strings.Contains(msg, win.ID.String()) {
		t.Fatalf("message = %q, want it to name the in-effect window %s", msg, win.ID)
	}
	w.baseOwnRequireNothingMerged(m, a)
	if found, _ := w.baseOwnOcc(a); found {
		t.Fatal("a merge_base_occupancy row was written under an in-effect window")
	}
}
