package server

// Slice 3 of the repository all stop (ADR-151 D5, #5710): the inline merge
// refusal, the delegated may_merge outcome, the merge-on-pass hold and the
// merge-candidate pump's fresh-admission refusal. The stops are engaged
// through the shared fakeAllStopStore (repository_all_stop_test.go) with the
// real allstop.Engage / allstop.Release verbs.

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/allstop"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/mergequeue"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// allStopMergeReleaseForTest releases stop as its owner through the store's Apply
// and the real allstop.Release verb.
func allStopMergeReleaseForTest(t *testing.T, store AllStopStore, stop allstop.Stop) {
	t.Helper()
	now := time.Now().UTC()
	if _, err := store.Apply(context.Background(), allstop.ApplyParams{
		Partition: stop.Partition, Repo: stop.Repo, Actor: stop.OwnerSubject, ActorKind: audit.ActorUser, Timestamp: now,
	}, func(st allstop.State) (allstop.Event, error) {
		return allstop.Release(st, allstop.ReleaseInput{
			Repo: stop.Repo, StopID: stop.StopID, Actor: stop.OwnerSubject, ActorKind: string(audit.ActorUser),
			Partition: stop.Partition, Acknowledgment: "acknowledged: " + stop.Reason,
		})
	}); err != nil {
		t.Fatalf("release all stop %s: %v", stop.StopID, err)
	}
}

// --- POST /v0/runs/{run_id}/merge -------------------------------------------

func newAllStopInlineMerge(t *testing.T) (*Server, *fakeMerger, *auditFake, *fakeAllStopStore, uuid.UUID) {
	t.Helper()
	merger := &fakeMerger{}
	s, repo, au := newAutoDriveMergeServer(t, merger)
	fake := newFakeAllStopStore()
	s.cfg.AllStopStore = fake
	runID := uuid.New()
	rr := seedMergeRun(t, repo, runID, run.StateRunning, mergePR, nil, nil)
	repo.mu.Lock()
	rr.Repo = "x/y"
	repo.mu.Unlock()
	return s, merger, au, fake, runID
}

// TestMergeRun_RepositoryAllStopRefusesInline: an otherwise mergeable run
// (TestMergeRun_HappyPath's fixture) under a stop answers 409
// repository_all_stop naming the stop; the merger is never called and no
// merge_verdict_recorded row is appended. Without the guard the merge
// dispatches (200, one merger call, one verdict row).
func TestMergeRun_RepositoryAllStopRefusesInline(t *testing.T) {
	s, merger, au, fake, runID := newAllStopInlineMerge(t)
	stop := engageAllStopForTest(t, fake, nil, "x/y", allStopTestOwner, allStopTestReason)

	w := postMergeRun(t, s, runID, mergeRunRequest{Verdict: "lgtm"}, withMergeOperator)
	code, details := decodeAllStopError(t, w)
	if w.Code != http.StatusConflict || code != allStopCode {
		t.Fatalf("merge = %d %s, want 409 %s:\n%s", w.Code, code, allStopCode, w.Body.String())
	}
	if ids := allStopStopIDs(t, details); len(ids) != 1 || ids[0] != stop.StopID {
		t.Fatalf("stop ids = %v, want [%s]", ids, stop.StopID)
	}
	if merger.called != 0 {
		t.Fatalf("merger called %d times under a stop, want 0", merger.called)
	}
	if n := len(mergeVerdictRows(au)); n != 0 {
		t.Fatalf("merge_verdict_recorded rows = %d under a stop, want 0", n)
	}

	// After the release the same POST merges.
	allStopMergeReleaseForTest(t, fake, stop)
	if w := postMergeRun(t, s, runID, mergeRunRequest{Verdict: "lgtm"}, withMergeOperator); w.Code != http.StatusOK {
		t.Fatalf("merge after release = %d:\n%s", w.Code, w.Body.String())
	}
	if merger.called != 1 {
		t.Fatalf("merger called %d times after release, want 1", merger.called)
	}
}

