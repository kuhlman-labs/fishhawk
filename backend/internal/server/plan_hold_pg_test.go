package server

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ed25519"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/defaultbranch"
	"github.com/kuhlman-labs/fishhawk/backend/internal/orchestrator"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/planreview"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/tracestore"
)

// A stage behind an unfinished plan stage is refused in both states a spawn is
// admitted from, and stays as it is.
func TestHostDispatch_PlanHold(t *testing.T) {
	for _, arm := range []run.StageState{run.StageStatePending, run.StageStateAwaitingHostDispatch} {
		for _, state := range []run.StageState{
			run.StageStatePending, run.StageStateAwaitingHostDispatch, run.StageStateDispatched, run.StageStateRunning,
			run.StageStateAwaitingApproval, run.StageStateAwaitingInput, run.StageStateAwaitingScopeDecision,
			run.StageStateAwaitingChildren, run.StageStateAwaitingDeployApproval, run.StageStateAwaitingDeployment,
			run.StageStateCancelled, run.StageStateSuperseded, run.StageStateFailed, run.StageStateSucceeded,
		} {
			t.Run(string(arm)+"/"+string(state), func(t *testing.T) {
				rr, au, runRow, plan, target := deployHoldHostDispatchFixture(t, state, arm)
				plan.Type, target.Type = run.StageTypePlan, run.StageTypeImplement
				s := New(Config{Addr: "127.0.0.1:0", RunRepo: rr, AuditRepo: au})
				w := postHostDispatch(t, s, runRow.ID, target.ID, withHostDispatchOperator)
				cur, err := rr.GetStage(t.Context(), target.ID)
				if err != nil {
					t.Fatal(err)
				}
				if state == run.StageStateSucceeded {
					if w.Code != http.StatusOK || cur.State != run.StageStateDispatched {
						t.Errorf("behind a succeeded plan: %d, stage %s; want it started", w.Code, cur.State)
					}
					return
				}
				reason := hostDispatchReasonPlanNotSucceeded
				if state == run.StageStateFailed {
					reason = hostDispatchReasonEarlierStageFailed
				}
				body := w.Body.String()
				if w.Code != http.StatusConflict || !strings.Contains(body, `"reason":"`+reason+`"`) || !strings.Contains(body, plan.ID.String()) || cur.State != arm {
					t.Errorf("answer %d %s, stage %s; want 409 %s and %s", w.Code, body, cur.State, reason, arm)
				}
			})
		}
	}
}

// finishPlan walks a plan stage to succeeded: a later stage starts only then.
func finishPlan(t *testing.T, repo run.Repository, id uuid.UUID) {
	t.Helper()
	for _, to := range []run.StageState{run.StageStateDispatched, run.StageStateRunning, run.StageStateSucceeded} {
		if _, err := repo.TransitionStage(t.Context(), id, to, nil); err != nil {
			t.Fatalf("setup: plan stage → %s: %v", to, err)
		}
	}
}

// implementState returns the state of the implement stage.
func implementState(t *testing.T, f *planRevision) run.StageState {
	t.Helper()
	st, err := f.runs.GetStage(t.Context(), f.impl)
	if err != nil {
		t.Fatal(err)
	}
	return st.State
}

