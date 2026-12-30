package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/approval"
	"github.com/kuhlman-labs/fishhawk/backend/internal/artifact"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/planreview"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/webhook"
)

// approveNewestPlan is an approve body that names the stage's newest plan.
func approveNewestPlan(t *testing.T, s *Server, stageID uuid.UUID) string {
	t.Helper()
	plans, err := s.stagePlans(context.Background(), stageID)
	if err != nil || len(plans) == 0 {
		t.Fatalf("plans: %v, %v", plans, err)
	}
	return approvePlanBody("approve", plans[0].ID)
}

func approvePlanBody(decision string, id uuid.UUID) string {
	return `{"decision":"` + decision + `","plan_artifact_id":"` + id.String() + `"}`
}

// bindingFixture is a plan stage at its gate with one configured reviewer.
type bindingFixture struct {
	t     *testing.T
	s     *Server
	au    *auditFake
	app   *fakeApprovalRepo
	arts  *fakeArtifactRepo
	stage *run.Stage
	seq   int64
	at    time.Time
}

func newBindingFixture(t *testing.T, reviewers int) *bindingFixture {
	t.Helper()
	s, _, au, stage := newPlanReviewGateServer(t, specPlanReviewers(max(reviewers, 1), 1))
	if reviewers == 0 {
		s, _, au, stage = newPlanReviewGateServer(t, nil)
	}
	arts := newFakeArtifactRepo()
	s.cfg.ArtifactRepo = arts
	return &bindingFixture{t: t, s: s, au: au, app: s.cfg.ApprovalRepo.(*fakeApprovalRepo),
		arts: arts, stage: stage, at: time.Now().UTC().Add(-time.Minute)}
}

func (f *bindingFixture) row(category string, payload any) {
	f.t.Helper()
	f.seq++
	seedReviewEntry(f.t, f.au, f.stage.RunID, f.seq, category, payload)
	f.au.seeded[len(f.au.seeded)-1].StageID = &f.stage.ID
}

// store adds a plan and, when recorded, its plan_generated row.
func (f *bindingFixture) store(recorded bool) uuid.UUID {
	f.t.Helper()
	v := "standard_v1"
	f.at = f.at.Add(time.Second)
	a := &artifact.Artifact{ID: uuid.New(), StageID: f.stage.ID, Kind: artifact.KindPlan, SchemaVersion: &v,
		Content: json.RawMessage(gatedPlanArtifactContent), ContentHash: uuid.NewString(), CreatedAt: f.at}
	f.arts.all = append(f.arts.all, a)
	if recorded {
		f.row("plan_generated", map[string]any{"artifact_id": a.ID.String()})
	}
	return a.ID
}

func (f *bindingFixture) submit(body string, status int, code string) {
	f.t.Helper()
	before := len(f.app.all)
	w := submitApproval(f.t, f.s, f.stage.ID, body)
	if w.Code != status || (code != "" && !strings.Contains(w.Body.String(), `"`+code+`"`)) {
		f.t.Fatalf("status = %d, want %d %s:\n%s", w.Code, status, code, w.Body.String())
	}
	if status == http.StatusOK {
		return
	}
	if len(f.app.all) != before || countAudit(f.au, "approval_submitted") != 0 {
		f.t.Error("a refused decision was recorded")
	}
	if f.stage.State != run.StageStateAwaitingApproval {
		f.t.Errorf("stage = %q, want still awaiting_approval", f.stage.State)
	}
}

