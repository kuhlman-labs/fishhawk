package drive

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// auditStub implements the two audit.Repository methods the engine
// uses; the embedded nil interface panics on anything else, pinning
// the engine's read/write surface.
type auditStub struct {
	audit.Repository
	appended []audit.ChainAppendParams
	entries  []*audit.Entry
	listErr  error
	writeErr error
}

func (a *auditStub) AppendChained(_ context.Context, p audit.ChainAppendParams) (*audit.Entry, error) {
	if a.writeErr != nil {
		return nil, a.writeErr
	}
	a.appended = append(a.appended, p)
	rid := p.RunID
	entry := &audit.Entry{ID: uuid.New(), RunID: &rid, StageID: p.StageID,
		Category: p.Category, Payload: p.Payload}
	a.entries = append(a.entries, entry)
	return entry, nil
}

func (a *auditStub) ListForRunByCategory(_ context.Context, runID uuid.UUID, category string) ([]*audit.Entry, error) {
	if a.listErr != nil {
		return nil, a.listErr
	}
	var out []*audit.Entry
	for _, e := range a.entries {
		if e.RunID != nil && *e.RunID == runID && e.Category == category {
			out = append(out, e)
		}
	}
	return out, nil
}

func TestMechanical_RuleTable(t *testing.T) {
	for _, rule := range []Rule{
		RulePlanApprovedDispatch,
		RulePlanApprovedHumanGate,
		RuleReviseReplan,
		RuleRetryReopen,
		RuleRecoverRedispatch,
		RuleReviewsSettledGate,
		RuleFixupRereviewRepark,
		RuleChecksGreenAwaitingMerge,
		RuleCIFailed,
		RuleCIRecovered,
		RuleCICancelled,
		RuleAcceptancePending,
		RuleAcceptanceOutcomeUnknown,
		RuleAcceptanceTriage,
		RuleAcceptanceVerdictUnshipped,
		RuleReviewCoverageIncomplete,
		RuleDeployInitialization,
		RuleChildrenDispatch,
	} {
		if !Mechanical(rule) {
			t.Errorf("Mechanical(%q) = false, want true", rule)
		}
	}
	// ci_recovered (#3414) is a persisted rule value read back by
	// applyDriveSurfaces; pin the literal so a rename is a caught break.
	if RuleCIRecovered != "ci_recovered" {
		t.Errorf("RuleCIRecovered = %q, want ci_recovered", RuleCIRecovered)
	}
	// #4706: ci_cancelled byte-matches the derived_status and the MCP
	// next_actions.state; retrigger_ci is the stamped next-action verb the
	// MCP arm renders as fishhawk_retrigger_ci.
	if RuleCICancelled != "ci_cancelled" {
		t.Errorf("RuleCICancelled = %q, want ci_cancelled", RuleCICancelled)
	}
	if NextActionRetriggerCI != "retrigger_ci" {
		t.Errorf("NextActionRetriggerCI = %q, want retrigger_ci", NextActionRetriggerCI)
	}
	// The acceptance-gate rules (E31.17 / #1568) must byte-match the MCP
	// next_actions.state strings so the two surfaces cannot diverge; the failed
	// arm is the shared PREFIX of the MCP paged/rerouting states.
	if RuleAcceptancePending != "acceptance_pending" {
		t.Errorf("RuleAcceptancePending = %q, want acceptance_pending", RuleAcceptancePending)
	}
	if RuleAcceptanceOutcomeUnknown != "acceptance_settled_outcome_unknown" {
		t.Errorf("RuleAcceptanceOutcomeUnknown = %q, want acceptance_settled_outcome_unknown", RuleAcceptanceOutcomeUnknown)
	}
	if RuleAcceptanceTriage != "acceptance_triage" {
		t.Errorf("RuleAcceptanceTriage = %q, want acceptance_triage", RuleAcceptanceTriage)
	}
	// E72.11 / #3447: the unshipped-verdict rule is the MCP next_actions.state
	// string AND the audit category of the marker it reads.
	if RuleAcceptanceVerdictUnshipped != "acceptance_verdict_unshipped" {
		t.Errorf("RuleAcceptanceVerdictUnshipped = %q, want acceptance_verdict_unshipped", RuleAcceptanceVerdictUnshipped)
	}
	// #4219: the review-coverage hold is the merge refusal code, the
	// derived_status and the MCP next_actions.state string.
	if RuleReviewCoverageIncomplete != "review_coverage_incomplete" {
		t.Errorf("RuleReviewCoverageIncomplete = %q, want review_coverage_incomplete", RuleReviewCoverageIncomplete)
	}
	for _, rule := range []Rule{
		RuleGateApproval,
		RuleConcernRouting,
		RuleMerge,
		Rule("unknown_future_rule"),
	} {
		if Mechanical(rule) {
			t.Errorf("Mechanical(%q) = true, want false (judgment points always park)", rule)
		}
	}
}

