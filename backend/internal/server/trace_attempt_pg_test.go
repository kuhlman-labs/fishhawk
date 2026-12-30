package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/artifact"
	"github.com/kuhlman-labs/fishhawk/backend/internal/plan"
	"github.com/kuhlman-labs/fishhawk/backend/internal/planreview"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/tracestore"
)

// traceOf is a bundle with a diff and usage; extra goes into its manifest.
func (f *planRevision) traceOf(stage uuid.UUID, extra map[string]any) []byte {
	f.t.Helper()
	m := map[string]any{"bundle_schema": "v1", "run_id": f.run.String(), "stage_id": stage.String(),
		"model": "claude-opus-4-1", "input_tokens": 1000, "output_tokens": 1000}
	for k, v := range extra {
		m[k] = v
	}
	return amendParkSignedTrace(f.t, m, 1)
}

// untouched is everything a refused trace must leave alone: only its refusal and
// what its runner has spent are recorded.
func (f *planRevision) untouched() string {
	f.t.Helper()
	return f.value(`SELECT jsonb_build_array(
		(SELECT jsonb_agg(to_jsonb(s) ORDER BY sequence) FROM stages s WHERE run_id = $1),
		(SELECT state FROM runs WHERE id = $1),
		(SELECT jsonb_agg(sequence ORDER BY sequence) FROM audit_entries WHERE run_id = $1
			AND category NOT IN ('trace_upload_refused', 'cost_recorded')))::text`, f.run)
}

func (f *planRevision) refusedTraces(reason string, variants ...string) {
	f.t.Helper()
	rows := f.entries(CategoryTraceUploadRefused)
	if len(rows) != len(variants) {
		f.t.Fatalf("%s entries = %d, want %d", CategoryTraceUploadRefused, len(rows), len(variants))
	}
	raw := 0
	for i, e := range rows {
		var p struct {
			Reason  string `json:"reason"`
			Variant string `json:"variant"`
			Hash    string `json:"content_hash"`
			Size    int    `json:"size_bytes"`
		}
		if err := json.Unmarshal(e.Payload, &p); err != nil || p.Reason != reason || p.Variant != variants[i] || p.Hash == "" || p.Size == 0 {
			f.t.Errorf("entry = %s (%v), want %s of the %s trace", e.Payload, err, reason, variants[i])
		}
		if p.Variant == "raw" {
			raw++
		}
	}
	if n := len(f.entries("cost_recorded")); n != raw {
		f.t.Errorf("cost_recorded entries = %d, want %d: the refused runner has spent the money", n, raw)
	}
	if rn, err := f.runs.GetRun(f.t.Context(), f.run); err != nil || (rn.CostUSDTotal > 0) != (raw > 0) {
		f.t.Errorf("run = %+v (%v), want its cost to count %d refused raw traces", rn, err, raw)
	}
}

// The runner of an earlier attempt sends its trace after the stage was reopened.
// Whatever the trace says, it starts, fails and finishes nothing.
func TestTraceUpload_OfAnEarlierAttempt(t *testing.T) {
	bundles := map[string]map[string]any{"plain": nil, "failed agent": {"agent_failed": true, "agent_failure_reason": "x"},
		"failed agent C": {"agent_failed": true, "agent_failure_category": "C"}, "park": {"amendment_park_pending": true}}
	for _, state := range openStates {
		for name, extra := range bundles {
			t.Run(string(state)+"/"+name, func(t *testing.T) {
				f := newPlanRevision(t)
				f.prompt(f.plan)
				f.retry()
				f.put(state)
				before := f.untouched()
				for _, variant := range []string{"raw", "redacted"} {
					got := f.traceAs("1", f.plan, variant, f.traceOf(f.plan, extra), http.StatusConflict)
					if !strings.Contains(got, `"`+stageAttemptSupersededCode+`"`) {
						t.Errorf("answer = %s", got)
					}
				}
				if after := f.untouched(); after != before {
					t.Errorf("the late trace changed something\nbefore %s\nafter  %s", before, after)
				}
				f.refusedTraces(stageAttemptSupersededCode, "raw", "redacted")
				if refs, err := f.s.cfg.TraceStore.List(t.Context(), f.run); err != nil || len(refs) != 0 {
					t.Errorf("stored bundles = %v (%v), want none", refs, err)
				}
			})
		}
	}
}