func TestSubmitApproval_PlanBinding(t *testing.T) {
	approve := `{"decision":"approve"}`
	t.Run("an older plan's id is refused and names the newest", func(t *testing.T) {
		f := newBindingFixture(t, 0)
		a, b := f.store(true), f.store(true)
		f.submit(approvePlanBody("approve", a), http.StatusConflict, planChangedCode)
		f.submit(approvePlanBody("reject", a), http.StatusConflict, b.String())
		f.submit(approvePlanBody("approve", b), http.StatusOK, "")
		if got := *f.app.all[0].PlanArtifactID; got != b {
			t.Errorf("bound plan = %s, want %s", got, b)
		}
		for _, e := range f.au.appended {
			if e.Category == "approval_submitted" && !strings.Contains(string(e.Payload), `"plan_artifact_id":"`+b.String()+`"`) {
				t.Errorf("approval_submitted does not name the plan: %s", e.Payload)
			}
		}
	})
	t.Run("without an id one plan passes", func(t *testing.T) {
		f := newBindingFixture(t, 0)
		a := f.store(true)
		f.submit(approve, http.StatusOK, "")
		if got := f.app.all[0].PlanArtifactID; got == nil || *got != a {
			t.Errorf("bound plan = %v, want %s: Submit must still compare it", got, a)
		}
	})
	t.Run("without an id two plans of one attempt are refused", func(t *testing.T) {
		f := newBindingFixture(t, 0)
		f.store(true)
		f.store(true)
		f.submit(approve, http.StatusConflict, planIDRequiredCode)
	})
	t.Run("without an id a plan that has no audit row yet is refused", func(t *testing.T) {
		f := newBindingFixture(t, 0)
		f.store(true)
		f.store(false)
		f.submit(approve, http.StatusConflict, planIDRequiredCode)
	})
	markers := []string{"plan_revised", "stage_retried", "stage_override_retried", "run_revived",
		"plan_schema_retry", "plan_scope_retry", "plan_generated_surface_retry"}
	for _, marker := range markers {
		t.Run("without an id one plan since "+marker+" passes, two do not", func(t *testing.T) {
			f := newBindingFixture(t, 0)
			f.store(true)
			f.row(marker, map[string]any{})
			f.store(true)
			if _, ref := f.s.bindPlanDecision(t.Context(), f.stage, approval.DecisionApprove, nil); ref != nil {
				t.Fatalf("refused: %+v", ref)
			}
			f.store(true)
			f.submit(approve, http.StatusConflict, planIDRequiredCode)
		})
	}
	t.Run("a marker after the only plan of the attempt does not hide it", func(t *testing.T) {
		f := newBindingFixture(t, 0)
		f.store(true)
		f.row(CategoryPlanRevised, map[string]any{})
		f.store(true)
		f.row(CategoryStageRetried, map[string]any{})
		f.submit(approve, http.StatusOK, "")
	})
	t.Run("an older plan without an audit row leaves the attempt unknown", func(t *testing.T) {
		f := newBindingFixture(t, 0)
		f.store(false)
		f.store(true)
		f.submit(approve, http.StatusConflict, planIDRequiredCode)
	})
	t.Run("one failed read does not let an unnamed plan through", func(t *testing.T) {
		f := newBindingFixture(t, 0)
		f.store(true)
		f.s.cfg.ArtifactRepo = &listFailsOnce{fakeArtifactRepo: f.arts}
		f.submit(approve, http.StatusOK, "")
		if got := f.app.all[0].PlanArtifactID; got == nil || *got != uuid.Nil {
			t.Errorf("bound plan = %v, want the nil id, which the locked Submit refuses", got)
		}
	})
	t.Run("the plan is named before any gate reads it", func(t *testing.T) {
		f := newBindingFixture(t, 0)
		a := f.store(true)
		f.store(true)
		f.submit(`{"decision":"approve","delegated":true,"plan_artifact_id":"`+a.String()+`"}`, http.StatusConflict, planChangedCode)
	})
	t.Run("without an id a plan stored after the last dispatch passes when the marker was lost", func(t *testing.T) {
		f := newBindingFixture(t, 0)
		f.store(true)
		at := f.at.Add(time.Millisecond)
		f.stage.DispatchedAt = &at
		b := f.store(true)
		f.submit(approve, http.StatusOK, "")
		if got := f.app.all[0].PlanArtifactID; got == nil || *got != b {
			t.Errorf("bound plan = %v, want %s", got, b)
		}
	})
	t.Run("without an id two plans after the last dispatch are refused", func(t *testing.T) {
		f := newBindingFixture(t, 0)
		at := f.at
		f.stage.DispatchedAt = &at
		f.store(true)
		f.store(true)
		f.submit(approve, http.StatusConflict, planIDRequiredCode)
	})
	t.Run("a finished stage is approved again, a failed one is not", func(t *testing.T) {
		f := newBindingFixture(t, 0)
		f.store(true)
		f.stage.State = run.StageStateFailed
		if w := submitApproval(t, f.s, f.stage.ID, approve); w.Code != http.StatusConflict || len(f.app.all) != 0 {
			t.Fatalf("failed stage: status = %d, votes = %d, want 409 and none", w.Code, len(f.app.all))
		}
		f.stage.State = run.StageStateSucceeded
		if w := submitApproval(t, f.s, f.stage.ID, approve); w.Code != http.StatusOK || len(f.app.all) != 1 {
			t.Fatalf("succeeded stage: status = %d, votes = %d, want 200 and one:\n%s", w.Code, len(f.app.all), w.Body.String())
		}
	})
	// The plan landed but the move to the gate failed: the approve recovers it. A
	// plan from before the dispatch is the one a revision is replacing.
	for _, tc := range []struct {
		name   string
		age    time.Duration
		status int
	}{{"of this attempt is approved", time.Millisecond, http.StatusOK}, {"of an earlier attempt is refused", -time.Millisecond, http.StatusConflict}} {
		t.Run("a running stage's plan "+tc.name, func(t *testing.T) {
			for _, named := range []bool{true, false} {
				f := newBindingFixture(t, 0)
				id := f.store(true)
				at := f.at.Add(-tc.age)
				f.stage.DispatchedAt, f.stage.State = &at, run.StageStateRunning
				body := approve
				if named {
					body = approvePlanBody("approve", id)
				}
				w := submitApproval(t, f.s, f.stage.ID, body)
				if want := tc.status == http.StatusOK; w.Code != tc.status || (len(f.app.all) == 1) != want {
					t.Errorf("named %v: status = %d, votes = %d, want %d:\n%s", named, w.Code, len(f.app.all), tc.status, w.Body.String())
				}
			}
		})
	}
	t.Run("a revision marker does not hide a plan of the same dispatch", func(t *testing.T) {
		f := newBindingFixture(t, 0)
		at := f.at
		f.stage.DispatchedAt = &at
		f.store(true)
		f.row(CategoryPlanRevised, map[string]any{})
		f.store(true)
		f.submit(approve, http.StatusConflict, planIDRequiredCode)
	})
	t.Run("a named reject is compared in every state", func(t *testing.T) {
		f := newBindingFixture(t, 0)
		id := f.store(true)
		for _, st := range []run.StageState{run.StageStateRunning, run.StageStateDispatched, run.StageStateAwaitingApproval} {
			f.stage.State = st
			if o := observedPlanStage(f.stage, &id); o == nil || o.State != string(st) || *o.PlanArtifactID != id {
				t.Errorf("%s: observed = %+v, want the state and the plan", st, o)
			}
		}
		f.stage.State = run.StageStateRunning
		if o := observedPlanStage(f.stage, nil); o != nil {
			t.Errorf("observed = %+v, want none: a reject without an id stops a running stage", o)
		}
	})
	t.Run("a marker of another stage does not count", func(t *testing.T) {
		f := newBindingFixture(t, 0)
		f.store(true)
		f.row(CategoryStageRetried, map[string]any{})
		f.au.seeded[len(f.au.seeded)-1].StageID = new(uuid.New())
		f.store(true)
		f.submit(approve, http.StatusConflict, planIDRequiredCode)
	})
	t.Run("a reject without an id is accepted", func(t *testing.T) {
		f := newBindingFixture(t, 0)
		f.store(true)
		f.store(true)
		f.submit(`{"decision":"reject"}`, http.StatusOK, "")
	})
	t.Run("an id on a stage without a plan is refused", func(t *testing.T) {
		f := newBindingFixture(t, 0)
		f.submit(approvePlanBody("approve", uuid.New()), http.StatusConflict, planChangedCode)
	})
	t.Run("an id on another stage type is refused", func(t *testing.T) {
		f := newBindingFixture(t, 0)
		f.stage.Type = run.StageTypeAcceptance
		f.submit(approvePlanBody("approve", uuid.New()), http.StatusBadRequest, "validation_failed")
	})
	t.Run("an unreadable store or audit log refuses", func(t *testing.T) {
		f := newBindingFixture(t, 0)
		a := f.store(true)
		f.store(true)
		f.au.listByCategoryErr = errors.New("boom")
		f.submit(approve, http.StatusInternalServerError, "plan_binding_unverifiable")
		f.arts.listErr = errors.New("boom")
		f.submit(approvePlanBody("approve", a), http.StatusInternalServerError, "plan_binding_unverifiable")
		f.s.cfg.ArtifactRepo = nil
		f.submit(approvePlanBody("approve", a), http.StatusServiceUnavailable, "plan_binding_unverifiable")
	})
	t.Run("the refusals of the locked insert are answered", func(t *testing.T) {
		f := newBindingFixture(t, 0)
		a, late := f.store(true), uuid.New()
		f.app.submitErr = &approval.PlanChangedError{Expected: a, Newest: late}
		f.submit(approve, http.StatusConflict, late.String())
		f.app.submitErr = &approval.StageMovedError{State: "awaiting_approval"}
		f.submit(approve, http.StatusConflict, "invalid_state_transition")
	})
}

