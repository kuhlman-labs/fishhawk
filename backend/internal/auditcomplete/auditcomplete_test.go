package auditcomplete_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/artifact"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/auditcomplete"
	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
	"github.com/kuhlman-labs/fishhawk/backend/internal/githubclient"
	"github.com/kuhlman-labs/fishhawk/backend/internal/plan"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/securityscan"
	"github.com/kuhlman-labs/fishhawk/backend/internal/spec"
	"github.com/kuhlman-labs/fishhawk/backend/internal/stagecheck"
)

// happyPath builds a fully-complete run: plan + implement + review
// stages, all terminal, with the required artifacts and chained
// audit entries. Each test that expects a pass starts here and
// mutates one piece to assert the failure mode.
func happyPath(t *testing.T) (uuid.UUID, *fakeRuns, *fakeArtifacts, *fakeAudit) {
	t.Helper()
	runID := uuid.New()
	plan := mkStage(runID, 1, run.StageTypePlan, run.StageStateSucceeded)
	impl := mkStage(runID, 2, run.StageTypeImplement, run.StageStateSucceeded)
	rev := mkStage(runID, 3, run.StageTypeReview, run.StageStateAwaitingApproval)

	runs := &fakeRuns{stages: []*run.Stage{plan, impl, rev}}
	arts := &fakeArtifacts{
		byStage: map[uuid.UUID][]*artifact.Artifact{
			plan.ID: {planArtifact(plan.ID, "standard_v1")},
			impl.ID: {pullRequestArtifact(impl.ID)},
		},
	}
	auditRepo := &fakeAudit{}
	auditRepo.appendChained(t, runID, &plan.ID, "stage_dispatched", nil)
	auditRepo.appendChained(t, runID, &plan.ID, "trace_uploaded", traceVariantPayload("raw"))
	auditRepo.appendChained(t, runID, &plan.ID, "trace_uploaded", traceVariantPayload("redacted"))
	auditRepo.appendChained(t, runID, &impl.ID, "trace_uploaded", traceVariantPayload("raw"))
	auditRepo.appendChained(t, runID, &impl.ID, "trace_uploaded", traceVariantPayload("redacted"))

	return runID, runs, arts, auditRepo
}

func TestCompute_AllRulesPass(t *testing.T) {
	runID, runs, arts, ar := happyPath(t)
	state, missing, err := auditcomplete.Compute(context.Background(), runID, deps(runs, arts, ar))
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	if state != stagecheck.StatePass {
		t.Fatalf("state = %s want pass; missing=%v", state, missing)
	}
	if len(missing) != 0 {
		t.Fatalf("expected no missing items; got %+v", missing)
	}
}

// TestCompute_AcceptanceSkippedOutOfScope_ExemptsTraceRule pins the E38.3
// (#1657) marker-gated exemption: an acceptance stage the orchestrator
// auto-terminated (an acceptance_skipped_out_of_scope marker keyed to it) is
// succeeded yet ships NO trace bundle — Compute must still pass it. The negative
// control proves the exemption is MARKER-GATED, not blanket: the identical
// succeeded acceptance stage WITHOUT the marker still fails trace_missing.
func TestCompute_AcceptanceSkippedOutOfScope_ExemptsTraceRule(t *testing.T) {
	build := func(t *testing.T, withMarker bool) (uuid.UUID, uuid.UUID, auditcomplete.Deps) {
		t.Helper()
		runID := uuid.New()
		planS := mkStage(runID, 1, run.StageTypePlan, run.StageStateSucceeded)
		impl := mkStage(runID, 2, run.StageTypeImplement, run.StageStateSucceeded)
		rev := mkStage(runID, 3, run.StageTypeReview, run.StageStateAwaitingApproval)
		acc := mkStage(runID, 4, run.StageTypeAcceptance, run.StageStateSucceeded)

		runs := &fakeRuns{stages: []*run.Stage{planS, impl, rev, acc}}
		arts := &fakeArtifacts{byStage: map[uuid.UUID][]*artifact.Artifact{
			planS.ID: {planArtifact(planS.ID, "standard_v1")},
			impl.ID:  {pullRequestArtifact(impl.ID)},
		}}
		au := &fakeAudit{}
		// Plan + implement ship both trace variants; the acceptance stage
		// deliberately ships NONE (the auto-terminated stage runs no agent).
		au.appendChained(t, runID, &planS.ID, "trace_uploaded", traceVariantPayload("raw"))
		au.appendChained(t, runID, &planS.ID, "trace_uploaded", traceVariantPayload("redacted"))
		au.appendChained(t, runID, &impl.ID, "trace_uploaded", traceVariantPayload("raw"))
		au.appendChained(t, runID, &impl.ID, "trace_uploaded", traceVariantPayload("redacted"))
		if withMarker {
			au.appendChained(t, runID, &acc.ID, "acceptance_skipped_out_of_scope", json.RawMessage(`{"out_of_scope_count":1}`))
		}
		return runID, acc.ID, deps(runs, arts, au)
	}

	t.Run("with marker -> pass despite no acceptance trace", func(t *testing.T) {
		runID, _, d := build(t, true)
		state, missing, err := auditcomplete.Compute(context.Background(), runID, d)
		if err != nil {
			t.Fatalf("Compute: %v", err)
		}
		if state != stagecheck.StatePass {
			t.Fatalf("state = %s, want pass; missing=%+v", state, missing)
		}
		if len(missing) != 0 {
			t.Fatalf("want no missing items; got %+v", missing)
		}
	})

	t.Run("without marker -> trace_missing for the acceptance stage", func(t *testing.T) {
		runID, accID, d := build(t, false)
		state, missing, err := auditcomplete.Compute(context.Background(), runID, d)
		if err != nil {
			t.Fatalf("Compute: %v", err)
		}
		if state != stagecheck.StateFail {
			t.Fatalf("state = %s, want fail (an unmarked acceptance stage still needs its trace); missing=%+v", state, missing)
		}
		if !containsKind(missing, auditcomplete.MissingTrace) {
			t.Fatalf("want a trace_missing item for the unmarked acceptance stage; got %+v", missing)
		}
		// The trace_missing must name the acceptance stage specifically.
		named := false
		for _, m := range missing {
			if m.Kind == auditcomplete.MissingTrace && strings.Contains(m.Detail, "acceptance") {
				named = true
			}
		}
		if !named {
			t.Errorf("trace_missing detail should name the acceptance stage (%s); got %+v", accID, missing)
		}
	})
}

// TestCompute_AcceptanceShortCircuit_ExemptsTraceRule pins the #1728 (E41.5) /
// #1748 (E41.6) basis-gated exemption boundary: an acceptance stage the
// orchestrator SHORT-CIRCUITED (an acceptance_outcome_recorded entry carrying an
// exempt basis keyed to it) is succeeded yet ships NO trace bundle — Compute
// must still pass it. The exemption is BASIS-GATED, not blanket: it honors
// EXACTLY the two known basis values (empty-criteria, all-skip-with-basis); a
// foreign/unknown basis, and a normal validator-shipped verdict with NO basis at
// all, both still fail trace_missing. This is the cross-boundary assertion that
// the orchestrator's emitted verdict shape actually satisfies the downstream
// trace-exemption gate.
func TestCompute_AcceptanceShortCircuit_ExemptsTraceRule(t *testing.T) {
	// Build the acceptance_outcome_recorded payload. An empty basis string means
	// "omit the basis field entirely" (a normal validator-shipped verdict). The
	// exempt cases reference the SAME shared constants the orchestrator emit
	// helper and the auditcomplete reader use, so a producer/consumer drift is a
	// compile error, not a silent test miss.
	// The verdict is parameterized because #2347 changed it: a short-circuited
	// stage now records not_validated where it used to record passed. The
	// exemption keys on the BASIS, never on the verdict, so both must be exempt —
	// verdictShortCircuitCases below drives that explicitly.
	shortCircuitPayloadWithVerdict := func(t *testing.T, basis, verdict, outcome string) json.RawMessage {
		t.Helper()
		m := map[string]any{
			"verdict":        verdict,
			"outcome":        outcome,
			"criteria_total": 0,
		}
		if basis != "" {
			m[plan.AcceptanceBasisKey] = basis
		}
		b, err := json.Marshal(m)
		if err != nil {
			t.Fatalf("marshal payload: %v", err)
		}
		return b
	}
	// shortCircuitPayload records what the orchestrator ACTUALLY emits today
	// (#2347): a not_validated verdict.
	shortCircuitPayload := func(t *testing.T, basis string) json.RawMessage {
		t.Helper()
		return shortCircuitPayloadWithVerdict(t, basis,
			plan.AcceptanceVerdictNotValidated, plan.AcceptanceOutcomeNotValidated)
	}

	buildWithPayload := func(t *testing.T, payload json.RawMessage) (uuid.UUID, uuid.UUID, auditcomplete.Deps) {
		t.Helper()
		runID := uuid.New()
		planS := mkStage(runID, 1, run.StageTypePlan, run.StageStateSucceeded)
		impl := mkStage(runID, 2, run.StageTypeImplement, run.StageStateSucceeded)
		rev := mkStage(runID, 3, run.StageTypeReview, run.StageStateAwaitingApproval)
		acc := mkStage(runID, 4, run.StageTypeAcceptance, run.StageStateSucceeded)

		runs := &fakeRuns{stages: []*run.Stage{planS, impl, rev, acc}}
		arts := &fakeArtifacts{byStage: map[uuid.UUID][]*artifact.Artifact{
			planS.ID: {planArtifact(planS.ID, "standard_v1")},
			impl.ID:  {pullRequestArtifact(impl.ID)},
		}}
		au := &fakeAudit{}
		au.appendChained(t, runID, &planS.ID, "trace_uploaded", traceVariantPayload("raw"))
		au.appendChained(t, runID, &planS.ID, "trace_uploaded", traceVariantPayload("redacted"))
		au.appendChained(t, runID, &impl.ID, "trace_uploaded", traceVariantPayload("raw"))
		au.appendChained(t, runID, &impl.ID, "trace_uploaded", traceVariantPayload("redacted"))
		// The short-circuited acceptance stage ships NO trace; it records only the
		// acceptance_outcome_recorded verdict (with or without an exempt basis).
		au.appendChained(t, runID, &acc.ID, "acceptance_outcome_recorded", payload)
		return runID, acc.ID, deps(runs, arts, au)
	}
	build := func(t *testing.T, basis string) (uuid.UUID, uuid.UUID, auditcomplete.Deps) {
		t.Helper()
		return buildWithPayload(t, shortCircuitPayload(t, basis))
	}

	// #2347 REGRESSION PIN: the exemption is BASIS-keyed, not verdict-keyed. The
	// short-circuit's verdict changed from "passed" to "not_validated"; the
	// exemption must fire identically for BOTH, or a short-circuited run would
	// start red-lining the audit-complete gate on a missing trace it never had.
	for _, tc := range []struct{ name, verdict, outcome string }{
		{"post-#2347 not_validated verdict", plan.AcceptanceVerdictNotValidated, plan.AcceptanceOutcomeNotValidated},
		{"pre-#2347 passed verdict (already-written rows)", "passed", "accepted"},
	} {
		t.Run("exemption is verdict-independent: "+tc.name, func(t *testing.T) {
			runID, _, d := buildWithPayload(t, shortCircuitPayloadWithVerdict(t,
				plan.AcceptanceBasisAllSkipWithBasis, tc.verdict, tc.outcome))
			state, missing, err := auditcomplete.Compute(context.Background(), runID, d)
			if err != nil {
				t.Fatalf("Compute: %v", err)
			}
			if state != stagecheck.StatePass {
				t.Fatalf("state = %s, want pass — the trace exemption keys on basis, not verdict; missing=%+v", state, missing)
			}
		})
	}

	// Exempt basis values -> pass despite no acceptance trace.
	for _, basis := range []string{plan.AcceptanceBasisEmptyCriteria, plan.AcceptanceBasisAllSkipWithBasis} {
		t.Run("basis="+basis+" -> pass despite no acceptance trace", func(t *testing.T) {
			runID, _, d := build(t, basis)
			state, missing, err := auditcomplete.Compute(context.Background(), runID, d)
			if err != nil {
				t.Fatalf("Compute: %v", err)
			}
			if state != stagecheck.StatePass {
				t.Fatalf("state = %s, want pass; missing=%+v", state, missing)
			}
			if len(missing) != 0 {
				t.Fatalf("want no missing items; got %+v", missing)
			}
		})
	}

	// Non-exempt cases -> trace_missing for the acceptance stage. A foreign basis
	// is NOT one of the two honored values; a normal validator-shipped verdict
	// carries no basis at all. Both still require the trace — the exemption must
	// never widen to a stage that really did run an agent. The last case is the
	// #2347 boundary from the other side: even the new not_validated verdict does
	// NOT self-exempt without a recognized basis.
	for _, tc := range []struct {
		name    string
		payload json.RawMessage
	}{
		{name: "foreign basis (not honored) -> trace_missing", payload: shortCircuitPayload(t, "bogus-basis")},
		{name: "no basis, normal passed verdict -> trace_missing", payload: shortCircuitPayloadWithVerdict(t, "", "passed", "accepted")},
		{name: "no basis, not_validated verdict -> trace_missing", payload: shortCircuitPayload(t, "")},
		// #3397: the POST-RUN not_validated bases are DELIBERATELY not exempted —
		// a runner spawned, so the trace is owed exactly like a normal run.
		{name: "all-skip-observed basis -> trace_missing", payload: shortCircuitPayload(t, plan.AcceptanceBasisAllSkipObserved)},
		{name: "no-rows-observed basis -> trace_missing", payload: shortCircuitPayload(t, plan.AcceptanceBasisNoRowsObserved)},
		{name: "all-retired-observed basis -> trace_missing", payload: shortCircuitPayload(t, plan.AcceptanceBasisAllRetiredObserved)},
		{name: "added-only-observed basis -> trace_missing", payload: shortCircuitPayload(t, plan.AcceptanceBasisAddedOnlyObserved)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runID, accID, d := buildWithPayload(t, tc.payload)
			state, missing, err := auditcomplete.Compute(context.Background(), runID, d)
			if err != nil {
				t.Fatalf("Compute: %v", err)
			}
			if state != stagecheck.StateFail {
				t.Fatalf("state = %s, want fail (a non-exempt acceptance verdict still needs its trace); missing=%+v", state, missing)
			}
			if !containsKind(missing, auditcomplete.MissingTrace) {
				t.Fatalf("want a trace_missing item for the non-exempt acceptance stage; got %+v", missing)
			}
			named := false
			for _, m := range missing {
				if m.Kind == auditcomplete.MissingTrace && strings.Contains(m.Detail, "acceptance") {
					named = true
				}
			}
			if !named {
				t.Errorf("trace_missing detail should name the acceptance stage (%s); got %+v", accID, missing)
			}
		})
	}
}

// TestCompute_AcceptanceOutcomeReadError_Transient pins the #1728 read-failure
// posture: a failure reading the acceptance_outcome_recorded entries (the
// basis-exemption source) is transient — Compute returns an error the caller
// retries, never a silent under- or over-gate.
func TestCompute_AcceptanceOutcomeReadError_Transient(t *testing.T) {
	runID, runs, arts, ar := happyPath(t)
	ar.catErr = map[string]error{"acceptance_outcome_recorded": errors.New("boom")}
	_, _, err := auditcomplete.Compute(context.Background(), runID, deps(runs, arts, ar))
	if err == nil {
		t.Fatal("Compute must return a transient error when the acceptance-outcome read fails")
	}
	if !strings.Contains(err.Error(), "acceptance outcome entries") {
		t.Errorf("error = %v, want it to name the acceptance outcome entries read", err)
	}
}

// TestCompute_AcceptanceSkipMarkerReadError_Transient pins the E38.3 (#1657)
// read-failure posture: a failure reading the acceptance_skipped_out_of_scope
// markers is transient — Compute returns an error the caller retries, never a
// silent under- or over-gate.
func TestCompute_AcceptanceSkipMarkerReadError_Transient(t *testing.T) {
	runID, runs, arts, ar := happyPath(t)
	ar.catErr = map[string]error{"acceptance_skipped_out_of_scope": errors.New("boom")}
	_, _, err := auditcomplete.Compute(context.Background(), runID, deps(runs, arts, ar))
	if err == nil {
		t.Fatal("Compute must return a transient error when the skip-marker read fails")
	}
	if !strings.Contains(err.Error(), "acceptance skip markers") {
		t.Errorf("error = %v, want it to name the acceptance skip markers read", err)
	}
}

func TestCompute_PendingWhenStageMidFlight(t *testing.T) {
	runID, runs, arts, ar := happyPath(t)
	// Implement stage hasn't terminated yet.
	runs.stages[1].State = run.StageStateRunning
	state, missing, err := auditcomplete.Compute(context.Background(), runID, deps(runs, arts, ar))
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	if state != stagecheck.StatePending {
		t.Fatalf("state = %s want pending", state)
	}
	// E64.59 / #3190: this branch used to return an EMPTY missing list, which
	// is the whole reason a stranded fishhawk_audit_complete published a check
	// run with a null output.text. It now carries its cause. The STATE is
	// unchanged — that is the invariant this assertion still pins.
	if len(missing) != 1 || missing[0].Kind != auditcomplete.MissingStageNotTerminal {
		t.Fatalf("missing = %+v, want exactly one stage_not_terminal item", missing)
	}
}

// TestCompute_MidFlightPendingNamesNonTerminalStage pins the #3190 detail
// shape: the mid-flight pending NAMES the stage type, its short id and its
// current state. Counterfactual: deleting the MissingItem construction in
// Compute's mid-flight branch makes this RED.
func TestCompute_MidFlightPendingNamesNonTerminalStage(t *testing.T) {
	runID, runs, arts, ar := happyPath(t)
	runs.stages[1].State = run.StageStateRunning
	implID := runs.stages[1].ID.String()[:8]

	state, missing, err := auditcomplete.Compute(context.Background(), runID, deps(runs, arts, ar))
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	if state != stagecheck.StatePending {
		t.Fatalf("state = %s want pending", state)
	}
	if len(missing) != 1 {
		t.Fatalf("missing = %+v, want exactly one item", missing)
	}
	if missing[0].Kind != auditcomplete.MissingStageNotTerminal {
		t.Errorf("kind = %q, want stage_not_terminal", missing[0].Kind)
	}
	for _, want := range []string{"implement", implID, "running"} {
		if !strings.Contains(missing[0].Detail, want) {
			t.Errorf("detail = %q, want it to contain %q", missing[0].Detail, want)
		}
	}
}

// TestCompute_ReopenedAcceptanceDetailNamesRedispatch pins the ACTION-bearing
// shape: an acceptance stage that a fix-up push re-opened (#1682) draws the
// re-dispatch instruction, not the generic wording. Counterfactual: deleting
// the acceptance_reopened lookup in stageNotTerminalDetail makes this RED.
func TestCompute_ReopenedAcceptanceDetailNamesRedispatch(t *testing.T) {
	runID, runs, arts, ar := happyPath(t)
	acc := mkStage(runID, 4, run.StageTypeAcceptance, run.StageStatePending)
	runs.stages = append(runs.stages, acc)
	ar.appendChained(t, runID, &acc.ID, "acceptance_reopened",
		json.RawMessage(`{"prior_state":"succeeded","head_sha":"f1xuphead"}`))

	state, missing, err := auditcomplete.Compute(context.Background(), runID, deps(runs, arts, ar))
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	if state != stagecheck.StatePending {
		t.Fatalf("state = %s want pending", state)
	}
	if len(missing) != 1 || missing[0].Kind != auditcomplete.MissingStageNotTerminal {
		t.Fatalf("missing = %+v, want one stage_not_terminal item", missing)
	}
	for _, want := range []string{
		acc.ID.String()[:8],
		"re-opened by a fix-up push",
		"fishhawk_dispatch_stage",
		"clears on its own once acceptance settles",
	} {
		if !strings.Contains(missing[0].Detail, want) {
			t.Errorf("detail = %q, want it to contain %q", missing[0].Detail, want)
		}
	}
}

// TestStageNotTerminalDetail_SingleSourcedFromRunRenderer is the E64.63 / #3222
// single-sourcing PIN. The three #3190/#3224 tests around it assert the SHIPPED
// PHRASES and pass UNCHANGED — that is the byte-identity proof the refactor
// changed no operator-facing text. This test asserts the stronger property they
// cannot: that the detail is EQUAL to what run.AcceptanceBlockerAdvisory
// renders, so a future edit to either copy cannot silently reintroduce the
// duplication that acceptanceAwaitsRedispatch used to be.
func TestStageNotTerminalDetail_SingleSourcedFromRunRenderer(t *testing.T) {
	const checkTail = " — this check clears on its own once acceptance settles."
	for _, st := range []run.StageState{
		run.StageStatePending,
		run.StageStateAwaitingHostDispatch,
		run.StageStateDispatched,
		run.StageStateRunning,
	} {
		t.Run(string(st), func(t *testing.T) {
			runID, runs, arts, ar := happyPath(t)
			acc := mkStage(runID, 4, run.StageTypeAcceptance, st)
			runs.stages = append(runs.stages, acc)
			ar.appendChained(t, runID, &acc.ID, "acceptance_reopened",
				json.RawMessage(`{"prior_state":"succeeded","head_sha":"f1xuphead"}`))

			_, missing, err := auditcomplete.Compute(context.Background(), runID, deps(runs, arts, ar))
			if err != nil {
				t.Fatalf("Compute: %v", err)
			}
			if len(missing) != 1 {
				t.Fatalf("missing = %+v, want exactly one item", missing)
			}
			want := run.AcceptanceBlockerAdvisory(acc.ID.String()[:8], st, true, checkTail)
			if missing[0].Detail != want {
				t.Fatalf("detail is not the shared renderer's output:\n got %q\nwant %q", missing[0].Detail, want)
			}
		})
	}
}