func TestEvaluatePlanApproved_GitHubActions_Advances(t *testing.T) {
	out := EvaluatePlanApproved(run.RunnerKindGitHubActions)
	if !out.Advance {
		t.Fatal("Advance = false, want true for runner_kind github_actions")
	}
	if out.NextAction != nil {
		t.Errorf("NextAction = %+v, want nil (nothing for the operator to do)", out.NextAction)
	}
}

func TestEvaluatePlanApproved_Local_ParksWithNextAction(t *testing.T) {
	out := EvaluatePlanApproved(run.RunnerKindLocal)
	if out.Advance {
		t.Fatal("Advance = true, want false: the backend cannot spawn the host-side runner (ADR-024)")
	}
	if out.NextAction == nil || out.NextAction.Action != "run_implement_stage" {
		t.Fatalf("NextAction = %+v, want action run_implement_stage", out.NextAction)
	}
}

func TestEvaluateReviseReplan_GitHubActions_Advances(t *testing.T) {
	out := EvaluateReviseReplan(run.RunnerKindGitHubActions)
	if !out.Advance {
		t.Fatal("Advance = false, want true for runner_kind github_actions (workflow_dispatch is the re-run)")
	}
	if out.NextAction != nil {
		t.Errorf("NextAction = %+v, want nil (nothing for the operator to do)", out.NextAction)
	}
}

func TestEvaluateReviseReplan_Local_ParksWithNextAction(t *testing.T) {
	out := EvaluateReviseReplan(run.RunnerKindLocal)
	if out.Advance {
		t.Fatal("Advance = true, want false: the backend cannot spawn the host-side runner (ADR-024)")
	}
	if out.NextAction == nil || out.NextAction.Action != "run_plan_stage" {
		t.Fatalf("NextAction = %+v, want action run_plan_stage", out.NextAction)
	}
}

func TestEvaluateRetryReopen_Local_ParksPerStageType(t *testing.T) {
	cases := []struct {
		name       string
		stageType  run.StageType
		wantAction string // "" means no next action (defensive nil arm)
	}{
		{"plan retried parks run_plan_stage", run.StageTypePlan, "run_plan_stage"},
		{"implement retried parks run_implement_stage", run.StageTypeImplement, "run_implement_stage"},
		// A review stage never re-opens to pending (D-timeout/review retries
		// land at awaiting_approval), so the defensive arm emits no action.
		{"review retried yields no next action", run.StageTypeReview, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out := EvaluateRetryReopen(run.StageStateAwaitingHostDispatch, tc.stageType)
			if out.Advance {
				t.Fatal("Advance = true, want false: the backend cannot spawn the host-side runner (ADR-024)")
			}
			if tc.wantAction == "" {
				if out.NextAction != nil {
					t.Fatalf("NextAction = %+v, want nil for stage type %q", out.NextAction, tc.stageType)
				}
				return
			}
			if out.NextAction == nil || out.NextAction.Action != tc.wantAction {
				t.Fatalf("NextAction = %+v, want action %q", out.NextAction, tc.wantAction)
			}
		})
	}
}

func TestEvaluateRetryReopen_GitHubActions_Advances(t *testing.T) {
	// github_actions advances regardless of stage type (the
	// workflow_dispatch edge is the re-run); only the reopened-to-pending
	// plan/implement paths reach this in practice.
	for _, st := range []run.StageType{run.StageTypePlan, run.StageTypeImplement} {
		out := EvaluateRetryReopen(run.StageStateDispatched, st)
		if !out.Advance {
			t.Fatalf("Advance = false for stage type %q, want true for runner_kind github_actions", st)
		}
		if out.NextAction != nil {
			t.Errorf("NextAction = %+v, want nil (nothing for the operator to do)", out.NextAction)
		}
	}
}

