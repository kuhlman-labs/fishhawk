package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/plan"
	"github.com/kuhlman-labs/fishhawk/backend/internal/prompt"
	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
)

// passedWordRe is a word-boundary, case-insensitive match for "passed" (#2458
// binding condition 2): it must trip on "Passed" but NOT on "surpassed" or
// "passed_criteria" (the underscore is a \w char, so no boundary follows "d").
var passedWordRe = regexp.MustCompile(`(?i)\bpassed\b`)

// --- helpers ---

// withFakeRunner swaps in a fake fishhawk-runner subprocess. The
// caller supplies a shell snippet that becomes the runner's body.
// Mirrors the CLI's runner_test.go pattern.
func withFakeRunner(t *testing.T, shellBody string) {
	t.Helper()
	origCmd := runStageCommand
	origLook := runStageLookPath
	runStageCommand = func(_ string, args ...string) *exec.Cmd {
		// Append the runner argv after a sentinel so the test body
		// can inspect $@ if it wants.
		cmd := exec.Command("sh", "-c", shellBody, "--")
		cmd.Args = append(cmd.Args, args...)
		return cmd
	}
	runStageLookPath = func(_ string) (string, error) { return "/fake/fishhawk-runner", nil }
	t.Cleanup(func() {
		runStageCommand = origCmd
		runStageLookPath = origLook
	})
}

// withFakeRunnerMissing makes the runner binary appear absent.
func withFakeRunnerMissing(t *testing.T) {
	t.Helper()
	orig := runStageLookPath
	runStageLookPath = func(_ string) (string, error) { return "", exec.ErrNotFound }
	t.Cleanup(func() { runStageLookPath = orig })
}

// withFakeExecutable stubs runStageExecutable to return a fake fishhawk-mcp
// path inside dir. When withSibling is true, it also creates a fishhawk-runner
// file in dir so the sibling-binary probe (os.Stat) succeeds.
func withFakeExecutable(t *testing.T, dir string, withSibling bool) {
	t.Helper()
	if withSibling {
		f, err := os.Create(filepath.Join(dir, "fishhawk-runner"))
		if err != nil {
			t.Fatalf("create fake fishhawk-runner sibling: %v", err)
		}
		f.Close()
	}
	orig := runStageExecutable
	fakeExe := filepath.Join(dir, "fishhawk-mcp")
	runStageExecutable = func() (string, error) { return fakeExe, nil }
	t.Cleanup(func() { runStageExecutable = orig })
}

// withFakeGitRemote stubs the origin-detect helper.
func withFakeGitRemote(t *testing.T, url string, err error) {
	t.Helper()
	orig := runStageGitRemoteOriginURL
	runStageGitRemoteOriginURL = func(_ string) (string, error) {
		return url, err
	}
	t.Cleanup(func() { runStageGitRemoteOriginURL = orig })
}

// withShortGrace lets the cancellation test exercise the SIGKILL
// escalation path without waiting 30s. Restored on test exit.
func withShortGrace(t *testing.T, d time.Duration) {
	t.Helper()
	orig := runStageGracePeriod
	runStageGracePeriod = d
	t.Cleanup(func() { runStageGracePeriod = orig })
}

// seedStage seeds a single fake-backend "plan" stage so the post-run
// fetch populates StageState in the tool output. Thin wrapper over
// seedStageOfType for the common plan case.
func seedStage(fb *fakeBackend, runID, stageID uuid.UUID, state string) {
	seedStageOfType(fb, runID, stageID, "plan", state)
}

// seedStageOfType seeds a single fake-backend stage of the given type.
// stage_id is now resolved tool-side from (run_id, stage type), so the
// seeded stage's Type must match the input's Stage for resolution to
// succeed.
func seedStageOfType(fb *fakeBackend, runID, stageID uuid.UUID, stageType, state string) {
	fb.mu.Lock()
	defer fb.mu.Unlock()
	fb.stagesByRun[runID] = []Stage{{ID: stageID.String(), RunID: runID.String(), State: state, Type: stageType}}
}

// seedStages seeds an arbitrary set of stages on a run. Used by the
// resolution tests (absent / ambiguous / multi-type cases).
func seedStages(fb *fakeBackend, runID uuid.UUID, stages ...Stage) {
	fb.mu.Lock()
	defer fb.mu.Unlock()
	fb.stagesByRun[runID] = stages
}

// settleOnLaunch keeps the requested snapshot out of resolution and the
// guard. Let the shared marker handler advance the park to dispatched.
// Install the snapshot at the command seam, before the post-exit reads.
func settleOnLaunch(t *testing.T, fb *fakeBackend, runID, stageID uuid.UUID, state string) {
	t.Helper()
	fb.mu.Lock()
	defer fb.mu.Unlock()
	for i := range fb.stagesByRun[runID] {
		stage := &fb.stagesByRun[runID][i]
		if stage.ID != stageID.String() {
			continue
		}
		settled := *stage
		settled.State = state
		stage.State = "pending"
		stage.FailureCategory, stage.FailureReason, stage.EndedAt = nil, nil, nil
		original := runStageCommand
		runStageCommand = func(binary string, args ...string) *exec.Cmd {
			fb.mu.Lock()
			if stage.State != "dispatched" || fb.hostDispatchCalledByID[stageID] != 1 {
				t.Errorf("expected one admission before launch, got %s after %d markers", stage.State, fb.hostDispatchCalledByID[stageID])
			}
			*stage = settled
			fb.mu.Unlock()
			return original(binary, args...)
		}
		t.Cleanup(func() { runStageCommand = original })
		return
	}
	t.Fatalf("missing fixture stage %s", stageID)
}

// TestRunStage_HostDispatchMarkerFails_NoSpawn pins the #1912 fail-closed
// contract (plan test c): when the host-dispatch marker call 4xxes, blocking
// fishhawk_run_stage returns a tool error and spawns NO runner.
func TestRunStage_HostDispatchMarkerFails_NoSpawn(t *testing.T) {
	checkManualMarkerFailure(t, "fishhawk_run_stage")
}

// --- input validation ---

// TestRunStage_RequiresRunWorkflowStage asserts the three remaining
// required inputs. stage_id is now optional (resolved tool-side from
// (run_id, stage type)), so its absence is no longer a "required"
// error — see TestRunStage_ResolvesStageIDWhenOmitted and the
// absent/ambiguous resolution tests for that path.
func TestRunStage_RequiresRunWorkflowStage(t *testing.T) {
	_, srv := newFakeBackend(t)
	r := newResolver(srv, nil)
	withFakeRunner(t, "exit 0")

	cases := []struct {
		name string
		in   RunStageInput
	}{
		{"missing run_id", RunStageInput{StageID: uuid.NewString(), Workflow: "w", Stage: "plan"}},
		{"missing workflow", RunStageInput{RunID: uuid.NewString(), StageID: uuid.NewString(), Stage: "plan"}},
		{"missing stage", RunStageInput{RunID: uuid.NewString(), StageID: uuid.NewString(), Workflow: "w"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := r.runStage(context.Background(), nil, tc.in)
			if err == nil {
				t.Fatal("expected validation error")
			}
			if !strings.Contains(err.Error(), "required") {
				t.Errorf("err should say 'required': %v", err)
			}
		})
	}
}

func TestRunStage_InvalidRunUUIDFails(t *testing.T) {
	_, srv := newFakeBackend(t)
	r := newResolver(srv, nil)
	withFakeRunner(t, "exit 0")

	_, _, err := r.runStage(context.Background(), nil, RunStageInput{
		RunID:    "not-a-uuid",
		StageID:  uuid.NewString(),
		Workflow: "w",
		Stage:    "plan",
	})
	if err == nil || !strings.Contains(err.Error(), "run_id") {
		t.Fatalf("expected run_id UUID error, got %v", err)
	}
}

// --- stage_id resolution (#602) ---

// captureArgv swaps in a runStageCommand fake that records the runner
// argv and exits 0, plus a LookPath stub. Returns a pointer to the
// captured slice.
func captureArgv(t *testing.T) *[]string {
	t.Helper()
	captured := new([]string)
	origCmd := runStageCommand
	origLook := runStageLookPath
	runStageCommand = func(_ string, args ...string) *exec.Cmd {
		*captured = args
		return exec.Command("sh", "-c", "exit 0")
	}
	runStageLookPath = func(_ string) (string, error) { return "/fake/fishhawk-runner", nil }
	t.Cleanup(func() {
		runStageCommand = origCmd
		runStageLookPath = origLook
	})
	return captured
}

// TestRunStage_ResolvesStageIDWhenOmitted verifies step 6a: when
// stage_id is omitted, it resolves from (run_id, stage type) and the
// composed argv carries the resolved --stage-id.
func TestRunStage_ResolvesStageIDWhenOmitted(t *testing.T) {
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)
	argv := captureArgv(t)

	runID := uuid.New()
	planStage := uuid.New()
	implStage := uuid.New()
	seedStages(fb, runID,
		Stage{ID: planStage.String(), RunID: runID.String(), Type: "plan", State: "succeeded"},
		Stage{ID: implStage.String(), RunID: runID.String(), Type: "implement", State: "pending"},
	)

	_, _, err := r.runStage(context.Background(), nil, RunStageInput{
		RunID:      runID.String(),
		Workflow:   "w",
		Stage:      "implement",
		GitHubRepo: "x/y",
	})
	if err != nil {
		t.Fatalf("runStage: %v", err)
	}
	if !strings.Contains(strings.Join(*argv, " "), "--stage-id "+implStage.String()) {
		t.Errorf("argv should carry the resolved implement stage id %s\nfull: %v", implStage, *argv)
	}
}

// TestRunStage_BlocksSiblingInFlight proves the sibling-in-flight guard (#1872)
// is wired into the synchronous run_stage path too: a run_stage while a sibling
// stage is running must return a non-nil error AND spawn ZERO runners.
func TestRunStage_BlocksSiblingInFlight(t *testing.T) {
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)

	spawned := 0
	origCmd := runStageCommand
	runStageCommand = func(_ string, _ ...string) *exec.Cmd {
		spawned++
		return exec.Command("sh", "-c", "exit 0")
	}
	runStageLookPath = func(_ string) (string, error) { return "/fake/fishhawk-runner", nil }
	t.Cleanup(func() { runStageCommand = origCmd })

	runID := uuid.New()
	implID := uuid.NewString()
	acceptanceID := uuid.NewString()
	seedStages(fb, runID,
		Stage{ID: implID, RunID: runID.String(), Type: "implement", State: "running"},
		Stage{ID: acceptanceID, RunID: runID.String(), Type: "acceptance", State: "pending"},
	)

	_, _, err := r.runStage(context.Background(), nil, RunStageInput{
		RunID:      runID.String(),
		Workflow:   "feature_change",
		Stage:      "acceptance",
		GitHubRepo: "x/y",
	})
	if err == nil {
		t.Fatal("expected a pre-dispatch block when a sibling stage is running")
	}
	if !strings.Contains(err.Error(), "implement") {
		t.Errorf("block error should name the in-flight sibling: %v", err)
	}
	if spawned != 0 {
		t.Errorf("a blocked run_stage must spawn ZERO runners, got %d", spawned)
	}
}

// TestRunStage_AbsentStageTypeErrors verifies step 6b: a stage type
// not present in the run errors, naming the available stage types.
func TestRunStage_AbsentStageTypeErrors(t *testing.T) {
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)
	withFakeRunner(t, "exit 0")

	runID := uuid.New()
	seedStages(fb, runID,
		Stage{ID: uuid.NewString(), RunID: runID.String(), Type: "plan", State: "succeeded"},
	)

	_, _, err := r.runStage(context.Background(), nil, RunStageInput{
		RunID:      runID.String(),
		Workflow:   "w",
		Stage:      "implement",
		GitHubRepo: "x/y",
	})
	if err == nil {
		t.Fatal("expected stage-not-found error")
	}
	if !strings.Contains(err.Error(), "not found") || !strings.Contains(err.Error(), "plan") {
		t.Errorf("err should say the type is not found and name available types (plan): %v", err)
	}
}

// TestRunStage_AmbiguousStageTypeErrors verifies step 6c: two stages
// of the same type with no explicit stage_id errors, naming the
// duplicate ids rather than picking one.
func TestRunStage_AmbiguousStageTypeErrors(t *testing.T) {
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)
	withFakeRunner(t, "exit 0")

	runID := uuid.New()
	dup1 := uuid.NewString()
	dup2 := uuid.NewString()
	seedStages(fb, runID,
		Stage{ID: dup1, RunID: runID.String(), Type: "implement", State: "running"},
		Stage{ID: dup2, RunID: runID.String(), Type: "implement", State: "running"},
	)

	_, _, err := r.runStage(context.Background(), nil, RunStageInput{
		RunID:      runID.String(),
		Workflow:   "w",
		Stage:      "implement",
		GitHubRepo: "x/y",
	})
	if err == nil {
		t.Fatal("expected ambiguous-stage error")
	}
	if !strings.Contains(err.Error(), "ambiguous") {
		t.Errorf("err should say ambiguous: %v", err)
	}
	if !strings.Contains(err.Error(), dup1) || !strings.Contains(err.Error(), dup2) {
		t.Errorf("err should name both duplicate ids %s, %s: %v", dup1, dup2, err)
	}
}

// TestRunStage_ExplicitStageIDDisagreesErrors verifies step 6d: an
// explicit stage_id that is not a stage of the requested type errors.
func TestRunStage_ExplicitStageIDDisagreesErrors(t *testing.T) {
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)
	withFakeRunner(t, "exit 0")

	runID := uuid.New()
	planStage := uuid.New()
	implStage := uuid.New()
	seedStages(fb, runID,
		Stage{ID: planStage.String(), RunID: runID.String(), Type: "plan", State: "succeeded"},
		Stage{ID: implStage.String(), RunID: runID.String(), Type: "implement", State: "pending"},
	)

	// Pass the plan stage id but ask to run the implement stage.
	_, _, err := r.runStage(context.Background(), nil, RunStageInput{
		RunID:      runID.String(),
		StageID:    planStage.String(),
		Workflow:   "w",
		Stage:      "implement",
		GitHubRepo: "x/y",
	})
	if err == nil {
		t.Fatal("expected disagreement error")
	}
	if !strings.Contains(err.Error(), "does not match") || !strings.Contains(err.Error(), planStage.String()) {
		t.Errorf("err should say the explicit id does not match the requested type: %v", err)
	}
}

// TestRunStage_ExplicitStageIDAgreesWorks verifies step 6e
// (back-compat): an explicit stage_id that matches the resolved type
// still works and flows into the argv.
func TestRunStage_ExplicitStageIDAgreesWorks(t *testing.T) {
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)
	argv := captureArgv(t)

	runID := uuid.New()
	planStage := uuid.New()
	implStage := uuid.New()
	seedStages(fb, runID,
		Stage{ID: planStage.String(), RunID: runID.String(), Type: "plan", State: "succeeded"},
		Stage{ID: implStage.String(), RunID: runID.String(), Type: "implement", State: "pending"},
	)

	_, _, err := r.runStage(context.Background(), nil, RunStageInput{
		RunID:      runID.String(),
		StageID:    implStage.String(),
		Workflow:   "w",
		Stage:      "implement",
		GitHubRepo: "x/y",
	})
	if err != nil {
		t.Fatalf("runStage: %v", err)
	}
	if !strings.Contains(strings.Join(*argv, " "), "--stage-id "+implStage.String()) {
		t.Errorf("argv should carry the agreed explicit stage id %s\nfull: %v", implStage, *argv)
	}
}

// --- binary resolution ---

func TestRunStage_MissingBinaryReturnsCleanError(t *testing.T) {
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)
	withFakeRunnerMissing(t)
	// os.Executable sibling probe must also fail so we reach the error rung.
	withFakeExecutable(t, t.TempDir(), false /* no sibling */)

	// Seed a matching stage so stage resolution passes and we reach the
	// binary-resolution error rung this test is about.
	runID := uuid.New()
	stageID := uuid.New()
	seedStage(fb, runID, stageID, "awaiting_approval")

	_, _, err := r.runStage(context.Background(), nil, RunStageInput{
		RunID:    runID.String(),
		StageID:  stageID.String(),
		Workflow: "w",
		Stage:    "plan",
	})
	if err == nil {
		t.Fatal("expected missing-binary error")
	}
	if !strings.Contains(err.Error(), "fishhawk-runner not on PATH") {
		t.Errorf("err should mention PATH: %v", err)
	}
}

// TestRunStage_RunnerBinaryInputWins verifies rung (a): a runner_binary in
// the input beats env, sibling, and PATH.
func TestRunStage_RunnerBinaryInputWins(t *testing.T) {
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, map[string]string{
		"FISHHAWK_RUNNER_BIN": "/from/env/fishhawk-runner",
	})
	withFakeExecutable(t, t.TempDir(), true /* sibling present — must be ignored */)
	origLook := runStageLookPath
	runStageLookPath = func(_ string) (string, error) { return "/from/path/fishhawk-runner", nil }
	t.Cleanup(func() { runStageLookPath = origLook })

	var capturedBinary string
	origCmd := runStageCommand
	runStageCommand = func(name string, _ ...string) *exec.Cmd {
		capturedBinary = name
		return exec.Command("sh", "-c", "exit 0")
	}
	t.Cleanup(func() { runStageCommand = origCmd })

	runID := uuid.New()
	stageID := uuid.New()
	seedStage(fb, runID, stageID, "pending")
	settleOnLaunch(t, fb, runID, stageID, "succeeded")

	_, _, err := r.runStage(context.Background(), nil, RunStageInput{
		RunID:        runID.String(),
		StageID:      stageID.String(),
		Workflow:     "w",
		Stage:        "plan",
		GitHubRepo:   "x/y",
		RunnerBinary: "/explicit/fishhawk-runner",
	})
	if err != nil {
		t.Fatalf("runStage: %v", err)
	}
	if capturedBinary != "/explicit/fishhawk-runner" {
		t.Errorf("binary = %q, want /explicit/fishhawk-runner (input rung)", capturedBinary)
	}
}

// TestRunStage_ExecutableSiblingFallback verifies rung (c): when input and env
// are empty but fishhawk-runner lives beside fishhawk-mcp, the sibling path is
// used even when PATH lookup would fail.
func TestRunStage_ExecutableSiblingFallback(t *testing.T) {
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)

	dir := t.TempDir()
	withFakeExecutable(t, dir, true /* sibling present */)
	withFakeRunnerMissing(t) // PATH lookup fails — sibling must win

	var capturedBinary string
	origCmd := runStageCommand
	runStageCommand = func(name string, _ ...string) *exec.Cmd {
		capturedBinary = name
		return exec.Command("sh", "-c", "exit 0")
	}
	t.Cleanup(func() { runStageCommand = origCmd })

	runID := uuid.New()
	stageID := uuid.New()
	seedStage(fb, runID, stageID, "pending")
	settleOnLaunch(t, fb, runID, stageID, "succeeded")

	_, _, err := r.runStage(context.Background(), nil, RunStageInput{
		RunID:      runID.String(),
		StageID:    stageID.String(),
		Workflow:   "w",
		Stage:      "plan",
		GitHubRepo: "x/y",
	})
	if err != nil {
		t.Fatalf("runStage: %v", err)
	}
	want := filepath.Join(dir, "fishhawk-runner")
	if capturedBinary != want {
		t.Errorf("binary = %q, want sibling %q", capturedBinary, want)
	}
}

// TestRunStage_PathFallback verifies rung (d): when input, env, and sibling
// are all absent, the PATH lookup result is used.
func TestRunStage_PathFallback(t *testing.T) {
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)

	// Sibling absent so the os.Executable rung falls through.
	withFakeExecutable(t, t.TempDir(), false /* no sibling */)

	var capturedBinary string
	origCmd := runStageCommand
	origLook := runStageLookPath
	runStageCommand = func(name string, _ ...string) *exec.Cmd {
		capturedBinary = name
		return exec.Command("sh", "-c", "exit 0")
	}
	runStageLookPath = func(_ string) (string, error) { return "/from/path/fishhawk-runner", nil }
	t.Cleanup(func() {
		runStageCommand = origCmd
		runStageLookPath = origLook
	})

	runID := uuid.New()
	stageID := uuid.New()
	seedStage(fb, runID, stageID, "pending")
	settleOnLaunch(t, fb, runID, stageID, "succeeded")

	_, _, err := r.runStage(context.Background(), nil, RunStageInput{
		RunID:      runID.String(),
		StageID:    stageID.String(),
		Workflow:   "w",
		Stage:      "plan",
		GitHubRepo: "x/y",
	})
	if err != nil {
		t.Fatalf("runStage: %v", err)
	}
	if capturedBinary != "/from/path/fishhawk-runner" {
		t.Errorf("binary = %q, want /from/path/fishhawk-runner (PATH rung)", capturedBinary)
	}
}

func TestRunStage_EnvOverridesLookPath(t *testing.T) {
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, map[string]string{
		"FISHHAWK_RUNNER_BIN": "/from/env/fishhawk-runner",
	})
	origLook := runStageLookPath
	runStageLookPath = func(_ string) (string, error) { return "/from/path/fishhawk-runner", nil }
	t.Cleanup(func() { runStageLookPath = origLook })

	var capturedBinary string
	origCmd := runStageCommand
	runStageCommand = func(name string, _ ...string) *exec.Cmd {
		capturedBinary = name
		return exec.Command("sh", "-c", "exit 0")
	}
	t.Cleanup(func() { runStageCommand = origCmd })

	runID := uuid.New()
	stageID := uuid.New()
	seedStage(fb, runID, stageID, "pending")
	settleOnLaunch(t, fb, runID, stageID, "succeeded")

	_, _, err := r.runStage(context.Background(), nil, RunStageInput{
		RunID:      runID.String(),
		StageID:    stageID.String(),
		Workflow:   "w",
		Stage:      "plan",
		GitHubRepo: "x/y",
	})
	if err != nil {
		t.Fatalf("runStage: %v", err)
	}
	if capturedBinary != "/from/env/fishhawk-runner" {
		t.Errorf("binary = %q, want env override", capturedBinary)
	}
}

// --- argv composition ---

func TestRunStage_ArgvComposition_PlanStage(t *testing.T) {
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)

	var capturedArgs []string
	origCmd := runStageCommand
	runStageCommand = func(_ string, args ...string) *exec.Cmd {
		capturedArgs = args
		return exec.Command("sh", "-c", "exit 0")
	}
	runStageLookPath = func(_ string) (string, error) { return "/fake/fishhawk-runner", nil }
	t.Cleanup(func() {
		runStageCommand = origCmd
		runStageLookPath = exec.LookPath
	})

	runID := uuid.New()
	stageID := uuid.New()
	seedStage(fb, runID, stageID, "pending")
	settleOnLaunch(t, fb, runID, stageID, "awaiting_approval")

	_, _, err := r.runStage(context.Background(), nil, RunStageInput{
		RunID:      runID.String(),
		StageID:    stageID.String(),
		Workflow:   "feature_change",
		Stage:      "plan",
		WorkingDir: "/tmp/checkout",
		GitHubRepo: "x/y",
		// Explicit false: this test asserts --no-pr composes. The
		// MCP default flipped to true (ADR-031), so omitting the field
		// would now drop --no-pr.
		PushAndOpenPR: boolPtr(false),
	})
	if err != nil {
		t.Fatalf("runStage: %v", err)
	}

	joined := strings.Join(capturedArgs, " ")
	for _, want := range []string{
		"--run-id " + runID.String(),
		"--stage-id " + stageID.String(),
		"--workflow feature_change",
		"--stage plan",
		"--working-dir /tmp/checkout",
		"--fetch-prompt",
		"--upload-trace",
		// Run/stage-keyed plan handoff (#4067): the exact literal the
		// backend prompt renders for this stage, never the shared fixed path.
		"--plan-out /tmp/fishhawk-plan-" + runID.String() + "-" + stageID.String() + ".json",
		"--github-repo x/y",
		"--base-branch main",
		"--no-pr",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("argv missing %q\nfull: %s", want, joined)
		}
	}
	if strings.Contains(joined, "--plan-out /tmp/fishhawk-plan.json") {
		t.Errorf("plan stage must not pass the shared legacy --plan-out (#4067)\nfull: %s", joined)
	}
	// Plan stages produce no diff, so --check-base-ref must be omitted.
	if strings.Contains(joined, "--check-base-ref") {
		t.Errorf("plan stage should not include --check-base-ref\nfull: %s", joined)
	}
}

func TestRunStage_ArgvComposition_ImplementStageNoPlanOut(t *testing.T) {
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)

	var capturedArgs []string
	origCmd := runStageCommand
	runStageCommand = func(_ string, args ...string) *exec.Cmd {
		capturedArgs = args
		return exec.Command("sh", "-c", "exit 0")
	}
	runStageLookPath = func(_ string) (string, error) { return "/fake/fishhawk-runner", nil }
	t.Cleanup(func() {
		runStageCommand = origCmd
		runStageLookPath = exec.LookPath
	})

	runID := uuid.New()
	stageID := uuid.New()
	seedStageOfType(fb, runID, stageID, "implement", "pending")
	settleOnLaunch(t, fb, runID, stageID, "succeeded")

	_, _, err := r.runStage(context.Background(), nil, RunStageInput{
		RunID:      runID.String(),
		StageID:    stageID.String(),
		Workflow:   "feature_change",
		Stage:      "implement",
		GitHubRepo: "x/y",
	})
	if err != nil {
		t.Fatalf("runStage: %v", err)
	}
	joined := strings.Join(capturedArgs, " ")
	if strings.Contains(joined, "--plan-out") {
		t.Errorf("implement stage should not include --plan-out: %v", capturedArgs)
	}
	// Implement stages must carry --check-base-ref so the runner emits
	// the git_diff event (backend policy_evaluated + implement-review).
	if !strings.Contains(joined, "--check-base-ref main") {
		t.Errorf("implement stage missing --check-base-ref main\nfull: %s", joined)
	}
}

func TestRunStage_PushAndOpenPR_DropsNoPRFlag(t *testing.T) {
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)

	var capturedArgs []string
	origCmd := runStageCommand
	runStageCommand = func(_ string, args ...string) *exec.Cmd {
		capturedArgs = args
		return exec.Command("sh", "-c", "exit 0")
	}
	runStageLookPath = func(_ string) (string, error) { return "/fake/fishhawk-runner", nil }
	t.Cleanup(func() {
		runStageCommand = origCmd
		runStageLookPath = exec.LookPath
	})

	runID := uuid.New()
	stageID := uuid.New()
	seedStageOfType(fb, runID, stageID, "implement", "pending")
	settleOnLaunch(t, fb, runID, stageID, "succeeded")

	_, _, err := r.runStage(context.Background(), nil, RunStageInput{
		RunID:         runID.String(),
		StageID:       stageID.String(),
		Workflow:      "feature_change",
		Stage:         "implement",
		GitHubRepo:    "x/y",
		PushAndOpenPR: boolPtr(true),
	})
	if err != nil {
		t.Fatalf("runStage: %v", err)
	}
	if strings.Contains(strings.Join(capturedArgs, " "), "--no-pr") {
		t.Errorf("--no-pr should be absent when push_and_open_pr=true: %v", capturedArgs)
	}
}

// boolPtr returns a pointer to b. The fishhawk_run_stage input's
// push_and_open_pr is *bool (ADR-031) so a test can express omitted
// (nil), explicit true, and explicit false distinctly.
func boolPtr(b bool) *bool { return &b }

func TestRunStage_PushAndOpenPR_OmittedDefaultsTrue(t *testing.T) {
	// ADR-031 Phase 1: the MCP-driven local loop defaults
	// push_and_open_pr to true so every run carries a pull_request_url.
	// An omitted field (nil) must drop --no-pr.
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)

	var capturedArgs []string
	origCmd := runStageCommand
	runStageCommand = func(_ string, args ...string) *exec.Cmd {
		capturedArgs = args
		return exec.Command("sh", "-c", "exit 0")
	}
	runStageLookPath = func(_ string) (string, error) { return "/fake/fishhawk-runner", nil }
	t.Cleanup(func() {
		runStageCommand = origCmd
		runStageLookPath = exec.LookPath
	})

	runID := uuid.New()
	stageID := uuid.New()
	seedStageOfType(fb, runID, stageID, "implement", "pending")
	settleOnLaunch(t, fb, runID, stageID, "succeeded")

	_, _, err := r.runStage(context.Background(), nil, RunStageInput{
		RunID:      runID.String(),
		StageID:    stageID.String(),
		Workflow:   "feature_change",
		Stage:      "implement",
		GitHubRepo: "x/y",
		// PushAndOpenPR omitted (nil) -> resolves to true.
	})
	if err != nil {
		t.Fatalf("runStage: %v", err)
	}
	if strings.Contains(strings.Join(capturedArgs, " "), "--no-pr") {
		t.Errorf("--no-pr should be absent when push_and_open_pr is omitted (defaults true): %v", capturedArgs)
	}
}

func TestRunStage_PushAndOpenPR_ExplicitFalseKeepsNoPR(t *testing.T) {
	// An explicit false is honored (commit-yourself flow): --no-pr
	// must compose even though the default is now true.
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)

	var capturedArgs []string
	origCmd := runStageCommand
	runStageCommand = func(_ string, args ...string) *exec.Cmd {
		capturedArgs = args
		return exec.Command("sh", "-c", "exit 0")
	}
	runStageLookPath = func(_ string) (string, error) { return "/fake/fishhawk-runner", nil }
	t.Cleanup(func() {
		runStageCommand = origCmd
		runStageLookPath = exec.LookPath
	})

	runID := uuid.New()
	stageID := uuid.New()
	seedStageOfType(fb, runID, stageID, "implement", "pending")
	settleOnLaunch(t, fb, runID, stageID, "succeeded")

	_, _, err := r.runStage(context.Background(), nil, RunStageInput{
		RunID:         runID.String(),
		StageID:       stageID.String(),
		Workflow:      "feature_change",
		Stage:         "implement",
		GitHubRepo:    "x/y",
		PushAndOpenPR: boolPtr(false),
	})
	if err != nil {
		t.Fatalf("runStage: %v", err)
	}
	if !strings.Contains(strings.Join(capturedArgs, " "), "--no-pr") {
		t.Errorf("--no-pr should be present when push_and_open_pr is explicitly false: %v", capturedArgs)
	}
}

// --- github repo resolution ---

func TestRunStage_GitHubRepoAutoDetectWhenEmpty(t *testing.T) {
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)
	withFakeGitRemote(t, "git@github.com:owner/name.git", nil)

	var capturedArgs []string
	origCmd := runStageCommand
	runStageCommand = func(_ string, args ...string) *exec.Cmd {
		capturedArgs = args
		return exec.Command("sh", "-c", "exit 0")
	}
	runStageLookPath = func(_ string) (string, error) { return "/fake/fishhawk-runner", nil }
	t.Cleanup(func() {
		runStageCommand = origCmd
		runStageLookPath = exec.LookPath
	})

	runID := uuid.New()
	stageID := uuid.New()
	seedStage(fb, runID, stageID, "pending")
	settleOnLaunch(t, fb, runID, stageID, "succeeded")

	_, _, err := r.runStage(context.Background(), nil, RunStageInput{
		RunID:    runID.String(),
		StageID:  stageID.String(),
		Workflow: "w",
		Stage:    "plan",
	})
	if err != nil {
		t.Fatalf("runStage: %v", err)
	}
	if !strings.Contains(strings.Join(capturedArgs, " "), "--github-repo owner/name") {
		t.Errorf("auto-detected repo not in argv: %v", capturedArgs)
	}
}

func TestRunStage_GitHubRepoAutoDetectFails_WarnsWithoutPush(t *testing.T) {
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)
	withFakeGitRemote(t, "", errors.New("not in a git repo"))
	withFakeRunner(t, "exit 0")

	runID := uuid.New()
	stageID := uuid.New()
	seedStage(fb, runID, stageID, "pending")
	settleOnLaunch(t, fb, runID, stageID, "succeeded")

	_, out, err := r.runStage(context.Background(), nil, RunStageInput{
		RunID:    runID.String(),
		StageID:  stageID.String(),
		Workflow: "w",
		Stage:    "plan",
		// Explicit false: a missing repo is only a soft warning when
		// the run won't push. The MCP default flipped to true
		// (ADR-031), under which a repo-detect failure is a hard error.
		PushAndOpenPR: boolPtr(false),
	})
	if err != nil {
		t.Fatalf("runStage: %v", err)
	}
	if len(out.Warnings) == 0 {
		t.Error("expected a warning about auto-detect")
	}
}

func TestRunStage_GitHubRepoAutoDetectFails_WithPushErrors(t *testing.T) {
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)
	withFakeGitRemote(t, "", errors.New("nope"))
	withFakeRunner(t, "exit 0")

	// Seed a matching implement stage so stage resolution passes and the
	// test reaches the github_repo auto-detect failure it actually
	// exercises (resolveStageID runs before the github_repo check).
	runID := uuid.New()
	stageID := uuid.New()
	seedStageOfType(fb, runID, stageID, "implement", "pending")

	_, _, err := r.runStage(context.Background(), nil, RunStageInput{
		RunID:         runID.String(),
		StageID:       stageID.String(),
		Workflow:      "w",
		Stage:         "implement",
		PushAndOpenPR: boolPtr(true),
	})
	if err == nil || !strings.Contains(err.Error(), "github_repo") {
		t.Fatalf("expected github_repo error, got %v", err)
	}
}

// TestRunStage_PopulatesStageWaitStatus asserts RunStageOutput.StageWaitStatus
// is populated from the post-run stage fetch (#879/#880): a synchronous return
// on a succeeded stage records the terminal status on the handle and omits the
// poll interval.
func TestRunStage_PopulatesStageWaitStatus(t *testing.T) {
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)
	withFakeRunner(t, "exit 0")

	runID := uuid.New()
	stageID := uuid.New()
	seedStage(fb, runID, stageID, "pending")
	settleOnLaunch(t, fb, runID, stageID, "succeeded")

	_, out, err := r.runStage(context.Background(), nil, RunStageInput{
		RunID:         runID.String(),
		StageID:       stageID.String(),
		Workflow:      "w",
		Stage:         "plan",
		PushAndOpenPR: boolPtr(false),
	})
	if err != nil {
		t.Fatalf("runStage: %v", err)
	}
	if out.StageWaitStatus == nil {
		t.Fatal("StageWaitStatus is nil; expected it populated from the post-run fetch")
	}
	if out.StageWaitStatus.Stage != "plan" {
		t.Errorf("StageWaitStatus.Stage = %q, want plan", out.StageWaitStatus.Stage)
	}
	if out.StageWaitStatus.Status != "succeeded" {
		t.Errorf("StageWaitStatus.Status = %q, want succeeded", out.StageWaitStatus.Status)
	}
	if out.StageWaitStatus.PollIntervalSeconds != 0 {
		t.Errorf("StageWaitStatus.PollIntervalSeconds = %d, want 0 (terminal stage omits it)", out.StageWaitStatus.PollIntervalSeconds)
	}
}

