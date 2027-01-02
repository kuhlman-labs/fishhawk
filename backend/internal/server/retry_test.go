package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/concern"
	"github.com/kuhlman-labs/fishhawk/backend/internal/drive"
	"github.com/kuhlman-labs/fishhawk/backend/internal/orchestrator"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// retryServer wires the same fakes as the approvals tests but
// without the RoleResolver / GitHub-spec dependencies — retry
// doesn't gate on approver role.
func retryServer(t *testing.T) (*Server, *approvalRunRepo, *approvalAuditFake) {
	t.Helper()
	repo := newApprovalRunRepo()
	au := newApprovalAuditFake()
	s := New(Config{
		Addr:         "127.0.0.1:0",
		RunRepo:      repo,
		AuditRepo:    au,
		ApprovalRepo: newFakeApprovalRepo(),
	})
	return s, repo, au
}

// seedFailedStage builds a stage already in failed state with the
// given category + reason — the post-condition the retry handler
// expects to operate on.
func seedFailedStage(repo *approvalRunRepo, cat run.FailureCategory, reason string) *run.Stage {
	st := repo.seedStage(run.StageStateFailed)
	c := cat
	r := reason
	st.FailureCategory = &c
	st.FailureReason = &r
	return st
}

func postRetry(t *testing.T, s *Server, stageID uuid.UUID) *httptest.ResponseRecorder {
	t.Helper()
	url := "/v0/stages/" + stageID.String() + "/retry"
	req := httptest.NewRequest(http.MethodPost, url, nil)
	req.SetPathValue("stage_id", stageID.String())
	w := httptest.NewRecorder()
	s.handleRetryStage(w, withAuth(req))
	return w
}

func TestRetryStage_DTimeoutHappyPath(t *testing.T) {
	s, repo, au := retryServer(t)
	stage := seedFailedStage(repo, run.FailureD, "sla_timeout: 5h elapsed (deadline 4h)")

	w := postRetry(t, s, stage.ID)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}

	var body stageResponse
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if body.State != string(run.StageStateAwaitingApproval) {
		t.Errorf("body.State = %q, want awaiting_approval", body.State)
	}
	if body.FailureCategory != nil {
		t.Errorf("body.FailureCategory = %v, want nil after retry", body.FailureCategory)
	}

	// One stage_retried entry on the audit chain with the prior
	// metadata in the payload.
	assertDecisionThenOneStamp(t, au.appended, CategoryStageRetried)
	got := au.appended[0]
	if got.Category != CategoryStageRetried {
		t.Errorf("audit category = %q, want stage_retried", got.Category)
	}
	var payload map[string]any
	if err := json.Unmarshal(got.Payload, &payload); err != nil {
		t.Fatalf("unmarshal audit payload: %v", err)
	}
	if payload["prior_category"] != "D" {
		t.Errorf("payload.prior_category = %v, want D", payload["prior_category"])
	}
	if !strings.Contains(payload["prior_reason"].(string), "sla_timeout") {
		t.Errorf("payload.prior_reason = %v", payload["prior_reason"])
	}
}

func TestRetryStage_DRejectedReturns422(t *testing.T) {
	s, repo, _ := retryServer(t)
	stage := seedFailedStage(repo, run.FailureD, "gate rejected by approver")

	w := postRetry(t, s, stage.ID)

	if w.Code != http.StatusUnprocessableEntity {
		t.Errorf("status = %d, want 422", w.Code)
	}
	if !strings.Contains(w.Body.String(), "retry_not_applicable") {
		t.Errorf("body missing retry_not_applicable code: %s", w.Body.String())
	}
}

func TestRetryStage_BReturns422(t *testing.T) {
	s, repo, _ := retryServer(t)
	stage := seedFailedStage(repo, run.FailureB, "forbidden_paths violated")

	w := postRetry(t, s, stage.ID)

	if w.Code != http.StatusUnprocessableEntity {
		t.Errorf("status = %d, want 422", w.Code)
	}
}

// E8.6 (#173): A and C retries now succeed. The state-machine
// move is failed → pending; the handler hands off to the
// orchestrator to fire workflow_dispatch. With no orchestrator
// wired into the Server, the stage stays at pending — operators
// can fire Advance manually later.
func TestRetryStage_AHappyPathWithoutOrchestrator(t *testing.T) {
	s, repo, au := retryServer(t)
	stage := seedFailedStage(repo, run.FailureA, "agent crashed: SIGSEGV")

	w := postRetry(t, s, stage.ID)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var body stageResponse
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if body.State != string(run.StageStatePending) {
		t.Errorf("body.State = %q, want pending (no orchestrator wired)", body.State)
	}
	if body.FailureCategory != nil {
		t.Errorf("body.FailureCategory = %v, want nil after retry", body.FailureCategory)
	}
	assertDecisionThenOneStamp(t, au.appended, CategoryStageRetried)
	var payload map[string]any
	_ = json.Unmarshal(au.appended[0].Payload, &payload)
	if payload["prior_category"] != "A" {
		t.Errorf("payload.prior_category = %v, want A", payload["prior_category"])
	}
}

func TestRetryStage_CHappyPathWithoutOrchestrator(t *testing.T) {
	s, repo, _ := retryServer(t)
	stage := seedFailedStage(repo, run.FailureC, "dispatch_watchdog: 70m elapsed")

	w := postRetry(t, s, stage.ID)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	var body stageResponse
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	if body.State != string(run.StageStatePending) {
		t.Errorf("body.State = %q, want pending", body.State)
	}
}

// prOpenResumeReason is the runner's failure reason on a held-commit pr_open
// resume whose ship was rejected on a wire defect (openHeldCommitPR). #2566
// reclassifies this on the runner side from category B to C; these two tests
// are the backend half — the admission gate is category-driven, so a C is
// admitted and a B is refused REGARDLESS of this reason.
const prOpenResumeReason = "pr_open_resume: ship pull-request from held commit: upload: pull-request rejected as invalid"

// TestRetryStage_CategoryCPROpenResumeAdmitted (#2566) is the backend half of
// the held-commit-resume classification: a stage failed at category C with the
// runner's pr_open-resume reason is ADMITTED by fishhawk_retry_stage — 200,
// category cleared — so the resume that failed on a runner wire defect stays
// recoverable WITHOUT a full agent re-run. This closes, for this path, the
// cross-layer gap the runner README recorded as asserted only from code reading.
func TestRetryStage_CategoryCPROpenResumeAdmitted(t *testing.T) {
	s, repo, _ := retryServer(t)
	stage := seedFailedStage(repo, run.FailureC, prOpenResumeReason)

	w := postRetry(t, s, stage.ID)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var body stageResponse
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if body.FailureCategory != nil {
		t.Errorf("body.FailureCategory = %v, want nil after retry", body.FailureCategory)
	}
}

// TestRetryStage_CategoryBPROpenResumeRefused is the paired counterfactual: the
// SAME pr_open-resume reason at category B still returns 422
// retry_not_applicable, proving admission is CATEGORY-driven and not
// reason-driven — which is why the runner-side C-vs-B classification is the
// load-bearing fix, not the reason string.
func TestRetryStage_CategoryBPROpenResumeRefused(t *testing.T) {
	s, repo, _ := retryServer(t)
	stage := seedFailedStage(repo, run.FailureB, prOpenResumeReason)

	w := postRetry(t, s, stage.ID)

	if w.Code != http.StatusUnprocessableEntity {
		t.Errorf("status = %d, want 422", w.Code)
	}
	if !strings.Contains(w.Body.String(), "retry_not_applicable") {
		t.Errorf("body missing retry_not_applicable code: %s", w.Body.String())
	}
}

// E8.6: with an Orchestrator wired, an A/C retry transitions
// failed → pending → dispatched (the orchestrator advances the
// pending stage). The fake orchestrator has no GitHub client, so
// the actual workflow_dispatch is a no-op — but the state
// transition still happens.
func TestRetryStage_AHappyPathWithOrchestrator(t *testing.T) {
	rr := newOrchestratorRepo()
	r := rr.seedRun()
	stage := rr.seedStage(r.ID, 0, run.StageStateFailed)
	cat := run.FailureA
	reason := "agent crashed: SIGSEGV"
	stage.FailureCategory = &cat
	stage.FailureReason = &reason

	au := newApprovalAuditFake()
	o := &orchestrator.Orchestrator{Runs: rr} // no GitHub: dispatch is skipped, transition happens
	s := New(Config{
		Addr:         "127.0.0.1:0",
		RunRepo:      rr,
		AuditRepo:    au,
		Orchestrator: o,
	})

	w := postRetry(t, s, stage.ID)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var body stageResponse
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	// Orchestrator transitioned pending → dispatched after the
	// retry's failed → pending move; no GitHub means workflow_dispatch
	// was skipped silently inside the orchestrator.
	if body.State != string(run.StageStateDispatched) {
		t.Errorf("body.State = %q, want dispatched (orchestrator should have advanced)", body.State)
	}
	if body.FailureCategory != nil {
		t.Errorf("body.FailureCategory = %v, want nil after retry", body.FailureCategory)
	}
	assertDecisionThenOneStamp(t, au.appended, CategoryStageRetried)
}

// TestRetryStage_AReopensRunAndAdvancesToReview is the load-bearing
// #798 regression test. It crosses the full handler → run repo →
// orchestrator → stage seam: (a) retry a category-A-failed implement
// stage on a FAILED run and assert the run is reopened to running and
// the implement stage re-dispatched; then (b) drive the re-run to
// success and assert the run is STILL running AND the review gate
// reached awaiting_approval. Part (b) is the actual #798 regression —
// the orphan bug left run=failed / review=pending because Advance
// no-ops on a terminal run, so re-opening only the stage stranded the
// run. Per-layer unit checks (stage reopened to pending; run reopened
// to running) each pass while this seam breaks; only the end-to-end
// assertion catches it.
func TestRetryStage_AReopensRunAndAdvancesToReview(t *testing.T) {
	rr := newOrchestratorRepo()
	r := rr.seedRun()
	r.State = run.StateFailed // a category-A failure left the run terminal-failed

	implement := rr.seedStage(r.ID, 0, run.StageStateFailed)
	implement.Type = run.StageTypeImplement
	cat := run.FailureA
	reason := "agent crashed: SIGSEGV"
	implement.FailureCategory = &cat
	implement.FailureReason = &reason

	// Pending review gate at sequence 1. Human executor so dispatchStage
	// walks it pending → dispatched → running → awaiting_approval with no
	// GitHub client wired.
	review := rr.seedStage(r.ID, 1, run.StageStatePending)
	review.Type = run.StageTypeReview
	review.ExecutorKind = run.ExecutorHuman

	au := newApprovalAuditFake()
	o := &orchestrator.Orchestrator{Runs: rr} // no GitHub: dispatch is skipped, transitions happen
	s := New(Config{
		Addr:         "127.0.0.1:0",
		RunRepo:      rr,
		AuditRepo:    au,
		Orchestrator: o,
	})

	// (a) Retry the failed implement stage.
	w := postRetry(t, s, implement.ID)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}

	gotRun, err := rr.GetRun(context.Background(), r.ID)
	if err != nil {
		t.Fatalf("get run: %v", err)
	}
	if gotRun.State != run.StateRunning {
		t.Fatalf("run state after retry = %q, want running (reopen failed: #798 orphan)", gotRun.State)
	}
	var body stageResponse
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if body.State != string(run.StageStateDispatched) {
		t.Fatalf("implement state after retry = %q, want dispatched", body.State)
	}

	// (b) Drive the re-run to success and Advance to the next gate.
	ctx := context.Background()
	if _, err := rr.TransitionStage(ctx, implement.ID, run.StageStateRunning, nil); err != nil {
		t.Fatalf("implement dispatched → running: %v", err)
	}
	if _, err := rr.TransitionStage(ctx, implement.ID, run.StageStateSucceeded, nil); err != nil {
		t.Fatalf("implement running → succeeded: %v", err)
	}
	if _, err := o.Advance(ctx, r.ID); err != nil {
		t.Fatalf("advance after implement success: %v", err)
	}

	// The #798 assertion: the run is still running (NOT failed) and the
	// review gate opened (NOT stuck at pending).
	gotRun, err = rr.GetRun(ctx, r.ID)
	if err != nil {
		t.Fatalf("get run: %v", err)
	}
	if gotRun.State != run.StateRunning {
		t.Errorf("run state after re-run success = %q, want running (#798: orphan would leave it failed)", gotRun.State)
	}
	gotReview, err := rr.GetStage(ctx, review.ID)
	if err != nil {
		t.Fatalf("get review stage: %v", err)
	}
	if gotReview.State != run.StageStateAwaitingApproval {
		t.Errorf("review state = %q, want awaiting_approval (#798: orphan would leave it pending)", gotReview.State)
	}
}

// TestRetryStage_DecomposedParentRestoresAwaitingChildren is the #1891
// cross-boundary seam test: retrying a failed implement stage whose run is a
// decomposition PARENT (it has a child run) crosses the HTTP handler →
// run.RetryStage → repository layers and must restore the fan-in park
// (awaiting_children), NOT re-open to pending and fire a runner dispatch. It
// asserts (a) the 200 response state is awaiting_children, (b) the run reopened
// failed → running (so the sweeper's later Advance is not a terminal no-op),
// (c) NO orchestrator dispatch handoff fired — the stage stayed awaiting_children
// rather than advancing to dispatched (the handoff is gated on a pending
// re-open), and (d) the stage_retried audit row landed.
func TestRetryStage_DecomposedParentRestoresAwaitingChildren(t *testing.T) {
	rr := newOrchestratorRepo()
	r := rr.seedRun()
	r.State = run.StateFailed // the decomposed parent resolved terminal-failed

	implement := rr.seedStage(r.ID, 0, run.StageStateFailed)
	implement.Type = run.StageTypeImplement
	cat := run.FailureC
	reason := "dispatch_watchdog: 70m elapsed (deadline 60m)"
	implement.FailureCategory = &cat
	implement.FailureReason = &reason

	// A child run makes this run a decomposition parent (ListRuns on
	// DecomposedFrom returns ≥1). Seed it directly into the repo.
	childID := uuid.New()
	rr.mu.Lock()
	rr.runs[childID] = &run.Run{ID: childID, Repo: "x/y", State: run.StateSucceeded, DecomposedFrom: &r.ID}
	rr.mu.Unlock()

	au := newApprovalAuditFake()
	o := &orchestrator.Orchestrator{Runs: rr} // wired: proves the dispatch handoff is NOT taken
	s := New(Config{
		Addr:         "127.0.0.1:0",
		RunRepo:      rr,
		AuditRepo:    au,
		Orchestrator: o,
	})

	w := postRetry(t, s, implement.ID)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}

	// (a) Response state is the restored fan-in park.
	var body stageResponse
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if body.State != string(run.StageStateAwaitingChildren) {
		t.Errorf("body.State = %q, want awaiting_children (decomposed-parent restore)", body.State)
	}

	// (b) Run reopened failed → running.
	gotRun, err := rr.GetRun(context.Background(), r.ID)
	if err != nil {
		t.Fatalf("get run: %v", err)
	}
	if gotRun.State != run.StateRunning {
		t.Errorf("run state = %q, want running (reopened for the sweeper's later Advance)", gotRun.State)
	}

	// (c) No orchestrator dispatch handoff fired: the stage stayed
	// awaiting_children, not dispatched (the handoff is gated on a pending
	// re-open, which the decomposed-parent restore intentionally skips).
	gotStage, err := rr.GetStage(context.Background(), implement.ID)
	if err != nil {
		t.Fatalf("get stage: %v", err)
	}
	if gotStage.State != run.StageStateAwaitingChildren {
		t.Errorf("stage state = %q, want awaiting_children (no dispatch handoff)", gotStage.State)
	}

	// (d) The stage_retried audit row landed.
	assertDecisionThenOneStamp(t, au.appended, CategoryStageRetried)
}