// TestMergeRun_AllStopReadErrorFailsClosed: an unreadable stop record is 503
// repository_all_stop_unavailable with no merger call and no verdict row.
func TestMergeRun_AllStopReadErrorFailsClosed(t *testing.T) {
	s, merger, au, fake, runID := newAllStopInlineMerge(t)
	fake.readErr = errors.New("injected all stop read failure")

	w := postMergeRun(t, s, runID, mergeRunRequest{Verdict: "lgtm"}, withMergeOperator)
	code, _ := decodeAllStopError(t, w)
	if w.Code != http.StatusServiceUnavailable || code != allStopUnavailableCode {
		t.Fatalf("merge = %d %s, want 503 %s:\n%s", w.Code, code, allStopUnavailableCode, w.Body.String())
	}
	if merger.called != 0 || len(mergeVerdictRows(au)) != 0 {
		t.Fatalf("merger called %d, verdict rows %d on a read error; want 0 and 0", merger.called, len(mergeVerdictRows(au)))
	}
}

// TestMergeRun_AllStopRefusesQueueIntent (pgtest): with the queue wired the
// merge would record the operator's intent and enqueue (202); under a stop it
// answers 409 and no merge_queue_entered row or queue entry exists.
func TestMergeRun_AllStopRefusesQueueIntent(t *testing.T) {
	f, r, merger := mqMergeFixture(t, true)
	fake := newFakeAllStopStore()
	f.srv.cfg.AllStopStore = fake
	stop := engageAllStopForTest(t, fake, nil, "x/y", allStopTestOwner, allStopTestReason)

	w := f.mergeRun(r)
	if code, _ := decodeAllStopError(t, w); w.Code != http.StatusConflict || code != allStopCode {
		t.Fatalf("merge = %d %s, want 409 %s:\n%s", w.Code, code, allStopCode, w.Body.String())
	}
	f.srv.bgMergeQueuePump.Wait()
	if n := len(f.rows(r, CategoryMergeQueueEntered)); n != 0 {
		t.Fatalf("merge_queue_entered rows = %d under a stop, want 0", n)
	}
	if _, found, err := f.store.ActiveForRun(context.Background(), r.id); err != nil || found {
		t.Fatalf("active queue entry found=%v err=%v under a stop, want none", found, err)
	}
	if merger.called != 0 {
		t.Fatalf("merger called %d times under a stop", merger.called)
	}

	allStopMergeReleaseForTest(t, fake, stop)
	if w := f.mergeRun(r); w.Code != http.StatusAccepted {
		t.Fatalf("merge after release = %d, want 202 (enqueued):\n%s", w.Code, w.Body.String())
	}
	f.srv.bgMergeQueuePump.Wait()
	if n := len(f.rows(r, CategoryMergeQueueEntered)); n != 1 {
		t.Fatalf("merge_queue_entered rows after release = %d, want 1", n)
	}
}

// --- the delegated may_merge arm --------------------------------------------