// --- JSONL accumulation ---

func TestRunStage_JSONLAccumulation_OrderPreserved(t *testing.T) {
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)
	withFakeRunner(t, `printf '%s\n' '{"kind":"runner_started"}' '{"kind":"signing_key_issued"}' '{"kind":"trace_uploaded"}' >&2`)

	runID := uuid.New()
	stageID := uuid.New()
	seedStage(fb, runID, stageID, "pending")
	settleOnLaunch(t, fb, runID, stageID, "succeeded")

	_, out, err := r.runStage(context.Background(), nil, RunStageInput{
		RunID:      runID.String(),
		StageID:    stageID.String(),
		Workflow:   "w",
		Stage:      "plan",
		GitHubRepo: "x/y",
	})
	if err != nil {
		t.Fatalf("runStage: %v", err)
	}
	if len(out.Events) != 3 {
		t.Fatalf("events = %d, want 3 (got %+v)", len(out.Events), out.Events)
	}
	kinds := []string{}
	for _, ev := range out.Events {
		m, ok := ev.Payload.(map[string]any)
		if !ok {
			t.Fatalf("event payload not an object: %T", ev.Payload)
		}
		kinds = append(kinds, m["kind"].(string))
	}
	want := []string{"runner_started", "signing_key_issued", "trace_uploaded"}
	for i, k := range kinds {
		if k != want[i] {
			t.Errorf("event[%d] kind = %q, want %q", i, k, want[i])
		}
	}
	if out.StageState != "succeeded" {
		t.Errorf("StageState = %q, want succeeded", out.StageState)
	}
}

func TestRunStage_NonJSONLineWarns(t *testing.T) {
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)
	withFakeRunner(t, `printf '%s\n' 'Running plan stage...' '{"kind":"runner_started"}' >&2`)

	runID := uuid.New()
	stageID := uuid.New()
	seedStage(fb, runID, stageID, "pending")
	settleOnLaunch(t, fb, runID, stageID, "succeeded")

	_, out, err := r.runStage(context.Background(), nil, RunStageInput{
		RunID:      runID.String(),
		StageID:    stageID.String(),
		Workflow:   "w",
		Stage:      "plan",
		GitHubRepo: "x/y",
	})
	if err != nil {
		t.Fatalf("runStage: %v", err)
	}
	if len(out.Events) != 1 {
		t.Errorf("events = %d, want 1 (the JSON line)", len(out.Events))
	}
	found := false
	for _, w := range out.Warnings {
		if strings.Contains(w, "Running plan stage") {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("non-JSON line should be in warnings: %+v", out.Warnings)
	}
}

// --- exit code propagation ---

func TestRunStage_NonZeroExitPropagated(t *testing.T) {
	for _, state := range []string{"failed", "dispatched", "running"} {
		t.Run(state, func(t *testing.T) {
			fb, srv := newFakeBackend(t)
			r := newResolver(srv, nil)
			withFakeRunner(t, `printf '%s\n' '{"kind":"runner_started"}' >&2; exit 7`)

			runID := uuid.New()
			stageID := uuid.New()
			seedStage(fb, runID, stageID, "pending")
			if state != "dispatched" {
				settleOnLaunch(t, fb, runID, stageID, state)
			}
			_, out, err := r.runStage(context.Background(), nil, RunStageInput{
				RunID:      runID.String(),
				StageID:    stageID.String(),
				Workflow:   "w",
				Stage:      "plan",
				GitHubRepo: "x/y",
			})
			if err != nil {
				t.Fatalf("runStage: %v (a non-zero exit is a successful tool call with ExitCode set)", err)
			}
			if out.ExitCode != 7 {
				t.Errorf("ExitCode = %d, want 7", out.ExitCode)
			}
			if out.StageState != state {
				t.Fatalf("got %s want %s", out.StageState, state)
			}
			if state != "failed" {
				checkDispatchText(t, strings.Join(out.Warnings, " "), "exit", state, "fishhawk_get_run_status", runID.String(), stageID.String())
			}
		})
	}
}

// --- cancellation ---

func TestRunStage_ContextCancelSendsSIGTERM(t *testing.T) {
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)
	// Trap TERM and exit immediately so the test runs fast. Without
	// the trap, sleep is uninterruptible on some shells.
	withFakeRunner(t, `trap 'exit 143' TERM; sleep 10`)
	withShortGrace(t, 2*time.Second)

	runID := uuid.New()
	stageID := uuid.New()
	// 'pending' is the realistic pre-spawn state: the sibling-in-flight guard
	// (#1872) rejects dispatching a target already 'running'.
	seedStage(fb, runID, stageID, "pending")

	ctx, cancel := context.WithCancel(context.Background())

	// Cancel after a short delay so the runner is definitely
	// started before SIGTERM fires.
	go func() {
		time.Sleep(200 * time.Millisecond)
		cancel()
	}()

	start := time.Now()
	_, out, err := r.runStage(ctx, nil, RunStageInput{
		RunID:      runID.String(),
		StageID:    stageID.String(),
		Workflow:   "w",
		Stage:      "plan",
		GitHubRepo: "x/y",
	})
	elapsed := time.Since(start)

	if elapsed > 5*time.Second {
		t.Errorf("cancellation took %v; runner was not signalled", elapsed)
	}
	if err == nil {
		t.Fatal("expected cancellation error")
	}
	if !strings.Contains(err.Error(), "cancelled") {
		t.Errorf("err should say 'cancelled': %v", err)
	}
	// Exit code 143 is 128 + SIGTERM(15). Some platforms collapse
	// to -1 if SIGKILL escalates; either is acceptable.
	if out.ExitCode != 143 && out.ExitCode != -1 {
		t.Logf("note: ExitCode = %d (expected 143 from SIGTERM trap, or -1 if SIGKILL escalated)", out.ExitCode)
	}
}

// TestSpawnRunnerStage_ParsesEventsAndExitCode pins the extracted
// spawnRunnerStage contract directly (the shared spawn-to-exit core
// fishhawk_run_stage and fishhawk_run_children both delegate to): it parses
// each stderr JSONL line into an event, returns the process exit code as DATA
// (a non-zero exit is NOT a Go error), and a non-JSON line lands in warnings
// rather than failing. The fishhawk_run_stage regressions above exercise it
// through the tool; this asserts the helper in isolation.
func TestSpawnRunnerStage_ParsesEventsAndExitCode(t *testing.T) {
	withFakeRunner(t, `printf '%s\n' '{"kind":"runner_started"}'>&2; printf '%s\n' 'not json'>&2; printf '%s\n' '{"event":"runner_completed","outcome":"failed"}'>&2; exit 5`)

	events, warnings, exitCode, err := spawnRunnerStage(
		context.Background(), "/fake/fishhawk-runner",
		[]string{"--run-id", "x"}, nil, nil, nil)
	if err != nil {
		t.Fatalf("spawnRunnerStage returned an error for a non-zero exit: %v", err)
	}
	if exitCode != 5 {
		t.Errorf("exitCode = %d, want 5", exitCode)
	}
	if len(events) != 2 {
		t.Errorf("parsed %d events, want 2 (the JSON lines)", len(events))
	}
	var sawNonJSON bool
	for _, wmsg := range warnings {
		if strings.Contains(wmsg, "non-JSON runner stderr") {
			sawNonJSON = true
		}
	}
	if !sawNonJSON {
		t.Errorf("warnings = %v, want a non-JSON-line warning", warnings)
	}
}

// --- helpers + parsers ---

// TestJSONInt covers each jsonInt branch directly (#1181 concern 3). The
// git_diff JSON-decode feeder only ever delivers float64 (encoding/json
// decodes every JSON number to float64), so the int / json.Number / nil /
// non-numeric branches are never reached through that path — these assertions
// pin them.
func TestJSONInt(t *testing.T) {
	cases := []struct {
		name string
		in   any
		want int
	}{
		{"float64 whole", float64(7), 7},
		// Go spec, Conversions: converting float→int discards the fraction
		// (truncation toward zero), which the float64 branch relies on.
		{"float64 truncates toward zero", float64(7.9), 7},
		{"int", 5, 5},
		{"json.Number", json.Number("42"), 42},
		{"nil", nil, 0},
		{"non-numeric string", "x", 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := jsonInt(tc.in); got != tc.want {
				t.Errorf("jsonInt(%#v) = %d, want %d", tc.in, got, tc.want)
			}
		})
	}
}

func TestRunStageParseGitHubRemote(t *testing.T) {
	cases := []struct {
		in    string
		owner string
		name  string
		err   bool
	}{
		{"https://github.com/owner/name.git", "owner", "name", false},
		{"https://github.com/owner/name", "owner", "name", false},
		{"https://github.com/owner/name/", "owner", "name", false},
		{"git@github.com:owner/name.git", "owner", "name", false},
		{"ssh://git@github.com/owner/name.git", "owner", "name", false},
		{"https://gitlab.com/owner/name", "", "", true},
		{"not-a-url", "", "", true},
	}
	for _, tc := range cases {
		t.Run(tc.in, func(t *testing.T) {
			o, n, err := runStageParseGitHubRemote(tc.in)
			if (err != nil) != tc.err {
				t.Errorf("err = %v, wantErr=%v", err, tc.err)
			}
			if o != tc.owner || n != tc.name {
				t.Errorf("got %s/%s, want %s/%s", o, n, tc.owner, tc.name)
			}
		})
	}
}

// TestRunStageParseGitHubRemote_ErrorShowsNoCredential: the error reaches the
// tool result, so it names the origin only when that parsed cleanly.
func TestRunStageParseGitHubRemote_ErrorShowsNoCredential(t *testing.T) {
	for in, want := range map[string]string{
		"https://user:S3CRET@github.com/acme/widgets.git":         "(github.com/acme/widgets)",
		"user:S3CRET@example.invalid:acme/widgets.git":            "(unrecognized origin)",
		"https://github.com/acme/widgets?private_token=S3CRET":    "(unrecognized origin)",
		"git@github.com:S3CRET@example.invalid:acme/widgets.git":  "(unrecognized origin)",
		"https://github.com/S3CRET-one-segment":                   "(unrecognized origin)",
		"https://user:12/S3CRET@example.invalid/acme/widgets.git": "(unrecognized origin)",
	} {
		_, _, err := runStageParseGitHubRemote(in)
		if err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "S3CRET") {
			t.Errorf("%q: err = %v, want it to say %s and no secret", in, err, want)
		}
	}
}

func TestRunStageEventMessage_PrefersKind(t *testing.T) {
	m := map[string]any{"kind": "runner_started", "foo": "bar"}
	if got := runStageEventMessage(m); got != "runner_started" {
		t.Errorf("message = %q, want runner_started", got)
	}
}

func TestRunStageEventMessage_FallsBackToJSON(t *testing.T) {
	m := map[string]any{"foo": "bar"}
	got := runStageEventMessage(m)
	if got == "" || !strings.Contains(got, "foo") {
		t.Errorf("message = %q, want a JSON-ish fallback", got)
	}
}

// TestRunStageEventMessage_StageProgress verifies a stage_progress
// heartbeat (#580) renders its coarse counters into the progress
// message (turns / tokens / elapsed / last), while a normal event
// still falls through to its kind.
func TestRunStageEventMessage_StageProgress(t *testing.T) {
	// JSON numbers decode as float64, mirroring the relay's
	// json.Unmarshal-into-any path.
	progress := map[string]any{
		"event":           "stage_progress",
		"elapsed_seconds": float64(42),
		"turns":           float64(7),
		"tokens_so_far":   float64(13402),
		"last_event_kind": "assistant",
	}
	got := runStageEventMessage(progress)
	for _, want := range []string{"turns=7", "tokens=13402", "elapsed=42s", "last=assistant"} {
		if !strings.Contains(got, want) {
			t.Errorf("message = %q, want it to contain %q", got, want)
		}
	}

	// A normal event still returns its kind, unaffected by the
	// stage_progress special-case.
	normal := map[string]any{"kind": "runner_started"}
	if msg := runStageEventMessage(normal); msg != "runner_started" {
		t.Errorf("normal event message = %q, want runner_started", msg)
	}
}

// TestRunStageEventMessage_ScopeAmendmentPending pins the runner->relay
// seam for the mid-stage scope-amendment in-band signal (#1035). It feeds
// the EXACT literal-JSONL line the runner watcher emits (the seam contract
// shared with the runner-emit test, cf. #618 — the field set is
// {event, amendment_id, paths}) through the relay's json.Unmarshal-into-any
// path and asserts the surfaced message carries the actionable amendment id
// and paths rather than the bare event name the generic fallback would
// yield.
func TestRunStageEventMessage_ScopeAmendmentPending(t *testing.T) {
	// The literal line the runner's watchScopeAmendments goroutine emits.
	// Keep the field names byte-identical to the runner emitter.
	const line = `{"event":"scope_amendment_pending","run_id":"run-1","stage_id":"stage-1","amendment_id":"amd-7","paths":[{"path":"docs/ARCHITECTURE.md","operation":"modify"},{"path":"x/new.go","operation":"create"}]}`
	var payload any
	if err := json.Unmarshal([]byte(line), &payload); err != nil {
		t.Fatalf("unmarshal seam line: %v", err)
	}
	got := runStageEventMessage(payload)
	for _, want := range []string{
		"scope_amendment_pending",
		"id=amd-7",
		"docs/ARCHITECTURE.md (modify)",
		"x/new.go (create)",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("message = %q, want it to contain %q", got, want)
		}
	}
}

// TestRunStageEventMessage_ScopeAmendmentUndecided pins the runner->relay seam
// for the window-expired amendment signal (#2601). It feeds the EXACT
// literal-JSONL line the runner emits from
// detectUndecidedScopeAmendments — field set {event, run_id, stage_id,
// amendments:[{amendment_id, paths:[{path, operation}]}]} — and asserts the
// surfaced message names the amendment id and the requested paths and states
// the request was never decided, rather than the bare event name the generic
// fallback would yield. Since #4127 it also pins the recovery as QUALIFIED:
// decide-then-retry while the request is pending (a failed stage or failed
// run stays recoverable), and the post-lapse recovery (fishhawk_resume_run
// add_scope_files / retry) once a stage that succeeds, is cancelled or
// superseded, or a run that succeeds or is cancelled, lapses it.
//
// A full emitter-to-relay test is NOT available: the runner and the backend are
// separate Go modules with no dependency edge in either direction, so nothing
// can drive the real emitter into the real relay. Per #618 the mitigation is two
// hand-copied literals asserted on BOTH ends — this test and the runner's
// TestEmitUndecidedScopeAmendments_SeamContract — so a field-name drift on
// either side breaks one of the pair.
func TestRunStageEventMessage_ScopeAmendmentUndecided(t *testing.T) {
	// The literal line the runner's detectUndecidedScopeAmendments emits.
	// Keep the field names byte-identical to the runner emitter.
	const line = `{"event":"scope_amendment_undecided","run_id":"run-1","stage_id":"stage-1","amendments":[{"amendment_id":"amd-7","paths":[{"path":"docs/ARCHITECTURE.md","operation":"modify"},{"path":"x/new.go","operation":"create"}]}]}`
	var payload any
	if err := json.Unmarshal([]byte(line), &payload); err != nil {
		t.Fatalf("unmarshal seam line: %v", err)
	}
	got := runStageEventMessage(payload)
	for _, want := range []string{
		"scope_amendment_undecided",
		"id=amd-7",
		"docs/ARCHITECTURE.md (modify)",
		"x/new.go (create)",
		"never decided (NOT denied)",
		// #4127: the recovery is QUALIFIED by the lapse rule, and the
		// post-lapse recovery is named. #5403: the decidable-request recovery
		// names BOTH routes conditionally (the line is emitted before the
		// category exists), because fishhawk_retry_stage refuses category B.
		"it stays pending — a failed stage or failed run stays recoverable: decide it with fishhawk_decide_scope_amendment",
		"if the stage fails category C, fishhawk_retry_stage",
		"if it fails category B (a red committed tree, the common case), fishhawk_resume_run",
		"or a run that succeeds or is cancelled, lapses it",
		"amendment_lapsed",
		"fishhawk_resume_run add_scope_files naming these paths (category B)",
		"fishhawk_retry_stage (category C)",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("message = %q, want it to contain %q", got, want)
		}
	}
	// The pre-#4127 UNQUALIFIED recovery clause must be gone: it promised the
	// decision was landable regardless of what happened to the stage or run.
	if strings.Contains(got, "(NOT denied); decide it with") {
		t.Errorf("message = %q still carries the unqualified decide-then-retry recovery", got)
	}
	// #5403: the UNCONDITIONAL decide-then-retry clause is gone — it sent a
	// category-B failure to fishhawk_retry_stage, which refuses it.
	if strings.Contains(got, "decide it with fishhawk_decide_scope_amendment, then fishhawk_retry_stage") {
		t.Errorf("message = %q still carries the unconditional decide-then-retry clause", got)
	}
}

