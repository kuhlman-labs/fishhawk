package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/approval"
	"github.com/kuhlman-labs/fishhawk/backend/internal/delegation"
	"github.com/kuhlman-labs/fishhawk/backend/internal/operatorrole"
	"github.com/kuhlman-labs/fishhawk/backend/internal/plan"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/webhook"
)

const planGatesAutoDriveSpecYAML = `version: "0.5"
roles:
  tech_lead:
    members: ["@org/tech-leads"]
workflows:
  feature_change:
    operator_agent:
      may_approve: clean_dual_approval
      may_route_fixup: convergent_concerns
      may_waive: solo_low
      may_retry: infra_flake
      may_merge: gates_resolved_ci_green
      must_page_human: [reviewer_reject, requirement_arbitration]
    stages:
      - id: plan
        type: plan
        executor:
          agent: claude-code
        reviewers:
          agent: 2
          human: 1
        produces:
          - artifact: plan
            schema: standard_v1
        gates:
          - type: approval
            approvers:
              any_of: [tech_lead]
      - id: implement
        type: implement
        executor:
          agent: claude-code
        constraints:
          - max_files_changed: 2
        reviewers:
          agent: 2
        produces:
          - artifact: pull_request
`

const planGatesLegacyCommentSpecYAML = `version: "0.3"
workflows:
  feature_change:
    stages:
      - id: plan
        type: plan
        executor:
          agent: claude-code
      - id: implement
        type: implement
        executor:
          agent: claude-code
        constraints:
          - max_files_changed: 2
`

// overCapSplitPlanJSON builds a valid standard_v1 split-only plan with 4
// declared files (2 creates + 2 deletes -> minPhysical = 2 <= cap 2, so
// --override-scope-cap is honored on override-capable channels) and runtime
// within the 15-minute budget.
func overCapSplitPlanJSON(t *testing.T) []byte {
	t.Helper()
	p := plan.Plan{
		Summary: "Split-only plan over the 2-file cap",
		Scope: plan.Scope{
			Files: []plan.ScopeFile{
				{Path: "backend/a.go", Operation: plan.FileOpCreate},
				{Path: "backend/b.go", Operation: plan.FileOpCreate},
				{Path: "backend/old_a.go", Operation: plan.FileOpDelete},
				{Path: "backend/old_b.go", Operation: plan.FileOpDelete},
			},
		},
		PredictedRuntimeMinutes: 10,
		SplitProposal: &plan.SplitProposal{
			Rationale: "Split into two phases",
			Phases: []plan.SplitPhase{
				{Title: "Phase 1", Scope: &plan.Scope{Files: []plan.ScopeFile{
					{Path: "backend/a.go", Operation: plan.FileOpCreate},
					{Path: "backend/old_a.go", Operation: plan.FileOpDelete},
				}}},
				{Title: "Phase 2", Scope: &plan.Scope{Files: []plan.ScopeFile{
					{Path: "backend/b.go", Operation: plan.FileOpCreate},
					{Path: "backend/old_b.go", Operation: plan.FileOpDelete},
				}}},
			},
		},
	}
	b, err := json.Marshal(p)
	if err != nil {
		t.Fatalf("marshal over-cap plan: %v", err)
	}
	return b
}

// overBudgetPlanJSON builds a valid standard_v1 plan within the 2-file cap
// whose predicted runtime (45m) exceeds the 15m implement budget without a
// decomposition.
func overBudgetPlanJSON(t *testing.T) []byte {
	t.Helper()
	p := plan.Plan{
		Summary: "Plan over the 15-minute runtime budget",
		Scope: plan.Scope{
			Files: []plan.ScopeFile{
				{Path: "backend/a.go", Operation: plan.FileOpModify},
			},
		},
		PredictedRuntimeMinutes: 45,
	}
	b, err := json.Marshal(p)
	if err != nil {
		t.Fatalf("marshal over-budget plan: %v", err)
	}
	return b
}