// The plan stage is retried and running again. Neither a second Advance nor a
// dispatch by hand starts the implement stage, until the plan is approved.
func TestPlanHold_RetryInTheWindow(t *testing.T) {
	f := newPlanRevision(t)
	f.prompt(f.plan)
	f.trace()
	f.upload(invalidPlanBytes(), http.StatusBadRequest)
	for _, state := range []run.StageState{run.StageStateDispatched, run.StageStateRunning, run.StageStateAwaitingApproval} {
		switch state {
		case run.StageStateRunning:
			f.prompt(f.plan)
		case run.StageStateAwaitingApproval:
			f.attempt(validPlanBytes(t))
		}
		f.state(state)
		if _, err := f.s.cfg.Orchestrator.Advance(t.Context(), f.run); err != nil {
			t.Fatal(err)
		}
		got := f.call(http.MethodPost, "/v0/runs/"+f.run.String()+"/stages/"+f.impl.String()+"/host-dispatch", nil, "{}", http.StatusConflict)
		if !strings.Contains(got, hostDispatchReasonPlanNotSucceeded) || implementState(t, f) != run.StageStatePending {
			t.Errorf("plan %s: %s, implement %s; want it held", state, got, implementState(t, f))
		}
	}
	f.call(http.MethodPost, "/v0/stages/"+f.plan.String()+"/approvals", nil, `{"decision":"approve"}`, http.StatusOK)
	if got := implementState(t, f); got != run.StageStateDispatched {
		t.Errorf("implement after the approval = %s, want dispatched", got)
	}
}

// lateRevision runs then after a revision has read the gate and before it
// reopens the stage.
type lateRevision struct {
	run.Repository
	then func()
}

func (l *lateRevision) RevisePlanStageAndAppend(ctx context.Context, stageID uuid.UUID, attempt string, p audit.ChainAppendParams) (*run.Stage, error) {
	l.then()
	return l.Repository.(run.PlanReviser).RevisePlanStageAndAppend(ctx, stageID, attempt, p)
}

// unreadableStage fails GetStage.
type unreadableStage struct{ run.Repository }

func (*unreadableStage) GetStage(context.Context, uuid.UUID) (*run.Stage, error) {
	return nil, errors.New("connection reset")
}

// A revision read the gate, then the stage left it. The revision is refused and
// records nothing: neither an approved plan nor the next plan is reopened.
func TestPlanHold_RevisionComesTooLate(t *testing.T) {
	const body = `{"constraint":"x","force_additional_pass":true}`
	for name, tc := range map[string]struct {
		meanwhile func(*planRevision)
		plan      run.StageState
		impl      run.StageState
		revisions int
	}{
		"approved": {func(f *planRevision) {
			f.call(http.MethodPost, "/v0/stages/"+f.plan.String()+"/approvals", nil, `{"decision":"approve"}`, http.StatusOK)
		}, run.StageStateSucceeded, run.StageStateDispatched, 0},
		"revised, next plan at the gate": {func(f *planRevision) {
			f.revise()
			f.attempt(secondPlan(f.t))
		}, run.StageStateAwaitingApproval, run.StageStatePending, 1},
	} {
		t.Run(name, func(t *testing.T) {
			f := newPlanRevision(t)
			f.attempt(validPlanBytes(t))
			f.s.cfg.RunRepo = &lateRevision{f.runs, func() {
				f.s.cfg.RunRepo = f.runs
				tc.meanwhile(f)
				f.s.cfg.RunRepo = &unreadableStage{f.runs} // the refusal itself names the state
			}}
			got := f.call(http.MethodPost, "/v0/stages/"+f.plan.String()+"/revise", nil, body, http.StatusConflict)
			if !strings.Contains(got, "revise_not_applicable") || !strings.Contains(got, `"stage_state":"`+string(tc.plan)+`"`) {
				t.Errorf("answer = %s, want revise_not_applicable in state %s", got, tc.plan)
			}
			f.state(tc.plan)
			if got := implementState(t, f); got != tc.impl {
				t.Errorf("implement = %s, want %s", got, tc.impl)
			}
			rows, err := f.s.cfg.AuditRepo.ListForRunByCategory(t.Context(), f.run, CategoryPlanRevised)
			if err != nil || len(rows) != tc.revisions {
				t.Errorf("plan_revised entries = %d, %v; want %d", len(rows), err, tc.revisions)
			}
		})
	}
}

// lateCount runs then before the first read of the plan_revised entries.
type lateCount struct {
	audit.Repository
	then func()
}