func TestSubmitApproval_ReviewsOfTheNewestPlanOnly(t *testing.T) {
	started := planreview.ReviewStartedPayload{ConfiguredAgents: 1}
	verdict := planreview.PlanReviewedPayload{ReviewerKind: "agent", Verdict: planreview.VerdictApprove}
	reviewed := func(f *bindingFixture) uuid.UUID {
		id := f.store(true)
		f.row("plan_review_started", started)
		f.row("plan_reviewed", verdict)
		return id
	}
	t.Run("an earlier plan's reviews do not clear a later one", func(t *testing.T) {
		f := newBindingFixture(t, 1)
		reviewed(f)
		b := f.store(true)
		f.row("plan_review_started", started)
		f.submit(approvePlanBody("approve", b), http.StatusConflict, "agent_review_pending")
		f.row("plan_reviewed", verdict)
		f.submit(approvePlanBody("approve", b), http.StatusOK, "")
	})
	for _, end := range []string{"plan_review_failed", "plan_review_skipped"} {
		t.Run(end+" ends the round", func(t *testing.T) {
			f := newBindingFixture(t, 1)
			reviewed(f)
			b := f.store(true)
			f.row("plan_review_started", started)
			f.row(end, map[string]any{})
			f.submit(approvePlanBody("approve", b), http.StatusOK, "")
		})
	}
	wired := singleReviewerSet{&fakePlanReviewer{}}
	t.Run("a wired reviewer without a started row is waited for", func(t *testing.T) {
		f := newBindingFixture(t, 1)
		f.s.cfg.PlanReviewers = wired
		b := f.store(true)
		f.submit(approvePlanBody("approve", b), http.StatusConflict, "agent_review_pending")
	})
	t.Run("the only plan is waited for without any audit row", func(t *testing.T) {
		f := newBindingFixture(t, 1)
		f.s.cfg.PlanReviewers = wired
		b := f.store(false)
		f.submit(approvePlanBody("approve", b), http.StatusConflict, "agent_review_pending")
		f.arts.all[0].CreatedAt = time.Now().UTC().Add(-24 * time.Hour)
		f.submit(approvePlanBody("approve", b), http.StatusOK, "")
	})
	t.Run("a plan without its audit row is waited for", func(t *testing.T) {
		f := newBindingFixture(t, 1)
		f.s.cfg.PlanReviewers = wired
		reviewed(f)
		b := f.store(false)
		f.submit(approvePlanBody("approve", b), http.StatusConflict, "agent_review_pending")
	})
	t.Run("the wait for a started row ends at the backstop", func(t *testing.T) {
		f := newBindingFixture(t, 1)
		f.s.cfg.PlanReviewers = wired
		f.at = time.Now().UTC().Add(-24 * time.Hour)
		b := f.store(true)
		f.submit(approvePlanBody("approve", b), http.StatusOK, "")
		if countAudit(f.au, "plan_review_backstop_elapsed") != 1 {
			t.Error("the backstop left no row")
		}
	})
	// Without the started row nobody knows how many reviewers are at work, and a
	// reviewer that crashed may name no model.
	t.Run("a lost started row does not end the round early", func(t *testing.T) {
		f := newBindingFixture(t, 2)
		f.s.cfg.PlanReviewers = wired
		b := f.store(true)
		for _, p := range []planreview.ReviewFailedPayload{{Reason: "decode error"}, {ReviewerModel: "m"}} {
			f.row("plan_review_failed", p)
			f.submit(approvePlanBody("approve", b), http.StatusConflict, "agent_review_pending")
		}
		f.arts.all[0].CreatedAt = time.Now().UTC().Add(-24 * time.Hour)
		f.submit(approvePlanBody("approve", b), http.StatusOK, "")
	})
	t.Run("a failure before the round ends the wait", func(t *testing.T) {
		f := newBindingFixture(t, 2)
		f.s.cfg.PlanReviewers = wired
		b := f.store(true)
		f.s.emitPreRoundReviewFailed(withReviewedPlan(t.Context(), b.String()), f.stage.RunID, f.stage.ID,
			"plan_review_failed", planreview.AuthorityAdvisory, "", "build prompt failed", false)
		f.submit(approvePlanBody("approve", b), http.StatusOK, "")
	})
	t.Run("without a wired reviewer nothing is waited for", func(t *testing.T) {
		f := newBindingFixture(t, 1)
		b := f.store(true)
		f.submit(approvePlanBody("approve", b), http.StatusOK, "")
	})
	named := func(id uuid.UUID) map[string]any {
		return map[string]any{"configured_agents": 1, "reviewer_kind": "agent", "verdict": "approve", "plan_artifact_id": id.String()}
	}
	for _, late := range []string{"plan_reviewed", "plan_review_failed", "plan_review_skipped"} {
		t.Run("a late "+late+" of the earlier plan does not count", func(t *testing.T) {
			f := newBindingFixture(t, 1)
			a := f.store(true)
			f.row("plan_review_started", named(a))
			b := f.store(true)
			f.row("plan_review_started", named(b))
			f.row(late, named(a))
			f.submit(approvePlanBody("approve", b), http.StatusConflict, "agent_review_pending")
			f.row(late, named(b))
			f.submit(approvePlanBody("approve", b), http.StatusOK, "")
		})
	}
	t.Run("a workflow v2 agent list is counted, and so are personas", func(t *testing.T) {
		f := newBindingFixture(t, 1)
		rn, err := f.s.cfg.RunRepo.GetRun(t.Context(), f.stage.RunID)
		if err != nil {
			t.Fatal(err)
		}
		rn.WorkflowSpec = []byte(strings.Replace(string(specPlanReviewers(1, 1)), "agent: 1\n", "agents: [{provider: claudecode}, {provider: codex}]\n", 1))
		if cfg := f.s.resolveStageReviewers(t.Context(), rn, "plan"); cfg == nil || cfg.Agent != 0 || cfg.AgentCount() != 2 {
			t.Fatalf("reviewers = %+v, want a list of two", cfg)
		}
		b := f.store(true)
		f.row("plan_review_started", planreview.ReviewStartedPayload{ConfiguredAgents: 3})
		f.row("plan_reviewed", verdict)
		f.row("plan_review_skipped", map[string]any{})
		f.submit(approvePlanBody("approve", b), http.StatusConflict, "agent_review_pending")
		f.row("plan_review_failed", map[string]any{})
		f.submit(approvePlanBody("approve", b), http.StatusOK, "")
	})
	t.Run("the backstop runs from the newest round", func(t *testing.T) {
		f := newBindingFixture(t, 1)
		f.store(true)
		f.row("plan_review_started", started)
		f.au.seeded[len(f.au.seeded)-1].Timestamp = time.Now().UTC().Add(-24 * time.Hour)
		b := f.store(true)
		f.row("plan_review_started", started)
		f.submit(approvePlanBody("approve", b), http.StatusConflict, "agent_review_pending")
	})
}