// TestRunStageEventMessage_UndecidedMalformedDegrades covers the relay's
// defensive decode branches (#2601): a missing `amendments` key, a non-array
// value, non-object elements, and a row with no amendment_id each degrade to the
// bare event name — never a panic, never a dropped line.
func TestRunStageEventMessage_UndecidedMalformedDegrades(t *testing.T) {
	for _, tc := range []struct {
		name string
		line string
	}{
		{"missing amendments", `{"event":"scope_amendment_undecided","run_id":"r","stage_id":"s"}`},
		{"amendments not an array", `{"event":"scope_amendment_undecided","amendments":"amd-7"}`},
		{"amendments elements not objects", `{"event":"scope_amendment_undecided","amendments":["amd-7",3]}`},
		{"row without amendment_id", `{"event":"scope_amendment_undecided","amendments":[{"paths":[{"path":"a.go"}]}]}`},
		{"row with null paths", `{"event":"scope_amendment_undecided","amendments":[{"amendment_id":"","paths":null}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var payload any
			if err := json.Unmarshal([]byte(tc.line), &payload); err != nil {
				t.Fatalf("unmarshal fixture: %v", err)
			}
			got := runStageEventMessage(payload)
			if got != "scope_amendment_undecided" {
				t.Errorf("message = %q, want the bare event name", got)
			}
		})
	}

	// A well-formed row with an id but NO decodable paths still names the id —
	// the line is never dropped and the operator still gets the actionable id.
	var payload any
	if err := json.Unmarshal([]byte(`{"event":"scope_amendment_undecided","amendments":[{"amendment_id":"amd-9","paths":[{"operation":"modify"}]}]}`), &payload); err != nil {
		t.Fatalf("unmarshal fixture: %v", err)
	}
	if got := runStageEventMessage(payload); !strings.Contains(got, "id=amd-9") {
		t.Errorf("message = %q, want it to still name the amendment id", got)
	}
}

// --- compact-by-default summary (#647) ---

// compactFixtureBody is a fake-runner stderr stream mixing
// stage_progress heartbeats with non-heartbeat events. The terminal
// event is the REAL relayed wire shape
// {"event":"runner_completed","outcome":"ok","tokens_used":N} — NOT a
// synthetic invocation_end, which is appended to the signed trace
// bundle only and never reaches the JSONL stderr the relay reads.
const compactFixtureBody = `printf '%s\n' ` +
	`'{"event":"stage_progress","turns":1,"tokens_so_far":100,"elapsed_seconds":15,"last_event_kind":"assistant"}' ` +
	`'{"kind":"runner_started"}' ` +
	`'{"event":"stage_progress","turns":3,"tokens_so_far":500,"elapsed_seconds":30,"last_event_kind":"tool_use"}' ` +
	`'{"kind":"git_diff","changed_files":["a.go"]}' ` +
	`'{"event":"runner_completed","outcome":"ok","tokens_used":20733}' >&2`

// TestRunStage_CompactByDefault verifies the default (Verbose=false)
// result OMITS every stage_progress heartbeat from Events while
// RETAINING all non-heartbeat events (runner_started, git_diff, and
// the terminal runner_completed) in arrival order, and populates the
// scalar summary from the last heartbeat + the runner_completed event.
func TestRunStage_CompactByDefault(t *testing.T) {
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)
	withFakeRunner(t, compactFixtureBody)

	runID := uuid.New()
	stageID := uuid.New()
	seedStage(fb, runID, stageID, "pending")
	settleOnLaunch(t, fb, runID, stageID, "succeeded")

	_, out, err := r.runStage(context.Background(), nil, RunStageInput{
		RunID:      runID.String(),
		StageID:    stageID.String(),
		Workflow:   "w",
		Stage:      "plan",
		GitHubRepo: "x/y",
	})
	if err != nil {
		t.Fatalf("runStage: %v", err)
	}

	// Heartbeats dropped; the three non-heartbeat events retained in order.
	wantKinds := []string{"runner_started", "git_diff", "runner_completed"}
	if len(out.Events) != len(wantKinds) {
		t.Fatalf("compact Events = %d, want %d (%+v)", len(out.Events), len(wantKinds), out.Events)
	}
	for i, ev := range out.Events {
		m, ok := ev.Payload.(map[string]any)
		if !ok {
			t.Fatalf("event[%d] payload not an object: %T", i, ev.Payload)
		}
		if m["event"] == "stage_progress" {
			t.Errorf("compact Events should not contain a stage_progress heartbeat: %+v", m)
		}
		// runner_completed carries `event`, the rest carry `kind`.
		got, _ := m["kind"].(string)
		if got == "" {
			got, _ = m["event"].(string)
		}
		if got != wantKinds[i] {
			t.Errorf("event[%d] = %q, want %q", i, got, wantKinds[i])
		}
	}

	// Summary populated: turns/elapsed/last from the last heartbeat,
	// outcome + tokens_used from runner_completed (overriding the
	// heartbeat's tokens_so_far=500).
	if out.Outcome != "ok" {
		t.Errorf("Outcome = %q, want ok", out.Outcome)
	}
	if out.Turns != 3 {
		t.Errorf("Turns = %d, want 3", out.Turns)
	}
	if out.TokensUsed != 20733 {
		t.Errorf("TokensUsed = %d, want 20733 (runner_completed overrides the heartbeat)", out.TokensUsed)
	}
	if out.ElapsedSeconds != 30 {
		t.Errorf("ElapsedSeconds = %d, want 30", out.ElapsedSeconds)
	}
	if out.LastEventKind != "tool_use" {
		t.Errorf("LastEventKind = %q, want tool_use", out.LastEventKind)
	}
}

// TestRunStage_VerboseRetainsHeartbeats verifies Verbose=true restores
// the full event list including every stage_progress heartbeat, while
// the summary scalars are still populated.
func TestRunStage_VerboseRetainsHeartbeats(t *testing.T) {
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)
	withFakeRunner(t, compactFixtureBody)

	runID := uuid.New()
	stageID := uuid.New()
	seedStage(fb, runID, stageID, "pending")
	settleOnLaunch(t, fb, runID, stageID, "succeeded")

	_, out, err := r.runStage(context.Background(), nil, RunStageInput{
		RunID:      runID.String(),
		StageID:    stageID.String(),
		Workflow:   "w",
		Stage:      "plan",
		GitHubRepo: "x/y",
		Verbose:    true,
	})
	if err != nil {
		t.Fatalf("runStage: %v", err)
	}

	// All five events retained (two heartbeats + three others).
	if len(out.Events) != 5 {
		t.Fatalf("verbose Events = %d, want 5 (%+v)", len(out.Events), out.Events)
	}
	heartbeats := 0
	for _, ev := range out.Events {
		if m, ok := ev.Payload.(map[string]any); ok && m["event"] == "stage_progress" {
			heartbeats++
		}
	}
	if heartbeats != 2 {
		t.Errorf("verbose Events should retain both heartbeats; got %d", heartbeats)
	}
	// Summary still populated under verbose.
	if out.Outcome != "ok" || out.TokensUsed != 20733 {
		t.Errorf("verbose summary = (%q, %d), want (ok, 20733)", out.Outcome, out.TokensUsed)
	}
}

// TestSummarizeRunStageEvents unit-tests the filter/summary helper in
// isolation across the three salient cases.
func TestSummarizeRunStageEvents(t *testing.T) {
	hb := func(turns, tokens, elapsed float64, last string) RunnerEvent {
		return RunnerEvent{Payload: map[string]any{
			"event": "stage_progress", "turns": turns,
			"tokens_so_far": tokens, "elapsed_seconds": elapsed,
			"last_event_kind": last,
		}}
	}

	t.Run("no heartbeats: zero summary, all retained", func(t *testing.T) {
		in := []RunnerEvent{
			{Payload: map[string]any{"kind": "runner_started"}},
			{Payload: map[string]any{"kind": "trace_uploaded"}},
		}
		summary, filtered := summarizeRunStageEvents(in)
		if summary != (runStageSummary{}) {
			t.Errorf("summary = %+v, want zero", summary)
		}
		if len(filtered) != len(in) {
			t.Errorf("filtered = %d, want %d (all retained)", len(filtered), len(in))
		}
	})

	t.Run("only heartbeats: filtered empty, last heartbeat wins", func(t *testing.T) {
		in := []RunnerEvent{
			hb(1, 100, 15, "assistant"),
			hb(4, 900, 45, "tool_use"),
		}
		summary, filtered := summarizeRunStageEvents(in)
		if len(filtered) != 0 {
			t.Errorf("filtered = %d, want 0 (all heartbeats dropped)", len(filtered))
		}
		if summary.Turns != 4 || summary.TokensUsed != 900 || summary.ElapsedSeconds != 45 || summary.LastEventKind != "tool_use" {
			t.Errorf("summary = %+v, want last heartbeat (4/900/45/tool_use)", summary)
		}
		if summary.Outcome != "" {
			t.Errorf("Outcome = %q, want empty (no runner_completed)", summary.Outcome)
		}
	})

	t.Run("runner_completed overrides heartbeat token count", func(t *testing.T) {
		in := []RunnerEvent{
			hb(2, 500, 20, "assistant"),
			{Payload: map[string]any{"event": "runner_completed", "outcome": "ok", "tokens_used": float64(20733)}},
		}
		summary, filtered := summarizeRunStageEvents(in)
		// The heartbeat is dropped; runner_completed is retained.
		if len(filtered) != 1 {
			t.Fatalf("filtered = %d, want 1 (runner_completed retained)", len(filtered))
		}
		if m, _ := filtered[0].Payload.(map[string]any); m["event"] != "runner_completed" {
			t.Errorf("filtered[0] = %+v, want runner_completed", filtered[0].Payload)
		}
		if summary.Outcome != "ok" {
			t.Errorf("Outcome = %q, want ok", summary.Outcome)
		}
		if summary.TokensUsed != 20733 {
			t.Errorf("TokensUsed = %d, want 20733 (override), not 500", summary.TokensUsed)
		}
		// Turns still come from the heartbeat.
		if summary.Turns != 2 {
			t.Errorf("Turns = %d, want 2 (from heartbeat)", summary.Turns)
		}
	})

	t.Run("implement_fixup_no_changes sets the FixupNoChanges flag", func(t *testing.T) {
		// A no-change fix-up pass (#967): the relayed stream carries the
		// runner's implement_fixup_no_changes event followed by a plain-ok
		// runner_completed. The summary must surface the no-op as a
		// dedicated flag (Outcome alone reads as plain success) and retain
		// the event in the filtered slice.
		in := []RunnerEvent{
			{Payload: map[string]any{"event": "implement_fixup_no_changes",
				"branch": "fishhawk/run-aaaaaaaa/stage-bbbbbbbb", "base_sha": "cafe"}},
			{Payload: map[string]any{"event": "runner_completed", "outcome": "ok", "tokens_used": float64(7)}},
		}
		summary, filtered := summarizeRunStageEvents(in)
		if !summary.FixupNoChanges {
			t.Error("FixupNoChanges = false, want true after an implement_fixup_no_changes event")
		}
		if summary.Outcome != "ok" {
			t.Errorf("Outcome = %q, want ok (the flag complements, not replaces, the outcome)", summary.Outcome)
		}
		if len(filtered) != 2 {
			t.Errorf("filtered = %d, want 2 (the no-changes event is retained)", len(filtered))
		}
	})

	t.Run("no fixup event leaves FixupNoChanges false", func(t *testing.T) {
		in := []RunnerEvent{
			{Payload: map[string]any{"event": "runner_completed", "outcome": "ok"}},
		}
		summary, _ := summarizeRunStageEvents(in)
		if summary.FixupNoChanges {
			t.Error("FixupNoChanges = true, want false without an implement_fixup_no_changes event")
		}
	})
}

// --- DiffSummary, AuditPointer, RunURL enrichment (#442) ---

// TestRunStage_DiffSummary_NilWhenNoGitDiffEvent verifies acceptance
// criterion (a): when the runner emits no git_diff event (e.g. a plan
// stage), DiffSummary is nil.
func TestRunStage_DiffSummary_NilWhenNoGitDiffEvent(t *testing.T) {
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)
	// Runner emits events but none are git_diff.
	withFakeRunner(t, `printf '%s\n' '{"kind":"runner_started"}' >&2`)

	runID := uuid.New()
	stageID := uuid.New()
	seedStage(fb, runID, stageID, "pending")
	settleOnLaunch(t, fb, runID, stageID, "awaiting_approval")

	_, out, err := r.runStage(context.Background(), nil, RunStageInput{
		RunID:      runID.String(),
		StageID:    stageID.String(),
		Workflow:   "w",
		Stage:      "plan",
		GitHubRepo: "x/y",
	})
	if err != nil {
		t.Fatalf("runStage: %v", err)
	}
	if out.DiffSummary != nil {
		t.Errorf("DiffSummary should be nil when no git_diff event; got %+v", out.DiffSummary)
	}
}

// TestRunStage_DiffSummary_PopulatedFromGitDiffEvent verifies
// acceptance criterion (b): when the runner emits a git_diff event,
// DiffSummary is populated with FilesChanged, Insertions, and Deletions
// read straight from the event payload (#1137) — NOT recomputed by
// shelling git in working_dir, which per-run worktree isolation makes
// stale (the run's commit no longer lands on this process's HEAD).
func TestRunStage_DiffSummary_PopulatedFromGitDiffEvent(t *testing.T) {
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)
	// Runner emits git_diff event with two changed files and the staged
	// numstat totals carried on the event itself.
	withFakeRunner(t, `printf '%s\n' '{"kind":"git_diff","changed_files":["a.go","b.go"],"insertions":15,"deletions":10}' >&2`)

	runID := uuid.New()
	stageID := uuid.New()
	seedStageOfType(fb, runID, stageID, "implement", "pending")
	settleOnLaunch(t, fb, runID, stageID, "succeeded")

	_, out, err := r.runStage(context.Background(), nil, RunStageInput{
		RunID:      runID.String(),
		StageID:    stageID.String(),
		Workflow:   "w",
		Stage:      "implement",
		GitHubRepo: "x/y",
	})
	if err != nil {
		t.Fatalf("runStage: %v", err)
	}
	if out.DiffSummary == nil {
		t.Fatal("DiffSummary should be non-nil when git_diff event is present")
	}
	if out.DiffSummary.FilesChanged != 2 {
		t.Errorf("FilesChanged = %d, want 2", out.DiffSummary.FilesChanged)
	}
	if out.DiffSummary.Insertions != 15 { // 5 + 10
		t.Errorf("Insertions = %d, want 15 (5+10)", out.DiffSummary.Insertions)
	}
	if out.DiffSummary.Deletions != 10 { // 3 + 7
		t.Errorf("Deletions = %d, want 10 (3+7)", out.DiffSummary.Deletions)
	}
}

// TestRunStage_AuditPointer_NilOnBackend500 verifies acceptance
// criterion (c): when the backend returns HTTP 500 for the audit
// endpoint, AuditPointer is nil and no warning is added. Also asserts
// the request went to /v0/audit (the cross-chain endpoint) with
// run_id and limit=1, not /v0/runs/{id}/audit.
func TestRunStage_AuditPointer_NilOnBackend500(t *testing.T) {
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)
	withFakeRunner(t, "exit 0")

	fb.auditStatus = http.StatusInternalServerError

	runID := uuid.New()
	stageID := uuid.New()
	seedStageOfType(fb, runID, stageID, "implement", "pending")
	settleOnLaunch(t, fb, runID, stageID, "succeeded")

	warningsBefore := 0
	_, out, err := r.runStage(context.Background(), nil, RunStageInput{
		RunID:      runID.String(),
		StageID:    stageID.String(),
		Workflow:   "w",
		Stage:      "implement",
		GitHubRepo: "x/y",
	})
	if err != nil {
		t.Fatalf("runStage: %v", err)
	}
	if out.AuditPointer != nil {
		t.Errorf("AuditPointer should be nil on backend 500; got %+v", out.AuditPointer)
	}
	// Warnings count should not grow due to the audit failure.
	if len(out.Warnings) != warningsBefore {
		for _, w := range out.Warnings {
			if strings.Contains(strings.ToLower(w), "audit") {
				t.Errorf("audit failure should not add a warning; got: %q", w)
			}
		}
	}
	// The request must have hit /v0/audit (cross-chain endpoint), not
	// /v0/runs/{id}/audit. auditCalledByID is incremented only by
	// the /v0/audit handler.
	if got := fb.auditCalledByID[runID]; got == 0 {
		t.Errorf("expected /v0/audit to be called; auditCalledByID[runID] = %d", got)
	}
	// The widened window (E31.15 / #1562) must reach the backend UNCLAMPED:
	// lastAuditLimit is the raw ?limit= query param the fake read off the
	// request, so this is verification AT THE WIRE, not an assumption that the
	// constant survives the client. A silent clamp, or a narrowing back to 1,
	// fails here. The field is a STRING, hence strconv.Itoa.
	if want := strconv.Itoa(runStageAuditWindow); fb.lastAuditLimit != want {
		t.Errorf("audit limit = %q, want %q (runStageAuditWindow, unclamped at the wire)", fb.lastAuditLimit, want)
	}
}

// TestRunStage_RunURL_ContainsRunID verifies acceptance criterion (d):
// RunURL equals the server's base URL + '/runs/' + runID.
func TestRunStage_RunURL_ContainsRunID(t *testing.T) {
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)
	withFakeRunner(t, "exit 0")

	runID := uuid.New()
	stageID := uuid.New()
	seedStageOfType(fb, runID, stageID, "implement", "pending")
	settleOnLaunch(t, fb, runID, stageID, "succeeded")

	_, out, err := r.runStage(context.Background(), nil, RunStageInput{
		RunID:      runID.String(),
		StageID:    stageID.String(),
		Workflow:   "w",
		Stage:      "implement",
		GitHubRepo: "x/y",
	})
	if err != nil {
		t.Fatalf("runStage: %v", err)
	}
	want := srv.URL + "/runs/" + runID.String()
	if out.RunURL != want {
		t.Errorf("RunURL = %q, want %q", out.RunURL, want)
	}
}

// TestRunStage_SurfacesBudgetBlock is the run_stage half of the #693
// wire-to-tool seam: after the runner exits the handler fetches
// GET /v0/runs/{id}/budget and surfaces it on RunStageOutput.Budget.
func TestRunStage_SurfacesBudgetBlock(t *testing.T) {
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)
	captureArgv(t)

	runID := uuid.New()
	stageID := uuid.New()
	seedStage(fb, runID, stageID, "pending")
	settleOnLaunch(t, fb, runID, stageID, "succeeded")
	warn := 0.8
	seedBudget(fb, runID, BudgetStatus{
		Period: "weekly", LimitUSD: 50, SpentUSD: 165.86, Fraction: 3.3172,
		WarnAt: &warn, Tier: "over", Enforcement: "advisory",
	})

	_, out, err := r.runStage(context.Background(), nil, RunStageInput{
		RunID:      runID.String(),
		StageID:    stageID.String(),
		Workflow:   "w",
		Stage:      "plan",
		GitHubRepo: "x/y",
	})
	if err != nil {
		t.Fatalf("runStage: %v", err)
	}
	if out.Budget == nil {
		t.Fatal("expected budget block surfaced after the stage ran; got nil")
	}
	if out.Budget.Tier != "over" {
		t.Errorf("budget tier = %q, want over", out.Budget.Tier)
	}
}

// TestRunStage_BudgetFetchError_WarnsNeverFails verifies the best-effort
// contract (#693): a failing GET /v0/runs/{id}/budget must NOT fail the
// stage — the stage still succeeds, Budget is nil, and the fetch error is
// surfaced as a warning rather than a tool error.
func TestRunStage_BudgetFetchError_WarnsNeverFails(t *testing.T) {
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)
	captureArgv(t)

	runID := uuid.New()
	stageID := uuid.New()
	seedStage(fb, runID, stageID, "pending")
	settleOnLaunch(t, fb, runID, stageID, "succeeded")
	fb.budgetStatus = 500 // GET /budget returns 500 → GetRunBudget errors

	_, out, err := r.runStage(context.Background(), nil, RunStageInput{
		RunID:      runID.String(),
		StageID:    stageID.String(),
		Workflow:   "w",
		Stage:      "plan",
		GitHubRepo: "x/y",
	})
	if err != nil {
		t.Fatalf("runStage must not fail on a budget-fetch error: %v", err)
	}
	if out.Budget != nil {
		t.Errorf("budget should be nil on fetch error, got %+v", out.Budget)
	}
	var sawBudgetWarn bool
	for _, w := range out.Warnings {
		if strings.Contains(strings.ToLower(w), "budget") {
			sawBudgetWarn = true
		}
	}
	if !sawBudgetWarn {
		t.Errorf("expected a budget warning on fetch error; warnings = %v", out.Warnings)
	}
}

func TestRunStage_OmitsBudgetWhenNoBudget(t *testing.T) {
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)
	captureArgv(t)

	runID := uuid.New()
	stageID := uuid.New()
	seedStage(fb, runID, stageID, "pending")
	settleOnLaunch(t, fb, runID, stageID, "succeeded")
	// No seedBudget → backend returns {} → field omitted.

	_, out, err := r.runStage(context.Background(), nil, RunStageInput{
		RunID:      runID.String(),
		StageID:    stageID.String(),
		Workflow:   "w",
		Stage:      "plan",
		GitHubRepo: "x/y",
	})
	if err != nil {
		t.Fatalf("runStage: %v", err)
	}
	if out.Budget != nil {
		t.Errorf("expected no budget block; got %+v", out.Budget)
	}
}

// TestRunStage_NextActions_SurfacedAfterStage is the run_stage half of
// the #1024 wiring: after the runner exits, the handler computes
// next_actions from the post-stage fetches (run row + stage list +
// review statuses) so a terminal run_stage call hands the operator the
// legal next move directly. A plan stage parked at its gate with no
// review entries classifies as plan_gate_parked → approve/reject.
func TestRunStage_NextActions_SurfacedAfterStage(t *testing.T) {
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)
	captureArgv(t)

	runID := uuid.New()
	stageID := uuid.New()
	fb.mu.Lock()
	fb.getRunByID[runID] = Run{ID: runID.String(), Repo: "x/y", State: "running"}
	fb.mu.Unlock()
	seedStage(fb, runID, stageID, "pending")
	settleOnLaunch(t, fb, runID, stageID, "awaiting_approval")

	_, out, err := r.runStage(context.Background(), nil, RunStageInput{
		RunID:      runID.String(),
		StageID:    stageID.String(),
		Workflow:   "w",
		Stage:      "plan",
		GitHubRepo: "x/y",
	})
	if err != nil {
		t.Fatalf("runStage: %v", err)
	}
	if out.NextActions == nil {
		t.Fatal("NextActions is nil; want the #1024 block on the run-terminal result")
	}
	if out.NextActions.State != "plan_gate_parked" {
		t.Errorf("next_actions.state = %q, want plan_gate_parked", out.NextActions.State)
	}
	var sawApprove bool
	for _, a := range out.NextActions.Actions {
		if a.Action == "fishhawk_approve_plan" {
			sawApprove = true
		}
	}
	if !sawApprove {
		t.Errorf("next_actions should offer fishhawk_approve_plan at the parked plan gate; got %+v", out.NextActions.Actions)
	}
}

// TestRunStage_ReviewActionHint_StoreUnavailableWhenRunFetchFails is routed
// concern 1ea5f48e item (1)'s must-land coverage (#3043): the run_stage.go
// call-site arm where the POST-RUN run fetch FAILS -> runView == nil ->
// storeConcerns nil -> the review-action hint degrades to the audit fallback
// under the audit_fallback_store_unavailable marker. TestGetRunStatus_Hint-
// StoreUnavailableBlock proves reviewActionHintFor handles a nil block, but
// only THIS test proves run_stage.go actually hands nil THROUGH when its GET
// /v0/runs/{id} fetch errors — the caller-hands-the-wrong-thing failure mode
// the operator named. The GET is forced to 500 for this run so
// fetchRunDriveView returns an error (runView nil), NOT a zero view with a nil
// Concerns field; the pre-spawn runner_kind guard fails OPEN and the stdio
// working_dir resolver degrades to the explicit path on the same error. The
// pre-spawn forge-target read (resolveRunForgeTarget, E45.46 / #3463) does
// NOT fail open — an unreadable run REFUSES the spawn — so the 500 is armed
// AT SPAWN TIME (inside the fake runner command), after every pre-spawn read
// has succeeded and before the post-run fetch the arm under test needs to
// fail.
func TestRunStage_ReviewActionHint_StoreUnavailableWhenRunFetchFails(t *testing.T) {
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil) // stdio: an unreadable run degrades to the explicit working_dir

	runID := uuid.New()
	stageID := uuid.New()
	seedStageOfType(fb, runID, stageID, "implement", "pending")
	// The audit fallback source: two implement-stage concerns in the latest round.
	seedImplementReviewedAudit(fb, runID, stageID, 2)
	// Force GET /v0/runs/{id} to 500 for THIS run from the spawn onward, so the
	// post-run fetchRunDriveView errors and runView is nil — the arm under test.
	origCmd := runStageCommand
	origLook := runStageLookPath
	runStageCommand = func(_ string, _ ...string) *exec.Cmd {
		fb.mu.Lock()
		fb.getStatusByID[runID] = http.StatusInternalServerError
		fb.mu.Unlock()
		return exec.Command("sh", "-c", "exit 0")
	}
	runStageLookPath = func(_ string) (string, error) { return "/fake/fishhawk-runner", nil }
	t.Cleanup(func() {
		runStageCommand = origCmd
		runStageLookPath = origLook
	})

	_, out, err := r.runStage(context.Background(), nil, RunStageInput{
		RunID:      runID.String(),
		StageID:    stageID.String(),
		Workflow:   "feature_change",
		Stage:      "implement",
		GitHubRepo: "x/y",
		WorkingDir: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("runStage: %v", err)
	}
	if out.ReviewActionHint == nil {
		t.Fatalf("review_action_hint absent; want the audit fallback to fire when the post-run run fetch fails")
	}
	if out.ReviewActionHint.Source != hintSourceStoreUnavailable {
		t.Errorf("hint.Source = %q, want audit_fallback_store_unavailable (runView nil -> storeConcerns nil)", out.ReviewActionHint.Source)
	}
	if out.ReviewActionHint.Concerns != 2 {
		t.Errorf("hint.Concerns = %d, want 2 (the audit fallback count)", out.ReviewActionHint.Concerns)
	}
	if !strings.Contains(out.ReviewActionHint.Message, "the concern store was unavailable") {
		t.Errorf("store-unavailable message should say the store was unavailable; got %q", out.ReviewActionHint.Message)
	}
}

// TestRunStage_BlocksHostDispatchAgainstActionsLockedRun asserts the #1355
// guardrail on the SYNCHRONOUS host-dispatch verb: a run already LOCKED to
// runner_kind=github_actions returns a non-nil error and spawns ZERO runners,
// just like the detached fishhawk_dispatch_stage path. Both host-dispatch entry
// points must enforce the same pre-execution block.
func TestRunStage_BlocksHostDispatchAgainstActionsLockedRun(t *testing.T) {
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)
	argv := captureArgv(t)

	runID := uuid.New()
	stageID := uuid.New()
	seedStageOfType(fb, runID, stageID, "implement", "pending")
	fb.getRunByID[runID] = Run{
		ID:                 runID.String(),
		State:              "running",
		RunnerKind:         "github_actions",
		RunnerKindResolved: true,
	}

	_, _, err := r.runStage(context.Background(), nil, RunStageInput{
		RunID:      runID.String(),
		Workflow:   "feature_change",
		Stage:      "implement",
		GitHubRepo: "x/y",
	})
	if err == nil {
		t.Fatal("expected a pre-dispatch block error for a github_actions-locked run")
	}
	if !strings.Contains(err.Error(), "github_actions") {
		t.Errorf("block error should name the locked kind: %v", err)
	}
	if len(*argv) != 0 {
		t.Errorf("a blocked run_stage must spawn ZERO runners, got argv %v", *argv)
	}
}

// TestRunStage_ArgvComposition_AcceptanceStage pins the E31.9 runner-argv
// contract: an acceptance stage carries --stage acceptance and, like a review
// stage, neither --plan-out (plan-only) nor --check-base-ref (implement-only) —
// its egress hosts + criteria ids arrive via --fetch-prompt, not argv, so no
// new flag is required.
func TestRunStage_ArgvComposition_AcceptanceStage(t *testing.T) {
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)

	var capturedArgs []string
	origCmd := runStageCommand
	runStageCommand = func(_ string, args ...string) *exec.Cmd {
		capturedArgs = args
		return exec.Command("sh", "-c", "exit 0")
	}
	runStageLookPath = func(_ string) (string, error) { return "/fake/fishhawk-runner", nil }
	t.Cleanup(func() {
		runStageCommand = origCmd
		runStageLookPath = exec.LookPath
	})

	runID := uuid.New()
	stageID := uuid.New()
	seedStageOfType(fb, runID, stageID, "acceptance", "pending")
	settleOnLaunch(t, fb, runID, stageID, "succeeded")

	_, _, err := r.runStage(context.Background(), nil, RunStageInput{
		RunID:      runID.String(),
		StageID:    stageID.String(),
		Workflow:   "feature_change",
		Stage:      "acceptance",
		GitHubRepo: "x/y",
	})
	if err != nil {
		t.Fatalf("runStage: %v", err)
	}
	joined := strings.Join(capturedArgs, " ")
	if !strings.Contains(joined, "--stage acceptance") {
		t.Errorf("acceptance stage missing --stage acceptance\nfull: %s", joined)
	}
	if strings.Contains(joined, "--plan-out") {
		t.Errorf("acceptance stage must not include --plan-out: %v", capturedArgs)
	}
	if strings.Contains(joined, "--check-base-ref") {
		t.Errorf("acceptance stage must not include --check-base-ref: %v", capturedArgs)
	}
}

// --- detached-dispatch reaper (#1747) ---

// capturedReap records what the detached reaper's report closure was called
// with, so the reaper-branch tests can assert the parsed reason/detail/category.
type capturedReap struct {
	called   bool
	category string
	reason   string
	detail   string
	exitCode int
}

// startedShellCmd builds and Start()s a shell subprocess so reapDetachedRunner
// can Wait() on it. The body controls the exit code.
func startedShellCmd(t *testing.T, body string) *exec.Cmd {
	t.Helper()
	cmd := exec.Command("sh", "-c", body)
	if err := cmd.Start(); err != nil {
		t.Fatalf("start fake runner: %v", err)
	}
	return cmd
}

// writeReapLog writes a runner log file with the given lines and returns its path.
func writeReapLog(t *testing.T, lines ...string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "runner.log")
	if err := os.WriteFile(p, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatalf("write reap log: %v", err)
	}
	return p
}

// (1) Non-zero exit with a parseable runner_failed line → reason/detail parsed,
// category C, the child's exit code reported.
func TestReapDetachedRunner_ParsesRunnerFailed(t *testing.T) {
	logPath := writeReapLog(t,
		`{"event":"runner_failed","reason":"acceptance_preview_provision_failed","detail":"no port"}`)
	cmd := startedShellCmd(t, "exit 7")

	var got capturedReap
	report := func(_ context.Context, category, reason, detail string, exitCode int) error {
		got = capturedReap{called: true, category: category, reason: reason, detail: detail, exitCode: exitCode}
		return nil
	}
	reapDetachedRunner(cmd, logPath, "run-1", "stage-1", report, nil)

	if !got.called {
		t.Fatal("report was not called on a non-zero exit with a runner_failed line")
	}
	if got.category != "C" {
		t.Errorf("category = %q, want C", got.category)
	}
	if got.reason != "acceptance_preview_provision_failed" {
		t.Errorf("reason = %q", got.reason)
	}
	if got.detail != "no port" {
		t.Errorf("detail = %q", got.detail)
	}
	if got.exitCode != 7 {
		t.Errorf("exit_code = %d, want 7", got.exitCode)
	}
}

// The risk-item test: a runner_failed line LACKING a category still yields
// category C (the reaper never relies on a category field).
func TestReapDetachedRunner_NoCategoryFieldDefaultsC(t *testing.T) {
	logPath := writeReapLog(t, `{"event":"runner_failed","reason":"worktree_provision","detail":"disk full"}`)
	cmd := startedShellCmd(t, "exit 1")

	var got capturedReap
	reapDetachedRunner(cmd, logPath, "r", "s", func(_ context.Context, category, reason, detail string, exitCode int) error {
		got = capturedReap{called: true, category: category, reason: reason}
		return nil
	}, nil)
	if !got.called || got.category != "C" {
		t.Errorf("category = %q (called=%v), want C", got.category, got.called)
	}
	if got.reason != "worktree_provision" {
		t.Errorf("reason = %q", got.reason)
	}
}

// (2) Non-zero exit with NO runner_failed line → synthesized reason, category C.
func TestReapDetachedRunner_SynthesizesReasonWhenNoLine(t *testing.T) {
	logPath := writeReapLog(t, `not json`, `{"event":"stage_progress","turns":1}`)
	cmd := startedShellCmd(t, "exit 5")

	var got capturedReap
	reapDetachedRunner(cmd, logPath, "r", "s", func(_ context.Context, category, reason, detail string, exitCode int) error {
		got = capturedReap{called: true, category: category, reason: reason, exitCode: exitCode}
		return nil
	}, nil)
	if !got.called {
		t.Fatal("report was not called on a non-zero exit with no runner_failed line")
	}
	if got.category != "C" {
		t.Errorf("category = %q, want C", got.category)
	}
	if !strings.Contains(got.reason, "runner exited 5 before reporting a terminal state") {
		t.Errorf("reason = %q, want synthesized 'runner exited 5 before...'", got.reason)
	}
}

// (3) Zero exit with a NIL probe → no report (the pre-#2630 behavior: a caller
// that wired no probe keeps the zero-exit no-op). This is C9 (backward compat).
func TestReapDetachedRunner_ZeroExitNilProbeNoReport(t *testing.T) {
	logPath := writeReapLog(t, `{"event":"runner_completed","outcome":"ok"}`)
	cmd := startedShellCmd(t, "exit 0")

	called := false
	reapDetachedRunner(cmd, logPath, "r", "s", func(context.Context, string, string, string, int) error {
		called = true
		return nil
	}, nil)
	if called {
		t.Error("report was called on a zero exit with a nil probe; it must be a no-op")
	}
}

// A nil reporter is a safe no-op even on a non-zero exit (a caller with no
// backend client). Nothing to assert but the absence of a panic.
func TestReapDetachedRunner_NilReporterNoPanic(t *testing.T) {
	cmd := startedShellCmd(t, "exit 1")
	reapDetachedRunner(cmd, writeReapLog(t, `{"event":"runner_failed","reason":"x"}`), "r", "s", nil, nil)
}

// zeroReapBackoff overrides reapReportBackoff with a same-length slice of
// zero-duration sleeps under t.Cleanup, so retry tests exercise the loop without
// real sleeps while preserving the attempt bound (len+1). Restored on cleanup.
func zeroReapBackoff(t *testing.T) {
	t.Helper()
	saved := reapReportBackoff
	zeroed := make([]time.Duration, len(saved))
	reapReportBackoff = zeroed
	t.Cleanup(func() { reapReportBackoff = saved })
}

// (4) The report fails K times then succeeds → it is retried and the eventually
// successful call carries category C / the parsed reason / the exit code, proving
// the report DID land on retry rather than dropping the stuck-'dispatched' report
// (#1763).
func TestReapDetachedRunner_ReportRetriedThenSucceeds(t *testing.T) {
	zeroReapBackoff(t)
	const failFirst = 2 // fail attempts 0 and 1, succeed on attempt 2
	logPath := writeReapLog(t,
		`{"event":"runner_failed","reason":"worktree_provision","detail":"disk full"}`)
	cmd := startedShellCmd(t, "exit 9")

	calls := 0
	var got capturedReap
	reapDetachedRunner(cmd, logPath, "r", "s", func(_ context.Context, category, reason, detail string, exitCode int) error {
		calls++
		if calls <= failFirst {
			return fmt.Errorf("transient POST failure %d", calls)
		}
		got = capturedReap{called: true, category: category, reason: reason, detail: detail, exitCode: exitCode}
		return nil
	}, nil)

	if calls != failFirst+1 {
		t.Fatalf("report called %d times, want %d (K failures then success)", calls, failFirst+1)
	}
	if !got.called || got.category != "C" || got.reason != "worktree_provision" || got.detail != "disk full" || got.exitCode != 9 {
		t.Errorf("successful retry carried %+v, want category C / worktree_provision / disk full / exit 9", got)
	}
}

// (5) The report fails on EVERY attempt → the loop is bounded to
// len(reapReportBackoff)+1 attempts and the reaper returns cleanly via the
// fail-closed stderr fallback (previously untested) without panicking (#1763).
func TestReapDetachedRunner_ReportExhaustsRetries(t *testing.T) {
	zeroReapBackoff(t)
	logPath := writeReapLog(t, `{"event":"runner_failed","reason":"x","detail":"y"}`)
	cmd := startedShellCmd(t, "exit 1")

	calls := 0
	reapDetachedRunner(cmd, logPath, "r", "s", func(context.Context, string, string, string, int) error {
		calls++
		return fmt.Errorf("always fails")
	}, nil)

	if want := len(reapReportBackoff) + 1; calls != want {
		t.Errorf("report called %d times, want %d (the bound must hold)", calls, want)
	}
}

// zeroReapProbeBackoff overrides reapProbeBackoff with a same-length slice of
// zero-duration sleeps under t.Cleanup, so the settle-window loop runs without
// real sleeps while preserving the poll bound (len+1). Restored on cleanup.
func zeroReapProbeBackoff(t *testing.T) {
	t.Helper()
	saved := reapProbeBackoff
	reapProbeBackoff = make([]time.Duration, len(saved))
	t.Cleanup(func() { reapProbeBackoff = saved })
}

// TestReapDetachedRunner_ZeroExitStrandMatrix is the #2630 RECOVERY matrix
// (verification C1–C7 plus the awaiting_host_dispatch case operator condition 2
// required). Each case drives the REAL reapDetachedRunner over a REAL exit-0
// child with an injected constant-state probe and a recording reporter. Only
// 'dispatched' and 'running' — the states that mean the runner exited WITHOUT
// settling the stage — report a category-C strand; every non-terminal park/gate
// state and every terminal state must be a NO-OP, because reaping a
// legitimately-parked stage would destroy a live park.
//
// The allow-list, NOT !stageStateIsTerminal, is what makes this correct:
// awaiting_scope_decision / awaiting_input / awaiting_children / awaiting_approval
// / awaiting_host_dispatch are all NON-terminal yet legitimate zero-exit landing
// states. COUNTERFACTUAL (condition 5): replacing the positive allow-list with
// `!stageStateIsTerminal(state)` reddens awaiting_scope_decision (C3) and every
// other non-terminal park row here — proving the allow-list is load-bearing.
// Deleting the zero-exit probe entirely reddens the running_strand row (C1).
func TestReapDetachedRunner_ZeroExitStrandMatrix(t *testing.T) {
	zeroReapProbeBackoff(t)
	for _, tc := range []struct {
		name       string
		state      string
		wantReport bool
	}{
		{"running_strand", "running", true},                                // C1
		{"dispatched_strand", "dispatched", true},                          // C2
		{"awaiting_scope_decision_park", "awaiting_scope_decision", false}, // C3
		{"awaiting_input_park", "awaiting_input", false},                   // C4
		{"awaiting_children_park", "awaiting_children", false},             // C5
		{"awaiting_approval_gate", "awaiting_approval", false},             // C6
		{"succeeded_terminal", "succeeded", false},                         // C7
		{"awaiting_host_dispatch_park", "awaiting_host_dispatch", false},   // condition 2
		{"failed_terminal", "failed", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := startedShellCmd(t, "exit 0")
			calls := 0
			var got capturedReap
			report := func(_ context.Context, category, reason, detail string, exitCode int) error {
				calls++
				got = capturedReap{called: true, category: category, reason: reason, exitCode: exitCode}
				return nil
			}
			state := tc.state
			probe := func(context.Context) (string, error) { return state, nil }
			reapDetachedRunner(cmd, writeReapLog(t, `{"event":"runner_completed"}`), "r", "s", report, probe)

			if tc.wantReport {
				if calls != 1 {
					t.Fatalf("report called %d times, want exactly 1 for a %q strand", calls, state)
				}
				if got.category != "C" {
					t.Errorf("category = %q, want C", got.category)
				}
				if !strings.Contains(got.reason, "runner exited 0 without settling the stage") ||
					!strings.Contains(got.reason, state) {
					t.Errorf("reason = %q, want it to name the un-settled state %q", got.reason, state)
				}
				if got.exitCode != 0 {
					t.Errorf("exit_code = %d, want 0 (a clean-exit strand)", got.exitCode)
				}
			} else if calls != 0 {
				t.Errorf("report called %d times on state %q, want 0 (a park/terminal state must not be reaped)", calls, state)
			}
		})
	}
}

// TestReapDetachedRunner_ZeroExitProbeErrorFailsOpen is C8: a probe that errors
// reports NOTHING — an unreadable state is not proof of a strand, so the reaper
// fails open and leaves the dispatch watchdog as the backstop.
func TestReapDetachedRunner_ZeroExitProbeErrorFailsOpen(t *testing.T) {
	zeroReapProbeBackoff(t)
	cmd := startedShellCmd(t, "exit 0")
	called := false
	report := func(context.Context, string, string, string, int) error { called = true; return nil }
	probe := func(context.Context) (string, error) { return "", fmt.Errorf("backend down") }
	reapDetachedRunner(cmd, writeReapLog(t, `{"event":"x"}`), "r", "s", report, probe)
	if called {
		t.Error("report was called after a probe error; the reaper must fail open")
	}
}

// TestReapDetachedRunner_ZeroExitSettleWindowAbsorbsRace is C10: the exit-race
// absorber. A probe that returns 'running' on the first poll and a terminal
// state on a later poll must report NOTHING — the runner's terminal transition
// became visible within the settle window. COUNTERFACTUAL (condition 5):
// deleting the settle-window re-probe (reporting on the first probe alone)
// reddens this, because the first poll observed the not-yet-settled 'running'.
func TestReapDetachedRunner_ZeroExitSettleWindowAbsorbsRace(t *testing.T) {
	zeroReapProbeBackoff(t)
	cmd := startedShellCmd(t, "exit 0")
	called := false
	report := func(context.Context, string, string, string, int) error { called = true; return nil }
	polls := 0
	probe := func(context.Context) (string, error) {
		polls++
		if polls == 1 {
			return "running", nil // the terminal transition is not yet visible
		}
		return "succeeded", nil // settled by the next poll
	}
	reapDetachedRunner(cmd, writeReapLog(t, `{"event":"x"}`), "r", "s", report, probe)
	if called {
		t.Error("report was called despite the stage settling within the window; the settle window must absorb the exit race")
	}
	if polls < 2 {
		t.Errorf("probe polled %d times, want >=2 (the settle window must re-probe before reporting)", polls)
	}
}

// TestReapDetachedRunner_ZeroExitStrandReportRetries is C1's report-retry
// companion: a confirmed strand reuses the SAME bounded-backoff report loop the
// non-zero-exit path uses (reportDetachedFailureWithRetry), so a transient POST
// failure is retried rather than dropping the strand report.
func TestReapDetachedRunner_ZeroExitStrandReportRetries(t *testing.T) {
	zeroReapProbeBackoff(t)
	zeroReapBackoff(t)
	cmd := startedShellCmd(t, "exit 0")
	calls := 0
	report := func(_ context.Context, category, reason, detail string, exitCode int) error {
		calls++
		if calls == 1 {
			return fmt.Errorf("transient POST failure")
		}
		return nil
	}
	probe := func(context.Context) (string, error) { return "running", nil }
	reapDetachedRunner(cmd, writeReapLog(t, `{"event":"x"}`), "r", "s", report, probe)
	if calls != 2 {
		t.Errorf("strand report called %d times, want 2 (one transient failure then success)", calls)
	}
}

// parseDetachedRunnerFailure: the LAST runner_failed line wins, non-matching
// lines are ignored, and an unreadable path yields ("", "").
func TestParseDetachedRunnerFailure(t *testing.T) {
	t.Run("last runner_failed wins", func(t *testing.T) {
		p := writeReapLog(t,
			`{"event":"runner_failed","reason":"first","detail":"a"}`,
			`{"event":"stage_progress","turns":2}`,
			`{"event":"runner_failed","reason":"second","detail":"b"}`)
		reason, detail := parseDetachedRunnerFailure(p)
		if reason != "second" || detail != "b" {
			t.Errorf("(%q,%q), want (second,b)", reason, detail)
		}
	})
	t.Run("no runner_failed line", func(t *testing.T) {
		p := writeReapLog(t, `{"event":"runner_completed","outcome":"ok"}`)
		if reason, detail := parseDetachedRunnerFailure(p); reason != "" || detail != "" {
			t.Errorf("(%q,%q), want empty", reason, detail)
		}
	})
	t.Run("unreadable path", func(t *testing.T) {
		if reason, detail := parseDetachedRunnerFailure(filepath.Join(t.TempDir(), "absent.log")); reason != "" || detail != "" {
			t.Errorf("(%q,%q), want empty for a missing file", reason, detail)
		}
	})
	// The EXACT line shape fishhawk-runner emits on a version-skew refusal
	// (#4135), after the earlier version_skew_detected line: the reaper must
	// surface the named reason and the upgrade remedy, not a generic exit-3.
	t.Run("runner version_skew refusal", func(t *testing.T) {
		const wantDetail = "fishhawk-runner v0.4.0 is older than the backend's min_runner_version v0.5.0; upgrade fishhawk-runner to at least v0.5.0"
		p := writeReapLog(t,
			`{"event":"version_skew_detected","runner_version":"v0.4.0","min_required":"v0.5.0"}`,
			`{"event":"runner_failed","reason":"version_skew","detail":"`+wantDetail+`"}`)
		reason, detail := parseDetachedRunnerFailure(p)
		if reason != "version_skew" || detail != wantDetail {
			t.Errorf("(%q,%q), want (version_skew,%q)", reason, detail, wantDetail)
		}
	})
}

// Cross-boundary integration (#1747): a detached runner that writes a
// runner_failed line to its redirected log and exits non-zero drives the reaper
// to POST /v0/runs/{id}/stages/{id}/reap-failure with the parsed reason and
// category C — crossing the MCP-host → HTTP → handler seam via a real apiClient.
func TestSpawnRunnerStageDetached_ReaperReportsOverHTTP(t *testing.T) {
	type captured struct {
		path string
		body reapFailureRequest
	}
	gotCh := make(chan captured, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/reap-failure") {
			var b reapFailureRequest
			_ = json.NewDecoder(r.Body).Decode(&b)
			gotCh <- captured{path: r.URL.Path, body: b}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"transitioned":true,"stage_state":"failed"}`))
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	api := newAPIClient(config{backendURL: srv.URL, apiToken: "tok-test"})
	runID, stageID := uuid.New(), uuid.New()
	report := func(ctx context.Context, category, reason, detail string, exitCode int) error {
		_, err := api.ReportStageFailure(ctx, runID, stageID, 0, category, reason, detail, exitCode)
		return err
	}

	// Fake runner: emit a runner_failed line to stdout (redirected to the log by
	// spawnRunnerStageDetached) and exit non-zero.
	origCmd := runStageCommand
	runStageCommand = func(_ string, _ ...string) *exec.Cmd {
		return exec.Command("sh", "-c",
			`echo '{"event":"runner_failed","reason":"acceptance_preview_provision_failed","detail":"no port"}'; exit 7`)
	}
	t.Cleanup(func() { runStageCommand = origCmd })

	logPath, err := spawnRunnerStageDetached("/fake/runner", nil, os.Environ(),
		runID.String(), stageID.String(), report, nil)
	if err != nil {
		t.Fatalf("spawnRunnerStageDetached: %v", err)
	}
	t.Cleanup(func() { _ = os.Remove(logPath) })

	select {
	case c := <-gotCh:
		wantPath := "/v0/runs/" + runID.String() + "/stages/" + stageID.String() + "/reap-failure"
		if c.path != wantPath {
			t.Errorf("path = %q, want %q", c.path, wantPath)
		}
		if c.body.Category != "C" {
			t.Errorf("category = %q, want C", c.body.Category)
		}
		if c.body.Reason != "acceptance_preview_provision_failed" {
			t.Errorf("reason = %q", c.body.Reason)
		}
		if c.body.Detail != "no port" {
			t.Errorf("detail = %q", c.body.Detail)
		}
		if c.body.ExitCode != 7 {
			t.Errorf("exit_code = %d, want 7", c.body.ExitCode)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("reaper did not POST reap-failure within 5s")
	}
}

// --- (#1928) acceptance-dispatch admission on run_stage -----------------------

// TestRunStage_AcceptanceShortCircuit_NoSpawn: a synchronous acceptance
// run_stage whose admission short-circuits spawns NO runner and returns the
// settled stage.
func TestRunStage_AcceptanceShortCircuit_NoSpawn(t *testing.T) {
	fb, srv := newFakeBackend(t)
	fb.admissionShortCircuit = true
	r := newResolver(srv, nil)

	spawned := 0
	origCmd := runStageCommand
	runStageCommand = func(_ string, _ ...string) *exec.Cmd {
		spawned++
		return exec.Command("sh", "-c", "exit 0")
	}
	runStageLookPath = func(_ string) (string, error) { return "/fake/fishhawk-runner", nil }
	t.Cleanup(func() { runStageCommand = origCmd })

	runID := uuid.New()
	acceptanceID := uuid.NewString()
	seedStages(fb, runID,
		Stage{ID: uuid.NewString(), RunID: runID.String(), Type: "plan", State: "succeeded"},
		Stage{ID: uuid.NewString(), RunID: runID.String(), Type: "implement", State: "succeeded"},
		Stage{ID: acceptanceID, RunID: runID.String(), Type: "acceptance", State: "pending"},
	)

	_, out, err := r.runStage(context.Background(), nil, RunStageInput{
		RunID: runID.String(), Workflow: "feature_change", Stage: "acceptance", GitHubRepo: "x/y",
	})
	if err != nil {
		t.Fatalf("runStage: %v", err)
	}
	if spawned != 0 {
		t.Errorf("a short-circuited acceptance run_stage must spawn NO runner, got %d", spawned)
	}
	if out.StageState != "succeeded" {
		t.Errorf("StageState = %q, want succeeded (settled)", out.StageState)
	}
	if out.Outcome != "short_circuited" {
		t.Errorf("Outcome = %q, want short_circuited", out.Outcome)
	}
	var noted bool
	for _, w := range out.Warnings {
		if strings.Contains(w, plan.AcceptanceVerdictNotValidated) {
			noted = true
		}
		if passedWordRe.MatchString(w) {
			t.Errorf("short-circuit warning must not name a passed verdict (#2458): %q", w)
		}
	}
	if !noted {
		t.Errorf("missing the short-circuit note naming %q; warnings: %v", plan.AcceptanceVerdictNotValidated, out.Warnings)
	}
}

// TestRunStage_AcceptanceNeedsTarget_NoSpawnNoMarker (#1953): a needs_target
// admission whose declared target is unreachable REFUSES to spawn — no
// host-dispatch marker, no runner — and returns outcome=needs_target naming the
// expected head SHA. The stage stays pending for a clean re-dispatch.
func TestRunStage_AcceptanceNeedsTarget_NoSpawnNoMarker(t *testing.T) {
	origAttempts := acceptanceQuickProbeAttempts
	acceptanceQuickProbeAttempts = 1
	t.Cleanup(func() { acceptanceQuickProbeAttempts = origAttempts })

	// A target host that nothing listens on -> probe unreachable -> refuse.
	target := healthzServer(t, http.StatusOK, `{"git_sha":"abc1234def"}`)
	targetHost := hostOf(target.URL)
	target.Close()

	fb, srv := newFakeBackend(t)
	fb.admissionShortCircuit = false
	fb.admissionNeedsTarget = true
	fb.admissionTargetHosts = []string{targetHost}
	fb.admissionExpectedHeadSHA = probeExpectedSHA
	r := newResolver(srv, nil)

	spawned := 0
	origCmd := runStageCommand
	runStageCommand = func(_ string, _ ...string) *exec.Cmd {
		spawned++
		return exec.Command("sh", "-c", "exit 0")
	}
	runStageLookPath = func(_ string) (string, error) { return "/fake/fishhawk-runner", nil }
	t.Cleanup(func() { runStageCommand = origCmd })

	runID := uuid.New()
	acceptanceID := uuid.NewString()
	accUUID, _ := uuid.Parse(acceptanceID)
	seedStages(fb, runID,
		Stage{ID: uuid.NewString(), RunID: runID.String(), Type: "plan", State: "succeeded"},
		Stage{ID: uuid.NewString(), RunID: runID.String(), Type: "implement", State: "succeeded"},
		Stage{ID: acceptanceID, RunID: runID.String(), Type: "acceptance", State: "pending"},
	)

	_, out, err := r.runStage(context.Background(), nil, RunStageInput{
		RunID: runID.String(), Workflow: "feature_change", Stage: "acceptance", GitHubRepo: "x/y",
	})
	if err != nil {
		t.Fatalf("runStage: %v", err)
	}
	if spawned != 0 {
		t.Errorf("a needs_target refusal must spawn NO runner, got %d", spawned)
	}
	if n := fb.hostDispatchCalledByID[accUUID]; n != 0 {
		t.Errorf("host-dispatch marker calls = %d, want 0 (refusal fires before the marker)", n)
	}
	if out.Outcome != "needs_target" {
		t.Errorf("Outcome = %q, want needs_target", out.Outcome)
	}
	if out.NeedsTarget == nil {
		t.Fatal("NeedsTarget = nil, want the structured refusal")
	}
	if out.NeedsTarget.ExpectedHeadSHA != probeExpectedSHA || out.NeedsTarget.TargetHost != targetHost {
		t.Errorf("NeedsTarget = %+v, want host=%q sha=%q", out.NeedsTarget, targetHost, probeExpectedSHA)
	}
}

// TestRunStage_AcceptanceDeclaredUnregistered_NoProbeNoSpawn pins run_stage's
// provisioning wire (#4659 / #3796): the resolved acceptance stage row declares
// target.provisioner "sandbox" and nothing registers it, so the verb refuses
// needs_target with Code acceptance_provisioner_unregistered: no probe, no
// marker, no spawn. The target serves the EXPECTED sha: were the declaration
// not passed into the gate, the undeclared stage would be probed, verify, and
// spawn.
func TestRunStage_AcceptanceDeclaredUnregistered_NoProbeNoSpawn(t *testing.T) {
	shrinkProbeAttempts(t)
	targetHost, hits := countingHealthz(t, probeExpectedSHA)

	fb, srv := newFakeBackend(t)
	fb.admissionNeedsTarget = true
	fb.admissionTargetHosts = []string{targetHost}
	fb.admissionExpectedHeadSHA = probeExpectedSHA
	r := newResolver(srv, nil)

	spawned := 0
	origCmd := runStageCommand
	runStageCommand = func(_ string, _ ...string) *exec.Cmd {
		spawned++
		return exec.Command("sh", "-c", "exit 0")
	}
	runStageLookPath = func(_ string) (string, error) { return "/fake/fishhawk-runner", nil }
	t.Cleanup(func() { runStageCommand = origCmd })

	runID := uuid.New()
	acceptanceID := uuid.NewString()
	accUUID, _ := uuid.Parse(acceptanceID)
	seedStages(fb, runID,
		Stage{ID: uuid.NewString(), RunID: runID.String(), Type: "plan", State: "succeeded"},
		Stage{ID: uuid.NewString(), RunID: runID.String(), Type: "implement", State: "succeeded"},
		Stage{ID: acceptanceID, RunID: runID.String(), Type: "acceptance", State: "pending", AcceptanceProvisioner: "sandbox"},
	)

	_, out, err := r.runStage(context.Background(), nil, RunStageInput{
		RunID: runID.String(), Workflow: "feature_change", Stage: "acceptance", GitHubRepo: "x/y",
	})
	if err != nil {
		t.Fatalf("runStage: %v", err)
	}
	if out.NeedsTarget == nil || out.NeedsTarget.Code != acceptanceProvisionerUnregisteredCode {
		t.Fatalf("NeedsTarget = %+v (outcome %q), want Code %s (declared provisioner not wired into the gate?)",
			out.NeedsTarget, out.Outcome, acceptanceProvisionerUnregisteredCode)
	}
	if !strings.Contains(out.NeedsTarget.Detail, "FISHHAWK_ACCEPTANCE_PROVISIONER_SANDBOX_CMD") {
		t.Errorf("refusal detail = %q, want the registry variable named", out.NeedsTarget.Detail)
	}
	if spawned != 0 {
		t.Errorf("an unregistered declaration must spawn NO runner, got %d", spawned)
	}
	if n := fb.hostDispatchCalledByID[accUUID]; n != 0 {
		t.Errorf("host-dispatch marker calls = %d, want 0", n)
	}
	if n := atomic.LoadInt64(hits); n != 0 {
		t.Errorf("probe requests = %d, want 0", n)
	}
}

// TestRunStage_AcceptanceNeedsTargetVerified_SpawnsAsToday (#1953): a
// needs_target admission whose declared target is VERIFIED (serves the merge
// candidate) proceeds to spawn exactly as today.
func TestRunStage_AcceptanceNeedsTargetVerified_SpawnsAsToday(t *testing.T) {
	target := healthzServer(t, http.StatusOK, `{"git_sha":"abc1234def"}`)

	fb, srv := newFakeBackend(t)
	fb.admissionNeedsTarget = true
	fb.admissionTargetHosts = []string{hostOf(target.URL)}
	fb.admissionExpectedHeadSHA = probeExpectedSHA
	r := newResolver(srv, nil)
	argv := captureArgv(t)

	runID := uuid.New()
	acceptanceID := uuid.NewString()
	accUUID, _ := uuid.Parse(acceptanceID)
	seedStages(fb, runID,
		Stage{ID: uuid.NewString(), RunID: runID.String(), Type: "plan", State: "succeeded"},
		Stage{ID: uuid.NewString(), RunID: runID.String(), Type: "implement", State: "succeeded"},
		Stage{ID: acceptanceID, RunID: runID.String(), Type: "acceptance", State: "pending"},
	)

	_, out, err := r.runStage(context.Background(), nil, RunStageInput{
		RunID: runID.String(), Workflow: "feature_change", Stage: "acceptance", GitHubRepo: "x/y",
	})
	if err != nil {
		t.Fatalf("runStage: %v", err)
	}
	if out.Outcome == "needs_target" || out.NeedsTarget != nil {
		t.Errorf("a verified target must proceed, got needs_target refusal: %+v", out.NeedsTarget)
	}
	if joined := strings.Join(*argv, " "); !strings.Contains(joined, "--stage acceptance") {
		t.Errorf("spawned argv missing --stage acceptance: %s", joined)
	}
	if n := fb.hostDispatchCalledByID[accUUID]; n != 1 {
		t.Errorf("host-dispatch marker calls = %d, want 1 (verified proceeds to spawn)", n)
	}
}

// TestRunStage_AcceptanceAdmissionFalse_SpawnsAsToday: short_circuited:false
// spawns exactly as today with the acceptance argv and no short-circuit warning.
func TestRunStage_AcceptanceAdmissionFalse_SpawnsAsToday(t *testing.T) {
	fb, srv := newFakeBackend(t)
	fb.admissionShortCircuit = false
	r := newResolver(srv, nil)
	argv := captureArgv(t)

	runID := uuid.New()
	acceptanceID := uuid.NewString()
	seedStages(fb, runID,
		Stage{ID: uuid.NewString(), RunID: runID.String(), Type: "plan", State: "succeeded"},
		Stage{ID: uuid.NewString(), RunID: runID.String(), Type: "implement", State: "succeeded"},
		Stage{ID: acceptanceID, RunID: runID.String(), Type: "acceptance", State: "pending"},
	)

	_, out, err := r.runStage(context.Background(), nil, RunStageInput{
		RunID: runID.String(), Workflow: "feature_change", Stage: "acceptance", GitHubRepo: "x/y",
	})
	if err != nil {
		t.Fatalf("runStage: %v", err)
	}
	if joined := strings.Join(*argv, " "); !strings.Contains(joined, "--stage acceptance") {
		t.Errorf("spawned argv missing --stage acceptance: %s", joined)
	}
	for _, w := range out.Warnings {
		if strings.Contains(w, "short-circuited") || strings.Contains(w, "fail-open") {
			t.Errorf("no short-circuit / fail-open warning on the normal no-op path; got %q", w)
		}
	}
}

// TestRunStage_AcceptanceAdmissionError_FailsOpen: an admission error appends a
// warning and the run_stage spawns as today.
func TestRunStage_AcceptanceAdmissionError_FailsOpen(t *testing.T) {
	fb, srv := newFakeBackend(t)
	fb.admissionStatus = http.StatusInternalServerError
	r := newResolver(srv, nil)

	spawned := 0
	origCmd := runStageCommand
	runStageCommand = func(_ string, _ ...string) *exec.Cmd {
		spawned++
		return exec.Command("sh", "-c", "exit 0")
	}
	runStageLookPath = func(_ string) (string, error) { return "/fake/fishhawk-runner", nil }
	t.Cleanup(func() { runStageCommand = origCmd })

	runID := uuid.New()
	acceptanceID := uuid.NewString()
	seedStages(fb, runID,
		Stage{ID: uuid.NewString(), RunID: runID.String(), Type: "plan", State: "succeeded"},
		Stage{ID: uuid.NewString(), RunID: runID.String(), Type: "implement", State: "succeeded"},
		Stage{ID: acceptanceID, RunID: runID.String(), Type: "acceptance", State: "pending"},
	)

	_, out, err := r.runStage(context.Background(), nil, RunStageInput{
		RunID: runID.String(), Workflow: "feature_change", Stage: "acceptance", GitHubRepo: "x/y",
	})
	if err != nil {
		t.Fatalf("runStage must fail open on an admission error, got: %v", err)
	}
	if spawned != 1 {
		t.Errorf("an admission error must fall through to spawn, got %d spawns", spawned)
	}
	var warned bool
	for _, w := range out.Warnings {
		if strings.Contains(w, "acceptance-admission pre-check failed") {
			warned = true
		}
	}
	if !warned {
		t.Errorf("missing the fail-open admission warning; warnings: %v", out.Warnings)
	}
}

// TestRunStage_AcceptanceAdmissionAuthzRejection_FailsClosed pins the #1928 authz
// concern: a 4xx admission rejection (403 cross_run_admission) is NOT a fail-open
// condition — the run_stage must HALT with a tool error and spawn NO runner rather
// than proceed after the run-subject authorization boundary rejected the request.
func TestRunStage_AcceptanceAdmissionAuthzRejection_FailsClosed(t *testing.T) {
	fb, srv := newFakeBackend(t)
	fb.admissionStatus = http.StatusForbidden
	r := newResolver(srv, nil)

	spawned := 0
	origCmd := runStageCommand
	runStageCommand = func(_ string, _ ...string) *exec.Cmd {
		spawned++
		return exec.Command("sh", "-c", "exit 0")
	}
	runStageLookPath = func(_ string) (string, error) { return "/fake/fishhawk-runner", nil }
	t.Cleanup(func() { runStageCommand = origCmd })

	runID := uuid.New()
	acceptanceID := uuid.NewString()
	seedStages(fb, runID,
		Stage{ID: uuid.NewString(), RunID: runID.String(), Type: "plan", State: "succeeded"},
		Stage{ID: uuid.NewString(), RunID: runID.String(), Type: "implement", State: "succeeded"},
		Stage{ID: acceptanceID, RunID: runID.String(), Type: "acceptance", State: "pending"},
	)

	_, _, err := r.runStage(context.Background(), nil, RunStageInput{
		RunID: runID.String(), Workflow: "feature_change", Stage: "acceptance", GitHubRepo: "x/y",
	})
	if err == nil {
		t.Fatal("a 4xx admission rejection must fail closed with a tool error, got nil")
	}
	if !strings.Contains(err.Error(), "rejected the dispatch") {
		t.Errorf("error = %q, want it to name the admission rejection", err)
	}
	if spawned != 0 {
		t.Errorf("a fail-closed admission rejection must spawn NO runner, got %d", spawned)
	}
}

// TestRunStage_AcceptanceAdmissionBareRoute404_FailsOpen pins the #1937 version-skew
// carve-out: a NEW fishhawk-mcp pointed at an OLD fishhawkd that never registered the
// acceptance-admission route answers from its stdlib http.ServeMux with the plain-text
// "404 page not found" and NO JSON error envelope, so apiError.Code is empty. That bare
// route-absent 404 must be reclassified into the transport fail-open path (NOT the 4xx
// fail-closed halt) so a version skew does not wedge every acceptance dispatch: nil
// error, exactly one spawn, and a warning naming probable version skew.
func TestRunStage_AcceptanceAdmissionBareRoute404_FailsOpen(t *testing.T) {
	fb, srv := newFakeBackend(t)
	fb.admissionStatus = http.StatusNotFound
	fb.admissionErrBody = "404 page not found\n" // exact stdlib http.NotFound body
	r := newResolver(srv, nil)

	spawned := 0
	origCmd := runStageCommand
	runStageCommand = func(_ string, _ ...string) *exec.Cmd {
		spawned++
		return exec.Command("sh", "-c", "exit 0")
	}
	runStageLookPath = func(_ string) (string, error) { return "/fake/fishhawk-runner", nil }
	t.Cleanup(func() { runStageCommand = origCmd })

	runID := uuid.New()
	acceptanceID := uuid.NewString()
	seedStages(fb, runID,
		Stage{ID: uuid.NewString(), RunID: runID.String(), Type: "plan", State: "succeeded"},
		Stage{ID: uuid.NewString(), RunID: runID.String(), Type: "implement", State: "succeeded"},
		Stage{ID: acceptanceID, RunID: runID.String(), Type: "acceptance", State: "pending"},
	)

	_, out, err := r.runStage(context.Background(), nil, RunStageInput{
		RunID: runID.String(), Workflow: "feature_change", Stage: "acceptance", GitHubRepo: "x/y",
	})
	if err != nil {
		t.Fatalf("a bare route-absent 404 must fail OPEN (version skew), got: %v", err)
	}
	if spawned != 1 {
		t.Errorf("a bare 404 must fall through to spawn, got %d spawns", spawned)
	}
	var warned bool
	for _, w := range out.Warnings {
		if strings.Contains(w, "may predate the admission endpoint (version skew)") {
			warned = true
		}
	}
	if !warned {
		t.Errorf("missing the version-skew fail-open warning; warnings: %v", out.Warnings)
	}
}

// TestRunStage_AcceptanceAdmissionStageNotFound404_FailsClosed pins the other side of
// the #1937 carve-out: a 404 whose body DID decode into the OpenAPI error envelope
// (Code=="stage_not_found") is the registered handler positively saying "no such
// stage" — the backend evaluated the request and rejected it, so it stays in the 4xx
// fail-closed class: non-nil "rejected the dispatch" error and NO spawn.
func TestRunStage_AcceptanceAdmissionStageNotFound404_FailsClosed(t *testing.T) {
	fb, srv := newFakeBackend(t)
	fb.admissionStatus = http.StatusNotFound
	fb.admissionErrBody = `{"error":{"code":"stage_not_found","message":"no such stage"}}`
	r := newResolver(srv, nil)

	spawned := 0
	origCmd := runStageCommand
	runStageCommand = func(_ string, _ ...string) *exec.Cmd {
		spawned++
		return exec.Command("sh", "-c", "exit 0")
	}
	runStageLookPath = func(_ string) (string, error) { return "/fake/fishhawk-runner", nil }
	t.Cleanup(func() { runStageCommand = origCmd })

	runID := uuid.New()
	acceptanceID := uuid.NewString()
	seedStages(fb, runID,
		Stage{ID: uuid.NewString(), RunID: runID.String(), Type: "plan", State: "succeeded"},
		Stage{ID: uuid.NewString(), RunID: runID.String(), Type: "implement", State: "succeeded"},
		Stage{ID: acceptanceID, RunID: runID.String(), Type: "acceptance", State: "pending"},
	)

	_, _, err := r.runStage(context.Background(), nil, RunStageInput{
		RunID: runID.String(), Workflow: "feature_change", Stage: "acceptance", GitHubRepo: "x/y",
	})
	if err == nil {
		t.Fatal("a body-decoded stage_not_found 404 must fail closed with a tool error, got nil")
	}
	if !strings.Contains(err.Error(), "rejected the dispatch") {
		t.Errorf("error = %q, want it to name the admission rejection", err)
	}
	if spawned != 0 {
		t.Errorf("a fail-closed stage_not_found 404 must spawn NO runner, got %d", spawned)
	}
}

// TestRunStage_AcceptanceAdmissionBareRoute404_StageNotDispatchable_Halts pins
// the #1999 precedence: even the #1937 bare-404 version-skew carve-out must not
// override a POSITIVELY OBSERVED non-dispatchable stage state. When the bare
// route-absent 404 combines with a stage left 'running' by a mid-walk failure,
// the acceptanceStageState re-check at run_stage.go:853 wins over the skewWarn
// fail-open return at run_stage.go:857 — the dispatch halts with no spawn,
// exactly as the non-skew #1928 case does.
func TestRunStage_AcceptanceAdmissionBareRoute404_StageNotDispatchable_Halts(t *testing.T) {
	fb, srv := newFakeBackend(t)
	fb.admissionStatus = http.StatusNotFound
	fb.admissionErrBody = "404 page not found\n" // exact stdlib http.NotFound body
	fb.admissionLeavesRunning = true
	r := newResolver(srv, nil)

	spawned := 0
	origCmd := runStageCommand
	runStageCommand = func(_ string, _ ...string) *exec.Cmd {
		spawned++
		return exec.Command("sh", "-c", "exit 0")
	}
	runStageLookPath = func(_ string) (string, error) { return "/fake/fishhawk-runner", nil }
	t.Cleanup(func() {
		runStageCommand = origCmd
		runStageLookPath = exec.LookPath
	})

	runID := uuid.New()
	acceptanceID := uuid.NewString()
	seedStages(fb, runID,
		Stage{ID: uuid.NewString(), RunID: runID.String(), Type: "plan", State: "succeeded"},
		Stage{ID: uuid.NewString(), RunID: runID.String(), Type: "implement", State: "succeeded"},
		Stage{ID: acceptanceID, RunID: runID.String(), Type: "acceptance", State: "pending"},
	)

	_, _, err := r.runStage(context.Background(), nil, RunStageInput{
		RunID: runID.String(), Workflow: "feature_change", Stage: "acceptance", GitHubRepo: "x/y",
	})
	if err == nil {
		t.Fatal("a bare-404 skew combined with a non-dispatchable stage must still halt, got nil")
	}
	if !strings.Contains(err.Error(), "double-driving") {
		t.Errorf("error = %q, want it to name the double-drive guard (stage-state re-check must win over skewWarn)", err)
	}
	if spawned != 0 {
		t.Errorf("a stage left 'running' must spawn NO runner even under the bare-404 skew carve-out, got %d", spawned)
	}
}

// TestRunStage_AcceptanceAdmissionError_StageLeftRunning_FailsClosed pins the
// #1928 mid-walk concern: when the admission call 500s AND the failed short-circuit
// walk left the target stage 'running', the fail-open re-check observes the
// non-dispatchable state and HALTS rather than spawning a second runner against a
// partially-settled acceptance stage.
func TestRunStage_AcceptanceAdmissionError_StageLeftRunning_FailsClosed(t *testing.T) {
	fb, srv := newFakeBackend(t)
	fb.admissionStatus = http.StatusInternalServerError
	fb.admissionLeavesRunning = true
	r := newResolver(srv, nil)

	spawned := 0
	origCmd := runStageCommand
	runStageCommand = func(_ string, _ ...string) *exec.Cmd {
		spawned++
		return exec.Command("sh", "-c", "exit 0")
	}
	runStageLookPath = func(_ string) (string, error) { return "/fake/fishhawk-runner", nil }
	t.Cleanup(func() { runStageCommand = origCmd })

	runID := uuid.New()
	acceptanceID := uuid.NewString()
	seedStages(fb, runID,
		Stage{ID: uuid.NewString(), RunID: runID.String(), Type: "plan", State: "succeeded"},
		Stage{ID: uuid.NewString(), RunID: runID.String(), Type: "implement", State: "succeeded"},
		Stage{ID: acceptanceID, RunID: runID.String(), Type: "acceptance", State: "pending"},
	)

	_, _, err := r.runStage(context.Background(), nil, RunStageInput{
		RunID: runID.String(), Workflow: "feature_change", Stage: "acceptance", GitHubRepo: "x/y",
	})
	if err == nil {
		t.Fatal("a mid-walk 500 that left the stage running must fail closed, got nil")
	}
	if !strings.Contains(err.Error(), "double-driving") {
		t.Errorf("error = %q, want it to name the double-drive guard", err)
	}
	if spawned != 0 {
		t.Errorf("a stage left 'running' must spawn NO runner, got %d", spawned)
	}
}

// TestRunStage_AcceptanceShortCircuit_PostFetchFailure pins the #1928
// untested-error-path concern: when the short-circuit fires but the
// post-short-circuit stage fetch fails, the run still returns success with NO
// spawn — the degraded output carries the warning and an empty StageState.
func TestRunStage_AcceptanceShortCircuit_PostFetchFailure(t *testing.T) {
	fb, srv := newFakeBackend(t)
	fb.admissionShortCircuit = true
	// A known verdict needs no extra refresh. Resolution, sibling guard and
	// self-host advisory precede the post-short-circuit fetch. Unlike the
	// dispatch post-fetch test this path is NOT exposed to the #2687 reaper hazard:
	// the acceptance short-circuit spawns NO runner (spawned stays 0 below), so
	// there is no detached reaper issuing a concurrent GET /stages probe and the
	// ordinal is single-reader by construction — hence this test needs no spawn
	// stub, only the shared count pin.
	fb.stagesFailOnCall = postDispatchStagesCall
	r := newResolver(srv, nil)

	spawned := 0
	origCmd := runStageCommand
	runStageCommand = func(_ string, _ ...string) *exec.Cmd {
		spawned++
		return exec.Command("sh", "-c", "exit 0")
	}
	runStageLookPath = func(_ string) (string, error) { return "/fake/fishhawk-runner", nil }
	t.Cleanup(func() { runStageCommand = origCmd })

	runID := uuid.New()
	acceptanceID := uuid.NewString()
	seedStages(fb, runID,
		Stage{ID: uuid.NewString(), RunID: runID.String(), Type: "plan", State: "succeeded"},
		Stage{ID: uuid.NewString(), RunID: runID.String(), Type: "implement", State: "succeeded"},
		Stage{ID: acceptanceID, RunID: runID.String(), Type: "acceptance", State: "pending", AcceptanceProvisionEntitlement: "enabled"},
	)

	_, out, err := r.runStage(context.Background(), nil, RunStageInput{
		RunID: runID.String(), Workflow: "feature_change", Stage: "acceptance", GitHubRepo: "x/y",
	})
	if err != nil {
		t.Fatalf("a post-short-circuit fetch failure must still return success, got: %v", err)
	}
	if spawned != 0 {
		t.Errorf("a short-circuited acceptance run_stage must spawn NO runner, got %d", spawned)
	}
	if out.StageState != "" {
		t.Errorf("StageState = %q, want empty (degraded fetch)", out.StageState)
	}
	if out.StageWaitStatus != nil {
		t.Errorf("StageWaitStatus = %+v, want nil (degraded fetch)", out.StageWaitStatus)
	}
	var fetchWarn, scNote bool
	for _, w := range out.Warnings {
		if strings.Contains(w, "post-short-circuit stage fetch failed") {
			fetchWarn = true
		}
		if strings.Contains(w, plan.AcceptanceVerdictNotValidated) {
			scNote = true
		}
		if passedWordRe.MatchString(w) {
			t.Errorf("short-circuit warning must not name a passed verdict (#2458): %q", w)
		}
	}
	if !fetchWarn {
		t.Errorf("missing the degraded-fetch warning; warnings: %v", out.Warnings)
	}
	if !scNote {
		t.Errorf("missing the short-circuit note naming %q; warnings: %v", plan.AcceptanceVerdictNotValidated, out.Warnings)
	}
	// Ordinal precondition (shared with TestDispatchStage_PostFetchFailureWarnsNoError):
	// exactly postDispatchStagesCall reads fired, so the injected 500 landed on the
	// post-short-circuit fetch. A shifted or extra read fails here by name rather
	// than silently moving the injection onto a different call.
	fb.mu.Lock()
	gotCalls := fb.stagesCalledByID[runID]
	fb.mu.Unlock()
	if gotCalls != postDispatchStagesCall {
		t.Errorf("GET /stages read %d times for the run, want %d — a shifted or extra stages read means the injected 500 no longer lands on the post-short-circuit fetch", gotCalls, postDispatchStagesCall)
	}
}

// TestAcceptanceShortCircuitWarning_Renders (#2458) pins the shared renderer's
// wording against the three admission shapes the backend can return. The
// basis-bearing expectation is plan.AcceptanceVerdictNotValidated — the SAME
// constant backend/internal/orchestrator's emitAcceptanceOutcomeShortCircuit
// marshals into the acceptance_outcome_recorded payload, not a duplicated
// literal — so a future change to the recorded verdict fails this test until
// the warning follows it. The out-of-scope case must name the
// acceptance_skipped_out_of_scope marker and NO verdict (that path records no
// verdict at all, #1657); no case may contain the word "passed" (the exact
// defect #2458 closed: no short-circuit path ever records a passed verdict).
func TestAcceptanceShortCircuitWarning_Renders(t *testing.T) {
	cases := []struct {
		name            string
		res             *AcceptanceAdmissionResult
		noSpawnEvidence bool
	}{
		{name: "out_of_scope_skip", res: &AcceptanceAdmissionResult{Kind: "out_of_scope_skip", Basis: ""}},
		{name: "empty_criteria", res: &AcceptanceAdmissionResult{Kind: "empty_criteria", Basis: plan.AcceptanceBasisEmptyCriteria}},
		{name: "all_skip_with_basis", res: &AcceptanceAdmissionResult{Kind: "all_skip_with_basis", Basis: plan.AcceptanceBasisAllSkipWithBasis}},
		{name: "basis_bearing_no_spawn_evidence", res: &AcceptanceAdmissionResult{Kind: "empty_criteria", Basis: plan.AcceptanceBasisEmptyCriteria}, noSpawnEvidence: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := acceptanceShortCircuitWarning(tc.res, tc.noSpawnEvidence)

			if passedWordRe.MatchString(got) {
				t.Errorf("rendered warning must not contain the word %q: %s", "passed", got)
			}
			if !strings.Contains(strings.ToLower(got), "zero acceptance criteria were verified") {
				t.Errorf("rendered warning must state zero criteria were verified: %s", got)
			}

			if tc.res.Basis != "" {
				if !strings.Contains(got, plan.AcceptanceVerdictNotValidated) {
					t.Errorf("basis-bearing warning must name %q: %s", plan.AcceptanceVerdictNotValidated, got)
				}
			} else {
				if strings.Contains(got, plan.AcceptanceVerdictNotValidated) {
					t.Errorf("out-of-scope warning must NOT name a verdict: %s", got)
				}
				if !strings.Contains(got, auditCategoryAcceptanceSkippedOutOfScope) {
					t.Errorf("out-of-scope warning must name the skip marker %q: %s", auditCategoryAcceptanceSkippedOutOfScope, got)
				}
			}

			if tc.noSpawnEvidence && !strings.Contains(got, "no spawn evidence recorded") {
				t.Errorf("noSpawnEvidence=true must keep the 'no spawn evidence recorded' clause: %s", got)
			}
			if !tc.noSpawnEvidence && strings.Contains(got, "no spawn evidence recorded") {
				t.Errorf("noSpawnEvidence=false must NOT carry the 'no spawn evidence recorded' clause: %s", got)
			}
		})
	}
}