// TestCompute_ReopenedAcceptanceScopedToStage is the #3222 binding-condition-1
// assertion on this surface. A NON-MATCHING scoped entry is present — an
// acceptance_reopened entry whose stage id belongs to a DIFFERENT stage — so
// the detail must draw the GENERIC wording, never the stronger "a fix-up
// re-opened this" claim. An absence-only test passes just as happily against an
// implementation that matches on the category alone.
func TestCompute_ReopenedAcceptanceScopedToStage(t *testing.T) {
	runID, runs, arts, ar := happyPath(t)
	acc := mkStage(runID, 4, run.StageTypeAcceptance, run.StageStatePending)
	runs.stages = append(runs.stages, acc)
	// A stale entry from an EARLIER, already-terminal acceptance stage of the
	// same run. Terminal, so it is not itself a stage_not_terminal item.
	stale := mkStage(runID, 3, run.StageTypeAcceptance, run.StageStateSucceeded)
	runs.stages = append(runs.stages, stale)
	ar.appendChained(t, runID, &stale.ID, "acceptance_reopened",
		json.RawMessage(`{"prior_state":"succeeded","head_sha":"0ldhead"}`))

	_, missing, err := auditcomplete.Compute(context.Background(), runID, deps(runs, arts, ar))
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	if len(missing) != 1 || missing[0].Kind != auditcomplete.MissingStageNotTerminal {
		t.Fatalf("missing = %+v, want one stage_not_terminal item", missing)
	}
	if strings.Contains(missing[0].Detail, "re-opened by a fix-up push") {
		t.Errorf("a non-matching scoped entry drew the re-opened claim: %q", missing[0].Detail)
	}
	if !strings.Contains(missing[0].Detail, "the run is not terminal") {
		t.Errorf("detail is not the generic shape: %q", missing[0].Detail)
	}
}

// TestCompute_ReopenedAcceptanceInFlight_DoesNotNameRedispatch pins the
// TRUTHFULNESS of the action-bearing shape once the operator has FOLLOWED it.
// The `acceptance_reopened` entry is history and never goes away, so keying the
// re-dispatch instruction on its presence alone kept telling the operator to
// re-dispatch a stage whose re-run was already running. Counterfactual:
// deleting the acceptanceAwaitsRedispatch split in stageNotTerminalDetail makes
// this RED on the "fishhawk_dispatch_stage" assertion.
func TestCompute_ReopenedAcceptanceInFlight_DoesNotNameRedispatch(t *testing.T) {
	// Every state a re-opened acceptance stage can be in once its re-run
	// exists. `pending` and `awaiting_host_dispatch` are the dispatchable
	// pair covered by TestCompute_ReopenedAcceptanceDetailNamesRedispatch.
	for _, st := range []run.StageState{
		run.StageStateDispatched,
		run.StageStateRunning,
	} {
		t.Run(string(st), func(t *testing.T) {
			runID, runs, arts, ar := happyPath(t)
			acc := mkStage(runID, 4, run.StageTypeAcceptance, st)
			runs.stages = append(runs.stages, acc)
			ar.appendChained(t, runID, &acc.ID, "acceptance_reopened",
				json.RawMessage(`{"prior_state":"succeeded","head_sha":"f1xuphead"}`))

			state, missing, err := auditcomplete.Compute(context.Background(), runID, deps(runs, arts, ar))
			if err != nil {
				t.Fatalf("Compute: %v", err)
			}
			if state != stagecheck.StatePending {
				t.Fatalf("state = %s want pending", state)
			}
			if len(missing) != 1 || missing[0].Kind != auditcomplete.MissingStageNotTerminal {
				t.Fatalf("missing = %+v, want one stage_not_terminal item", missing)
			}
			// The defect: a re-run already in flight must NOT be told to
			// re-dispatch, and must not claim it "has not been re-run".
			for _, unwanted := range []string{"fishhawk_dispatch_stage", "has not been re-run"} {
				if strings.Contains(missing[0].Detail, unwanted) {
					t.Errorf("detail = %q, want it NOT to contain %q for an in-flight re-run", missing[0].Detail, unwanted)
				}
			}
			// It still says WHY the stage is non-terminal (the re-open), names
			// the live state, and keeps the self-clearing promise.
			for _, want := range []string{
				acc.ID.String()[:8],
				"re-opened by a fix-up push",
				"already in flight",
				string(st),
				"clears on its own once acceptance settles",
			} {
				if !strings.Contains(missing[0].Detail, want) {
					t.Errorf("detail = %q, want it to contain %q", missing[0].Detail, want)
				}
			}
		})
	}
}

// TestCompute_ReopenedAcceptanceAwaitingHostDispatch_NamesRedispatch pins the
// OTHER half of the split: `awaiting_host_dispatch` is a local run's
// pre-dispatch park, so it is still the operator's move and keeps the
// action-bearing wording. Without this, narrowing the dispatchable set to
// `pending` alone would go unnoticed.
func TestCompute_ReopenedAcceptanceAwaitingHostDispatch_NamesRedispatch(t *testing.T) {
	runID, runs, arts, ar := happyPath(t)
	acc := mkStage(runID, 4, run.StageTypeAcceptance, run.StageStateAwaitingHostDispatch)
	runs.stages = append(runs.stages, acc)
	ar.appendChained(t, runID, &acc.ID, "acceptance_reopened", nil)

	_, missing, err := auditcomplete.Compute(context.Background(), runID, deps(runs, arts, ar))
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	if len(missing) != 1 {
		t.Fatalf("missing = %+v, want one item", missing)
	}
	if !strings.Contains(missing[0].Detail, "fishhawk_dispatch_stage") {
		t.Errorf("detail = %q, want the re-dispatch instruction for a stage parked at awaiting_host_dispatch", missing[0].Detail)
	}
}

// TestCompute_ReopenedLookupReadError_DegradesToGenericDetail pins the FAIL-OPEN
// posture of the acceptance_reopened lookup: a read error must degrade to the
// generic detail and NEVER surface as a Compute error. This whole change is
// about making a block readable — it must not become a new way to fail.
//
// Deliberately distinct from TestCompute_AcceptanceOutcomeReadError_Transient
// and TestCompute_AcceptanceSkipMarkerReadError_Transient, which pin the
// OPPOSITE posture on the two reads that gate the exemption sets: those reads
// decide whether a stage is in scope at all, so failing them silently would
// under- or over-gate. This one only sharpens wording.
func TestCompute_ReopenedLookupReadError_DegradesToGenericDetail(t *testing.T) {
	runID, runs, arts, ar := happyPath(t)
	acc := mkStage(runID, 4, run.StageTypeAcceptance, run.StageStatePending)
	runs.stages = append(runs.stages, acc)
	ar.appendChained(t, runID, &acc.ID, "acceptance_reopened", nil)
	ar.catErr = map[string]error{"acceptance_reopened": errors.New("boom")}

	state, missing, err := auditcomplete.Compute(context.Background(), runID, deps(runs, arts, ar))
	if err != nil {
		t.Fatalf("Compute must NOT error when the acceptance_reopened read fails: %v", err)
	}
	if state != stagecheck.StatePending {
		t.Fatalf("state = %s want pending", state)
	}
	if len(missing) != 1 {
		t.Fatalf("missing = %+v, want one item", missing)
	}
	if strings.Contains(missing[0].Detail, "fishhawk_dispatch_stage") {
		t.Errorf("detail = %q, want the GENERIC detail when the reopen lookup fails", missing[0].Detail)
	}
	if !strings.Contains(missing[0].Detail, "the run is not terminal") {
		t.Errorf("detail = %q, want the generic mid-flight wording", missing[0].Detail)
	}
}

// TestCompute_MidFlightPendingIsNotFail pins the STATE invariant: a mid-flight
// run was pending before this change and is pending after. Turning a benign
// wait into a RED required check on every in-flight run in the fleet is the one
// way this change could do real damage.
//
// HONEST SCOPE, measured rather than asserted. The mid-flight branch returns
// StatePending DIRECTLY, so onlyPendingFlavored is not consulted on this path.
// Removing MissingStageNotTerminal from that switch was RUN and observed GREEN
// here — the registration is a defensive CLASSIFICATION (correct if a future
// refactor ever routes this kind through the fail→pending demotion), and there
// is no reachable mutation that discriminates it today. What this test DOES
// discriminate was also run: flipping the mid-flight return to StateFail turns
// it RED.
func TestCompute_MidFlightPendingIsNotFail(t *testing.T) {
	runID, runs, arts, ar := happyPath(t)
	runs.stages[1].State = run.StageStateRunning
	state, _, err := auditcomplete.Compute(context.Background(), runID, deps(runs, arts, ar))
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	if state == stagecheck.StateFail {
		t.Fatal("a mid-flight run must never be FAIL: the mid-flight branch stopped returning StatePending")
	}
	if state != stagecheck.StatePending {
		t.Fatalf("state = %s want pending", state)
	}
}

func TestCompute_FailWhenPlanMissing(t *testing.T) {
	runID, runs, arts, ar := happyPath(t)
	planID := runs.stages[0].ID
	delete(arts.byStage, planID)
	state, missing, _ := auditcomplete.Compute(context.Background(), runID, deps(runs, arts, ar))
	if state != stagecheck.StateFail {
		t.Fatalf("state = %s want fail", state)
	}
	if !containsKind(missing, auditcomplete.MissingPlan) {
		t.Fatalf("missing did not include plan_missing: %+v", missing)
	}
}

func TestCompute_FailWhenPlanWrongSchemaVersion(t *testing.T) {
	runID, runs, arts, ar := happyPath(t)
	planID := runs.stages[0].ID
	arts.byStage[planID] = []*artifact.Artifact{planArtifact(planID, "draft_v0")}
	state, missing, _ := auditcomplete.Compute(context.Background(), runID, deps(runs, arts, ar))
	if state != stagecheck.StateFail {
		t.Fatalf("state = %s want fail", state)
	}
	if !containsKind(missing, auditcomplete.MissingPlan) {
		t.Fatalf("missing did not include plan_missing: %+v", missing)
	}
}

func TestCompute_FailWhenRedactedTraceMissing(t *testing.T) {
	runID, runs, arts, ar := happyPath(t)
	implID := runs.stages[1].ID
	// Drop the implement stage's redacted trace entry.
	ar.dropEntry(func(e *audit.Entry) bool {
		if e.StageID == nil || *e.StageID != implID {
			return false
		}
		if e.Category != "trace_uploaded" {
			return false
		}
		return string(e.Payload) == string(traceVariantPayload("redacted"))
	})
	state, missing, _ := auditcomplete.Compute(context.Background(), runID, deps(runs, arts, ar))
	if state != stagecheck.StateFail {
		t.Fatalf("state = %s want fail", state)
	}
	if !containsKind(missing, auditcomplete.MissingTrace) {
		t.Fatalf("missing did not include trace_missing: %+v", missing)
	}
}

func TestCompute_FailWhenStageHasNoTraceEntry(t *testing.T) {
	runID, runs, arts, ar := happyPath(t)
	implID := runs.stages[1].ID
	ar.dropEntry(func(e *audit.Entry) bool {
		return e.StageID != nil && *e.StageID == implID && e.Category == "trace_uploaded"
	})
	state, missing, _ := auditcomplete.Compute(context.Background(), runID, deps(runs, arts, ar))
	if state != stagecheck.StateFail {
		t.Fatalf("state = %s want fail", state)
	}
	if !containsKind(missing, auditcomplete.MissingTrace) {
		t.Fatalf("missing did not include trace_missing: %+v", missing)
	}
}

func TestCompute_FailWhenPullRequestMissing(t *testing.T) {
	runID, runs, arts, ar := happyPath(t)
	implID := runs.stages[1].ID
	delete(arts.byStage, implID)
	state, missing, _ := auditcomplete.Compute(context.Background(), runID, deps(runs, arts, ar))
	if state != stagecheck.StateFail {
		t.Fatalf("state = %s want fail", state)
	}
	if !containsKind(missing, auditcomplete.MissingPullRequest) {
		t.Fatalf("missing did not include pr_missing: %+v", missing)
	}
}

func TestCompute_FailWhenChainTampered(t *testing.T) {
	runID, runs, arts, ar := happyPath(t)
	// Mutate the second entry's payload after-the-fact: this
	// breaks the recomputed hash without changing the stored
	// EntryHash.
	ar.entries[1].Payload = json.RawMessage(`{"variant":"raw","tampered":true}`)
	state, missing, _ := auditcomplete.Compute(context.Background(), runID, deps(runs, arts, ar))
	if state != stagecheck.StateFail {
		t.Fatalf("state = %s want fail", state)
	}
	if !containsKind(missing, auditcomplete.MissingChain) {
		t.Fatalf("missing did not include chain_invalid: %+v", missing)
	}
}

func TestCompute_PassWithoutPlanStage(t *testing.T) {
	// routine_change-shaped run: implement only, no plan, no review.
	runID := uuid.New()
	impl := mkStage(runID, 1, run.StageTypeImplement, run.StageStateSucceeded)
	runs := &fakeRuns{stages: []*run.Stage{impl}}
	arts := &fakeArtifacts{byStage: map[uuid.UUID][]*artifact.Artifact{
		impl.ID: {pullRequestArtifact(impl.ID)},
	}}
	ar := &fakeAudit{}
	ar.appendChained(t, runID, &impl.ID, "trace_uploaded", traceVariantPayload("raw"))
	ar.appendChained(t, runID, &impl.ID, "trace_uploaded", traceVariantPayload("redacted"))

	state, missing, err := auditcomplete.Compute(context.Background(), runID, deps(runs, arts, ar))
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	if state != stagecheck.StatePass {
		t.Fatalf("state = %s want pass; missing=%+v", state, missing)
	}
}

func TestCompute_ListStagesError(t *testing.T) {
	runID := uuid.New()
	runs := &fakeRuns{listErr: errors.New("db down")}
	state, _, err := auditcomplete.Compute(context.Background(), runID, deps(runs, &fakeArtifacts{}, &fakeAudit{}))
	if err == nil {
		t.Fatalf("expected error, got nil")
	}
	if state != stagecheck.StatePending {
		t.Fatalf("state = %s want pending on error path", state)
	}
}

func TestCompute_NilDeps(t *testing.T) {
	_, _, err := auditcomplete.Compute(context.Background(), uuid.New(), auditcomplete.Deps{})
	if err == nil {
		t.Fatalf("expected error from nil deps")
	}
}

// --- Rule 5 (foreign commit, #282) ---

// foreignCommitSetup builds a run with a populated PR artifact +
// known head_sha + installation. The four tests below mutate one
// piece (the live PRHead callback, the parent chain, etc.) to drive
// the behavior they care about. Returns the runID + the fake repos
// + the canonical recorded head_sha.
func foreignCommitSetup(t *testing.T) (uuid.UUID, *fakeRuns, *fakeArtifacts, *fakeAudit, string) {
	t.Helper()
	runID := uuid.New()
	plan := mkStage(runID, 1, run.StageTypePlan, run.StageStateSucceeded)
	impl := mkStage(runID, 2, run.StageTypeImplement, run.StageStateSucceeded)
	rev := mkStage(runID, 3, run.StageTypeReview, run.StageStateAwaitingApproval)

	const recordedSHA = "abc123def4567890abc123def4567890abc12345"
	const prNumber = 275

	installID := int64(99)
	runs := &fakeRuns{
		stages: []*run.Stage{plan, impl, rev},
		runs: map[uuid.UUID]*run.Run{
			runID: {
				ID:             runID,
				Repo:           "kuhlman-labs/fishhawk",
				WorkflowID:     "feature_change",
				InstallationID: &installID,
			},
		},
	}
	arts := &fakeArtifacts{
		byStage: map[uuid.UUID][]*artifact.Artifact{
			plan.ID: {planArtifact(plan.ID, "standard_v1")},
			impl.ID: {pullRequestArtifactWithBody(impl.ID, recordedSHA, prNumber)},
		},
	}
	auditRepo := &fakeAudit{}
	auditRepo.appendChained(t, runID, &plan.ID, "trace_uploaded", traceVariantPayload("raw"))
	auditRepo.appendChained(t, runID, &plan.ID, "trace_uploaded", traceVariantPayload("redacted"))
	auditRepo.appendChained(t, runID, &impl.ID, "trace_uploaded", traceVariantPayload("raw"))
	auditRepo.appendChained(t, runID, &impl.ID, "trace_uploaded", traceVariantPayload("redacted"))

	return runID, runs, arts, auditRepo, recordedSHA
}

func TestCompute_Rule5_PRHeadMatches_Passes(t *testing.T) {
	// Live HEAD matches the recorded artifact head_sha → pass.
	// This is the canonical happy path; everything other rules say
	// pass should keep passing once rule 5 lands.
	runID, runs, arts, ar, recordedSHA := foreignCommitSetup(t)
	d := auditcomplete.Deps{
		Runs: runs, Artifacts: arts, Audit: ar,
		PRHead: stubPRHead(t, recordedSHA, nil),
	}
	state, missing, err := auditcomplete.Compute(context.Background(), runID, d)
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	if state != stagecheck.StatePass {
		t.Errorf("state = %s want pass; missing=%+v", state, missing)
	}
}

func TestCompute_Rule5_ForeignCommit_Fails(t *testing.T) {
	// Live HEAD differs from the recorded SHA — exactly the case
	// the user reproduced by pushing a prettier fix directly to PR
	// #275 (which then had `fishhawk_audit_complete` stay green
	// because the rule didn't exist yet). Pre-#282 we'd render
	// pass; post-#282 the drift fails the rule with the foreign-
	// commit kind and both shas in the detail.
	runID, runs, arts, ar, _ := foreignCommitSetup(t)
	const foreignSHA = "deadbeef1111deadbeef1111deadbeef11111111"
	d := auditcomplete.Deps{
		Runs: runs, Artifacts: arts, Audit: ar,
		PRHead: stubPRHead(t, foreignSHA, nil),
	}
	state, missing, err := auditcomplete.Compute(context.Background(), runID, d)
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	if state != stagecheck.StateFail {
		t.Fatalf("state = %s, want fail; missing=%+v", state, missing)
	}
	if !containsKind(missing, auditcomplete.MissingForeignCommit) {
		t.Errorf("expected foreign_commit missing item; got %+v", missing)
	}
	// Detail names both the observed and known shas so a reviewer
	// can identify the drift without cross-referencing.
	var detail string
	for _, m := range missing {
		if m.Kind == auditcomplete.MissingForeignCommit {
			detail = m.Detail
		}
	}
	if !strings.Contains(detail, foreignSHA[:7]) {
		t.Errorf("detail should name observed sha %q: %s", foreignSHA[:7], detail)
	}
}

func TestCompute_Rule5_LiveFetchFailure_Pending(t *testing.T) {
	// GitHub fetch errors must NOT flip the audit to fail — that
	// produces a flapping signal on every transient outage. The
	// rule emits a `head_fetch_failed` missing item and the overall
	// state demotes to pending so branch protection re-evaluates
	// on the next successful publish.
	runID, runs, arts, ar, _ := foreignCommitSetup(t)
	d := auditcomplete.Deps{
		Runs: runs, Artifacts: arts, Audit: ar,
		PRHead: stubPRHead(t, "", errors.New("rate limited")),
	}
	state, missing, err := auditcomplete.Compute(context.Background(), runID, d)
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	if state != stagecheck.StatePending {
		t.Errorf("state = %s want pending (head_fetch_failed shouldn't fail audit); missing=%+v", state, missing)
	}
	if !containsKind(missing, auditcomplete.MissingHeadFetchFail) {
		t.Errorf("expected head_fetch_failed missing item; got %+v", missing)
	}
}

func TestCompute_Rule5_NilPRHead_SkipsCleanly(t *testing.T) {
	// Dev / CLI posture: no GitHub client wired. Compute MUST skip
	// rule 5 cleanly — other rules still evaluate, the overall
	// state is the rest-of-the-audit's verdict (pass here).
	runID, runs, arts, ar, _ := foreignCommitSetup(t)
	d := auditcomplete.Deps{Runs: runs, Artifacts: arts, Audit: ar} // PRHead nil
	state, missing, err := auditcomplete.Compute(context.Background(), runID, d)
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	if state != stagecheck.StatePass {
		t.Errorf("state = %s want pass (nil PRHead skips rule 5); missing=%+v", state, missing)
	}
}

// TestCompute_Rule5_FixupPushedHead_NotForeign proves the #1682 knownSHAs
// extension: a live PR HEAD present ONLY in a fixup_pushed audit entry (not in
// the stale PR-open artifact) is recognized as Fishhawk-authored, not flagged
// foreign_commit. Without the extension the recomputed audit_complete would go
// red after a fix-up repost.
func TestCompute_Rule5_FixupPushedHead_NotForeign(t *testing.T) {
	runID, runs, arts, ar, _ := foreignCommitSetup(t)
	const fixupHead = "feedface2222feedface2222feedface22222222"
	// Only the fix-up push records the new head; the PR-open artifact still
	// carries the stale head from foreignCommitSetup.
	implID := runs.stages[1].ID
	ar.appendChained(t, runID, &implID, "fixup_pushed",
		json.RawMessage(`{"head_sha":"`+fixupHead+`"}`))
	d := auditcomplete.Deps{
		Runs: runs, Artifacts: arts, Audit: ar,
		PRHead: stubPRHead(t, fixupHead, nil),
	}
	state, missing, err := auditcomplete.Compute(context.Background(), runID, d)
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	if state != stagecheck.StatePass {
		t.Fatalf("state = %s want pass (fixup head must not be foreign); missing=%+v", state, missing)
	}
	if containsKind(missing, auditcomplete.MissingForeignCommit) {
		t.Errorf("fixup_pushed head should be a known SHA, not foreign_commit; got %+v", missing)
	}
	// A later winner must not erase earlier provenance from rule 5.
	ar.appendChained(t, runID, &implID, "fixup_pushed", json.RawMessage(`{"head_sha":"later"}`))
	if state, missing, err := auditcomplete.Compute(context.Background(), runID, d); err != nil || state != stagecheck.StatePass {
		t.Errorf("earlier fix-up lost after newer report: %s, missing=%+v, err=%v", state, missing, err)
	}
}

// --- #3415: rule 5 honors operator_commit_vouched ---

// vouchPayload renders the payload server.handleVouchCommit writes, using the
// STORED-ROW literals rather than the exported constants so the seam pin
// below (TestVouchSeamConstants_MatchStoredRowLiterals) is not circular.
func vouchPayload(sha string) json.RawMessage {
	return json.RawMessage(`{"run_id":"r","vouched_sha":"` + sha + `","reason":"remediation"}`)
}

// foreignCommitDetail returns the foreign_commit item's detail, or "".
func foreignCommitDetail(missing []auditcomplete.MissingItem) string {
	for _, m := range missing {
		if m.Kind == auditcomplete.MissingForeignCommit {
			return m.Detail
		}
	}
	return ""
}

// TestCompute_Rule5_VouchedHead_NotForeign is the unit-level #3415 pin: the
// live PR HEAD is an operator remediation commit recorded ONLY in an
// operator_commit_vouched entry (the PR-open artifact still carries the
// agent's head). Rule 5 must read the vouch as Fishhawk-recorded lineage and
// pass. Counterfactual: deleting the own-chain addVouchedSHAs call in
// gatherForeignCommitInputs turns this RED with foreign_commit.
func TestCompute_Rule5_VouchedHead_NotForeign(t *testing.T) {
	runID, runs, arts, ar, _ := foreignCommitSetup(t)
	const vouched = "0a9e170000000000000000000000000000000000"
	ar.appendChained(t, runID, nil, "operator_commit_vouched", vouchPayload(vouched))
	d := auditcomplete.Deps{
		Runs: runs, Artifacts: arts, Audit: ar,
		PRHead: stubPRHead(t, vouched, nil),
	}
	state, missing, err := auditcomplete.Compute(context.Background(), runID, d)
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	if state != stagecheck.StatePass {
		t.Fatalf("state = %s want pass (vouched head must not be foreign); missing=%+v", state, missing)
	}
	if containsKind(missing, auditcomplete.MissingForeignCommit) {
		t.Errorf("vouched sha should be a known SHA, not foreign_commit; got %+v", missing)
	}
}