// retryRunSpy wraps orchestratorRepo to count RetryRun invocations and
// optionally force an error from it. The call count lets the guard tests
// distinguish "the State == failed guard prevented the RetryRun call"
// from "the guard was absent but RetryRun's error was silently swallowed"
// — a distinction the run-state assertion alone cannot make, because the
// reopen is best-effort (logged, not fatal) so a stray running → running
// call would also leave the run state unchanged (#798 fix-up).
type retryRunSpy struct {
	*orchestratorRepo
	retryRunCalls int
	forceErr      error
}

func (r *retryRunSpy) RetryRun(ctx context.Context, id uuid.UUID, to run.State) (*run.Run, error) {
	r.retryRunCalls++
	if r.forceErr != nil {
		return nil, r.forceErr
	}
	return r.orchestratorRepo.RetryRun(ctx, id, to)
}

// TestRetryStage_NonFailedRunLeavesRunStateUnchanged locks in that the
// run-reopen is gated on State == failed and is not a blanket RetryRun
// call. seedRun seeds StateRunning, so the guard must SKIP RetryRun
// entirely — asserted via the spy's call count being zero. The bare
// run-state check is insufficient on its own: because the reopen is
// best-effort, an unguarded running → running call would return
// InvalidTransitionError, be logged, and STILL leave the state unchanged,
// so only the call-count assertion proves the guard fired.
func TestRetryStage_NonFailedRunLeavesRunStateUnchanged(t *testing.T) {
	rr := &retryRunSpy{orchestratorRepo: newOrchestratorRepo()}
	r := rr.seedRun() // State == running

	implement := rr.seedStage(r.ID, 0, run.StageStateFailed)
	implement.Type = run.StageTypeImplement
	cat := run.FailureA
	reason := "agent crashed: SIGSEGV"
	implement.FailureCategory = &cat
	implement.FailureReason = &reason

	au := newApprovalAuditFake()
	o := &orchestrator.Orchestrator{Runs: rr}
	s := New(Config{
		Addr:         "127.0.0.1:0",
		RunRepo:      rr,
		AuditRepo:    au,
		Orchestrator: o,
	})

	w := postRetry(t, s, implement.ID)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	if rr.retryRunCalls != 0 {
		t.Errorf("RetryRun calls = %d, want 0 (guard must skip the reopen on a non-failed run)", rr.retryRunCalls)
	}
	gotRun, err := rr.GetRun(context.Background(), r.ID)
	if err != nil {
		t.Fatalf("get run: %v", err)
	}
	if gotRun.State != run.StateRunning {
		t.Errorf("run state = %q, want running unchanged (reopen must be gated on failed)", gotRun.State)
	}
}

// TestRetryStage_ReopenErrorIsBestEffort covers the guarded-but-failing
// path: the run IS failed (so the guard fires and RetryRun is called) but
// RetryRun itself returns an error. Per the approved plan the reopen is
// best-effort — a RetryRun error after the stage transition already
// committed must be LOGGED, not fail the request. So the handler must
// still return 200, and the spy must record exactly one RetryRun call
// (proving the error path was exercised, not skipped by the guard).
func TestRetryStage_ReopenErrorIsBestEffort(t *testing.T) {
	rr := &retryRunSpy{
		orchestratorRepo: newOrchestratorRepo(),
		forceErr:         errors.New("transient reopen failure"),
	}
	r := rr.seedRun()
	r.State = run.StateFailed // guard fires: run is terminal-failed

	implement := rr.seedStage(r.ID, 0, run.StageStateFailed)
	implement.Type = run.StageTypeImplement
	cat := run.FailureA
	reason := "agent crashed: SIGSEGV"
	implement.FailureCategory = &cat
	implement.FailureReason = &reason

	au := newApprovalAuditFake()
	o := &orchestrator.Orchestrator{Runs: rr}
	s := New(Config{
		Addr:         "127.0.0.1:0",
		RunRepo:      rr,
		AuditRepo:    au,
		Orchestrator: o,
	})

	w := postRetry(t, s, implement.ID)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (reopen error must be logged, not fatal):\n%s", w.Code, w.Body.String())
	}
	if rr.retryRunCalls != 1 {
		t.Errorf("RetryRun calls = %d, want 1 (guard fires on a failed run, then error path runs)", rr.retryRunCalls)
	}
}

func TestRetryStage_NotFailedReturns422(t *testing.T) {
	s, repo, _ := retryServer(t)
	stage := repo.seedStage(run.StageStateAwaitingApproval) // never failed

	w := postRetry(t, s, stage.ID)

	if w.Code != http.StatusUnprocessableEntity {
		t.Errorf("status = %d, want 422", w.Code)
	}
}

func TestRetryStage_NotFoundReturns404(t *testing.T) {
	s, _, _ := retryServer(t)
	w := postRetry(t, s, uuid.New())

	if w.Code != http.StatusNotFound {
		t.Errorf("status = %d, want 404", w.Code)
	}
}

func TestRetryStage_UnconfiguredReturns503(t *testing.T) {
	s := New(Config{Addr: "127.0.0.1:0"})
	w := postRetry(t, s, uuid.New())

	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want 503", w.Code)
	}
}

// withMCPRetryAuth injects an MCP identity with write:retries scope
// bound to runID into req's context.
func withMCPRetryAuth(req *http.Request, runID uuid.UUID) *http.Request {
	id := Identity{
		Subject: "mcp:run:" + runID.String(),
		TokenID: "tok-test",
		Scopes:  []string{"mcp:read", "write:retries"},
	}
	return req.WithContext(context.WithValue(req.Context(), ctxKeyIdentity, id))
}

func postRetryMCP(t *testing.T, s *Server, stageID, runID uuid.UUID) *httptest.ResponseRecorder {
	t.Helper()
	url := "/v0/stages/" + stageID.String() + "/retry"
	req := httptest.NewRequest(http.MethodPost, url, nil)
	req.SetPathValue("stage_id", stageID.String())
	w := httptest.NewRecorder()
	s.handleRetryStage(w, withMCPRetryAuth(req, runID))
	return w
}

// --- Subject-binding guard ---

func TestRetryStage_MCPTokenMatchingRunAllowed(t *testing.T) {
	s, repo, au := retryServer(t)
	stage := seedFailedStage(repo, run.FailureA, "agent crashed")

	w := postRetryMCP(t, s, stage.ID, stage.RunID)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	if len(au.appended) != 1 || au.appended[0].Category != CategoryStageRetried {
		t.Errorf("expected one stage_retried audit entry, got %+v", au.appended)
	}
}

func TestRetryStage_MCPTokenMismatchedRunReturns403(t *testing.T) {
	s, repo, _ := retryServer(t)
	stage := seedFailedStage(repo, run.FailureA, "agent crashed")
	otherRunID := uuid.New() // does not match stage.RunID

	w := postRetryMCP(t, s, stage.ID, otherRunID)

	if w.Code != http.StatusForbidden {
		t.Errorf("status = %d, want 403", w.Code)
	}
	if !strings.Contains(w.Body.String(), "cross_run_retry") {
		t.Errorf("body missing cross_run_retry code: %s", w.Body.String())
	}
}

func TestRetryStage_MCPTokenMalformedSubjectReturns401(t *testing.T) {
	s, repo, _ := retryServer(t)
	stage := seedFailedStage(repo, run.FailureA, "agent crashed")

	// Inject an MCP identity with a malformed subject (no valid UUID suffix).
	req := httptest.NewRequest(http.MethodPost, "/v0/stages/"+stage.ID.String()+"/retry", nil)
	req.SetPathValue("stage_id", stage.ID.String())
	badID := Identity{
		Subject: "mcp:run:not-a-uuid",
		TokenID: "tok-test",
		Scopes:  []string{"mcp:read", "write:retries"},
	}
	req = req.WithContext(context.WithValue(req.Context(), ctxKeyIdentity, badID))
	w := httptest.NewRecorder()
	s.handleRetryStage(w, req)

	if w.Code != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", w.Code)
	}
}

// --- Category filter with write:retries scope ---

func TestRetryStage_WriteRetriesScope_BReturns422(t *testing.T) {
	s, repo, _ := retryServer(t)
	stage := seedFailedStage(repo, run.FailureB, "forbidden_paths violated")

	w := postRetryMCP(t, s, stage.ID, stage.RunID)

	if w.Code != http.StatusUnprocessableEntity {
		t.Errorf("status = %d, want 422", w.Code)
	}
}

func TestRetryStage_WriteRetriesScope_DRejectedReturns422(t *testing.T) {
	s, repo, _ := retryServer(t)
	stage := seedFailedStage(repo, run.FailureD, "gate rejected by approver")

	w := postRetryMCP(t, s, stage.ID, stage.RunID)

	if w.Code != http.StatusUnprocessableEntity {
		t.Errorf("status = %d, want 422", w.Code)
	}
}

// --- Receipt shape ---

func TestRetryStage_AuditReceiptShape(t *testing.T) {
	s, repo, au := retryServer(t)
	stage := seedFailedStage(repo, run.FailureA, "agent crashed: SIGSEGV")

	w := postRetry(t, s, stage.ID)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}

	assertDecisionThenOneStamp(t, au.appended, CategoryStageRetried)
	var payload map[string]any
	if err := json.Unmarshal(au.appended[0].Payload, &payload); err != nil {
		t.Fatalf("unmarshal audit payload: %v", err)
	}
	for _, key := range []string{"prior_failure_class", "retry_ordinal", "admissibility_reason"} {
		if _, ok := payload[key]; !ok {
			t.Errorf("audit payload missing key %q; got keys: %v", key, payloadKeys(payload))
		}
	}
}

// postRetryBody posts to the retry endpoint with a raw JSON body —
// used to exercise the {override, reason} escape hatch (#698).
func postRetryBody(t *testing.T, s *Server, stageID uuid.UUID, body string) *httptest.ResponseRecorder {
	t.Helper()
	url := "/v0/stages/" + stageID.String() + "/retry"
	req := httptest.NewRequest(http.MethodPost, url, strings.NewReader(body))
	req.SetPathValue("stage_id", stageID.String())
	w := httptest.NewRecorder()
	s.handleRetryStage(w, withAuth(req))
	return w
}

// #698: a category-B failure with {override:true, reason:...} re-opens
// the stage to pending and writes the DISTINCT stage_override_retried
// audit entry (not a plain stage_retried). The override re-runs the
// stage so the gate re-evaluates the new diff — it does not bypass the
// gate.
func TestRetryStage_BOverrideHappyPath(t *testing.T) {
	s, repo, au := retryServer(t)
	stage := seedFailedStage(repo, run.FailureB, "forbidden_paths violated")

	w := postRetryBody(t, s, stage.ID, `{"override":true,"reason":"forbidden path was a generated file; regenerating"}`)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var body stageResponse
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if body.State != string(run.StageStatePending) {
		t.Errorf("body.State = %q, want pending", body.State)
	}

	assertDecisionThenOneStamp(t, au.appended, CategoryStageOverrideRetried)
	got := au.appended[0]
	if got.Category != CategoryStageOverrideRetried {
		t.Errorf("audit category = %q, want stage_override_retried", got.Category)
	}
	var payload map[string]any
	if err := json.Unmarshal(got.Payload, &payload); err != nil {
		t.Fatalf("unmarshal audit payload: %v", err)
	}
	if payload["prior_category"] != "B" {
		t.Errorf("payload.prior_category = %v, want B", payload["prior_category"])
	}
	if !strings.Contains(payload["override_reason"].(string), "generated file") {
		t.Errorf("payload.override_reason = %v, want the operator reason", payload["override_reason"])
	}
	if _, ok := payload["override_effect"]; !ok {
		t.Error("payload missing override_effect framing (gate not bypassed)")
	}
}

// The category-B override is an OPERATOR-only escape hatch: an agent
// (MCP subject-bound) token is rejected outright even for its OWN run, so
// an agent cannot self-override a genuine policy-gate failure and the
// stage_override_retried audit's operator attribution holds (#698). A
// normal (non-override) retry from the same token stays allowed — that
// path is covered by TestRetryStage_MCPTokenMatchingRunAllowed.
func TestRetryStage_BOverrideAgentTokenForbidden(t *testing.T) {
	s, repo, au := retryServer(t)
	stage := seedFailedStage(repo, run.FailureB, "forbidden_paths violated")

	req := httptest.NewRequest(http.MethodPost, "/v0/stages/"+stage.ID.String()+"/retry",
		strings.NewReader(`{"override":true,"reason":"agent attempting self-override"}`))
	req.SetPathValue("stage_id", stage.ID.String())
	w := httptest.NewRecorder()
	// Agent token bound to the stage's OWN run — still rejected for override.
	s.handleRetryStage(w, withMCPRetryAuth(req, stage.RunID))

	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403:\n%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "agent_token_forbidden") {
		t.Errorf("body missing agent_token_forbidden code: %s", w.Body.String())
	}
	if len(au.appended) != 0 {
		t.Errorf("audit chain = %+v, want no entry on a rejected agent override", au.appended)
	}
}

// The reason is mandatory when override is set: a bare {override:true}
// is a 400 validation_failed, not a silent override.
func TestRetryStage_BOverrideWithoutReasonReturns400(t *testing.T) {
	s, repo, au := retryServer(t)
	stage := seedFailedStage(repo, run.FailureB, "forbidden_paths violated")

	w := postRetryBody(t, s, stage.ID, `{"override":true}`)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400:\n%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "validation_failed") {
		t.Errorf("body missing validation_failed code: %s", w.Body.String())
	}
	if len(au.appended) != 0 {
		t.Errorf("audit chain = %+v, want no entry on a rejected override", au.appended)
	}
}

// Without the override flag a category-B retry is still refused with a
// 422 — the default behavior is unchanged (cf. TestRetryStage_BReturns422,
// which exercises the no-body path; this one sends an explicit
// {override:false}).
func TestRetryStage_BOverrideFalseStill422(t *testing.T) {
	s, repo, _ := retryServer(t)
	stage := seedFailedStage(repo, run.FailureB, "forbidden_paths violated")

	w := postRetryBody(t, s, stage.ID, `{"override":false}`)

	if w.Code != http.StatusUnprocessableEntity {
		t.Errorf("status = %d, want 422", w.Code)
	}
}