// A trace that names no attempt counts in the first one. Later it is refused for
// a plan stage and accepted for the others, as the prompt request is.
func TestTraceUpload_NamesNoAttempt(t *testing.T) {
	f := newPlanRevision(t)
	f.prompt(f.plan)
	f.traceAs("", f.plan, "raw", f.traceOf(f.plan, nil), http.StatusAccepted)
	f.state(run.StageStateRunning)
	f.retry()
	before := f.untouched()
	if got := f.traceAs("", f.plan, "redacted", f.traceOf(f.plan, nil), http.StatusConflict); !strings.Contains(got, stageAttemptRequiredCode) {
		t.Errorf("answer = %s", got)
	}
	f.traceAs("x", f.plan, "raw", f.traceOf(f.plan, nil), http.StatusBadRequest)
	if after := f.untouched(); after != before {
		t.Errorf("a refused trace changed something\nbefore %s\nafter  %s", before, after)
	}
	if n := len(f.entries("cost_recorded")); n != 1 { // the accepted one
		t.Errorf("cost_recorded entries = %d, want 1: an invalid request counts nothing", n)
	}

	g := newPlanRevision(t)
	g.attempt(validPlanBytes(t))
	g.call(http.MethodPost, "/v0/stages/"+g.plan.String()+"/approvals", nil, `{"decision":"approve"}`, http.StatusOK)
	if _, err := g.pool.Exec(t.Context(), "UPDATE stages SET execution = 2 WHERE id = $1", g.impl); err != nil {
		t.Fatal(err)
	}
	g.traceAs("1", g.impl, "raw", g.traceOf(g.impl, nil), http.StatusConflict)
	if st := g.stage(g.impl); st.State != run.StageStateDispatched {
		t.Errorf("implement stage = %s, want dispatched", st.State)
	}
	g.traceAs("", g.impl, "raw", g.traceOf(g.impl, nil), http.StatusAccepted)
	if st := g.stage(g.impl); st.State != run.StageStateSucceeded {
		t.Errorf("implement stage = %s, want succeeded", st.State)
	}
}

