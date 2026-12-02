package server

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/allstop"
	"github.com/kuhlman-labs/fishhawk/backend/internal/artifact"
	"github.com/kuhlman-labs/fishhawk/backend/internal/planreview"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// repository_all_stop_review_test.go pins the repository all stop's review
// surface (ADR-151 D5, #5710, slice 4). The operator re-run
// (POST /v0/runs/{run_id}/reviews/rerun) is refused 409 repository_all_stop
// right after the run is read — before the pending claim, every round read
// and all three arms — and 503 repository_all_stop_unavailable when the stop
// read fails. Every round that completes an admitted stage DRAINS under a
// stop (the operator's reading of D5): the drain pins below assert the
// reviewers run and the *_review_started row is written with a stop engaged,
// so a guard wrongly added to one of those paths turns them RED.

// allStopEngagedOn wires a fresh fake store into s with one stop engaged on
// repo in partition, and returns the store and the stop.
func allStopEngagedOn(t *testing.T, s *Server, partition *uuid.UUID, repo string) (*fakeAllStopStore, allstop.Stop) {
	t.Helper()
	store := newFakeAllStopStore()
	stop := engageAllStopForTest(t, store, partition, repo, allStopTestOwner, allStopTestReason)
	s.cfg.AllStopStore = store
	return store, stop
}

// assertAllStopRefusal asserts a 409 repository_all_stop whose details name
// stop by id and carry release_by and next_step fishhawk_all_stop.
func assertAllStopRefusal(t *testing.T, code int, gotCode string, details map[string]any, stop allstop.Stop) {
	t.Helper()
	if code != http.StatusConflict || gotCode != allStopCode {
		t.Fatalf("status %d code %q, want 409 %s", code, gotCode, allStopCode)
	}
	if ids := allStopStopIDs(t, details); len(ids) != 1 || ids[0] != stop.StopID {
		t.Errorf("details.stops ids = %v, want [%s]", ids, stop.StopID)
	}
	if details["next_step"] != allStopNextStep {
		t.Errorf("details.next_step = %v, want %s", details["next_step"], allStopNextStep)
	}
	if _, ok := details["release_by"].(map[string]any); !ok {
		t.Errorf("details.release_by = %v, want an object", details["release_by"])
	}
}

// allStopReviewerCalls is the number of reviewer invocations recorded so far.
func allStopReviewerCalls(r *fakePlanReviewer) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.calls)
}

// newEligibleRerunFixture is TestRerunReview_ClearsCoverageHold's fixture: a
// decomposed parent whose consolidated round failed, so the re-run arm is
// ELIGIBLE and the all-stop guard is the only refusal in the path. It returns
// the fixture, the failed round's sequence and the compare-path recorder.
func newEligibleRerunFixture(t *testing.T) (*redispatchFixture, int64, func() []string) {
	t.Helper()
	gh, paths := recordingCompareClient(t, cannedCompareOneFile)
	f := newRedispatchFixture(t, redispatchFixtureOpts{github: gh})
	for i := range 2 {
		c := f.rr.seedRun()
		parent, idx := f.runRow.ID, i
		c.DecomposedFrom, c.SliceIndex, c.State = &parent, &idx, run.StateSucceeded
	}
	return f, seedFailedConsolidatedRound(t, f), paths
}

// TestRerunReview_AllStopRefusedBeforeAnyRow: an otherwise re-runnable
// implement round with a stop engaged on the run's repository is refused 409
// repository_all_stop, and COMMITTED state shows nothing happened: no
// review_round_rerun_requested row, no new implement_review_started, no
// compare and no reviewer invocation. The same fixture with the stop gone is
// re-run (200), which proves the guard is the only refusal in the path.
//
// COUNTERFACTUAL: delete the guard in handleRerunReview → the re-run appends
// its row and dispatches the round → 200 → RED.
func TestRerunReview_AllStopRefusedBeforeAnyRow(t *testing.T) {
	f, seq, paths := newEligibleRerunFixture(t)
	_, stop := allStopEngagedOn(t, f.s, nil, f.runRow.Repo)

	rec := postRerun(t, f.s, f.runRow.ID.String(), rerunOperator())
	f.s.waitBackgroundReviews()
	code, details := rerunErr(t, rec)
	assertAllStopRefusal(t, rec.Code, code, details, stop)
	assertNothingRerun(t, f, seq)
	if p := paths(); len(p) != 0 {
		t.Errorf("compare paths = %v, want none (a refused re-run rebuilds nothing)", p)
	}
	if n := allStopReviewerCalls(f.reviewer); n != 0 {
		t.Errorf("reviewer invocations = %d, want 0", n)
	}
	if rerunPendingForTest(f.runRow.ID) {
		t.Error("a refused re-run left the run's pending claim held")
	}

	// Positive control: with no stop the same fixture re-runs.
	f.s.cfg.AllStopStore = newFakeAllStopStore()
	rec = postRerun(t, f.s, f.runRow.ID.String(), rerunOperator())
	f.s.waitBackgroundReviews()
	if rec.Code != http.StatusOK {
		t.Fatalf("control without a stop: status = %d, want 200:\n%s", rec.Code, rec.Body.String())
	}
}