func (l *lateCount) ListForRunByCategory(ctx context.Context, runID uuid.UUID, category string) ([]*audit.Entry, error) {
	if then := l.then; then != nil && category == CategoryPlanRevised {
		l.then = nil
		then()
	}
	return l.Repository.ListForRunByCategory(ctx, runID, category)
}

// unrecordedRevision hands the repository an entry it cannot append.
type unrecordedRevision struct{ run.Repository }

func (u *unrecordedRevision) RevisePlanStageAndAppend(ctx context.Context, stageID uuid.UUID, attempt string, p audit.ChainAppendParams) (*run.Stage, error) {
	p.RunID = uuid.New()
	return u.Repository.(run.PlanReviser).RevisePlanStageAndAppend(ctx, stageID, attempt, p)
}

// failingUploads fails the read of the trace_uploaded entries.
type failingUploads struct{ audit.Repository }

func (f *failingUploads) ListForRunByCategory(ctx context.Context, runID uuid.UUID, category string) ([]*audit.Entry, error) {
	if category == "trace_uploaded" {
		return nil, errors.New("connection reset")
	}
	return f.Repository.ListForRunByCategory(ctx, runID, category)
}

// Whether the raw trace was held cannot be read: the redacted one is not taken.
func TestPlanHold_RedactedTraceWithoutTheEntries(t *testing.T) {
	s, rr, au, impl, priv := amendParkFakeTraceServer(t, run.StageStateDispatched)
	s.cfg.AuditRepo = &failingUploads{au}
	body := amendParkSignedTrace(t, map[string]any{"run_id": impl.RunID.String(), "stage_id": impl.ID.String()}, 2)
	w := shipRequest(t, s, impl.RunID, impl.ID, "redacted", priv, body, "")
	if n := countAppendedByCategory(au, "trace_uploaded"); w.Code != http.StatusInternalServerError || n != 0 || rr.stagesByID[impl.ID].State != run.StageStateDispatched {
		t.Errorf("answer %d, %d entries, stage %s; want 500, none, dispatched", w.Code, n, rr.stagesByID[impl.ID].State)
	}
}

// The deploy scope is checked before anything about the plan is said.
func TestPlanHold_DeployApprovalWithoutTheScope(t *testing.T) {
	for _, readable := range []bool{true, false} {
		s, _, rr, au := newApprovalServer(t)
		stage, runRow := seedDeployRunAtSequence(rr, "release", deploySpecNoConstraints, 1)
		rr.mu.Lock()
		plan := &run.Stage{ID: uuid.New(), RunID: runRow.ID, Type: run.StageTypePlan, State: run.StageStateAwaitingApproval}
		rr.stages[plan.ID] = plan
		rr.mu.Unlock()
		if !readable {
			s.cfg.RunRepo = &failingFirstList{approvalRunRepo: rr}
		}
		w := submitApprovalWithIdentity(t, s, stage.ID, &Identity{Subject: "github:op", TokenID: "tok", Scopes: []string{"write:approvals"}}, `{"decision":"approve"}`)
		if n := countAppendedCategory(au, "deploy_preflight_refused"); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "write:deploy") || n != 0 {
			t.Errorf("list readable %v: %d %s, %d refusal entries; want 403 for write:deploy", readable, w.Code, w.Body.String(), n)
		}
	}
}

// The next plan reaches the gate after the handler assessed the first one and
// before it counts the revisions and reads the stage again.
func TestPlanHold_RevisionOfANewerPlan(t *testing.T) {
	f := newPlanRevision(t)
	f.attempt(validPlanBytes(t))
	entries := f.s.cfg.AuditRepo
	f.s.cfg.AuditRepo = &lateCount{entries, func() {
		f.s.cfg.AuditRepo = entries
		f.revise()
		f.attempt(secondPlan(t))
	}}
	got := f.call(http.MethodPost, "/v0/stages/"+f.plan.String()+"/revise", nil, `{"constraint":"x","force_additional_pass":true}`, http.StatusConflict)
	if !strings.Contains(got, "revise_not_applicable") {
		t.Errorf("answer = %s, want revise_not_applicable", got)
	}
	f.state(run.StageStateAwaitingApproval)
	if rows, err := f.s.cfg.AuditRepo.ListForRunByCategory(t.Context(), f.run, CategoryPlanRevised); err != nil || len(rows) != 1 {
		t.Errorf("plan_revised entries = %d, %v; want 1", len(rows), err)
	}
}