// The insert decides again under the stage lock: a stage that finished after the
// handler read it takes no plan.
func TestShipPlan_LockedInsertRefuses(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()
	s, sf, ar, au, rr := newPlanServer(t, runID, stageID)
	rr.getStages[stageID] = &run.Stage{ID: stageID, RunID: runID, Type: run.StageTypePlan, State: run.StageStateRunning}
	priv, _ := sf.issue(t, runID)
	ar.createErr = &artifact.StageSettledError{State: "succeeded"}
	w := shipPlanRequest(t, s, runID, stageID, priv, validPlanBytes(t), "")
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), `"stage_terminal"`) || !strings.Contains(w.Body.String(), `"succeeded"`) {
		t.Fatalf("status = %d, want 409 stage_terminal:\n%s", w.Code, w.Body.String())
	}
	if !slices.Equal(ar.lastCreate.RefuseStageStates, terminalStageStates) {
		t.Errorf("refused states = %v, want the insert to refuse a finished stage under the lock", ar.lastCreate.RefuseStageStates)
	}
	if len(au.appended) != 0 || len(rr.transitionStageCalls) != 0 {
		t.Errorf("a refused upload left rows=%d transitions=%d", len(au.appended), len(rr.transitionStageCalls))
	}
	for _, st := range []run.StageState{run.StageStatePending, run.StageStateAwaitingHostDispatch, run.StageStateDispatched, run.StageStateRunning,
		run.StageStateAwaitingApproval, run.StageStateAwaitingInput, run.StageStateSucceeded, run.StageStateFailed, run.StageStateCancelled, run.StageStateSuperseded} {
		if slices.Contains(terminalStageStates, string(st)) != st.IsTerminal() {
			t.Errorf("terminalStageStates disagrees with IsTerminal on %s", st)
		}
	}
}