// TestCompute_Rule5_ChildVouchedHead_NotForeign pins the decomposition half
// of the parity with buildReportedHeadLedger: a vouch recorded on a
// decomposition CHILD's chain (an operator vouching against the child rather
// than the parent) unions into the parent's rule-5 known set. Counterfactual:
// deleting only the child-walk union turns this RED.
func TestCompute_Rule5_ChildVouchedHead_NotForeign(t *testing.T) {
	runID, runs, arts, ar, _ := foreignCommitSetup(t)
	const vouched = "0a9e170000000000000000000000000000000000"
	childID := uuid.New()
	parent := runID
	runs.childPages = map[uuid.UUID][]*run.Run{
		runID: {{ID: childID, DecomposedFrom: &parent}},
	}
	ar.appendChained(t, childID, nil, "operator_commit_vouched", vouchPayload(vouched))
	d := auditcomplete.Deps{
		Runs: runs, Artifacts: arts, Audit: ar,
		PRHead: stubPRHead(t, vouched, nil),
	}
	state, missing, err := auditcomplete.Compute(context.Background(), runID, d)
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	if state != stagecheck.StatePass {
		t.Fatalf("state = %s want pass (child-vouched head must not be foreign); missing=%+v", state, missing)
	}
	if containsKind(missing, auditcomplete.MissingForeignCommit) {
		t.Errorf("child-chain vouched sha should be a known SHA, not foreign_commit; got %+v", missing)
	}
}

// TestCompute_Rule5_VouchOtherSha_StillForeign is the fail-closed control: a
// vouch names ONE sha. When the live head is a DIFFERENT un-vouched commit,
// rule 5 still fires foreign_commit, and the detail lists the vouched sha
// among the known set (proving the vouch was read and simply did not match).
func TestCompute_Rule5_VouchOtherSha_StillForeign(t *testing.T) {
	runID, runs, arts, ar, _ := foreignCommitSetup(t)
	const vouched = "0a9e170000000000000000000000000000000000"
	const liveForeign = "deadbeef1111deadbeef1111deadbeef11111111"
	ar.appendChained(t, runID, nil, "operator_commit_vouched", vouchPayload(vouched))
	d := auditcomplete.Deps{
		Runs: runs, Artifacts: arts, Audit: ar,
		PRHead: stubPRHead(t, liveForeign, nil),
	}
	state, missing, err := auditcomplete.Compute(context.Background(), runID, d)
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	if state != stagecheck.StateFail {
		t.Fatalf("state = %s want fail (un-vouched live head is still foreign); missing=%+v", state, missing)
	}
	detail := foreignCommitDetail(missing)
	if detail == "" {
		t.Fatalf("expected foreign_commit; got %+v", missing)
	}
	if !strings.Contains(detail, liveForeign[:7]) {
		t.Errorf("detail should name the live head %s: %s", liveForeign[:7], detail)
	}
	if !strings.Contains(detail, vouched[:7]) {
		t.Errorf("detail should list the vouched sha %s as known: %s", vouched[:7], detail)
	}
}

// TestCompute_Rule5_LegacyAbbreviatedVouch_NotPrefixMatched_Named pins the two
// halves of the #4435 read side. A legacy operator_commit_vouched row whose
// vouched_sha is an 8-character PREFIX of the live head (recorded before the
// vouch endpoint refused abbreviations) is never matched by prefix, so the head
// stays foreign_commit; and the detail names the FULL live sha plus the
// abbreviated entry, with the re-vouch instruction. The row is seeded directly
// in the fake audit repo by construction, never through the (now refusing)
// vouch handler. Counterfactual: disabling the abbreviatedPrefixesOf
// annotation branch in rule5 turns the substring assertion RED.
func TestCompute_Rule5_LegacyAbbreviatedVouch_NotPrefixMatched_Named(t *testing.T) {
	runID, runs, arts, ar, _ := foreignCommitSetup(t)
	const live = "0a9e170000000000000000000000000000000000"
	short := live[:8]
	ar.appendChained(t, runID, nil, "operator_commit_vouched", vouchPayload(short))
	d := auditcomplete.Deps{
		Runs: runs, Artifacts: arts, Audit: ar,
		PRHead: stubPRHead(t, live, nil),
	}
	state, missing, err := auditcomplete.Compute(context.Background(), runID, d)
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	if state != stagecheck.StateFail {
		t.Fatalf("state = %s want fail (an abbreviated vouch is never prefix-matched); missing=%+v", state, missing)
	}
	detail := foreignCommitDetail(missing)
	if detail == "" {
		t.Fatalf("expected foreign_commit; got %+v", missing)
	}
	if !strings.Contains(detail, "PR HEAD "+live+" ") {
		t.Errorf("detail should render the live head in FULL: %s", detail)
	}
	if want := "known entry " + short + " is an ABBREVIATED sha"; !strings.Contains(detail, want) {
		t.Errorf("detail should name the abbreviated entry (%q): %s", want, detail)
	}
	if !strings.Contains(detail, "fishhawk_vouch_commit") {
		t.Errorf("detail should carry the full-sha re-vouch instruction: %s", detail)
	}
}

// TestCompute_Rule5_ForeignCommit_DetailRendersFullShas pins the rendering of
// the foreign_commit detail: every known sha appears in FULL (no 7-character
// truncation) in sorted order, and a known entry that is NOT a shorter prefix of
// the live head (a short non-prefix one, a longer 64-hex one) draws no
// abbreviated-prefix annotation.
func TestCompute_Rule5_ForeignCommit_DetailRendersFullShas(t *testing.T) {
	runID, runs, arts, ar, recordedSHA := foreignCommitSetup(t)
	const (
		live       = "deadbeef1111deadbeef1111deadbeef11111111"
		vouched    = "0a9e170000000000000000000000000000000000"
		shortOther = "ffffff"
	)
	// A 64-hex entry is LONGER than the 40-hex head: it can never be an
	// abbreviation of it, and must not draw an annotation (or a slice panic).
	longOther := strings.Repeat("ee", 32)
	ar.appendChained(t, runID, nil, "operator_commit_vouched", vouchPayload(vouched))
	ar.appendChained(t, runID, nil, "operator_commit_vouched", vouchPayload(longOther))
	ar.appendChained(t, runID, nil, "operator_commit_vouched", vouchPayload(shortOther))
	d := auditcomplete.Deps{
		Runs: runs, Artifacts: arts, Audit: ar,
		PRHead: stubPRHead(t, live, nil),
	}
	state, missing, err := auditcomplete.Compute(context.Background(), runID, d)
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	if state != stagecheck.StateFail {
		t.Fatalf("state = %s want fail; missing=%+v", state, missing)
	}
	detail := foreignCommitDetail(missing)
	if detail == "" {
		t.Fatalf("expected foreign_commit; got %+v", missing)
	}
	if !strings.Contains(detail, "PR HEAD "+live+" ") {
		t.Errorf("detail should render the live head in FULL: %s", detail)
	}
	// Sorted: the "0a…" vouch, the "abc…" artifact head, the "ee…" 64-hex, then "ffffff".
	ordered := []string{vouched, recordedSHA, longOther, shortOther}
	last := -1
	for _, sha := range ordered {
		i := strings.Index(detail, sha)
		if i < 0 {
			t.Fatalf("detail should list known sha %q in full: %s", sha, detail)
		}
		if i <= last {
			t.Errorf("known shas are not in sorted order (%q out of place): %s", sha, detail)
		}
		last = i
	}
	if strings.Contains(detail, "ABBREVIATED") {
		t.Errorf("a short known entry that is not a prefix of the head must draw no annotation: %s", detail)
	}
}

// TestCompute_Rule5_VouchReadError_Pending: a transient read failure on the
// operator_commit_vouched category aborts the gather as head_fetch_failed
// (pending), never a silent under-population that false-flags a vouched head
// as foreign. Counterfactual: replacing the abort with `continue` makes this
// RED — the state becomes fail with foreign_commit.
func TestCompute_Rule5_VouchReadError_Pending(t *testing.T) {
	runID, runs, arts, ar, _ := foreignCommitSetup(t)
	const vouched = "0a9e170000000000000000000000000000000000"
	ar.appendChained(t, runID, nil, "operator_commit_vouched", vouchPayload(vouched))
	ar.catErr = map[string]error{"operator_commit_vouched": errors.New("db down")}
	d := auditcomplete.Deps{
		Runs: runs, Artifacts: arts, Audit: ar,
		PRHead: stubPRHead(t, vouched, nil),
	}
	state, missing, err := auditcomplete.Compute(context.Background(), runID, d)
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	if state != stagecheck.StatePending {
		t.Fatalf("state = %s want pending (vouch read error is transient); missing=%+v", state, missing)
	}
	if !containsKind(missing, auditcomplete.MissingHeadFetchFail) {
		t.Errorf("expected head_fetch_failed; got %+v", missing)
	}
	if containsKind(missing, auditcomplete.MissingForeignCommit) {
		t.Errorf("a vouch read error must never surface as foreign_commit; got %+v", missing)
	}
}

// TestCompute_Rule5_ChildListError_Pending: a transient ListRuns failure on
// the decomposition-child enumeration aborts the gather the same way.
func TestCompute_Rule5_ChildListError_Pending(t *testing.T) {
	runID, runs, arts, ar, recordedSHA := foreignCommitSetup(t)
	runs.listRunsErr = errors.New("db down")
	d := auditcomplete.Deps{
		Runs: runs, Artifacts: arts, Audit: ar,
		PRHead: stubPRHead(t, recordedSHA, nil),
	}
	state, missing, err := auditcomplete.Compute(context.Background(), runID, d)
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	if state != stagecheck.StatePending {
		t.Fatalf("state = %s want pending (child list error is transient); missing=%+v", state, missing)
	}
	if !containsKind(missing, auditcomplete.MissingHeadFetchFail) {
		t.Errorf("expected head_fetch_failed; got %+v", missing)
	}
}

// TestCompute_Rule5_ChildVouchReadError_Pending: the own-run vouch read
// SUCCEEDS and a decomposition CHILD's vouch read then fails. The child-read
// error must propagate out of the child walk exactly as an own-run read error
// does — head_fetch_failed, pending — never a silent under-population that
// evaluates the head against the partial known set. catCalls proves the
// ordering: the parent's own operator_commit_vouched read lands (and is not
// the injected failure) before the child's read aborts the gather.
// Counterfactual: replacing the child-walk `return err` with `continue` makes
// this RED — the vouched head still passes, so state becomes pass and the
// head_fetch_failed assertion fails.
func TestCompute_Rule5_ChildVouchReadError_Pending(t *testing.T) {
	runID, runs, arts, ar, _ := foreignCommitSetup(t)
	const vouched = "0a9e170000000000000000000000000000000000"
	childID := uuid.New()
	parent := runID
	runs.childPages = map[uuid.UUID][]*run.Run{
		runID: {{ID: childID, DecomposedFrom: &parent}},
	}
	ar.appendChained(t, runID, nil, "operator_commit_vouched", vouchPayload(vouched))
	ar.catErrByRun = map[uuid.UUID]map[string]error{
		childID: {"operator_commit_vouched": errors.New("db down")},
	}
	d := auditcomplete.Deps{
		Runs: runs, Artifacts: arts, Audit: ar,
		PRHead: stubPRHead(t, vouched, nil),
	}
	state, missing, err := auditcomplete.Compute(context.Background(), runID, d)
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	if state != stagecheck.StatePending {
		t.Fatalf("state = %s want pending (child vouch read error is transient); missing=%+v", state, missing)
	}
	if !containsKind(missing, auditcomplete.MissingHeadFetchFail) {
		t.Errorf("expected head_fetch_failed; got %+v", missing)
	}
	if containsKind(missing, auditcomplete.MissingForeignCommit) {
		t.Errorf("a child vouch read error must never surface as foreign_commit; got %+v", missing)
	}
	// Ordering proof: the own-run read happened, succeeded (it is not in
	// catErrByRun), and preceded the child read that failed.
	ownRead := runID.String() + "/operator_commit_vouched"
	childRead := childID.String() + "/operator_commit_vouched"
	ownIdx, childIdx := -1, -1
	for i, c := range ar.catCalls {
		switch c {
		case ownRead:
			if ownIdx < 0 {
				ownIdx = i
			}
		case childRead:
			if childIdx < 0 {
				childIdx = i
			}
		}
	}
	if ownIdx < 0 || childIdx < 0 || ownIdx > childIdx {
		t.Errorf("expected a successful own-run vouch read BEFORE the failing child read; calls=%v", ar.catCalls)
	}
}

// TestCompute_Rule5_ChildOverflow_ReadsPartialSetAsIs pins rule 5's consumer
// of listDecompositionChildren's OVERFLOW arm (a child enumeration that hits
// childPageCeiling without a short page). Rule 5 discards `exhausted` and
// reads the partial child set as-is — unlike rule 2b, which treats overflow
// as a hard stop — because a vouch on an UNread child can only leave that
// sha UNknown, the fail-closed direction. Two assertions make that concrete:
// (a) an un-vouched live head still yields foreign_commit (state fail, NOT
// pending/head_fetch_failed — overflow is not an abort); (b) a head vouched
// on the run's OWN chain still passes under the same overflow, proving the
// partial read neither aborts nor drops the reads that did land.
// Counterfactual: making rule 5 abort on !exhausted turns (a) and (b) RED
// with pending/head_fetch_failed.
func TestCompute_Rule5_ChildOverflow_ReadsPartialSetAsIs(t *testing.T) {
	const vouched = "0a9e170000000000000000000000000000000000"
	const liveForeign = "deadbeef1111deadbeef1111deadbeef11111111"

	// (a) un-vouched live head under overflow → foreign_commit, not an abort.
	runID, runs, arts, ar, _ := foreignCommitSetup(t)
	runs.alwaysFullPage = true
	ar.appendChained(t, runID, nil, "operator_commit_vouched", vouchPayload(vouched))
	d := auditcomplete.Deps{
		Runs: runs, Artifacts: arts, Audit: ar,
		PRHead: stubPRHead(t, liveForeign, nil),
	}
	state, missing, err := auditcomplete.Compute(context.Background(), runID, d)
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	if state != stagecheck.StateFail {
		t.Fatalf("state = %s want fail (overflowed child read must not abort; un-vouched head is still foreign); missing=%+v", state, missing)
	}
	if !containsKind(missing, auditcomplete.MissingForeignCommit) {
		t.Errorf("expected foreign_commit under overflow; got %+v", missing)
	}
	if containsKind(missing, auditcomplete.MissingHeadFetchFail) {
		t.Errorf("overflow is a partial read, not a transient failure; must not surface head_fetch_failed: %+v", missing)
	}

	// (b) own-chain vouched head under the same overflow → pass.
	d.PRHead = stubPRHead(t, vouched, nil)
	state, missing, err = auditcomplete.Compute(context.Background(), runID, d)
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	if state != stagecheck.StatePass {
		t.Fatalf("state = %s want pass (own-chain vouch survives an overflowed child read); missing=%+v", state, missing)
	}
}

// TestCompute_Rule5_MalformedVouchPayload_Skipped: a vouch row whose
// vouched_sha does not decode as a string, or that lacks the field, contributes
// nothing and does not abort — the live head (the artifact-recorded sha here)
// still evaluates normally, and a foreign head is still foreign. (The rows are
// well-formed JSON because the chain hash canonicalizes the payload; a
// non-JSON payload cannot be appended to a chain at all.)
func TestCompute_Rule5_MalformedVouchPayload_Skipped(t *testing.T) {
	runID, runs, arts, ar, recordedSHA := foreignCommitSetup(t)
	ar.appendChained(t, runID, nil, "operator_commit_vouched", json.RawMessage(`{"vouched_sha":42}`))
	ar.appendChained(t, runID, nil, "operator_commit_vouched", json.RawMessage(`{"reason":"no sha field"}`))
	d := auditcomplete.Deps{
		Runs: runs, Artifacts: arts, Audit: ar,
		PRHead: stubPRHead(t, recordedSHA, nil),
	}
	state, missing, err := auditcomplete.Compute(context.Background(), runID, d)
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	if state != stagecheck.StatePass {
		t.Fatalf("state = %s want pass (malformed vouch rows are skipped); missing=%+v", state, missing)
	}

	const liveForeign = "deadbeef1111deadbeef1111deadbeef11111111"
	d.PRHead = stubPRHead(t, liveForeign, nil)
	state, missing, err = auditcomplete.Compute(context.Background(), runID, d)
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	if state != stagecheck.StateFail || !containsKind(missing, auditcomplete.MissingForeignCommit) {
		t.Errorf("malformed vouch rows must not whitelist anything; state=%s missing=%+v", state, missing)
	}
}

// TestVouchSeamConstants_MatchStoredRowLiterals pins the exported seam
// constants the server aliases (CategoryOperatorCommitVouched /
// VouchedSHAField) to the literals the stored operator_commit_vouched rows
// carry, so neither side can drift from the other on a rename.
func TestVouchSeamConstants_MatchStoredRowLiterals(t *testing.T) {
	if auditcomplete.CategoryOperatorCommitVouched != "operator_commit_vouched" {
		t.Errorf("CategoryOperatorCommitVouched = %q, want the stored-row literal", auditcomplete.CategoryOperatorCommitVouched)
	}
	if auditcomplete.VouchedSHAField != "vouched_sha" {
		t.Errorf("VouchedSHAField = %q, want the stored-row literal", auditcomplete.VouchedSHAField)
	}
	var row map[string]string
	if err := json.Unmarshal(vouchPayload("x"), &row); err != nil {
		t.Fatal(err)
	}
	if row[auditcomplete.VouchedSHAField] != "x" {
		t.Errorf("stored payload does not carry %q: %v", auditcomplete.VouchedSHAField, row)
	}
}

// --- #3429: rule 5 honors the fan-in integration merge categories ---

// seedIntegrationChild adds one decomposition child so len(children) > 0 gates
// the parent-chain integration read on. The child carries no stages/entries —
// gather never walks into a child for stages; the child only makes the parent a
// decomposed run.
func seedIntegrationChild(runs *fakeRuns, parent uuid.UUID) {
	p := parent
	runs.childPages = map[uuid.UUID][]*run.Run{
		parent: {{ID: uuid.New(), DecomposedFrom: &p}},
	}
}

// integrationRecordedPayload renders what the orchestrator's
// emitIntegrationCommitRecorded writes, using the STORED-ROW literals rather
// than the exported constants so the seam pin below is not circular.
func integrationRecordedPayload(sha string) json.RawMessage {
	return json.RawMessage(`{"merge_sha":"` + sha + `","slice_index":0,"child_run_id":"c","consolidated_branch":"b"}`)
}

// slicesIntegratedPayload renders what emitSlicesIntegrated writes.
func slicesIntegratedPayload(shas ...string) json.RawMessage {
	quoted := make([]string, 0, len(shas))
	for _, s := range shas {
		quoted = append(quoted, `"`+s+`"`)
	}
	return json.RawMessage(`{"integration_commit_shas":[` + strings.Join(quoted, ",") + `],"child_run_ids":["c"],"consolidated_branch":"b","slice_count":1}`)
}

// TestCompute_Rule5_IntegrationCommitRecordedHead_NotForeign: a live PR HEAD
// present ONLY in an integration_commit_recorded {merge_sha} entry on the
// PARENT chain (the post-PR-open re-integration shape #1806 records) is
// Fishhawk-recorded, not foreign_commit. Counterfactual: deleting the
// addIntegrationCommitSHAs call in gatherForeignCommitInputs turns this RED.
func TestCompute_Rule5_IntegrationCommitRecordedHead_NotForeign(t *testing.T) {
	runID, runs, arts, ar, _ := foreignCommitSetup(t)
	const mergeHead = "1111abc00000000000000000000000000000abc1"
	seedIntegrationChild(runs, runID)
	ar.appendChained(t, runID, nil, "integration_commit_recorded", integrationRecordedPayload(mergeHead))
	d := auditcomplete.Deps{
		Runs: runs, Artifacts: arts, Audit: ar,
		PRHead: stubPRHead(t, mergeHead, nil),
	}
	state, missing, err := auditcomplete.Compute(context.Background(), runID, d)
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	if state != stagecheck.StatePass {
		t.Fatalf("state = %s want pass (integration merge head must not be foreign); missing=%+v", state, missing)
	}
	if containsKind(missing, auditcomplete.MissingForeignCommit) {
		t.Errorf("integration_commit_recorded merge sha should be known, not foreign_commit; got %+v", missing)
	}
}

// TestCompute_Rule5_SlicesIntegratedHead_NotForeign: same via the terminal
// slices_integrated {integration_commit_shas:[X]} batch instead. Counterfactual:
// dropping ONLY the slices_integrated read turns this RED while
// TestCompute_Rule5_IntegrationCommitRecordedHead_NotForeign stays GREEN,
// proving each category's union is independently load-bearing.
func TestCompute_Rule5_SlicesIntegratedHead_NotForeign(t *testing.T) {
	runID, runs, arts, ar, _ := foreignCommitSetup(t)
	const mergeHead = "2222def00000000000000000000000000000def2"
	seedIntegrationChild(runs, runID)
	ar.appendChained(t, runID, nil, "slices_integrated", slicesIntegratedPayload(mergeHead))
	d := auditcomplete.Deps{
		Runs: runs, Artifacts: arts, Audit: ar,
		PRHead: stubPRHead(t, mergeHead, nil),
	}
	state, missing, err := auditcomplete.Compute(context.Background(), runID, d)
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	if state != stagecheck.StatePass {
		t.Fatalf("state = %s want pass (slices_integrated merge head must not be foreign); missing=%+v", state, missing)
	}
	if containsKind(missing, auditcomplete.MissingForeignCommit) {
		t.Errorf("slices_integrated sha should be known, not foreign_commit; got %+v", missing)
	}
}