func newPlanGatesAutoDriveFixture(t *testing.T, planJSON []byte) (*Server, *autoDriveRepo, *auditFake, uuid.UUID, *run.Stage) {
	t.Helper()
	s, repo, au, _ := newAutoDriveServer(t)
	arts := newFakeArtifactRepo()
	s.cfg.ArtifactRepo = arts
	runID, stages := startAutoDriveRunWithSpec(t, s, repo, planGatesAutoDriveSpecYAML)
	seedCleanPlanApproval(t, au, runID)
	planStage := stages[0]
	seedStandardPlanArtifact(t, arts, planStage.ID, planJSON)
	return s, repo, au, runID, planStage
}

func newPlanGatesCommentFixture(t *testing.T, planJSON []byte) (*Server, *fakeApprovalRepo, *slashGitHubRecorder, *auditCompleteAuditFake, *run.Stage) {
	t.Helper()
	s, ar, gh, au, stage, arts := slashApprovalFixtureWithStage(t)
	rr := s.cfg.RunRepo.(*orchestratorRepo)
	rr.mu.Lock()
	r := rr.runs[stage.RunID]
	r.WorkflowSpec = []byte(planGatesLegacyCommentSpecYAML)
	rr.mu.Unlock()
	seedStandardPlanArtifact(t, arts.fakeArtifactRepo, stage.ID, planJSON)
	return s, ar, gh, au, stage
}

func newPlanGatesHTTPFixture(t *testing.T, planJSON []byte) (*Server, *approvalRunRepo, *auditFake, *run.Stage) {
	t.Helper()
	rr := newApprovalRunRepo()
	st := rr.seedStage(run.StageStateAwaitingApproval)
	st.Type = run.StageTypePlan
	rr.seedRun(&run.Run{
		ID:           st.RunID,
		Repo:         "x/y",
		WorkflowID:   "feature_change",
		WorkflowSpec: []byte(planGatesLegacyCommentSpecYAML),
		State:        run.StateRunning,
	})
	ar := newFakeApprovalRepo()
	au := newAuditFake()
	arts := newFakeArtifactRepo()
	seedStandardPlanArtifact(t, arts, st.ID, planJSON)
	s := New(Config{
		Addr:         "127.0.0.1:0",
		RunRepo:      rr,
		ApprovalRepo: ar,
		AuditRepo:    au,
		ArtifactRepo: arts,
	})
	return s, rr, au, st
}

func postApproveStageHTTP(t *testing.T, s *Server, stageID uuid.UUID, comment string) *httptest.ResponseRecorder {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"decision": "approve",
		"comment":  comment,
	})
	if err != nil {
		t.Fatalf("marshal approve body: %v", err)
	}
	return submitApproval(t, s, stageID, string(body))
}