// --- Drive next_action recording (#1271) -----------------------------------

// newDriveRetryServer wires orchestratorRepo + the richer auditFake (which
// serves ListForRunByCategory over appended entries, so GET /v0/runs/{id}
// surfaces the drive next_action) + a real orchestrator, seeding a failed
// stage of the given type/category on a run with the given drive flag and
// runner kind. The run is seeded StateRunning so the retry handler's
// failed→running reopen is inert and GET /v0/runs/{id} sees a non-terminal
// run (applyDriveSurfaces suppresses next_action on terminal runs).
func newDriveRetryServer(t *testing.T, driveEnabled bool, runnerKind string, stageType run.StageType, cat run.FailureCategory, reason string) (*Server, *orchestratorRepo, *auditFake, uuid.UUID, uuid.UUID) {
	t.Helper()
	rr := newOrchestratorRepo()
	au := newAuditFake()
	r := rr.seedRun()
	r.Drive = driveEnabled
	r.RunnerKind = runnerKind
	// LOCK runner_kind so the orchestrator's real local-park branch runs on the
	// retry reopen: a resolved local run parks the reopened stage in
	// awaiting_host_dispatch (orchestrator.go), the host-spawnable state where
	// the run_<stage>_stage next_action is genuinely ready — not 'dispatched',
	// which the #1961 staleness guard would (correctly) suppress. Without this
	// the fake dispatched the stage while the recorded advance claimed a park.
	r.RunnerKindResolved = true
	stage := rr.seedStage(r.ID, 0, run.StageStateFailed)
	stage.Type = stageType
	c := cat
	rs := reason
	stage.FailureCategory = &c
	stage.FailureReason = &rs
	s := New(Config{
		Addr:         "127.0.0.1:0",
		RunRepo:      rr,
		AuditRepo:    au,
		Orchestrator: &orchestrator.Orchestrator{Runs: rr},
	})
	return s, rr, au, r.ID, stage.ID
}

// getRunNextAction performs GET /v0/runs/{id} on the server and returns the
// decoded run resource so a cross-layer test can assert the authoritative
// REST run resource surfaces the drive next_action.
func getRunNextAction(t *testing.T, s *Server, runID uuid.UUID) runResponse {
	t.Helper()
	gw := httptest.NewRecorder()
	greq := httptest.NewRequest(http.MethodGet, "/v0/runs/"+runID.String(), nil)
	s.Handler().ServeHTTP(gw, greq)
	if gw.Code != http.StatusOK {
		t.Fatalf("GET run status = %d, want 200:\n%s", gw.Code, gw.Body.String())
	}
	var resp runResponse
	if err := json.Unmarshal(gw.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode run response: %v", err)
	}
	return resp
}

// TestRetryStage_Drive_LocalImplement_ParksWithNextAction is the #1271
// done-means cross-layer test for the retry path: a category-A retry of an
// implement stage on a drive-mode LOCAL run records a run_auto_advanced
// entry with parked=true + next_action.action=run_implement_stage, AND GET
// /v0/runs/{id} surfaces that same next_action on the authoritative REST
// run resource.
func TestRetryStage_Drive_LocalImplement_ParksWithNextAction(t *testing.T) {
	s, _, au, runID, stageID := newDriveRetryServer(t, true, run.RunnerKindLocal,
		run.StageTypeImplement, run.FailureA, "agent crashed: SIGSEGV")

	w := postRetry(t, s, stageID)
	if w.Code != http.StatusOK {
		t.Fatalf("retry status = %d, want 200:\n%s", w.Code, w.Body.String())
	}

	advances := reviseDriveAdvances(t, au)
	if len(advances) != 1 {
		t.Fatalf("run_auto_advanced entries = %+v, want exactly 1", advances)
	}
	adv := advances[0]
	if adv.Rule != drive.RuleRetryReopen {
		t.Errorf("rule = %q, want retry_reopen", adv.Rule)
	}
	if !adv.Parked {
		t.Error("parked = false, want true (local runner cannot be backend-dispatched, ADR-024)")
	}
	if adv.To != "implement:awaiting_host_dispatch" {
		t.Errorf("to = %q, want implement:awaiting_host_dispatch", adv.To)
	}
	if adv.NextAction == nil || adv.NextAction.Action != "run_implement_stage" {
		t.Fatalf("next_action = %+v, want action run_implement_stage", adv.NextAction)
	}

	if resp := getRunNextAction(t, s, runID); resp.NextAction == nil || resp.NextAction.Action != "run_implement_stage" {
		t.Fatalf("GET /v0/runs/{id} next_action = %+v, want action run_implement_stage", resp.NextAction)
	}
}

// TestRetryStage_Local_ResponseCarriesAwaitingHostDispatch pins the premise
// the MCP surface's retry park derivation rests on (E45.89 / #3624): on a
// runner_kind LOCAL run, POST /v0/stages/{id}/retry's RESPONSE BODY carries
// the POST-Advance stage state awaiting_host_dispatch — not the intermediate
// pending the retry re-opened to, and not dispatched.
//
// retryStageAs hands the pending re-open to Orchestrator.Advance and then
// RE-FETCHES the stage, and the orchestrator's local branch parks it because
// the runner is host-spawned (ADR-024: the backend has no channel to start
// it). fishhawk_retry_stage derives its parked flag and its pre-filled
// next_step from exactly this state, so if the re-fetch or the local park ever
// stopped reaching the response, that derivation would silently report a
// dispatched stage nothing is driving. The existing drive tests above assert
// the AUDIT advance and the run resource's next_action; this one asserts the
// retry response itself.
func TestRetryStage_Local_ResponseCarriesAwaitingHostDispatch(t *testing.T) {
	s, _, _, _, stageID := newDriveRetryServer(t, true, run.RunnerKindLocal,
		run.StageTypeImplement, run.FailureA, "agent crashed: SIGSEGV")

	w := postRetry(t, s, stageID)
	if w.Code != http.StatusOK {
		t.Fatalf("retry status = %d, want 200:\n%s", w.Code, w.Body.String())
	}

	var resp stageResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode retry response: %v\n%s", err, w.Body.String())
	}
	if resp.State != string(run.StageStateAwaitingHostDispatch) {
		t.Errorf("response stage.state = %q, want %q (the runner_kind local park the MCP parked/next_step derivation reads)",
			resp.State, run.StageStateAwaitingHostDispatch)
	}
	if resp.ID != stageID {
		t.Errorf("response stage.id = %s, want %s", resp.ID, stageID)
	}
}

// TestRetryStage_Drive_LocalPlan_ParksWithNextAction covers the plan-stage
// branch: a category-A retry of a PLAN stage on a drive-mode local run parks
// with next_action.action=run_plan_stage, surfaced on the run resource.
func TestRetryStage_Drive_LocalPlan_ParksWithNextAction(t *testing.T) {
	s, _, au, runID, stageID := newDriveRetryServer(t, true, run.RunnerKindLocal,
		run.StageTypePlan, run.FailureA, "agent crashed: SIGSEGV")

	w := postRetry(t, s, stageID)
	if w.Code != http.StatusOK {
		t.Fatalf("retry status = %d, want 200:\n%s", w.Code, w.Body.String())
	}

	advances := reviseDriveAdvances(t, au)
	if len(advances) != 1 {
		t.Fatalf("run_auto_advanced entries = %+v, want exactly 1", advances)
	}
	adv := advances[0]
	if adv.Rule != drive.RuleRetryReopen {
		t.Errorf("rule = %q, want retry_reopen", adv.Rule)
	}
	if !adv.Parked || adv.To != "plan:awaiting_host_dispatch" {
		t.Errorf("parked/to = %v/%q, want true/plan:awaiting_host_dispatch", adv.Parked, adv.To)
	}
	if adv.NextAction == nil || adv.NextAction.Action != "run_plan_stage" {
		t.Fatalf("next_action = %+v, want action run_plan_stage", adv.NextAction)
	}

	if resp := getRunNextAction(t, s, runID); resp.NextAction == nil || resp.NextAction.Action != "run_plan_stage" {
		t.Fatalf("GET /v0/runs/{id} next_action = %+v, want action run_plan_stage", resp.NextAction)
	}
}

// TestRetryStage_Drive_GitHubActions_Advances asserts the advancing arm: a
// retry on a drive-mode github_actions run records an advanced (not parked)
// run_auto_advanced entry to implement:dispatched — the orchestrator's
// workflow_dispatch edge IS the re-run, so no operator next action.
func TestRetryStage_Drive_GitHubActions_Advances(t *testing.T) {
	s, _, au, _, stageID := newDriveRetryServer(t, true, run.RunnerKindGitHubActions,
		run.StageTypeImplement, run.FailureA, "agent crashed: SIGSEGV")

	w := postRetry(t, s, stageID)
	if w.Code != http.StatusOK {
		t.Fatalf("retry status = %d, want 200:\n%s", w.Code, w.Body.String())
	}

	advances := reviseDriveAdvances(t, au)
	if len(advances) != 1 {
		t.Fatalf("run_auto_advanced entries = %+v, want exactly 1", advances)
	}
	adv := advances[0]
	if adv.Rule != drive.RuleRetryReopen {
		t.Errorf("rule = %q, want retry_reopen", adv.Rule)
	}
	if adv.Parked {
		t.Error("parked = true, want false (github_actions auto-advances via workflow_dispatch)")
	}
	if adv.To != "implement:dispatched" {
		t.Errorf("to = %q, want implement:dispatched", adv.To)
	}
	if adv.NextAction != nil {
		t.Errorf("next_action = %+v, want nil (nothing for the operator to do)", adv.NextAction)
	}
}

