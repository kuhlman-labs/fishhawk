package orchestrator

import (
	"testing"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// unfinishedPlan lists every state of a plan stage that holds later stages and
// leaves the run open. A failed or cancelled one completes the run instead.
var unfinishedPlan = []run.StageState{
	run.StageStateDispatched, run.StageStateAwaitingHostDispatch, run.StageStateRunning,
	run.StageStateAwaitingApproval, run.StageStateAwaitingInput, run.StageStateAwaitingScopeDecision,
	run.StageStateAwaitingChildren, run.StageStateAwaitingDeployApproval, run.StageStateAwaitingDeployment,
	run.StageStateSuperseded,
}

func planSeed(state run.StageState) stageSeed {
	return stageSeed{Type: run.StageTypePlan, ExecutorKind: run.ExecutorAgent, ExecutorRef: "claude-code", State: state}
}

// The stage walk passes a plan stage in progress. Whatever comes next stays
// pending, and nothing is sent to the forge.
func TestAdvance_PlanHold(t *testing.T) {
	later := map[string]stageSeed{
		"implement":    {Type: run.StageTypeImplement, ExecutorKind: run.ExecutorAgent, ExecutorRef: "claude-code", State: run.StageStatePending},
		"acceptance":   acceptanceSeed(run.StageStatePending),
		"deploy":       deploySeed(run.StageStatePending),
		"human review": {Type: run.StageTypeReview, ExecutorKind: run.ExecutorHuman, ExecutorRef: "human", State: run.StageStatePending},
	}
	for name, next := range later {
		for _, local := range []bool{false, true} {
			for _, state := range append([]run.StageState{run.StageStateSucceeded}, unfinishedPlan...) {
				t.Run(name+"/"+string(state), func(t *testing.T) {
					rs, gh := newStubRuns(), &stubGitHub{}
					o := &Orchestrator{Runs: rs, GitHub: gh}
					r, stages := rs.seed(t, "x/y", int64Ptr(42), []stageSeed{planSeed(state), next})
					if local {
						r.RunnerKind, r.RunnerKindResolved = run.RunnerKindLocal, true
					}
					out, err := o.Advance(t.Context(), r.ID)
					if err != nil {
						t.Fatal(err)
					}
					if state == run.StageStateSucceeded {
						if out != OutcomeDispatched || stages[1].State == run.StageStatePending {
							t.Errorf("behind a succeeded plan: %s, stage %s; want it started", out, stages[1].State)
						}
						return
					}
					if out != OutcomeNoOp || stages[1].State != run.StageStatePending || len(gh.calls) != 0 || r.State != run.StateRunning {
						t.Errorf("outcome %s, stage %s, dispatches %d, run %s; want nothing started", out, stages[1].State, len(gh.calls), r.State)
					}
				})
			}
		}
	}
}

// A plan stage that failed is retried. The first Advance starts it again, a
// second one must not go on to the implement stage.
func TestAdvance_PlanHold_SecondAdvanceAfterARetry(t *testing.T) {
	rs, gh := newStubRuns(), &stubGitHub{}
	o := &Orchestrator{Runs: rs, GitHub: gh}
	r, stages := rs.seed(t, "x/y", int64Ptr(42), []stageSeed{planSeed(run.StageStatePending),
		{Type: run.StageTypeImplement, ExecutorKind: run.ExecutorAgent, ExecutorRef: "claude-code", State: run.StageStatePending}})
	for range 2 {
		if _, err := o.Advance(t.Context(), r.ID); err != nil {
			t.Fatal(err)
		}
	}
	if stages[0].State != run.StageStateDispatched || stages[1].State != run.StageStatePending || len(gh.calls) != 1 {
		t.Errorf("plan %s, implement %s, dispatches %d; want only the plan started", stages[0].State, stages[1].State, len(gh.calls))
	}
}

func TestTryShortCircuitAcceptance_PlanHold(t *testing.T) {
	for _, state := range unfinishedPlan {
		t.Run(string(state), func(t *testing.T) {
			o, rs, _, _, _, hook := newFanInAcceptanceOrchestrator(t, true)
			hook.head = "h"
			p := seedPlannedAcceptanceAheadParent(t, o, rs, acceptanceSkipPlanBytes(t, nil, fanInAllSkipCriteria()), run.StageStatePending)
			stampPR(p)
			forceStageState(rs, rs.stages[p.run.ID][0].ID, state)
			sc, _, err := o.TryShortCircuitAcceptance(t.Context(), p.run.ID, p.acceptance.ID)
			if err != nil || sc != nil || p.acceptance.State != run.StageStatePending {
				t.Errorf("short circuit = %+v, %v, acceptance %s; want it untouched", sc, err, p.acceptance.State)
			}
		})
	}
}

func TestPlanAheadNotSucceeded(t *testing.T) {
	plan := &run.Stage{ID: uuid.New(), Sequence: 1, Type: run.StageTypePlan, State: run.StageStateRunning}
	at := func(seq int) *run.Stage {
		return &run.Stage{ID: uuid.New(), Sequence: seq, Type: run.StageTypeImplement}
	}
	stages := []*run.Stage{nil, {ID: uuid.New(), Type: run.StageTypeImplement, State: run.StageStateRunning}, plan}
	for name, tc := range map[string]struct {
		target, want *run.Stage
	}{
		"behind the plan": {at(2), plan},
		"before the plan": {at(0), nil},
		"the plan itself": {plan, nil},
		"no target":       {nil, nil},
	} {
		if got := PlanAheadNotSucceeded(stages, tc.target); got != tc.want {
			t.Errorf("%s: %v, want %v", name, got, tc.want)
		}
	}
	if got := PlanAheadNotSucceeded(stages[:2], at(2)); got != nil {
		t.Errorf("a run without a plan stage is held by %v", got)
	}
}