func TestEvaluateRecoverRedispatch_Local_ParksWithNextAction(t *testing.T) {
	out := EvaluateRecoverRedispatch(run.RunnerKindLocal)
	if out.Advance {
		t.Fatal("Advance = true, want false: the backend cannot spawn the host-side runner (ADR-024)")
	}
	if out.NextAction == nil || out.NextAction.Action != "run_implement_stage" {
		t.Fatalf("NextAction = %+v, want action run_implement_stage", out.NextAction)
	}
}

func TestEvaluateRecoverRedispatch_GitHubActions_Advances(t *testing.T) {
	out := EvaluateRecoverRedispatch(run.RunnerKindGitHubActions)
	if !out.Advance {
		t.Fatal("Advance = false, want true for runner_kind github_actions (workflow_dispatch is the re-run)")
	}
	if out.NextAction != nil {
		t.Errorf("NextAction = %+v, want nil (nothing for the operator to do)", out.NextAction)
	}
}

func TestEvaluateChildrenDispatch_GitHubActions_Advances(t *testing.T) {
	out := EvaluateChildrenDispatch(run.RunnerKindGitHubActions)
	if !out.Advance {
		t.Fatal("Advance = false, want true for runner_kind github_actions")
	}
	if out.NextAction != nil {
		t.Errorf("NextAction = %+v, want nil (nothing for the operator to do)", out.NextAction)
	}
}

func TestEvaluateChildrenDispatch_Local_ParksWithNextAction(t *testing.T) {
	out := EvaluateChildrenDispatch(run.RunnerKindLocal)
	if out.Advance {
		t.Fatal("Advance = true, want false: the backend cannot spawn the host-side runner (ADR-024)")
	}
	if out.NextAction == nil || out.NextAction.Action != "run_implement_stage" {
		t.Fatalf("NextAction = %+v, want action run_implement_stage", out.NextAction)
	}
}

func TestEvaluateDeployInitialization(t *testing.T) {
	// The deploy-first creation park is host-independent: the SAME outcome
	// (Advance true + an approve next action) holds regardless of runner kind,
	// unlike the plan/implement dispatch evaluators that branch on local.
	for _, rk := range []string{run.RunnerKindGitHubActions, run.RunnerKindLocal} {
		out := EvaluateDeployInitialization()
		if !out.Advance {
			t.Fatalf("Advance = false, want true (the orchestrator already parked the deploy stage at its gate) [runner_kind=%s]", rk)
		}
		if out.NextAction == nil || out.NextAction.Action != "fishhawk_approve_deploy" {
			t.Fatalf("NextAction = %+v, want action fishhawk_approve_deploy [runner_kind=%s]", out.NextAction, rk)
		}
	}
}

func TestEngineRecord_AppendsEntry(t *testing.T) {
	au := &auditStub{}
	e := &Engine{Audit: au}
	runID := uuid.New()
	stageID := uuid.New()

	e.Record(context.Background(), runID, &stageID, Advance{
		Rule:       RuleChecksGreenAwaitingMerge,
		From:       "review:awaiting_approval",
		To:         "awaiting_merge",
		Event:      "required checks green",
		NextAction: &NextAction{Action: "merge_pr", PRURL: "https://github.com/x/y/pull/7"},
	})

	if len(au.appended) != 1 {
		t.Fatalf("appended = %d entries, want 1", len(au.appended))
	}
	got := au.appended[0]
	if got.Category != Category {
		t.Errorf("Category = %q, want %q", got.Category, Category)
	}
	if got.RunID != runID || got.StageID == nil || *got.StageID != stageID {
		t.Errorf("entry keyed to (%v, %v), want (%v, %v)", got.RunID, got.StageID, runID, stageID)
	}
	if got.ActorKind == nil || *got.ActorKind != audit.ActorSystem {
		t.Errorf("ActorKind = %v, want system", got.ActorKind)
	}
	var p Advance
	if err := json.Unmarshal(got.Payload, &p); err != nil {
		t.Fatalf("payload unmarshal: %v", err)
	}
	if p.Rule != RuleChecksGreenAwaitingMerge || p.From != "review:awaiting_approval" || p.To != "awaiting_merge" {
		t.Errorf("payload = %+v", p)
	}
	if p.NextAction == nil || p.NextAction.Action != "merge_pr" || p.NextAction.PRURL != "https://github.com/x/y/pull/7" {
		t.Errorf("payload next_action = %+v", p.NextAction)
	}
}