// TestCompute_Rule5_IntegrationOtherSha_StillForeign is the fail-closed control:
// both integration entries name X, but the live head is a DIFFERENT un-recorded
// commit → foreign_commit, and the detail lists X as known (proving the
// integration reads landed and simply did not match).
func TestCompute_Rule5_IntegrationOtherSha_StillForeign(t *testing.T) {
	runID, runs, arts, ar, _ := foreignCommitSetup(t)
	const integrated = "3333aaa00000000000000000000000000000aaa3"
	const liveForeign = "deadbeef1111deadbeef1111deadbeef11111111"
	seedIntegrationChild(runs, runID)
	ar.appendChained(t, runID, nil, "integration_commit_recorded", integrationRecordedPayload(integrated))
	ar.appendChained(t, runID, nil, "slices_integrated", slicesIntegratedPayload(integrated))
	d := auditcomplete.Deps{
		Runs: runs, Artifacts: arts, Audit: ar,
		PRHead: stubPRHead(t, liveForeign, nil),
	}
	state, missing, err := auditcomplete.Compute(context.Background(), runID, d)
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	if state != stagecheck.StateFail {
		t.Fatalf("state = %s want fail (un-recorded live head is still foreign); missing=%+v", state, missing)
	}
	detail := foreignCommitDetail(missing)
	if detail == "" {
		t.Fatalf("expected foreign_commit; got %+v", missing)
	}
	if !strings.Contains(detail, liveForeign[:7]) {
		t.Errorf("detail should name the live head %s: %s", liveForeign[:7], detail)
	}
	if !strings.Contains(detail, integrated[:7]) {
		t.Errorf("detail should list the integration sha %s as known: %s", integrated[:7], detail)
	}
}

// TestCompute_Rule5_ChildChainIntegrationSha_StillForeign: an integration entry
// recorded on the CHILD's chain (never the parent's) is NOT read by the
// parent-chain-only union, at parity with the ledger — so the live head that
// matches it is still foreign. A child is present so len(children) > 0 and the
// parent-chain integration read genuinely runs (and finds nothing).
func TestCompute_Rule5_ChildChainIntegrationSha_StillForeign(t *testing.T) {
	runID, runs, arts, ar, _ := foreignCommitSetup(t)
	const childMerge = "4444bbb00000000000000000000000000000bbb4"
	childID := uuid.New()
	parent := runID
	runs.childPages = map[uuid.UUID][]*run.Run{
		runID: {{ID: childID, DecomposedFrom: &parent}},
	}
	ar.appendChained(t, childID, nil, "integration_commit_recorded", integrationRecordedPayload(childMerge))
	d := auditcomplete.Deps{
		Runs: runs, Artifacts: arts, Audit: ar,
		PRHead: stubPRHead(t, childMerge, nil),
	}
	state, missing, err := auditcomplete.Compute(context.Background(), runID, d)
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	if state != stagecheck.StateFail {
		t.Fatalf("state = %s want fail (a child-chain integration sha is foreign to the parent-only union); missing=%+v", state, missing)
	}
	if !containsKind(missing, auditcomplete.MissingForeignCommit) {
		t.Errorf("expected foreign_commit for a child-chain integration sha; got %+v", missing)
	}
}

// TestCompute_Rule5_SlicesIntegratedReadError_Pending: a transient read failure
// on the slices_integrated category aborts the gather into head_fetch_failed
// (pending), never a silent under-population. Counterfactual: replacing the
// return-err with a continue turns this RED.
func TestCompute_Rule5_SlicesIntegratedReadError_Pending(t *testing.T) {
	runID, runs, arts, ar, recordedSHA := foreignCommitSetup(t)
	seedIntegrationChild(runs, runID)
	ar.catErr = map[string]error{"slices_integrated": errors.New("db down")}
	d := auditcomplete.Deps{
		Runs: runs, Artifacts: arts, Audit: ar,
		PRHead: stubPRHead(t, recordedSHA, nil),
	}
	state, missing, err := auditcomplete.Compute(context.Background(), runID, d)
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	if state != stagecheck.StatePending {
		t.Fatalf("state = %s want pending (slices_integrated read error is transient); missing=%+v", state, missing)
	}
	if !containsKind(missing, auditcomplete.MissingHeadFetchFail) {
		t.Errorf("expected head_fetch_failed; got %+v", missing)
	}
	if containsKind(missing, auditcomplete.MissingForeignCommit) {
		t.Errorf("an integration read error must never surface as foreign_commit; got %+v", missing)
	}
}

// TestCompute_Rule5_IntegrationCommitRecordedReadError_Pending: the sibling
// fail-closed mode on the integration_commit_recorded category.
func TestCompute_Rule5_IntegrationCommitRecordedReadError_Pending(t *testing.T) {
	runID, runs, arts, ar, recordedSHA := foreignCommitSetup(t)
	seedIntegrationChild(runs, runID)
	ar.catErr = map[string]error{"integration_commit_recorded": errors.New("db down")}
	d := auditcomplete.Deps{
		Runs: runs, Artifacts: arts, Audit: ar,
		PRHead: stubPRHead(t, recordedSHA, nil),
	}
	state, missing, err := auditcomplete.Compute(context.Background(), runID, d)
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	if state != stagecheck.StatePending {
		t.Fatalf("state = %s want pending (integration_commit_recorded read error is transient); missing=%+v", state, missing)
	}
	if !containsKind(missing, auditcomplete.MissingHeadFetchFail) {
		t.Errorf("expected head_fetch_failed; got %+v", missing)
	}
	if containsKind(missing, auditcomplete.MissingForeignCommit) {
		t.Errorf("an integration read error must never surface as foreign_commit; got %+v", missing)
	}
}

// TestCompute_Rule5_NoChildren_SkipsIntegrationReads pins the cost bound: a run
// with NO decomposition children issues NEITHER integration category read, so a
// non-decomposed recompute pays zero extra reads per hop. Counterfactual:
// removing the len(children) > 0 gate makes this RED (the reads appear in
// catCalls).
func TestCompute_Rule5_NoChildren_SkipsIntegrationReads(t *testing.T) {
	runID, runs, arts, ar, recordedSHA := foreignCommitSetup(t)
	// No childPages entry — a flat run.
	d := auditcomplete.Deps{
		Runs: runs, Artifacts: arts, Audit: ar,
		PRHead: stubPRHead(t, recordedSHA, nil),
	}
	state, _, err := auditcomplete.Compute(context.Background(), runID, d)
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	if state != stagecheck.StatePass {
		t.Fatalf("state = %s want pass", state)
	}
	for _, c := range ar.catCalls {
		if c == runID.String()+"/slices_integrated" || c == runID.String()+"/integration_commit_recorded" {
			t.Errorf("a childless run must not issue integration reads; saw %q in %v", c, ar.catCalls)
		}
	}
}

// TestCompute_Rule5_MalformedIntegrationPayload_Skipped: an integration row
// whose sha field does not decode contributes nothing and does not abort — the
// artifact-recorded live head still evaluates normally, and a foreign head is
// still foreign.
func TestCompute_Rule5_MalformedIntegrationPayload_Skipped(t *testing.T) {
	runID, runs, arts, ar, recordedSHA := foreignCommitSetup(t)
	seedIntegrationChild(runs, runID)
	ar.appendChained(t, runID, nil, "integration_commit_recorded", json.RawMessage(`{"merge_sha":42}`))
	ar.appendChained(t, runID, nil, "slices_integrated", json.RawMessage(`{"integration_commit_shas":"notarray"}`))
	d := auditcomplete.Deps{
		Runs: runs, Artifacts: arts, Audit: ar,
		PRHead: stubPRHead(t, recordedSHA, nil),
	}
	state, missing, err := auditcomplete.Compute(context.Background(), runID, d)
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	if state != stagecheck.StatePass {
		t.Fatalf("state = %s want pass (malformed integration rows are skipped); missing=%+v", state, missing)
	}
	const liveForeign = "deadbeef1111deadbeef1111deadbeef11111111"
	d.PRHead = stubPRHead(t, liveForeign, nil)
	state, missing, err = auditcomplete.Compute(context.Background(), runID, d)
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	if state != stagecheck.StateFail || !containsKind(missing, auditcomplete.MissingForeignCommit) {
		t.Errorf("malformed integration rows must not whitelist anything; state=%s missing=%+v", state, missing)
	}
}

// TestIntegrationSeamConstants_MatchStoredRowLiterals pins the four exported
// integration seam constants the server aliases to the literals the stored
// slices_integrated / integration_commit_recorded rows carry, so neither reader
// can drift on a rename (#3429).
func TestIntegrationSeamConstants_MatchStoredRowLiterals(t *testing.T) {
	if auditcomplete.CategorySlicesIntegrated != "slices_integrated" {
		t.Errorf("CategorySlicesIntegrated = %q, want the stored-row literal", auditcomplete.CategorySlicesIntegrated)
	}
	if auditcomplete.IntegrationCommitSHAsField != "integration_commit_shas" {
		t.Errorf("IntegrationCommitSHAsField = %q, want the stored-row literal", auditcomplete.IntegrationCommitSHAsField)
	}
	if auditcomplete.CategoryIntegrationCommitRecorded != "integration_commit_recorded" {
		t.Errorf("CategoryIntegrationCommitRecorded = %q, want the stored-row literal", auditcomplete.CategoryIntegrationCommitRecorded)
	}
	if auditcomplete.IntegrationMergeSHAField != "merge_sha" {
		t.Errorf("IntegrationMergeSHAField = %q, want the stored-row literal", auditcomplete.IntegrationMergeSHAField)
	}
	var batch map[string]json.RawMessage
	if err := json.Unmarshal(slicesIntegratedPayload("x"), &batch); err != nil {
		t.Fatal(err)
	}
	if _, ok := batch[auditcomplete.IntegrationCommitSHAsField]; !ok {
		t.Errorf("stored slices_integrated payload does not carry %q: %v", auditcomplete.IntegrationCommitSHAsField, batch)
	}
	var rec map[string]json.RawMessage
	if err := json.Unmarshal(integrationRecordedPayload("x"), &rec); err != nil {
		t.Fatal(err)
	}
	if _, ok := rec[auditcomplete.IntegrationMergeSHAField]; !ok {
		t.Errorf("stored integration_commit_recorded payload does not carry %q: %v", auditcomplete.IntegrationMergeSHAField, rec)
	}
}

func TestLatestReportedHeadSHA(t *testing.T) {
	entry := func(cat, sha string, seq int64) *audit.Entry {
		return &audit.Entry{Category: cat, Sequence: seq,
			Payload: json.RawMessage(`{"head_sha":"` + sha + `"}`)}
	}
	cases := []struct {
		name    string
		entries []*audit.Entry
		want    string
		wantOK  bool
	}{
		{"no usable report", []*audit.Entry{nil, entry("fixup_pushed", "", 4), entry("other", "x", 5)}, "", false},
		// Synthetic signed sequence isolates an absent category's zero value.
		{"absent category cannot win", []*audit.Entry{entry("fixup_pushed", "only", -1)}, "only", true},
		{"sequence zero", []*audit.Entry{entry("pull_request_opened", "zero", 0)}, "zero", true},
		{"first usable at equal sequence", []*audit.Entry{
			entry("fixup_pushed", "", 3), entry("fixup_pushed", "first", 3), entry("fixup_pushed", "second", 3),
		}, "first", true},
		{"empty", nil, "", false},
		{"pr only", []*audit.Entry{entry("pull_request_opened", "pr", 1)}, "pr", true},
		{"fixup beats pr", []*audit.Entry{
			entry("pull_request_opened", "pr", 1),
			entry("fixup_pushed", "fix", 5),
		}, "fix", true},
		{"child beats pr", []*audit.Entry{
			entry("pull_request_opened", "pr", 1),
			entry("child_pushed", "child", 3),
		}, "child", true},
		{"child after fixup", []*audit.Entry{
			entry("pull_request_opened", "pr", 1),
			entry("child_pushed", "child", 3),
			entry("fixup_pushed", "fix", 2),
		}, "child", true},
		{"newest fixup by sequence", []*audit.Entry{
			entry("fixup_pushed", "old", 2),
			entry("fixup_pushed", "new", 9),
			entry("fixup_pushed", "mid", 5),
		}, "new", true},
		{"non-head category ignored", []*audit.Entry{
			entry("acceptance_outcome_recorded", "acc", 10),
			entry("pull_request_opened", "pr", 1),
		}, "pr", true},
		{"empty head_sha skipped", []*audit.Entry{
			entry("fixup_pushed", "", 9),
			entry("pull_request_opened", "pr", 1),
		}, "pr", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := auditcomplete.LatestReportedHeadSHA(tc.entries)
			if got != tc.want || ok != tc.wantOK {
				t.Errorf("LatestReportedHeadSHA = (%q, %v); want (%q, %v)", got, ok, tc.want, tc.wantOK)
			}
		})
	}
	for name, ignored := range map[string]*audit.Entry{
		"nil":        nil,
		"malformed":  {Category: "fixup_pushed", Sequence: 9, Payload: json.RawMessage(`{"head_sha":"bad"}!`)},
		"missing":    {Category: "fixup_pushed", Sequence: 9, Payload: json.RawMessage(`{}`)},
		"null":       {Category: "fixup_pushed", Sequence: 9, Payload: json.RawMessage(`{"head_sha":null}`)},
		"empty SHA":  entry("fixup_pushed", "", 9),
		"outcome":    entry("acceptance_outcome_recorded", "bad", 9),
		"not pushed": entry("acceptance_scenarios_not_pushed", "bad", 9),
		"conflict":   entry("conflict_resolution_pushed", "bad", 9),
	} {
		t.Run(name, func(t *testing.T) {
			got, ok := auditcomplete.LatestReportedHeadSHA([]*audit.Entry{entry("fixup_pushed", "F", 2), ignored})
			if !ok || got != "F" {
				t.Errorf("got (%q, %v), want earlier F", got, ok)
			}
		})
	}
}

// --- Rule 6 (review-pending presence gate, #947) ---

func TestReviewPresent(t *testing.T) {
	base := time.Date(2026, 6, 9, 12, 0, 0, 0, time.UTC)
	started := func(ts ...time.Time) []*audit.Entry {
		out := make([]*audit.Entry, 0, len(ts))
		for _, t := range ts {
			out = append(out, &audit.Entry{Timestamp: t})
		}
		return out
	}
	cases := []struct {
		name         string
		in           auditcomplete.ReviewPresenceInputs
		wantPresent  bool
		wantBackstop bool
	}{
		{
			name:        "no agent reviewer configured",
			in:          auditcomplete.ReviewPresenceInputs{ReviewersAgent: 0, Started: started(base), TerminalCount: 0, Backstop: time.Hour, Now: base},
			wantPresent: true,
		},
		{
			name:        "configured but never dispatched",
			in:          auditcomplete.ReviewPresenceInputs{ReviewersAgent: 1, Started: nil, TerminalCount: 0, Backstop: time.Hour, Now: base},
			wantPresent: true,
		},
		{
			name:        "terminal count meets configured agents",
			in:          auditcomplete.ReviewPresenceInputs{ReviewersAgent: 2, Started: started(base), TerminalCount: 2, Backstop: time.Hour, Now: base.Add(time.Minute)},
			wantPresent: true,
		},
		{
			name:        "dispatched, no terminal, within backstop -> in-flight",
			in:          auditcomplete.ReviewPresenceInputs{ReviewersAgent: 1, Started: started(base), TerminalCount: 0, Backstop: time.Hour, Now: base.Add(30 * time.Minute)},
			wantPresent: false,
		},
		{
			name:         "dispatched, no terminal, past backstop -> present + degrade",
			in:           auditcomplete.ReviewPresenceInputs{ReviewersAgent: 1, Started: started(base), TerminalCount: 0, Backstop: time.Hour, Now: base.Add(2 * time.Hour)},
			wantPresent:  true,
			wantBackstop: true,
		},
		{
			name:         "backstop anchors on EARLIEST dispatch",
			in:           auditcomplete.ReviewPresenceInputs{ReviewersAgent: 2, Started: started(base.Add(90*time.Minute), base), TerminalCount: 1, Backstop: time.Hour, Now: base.Add(80 * time.Minute)},
			wantPresent:  true,
			wantBackstop: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			present, backstop := auditcomplete.ReviewPresent(tc.in)
			if present != tc.wantPresent {
				t.Errorf("present = %v want %v", present, tc.wantPresent)
			}
			if backstop != tc.wantBackstop {
				t.Errorf("backstopElapsed = %v want %v", backstop, tc.wantBackstop)
			}
		})
	}
}

// reviewPendingSetup extends happyPath with a run row carrying a configured
// implement-stage reviewers.agent count, and returns the implement stage's
// dispatch timestamp anchor used to drive the backstop branch deterministically.
func reviewPendingSetup(t *testing.T, agent int) (uuid.UUID, *fakeRuns, *fakeArtifacts, *fakeAudit) {
	t.Helper()
	runID, runs, arts, ar := happyPath(t)
	// happyPath leaves runs.runs nil; seed a row so GetRun returns a real
	// run for the ImplementReviewers closure (its content is irrelevant —
	// the test closure ignores it and returns a fixed config).
	runs.runs = map[uuid.UUID]*run.Run{runID: {ID: runID}}
	return runID, runs, arts, ar
}

// reviewDeps wires the rule-6 closures onto a base Deps. now==zero leaves
// Deps.Now nil (defaults to time.Now); a non-zero now injects a fixed clock.
func reviewDeps(r *fakeRuns, a *fakeArtifacts, au *fakeAudit, agent int, backstop time.Duration, now time.Time) auditcomplete.Deps {
	d := deps(r, a, au)
	d.ImplementReviewers = func(*run.Run) *spec.ReviewersConfig { return &spec.ReviewersConfig{Agent: agent} }
	d.ReviewBackstop = func(int) time.Duration { return backstop }
	if !now.IsZero() {
		fixed := now
		d.Now = func() time.Time { return fixed }
	}
	return d
}

// dispatchTime mirrors the fakeAudit timestamp formula so tests can anchor an
// injected clock relative to the implement_review_started entry.
func dispatchTime(seq int) time.Time {
	return time.Date(2026, 5, 7, 12, 0, seq, 0, time.UTC)
}

func TestCompute_Rule6_PendingWhenReviewDispatchedNotLanded(t *testing.T) {
	runID, runs, arts, ar := reviewPendingSetup(t, 1)
	implID := runs.stages[1].ID
	ar.appendChained(t, runID, &implID, "implement_review_started", nil) // seq 5
	// Within backstop: clock just after dispatch.
	d := reviewDeps(runs, arts, ar, 1, time.Hour, dispatchTime(5).Add(time.Minute))
	state, missing, err := auditcomplete.Compute(context.Background(), runID, d)
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	if state != stagecheck.StatePending {
		t.Fatalf("state = %s want pending (review_pending is the only miss); missing=%+v", state, missing)
	}
	if !containsKind(missing, auditcomplete.MissingReviewPending) {
		t.Fatalf("missing did not include review_pending: %+v", missing)
	}
}

func TestCompute_Rule6_ClearsWhenTerminalReached(t *testing.T) {
	runID, runs, arts, ar := reviewPendingSetup(t, 1)
	implID := runs.stages[1].ID
	ar.appendChained(t, runID, &implID, "implement_review_started", nil)
	ar.appendChained(t, runID, &implID, "implement_reviewed", nil)
	d := reviewDeps(runs, arts, ar, 1, time.Hour, dispatchTime(5).Add(time.Minute))
	state, missing, err := auditcomplete.Compute(context.Background(), runID, d)
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	if state != stagecheck.StatePass {
		t.Fatalf("state = %s want pass once review lands; missing=%+v", state, missing)
	}
}

func TestCompute_Rule6_ApproveWithConcernsClears(t *testing.T) {
	// ADR-027 posture: a non-blocking terminal verdict (approve_with_concerns)
	// still counts as PRESENT — the presence gate is not the advisory gate.
	runID, runs, arts, ar := reviewPendingSetup(t, 1)
	implID := runs.stages[1].ID
	ar.appendChained(t, runID, &implID, "implement_review_started", nil)
	payload, _ := json.Marshal(map[string]any{"verdict": "approve_with_concerns", "concerns": []any{map[string]any{"category": "scope"}}})
	ar.appendChained(t, runID, &implID, "implement_reviewed", payload)
	d := reviewDeps(runs, arts, ar, 1, time.Hour, dispatchTime(5).Add(time.Minute))
	state, missing, err := auditcomplete.Compute(context.Background(), runID, d)
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	if state != stagecheck.StatePass {
		t.Fatalf("state = %s want pass (approve_with_concerns is terminal -> present); missing=%+v", state, missing)
	}
}

func TestCompute_Rule6_BackstopDemotesStuckReview(t *testing.T) {
	// A reviewer that died emitting no terminal entry must not wedge the gate
	// forever: past the backstop the review is treated as present.
	runID, runs, arts, ar := reviewPendingSetup(t, 1)
	implID := runs.stages[1].ID
	ar.appendChained(t, runID, &implID, "implement_review_started", nil)
	d := reviewDeps(runs, arts, ar, 1, time.Hour, dispatchTime(5).Add(2*time.Hour))
	state, missing, err := auditcomplete.Compute(context.Background(), runID, d)
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	if state != stagecheck.StatePass {
		t.Fatalf("state = %s want pass (backstop elapsed -> present); missing=%+v", state, missing)
	}
}

func TestCompute_Rule6_NeverDispatchedSkips(t *testing.T) {
	// reviewers.agent>0 configured but no implement_review_started -> nothing
	// to wait on; the rule is inert and the rest of the audit passes.
	runID, runs, arts, ar := reviewPendingSetup(t, 1)
	d := reviewDeps(runs, arts, ar, 1, time.Hour, time.Time{})
	state, missing, err := auditcomplete.Compute(context.Background(), runID, d)
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	if state != stagecheck.StatePass {
		t.Fatalf("state = %s want pass (never dispatched); missing=%+v", state, missing)
	}
}

func TestCompute_Rule6_NilClosuresSkip(t *testing.T) {
	// Dev / test posture: ImplementReviewers / ReviewBackstop unwired -> the
	// rule is skipped even with a dispatched-but-unlanded review present.
	runID, runs, arts, ar := reviewPendingSetup(t, 1)
	implID := runs.stages[1].ID
	ar.appendChained(t, runID, &implID, "implement_review_started", nil)
	state, missing, err := auditcomplete.Compute(context.Background(), runID, deps(runs, arts, ar))
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	if state != stagecheck.StatePass {
		t.Fatalf("state = %s want pass (nil closures skip rule 6); missing=%+v", state, missing)
	}
}

// --- Rule 7 (security-findings gate, #1096) ---
//
// One behavioral test per enumerated failure mode:
//   (a) high finding above the floor              -> StateFail + MissingSecurityFindings
//   (b) finding floored under an OLDER fixup       -> gate clears (stale)
//   (b2) clean re-scan above the fixup             -> gate clears (re-scan-clears)
//   (b3) DIRTY re-scan above the fixup             -> StateFail (floor doesn't suppress forever)
//   (c1) securityscan read error                   -> pending-flavored, fail OPEN
//   (c2) fixup-marker read error                   -> pending-flavored, fail OPEN
//   (c3) payload decode error                      -> pending-flavored, fail OPEN
//   (d) no securityscan entry at all               -> gate does not block