// The plan_revised entry cannot be written: the plan stays at its gate.
func TestPlanHold_RevisionNotRecorded(t *testing.T) {
	f := newPlanRevision(t)
	f.attempt(validPlanBytes(t))
	f.s.cfg.RunRepo = &unrecordedRevision{f.runs}
	got := f.call(http.MethodPost, "/v0/stages/"+f.plan.String()+"/revise", nil, `{"constraint":"x"}`, http.StatusInternalServerError)
	if !strings.Contains(got, "append plan_revised audit entry failed; revise aborted with the plan stage left at its approval gate") {
		t.Errorf("answer = %s", got)
	}
	f.state(run.StageStateAwaitingApproval)
	if rows, err := f.s.cfg.AuditRepo.ListForRunByCategory(t.Context(), f.run, CategoryPlanRevised); err != nil || len(rows) != 0 {
		t.Errorf("plan_revised entries = %d, %v; want none", len(rows), err)
	}
}

// planHoldUploads is an implement stage that waits behind its plan stage, and
// the uploads of its passes, written as variant and pass.
type planHoldUploads struct {
	t     *testing.T
	s     *Server
	runs  *orchestratorRepo
	impl  *run.Stage
	plan  *run.Stage
	priv  ed25519.PrivateKey
	audit *auditFake
}

func newPlanHoldUploads(t *testing.T) *planHoldUploads {
	s, rr, au, impl, priv := amendParkFakeTraceServer(t, run.StageStatePending)
	f := &planHoldUploads{t: t, s: s, runs: rr, impl: impl, priv: priv, audit: au}
	stages, err := rr.ListStagesForRun(t.Context(), impl.RunID)
	if err != nil {
		t.Fatal(err)
	}
	for _, st := range stages {
		if st.ID != impl.ID {
			f.plan = rr.stagesByID[st.ID]
		}
	}
	f.plan.Type = run.StageTypePlan
	f.wait()
	return f
}

func (f *planHoldUploads) wait() {
	f.plan.State, f.runs.stagesByID[f.impl.ID].State = run.StageStateAwaitingApproval, run.StageStatePending
}

func (f *planHoldUploads) start() {
	f.plan.State, f.runs.stagesByID[f.impl.ID].State = run.StageStateSucceeded, run.StageStateDispatched
}

// ship reports whether the upload was refused. A pass with a letter has no time in
// its manifest. Passes 2 and b are push-gated ones: their stage stays running
// until their report.
func (f *planHoldUploads) ship(upload string) bool {
	f.t.Helper()
	variant, pass, _ := strings.Cut(upload, " ")
	manifest := map[string]any{"run_id": f.impl.RunID.String(), "stage_id": f.impl.ID.String()}
	if pass < "a" {
		manifest["generated_at"] = "2026-12-01T12:0" + pass + ":00Z"
		manifest["model"] = variant // redaction can change the bytes
	} else {
		manifest["model"] = pass
	}
	if pass == "2" || pass == "b" {
		manifest["push_and_open_pr"] = true
	}
	w := shipRequest(f.t, f.s, f.impl.RunID, f.impl.ID, variant, f.priv, amendParkSignedTrace(f.t, manifest, 2), "")
	if w.Code != http.StatusAccepted {
		f.t.Fatalf("%s: %d %s", upload, w.Code, w.Body.String())
	}
	return strings.Contains(w.Body.String(), "trace_rejected")
}