// TestDelegatedMerge_AllStopArmsNothing: the republish fixture merges
// (TestDispatchAcceptanceGatedMerge_RepublishesBeforeMerge); under a stop the
// tail answers mergeDispatchRepositoryAllStop with no merger call and no
// pre-merge republish. A read error answers the same outcome carrying the
// read error.
func TestDelegatedMerge_AllStopArmsNothing(t *testing.T) {
	for _, tc := range []struct {
		name    string
		readErr bool
	}{{"engaged", false}, {"read error", true}} {
		t.Run(tc.name, func(t *testing.T) {
			log := &mergeOrderLog{}
			s, r, stages := newGatedMergeRepublishServer(t, log, nil)
			fake := newFakeAllStopStore()
			s.cfg.AllStopStore = fake
			if tc.readErr {
				fake.readErr = errors.New("injected all stop read failure")
			} else {
				engageAllStopForTest(t, fake, nil, r.Repo, allStopTestOwner, allStopTestReason)
			}
			merger := &orderedLogMerger{log: log}

			outcome, _, err := s.dispatchAcceptanceGatedMerge(context.Background(), r, stages, merger, "")
			if outcome != mergeDispatchRepositoryAllStop {
				t.Fatalf("outcome = %v (err %v), want mergeDispatchRepositoryAllStop", outcome, err)
			}
			if tc.readErr != (err != nil) {
				t.Fatalf("err = %v, want non-nil only on the read error", err)
			}
			if merger.called != 0 {
				t.Fatalf("merger called %d times, want 0", merger.called)
			}
			if got := log.snapshot(); len(got) != 0 {
				t.Fatalf("ordered log = %v, want empty (no republish, no merge)", got)
			}

			// The delegated arm translates the outcome to an observe-only
			// note with a nil error: never acted, never "merge dispatch
			// failed", and never the stop's prose.
			out, derr := s.delegatedMergeLocked(context.Background(), r, stages, merger, mergeCandidateGateResult{})
			want := autoDriveNoteRepositoryAllStop
			if tc.readErr {
				want = autoDriveNoteRepositoryAllStopUnavailable
			}
			if derr != nil || out.Acted || out.Note != want {
				t.Fatalf("delegated outcome = %+v err=%v, want observe-only %q", out, derr, want)
			}
			if merger.called != 0 {
				t.Fatalf("merger called %d times by the delegated arm, want 0", merger.called)
			}
		})
	}
}

// --- merge-on-pass ------------------------------------------------------------

// TestMergeOnPass_AllStopHoldsBeforeVerdict: the happy-path entry
// (TestMergeQueueMergeOnPass_HappyPathMergesPinnedAtVerifiedHead) under a
// stop holds repository_all_stop with an ExpiryYield; no verdict,
// merge_queue_authorized or merged row, no claim and no pinned merge. A read
// error holds the same way. After the release the next decision merges.
func TestMergeOnPass_AllStopHoldsBeforeVerdict(t *testing.T) {
	for _, tc := range []struct {
		name    string
		readErr bool
	}{{"engaged", false}, {"read error", true}} {
		t.Run(tc.name, func(t *testing.T) {
			w := newMQMWorld(t)
			fake := newFakeAllStopStore()
			w.srv.cfg.AllStopStore = fake
			r, req := w.ready("as", "h1", mcvUndelegatedSpecYAML)
			var stop allstop.Stop
			if tc.readErr {
				fake.readErr = errors.New("injected all stop read failure")
			} else {
				stop = engageAllStopForTest(t, fake, nil, "x/y", allStopTestOwner, allStopTestReason)
			}
			out := w.decide(req)
			requireOutcome(t, out, mergeOnPassHeld, mergeOnPassReasonRepositoryAllStop)
			if out.ExpiryYield == nil {
				t.Fatal("the all stop hold carries no ExpiryYield")
			}
			w.requireNoMergeWrites(r)
			w.requireState(r, mergequeue.StateLive, "")

			if tc.readErr {
				fake.readErr = nil
			} else {
				allStopMergeReleaseForTest(t, fake, stop)
			}
			requireOutcome(t, w.decide(req), mergeOnPassMerged, mergeCandidateQueueReasonMergedByQueue)
		})
	}
}

// TestMergeOnPass_AllStopHoldYieldsExpiredApprovalWait: a passed entry with
// intent whose OPEN approval wait has expired still yields the line under a
// stop (ADR-112 R3): the hold's ExpiryYield is applied by the expired-wait
// enforcement. Without the ExpiryYield the entry stays live, holding the line.
func TestMergeOnPass_AllStopHoldYieldsExpiredApprovalWait(t *testing.T) {
	w := newMQMWorld(t)
	fake := newFakeAllStopStore()
	w.srv.cfg.AllStopStore = fake
	r, req := w.ready("ew", "h1", mcvUndelegatedSpecYAML)
	req = w.mqmExpiredWait(r, req)
	engageAllStopForTest(t, fake, nil, "x/y", allStopTestOwner, allStopTestReason)

	out := w.decide(req)
	requireOutcome(t, out, mergeOnPassHeld, mergeOnPassReasonRepositoryAllStop)
	enforced := w.srv.mergeOnPassEnforceExpiredWait(context.Background(), req, out)
	if enforced.Kind != mergeOnPassExpiredYielded {
		t.Fatalf("enforced = %s/%s, want %s (an expired wait yields under a stop)", enforced.Kind, enforced.Reason, mergeOnPassExpiredYielded)
	}
	if n := len(w.rows(r, CategoryMergeQueueYielded)); n != 1 || !w.active(r).Yielded() {
		t.Fatalf("merge_queue_yielded rows = %d, yielded = %v; want 1 and true", n, w.active(r).Yielded())
	}
	w.requireNoMergeWrites(r)
}