// TestRetryStage_NonDrive_RecordsNoDriveEntry exercises the guard branch: a
// retry on a NON-drive run records no run_auto_advanced entry
// (recordDriveRetryStage no-ops on !runRow.Drive), leaving only the
// stage_retried entry the handler always writes.
func TestRetryStage_NonDrive_RecordsNoDriveEntry(t *testing.T) {
	s, _, au, _, stageID := newDriveRetryServer(t, false, run.RunnerKindLocal,
		run.StageTypeImplement, run.FailureA, "agent crashed: SIGSEGV")

	w := postRetry(t, s, stageID)
	if w.Code != http.StatusOK {
		t.Fatalf("retry status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	if advances := reviseDriveAdvances(t, au); len(advances) != 0 {
		t.Errorf("run_auto_advanced entries = %+v, want none on a non-drive run", advances)
	}
}

// TestRetryStage_Drive_DTimeoutAwaitingApproval_RecordsNoDriveEntry pins the
// reopened-to-pending guard: a D-timeout retry re-opens the stage to
// awaiting_approval (not pending), so recordDriveRetryStage must not fire —
// zero run_auto_advanced entries even on a drive-mode local run.
func TestRetryStage_Drive_DTimeoutAwaitingApproval_RecordsNoDriveEntry(t *testing.T) {
	s, _, au, _, stageID := newDriveRetryServer(t, true, run.RunnerKindLocal,
		run.StageTypeReview, run.FailureD, "sla_timeout: 5h elapsed (deadline 4h)")

	w := postRetry(t, s, stageID)
	if w.Code != http.StatusOK {
		t.Fatalf("retry status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	if advances := reviseDriveAdvances(t, au); len(advances) != 0 {
		t.Errorf("run_auto_advanced entries = %+v, want none on a D-timeout awaiting_approval re-open", advances)
	}
}

func payloadKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	return keys
}

// --- Delegated retry (ADR-040 / #1026) --------------------------------------

// delegatedRetryServer wires the auditFake + concern fake the
// delegation evaluator reads (the plain retryServer's
// approvalAuditFake and missing concern store would fail-close every
// delegated request).
func delegatedRetryServer(t *testing.T) (*Server, *approvalRunRepo, *auditFake) {
	t.Helper()
	repo := newApprovalRunRepo()
	au := newAuditFake()
	s := New(Config{
		Addr:        "127.0.0.1:0",
		RunRepo:     repo,
		AuditRepo:   au,
		ConcernRepo: newFakeConcernRepo(),
	})
	return s, repo, au
}

// TestRetryStage_Delegated_InfraFlakeMet: a category-A failure whose
// recorded reason carries the testcontainers infra-flake signature
// satisfies may_retry's infra_flake condition — the delegated retry
// proceeds and the stage_retried payload records the rule.
func TestRetryStage_Delegated_InfraFlakeMet(t *testing.T) {
	s, repo, au := delegatedRetryServer(t)
	stage := seedFailedStage(repo, run.FailureA,
		`verify command "scripts/test" still failing after 9 iteration(s):\n`+
			`failed to start container: context deadline exceeded after 9 retries`)
	seedDelegatedRun(repo, stage)

	w := postRetryBody(t, s, stage.ID, `{"delegated":true}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	if rule := delegatedAuditRule(t, au, CategoryStageRetried); rule != "infra_flake" {
		t.Errorf("audit delegated = %q, want infra_flake", rule)
	}
}

// TestRetryStage_Delegated_CategoryBUnmet: infra_flake requires a
// category-A failure — a delegated retry of a category-B (policy)
// failure is refused with the named predicate before any state change.
func TestRetryStage_Delegated_CategoryBUnmet(t *testing.T) {
	s, repo, au := delegatedRetryServer(t)
	stage := seedFailedStage(repo, run.FailureB, "forbidden_paths violated")
	seedDelegatedRun(repo, stage)

	w := postRetryBody(t, s, stage.ID, `{"delegated":true}`)
	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403:\n%s", w.Code, w.Body.String())
	}
	errBody := decodeErrorEnvelope(t, w)
	reason, _ := errBody.Details["unmet_reason"].(string)
	if errBody.Code != "delegation_condition_unmet" ||
		!strings.Contains(reason, "failed stage category is B") {
		t.Errorf("error = %+v, want delegation_condition_unmet naming the category", errBody)
	}
	if stage.State != run.StageStateFailed {
		t.Errorf("stage state = %q, want failed (no state change on refusal)", stage.State)
	}
	if idx := auditEntriesByCategory(au, CategoryStageRetried); len(idx) != 0 {
		t.Errorf("stage_retried entries = %d after refusal, want 0", len(idx))
	}
}

// TestRetryStage_Delegated_NotConfigured pins fail-closed: a run whose
// cached spec is absent refuses a delegated retry outright.
func TestRetryStage_Delegated_NotConfigured(t *testing.T) {
	s, repo, _ := delegatedRetryServer(t)
	stage := seedFailedStage(repo, run.FailureA,
		"failed to start container: context deadline exceeded")
	repo.seedRun(&run.Run{ID: stage.RunID, State: run.StateRunning})

	w := postRetryBody(t, s, stage.ID, `{"delegated":true}`)
	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403:\n%s", w.Code, w.Body.String())
	}
	if errBody := decodeErrorEnvelope(t, w); errBody.Code != "delegation_not_configured" {
		t.Errorf("code = %q, want delegation_not_configured", errBody.Code)
	}
}

// TestRetryStage_OperatorAgentActorAttribution: a retry triggered under
// an operator-agent token records actor_kind=agent with the full token
// subject on the stage_retried entry (ADR-040 D4, #1027).
func TestRetryStage_OperatorAgentActorAttribution(t *testing.T) {
	s, repo, au := retryServer(t)
	stage := seedFailedStage(repo, run.FailureD, "sla_timeout: 5h elapsed (deadline 4h)")

	req := httptest.NewRequest(http.MethodPost, "/v0/stages/"+stage.ID.String()+"/retry", nil)
	req.SetPathValue("stage_id", stage.ID.String())
	w := httptest.NewRecorder()
	s.handleRetryStage(w, withOperatorAgentAuth(req))

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	if len(au.appended) != 1 || au.appended[0].Category != CategoryStageRetried {
		t.Fatalf("audit entries = %+v, want one stage_retried", au.appended)
	}
	entry := au.appended[0]
	if entry.ActorKind == nil || *entry.ActorKind != audit.ActorAgent {
		t.Errorf("ActorKind = %v, want agent", entry.ActorKind)
	}
	if entry.ActorSubject == nil || *entry.ActorSubject != operatorAgentSubject {
		t.Errorf("ActorSubject = %v, want %q", entry.ActorSubject, operatorAgentSubject)
	}
}

// --- Acceptance-reopen arm (E31.16 / #1567) ---

// reopenAuditFake wraps approvalAuditFake to make ListForRunByCategory
// seedable/erroring for the acceptance-reopen retry tests, without touching the
// shared fake. Every other audit.Repository method delegates to the embedded
// fake (field promotion), so au.appended still captures the acceptance_reopened
// write.
type reopenAuditFake struct {
	*approvalAuditFake
	byCategory    map[string][]*audit.Entry
	byCategoryErr error
	// catErr injects a read error on exactly one category (the #1682 Option C
	// tests drive a head-category read failure while the outcome read succeeds).
	catErr            map[string]error
	outcomeRecheckErr error
	outcomeReads      int
}

func (a *reopenAuditFake) ListForRunByCategory(_ context.Context, _ uuid.UUID, category string) ([]*audit.Entry, error) {
	if err := a.catErr[category]; err != nil {
		return nil, err
	}
	if a.byCategoryErr != nil {
		return nil, a.byCategoryErr
	}
	if category == CategoryAcceptanceOutcomeRecorded && a.outcomeRecheckErr != nil {
		a.outcomeReads++
		if a.outcomeReads == 2 {
			return nil, a.outcomeRecheckErr
		}
	}
	return a.byCategory[category], nil
}

// acceptanceOutcomeEntryWithHead builds an acceptance_outcome_recorded entry
// carrying the given stage id AND a head_sha payload (the #1682 binding the
// verdict to the head it validated).
func acceptanceOutcomeEntryWithHead(stageID uuid.UUID, headSHA string) *audit.Entry {
	sid := stageID
	payload, _ := json.Marshal(map[string]any{"head_sha": headSHA})
	return &audit.Entry{
		ID:       uuid.New(),
		StageID:  &sid,
		Category: CategoryAcceptanceOutcomeRecorded,
		Payload:  payload,
		Sequence: 1,
	}
}

// headReportEntry builds a head-report audit entry (fixup_pushed /
// child_pushed / pull_request_opened) carrying a head_sha payload.
func headReportEntry(category, headSHA string, seq int64) *audit.Entry {
	payload, _ := json.Marshal(map[string]any{"head_sha": headSHA})
	return &audit.Entry{ID: uuid.New(), Category: category, Payload: payload, Sequence: seq}
}

// reopenRetryServer wires the retry handler with a reopenAuditFake so the
// acceptance-reopen branch's ListForRunByCategory existence check is
// controllable.
func reopenRetryServer(t *testing.T) (*Server, *approvalRunRepo, *reopenAuditFake) {
	t.Helper()
	repo := newApprovalRunRepo()
	au := &reopenAuditFake{approvalAuditFake: newApprovalAuditFake()}
	s := New(Config{
		Addr:         "127.0.0.1:0",
		RunRepo:      repo,
		AuditRepo:    au,
		ApprovalRepo: newFakeApprovalRepo(),
	})
	return s, repo, au
}

// seedSucceededAcceptanceStage seeds an acceptance stage settled `succeeded`
// with a non-terminal run so run.ReopenAcceptanceStage's type/state/run-terminal
// gate passes on the admitted path. runState lets a test seed a terminal run
// (b5) to exercise the reopen refusal.
func seedSucceededAcceptanceStage(repo *approvalRunRepo, runState run.State) *run.Stage {
	st := repo.seedStage(run.StageStateSucceeded)
	repo.mu.Lock()
	st.Type = run.StageTypeAcceptance
	repo.mu.Unlock()
	repo.seedRun(&run.Run{ID: st.RunID, State: runState})
	return st
}

// acceptanceOutcomeEntryFor builds an acceptance_outcome_recorded audit entry
// carrying the given stage id — the existence signal the reopen guard checks.
func acceptanceOutcomeEntryFor(stageID uuid.UUID) *audit.Entry {
	sid := stageID
	return &audit.Entry{
		ID:       uuid.New(),
		StageID:  &sid,
		Category: CategoryAcceptanceOutcomeRecorded,
	}
}

// b1: a succeeded acceptance stage with NO recorded outcome re-opens to pending,
// writes an acceptance_reopened audit entry with prior_state=succeeded, and
// leaves the stage pending (no orchestrator wired → the handoff is skipped).
func TestRetryStage_AcceptanceReopen_HappyPath(t *testing.T) {
	s, repo, au := reopenRetryServer(t)
	stage := seedSucceededAcceptanceStage(repo, run.StateRunning)

	w := postRetry(t, s, stage.ID)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var body stageResponse
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if body.State != string(run.StageStatePending) {
		t.Errorf("body.State = %q, want pending after reopen", body.State)
	}
	if len(au.appended) != 1 || au.appended[0].Category != CategoryAcceptanceReopened {
		t.Fatalf("audit chain = %+v, want one acceptance_reopened entry", au.appended)
	}
	var payload map[string]any
	if err := json.Unmarshal(au.appended[0].Payload, &payload); err != nil {
		t.Fatalf("unmarshal audit payload: %v", err)
	}
	if payload["prior_state"] != string(run.StageStateSucceeded) {
		t.Errorf("payload.prior_state = %v, want succeeded", payload["prior_state"])
	}
	if payload["stage_id"] != stage.ID.String() {
		t.Errorf("payload.stage_id = %v, want %s", payload["stage_id"], stage.ID)
	}
	if got := payload["reason"]; got != "acceptance stage settled succeeded with no recorded outcome; operator re-opened for a re-run" {
		t.Errorf("missing outcome audit reason = %q", got)
	}
}

// b1b: with an orchestrator wired, the reopen hands off to it — the reopened
// pending acceptance stage walks pending → dispatched (the agent dispatch path;
// fireDispatch no-ops with no GitHub client) and the response reflects the
// POST-advance GetStage refresh (dispatched), not the intermediate pending
// state. This is the recovery behavior b1 leaves untested by running with no
// orchestrator: both the Orchestrator.Advance call and the dec.Stage = updated
// refresh only execute when an orchestrator is present.
func TestRetryStage_AcceptanceReopen_OrchestratorAdvances(t *testing.T) {
	repo := newApprovalRunRepo()
	au := &reopenAuditFake{approvalAuditFake: newApprovalAuditFake()}
	s := New(Config{
		Addr:         "127.0.0.1:0",
		RunRepo:      repo,
		AuditRepo:    au,
		ApprovalRepo: newFakeApprovalRepo(),
		// No GitHub: the agent dispatch's workflow_dispatch is skipped, but the
		// pending → dispatched state transition still happens.
		Orchestrator: &orchestrator.Orchestrator{Runs: repo},
	})
	stage := seedSucceededAcceptanceStage(repo, run.StateRunning)

	w := postRetry(t, s, stage.ID)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var body stageResponse
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	// The orchestrator advanced the reopened stage; the response reflects the
	// post-advance refresh. Without the Advance handoff OR the GetStage
	// re-fetch, this would still read pending.
	if body.State != string(run.StageStateDispatched) {
		t.Errorf("body.State = %q, want dispatched (orchestrator advance + post-advance refresh)", body.State)
	}
	// The stage genuinely moved in the repo, not just in the response.
	if got, _ := repo.GetStage(context.Background(), stage.ID); got.State != run.StageStateDispatched {
		t.Errorf("stage state = %q, want dispatched after orchestrator advance", got.State)
	}
	// The acceptance_reopened audit entry is still written (audit-first, before
	// the handoff).
	if len(au.appended) != 1 || au.appended[0].Category != CategoryAcceptanceReopened {
		t.Fatalf("audit chain = %+v, want one acceptance_reopened entry", au.appended)
	}
}

// b2: a headless verdict with no unshipped marker → 422 retry_not_applicable,
// no transition and no reopen audit write.
func TestRetryStage_AcceptanceReopen_VerdictRecorded_422(t *testing.T) {
	s, repo, au := reopenRetryServer(t)
	stage := seedSucceededAcceptanceStage(repo, run.StateRunning)
	au.byCategory = map[string][]*audit.Entry{
		CategoryAcceptanceOutcomeRecorded: {acceptanceOutcomeEntryFor(stage.ID)},
	}

	w := postRetry(t, s, stage.ID)

	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422:\n%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "retry_not_applicable") {
		t.Errorf("body missing retry_not_applicable:\n%s", w.Body.String())
	}
	if got, _ := repo.GetStage(context.Background(), stage.ID); got.State != run.StageStateSucceeded {
		t.Errorf("stage state = %q, want unchanged succeeded", got.State)
	}
	if len(au.appended) != 0 {
		t.Errorf("audit chain = %+v, want no write on the 422 refusal", au.appended)
	}
}

// b2b: an acceptance_outcome_recorded entry for a DIFFERENT stage does NOT block
// the reopen — the guard filters by stage id (locks the StageID membership
// check, not a bare category-non-empty check).
func TestRetryStage_AcceptanceReopen_OtherStageOutcome_Reopens(t *testing.T) {
	s, repo, au := reopenRetryServer(t)
	stage := seedSucceededAcceptanceStage(repo, run.StateRunning)
	au.byCategory = map[string][]*audit.Entry{
		CategoryAcceptanceOutcomeRecorded: {acceptanceOutcomeEntryFor(uuid.New())},
	}

	w := postRetry(t, s, stage.ID)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (other-stage outcome must not block):\n%s", w.Code, w.Body.String())
	}
	if len(au.appended) != 1 || au.appended[0].Category != CategoryAcceptanceReopened {
		t.Fatalf("audit chain = %+v, want one acceptance_reopened entry", au.appended)
	}
}

// acceptanceSkipMarkerEntryFor builds a stage-scoped
// acceptance_skipped_out_of_scope audit entry — the E38.3 / #1877 marker the
// retry backstop checks when no verdict is recorded.
func acceptanceSkipMarkerEntryFor(stageID uuid.UUID) *audit.Entry {
	sid := stageID
	return &audit.Entry{
		ID:       uuid.New(),
		StageID:  &sid,
		Category: CategoryAcceptanceSkippedOutOfScope,
	}
}

// b2c (E38.3 / #1877): a no-verdict acceptance stage that carries a stage-scoped
// acceptance_skipped_out_of_scope marker → 422 retry_not_applicable, no
// transition, no audit write. The skip is a terminal disposition; a reopen would
// re-fire the same skip forever, so the backstop refuses even though no verdict
// exists (the #1567 outcome-unknown reopen would otherwise admit here).
func TestRetryStage_AcceptanceReopen_SkipMarker_422(t *testing.T) {
	s, repo, au := reopenRetryServer(t)
	stage := seedSucceededAcceptanceStage(repo, run.StateRunning)
	au.byCategory = map[string][]*audit.Entry{
		CategoryAcceptanceSkippedOutOfScope: {acceptanceSkipMarkerEntryFor(stage.ID)},
	}

	w := postRetry(t, s, stage.ID)

	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422:\n%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "retry_not_applicable") {
		t.Errorf("body missing retry_not_applicable:\n%s", w.Body.String())
	}
	if got, _ := repo.GetStage(context.Background(), stage.ID); got.State != run.StageStateSucceeded {
		t.Errorf("stage state = %q, want unchanged succeeded (skip is terminal, no reopen)", got.State)
	}
	if len(au.appended) != 0 {
		t.Errorf("audit chain = %+v, want no write on the 422 refusal", au.appended)
	}
}

// b2d: a skip-marker for a DIFFERENT stage does NOT block the reopen — the
// backstop filters by stage id (mirrors the outcome-entry stage scoping, and
// pins that the no-marker path still admits the #1567 outcome-unknown reopen).
func TestRetryStage_AcceptanceReopen_SkipMarkerOtherStage_Reopens(t *testing.T) {
	s, repo, au := reopenRetryServer(t)
	stage := seedSucceededAcceptanceStage(repo, run.StateRunning)
	au.byCategory = map[string][]*audit.Entry{
		CategoryAcceptanceSkippedOutOfScope: {acceptanceSkipMarkerEntryFor(uuid.New())},
	}

	w := postRetry(t, s, stage.ID)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (other-stage skip marker must not block):\n%s", w.Code, w.Body.String())
	}
	if len(au.appended) != 1 || au.appended[0].Category != CategoryAcceptanceReopened {
		t.Fatalf("audit chain = %+v, want one acceptance_reopened entry", au.appended)
	}
}

// b2e: the verdict read succeeds (no verdict) but the skip-marker category read
// errors → 500, no transition. Fail closed: never reopen when the skip-marker
// evidence is unknown. Uses catErr to fail ONLY the skip-marker read.
func TestRetryStage_AcceptanceReopen_SkipMarkerReadError_500(t *testing.T) {
	s, repo, au := reopenRetryServer(t)
	stage := seedSucceededAcceptanceStage(repo, run.StateRunning)
	au.catErr = map[string]error{CategoryAcceptanceSkippedOutOfScope: errors.New("skip-marker read down")}

	w := postRetry(t, s, stage.ID)

	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500:\n%s", w.Code, w.Body.String())
	}
	if got, _ := repo.GetStage(context.Background(), stage.ID); got.State != run.StageStateSucceeded {
		t.Errorf("stage state = %q, want unchanged succeeded (fail closed)", got.State)
	}
	if len(au.appended) != 0 {
		t.Errorf("audit chain = %+v, want no write on the 500 fail-closed path", au.appended)
	}
}

// b3: an mcp:run:* subject (agent) token invoking the reopen → 403
// agent_token_forbidden (operator-only verb).
func TestRetryStage_AcceptanceReopen_AgentTokenForbidden(t *testing.T) {
	s, repo, au := reopenRetryServer(t)
	stage := seedSucceededAcceptanceStage(repo, run.StateRunning)

	w := postRetryMCP(t, s, stage.ID, stage.RunID) // mcp:run:<runID> subject

	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403:\n%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "agent_token_forbidden") {
		t.Errorf("body missing agent_token_forbidden:\n%s", w.Body.String())
	}
	if len(au.appended) != 0 {
		t.Errorf("audit chain = %+v, want no write on the 403 refusal", au.appended)
	}
}

func TestRetryStage_AcceptanceReopen_DelegatedRefused(t *testing.T) {
	s, repo, au := reopenRetryServer(t)
	stage := seedSucceededAcceptanceStage(repo, run.StateRunning)

	w := postRetryBody(t, s, stage.ID, `{"delegated":true}`)

	body := decodeErrorEnvelope(t, w)
	if w.Code != http.StatusForbidden || body.Code != "delegation_not_configured" || !strings.Contains(body.Message, "cannot be delegated") {
		t.Fatalf("status = %d, want the 403 of the re-open itself:\n%s", w.Code, w.Body.String())
	}
	if stage.State != run.StageStateSucceeded || len(au.appended) != 0 {
		t.Fatalf("refusal changed something: stage %s, audit %+v", stage.State, au.appended)
	}
}

// b4: an audit ListForRunByCategory error → 500, no transition (fail closed on
// unknown evidence state — never reopen when we can't prove the stage is
// outcome-less).
func TestRetryStage_AcceptanceReopen_AuditListError_500(t *testing.T) {
	s, repo, au := reopenRetryServer(t)
	stage := seedSucceededAcceptanceStage(repo, run.StateRunning)
	au.byCategoryErr = errors.New("audit read down")

	w := postRetry(t, s, stage.ID)

	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500:\n%s", w.Code, w.Body.String())
	}
	if got, _ := repo.GetStage(context.Background(), stage.ID); got.State != run.StageStateSucceeded {
		t.Errorf("stage state = %q, want unchanged succeeded (fail closed)", got.State)
	}
	if len(au.appended) != 0 {
		t.Errorf("audit chain = %+v, want no write on the 500 fail-closed path", au.appended)
	}
}

// b5: a terminal run makes run.ReopenAcceptanceStage refuse with
// ErrAcceptanceReopenNotApplicable → 422.
func TestRetryStage_AcceptanceReopen_TerminalRun_422(t *testing.T) {
	s, repo, _ := reopenRetryServer(t)
	stage := seedSucceededAcceptanceStage(repo, run.StateSucceeded) // terminal run

	w := postRetry(t, s, stage.ID)

	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422:\n%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "retry_not_applicable") {
		t.Errorf("body missing retry_not_applicable:\n%s", w.Body.String())
	}
}

// b5b: a non-sentinel error from run.ReopenAcceptanceStage (here a
// TransitionStage failure) maps to 500, not 422 — only
// ErrAcceptanceReopenNotApplicable is a 422; any other reopen error surfaces
// as internal_error without a transition.
func TestRetryStage_AcceptanceReopen_ReopenError_500(t *testing.T) {
	s, repo, au := reopenRetryServer(t)
	stage := seedSucceededAcceptanceStage(repo, run.StateRunning)
	repo.transitionErr = errors.New("transition boom")

	w := postRetry(t, s, stage.ID)

	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500:\n%s", w.Code, w.Body.String())
	}
	if len(au.appended) != 0 {
		t.Errorf("audit chain = %+v, want no write when the reopen errored", au.appended)
	}
}

// --- Option C: head-aware retry admit (#1682) ---

// C1: a verdict recorded against a STALE head (recorded head != run's current
// head, because a fix-up push landed a new commit) ADMITS the re-open, on
// Option C's own logic — constructed by seeding the stale-head state directly
// (recorded H1, current head H2), NOT via a pre-reopen timing window that
// Option A would have closed (binding condition 3).
func TestRetryStage_AcceptanceReopen_StaleHead_Admits(t *testing.T) {
	s, repo, au := reopenRetryServer(t)
	stage := seedSucceededAcceptanceStage(repo, run.StateRunning)
	au.byCategory = map[string][]*audit.Entry{
		CategoryAcceptanceOutcomeRecorded: {acceptanceOutcomeEntryWithHead(stage.ID, "H1oldhead")},
		// A fix-up pushed a NEW head after the verdict — the run's current head.
		"fixup_pushed": {headReportEntry("fixup_pushed", "H2newhead", 5)},
	}

	w := postRetry(t, s, stage.ID)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (stale-head verdict admits):\n%s", w.Code, w.Body.String())
	}
	if got, _ := repo.GetStage(context.Background(), stage.ID); got.State != run.StageStatePending {
		t.Errorf("stage state = %q, want pending after stale-head reopen", got.State)
	}
	if len(au.appended) != 1 || au.appended[0].Category != CategoryAcceptanceReopened {
		t.Fatalf("audit chain = %+v, want one acceptance_reopened entry", au.appended)
	}
}

// C2: a verdict recorded against the run's CURRENT head (recorded == current)
// keeps the 422 — the verdict still corresponds to the head, so deterministic
// triage owns it, not a re-open.
func TestRetryStage_AcceptanceReopen_CurrentHead_422(t *testing.T) {
	s, repo, au := reopenRetryServer(t)
	stage := seedSucceededAcceptanceStage(repo, run.StateRunning)
	au.byCategory = map[string][]*audit.Entry{
		CategoryAcceptanceOutcomeRecorded: {acceptanceOutcomeEntryWithHead(stage.ID, "H1same")},
		"pull_request_opened":             {headReportEntry("pull_request_opened", "H1same", 1)},
	}

	w := postRetry(t, s, stage.ID)

	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422 (verdict matches current head):\n%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "retry_not_applicable") {
		t.Errorf("body missing retry_not_applicable:\n%s", w.Body.String())
	}
	if len(au.appended) != 0 {
		t.Errorf("audit chain = %+v, want no write on the 422", au.appended)
	}
}

// C3: a verdict with NO head_sha (a pre-#1682 record) fails closed to the 422
// even when a current head resolves — an empty recorded head cannot prove
// staleness, so the conservative refusal holds.
func TestRetryStage_AcceptanceReopen_NoRecordedHead_422(t *testing.T) {
	s, repo, au := reopenRetryServer(t)
	stage := seedSucceededAcceptanceStage(repo, run.StateRunning)
	au.byCategory = map[string][]*audit.Entry{
		CategoryAcceptanceOutcomeRecorded: {acceptanceOutcomeEntryFor(stage.ID)}, // no head_sha payload
		"fixup_pushed":                    {headReportEntry("fixup_pushed", "H2newhead", 5)},
	}

	w := postRetry(t, s, stage.ID)

	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422 (empty recorded head fails closed):\n%s", w.Code, w.Body.String())
	}
	if len(au.appended) != 0 {
		t.Errorf("audit chain = %+v, want no write on the 422", au.appended)
	}
}

// C4: a verdict with a recorded head but NO resolvable current head (no
// head-report entries) fails closed to the 422 — an unresolvable current head
// cannot prove staleness.
func TestRetryStage_AcceptanceReopen_CurrentHeadUnresolvable_422(t *testing.T) {
	s, repo, au := reopenRetryServer(t)
	stage := seedSucceededAcceptanceStage(repo, run.StateRunning)
	au.byCategory = map[string][]*audit.Entry{
		CategoryAcceptanceOutcomeRecorded: {acceptanceOutcomeEntryWithHead(stage.ID, "H1oldhead")},
		// No fixup_pushed / child_pushed / pull_request_opened entries seeded.
	}

	w := postRetry(t, s, stage.ID)

	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422 (current head unresolvable fails closed):\n%s", w.Code, w.Body.String())
	}
	if len(au.appended) != 0 {
		t.Errorf("audit chain = %+v, want no write on the 422", au.appended)
	}
}

// C5: a read error resolving the CURRENT head (the outcome read succeeds, but a
// head-category read errors) surfaces as 500 — never a spurious admit on an
// unreadable head.
func TestRetryStage_AcceptanceReopen_CurrentHeadReadError_500(t *testing.T) {
	s, repo, au := reopenRetryServer(t)
	stage := seedSucceededAcceptanceStage(repo, run.StateRunning)
	au.byCategory = map[string][]*audit.Entry{
		CategoryAcceptanceOutcomeRecorded: {acceptanceOutcomeEntryWithHead(stage.ID, "H1oldhead")},
	}
	au.catErr = map[string]error{"fixup_pushed": errors.New("head read down")}

	w := postRetry(t, s, stage.ID)

	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500 (head read error):\n%s", w.Code, w.Body.String())
	}
	if got, _ := repo.GetStage(context.Background(), stage.ID); got.State != run.StageStateSucceeded {
		t.Errorf("stage state = %q, want unchanged succeeded (fail closed)", got.State)
	}
	if len(au.appended) != 0 {
		t.Errorf("audit chain = %+v, want no write on the 500", au.appended)
	}
}

// b6: a SUCCEEDED non-acceptance stage is NOT caught by the reopen branch — it
// falls through to run.RetryStage and 422s (failed-stages-only invariant intact).
func TestRetryStage_SucceededNonAcceptance_Still422(t *testing.T) {
	s, repo, _ := retryServer(t)
	stage := repo.seedStage(run.StageStateSucceeded) // Type=plan, succeeded

	w := postRetry(t, s, stage.ID)

	if w.Code != http.StatusUnprocessableEntity {
		t.Errorf("status = %d, want 422 (non-acceptance succeeded stage rides the retry path):\n%s", w.Code, w.Body.String())
	}
}

// --- #3593: retry supersedes the prior review round's open concerns --------

// (concernState lives in revise_test.go — reused here.)

// TestRetryStage_ImplementRetry_SupersedesOpenConcerns is the #3593 done-means
// for the retry-time sweep: retrying a failed implement stage supersedes ONLY
// that stage's OPEN implement-review concerns — a plan-stage concern and an
// implement concern on a DIFFERENT stage are untouched — and the superseded
// rows surface in the gate view's settled[] (with the retry reason) and NOT in
// open[].
func TestRetryStage_ImplementRetry_SupersedesOpenConcerns(t *testing.T) {
	rr := newOrchestratorRepo()
	r := rr.seedRun()
	r.State = run.StateFailed
	implement := rr.seedStage(r.ID, 0, run.StageStateFailed)
	implement.Type = run.StageTypeImplement
	implement.SelfRetryCount = 1 // the retry reason names ordinal 1
	cat := run.FailureC
	reason := "dispatch_watchdog: 70m elapsed"
	implement.FailureCategory = &cat
	implement.FailureReason = &reason

	otherStage := rr.seedStage(r.ID, 1, run.StageStateFailed)
	planStageID := uuid.New()

	cr := newFakeConcernRepo()
	c1 := seedConcernRow(t, cr, r.ID, implement.ID, concern.StageKindImplement, 10, "impl concern 1")
	c2 := seedConcernRow(t, cr, r.ID, implement.ID, concern.StageKindImplement, 10, "impl concern 2")
	c3 := seedConcernRow(t, cr, r.ID, implement.ID, concern.StageKindImplement, 10, "impl concern 3")
	planC := seedConcernRow(t, cr, r.ID, planStageID, concern.StageKindPlan, 5, "plan concern")
	otherC := seedConcernRow(t, cr, r.ID, otherStage.ID, concern.StageKindImplement, 7, "other-stage impl concern")

	au := newApprovalAuditFake()
	s := New(Config{Addr: "127.0.0.1:0", RunRepo: rr, AuditRepo: au, ConcernRepo: cr})

	w := postRetry(t, s, implement.ID)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}

	// The three same-stage implement concerns are superseded with a reason
	// naming the retry ordinal.
	for _, c := range []*concern.Concern{c1, c2, c3} {
		if got := concernState(t, cr, c.ID); got != concern.StateSuperseded {
			t.Errorf("concern %s state = %q, want superseded", c.ID, got)
		}
		if !strings.Contains(c.StateReason, "stage retry (ordinal 1)") {
			t.Errorf("concern %s state_reason = %q, want it to name 'stage retry (ordinal 1)'", c.ID, c.StateReason)
		}
	}
	// The plan-stage and other-stage concerns are untouched.
	if got := concernState(t, cr, planC.ID); got != concern.StateRaised {
		t.Errorf("plan concern state = %q, want raised (untouched)", got)
	}
	if got := concernState(t, cr, otherC.ID); got != concern.StateRaised {
		t.Errorf("other-stage concern state = %q, want raised (untouched)", got)
	}

	// Gate-view surface (constraint E): the three appear in settled[] with the
	// retry reason and are absent from open[].
	resp := decodeGateView(t, callGateView(s, r.ID, concern.StageKindImplement, gateViewReadIdentity()))
	settledIDs := map[uuid.UUID]gateViewSettledConcern{}
	for _, sc := range resp.Settled {
		settledIDs[sc.ID] = sc
	}
	for _, c := range []*concern.Concern{c1, c2, c3} {
		sc, ok := settledIDs[c.ID]
		if !ok {
			t.Errorf("concern %s missing from gate-view settled[]", c.ID)
			continue
		}
		if sc.State != string(concern.StateSuperseded) {
			t.Errorf("gate-view settled state for %s = %q, want superseded", c.ID, sc.State)
		}
		if !strings.Contains(sc.StateReason, "stage retry (ordinal 1)") {
			t.Errorf("gate-view settled state_reason for %s = %q, want the retry reason", c.ID, sc.StateReason)
		}
	}
	for _, oc := range resp.Open {
		if oc.ID == c1.ID || oc.ID == c2.ID || oc.ID == c3.ID {
			t.Errorf("superseded concern %s still present in gate-view open[]", oc.ID)
		}
	}
	// The still-open other-stage implement concern remains in open[].
	foundOther := false
	for _, oc := range resp.Open {
		if oc.ID == otherC.ID {
			foundOther = true
		}
	}
	if !foundOther {
		t.Errorf("other-stage open implement concern %s missing from gate-view open[]", otherC.ID)
	}
}

// TestRetryStage_BOverride_SupersedesOpenConcerns is the override-path twin:
// a {override:true} retry of a category-B implement stage supersedes its open
// implement concerns with the "stage override retry" reason.
func TestRetryStage_BOverride_SupersedesOpenConcerns(t *testing.T) {
	rr := newOrchestratorRepo()
	r := rr.seedRun()
	r.State = run.StateFailed
	implement := rr.seedStage(r.ID, 0, run.StageStateFailed)
	implement.Type = run.StageTypeImplement
	implement.SelfRetryCount = 1
	cat := run.FailureB
	reason := "forbidden_paths: touched .github/workflows"
	implement.FailureCategory = &cat
	implement.FailureReason = &reason

	cr := newFakeConcernRepo()
	c1 := seedConcernRow(t, cr, r.ID, implement.ID, concern.StageKindImplement, 10, "impl concern")

	au := newApprovalAuditFake()
	s := New(Config{Addr: "127.0.0.1:0", RunRepo: rr, AuditRepo: au, ConcernRepo: cr})

	w := postRetryBody(t, s, implement.ID, `{"override":true,"reason":"forbidden path was a generated file; regenerating"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	if got := concernState(t, cr, c1.ID); got != concern.StateSuperseded {
		t.Errorf("concern state = %q, want superseded", got)
	}
	if !strings.Contains(c1.StateReason, "stage override retry (ordinal 1)") {
		t.Errorf("state_reason = %q, want it to name 'stage override retry (ordinal 1)'", c1.StateReason)
	}
}

// TestRetryStage_DTimeoutReopen_LeavesConcernsOpen is the negative gate: a
// D-timeout re-open lands the stage at awaiting_approval (no new tree), so the
// pending-re-open gate is false and NO concern is superseded.
func TestRetryStage_DTimeoutReopen_LeavesConcernsOpen(t *testing.T) {
	rr := newOrchestratorRepo()
	r := rr.seedRun()
	r.State = run.StateFailed
	implement := rr.seedStage(r.ID, 0, run.StageStateFailed)
	implement.Type = run.StageTypeImplement
	implement.SelfRetryCount = 1
	cat := run.FailureD
	reason := "sla_timeout: 5h elapsed (deadline 4h)"
	implement.FailureCategory = &cat
	implement.FailureReason = &reason

	cr := newFakeConcernRepo()
	c1 := seedConcernRow(t, cr, r.ID, implement.ID, concern.StageKindImplement, 10, "impl concern 1")
	c2 := seedConcernRow(t, cr, r.ID, implement.ID, concern.StageKindImplement, 10, "impl concern 2")

	au := newApprovalAuditFake()
	s := New(Config{Addr: "127.0.0.1:0", RunRepo: rr, AuditRepo: au, ConcernRepo: cr})

	w := postRetry(t, s, implement.ID)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var body stageResponse
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if body.State != string(run.StageStateAwaitingApproval) {
		t.Fatalf("stage state = %q, want awaiting_approval (D-timeout re-open)", body.State)
	}
	for _, c := range []*concern.Concern{c1, c2} {
		if got := concernState(t, cr, c.ID); got != concern.StateRaised {
			t.Errorf("concern %s state = %q, want raised (D-timeout supersedes nothing)", c.ID, got)
		}
	}
}

// TestRetryStage_ConcernSupersedeBestEffort proves the supersession is
// best-effort: an ApplyResolution failure leaves the concern open but the retry
// still returns 200 and writes the stage_retried audit row.
func TestRetryStage_ConcernSupersedeBestEffort(t *testing.T) {
	rr := newOrchestratorRepo()
	r := rr.seedRun()
	r.State = run.StateFailed
	implement := rr.seedStage(r.ID, 0, run.StageStateFailed)
	implement.Type = run.StageTypeImplement
	implement.SelfRetryCount = 1
	cat := run.FailureC
	reason := "infra flake"
	implement.FailureCategory = &cat
	implement.FailureReason = &reason

	cr := newFakeConcernRepo()
	c1 := seedConcernRow(t, cr, r.ID, implement.ID, concern.StageKindImplement, 10, "impl concern")
	cr.applyResolutionErr = errors.New("concern store: connection reset")

	au := newApprovalAuditFake()
	s := New(Config{Addr: "127.0.0.1:0", RunRepo: rr, AuditRepo: au, ConcernRepo: cr})

	w := postRetry(t, s, implement.ID)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (supersession is best-effort):\n%s", w.Code, w.Body.String())
	}
	// The concern stays open (ApplyResolution failed) — exactly today's
	// behavior, never worse.
	if got := concernState(t, cr, c1.ID); got != concern.StateRaised {
		t.Errorf("concern state = %q, want raised (ApplyResolution failed)", got)
	}
	// The retry still recorded its intent.
	foundRetry := false
	for _, e := range au.appended {
		if e.Category == CategoryStageRetried {
			foundRetry = true
		}
	}
	if !foundRetry {
		t.Errorf("no stage_retried audit entry written; retry intent lost")
	}
}

// --- E45.86 / #3621: the retry-side resume gate and the discard row ---------

// checkpointRetryAudit serves checkpoint entries to newestPushCheckpoint while
// keeping approvalAuditFake's append capture. The embedded fake's
// ListForRunByCategory ERRORS (which is why every pre-#3621 retry test — the
// #3593 supersede control included — sees checkpointNone and supersedes exactly
// as before); this shadows it for the tests that need a checkpoint.
//
// listErrCategory (#4816), when set, makes ListForRunByCategory ERROR for that
// one category, so a test can drive the retry gate's read-failure arm.
type checkpointRetryAudit struct {
	*approvalAuditFake
	entries         []*audit.Entry
	listErrCategory string
}

func (a *checkpointRetryAudit) ListForRunByCategory(_ context.Context, _ uuid.UUID, category string) ([]*audit.Entry, error) {
	if a.listErrCategory != "" && category == a.listErrCategory {
		return nil, errors.New("audit read down for " + category)
	}
	var out []*audit.Entry
	for _, e := range a.entries {
		if e.Category == category {
			out = append(out, e)
		}
	}
	return out, nil
}

func retryCheckpointEntry(stageID uuid.UUID, category string, seq int64, payload string) *audit.Entry {
	id := stageID
	return &audit.Entry{Sequence: seq, StageID: &id, Category: category, Payload: []byte(payload)}
}

// retryWithCheckpointState drives the REAL retry handler for a failed implement
// stage carrying one open implement-review concern, with the given audit
// entries in the chain. It returns the concern's state after the handler
// returns — READ BACK from the repository, not inferred — plus every appended
// audit entry.
func retryWithCheckpointState(t *testing.T, entries func(stageID uuid.UUID) []*audit.Entry) (concern.State, []audit.ChainAppendParams) {
	t.Helper()
	rr := newOrchestratorRepo()
	r := rr.seedRun()
	r.State = run.StateFailed
	implement := rr.seedStage(r.ID, 0, run.StageStateFailed)
	implement.Type = run.StageTypeImplement
	implement.SelfRetryCount = 1
	cat := run.FailureC
	reason := "commit+push: gitops: push origin: 503"
	implement.FailureCategory = &cat
	implement.FailureReason = &reason

	cr := newFakeConcernRepo()
	c := seedConcernRow(t, cr, r.ID, implement.ID, concern.StageKindImplement, 10, "impl concern")

	base := newApprovalAuditFake()
	au := &checkpointRetryAudit{approvalAuditFake: base, entries: entries(implement.ID)}
	s := New(Config{Addr: "127.0.0.1:0", RunRepo: rr, AuditRepo: au, ConcernRepo: cr})

	w := postRetry(t, s, implement.ID)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	base.mu.Lock()
	defer base.mu.Unlock()
	return concernState(t, cr, c.ID), append([]audit.ChainAppendParams(nil), base.appended...)
}

func retryDiscardRows(appended []audit.ChainAppendParams) []audit.ChainAppendParams {
	var out []audit.ChainAppendParams
	for _, e := range appended {
		if e.Category == "verified_tree_discarded" {
			out = append(out, e)
		}
	}
	return out
}

// TestRetryStage_ResumePending_DoesNotSupersedeConcerns: when the next dispatch
// will RESUME from a held tree, the prior round's concerns still describe the
// tree about to be pushed, so superseding them would delete a live review
// round. The assertion READS THE CONCERN BACK after the handler returns — the
// control's effect is committed state, so error identity would not discriminate.
func TestRetryStage_ResumePending_DoesNotSupersedeConcerns(t *testing.T) {
	for _, kind := range []string{"pr_open", "push"} {
		t.Run(kind, func(t *testing.T) {
			state, appended := retryWithCheckpointState(t, func(sid uuid.UUID) []*audit.Entry {
				cp := `{"push_checkpoint":{"branch":"b","head_sha":"h","base_sha":"base","verified_tree_sha":"tree3621"}}`
				if kind == "push" {
					return []*audit.Entry{
						retryCheckpointEntry(sid, "pull_request_failed", 7, `{"category":"C"}`),
						retryCheckpointEntry(sid, CategoryPushResumeCheckpoint, 8, cp),
					}
				}
				return []*audit.Entry{retryCheckpointEntry(sid, "pull_request_failed", 7, cp)}
			})
			if state != concern.StateRaised {
				t.Errorf("concern state = %q, want raised (a resumable retry must not supersede)", state)
			}
			if rows := retryDiscardRows(appended); len(rows) != 0 {
				t.Errorf("a resumable retry discards nothing, so it must write no verified_tree_discarded row, got %+v", rows)
			}
		})
	}
}

// TestRetry_ReverifyCheckpointKeepsImplementConcerns (E83.80 / #4190): a
// newest verify_resume_checkpoint is a resumable held commit, so the retry
// keeps the prior round's implement-review concerns raised exactly like a push
// checkpoint. Without the category in pushCheckpointCategories the walk sees
// only the checkpoint-less pull_request_failed, the verdict is none, and the
// concern is superseded. The concern is READ BACK after the handler returns.
// No tree is recorded for this kind, so no discard row is written either.
func TestRetry_ReverifyCheckpointKeepsImplementConcerns(t *testing.T) {
	state, appended := retryWithCheckpointState(t, func(sid uuid.UUID) []*audit.Entry {
		return []*audit.Entry{
			retryCheckpointEntry(sid, "pull_request_failed", 7, `{"category":"C","reason":"verify gate failed outside the change"}`),
			retryCheckpointEntry(sid, CategoryVerifyResumeCheckpoint, 8,
				`{"resume_kind":"reverify","push_checkpoint":{"branch":"b","head_sha":"h","base_sha":"base"}}`),
		}
	})
	if state != concern.StateRaised {
		t.Errorf("concern state = %q, want raised (a resumable reverify retry must not supersede)", state)
	}
	if rows := retryDiscardRows(appended); len(rows) != 0 {
		t.Errorf("a reverify checkpoint records no tree, so it must write no verified_tree_discarded row, got %+v", rows)
	}
}

// TestRetryStage_NoResume_SupersedesAndAuditsTheDiscard is the other half: with
// the checkpoint SUPERSEDED, the retry is a full agent re-run, so the concerns
// go with the tree AND exactly one verified_tree_discarded row accounts for it.
func TestRetryStage_NoResume_SupersedesAndAuditsTheDiscard(t *testing.T) {
	state, appended := retryWithCheckpointState(t, func(sid uuid.UUID) []*audit.Entry {
		return []*audit.Entry{
			retryCheckpointEntry(sid, "pull_request_failed", 7,
				`{"push_checkpoint":{"branch":"b","head_sha":"h","base_sha":"base","verified_tree_sha":"tree3621"}}`),
			// A NEWER invalidator: the PR opened, so the checkpoint is stale.
			retryCheckpointEntry(sid, "pull_request_opened", 8, `{}`),
		}
	})
	if state != concern.StateSuperseded {
		t.Errorf("concern state = %q, want superseded (a discarding retry supersedes as before)", state)
	}
	rows := retryDiscardRows(appended)
	if len(rows) != 1 {
		t.Fatalf("want exactly one verified_tree_discarded row, got %d (%+v)", len(rows), appended)
	}
	if !strings.Contains(string(rows[0].Payload), "tree3621") {
		t.Errorf("the discard row must name the tree SHA, got %s", rows[0].Payload)
	}
	if !strings.Contains(string(rows[0].Payload), checkpointSuperseded) {
		t.Errorf("the discard row must name why the resume did not apply, got %s", rows[0].Payload)
	}
}

// TestRetryStage_NoRecordedTree_WritesNoDiscardRow: an ordinary pre-push
// failure recorded no verified tree, so there is nothing to account for and the
// row must be inert — otherwise every routine retry would spam the chain.
func TestRetryStage_NoRecordedTree_WritesNoDiscardRow(t *testing.T) {
	state, appended := retryWithCheckpointState(t, func(sid uuid.UUID) []*audit.Entry {
		return []*audit.Entry{retryCheckpointEntry(sid, "pull_request_failed", 7,
			`{"category":"B","reason":"commit would not compile"}`)}
	})
	if state != concern.StateSuperseded {
		t.Errorf("concern state = %q, want superseded", state)
	}
	if rows := retryDiscardRows(appended); len(rows) != 0 {
		t.Errorf("no recorded verified tree means no discard row, got %+v", rows)
	}
}

// retryRebaseRow is a clean branch_rebased row prior -> merge (#4874).
func retryRebaseRow(seq int64, prior, merge string) *audit.Entry {
	e := fixupWalkCleanRow(seq, prior, merge)
	e.ID = uuid.New()
	return e
}

// TestRetryStage_AcceptanceReopen_RebasedAfterVerdict_Admits: a verdict at S,
// then a clean rebase S -> M. The current head is the acceptance head M, so
// the verdict is stale and the operator retry admits (#4874).
func TestRetryStage_AcceptanceReopen_RebasedAfterVerdict_Admits(t *testing.T) {
	s, repo, au := reopenRetryServer(t)
	stage := seedSucceededAcceptanceStage(repo, run.StateRunning)
	au.byCategory = map[string][]*audit.Entry{
		CategoryAcceptanceOutcomeRecorded: {acceptanceOutcomeEntryWithHead(stage.ID, "S1reportedhead")},
		"pull_request_opened":             {headReportEntry("pull_request_opened", "S1reportedhead", 1)},
		CategoryBranchRebased:             {retryRebaseRow(3, "S1reportedhead", "M1mergecommit")},
	}

	w := postRetry(t, s, stage.ID)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (a verdict recorded before a clean rebase is stale):\n%s", w.Code, w.Body.String())
	}
	if len(au.appended) != 1 || au.appended[0].Category != CategoryAcceptanceReopened {
		t.Fatalf("audit chain = %+v, want one acceptance_reopened entry", au.appended)
	}
}

// TestRetryStage_AcceptanceReopen_VerdictAtRebasedHead_Refuses is the reverse
// pair: a verdict at the merge commit M is current, so the retry keeps the 422.
// The old ledger read (latestRunHeadSHA) would compare M to S and admit.
func TestRetryStage_AcceptanceReopen_VerdictAtRebasedHead_Refuses(t *testing.T) {
	s, repo, au := reopenRetryServer(t)
	stage := seedSucceededAcceptanceStage(repo, run.StateRunning)
	au.byCategory = map[string][]*audit.Entry{
		CategoryAcceptanceOutcomeRecorded: {acceptanceOutcomeEntryWithHead(stage.ID, "M1mergecommit")},
		"pull_request_opened":             {headReportEntry("pull_request_opened", "S1reportedhead", 1)},
		CategoryBranchRebased:             {retryRebaseRow(3, "S1reportedhead", "M1mergecommit")},
	}

	w := postRetry(t, s, stage.ID)

	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422 (the verdict is at the current acceptance head):\n%s", w.Code, w.Body.String())
	}
	if len(au.appended) != 0 {
		t.Errorf("audit chain = %+v, want no write on the 422", au.appended)
	}
}

