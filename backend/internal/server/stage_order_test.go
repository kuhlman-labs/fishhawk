package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/approval"
	"github.com/kuhlman-labs/fishhawk/backend/internal/defaultbranch"
	"github.com/kuhlman-labs/fishhawk/backend/internal/delegation"
	"github.com/kuhlman-labs/fishhawk/backend/internal/mergequeue"
	"github.com/kuhlman-labs/fishhawk/backend/internal/orchestrator"
	"github.com/kuhlman-labs/fishhawk/backend/internal/planreview"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// A stage behind an unfinished implement stage is refused in both states a spawn
// is admitted from, stays as it is, and starts once that stage has finished.
func TestHostDispatch_ImplementHold(t *testing.T) {
	for _, arm := range []run.StageState{run.StageStatePending, run.StageStateAwaitingHostDispatch} {
		for _, state := range []run.StageState{
			run.StageStatePending, run.StageStateAwaitingHostDispatch, run.StageStateDispatched, run.StageStateRunning,
			run.StageStateAwaitingApproval, run.StageStateAwaitingScopeDecision, run.StageStateAwaitingChildren, run.StageStateSucceeded,
		} {
			t.Run(string(arm)+"/"+string(state), func(t *testing.T) {
				rr, au, runRow, impl, target := deployHoldHostDispatchFixture(t, state, arm)
				impl.Type = run.StageTypeImplement
				s := New(Config{Addr: "127.0.0.1:0", RunRepo: rr, AuditRepo: au})
				w := postHostDispatch(t, s, runRow.ID, target.ID, withHostDispatchOperator)
				cur, err := rr.GetStage(t.Context(), target.ID)
				if err != nil {
					t.Fatal(err)
				}
				if state == run.StageStateSucceeded {
					if w.Code != http.StatusOK || cur.State != run.StageStateDispatched {
						t.Errorf("behind a finished implement stage: %d, stage %s; want it started", w.Code, cur.State)
					}
					return
				}
				body := w.Body.String()
				if w.Code != http.StatusConflict || !strings.Contains(body, `"dispatch_not_admissible"`) || !strings.Contains(body, `"reason":"implement_not_finished"`) ||
					!strings.Contains(body, impl.ID.String()) || !strings.Contains(body, `"implement_state":"`+string(state)+`"`) || cur.State != arm {
					t.Errorf("answer %d %s, stage %s; want 409 implement_not_finished and %s", w.Code, body, cur.State, arm)
				}
			})
		}
	}
}

// startRefused refuses each start as the repository does when the implement stage
// was reopened after the caller had read the stages.
type startRefused struct {
	*orchestratorRepo
	implement uuid.UUID
}

func (r *startRefused) TransitionStage(ctx context.Context, id uuid.UUID, to run.StageState, c *run.StageCompletion) (*run.Stage, error) {
	if to == run.StageStateDispatched {
		return nil, run.ImplementNotFinishedError{StageID: id, ImplementStageID: r.implement, ImplementState: run.StageStatePending}
	}
	return r.orchestratorRepo.TransitionStage(ctx, id, to, c)
}

func (r *startRefused) TransitionStageFrom(ctx context.Context, id uuid.UUID, _, to run.StageState, c *run.StageCompletion) (*run.Stage, error) {
	return r.TransitionStage(ctx, id, to, c)
}

func TestHostDispatch_ImplementReopenedInTheWindow(t *testing.T) {
	rr, au, runRow, impl, target := deployHoldHostDispatchFixture(t, run.StageStateSucceeded, run.StageStateAwaitingHostDispatch)
	impl.Type = run.StageTypeImplement
	s := New(Config{Addr: "127.0.0.1:0", RunRepo: &startRefused{rr, impl.ID}, AuditRepo: au})
	w := postHostDispatch(t, s, runRow.ID, target.ID, withHostDispatchOperator)
	if body := w.Body.String(); w.Code != http.StatusConflict || !strings.Contains(body, `"reason":"implement_not_finished"`) || !strings.Contains(body, impl.ID.String()) {
		t.Errorf("answer %d %s; want 409 implement_not_finished", w.Code, body)
	}
}

// deployBehindImplement seeds a deploy at its gate behind an implement stage.
func deployBehindImplement(t *testing.T, implState run.StageState) (*Server, *fakeApprovalRepo, *approvalRunRepo, *run.Stage, *run.Stage, *deployTriggerGitHub) {
	t.Helper()
	s, ar, rr, _ := newApprovalServer(t)
	stub, gh := newDeployTriggerGitHub(t)
	s.cfg.GitHub, s.cfg.DefaultBranch = gh, defaultbranch.Static("main")
	stage, runRow := seedDeployRunAtSequence(rr, "release", deploySpecNoConstraints, 1)
	runRow.InstallationID = instID(99)
	rr.mu.Lock()
	stage.State = run.StageStateAwaitingDeployApproval
	impl := &run.Stage{ID: uuid.New(), RunID: runRow.ID, Type: run.StageTypeImplement, State: implState}
	rr.stages[impl.ID] = impl
	rr.mu.Unlock()
	return s, ar, rr, stage, impl, stub
}