// --- the merge-candidate pump -------------------------------------------------

// allStopTestBase is the MCQ fixture's base (its runs are untenanted, on
// x/y, against mcqBase).
var allStopTestBase = mergequeue.Base{Repo: "x/y", BaseRef: mcqBase}

func allStopQueueFixture(t *testing.T) (*mcqFixture, *fakeAllStopStore) {
	t.Helper()
	f := newMCQFixture(t)
	fake := newFakeAllStopStore()
	f.srv.cfg.AllStopStore = fake
	return f, fake
}

// TestMergeQueuePump_AllStopRefusesFreshAdmission: one held entry and an
// empty live slot. Under a stop the pump admits nothing (no admitted row);
// after the release the next pump admits it once.
func TestMergeQueuePump_AllStopRefusesFreshAdmission(t *testing.T) {
	f, fake := allStopQueueFixture(t)
	a := f.seed("a", "a0", []byte(mqeSpecYAML))
	f.gh.set(func() { f.gh.reviews[a.pr] = mqeApprovedBy("alice") })
	f.enqueueDirect(a, "a0")
	stop := engageAllStopForTest(t, fake, nil, "x/y", allStopTestOwner, allStopTestReason)
	base := allStopTestBase

	f.srv.pumpMergeCandidateQueue(context.Background(), base)
	f.requireState(a, mergequeue.StateHeld, "")
	if n := len(f.rows(a, CategoryMergeCandidateQueueAdmitted)); n != 0 {
		t.Fatalf("admitted rows under a stop = %d, want 0", n)
	}

	// TestMergeQueuePump_AdmitsAfterRelease.
	allStopMergeReleaseForTest(t, fake, stop)
	f.srv.pumpMergeCandidateQueue(context.Background(), base)
	f.requireState(a, mergequeue.StateLive, "")
	if n := len(f.rows(a, CategoryMergeCandidateQueueAdmitted)); n != 1 {
		t.Fatalf("admitted rows after release = %d, want 1", n)
	}
}

// TestMergeQueuePump_AllStopBootEmptyLiveSlotAdmitsNothing: the boot pump's
// first admission (mergeQueueBootAdmit / AdmitNextReclaiming) is refused too.
func TestMergeQueuePump_AllStopBootEmptyLiveSlotAdmitsNothing(t *testing.T) {
	f, fake := allStopQueueFixture(t)
	a := f.seed("a", "a0", []byte(mqeSpecYAML))
	f.gh.set(func() { f.gh.reviews[a.pr] = mqeApprovedBy("alice") })
	f.enqueueDirect(a, "a0")
	engageAllStopForTest(t, fake, nil, "x/y", allStopTestOwner, allStopTestReason)
	f.srv.mergeQueueBootAt = time.Now()

	f.srv.pumpMergeCandidateQueueWith(context.Background(), allStopTestBase, true)
	f.requireState(a, mergequeue.StateHeld, "")
	if n := len(f.rows(a, CategoryMergeCandidateQueueAdmitted)); n != 0 {
		t.Fatalf("admitted rows under a stop on the boot pump = %d, want 0", n)
	}
}