// retryVerifiedVouchRow is a server-verified operator_commit_vouched row
// prior -> vouched in the writer's shape (#4856), which the acceptance walk
// reads as a head step (#4874).
func retryVerifiedVouchRow(seq int64, prior, vouched string) *audit.Entry {
	e := fixupWalkVerifiedVouchRow(seq, prior, vouched)
	e.ID = uuid.New()
	return e
}

// TestRetryStage_AcceptanceReopen_VerifiedVouchAfterVerdict_Admits: a verdict at
// S, then a verified vouch S -> V. The current acceptance head is V, so the
// verdict is stale and the operator retry admits and re-opens (#4874).
func TestRetryStage_AcceptanceReopen_VerifiedVouchAfterVerdict_Admits(t *testing.T) {
	s, repo, au := reopenRetryServer(t)
	stage := seedSucceededAcceptanceStage(repo, run.StateRunning)
	au.byCategory = map[string][]*audit.Entry{
		CategoryAcceptanceOutcomeRecorded: {acceptanceOutcomeEntryWithHead(stage.ID, "S1reportedhead")},
		"pull_request_opened":             {headReportEntry("pull_request_opened", "S1reportedhead", 1)},
		CategoryOperatorCommitVouched:     {retryVerifiedVouchRow(3, "S1reportedhead", "V1vouchedhead")},
	}

	w := postRetry(t, s, stage.ID)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (a verdict recorded before a verified vouch is stale):\n%s", w.Code, w.Body.String())
	}
	var body stageResponse
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if body.State != string(run.StageStatePending) {
		t.Errorf("body.State = %q, want pending after reopen", body.State)
	}
	if len(au.appended) != 1 || au.appended[0].Category != CategoryAcceptanceReopened {
		t.Fatalf("audit chain = %+v, want one acceptance_reopened entry", au.appended)
	}
}