const secScanCat = securityscan.AuditCategorySecurityFindings

// highFinding is a representative high-severity finding on the implement diff.
func highFinding() securityscan.Finding {
	return securityscan.Finding{
		Number:    7,
		RuleID:    "go/sql-injection",
		Severity:  securityscan.SeverityHigh,
		State:     "open",
		Path:      "backend/internal/server/handler.go",
		StartLine: 42,
	}
}

// secFindingsPayload marshals the cross-slice securityscan audit payload —
// `{"findings": [...]}`. Zero findings is a clean scan.
func secFindingsPayload(t *testing.T, findings ...securityscan.Finding) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(map[string]any{"findings": findings})
	if err != nil {
		t.Fatalf("marshal securityscan payload: %v", err)
	}
	return b
}

func TestRule7_GateKindBoundToContract(t *testing.T) {
	// Invariant (1): the gate MissingKind is the securityscan contract token,
	// imported unchanged — not a redeclared literal that could drift.
	if got, want := string(auditcomplete.MissingSecurityFindings), securityscan.GateMissingKind; got != want {
		t.Errorf("MissingSecurityFindings = %q, want securityscan.GateMissingKind %q", got, want)
	}
	if got, want := string(auditcomplete.MissingSecurityFindings), "security_findings_unresolved"; got != want {
		t.Errorf("MissingSecurityFindings = %q, want %q", got, want)
	}
}

func TestCompute_Rule7_HighFindingFailsGate(t *testing.T) {
	// (a) A high-severity finding on the diff with no intervening fixup holds
	// the merge: StateFail with the distinct security_findings_unresolved kind.
	runID, runs, arts, ar := happyPath(t)
	ar.appendChained(t, runID, nil, secScanCat, secFindingsPayload(t, highFinding()))

	state, missing, err := auditcomplete.Compute(context.Background(), runID, deps(runs, arts, ar))
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	if state != stagecheck.StateFail {
		t.Fatalf("state = %s want fail; missing=%+v", state, missing)
	}
	if !containsKind(missing, auditcomplete.MissingSecurityFindings) {
		t.Fatalf("missing did not include security_findings_unresolved: %+v", missing)
	}
	// The detail names the count + first finding so a reviewer can route it.
	var detail string
	for _, m := range missing {
		if m.Kind == auditcomplete.MissingSecurityFindings {
			detail = m.Detail
		}
	}
	if !strings.Contains(detail, "go/sql-injection") {
		t.Errorf("detail should name the firing rule: %s", detail)
	}
}

func TestCompute_Rule7_StaleFindingBelowFixupClears(t *testing.T) {
	// (b) A finding recorded BEFORE the latest stage_fixup_triggered is stale —
	// the fixup may have resolved it, and we wait for the re-scan rather than
	// gating on the old result. Gate clears.
	runID, runs, arts, ar := happyPath(t)
	ar.appendChained(t, runID, nil, secScanCat, secFindingsPayload(t, highFinding())) // dirty, older
	ar.appendChained(t, runID, nil, "stage_fixup_triggered", nil)                     // fixup floors it

	state, missing, err := auditcomplete.Compute(context.Background(), runID, deps(runs, arts, ar))
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	if state != stagecheck.StatePass {
		t.Fatalf("state = %s want pass (finding below fixup floor is stale); missing=%+v", state, missing)
	}
	if containsKind(missing, auditcomplete.MissingSecurityFindings) {
		t.Errorf("stale finding must not gate: %+v", missing)
	}
}

func TestCompute_Rule7_CleanRescanAfterFixupClears(t *testing.T) {
	// (b2) The condition-(4) path: a dirty scan, then a fixup, then a CLEAN
	// re-scan above the floor. The clean re-scan is current and clears the gate.
	runID, runs, arts, ar := happyPath(t)
	ar.appendChained(t, runID, nil, secScanCat, secFindingsPayload(t, highFinding())) // dirty
	ar.appendChained(t, runID, nil, "stage_fixup_triggered", nil)                     // fixup
	ar.appendChained(t, runID, nil, secScanCat, secFindingsPayload(t))                // clean re-scan

	state, missing, err := auditcomplete.Compute(context.Background(), runID, deps(runs, arts, ar))
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	if state != stagecheck.StatePass {
		t.Fatalf("state = %s want pass (clean re-scan clears); missing=%+v", state, missing)
	}
	if containsKind(missing, auditcomplete.MissingSecurityFindings) {
		t.Errorf("clean re-scan must clear the gate: %+v", missing)
	}
}

func TestCompute_Rule7_DirtyRescanAfterFixupReblocks(t *testing.T) {
	// (b3) Flooring must not permanently suppress: a fresh DIRTY scan above the
	// fixup floor re-blocks. Guards the floor logic in the other direction.
	runID, runs, arts, ar := happyPath(t)
	ar.appendChained(t, runID, nil, secScanCat, secFindingsPayload(t, highFinding())) // dirty
	ar.appendChained(t, runID, nil, "stage_fixup_triggered", nil)                     // fixup
	ar.appendChained(t, runID, nil, secScanCat, secFindingsPayload(t, highFinding())) // still dirty

	state, missing, err := auditcomplete.Compute(context.Background(), runID, deps(runs, arts, ar))
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	if state != stagecheck.StateFail {
		t.Fatalf("state = %s want fail (dirty re-scan re-blocks); missing=%+v", state, missing)
	}
	if !containsKind(missing, auditcomplete.MissingSecurityFindings) {
		t.Fatalf("dirty re-scan above floor must gate: %+v", missing)
	}
}

func TestCompute_Rule7_ScanReadError_FailsOpenPending(t *testing.T) {
	// (c1) A read failure on the securityscan category must fail OPEN: a
	// pending-flavored item, NOT StateFail, NOT a hard Compute error, NOT a
	// silently-open pass. Mirrors Rule 5 (head_fetch_failed).
	runID, runs, arts, ar := happyPath(t)
	ar.catErr = map[string]error{secScanCat: errors.New("db down")}

	state, missing, err := auditcomplete.Compute(context.Background(), runID, deps(runs, arts, ar))
	if err != nil {
		t.Fatalf("Compute must not hard-error on a securityscan read failure: %v", err)
	}
	if state == stagecheck.StateFail {
		t.Fatalf("read failure must not flip to fail (fail-open); missing=%+v", missing)
	}
	if state != stagecheck.StatePending {
		t.Fatalf("state = %s want pending (fail-open, not silently-open); missing=%+v", state, missing)
	}
	if !containsKind(missing, auditcomplete.MissingSecurityScanUnverified) {
		t.Fatalf("missing did not include security_findings_unverified: %+v", missing)
	}
}

func TestCompute_Rule7_FixupReadError_FailsOpenPending(t *testing.T) {
	// (c2) A read failure on the fixup markers (reached only once a scan entry
	// exists) must also fail OPEN as a pending-flavored item.
	runID, runs, arts, ar := happyPath(t)
	ar.appendChained(t, runID, nil, secScanCat, secFindingsPayload(t, highFinding()))
	ar.catErr = map[string]error{"stage_fixup_triggered": errors.New("db down")}

	state, missing, err := auditcomplete.Compute(context.Background(), runID, deps(runs, arts, ar))
	if err != nil {
		t.Fatalf("Compute must not hard-error on a fixup-marker read failure: %v", err)
	}
	if state != stagecheck.StatePending {
		t.Fatalf("state = %s want pending (fail-open); missing=%+v", state, missing)
	}
	if !containsKind(missing, auditcomplete.MissingSecurityScanUnverified) {
		t.Fatalf("missing did not include security_findings_unverified: %+v", missing)
	}
}

func TestCompute_Rule7_DecodeError_FailsOpenPending(t *testing.T) {
	// (c3) A securityscan payload that decodes wrong (valid JSON the audit
	// hash canonicalizes fine, but a type mismatch for the findings contract)
	// must fail OPEN — a decode error is pending-flavored, never StateFail and
	// never a silently-open pass.
	runID, runs, arts, ar := happyPath(t)
	ar.appendChained(t, runID, nil, secScanCat, json.RawMessage(`{"findings":"not-an-array"}`))

	state, missing, err := auditcomplete.Compute(context.Background(), runID, deps(runs, arts, ar))
	if err != nil {
		t.Fatalf("Compute must not hard-error on a decode failure: %v", err)
	}
	if state == stagecheck.StateFail {
		t.Fatalf("decode failure must not flip to fail (fail-open); missing=%+v", missing)
	}
	if state != stagecheck.StatePending {
		t.Fatalf("state = %s want pending (fail-open, not silently-open); missing=%+v", state, missing)
	}
	if !containsKind(missing, auditcomplete.MissingSecurityScanUnverified) {
		t.Fatalf("missing did not include security_findings_unverified: %+v", missing)
	}
}

func TestCompute_Rule7_NoScanEntry_DoesNotBlock(t *testing.T) {
	// (d) The async-window posture: CodeQL runs after the PR opens, so a run
	// with no securityscan entry yet must NOT block (absence != open gate).
	runID, runs, arts, ar := happyPath(t)

	state, missing, err := auditcomplete.Compute(context.Background(), runID, deps(runs, arts, ar))
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	if state != stagecheck.StatePass {
		t.Fatalf("state = %s want pass (no scan entry is not blocking); missing=%+v", state, missing)
	}
	if containsKind(missing, auditcomplete.MissingSecurityFindings) ||
		containsKind(missing, auditcomplete.MissingSecurityScanUnverified) {
		t.Errorf("absence of a scan must add no missing item: %+v", missing)
	}
}

func TestCompute_Rule7_MediumFindingDoesNotGate(t *testing.T) {
	// The webhook filters to high severity before recording, but assert the
	// gate is keyed on a non-empty recorded list: an entry the writer emitted
	// empty (e.g. only medium findings, all filtered out) does not block.
	runID, runs, arts, ar := happyPath(t)
	ar.appendChained(t, runID, nil, secScanCat, secFindingsPayload(t)) // no gating findings

	state, missing, err := auditcomplete.Compute(context.Background(), runID, deps(runs, arts, ar))
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	if state != stagecheck.StatePass {
		t.Fatalf("state = %s want pass (empty findings list clears); missing=%+v", state, missing)
	}
}

// stubPRHead returns a PRHeadFetcher that always returns `(headSHA,
// err)`. Captures the input args in t.Log so a failing test can show
// what was asked.
func stubPRHead(t *testing.T, headSHA string, err error) auditcomplete.PRHeadFetcher {
	t.Helper()
	return func(_ context.Context, scope forge.CredentialScope, repo githubclient.RepoRef, prNumber int) (string, error) {
		t.Logf("PRHead called: scope=%s repo=%s pr=%d", scope.Ref(), repo.String(), prNumber)
		return headSHA, err
	}
}

// --- Retry chain (#281 / E16.5) ---

// retryChainSetup seeds a parent run + a retry run that follows it,
// each with its own plan + implement + review stages, distinct
// head_shas on their pull_request artifacts, and complete
// trace_uploaded chains. Mirrors the on-the-wire shape produced by
// the dispatcher's auto-retry path (#279): retry.ParentRunID =
// parent.ID, retry.RetryAttempt = parent.RetryAttempt + 1,
// distinct head_shas because the runner commits fresh on each
// attempt.
//
// Returns both run IDs + the fakes so individual tests can mutate a
// single run's audit story to assert the parent / child boundary
// holds.
func retryChainSetup(t *testing.T) (parentID, retryID uuid.UUID, runs *fakeRuns, arts *fakeArtifacts, ar *fakeAudit) {
	t.Helper()
	parentID = uuid.New()
	retryID = uuid.New()

	parentImpl := mkStage(parentID, 2, run.StageTypeImplement, run.StageStateSucceeded)
	retryImpl := mkStage(retryID, 1, run.StageTypeImplement, run.StageStateSucceeded)
	// Variant A from the issue body: retry runs skip the plan stage —
	// only the parent has one. Adding a retry-side plan would
	// over-state the rig: real retries never get one.
	parentPlan := mkStage(parentID, 1, run.StageTypePlan, run.StageStateSucceeded)
	parentReview := mkStage(parentID, 3, run.StageTypeReview, run.StageStateAwaitingApproval)
	retryReview := mkStage(retryID, 2, run.StageTypeReview, run.StageStateAwaitingApproval)

	installID := int64(99)
	parentRow := &run.Run{
		ID: parentID, Repo: "kuhlman-labs/fishhawk", WorkflowID: "feature_change",
		InstallationID: &installID, RetryAttempt: 0, MaxRetriesSnapshot: 1,
	}
	retryRow := &run.Run{
		ID: retryID, Repo: "kuhlman-labs/fishhawk", WorkflowID: "feature_change",
		InstallationID: &installID, ParentRunID: &parentID,
		RetryAttempt: 1, MaxRetriesSnapshot: 1,
	}

	runs = &fakeRuns{
		stages: []*run.Stage{parentPlan, parentImpl, parentReview, retryImpl, retryReview},
		runs: map[uuid.UUID]*run.Run{
			parentID: parentRow,
			retryID:  retryRow,
		},
	}
	arts = &fakeArtifacts{
		byStage: map[uuid.UUID][]*artifact.Artifact{
			parentPlan.ID: {planArtifact(parentPlan.ID, "standard_v1")},
			// Distinct head_shas — the runner commits fresh on each
			// attempt and the foreign-commit rule reads these to
			// build the known-set.
			parentImpl.ID: {pullRequestArtifactWithBody(parentImpl.ID, "p1p1p1p1p1p1p1p1p1p1p1p1p1p1p1p1p1p1p1p1", 275)},
			retryImpl.ID:  {pullRequestArtifactWithBody(retryImpl.ID, "r2r2r2r2r2r2r2r2r2r2r2r2r2r2r2r2r2r2r2r2", 275)},
		},
	}

	ar = &fakeAudit{}
	// Parent's chain: dispatch + traces on plan & implement.
	ar.appendChained(t, parentID, &parentPlan.ID, "stage_dispatched", nil)
	ar.appendChained(t, parentID, &parentPlan.ID, "trace_uploaded", traceVariantPayload("raw"))
	ar.appendChained(t, parentID, &parentPlan.ID, "trace_uploaded", traceVariantPayload("redacted"))
	ar.appendChained(t, parentID, &parentImpl.ID, "trace_uploaded", traceVariantPayload("raw"))
	ar.appendChained(t, parentID, &parentImpl.ID, "trace_uploaded", traceVariantPayload("redacted"))
	// Retry's chain: traces on its own implement stage. Independent
	// chain — prev_hash threading is per-run, so the retry's first
	// entry has prev_hash=nil just like the parent's first did.
	ar.appendChainedReset(t, retryID, &retryImpl.ID, "trace_uploaded", traceVariantPayload("raw"))
	ar.appendChained(t, retryID, &retryImpl.ID, "trace_uploaded", traceVariantPayload("redacted"))
	return parentID, retryID, runs, arts, ar
}

func TestRetryChain_AuditComplete_PassesPerRun(t *testing.T) {
	// Parent and retry each carry their own complete audit story.
	// Compute is run-scoped: both IDs return pass independently,
	// proving the implementation doesn't smear state across the
	// retry boundary.
	parentID, retryID, runs, arts, ar := retryChainSetup(t)
	d := deps(runs, arts, ar)
	parentState, parentMissing, err := auditcomplete.Compute(context.Background(), parentID, d)
	if err != nil {
		t.Fatalf("Compute(parent): %v", err)
	}
	if parentState != stagecheck.StatePass {
		t.Errorf("parent state = %s, want pass; missing=%+v", parentState, parentMissing)
	}
	retryState, retryMissing, err := auditcomplete.Compute(context.Background(), retryID, d)
	if err != nil {
		t.Fatalf("Compute(retry): %v", err)
	}
	if retryState != stagecheck.StatePass {
		t.Errorf("retry state = %s, want pass; missing=%+v", retryState, retryMissing)
	}
}

func TestRetryChain_AuditComplete_RetryGapsDontInfectParent(t *testing.T) {
	// Drop the retry's redacted trace entry — the retry's audit story
	// is now broken, but the parent's is untouched. Compute(parent)
	// must still pass; Compute(retry) must fail with trace_missing.
	// This is what proves the per-run scoping actually works: a
	// regression that read all entries regardless of run_id would
	// false-positive a pass on the retry (since the parent's traces
	// are present) AND a false-fail on the parent if the gap-detection
	// ever leaked across run boundaries.
	parentID, retryID, runs, arts, ar := retryChainSetup(t)
	retryImplID := runs.stages[3].ID // see retryChainSetup ordering
	ar.dropEntry(func(e *audit.Entry) bool {
		if e.StageID == nil || *e.StageID != retryImplID {
			return false
		}
		if e.Category != "trace_uploaded" {
			return false
		}
		return string(e.Payload) == string(traceVariantPayload("redacted"))
	})

	d := deps(runs, arts, ar)
	parentState, parentMissing, err := auditcomplete.Compute(context.Background(), parentID, d)
	if err != nil {
		t.Fatalf("Compute(parent): %v", err)
	}
	if parentState != stagecheck.StatePass {
		t.Errorf("parent state = %s, want pass (gap on retry must not infect parent); missing=%+v",
			parentState, parentMissing)
	}
	retryState, retryMissing, err := auditcomplete.Compute(context.Background(), retryID, d)
	if err != nil {
		t.Fatalf("Compute(retry): %v", err)
	}
	if retryState != stagecheck.StateFail {
		t.Fatalf("retry state = %s, want fail; missing=%+v", retryState, retryMissing)
	}
	if !containsKind(retryMissing, auditcomplete.MissingTrace) {
		t.Errorf("retry missing should include trace_missing: %+v", retryMissing)
	}
}

func TestRetryChain_AuditLogChain_VerifiesAcrossRuns(t *testing.T) {
	// The per-run chain integrity rule (rule 4 of Compute) MUST hold
	// for each run in a retry chain. Both parent and retry have
	// their own chains; both must verify. A regression that broke
	// linkage between successive entries on either side would surface
	// here as a chain_invalid missing item.
	parentID, retryID, runs, arts, ar := retryChainSetup(t)
	d := deps(runs, arts, ar)

	for _, tc := range []struct {
		name  string
		runID uuid.UUID
	}{
		{"parent", parentID},
		{"retry", retryID},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state, missing, err := auditcomplete.Compute(context.Background(), tc.runID, d)
			if err != nil {
				t.Fatalf("Compute: %v", err)
			}
			if state != stagecheck.StatePass {
				t.Errorf("state = %s, want pass; missing=%+v", state, missing)
			}
			if containsKind(missing, auditcomplete.MissingChain) ||
				containsKind(missing, auditcomplete.MissingChainBroken) {
				t.Errorf("chain integrity check produced an issue: %+v", missing)
			}
		})
	}
}

// --- helpers ---

func deps(r *fakeRuns, a *fakeArtifacts, au *fakeAudit) auditcomplete.Deps {
	return auditcomplete.Deps{Runs: r, Artifacts: a, Audit: au}
}

func mkStage(runID uuid.UUID, seq int, typ run.StageType, state run.StageState) *run.Stage {
	return &run.Stage{
		ID:       uuid.New(),
		RunID:    runID,
		Sequence: seq,
		Type:     typ,
		State:    state,
	}
}

func planArtifact(stageID uuid.UUID, schemaVersion string) *artifact.Artifact {
	v := schemaVersion
	return &artifact.Artifact{
		ID:            uuid.New(),
		StageID:       stageID,
		Kind:          artifact.KindPlan,
		SchemaVersion: &v,
		Content:       json.RawMessage(`{}`),
	}
}

func pullRequestArtifact(stageID uuid.UUID) *artifact.Artifact {
	return &artifact.Artifact{
		ID:      uuid.New(),
		StageID: stageID,
		Kind:    artifact.KindPullRequest,
		Content: json.RawMessage(`{}`),
	}
}

// pullRequestArtifactWithBody is the rule-5 (#282) variant —
// `pullRequestArtifact` returns `{}` which doesn't carry the
// head_sha / pr_number that the foreign-commit rule needs to gather
// the Fishhawk-recorded SHA set.
func pullRequestArtifactWithBody(stageID uuid.UUID, headSHA string, prNumber int) *artifact.Artifact {
	body, _ := json.Marshal(map[string]any{
		"head_sha":  headSHA,
		"pr_number": prNumber,
	})
	return &artifact.Artifact{
		ID:      uuid.New(),
		StageID: stageID,
		Kind:    artifact.KindPullRequest,
		Content: body,
	}
}

func traceVariantPayload(variant string) json.RawMessage {
	b, _ := json.Marshal(map[string]string{"variant": variant})
	return b
}

func containsKind(items []auditcomplete.MissingItem, kind auditcomplete.MissingKind) bool {
	for _, it := range items {
		if it.Kind == kind {
			return true
		}
	}
	return false
}

// --- fakes ---

type fakeRuns struct {
	run.Repository // embed for the methods we don't care about (panic on call is fine)
	stages         []*run.Stage
	listErr        error
	// runs is the chain GetRun walks. Rule 5 (foreign-commit
	// detection) walks parent_run_id upward; tests that exercise
	// that path seed multiple entries here. Tests that don't care
	// leave it nil — GetRun falls back to a default issue-triggered
	// run synthesized from stages[0].RunID.
	runs map[uuid.UUID]*run.Run
	// childPages serves ListRuns(DecomposedFrom) for the #3092
	// decomposition-resolution rule. Keyed by parent run id; the value is
	// the FULL child set, which ListRuns slices by the filter's
	// Limit/Offset so the pagination-completeness test (t5) exercises the
	// real page walk. A parent with no entry has no children — the flat-run
	// posture every pre-#3092 test keeps.
	childPages map[uuid.UUID][]*run.Run
	// alwaysFullPage makes ListRuns return a FULL page forever, never a
	// short one, so the page-ceiling OVERFLOW branch (t6) is reachable
	// without minting 10 001 rows.
	alwaysFullPage bool
	// listRunsErr injects a ListRuns read failure (t8).
	listRunsErr error
	// childStages / childTraces are the per-child ListStagesForRun and
	// trace_uploaded fixtures. childStagesErr / childTracesErr inject the
	// respective read failures (t8).
	childStages    map[uuid.UUID][]*run.Stage
	childStagesErr error
}