// The plan stage succeeds after the first upload of a waiting stage was refused.
// The refusal covers every later upload of that pass and none of the next.
func TestPlanHold_PlanSucceedsBetweenTheTraces(t *testing.T) {
	for name, tc := range map[string]struct {
		uploads []string // the first one while the stage waits
		want    []bool   // refused
		state   run.StageState
	}{
		"redacted":                       {[]string{"raw 1", "redacted 1"}, []bool{true, true}, run.StageStateDispatched},
		"both again after a lost answer": {[]string{"raw 1", "raw 1", "redacted 1", "redacted 1"}, []bool{true, true, true, true}, run.StageStateDispatched},
		"again without a time":           {[]string{"raw a", "raw a", "redacted a"}, []bool{true, true, true}, run.StageStateDispatched},
		"next pass":                      {[]string{"raw 1", "redacted 1", "raw 2"}, []bool{true, true, false}, run.StageStateRunning},
		"redacted between the next pass's traces": {[]string{"raw 1", "raw 2", "redacted 1", "redacted 2"}, []bool{true, false, true, false}, run.StageStateRunning},
		"raw between the next pass's traces":      {[]string{"raw 1", "raw 2", "raw 1", "redacted 2"}, []bool{true, false, true, false}, run.StageStateRunning},
		"redacted without its raw":                {[]string{"raw 1", "raw 2", "redacted 3"}, []bool{true, false, true}, run.StageStateRunning},
		"redacted without its raw or a time":      {[]string{"raw 1", "redacted a", "raw 2", "redacted a"}, []bool{true, true, false, true}, run.StageStateRunning},
		"next pass, both without a time":          {[]string{"raw a", "raw b", "raw a", "redacted b"}, []bool{true, false, true, false}, run.StageStateRunning},
	} {
		t.Run(name, func(t *testing.T) {
			f := newPlanHoldUploads(t)
			for i, upload := range tc.uploads {
				if got := f.ship(upload); got != tc.want[i] {
					t.Errorf("%d %s: refused = %v, want %v", i, upload, got, tc.want[i])
				}
				if i == 0 {
					f.start()
				}
			}
			if got := f.runs.stagesByID[f.impl.ID].State; got != tc.state {
				t.Errorf("stage = %s, want %s", got, tc.state)
			}
		})
	}
}

// overlappingAudit lets another upload finish after the outer one looked at the
// stage and before it takes the lock of its append.
type overlappingAudit struct {
	*auditFake
	overlap func()
}

func (a *overlappingAudit) AppendChainedGuardedStamped(ctx context.Context, p audit.ChainAppendParams, stamp audit.AppendStamp) (*audit.Entry, error) {
	if f := a.overlap; f != nil {
		a.overlap = nil
		f()
	}
	payload, err := stamp(ctx, a.auditFake)
	if err != nil {
		return nil, err
	}
	p.Payload = payload
	return a.AppendChained(ctx, p)
}

// Two copies of one raw trace overlap, and the plan stage succeeds between their
// looks at the stage. The copy that is recorded first decides for both, and for
// the redacted trace.
func TestPlanHold_OverlappingCopies(t *testing.T) {
	for _, refused := range []bool{true, false} {
		f := newPlanHoldUploads(t)
		au := &overlappingAudit{auditFake: f.audit}
		f.s.cfg.AuditRepo = au
		other, after := f.wait, f.start
		if refused {
			f.start()
		} else {
			other, after = f.start, func() {}
		}
		au.overlap = func() {
			other()
			if got := f.ship("raw 2"); got != refused {
				t.Errorf("first recorded copy: refused = %v, want %v", got, refused)
			}
			after()
		}
		if got := f.ship("raw 2"); got != refused {
			t.Errorf("second copy: refused = %v, want %v", got, refused)
		}
		if got := f.ship("redacted 2"); got != refused {
			t.Errorf("redacted: refused = %v, want %v", got, refused)
		}
	}
}