// --- #2479: transport-conditional working_dir resolution ---

// TestRunStage_HTTPTransportRefusesOmittedWorkingDir drives the real handler on
// an httpTransport resolver with working_dir OMITTED and asserts the OUTCOME: an
// error naming working_dir, no runner spawned, and NO committed state (the
// fakeBackend recorded no host-dispatch marker). The no-state assertion lands on
// state, not error identity, per the counterfactual rule's committed-state
// clause — for a NON-acceptance (implement) stage run_stage's earliest
// state-committing side effect is the host-dispatch marker (#2479). The
// acceptance verb has an even earlier one (the admission POST); it is pinned
// separately by TestRunStage_HTTPTransportRefusesOmittedWorkingDir_NoAdmission.
func TestRunStage_HTTPTransportRefusesOmittedWorkingDir(t *testing.T) {
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)
	r.httpTransport = true
	calls := captureAllArgv(t)

	runID := uuid.New()
	stageID := uuid.New()
	seedStageOfType(fb, runID, stageID, "implement", "pending")

	_, _, err := r.runStage(context.Background(), nil, RunStageInput{
		RunID: runID.String(), Workflow: "feature_change", Stage: "implement",
		GitHubRepo: "x/y", PushAndOpenPR: boolPtr(false),
		// working_dir intentionally omitted.
	})
	if err == nil {
		t.Fatal("expected a refusal error when working_dir is omitted over HTTP")
	}
	if !strings.Contains(err.Error(), "working_dir") {
		t.Errorf("error should name working_dir; got %v", err)
	}
	if len(*calls) != 0 {
		t.Errorf("runner spawned despite the refusal: %v", *calls)
	}
	if n := fb.hostDispatchCalledByID[stageID]; n != 0 {
		t.Errorf("host-dispatch marker called %d times, want 0 (refusal must commit no state)", n)
	}
}

// TestRunStage_HTTPTransportRefusesOmittedWorkingDir_NoAdmission extends the
// no-state ordering control to the ACCEPTANCE verb's EARLIEST state-committing
// side effect: the acceptance-dispatch admission POST (#1928). For an acceptance
// run_stage the admission call precedes the host-dispatch marker AND can settle
// the stage server-side (short-circuit to a not_validated verdict, #2347), so
// it — not the marker — is the earliest observable side effect. working_dir is
// resolved at step (1z), ahead of the admission call, so an omitted working_dir over HTTP
// must refuse BEFORE any admission POST fires.
//
// The assertion lands on state (admissionCalledByID == 0), not error identity:
// a regression that moved working_dir resolution after the admission call would
// fire it once (admissionShortCircuit is set, so it would also settle the stage)
// and turn this red — which asserting the error string alone could never catch
// (#2479, fix-up per approval condition 3 / test-vacuity concern).
func TestRunStage_HTTPTransportRefusesOmittedWorkingDir_NoAdmission(t *testing.T) {
	fb, srv := newFakeBackend(t)
	// If admission were ever reached it would short-circuit the stage to a
	// settled verdict — a committed state change the refusal must prevent.
	fb.admissionShortCircuit = true
	r := newResolver(srv, nil)
	r.httpTransport = true
	calls := captureAllArgv(t)

	runID := uuid.New()
	acceptanceID := uuid.New()
	seedStages(fb, runID,
		Stage{ID: uuid.NewString(), RunID: runID.String(), Type: "plan", State: "succeeded"},
		Stage{ID: uuid.NewString(), RunID: runID.String(), Type: "implement", State: "succeeded"},
		Stage{ID: acceptanceID.String(), RunID: runID.String(), Type: "acceptance", State: "pending"},
	)

	_, _, err := r.runStage(context.Background(), nil, RunStageInput{
		RunID: runID.String(), Workflow: "feature_change", Stage: "acceptance",
		GitHubRepo: "x/y",
		// working_dir intentionally omitted.
	})
	// Non-fatal on the error precheck so the state assertions below ALWAYS run:
	// under the deleted-control counterfactual the refusal error disappears AND
	// the admission POST fires, and the load-bearing RED must land on the latter.
	if err == nil {
		t.Error("expected a refusal error when working_dir is omitted over HTTP")
	} else if !strings.Contains(err.Error(), "working_dir") {
		t.Errorf("error should name working_dir; got %v", err)
	}
	if len(*calls) != 0 {
		t.Errorf("runner spawned despite the refusal: %v", *calls)
	}
	// The earliest state-committing side effect of an acceptance run_stage — the
	// admission POST — must NOT have fired. This is the load-bearing ordering
	// assertion the marker-only check could not make.
	if n := fb.admissionCalledByID[acceptanceID]; n != 0 {
		t.Errorf("acceptance-admission POST called %d times, want 0 (refusal must precede the earliest admission side effect)", n)
	}
	if n := fb.hostDispatchCalledByID[acceptanceID]; n != 0 {
		t.Errorf("host-dispatch marker called %d times, want 0 (refusal must commit no state)", n)
	}
}

// TestRunStage_StdioTransportOmittedResolvesToAbsoluteCwd asserts the stdio
// default: an omitted working_dir resolves to the absolute process cwd and the
// argv carries `--working-dir <cwd>`, never "." (#2479).
func TestRunStage_StdioTransportOmittedResolvesToAbsoluteCwd(t *testing.T) {
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil) // stdio
	calls := captureAllArgv(t)

	cwd, err := os.Getwd()
	if err != nil {
		t.Fatalf("os.Getwd: %v", err)
	}
	runID := uuid.New()
	stageID := uuid.New()
	seedStageOfType(fb, runID, stageID, "implement", "pending")

	_, out, err := r.runStage(context.Background(), nil, RunStageInput{
		RunID: runID.String(), Workflow: "feature_change", Stage: "implement",
		GitHubRepo: "x/y", PushAndOpenPR: boolPtr(false),
	})
	if err != nil {
		t.Fatalf("runStage: %v", err)
	}
	if len(*calls) != 1 {
		t.Fatalf("expected 1 spawn, got %d", len(*calls))
	}
	joined := strings.Join((*calls)[0], " ")
	if !strings.Contains(joined, "--working-dir "+cwd) {
		t.Errorf("argv missing --working-dir %q: %v", cwd, (*calls)[0])
	}
	if strings.Contains(joined, "--working-dir .") {
		t.Errorf("argv carries the literal \".\": %v", (*calls)[0])
	}
	if out.ResolvedWorkingDir != cwd {
		t.Errorf("resolved_working_dir = %q, want %q", out.ResolvedWorkingDir, cwd)
	}
}