// Approving a deploy behind an unfinished implement stage records no vote and
// triggers nothing.
func TestDeployApproval_ImplementHold(t *testing.T) {
	s, ar, _, stage, impl, stub := deployBehindImplement(t, run.StageStateRunning)
	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	votes, err := ar.ListForStage(t.Context(), stage.ID)
	if err != nil {
		t.Fatal(err)
	}
	if body := w.Body.String(); w.Code != http.StatusConflict || !strings.Contains(body, `"implement_not_finished"`) || !strings.Contains(body, impl.ID.String()) {
		t.Errorf("answer %d %s; want 409 implement_not_finished", w.Code, body)
	}
	if len(votes) != 0 || stub.dispatchHits != 0 {
		t.Errorf("%d votes, %d triggers; want none", len(votes), stub.dispatchHits)
	}
}

// admitRefused is an approval store whose Admit check finds the implement stage
// reopened after the handler's own check.
type admitRefused struct {
	*fakeApprovalRepo
	err error
}

func (r *admitRefused) Submit(ctx context.Context, p approval.SubmitParams) (*approval.SubmitResult, error) {
	if p.Admit != nil && r.err != nil {
		return nil, r.err
	}
	return r.fakeApprovalRepo.Submit(ctx, p)
}

// The implement stage is reopened between the check and the vote: nothing is
// recorded, and a later approve by the same person is an ordinary one.
func TestDeployApproval_ImplementReopenedBeforeTheVote(t *testing.T) {
	s, ar, _, stage, impl, stub := deployBehindImplement(t, run.StageStateSucceeded)
	repo := &admitRefused{ar, run.ImplementNotFinishedError{StageID: stage.ID, ImplementStageID: impl.ID, ImplementState: run.StageStatePending}}
	s.cfg.ApprovalRepo = repo
	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	if body := w.Body.String(); w.Code != http.StatusConflict || !strings.Contains(body, `"implement_not_finished"`) || !strings.Contains(body, "no approval was recorded") || stub.dispatchHits != 0 {
		t.Fatalf("answer %d %s, %d triggers; want 409 and none", w.Code, body, stub.dispatchHits)
	}
	repo.err = nil
	if w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`); w.Code != http.StatusOK || strings.Contains(w.Body.String(), "duplicate_submission") || stub.dispatchHits != 1 {
		t.Errorf("the next approve: %d %s, %d triggers; want an ordinary one", w.Code, w.Body.String(), stub.dispatchHits)
	}
}

// It is reopened between the vote and the start: the deploy does not start, the
// answer says that the vote is on record, and a repeated one stays a duplicate.
func TestDeployApproval_ImplementReopenedAfterTheVote(t *testing.T) {
	s, _, rr, stage, impl, stub := deployBehindImplement(t, run.StageStateSucceeded)
	setErr := func(err error) {
		rr.mu.Lock()
		defer rr.mu.Unlock()
		rr.transitionErr = err
	}
	setErr(run.ImplementNotFinishedError{StageID: stage.ID, ImplementStageID: impl.ID, ImplementState: run.StageStatePending})
	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	if body := w.Body.String(); w.Code != http.StatusConflict || !strings.Contains(body, `"implement_not_finished"`) || !strings.Contains(body, "another approver") || !strings.Contains(body, "cancel this run") {
		t.Fatalf("answer %d %s; want 409 implement_not_finished", w.Code, body)
	}
	setErr(nil)
	if w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"duplicate_submission":true`) || stub.dispatchHits != 0 {
		t.Errorf("the repeated approve: %d %s, %d triggers; want a duplicate and none", w.Code, w.Body.String(), stub.dispatchHits)
	}
}