// A stage that failed behind an unfinished plan does not clear the pass: a retry
// puts the stage back to waiting.
func TestPlanHold_RetriedBetweenTheTraces(t *testing.T) {
	f := newPlanHoldUploads(t)
	f.runs.stagesByID[f.impl.ID].State = run.StageStateFailed
	f.ship("raw 1")
	f.wait()
	if !f.ship("redacted 1") {
		t.Error("the redacted trace was not refused")
	}
	if got := f.runs.stagesByID[f.impl.ID].State; got != run.StageStatePending {
		t.Errorf("stage = %s, want pending", got)
	}
}

// The pass is read from the first line alone, whatever follows it.
func TestTracePass_LaterLineUnreadable(t *testing.T) {
	var body bytes.Buffer
	zw := gzip.NewWriter(&body)
	_, _ = zw.Write([]byte(`{"seq":1,"ts":"2026-12-01T12:00:00Z","kind":"manifest","data":{"generated_at":"now"}}` + "\nnot json\n"))
	_ = zw.Close()
	if got := tracePass(body.Bytes(), "hash"); got != "now" {
		t.Errorf("pass = %q, want the time of the manifest", got)
	}
}

// A pass that could not be decided when it was uploaded is decided anew.
func TestPlanHold_UndecidedPass(t *testing.T) {
	f := newPlanHoldUploads(t)
	runs := f.s.cfg.RunRepo
	upload := func() (map[string]any, bool) {
		fields := map[string]any{}
		_, held, err := f.s.appendTraceUploaded(t.Context(), f.impl.RunID, f.impl.ID, tracestore.VariantRaw, "1", fields)
		if err != nil {
			t.Fatal(err)
		}
		return fields, held
	}
	f.s.cfg.RunRepo = failingGetStage{runs}
	if fields, held := upload(); held || len(fields) != 0 {
		t.Errorf("undecided: held = %v, entry %v; want no decision", held, fields)
	}
	f.s.cfg.RunRepo = runs
	if fields, held := upload(); !held || fields["pass"] != "1" || fields["held_by_plan"] != true {
		t.Errorf("held = %v, entry %v; want a refusal", held, fields)
	}
}

type failingGetStage struct{ run.Repository }

func (failingGetStage) GetStage(context.Context, uuid.UUID) (*run.Stage, error) {
	return nil, errors.New("unreadable")
}

// Succeeded is final for a plan stage whichever way it is asked, and only for a
// plan stage: a fix-up still reopens the others.
func TestPlanHold_SucceededPlanIsFinal(t *testing.T) {
	pool := pgtest.NewPool(t)
	runs := run.NewPostgresRepository(pool)
	r, err := runs.CreateRun(t.Context(), run.CreateRunParams{Repo: "x/y", WorkflowID: "w", WorkflowSHA: "s", TriggerSource: run.TriggerCLI})
	if err != nil {
		t.Fatal(err)
	}
	for seq, typ := range []run.StageType{run.StageTypePlan, run.StageTypeImplement, run.StageTypeAcceptance} {
		st, err := runs.CreateStage(t.Context(), run.CreateStageParams{RunID: r.ID, Sequence: seq, Type: typ, ExecutorKind: run.ExecutorAgent, ExecutorRef: "a"})
		if err != nil {
			t.Fatal(err)
		}
		for i, reopen := range []func() error{
			func() error {
				_, err := runs.TransitionStage(t.Context(), st.ID, run.StageStatePending, nil)
				return err
			},
			func() error {
				_, err := runs.(run.StageCASTransitioner).TransitionStageFrom(t.Context(), st.ID, run.StageStateSucceeded, run.StageStatePending, nil)
				return err
			},
			func() error { _, err := runs.RetryStage(t.Context(), st.ID, run.StageStatePending); return err },
		} {
			if _, err := pool.Exec(t.Context(), "UPDATE stages SET state = 'succeeded' WHERE id = $1", st.ID); err != nil {
				t.Fatal(err)
			}
			err := reopen()
			after, gerr := runs.GetStage(t.Context(), st.ID)
			if gerr != nil {
				t.Fatal(gerr)
			}
			want := run.StageStatePending
			if typ == run.StageTypePlan || i == 2 { // a retry needs a failed stage
				want = run.StageStateSucceeded
			}
			if after.State != want || (err == nil) != (want == run.StageStatePending) {
				t.Errorf("%s stage, way %d: %v, %s; want %s", typ, i, err, after.State, want)
			}
		}
	}
}