// TestMergeQueuePump_AllStopDropsTerminalLiveEntry: the live entry is still
// driven under a stop (its run went terminal, so it drops run_terminal), and
// the held entry behind it is NOT admitted. A read error behaves the same
// (TestMergeQueuePump_AllStopReadErrorDrivesLiveOnly).
func TestMergeQueuePump_AllStopDropsTerminalLiveEntry(t *testing.T) {
	for _, tc := range []struct {
		name    string
		readErr bool
	}{{"engaged", false}, {"read error", true}} {
		t.Run(tc.name, func(t *testing.T) {
			f, fake := allStopQueueFixture(t)
			a, b := f.wave()
			f.exec(`UPDATE runs SET state = 'failed' WHERE id = $1`, a.id)
			if tc.readErr {
				fake.readErr = errors.New("injected all stop read failure")
			} else {
				engageAllStopForTest(t, fake, nil, "x/y", allStopTestOwner, allStopTestReason)
			}

			f.srv.pumpMergeCandidateQueue(context.Background(), allStopTestBase)
			f.requireState(a, mergequeue.StateDropped, mergeCandidateQueueReasonRunTerminal)
			f.requireState(b, mergequeue.StateHeld, "")
			if n := len(f.rows(b, CategoryMergeCandidateQueueAdmitted)); n != 0 {
				t.Fatalf("B admitted rows = %d, want 0", n)
			}
		})
	}
}

// allStopSettleHookQueue engages a stop right after the FIRST Settle the
// pump makes returns: after a live entry settles and before the pump's next
// admission.
type allStopSettleHookQueue struct {
	mergequeue.Store
	once   sync.Once
	engage func()
}

func (q *allStopSettleHookQueue) Settle(ctx context.Context, entryID uuid.UUID, state mergequeue.State, reason string) (mergequeue.SettleResult, error) {
	res, err := q.Store.Settle(ctx, entryID, state, reason)
	q.once.Do(q.engage)
	return res, err
}

// TestMergeCandidateQueuePump_StopEngagedMidPumpRefusesNextAdmission (V1):
// no stop when the pump starts; the live entry A (its run terminal) settles
// dropped, a stop is engaged right after that settle, and the pump's next
// admission must read it and leave B held. A pump that read the stop once
// per call admits B.
func TestMergeCandidateQueuePump_StopEngagedMidPumpRefusesNextAdmission(t *testing.T) {
	f, fake := allStopQueueFixture(t)
	a, b := f.wave()
	f.exec(`UPDATE runs SET state = 'failed' WHERE id = $1`, a.id)
	engaged := false
	f.srv.cfg.MergeQueue = &allStopSettleHookQueue{Store: f.store, engage: func() {
		engageAllStopForTest(t, fake, nil, "x/y", allStopTestOwner, allStopTestReason)
		engaged = true
	}}

	f.srv.pumpMergeCandidateQueue(context.Background(), allStopTestBase)
	if !engaged {
		t.Fatal("the settle hook never ran: the live entry did not settle")
	}
	f.requireState(a, mergequeue.StateDropped, mergeCandidateQueueReasonRunTerminal)
	f.requireState(b, mergequeue.StateHeld, "")
	if n := len(f.rows(b, CategoryMergeCandidateQueueAdmitted)); n != 0 {
		t.Fatalf("B admitted rows = %d after a mid-pump engage, want 0", n)
	}
}

// TestMergeQueuePump_AllStopDrivesLivePassedEntry: a live passed entry with
// intent is still driven under a stop. Its PR merged out of band, so
// merge-on-pass settles it merged (pr_merged): a drain, not a merge. A pump
// that returned before the live branch leaves it live.
func TestMergeQueuePump_AllStopDrivesLivePassedEntry(t *testing.T) {
	w := newMQMWorld(t)
	fake := newFakeAllStopStore()
	w.srv.cfg.AllStopStore = fake
	r, _ := w.ready("lp", "h1", mcvUndelegatedSpecYAML)
	engageAllStopForTest(t, fake, nil, "x/y", allStopTestOwner, allStopTestReason)
	w.gh.set(func() { w.gh.prs[r.pr].merged, w.gh.prs[r.pr].state = true, "closed" })
	w.ledger.permissive = true

	w.srv.pumpMergeCandidateQueue(context.Background(), allStopTestBase)
	w.requireState(r, mergequeue.StateMerged, mergeCandidateQueueReasonPRMerged)
	w.requireMerges(0)
}