// ListRuns serves the decomposition-child query the #3092 resolution walks.
// Slices childPages by the filter's Limit/Offset so offset paging is really
// exercised; alwaysFullPage short-circuits to a never-short page.
func (f *fakeRuns) ListRuns(_ context.Context, filter run.ListRunsFilter) ([]*run.Run, error) {
	if f.listRunsErr != nil {
		return nil, f.listRunsErr
	}
	if filter.Limit <= 0 {
		return nil, errors.New("list runs: limit must be > 0")
	}
	if filter.DecomposedFrom == nil {
		return nil, nil
	}
	if f.alwaysFullPage {
		out := make([]*run.Run, 0, filter.Limit)
		for i := 0; i < filter.Limit; i++ {
			out = append(out, &run.Run{ID: uuid.New()})
		}
		return out, nil
	}
	all := f.childPages[*filter.DecomposedFrom]
	if filter.Offset >= len(all) {
		return nil, nil
	}
	end := filter.Offset + filter.Limit
	if end > len(all) {
		end = len(all)
	}
	return all[filter.Offset:end], nil
}

func (f *fakeRuns) ListStagesForRun(_ context.Context, runID uuid.UUID) ([]*run.Stage, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	// A decomposition child's stages come from childStages (#3092). Checked
	// before the run-scoped/global fallbacks so a child id never picks up the
	// parent's stage list.
	if st, ok := f.childStages[runID]; ok {
		if f.childStagesErr != nil {
			return nil, f.childStagesErr
		}
		return st, nil
	}
	if f.childStagesErr != nil && f.childStages != nil {
		return nil, f.childStagesErr
	}
	// When `runs` is seeded, scope the stages to the requested run
	// (the chain walk hits multiple run ids). When it isn't, keep
	// the original "all stages everywhere" behavior so existing
	// tests don't have to change.
	if f.runs != nil {
		var out []*run.Stage
		for _, s := range f.stages {
			if s.RunID == runID {
				out = append(out, s)
			}
		}
		return out, nil
	}
	return f.stages, nil
}

func (f *fakeRuns) GetRun(_ context.Context, id uuid.UUID) (*run.Run, error) {
	if r, ok := f.runs[id]; ok {
		return r, nil
	}
	// Default: synthesize an issue-triggered run rooted at this id
	// so existing tests (which don't seed `runs`) keep working. The
	// foreign-commit rule reads InstallationID + Repo from the
	// returned row; tests that don't care leave them nil.
	return &run.Run{ID: id}, nil
}

type fakeArtifacts struct {
	artifact.Repository
	byStage map[uuid.UUID][]*artifact.Artifact
}

func (f *fakeArtifacts) ListForStage(_ context.Context, stageID uuid.UUID) ([]*artifact.Artifact, error) {
	return f.byStage[stageID], nil
}

type fakeAudit struct {
	audit.Repository
	entries []*audit.Entry
	// catErr injects a per-category error into ListForRunByCategory so the
	// rule-7 fail-open tests can drive a read failure on exactly the
	// securityscan / fixup category without disturbing the other reads.
	catErr map[string]error
	// catErrByRun injects a per-(run, category) error so the #3415 rule-5
	// tests can fail the vouch read on a decomposition CHILD's chain while
	// the parent's own read succeeds. Consulted after catErr.
	catErrByRun map[uuid.UUID]map[string]error
	// catCalls records every ListForRunByCategory call as
	// "<runID>/<category>" in call order, so a test can prove which reads
	// happened (and in what order) before an injected failure aborted.
	catCalls []string
}

// appendChained mirrors what the real audit.Repository.AppendChained
// does at the integrity layer: compute the canonical hash, link
// prev → entry within the run's chain. Per-run scoping mirrors
// production — each run has its own chain, prev_hash threads only
// within that run. Tests use this so the synthetic chain is
// identical in shape to the production one and verifyChain agrees.
func (f *fakeAudit) appendChained(t *testing.T, runID uuid.UUID, stageID *uuid.UUID, category string, payload json.RawMessage) {
	t.Helper()
	if payload == nil {
		payload = json.RawMessage(`{}`)
	}
	// Find the last entry that belongs to THIS run — that's the
	// prev_hash anchor. Entries on other runs (siblings in a retry
	// chain, etc.) don't link in.
	var prev *string
	for i := len(f.entries) - 1; i >= 0; i-- {
		e := f.entries[i]
		if e.RunID != nil && *e.RunID == runID {
			ph := e.EntryHash
			prev = &ph
			break
		}
	}
	r := runID
	ts := time.Date(2026, 5, 7, 12, 0, int(len(f.entries)), 0, time.UTC)
	hash, err := audit.ComputeEntryHash(audit.HashInputs{
		RunID:        &r,
		StageID:      stageID,
		Timestamp:    ts,
		Category:     category,
		ActorKind:    nil,
		ActorSubject: nil,
		Payload:      payload,
		PrevHash:     prev,
	})
	if err != nil {
		t.Fatalf("ComputeEntryHash: %v", err)
	}
	f.entries = append(f.entries, &audit.Entry{
		ID:        uuid.New(),
		Sequence:  int64(len(f.entries) + 1),
		RunID:     &r,
		StageID:   stageID,
		Timestamp: ts,
		Category:  category,
		Payload:   payload,
		PrevHash:  prev,
		EntryHash: hash,
	})
}

// appendChainedReset is appendChained's alias; the per-run scoping
// in appendChained already gives a fresh chain for a new run_id.
// Kept as a named entry point in tests so the intent ("start a new
// run's chain") is explicit at the call site.
func (f *fakeAudit) appendChainedReset(t *testing.T, runID uuid.UUID, stageID *uuid.UUID, category string, payload json.RawMessage) {
	t.Helper()
	f.appendChained(t, runID, stageID, category, payload)
}

// tamperLastEntryOfRun rewrites the newest entry on runID's chain AFTER it was
// hashed, exactly as TestCompute_FailWhenChainTampered does for the parent: the
// stored EntryHash is left alone so the recomputation no longer matches. The
// rewritten payload keeps its `variant` key, so the entry still READS as a
// complete trace bundle — the point is a child that looks trace-complete while
// its chain does not verify.
func (f *fakeAudit) tamperLastEntryOfRun(t *testing.T, runID uuid.UUID) {
	t.Helper()
	for i := len(f.entries) - 1; i >= 0; i-- {
		e := f.entries[i]
		if e.RunID != nil && *e.RunID == runID {
			e.Payload = json.RawMessage(`{"variant":"redacted","tampered":true}`)
			return
		}
	}
	t.Fatalf("tamperLastEntryOfRun: run %s has no audit entries to tamper", runID)
}

func (f *fakeAudit) dropEntry(pred func(*audit.Entry) bool) {
	out := f.entries[:0]
	for _, e := range f.entries {
		if !pred(e) {
			out = append(out, e)
		}
	}
	f.entries = out
}

func (f *fakeAudit) ListForRun(_ context.Context, runID uuid.UUID) ([]*audit.Entry, error) {
	out := []*audit.Entry{}
	for _, e := range f.entries {
		// Scope by runID so retry-chain tests (#281) can seed parent
		// + child chains side by side and have each verifyChain call
		// see only its own entries. Single-run tests are unaffected:
		// their entries all carry the one runID, so the filter is a
		// no-op for them.
		if e.RunID != nil && *e.RunID == runID {
			out = append(out, e)
		}
	}
	return out, nil
}

func (f *fakeAudit) ListForRunByCategory(_ context.Context, runID uuid.UUID, category string) ([]*audit.Entry, error) {
	f.catCalls = append(f.catCalls, runID.String()+"/"+category)
	if err := f.catErr[category]; err != nil {
		return nil, err
	}
	if err := f.catErrByRun[runID][category]; err != nil {
		return nil, err
	}
	out := []*audit.Entry{}
	for _, e := range f.entries {
		if e.Category != category {
			continue
		}
		if e.RunID != nil && *e.RunID != runID {
			continue
		}
		out = append(out, e)
	}
	return out, nil
}

// --- #3092: decomposition trace resolution ---
//
// A decomposed run's PARENT implement stage is the fan-out stage: it parks
// awaiting_children, spawns no agent, and by construction can never ship a
// trace bundle. Rule 2 is therefore unsatisfiable for every decomposed run and
// the required check can never go green. The resolution rule reads each CHILD
// run's own implement-stage traces instead. Each test below pins exactly one
// enumerated branch, and every fixture seeds its bad state BY CONSTRUCTION (a
// child minted with no trace entries, a stage row minted `running`) rather than
// by invoking the control in its own setup.

// decomposedFixture builds a decomposed parent whose implement stage has NO
// trace of its own — the #3092 shape — plus the requested children. Each child
// is described by its implement-stage state and which trace variants it
// shipped; a child with `noImplement` carries no implement stage at all.
type childSpec struct {
	implState   run.StageState
	raw         bool
	redacted    bool
	noImplement bool
	// tamperChain mutates the child's LAST audit entry payload after it was
	// hashed, so the child's chain no longer recomputes — the trace-complete
	// but chain-invalid shape. Seeded BY CONSTRUCTION in the fixture, not by
	// invoking the control being tested.
	tamperChain bool
}

func decomposedFixture(t *testing.T, specs ...childSpec) (uuid.UUID, uuid.UUID, []uuid.UUID, auditcomplete.Deps) {
	t.Helper()
	runID := uuid.New()
	planS := mkStage(runID, 1, run.StageTypePlan, run.StageStateSucceeded)
	impl := mkStage(runID, 2, run.StageTypeImplement, run.StageStateSucceeded)
	rev := mkStage(runID, 3, run.StageTypeReview, run.StageStateAwaitingApproval)

	runs := &fakeRuns{
		stages:      []*run.Stage{planS, impl, rev},
		childPages:  map[uuid.UUID][]*run.Run{},
		childStages: map[uuid.UUID][]*run.Stage{},
	}
	arts := &fakeArtifacts{byStage: map[uuid.UUID][]*artifact.Artifact{
		planS.ID: {planArtifact(planS.ID, "standard_v1")},
		impl.ID:  {pullRequestArtifact(impl.ID)},
	}}
	au := &fakeAudit{}
	// The parent's PLAN stage is trace-complete; the parent's IMPLEMENT stage
	// deliberately ships NOTHING — the fan-out stage runs no agent.
	au.appendChained(t, runID, &planS.ID, "trace_uploaded", traceVariantPayload("raw"))
	au.appendChained(t, runID, &planS.ID, "trace_uploaded", traceVariantPayload("redacted"))

	var childIDs []uuid.UUID
	for _, cs := range specs {
		childID := uuid.New()
		childIDs = append(childIDs, childID)
		parent := runID
		runs.childPages[runID] = append(runs.childPages[runID], &run.Run{ID: childID, DecomposedFrom: &parent})
		if cs.noImplement {
			runs.childStages[childID] = []*run.Stage{mkStage(childID, 1, run.StageTypePlan, run.StageStateSucceeded)}
			continue
		}
		childImpl := mkStage(childID, 1, run.StageTypeImplement, cs.implState)
		runs.childStages[childID] = []*run.Stage{childImpl}
		if cs.raw {
			au.appendChained(t, childID, &childImpl.ID, "trace_uploaded", traceVariantPayload("raw"))
		}
		if cs.redacted {
			au.appendChained(t, childID, &childImpl.ID, "trace_uploaded", traceVariantPayload("redacted"))
		}
		if cs.tamperChain {
			au.tamperLastEntryOfRun(t, childID)
		}
	}
	return runID, impl.ID, childIDs, deps(runs, arts, au)
}

func traceComplete(state run.StageState) childSpec {
	return childSpec{implState: state, raw: true, redacted: true}
}

func resolutionChildIDs(t *testing.T, res auditcomplete.Result) []string {
	t.Helper()
	if len(res.Resolved) != 1 {
		t.Fatalf("want exactly 1 resolution; got %+v", res.Resolved)
	}
	if res.Resolved[0].Kind != auditcomplete.ResolvedTraceFromChildren {
		t.Fatalf("resolution kind = %q, want trace_resolved_from_children", res.Resolved[0].Kind)
	}
	return res.Resolved[0].ChildRunIDs
}