// A signed trace for a stage that waits behind an unfinished plan stage is
// stored and recorded, and nothing else happens. Behind a succeeded plan the
// same trace moves the stage.
func TestPlanHold_TraceOfAWaitingStage(t *testing.T) {
	for name, manifest := range map[string]func(*testing.T, *run.Stage) map[string]any{
		"finished": func(_ *testing.T, st *run.Stage) map[string]any {
			return map[string]any{"run_id": st.RunID.String(), "stage_id": st.ID.String()}
		},
		"amendment park": func(t *testing.T, st *run.Stage) map[string]any {
			return amendParkGoldenManifest(t, "park_pending", st.RunID, st.ID)
		},
		"agent failed": func(_ *testing.T, st *run.Stage) map[string]any {
			return map[string]any{"run_id": st.RunID.String(), "stage_id": st.ID.String(), "agent_failed": true}
		},
	} {
		for _, from := range []run.StageState{run.StageStatePending, run.StageStateAwaitingHostDispatch} {
			for _, planState := range []run.StageState{run.StageStateAwaitingApproval, run.StageStateSucceeded} {
				t.Run(name+"/"+string(from)+"/"+string(planState), func(t *testing.T) {
					s, rr, au, impl, priv := amendParkFakeTraceServer(t, from)
					var logs bytes.Buffer
					s.cfg.Logger = slog.New(slog.NewTextHandler(&logs, nil))
					reviewer := &fakePlanReviewer{verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove}, model: "m"}
					s.cfg.PlanReviewers = singleReviewerSet{reviewer}
					s.cfg.Orchestrator = &orchestrator.Orchestrator{Runs: rr}
					stages, err := rr.ListStagesForRun(t.Context(), impl.RunID)
					if err != nil {
						t.Fatal(err)
					}
					for _, st := range stages {
						if st.ID != impl.ID {
							plan := rr.stagesByID[st.ID]
							plan.Type, plan.State = run.StageTypePlan, planState
						}
					}
					for _, variant := range []string{"raw", "redacted"} {
						w := shipRequest(t, s, impl.RunID, impl.ID, variant, priv, amendParkSignedTrace(t, manifest(t, impl), 2), "")
						if w.Code != http.StatusAccepted {
							t.Fatalf("%s: %d %s", variant, w.Code, w.Body.String())
						}
						if refused := strings.Contains(w.Body.String(), `"stage_state":"failed","stage_failure_kind":"trace_rejected"`); planState != run.StageStateSucceeded && !refused {
							t.Errorf("%s: %s; want trace_rejected", variant, w.Body.String())
						}
					}
					s.bgReviews.Wait()
					got, err := rr.GetStage(t.Context(), impl.ID)
					if err != nil {
						t.Fatal(err)
					}
					if n := countAppendedByCategory(au, "trace_uploaded"); n != 2 {
						t.Errorf("trace_uploaded entries = %d, want 2", n)
					}
					held := strings.Contains(logs.String(), "held until the plan stage has succeeded")
					if planState == run.StageStateSucceeded {
						if held || (from == run.StageStatePending && got.State == from) {
							t.Errorf("behind a succeeded plan: stage %s, held %v", got.State, held)
						}
						return
					}
					if got.State != from || !held {
						t.Errorf("stage %s, logged %v; want it held at %s", got.State, held, from)
					}
					for _, c := range []string{"policy_evaluated", "implement_review_started", "implement_reviewed", "runtime_observed"} {
						if n := countAppendedByCategory(au, c); n != 0 {
							t.Errorf("%s entries = %d, want 0", c, n)
						}
					}
				})
			}
		}
	}
}

