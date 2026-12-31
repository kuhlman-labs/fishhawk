package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kuhlman-labs/fishhawk/runner/internal/agent"
	"github.com/kuhlman-labs/fishhawk/runner/internal/upload"
)

func TestStartedForExecution(t *testing.T) {
	for set, want := range map[string]string{
		"3": "3", " 3 ": "3", "manual": "manual", "": "unknown", "0": "unknown", "-1": "unknown", "Manual": "unknown", "x": "unknown",
	} {
		if got := startedForExecution(func(string) string { return set }); got != want {
			t.Errorf("%q is sent as %q, want %q", set, got, want)
		}
	}
}

func runFetchedPlan(t *testing.T, fu *fakeUploader) (int, string) {
	t.Helper()
	plan := filepath.Join(t.TempDir(), "plan.json")
	if err := os.WriteFile(plan, []byte(validPlanJSON()), 0o600); err != nil {
		t.Fatal(err)
	}
	withFakeInvoker(t, &fakeInvoker{canned: agent.Result{OK: true}})
	fu.promptResp = &upload.FetchedPrompt{StageID: "22222222-3333-4444-5555-666666666666", StageType: "plan",
		Prompt: "p", PromptHash: "deadbeef", StageAttempt: selfReportAttemptToken, StageExecution: 7}
	withFakeUploader(t, fu)
	var stderr strings.Builder
	code := run([]string{
		"--run-id", "11111111-2222-3333-4444-555555555555", "--backend-url", "https://api.fishhawk.test",
		"--workflow", "w", "--stage", "plan", "--stage-id", "22222222-3333-4444-5555-666666666666",
		"--fetch-prompt", "--upload-trace", "--plan-out", plan,
	}, &stderr)
	return code, stderr.String()
}

// The prompt request names the attempt the host started the runner for, the trace
// and the plan the one the prompt answered with.
func TestRun_NamesItsAttempt(t *testing.T) {
	t.Setenv(stageExecutionEnv, "6")
	fu := newFakeUploader(t)
	if code, log := runFetchedPlan(t, fu); code != exitOK {
		t.Fatalf("run = %d:\n%s", code, log)
	}
	if fu.gotPromptArgs.StageExecution != "6" || fu.gotPlanArgs.StageExecution != 7 {
		t.Errorf("prompt names %q and plan %d, want 6 and 7", fu.gotPromptArgs.StageExecution, fu.gotPlanArgs.StageExecution)
	}
	if len(fu.gotShipCalls) != 2 || fu.gotShipCalls[0].StageExecution != 7 || fu.gotShipCalls[1].StageExecution != 7 {
		t.Errorf("traces = %+v, want two that name attempt 7", fu.gotShipCalls)
	}
}

// A plan refused as an earlier attempt's is not reported as a failure of the
// stage; any other lost plan is.
func TestRun_RefusedPlanIsReportedOnlyForTheCurrentAttempt(t *testing.T) {
	for _, tc := range []struct {
		err     error
		text    string
		reports int
	}{
		{upload.ErrStageAttemptSuperseded, "stage_attempt_superseded: earlier attempt", 0},
		{upload.ErrStageAttemptRequired, "stage_attempt_required: update the runner", 1},
	} {
		fu := newFakeUploader(t)
		fu.planErr = fmt.Errorf("%w: %s", tc.err, tc.text)
		code, log := runFetchedPlan(t, fu)
		if code != exitFailure || len(fu.runnerFailures()) != tc.reports || !strings.Contains(log, tc.text) {
			t.Errorf("%v: run = %d, reports = %d, want a failure, %d reports and the text in the log:\n%s", tc.err, code, len(fu.runnerFailures()), tc.reports, log)
		}
	}
}

// The host reads the reason of a refused start from this line.
func TestRun_RefusedPromptIsLogged(t *testing.T) {
	fu := newFakeUploader(t)
	fu.promptErr = fmt.Errorf("%w: stage_attempt_required: update the runner", upload.ErrStageAttemptRequired)
	code, log := runFetchedPlan(t, fu)
	if code != exitFailure || !strings.Contains(log, `"event":"runner_failed","reason":"fetch_prompt"`) || !strings.Contains(log, "stage_attempt_required: update the runner") {
		t.Errorf("run = %d:\n%s", code, log)
	}
}