// TestRunStage_ExplicitWorkingDirEchoedAndUnchanged passes an explicit absolute
// working_dir and asserts resolved_working_dir echoes it and the argv still
// carries `--working-dir <that path>` (#2479).
func TestRunStage_ExplicitWorkingDirEchoedAndUnchanged(t *testing.T) {
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)
	r.httpTransport = true
	calls := captureAllArgv(t)

	dir := t.TempDir()
	// E66.63 / #3589: the fixture's own temp root is the allowed checkout root,
	// so this ACCEPT case keeps pinning what it was written to pin instead of
	// tripping on the confinement fail-closed default.
	r.allowedRoots = []string{dir}
	runID := uuid.New()
	stageID := uuid.New()
	seedStageOfType(fb, runID, stageID, "implement", "pending")

	_, out, err := r.runStage(context.Background(), nil, RunStageInput{
		RunID: runID.String(), Workflow: "feature_change", Stage: "implement",
		WorkingDir: dir, GitHubRepo: "x/y", PushAndOpenPR: boolPtr(false),
	})
	if err != nil {
		t.Fatalf("runStage: %v", err)
	}
	if out.ResolvedWorkingDir != dir {
		t.Errorf("resolved_working_dir = %q, want %q", out.ResolvedWorkingDir, dir)
	}
	if len(*calls) != 1 {
		t.Fatalf("expected 1 spawn, got %d", len(*calls))
	}
	if !strings.Contains(strings.Join((*calls)[0], " "), "--working-dir "+dir) {
		t.Errorf("argv missing --working-dir %q: %v", dir, (*calls)[0])
	}
}

// TestRunStage_InheritsBoundWorkingDir (E66.42 / #2482): run_stage called over
// HTTP with working_dir OMITTED inherits the run's start_run binding — the argv
// carries --working-dir <bound> and resolved_working_dir echoes it.
func TestRunStage_InheritsBoundWorkingDir(t *testing.T) {
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)
	r.httpTransport = true
	calls := captureAllArgv(t)

	bound := t.TempDir()
	// E66.63 / #3589: the fixture's own temp root is the allowed checkout root,
	// so this ACCEPT case keeps pinning what it was written to pin instead of
	// tripping on the confinement fail-closed default.
	r.allowedRoots = []string{bound}
	runID := uuid.New()
	stageID := uuid.New()
	seedRunWorkingDir(fb, runID, bound)
	seedStageOfType(fb, runID, stageID, "implement", "pending")

	_, out, err := r.runStage(context.Background(), nil, RunStageInput{
		RunID: runID.String(), Workflow: "feature_change", Stage: "implement",
		GitHubRepo: "x/y", PushAndOpenPR: boolPtr(false),
		// working_dir OMITTED — inherits the binding.
	})
	if err != nil {
		t.Fatalf("runStage: %v", err)
	}
	if out.ResolvedWorkingDir != bound {
		t.Errorf("resolved_working_dir = %q, want inherited %q", out.ResolvedWorkingDir, bound)
	}
	if len(*calls) != 1 {
		t.Fatalf("expected 1 spawn, got %d", len(*calls))
	}
	if !strings.Contains(strings.Join((*calls)[0], " "), "--working-dir "+bound) {
		t.Errorf("argv missing inherited --working-dir %q: %v", bound, (*calls)[0])
	}
}

// TestRunStage_TerminalStageOmitsPollInterval pins the other half of the
// E48.62 / #2489 call-site decision: a SYNCHRONOUS run_stage return implies a
// settled stage, so classifyStageWaitStatus's terminal guard omits the interval
// entirely and the derivation is never consulted. Byte-identical to pre-#2489.
//
// Seeded BY CONSTRUCTION with a 115-minute prediction on the run row, so a
// derivation that leaked past the terminal guard would surface a non-zero
// interval here and fail.
func TestRunStage_TerminalStageOmitsPollInterval(t *testing.T) {
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)
	withFakeRunner(t, "true")

	runID := uuid.New()
	stageID := uuid.New()
	fb.getRunByID[runID] = Run{
		ID: runID.String(), Repo: "x/y", State: "running",
		PredictedRuntimeMinutes: 115,
	}
	seedStageOfType(fb, runID, stageID, "plan", "pending")
	settleOnLaunch(t, fb, runID, stageID, "succeeded")

	_, out, err := r.runStage(context.Background(), nil, RunStageInput{
		RunID:      runID.String(),
		Workflow:   "feature_change",
		Stage:      "plan",
		GitHubRepo: "x/y",
	})
	if err != nil {
		t.Fatalf("runStage: %v", err)
	}
	if out.StageWaitStatus == nil {
		t.Fatal("StageWaitStatus is nil")
	}
	if out.StageWaitStatus.Status != "succeeded" {
		t.Errorf("Status = %q, want succeeded", out.StageWaitStatus.Status)
	}
	if out.StageWaitStatus.PollIntervalSeconds != 0 {
		t.Errorf("PollIntervalSeconds = %d, want 0 (a terminal stage omits the interval)",
			out.StageWaitStatus.PollIntervalSeconds)
	}
}

// --- #2545: the spawn-argv shape the runner's identity check depends on ---

// TestComposeRunnerArgv_RunIDFlagAndValueAreAdjacentTokens pins the ONE argv
// property the runner-side lineage-lock identity check consumes: the run-id
// flag and the run id are emitted as two ADJACENT argv tokens (never a fused
// `--run-id=<id>`). The runner proves a lock holder's identity by finding
// exactly that pair in the holder's real argv (runnerIdentityMatches), so a
// reshape here would silently disarm the reclaim; this test turns it RED
// instead.
func TestComposeRunnerArgv_RunIDFlagAndValueAreAdjacentTokens(t *testing.T) {
	r := &runResolver{api: &apiClient{baseURL: "http://127.0.0.1:1"}}
	const runID = "3b790e10-73a4-4513-a52f-34fb4e3fb1d3"
	argv := r.composeRunnerArgv(RunStageInput{
		RunID:      runID,
		Workflow:   "feature_change",
		Stage:      "implement",
		WorkingDir: "/tmp/checkout",
	}, "stage-1", "kuhlman-labs/fishhawk", "main", true, runForgeTarget{Forge: startRunForgeGitHub})

	idx := -1
	for i, tok := range argv {
		if tok == "--run-id" {
			idx = i
			break
		}
	}
	if idx < 0 {
		t.Fatalf("argv carries no exact --run-id token: %v", argv)
	}
	if idx+1 >= len(argv) || argv[idx+1] != runID {
		t.Fatalf("argv[%d+1] = %v, want the run id %q as the immediately following token: %v",
			idx, argv[idx+1:], runID, argv)
	}
	for _, tok := range argv {
		if strings.HasPrefix(tok, "--run-id=") {
			t.Errorf("argv emits the fused single-token form %q, which the runner's identity matcher refuses", tok)
		}
	}
}

// TestSpawnRunnerStageDetached_RefusesAfterCancel asserts the detached spawn
// path itself is gated by the registry: after a cancel tombstone for the run,
// spawnRunnerStageDetached returns errRunCancelledBeforeSpawn verbatim and
// forks nothing.
//
// It also pins the refusal path's CLEANUP: the stage log file is created before
// the registry call, so a refusal must remove it. The refusal returns an empty
// logPath, so a left-behind file is referenced by nothing and would accumulate
// one zero-length orphan in TempDir per refused re-dispatch. Asserted by
// globbing this run id's log-name prefix — repeated refusals leave NOTHING.
func TestSpawnRunnerStageDetached_RefusesAfterCancel(t *testing.T) {
	reg := freshRegistry(t)
	const runID = "abababab-abab-abab-abab-abababababab"
	reg.terminateRunners(runID, nil)

	// Sweep any litter an EARLIER run of this test (on the pre-cleanup code)
	// left behind, so the assertion below observes only this run's refusals.
	// That five of these were found on the first run of this test is the
	// concern's own evidence: the orphans really do accumulate.
	logGlob := filepath.Join(os.TempDir(), "fishhawk-runner-"+runID+"-*.log")
	if leftover, _ := filepath.Glob(logGlob); len(leftover) != 0 {
		for _, p := range leftover {
			_ = os.Remove(p)
		}
	}

	for i := 0; i < 3; i++ {
		logPath, err := spawnRunnerStageDetached("/bin/sh", []string{"-c", "sleep 120"},
			os.Environ(), runID, "stage-1", nil, nil)
		if !errors.Is(err, errRunCancelledBeforeSpawn) {
			t.Fatalf("refusal %d: err = %v, want errRunCancelledBeforeSpawn", i, err)
		}
		if logPath != "" {
			t.Errorf("refusal %d: logPath = %q, want empty on a refused spawn", i, logPath)
		}
	}

	orphans, err := filepath.Glob(logGlob)
	if err != nil {
		t.Fatalf("glob: %v", err)
	}
	if len(orphans) != 0 {
		for _, p := range orphans {
			t.Cleanup(func() { _ = os.Remove(p) })
		}
		t.Errorf("refused spawns left %d orphan log file(s) in TempDir: %v", len(orphans), orphans)
	}
}

// TestRunStage_RefusesNoPROnDecomposedChild is the run_stage mirror of the
// #2691 dispatch-verb pin: this verb exposes the identical push_and_open_pr
// field and reaches the identical runner path, so it must refuse identically.
// "No runner spawned" is proven through the runStageCommand seam — the fake
// runner touches a marker file, and its absence is the assertion — and "no
// state committed" through the wire POST counter.
func TestRunStage_RefusesNoPROnDecomposedChild(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()
	parent := uuid.New().String()
	srv, posts := noPRGuardBackend(t, runID, stageID, &parent)

	marker := filepath.Join(t.TempDir(), "spawned")
	withFakeRunner(t, "touch "+marker)

	r := &runResolver{
		api:    newAPIClient(config{backendURL: srv.URL, apiToken: "tok-test"}),
		getenv: func(string) string { return "" },
	}

	_, _, err := r.runStage(context.Background(), nil, RunStageInput{
		RunID: runID.String(), Workflow: "feature_change", Stage: "implement",
		GitHubRepo: "x/y", WorkingDir: t.TempDir(), PushAndOpenPR: boolPtr(false),
	})
	// t.Error, NOT t.Fatal — see the dispatch_stage mirror: the spawn-marker and
	// no-state-committed assertions below must survive into the counterfactual
	// RED rather than being short-circuited by the error-identity check.
	if err == nil {
		t.Error("expected a refusal for a decomposition child run with push_and_open_pr=false")
	} else if !strings.Contains(err.Error(), "fishhawk_run_children") {
		t.Errorf("refusal must name the remedy verb: %v", err)
	}
	if _, statErr := os.Stat(marker); statErr == nil {
		t.Error("the runner was spawned — the refusal must spawn no runner at all")
	}
	if *posts != 0 {
		t.Errorf("mutating POSTs = %d, want 0 — the refusal must commit no state (no auto-drive act, no host-dispatch marker)", *posts)
	}
}

// TestRunStage_AdmitsNoPROnStandaloneRun is the E22.8/#406 pin at the run_stage
// call site: a STANDALONE run with push_and_open_pr=false still spawns.
func TestRunStage_AdmitsNoPROnStandaloneRun(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()
	srv, _ := noPRGuardBackend(t, runID, stageID, nil)

	marker := filepath.Join(t.TempDir(), "spawned")
	withFakeRunner(t, "touch "+marker)

	r := &runResolver{
		api:    newAPIClient(config{backendURL: srv.URL, apiToken: "tok-test"}),
		getenv: func(string) string { return "" },
	}

	if _, _, err := r.runStage(context.Background(), nil, RunStageInput{
		RunID: runID.String(), Workflow: "feature_change", Stage: "implement",
		GitHubRepo: "x/y", WorkingDir: t.TempDir(), PushAndOpenPR: boolPtr(false),
	}); err != nil {
		t.Fatalf("a standalone --no-pr run must be admitted: %v", err)
	}
	if _, statErr := os.Stat(marker); statErr != nil {
		t.Errorf("the runner was NOT spawned (%v) — the commit-yourself flow must keep working", statErr)
	}
}

// TestRunStage_PushAndOpenPRDescription_DescribesPerCaseBehavior mirrors the
// dispatch_stage description pin onto RunStageInput: both verbs advertise the
// same flag, so both must make the same per-case claims.
func TestRunStage_PushAndOpenPRDescription_DescribesPerCaseBehavior(t *testing.T) {
	schema, err := jsonschema.For[RunStageInput](nil)
	if err != nil {
		t.Fatalf("infer RunStageInput schema: %v", err)
	}
	assertPushAndOpenPRDescription(t, "fishhawk_run_stage", schema)
}

// --- acceptance next_actions arms on the blocking verb (E31.15 / #1562) ---

// seedAcceptanceArmRun seeds a NON-TERMINAL run whose plan/implement/review
// stages have all settled and whose acceptance stage sits in the given state,
// so the next_actions classifier walks
// classifyNextActions -> implementStageNextActions -> acceptanceStageNextActions.
// That is the exact shape a blocking acceptance fishhawk_run_stage returns on,
// and the shape whose acceptance arm #1562 reports as misclassified.
func seedAcceptanceArmRun(fb *fakeBackend, runID, acceptanceStageID uuid.UUID, acceptanceState string) {
	fb.mu.Lock()
	defer fb.mu.Unlock()
	fb.getRunByID[runID] = Run{
		ID: runID.String(), Repo: "x/y", State: "running", WorkflowID: "feature_change",
	}
	fb.stagesByRun[runID] = []Stage{
		{ID: uuid.New().String(), RunID: runID.String(), Sequence: 1, Type: "plan", State: "succeeded"},
		{ID: uuid.New().String(), RunID: runID.String(), Sequence: 2, Type: "implement", State: "succeeded"},
		{ID: uuid.New().String(), RunID: runID.String(), Sequence: 3, Type: "review", State: "succeeded"},
		{ID: acceptanceStageID.String(), RunID: runID.String(), Sequence: 4, Type: "acceptance", State: acceptanceState},
	}
}

// runAcceptanceStage drives the REAL runStage handler for the acceptance stage
// of the seeded run — never nextActionsFor / classifyNextActions in isolation,
// so the widened fetch, the four derivations AND the positional argument order
// at the nextActionsFor call site are the things under test.
func runAcceptanceStage(t *testing.T, r *runResolver, runID, stageID uuid.UUID) RunStageOutput {
	t.Helper()
	_, out, err := r.runStage(context.Background(), nil, RunStageInput{
		RunID:      runID.String(),
		StageID:    stageID.String(),
		Workflow:   "feature_change",
		Stage:      "acceptance",
		GitHubRepo: "x/y",
	})
	if err != nil {
		t.Fatalf("runStage(acceptance): %v", err)
	}
	if out.NextActions == nil {
		t.Fatal("NextActions is nil; want the #1024 block on the run-terminal result")
	}
	return out
}

// nextActionOffered reports whether next_actions carries the named action.
func nextActionOffered(na *NextActions, action string) bool {
	for _, a := range na.Actions {
		if a.Action == action {
			return true
		}
	}
	return false
}

// rsTriageEntry is the acceptance_triage_decided fixture, mirroring the
// two-field payload shape of naOutcomeEntry / naArbitrationEntry in
// next_actions_test.go rather than inventing a new payload vocabulary.
func rsTriageEntry(seq int64, disposition string) AuditEntry {
	return AuditEntry{
		Category: auditCategoryAcceptanceTriageDecided,
		Sequence: seq,
		Payload:  map[string]any{"disposition": disposition},
	}
}

// rsSkipEntry is the E38.3 / #1657 out-of-scope skip marker the orchestrator
// writes when it auto-terminates a degenerate acceptance stage.
func rsSkipEntry(seq int64) AuditEntry {
	return AuditEntry{
		Category: auditCategoryAcceptanceSkippedOutOfScope,
		Sequence: seq,
		Payload:  map[string]any{"reason": "verification.out_of_scope with no acceptance_criteria"},
	}
}

// TestRunStage_NextActions_AcceptanceVerdictArms is arm 1 (E31.15 / #1562),
// table-driven over the three MERGE-ELIGIBLE verdict strings that ride the same
// latestAcceptanceVerdict signal. Before this change every one of them
// classified acceptance_settled_outcome_unknown on the blocking verb, because
// run_stage passed acceptanceVerdict="" unconditionally.
//
// The table is BINDING APPROVAL CONDITION "coverage": passed, not_validated and
// undecidable must each be ASSERTED distinct, not merely exercised transitively.
// undecidable in particular is the arm whose distinctness from passed decides
// whether the operator is told the run WAS validated — the reason text differs,
// and reading acceptance_passed off an undecidable run is exactly the
// hint-quality wrongness #1562 reports.
func TestRunStage_NextActions_AcceptanceVerdictArms(t *testing.T) {
	for _, tc := range []struct {
		verdict   string
		wantState string
	}{
		{acceptanceVerdictPassed, "acceptance_passed"},
		{acceptanceVerdictNotValidated, "acceptance_not_validated"},
		{acceptanceVerdictUndecidable, "acceptance_undecidable"},
	} {
		t.Run(tc.verdict, func(t *testing.T) {
			fb, srv := newFakeBackend(t)
			r := newResolver(srv, nil)
			captureArgv(t)

			runID := uuid.New()
			acceptanceID := uuid.New()
			seedAcceptanceArmRun(fb, runID, acceptanceID, "pending")
			settleOnLaunch(t, fb, runID, acceptanceID, "succeeded")
			fb.mu.Lock()
			fb.auditByRun[runID] = []AuditEntry{naOutcomeEntry(10, tc.verdict)}
			fb.mu.Unlock()

			out := runAcceptanceStage(t, r, runID, acceptanceID)
			if out.NextActions.State != tc.wantState {
				t.Errorf("next_actions.state = %q, want %q (verdict %q must not fall to the defensive arm)",
					out.NextActions.State, tc.wantState, tc.verdict)
			}
			if !nextActionOffered(out.NextActions, "fishhawk_merge_run") {
				t.Errorf("the %s arm should offer the merge ritual; got %+v", tc.wantState, out.NextActions.Actions)
			}
		})
	}
}

// TestRunStage_NextActions_AcceptanceTriagePaged is arm 2: a failed verdict
// whose CORRELATED triage disposition paged the human. The triage entry sits
// NEWER than (a lower index than) its verdict, which is the correlation rule
// latestAcceptanceTriageDisposition applies.
func TestRunStage_NextActions_AcceptanceTriagePaged(t *testing.T) {
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)
	captureArgv(t)

	runID := uuid.New()
	acceptanceID := uuid.New()
	seedAcceptanceArmRun(fb, runID, acceptanceID, "pending")
	settleOnLaunch(t, fb, runID, acceptanceID, "succeeded")
	fb.mu.Lock()
	fb.auditByRun[runID] = []AuditEntry{
		rsTriageEntry(11, acceptanceDispositionPaged),
		naOutcomeEntry(10, acceptanceVerdictFailed),
	}
	fb.mu.Unlock()

	out := runAcceptanceStage(t, r, runID, acceptanceID)
	if out.NextActions.State != "acceptance_triage_paged" {
		t.Errorf("next_actions.state = %q, want acceptance_triage_paged", out.NextActions.State)
	}
	if !nextActionOffered(out.NextActions, "fishhawk_arbitrate_acceptance") {
		t.Errorf("the paged arm should offer fishhawk_arbitrate_acceptance; got %+v", out.NextActions.Actions)
	}
	if nextActionOffered(out.NextActions, "fishhawk_merge_run") {
		t.Errorf("a paged triage must NOT offer the merge ritual; got %+v", out.NextActions.Actions)
	}
}

// TestRunStage_NextActions_AcceptanceSkippedOutOfScope is arm 3: it pins
// acceptanceSkippedOutOfScopeIn THROUGH the run_stage call site. Its fixture is
// a SUCCEEDED, VERDICT-LESS acceptance stage carrying the skip marker — the skip
// arm's precondition (state=="succeeded" && verdict=="") is disjoint from the
// arbitration arm's (inside the failed-verdict case), which is what makes this
// fixture sensitive to the OTHER bool in the transposition counterfactual.
func TestRunStage_NextActions_AcceptanceSkippedOutOfScope(t *testing.T) {
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)
	captureArgv(t)

	runID := uuid.New()
	acceptanceID := uuid.New()
	seedAcceptanceArmRun(fb, runID, acceptanceID, "pending")
	settleOnLaunch(t, fb, runID, acceptanceID, "succeeded")
	fb.mu.Lock()
	fb.auditByRun[runID] = []AuditEntry{rsSkipEntry(10)}
	fb.mu.Unlock()

	out := runAcceptanceStage(t, r, runID, acceptanceID)
	if out.NextActions.State != "acceptance_skipped_out_of_scope" {
		t.Errorf("next_actions.state = %q, want acceptance_skipped_out_of_scope (NOT the defensive acceptance_settled_outcome_unknown arm)",
			out.NextActions.State)
	}
	if !nextActionOffered(out.NextActions, "fishhawk_merge_run") {
		t.Errorf("the out-of-scope skip is merge-eligible (E38.3 / #1877); got %+v", out.NextActions.Actions)
	}
}

// TestRunStage_NextActions_AcceptanceArbitrated is arm 4 — the signal the prior
// plan left unexercised. It pins acceptanceArbitratedIn THROUGH the run_stage
// call site: a failed verdict at a known SEQUENCE, a correlated paged
// disposition, and an acceptance_triage_arbitrated discharge whose payload
// outcome_sequence EQUALS that verdict's sequence (the payload-equality rule,
// never an ordering rule — see acceptanceArbitratedIn).
//
// The negative assertions are load-bearing: acceptance_settled_outcome_unknown
// is the defensive arm this issue is about, acceptance_triage_paged is the
// UN-discharged failure (what a false acceptanceArbitrated would render), and
// acceptance_passed would mean the verdict signal leaked into the wrong slot.
func TestRunStage_NextActions_AcceptanceArbitrated(t *testing.T) {
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)
	captureArgv(t)

	runID := uuid.New()
	acceptanceID := uuid.New()
	seedAcceptanceArmRun(fb, runID, acceptanceID, "pending")
	settleOnLaunch(t, fb, runID, acceptanceID, "succeeded")
	fb.mu.Lock()
	fb.auditByRun[runID] = []AuditEntry{
		naArbitrationEntry(12, 10),
		rsTriageEntry(11, acceptanceDispositionPaged),
		naOutcomeEntry(10, acceptanceVerdictFailed),
	}
	fb.mu.Unlock()

	out := runAcceptanceStage(t, r, runID, acceptanceID)
	switch out.NextActions.State {
	case "acceptance_arbitrated":
		// want
	case "acceptance_settled_outcome_unknown":
		t.Fatal("next_actions.state = acceptance_settled_outcome_unknown: run_stage is still passing empty acceptance signals (#1562)")
	case "acceptance_triage_paged":
		t.Fatal("next_actions.state = acceptance_triage_paged: the arbitration discharge did not reach the classifier (acceptanceArbitrated arrived false)")
	default:
		t.Fatalf("next_actions.state = %q, want acceptance_arbitrated", out.NextActions.State)
	}
	if !nextActionOffered(out.NextActions, "fishhawk_merge_run") {
		t.Errorf("the arbitrated arm should offer the merge ritual; got %+v", out.NextActions.Actions)
	}
	if nextActionOffered(out.NextActions, "fishhawk_arbitrate_acceptance") {
		t.Errorf("a discharged run must not be offered the arbitration it already has; got %+v", out.NextActions.Actions)
	}
}

// TestRunStage_NextActions_AuditFetchError_FailsOpen pins the fail-open degrade:
// with the audit endpoint 500ing, the acceptance-stage run STILL returns a
// next_actions block, classifies the DEFENSIVE acceptance_settled_outcome_unknown
// arm (fail toward read, never toward merge), emits NO warning naming the audit,
// and leaves AuditPointer nil — i.e. the widened fetch did not change the
// pointer's failure contract. All four helpers range over the nil slice and
// return their zero value, so fail-open is by construction, not by convention.
func TestRunStage_NextActions_AuditFetchError_FailsOpen(t *testing.T) {
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)
	captureArgv(t)

	runID := uuid.New()
	acceptanceID := uuid.New()
	seedAcceptanceArmRun(fb, runID, acceptanceID, "pending")
	settleOnLaunch(t, fb, runID, acceptanceID, "succeeded")
	fb.mu.Lock()
	fb.auditByRun[runID] = []AuditEntry{naOutcomeEntry(10, acceptanceVerdictPassed)}
	fb.auditStatus = http.StatusInternalServerError
	fb.mu.Unlock()

	out := runAcceptanceStage(t, r, runID, acceptanceID)
	if out.NextActions.State != "acceptance_settled_outcome_unknown" {
		t.Errorf("next_actions.state = %q, want acceptance_settled_outcome_unknown on an audit fetch error", out.NextActions.State)
	}
	if nextActionOffered(out.NextActions, "fishhawk_merge_run") {
		t.Errorf("the defensive arm must NEVER offer the merge ritual; got %+v", out.NextActions.Actions)
	}
	if out.AuditPointer != nil {
		t.Errorf("AuditPointer should stay nil on an audit fetch error; got %+v", out.AuditPointer)
	}
	for _, w := range out.Warnings {
		if strings.Contains(strings.ToLower(w), "audit") {
			t.Errorf("an audit fetch failure must add no warning (#1024); got %q", w)
		}
	}
}

// TestRunStage_NextActions_EmptyAuditWindow pins the other degrade: a window
// that carries no entries at all (every acceptance entry aged out) leaves the
// four signals at their zero values and lands the same defensive arm.
func TestRunStage_NextActions_EmptyAuditWindow(t *testing.T) {
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)
	captureArgv(t)

	runID := uuid.New()
	acceptanceID := uuid.New()
	seedAcceptanceArmRun(fb, runID, acceptanceID, "pending")
	settleOnLaunch(t, fb, runID, acceptanceID, "succeeded")
	fb.mu.Lock()
	fb.auditByRun[runID] = []AuditEntry{}
	fb.mu.Unlock()

	out := runAcceptanceStage(t, r, runID, acceptanceID)
	if out.NextActions.State != "acceptance_settled_outcome_unknown" {
		t.Errorf("next_actions.state = %q, want acceptance_settled_outcome_unknown on an empty audit window", out.NextActions.State)
	}
	if nextActionOffered(out.NextActions, "fishhawk_merge_run") {
		t.Errorf("the defensive arm must NEVER offer the merge ritual; got %+v", out.NextActions.Actions)
	}
}

// TestRunStage_NextActions_NonAcceptanceStage_VerdictInWindowIgnored pins the
// residual of deriving the four signals UNCONDITIONALLY: every run_stage call
// now carries them, and only classifier arm ORDERING keeps a NON-acceptance
// stage from being reclassified off a verdict left in the window by a prior
// acceptance attempt. A plan stage parked at its gate must still classify
// plan_gate_parked and offer fishhawk_approve_plan.
func TestRunStage_NextActions_NonAcceptanceStage_VerdictInWindowIgnored(t *testing.T) {
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)
	captureArgv(t)

	runID := uuid.New()
	stageID := uuid.New()
	fb.mu.Lock()
	fb.getRunByID[runID] = Run{ID: runID.String(), Repo: "x/y", State: "running"}
	fb.auditByRun[runID] = []AuditEntry{naOutcomeEntry(10, acceptanceVerdictPassed)}
	fb.mu.Unlock()
	seedStage(fb, runID, stageID, "pending")
	settleOnLaunch(t, fb, runID, stageID, "awaiting_approval")

	_, out, err := r.runStage(context.Background(), nil, RunStageInput{
		RunID:      runID.String(),
		StageID:    stageID.String(),
		Workflow:   "w",
		Stage:      "plan",
		GitHubRepo: "x/y",
	})
	if err != nil {
		t.Fatalf("runStage: %v", err)
	}
	if out.NextActions == nil {
		t.Fatal("NextActions is nil; want the #1024 block")
	}
	if out.NextActions.State != "plan_gate_parked" {
		t.Errorf("next_actions.state = %q, want plan_gate_parked — a stale acceptance verdict in the window must not reclassify a plan stage",
			out.NextActions.State)
	}
	if !nextActionOffered(out.NextActions, "fishhawk_approve_plan") {
		t.Errorf("the parked plan gate should still offer fishhawk_approve_plan; got %+v", out.NextActions.Actions)
	}
}

// TestRunStageAuditWindow_EqualsAuditLimitMax closes the one gap the wire-level
// limit assertion in TestRunStage_AuditPointer_NilOnBackend500 cannot: that
// assertion compares the observed ?limit= against strconv.Itoa(runStageAuditWindow),
// so it proves the constant reaches the backend UNREWRITTEN and UNCLAMPED (a call
// site passing a different value fails it) but is SELF-PAIRED with respect to the
// constant's VALUE — narrowing runStageAuditWindow to 1 keeps it green. The fake
// backend serves its whole seeded slice regardless of ?limit=, so no arm test
// discriminates the window size either.
//
// This pins the value: run_stage's window must stay auditLimitMax, the same
// ceiling clampAuditLimit admits for fishhawk_get_run_status, so the acceptance
// signals the two surfaces derive can never disagree because one read a shorter
// window than the other (E31.15 / #1562). A narrowing is then a visible RED here
// rather than a silent regression to the defensive
// acceptance_settled_outcome_unknown arm on aged-out entries.
func TestRunStageAuditWindow_EqualsAuditLimitMax(t *testing.T) {
	if runStageAuditWindow != auditLimitMax {
		t.Errorf("runStageAuditWindow = %d, want auditLimitMax (%d): run_stage must read the same window fishhawk_get_run_status clamps to",
			runStageAuditWindow, auditLimitMax)
	}
}

// --- runner self-host bootstrap advisory (E64.5 / #3086), verb boundary ---

// TestRunStage_RunnerScope_SurfacesBootstrapWarning is the run_stage parity
// mirror of the dispatch e2e: it drives the real runStage handler end to end
// (fake backend -> guard -> RunStageOutput) with the runStageCommand /
// runStageLookPath stub seams, asserting the advisory string reaches
// RunStageOutput.Warnings while the stage runs to completion (no tool error)
// AND that the runner command seam was actually INVOKED. The spawn count is the
// load-bearing assertion for the acceptance criterion that the advisory still
// spawns the stage: without it the test would keep passing if a future non-error
// short-circuit returned the warning without spawning the stage (the advisory is
// meant to be non-blocking, not stage-suppressing).
func TestRunStage_RunnerScope_SurfacesBootstrapWarning(t *testing.T) {
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)

	// A spawn-counting runner stub (rather than withFakeRunner) so the test can
	// assert the runner command seam fired exactly once.
	spawned := 0
	origCmd := runStageCommand
	origLook := runStageLookPath
	runStageCommand = func(_ string, _ ...string) *exec.Cmd {
		spawned++
		return exec.Command("sh", "-c", "exit 0")
	}
	runStageLookPath = func(_ string) (string, error) { return "/fake/fishhawk-runner", nil }
	t.Cleanup(func() {
		runStageCommand = origCmd
		runStageLookPath = origLook
	})

	runID := uuid.New()
	planScopeForRun(fb, runID, "runner/internal/agent/claudecode/claudecode.go")

	_, out, err := r.runStage(context.Background(), nil, RunStageInput{
		RunID:      runID.String(),
		Workflow:   "feature_change",
		Stage:      "implement",
		GitHubRepo: "x/y",
	})
	if err != nil {
		t.Fatalf("the self-host advisory must NOT block run_stage: %v", err)
	}
	// The advisory is non-blocking: the stage must still SPAWN. A count of 0
	// would mean the warning short-circuited the run — exactly the regression
	// this assertion pins at the verb boundary.
	if spawned != 1 {
		t.Errorf("runner command seam invoked %d times, want 1 — the advisory must not suppress the spawn", spawned)
	}
	found := false
	for _, w := range out.Warnings {
		if strings.Contains(w, "runner/README.md") && strings.Contains(w, "fix-up budget") {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("advisory not surfaced in RunStageOutput.Warnings: %v", out.Warnings)
	}
}

// TestRunStage_ReviewActionHint_CarriesGateOrderingSentence pins #3116 at the
// run_stage.go call site: the hint it composes must carry the acceptance-first
// ordering sentence, which it can only do if run_stage actually hands its
// already-fetched postStages slice THROUGH to reviewActionHintFor. The
// per-layer unit passes with the call site still passing nil — only this test
// proves the wiring.
func TestRunStage_ReviewActionHint_CarriesGateOrderingSentence(t *testing.T) {
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)
	captureArgv(t)

	runID := uuid.New()
	stageID := uuid.New()
	// The feature_change topology: acceptance ordered before review, implement
	// succeeded, acceptance not settled, review not yet at its gate.
	seedStages(fb, runID,
		Stage{ID: uuid.NewString(), RunID: runID.String(), Sequence: 1, Type: "plan", State: "succeeded"},
		Stage{ID: stageID.String(), RunID: runID.String(), Sequence: 2, Type: "implement", State: "succeeded"},
		Stage{ID: uuid.NewString(), RunID: runID.String(), Sequence: 3, Type: "acceptance", State: "awaiting_host_dispatch"},
		Stage{ID: uuid.NewString(), RunID: runID.String(), Sequence: 4, Type: "review", State: "pending"},
	)
	settleOnLaunch(t, fb, runID, stageID, "succeeded")
	seedImplementReviewedAudit(fb, runID, stageID, 2)
	openImplement := 2
	fb.mu.Lock()
	fb.getRunByID[runID] = Run{
		ID: runID.String(), Repo: "x/y", State: "running", RunnerKind: "local",
		Concerns: &RunConcerns{Open: 2, OpenImplement: &openImplement},
	}
	fb.mu.Unlock()

	_, out, err := r.runStage(context.Background(), nil, RunStageInput{
		RunID:      runID.String(),
		StageID:    stageID.String(),
		Workflow:   "feature_change",
		Stage:      "implement",
		GitHubRepo: "x/y",
		WorkingDir: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("runStage: %v", err)
	}
	if out.ReviewActionHint == nil {
		t.Fatal("review_action_hint absent")
	}
	if !strings.Contains(out.ReviewActionHint.Message, "dispatch acceptance first") {
		t.Errorf("run_stage-composed hint lacks the ordering sentence (postStages not threaded through?): %q", out.ReviewActionHint.Message)
	}
	if out.ReviewActionHint.RemainingFixupBudget != 1 {
		t.Errorf("hint.RemainingFixupBudget = %d, want 1 — waiting must not consume budget", out.ReviewActionHint.RemainingFixupBudget)
	}
}