// TestRetryStage_AcceptanceReopen_UnverifiedVouchAfterVerdict_422: the same
// history with a legacy (membership-only) vouch row. The acceptance head stays
// S, the verdict at S is current, and the retry keeps its 422.
func TestRetryStage_AcceptanceReopen_UnverifiedVouchAfterVerdict_422(t *testing.T) {
	s, repo, au := reopenRetryServer(t)
	stage := seedSucceededAcceptanceStage(repo, run.StateRunning)
	au.byCategory = map[string][]*audit.Entry{
		CategoryAcceptanceOutcomeRecorded: {acceptanceOutcomeEntryWithHead(stage.ID, "S1reportedhead")},
		"pull_request_opened":             {headReportEntry("pull_request_opened", "S1reportedhead", 1)},
		CategoryOperatorCommitVouched:     {func() *audit.Entry { e := fixupWalkLegacyVouchRow(3, "V1vouchedhead"); e.ID = uuid.New(); return e }()},
	}

	w := postRetry(t, s, stage.ID)

	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422 (an unverified vouch does not move the acceptance head):\n%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "retry_not_applicable") {
		t.Errorf("body = %s, want retry_not_applicable", w.Body.String())
	}
	if len(au.appended) != 0 {
		t.Errorf("audit chain = %+v, want no write on the 422", au.appended)
	}
}