// TestPlanApprovalGates_AllChannels_ScopeCap pins #5684: an over-cap plan
// (including a split-only plan that passes upload validation) is refused on
// auto-drive may_approve, legacy issue-comment approvals, and HTTP approve when
// no override is given, and is admitted on HTTP (and slash comment) with
// --override-scope-cap.
func TestPlanApprovalGates_AllChannels_ScopeCap(t *testing.T) {
	planJSON := overCapSplitPlanJSON(t)

	t.Run("auto-drive refuses over-cap plan", func(t *testing.T) {
		s, repo, au, runID, planStage := newPlanGatesAutoDriveFixture(t, planJSON)
		out, err := s.AutoDriveRunGate(context.Background(), getRun(t, repo, runID), campaignOperatorIdentity(), nil, nil)
		if err != nil {
			t.Fatalf("AutoDriveRunGate: %v", err)
		}
		if out.Acted || out.Paged || out.Reported {
			t.Fatalf("outcome = %+v, want no action on over-cap decline", out)
		}
		if !out.DecisionRequired || out.DecisionState != operatorrole.DecisionStatePlanViolatesScopeCap || out.Action != delegation.ActionApprove {
			t.Fatalf("outcome = %+v, want decision_required %s approve", out, operatorrole.DecisionStatePlanViolatesScopeCap)
		}
		if ar := s.cfg.ApprovalRepo.(*fakeApprovalRepo); len(ar.all) != 0 {
			t.Errorf("approval rows = %d, want 0", len(ar.all))
		}
		if n := countAudit(au, "plan_violates_scope_cap"); n != 0 {
			t.Errorf("plan_violates_scope_cap audit entries = %d, want 0 (polling auto-drive must not duplicate rows)", n)
		}
		if planStage.State != run.StageStateAwaitingApproval {
			t.Errorf("plan stage = %q, want awaiting_approval", planStage.State)
		}
	})

	t.Run("issue-comment refuses over-cap without override and admits with override", func(t *testing.T) {
		s, ar, gh, au, stage := newPlanGatesCommentFixture(t, planJSON)
		err := s.HandleApprovalCommand(context.Background(), webhook.ApprovalCommandParams{
			Repo: "x/y", InstallationID: 99, IssueNumber: 42,
			SenderLogin: "alice", Decision: webhook.MatchActionApprove,
			Comment: "looks good",
		})
		if err != nil {
			t.Fatalf("HandleApprovalCommand: %v", err)
		}
		if len(ar.all) != 0 {
			t.Fatalf("approval rows = %d, want 0 on over-cap refusal", len(ar.all))
		}
		if stage.State != run.StageStateAwaitingApproval {
			t.Errorf("stage state = %q, want awaiting_approval", stage.State)
		}
		refused := commentAuditPayloads(t, au, CategoryApprovalCommentRefused)
		if len(refused) != 1 || refused[0]["reason"] != "plan_scope_cap" || refused[0]["cause"] != "plan_violates_scope_cap" {
			t.Fatalf("approval_comment_refused = %+v, want 1 row with reason=plan_scope_cap cause=plan_violates_scope_cap", refused)
		}
		calls := gh.calls()
		if len(calls) == 0 || !strings.Contains(calls[len(calls)-1].body, "plan_violates_scope_cap") {
			t.Errorf("reply = %+v, want reply naming plan_violates_scope_cap", calls)
		}

		// With --override-scope-cap (minPhysical 2 <= cap 2), comment channel admits it.
		err = s.HandleApprovalCommand(context.Background(), webhook.ApprovalCommandParams{
			Repo: "x/y", InstallationID: 99, IssueNumber: 42,
			SenderLogin: "alice", Decision: webhook.MatchActionApprove,
			Comment: "approved --override-scope-cap",
		})
		if err != nil {
			t.Fatalf("HandleApprovalCommand with override: %v", err)
		}
		if len(ar.all) != 1 || ar.all[0].Decision != approval.DecisionApprove {
			t.Fatalf("approval rows = %+v, want 1 approve row after override", ar.all)
		}
		if stage.State != run.StageStateSucceeded {
			t.Errorf("stage state = %q, want succeeded after override", stage.State)
		}
	})

	t.Run("http refuses over-cap without override and admits with override", func(t *testing.T) {
		s, _, au, st := newPlanGatesHTTPFixture(t, planJSON)
		rec := postApproveStageHTTP(t, s, st.ID, "looks good")
		if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "plan_violates_scope_cap") {
			t.Fatalf("without override: status=%d body=%s, want 422 plan_violates_scope_cap", rec.Code, rec.Body.String())
		}
		rec = postApproveStageHTTP(t, s, st.ID, "looks good --override-scope-cap")
		if rec.Code != http.StatusOK && rec.Code != http.StatusCreated {
			t.Fatalf("with override: status=%d body=%s, want 200/201", rec.Code, rec.Body.String())
		}
		if n := countAudit(au, "plan_scope_cap_override_acknowledged"); n != 1 {
			t.Errorf("plan_scope_cap_override_acknowledged = %d, want 1", n)
		}
	})
}