// TestRunStage_NextActions_AcceptanceBlockerFold is the E64.63 / #3222
// call-site pin: the post-stage snapshot carries the SAME acceptance-blocker
// fold getRunStatus applies, so the two snapshot surfaces cannot diverge on
// what is blocking a merge. It drives the REAL runStage handler — the fold's
// wiring at the nextActionsFor call site is the thing under test, not the fold
// itself (next_actions_test.go owns that).
func TestRunStage_NextActions_AcceptanceBlockerFold(t *testing.T) {
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)
	captureArgv(t)

	runID := uuid.New()
	acceptanceID := uuid.New()
	seedAcceptanceArmRun(fb, runID, acceptanceID, "pending")
	prURL := "https://github.com/x/y/pull/42"
	fb.mu.Lock()
	row := fb.getRunByID[runID]
	row.State = "succeeded"
	row.PullRequestURL = &prURL
	fb.getRunByID[runID] = row
	sid := acceptanceID.String()
	fb.auditByRun[runID] = []AuditEntry{{Category: categoryAcceptanceReopened, Sequence: 9, StageID: &sid}}
	fb.mu.Unlock()

	out := runAcceptanceStage(t, r, runID, acceptanceID)
	if out.NextActions.State != "succeeded_acceptance_reopened" {
		t.Fatalf("next_actions.state = %q, want succeeded_acceptance_reopened — the fold is not wired at the run_stage call site",
			out.NextActions.State)
	}
	// The fold reads the POST-stage snapshot, so the acceptance stage this call
	// just dispatched is in flight by the time it runs — which is exactly the
	// #3222 binding-condition-2 shape: offer the wait, never a dispatch the
	// operator cannot take.
	if !nextActionOffered(out.NextActions, "fishhawk_await_stage") {
		t.Fatalf("the fold must offer the wait-shaped poll; got %+v", out.NextActions.Actions)
	}
	if nextActionOffered(out.NextActions, "fishhawk_dispatch_stage") {
		t.Errorf("an in-flight acceptance stage was offered a dispatch; got %+v", out.NextActions.Actions)
	}
	if !nextActionOffered(out.NextActions, "fishhawk_merge_run") {
		t.Errorf("the fold is ADDITIVE — the merge ritual must survive; got %+v", out.NextActions.Actions)
	}
	w := findAction(t, out.NextActions, "fishhawk_await_stage")
	for _, want := range []string{acceptanceID.String()[:8], "re-opened by a fix-up push", "the queued merge cannot fire"} {
		if !strings.Contains(w.Reason, want) {
			t.Errorf("reason = %q, want it to contain %q", w.Reason, want)
		}
	}
}

// TestRunStage_NextActions_CICancelledConflictSignalKeepsFinalState (C2,
// #4706) is the run_stage.go call-site pin for the ci_cancelled arm's
// conflict-fold composition: it drives the REAL runStage handler — the SECOND
// foldConflictResolutionAdvisory call site, after nextActionsFor — for an
// acceptance stage, with drive derived_status ci_cancelled and the recent-audit
// slice carrying an OLDER conflict-resolution entry (sequence 10) and the LATER
// run_auto_advanced ci_cancelled stamp (sequence 20). Every ci_cancelled row
// keeps the FINAL state ci_cancelled with I1-I5 and its appended conflict
// action; the sibling ci_failed + pushed row is relabeled exactly as today.
// run_stage.go itself is not edited — this proves the relabel guard inside the
// shared fold reaches this call site. Counterfactual 6 run against it: the
// signal rows go RED on I1 and the sibling row stays GREEN.
func TestRunStage_NextActions_CICancelledConflictSignalKeepsFinalState(t *testing.T) {
	type row struct {
		name, signal     string
		mismatch         bool
		yield            naYieldRow
		derived          string
		wantSiblingState string
	}
	var rows []row
	for _, signal := range []string{"triggered", "failed", "pushed"} {
		for _, mismatch := range []bool{false, true} {
			rows = append(rows, row{name: fmt.Sprintf("%s/mismatch=%t", signal, mismatch), signal: signal, mismatch: mismatch, derived: stateCICancelled})
		}
	}
	rows = append(rows,
		row{name: "pushed/retry_after_merge_checks_pending", signal: "pushed",
			yield: naYieldRow{"retry_after_merge_checks_pending", "merge_checks_pending", "retry_after", "fishhawk_get_merge_queue"}, derived: stateCICancelled},
		row{name: "no_signal", derived: stateCICancelled},
		row{name: "sibling_ci_failed_pushed", signal: "pushed", derived: "ci_failed", wantSiblingState: "conflict_resolution_pass_succeeded"},
	)
	for _, tc := range rows {
		t.Run(tc.name, func(t *testing.T) {
			fb, srv := newFakeBackend(t)
			r := newResolver(srv, nil)
			captureArgv(t)

			runID := uuid.New()
			acceptanceID := uuid.New()
			seedAcceptanceArmRun(fb, runID, acceptanceID, "pending")
			settleOnLaunch(t, fb, runID, acceptanceID, "succeeded")
			// The fixture carries the ci_cancelled run's surfaces (open PR,
			// optional mismatch and yield); the seeded row keeps its id, repo and
			// the settled four-stage list the acceptance call-site needs.
			fixture := naCICancelledRun(tc.mismatch, tc.yield.reason, tc.yield.next)
			fixture.ID = runID.String()
			conflictStageID := uuid.NewString()
			fb.mu.Lock()
			seededRow := fb.getRunByID[runID]
			seededRow.PullRequestURL = fixture.PullRequestURL
			seededRow.ReviewHeadMismatch = fixture.ReviewHeadMismatch
			seededRow.MergeCandidateQueue = fixture.MergeCandidateQueue
			fb.getRunByID[runID] = seededRow
			fb.getRunExtraByID[runID] = map[string]any{
				"drive":          true,
				"derived_status": tc.derived,
				"next_action": map[string]any{
					"action": driveNextActionRetriggerCI,
					"detail": naCICancelledDetail,
					"pr_url": "https://github.com/x/y/pull/7",
				},
			}
			fb.auditByRun[runID] = naCICancelledRecent(tc.signal, conflictStageID)
			fb.mu.Unlock()
			// The invariant helpers read the run the classifier saw.
			view := seededRow

			out := runAcceptanceStage(t, r, runID, acceptanceID)
			na := out.NextActions
			if tc.wantSiblingState != "" {
				if na.State != tc.wantSiblingState {
					t.Errorf("sibling: final state = %s, want %s (relabeled exactly as today)", na.State, tc.wantSiblingState)
				}
				assertConflictAction(t, &view, na, tc.signal, conflictStageID, -1)
				return
			}
			k := assertCICancelledInvariants(t, &view, na, naCICancelledDetail)
			if tc.yield.next != "" {
				assertYieldRemedy(t, na, tc.yield, k)
			}
			assertConflictAction(t, &view, na, tc.signal, conflictStageID, k)
		})
	}
}

// TestRunStage_AcceptanceParkNamesDefaultPreviewCommand closes the SECOND WIRE
// (#3321 operator condition 1). foldAcceptancePreviewAdvisory is wired at BOTH
// nextActionsFor call sites — tools.go's getRunStatus and this one, run_stage's
// post-stage snapshot — precisely so the two surfaces cannot diverge. With only
// the getRunStatus surface asserted, deleting THIS wire would stay green.
//
// It drives the REAL runStage handler against the SAME acceptanceParkFixture
// the getRunStatus done-means uses, and applies the SAME shared assertion, so
// the two surfaces are pinned to the same property. The counterfactual is
// deleting the foldAcceptancePreviewAdvisory call in run_stage.go, which
// reddens this test while the getRunStatus one stays green.
func TestRunStage_AcceptanceParkNamesDefaultPreviewCommand(t *testing.T) {
	const headSHA = "abc1234def5678"
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil) // NO FISHHAWK_ACCEPTANCE_PREVIEW_CMD configured
	captureArgv(t)

	runID := uuid.New()
	acceptanceParkFixture(t, fb, runID, headSHA)
	// Drive the IMPLEMENT stage: the post-stage snapshot re-reads the stage list,
	// which still carries the acceptance stage parked at awaiting_host_dispatch.
	var implementStageID string
	for _, s := range fb.stagesByRun[runID] {
		if s.Type == "implement" {
			implementStageID = s.ID
		}
	}
	if implementStageID == "" {
		t.Fatal("fixture precondition: no implement stage seeded")
	}
	settleOnLaunch(t, fb, runID, uuid.MustParse(implementStageID), "succeeded")

	_, out, err := r.runStage(context.Background(), nil, RunStageInput{
		RunID:      runID.String(),
		StageID:    implementStageID,
		Workflow:   "feature_change",
		Stage:      "implement",
		GitHubRepo: "x/y",
	})
	if err != nil {
		t.Fatalf("runStage(implement): %v", err)
	}
	assertPreviewFoldedBeforeAcceptanceDispatch(t, out.NextActions, headSHA)
}

// TestRunStage_AcceptanceParkFoldNamesDeclaredProvisioner pins the post-stage
// snapshot's provisioning wire (#3796): the parked acceptance row declares an
// unregistered target.provisioner "sandbox", so the folded run_preview names
// source spec, the provisioner and its registry variable. Were the post-stage
// stage list's declaration not passed to the resolver, the fold would name
// source unconfigured with no provisioner.
func TestRunStage_AcceptanceParkFoldNamesDeclaredProvisioner(t *testing.T) {
	const headSHA = "abc1234def5678"
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)
	captureArgv(t)

	runID := uuid.New()
	acceptanceParkFixture(t, fb, runID, headSHA)
	var implementStageID string
	for i, s := range fb.stagesByRun[runID] {
		switch s.Type {
		case "implement":
			implementStageID = s.ID
		case "acceptance":
			fb.stagesByRun[runID][i].AcceptanceProvisioner = "sandbox"
		}
	}
	if implementStageID == "" {
		t.Fatal("fixture precondition: no implement stage seeded")
	}
	settleOnLaunch(t, fb, runID, uuid.MustParse(implementStageID), "succeeded")

	_, out, err := r.runStage(context.Background(), nil, RunStageInput{
		RunID: runID.String(), StageID: implementStageID, Workflow: "feature_change", Stage: "implement", GitHubRepo: "x/y",
	})
	if err != nil {
		t.Fatalf("runStage(implement): %v", err)
	}
	if out.NextActions == nil {
		t.Fatal("next_actions absent")
	}
	var params map[string]string
	for i, a := range out.NextActions.Actions {
		if a.Action != acceptancePreviewActionName {
			continue
		}
		if i+1 >= len(out.NextActions.Actions) || out.NextActions.Actions[i+1].Params["stage"] != "acceptance" {
			t.Fatalf("run_preview at %d does not immediately precede the acceptance dispatch: %+v", i, out.NextActions.Actions)
		}
		params = a.Params
		break
	}
	if params == nil {
		t.Fatalf("no %s folded on the post-stage snapshot: %+v", acceptancePreviewActionName, out.NextActions.Actions)
	}
	if params["provisioner_source"] != acceptanceProvisionerSourceSpec || params["provisioner"] != "sandbox" ||
		params["registered_in"] != "FISHHAWK_ACCEPTANCE_PROVISIONER_SANDBOX_CMD" {
		t.Errorf("run_preview params = %v, want source spec, provisioner sandbox, registered_in its _CMD variable", params)
	}
	if params["expected_head_sha"] != headSHA {
		t.Errorf("expected_head_sha = %q, want %q", params["expected_head_sha"], headSHA)
	}
}

// --- forge target (E45.46 / #3463) -------------------------------------------
//
// Fixture contract shared by every producer pin below: the fake backend serves
// forge_base_url ONLY on GET /v0/runs/{id} (newFakeBackend's list route strips
// it, mirroring the real handleGetRun/list asymmetry), so a producer that
// derived its target from anything but the single-run GET hits
// resolveRunForgeTarget's empty-base-URL refusal and its test goes RED.

// seedGitLabRun seeds a gitlab run row served on the single-run route with the
// given instance root (empty models an unregistered base URL).
func seedGitLabRun(fb *fakeBackend, runID uuid.UUID, repo, baseURL string) {
	fb.mu.Lock()
	defer fb.mu.Unlock()
	fb.getRunByID[runID] = Run{
		ID: runID.String(), Repo: repo, State: "running", RunnerKind: "local",
		Forge: "gitlab", ForgeBaseURL: baseURL,
	}
}

// argvHasPair reports whether flag is immediately followed by value in argv.
func argvHasPair(argv []string, flag, value string) bool {
	for i := 0; i+1 < len(argv); i++ {
		if argv[i] == flag && argv[i+1] == value {
			return true
		}
	}
	return false
}

// TestComposeRunnerArgv_GitLabTargetEmitsForgeFlags pins the exact gitlab argv,
// including the position of the two new flags: right after --github-repo and
// before --base-branch.
func TestComposeRunnerArgv_GitLabTargetEmitsForgeFlags(t *testing.T) {
	r := &runResolver{api: &apiClient{baseURL: "http://127.0.0.1:1"}}
	argv := r.composeRunnerArgv(RunStageInput{
		RunID: "run-1", Workflow: "feature_change", Stage: "implement", WorkingDir: "/tmp/checkout",
	}, "stage-1", "acme/platform/widgets", "main", true,
		runForgeTarget{Forge: "gitlab", GitLabBaseURL: "https://gitlab.example.com", Repo: "acme/platform/widgets"})

	want := []string{
		"--run-id", "run-1",
		"--backend-url", "http://127.0.0.1:1",
		"--workflow", "feature_change",
		"--stage", "implement",
		stageIDArgFlag, "stage-1",
		"--working-dir", "/tmp/checkout",
		"--fetch-prompt",
		"--upload-trace",
		"--github-repo", "acme/platform/widgets",
		"--forge", "gitlab",
		"--gitlab-base-url", "https://gitlab.example.com",
		"--base-branch", "main",
		"--check-base-ref", "main",
	}
	if strings.Join(argv, "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("gitlab argv:\n got %q\nwant %q", argv, want)
	}
}

// TestComposeRunnerArgv_PlanOutKeyedByRunAndStage pins both arms of the plan
// stage's --plan-out (#4067): with a resolved stage id it is the SAME
// prompt.PlanArtifactPath the backend renders into that stage's prompt; with an
// empty stage id (unreachable through runStage/dispatchStage, which resolve one
// first) it falls back to prompt.LegacyPlanArtifactPath, which the runner
// itself rewrites to the keyed path, rather than a malformed half-keyed path.
func TestComposeRunnerArgv_PlanOutKeyedByRunAndStage(t *testing.T) {
	r := &runResolver{api: &apiClient{baseURL: "http://127.0.0.1:1"}}
	in := RunStageInput{RunID: "run-1", Workflow: "feature_change", Stage: "plan", WorkingDir: "/tmp/checkout"}
	planOut := func(argv []string) string {
		for i, tok := range argv {
			if tok == "--plan-out" && i+1 < len(argv) {
				return argv[i+1]
			}
		}
		return ""
	}
	target := runForgeTarget{Forge: "github", Repo: "x/y"}
	if got, want := planOut(r.composeRunnerArgv(in, "stage-1", "x/y", "main", true, target)),
		prompt.PlanArtifactPath("run-1", "stage-1"); got != want {
		t.Errorf("keyed --plan-out = %q, want %q", got, want)
	}
	if got := planOut(r.composeRunnerArgv(in, "", "x/y", "main", true, target)); got != prompt.LegacyPlanArtifactPath {
		t.Errorf("empty stage id --plan-out = %q, want legacy %q", got, prompt.LegacyPlanArtifactPath)
	}
}

// TestComposeRunnerArgv_GitHubTargetUnchanged: a github target appends NOTHING
// — the argv is byte-identical to the pre-#3463 golden.
func TestComposeRunnerArgv_GitHubTargetUnchanged(t *testing.T) {
	r := &runResolver{api: &apiClient{baseURL: "http://127.0.0.1:1"}}
	argv := r.composeRunnerArgv(RunStageInput{
		RunID: "run-1", Workflow: "feature_change", Stage: "implement", WorkingDir: "/tmp/checkout",
	}, "stage-1", "x/y", "main", true, runForgeTarget{Forge: "github", Repo: "x/y"})

	want := []string{
		"--run-id", "run-1",
		"--backend-url", "http://127.0.0.1:1",
		"--workflow", "feature_change",
		"--stage", "implement",
		stageIDArgFlag, "stage-1",
		"--working-dir", "/tmp/checkout",
		"--fetch-prompt",
		"--upload-trace",
		"--github-repo", "x/y",
		"--base-branch", "main",
		"--check-base-ref", "main",
	}
	if strings.Join(argv, "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("github argv changed:\n got %q\nwant %q", argv, want)
	}
	for _, tok := range argv {
		if tok == "--forge" || tok == "--gitlab-base-url" {
			t.Fatalf("github argv must carry no forge flag: %v", argv)
		}
	}
}

// TestResolveRunForgeTarget pins the helper's rule table directly, one case per
// branch, and the single-run-GET contract: exactly ONE GET /v0/runs/{id} and
// ZERO GET /v0/runs (list) per call.
func TestResolveRunForgeTarget(t *testing.T) {
	t.Run("gitlab_with_base_url", func(t *testing.T) {
		fb, srv := newFakeBackend(t)
		r := newResolver(srv, nil)
		runID := uuid.New()
		seedGitLabRun(fb, runID, "acme/widgets", "https://gitlab.example.com")
		got, err := r.resolveRunForgeTarget(context.Background(), runID)
		if err != nil {
			t.Fatalf("resolveRunForgeTarget: %v", err)
		}
		// The shared fake stamps forge_unsupported on a gitlab row, as a
		// post-#4660 fishhawkd does; the target copies it (#4758).
		want := runForgeTarget{
			Forge: "gitlab", GitLabBaseURL: "https://gitlab.example.com", Repo: "acme/widgets",
			DefaultBranchUnresolvedReason: "forge_unsupported",
		}
		if got != want {
			t.Fatalf("target = %+v, want %+v", got, want)
		}
		fb.mu.Lock()
		gets, lists := fb.getRunCalledByID[runID], fb.listRunCalls
		fb.mu.Unlock()
		if gets != 1 || lists != 0 {
			t.Fatalf("single-run GETs = %d, list GETs = %d; want exactly 1 and 0", gets, lists)
		}
	})
	t.Run("gitlab_no_base_url_refuses_naming_both_remedies", func(t *testing.T) {
		fb, srv := newFakeBackend(t)
		r := newResolver(srv, nil)
		runID := uuid.New()
		seedGitLabRun(fb, runID, "acme/widgets", "")
		_, err := r.resolveRunForgeTarget(context.Background(), runID)
		if err == nil {
			t.Fatal("a gitlab run with no forge_base_url must REFUSE")
		}
		for _, want := range []string{"not spawning", "FISHHAWKD_GITLAB_BASE_URL", "--forge-base-url"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("refusal should name %q; got %v", want, err)
			}
		}
	})
	t.Run("read_error_refuses", func(t *testing.T) {
		fb, srv := newFakeBackend(t)
		r := newResolver(srv, nil)
		runID := uuid.New()
		fb.mu.Lock()
		fb.getStatusByID[runID] = http.StatusInternalServerError
		fb.mu.Unlock()
		_, err := r.resolveRunForgeTarget(context.Background(), runID)
		if err == nil {
			t.Fatal("an unreadable run must REFUSE, never default to github")
		}
		if !strings.Contains(err.Error(), "could not read run") || !strings.Contains(err.Error(), "not spawning") {
			t.Errorf("refusal wording: %v", err)
		}
	})
	t.Run("older_backend_no_forge_defaults_github", func(t *testing.T) {
		fb, srv := newFakeBackend(t)
		r := newResolver(srv, nil)
		runID := uuid.New()
		fb.mu.Lock()
		fb.getRunByID[runID] = Run{ID: runID.String(), Repo: "x/y", State: "running"} // no forge key
		fb.mu.Unlock()
		got, err := r.resolveRunForgeTarget(context.Background(), runID)
		if err != nil {
			t.Fatalf("resolveRunForgeTarget: %v", err)
		}
		if got.Forge != "github" || got.Repo != "x/y" || got.GitLabBaseURL != "" {
			t.Fatalf("target = %+v, want github/x/y", got)
		}
	})
	// #4758: the SAME read carries the run's base branch, copied onto the
	// target on both forge arms.
	t.Run("github_copies_default_branch", func(t *testing.T) {
		fb, srv := newFakeBackend(t)
		r := newResolver(srv, nil)
		runID := uuid.New()
		fb.mu.Lock()
		fb.getRunByID[runID] = Run{ID: runID.String(), Repo: "x/y", State: "running", Forge: "github", DefaultBranch: "trunk"}
		fb.mu.Unlock()
		got, err := r.resolveRunForgeTarget(context.Background(), runID)
		if err != nil {
			t.Fatalf("resolveRunForgeTarget: %v", err)
		}
		want := runForgeTarget{Forge: "github", Repo: "x/y", DefaultBranch: "trunk"}
		if got != want {
			t.Fatalf("target = %+v, want %+v", got, want)
		}
	})
	t.Run("github_copies_unresolved_reason", func(t *testing.T) {
		fb, srv := newFakeBackend(t)
		r := newResolver(srv, nil)
		runID := uuid.New()
		fb.mu.Lock()
		fb.getRunByID[runID] = Run{ID: runID.String(), Repo: "x/y", State: "running", DefaultBranchUnresolvedReason: "repository_not_visible"}
		fb.mu.Unlock()
		got, err := r.resolveRunForgeTarget(context.Background(), runID)
		if err != nil {
			t.Fatalf("resolveRunForgeTarget: %v", err)
		}
		want := runForgeTarget{Forge: "github", Repo: "x/y", DefaultBranchUnresolvedReason: "repository_not_visible"}
		if got != want {
			t.Fatalf("target = %+v, want %+v", got, want)
		}
	})
	t.Run("gitlab_copies_default_branch", func(t *testing.T) {
		fb, srv := newFakeBackend(t)
		r := newResolver(srv, nil)
		runID := uuid.New()
		fb.mu.Lock()
		fb.getRunByID[runID] = Run{
			ID: runID.String(), Repo: "acme/widgets", State: "running",
			Forge: "gitlab", ForgeBaseURL: "https://gitlab.example.com", DefaultBranch: "trunk",
		}
		fb.mu.Unlock()
		got, err := r.resolveRunForgeTarget(context.Background(), runID)
		if err != nil {
			t.Fatalf("resolveRunForgeTarget: %v", err)
		}
		want := runForgeTarget{Forge: "gitlab", GitLabBaseURL: "https://gitlab.example.com", Repo: "acme/widgets", DefaultBranch: "trunk"}
		if got != want {
			t.Fatalf("target = %+v, want %+v", got, want)
		}
	})
	t.Run("unknown_forge_refuses", func(t *testing.T) {
		fb, srv := newFakeBackend(t)
		r := newResolver(srv, nil)
		runID := uuid.New()
		fb.mu.Lock()
		fb.getRunByID[runID] = Run{ID: runID.String(), Repo: "x/y", State: "running", Forge: "bitbucket"}
		fb.mu.Unlock()
		_, err := r.resolveRunForgeTarget(context.Background(), runID)
		if err == nil || !strings.Contains(err.Error(), `"bitbucket"`) {
			t.Fatalf("an unknown forge must REFUSE naming the value; got %v", err)
		}
	})
}

// TestRunStage_GitLabRun_DefaultsRepoFromRunRow_SkipsOriginDetect: github_repo
// omitted on a gitlab run → `--github-repo <path_with_namespace>` from the run
// row, and the github.com-only origin detector is never consulted (it would
// refuse the GitLab origin stubbed here). Counterfactual: delete the
// `repo = forgeTarget.Repo` default in runStage and this goes RED on the
// auto-detect error.
func TestRunStage_GitLabRun_DefaultsRepoFromRunRow_SkipsOriginDetect(t *testing.T) {
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)
	argv := captureArgv(t)
	withFakeGitRemote(t, "git@gitlab.example.com:acme/platform/widgets.git", nil)

	runID := uuid.New()
	stageID := uuid.New()
	seedStageOfType(fb, runID, stageID, "implement", "pending")
	seedGitLabRun(fb, runID, "acme/platform/widgets", "https://gitlab.example.com")

	// A gitlab run reports forge_unsupported, so base_branch is passed (#4758).
	_, _, err := r.runStage(context.Background(), nil, RunStageInput{
		RunID: runID.String(), Workflow: "feature_change", Stage: "implement", BaseBranch: "main",
	})
	if err != nil {
		t.Fatalf("runStage: %v", err)
	}
	if !argvHasPair(*argv, "--github-repo", "acme/platform/widgets") {
		t.Fatalf("argv should carry --github-repo from the run row; got %v", *argv)
	}
	if !argvHasPair(*argv, "--forge", "gitlab") || !argvHasPair(*argv, "--gitlab-base-url", "https://gitlab.example.com") {
		t.Fatalf("argv should carry the gitlab forge flags; got %v", *argv)
	}
}

// TestRunStage_ForgeTarget_ReadViaSingleRunGet: the spawn carried the base URL
// the fake serves ONLY on the single-run route, and the list route was never
// read. Counterfactual: switch resolveRunForgeTarget to a list read and this
// goes RED on the base-URL refusal (the list body omits forge_base_url).
func TestRunStage_ForgeTarget_ReadViaSingleRunGet(t *testing.T) {
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)
	argv := captureArgv(t)

	runID := uuid.New()
	stageID := uuid.New()
	seedStageOfType(fb, runID, stageID, "implement", "pending")
	seedGitLabRun(fb, runID, "acme/widgets", "https://gitlab.example.com")
	// The list route would serve the SAME row minus forge_base_url.
	fb.mu.Lock()
	fb.listResp = listRunsResult{Items: []Run{fb.getRunByID[runID]}}
	fb.mu.Unlock()

	_, _, err := r.runStage(context.Background(), nil, RunStageInput{
		RunID: runID.String(), Workflow: "feature_change", Stage: "implement", GitHubRepo: "acme/widgets",
		BaseBranch: "main",
	})
	if err != nil {
		t.Fatalf("runStage: %v", err)
	}
	if !argvHasPair(*argv, "--gitlab-base-url", "https://gitlab.example.com") {
		t.Fatalf("spawn did not carry the single-run-route base URL: %v", *argv)
	}
	fb.mu.Lock()
	gets, lists := fb.getRunCalledByID[runID], fb.listRunCalls
	fb.mu.Unlock()
	if gets < 1 {
		t.Fatalf("GET /v0/runs/{id} was never read for the target")
	}
	if lists != 0 {
		t.Fatalf("GET /v0/runs (list) was read %d times; the forge target must come from the single-run route only", lists)
	}
}

// TestRunStage_GitLabRun_NoBaseURL_RefusesBeforeHostDispatchMarker: a gitlab
// run with no forge_base_url refuses with NO host-dispatch marker POST and NO
// spawn — committed state, not just error identity. Counterfactual: delete the
// empty-ForgeBaseURL refusal in resolveRunForgeTarget and this goes RED (the
// marker fires and a runner spawns with an empty --gitlab-base-url).
func TestRunStage_GitLabRun_NoBaseURL_RefusesBeforeHostDispatchMarker(t *testing.T) {
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)
	calls := captureAllArgv(t)

	runID := uuid.New()
	stageID := uuid.New()
	seedStageOfType(fb, runID, stageID, "implement", "pending")
	seedGitLabRun(fb, runID, "acme/widgets", "")

	_, _, err := r.runStage(context.Background(), nil, RunStageInput{
		RunID: runID.String(), Workflow: "feature_change", Stage: "implement", GitHubRepo: "acme/widgets",
	})
	if err == nil {
		t.Fatal("expected a refusal for a gitlab run with no forge_base_url")
	}
	if !strings.Contains(err.Error(), "forge_base_url") {
		t.Errorf("refusal should name forge_base_url: %v", err)
	}
	if len(*calls) != 0 {
		t.Fatalf("runner spawned despite the refusal: %v", *calls)
	}
	fb.mu.Lock()
	marker := fb.hostDispatchCalledByID[stageID]
	fb.mu.Unlock()
	if marker != 0 {
		t.Fatalf("host-dispatch marker POSTed %d times; the refusal must land BEFORE any state-committing step", marker)
	}
}

// TestRunStage_RunReadFails_RefusesSpawn: an unreadable run row refuses the
// spawn (no github default, no marker, no runner). Counterfactual: make
// resolveRunForgeTarget return a github target on a read error and this goes
// RED.
func TestRunStage_RunReadFails_RefusesSpawn(t *testing.T) {
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)
	calls := captureAllArgv(t)

	runID := uuid.New()
	stageID := uuid.New()
	seedStageOfType(fb, runID, stageID, "implement", "pending")
	fb.mu.Lock()
	fb.getStatusByID[runID] = http.StatusInternalServerError
	fb.mu.Unlock()

	_, _, err := r.runStage(context.Background(), nil, RunStageInput{
		RunID: runID.String(), Workflow: "feature_change", Stage: "implement", GitHubRepo: "x/y",
	})
	if err == nil {
		t.Fatal("expected a refusal when the run row is unreadable")
	}
	if !strings.Contains(err.Error(), "could not read run") || !strings.Contains(err.Error(), "not spawning") {
		t.Errorf("refusal wording: %v", err)
	}
	if len(*calls) != 0 {
		t.Fatalf("runner spawned despite the unreadable run: %v", *calls)
	}
	fb.mu.Lock()
	marker := fb.hostDispatchCalledByID[stageID]
	fb.mu.Unlock()
	if marker != 0 {
		t.Fatalf("host-dispatch marker POSTed %d times on a refused spawn", marker)
	}
}

// TestRunStage_OlderBackendNoForgeField_DefaultsGitHub: a run row with no
// forge key (pre-#3463 backend) spawns as github with the unchanged argv —
// the one mixed-version degrade.
func TestRunStage_OlderBackendNoForgeField_DefaultsGitHub(t *testing.T) {
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)
	argv := captureArgv(t)

	runID := uuid.New()
	stageID := uuid.New()
	seedStageOfType(fb, runID, stageID, "implement", "pending")
	fb.mu.Lock()
	fb.getRunByID[runID] = Run{ID: runID.String(), Repo: "x/y", State: "running"}
	fb.mu.Unlock()

	_, _, err := r.runStage(context.Background(), nil, RunStageInput{
		RunID: runID.String(), Workflow: "feature_change", Stage: "implement", GitHubRepo: "x/y",
	})
	if err != nil {
		t.Fatalf("runStage: %v", err)
	}
	for _, tok := range *argv {
		if tok == "--forge" || tok == "--gitlab-base-url" {
			t.Fatalf("github argv must carry no forge flag: %v", *argv)
		}
	}
	if !argvHasPair(*argv, "--github-repo", "x/y") {
		t.Fatalf("argv missing --github-repo x/y: %v", *argv)
	}
}

// TestRunStage_NextActions_AcceptanceHeldOnPartialIntegration is approval
// condition C2: the SECOND nextActionsFor call site — the run_stage post-stage
// snapshot — carries the same #4080 hold getRunStatus does. MECHANISM: a local
// decomposed parent whose plan/implement/review settled and whose acceptance
// stage is still awaiting a host dispatch after the stage call returns, so
// classifyNextActions emits acceptance_pending with a fishhawk_dispatch_stage
// stage=acceptance; its newest slices_integrated covers only one of two
// succeeded children. Without the run_stage.go wiring the snapshot offers that
// dispatch under state acceptance_pending.
func TestRunStage_NextActions_AcceptanceHeldOnPartialIntegration(t *testing.T) {
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)
	captureArgv(t)

	runID, acceptanceID := uuid.New(), uuid.New()
	seedAcceptanceArmRun(fb, runID, acceptanceID, "awaiting_host_dispatch")
	fb.mu.Lock()
	row := fb.getRunByID[runID]
	row.RunnerKind = "local"
	fb.getRunByID[runID] = row
	fb.mu.Unlock()
	a, b := uuid.New(), uuid.New()
	seedChildWithSlice(fb, a, "succeeded", "succeeded", 0, nil)
	seedChildWithSlice(fb, b, "succeeded", "succeeded", 1, nil)
	seedPlanDecomposed(fb, runID, []string{a.String(), b.String()}, 0)
	seedSlicesIntegrated(t, fb, runID, "fishhawk/run-x", []string{a.String()})

	// Settle implement after its admission, leaving acceptance parked.
	fb.mu.Lock()
	implID := fb.stagesByRun[runID][1].ID
	fb.mu.Unlock()
	settleOnLaunch(t, fb, runID, uuid.MustParse(implID), "succeeded")
	_, out, err := r.runStage(context.Background(), nil, RunStageInput{
		RunID:      runID.String(),
		StageID:    implID,
		Workflow:   "feature_change",
		Stage:      "implement",
		GitHubRepo: "x/y",
	})
	if err != nil {
		t.Fatalf("runStage(implement): %v", err)
	}
	if out.NextActions == nil {
		t.Fatal("NextActions is nil; want the post-stage snapshot block")
	}
	if out.NextActions.State != acceptanceHeldIntegrationIncompleteState {
		t.Fatalf("next_actions.state = %q, want %s through the run_stage post-stage snapshot", out.NextActions.State, acceptanceHeldIntegrationIncompleteState)
	}
	if offersAcceptanceDispatch(out.NextActions) {
		t.Errorf("post-stage next_actions still offers an acceptance dispatch: %+v", out.NextActions.Actions)
	}
	if !nextActionOffered(out.NextActions, "fishhawk_await_children") || out.NextActions.Actions[0].Action != "fishhawk_await_children" {
		t.Errorf("first action = %+v, want fishhawk_await_children", out.NextActions.Actions)
	}
}

