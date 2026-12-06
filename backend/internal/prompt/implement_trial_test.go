package prompt

import (
	"strings"
	"testing"

	"github.com/kuhlman-labs/fishhawk/backend/internal/plan"
)

func TestImplementTrialPreservesContractsAroundCondensedGuidance(t *testing.T) {
	conditions := "Keep the historical document readable."
	tr := Trigger{
		Repo: "example/repo", ApprovedPlan: &plan.Plan{Summary: "Support old documents"},
		ImplementRunID: "run", ImplementStageID: "stage", VerifyGateConfigured: true,
		ApprovalConditions: &conditions,
	}
	current, err := BuildImplementTrial(tr, "current")
	if err != nil {
		t.Fatal(err)
	}
	if current != buildImplement(tr) {
		t.Fatal("current trial brief diverged from the production implement prompt")
	}
	short, err := BuildImplementTrial(tr, "short")
	if err != nil {
		t.Fatal(err)
	}
	prefix, _, ok := strings.Cut(current, "### Per-failure-mode test checklist")
	if !ok || !strings.HasPrefix(short, prefix+"### Failure-mode evidence") {
		t.Fatal("brief changed before the first experimental guidance block")
	}
	for _, required := range []string{"### Counterfactual evidence", "### Behavior-change evidence", "counterfactual", conditions} {
		if !strings.Contains(short, required) {
			t.Errorf("missing obligation %q", required)
		}
	}
	for _, expanded := range []string{"Three traps that leave a test green", "grep the WHOLE repository"} {
		if !strings.Contains(current, expanded) || strings.Contains(short, expanded) {
			t.Errorf("arm did not distinguish the tactical guidance %q", expanded)
		}
	}
}

func TestImplementTrialRejectsNonInitialInvocations(t *testing.T) {
	for _, tc := range []struct {
		trigger Trigger
		arm     string
	}{
		{Trigger{}, "current"},
		{Trigger{ApprovedPlan: &plan.Plan{}, FixupConcerns: []FixupConcern{{}}}, "short"},
		{Trigger{ApprovedPlan: &plan.Plan{}}, "unrecognized"},
	} {
		if _, err := BuildImplementTrial(tc.trigger, tc.arm); err == nil {
			t.Errorf("accepted unsupported invocation for %q", tc.arm)
		}
	}
}