func TestEngineRecord_AppendErrorIsBestEffort(t *testing.T) {
	au := &auditStub{writeErr: errors.New("db down")}
	e := &Engine{Audit: au}
	// Must not panic; the transition the entry documents already happened.
	e.Record(context.Background(), uuid.New(), nil, Advance{Rule: RulePlanApprovedDispatch})
}

func TestEngineRecorded_DedupsByRuleAndStage(t *testing.T) {
	au := &auditStub{}
	e := &Engine{Audit: au}
	ctx := context.Background()
	runID := uuid.New()
	stageID := uuid.New()
	otherStage := uuid.New()

	if e.Recorded(ctx, runID, &stageID, RuleReviewsSettledGate) {
		t.Fatal("Recorded = true on an empty trail")
	}
	e.Record(ctx, runID, &stageID, Advance{Rule: RuleReviewsSettledGate})

	if !e.Recorded(ctx, runID, &stageID, RuleReviewsSettledGate) {
		t.Error("Recorded = false after Record for the same (stage, rule)")
	}
	if e.Recorded(ctx, runID, &stageID, RuleChecksGreenAwaitingMerge) {
		t.Error("Recorded = true for a different rule")
	}
	if e.Recorded(ctx, runID, &otherStage, RuleReviewsSettledGate) {
		t.Error("Recorded = true for a different stage")
	}
}

func TestEngineRecorded_ListErrorFailsOpen(t *testing.T) {
	au := &auditStub{listErr: errors.New("db down")}
	e := &Engine{Audit: au}
	if e.Recorded(context.Background(), uuid.New(), nil, RuleReviewsSettledGate) {
		t.Fatal("Recorded = true on a read error; want false (a duplicate beats a suppressed trail)")
	}
}

func TestEngine_NilSafe(t *testing.T) {
	var e *Engine
	e.Record(context.Background(), uuid.New(), nil, Advance{Rule: RuleMerge})
	if e.Recorded(context.Background(), uuid.New(), nil, RuleMerge) {
		t.Fatal("nil engine Recorded = true")
	}
	if e.LatestRuleIs(context.Background(), uuid.New(), RuleMerge) {
		t.Fatal("nil engine LatestRuleIs = true")
	}
}

// seqEntry builds a run_auto_advanced audit entry with an explicit
// Sequence so "latest" is unambiguous — the auditStub's AppendChained
// does not assign one, and LatestRuleIs selects by highest Sequence
// (mirroring applyDriveSurfaces' sort-by-Sequence-take-last).
func seqEntry(runID uuid.UUID, seq int64, rule Rule) *audit.Entry {
	payload, _ := json.Marshal(Advance{Rule: rule})
	rid := runID
	return &audit.Entry{ID: uuid.New(), RunID: &rid, Sequence: seq, Category: Category, Payload: payload}
}