// The two writers that hand over to a person name the stage they wait for and
// what to do.
func TestHandOver_NamesTheLaterStage(t *testing.T) {
	check := func(t *testing.T, text string, later uuid.UUID) {
		t.Helper()
		for _, want := range []string{later.String(), "fishhawk_reap_stage", "fishhawk_fixup_stage"} {
			if !strings.Contains(text, want) {
				t.Errorf("%q does not name %s", text, want)
			}
		}
	}
	t.Run("acceptance triage", func(t *testing.T) {
		s, rr, _, au, _, runID, implID, _, accID, priv := newAcceptanceTriageServer(t)
		later := &run.Stage{ID: uuid.New(), RunID: runID, Sequence: 99, Type: run.StageTypeDeploy, State: run.StageStateRunning}
		rr.getStages[later.ID] = later
		rr.stagesByRunID[runID] = append(rr.stagesByRunID[runID], later)
		w := shipAcceptanceRequest(t, s, runID, accID, priv, failedAcceptanceBytes(t, "error", []acceptanceCriterionResult{{ID: "ac-create", Result: "failed"}}), "")
		payload := triagePayload(t, au)
		if w.Code != http.StatusCreated || !strings.Contains(payload, acceptanceDispositionFixupUnavailable) || rr.getStages[implID].State != run.StageStateSucceeded {
			t.Fatalf("%d, implement %s, %s; want a page and nothing moved", w.Code, rr.getStages[implID].State, payload)
		}
		check(t, payload, later.ID)
	})
	t.Run("deferred acceptance fix-up", func(t *testing.T) {
		f := newDeferralFixture(t, deferralDelegatedSpec, true)
		f.seedDeferral(t, 550)
		f.settle()
		later := &run.Stage{ID: uuid.New(), RunID: f.runID, Sequence: 99, Type: run.StageTypeDeploy, State: run.StageStateRunning}
		f.rr.getStages[later.ID] = later
		f.rr.stagesByRunID[f.runID] = append(f.rr.stagesByRunID[f.runID], later)
		f.s.releaseDeferredAcceptanceFixup(t.Context(), f.runID)
		m, _ := f.newestTriage(t)
		if m["disposition"] != acceptanceDispositionFixupUnavailable || len(f.byCategory(CategoryStageFixupTriggered)) != 0 {
			t.Fatalf("%v; want a page and nothing spent", m)
		}
		text, _ := m["reason"].(string)
		check(t, text, later.ID)
	})
	t.Run("failed merge candidate", func(t *testing.T) {
		f := newMCVFixture(t, mcvDelegatedV0SpecYAML)
		trigger := recordFailedPass(t, f)
		later := &run.Stage{ID: uuid.New(), RunID: f.impl.RunID, Sequence: 99, Type: run.StageTypeDeploy, State: run.StageStateRunning}
		f.impl.State = run.StageStateSucceeded
		f.repo.mu.Lock()
		f.repo.stagesByRun[f.impl.RunID] = append(f.repo.stagesByRun[f.impl.RunID],
			&run.Stage{ID: uuid.New(), RunID: f.impl.RunID, Sequence: 98, Type: run.StageTypeReview, State: run.StageStateAwaitingApproval}, later)
		f.repo.mu.Unlock()
		routed, refusal := f.s.routeMergeCandidateFailure(t.Context(), f.runRow(t), f.impl.ID, trigger)
		if routed || len(auditEntries(f.au, CategoryStageFixupTriggered)) != 0 {
			t.Errorf("routed %v; want nothing routed or spent", routed)
		}
		check(t, refusal, later.ID)
	})
}

// The merge queue waits while a later stage is at work: the entry stays held, and
// the next pump starts its pass.
func TestMergeCandidateQueue_WaitsForALaterStage(t *testing.T) {
	t.Parallel()
	f := newMCQFixture(t)
	a, b := f.wave()
	acc, err := f.repo.CreateStage(t.Context(), run.CreateStageParams{
		RunID: b.id, Sequence: 4, Type: run.StageTypeAcceptance, ExecutorKind: run.ExecutorAgent, ExecutorRef: "claude-code",
	})
	if err != nil {
		t.Fatal(err)
	}
	f.setStage(acc.ID, run.StageStateRunning)
	f.closePR(a, true)
	f.requireState(b, mergequeue.StateHeld, "")
	if n := len(f.triggers(b)); n != 0 || f.stageState(b.impl.ID) != run.StageStateSucceeded {
		t.Fatalf("%d triggers, implement %s; want none and succeeded", n, f.stageState(b.impl.ID))
	}
	f.setStage(acc.ID, run.StageStateSucceeded)
	f.pumpBase(b)
	f.requireState(b, mergequeue.StateLive, "")
	if n := len(f.triggers(b)); n != 1 || f.stageState(b.impl.ID) != run.StageStatePending {
		t.Errorf("%d triggers, implement %s; want the pass started", n, f.stageState(b.impl.ID))
	}
}

// reopenRefused refuses to put a stage back to work, as the repository does when a
// later stage started after the caller's check.
type reopenRefused struct {
	run.Repository
	refuse bool
}

var laterAtWork = run.LaterStageAtWorkError{StageID: uuid.New(), StageType: run.StageTypeAcceptance, StageState: run.StageStateRunning}

func (r *reopenRefused) TransitionStage(ctx context.Context, id uuid.UUID, to run.StageState, c *run.StageCompletion) (*run.Stage, error) {
	if st, err := r.GetStage(ctx, id); r.refuse && err == nil && st.Type == run.StageTypeImplement && to == run.StageStatePending {
		return nil, laterAtWork
	}
	return r.Repository.TransitionStage(ctx, id, to, c)
}