// TestRunStage_NextActions_AcceptanceVerdictPending pins the E72.56 / #4072
// sentinel THROUGH the run_stage call site: a blocking acceptance run_stage
// that returns seconds after the stage settled — with only its dispatch anchor
// in the window, because the runner ships the verdict AFTER the trace upload —
// classifies acceptance_verdict_pending (wait), not the retry-offering
// outcome-unknown arm. Counterfactual (run): revert run_stage.go to
// latestAcceptanceVerdict -> acceptance_settled_outcome_unknown -> RED.
func TestRunStage_NextActions_AcceptanceVerdictPending(t *testing.T) {
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)
	captureArgv(t)

	runID := uuid.New()
	acceptanceID := uuid.New()
	seedAcceptanceArmRun(fb, runID, acceptanceID, "pending")

	ended := time.Now().UTC().Add(-2 * time.Second)
	sid := acceptanceID.String()
	fb.mu.Lock()
	fb.stagesByRun[runID][3].EndedAt = &ended
	fb.auditByRun[runID] = []AuditEntry{{Category: auditCategoryAcceptanceDispatched, Sequence: 10, StageID: &sid, Payload: map[string]any{}}}
	fb.mu.Unlock()

	settleOnLaunch(t, fb, runID, acceptanceID, "succeeded")
	out := runAcceptanceStage(t, r, runID, acceptanceID)
	if out.NextActions.State != "acceptance_verdict_pending" {
		t.Errorf("next_actions.state = %q, want acceptance_verdict_pending", out.NextActions.State)
	}
	if !nextActionOffered(out.NextActions, "fishhawk_await_stage") {
		t.Errorf("verdict_pending should offer fishhawk_await_stage; got %+v", out.NextActions.Actions)
	}
	if nextActionOffered(out.NextActions, "fishhawk_retry_stage") || nextActionOffered(out.NextActions, "fishhawk_merge_run") {
		t.Errorf("verdict_pending must offer neither retry nor merge; got %+v", out.NextActions.Actions)
	}
}

// --- base branch (#4758) -----------------------------------------------------

// seedRunDefaultBranch seeds a github run row whose single-run read carries
// default_branch or default_branch_unresolved_reason (#4660).
func seedRunDefaultBranch(fb *fakeBackend, runID uuid.UUID, branch, unresolved string) {
	fb.mu.Lock()
	defer fb.mu.Unlock()
	fb.getRunByID[runID] = Run{
		ID: runID.String(), Repo: "x/y", State: "running", RunnerKind: "local",
		DefaultBranch: branch, DefaultBranchUnresolvedReason: unresolved,
	}
}

// TestRunStage_OmittedBaseBranch_SpawnsAgainstRunDefaultBranch: base_branch
// omitted on a run whose forge default_branch is "trunk" → the implement argv
// carries --base-branch trunk AND --check-base-ref trunk (#4758). CF: make
// run_stage's call site return in.BaseBranch and the argv carries "".
func TestRunStage_OmittedBaseBranch_SpawnsAgainstRunDefaultBranch(t *testing.T) {
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)
	argv := captureArgv(t)

	runID, stageID := uuid.New(), uuid.New()
	seedStageOfType(fb, runID, stageID, "implement", "pending")
	seedRunDefaultBranch(fb, runID, "trunk", "")

	if _, _, err := r.runStage(context.Background(), nil, RunStageInput{
		RunID: runID.String(), Workflow: "feature_change", Stage: "implement", GitHubRepo: "x/y",
	}); err != nil {
		t.Fatalf("runStage: %v", err)
	}
	if !argvHasPair(*argv, "--base-branch", "trunk") || !argvHasPair(*argv, "--check-base-ref", "trunk") {
		t.Fatalf("argv should carry --base-branch trunk and --check-base-ref trunk from the run's default_branch; got %v", *argv)
	}
}

// TestRunStage_UnresolvedDefaultBranch_RefusesBeforeMarker: base_branch
// omitted on a run whose default branch is unresolved → a refusal naming the
// reason, with ZERO host-dispatch marker POSTs and no runner spawned.
func TestRunStage_UnresolvedDefaultBranch_RefusesBeforeMarker(t *testing.T) {
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)
	calls := captureAllArgv(t)

	runID, stageID := uuid.New(), uuid.New()
	seedStageOfType(fb, runID, stageID, "implement", "pending")
	seedRunDefaultBranch(fb, runID, "", "repository_not_visible")

	_, _, err := r.runStage(context.Background(), nil, RunStageInput{
		RunID: runID.String(), Workflow: "feature_change", Stage: "implement", GitHubRepo: "x/y",
	})
	if err == nil {
		t.Fatal("expected a base_branch_unresolved refusal")
	}
	for _, want := range []string{"base_branch_unresolved", "repository_not_visible", "Pass base_branch explicitly"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal should name %q: %v", want, err)
		}
	}
	if len(*calls) != 0 {
		t.Fatalf("runner spawned despite the refusal: %v", *calls)
	}
	fb.mu.Lock()
	marker := fb.hostDispatchCalledByID[stageID]
	fb.mu.Unlock()
	if marker != 0 {
		t.Fatalf("host-dispatch marker POSTed %d times; the refusal must land BEFORE any state-committing step", marker)
	}
}

// TestRunStage_GitLabRun_NoBaseBranch_RefusesForgeUnsupported (approval
// condition C3): a gitlab run reports forge_unsupported, so an omitted
// base_branch refuses naming it — before any marker or spawn.
func TestRunStage_GitLabRun_NoBaseBranch_RefusesForgeUnsupported(t *testing.T) {
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)
	calls := captureAllArgv(t)

	runID, stageID := uuid.New(), uuid.New()
	seedStageOfType(fb, runID, stageID, "implement", "pending")
	seedGitLabRun(fb, runID, "acme/widgets", "https://gitlab.example.com")

	_, _, err := r.runStage(context.Background(), nil, RunStageInput{
		RunID: runID.String(), Workflow: "feature_change", Stage: "implement", GitHubRepo: "acme/widgets",
	})
	if err == nil {
		t.Fatal("expected a gitlab run with no base_branch to refuse")
	}
	for _, want := range []string{"base_branch_unresolved", "forge_unsupported", "Pass base_branch explicitly"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal should name %q: %v", want, err)
		}
	}
	if len(*calls) != 0 {
		t.Fatalf("runner spawned despite the refusal: %v", *calls)
	}
	fb.mu.Lock()
	marker := fb.hostDispatchCalledByID[stageID]
	fb.mu.Unlock()
	if marker != 0 {
		t.Fatalf("host-dispatch marker POSTed %d times before the refusal", marker)
	}
}

// TestRunStage_ExplicitBaseBranch_OverridesRunDefault: an explicit base_branch
// wins over a resolved default AND over an unresolved one.
func TestRunStage_ExplicitBaseBranch_OverridesRunDefault(t *testing.T) {
	for _, tc := range []struct{ name, branch, unresolved string }{
		{"resolved_trunk", "trunk", ""},
		{"unresolved", "", "repository_not_visible"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fb, srv := newFakeBackend(t)
			r := newResolver(srv, nil)
			argv := captureArgv(t)

			runID, stageID := uuid.New(), uuid.New()
			seedStageOfType(fb, runID, stageID, "implement", "pending")
			seedRunDefaultBranch(fb, runID, tc.branch, tc.unresolved)

			if _, _, err := r.runStage(context.Background(), nil, RunStageInput{
				RunID: runID.String(), Workflow: "feature_change", Stage: "implement", GitHubRepo: "x/y",
				BaseBranch: "release/x",
			}); err != nil {
				t.Fatalf("runStage: %v", err)
			}
			if !argvHasPair(*argv, "--base-branch", "release/x") || !argvHasPair(*argv, "--check-base-ref", "release/x") {
				t.Fatalf("an explicit base_branch must win; got %v", *argv)
			}
		})
	}
}

// TestRunStage_NextActions_BindingAssertionAndFanInVerifyFolds is the
// run_stage.go call-site pin for the two #5215 folds: it drives the REAL
// runStage handler with audit rows served by the package fake backend, so the
// crossing audit row → fold → tool result is what is under test. Deleting
// either fold call in run_stage.go reddens its row.
func TestRunStage_NextActions_BindingAssertionAndFanInVerifyFolds(t *testing.T) {
	t.Run("binding_assertion_failed_category_b", func(t *testing.T) {
		fb, srv := newFakeBackend(t)
		r := newResolver(srv, nil)
		captureArgv(t)
		runID, implID := uuid.New(), uuid.New()
		category, reason := "B", "scope completeness failed by the operator"
		implStage := implID.String()
		fb.mu.Lock()
		fb.getRunByID[runID] = Run{ID: runID.String(), Repo: "x/y", State: "running", WorkflowID: "feature_change", RunnerKind: "local"}
		fb.stagesByRun[runID] = []Stage{
			{ID: uuid.NewString(), RunID: runID.String(), Sequence: 1, Type: "plan", State: "succeeded"},
			{ID: implStage, RunID: runID.String(), Sequence: 2, Type: "implement", State: "failed", FailureCategory: &category, FailureReason: &reason},
		}
		fb.auditByRun[runID] = []AuditEntry{
			{ID: uuid.NewString(), Sequence: 6, RunID: runID.String(), StageID: &implStage, Category: auditCategoryScopeCompletenessFailed, Payload: baAssertions},
			{ID: uuid.NewString(), Sequence: 5, RunID: runID.String(), StageID: &implStage, Category: auditCategoryScopeCompletenessParked, Payload: baAssertions},
		}
		fb.mu.Unlock()
		settleOnLaunch(t, fb, runID, implID, "failed")
		_, out, err := r.runStage(context.Background(), nil, RunStageInput{
			RunID: runID.String(), StageID: implStage, Workflow: "feature_change", Stage: "implement", GitHubRepo: "x/y",
		})
		if err != nil {
			t.Fatalf("runStage(implement): %v", err)
		}
		if out.NextActions == nil || out.NextActions.State != "implement_failed_category_b" {
			t.Fatalf("next_actions = %+v, want implement_failed_category_b", out.NextActions)
		}
		a := findAction(t, out.NextActions, "fishhawk_resume_run")
		if a.Params["reason"] != bindingAssertionResumeReasonPlaceholder || !strings.Contains(a.Reason, "parks again or fails") {
			t.Errorf("served resume action = %+v, want the binding-assertion recovery fold applied", a)
		}
	})
	// The post-stage snapshot is read after a stage settles, so this row drives
	// the run's plan stage through admission and settlement and serves the parent implement stage re-opened at
	// awaiting_host_dispatch for the fan-in verify-only pass.
	t.Run("fan_in_verify_pass_pending_parent", func(t *testing.T) {
		fb, srv := newFakeBackend(t)
		r := newResolver(srv, nil)
		captureArgv(t)
		runID, implID, planID := uuid.New(), uuid.New(), uuid.New()
		implStage := implID.String()
		fb.mu.Lock()
		fb.getRunByID[runID] = Run{ID: runID.String(), Repo: "x/y", State: "running", WorkflowID: "feature_change", RunnerKind: "local"}
		fb.stagesByRun[runID] = []Stage{
			{ID: planID.String(), RunID: runID.String(), Sequence: 1, Type: "plan", State: "succeeded"},
			{ID: implStage, RunID: runID.String(), Sequence: 2, Type: "implement", State: "awaiting_host_dispatch"},
		}
		fb.auditByRun[runID] = []AuditEntry{
			{ID: uuid.NewString(), Sequence: 7, RunID: runID.String(), StageID: &implStage, Category: categoryStageMergeCandidateVerifyTriggered, Payload: map[string]any{"cause": "fan_in"}},
		}
		fb.mu.Unlock()
		settleOnLaunch(t, fb, runID, planID, "succeeded")
		_, out, err := r.runStage(context.Background(), nil, RunStageInput{
			RunID: runID.String(), StageID: planID.String(), Workflow: "feature_change", Stage: "plan", GitHubRepo: "x/y",
		})
		if err != nil {
			t.Fatalf("runStage(plan): %v", err)
		}
		if out.NextActions == nil {
			t.Fatal("next_actions absent")
		}
		var found bool
		for _, a := range out.NextActions.Actions {
			if a.Action == "fishhawk_await_stage" && a.Params["stage_id"] == implStage && strings.Contains(a.Reason, "fan-in verify-only pass") {
				found = true
			}
		}
		if !found {
			t.Errorf("served next_actions %v carry no fan-in verify-pass await (state %s)", actionNames(out.NextActions), out.NextActions.State)
		}
	})
}

// --- queued dispatch (#3969 / ADR-094 D1) -----------------------------------

// queuedMarkerScript wraps the shared fakeBackend's server so the
// host-dispatch marker answers 409 concurrency_slot_queued (slotQueuedBody,
// which carries no base_branch) until admit is called. Every later marker
// call, and every other route, is the shared fake's own handler, which flips
// the seeded stage awaiting_host_dispatch -> dispatched with transitioned:true.
type queuedMarkerScript struct {
	mu       sync.Mutex
	admitted bool
	queued   int // 409 answers served
}

func (s *queuedMarkerScript) admit() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.admitted = true
}

func (s *queuedMarkerScript) queuedAnswers() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.queued
}

// newQueuedMarkerResolver is newResolver over srv with the marker scripted by
// a queuedMarkerScript.
func newQueuedMarkerResolver(t *testing.T, srv *httptest.Server) (*queuedMarkerScript, *runResolver) {
	t.Helper()
	sc := &queuedMarkerScript{}
	inner := srv.Config.Handler
	wrapped := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/host-dispatch") {
			sc.mu.Lock()
			admitted := sc.admitted
			if !admitted {
				sc.queued++
			}
			sc.mu.Unlock()
			if !admitted {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(slotQueuedBody))
				return
			}
		}
		inner.ServeHTTP(w, r)
	}))
	t.Cleanup(wrapped.Close)
	return sc, newResolver(wrapped, nil)
}

// queuedSpawnCall is one recorded dispatchSpawnDetached call.
type queuedSpawnCall struct {
	binary     string
	argv, env  []string
	runID, stg string
}

// queuedSpawnLog records dispatchSpawnDetached calls under mu (the slot
// waiter spawns from its own goroutine).
type queuedSpawnLog struct {
	mu    sync.Mutex
	calls []queuedSpawnCall
}

func (l *queuedSpawnLog) spawn(binary string, argv, env []string, runID, stageID string, _ detachedFailureReporter, _ detachedStageStateProbe) (string, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.calls = append(l.calls, queuedSpawnCall{binary: binary, argv: append([]string(nil), argv...), env: append([]string(nil), env...), runID: runID, stg: stageID})
	return "/dev/null", nil
}

func (l *queuedSpawnLog) snapshot() []queuedSpawnCall {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]queuedSpawnCall(nil), l.calls...)
}

// queuedRunStageSeams swaps the seams a queued run_stage reaches: the
// detached spawn (recorded), the blocking runStageCommand (forbidden: counted
// and failed), runStageLookPath, and the waiter's poll interval and cap,
// shrunk BEFORE the queued call because the call reads them synchronously
// (approval condition Q6). Its last cleanup, which runs first, waits for every
// waiter to exit before the seams are restored.
func queuedRunStageSeams(t *testing.T) (*queuedSpawnLog, *atomic.Int32) {
	t.Helper()
	rec := &queuedSpawnLog{}
	blocking := new(atomic.Int32)
	savedSpawn, savedCmd, savedLook := dispatchSpawnDetached, runStageCommand, runStageLookPath
	savedPoll, savedCap := concurrencySlotPollInterval, concurrencyWaiterCap
	dispatchSpawnDetached = rec.spawn
	runStageCommand = func(name string, args ...string) *exec.Cmd {
		blocking.Add(1)
		t.Errorf("runStageCommand(%s %v) called: a queued fishhawk_run_stage must never spawn the blocking runner", name, args)
		return exec.Command("sh", "-c", "exit 0")
	}
	runStageLookPath = func(string) (string, error) { return "/fake/fishhawk-runner", nil }
	concurrencySlotPollInterval = 5 * time.Millisecond
	concurrencyWaiterCap = timescale.D(20 * time.Second)
	t.Cleanup(func() {
		dispatchSpawnDetached, runStageCommand, runStageLookPath = savedSpawn, savedCmd, savedLook
		concurrencySlotPollInterval, concurrencyWaiterCap = savedPoll, savedCap
	})
	t.Cleanup(func() { waitSlotWaitersDrained(t) })
	return rec, blocking
}

// waitSlotWaitersDrained waits until the process-wide waiter registry is empty.
func waitSlotWaitersDrained(t *testing.T) {
	t.Helper()
	slotWaitFor(t, "every slot waiter exited", func() bool {
		slotWaiters.mu.Lock()
		defer slotWaiters.mu.Unlock()
		return len(slotWaiters.active) == 0
	})
}

// TestRunStage_QueuedDispatchReturnsAwaitingSlot (#3969): a 409
// concurrency_slot_queued marker answer is NOT a failure on the blocking verb.
// run_stage spawns NOTHING blocking, starts this session's slot waiter and
// returns early with outcome awaiting_concurrency_slot, the queue block and a
// fishhawk_await_stage next step. A second call on the still-queued stage
// reports waiter already_waiting and spawns nothing more. On admission the
// waiter spawns the runner exactly once, DETACHED, and exits.
func TestRunStage_QueuedDispatchReturnsAwaitingSlot(t *testing.T) {
	for _, stage := range []string{"plan", "implement"} {
		t.Run(stage, func(t *testing.T) {
			fb, srv := newFakeBackend(t)
			sc, r := newQueuedMarkerResolver(t, srv)
			r.api.hostLabel = fixedHostLabel("h1")
			rec, blocking := queuedRunStageSeams(t)
			runID, stageID := uuid.New(), uuid.New()
			seedStageOfType(fb, runID, stageID, stage, "awaiting_host_dispatch")
			in := RunStageInput{
				RunID: runID.String(), Workflow: "feature_change", Stage: stage,
				WorkingDir: t.TempDir(), GitHubRepo: "x/y", PushAndOpenPR: boolPtr(false),
			}

			_, out, err := r.runStage(context.Background(), nil, in)
			if err != nil {
				t.Fatalf("runStage on a queued marker: %v (a queued dispatch is not a failure)", err)
			}
			if out.Outcome != "awaiting_concurrency_slot" {
				t.Fatalf("outcome = %q, want awaiting_concurrency_slot", out.Outcome)
			}
			slot := out.ConcurrencySlot
			if slot == nil || slot.Status != concurrencyStatusAwaitingSlot || slot.Group != "local-implement:h1" || slot.Position != 2 ||
				slot.Waiter != slotWaiterStarted || len(slot.Holders) != 1 || slot.EnqueuedAt == nil {
				t.Fatalf("concurrency_slot = %+v, want the queued block with a started waiter", slot)
			}
			ns := out.NextStep
			if ns == nil || ns.Action != "fishhawk_await_stage" || ns.Params["run_id"] != runID.String() ||
				ns.Params["stage_id"] != stageID.String() || ns.Params["stage"] != stage || !strings.Contains(ns.Precondition, "QUEUED") {
				t.Fatalf("next_step = %+v, want fishhawk_await_stage on the queued handle naming the queue", ns)
			}
			if out.StageState != "awaiting_host_dispatch" || out.StageWaitStatus == nil || out.ResolvedWorkingDir != in.WorkingDir ||
				!strings.Contains(out.RunURL, runID.String()) {
				t.Fatalf("output = %+v, want the queued stage's state, wait status, working dir and run url", out)
			}
			joined := strings.Join(out.Warnings, "\n")
			for _, want := range []string{"NO runner was spawned", "DETACHED", "re-invoke fishhawk_run_stage"} {
				if !strings.Contains(joined, want) {
					t.Errorf("warnings missing %q: %s", want, joined)
				}
			}
			if n := len(rec.snapshot()); n != 0 {
				t.Fatalf("detached spawns = %d at return, want 0 while queued", n)
			}

			// A second call on the still-queued stage finds the live waiter.
			_, out2, err := r.runStage(context.Background(), nil, in)
			if err != nil || out2.Outcome != "awaiting_concurrency_slot" || out2.ConcurrencySlot == nil ||
				out2.ConcurrencySlot.Waiter != slotWaiterAlreadyWaiting {
				t.Fatalf("second call = %+v, %v; want awaiting_concurrency_slot with waiter already_waiting", out2.ConcurrencySlot, err)
			}

			sc.admit()
			slotWaitFor(t, "the waiter's detached spawn after admission", func() bool { return len(rec.snapshot()) > 0 })
			waitSlotWaitersDrained(t)
			calls := rec.snapshot()
			// Never print the env: the process environment may carry a real token.
			if len(calls) != 1 {
				t.Fatalf("detached spawns = %d, want exactly one for the %s stage", len(calls), stage)
			}
			if c := calls[0]; c.stg != stageID.String() || c.runID != runID.String() ||
				c.binary != "/fake/fishhawk-runner" || !argvHasPair(c.argv, "--stage", stage) {
				t.Fatalf("detached spawn = {binary:%q run:%q stage:%q argv:%v}, want the %s stage's spawn", c.binary, c.runID, c.stg, c.argv, stage)
			}
			if n := blocking.Load(); n != 0 {
				t.Fatalf("runStageCommand calls = %d, want 0 before and after admission", n)
			}
			if sc.queuedAnswers() < 2 {
				t.Errorf("queued answers = %d, want the queued call, the second call and the waiter's polls", sc.queuedAnswers())
			}
			fb.mu.Lock()
			state := fb.stagesByRun[runID][0].State
			fb.mu.Unlock()
			if state != "dispatched" {
				t.Fatalf("stage state = %q, want dispatched after the waiter's admission", state)
			}
		})
	}
}

// TestRunStage_QueuedPrepareUsesAdmissionTimeInputs (approval condition Q3,
// ADR-087): the queued arm's prepare re-resolves the runner binary and
// rebuilds the env with the token CURRENT at admission. The binary and token
// change after the queued call returns and before the waiter is admitted; the
// detached spawn carries the new values, not the queue-time ones.
func TestRunStage_QueuedPrepareUsesAdmissionTimeInputs(t *testing.T) {
	fb, srv := newFakeBackend(t)
	sc, r := newQueuedMarkerResolver(t, srv)
	rec, _ := queuedRunStageSeams(t)
	runnerBin := "/old/fishhawk-runner"
	r.getenv = func(k string) string {
		if k == "FISHHAWK_RUNNER_BIN" {
			return runnerBin
		}
		return ""
	}
	var captured []slotWaiterSpec
	saved := startSlotWaiter
	startSlotWaiter = func(spec slotWaiterSpec) (string, <-chan struct{}) {
		captured = append(captured, spec)
		return slotWaiterStarted, nil
	}
	t.Cleanup(func() { startSlotWaiter = saved })
	runID, stageID := uuid.New(), uuid.New()
	seedStageOfType(fb, runID, stageID, "implement", "awaiting_host_dispatch")

	_, out, err := r.runStage(context.Background(), nil, RunStageInput{
		RunID: runID.String(), Workflow: "feature_change", Stage: "implement",
		WorkingDir: t.TempDir(), GitHubRepo: "x/y", PushAndOpenPR: boolPtr(false),
	})
	if err != nil || out.Outcome != "awaiting_concurrency_slot" || len(captured) != 1 {
		t.Fatalf("runStage = %q, %v, waiter starts %d; want one queued waiter", out.Outcome, err, len(captured))
	}
	spec := captured[0]
	if spec.verb != "fishhawk_run_stage" || spec.stageID != stageID || spec.runID != runID || len(spec.nonce) != 36 ||
		spec.poll != 5*time.Millisecond || spec.spawn == nil || spec.report == nil || spec.probe == nil {
		t.Fatalf("waiter spec = %+v, want the stage, a nonce, the shrunk poll and the detached spawn/report/probe", spec)
	}

	// Between queue and admission: a new runner binary and a rotated token.
	runnerBin = "/new/fishhawk-runner"
	r.api.token = "tok-rotated"
	sc.admit()
	_, done := slotWaiters.start(spec) // the real waiter, started after the change
	waitDone(t, done)
	calls := rec.snapshot()
	if len(calls) != 1 {
		t.Fatalf("detached spawns = %d, want exactly one on admission", len(calls))
	}
	if calls[0].binary != "/new/fishhawk-runner" {
		t.Errorf("spawned binary = %q, want the admission-time /new/fishhawk-runner", calls[0].binary)
	}
	// Never print the env: the process environment may carry a real token.
	hasRotated, hasQueueTime := envHas(calls[0].env, "FISHHAWK_API_TOKEN=tok-rotated"), envHas(calls[0].env, "FISHHAWK_API_TOKEN=tok-test")
	if !hasRotated || hasQueueTime {
		t.Errorf("spawn env: admission-time token present = %v, queue-time token present = %v; want only the admission-time FISHHAWK_API_TOKEN=tok-rotated", hasRotated, hasQueueTime)
	}
	if !argvHasPair(calls[0].argv, "--stage-id", stageID.String()) {
		t.Errorf("spawn argv = %v, want the implement stage's argv", calls[0].argv)
	}
}

// TestRunStage_LiveWaiterOwnsSpawnOnTransitionedFalse (#3969, concern
// 86b55541): when the marker answers 200 transitioned:false while this
// process's slot waiter holds the stage — or held it at any point in this
// invocation, then spawned and exited — the waiter's admission dispatched it,
// so run_stage spawns NOTHING and returns awaiting_concurrency_slot with the
// await_stage next step. The marker flips the stage to dispatched itself
// (hostDispatchForceNoop), modelling the waiter's admission landing inside
// the window. With no waiter the marker loser must refuse.
func TestRunStage_LiveWaiterOwnsSpawnOnTransitionedFalse(t *testing.T) {
	forbidNewSlotWaiter(t)
	for _, tc := range []struct {
		name string
		// hold registers a live waiter before the call; exitAtMarker exits it
		// on the marker POST, before the answer.
		hold, exitAtMarker bool
	}{
		{name: "waiter live through the marker", hold: true},
		{name: "waiter exits inside the window", hold: true, exitAtMarker: true},
		{name: "no-waiter"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fb, srv := newFakeBackend(t)
			blocking := captureAllArgv(t)
			detached := &queuedSpawnLog{}
			savedSpawn := dispatchSpawnDetached
			dispatchSpawnDetached = detached.spawn
			t.Cleanup(func() { dispatchSpawnDetached = savedSpawn })
			runID, stageID := uuid.New(), uuid.New()
			seedStageOfType(fb, runID, stageID, "implement", "awaiting_host_dispatch")
			fb.mu.Lock()
			fb.hostDispatchForceNoop = true
			fb.mu.Unlock()
			release := func() {}
			if tc.hold {
				release = holdSlotWaiter(t, stageID)
			}
			inner := srv.Config.Handler
			wrapped := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/host-dispatch") && tc.exitAtMarker {
					release() // the waiter spawned and exited before the answer
				}
				inner.ServeHTTP(w, r)
			}))
			t.Cleanup(wrapped.Close)
			r := newResolver(wrapped, nil)

			_, out, err := r.runStage(context.Background(), nil, RunStageInput{
				RunID: runID.String(), Workflow: "feature_change", Stage: "implement",
				WorkingDir: t.TempDir(), GitHubRepo: "x/y", PushAndOpenPR: boolPtr(false),
			})
			if got := len(*blocking) + len(detached.snapshot()); got != 0 {
				t.Fatalf("spawns = %d, want 0", got)
			}
			if slotWaiters.heldSince(stageID, slotWaiters.mark()) != (tc.hold && !tc.exitAtMarker) {
				t.Fatal("unexpected waiter after marker")
			}
			if !tc.hold {
				if err == nil {
					t.Fatal("no waiter: expected refusal")
				}
				checkDispatchText(t, err.Error(), "transitioned", runID.String(), stageID.String(), "fishhawk_get_run_status")
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if out.Outcome != concurrencyStatusAwaitingSlot || out.ConcurrencySlot == nil || out.ConcurrencySlot.Waiter != slotWaiterAlreadyWaiting {
				t.Fatalf("outcome = %q, concurrency_slot = %+v; want awaiting_concurrency_slot with waiter already_waiting", out.Outcome, out.ConcurrencySlot)
			}
			ns := out.NextStep
			if ns == nil || ns.Action != "fishhawk_await_stage" || ns.Params["stage_id"] != stageID.String() || ns.Params["run_id"] != runID.String() {
				t.Fatalf("next_step = %+v, want fishhawk_await_stage on the stage", ns)
			}
			if out.StageState != "dispatched" {
				t.Errorf("stage_state = %q, want dispatched (the waiter's admission)", out.StageState)
			}
			joined := strings.Join(out.Warnings, "\n")
			for _, want := range []string{"may own the spawn", "fresh eligible local park", "fishhawk_get_run_status", "exited without admission", "re-invoke fishhawk_run_stage", "fishhawk_run_stage call are DROPPED"} {
				if !strings.Contains(joined, want) {
					t.Errorf("warnings missing %q: %s", want, joined)
				}
			}
		})
	}
}

// envHas reports whether env carries the exact entry kv.
func envHas(env []string, kv string) bool {
	for _, e := range env {
		if e == kv {
			return true
		}
	}
	return false
}

// TestRunStage_QueuedOutputSchema (approval condition Q8): the reflected
// RunStageOutput schema advertises the awaiting_concurrency_slot outcome and
// the concurrency_slot and next_step fields, and a queued result validates
// against it (the go-sdk validates tool output against this schema).
func TestRunStage_QueuedOutputSchema(t *testing.T) {
	schema, err := jsonschema.For[RunStageOutput](nil)
	if err != nil {
		t.Fatalf("infer RunStageOutput schema: %v", err)
	}
	for field, wants := range map[string][]string{
		"outcome":          {"awaiting_concurrency_slot", "NON-terminal", "fishhawk_await_stage"},
		"concurrency_slot": {"outcome==awaiting_concurrency_slot", "NO runner was spawned", "DETACHED"},
		"next_step":        {"outcome==awaiting_concurrency_slot", "fishhawk_await_stage", "audit log"},
	} {
		prop, ok := schema.Properties[field]
		if !ok {
			t.Errorf("RunStageOutput schema has no %q property", field)
			continue
		}
		for _, want := range wants {
			if !strings.Contains(prop.Description, want) {
				t.Errorf("%s description missing %q: %s", field, want, prop.Description)
			}
		}
	}
	resolved, err := schema.Resolve(nil)
	if err != nil {
		t.Fatalf("resolve schema: %v", err)
	}
	q, _ := asConcurrencySlotQueued(newConcurrencySlotQueuedError(&apiError{StatusCode: 409, Code: concurrencySlotQueuedCode,
		Details: map[string]any{"group": "local-implement:h1", "limit": 1, "position": 1}}))
	slot := q.stageConcurrency()
	slot.Waiter = slotWaiterStarted
	out := RunStageOutput{
		StageState: "awaiting_host_dispatch", Events: []RunnerEvent{}, Outcome: "awaiting_concurrency_slot",
		ConcurrencySlot: slot, NextStep: queuedAwaitStageNextStep(uuid.NewString(), uuid.NewString(), "plan"),
	}
	raw, err := json.Marshal(out)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var instance map[string]any
	if err := json.Unmarshal(raw, &instance); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if err := resolved.Validate(instance); err != nil {
		t.Fatalf("a queued RunStageOutput fails the output schema: %v", err)
	}
}

// TestRunStage_Description_QueuedDispatch pins the tool text for the queued
// arm (#3969).
func TestRunStage_Description_QueuedDispatch(t *testing.T) {
	desc := strings.Join(strings.Fields(listToolDescriptions(t)["fishhawk_run_stage"]), " ")
	for _, want := range []string{
		"outcome awaiting_concurrency_slot (NON-terminal)",
		"spawns the runner DETACHED on admission",
		"next_step fishhawk_await_stage",
		"read the event stream from the audit log or the signed trace",
		"plan, implement, acceptance and review stages alike",
		"rechecks target.provision supply, entitlement and checkout at admission",
	} {
		if !strings.Contains(desc, want) {
			t.Errorf("fishhawk_run_stage description missing %q", want)
		}
	}
}

// --- marker base for a dependent decomposition child (#5299) ---------------

// seedMarkerBase makes the shared fake's host-dispatch marker name base for
// stageID, as the server does for a DEPENDENT decomposition child (#2363).
func seedMarkerBase(fb *fakeBackend, stageID uuid.UUID, base string) {
	fb.mu.Lock()
	defer fb.mu.Unlock()
	if fb.hostDispatchBaseBranchByStage == nil {
		fb.hostDispatchBaseBranchByStage = map[string]string{}
	}
	fb.hostDispatchBaseBranchByStage[stageID.String()] = base
}

// TestRunStage_DependentChild_SpawnsOnMarkerBaseBranch: an IMMEDIATE admission
// whose 200 marker names the parent's consolidated branch spawns the blocking
// runner against it, not the run's default branch "main", and warns naming
// the override (#5299).
func TestRunStage_DependentChild_SpawnsOnMarkerBaseBranch(t *testing.T) {
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)
	argv := captureArgv(t)

	runID, stageID := uuid.New(), uuid.New()
	seedStageOfType(fb, runID, stageID, "implement", "pending")
	seedRunDefaultBranch(fb, runID, "main", "")
	seedMarkerBase(fb, stageID, markerBaseFixture)

	_, out, err := r.runStage(context.Background(), nil, RunStageInput{
		RunID: runID.String(), Workflow: "feature_change", Stage: "implement", GitHubRepo: "x/y",
	})
	if err != nil {
		t.Fatalf("runStage: %v", err)
	}
	assertSpawnedOnMarkerBase(t, *argv, "main")
	if joined := strings.Join(out.Warnings, "\n"); !strings.Contains(joined, "DEPENDENT decomposition child") || !strings.Contains(joined, markerBaseFixture) {
		t.Errorf("warnings = %q, want the marker-base override warning", out.Warnings)
	}
}

// TestRunStage_DependentChild_QueuedSpawnsOnAdmittingBaseBranch: the queued
// arm's prepare takes the ADMITTING response's base_branch. The queue-time 409
// carries none; the admitting 200 names the consolidated branch, and the
// waiter's detached spawn carries it, not "main".
func TestRunStage_DependentChild_QueuedSpawnsOnAdmittingBaseBranch(t *testing.T) {
	fb, srv := newFakeBackend(t)
	sc, r := newQueuedMarkerResolver(t, srv)
	rec, _ := queuedRunStageSeams(t)
	var captured []slotWaiterSpec
	saved := startSlotWaiter
	startSlotWaiter = func(spec slotWaiterSpec) (string, <-chan struct{}) {
		captured = append(captured, spec)
		return slotWaiterStarted, nil
	}
	t.Cleanup(func() { startSlotWaiter = saved })
	runID, stageID := uuid.New(), uuid.New()
	seedStageOfType(fb, runID, stageID, "implement", "awaiting_host_dispatch")
	seedRunDefaultBranch(fb, runID, "main", "")
	seedMarkerBase(fb, stageID, markerBaseFixture)

	_, out, err := r.runStage(context.Background(), nil, RunStageInput{
		RunID: runID.String(), Workflow: "feature_change", Stage: "implement",
		WorkingDir: t.TempDir(), GitHubRepo: "x/y", PushAndOpenPR: boolPtr(false),
	})
	if err != nil || out.Outcome != "awaiting_concurrency_slot" || len(captured) != 1 {
		t.Fatalf("runStage = %q, %v, waiter starts %d; want one queued waiter", out.Outcome, err, len(captured))
	}
	sc.admit()
	_, done := slotWaiters.start(captured[0])
	waitDone(t, done)
	calls := rec.snapshot()
	if len(calls) != 1 {
		t.Fatalf("detached spawns = %d, want exactly one on admission", len(calls))
	}
	assertSpawnedOnMarkerBase(t, calls[0].argv, "main")
}