// The stage is reopened after the trace was accepted and before it is recorded.
func TestTraceUpload_OvertakenBeforeItIsRecorded(t *testing.T) {
	f := newPlanRevision(t)
	f.prompt(f.plan)
	var answer string
	var code int
	f.overtake(func() {
		w := f.serve("1", http.MethodPost, "/v0/runs/"+f.run.String()+"/trace?stage_id="+f.plan.String()+"&variant=raw",
			f.traceOf(f.plan, nil), string(f.traceOf(f.plan, nil)))
		answer, code = w.Body.String(), w.Code
	})
	var one errorEnvelope
	dec := json.NewDecoder(strings.NewReader(answer))
	if err := dec.Decode(&one); err != nil || code != http.StatusConflict || one.Error.Code != stageAttemptSupersededCode {
		t.Errorf("answer = %d %s (%v), want the refusal", code, answer, err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		t.Errorf("answer = %s, want nothing after the refusal", answer)
	}
	if st := f.stage(f.plan); st.State != run.StageStateDispatched || st.Attempt() != 2 || len(f.entries("trace_uploaded")) != 0 {
		t.Errorf("stage = %s in attempt %d, traces = %d; want the new attempt untouched", st.State, st.Attempt(), len(f.entries("trace_uploaded")))
	}
	f.refusedTraces(stageAttemptSupersededCode, "raw")
}

// In the order of the runner, prompt, trace, plan: the trace of a new attempt does
// not open the gate with the plan of the attempt before it, nor finish a stage
// without a gate, and the attempt's own plan is taken.
func TestTraceUpload_EarlierPlanDoesNotSettleTheStage(t *testing.T) {
	other := genSurfacePlanBody(t, []plan.ScopeFile{{Path: "a.go", Operation: plan.FileOpModify}}, nil)
	for _, gate := range []bool{true, false} {
		for name, body := range map[string][]byte{"identical plan": validPlanBytes(t), "different plan": other} {
			t.Run(map[bool]string{true: "gate/", false: "no gate/"}[gate]+name, func(t *testing.T) {
				f := newPlanRevision(t)
				a := f.attempt(validPlanBytes(t))
				if _, err := f.pool.Exec(t.Context(), "UPDATE stages SET requires_approval = $2 WHERE id = $1", f.plan, gate); err != nil {
					t.Fatal(err)
				}
				f.retry()
				f.prompt(f.plan)
				f.trace()
				f.state(run.StageStateRunning)
				if st := f.stage(f.impl); st.State != run.StageStatePending {
					t.Errorf("implement stage = %s before the plan, want pending", st.State)
				}
				var got planResponse
				if err := json.Unmarshal([]byte(f.upload(body, http.StatusCreated)), &got); err != nil || got.ID.String() == a {
					t.Errorf("plan = %s (%v), want one of its own", got.ID, err)
				}
				f.s.bgReviews.Wait()
				want := map[bool]run.StageState{true: run.StageStateAwaitingApproval, false: run.StageStateSucceeded}[gate]
				f.state(want)
				// A trace that arrives after the plan of its attempt changes nothing more.
				f.trace()
				f.state(want)
			})
		}
	}
}

// A plan without an attempt number is not known to be of the current one.
func TestPlanArtifactExists_OnlyOfTheAttempt(t *testing.T) {
	f := newPlanRevision(t)
	one, two, v := 1, 2, "standard_v1"
	for i, execution := range []*int{nil, &two, &one} {
		body := json.RawMessage(`{"n":` + string(rune('0'+i)) + `}`)
		if _, err := f.s.cfg.ArtifactRepo.Create(t.Context(), artifact.CreateParams{StageID: f.plan, Kind: artifact.KindPlan,
			SchemaVersion: &v, Content: body, ContentHash: sha256Hex(body), Execution: execution}); err != nil {
			t.Fatal(err)
		}
		if got, want := f.s.planArtifactExists(t.Context(), f.stage(f.plan)), execution == &one; got != want {
			t.Errorf("after plan %d: %v, want %v", i, got, want)
		}
	}
}

// afterMove calls then once a trace has moved the stage to to.
type afterMove struct {
	run.Repository
	to   run.StageState
	then func()
}

func (a *afterMove) TransitionStage(ctx context.Context, id uuid.UUID, to run.StageState, c *run.StageCompletion) (*run.Stage, error) {
	st, err := a.Repository.TransitionStage(ctx, id, to, c)
	if err == nil && to == a.to {
		a.then()
	}
	return st, err
}

func (a *afterMove) TransitionStageFrom(ctx context.Context, id uuid.UUID, from, to run.StageState, c *run.StageCompletion) (*run.Stage, error) {
	st, err := a.Repository.(run.StageCASTransitioner).TransitionStageFrom(ctx, id, from, to, c)
	if err == nil && to == a.to {
		a.then()
	}
	return st, err
}

// A failure between the two moves of a trace stands: the trace does not bring the
// stage back to its gate, or start the next one where there is no gate.
func TestTraceUpload_FailedBeforeItSettles(t *testing.T) {
	for _, gate := range []bool{true, false} {
		t.Run(map[bool]string{true: "gate", false: "no gate"}[gate], func(t *testing.T) {
			f := newPlanRevision(t)
			f.attempt(validPlanBytes(t))
			if _, err := f.pool.Exec(t.Context(), "UPDATE stages SET requires_approval = $2 WHERE id = $1", f.plan, gate); err != nil {
				t.Fatal(err)
			}
			f.put(run.StageStateRunning)
			f.s.cfg.RunRepo = &afterMove{f.runs, run.StageStateRunning, sync.OnceFunc(f.fail)}
			got := f.traceAs("1", f.plan, "raw", f.traceOf(f.plan, nil), http.StatusAccepted)
			if !strings.Contains(got, `"stage_state":"failed"`) {
				t.Errorf("answer = %s, want the failed state", got)
			}
			st := f.stage(f.plan)
			if st.State != run.StageStateFailed || st.FailureReason == nil || *st.FailureReason != "runner lost" {
				t.Errorf("stage = %s %v, want the failure as reported", st.State, st.FailureReason)
			}
			if st := f.stage(f.impl); st.State != run.StageStatePending {
				t.Errorf("implement stage = %s, want pending", st.State)
			}
		})
	}
}

// A gating implement review takes minutes. The stage fails, or is reopened, while
// it runs; its approval then finishes nothing.
func TestTraceUpload_StageMovesDuringItsReview(t *testing.T) {
	spec := planRevisionSpec + `        reviewers:
          authority: gating
          agents: [{provider: claudecode}]
          human: 0
`
	for _, verdict := range []planreview.Verdict{planreview.VerdictApprove, planreview.VerdictReject} {
		for _, reopened := range []bool{false, true} {
			t.Run(string(verdict)+map[bool]string{true: "/reopened", false: "/failed"}[reopened], func(t *testing.T) {
				f := newPlanRevisionFor(t, spec)
				f.attempt(validPlanBytes(t))
				f.call(http.MethodPost, "/v0/stages/"+f.plan.String()+"/approvals", nil, `{"decision":"approve"}`, http.StatusOK)
				f.prompt(f.impl)
				f.plan = f.impl // the helpers below move the implement stage
				f.reviewer.verdict = &planreview.ReviewVerdict{Verdict: verdict}
				reviewed := false
				f.reviewer.during = sync.OnceFunc(func() {
					reviewed = true
					if reopened {
						f.reopenIn(f.pool)
					} else {
						f.fail()
					}
				})
				want, code := run.StageStateFailed, http.StatusAccepted
				if reopened {
					want, code = run.StageStateDispatched, http.StatusConflict
				}
				got := f.traceAs("1", f.impl, "raw", f.traceOf(f.impl, nil), code)
				if !reviewed {
					t.Fatalf("no review ran: %s", got)
				}
				f.state(want)
				if st := f.stage(f.impl); !reopened && (st.FailureReason == nil || *st.FailureReason != "runner lost") {
					t.Errorf("reason = %v, want the first one", st.FailureReason)
				}
			})
		}
	}
}

// The stage is reopened just before the review of a trace is recorded as started:
// nobody would decide on it, so none runs.
func TestTraceUpload_OvertakenBeforeItsReview(t *testing.T) {
	spec := planRevisionSpec + `        reviewers:
          authority: advisory
          agents: [{provider: claudecode}]
          human: 1
`
	f := newPlanRevisionFor(t, spec)
	f.attempt(validPlanBytes(t))
	f.call(http.MethodPost, "/v0/stages/"+f.plan.String()+"/approvals", nil, `{"decision":"approve"}`, http.StatusOK)
	f.prompt(f.impl)
	f.plan = f.impl
	reviewed := false
	f.reviewer.during = func() { reviewed = true }
	f.reopenBefore("implement_review_started")
	got := f.traceAs("1", f.impl, "raw", f.traceOf(f.impl, nil), http.StatusConflict)
	f.s.bgReviews.Wait()
	if !strings.Contains(got, stageAttemptSupersededCode) || reviewed || len(f.entries("implement_review_started")) != 0 {
		t.Errorf("answer = %s, reviewed = %v, start entries = %d", got, reviewed, len(f.entries("implement_review_started")))
	}
	f.state(run.StageStateDispatched)
}

// toImplement brings the run to a dispatched implement stage with a review behind
// it; the helpers move that stage from here on.
func (f *planRevision) toImplement() (review uuid.UUID) {
	f.t.Helper()
	st, err := f.runs.CreateStage(f.t.Context(), run.CreateStageParams{RunID: f.run, Sequence: 2, Type: run.StageTypeReview,
		ExecutorKind: run.ExecutorHuman, ExecutorRef: "human", RequiresApproval: true})
	if err != nil {
		f.t.Fatal(err)
	}
	f.attempt(validPlanBytes(f.t))
	f.call(http.MethodPost, "/v0/stages/"+f.plan.String()+"/approvals", nil, `{"decision":"approve"}`, http.StatusOK)
	f.prompt(f.impl)
	f.plan = f.impl
	return st.ID
}

// The runner pushes when the answer to its last trace says running. That must not
// be the state of the attempt that replaced its own.
func TestTraceUpload_AnswerIsNotAboutTheNextAttempt(t *testing.T) {
	for _, flag := range []string{"push_and_open_pr", "push_to_shared_branch", "push_fixup", "amendment_park_pending"} {
		for _, variant := range []string{"raw", "redacted"} {
			t.Run(flag+"/"+variant, func(t *testing.T) {
				f := newPlanRevision(t)
				f.toImplement()
				f.put(run.StageStateDispatched) // so that the trace makes the move in every case
				f.s.cfg.RunRepo = &afterMove{f.runs, run.StageStateRunning, sync.OnceFunc(func() {
					f.reopenIn(f.pool)
					f.put(run.StageStateRunning)
				})}
				got := f.traceAs("1", f.impl, variant, f.traceOf(f.impl, map[string]any{flag: true}), http.StatusConflict)
				if !strings.Contains(got, `"`+stageAttemptSupersededCode+`"`) || f.stage(f.impl).Attempt() != 2 {
					t.Errorf("answer = %s", got)
				}
				f.state(run.StageStateRunning)
			})
		}
	}
}

// The stage is reopened right after a trace has ended its attempt. The trace then
// does not advance the run past the stage that is at work again.
func TestTraceUpload_DoesNotAdvancePastAReopenedStage(t *testing.T) {
	for to, extra := range map[run.StageState]map[string]any{
		run.StageStateFailed:    {"agent_failed": true, "agent_failure_reason": "x"},
		run.StageStateSucceeded: nil,
	} {
		t.Run(string(to), func(t *testing.T) {
			f := newPlanRevision(t)
			review := f.toImplement()
			f.s.cfg.RunRepo = &afterMove{f.runs, to, sync.OnceFunc(func() { f.reopenIn(f.pool) })}
			f.traceAs("1", f.impl, "raw", f.traceOf(f.impl, extra), http.StatusConflict)
			f.state(run.StageStateDispatched)
			if st := f.stage(review); st.State != run.StageStatePending {
				t.Errorf("review stage = %s while the implement stage is at work, want pending", st.State)
			}
			if rn, err := f.runs.GetRun(t.Context(), f.run); err != nil || rn.State != run.StateRunning {
				t.Errorf("run = %+v (%v), want running", rn, err)
			}
		})
	}
}

// Both answers to a trace compare the attempt they read, also when nothing else
// has noticed that the stage was reopened.
func TestTraceUpload_AnswerComparesTheAttempt(t *testing.T) {
	type answer func(w http.ResponseWriter, r *http.Request, runID, stageID uuid.UUID, variant tracestore.Variant, contentHash string)
	for name, pick := range map[string]func(*Server) answer{
		"accepted": func(s *Server) answer { return s.writeTraceAccepted },
		"refused":  func(s *Server) answer { return s.writeTraceRefused },
	} {
		for _, reopened := range []bool{false, true} {
			t.Run(name+map[bool]string{true: "/reopened", false: "/current"}[reopened], func(t *testing.T) {
				f := newPlanRevision(t)
				f.prompt(f.plan)
				rec, body := httptest.NewRecorder(), f.traceOf(f.plan, nil)
				w, r, ok := f.s.pinTraceUpload(rec, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", nil), f.run,
					f.stage(f.plan), tracestore.VariantRedacted, body)
				if !ok {
					t.Fatal("the current attempt was refused")
				}
				want := http.StatusAccepted
				if reopened {
					f.reopenIn(f.pool)
					want = http.StatusConflict
				}
				pick(f.s)(w, r, f.run, f.plan, tracestore.VariantRedacted, sha256Hex(body))
				w.finish()
				if rec.Code != want {
					t.Errorf("answer = %d %s, want %d", rec.Code, rec.Body, want)
				}
			})
		}
	}
}