func TestEngineLatestRuleIs(t *testing.T) {
	ctx := context.Background()
	runID := uuid.New()

	// (a) true when the highest-sequence entry names the rule.
	auMatch := &auditStub{entries: []*audit.Entry{
		seqEntry(runID, 1, RuleReviewsSettledGate),
		seqEntry(runID, 2, RuleAcceptancePending),
	}}
	if !(&Engine{Audit: auMatch}).LatestRuleIs(ctx, runID, RuleAcceptancePending) {
		t.Error("LatestRuleIs = false when the latest entry names the rule; want true")
	}

	// (b) false when a LATER entry (a higher-sequence fixup_rereview_repark)
	// supersedes an earlier RuleAcceptancePending stamp — the #2122 shape.
	// Deliberately seed the superseding entry BEFORE the earlier one in the
	// slice so selection is by Sequence, not append order.
	auSuperseded := &auditStub{entries: []*audit.Entry{
		seqEntry(runID, 9, RuleFixupRereviewRepark),
		seqEntry(runID, 3, RuleAcceptancePending),
	}}
	if (&Engine{Audit: auSuperseded}).LatestRuleIs(ctx, runID, RuleAcceptancePending) {
		t.Error("LatestRuleIs = true when a later repark superseded the acceptance_pending stamp; want false")
	}
	// ...and true for the rule that IS latest.
	if !(&Engine{Audit: auSuperseded}).LatestRuleIs(ctx, runID, RuleFixupRereviewRepark) {
		t.Error("LatestRuleIs = false for the actual latest (repark) rule; want true")
	}

	// (c) false on a list/read error (fail-open — a re-stamp beats a
	// suppressed derived status).
	auErr := &auditStub{listErr: errors.New("db down")}
	if (&Engine{Audit: auErr}).LatestRuleIs(ctx, runID, RuleAcceptancePending) {
		t.Error("LatestRuleIs = true on a read error; want false (fail-open)")
	}

	// (d) false when no run_auto_advanced entries exist.
	auEmpty := &auditStub{}
	if (&Engine{Audit: auEmpty}).LatestRuleIs(ctx, runID, RuleAcceptancePending) {
		t.Error("LatestRuleIs = true on an empty trail; want false")
	}

	// (e) malformed HIGHEST-sequence entry: LatestRuleIs skips the undecodable
	// newest entry and derives from the last DECODABLE one — mirroring
	// applyDriveSurfaces' identical skip-undecodable/take-last loop (runs.go),
	// so the engine and GET /v0/runs derived_status stay in agreement even
	// when the newest entry is corrupt (a divergent fail-open here would let
	// the engine re-stamp while derived_status still reads the older entry).
	// Concretely: with a decodable RuleAcceptancePending at seq 3 and an
	// undecodable entry at seq 12, both derivations land on acceptance_pending,
	// so LatestRuleIs returns true and the arm correctly suppresses a duplicate
	// re-stamp. Pins the #2122 fix-up-review malformed-payload edge path.
	badPayload := &audit.Entry{ID: uuid.New(), RunID: &runID, Sequence: 12, Category: Category, Payload: []byte("{not valid advance json")}
	auMalformedLatest := &auditStub{entries: []*audit.Entry{
		seqEntry(runID, 3, RuleAcceptancePending),
		badPayload,
	}}
	if !(&Engine{Audit: auMalformedLatest}).LatestRuleIs(ctx, runID, RuleAcceptancePending) {
		t.Error("LatestRuleIs = false when the highest-sequence entry is undecodable and the last decodable entry names the rule; want true (mirrors applyDriveSurfaces skip-undecodable/take-last)")
	}
	// ...and false for a rule that only the undecodable entry might have named:
	// a malformed newest entry cannot be treated as the latest rule.
	if (&Engine{Audit: auMalformedLatest}).LatestRuleIs(ctx, runID, RuleFixupRereviewRepark) {
		t.Error("LatestRuleIs = true for a rule not named by any decodable entry; want false")
	}
}

// TestRulePlanApprovedHumanGate_Literal pins the persisted rule string and its
// DISTINCTNESS from RulePlanApprovedDispatch (#3014). Rule names are persisted
// in run_auto_advanced payloads and are read by the GET /v0/runs serializer and
// the MCP surface, so renaming one is a breaking change for readers; and the
// whole point of the new rule is that a workflow declaring no implement stage
// stamps a DIFFERENT edge than the implement-dispatch one, which a copy/paste
// collision between the two constants would silently undo.
func TestRulePlanApprovedHumanGate_Literal(t *testing.T) {
	if got := string(RulePlanApprovedHumanGate); got != "plan_approved_human_gate" {
		t.Errorf("RulePlanApprovedHumanGate = %q, want plan_approved_human_gate", got)
	}
	if RulePlanApprovedHumanGate == RulePlanApprovedDispatch {
		t.Errorf("RulePlanApprovedHumanGate == RulePlanApprovedDispatch (%q) — the two plan-approved successor rules must stay distinct", RulePlanApprovedDispatch)
	}
}
