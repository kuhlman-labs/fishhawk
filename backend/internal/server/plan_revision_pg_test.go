package server

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kuhlman-labs/fishhawk/backend/internal/approval"
	"github.com/kuhlman-labs/fishhawk/backend/internal/artifact"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/orchestrator"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/planreview"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/signing"
	"github.com/kuhlman-labs/fishhawk/backend/internal/tracestore"
)

const planRevisionSpec = `version: "2"
workflows:
  feature_change:
    stages:
      - id: plan
        type: plan
        executor: {agent: claude-code}
        reviewers:
          authority: advisory
          agents: [{provider: claudecode}, {provider: codex}]
          human: 1
        produces: [{artifact: plan, schema: standard_v1}]
      - id: implement
        type: implement
        executor: {agent: claude-code, timeout: 60m}
`

// planRevision drives one run over the server's routes and PostgreSQL, in the
// order the runner uses: prompt, trace, plan.
type planRevision struct {
	t          *testing.T
	s          *Server
	runs       run.Repository
	run        uuid.UUID
	plan, impl uuid.UUID
	priv       ed25519.PrivateKey
	bearer     string
	reviewer   *heldReviewer
	pool       *pgxpool.Pool
	// number is what the current runner's prompt named as its attempt. It goes
	// with the runner's uploads.
	number int
}

// heldReviewer waits in every review until hold is closed; without one it does
// not wait.
type heldReviewer struct {
	*fakePlanReviewer
	hold chan struct{}
	// during runs inside every review, before its verdict.
	during func()
}

func (h *heldReviewer) Review(ctx context.Context, p string) (*planreview.ReviewVerdict, string, error) {
	if h.hold != nil {
		<-h.hold
	}
	if h.during != nil {
		h.during()
	}
	return h.fakePlanReviewer.Review(ctx, p)
}

// afterSubmit runs then after the vote was recorded.
type afterSubmit struct {
	approval.Repository
	then func()
}

func (a *afterSubmit) Submit(ctx context.Context, p approval.SubmitParams) (*approval.SubmitResult, error) {
	out, err := a.Repository.Submit(ctx, p)
	a.then()
	return out, err
}

func newPlanRevision(t *testing.T) *planRevision { return newPlanRevisionFor(t, planRevisionSpec) }

func newPlanRevisionFor(t *testing.T, workflow string) *planRevision {
	t.Helper()
	pool := pgtest.NewPool(t)
	runs, sigs := run.NewPostgresRepository(pool), signing.NewPostgresRepository(pool)
	arts, tok := artifact.NewPostgresRepository(pool), stubToken("write:approvals", "write:runs", "read:runs", "write:stages")
	reviewer := &heldReviewer{fakePlanReviewer: &fakePlanReviewer{verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove}, model: "m"}}
	s := New(Config{Addr: "127.0.0.1:0", RunRepo: runs, SigningRepo: sigs, ArtifactRepo: arts,
		AuditRepo: audit.NewPostgresRepository(pool), ApprovalRepo: approval.NewPostgresRepository(pool),
		TraceStore: tracestore.NewMem(), APITokenRepo: tok, PlanReviewers: singleReviewerSet{reviewer},
		Orchestrator: &orchestrator.Orchestrator{Runs: runs, Artifacts: arts}})
	ctx := t.Context()
	r, err := runs.CreateRun(ctx, run.CreateRunParams{Repo: "x/y", WorkflowID: "feature_change", WorkflowSHA: "abc",
		TriggerSource: run.TriggerCLI, WorkflowSpec: []byte(workflow)})
	if err != nil {
		t.Fatal(err)
	}
	f := &planRevision{t: t, s: s, reviewer: reviewer, pool: pool, runs: runs, run: r.ID, bearer: tok.tok.PlainText}
	for i, typ := range []run.StageType{run.StageTypePlan, run.StageTypeImplement} {
		st, err := runs.CreateStage(ctx, run.CreateStageParams{RunID: r.ID, Sequence: i, Type: typ,
			ExecutorKind: run.ExecutorAgent, ExecutorRef: "claude-code", RequiresApproval: i == 0})
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			f.plan = st.ID
		} else {
			f.impl = st.ID
		}
	}
	if _, err := s.cfg.Orchestrator.Advance(ctx, r.ID); err != nil {
		t.Fatal(err)
	}
	key, err := sigs.Issue(ctx, r.ID, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	f.priv = key.PrivateKey
	return f
}