func (r *reopenRefused) RetryStage(ctx context.Context, id uuid.UUID, to run.StageState) (*run.Stage, error) {
	if r.refuse {
		return nil, laterAtWork
	}
	return r.Repository.RetryStage(ctx, id, to)
}

// A verify pass that loses the race settles its trigger, answers that the next
// start may go through, and that one does.
func TestMergeCandidateVerify_LaterStageStartsInTheWindow(t *testing.T) {
	f := newMCVFixture(t, mcvUndelegatedSpecYAML)
	f.seedRebased(mcvHead, mcvHead, false)
	repo := &reopenRefused{Repository: f.repo, refuse: true}
	f.s.cfg.RunRepo = repo
	_, refusal := f.start(t, mcvHead, mergeCandidateCauseBaseAdvance, mcvOperator())
	if refusal == nil || !refusal.Transient || !strings.Contains(refusal.Reason, "fishhawk_reap_stage") {
		t.Fatalf("refusal %+v; want a transient one with the remedy", refusal)
	}
	st, err := f.s.mergeCandidateVerifyState(t.Context(), f.runRow(t), mcvHead)
	if err != nil || st.State != mergeCandidateStateUnverified {
		t.Fatalf("state %+v, %v; want unverified", st, err)
	}
	repo.refuse = false
	if start, refusal := f.start(t, mcvHead, mergeCandidateCauseBaseAdvance, mcvOperator()); refusal != nil || !start.Triggered {
		t.Errorf("the next start: %+v, %+v", start, refusal)
	}
}

// The one conflict-resolution pass is not spent on a race it loses to a later
// stage, before or after its trigger.
func TestConflictResolution_LaterStageSpendsNoBudget(t *testing.T) {
	start := func(sd *rebaseSeed) (*conflictResolutionStart, *conflictResolutionRefusal) {
		return sd.s.startConflictResolutionPass(crOperatorRequest(), sd.runID, rebaseBranchName, rebaseBaseRef, rebasePriorHeadSHA)
	}
	seed := func(t *testing.T) (*rebaseSeed, *run.Stage) {
		sd := seedRebaseRun(t, cleanRebaseStub(), rebaseOpts{})
		sd.au.stampSequence = true
		impl := crImplementStage(t, sd)
		impl.State = run.StageStateSucceeded
		acc := crSeedAcceptance(sd, run.StageStateSucceeded)
		sd.review.State = run.StageStateAwaitingApproval
		return sd, acc
	}
	t.Run("in the window", func(t *testing.T) {
		sd, acc := seed(t)
		sd.s.cfg.RunRepo = &crPostTriggerRunRepo{promptRunRepo: sd.rr, au: sd.au, afterTrigger: func() { acc.State = run.StageStateRunning }}
		_, refusal := start(sd)
		if refusal == nil || refusal.BudgetSpent || !strings.Contains(refusal.Reason, "NO conflict-resolution budget was spent") || !strings.Contains(refusal.Reason, "fishhawk_reap_stage") || strings.Contains(refusal.message(), "NOTHING was written") {
			t.Fatalf("refusal %+v; want no budget spent and the remedy", refusal)
		}
		if live := sd.s.resolveConflictResolutionTrigger(t.Context(), sd.runID, crImplementStage(t, sd).ID); live != nil {
			t.Errorf("the refused trigger is still live: %+v", live)
		}
		acc.State = run.StageStateSucceeded
		if s, refusal := start(sd); refusal != nil || s.Pass != 1 {
			t.Fatalf("the next start: %+v, %+v; want pass 1", s, refusal)
		}
		crImplementStage(t, sd).State = run.StageStateSucceeded
		sd.review.State = run.StageStateAwaitingApproval
		if _, refusal := start(sd); refusal == nil || !refusal.BudgetSpent {
			t.Errorf("a second pass: %+v; want the budget spent", refusal)
		}
	})
	t.Run("the settle fails", func(t *testing.T) {
		sd, acc := seed(t)
		sd.s.cfg.RunRepo = &crPostTriggerRunRepo{promptRunRepo: sd.rr, au: sd.au, afterTrigger: func() {
			acc.State = run.StageStateRunning
			sd.au.appendErr = errors.New("connection reset")
		}}
		if _, refusal := start(sd); refusal == nil || !strings.Contains(refusal.Reason, "now SPENT") || !strings.Contains(refusal.Reason, "connection reset") {
			t.Errorf("refusal %+v; want it to say the slot is spent", refusal)
		}
	})
	t.Run("the count is unreadable", func(t *testing.T) {
		sd, _ := seed(t)
		if err := sd.s.writeConflictResolutionTriggeredAudit(crOperatorRequest(), sd.runID, crImplementStage(t, sd).ID, conflictResolutionTrigger{Pass: 1}); err != nil {
			t.Fatal(err)
		}
		sd.au.listByCategoryErrCategory = CategoryStageConflictResolutionFailed
		if _, refusal := start(sd); refusal == nil || !refusal.BudgetSpent {
			t.Errorf("refusal %+v; want the trigger counted", refusal)
		}
	})
}