// TestRerunReview_AllStopRefusesFirstConsolidatedRound: a decomposed parent
// with NO implement round — the first-consolidated-round arm, which writes
// its own row and runs runConsolidatedReviewRound — is refused before that
// arm. Committed state: no request row, no round, no compare.
//
// COUNTERFACTUAL: move the guard below the arms (or delete it) →
// rerunFirstConsolidatedRound appends first_round and starts the round → RED.
func TestRerunReview_AllStopRefusesFirstConsolidatedRound(t *testing.T) {
	gh, paths := recordingCompareClient(t, cannedCompareOneFile)
	f := newRedispatchFixture(t, redispatchFixtureOpts{github: gh})
	seedFirstRoundParent(t, f)
	_, stop := allStopEngagedOn(t, f.s, nil, f.runRow.Repo)

	rec := postRerun(t, f.s, f.runRow.ID.String(), rerunOperator())
	f.s.waitBackgroundReviews()
	code, details := rerunErr(t, rec)
	assertAllStopRefusal(t, rec.Code, code, details, stop)
	if rows, _ := firstRoundRows(t, f); len(rows) != 0 {
		t.Errorf("%s rows = %d, want 0", categoryReviewRoundRerunRequested, len(rows))
	}
	if n := countAfter(t, f.au, f.runRow.ID, "implement_review_started", 0); n != 0 {
		t.Errorf("implement rounds = %d, want 0", n)
	}
	if p := paths(); len(p) != 0 {
		t.Errorf("compare paths = %v, want none", p)
	}

	f.s.cfg.AllStopStore = newFakeAllStopStore()
	rec = postRerun(t, f.s, f.runRow.ID.String(), rerunOperator())
	f.s.waitBackgroundReviews()
	if rec.Code != http.StatusOK {
		t.Fatalf("control without a stop: status = %d, want 200:\n%s", rec.Code, rec.Body.String())
	}
}

// TestRerunReview_AllStopReadErrorFailsClosed: a failed stop read answers 503
// repository_all_stop_unavailable and nothing is re-run.
//
// COUNTERFACTUAL: make the read-error arm fall through → the eligible round
// re-runs → 200 → RED.
func TestRerunReview_AllStopReadErrorFailsClosed(t *testing.T) {
	f, seq, paths := newEligibleRerunFixture(t)
	store := newFakeAllStopStore()
	store.readErr = errors.New("audit read failed")
	f.s.cfg.AllStopStore = store

	rec := postRerun(t, f.s, f.runRow.ID.String(), rerunOperator())
	f.s.waitBackgroundReviews()
	code, details := rerunErr(t, rec)
	if rec.Code != http.StatusServiceUnavailable || code != allStopUnavailableCode {
		t.Fatalf("status %d code %q, want 503 %s:\n%s", rec.Code, code, allStopUnavailableCode, rec.Body.String())
	}
	if details["repo"] != f.runRow.Repo {
		t.Errorf("details.repo = %v, want %s", details["repo"], f.runRow.Repo)
	}
	assertNothingRerun(t, f, seq)
	if p := paths(); len(p) != 0 {
		t.Errorf("compare paths = %v, want none", p)
	}
}