// call sends one request through the server's mux: signed like the runner's, or
// with the operator's token.
func (f *planRevision) call(method, path string, signed []byte, body string, want int) string {
	f.t.Helper()
	return f.callAs("", method, path, signed, body, want)
}

// callAs is call with an attempt header; an empty one is not sent.
func (f *planRevision) callAs(attempt, method, path string, signed []byte, body string, want int) string {
	f.t.Helper()
	w := f.serve(attempt, method, path, signed, body)
	if w.Code != want {
		f.t.Fatalf("%s %s = %d, want %d:\n%s", method, path, w.Code, want, w.Body.String())
	}
	return w.Body.String()
}

func (f *planRevision) serve(attempt, method, path string, signed []byte, body string) *httptest.ResponseRecorder {
	payload := []byte(body)
	req := httptest.NewRequest(method, path, bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	if signed != nil {
		req.Header.Set("X-Fishhawk-Signature", hex.EncodeToString(ed25519.Sign(f.priv, signing.ComputeMessage(signed))))
	} else {
		req.Header.Set("Authorization", "Bearer "+f.bearer)
	}
	if attempt != "" {
		req.Header.Set(stageExecutionHeader, attempt)
	}
	w := httptest.NewRecorder()
	f.s.Handler().ServeHTTP(w, req)
	return w
}

// prompt is asked for by a runner that was started for the stage's current
// attempt.
func (f *planRevision) prompt(stage uuid.UUID) string {
	f.t.Helper()
	got := f.promptAs(strconv.Itoa(f.stage(stage).Attempt()), stage, http.StatusOK)
	var resp struct {
		StageExecution int `json:"stage_execution"`
	}
	if err := json.Unmarshal([]byte(got), &resp); err != nil || resp.StageExecution < 1 {
		f.t.Fatalf("the prompt names no attempt (%v): %s", err, got)
	}
	f.number = resp.StageExecution
	return got
}

func (f *planRevision) promptAs(attempt string, stage uuid.UUID, want int) string {
	f.t.Helper()
	return f.callAs(attempt, http.MethodGet, "/v0/stages/"+stage.String()+"/prompt", []byte("prompt:"+stage.String()), "", want)
}

func (f *planRevision) stage(id uuid.UUID) *run.Stage {
	f.t.Helper()
	st, err := f.runs.GetStage(context.Background(), id)
	if err != nil {
		f.t.Fatal(err)
	}
	return st
}

func (f *planRevision) state(want run.StageState) {
	f.t.Helper()
	st, err := f.runs.GetStage(context.Background(), f.plan)
	if err != nil || st.State != want {
		f.t.Fatalf("plan stage = %v, %v; want %s", st, err, want)
	}
}

func (f *planRevision) trace() {
	f.t.Helper()
	attempt := ""
	if f.number > 0 {
		attempt = strconv.Itoa(f.number)
	}
	for _, variant := range []string{"raw", "redacted"} {
		f.traceAs(attempt, f.plan, variant, []byte("bundle"), http.StatusAccepted)
	}
}

// traceAs sends one trace; an empty attempt names none.
func (f *planRevision) traceAs(attempt string, stage uuid.UUID, variant string, bundle []byte, want int) string {
	f.t.Helper()
	return f.callAs(attempt, http.MethodPost, "/v0/runs/"+f.run.String()+"/trace?stage_id="+stage.String()+"&variant="+variant,
		bundle, string(bundle), want)
}

func (f *planRevision) upload(body []byte, want int) string {
	f.t.Helper()
	return f.uploadAs(strconv.Itoa(f.number), body, want)
}

func (f *planRevision) uploadAs(attempt string, body []byte, want int) string {
	f.t.Helper()
	return f.callAs(attempt, http.MethodPost, f.uploadPath(), body, string(body), want)
}

func (f *planRevision) uploadPath() string {
	return "/v0/runs/" + f.run.String() + "/plan?stage_id=" + f.plan.String()
}

// ship is one planning attempt without the wait for its reviews: it returns the
// id of the stored plan.
func (f *planRevision) ship(body []byte) string {
	f.t.Helper()
	f.prompt(f.plan)
	f.trace()
	var got planResponse
	if err := json.Unmarshal([]byte(f.upload(body, http.StatusCreated)), &got); err != nil {
		f.t.Fatal(err)
	}
	f.state(run.StageStateAwaitingApproval)
	return got.ID.String()
}

func (f *planRevision) attempt(body []byte) string {
	f.t.Helper()
	id := f.ship(body)
	f.s.bgReviews.Wait()
	return id
}

func (f *planRevision) revise() {
	f.t.Helper()
	f.call(http.MethodPost, "/v0/stages/"+f.plan.String()+"/revise", nil, `{"constraint":"use the existing helper","force_additional_pass":true}`, http.StatusOK)
}

// implementsB approves and checks that the implement stage works from plan B.
func (f *planRevision) implementsB(planID, approve string) {
	f.t.Helper()
	f.call(http.MethodPost, "/v0/stages/"+f.plan.String()+"/approvals", nil, approve, http.StatusOK)
	f.state(run.StageStateSucceeded)
	rows, err := f.s.cfg.AuditRepo.ListForRunByCategory(f.t.Context(), f.run, "approval_submitted")
	if err != nil || len(rows) != 1 || !strings.Contains(string(rows[0].Payload), planID) {
		f.t.Errorf("approval_submitted = %v, %v; want one row naming plan %s", rows, err, planID)
	}
	st, err := f.runs.GetStage(f.t.Context(), f.impl)
	if err != nil || st.State != run.StageStateDispatched {
		f.t.Fatalf("implement stage = %+v, %v; want dispatched", st, err)
	}
	if got := f.prompt(f.impl); !strings.Contains(got, "The revised plan.") {
		f.t.Errorf("the implement prompt does not carry plan B:\n%s", got)
	}
}

func TestPlanRevision_RunnerOrderOnPostgres(t *testing.T) {
	const approve = `{"decision":"approve"}`
	named := func(id string) string { return `{"decision":"approve","plan_artifact_id":"` + id + `"}` }
	approvals := func(f *planRevision) string { return "/v0/stages/" + f.plan.String() + "/approvals" }

	t.Run("revision", func(t *testing.T) {
		f := newPlanRevision(t)
		a := f.attempt(validPlanBytes(t))
		f.revise()
		b := f.attempt(secondPlan(t))
		if got := f.call(http.MethodPost, approvals(f), nil, named(a), http.StatusConflict); !strings.Contains(got, b) {
			t.Errorf("the refusal of plan A does not name plan B: %s", got)
		}
		f.implementsB(b, named(b))
	})
	t.Run("the reviews of the earlier plan do not open the gate", func(t *testing.T) {
		f := newPlanRevision(t)
		f.attempt(validPlanBytes(t))
		f.revise()
		f.reviewer.hold = make(chan struct{})
		b := f.ship(secondPlan(t))
		for _, body := range []string{named(b), approve} {
			if got := f.call(http.MethodPost, approvals(f), nil, body, http.StatusConflict); !strings.Contains(got, "agent_review_pending") {
				t.Errorf("refusal = %s, want agent_review_pending", got)
			}
		}
		close(f.reviewer.hold)
		f.s.bgReviews.Wait()
		f.implementsB(b, named(b))
	})
	t.Run("schema retry inside a revision", func(t *testing.T) {
		f := newPlanRevision(t)
		f.attempt(validPlanBytes(t))
		f.revise()
		f.prompt(f.plan)
		f.trace()
		if got := f.upload(invalidPlanBytes(), http.StatusBadRequest); !strings.Contains(got, `"retry_scheduled":true`) {
			t.Fatalf("no retry was scheduled: %s", got)
		}
		b := f.attempt(secondPlan(t))
		f.implementsB(b, named(b))
	})
	t.Run("an old client sends no id", func(t *testing.T) {
		f := newPlanRevision(t)
		f.attempt(validPlanBytes(t))
		f.revise()
		b := f.attempt(secondPlan(t))
		f.implementsB(b, approve)
	})
	t.Run("a revision that brings the same plan again", func(t *testing.T) {
		f := newPlanRevision(t)
		a := f.attempt(validPlanBytes(t))
		f.revise()
		b := f.attempt(validPlanBytes(t))
		if a == b {
			t.Errorf("the new attempt got the earlier attempt's plan %s", a)
		}
		f.call(http.MethodPost, approvals(f), nil, named(a), http.StatusConflict)
		f.call(http.MethodPost, approvals(f), nil, named(b), http.StatusOK)
		f.state(run.StageStateSucceeded)
	})
	// The decision was made on attempt A. It must not be recorded for plan B, and
	// the same person must still be able to decide on plan B.
	t.Run("a decision does not carry over to the next attempt", func(t *testing.T) {
		f := newPlanRevision(t)
		f.attempt(validPlanBytes(t))
		old, err := f.runs.GetStage(t.Context(), f.plan)
		if err != nil {
			t.Fatal(err)
		}
		f.revise()
		b := f.attempt(secondPlan(t))
		id := uuid.MustParse(b)
		for _, d := range []approval.Decision{approval.DecisionApprove, approval.DecisionReject} {
			p := approveActionParams{Stage: old, Decision: d}
			if d == approval.DecisionApprove {
				p.PlanArtifactID = &id
			}
			var moved *approval.StageMovedError
			if _, err := f.s.approveStageAs(t.Context(), Identity{Subject: "operator"}, p); !errors.As(err, &moved) {
				t.Errorf("%s: err = %v, want StageMovedError", d, err)
			}
			f.state(run.StageStateAwaitingApproval)
		}
		// The second line of defence, for a revision between the vote and here.
		var redispatched run.StageAttemptChangedError
		if _, err := f.s.advanceStage(t.Context(), old, approval.DecisionApprove, &id); !errors.As(err, &redispatched) {
			t.Errorf("err = %v, want StageAttemptChangedError", err)
		}
		f.state(run.StageStateAwaitingApproval)
		f.implementsB(b, named(b))
	})
	// Another plan lands between the vote and the advance. Implement works from
	// the newest plan, so the vote for A must not open the way for B.
	t.Run("the advance is pinned to the approved plan", func(t *testing.T) {
		f := newPlanRevision(t)
		a := uuid.MustParse(f.attempt(validPlanBytes(t)))
		st, err := f.runs.GetStage(t.Context(), f.plan)
		if err != nil {
			t.Fatal(err)
		}
		var b planResponse
		if err := json.Unmarshal([]byte(f.upload(secondPlan(t), http.StatusCreated)), &b); err != nil {
			t.Fatal(err)
		}
		f.s.bgReviews.Wait()
		var changed run.StagePlanChangedError
		if _, err := f.s.advanceStage(t.Context(), st, approval.DecisionApprove, &a); !errors.As(err, &changed) || changed.Newest != b.ID {
			t.Errorf("err = %v, want StagePlanChangedError naming %s", err, b.ID)
		}
		f.state(run.StageStateAwaitingApproval)
		if got := f.call(http.MethodPost, approvals(f), nil, approve, http.StatusConflict); !strings.Contains(got, planIDRequiredCode) {
			t.Errorf("refusal = %s, want %s", got, planIDRequiredCode)
		}
		f.implementsB(b.ID.String(), named(b.ID.String()))
	})
	t.Run("a plan that lands inside the approval request", func(t *testing.T) {
		f := newPlanRevision(t)
		a := f.attempt(validPlanBytes(t))
		f.s.cfg.ApprovalRepo = &afterSubmit{Repository: f.s.cfg.ApprovalRepo, then: func() {
			f.upload(secondPlan(t), http.StatusCreated)
		}}
		if got := f.call(http.MethodPost, approvals(f), nil, named(a), http.StatusConflict); !strings.Contains(got, "cancel this run") {
			t.Errorf("the refusal does not name the way out: %s", got)
		}
		f.s.bgReviews.Wait()
		f.state(run.StageStateAwaitingApproval)
	})
	// A recorded reject stops the stage in whatever state it is by then: the vote
	// is used up, so a stage left open could not be rejected again.
	const reject = `{"decision":"reject"}`
	for name, named := range map[string]bool{"without an id": false, "with the plan's id": true} {
		t.Run("a revised stage that waits for its runner is rejected "+name, func(t *testing.T) {
			f := newPlanRevision(t)
			a := f.attempt(validPlanBytes(t))
			for _, to := range []run.StageState{run.StageStatePending, run.StageStateAwaitingHostDispatch} {
				if _, err := f.runs.TransitionStage(t.Context(), f.plan, to, nil); err != nil {
					t.Fatal(err)
				}
			}
			body := reject
			if named {
				body = `{"decision":"reject","plan_artifact_id":"` + a + `"}`
			}
			f.call(http.MethodPost, approvals(f), nil, body, http.StatusOK)
			f.state(run.StageStateFailed)
		})
	}
	t.Run("a running stage that reaches the gate after the vote is rejected", func(t *testing.T) {
		f := newPlanRevision(t)
		f.prompt(f.plan)
		f.state(run.StageStateRunning)
		f.s.cfg.ApprovalRepo = &afterSubmit{Repository: f.s.cfg.ApprovalRepo, then: func() {
			f.trace()
			f.upload(validPlanBytes(t), http.StatusCreated)
			f.state(run.StageStateAwaitingApproval)
		}}
		f.call(http.MethodPost, approvals(f), nil, reject, http.StatusOK)
		f.s.bgReviews.Wait()
		f.state(run.StageStateFailed)
	})
	t.Run("a revision that arrives after a recorded reject is stopped with it", func(t *testing.T) {
		f := newPlanRevision(t)
		a := f.attempt(validPlanBytes(t))
		f.s.cfg.ApprovalRepo = &afterSubmit{Repository: f.s.cfg.ApprovalRepo, then: f.revise}
		f.call(http.MethodPost, approvals(f), nil, `{"decision":"reject","plan_artifact_id":"`+a+`"}`, http.StatusOK)
		f.state(run.StageStateFailed)
	})
	t.Run("a plan that lands inside the approval of a running stage", func(t *testing.T) {
		f := newPlanRevision(t)
		f.prompt(f.plan)
		f.state(run.StageStateRunning)
		arts, v := f.s.cfg.ArtifactRepo, "standard_v1"
		store := func(body []byte) uuid.UUID {
			a, err := arts.Create(t.Context(), artifact.CreateParams{StageID: f.plan, Kind: artifact.KindPlan,
				SchemaVersion: &v, Content: body, ContentHash: sha256Hex(body)})
			if err != nil {
				t.Fatal(err)
			}
			return a.ID
		}
		st, err := f.runs.GetStage(t.Context(), f.plan)
		if err != nil {
			t.Fatal(err)
		}
		a := store(validPlanBytes(t))
		b := store(secondPlan(t))
		var changed run.StagePlanChangedError
		if _, err := f.s.advanceStage(t.Context(), st, approval.DecisionApprove, &a); !errors.As(err, &changed) || changed.Newest != b {
			t.Errorf("err = %v, want StagePlanChangedError naming %s", err, b)
		}
		f.state(run.StageStateRunning)
	})
	// The retry reopened the stage, but its audit row was lost. An old client's
	// approve still works.
	t.Run("an attempt without its marker", func(t *testing.T) {
		f := newPlanRevision(t)
		f.attempt(validPlanBytes(t))
		if _, err := f.runs.TransitionStage(t.Context(), f.plan, run.StageStatePending, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := f.s.cfg.Orchestrator.Advance(t.Context(), f.run); err != nil {
			t.Fatal(err)
		}
		b := f.attempt(secondPlan(t))
		f.implementsB(b, approve)
	})
}