// TestRetryStage_AcceptanceReopen_VerdictAtVouchedHead_Refuses: a verdict at the
// verified vouched head V is current, so the retry keeps the 422. The pre-#4874
// walk (no vouch rows) would compare V to S and admit.
func TestRetryStage_AcceptanceReopen_VerdictAtVouchedHead_Refuses(t *testing.T) {
	s, repo, au := reopenRetryServer(t)
	stage := seedSucceededAcceptanceStage(repo, run.StateRunning)
	au.byCategory = map[string][]*audit.Entry{
		CategoryAcceptanceOutcomeRecorded: {acceptanceOutcomeEntryWithHead(stage.ID, "V1vouchedhead")},
		"pull_request_opened":             {headReportEntry("pull_request_opened", "S1reportedhead", 1)},
		CategoryOperatorCommitVouched:     {retryVerifiedVouchRow(3, "S1reportedhead", "V1vouchedhead")},
	}

	w := postRetry(t, s, stage.ID)

	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422 (the verdict is at the current acceptance head):\n%s", w.Code, w.Body.String())
	}
	if len(au.appended) != 0 {
		t.Errorf("audit chain = %+v, want no write on the 422", au.appended)
	}
}

// TestRetryStage_AcceptanceReopen_BaseMergeReadError_500: a read error on
// branch_rebased resolving the current head answers 500, never an admit.
func TestRetryStage_AcceptanceReopen_BaseMergeReadError_500(t *testing.T) {
	s, repo, au := reopenRetryServer(t)
	stage := seedSucceededAcceptanceStage(repo, run.StateRunning)
	au.byCategory = map[string][]*audit.Entry{
		CategoryAcceptanceOutcomeRecorded: {acceptanceOutcomeEntryWithHead(stage.ID, "H1oldhead")},
		"fixup_pushed":                    {headReportEntry("fixup_pushed", "H2newhead", 5)},
	}
	au.catErr = map[string]error{CategoryBranchRebased: errors.New("base-merge read down")}

	w := postRetry(t, s, stage.ID)

	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500 (base-merge read error):\n%s", w.Code, w.Body.String())
	}
	if len(au.appended) != 0 {
		t.Errorf("audit chain = %+v, want no write on the 500", au.appended)
	}
}

// TestRetryStage_AcceptanceReopen_LateIntegrationSeed: a reported head C at
// 20 and a later integration row F2 at 30 make F2 current, so a verdict at C
// admits and a verdict at F2 refuses.
func TestRetryStage_AcceptanceReopen_LateIntegrationSeed(t *testing.T) {
	integrationRow := func(seq int64, sha string) *audit.Entry {
		payload, _ := json.Marshal(map[string]any{"merge_sha": sha})
		return &audit.Entry{ID: uuid.New(), Category: lineageIntegrationCommitCategory, Payload: payload, Sequence: seq}
	}
	for _, tc := range []struct {
		name     string
		verdict  string
		wantCode int
	}{
		{"a verdict at the older reported head admits", "C1reportedhead", http.StatusOK},
		{"a verdict at the late integration head refuses", "F2integration", http.StatusUnprocessableEntity},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, repo, au := reopenRetryServer(t)
			stage := seedSucceededAcceptanceStage(repo, run.StateRunning)
			au.byCategory = map[string][]*audit.Entry{
				CategoryAcceptanceOutcomeRecorded: {acceptanceOutcomeEntryWithHead(stage.ID, tc.verdict)},
				"acceptance_scenarios_pushed":     {headReportEntry("acceptance_scenarios_pushed", "C1reportedhead", 20)},
				lineageIntegrationCommitCategory:  {integrationRow(30, "F2integration")},
			}
			if w := postRetry(t, s, stage.ID); w.Code != tc.wantCode {
				t.Fatalf("status = %d, want %d:\n%s", w.Code, tc.wantCode, w.Body.String())
			}
		})
	}
}

// --- #4816: a retry that replays a live merge-candidate verify-only pass ----

// mcRetryTriggerPayload is a populated stage_merge_candidate_verify_triggered
// payload naming headSHA, with the given fields blanked.
func mcRetryTriggerPayload(t *testing.T, headSHA string, blank ...string) string {
	t.Helper()
	tr := mergeCandidateVerifyTrigger{
		Branch: "fishhawk/run-4816", BaseRef: "main", ExpectedHeadSHA: headSHA,
		Cause: mergeCandidateCauseBaseAdvance, VerifyCommand: "scripts/test verify", PriorState: "succeeded",
	}
	for _, f := range blank {
		switch f {
		case "verify_command":
			tr.VerifyCommand = ""
		default:
			t.Fatalf("unknown blank field %q", f)
		}
	}
	b, err := json.Marshal(tr)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// triggerRetryResult is what retryWithTriggerState returns: the concern state
// READ BACK after the call, every appended audit entry, the server (so the
// test can resolve the trigger the prompt would serve) and the retried stage.
type triggerRetryResult struct {
	state    concern.State
	appended []audit.ChainAppendParams
	s        *Server
	stage    *run.Stage
}

// retryWithTriggerState is retryWithCheckpointState's #4816 sibling: the same
// failed implement stage with one open implement-review concern, retried
// through the REAL POST /v0/stages/{stage_id}/retry handler (or, with
// override, through retryStageAs as a category-B override), with the given
// chain and an optional ListForRunByCategory failure.
func retryWithTriggerState(t *testing.T, override bool, listErrCategory string, entries func(stageID uuid.UUID) []*audit.Entry) triggerRetryResult {
	t.Helper()
	rr := newOrchestratorRepo()
	r := rr.seedRun()
	r.State = run.StateFailed
	implement := rr.seedStage(r.ID, 0, run.StageStateFailed)
	implement.Type = run.StageTypeImplement
	implement.SelfRetryCount = 1
	cat := run.FailureC
	reason := "runner_lost"
	if override {
		cat = run.FailureB
		reason = "policy gate refused the diff"
	}
	implement.FailureCategory = &cat
	implement.FailureReason = &reason

	cr := newFakeConcernRepo()
	c := seedConcernRow(t, cr, r.ID, implement.ID, concern.StageKindImplement, 10, "impl concern")

	base := newApprovalAuditFake()
	au := &checkpointRetryAudit{approvalAuditFake: base, entries: entries(implement.ID), listErrCategory: listErrCategory}
	s := New(Config{Addr: "127.0.0.1:0", RunRepo: rr, AuditRepo: au, ConcernRepo: cr})

	if override {
		id := Identity{Subject: "operator@example.test", TokenID: "tok-4816", Scopes: []string{"write:stages"}}
		got, err := s.retryStageAs(context.Background(), id, retryActionParams{
			StageID: implement.ID, Override: true, OverrideReason: "the gate refusal was a policy misfire",
		})
		if err != nil {
			t.Fatalf("retryStageAs override: %v", err)
		}
		if got == nil || got.State != run.StageStatePending {
			t.Fatalf("override retry re-opened to %+v, want pending", got)
		}
	} else if w := postRetry(t, s, implement.ID); w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	base.mu.Lock()
	appended := append([]audit.ChainAppendParams(nil), base.appended...)
	base.mu.Unlock()
	return triggerRetryResult{state: concernState(t, cr, c.ID), appended: appended, s: s, stage: implement}
}

// retryReceipt decodes the single appended receipt row of category.
func retryReceipt(t *testing.T, appended []audit.ChainAppendParams, category string) map[string]any {
	t.Helper()
	var rows []audit.ChainAppendParams
	for _, e := range appended {
		if e.Category == category {
			rows = append(rows, e)
		}
	}
	if len(rows) != 1 {
		t.Fatalf("want exactly one %s receipt, got %d (%+v)", category, len(rows), appended)
	}
	var p map[string]any
	if err := json.Unmarshal(rows[0].Payload, &p); err != nil {
		t.Fatal(err)
	}
	return p
}

// TestRetryStage_LiveMergeCandidateTrigger_KeepsImplementConcerns (#4816 H1,
// N5): a retry whose stage still carries a LIVE merge-candidate verify trigger
// replays the same verify-only pass, so it keeps the prior round's concerns
// raised, writes no verified_tree_discarded row, records
// replay_kept_reviewed_tree: true on its stage_retried receipt, and leaves the
// trigger resolvable for the prompt. A consumed, half-populated or unreadable
// trigger keeps today's supersede with the key ABSENT. Every row carries
// explicit distinct sequences; the concern is READ BACK after the handler
// returns.
func TestRetryStage_LiveMergeCandidateTrigger_KeepsImplementConcerns(t *testing.T) {
	const head = "a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1"
	cases := []struct {
		name            string
		listErrCategory string
		entries         func(t *testing.T, sid uuid.UUID) []*audit.Entry
		wantKept        bool
		wantDiscardRows int
	}{
		{name: "(i) live trigger, no push checkpoint -> kept", wantKept: true,
			entries: func(t *testing.T, sid uuid.UUID) []*audit.Entry {
				return []*audit.Entry{retryCheckpointEntry(sid, CategoryStageMergeCandidateVerifyTriggered, 7, mcRetryTriggerPayload(t, head))}
			}},
		{name: "(ii) live trigger + an invalidated recorded tree -> kept, no discard row", wantKept: true,
			entries: func(t *testing.T, sid uuid.UUID) []*audit.Entry {
				return []*audit.Entry{
					retryCheckpointEntry(sid, "pull_request_failed", 3,
						`{"push_checkpoint":{"branch":"b","head_sha":"h","base_sha":"base","verified_tree_sha":"tree4816"}}`),
					retryCheckpointEntry(sid, "pull_request_opened", 4, `{}`),
					retryCheckpointEntry(sid, CategoryStageMergeCandidateVerifyTriggered, 7, mcRetryTriggerPayload(t, head)),
				}
			}},
		{name: "(iii) trigger consumed by merge_candidate_verified -> superseded", wantKept: false,
			entries: func(t *testing.T, sid uuid.UUID) []*audit.Entry {
				return []*audit.Entry{
					retryCheckpointEntry(sid, CategoryStageMergeCandidateVerifyTriggered, 7, mcRetryTriggerPayload(t, head)),
					retryCheckpointEntry(sid, CategoryMergeCandidateVerified, 8, `{"result":"passed"}`),
				}
			}},
		{name: "(iv) half-populated newest trigger -> superseded (fail-safe)", wantKept: false,
			entries: func(t *testing.T, sid uuid.UUID) []*audit.Entry {
				return []*audit.Entry{retryCheckpointEntry(sid, CategoryStageMergeCandidateVerifyTriggered, 7, mcRetryTriggerPayload(t, head, "verify_command"))}
			}},
		{name: "(v) trigger read error -> superseded (fail-safe)", wantKept: false, listErrCategory: CategoryStageMergeCandidateVerifyTriggered,
			entries: func(t *testing.T, sid uuid.UUID) []*audit.Entry {
				return []*audit.Entry{retryCheckpointEntry(sid, CategoryStageMergeCandidateVerifyTriggered, 7, mcRetryTriggerPayload(t, head))}
			}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := retryWithTriggerState(t, false, tc.listErrCategory, func(sid uuid.UUID) []*audit.Entry { return tc.entries(t, sid) })
			receipt := retryReceipt(t, res.appended, CategoryStageRetried)
			discard := retryDiscardRows(res.appended)
			if tc.wantKept {
				if res.state != concern.StateRaised {
					t.Errorf("concern state = %q, want raised (a verify-only replay keeps the reviewed tree)", res.state)
				}
				if len(discard) != 0 {
					t.Errorf("a verify-only replay discards nothing, so it must write no verified_tree_discarded row, got %+v", discard)
				}
				if receipt["replay_kept_reviewed_tree"] != true {
					t.Errorf("stage_retried receipt = %v, want replay_kept_reviewed_tree true", receipt)
				}
				tr := res.s.resolveMergeCandidateVerifyTrigger(context.Background(), res.stage.RunID, res.stage.ID)
				if tr == nil || tr.ExpectedHeadSHA != head {
					t.Errorf("resolveMergeCandidateVerifyTrigger = %+v, want the live trigger naming %s (the replay is still served)", tr, head)
				}
				return
			}
			if res.state != concern.StateSuperseded {
				t.Errorf("concern state = %q, want superseded (no live pass: a plain re-implement)", res.state)
			}
			if _, ok := receipt["replay_kept_reviewed_tree"]; ok {
				t.Errorf("stage_retried receipt = %v, want NO replay_kept_reviewed_tree key", receipt)
			}
		})
	}
}