func containsAll(hay []string, needles ...string) bool {
	for _, n := range needles {
		found := false
		for _, h := range hay {
			if h == n {
				found = true
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// t1: two trace-complete children resolve the parent's implement-stage trace
// requirement, and the Resolution NAMES both child run ids.
func TestComputeResult_DecompositionResolvesImplementTrace(t *testing.T) {
	runID, implID, kids, d := decomposedFixture(t,
		traceComplete(run.StageStateSucceeded), traceComplete(run.StageStateSucceeded))
	res, err := auditcomplete.ComputeResult(context.Background(), runID, d)
	if err != nil {
		t.Fatalf("ComputeResult: %v", err)
	}
	if res.State != stagecheck.StatePass {
		t.Fatalf("state = %s, want pass; missing=%+v", res.State, res.Missing)
	}
	if containsKind(res.Missing, auditcomplete.MissingTrace) {
		t.Fatalf("parent implement trace_missing should be resolved away; got %+v", res.Missing)
	}
	got := resolutionChildIDs(t, res)
	if !containsAll(got, kids[0].String(), kids[1].String()) {
		t.Fatalf("resolution child ids = %v, want both %s and %s", got, kids[0], kids[1])
	}
	if res.Resolved[0].StageID != implID {
		t.Errorf("resolution stage_id = %s, want the parent implement stage %s", res.Resolved[0].StageID, implID)
	}
}

// t2: a child whose implement stage is NON-TERMINAL BLOCKS resolution. The
// state is pending (children_pending) with ZERO resolutions — never a pass
// while a child may still run and may still fail to upload its trace.
func TestComputeResult_DecompositionPendingChildBlocksResolution(t *testing.T) {
	for _, st := range []run.StageState{
		run.StageStatePending,
		run.StageStateRunning,
		run.StageStateAwaitingChildren,
	} {
		t.Run(string(st), func(t *testing.T) {
			runID, _, _, d := decomposedFixture(t,
				traceComplete(run.StageStateSucceeded), traceComplete(st))
			res, err := auditcomplete.ComputeResult(context.Background(), runID, d)
			if err != nil {
				t.Fatalf("ComputeResult: %v", err)
			}
			if res.State != stagecheck.StatePending {
				t.Fatalf("state = %s, want pending while a child implement stage is %s; missing=%+v", res.State, st, res.Missing)
			}
			if !containsKind(res.Missing, auditcomplete.MissingChildrenPending) {
				t.Fatalf("want a children_pending item; got %+v", res.Missing)
			}
			if len(res.Resolved) != 0 {
				t.Fatalf("a pending child must yield ZERO resolutions; got %+v", res.Resolved)
			}
		})
	}
}

// t3: a child set that contributes NO evidence (every child cancelled, or
// carrying no implement stage) yields NO Resolution and leaves the parent's
// own trace_missing standing. A Resolution is a positive claim; with no
// contributor there is nothing to claim.
func TestComputeResult_DecompositionZeroContributorsLeavesParentFailing(t *testing.T) {
	cases := map[string][]childSpec{
		"all cancelled":      {{implState: run.StageStateCancelled}, {implState: run.StageStateCancelled}},
		"no implement stage": {{noImplement: true}},
	}
	for name, specs := range cases {
		t.Run(name, func(t *testing.T) {
			runID, implID, _, d := decomposedFixture(t, specs...)
			res, err := auditcomplete.ComputeResult(context.Background(), runID, d)
			if err != nil {
				t.Fatalf("ComputeResult: %v", err)
			}
			if res.State != stagecheck.StateFail {
				t.Fatalf("state = %s, want fail; missing=%+v resolved=%+v", res.State, res.Missing, res.Resolved)
			}
			if len(res.Resolved) != 0 {
				t.Fatalf("zero contributors must yield NO resolution; got %+v", res.Resolved)
			}
			if !containsKind(res.Missing, auditcomplete.MissingTrace) {
				t.Fatalf("parent's own trace_missing must stand; got %+v", res.Missing)
			}
			named := false
			for _, m := range res.Missing {
				if m.Kind == auditcomplete.MissingTrace && strings.Contains(m.Detail, implID.String()[:8]) {
					named = true
				}
			}
			if !named {
				t.Errorf("the standing trace_missing should name the parent implement stage %s; got %+v", implID, res.Missing)
			}
		})
	}
}

// t4: a child whose implement stage succeeded but shipped only the RAW variant
// fails, and the detail names BOTH the child run id and the child stage id.
func TestComputeResult_DecompositionChildMissingTraceFails(t *testing.T) {
	runID, _, kids, d := decomposedFixture(t,
		traceComplete(run.StageStateSucceeded),
		childSpec{implState: run.StageStateSucceeded, raw: true},
	)
	res, err := auditcomplete.ComputeResult(context.Background(), runID, d)
	if err != nil {
		t.Fatalf("ComputeResult: %v", err)
	}
	if res.State != stagecheck.StateFail {
		t.Fatalf("state = %s, want fail; missing=%+v", res.State, res.Missing)
	}
	if len(res.Resolved) != 0 {
		t.Fatalf("an incomplete child must yield NO resolution; got %+v", res.Resolved)
	}
	badChild := kids[1].String()[:8]
	found := false
	for _, m := range res.Missing {
		if m.Kind == auditcomplete.MissingTrace &&
			strings.Contains(m.Detail, badChild) &&
			strings.Contains(m.Detail, "redacted") {
			found = true
		}
	}
	if !found {
		t.Fatalf("want a trace_missing naming child run %s and the redacted variant; got %+v", badChild, res.Missing)
	}
	// The detail must also name the CHILD STAGE, not just the run.
	for _, m := range res.Missing {
		if m.Kind == auditcomplete.MissingTrace && strings.Contains(m.Detail, badChild) {
			if !strings.Contains(m.Detail, "implement stage ") {
				t.Errorf("child trace_missing must name the child stage id; got %q", m.Detail)
			}
		}
	}
}

// t5: a child set spanning MORE THAN ONE ListRuns page resolves over the FULL
// set — the pagination-completeness pin. A single bounded read would inspect
// only the first page and pass while a later child had no trace.
func TestComputeResult_DecompositionPaginatesToExhaustion(t *testing.T) {
	specs := make([]childSpec, 101) // childPageSize + 1
	for i := range specs {
		specs[i] = traceComplete(run.StageStateSucceeded)
	}
	runID, _, kids, d := decomposedFixture(t, specs...)
	res, err := auditcomplete.ComputeResult(context.Background(), runID, d)
	if err != nil {
		t.Fatalf("ComputeResult: %v", err)
	}
	if res.State != stagecheck.StatePass {
		t.Fatalf("state = %s, want pass; missing=%+v", res.State, res.Missing)
	}
	got := resolutionChildIDs(t, res)
	if len(got) != len(kids) {
		t.Fatalf("resolution names %d child ids, want all %d (the second page must be walked)", len(got), len(kids))
	}
	// The LAST child lives on page 2; a single-page read would omit it.
	if !containsAll(got, kids[len(kids)-1].String()) {
		t.Fatalf("resolution omits the page-2 child %s; got %v", kids[len(kids)-1], got)
	}
}

// t6: a ListRuns that never returns a SHORT page drives the page-ceiling
// OVERFLOW. A partially-read child set must never become a pass: no
// resolution, the parent's trace_missing stands, state fail.
func TestComputeResult_DecompositionPageCeilingOverflowFailsClosed(t *testing.T) {
	runID, implID, _, d := decomposedFixture(t)
	d.Runs.(*fakeRuns).alwaysFullPage = true
	res, err := auditcomplete.ComputeResult(context.Background(), runID, d)
	if err != nil {
		t.Fatalf("ComputeResult: %v", err)
	}
	if res.State != stagecheck.StateFail {
		t.Fatalf("state = %s, want fail on a truncated child read; missing=%+v resolved=%+v", res.State, res.Missing, res.Resolved)
	}
	if len(res.Resolved) != 0 {
		t.Fatalf("an overflowed read must yield NO resolution; got %+v", res.Resolved)
	}
	// The parent's OWN opaque item must stand, byte-identically. Asserting
	// merely "some trace_missing" would not discriminate: a fall-through that
	// resolved over the truncated PREFIX also fails, but with CHILD-named
	// details — a different, wrong verdict that would leave this test green.
	want := "stage " + implID.String()[:8] + " (implement) has no trace_uploaded audit entry"
	found := false
	for _, m := range res.Missing {
		if m.Kind == auditcomplete.MissingTrace && m.Detail == want {
			found = true
		}
	}
	if !found {
		t.Fatalf("parent's own trace_missing %q must stand on overflow; got %+v", want, res.Missing)
	}
}

// t7: a FLAT run (zero children) missing its implement trace still fails with
// the ORIGINAL opaque detail — no silent exemption, and the pre-#3092 wire
// text is byte-identical.
func TestComputeResult_FlatRunMissingImplementTraceUnchanged(t *testing.T) {
	runID, implID, _, d := decomposedFixture(t)
	res, err := auditcomplete.ComputeResult(context.Background(), runID, d)
	if err != nil {
		t.Fatalf("ComputeResult: %v", err)
	}
	if res.State != stagecheck.StateFail {
		t.Fatalf("state = %s, want fail; missing=%+v", res.State, res.Missing)
	}
	if len(res.Resolved) != 0 {
		t.Fatalf("a flat run must carry NO resolution; got %+v", res.Resolved)
	}
	want := "stage " + implID.String()[:8] + " (implement) has no trace_uploaded audit entry"
	found := false
	for _, m := range res.Missing {
		if m.Kind == auditcomplete.MissingTrace && m.Detail == want {
			found = true
		}
	}
	if !found {
		t.Fatalf("flat-run detail must be byte-identical to the pre-#3092 text %q; got %+v", want, res.Missing)
	}
}

// t8: every read the resolution performs surfaces as a TRANSIENT error, never
// a silent pass.
func TestComputeResult_DecompositionReadErrorsAreTransient(t *testing.T) {
	t.Run("ListRuns", func(t *testing.T) {
		runID, _, _, d := decomposedFixture(t, traceComplete(run.StageStateSucceeded))
		d.Runs.(*fakeRuns).listRunsErr = errors.New("boom")
		if _, err := auditcomplete.ComputeResult(context.Background(), runID, d); err == nil {
			t.Fatal("want a transient error when the child query fails")
		}
	})
	t.Run("child stages", func(t *testing.T) {
		runID, _, _, d := decomposedFixture(t, traceComplete(run.StageStateSucceeded))
		d.Runs.(*fakeRuns).childStagesErr = errors.New("boom")
		if _, err := auditcomplete.ComputeResult(context.Background(), runID, d); err == nil {
			t.Fatal("want a transient error when a child's stage read fails")
		}
	})
	t.Run("child traces", func(t *testing.T) {
		runID, _, _, d := decomposedFixture(t, traceComplete(run.StageStateSucceeded))
		d.Audit.(*fakeAudit).catErr = map[string]error{"trace_uploaded": errors.New("boom")}
		if _, err := auditcomplete.ComputeResult(context.Background(), runID, d); err == nil {
			t.Fatal("want a transient error when a child's trace read fails")
		}
	})
}

// t9: only the IMPLEMENT stage is eligible for child resolution. A decomposed
// parent whose PLAN stage is missing its trace still fails on that plan item
// even when the implement resolution succeeds.
func TestComputeResult_DecompositionNeverResolvesOtherStages(t *testing.T) {
	runID, _, _, d := decomposedFixture(t, traceComplete(run.StageStateSucceeded))
	// Drop the parent's plan-stage redacted bundle by construction.
	au := d.Audit.(*fakeAudit)
	au.dropEntry(func(e *audit.Entry) bool {
		return e.RunID != nil && *e.RunID == runID && e.Category == "trace_uploaded" &&
			strings.Contains(string(e.Payload), "redacted")
	})
	res, err := auditcomplete.ComputeResult(context.Background(), runID, d)
	if err != nil {
		t.Fatalf("ComputeResult: %v", err)
	}
	if res.State != stagecheck.StateFail {
		t.Fatalf("state = %s, want fail on the unresolved plan gap; missing=%+v", res.State, res.Missing)
	}
	planGap := false
	for _, m := range res.Missing {
		if m.Kind == auditcomplete.MissingTrace && strings.Contains(m.Detail, "(plan)") {
			planGap = true
		}
	}
	if !planGap {
		t.Fatalf("the plan-stage trace gap must survive the implement resolution; got %+v", res.Missing)
	}
}

// t10: the Compute wrapper returns exactly ComputeResult's (state, missing)
// pair — the 50+ pre-#3092 call sites keep their behavior.
func TestCompute_WrapperMatchesComputeResult(t *testing.T) {
	fixtures := map[string][]childSpec{
		"resolved decomposition": {traceComplete(run.StageStateSucceeded)},
		"flat run":               nil,
	}
	for name, specs := range fixtures {
		t.Run(name, func(t *testing.T) {
			runID, _, _, d := decomposedFixture(t, specs...)
			res, resErr := auditcomplete.ComputeResult(context.Background(), runID, d)
			state, missing, err := auditcomplete.Compute(context.Background(), runID, d)
			if (resErr == nil) != (err == nil) {
				t.Fatalf("error divergence: ComputeResult=%v Compute=%v", resErr, err)
			}
			if state != res.State {
				t.Errorf("state divergence: Compute=%s ComputeResult=%s", state, res.State)
			}
			if len(missing) != len(res.Missing) {
				t.Fatalf("missing divergence: Compute=%+v ComputeResult=%+v", missing, res.Missing)
			}
			for i := range missing {
				if missing[i] != res.Missing[i] {
					t.Errorf("missing[%d] divergence: %+v vs %+v", i, missing[i], res.Missing[i])
				}
			}
		})
	}
}

// t11 (#3092 fix-up, high/security): a child that is TRACE-COMPLETE but whose
// OWN audit chain does not verify must not supply evidence for the parent's
// required merge check. Rule 4 verifies the parent run's chain only, and a
// child run may never pass through a check that verifies its own chain, so
// without the resolver's child-chain verification a tampered child's
// raw/redacted entries would carry a decomposed parent to a passing
// fishhawk_audit_complete — an audit-integrity hole that exists for decomposed
// runs alone.
//
// The tampered chain is seeded BY CONSTRUCTION (a payload rewritten after
// hashing, the same mutation TestCompute_FailWhenChainTampered uses on the
// parent), so the RED lands on the behavioral assertion rather than on a
// fixture-setup guard. The "with a healthy sibling" case is what discriminates
// a real rejection from a fixture accident: a resolution built over the sibling
// alone would still be a PASS, so the assertion is zero resolutions AND a
// chain_invalid item naming the tampered child.
func TestComputeResult_DecompositionChainInvalidChildRejected(t *testing.T) {
	cases := map[string][]childSpec{
		"only child": {
			{implState: run.StageStateSucceeded, raw: true, redacted: true, tamperChain: true},
		},
		"with a healthy sibling": {
			traceComplete(run.StageStateSucceeded),
			{implState: run.StageStateSucceeded, raw: true, redacted: true, tamperChain: true},
		},
	}
	for name, specs := range cases {
		t.Run(name, func(t *testing.T) {
			runID, _, kids, d := decomposedFixture(t, specs...)
			bad := kids[len(kids)-1]
			res, err := auditcomplete.ComputeResult(context.Background(), runID, d)
			if err != nil {
				t.Fatalf("ComputeResult: %v", err)
			}
			if res.State != stagecheck.StateFail {
				t.Fatalf("state = %s, want fail on a chain-invalid child; missing=%+v resolved=%+v",
					res.State, res.Missing, res.Resolved)
			}
			if len(res.Resolved) != 0 {
				t.Fatalf("a chain-invalid child must yield NO resolution; got %+v", res.Resolved)
			}
			found := false
			for _, m := range res.Missing {
				if m.Kind == auditcomplete.MissingChain && strings.Contains(m.Detail, bad.String()[:8]) {
					found = true
				}
			}
			if !found {
				t.Fatalf("want a chain_invalid item naming the tampered child run %s; got %+v", bad, res.Missing)
			}
			// The tampered child's ID must not appear as a contributor
			// anywhere — not merely "no resolution", but no claim that this
			// child supplied anything.
			for _, r := range res.Resolved {
				for _, id := range r.ChildRunIDs {
					if id == bad.String() {
						t.Fatalf("tampered child %s was named as a contributor", bad)
					}
				}
			}
		})
	}
}

// TestCompute_SupersededStageExemptsTraceRule pins the merge-supersede arm of
// the trace-sweep skip (E64.2 / #3083). A stage a merge SUPERSEDED was parked
// and unreachable — it never dispatched and never ran an agent, so it ships no
// trace bundle. Without the skip arm, every merge-superseded run's
// audit-complete check goes red demanding a trace from a stage that never
// executed, which would make the whole recovery path unusable.
//
// The negative control is what makes this a real assertion rather than a
// tautology: the byte-identical acceptance stage left `succeeded` (terminal,
// NOT superseded) is NOT skipped and still fails trace_missing. So the
// exemption is keyed to the superseded state specifically, not to "acceptance
// stages ship no trace".
//
// The third case pins the precondition the skip depends on: superseded must be
// TERMINAL to reach rule 2 at all. The same stage left at
// awaiting_host_dispatch (non-terminal) short-circuits the whole check to
// PENDING at the mid-flight guard — which is exactly today's stranding shape
// and why a non-terminal state could never have served as the negative control.
func TestCompute_SupersededStageExemptsTraceRule(t *testing.T) {
	build := func(t *testing.T, accState run.StageState) (uuid.UUID, auditcomplete.Deps) {
		t.Helper()
		runID := uuid.New()
		planS := mkStage(runID, 1, run.StageTypePlan, run.StageStateSucceeded)
		impl := mkStage(runID, 2, run.StageTypeImplement, run.StageStateSucceeded)
		rev := mkStage(runID, 3, run.StageTypeReview, run.StageStateSucceeded)
		acc := mkStage(runID, 4, run.StageTypeAcceptance, accState)

		runs := &fakeRuns{stages: []*run.Stage{planS, impl, rev, acc}}
		arts := &fakeArtifacts{byStage: map[uuid.UUID][]*artifact.Artifact{
			planS.ID: {planArtifact(planS.ID, "standard_v1")},
			impl.ID:  {pullRequestArtifact(impl.ID)},
		}}
		au := &fakeAudit{}
		// Plan + implement ship both trace variants; the acceptance stage
		// deliberately ships NONE — a parked stage runs no agent.
		au.appendChained(t, runID, &planS.ID, "trace_uploaded", traceVariantPayload("raw"))
		au.appendChained(t, runID, &planS.ID, "trace_uploaded", traceVariantPayload("redacted"))
		au.appendChained(t, runID, &impl.ID, "trace_uploaded", traceVariantPayload("raw"))
		au.appendChained(t, runID, &impl.ID, "trace_uploaded", traceVariantPayload("redacted"))
		return runID, deps(runs, arts, au)
	}

	t.Run("superseded -> no MissingTrace item", func(t *testing.T) {
		runID, d := build(t, run.StageStateSuperseded)
		res, err := auditcomplete.ComputeResult(context.Background(), runID, d)
		if err != nil {
			t.Fatalf("ComputeResult: %v", err)
		}
		for _, m := range res.Missing {
			if m.Kind == auditcomplete.MissingTrace && strings.Contains(m.Detail, "acceptance") {
				t.Fatalf("a superseded acceptance stage produced a MissingTrace item: %+v", m)
			}
		}
		if res.State != stagecheck.StatePass {
			t.Fatalf("state = %s, want pass; missing=%+v", res.State, res.Missing)
		}
	})

	t.Run("negative control: succeeded -> still MissingTrace", func(t *testing.T) {
		runID, d := build(t, run.StageStateSucceeded)
		res, err := auditcomplete.ComputeResult(context.Background(), runID, d)
		if err != nil {
			t.Fatalf("ComputeResult: %v", err)
		}
		found := false
		for _, m := range res.Missing {
			if m.Kind == auditcomplete.MissingTrace && strings.Contains(m.Detail, "acceptance") {
				found = true
			}
		}
		if !found {
			t.Fatalf("a SUCCEEDED acceptance stage shipping no trace must still fail trace_missing; "+
				"the skip must be keyed to superseded, not blanket. missing=%+v", res.Missing)
		}
		if res.State != stagecheck.StateFail {
			t.Fatalf("state = %s, want fail", res.State)
		}
	})

	t.Run("terminality precondition: awaiting_host_dispatch short-circuits to pending", func(t *testing.T) {
		runID, d := build(t, run.StageStateAwaitingHostDispatch)
		res, err := auditcomplete.ComputeResult(context.Background(), runID, d)
		if err != nil {
			t.Fatalf("ComputeResult: %v", err)
		}
		if res.State != stagecheck.StatePending {
			t.Fatalf("state = %s, want pending: a non-terminal acceptance stage must short-circuit "+
				"at the mid-flight guard (this is #3083's stranding shape)", res.State)
		}
	})
}

func TestHeadReportCategories_NewestSequenceWins(t *testing.T) {
	entry := func(cat, sha string, seq int64) *audit.Entry {
		return &audit.Entry{Category: cat, Sequence: seq, Timestamp: time.Unix(100-seq, 0),
			Payload: json.RawMessage(`{"head_sha":"` + sha + `"}`)}
	}
	check := func(want string, rows ...*audit.Entry) {
		t.Helper()
		if got, ok := auditcomplete.LatestReportedHeadSHA(rows); !ok || got != want {
			t.Errorf("got (%q, %v), want %q by sequence (#5160). Check auditcomplete, auditcheckpublisher, webhook and drive READMEs, server/docs/{acceptance,review,merge}.md, docs/architecture/{audit-complete,webhook-dispatcher}.md, docs/issue-comment-surfaces.md and docs/api/{v0.md,v0.openapi.yaml}", got, ok, want)
		}
	}
	s1 := entry("acceptance_scenarios_pushed", "S1", 5)
	f := entry("fixup_pushed", "F", 9)
	s2 := entry("acceptance_scenarios_pushed", "S2", 10)
	check("F", f, s1)
	check("S2", s2, f, s1)
	// Synthetic ties alone use the historical category order. Reverse
	// input order so that picking the first row globally would fail.
	order := []string{"acceptance_scenarios_pushed", "fixup_pushed", "child_pushed", "pull_request_opened"}
	for i, cat := range order[:3] {
		check("P", entry("pull_request_opened", "P", 11), entry(cat, "push", 10))
		check(cat, entry(order[i+1], "other", 5), entry(cat, cat, 5))
	}
}

// --- #3673: rule 5 honors the runner's conflict-resolution merge commit ---

// conflictResolutionMergeSHA is the merge commit a SUCCESSFUL runner
// conflict-resolution pass pushed. It is a freshly chosen 40-hex constant
// distinct from every other sha in this file, so a fixture that admits it
// admits it ONLY through the conflict_resolution_pushed union — the property
// that makes the counterfactual observable rather than masked.
const conflictResolutionMergeSHA = "c0ff1c700000000000000000000000000000ab12"

// conflictResolutionPushedPayload renders the payload
// server.succeedConflictResolutionPushStage writes, using the STORED-ROW
// literals rather than the exported constants so the seam pin below
// (TestConflictResolutionSeamConstant_MatchesStoredRowLiteral) is not circular.
func conflictResolutionPushedPayload(sha string) json.RawMessage {
	return json.RawMessage(`{"run_id":"r","stage_id":"s","branch":"fishhawk/run-abc","head_sha":"` + sha +
		`","base_sha":"pre","files_changed_count":2,"auth_method":"stage_key"}`)
}

// TestCompute_Rule5_ConflictResolutionHead_NotForeign is the unit-level #3673
// pin: the live PR HEAD is the merge commit a SUCCESSFUL conflict-resolution
// pass pushed, recorded ONLY in a conflict_resolution_pushed entry (the PR-open
// artifact still carries the agent's head). The product's own sanctioned
// recovery path must not produce a commit its own gate calls foreign.
// Counterfactual: replacing addConflictResolutionHeads' body with `return nil`
// turns this RED with foreign_commit.
func TestCompute_Rule5_ConflictResolutionHead_NotForeign(t *testing.T) {
	runID, runs, arts, ar, _ := foreignCommitSetup(t)
	implID := runs.stages[1].ID
	ar.appendChained(t, runID, &implID, "conflict_resolution_pushed",
		conflictResolutionPushedPayload(conflictResolutionMergeSHA))
	d := auditcomplete.Deps{
		Runs: runs, Artifacts: arts, Audit: ar,
		PRHead: stubPRHead(t, conflictResolutionMergeSHA, nil),
	}
	state, missing, err := auditcomplete.Compute(context.Background(), runID, d)
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	if state != stagecheck.StatePass {
		t.Fatalf("state = %s want pass (a conflict-resolution merge commit must not be foreign); missing=%+v", state, missing)
	}
	if containsKind(missing, auditcomplete.MissingForeignCommit) {
		t.Errorf("conflict_resolution_pushed head should be a known SHA, not foreign_commit; got %+v", missing)
	}
}

// TestCompute_Rule5_ConflictResolutionOtherSha_StillForeign is the fail-closed
// ANTI-VACUITY control (not a counterfactual vehicle): the union is keyed to the
// RECORDED sha, not to "a conflict_resolution_pushed entry exists". A live head
// named by no category at all still fires foreign_commit, and the detail lists
// the recorded merge sha among the known set — proving the entry was read and
// simply did not match. This arm must stay GREEN both before and after the
// change.
func TestCompute_Rule5_ConflictResolutionOtherSha_StillForeign(t *testing.T) {
	runID, runs, arts, ar, _ := foreignCommitSetup(t)
	const liveForeign = "deadbeef1111deadbeef1111deadbeef11111111"
	implID := runs.stages[1].ID
	ar.appendChained(t, runID, &implID, "conflict_resolution_pushed",
		conflictResolutionPushedPayload(conflictResolutionMergeSHA))
	d := auditcomplete.Deps{
		Runs: runs, Artifacts: arts, Audit: ar,
		PRHead: stubPRHead(t, liveForeign, nil),
	}
	state, missing, err := auditcomplete.Compute(context.Background(), runID, d)
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	if state != stagecheck.StateFail {
		t.Fatalf("state = %s want fail (an unrecorded live head is still foreign); missing=%+v", state, missing)
	}
	detail := foreignCommitDetail(missing)
	if detail == "" {
		t.Fatalf("expected foreign_commit; got %+v", missing)
	}
	if !strings.Contains(detail, liveForeign[:7]) {
		t.Errorf("detail should name the live head %s: %s", liveForeign[:7], detail)
	}
	if !strings.Contains(detail, conflictResolutionMergeSHA[:7]) {
		t.Errorf("detail should list the recorded merge sha %s as known: %s", conflictResolutionMergeSHA[:7], detail)
	}
}

// TestCompute_Rule5_ConflictResolutionReadError_Pending is binding condition 2:
// the helper's read error must surface as the SAME head_fetch_failed /
// fail-closed outcome the per-hop head-category loop uses. The audit fake errors
// ONLY on the conflict_resolution_pushed category and the fixture's live head is
// reachable ONLY through that category, so a swallowed error yields a short known
// set that would report foreign_commit — the verdict this arm forbids.
// Counterfactual: swallowing the ListForRunByCategory error in
// addConflictResolutionHeads (returning nil instead) turns this RED.
func TestCompute_Rule5_ConflictResolutionReadError_Pending(t *testing.T) {
	runID, runs, arts, ar, _ := foreignCommitSetup(t)
	implID := runs.stages[1].ID
	ar.appendChained(t, runID, &implID, "conflict_resolution_pushed",
		conflictResolutionPushedPayload(conflictResolutionMergeSHA))
	ar.catErr = map[string]error{"conflict_resolution_pushed": errors.New("db down")}
	d := auditcomplete.Deps{
		Runs: runs, Artifacts: arts, Audit: ar,
		PRHead: stubPRHead(t, conflictResolutionMergeSHA, nil),
	}
	state, missing, err := auditcomplete.Compute(context.Background(), runID, d)
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	if state != stagecheck.StatePending {
		t.Fatalf("state = %s want pending (a conflict-resolution read error is transient); missing=%+v", state, missing)
	}
	if !containsKind(missing, auditcomplete.MissingHeadFetchFail) {
		t.Errorf("expected head_fetch_failed; got %+v", missing)
	}
	if containsKind(missing, auditcomplete.MissingForeignCommit) {
		t.Errorf("a conflict-resolution read error must never surface as foreign_commit; got %+v", missing)
	}
}

// TestCompute_Rule5_ChildConflictResolutionHead_NotForeign pins the
// decomposition half of the parity with buildReportedHeadLedger: a pass
// authorized on a decomposition CHILD's implement stage pushes to the SHARED
// parent branch, so the child-chain entry must union into the parent's rule-5
// known set.
func TestCompute_Rule5_ChildConflictResolutionHead_NotForeign(t *testing.T) {
	runID, runs, arts, ar, _ := foreignCommitSetup(t)
	childID := uuid.New()
	parent := runID
	runs.childPages = map[uuid.UUID][]*run.Run{
		runID: {{ID: childID, DecomposedFrom: &parent}},
	}
	ar.appendChained(t, childID, nil, "conflict_resolution_pushed",
		conflictResolutionPushedPayload(conflictResolutionMergeSHA))
	d := auditcomplete.Deps{
		Runs: runs, Artifacts: arts, Audit: ar,
		PRHead: stubPRHead(t, conflictResolutionMergeSHA, nil),
	}
	state, missing, err := auditcomplete.Compute(context.Background(), runID, d)
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	if state != stagecheck.StatePass {
		t.Fatalf("state = %s want pass (a child-chain pass head must not be foreign); missing=%+v", state, missing)
	}
	if containsKind(missing, auditcomplete.MissingForeignCommit) {
		t.Errorf("child-chain conflict_resolution_pushed head should be known, not foreign_commit; got %+v", missing)
	}
}

// TestCompute_Rule5_ChildConflictResolutionReadError_Pending: a read failure on
// a CHILD's conflict_resolution_pushed chain propagates out of the child walk
// exactly as an own-run read error does — the child call site shares the helper's
// error posture, so neither site can drift into a silent under-population.
func TestCompute_Rule5_ChildConflictResolutionReadError_Pending(t *testing.T) {
	runID, runs, arts, ar, _ := foreignCommitSetup(t)
	childID := uuid.New()
	parent := runID
	runs.childPages = map[uuid.UUID][]*run.Run{
		runID: {{ID: childID, DecomposedFrom: &parent}},
	}
	ar.appendChained(t, childID, nil, "conflict_resolution_pushed",
		conflictResolutionPushedPayload(conflictResolutionMergeSHA))
	ar.catErrByRun = map[uuid.UUID]map[string]error{
		childID: {"conflict_resolution_pushed": errors.New("db down")},
	}
	d := auditcomplete.Deps{
		Runs: runs, Artifacts: arts, Audit: ar,
		PRHead: stubPRHead(t, conflictResolutionMergeSHA, nil),
	}
	state, missing, err := auditcomplete.Compute(context.Background(), runID, d)
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	if state != stagecheck.StatePending {
		t.Fatalf("state = %s want pending (a child pass read error is transient); missing=%+v", state, missing)
	}
	if !containsKind(missing, auditcomplete.MissingHeadFetchFail) {
		t.Errorf("expected head_fetch_failed; got %+v", missing)
	}
	if containsKind(missing, auditcomplete.MissingForeignCommit) {
		t.Errorf("a child pass read error must never surface as foreign_commit; got %+v", missing)
	}
}

// TestCompute_Rule5_MalformedConflictResolutionPayload_Skipped: a row whose
// head_sha is absent or the wrong JSON type whitelists NOTHING — it is skipped,
// and a live head named by no other category still flags foreign_commit.
func TestCompute_Rule5_MalformedConflictResolutionPayload_Skipped(t *testing.T) {
	runID, runs, arts, ar, recordedSHA := foreignCommitSetup(t)
	ar.appendChained(t, runID, nil, "conflict_resolution_pushed", json.RawMessage(`{"head_sha":42}`))
	ar.appendChained(t, runID, nil, "conflict_resolution_pushed", json.RawMessage(`{"branch":"no head field"}`))
	d := auditcomplete.Deps{
		Runs: runs, Artifacts: arts, Audit: ar,
		PRHead: stubPRHead(t, recordedSHA, nil),
	}
	state, missing, err := auditcomplete.Compute(context.Background(), runID, d)
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	if state != stagecheck.StatePass {
		t.Fatalf("state = %s want pass (malformed pass rows are skipped); missing=%+v", state, missing)
	}

	const liveForeign = "deadbeef1111deadbeef1111deadbeef11111111"
	d.PRHead = stubPRHead(t, liveForeign, nil)
	state, missing, err = auditcomplete.Compute(context.Background(), runID, d)
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	if state != stagecheck.StateFail || !containsKind(missing, auditcomplete.MissingForeignCommit) {
		t.Errorf("malformed pass rows must not whitelist anything; state=%s missing=%+v", state, missing)
	}
}

// TestConflictResolutionSeamConstant_MatchesStoredRowLiteral is the REGRESSION
// PIN (not a counterfactual vehicle) for the two decisions #3673 rests on:
//
//  1. CategoryConflictResolutionPushed equals the stored-row spelling
//     succeedConflictResolutionPushStage writes, and that row carries the merge
//     commit in head_sha — so the alias in server/conflictresolution.go and both
//     ledger readers name the same rows.
//  2. Keep the ordinary target and read order exact. Including conflict
//     heads would introduce a second conflict read in rule 5 and retarget
//     ordinary publishes before the verified at-head path (ADR-090 D2).
func TestConflictResolutionSeamConstant_MatchesStoredRowLiteral(t *testing.T) {
	if auditcomplete.CategoryConflictResolutionPushed != "conflict_resolution_pushed" {
		t.Errorf("CategoryConflictResolutionPushed = %q, want the stored-row literal",
			auditcomplete.CategoryConflictResolutionPushed)
	}
	var row map[string]json.RawMessage
	if err := json.Unmarshal(conflictResolutionPushedPayload("x"), &row); err != nil {
		t.Fatal(err)
	}
	if _, ok := row["head_sha"]; !ok {
		t.Errorf("stored conflict_resolution_pushed payload does not carry head_sha: %v", row)
	}
	want := []string{"acceptance_scenarios_pushed", "fixup_pushed", "child_pushed", "pull_request_opened"}
	got := auditcomplete.HeadReportCategoriesByPrecedence
	if len(got) != len(want) {
		t.Fatalf("HeadReportCategoriesByPrecedence = %v, want exactly %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("HeadReportCategoriesByPrecedence = %v, want exactly %v", got, want)
		}
	}
	for _, c := range got {
		if c == auditcomplete.CategoryConflictResolutionPushed {
			t.Errorf("conflict_resolution_pushed must stay OUT of HeadReportCategoriesByPrecedence "+
				"(use the separate conflict read and verified at-head publish): %v", got)
		}
	}
}

// TestCompute_StageNotTerminalHeadline pins the #4801 check-run headline shapes
// for a mid-flight stage: re-opened + dispatchable names the re-open, a plain
// dispatchable acceptance reads "(not dispatched)", an in-flight one reads
// "(in flight)", and a non-acceptance stage carries no suffix.
func TestCompute_StageNotTerminalHeadline(t *testing.T) {
	for _, tc := range []struct {
		name     string
		typ      run.StageType
		state    run.StageState
		reopened bool
		suffix   string
	}{
		{"reopened_pending", run.StageTypeAcceptance, run.StageStatePending, true, " — re-opened by a fix-up push, not re-dispatched"},
		{"pending", run.StageTypeAcceptance, run.StageStatePending, false, " (not dispatched)"},
		{"running", run.StageTypeAcceptance, run.StageStateRunning, false, " (in flight)"},
		{"reopened_running", run.StageTypeAcceptance, run.StageStateRunning, true, " (in flight)"},
		{"implement_running", run.StageTypeImplement, run.StageStateRunning, false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runID, runs, arts, ar := happyPath(t)
			st := mkStage(runID, 4, tc.typ, tc.state)
			runs.stages = append(runs.stages, st)
			if tc.reopened {
				ar.appendChained(t, runID, &st.ID, "acceptance_reopened", json.RawMessage(`{"prior_state":"succeeded"}`))
			}
			_, missing, err := auditcomplete.Compute(context.Background(), runID, deps(runs, arts, ar))
			if err != nil {
				t.Fatalf("Compute: %v", err)
			}
			if len(missing) != 1 {
				t.Fatalf("missing = %+v, want one item", missing)
			}
			want := string(tc.typ) + " stage " + st.ID.String()[:8] + " " + string(tc.state) + tc.suffix
			if missing[0].Headline != want {
				t.Errorf("headline = %q, want %q", missing[0].Headline, want)
			}
		})
	}
}

// TestCompute_ReopenedLookupReadError_HeadlineFailsOpen: the acceptance_reopened
// read failing degrades the headline to the un-reopened shape, never an error.
func TestCompute_ReopenedLookupReadError_HeadlineFailsOpen(t *testing.T) {
	runID, runs, arts, ar := happyPath(t)
	acc := mkStage(runID, 4, run.StageTypeAcceptance, run.StageStatePending)
	runs.stages = append(runs.stages, acc)
	ar.appendChained(t, runID, &acc.ID, "acceptance_reopened", nil)
	ar.catErr = map[string]error{"acceptance_reopened": errors.New("boom")}
	_, missing, err := auditcomplete.Compute(context.Background(), runID, deps(runs, arts, ar))
	if err != nil {
		t.Fatalf("Compute must not error: %v", err)
	}
	if len(missing) != 1 || !strings.HasSuffix(missing[0].Headline, " (not dispatched)") {
		t.Errorf("missing = %+v, want the generic (not dispatched) headline", missing)
	}
}

// TestHeldHeadline pins the title cause: the Kind fallback, the +N suffix, and
// (C4a) the preference for an ACCEPTANCE stage_not_terminal item over a
// positionally-first one.
func TestHeldHeadline(t *testing.T) {
	if got := auditcomplete.HeldHeadline(nil); got != "" {
		t.Errorf("empty = %q, want empty", got)
	}
	one := []auditcomplete.MissingItem{{Kind: auditcomplete.MissingReviewPending, Detail: "d"}}
	if got := auditcomplete.HeldHeadline(one); got != string(auditcomplete.MissingReviewPending) {
		t.Errorf("kind fallback = %q", got)
	}
	two := []auditcomplete.MissingItem{
		{Kind: auditcomplete.MissingStageNotTerminal, Headline: "implement stage aaaaaaaa running"},
		{Kind: auditcomplete.MissingStageNotTerminal, Headline: "acceptance stage bbbbbbbb pending (not dispatched)"},
	}
	if got, want := auditcomplete.HeldHeadline(two), "acceptance stage bbbbbbbb pending (not dispatched) (+1 more)"; got != want {
		t.Errorf("acceptance-preferred = %q, want %q", got, want)
	}
	noAcc := []auditcomplete.MissingItem{
		{Kind: auditcomplete.MissingStageNotTerminal, Headline: "implement stage aaaaaaaa running"},
		{Kind: auditcomplete.MissingStageNotTerminal, Headline: "plan stage cccccccc running"},
	}
	if got, want := auditcomplete.HeldHeadline(noAcc), "implement stage aaaaaaaa running (+1 more)"; got != want {
		t.Errorf("first-item fallback = %q, want %q", got, want)
	}
}

// TestMissingItem_HeadlineNeverOnTheWire pins the REST surface: Headline is a
// check-run rendering hint and must not marshal.
func TestMissingItem_HeadlineNeverOnTheWire(t *testing.T) {
	b, err := json.Marshal(auditcomplete.MissingItem{Kind: auditcomplete.MissingStageNotTerminal, Detail: "d", Headline: "h"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.ToLower(string(b)), "headline") {
		t.Errorf("marshalled MissingItem = %s, want no headline key", b)
	}
}

// --- Rule 8 (merge-candidate verify, ADR-090 Amendment A2 / #5409) ---

// fakeMergeCandidate is a MergeCandidateStateFetcher that answers a fixed
// result/error and records every head it is asked about.
type fakeMergeCandidate struct {
	res   auditcomplete.MergeCandidateResult
	err   error
	heads []string
	runs  []uuid.UUID
}

func (f *fakeMergeCandidate) fetch(_ context.Context, runRow *run.Run, headSHA string) (auditcomplete.MergeCandidateResult, error) {
	f.heads = append(f.heads, headSHA)
	f.runs = append(f.runs, runRow.ID)
	return f.res, f.err
}

// kindsOf returns every missing item's kind, in order.
func kindsOf(items []auditcomplete.MissingItem) []auditcomplete.MissingKind {
	out := make([]auditcomplete.MissingKind, 0, len(items))
	for _, m := range items {
		out = append(out, m.Kind)
	}
	return out
}

// TestComputeResult_MergeCandidateRule drives every mapped branch and every
// fail-closed arm of rule 8 on foreignCommitSetup, the complete-run fixture
// that reaches StatePass with PRHead serving the recorded head. On that
// fixture the merge_candidate_* item is the ONLY missing item, so each row's
// state is decided by rule 8 alone.
func TestComputeResult_MergeCandidateRule(t *testing.T) {
	cases := []struct {
		name       string
		res        auditcomplete.MergeCandidateResult
		err        error
		wantState  stagecheck.State
		wantKind   auditcomplete.MissingKind // "" = no merge_candidate item
		wantDetail []string
	}{
		{"not_required clears", auditcomplete.MergeCandidateResult{Status: auditcomplete.MergeCandidateNotRequired}, nil,
			stagecheck.StatePass, "", nil},
		{"passed clears", auditcomplete.MergeCandidateResult{Status: auditcomplete.MergeCandidatePassed, Cause: "conflict_resolution"}, nil,
			stagecheck.StatePass, "", nil},
		{"unverified pends", auditcomplete.MergeCandidateResult{Status: auditcomplete.MergeCandidateUnverified, Cause: "conflict_resolution"}, nil,
			stagecheck.StatePending, auditcomplete.MissingMergeCandidateUnverified,
			[]string{"conflict_resolution", "no passing merge-candidate verify exists for exactly this head", "fishhawk_merge_run"}},
		{"in_flight pends", auditcomplete.MergeCandidateResult{Status: auditcomplete.MergeCandidateInFlight, Cause: "base_advance"}, nil,
			stagecheck.StatePending, auditcomplete.MissingMergeCandidateUnverified,
			[]string{"base_advance", "queued or running"}},
		{"failed fails", auditcomplete.MergeCandidateResult{Status: auditcomplete.MergeCandidateFailed, Cause: "fan_in"}, nil,
			stagecheck.StateFail, auditcomplete.MissingMergeCandidateVerifyFailed,
			[]string{"fan_in", "fishhawk_fixup_stage", "rerun_failed_verify:true"}},
		{"closure error pends", auditcomplete.MergeCandidateResult{}, errors.New("audit read refused"),
			stagecheck.StatePending, auditcomplete.MissingMergeCandidateCheckFailed,
			[]string{"could not read the merge-candidate verify state"}},
		{"unrecognised status pends fail-closed", auditcomplete.MergeCandidateResult{Status: "bogus"}, nil,
			stagecheck.StatePending, auditcomplete.MissingMergeCandidateUnverified,
			[]string{"unrecognised", "bogus"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runID, runs, arts, ar, recordedSHA := foreignCommitSetup(t)
			fake := &fakeMergeCandidate{res: tc.res, err: tc.err}
			d := auditcomplete.Deps{
				Runs: runs, Artifacts: arts, Audit: ar,
				PRHead:         stubPRHead(t, recordedSHA, nil),
				MergeCandidate: fake.fetch,
			}
			res, err := auditcomplete.ComputeResult(context.Background(), runID, d)
			if err != nil {
				t.Fatalf("ComputeResult returned an error, want nil (rule 8 never hard-errors): %v", err)
			}
			if res.State != tc.wantState {
				t.Errorf("state = %s, want %s; missing=%+v", res.State, tc.wantState, res.Missing)
			}
			if len(fake.heads) != 1 || fake.heads[0] != recordedSHA {
				t.Errorf("closure heads = %v, want exactly [%s] (the live PR head rule 5 read)", fake.heads, recordedSHA)
			}
			if len(fake.runs) != 1 || fake.runs[0] != runID {
				t.Errorf("closure run rows = %v, want exactly [%s]", fake.runs, runID)
			}
			if tc.wantKind == "" {
				if len(res.Missing) != 0 {
					t.Errorf("missing = %+v, want none", res.Missing)
				}
				return
			}
			if len(res.Missing) != 1 || res.Missing[0].Kind != tc.wantKind {
				t.Fatalf("missing kinds = %v, want exactly [%s]", kindsOf(res.Missing), tc.wantKind)
			}
			item := res.Missing[0]
			if !strings.Contains(item.Detail, recordedSHA) {
				t.Errorf("detail does not name the full live head %s: %s", recordedSHA, item.Detail)
			}
			for _, want := range tc.wantDetail {
				if !strings.Contains(item.Detail, want) {
					t.Errorf("detail does not contain %q: %s", want, item.Detail)
				}
			}
			if !strings.Contains(item.Headline, recordedSHA[:7]) {
				t.Errorf("headline %q does not name the short head %s", item.Headline, recordedSHA[:7])
			}
		})
	}
}

// TestComputeResult_MergeCandidateNilClosure_Skips: a nil MergeCandidate
// closure skips rule 8, and the complete fixture stays a pass.
func TestComputeResult_MergeCandidateNilClosure_Skips(t *testing.T) {
	runID, runs, arts, ar, recordedSHA := foreignCommitSetup(t)
	res, err := auditcomplete.ComputeResult(context.Background(), runID, auditcomplete.Deps{
		Runs: runs, Artifacts: arts, Audit: ar,
		PRHead: stubPRHead(t, recordedSHA, nil),
	})
	if err != nil {
		t.Fatalf("ComputeResult: %v", err)
	}
	if res.State != stagecheck.StatePass || len(res.Missing) != 0 {
		t.Errorf("state = %s missing = %+v, want pass with nothing missing (nil closure skips rule 8)", res.State, res.Missing)
	}
}

// TestComputeResult_MergeCandidatePRHeadError_NotCalled: when the live head
// fetch fails, rule 8 has no head to bind to. The closure is NOT called and
// the state is exactly the pre-change one: pending with only head_fetch_failed.
func TestComputeResult_MergeCandidatePRHeadError_NotCalled(t *testing.T) {
	runID, runs, arts, ar, _ := foreignCommitSetup(t)
	fake := &fakeMergeCandidate{res: auditcomplete.MergeCandidateResult{Status: auditcomplete.MergeCandidateFailed}}
	res, err := auditcomplete.ComputeResult(context.Background(), runID, auditcomplete.Deps{
		Runs: runs, Artifacts: arts, Audit: ar,
		PRHead:         stubPRHead(t, "", errors.New("rate limited")),
		MergeCandidate: fake.fetch,
	})
	if err != nil {
		t.Fatalf("ComputeResult: %v", err)
	}
	if len(fake.heads) != 0 {
		t.Errorf("closure called with %v, want no call on a failed head fetch", fake.heads)
	}
	if res.State != stagecheck.StatePending {
		t.Errorf("state = %s, want pending", res.State)
	}
	if got := kindsOf(res.Missing); len(got) != 1 || got[0] != auditcomplete.MissingHeadFetchFail {
		t.Errorf("missing kinds = %v, want exactly [head_fetch_failed]", got)
	}
}

// TestComputeResult_MergeCandidatePRHeadNil_NotCalled: no PRHead closure
// (no GitHub client: ADR-090 D7) means no live head, so the closure is NOT
// called and the state is exactly the pre-change one: pass.
func TestComputeResult_MergeCandidatePRHeadNil_NotCalled(t *testing.T) {
	runID, runs, arts, ar, _ := foreignCommitSetup(t)
	fake := &fakeMergeCandidate{res: auditcomplete.MergeCandidateResult{Status: auditcomplete.MergeCandidateFailed}}
	res, err := auditcomplete.ComputeResult(context.Background(), runID, auditcomplete.Deps{
		Runs: runs, Artifacts: arts, Audit: ar,
		MergeCandidate: fake.fetch,
	})
	if err != nil {
		t.Fatalf("ComputeResult: %v", err)
	}
	if len(fake.heads) != 0 {
		t.Errorf("closure called with %v, want no call without a PRHead closure", fake.heads)
	}
	if res.State != stagecheck.StatePass || len(res.Missing) != 0 {
		t.Errorf("state = %s missing = %+v, want pass with nothing missing", res.State, res.Missing)
	}
}

// TestComputeResult_MergeCandidateForeignHead_StillBound: rule 8 binds to the
// head rule 5 READ even when rule 5 flags it foreign; the closure receives
// exactly that head.
func TestComputeResult_MergeCandidateForeignHead_StillBound(t *testing.T) {
	runID, runs, arts, ar, _ := foreignCommitSetup(t)
	const live = "fe11fe11fe11fe11fe11fe11fe11fe11fe11fe11"
	fake := &fakeMergeCandidate{res: auditcomplete.MergeCandidateResult{Status: auditcomplete.MergeCandidateNotRequired}}
	res, err := auditcomplete.ComputeResult(context.Background(), runID, auditcomplete.Deps{
		Runs: runs, Artifacts: arts, Audit: ar,
		PRHead:         stubPRHead(t, live, nil),
		MergeCandidate: fake.fetch,
	})
	if err != nil {
		t.Fatalf("ComputeResult: %v", err)
	}
	if len(fake.heads) != 1 || fake.heads[0] != live {
		t.Errorf("closure heads = %v, want exactly [%s]", fake.heads, live)
	}
	if got := kindsOf(res.Missing); len(got) != 1 || got[0] != auditcomplete.MissingForeignCommit {
		t.Errorf("missing kinds = %v, want exactly [foreign_commit] (rule 5 unchanged)", got)
	}
}

// TestComputeResult_MergeCandidateFailedWithReviewPending_Fails: a hard
// merge_candidate_verify_failed mixed with a pending-flavored review_pending
// item still fails the state.
func TestComputeResult_MergeCandidateFailedWithReviewPending_Fails(t *testing.T) {
	runID, runs, arts, ar, recordedSHA := foreignCommitSetup(t)
	impl := runs.stages[1]
	ar.appendChained(t, runID, &impl.ID, "implement_review_started", nil) // seq 5
	fake := &fakeMergeCandidate{res: auditcomplete.MergeCandidateResult{Status: auditcomplete.MergeCandidateFailed, Cause: "base_advance"}}
	now := dispatchTime(5).Add(time.Minute) // within the backstop: the review is still in flight
	res, err := auditcomplete.ComputeResult(context.Background(), runID, auditcomplete.Deps{
		Runs: runs, Artifacts: arts, Audit: ar,
		PRHead:             stubPRHead(t, recordedSHA, nil),
		ImplementReviewers: func(*run.Run) *spec.ReviewersConfig { return &spec.ReviewersConfig{Agent: 1} },
		ReviewBackstop:     func(int) time.Duration { return 24 * time.Hour },
		Now:                func() time.Time { return now },
		MergeCandidate:     fake.fetch,
	})
	if err != nil {
		t.Fatalf("ComputeResult: %v", err)
	}
	if !containsKind(res.Missing, auditcomplete.MissingReviewPending) || !containsKind(res.Missing, auditcomplete.MissingMergeCandidateVerifyFailed) {
		t.Fatalf("missing kinds = %v, want review_pending and merge_candidate_verify_failed", kindsOf(res.Missing))
	}
	if res.State != stagecheck.StateFail {
		t.Errorf("state = %s, want fail (a failed verify is a hard gap)", res.State)
	}
}

// getRunFailsAfterPRHead serves GetRun normally until armed, then fails it.
// The PRHead stub arms it, so rule 5's own run-chain walk succeeds and the
// ONLY failing GetRun is rule 8's.
type getRunFailsAfterPRHead struct {
	*fakeRuns
	armed bool
	err   error
}

func (f *getRunFailsAfterPRHead) GetRun(ctx context.Context, id uuid.UUID) (*run.Run, error) {
	if f.armed {
		return nil, f.err
	}
	return f.fakeRuns.GetRun(ctx, id)
}

// TestComputeResult_MergeCandidateErrorDetail_NeverCarriesRawError pins
// approval condition M5: the closure-error and GetRun-error arms publish a
// FIXED message plus the head, never the raw error text, and stay pending
// with a nil Compute error.
func TestComputeResult_MergeCandidateErrorDetail_NeverCarriesRawError(t *testing.T) {
	const marker = "SECRET-MARKER-7f3a9c"
	t.Run("closure error", func(t *testing.T) {
		runID, runs, arts, ar, recordedSHA := foreignCommitSetup(t)
		fake := &fakeMergeCandidate{err: errors.New("dial tcp: " + marker)}
		res, err := auditcomplete.ComputeResult(context.Background(), runID, auditcomplete.Deps{
			Runs: runs, Artifacts: arts, Audit: ar,
			PRHead:         stubPRHead(t, recordedSHA, nil),
			MergeCandidate: fake.fetch,
		})
		if err != nil {
			t.Fatalf("ComputeResult: %v", err)
		}
		assertCheckFailedWithoutMarker(t, res, recordedSHA, marker)
	})
	t.Run("GetRun error", func(t *testing.T) {
		runID, runs, arts, ar, recordedSHA := foreignCommitSetup(t)
		wrapped := &getRunFailsAfterPRHead{fakeRuns: runs, err: errors.New("pq: " + marker)}
		fake := &fakeMergeCandidate{res: auditcomplete.MergeCandidateResult{Status: auditcomplete.MergeCandidateNotRequired}}
		res, err := auditcomplete.ComputeResult(context.Background(), runID, auditcomplete.Deps{
			Runs: wrapped, Artifacts: arts, Audit: ar,
			PRHead: func(ctx context.Context, scope forge.CredentialScope, repo forge.RepoRef, prNumber int) (string, error) {
				wrapped.armed = true
				return recordedSHA, nil
			},
			MergeCandidate: fake.fetch,
		})
		if err != nil {
			t.Fatalf("ComputeResult: %v", err)
		}
		if len(fake.heads) != 0 {
			t.Errorf("closure called with %v, want no call when the run row cannot be read", fake.heads)
		}
		assertCheckFailedWithoutMarker(t, res, recordedSHA, marker)
	})
}

func assertCheckFailedWithoutMarker(t *testing.T, res auditcomplete.Result, head, marker string) {
	t.Helper()
	if res.State != stagecheck.StatePending {
		t.Errorf("state = %s, want pending", res.State)
	}
	if got := kindsOf(res.Missing); len(got) != 1 || got[0] != auditcomplete.MissingMergeCandidateCheckFailed {
		t.Fatalf("missing kinds = %v, want exactly [merge_candidate_check_failed]", got)
	}
	item := res.Missing[0]
	if strings.Contains(item.Detail, marker) || strings.Contains(item.Headline, marker) {
		t.Errorf("published detail/headline carries the raw error text %q: detail=%q headline=%q", marker, item.Detail, item.Headline)
	}
	if !strings.Contains(item.Detail, head) {
		t.Errorf("detail does not name the head %s: %s", head, item.Detail)
	}
}

// TestComputeResult_MergeCandidatePendingTitle: the pending Check Run title
// renders the rule-8 headline ("Held: …" via HeldHeadline).
func TestComputeResult_MergeCandidatePendingTitle(t *testing.T) {
	runID, runs, arts, ar, recordedSHA := foreignCommitSetup(t)
	fake := &fakeMergeCandidate{res: auditcomplete.MergeCandidateResult{Status: auditcomplete.MergeCandidateUnverified, Cause: "conflict_resolution"}}
	res, err := auditcomplete.ComputeResult(context.Background(), runID, auditcomplete.Deps{
		Runs: runs, Artifacts: arts, Audit: ar,
		PRHead:         stubPRHead(t, recordedSHA, nil),
		MergeCandidate: fake.fetch,
	})
	if err != nil {
		t.Fatalf("ComputeResult: %v", err)
	}
	if got, want := auditcomplete.HeldHeadline(res.Missing), "merge candidate "+recordedSHA[:7]+" not yet verified"; got != want {
		t.Errorf("HeldHeadline = %q, want %q", got, want)
	}
}