// --- the marker's capacity_warning (#5615, ADR-094 A5) ----------------------

// newFixedMarkerResolver wraps the shared fake so every host-dispatch POST
// answers status with body, and returns a resolver against the wrapper with
// host label h1.
func newFixedMarkerResolver(t *testing.T, srv *httptest.Server, status int, body string) *runResolver {
	t.Helper()
	inner := srv.Config.Handler
	wrapped := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/host-dispatch") {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_, _ = w.Write([]byte(body))
			return
		}
		inner.ServeHTTP(w, r)
	}))
	t.Cleanup(wrapped.Close)
	r := newResolver(wrapped, nil)
	r.api.hostLabel = fixedHostLabel("h1")
	return r
}

// TestRunStage_SurfacesCapacityWarning (#5615): the marker's capacity_warning
// reaches fishhawk_run_stage's warnings on the immediate arm (blocking runner
// spawned) and on the queued arm; a warning-free answer adds nothing.
func TestRunStage_SurfacesCapacityWarning(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   bool
	}{
		{"immediate with warning", http.StatusOK, capacityWarningAdmitBody, true},
		{"queued with warning", http.StatusConflict, capacityWarningQueuedBody, true},
		{"immediate without warning", http.StatusOK, capacityPlainAdmitBody, false},
		{"queued without warning", http.StatusConflict, capacityPlainQueuedBody, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fb, srv := newFakeBackend(t)
			r := newFixedMarkerResolver(t, srv, tc.status, tc.body)
			captureArgv(t)
			saved := startSlotWaiter
			startSlotWaiter = func(slotWaiterSpec) (string, <-chan struct{}) { return slotWaiterAlreadyWaiting, nil }
			t.Cleanup(func() { startSlotWaiter = saved })
			runID, stageID := uuid.New(), uuid.New()
			seedStageOfType(fb, runID, stageID, "plan", "awaiting_host_dispatch")
			_, out, err := r.runStage(context.Background(), nil, RunStageInput{
				RunID: runID.String(), Workflow: "feature_change", Stage: "plan",
				WorkingDir: t.TempDir(), GitHubRepo: "x/y", PushAndOpenPR: boolPtr(false),
			})
			if err != nil {
				t.Fatalf("runStage: %v", err)
			}
			if wantQueued := tc.status == http.StatusConflict; (out.Outcome == "awaiting_concurrency_slot") != wantQueued {
				t.Fatalf("outcome = %q, want queued=%v", out.Outcome, wantQueued)
			}
			joined := strings.Join(out.Warnings, "\n")
			if got := strings.Contains(joined, capacityWarningWant); got != tc.want {
				t.Errorf("warnings carry the capacity_warning = %v, want %v: %q", got, tc.want, out.Warnings)
			}
			if !tc.want && strings.Contains(joined, "capacity_warning") {
				t.Errorf("warning-free answer added a capacity_warning line: %q", out.Warnings)
			}
		})
	}
}

func TestRunStage_StartFailureAfterAdmission(t *testing.T) {
	fb, srv := newFakeBackend(t)
	tr := new(hostToolTrace)
	r := newResolver(tr.wrap(t, srv.Config.Handler), nil)
	run, stage := uuid.New(), uuid.New()
	seedStage(fb, run, stage, "pending")
	withFakeRunner(t, "exit 0")
	missing := filepath.Join(t.TempDir(), "no-executable")
	runStageCommand = func(string, ...string) *exec.Cmd { return exec.Command(missing) }
	_, _, err := r.runStage(t.Context(), nil, RunStageInput{RunID: run.String(), Workflow: "feature_change", Stage: "plan", GitHubRepo: "x/y"})
	if err == nil {
		t.Fatal("expected Start error")
	}
	checkDispatchText(t, err.Error(), "spawn fishhawk-runner", run.String(), stage.String(), "fishhawk_get_run_status")
	tr.check(t, 2, "/v0/runs/"+run.String()+"/stages/"+stage.String()+"/host-dispatch")
	fb.mu.Lock()
	defer fb.mu.Unlock()
	if got := fb.stagesByRun[run][0].State; got != "dispatched" {
		t.Errorf("stored stage %s", got)
	}
}

// A permissive command seam lets a missing guard reach a real marker and a
// recorded launch. Keep the command handle to inspect the actual child Env.
func TestRunStage_SpecProvision(t *testing.T) {
	const (
		off      = "spec_provisioner_capability_missing"
		denied   = "acceptance_provisioner_not_enabled"
		mismatch = "acceptance_provisioner_checkout_mismatch"
	)
	dir := specProvisionCheckout(t, specDispatchRepo)
	wrong := specProvisionCheckout(t, "Other/ORIGIN_CANARY")
	link := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, code string }{
		{"denied", denied}, {"supply_off", off}, {"wrong_origin", mismatch}, {"unusable", mismatch},
		{"unbound_matching_cwd", mismatch}, {"unbound_denied", denied}, {"unbound_off", off},
		{"unbound_head", "acceptance_expected_head_unresolved"},
		{"missing_host", "acceptance_target_unverifiable"}, {"unresolved_head", "acceptance_expected_head_unresolved"},
		{"fresh_denied", denied}, {"fresh_enabled", ""}, {"success", ""}, {"inherited", ""},
		{"short_circuit_no_working_dir", ""}, {"short_circuit_no_binary", ""}, {"short_circuit_bound_http", ""},
		{"http_omitted", mismatch}, {"child", mismatch}, {"redacted_child", mismatch},
		{"http_relative", ""}, {"conflict", ""}, {"outside", ""}, {"hard_4xx", ""},
		{"connection_off", off}, {"connection_denied", denied}, {"connection_wrong_origin", mismatch}, {"connection_success", ""},
		{"noop_off", off}, {"noop_denied", denied}, {"noop_wrong_origin", mismatch}, {"noop_success", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(specProvisionersEnv, "1")
			t.Setenv(acceptancePreviewCmdEnv, "true # HOOK_CANARY")
			fb, srv, in, hits := seedSpecDispatch(t, "enabled")
			tr := new(hostToolTrace)
			r := newResolver(tr.wrap(t, srv.Config.Handler), nil)
			runID, stageID := uuid.MustParse(in.RunID), uuid.MustParse(in.StageID)
			run := fb.getRunByID[runID]
			st := &fb.stagesByRun[runID][1]
			in.WorkingDir = link
			in.GitHubRepo = specDispatchRepo
			if strings.HasSuffix(tc.name, "denied") {
				st.AcceptanceProvisionEntitlement = "not_enabled"
			}
			if strings.HasSuffix(tc.name, "off") {
				t.Setenv(specProvisionersEnv, "0")
			}
			if strings.HasSuffix(tc.name, "wrong_origin") {
				in.WorkingDir, in.GitHubRepo = wrong, "Other/ORIGIN_CANARY"
			}
			if strings.HasPrefix(tc.name, "unbound") || tc.name == "short_circuit_no_working_dir" {
				in.WorkingDir = ""
				t.Chdir(dir)
			}
			if strings.HasPrefix(tc.name, "noop_") {
				fb.admissionNeedsTarget = false
			}
			connection := strings.HasPrefix(tc.name, "connection_")
			attempts := 0
			if connection {
				failSpecAdmission(r, func() { attempts++ })
			}
			settle := strings.HasPrefix(tc.name, "short_circuit")
			if settle {
				fb.admissionShortCircuit = true
				t.Setenv(specProvisionersEnv, "0")
				st.AcceptanceProvisionEntitlement = "not_enabled"
			}
			wantErr := ""
			noPost := false
			switch tc.name {
			case "success":
				in.GitHubRepo = ""
			case "fresh_denied", "fresh_enabled":
				verdict := st.AcceptanceProvisionEntitlement
				st.AcceptanceProvisionEntitlement = ""
				// The first three reads (including sibling and self-host)
				// contain no verdict. Only the fresh selection sees it.
				fb.stagesFlip = func(_ uuid.UUID, n int) {
					if n == 3 {
						st.AcceptanceProvisionEntitlement = verdict
					}
				}
			case "inherited":
				run.WorkingDir, in.WorkingDir = link, ""
			case "unusable":
				in.WorkingDir = t.TempDir()
			case "missing_host":
				fb.admissionTargetHosts = nil
			case "unresolved_head", "unbound_head":
				fb.admissionExpectedHeadSHA = ""
			case "short_circuit_bound_http":
				r.httpTransport, r.allowedRoots, run.WorkingDir, in.WorkingDir = true, []string{dir}, dir, ""
			case "http_omitted", "child", "redacted_child":
				noPost, fb.admissionShortCircuit, in.WorkingDir = true, true, ""
				r.httpTransport = tc.name == "http_omitted"
				if tc.name == "child" {
					parent := uuid.NewString()
					run.DecomposedFrom = &parent
				}
				run.DecomposedFromRedacted = tc.name == "redacted_child"
			case "http_relative", "outside":
				noPost, r.httpTransport, r.allowedRoots, wantErr = true, true, []string{wrong}, "path_outside_allowed_roots"
				if tc.name == "http_relative" {
					in.WorkingDir = "relative"
				}
			case "conflict":
				noPost, run.WorkingDir, wantErr = true, dir, "conflict"
			case "hard_4xx":
				fb.admissionStatus, wantErr = 403, "acceptance-admission rejected"
			}
			fb.getRunByID[runID] = run
			oldCmd, oldGit, oldDetect := runStageCommand, checkoutGit, runStageGitRemoteOriginURL
			oldLook, oldExe := runStageLookPath, runStageExecutable
			t.Cleanup(func() {
				runStageCommand, checkoutGit, runStageGitRemoteOriginURL = oldCmd, oldGit, oldDetect
				runStageLookPath, runStageExecutable = oldLook, oldExe
			})
			var cmd *exec.Cmd
			var argv []string
			launches, hooks, probes, detects, cwd, lookups := 0, 0, 0, 0, 0, 0
			r.getwd = func() (string, error) { cwd++; return dir, nil }
			r.getenv = func(key string) string {
				if key == acceptancePreviewCmdEnv || strings.HasPrefix(key, acceptanceProvisionerVarPrefix) {
					hooks++
					return "true # HOOK_CANARY"
				}
				return ""
			}
			runStageExecutable = func() (string, error) { lookups++; return "", os.ErrNotExist }
			runStageLookPath = func(string) (string, error) {
				lookups++
				if settle {
					return "", os.ErrNotExist
				}
				return "/fake/runner", nil
			}
			runStageGitRemoteOriginURL = func(string) (string, error) { detects++; return "https://github.com/Other/Auto", nil }
			checkoutGit = func(ctx context.Context, path string, args ...string) (string, error) {
				probes++
				// A later os.Environ would supply the opposite value.
				t.Setenv(specProvisionersEnv, "0")
				return oldGit(ctx, path, args...)
			}
			runStageCommand = func(_ string, args ...string) *exec.Cmd {
				launches++
				argv = args
				cmd = exec.Command("sh", "-c", "exit 0")
				return cmd
			}
			waiters := captureSlotWaiterStarts(t)
			seedMarkerBase(fb, stageID, "parent/base")
			_, out, err := r.runStage(t.Context(), nil, in)
			if (err == nil) != (wantErr == "") || err != nil && !strings.Contains(err.Error(), wantErr) {
				t.Fatalf("error %v, want %q", err, wantErr)
			}
			if hooks+detects+cwd != 0 || atomic.LoadInt64(hits) != 0 || len(*waiters) != 0 {
				t.Errorf("hooks=%d autodetect=%d cwd=%d health=%d waiters=%d", hooks, detects, cwd, atomic.LoadInt64(hits), len(*waiters))
			}
			if (settle || noPost || strings.HasPrefix(tc.name, "unbound")) && probes != 0 {
				t.Errorf("unexpected git calls: %d", probes)
			}
			var posts []string
			if !noPost && !connection {
				posts = append(posts, "/v0/stages/"+in.StageID+"/acceptance-admission")
			}
			if connection && attempts != 1 {
				t.Fatalf("admission attempts=%d", attempts)
			}
			if tc.code == "" && wantErr == "" && !settle {
				posts = append(posts, "/v0/runs/"+in.RunID+"/stages/"+in.StageID+"/host-dispatch")
				if launches != 1 || st.State != "dispatched" || probes != 2 || out.ResolvedWorkingDir != dir ||
					!argvHasPair(argv, "--stage-id", in.StageID) || !argvHasPair(argv, "--working-dir", dir) ||
					!argvHasPair(argv, "--base-branch", "parent/base") || !argvHasPair(argv, "--github-repo", specDispatchRepo) {
					t.Fatalf("launches=%d state=%s git=%d argv=%v", launches, st.State, probes, argv)
				}
				env := strings.Join(cmd.Env, "\n")
				for _, want := range []string{specProvisionersEnv + "=1", acceptancePreviewCmdEnv + "=true # HOOK_CANARY", "FISHHAWK_API_TOKEN=tok-test"} {
					if !strings.Contains(env, want) {
						t.Errorf("child env lost %s", strings.SplitN(want, "=", 2)[0])
					}
				}
			} else {
				if launches != 0 || fb.hostDispatchCalledByID[stageID] != 0 || out.ResolvedWorkingDir != "" {
					t.Errorf("launches=%d markers=%d state=%s, want no launch effects", launches, fb.hostDispatchCalledByID[stageID], st.State)
				}
				if settle {
					if lookups != 0 || out.Outcome != "short_circuited" || out.StageState != "succeeded" || st.State != "succeeded" || out.NeedsTarget != nil {
						t.Errorf("settlement=%+v lookups=%d", out, lookups)
					}
				} else if st.State != "awaiting_host_dispatch" {
					t.Errorf("changed state %s", st.State)
				}
			}
			tr.check(t, -1, posts...)
			warnings := strings.Join(out.Warnings, " ")
			if settle && (strings.Contains(warnings, "working_dir") || strings.Contains(warnings, "target.provision")) {
				t.Errorf("launch advice on settled stage: %s", warnings)
			}
			if connection && (!strings.Contains(warnings, "pre-check failed") || strings.Contains(warnings, "proceeding to spawn")) {
				t.Errorf("transport warning %q", warnings)
			}
			if tc.code != "" {
				n := out.NeedsTarget
				if out.Outcome != "needs_target" || n == nil || n.Code != tc.code || !strings.HasPrefix(n.Detail, tc.code+":") ||
					!strings.Contains(warnings, n.Detail+" "+n.Remediation) || n.PreviewAction == nil || n.PreviewAction.Params["provisioner_source"] != "spec_argv" {
					t.Fatalf("want %s, got outcome=%q refusal=%+v warnings=%q", tc.code, out.Outcome, n, warnings)
				}
				assertSpecProvisionSetup(t, n.Remediation, specDispatchRepo)
				if in.WorkingDir == "" && n.PreviewAction.Params["working_dir"] != "" {
					t.Error("advertised implicit cwd")
				}
				raw, _ := json.Marshal(out)
				if strings.Contains(string(raw), "ORIGIN_CANARY") || strings.Contains(string(raw), "HOOK_CANARY") ||
					(strings.HasSuffix(tc.name, "wrong_origin") && !strings.Contains(n.Detail, specDispatchRepo)) {
					t.Errorf("unsafe or incomplete diagnosis: %s", raw)
				}
			}
		})
	}
}

// #6648 also covers a verdict seen only by the self-host advisory. It
// does not select the stage or supply a verdict to dispatch.
func TestRunStage_SpecProvisionAdvisoryOnly(t *testing.T) {
	fb, srv, in, _ := seedSpecDispatch(t, "")
	id := uuid.MustParse(in.RunID)
	in.WorkingDir, in.GitHubRepo = t.TempDir(), specDispatchRepo
	st := &fb.stagesByRun[id][1]
	fb.stagesFlip = func(_ uuid.UUID, n int) {
		switch n {
		case 2:
			st.AcceptanceProvisionEntitlement = "not_enabled"
		case 3:
			st.AcceptanceProvisionEntitlement = ""
		}
	}
	r := newResolver(srv, nil)
	hooks := 0
	r.getenv = func(key string) string {
		if key == acceptancePreviewCmdEnv {
			hooks++
			return "true"
		}
		return ""
	}
	argv := captureArgv(t)
	_, out, err := r.runStage(t.Context(), nil, in)
	if err != nil || out.NeedsTarget != nil || hooks == 0 || len(*argv) == 0 || fb.stagesCalledByID[id] < 4 {
		t.Fatalf("advisory-only verdict: err=%v refusal=%+v hooks=%d argv=%v reads=%d", err, out.NeedsTarget, hooks, *argv, fb.stagesCalledByID[id])
	}
}

func TestRunStage_SpecProvisionAdmissionReread(t *testing.T) {
	const park = "awaiting_host_dispatch"
	for _, tc := range []struct {
		name, state string
		status      int
		want        string
	}{
		{"pending", "pending", 500, "off"},
		{"awaiting_host_dispatch", park, 500, "off"},
		{"dispatched", "dispatched", 500, "off"},
		{"running", "running", 500, "halt"},
		{"failed", "failed", 500, "halt"},
		{"succeeded", "succeeded", 500, "halt"},
		{"other_park", "awaiting_approval", 500, "halt"},
		{"missing_row", park, 500, "off"},
		{"failed_read", park, 500, "off"},
		{"bare_404", park, 404, "off"},
		{"decoded_404", park, 404, "reject"},
		{"401", park, 401, "reject"}, {"403", park, 403, "reject"},
		{"409", park, 409, "reject"}, {"422", park, 422, "reject"},
		{"legacy_park", park, 500, "halt"},
		{"lost_verdict_park", park, 500, "halt"},
		{"lost_verdict_pending", "pending", 500, "denied"},
		{"lost_verdict_dispatched", "dispatched", 500, "denied"},
		{"connection_running", "running", 0, "halt"},
		{"connection_terminal", "succeeded", 0, "halt"},
		{"reread_denied", park, 0, "denied"},
		{"late_denial", "pending", 500, "denied"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(specProvisionersEnv, "0")
			dir := specProvisionCheckout(t, specDispatchRepo)
			fb, srv, in, _ := seedSpecDispatch(t, "enabled")
			runID, stageID := uuid.MustParse(in.RunID), uuid.MustParse(in.StageID)
			in.WorkingDir, in.GitHubRepo = dir, specDispatchRepo
			st := &fb.stagesByRun[runID][1]
			if tc.name == "legacy_park" || tc.name == "reread_denied" {
				st.AcceptanceProvisionEntitlement = ""
			}
			if tc.name == "lost_verdict_pending" || tc.name == "lost_verdict_dispatched" {
				st.AcceptanceProvisionEntitlement = "not_enabled"
			}
			if tc.want == "denied" {
				t.Setenv(specProvisionersEnv, "1")
			}
			fb.admissionStatus = tc.status
			if tc.name == "bare_404" {
				fb.admissionErrBody = "404 page not found\n"
			}
			if tc.name == "decoded_404" {
				fb.admissionErrBody = `{"error":{"code":"stage_not_found","message":"no stage"}}`
			}
			posts := 0
			after := func() {
				fb.mu.Lock()
				defer fb.mu.Unlock()
				posts++
				st.State = tc.state
				switch tc.name {
				case "missing_row":
					fb.stagesByRun[runID] = fb.stagesByRun[runID][:1]
				case "failed_read":
					fb.stagesStatus = http.StatusInternalServerError
				case "lost_verdict_park", "lost_verdict_pending", "lost_verdict_dispatched":
					st.AcceptanceProvisionEntitlement = ""
				case "late_denial", "reread_denied":
					st.AcceptanceProvisionEntitlement = "not_enabled"
				}
			}
			r := newResolver(srv, nil)
			if tc.status == 0 {
				failSpecAdmission(r, after)
			} else {
				r.api.http.Transport = crTransport(func(req *http.Request) (*http.Response, error) {
					resp, err := http.DefaultTransport.RoundTrip(req)
					if strings.HasSuffix(req.URL.Path, "/acceptance-admission") {
						after()
					}
					return resp, err
				})
			}
			hooks := 0
			r.getenv = func(k string) string {
				if k == acceptancePreviewCmdEnv {
					hooks++
					return "true"
				}
				return ""
			}
			argv := captureArgv(t)
			_, out, err := r.runStage(t.Context(), nil, in)
			if posts != 1 || hooks != 0 || len(*argv) != 0 || fb.hostDispatchCalledByID[stageID] != 0 {
				t.Fatalf("posts=%d hooks=%d argv=%v markers=%d", posts, hooks, *argv, fb.hostDispatchCalledByID[stageID])
			}
			switch tc.want {
			case "halt":
				if err == nil || !strings.Contains(err.Error(), "acceptance-admission failed") || !strings.Contains(err.Error(), strconv.Quote(tc.state)) {
					t.Fatalf("want admission halt on %s, got %v, %+v", tc.state, err, out.NeedsTarget)
				}
			case "reject":
				if err == nil || !strings.Contains(err.Error(), "acceptance-admission rejected") || fb.stagesCalledByID[runID] != 3 {
					t.Fatalf("want hard rejection without reread, got %v, reads=%d", err, fb.stagesCalledByID[runID])
				}
			default:
				// Three guard reads, the error reread and the refusal refresh.
				// An initially absent verdict adds exactly one more read.
				wantReads := 5
				if tc.name == "reread_denied" {
					wantReads++
				}
				if fb.stagesCalledByID[runID] != wantReads {
					t.Fatalf("stage reads=%d want %d including the error reread", fb.stagesCalledByID[runID], wantReads)
				}
				code := specProvisionCapabilityMissing
				if tc.want == "denied" {
					code = specProvisionNotEnabled
				}
				warn := strings.Join(out.Warnings, " ")
				if err != nil || out.NeedsTarget == nil || out.NeedsTarget.Code != code || !strings.Contains(warn, "fail-open") || strings.Contains(warn, "proceeding to spawn") ||
					(tc.name == "bare_404") != strings.Contains(warn, "version skew") {
					t.Fatalf("want %s after reread, got %v %+v %s", code, err, out.NeedsTarget, warn)
				}
			}
		})
	}
}

// Capture the actual waiter and run it synchronously after the request ends.
// The admitting marker is real. Only the stage projection changes for missing
// and malformed rows, leaving the server's dispatched slot available to reap.
func TestRunStage_SpecProvisionQueuedPrepare(t *testing.T) {
	const (
		prefix   = "concurrency slot waiter: spawn failed after admission: "
		settings = ` For target.provision, include "Acme/Widgets" in FISHHAWKD_ACCEPTANCE_SPEC_PROVISIONER_REPOS on fishhawkd and set FISHHAWK_RUNNER_SPEC_PROVISIONERS=1 in the runner launcher configuration.`
		off      = "spec_provisioner_capability_missing: Use a compatible runner and enable its launch switch." + settings
		mismatch = "acceptance_provisioner_checkout_mismatch: Set working_dir to an allowed checkout whose origin matches the run repository." + settings
		denied   = "acceptance_provisioner_not_enabled: Enable the run repository on fishhawkd." + settings
		unknown  = "cannot confirm the queued acceptance stage's target.provision declaration"
	)
	for _, tc := range []struct{ name, reason string }{
		{"off", off}, {"origin", mismatch}, {"redirect", mismatch}, {"http_escape", mismatch},
		{"denied", denied}, {"undeclared", unknown}, {"wrong_kind", unknown},
		{"missing", unknown}, {"read_error", unknown}, {"timeout", unknown}, {"advanced", denied}, {"unchanged", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(specProvisionersEnv, "1")
			t.Setenv("FISHHAWK_QUEUE_SENTINEL", "before")
			dir := specProvisionCheckout(t, specDispatchRepo)
			fb, srv, in, hits := seedSpecDispatch(t, "enabled")
			id, sid := uuid.MustParse(in.RunID), uuid.MustParse(in.StageID)
			in.WorkingDir, in.GitHubRepo = dir, "Override/Unused"
			// Model the server's expected_state CAS including a stale report
			// that loses to advancement. Track the occupied slot independently.
			var held atomic.Bool
			var reports []reapFailureRequest
			wrapped := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				switch {
				case strings.HasSuffix(req.URL.Path, "/host-dispatch"):
					held.Store(true)
				case strings.HasSuffix(req.URL.Path, "/reap-failure"):
					var report reapFailureRequest
					if err := json.NewDecoder(req.Body).Decode(&report); err != nil {
						t.Error(err)
					}
					fb.mu.Lock()
					defer fb.mu.Unlock()
					reports = append(reports, report)
					st := &fb.stagesByRun[id][1]
					if tc.name == "advanced" {
						st.State = "running"
					}
					match := report.ExpectedState != nil && *report.ExpectedState == st.State
					if match {
						held.Store(false)
						st.State = "failed"
					}
					_ = json.NewEncoder(w).Encode(ReapFailureResult{Transitioned: match, StageState: st.State})
					return
				}
				srv.Config.Handler.ServeHTTP(w, req)
			}))
			t.Cleanup(wrapped.Close)
			sc, r := newQueuedMarkerResolver(t, wrapped)
			if tc.name == "http_escape" {
				dir = queuedSpecCheckout(t, r, dir)
				in.WorkingDir = dir
			}
			rec, blocking := queuedRunStageSeams(t)
			waiters := captureSlotWaiterStarts(t)
			ctx, cancel := context.WithCancel(t.Context())
			_, out, err := r.runStage(ctx, nil, in)
			cancel()
			if err != nil || out.Outcome != "awaiting_concurrency_slot" || len(*waiters) != 1 || len(rec.snapshot()) != 0 || held.Load() || sc.queuedAnswers() != 1 {
				t.Fatalf("queue=%+v, %v waiters=%d", out, err, len(*waiters))
			}
			t.Setenv("FISHHAWK_QUEUE_SENTINEL", "after")
			r.api.token = "rotated"
			seedMarkerBase(fb, sid, "parent/admitting")
			switch tc.name {
			case "off":
				t.Setenv(specProvisionersEnv, "0")
			case "origin":
				realGit(t, dir, "remote", "set-url", "origin", "https://secret@forge.invalid/Other/CHECKOUT_CANARY.git")
			case "redirect", "http_escape":
				if tc.name == "http_escape" {
					forbidCheckoutGit(t)
				}
				other := specProvisionCheckout(t, specDispatchRepo)
				if err := os.Rename(dir, dir+"-saved"); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(other, dir); err != nil {
					t.Fatal(err)
				}
			}
			reads := 0
			r.api.http.Transport = crTransport(func(req *http.Request) (*http.Response, error) {
				if !strings.HasSuffix(req.URL.Path, "/stages") {
					return http.DefaultTransport.RoundTrip(req)
				}
				reads++
				if deadline, ok := req.Context().Deadline(); !ok || time.Until(deadline) > 5*time.Second || req.Context().Err() != nil {
					t.Error("queued reread has no independent five-second bound")
				}
				fb.mu.Lock()
				st := fb.stagesByRun[id][1]
				fb.mu.Unlock()
				if st.State != "dispatched" {
					t.Errorf("reread preceded admission: %s", st.State)
				}
				switch tc.name {
				case "unchanged":
					// Preparation has already checked the rebuilt environment.
					// A second os.Environ at spawn would see different inputs.
					t.Setenv("FISHHAWK_QUEUE_SENTINEL", "later")
					t.Setenv(specProvisionersEnv, "0")
				case "read_error":
					return nil, errors.New("READ_CANARY")
				case "timeout":
					return nil, context.DeadlineExceeded
				case "denied", "advanced":
					st.AcceptanceProvisionEntitlement = "not_enabled"
				case "undeclared":
					st.AcceptanceProvisionEntitlement = ""
				case "wrong_kind":
					st.Type = "implement"
				case "missing":
					st.ID = uuid.NewString()
				}
				body, _ := json.Marshal(listStagesResult{Items: []Stage{st}})
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(string(body))), Header: make(http.Header)}, nil
			})
			sc.admit()
			spec := (*waiters)[0]
			spec.jitter = func(time.Duration) time.Duration { return 0 }
			var logs strings.Builder
			spec.logf = func(format string, args ...any) { fmt.Fprintf(&logs, format, args...) }
			wait, stop := context.WithTimeout(t.Context(), timescale.D(10*time.Second))
			defer stop()
			runSlotWaiter(wait, spec)
			calls := rec.snapshot()
			fb.mu.Lock()
			defer fb.mu.Unlock()
			state := fb.stagesByRun[id][1].State
			if blocking.Load() != 0 || fb.admissionCalledByID[sid] != 1 || fb.hostDispatchCalledByID[sid] != 1 || atomic.LoadInt64(hits) != 0 {
				t.Fatalf("blocking=%d admission=%d marker=%d health=%d", blocking.Load(), fb.admissionCalledByID[sid], fb.hostDispatchCalledByID[sid], atomic.LoadInt64(hits))
			}
			if tc.reason == "" {
				if len(calls) != 1 || len(reports) != 0 || !held.Load() || state != "dispatched" || !argvHasPair(calls[0].argv, "--base-branch", "parent/admitting") ||
					!argvHasPair(calls[0].argv, "--working-dir", dir) || !strings.Contains(strings.Join(calls[0].env, "\n"), "FISHHAWK_QUEUE_SENTINEL=after") ||
					!strings.Contains(strings.Join(calls[0].env, "\n"), "FISHHAWK_API_TOKEN=rotated") ||
					!strings.Contains(strings.Join(calls[0].env, "\n"), specProvisionersEnv+"=1") {
					t.Fatalf("spawns=%d reports=%d held=%t state=%s, want fresh inputs and admitting base", len(calls), len(reports), held.Load(), state)
				}
			} else {
				wantState := "failed"
				if tc.name == "advanced" {
					wantState = "running"
				}
				if len(calls) != 0 || len(reports) != 1 || state != wantState || held.Load() != (tc.name == "advanced") {
					t.Fatalf("spawns=%d reports=%d held=%t state=%s, want conditional release or safe no-op", len(calls), len(reports), held.Load(), state)
				}
				got := reports[0]
				if got.Category != "C" || got.ExpectedState == nil || *got.ExpectedState != "dispatched" || got.Reason != prefix+tc.reason || got.Detail != "" || strings.Contains(logs.String(), "CANARY") || strings.Contains(logs.String(), dir) {
					t.Errorf("unsafe or wrong report %+v logs=%q", got, logs.String())
				}
			}
			wantReads := 1
			if tc.name == "off" {
				wantReads = 0
			}
			if reads != wantReads {
				t.Errorf("reads=%d want %d", reads, wantReads)
			}
		})
	}
}

func TestRunStage_SpecProvisionAdvisory(t *testing.T) {
	checkSpecAdvisory(t, true)
}

type lookupDeadline struct{}

func (lookupDeadline) Error() string        { return "deadline alias" }
func (lookupDeadline) Is(target error) bool { return target == context.DeadlineExceeded }

type lookupTimeout struct{}

func (lookupTimeout) Error() string { return "transport stalled" }
func (lookupTimeout) Timeout() bool { return true }

const lookupRemedy = "Nothing was started by this lookup. Check the run's state with fishhawk_get_run_status, then repeat the call once if still needed"

func TestRunStage_ResolveStageTimeout(t *testing.T) {
	for _, tc := range []struct {
		name    string
		cause   error
		timeout bool
	}{
		{"wrapped deadline", fmt.Errorf("read: %w", context.DeadlineExceeded), true},
		{"deadline via Is", lookupDeadline{}, true},
		{"transport", lookupTimeout{}, true},
		{"cancelled", context.Canceled, false},
		{"ordinary", errors.New("transport failure"), false},
		{"http 500", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fb, srv := newFakeBackend(t)
			r := newResolver(srv, nil)
			argv := captureArgv(t)
			id := uuid.New()
			seedChildRun(fb, id, "pending")
			path := "/v0/runs/" + id.String()
			var lists, markers, reads atomic.Int32
			start := time.Now()
			r.api.http.Transport = crTransport(func(req *http.Request) (*http.Response, error) {
				switch {
				case req.URL.Path == path+"/stages":
					lists.Add(1)
					deadline, ok := req.Context().Deadline()
					if !ok || deadline.Before(start.Add(5*time.Second)) || deadline.After(time.Now().Add(5*time.Second)) {
						t.Errorf("stage list deadline %v, want five seconds from lookup", deadline)
					}
					if tc.cause != nil {
						return nil, tc.cause
					}
					return &http.Response{StatusCode: 500, Body: io.NopCloser(strings.NewReader(`{"error":{"code":"oops"}}`))}, nil
				case strings.HasSuffix(req.URL.Path, "/host-dispatch"):
					markers.Add(1)
				case req.URL.Path == path:
					reads.Add(1)
				}
				return srv.Client().Transport.RoundTrip(req)
			})
			_, _, err := r.runStage(t.Context(), nil, RunStageInput{RunID: id.String(), Workflow: "wf", Stage: "implement", GitHubRepo: "x/y"})
			if err == nil || !strings.Contains(err.Error(), id.String()) {
				t.Fatalf("missing lookup error for %s: %v", id, err)
			}
			if tc.cause != nil {
				if !errors.Is(err, tc.cause) {
					t.Errorf("lost cause: %v", err)
				}
			} else {
				var ae *apiError
				if !errors.As(err, &ae) || ae.StatusCode != 500 {
					t.Errorf("lost HTTP error: %v", err)
				}
			}
			if tc.timeout {
				if !strings.Contains(err.Error(), "stage lookup timed out") || !strings.HasSuffix(err.Error(), lookupRemedy) {
					t.Errorf("missing lookup recovery: %v", err)
				}
			} else if !strings.HasPrefix(err.Error(), "resolve stage_id: list stages for run ") || strings.Contains(err.Error(), "fishhawk_get_run_status") || strings.Contains(err.Error(), "Nothing was started") {
				t.Errorf("non-timeout changed: %v", err)
			}
			if reads.Load() == 0 || lists.Load() != 1 || markers.Load() != 0 || len(*argv) != 0 {
				t.Errorf("run reads=%d lists=%d markers=%d argv=%v", reads.Load(), lists.Load(), markers.Load(), *argv)
			}
		})
	}
}