// TestRetryStage_OverrideRetry_LiveMergeCandidateTrigger_KeepsConcerns
// (#4816): the gate keys on the live trigger, not the retry kind, so an
// audited category-B override retry of a live pass keeps the concerns too and
// records the decision on its stage_override_retried receipt.
func TestRetryStage_OverrideRetry_LiveMergeCandidateTrigger_KeepsConcerns(t *testing.T) {
	const head = "b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2"
	res := retryWithTriggerState(t, true, "", func(sid uuid.UUID) []*audit.Entry {
		return []*audit.Entry{retryCheckpointEntry(sid, CategoryStageMergeCandidateVerifyTriggered, 7, mcRetryTriggerPayload(t, head))}
	})
	if res.state != concern.StateRaised {
		t.Errorf("concern state = %q, want raised (an override replay of a live pass keeps the reviewed tree)", res.state)
	}
	if rows := retryDiscardRows(res.appended); len(rows) != 0 {
		t.Errorf("want no verified_tree_discarded row, got %+v", rows)
	}
	receipt := retryReceipt(t, res.appended, CategoryStageOverrideRetried)
	if receipt["replay_kept_reviewed_tree"] != true {
		t.Errorf("stage_override_retried receipt = %v, want replay_kept_reviewed_tree true", receipt)
	}
}

// TestRetryReplaysLiveMergeCandidatePass_Preconditions pins the gate's guard
// (#4816): with the SAME live trigger on the chain, only an implement stage
// re-opened to pending replays the pass; a nil stage, another stage type, a
// non-pending re-open (the D-timeout awaiting_approval arm) and an unwired
// AuditRepo answer false.
func TestRetryReplaysLiveMergeCandidatePass_Preconditions(t *testing.T) {
	stageID, runID := uuid.New(), uuid.New()
	au := &checkpointRetryAudit{approvalAuditFake: newApprovalAuditFake(), entries: []*audit.Entry{
		retryCheckpointEntry(stageID, CategoryStageMergeCandidateVerifyTriggered, 7, mcRetryTriggerPayload(t, "c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3")),
	}}
	s := New(Config{Addr: "127.0.0.1:0", RunRepo: newOrchestratorRepo(), AuditRepo: au})
	stage := func(typ run.StageType, state run.StageState) *run.Stage {
		return &run.Stage{ID: stageID, RunID: runID, Type: typ, State: state}
	}
	if !s.retryReplaysLiveMergeCandidatePass(context.Background(), stage(run.StageTypeImplement, run.StageStatePending)) {
		t.Fatal("implement re-opened to pending with a live trigger: want true")
	}
	for name, st := range map[string]*run.Stage{
		"nil stage":                     nil,
		"acceptance pending":            stage(run.StageTypeAcceptance, run.StageStatePending),
		"implement awaiting_approval":   stage(run.StageTypeImplement, run.StageStateAwaitingApproval),
		"implement awaiting_children":   stage(run.StageTypeImplement, run.StageStateAwaitingChildren),
		"review pending (another type)": stage(run.StageTypeReview, run.StageStatePending),
	} {
		if s.retryReplaysLiveMergeCandidatePass(context.Background(), st) {
			t.Errorf("%s: want false", name)
		}
	}
	unwired := New(Config{Addr: "127.0.0.1:0", RunRepo: newOrchestratorRepo()})
	if unwired.retryReplaysLiveMergeCandidatePass(context.Background(), stage(run.StageTypeImplement, run.StageStatePending)) {
		t.Error("nil AuditRepo: want false")
	}
}

// assertAcceptanceRetryResult observes both the committed state and audit
// append after the response, including when the response status is wrong.
func assertAcceptanceRetryResult(t *testing.T, w *httptest.ResponseRecorder, repo *approvalRunRepo, au *reopenAuditFake, stageID uuid.UUID, status int, code, reason string) {
	t.Helper()
	if w.Code != status {
		t.Errorf("retry status = %d, want %d: %s", w.Code, status, w.Body)
	} else if code != "" {
		if got := decodeErrorCode(t, w); got != code {
			t.Errorf("retry code = %q, want %q", got, code)
		}
	}

	wantState, wantReopens := run.StageStateSucceeded, 0
	if status == http.StatusOK {
		wantState, wantReopens = run.StageStatePending, 1
	}
	stage, err := repo.GetStage(context.Background(), stageID)
	if err != nil {
		t.Errorf("get stage after retry: %v", err)
	} else if stage.State != wantState {
		t.Errorf("stage state = %q, want %q", stage.State, wantState)
	}
	if len(au.appended) != wantReopens {
		t.Errorf("new audit rows = %d, want %d", len(au.appended), wantReopens)
	}
	if wantReopens == 1 && len(au.appended) == 1 {
		row := au.appended[0]
		if row.Category != CategoryAcceptanceReopened || row.StageID == nil || *row.StageID != stageID {
			t.Errorf("audit row = %+v, want stage-scoped acceptance_reopened", row)
		}
		var payload map[string]any
		if err := json.Unmarshal(row.Payload, &payload); err != nil {
			t.Errorf("decode reopen payload: %v", err)
		}
		if len(payload) != 3 || payload["stage_id"] != stageID.String() ||
			payload["prior_state"] != string(run.StageStateSucceeded) || payload["reason"] != reason {
			t.Errorf("audit payload = %+v, want stage_id, prior_state=succeeded and reason %q", payload, reason)
		}
	}
}

func TestRetryStage_AcceptanceReopen_Corpus(t *testing.T) {
	const f, s2, g = ahF, ahC, ahV
	const advanceReason = "recorded acceptance head differs from the verdict's validated head; operator re-opened for a re-run"
	for _, tc := range []struct {
		name    string
		admit   bool
		readErr string
	}{
		{name: "own_after"},
		{name: "missing_prior"},
		{name: "newest_outcome_missing_head"},
		{name: "other_stage", admit: true},
		{name: "nil_stage", admit: true},
		{name: "before_latest_verdict", admit: true},
		{name: "equal_sequence", admit: true},
		{name: "different_category", admit: true},
		{name: "fixup_before_report", admit: true},
		{name: "fixup_after_report", admit: true},
		{name: "rebase_from_s2", admit: true},
		{name: "verified_vouch_from_s2", admit: true},
		{name: "corpus_read_error", readErr: CategoryAcceptanceScenariosPushed},
		{name: "integration_read_error", readErr: lineageIntegrationCommitCategory},
		{name: "rebase_read_error", readErr: CategoryBranchRebased},
		{name: "reset_read_error", readErr: CategoryBranchReset},
		{name: "vouch_read_error", readErr: CategoryOperatorCommitVouched},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, repo, au := reopenRetryServer(t)
			stage := seedSucceededAcceptanceStage(repo, run.StateRunning)
			foreign := uuid.New()
			verdict := func(seq int64, id uuid.UUID, head string) *audit.Entry {
				e := acceptanceOutcomeEntryWithHead(id, head)
				e.Sequence = seq
				return e
			}
			corpus := &audit.Entry{
				Category: CategoryAcceptanceScenariosPushed, StageID: &stage.ID, Sequence: 30,
				Payload: []byte(`{"head_sha":"` + s2 + `","base_sha":"` + f + `","stage_id":"` + stage.ID.String() + `"}`),
			}
			au.byCategory = map[string][]*audit.Entry{
				CategoryAcceptanceOutcomeRecorded: {verdict(20, stage.ID, f)},
				"pull_request_opened":             {headReportEntry("pull_request_opened", f, 10)},
			}
			switch tc.name {
			case "own_after":
				au.byCategory[CategoryAcceptanceOutcomeRecorded] = []*audit.Entry{
					verdict(70, foreign, ahX), verdict(20, stage.ID, f), verdict(15, stage.ID, g),
				}
			case "missing_prior":
				delete(au.byCategory, "pull_request_opened")
			case "newest_outcome_missing_head":
				headless := acceptanceOutcomeEntryFor(stage.ID)
				headless.Sequence = 40
				au.byCategory[CategoryAcceptanceOutcomeRecorded] = []*audit.Entry{headless, verdict(20, stage.ID, g)}
			case "other_stage":
				corpus.StageID = &foreign
			case "nil_stage":
				corpus.StageID = nil
			case "before_latest_verdict":
				au.byCategory[CategoryAcceptanceOutcomeRecorded] = []*audit.Entry{verdict(40, stage.ID, f), verdict(20, stage.ID, f)}
			case "equal_sequence":
				corpus.Sequence = 20
			case "different_category":
				corpus.Category = "fixup_pushed"
			case "fixup_before_report":
				dispatch := retryCheckpointEntry(stage.ID, CategoryAcceptanceDispatched, 12, "{}")
				au.byCategory[dispatch.Category] = []*audit.Entry{dispatch}
				au.byCategory["fixup_pushed"] = []*audit.Entry{headReportEntry("fixup_pushed", g, 15)}
			case "fixup_after_report":
				au.byCategory["fixup_pushed"] = []*audit.Entry{headReportEntry("fixup_pushed", g, 40)}
			case "rebase_from_s2":
				au.byCategory[CategoryBranchRebased] = []*audit.Entry{retryRebaseRow(40, s2, g)}
			case "verified_vouch_from_s2":
				au.byCategory[CategoryOperatorCommitVouched] = []*audit.Entry{retryVerifiedVouchRow(40, s2, g)}
			}
			au.byCategory[corpus.Category] = append(au.byCategory[corpus.Category], corpus)

			status, code, reason := http.StatusUnprocessableEntity, "retry_not_applicable", ""
			switch {
			case tc.readErr != "":
				au.catErr = map[string]error{tc.readErr: errors.New("injected head audit read error")}
				au.byCategory["fixup_pushed"] = []*audit.Entry{headReportEntry("fixup_pushed", g, 40)}
				status, code = http.StatusInternalServerError, "internal_error"
			case tc.admit:
				status, code, reason = http.StatusOK, "", advanceReason
			}
			assertAcceptanceRetryResult(t, postRetry(t, s, stage.ID), repo, au, stage.ID, status, code, reason)
		})
	}
}

func TestRetryStage_AcceptanceReopen_Unshipped(t *testing.T) {
	const f, s2 = ahF, ahC
	const unshippedReason = "the latest acceptance episode settled succeeded but its verdict did not ship; operator re-opened for a re-run"
	for _, tc := range []struct {
		name    string
		status  int
		code    string
		readErr string
	}{
		{name: "live_after_old_pass", status: 200},
		{name: "live_without_outcome", status: 200},
		{name: "foreign_marker", status: 422, code: "retry_not_applicable"},
		{name: "no_marker", status: 422, code: "retry_not_applicable"},
		{name: "retired_by_outcome", status: 422, code: "retry_not_applicable"},
		{name: "retired_by_reopen", status: 422, code: "retry_not_applicable"},
		{name: "retired_by_dispatch", status: 422, code: "retry_not_applicable"},
		{name: "live_with_skip", status: 422, code: "retry_not_applicable"},
		{name: "terminal_run", status: 422, code: "retry_not_applicable"},
		{name: "agent_token", status: 403, code: "agent_token_forbidden"},
		{name: "marker_read_error", status: 500, code: "internal_error", readErr: CategoryAcceptanceVerdictUnshipped},
		{name: "dispatch_read_error", status: 500, code: "internal_error", readErr: CategoryAcceptanceDispatched},
		{name: "reopen_read_error", status: 500, code: "internal_error", readErr: CategoryAcceptanceReopened},
		{name: "outcome_recheck_error", status: 500, code: "internal_error"},
		{name: "skip_read_error", status: 500, code: "internal_error", readErr: CategoryAcceptanceSkippedOutOfScope},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, repo, au := reopenRetryServer(t)
			runState := run.StateRunning
			if tc.name == "terminal_run" {
				runState = run.StateSucceeded
			}
			stage := seedSucceededAcceptanceStage(repo, runState)
			entry := func(category string, seq int64) *audit.Entry {
				return retryCheckpointEntry(stage.ID, category, seq, "{}")
			}
			pass := acceptanceOutcomeEntryWithHead(stage.ID, f)
			pass.Sequence = 20
			report := headReportEntry(CategoryAcceptanceScenariosPushed, s2, 30)
			report.StageID = &stage.ID
			reopen := entry(CategoryAcceptanceReopened, 40)
			dispatch := entry(CategoryAcceptanceDispatched, 50)
			marker := entry(CategoryAcceptanceVerdictUnshipped, 60)
			au.byCategory = map[string][]*audit.Entry{
				"pull_request_opened":              {headReportEntry("pull_request_opened", f, 10)},
				CategoryAcceptanceOutcomeRecorded:  {pass},
				CategoryAcceptanceScenariosPushed:  {report},
				CategoryAcceptanceReopened:         {reopen},
				CategoryAcceptanceDispatched:       {entry(CategoryAcceptanceDispatched, 15), dispatch},
				CategoryAcceptanceVerdictUnshipped: {marker},
			}

			switch tc.name {
			case "live_without_outcome":
				delete(au.byCategory, CategoryAcceptanceOutcomeRecorded)
				delete(au.byCategory, CategoryAcceptanceScenariosPushed)
			case "no_marker":
				delete(au.byCategory, CategoryAcceptanceVerdictUnshipped)
			case "foreign_marker":
				foreign := uuid.New()
				marker.StageID = &foreign
			case "retired_by_outcome":
				freshPass := acceptanceOutcomeEntryWithHead(stage.ID, f)
				freshPass.Sequence = 70
				report.Sequence = 80
				au.byCategory[CategoryAcceptanceOutcomeRecorded] = append(au.byCategory[CategoryAcceptanceOutcomeRecorded], freshPass)
			case "retired_by_reopen":
				reopen.Sequence = 70
			case "retired_by_dispatch":
				dispatch.Sequence = 70
			case "live_with_skip":
				au.byCategory[CategoryAcceptanceSkippedOutOfScope] = []*audit.Entry{acceptanceSkipMarkerEntryFor(stage.ID)}
			case "outcome_recheck_error":
				au.outcomeRecheckErr = errors.New("injected second outcome read error")
			}
			if tc.readErr != "" {
				au.catErr = map[string]error{tc.readErr: errors.New("injected unshipped audit read error")}
			}
			reason := ""
			if tc.status == http.StatusOK {
				reason = unshippedReason
			}
			var w *httptest.ResponseRecorder
			if tc.name == "agent_token" {
				w = postRetryMCP(t, s, stage.ID, stage.RunID)
			} else {
				w = postRetry(t, s, stage.ID)
			}
			assertAcceptanceRetryResult(t, w, repo, au, stage.ID, tc.status, tc.code, reason)
		})
	}
}