// listFailsOnce fails the first plan read and no later one.
type listFailsOnce struct {
	*fakeArtifactRepo
	done bool
}

func (l *listFailsOnce) ListForStage(ctx context.Context, id uuid.UUID) ([]*artifact.Artifact, error) {
	if !l.done {
		l.done = true
		return nil, errors.New("boom")
	}
	return l.fakeArtifactRepo.ListForStage(ctx, id)
}

func secondPlan(t *testing.T) []byte {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(validPlanBytes(t), &m); err != nil {
		t.Fatal(err)
	}
	m["summary"] = "The revised plan."
	b, _ := json.Marshal(m)
	return b
}

// A restart must see that the newer round is unfinished, although a review of
// the earlier plan landed after it started.
func TestCountLandedReviewTerminals_OfTheRoundsPlan(t *testing.T) {
	f := newBindingFixture(t, 1)
	a, b := f.store(true), f.store(true)
	row := func(id uuid.UUID) map[string]any { return map[string]any{"plan_artifact_id": id.String()} }
	f.row("plan_review_started", row(b))
	started := f.seq
	f.row("plan_reviewed", row(a))
	stage, _ := reviewStageKindByLabel("plan")
	for _, want := range []int{0, 1, 2} {
		if n, err := f.s.countLandedReviewTerminals(t.Context(), f.stage.RunID, stage, started); err != nil || n != want {
			t.Fatalf("landed = %d, %v; want %d", n, err, want)
		}
		if want == 0 {
			f.row("plan_review_failed", row(b))
		} else {
			f.row("plan_review_skipped", map[string]any{})
		}
	}
}