// The automatic driver waits: it neither acts nor fails, spends nothing, and acts
// on its next pass.
func TestAutoDrive_WaitsForALaterStage(t *testing.T) {
	t.Run("fix-up", func(t *testing.T) {
		s, repo, au, cr := newAutoDriveServer(t)
		runID, impl := seedRouteFixupReady(t, s, repo, au, cr)
		impl.State = run.StageStateSucceeded
		repo.mu.Lock()
		review := &run.Stage{ID: uuid.New(), RunID: runID, Sequence: 8, Type: run.StageTypeReview, State: run.StageStateAwaitingApproval}
		later := &run.Stage{ID: uuid.New(), RunID: runID, Sequence: 9, Type: run.StageTypeDeploy, State: run.StageStateAwaitingDeployment}
		repo.stagesByRun[runID] = append(repo.stagesByRun[runID], review, later)
		repo.mu.Unlock()
		out, err := s.AutoDriveRunGate(t.Context(), getRun(t, repo, runID), campaignOperatorIdentity(), nil, nil)
		if err != nil || out.Acted || out.Paged || impl.State != run.StageStateSucceeded || countAudit(au, CategoryStageFixupTriggered) != 0 {
			t.Fatalf("outcome %+v, %v, implement %s; want it to wait", out, err, impl.State)
		}
		later.State = run.StageStateSucceeded
		if out, err = s.AutoDriveRunGate(t.Context(), getRun(t, repo, runID), campaignOperatorIdentity(), nil, nil); err != nil || !out.Acted || out.Action != delegation.ActionRouteFixup {
			t.Errorf("the next pass: %+v, %v; want the fix-up routed", out, err)
		}
	})
	t.Run("retry", func(t *testing.T) {
		s, repo, au, _ := newAutoDriveServer(t)
		runID, stages := startAutoDriveRun(t, s, repo)
		stages[0].State, stages[1].State = run.StageStateSucceeded, run.StageStateFailed
		category, reason := run.FailureA, "verify command \"scripts/test\" still failing: verify_infra_flake_retry"
		stages[1].FailureCategory, stages[1].FailureReason = &category, &reason
		busy := &reopenRefused{Repository: repo, refuse: true}
		s.cfg.RunRepo = busy
		out, err := s.AutoDriveRunGate(t.Context(), getRun(t, repo, runID), campaignOperatorIdentity(), nil, nil)
		if err != nil || out.Acted || out.Action != delegation.ActionRetry || !strings.Contains(out.Note, "retry waits") || countAudit(au, CategoryStageRetried) != 0 {
			t.Fatalf("outcome %+v, %v; want it to wait", out, err)
		}
		busy.refuse = false
		if out, err = s.AutoDriveRunGate(t.Context(), getRun(t, repo, runID), campaignOperatorIdentity(), nil, nil); err != nil || !out.Acted {
			t.Errorf("the next pass: %+v, %v; want the retry", out, err)
		}
	})
}

// childrenHeld has a child run, and answers a retry that would resume the children
// as the repository does (TestStageOrder_RetryResumesChildren).
type childrenHeld struct{ run.Repository }

func (r childrenHeld) ListRuns(ctx context.Context, f run.ListRunsFilter) ([]*run.Run, error) {
	if f.DecomposedFrom != nil {
		return []*run.Run{{ID: uuid.New(), DecomposedFrom: f.DecomposedFrom}}, nil
	}
	return r.Repository.ListRuns(ctx, f)
}

func (r childrenHeld) RetryStage(ctx context.Context, id uuid.UUID, to run.StageState) (*run.Stage, error) {
	st, err := r.GetStage(ctx, id)
	if err != nil {
		return nil, err
	}
	stages, err := r.ListStagesForRun(ctx, st.RunID)
	if err != nil {
		return nil, err
	}
	if ahead := run.UnfinishedImplementAhead(stages, st); ahead != nil && to == run.StageStateAwaitingChildren {
		return nil, run.ImplementNotFinishedError{StageID: id, ImplementStageID: ahead.ID, ImplementState: ahead.State}
	}
	return r.Repository.RetryStage(ctx, id, to)
}