// Approving a deploy behind an unfinished plan stage records no vote and
// triggers nothing.
func TestPlanHold_DeployApproval(t *testing.T) {
	for _, from := range []run.StageState{run.StageStatePending, run.StageStateAwaitingDeployApproval} {
		for _, planState := range []run.StageState{run.StageStateAwaitingApproval, run.StageStateSucceeded} {
			t.Run(string(from)+"/"+string(planState), func(t *testing.T) {
				s, ar, rr, _ := newApprovalServer(t)
				stub, gh := newDeployTriggerGitHub(t)
				s.cfg.GitHub, s.cfg.DefaultBranch = gh, defaultbranch.Static("main")
				stage, runRow := seedDeployRunAtSequence(rr, "release", deploySpecNoConstraints, 1)
				runRow.InstallationID = instID(99)
				rr.mu.Lock()
				stage.State = from
				plan := &run.Stage{ID: uuid.New(), RunID: runRow.ID, Type: run.StageTypePlan, State: planState}
				rr.stages[plan.ID] = plan
				rr.mu.Unlock()
				w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
				votes, err := ar.ListForStage(t.Context(), stage.ID)
				if err != nil {
					t.Fatal(err)
				}
				if planState == run.StageStateSucceeded {
					if w.Code != http.StatusOK || stub.dispatchHits != 1 || len(votes) != 1 {
						t.Errorf("behind a succeeded plan: %d, %d triggers, %d votes: %s", w.Code, stub.dispatchHits, len(votes), w.Body.String())
					}
					return
				}
				body := w.Body.String()
				if w.Code != http.StatusConflict || !strings.Contains(body, `"plan_not_succeeded"`) || !strings.Contains(body, plan.ID.String()) {
					t.Errorf("answer %d %s; want 409 plan_not_succeeded", w.Code, body)
				}
				if stub.dispatchHits != 0 || len(votes) != 0 || stage.State != from {
					t.Errorf("%d triggers, %d votes, stage %s; want none and %s", stub.dispatchHits, len(votes), stage.State, from)
				}
			})
		}
	}
}

// The deploy approval cannot read the stages: it is refused before the vote,
// also when a later read would succeed.
func TestPlanHold_DeployApprovalWithoutTheStages(t *testing.T) {
	s, ar, rr, _ := newApprovalServer(t)
	stub, gh := newDeployTriggerGitHub(t)
	s.cfg.GitHub, s.cfg.DefaultBranch = gh, defaultbranch.Static("main")
	stage, runRow := seedDeployRunAtSequence(rr, "release", deploySpecNoConstraints, 1)
	runRow.InstallationID = instID(99)
	s.cfg.RunRepo = &failingFirstList{approvalRunRepo: rr}
	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	votes, err := ar.ListForStage(t.Context(), stage.ID)
	if err != nil {
		t.Fatal(err)
	}
	if w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), "deploy_preflight_unevaluable") || len(votes) != 0 || stub.dispatchHits != 0 {
		t.Errorf("answer %d %s, %d votes, %d triggers; want 422 and none", w.Code, w.Body.String(), len(votes), stub.dispatchHits)
	}
}

// failingFirstList fails the first ListStagesForRun.
type failingFirstList struct {
	*approvalRunRepo
	failed bool
}

func (f *failingFirstList) ListStagesForRun(ctx context.Context, runID uuid.UUID) ([]*run.Stage, error) {
	if !f.failed {
		f.failed = true
		return nil, errors.New("connection reset")
	}
	return f.approvalRunRepo.ListStagesForRun(ctx, runID)
}