// Every row a review round writes names the plan it is about.
func TestShipPlan_ReviewRowsNameThePlan(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()
	s, sf, ar, au, rr := newPlanServer(t, runID, stageID)
	rr.getStages[stageID] = &run.Stage{ID: stageID, RunID: runID, Type: run.StageTypePlan, State: run.StageStateRunning}
	rr.getRuns[runID] = &run.Run{ID: runID, WorkflowID: "feature_change", WorkflowSpec: specPlanReviewers(1, 1)}
	for name, wired := range map[string]ReviewerSet{"reviewed": singleReviewerSet{&fakePlanReviewer{verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove}, model: "m"}}, "skipped": nil} {
		t.Run(name, func(t *testing.T) {
			rr.getStages[stageID].State = run.StageStateRunning
			s.cfg.PlanReviewers = wired
			priv, _ := sf.issue(t, runID)
			body := validPlanBytes(t)
			if wired == nil {
				body = secondPlan(t)
			}
			before := len(au.appended)
			if w := shipPlanRequest(t, s, runID, stageID, priv, body, ""); w.Code != http.StatusCreated {
				t.Fatalf("plan = %d: %s", w.Code, w.Body.String())
			}
			s.bgReviews.Wait()
			id, rows := ar.all[len(ar.all)-1].ID.String(), 0
			for _, e := range au.appended[before:] {
				if strings.HasPrefix(e.Category, "plan_review") {
					rows++
					if got := planreview.PlanArtifactID(e.Payload); got != id {
						t.Errorf("%s names plan %q, want %s", e.Category, got, id)
					}
				}
			}
			if rows == 0 {
				t.Error("no review row was written")
			}
		})
	}
}

// afterFirstReviewRead runs then once, after the first read of the verdicts.
type afterFirstReviewRead struct {
	*auditFake
	then func()
}

func (a *afterFirstReviewRead) ListForRunByCategory(ctx context.Context, id uuid.UUID, category string) ([]*audit.Entry, error) {
	rows, err := a.auditFake.ListForRunByCategory(ctx, id, category)
	if category == "plan_reviewed" && a.then != nil {
		then := a.then
		a.then = nil
		then()
	}
	return rows, err
}