// Two implement stages and child runs: the automatic retry of the second one would
// resume the children, so it waits for the first.
func TestAutoDrive_RetryWaitsForAnEarlierImplement(t *testing.T) {
	s, repo, au, _ := newAutoDriveServer(t)
	runID, stages := startAutoDriveRun(t, s, repo)
	stages[0].State, stages[1].State = run.StageStateSucceeded, run.StageStateFailed
	category, reason := run.FailureA, "verify command \"scripts/test\" still failing: verify_infra_flake_retry"
	stages[1].FailureCategory, stages[1].FailureReason = &category, &reason
	first := &run.Stage{ID: uuid.New(), RunID: runID, Sequence: stages[1].Sequence - 1, Type: run.StageTypeImplement, State: run.StageStateRunning}
	repo.mu.Lock()
	repo.stagesByRun[runID] = append(repo.stagesByRun[runID], first)
	repo.mu.Unlock()
	s.cfg.RunRepo = childrenHeld{repo}
	out, err := s.AutoDriveRunGate(t.Context(), getRun(t, repo, runID), campaignOperatorIdentity(), nil, nil)
	if err != nil || out.Acted || out.Action != delegation.ActionRetry || !strings.Contains(out.Note, "retry waits") || !strings.Contains(out.Note, first.ID.String()) || countAudit(au, CategoryStageRetried) != 0 {
		t.Fatalf("outcome %+v, %v; want it to wait for %s", out, err, first.ID)
	}
	first.State = run.StageStateSucceeded
	if out, err = s.AutoDriveRunGate(t.Context(), getRun(t, repo, runID), campaignOperatorIdentity(), nil, nil); err != nil || !out.Acted {
		t.Errorf("the next pass: %+v, %v; want the retry", out, err)
	}
}

// A fix-up on a person's order is refused with the remedy and nothing recorded.
// When the race is lost after the trigger, the pass is given back.
func TestFixup_LaterStageAtWork(t *testing.T) {
	f := newMCQFixture(t)
	r := f.seed("a", "a1", []byte(mcvUndelegatedSpecYAML))
	deploy, err := f.repo.CreateStage(t.Context(), run.CreateStageParams{
		RunID: r.id, Sequence: 4, Type: run.StageTypeDeploy, ExecutorKind: run.ExecutorAgent, ExecutorRef: "x",
	})
	if err != nil {
		t.Fatal(err)
	}
	f.setStage(deploy.ID, run.StageStateAwaitingDeployment)
	if err := f.fixup(r); !errors.Is(err, run.ErrFixupNotApplicable) || !laterStageAtWork(err) || len(f.rows(r, CategoryStageFixupTriggered)) != 0 {
		t.Fatalf("fix-up: %v; want it refused before the trigger", err)
	}
	// The normal case is refused before the trigger, so nothing is spent.
	if passes, err := f.srv.countFixupPasses(t.Context(), r.id, r.impl.ID); err != nil || passes != 0 {
		t.Errorf("%d passes, %v; want 0", passes, err)
	}
	f.setStage(deploy.ID, run.StageStatePending)
	repo := &reopenRefused{Repository: f.srv.cfg.RunRepo, refuse: true}
	f.srv.cfg.RunRepo = repo
	if err := f.fixup(r); !laterStageAtWork(err) || len(f.rows(r, CategoryStageFixupTriggered)) != 1 {
		t.Fatalf("fix-up in the window: %v", err)
	}
	if refunded, _, err := f.srv.fixupRefundedPasses(t.Context(), r.id, r.impl.ID); err != nil || refunded != 1 {
		t.Errorf("%d passes given back, %v; want 1", refunded, err)
	}
	repo.refuse = false
	f.gate(r) // this repository moves the stages one by one, the review first
	if err := f.fixup(r); err != nil {
		t.Errorf("the next fix-up: %v", err)
	}
}

// A failed settle row that carries not_started is one a reader can tell apart.
func TestConflictResolution_NotStartedMarker(t *testing.T) {
	sd := seedRebaseRun(t, cleanRebaseStub(), rebaseOpts{})
	impl := crImplementStage(t, sd)
	for _, notStarted := range []bool{false, true} {
		if err := sd.s.writeConflictResolutionFailedAudit(t.Context(), sd.runID, impl.ID, &conflictResolutionTrigger{Pass: 1}, "x", notStarted); err != nil {
			t.Fatal(err)
		}
		rows := auditEntries(sd.au, CategoryStageConflictResolutionFailed)
		var p map[string]any
		if err := json.Unmarshal(rows[len(rows)-1].Payload, &p); err != nil {
			t.Fatal(err)
		}
		if _, ok := p["not_started"]; ok != notStarted {
			t.Errorf("payload %v; not_started should be there: %v", p, notStarted)
		}
	}
}

