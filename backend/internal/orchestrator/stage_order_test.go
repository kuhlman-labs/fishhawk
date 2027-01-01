package orchestrator

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

func implementSeed(state run.StageState) stageSeed {
	return stageSeed{Type: run.StageTypeImplement, ExecutorKind: run.ExecutorAgent, ExecutorRef: "claude-code", State: state}
}

// The walk comes to a stage behind an implement stage at work. Nothing starts,
// and nothing fails; once the implement stage has finished the same walk starts it.
func TestAdvance_ImplementHold(t *testing.T) {
	for name, next := range map[string]stageSeed{
		"acceptance":       acceptanceSeed(run.StageStatePending),
		"deploy":           deploySeed(run.StageStatePending),
		"second implement": implementSeed(run.StageStatePending),
	} {
		for _, local := range []bool{false, true} {
			for _, state := range []run.StageState{
				run.StageStateDispatched, run.StageStateRunning, run.StageStateAwaitingApproval,
				run.StageStateAwaitingScopeDecision, run.StageStateAwaitingHostDispatch, run.StageStateSucceeded,
			} {
				t.Run(name+"/"+string(state), func(t *testing.T) {
					rs, gh := newStubRuns(), &stubGitHub{}
					o := &Orchestrator{Runs: rs, GitHub: gh}
					r, stages := rs.seed(t, "x/y", int64Ptr(42), []stageSeed{implementSeed(state), next})
					if local {
						r.RunnerKind, r.RunnerKindResolved = run.RunnerKindLocal, true
					}
					out, err := o.Advance(t.Context(), r.ID)
					if err != nil {
						t.Fatal(err)
					}
					if state == run.StageStateSucceeded {
						if stages[1].State == run.StageStatePending {
							t.Errorf("behind a finished implement stage: %s, still pending", out)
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

// reopenedRuns refuses each start as the repository does when the implement stage
// was reopened after the walk had read the stages.
type reopenedRuns struct {
	*stubRuns
	implement uuid.UUID
}

func (r *reopenedRuns) TransitionStage(_ context.Context, id uuid.UUID, _ run.StageState, _ *run.StageCompletion) (*run.Stage, error) {
	return nil, run.ImplementNotFinishedError{StageID: id, ImplementStageID: r.implement, ImplementState: run.StageStatePending}
}

func TestAdvance_ImplementReopenedInTheWindow(t *testing.T) {
	for name, next := range map[string]stageSeed{
		"acceptance": acceptanceSeed(run.StageStatePending), "deploy": deploySeed(run.StageStatePending),
	} {
		rs := newStubRuns()
		r, stages := rs.seed(t, "x/y", int64Ptr(42), []stageSeed{implementSeed(run.StageStateSucceeded), next})
		gh := &stubGitHub{}
		o := &Orchestrator{Runs: &reopenedRuns{rs, stages[0].ID}, GitHub: gh}
		if out, err := o.Advance(t.Context(), r.ID); err != nil || out != OutcomeNoOp || stages[1].State != run.StageStatePending || r.State != run.StateRunning {
			t.Errorf("%s: %s, %v, stage %s, run %s; want a hold", name, out, err, stages[1].State, r.State)
		}
	}
	// Any other error stays one.
	if out, err := (&Orchestrator{Runs: newStubRuns()}).Advance(t.Context(), uuid.New()); err == nil || errors.As(err, new(run.ImplementNotFinishedError)) {
		t.Errorf("an unknown run: %s, %v", out, err)
	}
}

// The short circuit settles no acceptance stage behind an implement stage at work,
// also when that was reopened after the read.
func TestTryShortCircuitAcceptance_ImplementHold(t *testing.T) {
	for _, tc := range []struct {
		name     string
		state    run.StageState
		reopened bool
	}{
		{"pending", run.StageStatePending, false}, {"running", run.StageStateRunning, false},
		{"awaiting children", run.StageStateAwaitingChildren, false}, {"reopened since", run.StageStateSucceeded, true},
		{"finished", run.StageStateSucceeded, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o, rs, _, _, _, hook := newFanInAcceptanceOrchestrator(t, true)
			hook.head = "h"
			p := seedPlannedAcceptanceAheadParent(t, o, rs, acceptanceSkipPlanBytes(t, nil, fanInAllSkipCriteria()), run.StageStatePending)
			stampPR(p)
			for _, s := range rs.stages[p.run.ID] {
				if s.Type == run.StageTypeImplement {
					forceStageState(rs, s.ID, tc.state)
					if tc.reopened {
						o.Runs = &reopenedRuns{rs, s.ID}
					}
				}
			}
			sc, _, err := o.TryShortCircuitAcceptance(t.Context(), p.run.ID, p.acceptance.ID)
			if err != nil {
				t.Fatal(err)
			}
			finished := tc.name == "finished"
			if (sc != nil) != finished || (p.acceptance.State == run.StageStatePending) == finished {
				t.Errorf("short circuit %+v, acceptance %s", sc, p.acceptance.State)
			}
		})
	}
}