// TestPlanApprovalGates_AllChannels_Budget pins #5684 for the runtime-budget
// gate across auto-drive may_approve, legacy issue-comment approvals, and HTTP
// approve.
func TestPlanApprovalGates_AllChannels_Budget(t *testing.T) {
	planJSON := overBudgetPlanJSON(t)

	t.Run("auto-drive refuses over-budget plan", func(t *testing.T) {
		s, repo, au, runID, planStage := newPlanGatesAutoDriveFixture(t, planJSON)
		out, err := s.AutoDriveRunGate(context.Background(), getRun(t, repo, runID), campaignOperatorIdentity(), nil, nil)
		if err != nil {
			t.Fatalf("AutoDriveRunGate: %v", err)
		}
		if out.Acted || out.Paged || out.Reported {
			t.Fatalf("outcome = %+v, want no action on over-budget decline", out)
		}
		if !out.DecisionRequired || out.DecisionState != operatorrole.DecisionStatePlanViolatesBudget || out.Action != delegation.ActionApprove {
			t.Fatalf("outcome = %+v, want decision_required %s approve", out, operatorrole.DecisionStatePlanViolatesBudget)
		}
		if ar := s.cfg.ApprovalRepo.(*fakeApprovalRepo); len(ar.all) != 0 {
			t.Errorf("approval rows = %d, want 0", len(ar.all))
		}
		if n := countAudit(au, "plan_violates_budget"); n != 0 {
			t.Errorf("plan_violates_budget audit entries = %d, want 0 (polling auto-drive must not duplicate rows)", n)
		}
		if planStage.State != run.StageStateAwaitingApproval {
			t.Errorf("plan stage = %q, want awaiting_approval", planStage.State)
		}
	})

	t.Run("issue-comment refuses over-budget without override and admits with override", func(t *testing.T) {
		s, ar, gh, au, stage := newPlanGatesCommentFixture(t, planJSON)
		err := s.HandleApprovalCommand(context.Background(), webhook.ApprovalCommandParams{
			Repo: "x/y", InstallationID: 99, IssueNumber: 42,
			SenderLogin: "alice", Decision: webhook.MatchActionApprove,
			Comment: "looks good",
		})
		if err != nil {
			t.Fatalf("HandleApprovalCommand: %v", err)
		}
		if len(ar.all) != 0 {
			t.Fatalf("approval rows = %d, want 0 on over-budget refusal", len(ar.all))
		}
		if stage.State != run.StageStateAwaitingApproval {
			t.Errorf("stage state = %q, want awaiting_approval", stage.State)
		}
		refused := commentAuditPayloads(t, au, CategoryApprovalCommentRefused)
		if len(refused) != 1 || refused[0]["reason"] != "plan_budget" || refused[0]["cause"] != "plan_violates_budget" {
			t.Fatalf("approval_comment_refused = %+v, want 1 row with reason=plan_budget cause=plan_violates_budget", refused)
		}
		calls := gh.calls()
		if len(calls) == 0 || !strings.Contains(calls[len(calls)-1].body, "plan_violates_budget") {
			t.Errorf("reply = %+v, want reply naming plan_violates_budget", calls)
		}

		// With --override-budget, comment channel admits it.
		err = s.HandleApprovalCommand(context.Background(), webhook.ApprovalCommandParams{
			Repo: "x/y", InstallationID: 99, IssueNumber: 42,
			SenderLogin: "alice", Decision: webhook.MatchActionApprove,
			Comment: "approved --override-budget",
		})
		if err != nil {
			t.Fatalf("HandleApprovalCommand with override: %v", err)
		}
		if len(ar.all) != 1 || ar.all[0].Decision != approval.DecisionApprove {
			t.Fatalf("approval rows = %+v, want 1 approve row after override", ar.all)
		}
		if stage.State != run.StageStateSucceeded {
			t.Errorf("stage state = %q, want succeeded after override", stage.State)
		}
	})

	t.Run("http refuses over-budget without override and admits with override", func(t *testing.T) {
		s, _, au, st := newPlanGatesHTTPFixture(t, planJSON)
		rec := postApproveStageHTTP(t, s, st.ID, "looks good")
		if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "plan_violates_budget") {
			t.Fatalf("without override: status=%d body=%s, want 422 plan_violates_budget", rec.Code, rec.Body.String())
		}
		rec = postApproveStageHTTP(t, s, st.ID, "looks good --override-budget")
		if rec.Code != http.StatusOK && rec.Code != http.StatusCreated {
			t.Fatalf("with override: status=%d body=%s, want 200/201", rec.Code, rec.Body.String())
		}
		if n := countAudit(au, "plan_budget_override_acknowledged"); n != 1 {
			t.Errorf("plan_budget_override_acknowledged = %d, want 1", n)
		}
	})
}