// TestRerunReview_AllStopKeyedOnRunAccount: the guard reads the stop through
// the RUN's admission scope (allstop.Binds). A run in account A is not bound
// by a stop in account B, so its re-run proceeds; an untenanted run is bound
// by A's stop.
//
// COUNTERFACTUAL: key the guard on "" instead of runRow.AccountID → the
// account-A run reads the untenanted scope, which sees B's stop → 409 → RED.
func TestRerunReview_AllStopKeyedOnRunAccount(t *testing.T) {
	t.Run("foreign account stop does not bind", func(t *testing.T) {
		f, _, _ := newEligibleRerunFixture(t)
		f.runRow.AccountID = allStopAccountA.String()
		allStopEngagedOn(t, f.s, uuidPtr(allStopAccountB), f.runRow.Repo)
		rec := postRerun(t, f.s, f.runRow.ID.String(), rerunOperator())
		f.s.waitBackgroundReviews()
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (B's stop does not bind an A run):\n%s", rec.Code, rec.Body.String())
		}
	})
	t.Run("untenanted run bound by an account stop", func(t *testing.T) {
		f, seq, _ := newEligibleRerunFixture(t)
		_, stop := allStopEngagedOn(t, f.s, uuidPtr(allStopAccountA), f.runRow.Repo)
		rec := postRerun(t, f.s, f.runRow.ID.String(), rerunOperator())
		f.s.waitBackgroundReviews()
		code, details := rerunErr(t, rec)
		assertAllStopRefusal(t, rec.Code, code, details, stop)
		assertNothingRerun(t, f, seq)
	})
}

// --- Drain pins: rounds that complete an admitted stage run under a stop ---

// TestPlanUploadReview_RunsUnderAllStop: a plan upload with a stop engaged on
// the run's repository still records plan_review_started and invokes every
// configured reviewer.
//
// COUNTERFACTUAL: add an all-stop guard ahead of the plan-upload review
// dispatch → no plan_review_started and no invocation → RED.
func TestPlanUploadReview_RunsUnderAllStop(t *testing.T) {
	rr := newOrchestratorRepo()
	art := newFakeArtifactRepo()
	au := newAuditFake()
	au.stampSequence = true
	sf := newSigningFake()
	runRow := rr.seedRun()
	runRow.WorkflowID = "feature_change"
	runRow.WorkflowSpec = specRedispatchAdvisory
	runRow.Repo = "kuhlman-labs/example"
	planStage := rr.seedStage(runRow.ID, 0, run.StageStateRunning)
	planStage.RequiresApproval = true
	reviewer := &fakePlanReviewer{verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove}, model: "claude-opus-4-8"}
	s := New(Config{Addr: "127.0.0.1:0", SigningRepo: sf, AuditRepo: au, RunRepo: rr, ArtifactRepo: art, PlanReviewers: singleReviewerSet{reviewer}})
	store, _ := allStopEngagedOn(t, s, nil, runRow.Repo)
	t.Cleanup(s.waitBackgroundReviews)

	priv, _ := sf.issue(t, runRow.ID)
	if w := shipPlanRequest(t, s, runRow.ID, planStage.ID, priv, validPlanBytes(t), ""); w.Code != http.StatusCreated {
		t.Fatalf("plan upload status = %d, want 201 under a stop:\n%s", w.Code, w.Body.String())
	}
	s.waitBackgroundReviews()
	if n := len(redispatchEntries(t, au, runRow.ID, "plan_review_started")); n != 1 {
		t.Fatalf("plan_review_started = %d, want 1 (plan review drains under a stop)", n)
	}
	if n := allStopReviewerCalls(reviewer); n != 2 {
		t.Errorf("reviewer invocations = %d, want 2 (both configured agents)", n)
	}
	assertStopStillEngaged(t, store, runRow.Repo)
}

// TestTraceUploadReview_RunsUnderAllStop: an implement trace upload with a
// stop engaged still records implement_review_started and invokes the
// reviewer.
//
// COUNTERFACTUAL: add an all-stop guard ahead of the trace-upload implement
// review dispatch → no implement_review_started → RED.
func TestTraceUploadReview_RunsUnderAllStop(t *testing.T) {
	rr, au, sf, ts, runRow, implStage := newAllStopTraceRun(t)
	reviewer := &fakePlanReviewer{verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove}, model: "claude-opus-4-8"}
	s := New(Config{Addr: "127.0.0.1:0", SigningRepo: sf, TraceStore: ts, AuditRepo: au, RunRepo: rr, ArtifactRepo: newAllStopPlanArtifacts(t, rr, runRow), PlanReviewers: singleReviewerSet{reviewer}})
	store, _ := allStopEngagedOn(t, s, nil, runRow.Repo)
	t.Cleanup(s.waitBackgroundReviews)

	priv, _ := sf.issue(t, runRow.ID)
	bundle := implementPushGatedBundleWithHeadSHA(t, 2, "allstop-trace-head")
	for _, variant := range []string{"raw", "redacted"} {
		if w := shipRequest(t, s, runRow.ID, implStage.ID, variant, priv, bundle, ""); w.Code != http.StatusAccepted {
			t.Fatalf("%s upload status = %d, want 202 under a stop:\n%s", variant, w.Code, w.Body.String())
		}
	}
	s.waitBackgroundReviews()
	if n := len(redispatchEntries(t, au, runRow.ID, "implement_review_started")); n != 1 {
		t.Fatalf("implement_review_started = %d, want 1 (trace review drains under a stop)", n)
	}
	if n := allStopReviewerCalls(reviewer); n != 1 {
		t.Errorf("reviewer invocations = %d, want 1", n)
	}
	assertStopStillEngaged(t, store, runRow.Repo)
}