func TestAutoDrive_PlanBinding(t *testing.T) {
	body := json.RawMessage(gatedPlanArtifactContent)
	t.Run("nor on the delegated route", func(t *testing.T) {
		s, _, au, _, arts, stage := newArchitecturalDecisionApprovalServer(t)
		plans := []*artifact.Artifact{}
		for range 2 {
			seedStandardPlanArtifact(t, arts, stage.ID, inBudgetPlanBytes(t))
			plans = append(plans, arts.all[len(arts.all)-1])
		}
		plans[1].CreatedAt = plans[0].CreatedAt.Add(time.Second)
		seedReviewEntry(t, au, stage.RunID, 6, "plan_generated", map[string]any{"artifact_id": plans[1].ID.String()})
		seedReviewEntry(t, au, stage.RunID, 7, "plan_review_failed", map[string]any{})
		w := submitApproval(t, s, stage.ID, `{"decision":"approve","delegated":true,"plan_artifact_id":"`+plans[1].ID.String()+`"}`)
		if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "delegation_condition_unmet") || countAudit(au, "approval_submitted") != 0 {
			t.Fatalf("status = %d, want 403 delegation_condition_unmet:\n%s", w.Code, w.Body.String())
		}
	})
	t.Run("the earlier plan's verdicts do not allow a delegated approval", func(t *testing.T) {
		s, _, au, _, arts, stage := newArchitecturalDecisionApprovalServer(t)
		for range 2 {
			seedStandardPlanArtifact(t, arts, stage.ID, inBudgetPlanBytes(t))
		}
		b := arts.all[1]
		b.CreatedAt = arts.all[0].CreatedAt.Add(time.Second)
		seedReviewEntry(t, au, stage.RunID, 6, "plan_generated", map[string]any{"artifact_id": b.ID.String()})
		// The later plan's round starts and ends while the request runs.
		s.cfg.AuditRepo = &afterFirstReviewRead{auditFake: au, then: func() {
			seedReviewEntry(t, au, stage.RunID, 7, "plan_review_started", map[string]any{"configured_agents": 1, "plan_artifact_id": b.ID.String()})
			seedReviewEntry(t, au, stage.RunID, 8, "plan_reviewed", map[string]any{"verdict": "reject", "plan_artifact_id": b.ID.String()})
		}}
		w := submitApproval(t, s, stage.ID, `{"decision":"approve","delegated":true,"plan_artifact_id":"`+b.ID.String()+`"}`)
		if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "delegation_condition_unmet") || countAudit(au, "approval_submitted") != 0 {
			t.Fatalf("status = %d, want 403 delegation_condition_unmet:\n%s", w.Code, w.Body.String())
		}
	})
	t.Run("a plan whose own round never started is not approved", func(t *testing.T) {
		s, repo, au, arts, runID, stages := newArchitecturalDecisionServer(t)
		seedStandardPlanArtifact(t, arts, stages[0].ID, body)
		seedStandardPlanArtifact(t, arts, stages[0].ID, body)
		seedReviewEntry(t, au, runID, 4, "plan_generated", map[string]any{"artifact_id": arts.all[0].ID.String()})
		seedReviewEntry(t, au, runID, 5, "plan_revised", map[string]any{})
		seedReviewEntry(t, au, runID, 6, "plan_generated", map[string]any{"artifact_id": arts.all[1].ID.String()})
		seedReviewEntry(t, au, runID, 7, "plan_review_failed", map[string]any{})
		seedReviewEntry(t, au, runID, 8, "plan_review_failed", map[string]any{})
		if st := s.planReviewSettled(t.Context(), stages[0]); st.pending || st.landed != 2 || st.ownRound {
			t.Fatalf("state = %+v, want a settled round that never started", st)
		}
		out, err := s.AutoDriveRunGate(t.Context(), getRun(t, repo, runID), campaignOperatorIdentity(), nil, nil)
		if err != nil || out.Acted || countAudit(au, "approval_submitted") != 0 {
			t.Fatalf("outcome = %+v, err %v, want observe-only", out, err)
		}
	})
	t.Run("a plan stored after the verdicts is not approved", func(t *testing.T) {
		s, repo, au, arts, runID, stages := newArchitecturalDecisionServer(t)
		seedStandardPlanArtifact(t, arts, stages[0].ID, body)
		seedStandardPlanArtifact(t, arts, stages[0].ID, body)
		out, err := s.AutoDriveRunGate(t.Context(), getRun(t, repo, runID), campaignOperatorIdentity(), nil, nil)
		if err != nil || out.Acted || countAudit(au, "approval_submitted") != 0 {
			t.Fatalf("outcome = %+v, err %v, want observe-only", out, err)
		}
	})
	t.Run("a verdict that lands after the first evaluation counts", func(t *testing.T) {
		s, repo, au, arts, runID, stages := newArchitecturalDecisionServer(t)
		seedStandardPlanArtifact(t, arts, stages[0].ID, body)
		if _, ok := s.autoDrivePlanBinding(t.Context(), getRun(t, repo, runID), stages[0], nil); !ok {
			t.Fatal("a clean round was not bound")
		}
		seedReviewEntry(t, au, runID, 9, "plan_reviewed", planreview.PlanReviewedPayload{ReviewerKind: "agent", Verdict: planreview.VerdictReject})
		if _, ok := s.autoDrivePlanBinding(t.Context(), getRun(t, repo, runID), stages[0], nil); ok {
			t.Error("a rejected plan was bound")
		}
	})
	t.Run("a round ended by the backstop leaves no row", func(t *testing.T) {
		f := newBindingFixture(t, 1)
		id := f.store(true)
		f.row("plan_review_started", map[string]any{"configured_agents": 1, "plan_artifact_id": id.String()})
		f.au.seeded[len(f.au.seeded)-1].Timestamp = time.Now().Add(-24 * time.Hour)
		if st := f.s.planReviewSettled(t.Context(), f.stage); st.pending || st.elapsed == 0 || st.delegable() {
			t.Errorf("state = %+v, want an elapsed round that cannot be delegated", st)
		}
		if countAudit(f.au, "plan_review_backstop_elapsed") != 0 {
			t.Error("reading the gate recorded an approval past the backstop")
		}
	})
	t.Run("the approval carries the evaluated plan", func(t *testing.T) {
		s, repo, _, arts, runID, stages := newArchitecturalDecisionServer(t)
		seedStandardPlanArtifact(t, arts, stages[0].ID, body)
		out, err := s.AutoDriveRunGate(t.Context(), getRun(t, repo, runID), campaignOperatorIdentity(), nil, nil)
		if err != nil || !out.Acted {
			t.Fatalf("outcome = %+v, err %v, want acted", out, err)
		}
		if got := s.cfg.ApprovalRepo.(*fakeApprovalRepo).all[0].PlanArtifactID; got == nil || *got != arts.all[0].ID {
			t.Errorf("bound plan = %v, want %s", got, arts.all[0].ID)
		}
	})
	t.Run("a plan that changed during the pass is not an error", func(t *testing.T) {
		s, repo, _, arts, runID, stages := newArchitecturalDecisionServer(t)
		seedStandardPlanArtifact(t, arts, stages[0].ID, body)
		s.cfg.ApprovalRepo.(*fakeApprovalRepo).submitErr = &approval.PlanChangedError{}
		out, err := s.AutoDriveRunGate(t.Context(), getRun(t, repo, runID), campaignOperatorIdentity(), nil, nil)
		if err != nil || out.Acted {
			t.Fatalf("outcome = %+v, err %v, want observe-only", out, err)
		}
	})
}