// TestMergeQueuePump_AllStopHoldsGateRecheck: a live admitted entry the R7
// gate held keeps its hold mark under a stop (the re-check would rebase and
// begin a new verify pass), so the mark is still there after the pump.
func TestMergeQueuePump_AllStopHoldsGateRecheck(t *testing.T) {
	f, fake := allStopQueueFixture(t)
	a, _ := f.wave()
	f.exec(`UPDATE merge_candidate_queue_entries SET phase = 'admitted' WHERE id = $1`, f.entry(a).ID)
	e := f.entry(a)
	f.srv.mergeQueueGateHolds.hold(e)
	engageAllStopForTest(t, fake, nil, "x/y", allStopTestOwner, allStopTestReason)

	f.srv.pumpMergeCandidateQueue(context.Background(), allStopTestBase)
	if !f.srv.mergeQueueGateHolds.take(e) {
		t.Fatal("the R7 gate-hold mark was taken under a stop: the re-check ran")
	}
	f.requireState(a, mergequeue.StateLive, "")
}

// TestMergeQueuePump_AllStopResumesLiveMergingEntry (88eb981e): a crash-left
// live entry in phase merging, whose PR the forge reports merged, is still
// driven under a stop: the merging/settling arm of the pump, reached through
// mergeQueueLiveEntryOnly, settles it merged with ZERO merge calls (a drain),
// and the held entry behind it is NOT admitted. A pump that returned before
// the live branch under a stop leaves the entry merging.
func TestMergeQueuePump_AllStopResumesLiveMergingEntry(t *testing.T) {
	w := newMQMWorld(t)
	a := w.seed("a", "h1", []byte(mcvUndelegatedSpecYAML))
	w.mqeRebased(a, "pre-h1", "h1", "h1", false)
	w.mqePassed(a, "h1")
	b := w.mqrCrashLeft(a, mqrAged)
	before := w.mqrCount("h1")
	w.mqrPR(a, true, "closed")
	fake := newFakeAllStopStore()
	w.srv.cfg.AllStopStore = fake
	engageAllStopForTest(t, fake, nil, "x/y", allStopTestOwner, allStopTestReason)

	w.srv.pumpMergeCandidateQueue(context.Background(), allStopTestBase)
	if got := w.mqrCount("h1"); got != before {
		t.Fatalf("merges at h1 = %d under a stop, want %d (no merge call)", got, before)
	}
	w.requireState(a, mergequeue.StateMerged, mergeCandidateQueueReasonMergedByQueue)
	w.requireState(b, mergequeue.StateHeld, "")
	if n := len(w.rows(b, CategoryMergeCandidateQueueAdmitted)); n != 0 {
		t.Fatalf("B admitted rows = %d under a stop, want 0", n)
	}
}

// TestMergeQueuePump_AllStopDrivesLiveVerifyingEntry (88eb981e): a live
// entry in phase verifying whose passed verdict's queue hook was lost is
// still driven under a stop: the verifying/unverified arm, reached through
// mergeQueueLiveEntryOnly, applies the verdict (phase passed, one
// apply_verdict resume row), and the merge-on-pass that follows holds on the
// stop with ZERO merges. A pump that returned before the live branch under a
// stop leaves the entry verifying.
func TestMergeQueuePump_AllStopDrivesLiveVerifyingEntry(t *testing.T) {
	w := newMQMWorld(t)
	r, _ := mqrvSeed(w, "a", "a1", mergequeue.PhaseVerifying, true)
	mqrvVerdict(w, r, "a1", mergeCandidateResultPassed, "")
	fake := newFakeAllStopStore()
	w.srv.cfg.AllStopStore = fake
	engageAllStopForTest(t, fake, nil, "x/y", allStopTestOwner, allStopTestReason)

	w.srv.pumpMergeCandidateQueue(context.Background(), allStopTestBase)
	mqrvRequirePhase(w, r, mergequeue.PhasePassed)
	mqrvRequireActions(w, r, mergeQueueResumeActionApplyVerdict)
	w.requireMerges(0)
}