// TestBootRedispatch_RunsUnderAllStop: a round orphaned by a restart is
// re-dispatched by the boot sweep with a stop engaged (engaged after the
// orphaned round was recorded, so the fixture isolates the boot path), and
// completes.
//
// COUNTERFACTUAL: add an all-stop guard to the boot re-dispatch → the orphaned
// round is closed failed instead of re-dispatched → RED.
func TestBootRedispatch_RunsUnderAllStop(t *testing.T) {
	rr, au, sf, ts, runRow, implStage := newAllStopTraceRun(t)
	art := newAllStopPlanArtifacts(t, rr, runRow)
	blocked := newBlockingReviewer()
	a := New(Config{Addr: "127.0.0.1:0", SigningRepo: sf, TraceStore: ts, AuditRepo: au, RunRepo: rr, ArtifactRepo: art, PlanReviewers: singleReviewerSet{blocked}})
	t.Cleanup(func() { blocked.unblock(); a.waitBackgroundReviews() })

	priv, _ := sf.issue(t, runRow.ID)
	const head = "allstop-boot-head"
	bundle := implementPushGatedBundleWithHeadSHA(t, 2, head)
	for _, variant := range []string{"raw", "redacted"} {
		if w := shipRequest(t, a, runRow.ID, implStage.ID, variant, priv, bundle, ""); w.Code != http.StatusAccepted {
			t.Fatalf("server A %s upload status = %d, want 202:\n%s", variant, w.Code, w.Body.String())
		}
	}
	orphaned := redispatchEntries(t, au, runRow.ID, "implement_review_started")
	if len(orphaned) != 1 {
		t.Fatalf("server A implement_review_started = %d, want 1", len(orphaned))
	}
	// The stop is engaged AFTER the orphaned round exists, so only the boot
	// re-dispatch runs under it (a guard on the upload path cannot mask it).
	store := newFakeAllStopStore()
	engageAllStopForTest(t, store, nil, runRow.Repo, allStopTestOwner, allStopTestReason)

	completing := &fakePlanReviewer{verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove}, model: "claude-opus-4-8"}
	b := New(Config{Addr: "127.0.0.1:0", TraceStore: ts, AuditRepo: au, RunRepo: rr, ArtifactRepo: art, PlanReviewers: singleReviewerSet{completing}, ProcessStart: time.Now().Add(time.Millisecond), AllStopStore: store})
	bootSweep(t, b)

	got := assertRedispatchedRound(t, au, runRow.ID, orphanedReviewStages[1], orphaned[0].Sequence, 1)
	if got.HeadSHA != head {
		t.Errorf("re-dispatched round head = %q, want %q", got.HeadSHA, head)
	}
	if n := allStopReviewerCalls(completing); n != 1 {
		t.Errorf("server B reviewer invocations = %d, want 1", n)
	}
	assertStopStillEngaged(t, store, runRow.Repo)
}

// TestSupplementalPass_AdvisoryRunsUnderAllStop: the advisory supplemental
// re-invoke pass (the ordinary-edge caller in handleShipPullRequest) runs
// under a stop: the PR upload is 201, the reviewer is invoked and the
// supplemental verdict recorded (an advisory pass writes no
// supplemental_review_started row).
//
// COUNTERFACTUAL: add an all-stop guard ahead of
// dispatchSupplementalReinvokeReview → no invocation, no verdict → RED.
func TestSupplementalPass_AdvisoryRunsUnderAllStop(t *testing.T) {
	assertSupplementalPassUnderAllStop(t, specImplementAdvisoryReviewers, "allstop-advisory", 0)
}

// TestSupplementalPass_RequiredRunsUnderAllStop: the REQUIRED (gating,
// claimed) supplemental pass — the settleClaimedUpload caller — runs under a
// stop: it records supplemental_review_started and its verdict and advances
// the stage.
//
// COUNTERFACTUAL: add an all-stop guard ahead of the claimed pass → no
// verdict, the stage does not advance → RED.
func TestSupplementalPass_RequiredRunsUnderAllStop(t *testing.T) {
	assertSupplementalPassUnderAllStop(t, specImplementGatingReviewers, "allstop-required", 1)
}