func TestHandleApprovalCommand_PlanBinding(t *testing.T) {
	approve := webhook.ApprovalCommandParams{Repo: "x/y", IssueNumber: 42, InstallationID: 99,
		SenderLogin: "alice", Decision: webhook.MatchActionApprove}
	check := func(t *testing.T, ar *fakeApprovalRepo, au *auditCompleteAuditFake, stage *run.Stage, code string) {
		t.Helper()
		if len(ar.all) != 0 || stage.State != run.StageStateAwaitingApproval {
			t.Errorf("approvals = %d, stage = %s, want nothing recorded", len(ar.all), stage.State)
		}
		if got := refusalEntries(t, au); len(got) != 1 || !strings.Contains(string(got[0].Payload), code) {
			t.Errorf("refusal rows = %v, want one naming %s", got, code)
		}
	}
	t.Run("two plans", func(t *testing.T) {
		s, ar, gh, au, stage, arts := slashApprovalFixtureWithStage(t)
		for range 2 {
			seedStandardPlanArtifact(t, arts.fakeArtifactRepo, stage.ID, json.RawMessage(gatedPlanArtifactContent))
		}
		if err := s.HandleApprovalCommand(t.Context(), approve); err != nil {
			t.Fatal(err)
		}
		check(t, ar, au, stage, planIDRequiredCode)
		if c := gh.calls(); len(c) != 1 || !strings.Contains(c[0].body, "Nothing was recorded") {
			t.Errorf("replies = %v", commentBodies(c))
		}
	})
	t.Run("the plan changed under the comment", func(t *testing.T) {
		s, ar, _, au, stage, _ := slashApprovalFixtureWithStage(t)
		ar.submitErr = &approval.PlanChangedError{Expected: uuid.New(), Newest: uuid.New()}
		if err := s.HandleApprovalCommand(t.Context(), approve); err != nil {
			t.Fatal(err)
		}
		check(t, ar, au, stage, planChangedCode)
	})
	t.Run("one plan is bound", func(t *testing.T) {
		s, ar, _, _, stage, arts := slashApprovalFixtureWithStage(t)
		seedStandardPlanArtifact(t, arts.fakeArtifactRepo, stage.ID, json.RawMessage(gatedPlanArtifactContent))
		if err := s.HandleApprovalCommand(t.Context(), approve); err != nil {
			t.Fatal(err)
		}
		if len(ar.all) != 1 || ar.all[0].PlanArtifactID == nil || *ar.all[0].PlanArtifactID != arts.all[0].ID {
			t.Errorf("approvals = %+v, want one bound to %s", ar.all, arts.all[0].ID)
		}
	})
}