// The whole way out of a hanging acceptance stage: the fix-up is refused with the
// remedy, the regular reap ends the stage, the fix-up goes through, and the
// acceptance stage waits for the implement stage and then starts by the normal way.
func TestFixup_ReapThenFixupThenAcceptance(t *testing.T) {
	f := newMCQFixture(t)
	f.srv.cfg.Orchestrator = &orchestrator.Orchestrator{Runs: f.repo, Audit: f.audit}
	r := f.seed("a", "a1", []byte(mcvUndelegatedSpecYAML))
	f.exec(`UPDATE runs SET runner_kind = 'local', runner_kind_resolved = true WHERE id = $1`, r.id)
	acc, err := f.repo.CreateStage(t.Context(), run.CreateStageParams{
		RunID: r.id, Sequence: 4, Type: run.StageTypeAcceptance, ExecutorKind: run.ExecutorAgent, ExecutorRef: "claude-code",
	})
	if err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE stages SET sequence = 5, state = 'pending' WHERE id = $1`, r.review.ID)
	f.setStage(acc.ID, run.StageStateRunning)
	fixup := func() error {
		_, _, err := f.srv.fixupStageAs(t.Context(), Identity{Subject: "operator-test", Scopes: []string{"write:fixups"}}, fixupActionParams{
			StageID: r.impl.ID, Options: run.FixupOptions{MaxPasses: 1, HardCeiling: 3, AdmitInfraParkedAcceptance: true},
			Selected: []planreview.Concern{{Severity: planreview.SeverityHigh, Category: "x", Note: "y"}},
		})
		return err
	}
	if err := fixup(); !laterStageAtWork(err) || !strings.Contains(err.Error(), "fishhawk_reap_stage") || !strings.Contains(err.Error(), acc.ID.String()) {
		t.Fatalf("while acceptance hangs: %v; want the stage and the remedy", err)
	}
	if rec := postReapFailure(t, f.srv, r.id, acc.ID, reapFailureRequest{Category: "C", Reason: run.InfraParkRunnerLostReason}, withReapOperator); rec.Code != http.StatusOK {
		t.Fatalf("reap: %d %s", rec.Code, rec.Body)
	}
	if err := fixup(); err != nil {
		t.Fatalf("after the reap: %v", err)
	}
	if got := f.stageState(acc.ID); got != run.StageStatePending {
		t.Fatalf("acceptance %s; want it waiting", got)
	}
	marker := func() (int, string) {
		w := postHostDispatch(t, f.srv, r.id, acc.ID, withHostDispatchOperator)
		return w.Code, w.Body.String()
	}
	if code, body := marker(); code != http.StatusConflict || !strings.Contains(body, hostDispatchReasonImplementNotFinished) {
		t.Fatalf("acceptance during the fix-up: %d %s", code, body)
	}
	f.setStage(r.impl.ID, run.StageStateSucceeded)
	if _, err := f.srv.cfg.Orchestrator.Advance(t.Context(), r.id); err != nil {
		t.Fatal(err)
	}
	if got := f.stageState(acc.ID); got != run.StageStateAwaitingHostDispatch {
		t.Fatalf("acceptance %s after the fix-up; want it offered to the host", got)
	}
	if code, body := marker(); code != http.StatusOK || f.stageState(acc.ID) != run.StageStateDispatched {
		t.Errorf("acceptance after the fix-up: %d %s", code, body)
	}
}

// A train candidate keeps its one retry while a later stage is at work, both when
// that is known before the trigger and when the race is lost after it.
func TestMergeTrain_WaitsForALaterStage(t *testing.T) {
	f := newMTFixture(t, 1, mtSpec)
	r := f.runs[0]
	f.setStage(r.impl.ID, run.StageStateSucceeded)
	acc, err := f.repo.CreateStage(t.Context(), run.CreateStageParams{
		RunID: r.id, Sequence: 9, Type: run.StageTypeAcceptance, ExecutorKind: run.ExecutorAgent, ExecutorRef: "claude-code",
	})
	if err != nil {
		t.Fatal(err)
	}
	f.setStage(acc.ID, run.StageStateRunning)
	for range 3 {
		if res := f.cycle(); len(res.Started) != 0 || len(res.Parked) != 0 {
			t.Fatalf("while acceptance runs: %+v", res)
		}
	}
	c := f.candidateFor(0)
	if n := len(f.trainTriggers(0, c.ID)); n != 0 {
		t.Fatalf("%d triggers while acceptance runs; want none", n)
	}
	f.setStage(acc.ID, run.StageStateSucceeded)
	repo := &reopenRefused{Repository: f.srv.cfg.RunRepo, refuse: true}
	f.srv.cfg.RunRepo = repo
	for range 3 {
		if res := f.cycle(); len(res.Started) != 0 || len(res.Parked) != 0 {
			t.Fatalf("while the race is lost: %+v", res)
		}
		if f.candidateFor(0).PassStartedAt != nil {
			t.Fatal("the candidate still counts as started; an operator merge window would wait for it")
		}
		f.gate(r) // this repository moves the stages one by one, the review first
		f.setStage(r.impl.ID, run.StageStateSucceeded)
	}
	if n := len(f.trainTriggers(0, c.ID)); n != 3 {
		t.Fatalf("%d triggers; want one for each lost race", n)
	}
	// A settlement that could not clear the start leaves it to the next pump.
	f.exec(`UPDATE merge_queue_candidates SET pass_started_at = now() WHERE id = $1`, c.ID)
	f.setStage(acc.ID, run.StageStateRunning)
	if f.cycle(); f.candidateFor(0).PassStartedAt != nil {
		t.Error("the pump did not clear the start of the pass that never started")
	}
	f.setStage(acc.ID, run.StageStateSucceeded)
	repo.refuse = false
	if res := f.cycle(); len(res.Started) != 1 || res.Started[0] != c.ID || f.stageState(r.impl.ID) != run.StageStatePending {
		t.Errorf("the next pump: %+v, implement %s; want the same candidate started", res, f.stageState(r.impl.ID))
	}
}

// The resume of a crashed pass waits for a later stage without writing anything,
// survives a lost race, and then starts the pass once.
func TestMergeQueueResumeVerifying_WaitsForALaterStage(t *testing.T) {
	w := newMQMWorld(t)
	r, _ := mqrvSeed(w, "a", "a1", mergequeue.PhaseUnverified, true)
	mqrvVerdict(w, r, "a1", mergeCandidateResultNotExecuted, "runner_failed: crashed")
	w.setStage(r.impl.ID, run.StageStateSucceeded)
	deploy, err := w.repo.CreateStage(t.Context(), run.CreateStageParams{
		RunID: r.id, Sequence: 9, Type: run.StageTypeDeploy, ExecutorKind: run.ExecutorAgent, ExecutorRef: "x",
	})
	if err != nil {
		t.Fatal(err)
	}
	resume := func() { w.srv.mergeQueueResumeVerifying(t.Context(), w.active(r)) }
	w.setStage(deploy.ID, run.StageStateAwaitingDeployment)
	resume()
	mqrvRequireActions(w, r)
	w.setStage(deploy.ID, run.StageStatePending)

	repo := &reopenRefused{Repository: w.srv.cfg.RunRepo, refuse: true}
	w.srv.cfg.RunRepo = repo
	resume()
	if n := len(w.triggers(r)); n != 1 || w.stageState(r.impl.ID) != run.StageStateSucceeded {
		t.Fatalf("%d triggers, implement %s; want the race lost", n, w.stageState(r.impl.ID))
	}
	repo.refuse = false
	w.gate(r)
	w.setStage(r.impl.ID, run.StageStateSucceeded)
	resume()
	if n := len(w.triggers(r)); n != 2 || w.stageState(r.impl.ID) != run.StageStatePending {
		t.Fatalf("%d triggers, implement %s; want the pass started", n, w.stageState(r.impl.ID))
	}
	mqrvRequirePhase(w, r, mergequeue.PhaseVerifying)

	// A second crash still ends it.
	mqrvVerdict(w, r, "a1", mergeCandidateResultNotExecuted, "runner_failed: crashed again")
	w.gate(r)
	resume()
	if n := len(w.triggers(r)); n != 2 {
		t.Errorf("%d triggers after a second crash; want no third pass", n)
	}
}

// A person's rejection ends a stage that is parked for the host, also while the
// implement stage before it is at work again.
func TestReject_ParkedBehindImplement(t *testing.T) {
	f := newMCQFixture(t)
	r := f.seed("a", "a1", []byte(mcvUndelegatedSpecYAML))
	deploy, err := f.repo.CreateStage(t.Context(), run.CreateStageParams{
		RunID: r.id, Sequence: 4, Type: run.StageTypeDeploy, ExecutorKind: run.ExecutorAgent, ExecutorRef: "x",
	})
	if err != nil {
		t.Fatal(err)
	}
	// The request reads the stage while it waits for its turn. Then the stage is
	// parked for the host and implement is reopened.
	st, err := f.repo.GetStage(t.Context(), deploy.ID)
	if err != nil || st.State != run.StageStatePending {
		t.Fatalf("%+v, %v", st, err)
	}
	f.setStage(deploy.ID, run.StageStateAwaitingHostDispatch)
	f.setStage(r.impl.ID, run.StageStateRunning)
	if _, err := run.FailStage(t.Context(), f.repo, st.ID, run.FailureC, "x"); err == nil {
		t.Fatal("a failure report started the held stage")
	}
	out, err := f.srv.advanceStage(t.Context(), st, approval.DecisionReject, nil)
	if err != nil || out.State != run.StageStateFailed || out.FailureCategory == nil || *out.FailureCategory != run.FailureD {
		t.Fatalf("reject: %+v, %v; want the stage failed", out, err)
	}
}