// assertSupplementalPassUnderAllStop drives one supplemental pass under a
// stop. wantStarted is the supplemental_review_started rows the pass writes:
// a required (gating) pass records its durable start, an advisory pass
// records none and is observed by its invocation and verdict alone.
func assertSupplementalPassUnderAllStop(t *testing.T, spec []byte, tag string, wantStarted int) {
	t.Helper()
	reviewer := &fakePlanReviewer{verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove}, model: "gpt-5.5"}
	s, sf, au, rr, runRow, implStage := newSupplementalReviewPRServer(t, reviewer, spec)
	store, _ := allStopEngagedOn(t, s, nil, runRow.Repo)
	t.Cleanup(s.waitBackgroundReviews)
	priv, _ := sf.issue(t, runRow.ID)

	head := (tag + "0123456789abcdef0123456789abcdef0123456789")[:40]
	body := runnerShapedSupplementalPRBody(t, head, "backend/internal/foo/foo.go", "unchanged after rebase")
	if w := shipPRRequest(t, s, runRow.ID, implStage.ID, priv, body, ""); w.Code != http.StatusCreated {
		t.Fatalf("PR upload status = %d, want 201 under a stop:\n%s", w.Code, w.Body.String())
	}
	s.waitBackgroundReviews()
	if n := allStopReviewerCalls(reviewer); n != 1 {
		t.Fatalf("reviewer invocations = %d, want 1 (the supplemental pass drains under a stop)", n)
	}
	if n := len(redispatchEntries(t, au, runRow.ID, CategorySupplementalReviewStarted)); n != wantStarted {
		t.Errorf("%s = %d, want %d", CategorySupplementalReviewStarted, n, wantStarted)
	}
	sup := findSupplementalImplementReviewed(t, au, implStage.ID)
	if sup == nil || sup.HeadSHA != head {
		t.Fatalf("supplemental implement_reviewed = %+v, want one at %s", sup, head)
	}
	got, err := rr.GetStage(t.Context(), implStage.ID)
	if err != nil {
		t.Fatalf("GetStage: %v", err)
	}
	if got.State != run.StageStateAwaitingApproval {
		t.Errorf("stage state = %q, want awaiting_approval (the stage completes under a stop)", got.State)
	}
	assertStopStillEngaged(t, store, runRow.Repo)
}

// newAllStopTraceRun seeds the implement trace-upload run the daemon-restart
// test uses: a succeeded plan stage and a dispatched implement stage on
// kuhlman-labs/example.
func newAllStopTraceRun(t *testing.T) (*orchestratorRepo, *auditFake, *signingFake, *redispatchTraceStore, *run.Run, *run.Stage) {
	t.Helper()
	rr := newOrchestratorRepo()
	au := newAuditFake()
	au.stampSequence = true
	runRow := rr.seedRun()
	runRow.WorkflowID = "feature_change"
	runRow.WorkflowSpec = specRedispatchAdvisory
	runRow.Repo = "kuhlman-labs/example"
	implStage := rr.seedStage(runRow.ID, 1, run.StageStateDispatched)
	implStage.Type = run.StageTypeImplement
	implStage.RequiresApproval = true
	return rr, au, newSigningFake(), newRedispatchTraceStore(), runRow, implStage
}

// newAllStopPlanArtifacts seeds the succeeded plan stage and its approved
// plan artifact the implement review prompt reads.
func newAllStopPlanArtifacts(t *testing.T, rr *orchestratorRepo, runRow *run.Run) *fakeArtifactRepo {
	t.Helper()
	art := newFakeArtifactRepo()
	planStage := rr.seedStage(runRow.ID, 0, run.StageStateSucceeded)
	sv := "standard_v1"
	if _, err := art.Create(context.Background(), artifact.CreateParams{
		StageID: planStage.ID, Kind: artifact.KindPlan, SchemaVersion: &sv, Content: validPlanBytes(t), ContentHash: "approved-plan",
	}); err != nil {
		t.Fatalf("seed approved plan: %v", err)
	}
	return art
}

// assertStopStillEngaged: a drain path neither consults nor clears the stop.
func assertStopStillEngaged(t *testing.T, store *fakeAllStopStore, repo string) {
	t.Helper()
	st, err := store.ReadAdmission(context.Background(), allstop.AdmissionScope{Repo: repo})
	if err != nil || len(st.Engaged) != 1 {
		t.Errorf("stops binding %s after the drain = %d (err %v), want the one engaged", repo, len(st.Engaged), err)
	}
}
