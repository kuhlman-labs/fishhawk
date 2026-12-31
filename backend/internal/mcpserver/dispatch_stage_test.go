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
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/kuhlman-labs/fishhawk/backend/internal/plan"
	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
)

// The dispatch tests reuse the shared withFakeRunner / captureArgv /
// runStageCommand seam from run_stage_test.go UNCHANGED (same package) — the
// detached spawn redirects the child's stdout/stderr to a log file rather than
// reading a pipe, but the command-construction seam is identical.

// --- non-blocking contract (the core done-means) ---

// TestDispatchStage_NonBlockingReturnsHandle asserts the headline #1232
// property: dispatch returns the durable (run_id, stage_id) handle PROMPTLY —
// before a slow fake runner exits — with a non-terminal StageWaitStatus
// carrying poll_interval_seconds=30. A blocking implementation would hang on
// the child's sleep.
func TestDispatchStage_NonBlockingReturnsHandle(t *testing.T) {
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)
	// The fake runner would block for 3s; the handler must return well before
	// that because the spawn is detached (only cmd.Start, not cmd.Wait).
	withFakeRunner(t, "sleep 3")

	runID := uuid.New()
	stageID := uuid.New()
	seedStageOfType(fb, runID, stageID, "implement", "pending")

	start := time.Now()
	_, out, err := r.dispatchStage(context.Background(), nil, DispatchStageInput{
		RunID:      runID.String(),
		Workflow:   "feature_change",
		Stage:      "implement",
		GitHubRepo: "x/y",
	})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("dispatchStage: %v", err)
	}
	if elapsed > 2*time.Second {
		t.Errorf("dispatch took %v; it must return without blocking on the runner (sleep 3)", elapsed)
	}
	if out.RunID != runID.String() {
		t.Errorf("RunID = %q, want %q", out.RunID, runID.String())
	}
	if out.StageID != stageID.String() {
		t.Errorf("StageID = %q, want resolved %q", out.StageID, stageID.String())
	}
	if out.StageWaitStatus == nil {
		t.Fatal("StageWaitStatus is nil; expected the freshly-dispatched (non-terminal) status")
	}
	// A freshly-dispatched stage sits at 'pending' pre-run (the sibling-in-flight
	// guard, #1872, rejects dispatching a target already 'running'); the wait
	// status must still be non-terminal and carry the poll cadence.
	if out.StageWaitStatus.Status != "pending" {
		t.Errorf("StageWaitStatus.Status = %q, want pending", out.StageWaitStatus.Status)
	}
	if out.StageWaitStatus.PollIntervalSeconds != suggestedStageWaitPollIntervalSeconds {
		t.Errorf("PollIntervalSeconds = %d, want %d (non-terminal stage advertises the poll cadence)",
			out.StageWaitStatus.PollIntervalSeconds, suggestedStageWaitPollIntervalSeconds)
	}
	if out.LogPath == "" {
		t.Error("LogPath should be set to the detached runner's redirected log")
	}
}

// TestDispatchStage_ReturnsAwaitPointer is the #2491 done-means: a successful
// dispatch returns next_step pointing at fishhawk_await_stage with the RESOLVED
// run_id + stage_id (not the raw input) pre-filled, so the durable handle comes
// with the terminal wait to call on it.
func TestDispatchStage_ReturnsAwaitPointer(t *testing.T) {
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)
	withFakeRunner(t, "exit 0")

	runID := uuid.New()
	stageID := uuid.New()
	// Auto-resolve the stage id from (run_id, type): the pointer must carry the
	// RESOLVED id, not a raw input the caller never passed.
	seedStageOfType(fb, runID, stageID, "implement", "pending")

	_, out, err := r.dispatchStage(context.Background(), nil, DispatchStageInput{
		RunID:      runID.String(),
		Workflow:   "feature_change",
		Stage:      "implement",
		GitHubRepo: "x/y",
	})
	if err != nil {
		t.Fatalf("dispatchStage: %v", err)
	}
	if out.NextStep == nil {
		t.Fatal("NextStep = nil; a successful dispatch must return the fishhawk_await_stage pointer")
	}
	if out.NextStep.Action != "fishhawk_await_stage" {
		t.Errorf("NextStep.Action = %q, want fishhawk_await_stage", out.NextStep.Action)
	}
	if got := out.NextStep.Params["run_id"]; got != runID.String() {
		t.Errorf("NextStep.Params[run_id] = %q, want %s", got, runID)
	}
	if got := out.NextStep.Params["stage_id"]; got != stageID.String() {
		t.Errorf("NextStep.Params[stage_id] = %q, want the RESOLVED %s", got, stageID)
	}
	if got := out.NextStep.Params["stage"]; got != "implement" {
		t.Errorf("NextStep.Params[stage] = %q, want implement", got)
	}
}

// TestDispatchStage_AwaitPointerNamesAmendmentRelease is the #2588 behavioural
// pin for proposal 3: the pointer dispatch returns must advertise what the wait
// can now OBSERVE — a mid-stage scope amendment — so this verb no longer
// recommends a follow-up call blind to the one event it exists to enable. A
// doc-only revert to "block until the dispatched stage settles" fails here
// instead of drifting silently.
func TestDispatchStage_AwaitPointerNamesAmendmentRelease(t *testing.T) {
	next := awaitStageNextStep(uuid.New().String(), uuid.New().String(), "implement")
	if next == nil {
		t.Fatal("awaitStageNextStep returned nil")
	}
	lower := strings.ToLower(next.Reason)
	for _, want := range []string{
		"scope amendment",       // the event the wait now observes
		"amendment_pending",     // the status it surfaces as
		"list_scope_amendments", // and that no companion poll is needed
	} {
		if !strings.Contains(lower, want) {
			t.Errorf("await next_step reason must carry %q; got %q", want, next.Reason)
		}
	}
}

// --- argv parity with the synchronous run_stage path ---

// captureAllArgv records the argv of EVERY runStageCommand invocation (dispatch
// then run_stage) so the two paths' composed argv can be compared. Reuses the
// shared runStageCommand/runStageLookPath seam.
func captureAllArgv(t *testing.T) *[][]string {
	t.Helper()
	calls := new([][]string)
	origCmd := runStageCommand
	origLook := runStageLookPath
	runStageCommand = func(_ string, args ...string) *exec.Cmd {
		cp := append([]string(nil), args...)
		*calls = append(*calls, cp)
		return exec.Command("sh", "-c", "exit 0")
	}
	runStageLookPath = func(_ string) (string, error) { return "/fake/fishhawk-runner", nil }
	t.Cleanup(func() {
		runStageCommand = origCmd
		runStageLookPath = origLook
	})
	return calls
}

// Capture the detached argv without starting a reaper that could observe
// the next park. Both calls must use the same backend URL as well as IDs.
func captureParityArgv(t *testing.T) *[][]string {
	t.Helper()
	calls := captureAllArgv(t)
	saved := dispatchSpawnDetached
	dispatchSpawnDetached = func(_ string, argv, _ []string, _, _ string, _ detachedFailureReporter, _ detachedStageStateProbe) (string, error) {
		*calls = append(*calls, append([]string(nil), argv...))
		return "/dev/null", nil
	}
	t.Cleanup(func() { dispatchSpawnDetached = saved })
	return calls
}

// TestDispatchStage_ArgvParity_PlanStage asserts the dispatched argv is
// byte-identical to fishhawk_run_stage's for the SAME plan-stage input (shared
// composeRunnerArgv) AND carries the plan-only --plan-out flag (approval
// condition 1: every argv-affecting field, not just the common subset).
func TestDispatchStage_ArgvParity_PlanStage(t *testing.T) {
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)
	calls := captureParityArgv(t)

	runID := uuid.New()
	stageID := uuid.New()
	seedStageOfType(fb, runID, stageID, "plan", "pending")

	if _, _, err := r.dispatchStage(context.Background(), nil, DispatchStageInput{
		RunID: runID.String(), Workflow: "feature_change", Stage: "plan",
		WorkingDir: "/tmp/checkout", GitHubRepo: "x/y", PushAndOpenPR: boolPtr(false),
	}); err != nil {
		t.Fatalf("dispatchStage: %v", err)
	}
	// Use an independent park for the blocking launch with identical IDs.
	seedStageOfType(fb, runID, stageID, "plan", "pending")
	if _, _, err := r.runStage(context.Background(), nil, RunStageInput{
		RunID: runID.String(), Workflow: "feature_change", Stage: "plan",
		WorkingDir: "/tmp/checkout", GitHubRepo: "x/y", PushAndOpenPR: boolPtr(false),
	}); err != nil {
		t.Fatalf("runStage: %v", err)
	}

	if len(*calls) != 2 {
		t.Fatalf("expected 2 spawn invocations (dispatch + run_stage), got %d", len(*calls))
	}
	dispatchArgv, runStageArgv := (*calls)[0], (*calls)[1]
	if strings.Join(dispatchArgv, " ") != strings.Join(runStageArgv, " ") {
		t.Errorf("dispatch argv != run_stage argv\n dispatch: %v\n run_stage: %v", dispatchArgv, runStageArgv)
	}
	// Run/stage-keyed plan handoff (#4067): the dispatched --plan-out is the
	// SAME keyed path the backend renders into this stage's prompt.
	wantPlanOut := "--plan-out /tmp/fishhawk-plan-" + runID.String() + "-" + stageID.String() + ".json"
	if !strings.Contains(strings.Join(dispatchArgv, " "), wantPlanOut) {
		t.Errorf("plan-stage dispatch argv missing keyed %q: %v", wantPlanOut, dispatchArgv)
	}
	if strings.Contains(strings.Join(dispatchArgv, " "), "--check-base-ref") {
		t.Errorf("plan-stage dispatch argv should not carry --check-base-ref: %v", dispatchArgv)
	}
}

// TestDispatchStage_HostDispatchMarkerFails_NoSpawn pins the #1912 fail-closed
// contract (plan test c): when the host-dispatch marker call 4xxes (or errors),
// fishhawk_dispatch_stage returns a tool error and spawns NO runner — an unmarked
// spawn would recreate the ambiguity #1912 removes.
func TestDispatchStage_HostDispatchMarkerFails_NoSpawn(t *testing.T) {
	checkManualMarkerFailure(t, "fishhawk_dispatch_stage")
}

// TestDispatchStage_ArgvParity_ImplementStage asserts byte-identical argv for
// an implement-stage input AND that the implement-only --check-base-ref flag is
// present (approval condition 1).
func TestDispatchStage_ArgvParity_ImplementStage(t *testing.T) {
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)
	calls := captureParityArgv(t)

	runID := uuid.New()
	stageID := uuid.New()
	seedStageOfType(fb, runID, stageID, "implement", "pending")

	in := DispatchStageInput{
		RunID: runID.String(), Workflow: "feature_change", Stage: "implement",
		GitHubRepo: "x/y", BaseBranch: "develop", PushAndOpenPR: boolPtr(true),
	}
	if _, _, err := r.dispatchStage(context.Background(), nil, in); err != nil {
		t.Fatalf("dispatchStage: %v", err)
	}
	// Use an independent park for the blocking launch with identical IDs.
	seedStageOfType(fb, runID, stageID, "implement", "pending")
	if _, _, err := r.runStage(context.Background(), nil, RunStageInput{
		RunID: in.RunID, Workflow: in.Workflow, Stage: in.Stage,
		GitHubRepo: in.GitHubRepo, BaseBranch: in.BaseBranch, PushAndOpenPR: in.PushAndOpenPR,
	}); err != nil {
		t.Fatalf("runStage: %v", err)
	}

	if len(*calls) != 2 {
		t.Fatalf("expected 2 spawn invocations, got %d", len(*calls))
	}
	dispatchArgv, runStageArgv := (*calls)[0], (*calls)[1]
	if strings.Join(dispatchArgv, " ") != strings.Join(runStageArgv, " ") {
		t.Errorf("dispatch argv != run_stage argv\n dispatch: %v\n run_stage: %v", dispatchArgv, runStageArgv)
	}
	joined := strings.Join(dispatchArgv, " ")
	if !strings.Contains(joined, "--check-base-ref develop") {
		t.Errorf("implement-stage dispatch argv missing --check-base-ref develop: %v", dispatchArgv)
	}
	if strings.Contains(joined, "--plan-out") {
		t.Errorf("implement-stage dispatch argv should not carry --plan-out: %v", dispatchArgv)
	}
}

// --- fail-soft: post-dispatch stage fetch failure ---

// postDispatchStagesCall is the ordinal (1-based, per run id) of the
// post-dispatch classify read of GET /v0/runs/{id}/stages: (1) resolveStageID,
// (2) the sibling-in-flight guard (#1872), (3) the runner self-host bootstrap
// advisory's plan resolution (guardRunnerSelfHost -> tryGetPlanForRun, E64.5 /
// #3086), (4) the post-dispatch classify. It is BOTH the value both
// ordinal-injection tests assign to fb.stagesFailOnCall and the expected total
// stages-read count they assert afterwards, so a future extra or shifted stages
// read fails with a NAMED count mismatch instead of silently re-targeting the
// injected 500 onto a different call. Shared by the dispatch and
// acceptance-short-circuit users of the knob (both take the same four reads).
const postDispatchStagesCall = 4

// withStubbedDispatchSpawn replaces the injectable detached-spawn seam
// (dispatchSpawnDetached) with a stub returning a fixed fake log path and a nil
// error WITHOUT forking a child and WITHOUT starting a reaper goroutine,
// restoring the original via t.Cleanup. Modeled on the inline override in
// TestDispatchStage_ThreadsNonNilProbeToSpawn.
//
// #2687: a REAL detached spawn's reaper calls reapZeroExitStrand, whose
// attempt-0 probe issues its OWN GET /v0/runs/{id}/stages concurrently with the
// handler's post-dispatch classify read. Any test doing ORDINAL fault injection
// on that endpoint (fb.stagesFailOnCall) must therefore NOT real-spawn — the
// concurrent reader makes which request consumes the injected 500 nondeterministic
// (the flake #2687 fixed). Stubbing the seam removes the reaper, so the endpoint
// stays single-reader and the ordinal lands deterministically.
func withStubbedDispatchSpawn(t *testing.T) {
	t.Helper()
	savedSpawn := dispatchSpawnDetached
	dispatchSpawnDetached = func(_ string, _, _ []string, _, _ string, _ detachedFailureReporter, _ detachedStageStateProbe) (string, error) {
		return "/dev/null", nil
	}
	// The dispatch path resolves the runner binary (runStageLookPath) BEFORE it
	// reaches the spawn seam, so stub that too — mirroring withFakeRunner minus the
	// real command and reaper.
	savedLook := runStageLookPath
	runStageLookPath = func(_ string) (string, error) { return "/fake/fishhawk-runner", nil }
	t.Cleanup(func() {
		dispatchSpawnDetached = savedSpawn
		runStageLookPath = savedLook
	})
}

// TestDispatchStage_PostFetchFailureWarnsNoError asserts the fail-soft branch:
// when the post-dispatch stage fetch fails (the THIRD /stages call), the
// handler returns the handle with a nil StageWaitStatus + a warning, never a
// tool error — the spawn already happened and the handle is durable.
func TestDispatchStage_PostFetchFailureWarnsNoError(t *testing.T) {
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)
	// Stub the detached-spawn seam rather than real-spawn (withFakeRunner): a real
	// spawn starts a reaper whose attempt-0 zero-exit probe reads GET
	// /v0/runs/{id}/stages concurrently with the handler's post-dispatch classify,
	// racing for the ordinal-injected 500 (#2687). With the stub there is no reaper,
	// so the three /stages reads below are the ONLY reads and the count is
	// deterministic. See withStubbedDispatchSpawn.
	withStubbedDispatchSpawn(t)

	runID := uuid.New()
	stageID := uuid.New()
	seedStageOfType(fb, runID, stageID, "implement", "pending")
	// Three /stages calls fire: (1) resolveStageID, (2) the sibling-in-flight guard
	// (#1872), (3) the post-dispatch classify. Fail the THIRD so the post-dispatch
	// classify errors (the guard's call-2 succeeds — target pending, no in-flight
	// sibling — and allows the spawn).
	fb.mu.Lock()
	fb.stagesFailOnCall = postDispatchStagesCall
	fb.mu.Unlock()

	_, out, err := r.dispatchStage(context.Background(), nil, DispatchStageInput{
		RunID:      runID.String(),
		Workflow:   "feature_change",
		Stage:      "implement",
		GitHubRepo: "x/y",
	})
	if err != nil {
		t.Fatalf("dispatchStage should not error on a post-dispatch fetch failure: %v", err)
	}
	if out.StageWaitStatus != nil {
		t.Errorf("StageWaitStatus should be nil on a post-dispatch fetch failure, got %+v", out.StageWaitStatus)
	}
	if out.StageID != stageID.String() {
		t.Errorf("StageID = %q, want %q (the handle is still returned)", out.StageID, stageID.String())
	}
	found := false
	for _, w := range out.Warnings {
		if strings.Contains(w, "post-dispatch stage fetch failed") {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("expected a post-dispatch-fetch-failure warning, got %v", out.Warnings)
	}
	// Ordinal precondition: exactly postDispatchStagesCall reads fired, so the
	// injected 500 landed on the post-dispatch classify. A shifted or extra read
	// (e.g. a re-introduced concurrent reaper probe, #2687) fails here by name
	// rather than silently moving the injection onto a different call.
	fb.mu.Lock()
	gotCalls := fb.stagesCalledByID[runID]
	fb.mu.Unlock()
	if gotCalls != postDispatchStagesCall {
		t.Errorf("GET /stages read %d times for the run, want %d — a shifted or extra stages read means the injected 500 no longer lands on the post-dispatch classify", gotCalls, postDispatchStagesCall)
	}
}

// --- pre-dispatch runner_kind mismatch guardrail (#1355) ---

// TestDispatchStage_BlocksHostDispatchAgainstActionsLockedRun is the
// cross-boundary integration test for the #1355 host-dispatch guardrail: a
// detached dispatch against a run already LOCKED to runner_kind=github_actions
// must return a non-nil error AND spawn ZERO runners. It seeds the run on the
// fake backend so the guard reads the lock state through the real GET /v0/runs
// round-trip (api client -> MCP Run decode -> guard), and uses captureAllArgv
// to prove no runner invocation happened.
func TestDispatchStage_BlocksHostDispatchAgainstActionsLockedRun(t *testing.T) {
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)
	calls := captureAllArgv(t)

	runID := uuid.New()
	stageID := uuid.New()
	// A stage exists, but the guard fires before stage resolution / spawn.
	seedStageOfType(fb, runID, stageID, "implement", "pending")
	fb.getRunByID[runID] = Run{
		ID:                 runID.String(),
		State:              "running",
		RunnerKind:         "github_actions",
		RunnerKindResolved: true,
	}

	_, _, err := r.dispatchStage(context.Background(), nil, DispatchStageInput{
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
	if len(*calls) != 0 {
		t.Errorf("a blocked dispatch must spawn ZERO runners, got %d invocations", len(*calls))
	}
}

// TestDispatchStage_LocalLockedRunPassesThrough asserts the allow side of the
// guardrail: a run LOCKED to runner_kind=local proceeds to spawn exactly one
// runner (the host dispatch matches the resolved local channel).
func TestDispatchStage_LocalLockedRunPassesThrough(t *testing.T) {
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)
	calls := captureAllArgv(t)

	runID := uuid.New()
	stageID := uuid.New()
	seedStageOfType(fb, runID, stageID, "implement", "pending")
	fb.getRunByID[runID] = Run{
		ID:                 runID.String(),
		State:              "running",
		RunnerKind:         "local",
		RunnerKindResolved: true,
	}

	_, _, err := r.dispatchStage(context.Background(), nil, DispatchStageInput{
		RunID:      runID.String(),
		Workflow:   "feature_change",
		Stage:      "implement",
		GitHubRepo: "x/y",
	})
	if err != nil {
		t.Fatalf("a local-locked run must dispatch, got %v", err)
	}
	if len(*calls) != 1 {
		t.Errorf("a local-locked dispatch must spawn exactly one runner, got %d", len(*calls))
	}
}

// TestDispatchStage_BlocksSiblingInFlight is the cross-boundary integration
// test proving the sibling-in-flight guard (#1872) is wired into the detached
// dispatch path: a dispatch while a sibling stage is still running must return a
// non-nil error AND spawn ZERO runners. It seeds a running implement sibling
// through the real GET /v0/runs/{run_id}/stages round-trip and uses
// captureAllArgv to prove no runner invocation happened.
func TestDispatchStage_BlocksSiblingInFlight(t *testing.T) {
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)
	calls := captureAllArgv(t)

	runID := uuid.New()
	implID := uuid.NewString()
	acceptanceID := uuid.NewString()
	seedStages(fb, runID,
		Stage{ID: implID, RunID: runID.String(), Type: "implement", State: "running"},
		Stage{ID: acceptanceID, RunID: runID.String(), Type: "acceptance", State: "pending"},
	)

	_, _, err := r.dispatchStage(context.Background(), nil, DispatchStageInput{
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
	if len(*calls) != 0 {
		t.Errorf("a blocked dispatch must spawn ZERO runners, got %d invocations", len(*calls))
	}
}

// --- fail-closed: missing binary ---

// TestDispatchStage_MissingBinaryReturnsCleanError asserts the fail-closed
// resolver-error branch when fishhawk-runner does not resolve.
func TestDispatchStage_MissingBinaryReturnsCleanError(t *testing.T) {
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)
	withFakeRunnerMissing(t)
	withFakeExecutable(t, t.TempDir(), false /* no sibling */)

	runID := uuid.New()
	stageID := uuid.New()
	seedStageOfType(fb, runID, stageID, "implement", "pending")

	_, _, err := r.dispatchStage(context.Background(), nil, DispatchStageInput{
		RunID:      runID.String(),
		Workflow:   "feature_change",
		Stage:      "implement",
		GitHubRepo: "x/y",
	})
	if err == nil {
		t.Fatal("expected missing-binary error")
	}
	if !strings.Contains(err.Error(), "fishhawk-runner not on PATH") {
		t.Errorf("err should mention PATH: %v", err)
	}
}

// --- fail-closed: invalid UUIDs (error before spawn) ---

func TestDispatchStage_InvalidUUIDsErrorBeforeSpawn(t *testing.T) {
	_, srv := newFakeBackend(t)
	r := newResolver(srv, nil)
	// A fake runner is wired, but the UUID validation must error before any
	// spawn — a spawn here would be the bug.
	spawned := false
	origCmd := runStageCommand
	runStageCommand = func(_ string, _ ...string) *exec.Cmd {
		spawned = true
		return exec.Command("sh", "-c", "exit 0")
	}
	runStageLookPath = func(_ string) (string, error) { return "/fake/fishhawk-runner", nil }
	t.Cleanup(func() { runStageCommand = origCmd })

	t.Run("invalid run_id", func(t *testing.T) {
		_, _, err := r.dispatchStage(context.Background(), nil, DispatchStageInput{
			RunID: "not-a-uuid", Workflow: "w", Stage: "plan",
		})
		if err == nil || !strings.Contains(err.Error(), "run_id") {
			t.Fatalf("expected run_id UUID error, got %v", err)
		}
	})

	t.Run("invalid stage_id", func(t *testing.T) {
		_, _, err := r.dispatchStage(context.Background(), nil, DispatchStageInput{
			RunID: uuid.NewString(), StageID: "bad", Workflow: "w", Stage: "plan",
		})
		if err == nil || !strings.Contains(err.Error(), "stage_id") {
			t.Fatalf("expected stage_id UUID error, got %v", err)
		}
	})

	if spawned {
		t.Error("the runner must not be spawned when a UUID is invalid")
	}
}

// --- no-pipe-deadlock: high-output detached runner ---

// TestDispatchStage_HighOutputDoesNotBlock asserts the redirect-to-file
// decision is load-bearing: a fake runner emitting far more than a pipe's
// kernel buffer (~64KiB) (a) lets the handler return promptly AND (b) actually
// FINISHES writing ALL of its output. The second assertion is what makes the
// test non-vacuous: an implementation that attached stdout/stderr to an UNREAD
// pipe would also let cmd.Start and the handler return promptly, but the child
// would block forever once the ~64KiB pipe buffer filled and would never write
// the full ~203KiB. By waiting for the log file to reach the complete output
// size we prove the writer got past the pipe-buffer block point — i.e. the
// no-pipe-deadlock mitigation, not merely a prompt return.
func TestDispatchStage_HighOutputDoesNotBlock(t *testing.T) {
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)
	// 3200 lines of 64 'x' + newline = 65 bytes each = 208000 bytes (~203KiB),
	// well over a 64KiB pipe buffer. A pipe with no reader would block the writer
	// at ~64KiB; a file does not, so the full byte count must eventually land.
	const (
		lineBytes  = 65
		lineCount  = 3200
		wantOutput = lineBytes * lineCount
	)
	withFakeRunner(t, `i=0; while [ $i -lt 3200 ]; do printf '%s\n' 'xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx'; i=$((i+1)); done`)

	runID := uuid.New()
	stageID := uuid.New()
	seedStageOfType(fb, runID, stageID, "implement", "pending")

	start := time.Now()
	_, out, err := r.dispatchStage(context.Background(), nil, DispatchStageInput{
		RunID:      runID.String(),
		Workflow:   "feature_change",
		Stage:      "implement",
		GitHubRepo: "x/y",
	})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("dispatchStage: %v", err)
	}
	if elapsed > 2*time.Second {
		t.Errorf("dispatch took %v with a high-output runner; the redirect-to-file must not block", elapsed)
	}
	if out.LogPath == "" {
		t.Fatal("LogPath should be set")
	}

	// The detached child writes asynchronously; poll the log until it reaches the
	// full output size. If output went to an unread pipe the writer would deadlock
	// at the kernel buffer (~64KiB) and the file would never reach wantOutput.
	deadline := time.Now().Add(5 * time.Second)
	var size int64
	for time.Now().Before(deadline) {
		fi, statErr := os.Stat(out.LogPath)
		if statErr == nil {
			size = fi.Size()
			if size >= wantOutput {
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	if size < wantOutput {
		t.Errorf("log reached only %d bytes, want >= %d: the high-output writer did not finish, "+
			"i.e. it blocked on a full pipe instead of redirecting to a file", size, wantOutput)
	}
}

// --- repo soft-fail: github_repo empty + origin auto-detect fails ---

// TestDispatchStage_RepoDetectSoftFail exercises the empty-github_repo branch
// that mirrors run_stage's soft-fail rule: when origin auto-detect fails,
// push_and_open_pr=true is a hard error (a PR needs a repo) while
// push_and_open_pr=false appends a warning and proceeds to spawn. The other
// dispatch tests all set github_repo:"x/y", so this is the only case that runs
// runStageDetectGitHubRepo.
func TestDispatchStage_RepoDetectSoftFail(t *testing.T) {
	t.Run("push true is a hard error", func(t *testing.T) {
		fb, srv := newFakeBackend(t)
		r := newResolver(srv, nil)
		withFakeRunner(t, "exit 0")
		// Detector fails (no github origin). A spawn here would be the bug.
		withFakeGitRemote(t, "", errors.New("no origin"))
		spawned := false
		origCmd := runStageCommand
		runStageCommand = func(_ string, _ ...string) *exec.Cmd {
			spawned = true
			return exec.Command("sh", "-c", "exit 0")
		}
		t.Cleanup(func() { runStageCommand = origCmd })

		// Seed a stage so stage resolution (step 2) succeeds and execution reaches
		// the repo-detect branch (step 4) — the path under test.
		runID := uuid.New()
		stageID := uuid.New()
		seedStageOfType(fb, runID, stageID, "implement", "pending")

		_, _, err := r.dispatchStage(context.Background(), nil, DispatchStageInput{
			RunID: runID.String(), Workflow: "feature_change", Stage: "implement",
			PushAndOpenPR: boolPtr(true),
		})
		if err == nil || !strings.Contains(err.Error(), "could not detect from origin") {
			t.Fatalf("expected a hard repo-detect error when push_and_open_pr=true, got %v", err)
		}
		if spawned {
			t.Error("the runner must not be spawned when repo detection fails under push_and_open_pr=true")
		}
	})

	t.Run("push false warns and proceeds", func(t *testing.T) {
		fb, srv := newFakeBackend(t)
		r := newResolver(srv, nil)
		withFakeRunner(t, "exit 0")
		withFakeGitRemote(t, "", errors.New("no origin"))

		runID := uuid.New()
		stageID := uuid.New()
		seedStageOfType(fb, runID, stageID, "implement", "pending")

		_, out, err := r.dispatchStage(context.Background(), nil, DispatchStageInput{
			RunID: runID.String(), Workflow: "feature_change", Stage: "implement",
			PushAndOpenPR: boolPtr(false),
		})
		if err != nil {
			t.Fatalf("dispatchStage should soft-fail (warn + proceed) when push_and_open_pr=false: %v", err)
		}
		if out.StageID != stageID.String() {
			t.Errorf("StageID = %q, want %q (the handle is still returned)", out.StageID, stageID.String())
		}
		found := false
		for _, w := range out.Warnings {
			if strings.Contains(w, "origin auto-detect failed") {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("expected an origin-auto-detect-failed warning, got %v", out.Warnings)
		}
	})
}

// --- MCP CallTool round-trip (schema binding, approval condition 2) ---

// TestDispatchStage_CallToolRoundTrip drives fishhawk_dispatch_stage through a
// real MCP CallTool over an in-memory transport, so a schema/serialization
// binding error cannot hide behind the handler-level tests: it asserts the
// INPUT schema decodes the new fields (run_id/workflow/stage/github_repo/
// base_branch/push_and_open_pr/runner_binary) and the OUTPUT — the
// (run_id, stage_id) handle + StageWaitStatus + log_path — serializes back over
// the wire.
func TestDispatchStage_CallToolRoundTrip(t *testing.T) {
	ctx := context.Background()
	fb, srv := newFakeBackend(t)
	resolver := newResolver(srv, nil)
	withFakeRunner(t, "exit 0")

	runID := uuid.New()
	stageID := uuid.New()
	seedStageOfType(fb, runID, stageID, "implement", "pending")

	server := mcp.NewServer(&mcp.Implementation{Name: "test-server", Version: "0"}, nil)
	registerDispatchStage(server, resolver)

	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0"}, nil)
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	serverSession, err := server.Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	defer serverSession.Close()
	clientSession, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	defer clientSession.Close()

	res, err := clientSession.CallTool(ctx, &mcp.CallToolParams{
		Name: "fishhawk_dispatch_stage",
		Arguments: map[string]any{
			"run_id":           runID.String(),
			"workflow":         "feature_change",
			"stage":            "implement",
			"github_repo":      "x/y",
			"base_branch":      "main",
			"push_and_open_pr": false,
			"runner_binary":    "/fake/fishhawk-runner",
		},
	})
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	if res.IsError {
		t.Fatalf("CallTool returned IsError; content: %+v", res.Content)
	}
	if res.StructuredContent == nil {
		t.Fatal("StructuredContent is nil; the typed output did not serialize")
	}

	// Re-marshal the wire-decoded structured content and decode into the typed
	// output to assert the round-trip binding.
	raw, merr := json.Marshal(res.StructuredContent)
	if merr != nil {
		t.Fatalf("marshal StructuredContent: %v", merr)
	}
	var out DispatchStageOutput
	if uerr := json.Unmarshal(raw, &out); uerr != nil {
		t.Fatalf("decode DispatchStageOutput from wire: %v", uerr)
	}
	if out.RunID != runID.String() {
		t.Errorf("RunID = %q, want %q", out.RunID, runID.String())
	}
	if out.StageID != stageID.String() {
		t.Errorf("StageID = %q, want %q", out.StageID, stageID.String())
	}
	if out.StageWaitStatus == nil {
		t.Fatal("StageWaitStatus did not round-trip")
	}
	if out.StageWaitStatus.Status != "pending" || out.StageWaitStatus.PollIntervalSeconds != suggestedStageWaitPollIntervalSeconds {
		t.Errorf("StageWaitStatus = %+v, want pending with poll=%d", out.StageWaitStatus, suggestedStageWaitPollIntervalSeconds)
	}
	if out.LogPath == "" {
		t.Error("LogPath did not round-trip")
	}
}

// TestDispatchStage_AcceptanceStage_ResolvesAndSpawns pins the E31.9 dispatch
// surface: dispatching a stage-type acceptance resolves the acceptance stage id
// from (run_id, "acceptance") and spawns the detached runner (fake binary),
// returning the durable handle with a non-terminal StageWaitStatus — exactly
// like an implement dispatch, no new argv path.
func TestDispatchStage_AcceptanceStage_ResolvesAndSpawns(t *testing.T) {
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)
	calls := captureAllArgv(t)

	runID := uuid.New()
	stageID := uuid.New()
	seedStageOfType(fb, runID, stageID, "acceptance", "pending")

	_, out, err := r.dispatchStage(context.Background(), nil, DispatchStageInput{
		RunID:      runID.String(),
		Workflow:   "feature_change",
		Stage:      "acceptance",
		GitHubRepo: "x/y",
	})
	if err != nil {
		t.Fatalf("dispatchStage: %v", err)
	}
	if out.StageID != stageID.String() {
		t.Errorf("StageID = %q, want resolved %q", out.StageID, stageID.String())
	}
	if out.StageWaitStatus == nil || out.StageWaitStatus.Status != "pending" {
		t.Fatalf("StageWaitStatus = %+v, want status pending", out.StageWaitStatus)
	}
	if len(*calls) == 0 {
		t.Fatal("expected the detached runner to be spawned")
	}
	joined := strings.Join((*calls)[0], " ")
	if !strings.Contains(joined, "--stage acceptance") {
		t.Errorf("dispatched argv missing --stage acceptance\nfull: %s", joined)
	}
	if strings.Contains(joined, "--plan-out") || strings.Contains(joined, "--check-base-ref") {
		t.Errorf("acceptance dispatch must not carry --plan-out/--check-base-ref: %s", joined)
	}
}

// TestDispatchStage_ReaperReportsSpawnFailure is the call-site wiring test for
// the detached-dispatch reaper (#1747): driving r.dispatchStage end-to-end with
// a fake runner that dies non-zero BEFORE reporting a terminal stage state makes
// the reaper POST /v0/runs/{id}/stages/{id}/reap-failure with the parsed reason
// and category C. It exercises the reporter closure dispatchStage threads into
// spawnRunnerStageDetached (the new signature).
func TestDispatchStage_ReaperReportsSpawnFailure(t *testing.T) {
	runID := uuid.New()
	stageID := uuid.New()

	gotCh := make(chan reapFailureRequest, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/host-dispatch"):
			_ = json.NewEncoder(w).Encode(HostDispatchResult{Transitioned: true, StageState: "dispatched"})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/reap-failure"):
			var b reapFailureRequest
			_ = json.NewDecoder(r.Body).Decode(&b)
			gotCh <- b
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"transitioned":true,"stage_state":"failed"}`))
		case strings.HasSuffix(r.URL.Path, "/stages"):
			// resolveStageID + the post-dispatch wait-status classify both read this.
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []Stage{{ID: stageID.String(), RunID: runID.String(), Type: "implement", State: "pending"}},
			})
		default:
			// guardHostDispatch's GET /v0/runs/{id}: an unlocked run so the guard passes.
			_ = json.NewEncoder(w).Encode(Run{ID: runID.String(), Repo: "x/y", State: "running", DefaultBranch: "main"})
		}
	}))
	defer srv.Close()

	r := &runResolver{
		api:    newAPIClient(config{backendURL: srv.URL, apiToken: "tok-test"}),
		getenv: func(string) string { return "" },
	}

	// Fake runner: emit a runner_failed line to stdout (redirected to the detached
	// log) and exit non-zero.
	withFakeRunner(t, `echo '{"event":"runner_failed","reason":"acceptance_preview_provision_failed","detail":"boom"}'; exit 7`)

	out, _, err := r.dispatchStage(context.Background(), nil, DispatchStageInput{
		RunID: runID.String(), Workflow: "feature_change", Stage: "implement",
		GitHubRepo: "x/y", PushAndOpenPR: boolPtr(false),
	})
	_ = out
	if err != nil {
		t.Fatalf("dispatchStage: %v", err)
	}

	select {
	case b := <-gotCh:
		if b.Category != "C" {
			t.Errorf("category = %q, want C", b.Category)
		}
		if b.Reason != "acceptance_preview_provision_failed" {
			t.Errorf("reason = %q", b.Reason)
		}
		if b.Detail != "boom" {
			t.Errorf("detail = %q", b.Detail)
		}
		if b.ExitCode != 7 {
			t.Errorf("exit_code = %d, want 7", b.ExitCode)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("reaper did not POST reap-failure within 5s")
	}
}

// TestDispatchStage_StageStateProbe is the call-site wiring test for the #2630
// zero-exit strand probe: `stageStateProbe` is the production `detachedStageStateProbe`
// dispatchStage (and drive_run) thread into spawnRunnerStageDetached, so what the
// reaper observes on a zero exit is exactly what this builder reads. Driving it
// directly against an httptest backend is race-free (unlike a full detached-spawn
// end-to-end, whose reaper goroutine outlives the test and would race a global
// settle-window override) and pins the two branches the reaper's fail-open posture
// depends on: a present stage returns its state; an absent one returns an ERROR
// (so the reaper reports nothing rather than false-stranding). The reaper's
// strand DECISION over these states is pinned exhaustively by the unit-level
// TestReapDetachedRunner_ZeroExitStrandMatrix.
func TestDispatchStage_StageStateProbe(t *testing.T) {
	runID := uuid.New()
	stageID := uuid.New()

	var state string // served state for the target stage
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Every request is a stage-list read.
		items := []Stage{{ID: stageID.String(), RunID: runID.String(), Type: "implement", State: state}}
		_ = json.NewEncoder(w).Encode(map[string]any{"items": items})
	}))
	defer srv.Close()

	r := &runResolver{
		api:    newAPIClient(config{backendURL: srv.URL, apiToken: "tok-test"}),
		getenv: func(string) string { return "" },
	}

	// Present stage → its state (the reaper classifies this against the allow-list).
	state = "dispatched"
	probe := r.stageStateProbe(runID, stageID.String())
	got, err := probe(context.Background())
	if err != nil {
		t.Fatalf("probe on a present stage: unexpected error %v", err)
	}
	if got != "dispatched" {
		t.Errorf("probe state = %q, want dispatched", got)
	}

	// Absent stage → an ERROR (the fail-open source: the reaper reports nothing on
	// a probe error rather than false-stranding a stage it cannot read).
	missing := r.stageStateProbe(runID, uuid.New().String())
	if _, err := missing(context.Background()); err == nil {
		t.Error("probe on an absent stage must return an error so the reaper fails open")
	}
}

// TestDispatchStage_ThreadsNonNilProbeToSpawn is the call-site wiring pin for the
// #2630 zero-exit strand probe at the dispatch_stage spawn (concern
// medium/test-coverage). TestDispatchStage_StageStateProbe pins the probe BUILDER
// and TestReapDetachedRunner_ZeroExitStrandMatrix pins the reaper's decision over
// an injected probe, but neither asserts dispatchStage THREADS a non-nil probe
// into spawnRunnerStageDetached. A regression that reverts the call site to pass
// nil (dropping `probe := r.stageStateProbe(...)`) would keep every other test
// green while silently disabling the entire #2630 recovery — reapZeroExitStrand
// short-circuits on a nil probe.
//
// This mirrors the sibling TestDriveRun_ThreadsNonNilProbeToSpawn: it wraps the
// injectable detached-spawn seam (the dispatchSpawnDetached package var — kept
// separate from the drive loop's r.driveSpawn so a manual dispatch stays
// distinguishable from a drive-loop spawn) and asserts the probe argument the
// call site threads is NON-NIL, WITHOUT launching a real exit-0 runner. The
// property under test (this call site threads a non-nil probe) does not require
// driving a real runner to observe, and driving one would spawn a reaper
// goroutine that races the package-global reap settle-window (reapProbeBackoff)
// against a reaper leaked from an earlier test — the -race failure this pin
// originally introduced (CI run 31660448999). The seam observes the argument with
// no runner, no reaper, no global mutation, and no race. The reaper's DECISION
// over the probe's states is pinned exhaustively by the unit-level
// TestReapDetachedRunner_ZeroExitStrandMatrix, and the probe BUILDER by
// TestDispatchStage_StageStateProbe.
//
// COUNTERFACTUAL (condition 5): reverting dispatch_stage.go's spawn call to pass a
// nil probe reddens this on the probeNonNil assertion.
func TestDispatchStage_ThreadsNonNilProbeToSpawn(t *testing.T) {
	runID := uuid.New()
	stageID := uuid.New()

	// A minimal stateful backend serving only the pre-spawn guard reads
	// dispatchStage makes before it reaches the spawn seam (GET run unlocked,
	// GET stages present+pending, the best-effort record-act POST, the
	// host-dispatch marker POST). No reap-failure endpoint and no runner: the
	// seam short-circuits the spawn.
	var mu sync.Mutex
	stageState := "pending"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/host-dispatch"):
			mu.Lock()
			stageState = "dispatched"
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"transitioned":true,"stage_state":"dispatched"}`))
		case strings.HasSuffix(r.URL.Path, "/stages"):
			mu.Lock()
			st := stageState
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []Stage{{ID: stageID.String(), RunID: runID.String(), Type: "implement", State: st}},
			})
		default:
			// guardHostDispatch's GET /v0/runs/{id} (unlocked so the guard passes)
			// and the best-effort POST /auto-drive record-act both tolerate this.
			_ = json.NewEncoder(w).Encode(Run{ID: runID.String(), Repo: "x/y", State: "running", DefaultBranch: "main"})
		}
	}))
	defer srv.Close()

	r := &runResolver{
		api:    newAPIClient(config{backendURL: srv.URL, apiToken: "tok-test"}),
		getenv: func(string) string { return "" },
	}

	// Override the detached-spawn seam to observe the probe argument the dispatch
	// call site threads. Returning nil error WITHOUT spawning keeps this race-free
	// — no real runner, no reaper goroutine. Restored via t.Cleanup; the mcpserver
	// tests run serially (no t.Parallel), so the package-var override is race-free.
	var probeSeen, probeNonNil bool
	savedSpawn := dispatchSpawnDetached
	dispatchSpawnDetached = func(binary string, argv, env []string, runID, stageID string, report detachedFailureReporter, probe detachedStageStateProbe) (string, error) {
		probeSeen = true
		probeNonNil = probe != nil
		return "/dev/null", nil
	}
	t.Cleanup(func() { dispatchSpawnDetached = savedSpawn })

	if _, _, err := r.dispatchStage(context.Background(), nil, DispatchStageInput{
		RunID: runID.String(), Workflow: "feature_change", Stage: "implement",
		GitHubRepo: "x/y", PushAndOpenPR: boolPtr(false),
		RunnerBinary: "/fake/fishhawk-runner",
	}); err != nil {
		t.Fatalf("dispatchStage: %v", err)
	}

	if !probeSeen {
		t.Fatal("dispatch never reached the spawn seam")
	}
	if !probeNonNil {
		t.Fatal("dispatch_stage spawn call site threaded a NIL probe — the #2630 zero-exit strand recovery is silently disabled at this call site")
	}
}

// --- (T9/T10) manual-dispatch spawn-evidence vocabulary pin (#1905) ----------

// dispatchAutoDriveFake is a self-contained backend for the record-act tests:
// it serves the endpoints the dispatch path touches (GET run unlocked, GET
// stages with one implement stage, POST /auto-drive/acts) and captures the
// recorded act. recordStatus, when non-2xx, drives the best-effort failure
// branch. Kept local to dispatch_stage_test.go so the shared fakeBackend stays
// unchanged.
type dispatchAutoDriveFake struct {
	mu           sync.Mutex
	runID        uuid.UUID
	stageID      uuid.UUID
	acts         []RecordAutoDriveAct
	actCalledN   int
	recordStatus int // 0 -> 200; non-2xx drives the failure branch

	// Acceptance-admission fixtures (#1928). stageType/stageState default to
	// implement/pending; the acceptance short-circuit tests set stageType
	// "acceptance". admissionShortCircuit drives the short_circuited response;
	// admissionStatus (0 -> 200) drives the fail-open error branch;
	// admissionCalledN counts admission POSTs; on a short-circuit the handler
	// flips stageState to succeeded so the post-short-circuit stages read
	// reflects the settle.
	stageType             string
	stageState            string
	admissionShortCircuit bool
	admissionStatus       int
	admissionCalledN      int
	// Acceptance needs_target fixtures (#1953). When admissionNeedsTarget is set
	// (and not short-circuiting), the admission response carries needs_target +
	// hosts + head SHA so the verb-side gate probes. hostDispatchCalledN counts
	// host-dispatch marker POSTs so a needs_target refusal can assert none fired.
	admissionNeedsTarget     bool
	admissionTargetHosts     []string
	admissionExpectedHeadSHA string
	hostDispatchCalledN      int
	// stageStateAfterAdmission, when set, is the state /stages reads return AFTER
	// the admission POST — modelling a mid-walk 500 that left the target 'running'.
	// The earlier resolveStageID + sibling-guard reads (admissionCalledN==0) still
	// see stageState, so those guards pass before the fail-open re-check trips.
	stageStateAfterAdmission string
	// stagesFailAfterAdmission, when true, makes /stages reads 500 AFTER the
	// admission POST — used to fail the post-short-circuit stage fetch while the
	// pre-admission reads succeed (#1928 untested-error-path concern).
	stagesFailAfterAdmission bool
	// hostDispatchBaseBranch is the 200 marker's base_branch (#5299): the
	// server names a DEPENDENT decomposition child's consolidated base there.
	// Empty (every pre-existing fixture) leaves the key absent.
	hostDispatchBaseBranch string
	// runnerKind / runnerKindResolved seed GET /v0/runs/{id}'s runner-kind lock
	// so guardHostDispatch's known-non-host-dispatched refusal can be driven
	// (E68.43 / #3321). Zero values keep the run UNLOCKED, which is what every
	// pre-existing test using this fake expects.
	runnerKind         string
	runnerKindResolved bool
	// acceptanceProvisioner is the stage read's acceptance_provisioner
	// (#3796): the declared target.provisioner name, "" when undeclared.
	acceptanceProvisioner string
	// defaultBranch / defaultBranchUnresolvedReason are the #4660 single-run
	// base-branch fields (#4758); both empty serves default_branch "main".
	defaultBranch                 string
	defaultBranchUnresolvedReason string
}

func (f *dispatchAutoDriveFake) stageTypeOrDefault() string {
	if f.stageType != "" {
		return f.stageType
	}
	return "implement"
}

func (f *dispatchAutoDriveFake) handler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/acceptance-admission"):
			f.mu.Lock()
			f.admissionCalledN++
			sc := f.admissionShortCircuit
			status := f.admissionStatus
			needsTarget := f.admissionNeedsTarget
			targetHosts := f.admissionTargetHosts
			expectedHeadSHA := f.admissionExpectedHeadSHA
			if sc {
				f.stageState = "succeeded"
			}
			f.mu.Unlock()
			if status != 0 && status != http.StatusOK {
				w.WriteHeader(status)
				_, _ = w.Write([]byte(`{"error":{"code":"internal_error","message":"boom"}}`))
				return
			}
			res := AcceptanceAdmissionResult{ShortCircuited: sc}
			if sc {
				res.Kind = "all_skip_with_basis"
				res.Basis = "all-skip-with-basis"
				res.CriteriaTotal = 2
				res.Stage = &Stage{ID: f.stageID.String(), RunID: f.runID.String(), Type: "acceptance", State: "succeeded"}
			} else if needsTarget {
				res.NeedsTarget = true
				res.TargetHosts = targetHosts
				res.ExpectedHeadSHA = expectedHeadSHA
			}
			_ = json.NewEncoder(w).Encode(res)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/auto-drive/acts"):
			var body RecordAutoDriveAct
			_ = json.NewDecoder(r.Body).Decode(&body)
			f.mu.Lock()
			f.acts = append(f.acts, body)
			f.actCalledN++
			status := f.recordStatus
			f.mu.Unlock()
			if status != 0 && status != http.StatusOK {
				w.WriteHeader(status)
				_, _ = w.Write([]byte(`{"error":{"code":"auto_drive_record_failed","message":"boom"}}`))
				return
			}
			_ = json.NewEncoder(w).Encode(RecordAutoDriveActResult{
				RunID: f.runID.String(), Category: CategoryRunAutoDriven, Act: "dispatch",
				Action: body.Action, Stage: body.Stage, Source: body.Source, Sequence: 1,
			})
		case strings.HasSuffix(r.URL.Path, "/stages"):
			// resolveStageID, the sibling-in-flight guard, and the post-dispatch
			// classify all read this.
			f.mu.Lock()
			postAdmission := f.admissionCalledN > 0
			failStages := f.stagesFailAfterAdmission && postAdmission
			state := f.stageState
			if postAdmission && f.stageStateAfterAdmission != "" {
				state = f.stageStateAfterAdmission
			}
			if state == "" {
				state = "pending"
			}
			stype := f.stageTypeOrDefault()
			prov := f.acceptanceProvisioner
			f.mu.Unlock()
			if failStages {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"error":{"code":"internal_error","message":"stages boom"}}`))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []Stage{{ID: f.stageID.String(), RunID: f.runID.String(), Type: stype, State: state, AcceptanceProvisioner: prov}},
			})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/host-dispatch"):
			f.mu.Lock()
			f.hostDispatchCalledN++
			markerBase := f.hostDispatchBaseBranch
			f.mu.Unlock()
			_ = json.NewEncoder(w).Encode(HostDispatchResult{Transitioned: true, StageState: "dispatched", BaseBranch: markerBase})
		default:
			// guardHostDispatch's GET /v0/runs/{id}: unlocked by default so the
			// guard passes; the runnerKind* fixtures lock it when set.
			f.mu.Lock()
			kind, resolved := f.runnerKind, f.runnerKindResolved
			branch, unresolved := f.defaultBranch, f.defaultBranchUnresolvedReason
			f.mu.Unlock()
			if branch == "" && unresolved == "" {
				branch = "main"
			}
			_ = json.NewEncoder(w).Encode(Run{
				ID: f.runID.String(), Repo: "x/y", State: "running",
				RunnerKind: kind, RunnerKindResolved: resolved,
				DefaultBranch: branch, DefaultBranchUnresolvedReason: unresolved,
			})
		}
	}
}

// TestDispatchStage_RecordsAutoDriveActBeforeSpawn is the canonical-vocabulary
// pin at the producer: a successful dispatch records EXACTLY ONE run_auto_driven
// spawn-evidence act whose Action == autoDriveDispatchActionName (the SHARED
// constant, not a duplicated literal — so the two callers cannot drift),
// Source == dispatchStageSourceTag ('fishhawk_dispatch_stage'), and Stage == the
// resolved stage type — recorded BEFORE the runner spawn (the record-before-
// spawn ordering). Post-#1912 this row is ATTRIBUTION only; the host-dispatch
// marker (called between record and spawn) stamps the 'dispatched' spawn signal.
func TestDispatchStage_RecordsAutoDriveActBeforeSpawn(t *testing.T) {
	f := &dispatchAutoDriveFake{runID: uuid.New(), stageID: uuid.New()}
	srv := httptest.NewServer(f.handler())
	defer srv.Close()
	r := &runResolver{
		api:    newAPIClient(config{backendURL: srv.URL, apiToken: "tok"}),
		getenv: func(string) string { return "" },
	}

	// Capture how many acts were recorded at the moment the runner spawns, to
	// prove the record preceded the spawn (record-before-spawn ordering).
	recordSeenAtSpawn := -1
	origCmd := runStageCommand
	runStageCommand = func(_ string, _ ...string) *exec.Cmd {
		f.mu.Lock()
		recordSeenAtSpawn = f.actCalledN
		f.mu.Unlock()
		return exec.Command("sh", "-c", "exit 0")
	}
	runStageLookPath = func(_ string) (string, error) { return "/fake/fishhawk-runner", nil }
	t.Cleanup(func() { runStageCommand = origCmd })

	_, _, err := r.dispatchStage(context.Background(), nil, DispatchStageInput{
		RunID: f.runID.String(), Workflow: "feature_change", Stage: "implement",
		GitHubRepo: "x/y", PushAndOpenPR: boolPtr(false),
	})
	if err != nil {
		t.Fatalf("dispatchStage: %v", err)
	}

	f.mu.Lock()
	acts := append([]RecordAutoDriveAct(nil), f.acts...)
	f.mu.Unlock()
	if len(acts) != 1 {
		t.Fatalf("recorded %d acts, want exactly 1", len(acts))
	}
	if acts[0].Action != autoDriveDispatchActionName {
		t.Errorf("act Action = %q, want the shared constant autoDriveDispatchActionName (%q)", acts[0].Action, autoDriveDispatchActionName)
	}
	if acts[0].Source != dispatchStageSourceTag {
		t.Errorf("act Source = %q, want %q", acts[0].Source, dispatchStageSourceTag)
	}
	if acts[0].Stage != "implement" {
		t.Errorf("act Stage = %q, want implement (the resolved stage type)", acts[0].Stage)
	}
	if recordSeenAtSpawn != 1 {
		t.Errorf("record-before-spawn ordering violated: %d acts recorded when the runner spawned, want 1", recordSeenAtSpawn)
	}
}

// TestDispatchStage_RecordActFailure_WarnsAndProceeds pins the best-effort
// branch (T10): when POST /auto-drive/acts fails (500 — including the
// insufficient_scope case on a token lacking write:approvals), the dispatch
// STILL proceeds (no tool error, runner spawned) and the output carries a
// warning naming the degraded attribution record. Post-#1912 the record is
// ATTRIBUTION (the host-dispatch marker is the staleness evidence), not an
// authorization gate, so it must never block the core manual recovery verb.
func TestDispatchStage_RecordActFailure_WarnsAndProceeds(t *testing.T) {
	f := &dispatchAutoDriveFake{runID: uuid.New(), stageID: uuid.New(), recordStatus: http.StatusInternalServerError}
	srv := httptest.NewServer(f.handler())
	defer srv.Close()
	r := &runResolver{
		api:    newAPIClient(config{backendURL: srv.URL, apiToken: "tok"}),
		getenv: func(string) string { return "" },
	}

	spawned := 0
	origCmd := runStageCommand
	runStageCommand = func(_ string, _ ...string) *exec.Cmd {
		spawned++
		return exec.Command("sh", "-c", "exit 0")
	}
	runStageLookPath = func(_ string) (string, error) { return "/fake/fishhawk-runner", nil }
	t.Cleanup(func() { runStageCommand = origCmd })

	_, out, err := r.dispatchStage(context.Background(), nil, DispatchStageInput{
		RunID: f.runID.String(), Workflow: "feature_change", Stage: "implement",
		GitHubRepo: "x/y", PushAndOpenPR: boolPtr(false),
	})
	if err != nil {
		t.Fatalf("dispatchStage must proceed on a record-act failure (best-effort), got error: %v", err)
	}
	if spawned != 1 {
		t.Errorf("the dispatch must still spawn exactly one runner despite the record failure, got %d", spawned)
	}
	var warned bool
	for _, w := range out.Warnings {
		// Post-#1912 the record row is ATTRIBUTION, not the staleness evidence
		// (the host-dispatch marker stamps that), so the degraded-record warning
		// names the missing attribution/provenance rather than stale detection.
		if strings.Contains(w, "attribution") {
			warned = true
		}
	}
	if !warned {
		t.Errorf("no warning naming the degraded attribution record; warnings: %v", out.Warnings)
	}
}

// --- (#1928) acceptance-dispatch admission at initial host dispatch ----------

// TestDispatchStage_AcceptanceShortCircuit_NoSpawn pins the short-circuit mode:
// when acceptance-admission returns short_circuited:true the dispatch spawns NO
// runner and records NO auto-drive spawn-evidence act — the output reflects the
// settled (succeeded) stage.
func TestDispatchStage_AcceptanceShortCircuit_NoSpawn(t *testing.T) {
	f := &dispatchAutoDriveFake{runID: uuid.New(), stageID: uuid.New(), stageType: "acceptance", admissionShortCircuit: true}
	srv := httptest.NewServer(f.handler())
	defer srv.Close()
	r := &runResolver{
		api:    newAPIClient(config{backendURL: srv.URL, apiToken: "tok"}),
		getenv: func(string) string { return "" },
	}

	spawned := 0
	origCmd := runStageCommand
	runStageCommand = func(_ string, _ ...string) *exec.Cmd {
		spawned++
		return exec.Command("sh", "-c", "exit 0")
	}
	runStageLookPath = func(_ string) (string, error) { return "/fake/fishhawk-runner", nil }
	t.Cleanup(func() { runStageCommand = origCmd })

	_, out, err := r.dispatchStage(context.Background(), nil, DispatchStageInput{
		RunID: f.runID.String(), Workflow: "feature_change", Stage: "acceptance",
		GitHubRepo: "x/y", PushAndOpenPR: boolPtr(false),
	})
	if err != nil {
		t.Fatalf("dispatchStage: %v", err)
	}
	if spawned != 0 {
		t.Errorf("a short-circuited acceptance dispatch must spawn NO runner, got %d", spawned)
	}
	f.mu.Lock()
	acts := f.actCalledN
	admissionN := f.admissionCalledN
	f.mu.Unlock()
	if acts != 0 {
		t.Errorf("a short-circuited acceptance dispatch must record NO spawn-evidence act, got %d", acts)
	}
	if admissionN != 1 {
		t.Errorf("admission endpoint calls = %d, want 1", admissionN)
	}
	if out.LogPath != "" {
		t.Errorf("LogPath = %q, want empty (no runner spawned)", out.LogPath)
	}
	if out.StageWaitStatus == nil || out.StageWaitStatus.Status != "succeeded" {
		t.Errorf("StageWaitStatus = %+v, want the settled succeeded stage", out.StageWaitStatus)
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

// TestDispatchStage_AcceptanceNeedsTarget_NoRecordNoSpawn (#1953): a needs_target
// admission whose declared target is unreachable REFUSES — no record-act, no
// host-dispatch marker, no spawn — and returns the structured NeedsTarget.
func TestDispatchStage_AcceptanceNeedsTarget_NoRecordNoSpawn(t *testing.T) {
	origAttempts := acceptanceQuickProbeAttempts
	acceptanceQuickProbeAttempts = 1
	t.Cleanup(func() { acceptanceQuickProbeAttempts = origAttempts })

	target := healthzServer(t, http.StatusOK, `{"git_sha":"abc1234def"}`)
	targetHost := hostOf(target.URL)
	target.Close()

	f := &dispatchAutoDriveFake{
		runID: uuid.New(), stageID: uuid.New(), stageType: "acceptance",
		admissionNeedsTarget:     true,
		admissionTargetHosts:     []string{targetHost},
		admissionExpectedHeadSHA: probeExpectedSHA,
	}
	srv := httptest.NewServer(f.handler())
	defer srv.Close()
	r := &runResolver{
		api:    newAPIClient(config{backendURL: srv.URL, apiToken: "tok"}),
		getenv: func(string) string { return "" },
	}

	spawned := 0
	origCmd := runStageCommand
	runStageCommand = func(_ string, _ ...string) *exec.Cmd {
		spawned++
		return exec.Command("sh", "-c", "exit 0")
	}
	runStageLookPath = func(_ string) (string, error) { return "/fake/fishhawk-runner", nil }
	t.Cleanup(func() { runStageCommand = origCmd })

	_, out, err := r.dispatchStage(context.Background(), nil, DispatchStageInput{
		RunID: f.runID.String(), Workflow: "feature_change", Stage: "acceptance",
		GitHubRepo: "x/y", PushAndOpenPR: boolPtr(false),
	})
	if err != nil {
		t.Fatalf("dispatchStage: %v", err)
	}
	if spawned != 0 {
		t.Errorf("a needs_target refusal must spawn NO runner, got %d", spawned)
	}
	f.mu.Lock()
	acts, marks := f.actCalledN, f.hostDispatchCalledN
	f.mu.Unlock()
	if acts != 0 {
		t.Errorf("a needs_target refusal must record NO spawn-evidence act, got %d", acts)
	}
	if marks != 0 {
		t.Errorf("a needs_target refusal must NOT stamp the host-dispatch marker, got %d", marks)
	}
	if out.NeedsTarget == nil {
		t.Fatal("NeedsTarget = nil, want the structured refusal")
	}
	if out.NeedsTarget.TargetHost != targetHost || out.NeedsTarget.ExpectedHeadSHA != probeExpectedSHA {
		t.Errorf("NeedsTarget = %+v, want host=%q sha=%q", out.NeedsTarget, targetHost, probeExpectedSHA)
	}
	if out.LogPath != "" {
		t.Errorf("LogPath = %q, want empty (no runner spawned)", out.LogPath)
	}
	// #2491: no runner was spawned, so there is nothing to await — the
	// fishhawk_await_stage pointer must be nil on the pre-spawn refusal.
	if out.NextStep != nil {
		t.Errorf("NextStep = %+v, want nil on the needs_target pre-spawn refusal", out.NextStep)
	}
}

// TestDispatchStage_NeedsTarget_NoAwaitPointer is the #2491 done-means for the
// nil-pointer half: on the pre-spawn NeedsTarget acceptance refusal (no runner
// spawned) the dispatch output carries NO fishhawk_await_stage next_step, since
// there is nothing to await.
func TestDispatchStage_NeedsTarget_NoAwaitPointer(t *testing.T) {
	origAttempts := acceptanceQuickProbeAttempts
	acceptanceQuickProbeAttempts = 1
	t.Cleanup(func() { acceptanceQuickProbeAttempts = origAttempts })

	target := healthzServer(t, http.StatusOK, `{"git_sha":"abc1234def"}`)
	targetHost := hostOf(target.URL)
	target.Close()

	f := &dispatchAutoDriveFake{
		runID: uuid.New(), stageID: uuid.New(), stageType: "acceptance",
		admissionNeedsTarget:     true,
		admissionTargetHosts:     []string{targetHost},
		admissionExpectedHeadSHA: probeExpectedSHA,
	}
	srv := httptest.NewServer(f.handler())
	defer srv.Close()
	r := &runResolver{
		api:    newAPIClient(config{backendURL: srv.URL, apiToken: "tok"}),
		getenv: func(string) string { return "" },
	}

	origCmd := runStageCommand
	runStageCommand = func(_ string, _ ...string) *exec.Cmd { return exec.Command("sh", "-c", "exit 0") }
	runStageLookPath = func(_ string) (string, error) { return "/fake/fishhawk-runner", nil }
	t.Cleanup(func() { runStageCommand = origCmd })

	_, out, err := r.dispatchStage(context.Background(), nil, DispatchStageInput{
		RunID: f.runID.String(), Workflow: "feature_change", Stage: "acceptance",
		GitHubRepo: "x/y", PushAndOpenPR: boolPtr(false),
	})
	if err != nil {
		t.Fatalf("dispatchStage: %v", err)
	}
	if out.NeedsTarget == nil {
		t.Fatal("NeedsTarget = nil, want the structured refusal (test precondition)")
	}
	if out.NextStep != nil {
		t.Errorf("NextStep = %+v, want nil on the needs_target refusal", out.NextStep)
	}
}

// TestDispatchStage_AcceptanceNeedsTargetVerified_SpawnsAsToday (#1953): a
// needs_target admission whose target is VERIFIED proceeds to record + spawn.
func TestDispatchStage_AcceptanceNeedsTargetVerified_SpawnsAsToday(t *testing.T) {
	target := healthzServer(t, http.StatusOK, `{"git_sha":"abc1234def"}`)

	f := &dispatchAutoDriveFake{
		runID: uuid.New(), stageID: uuid.New(), stageType: "acceptance",
		admissionNeedsTarget:     true,
		admissionTargetHosts:     []string{hostOf(target.URL)},
		admissionExpectedHeadSHA: probeExpectedSHA,
	}
	srv := httptest.NewServer(f.handler())
	defer srv.Close()
	r := &runResolver{
		api:    newAPIClient(config{backendURL: srv.URL, apiToken: "tok"}),
		getenv: func(string) string { return "" },
	}

	spawned := 0
	origCmd := runStageCommand
	runStageCommand = func(_ string, _ ...string) *exec.Cmd {
		spawned++
		return exec.Command("sh", "-c", "exit 0")
	}
	runStageLookPath = func(_ string) (string, error) { return "/fake/fishhawk-runner", nil }
	t.Cleanup(func() { runStageCommand = origCmd })

	_, out, err := r.dispatchStage(context.Background(), nil, DispatchStageInput{
		RunID: f.runID.String(), Workflow: "feature_change", Stage: "acceptance",
		GitHubRepo: "x/y", PushAndOpenPR: boolPtr(false),
	})
	if err != nil {
		t.Fatalf("dispatchStage: %v", err)
	}
	if out.NeedsTarget != nil {
		t.Errorf("a verified target must proceed, got needs_target refusal: %+v", out.NeedsTarget)
	}
	if spawned != 1 {
		t.Errorf("a verified target must spawn exactly one runner, got %d", spawned)
	}
	f.mu.Lock()
	acts, marks := f.actCalledN, f.hostDispatchCalledN
	f.mu.Unlock()
	if acts != 1 {
		t.Errorf("a verified target must record the spawn-evidence act, got %d", acts)
	}
	if marks != 1 {
		t.Errorf("a verified target must stamp the host-dispatch marker once, got %d", marks)
	}
}

// TestDispatchStage_AcceptanceAdmissionFalse_SpawnsAsToday pins the no-op mode:
// short_circuited:false records + spawns exactly as today, with NO short-circuit
// warning appended (the reconciliation binding condition).
func TestDispatchStage_AcceptanceAdmissionFalse_SpawnsAsToday(t *testing.T) {
	f := &dispatchAutoDriveFake{runID: uuid.New(), stageID: uuid.New(), stageType: "acceptance", admissionShortCircuit: false}
	srv := httptest.NewServer(f.handler())
	defer srv.Close()
	r := &runResolver{
		api:    newAPIClient(config{backendURL: srv.URL, apiToken: "tok"}),
		getenv: func(string) string { return "" },
	}

	spawned := 0
	var argv []string
	origCmd := runStageCommand
	runStageCommand = func(name string, args ...string) *exec.Cmd {
		spawned++
		argv = append([]string{name}, args...)
		return exec.Command("sh", "-c", "exit 0")
	}
	runStageLookPath = func(_ string) (string, error) { return "/fake/fishhawk-runner", nil }
	t.Cleanup(func() { runStageCommand = origCmd })

	_, out, err := r.dispatchStage(context.Background(), nil, DispatchStageInput{
		RunID: f.runID.String(), Workflow: "feature_change", Stage: "acceptance",
		GitHubRepo: "x/y", PushAndOpenPR: boolPtr(false),
	})
	if err != nil {
		t.Fatalf("dispatchStage: %v", err)
	}
	if spawned != 1 {
		t.Fatalf("short_circuited:false must spawn exactly one runner, got %d", spawned)
	}
	if joined := strings.Join(argv, " "); !strings.Contains(joined, "--stage acceptance") {
		t.Errorf("spawned argv missing --stage acceptance: %s", joined)
	}
	f.mu.Lock()
	acts := f.actCalledN
	f.mu.Unlock()
	if acts != 1 {
		t.Errorf("short_circuited:false must record exactly one spawn-evidence act, got %d", acts)
	}
	for _, w := range out.Warnings {
		if strings.Contains(w, "short-circuited") || strings.Contains(w, "fail-open") {
			t.Errorf("no short-circuit / fail-open warning must appear on the normal no-op path; got %q", w)
		}
	}
}

// TestDispatchStage_AcceptanceAdmissionError_FailsOpen pins the fail-open mode:
// an admission-call error (500) appends a warning and the dispatch proceeds to
// record + spawn as today.
func TestDispatchStage_AcceptanceAdmissionError_FailsOpen(t *testing.T) {
	f := &dispatchAutoDriveFake{runID: uuid.New(), stageID: uuid.New(), stageType: "acceptance", admissionStatus: http.StatusInternalServerError}
	srv := httptest.NewServer(f.handler())
	defer srv.Close()
	r := &runResolver{
		api:    newAPIClient(config{backendURL: srv.URL, apiToken: "tok"}),
		getenv: func(string) string { return "" },
	}

	spawned := 0
	origCmd := runStageCommand
	runStageCommand = func(_ string, _ ...string) *exec.Cmd {
		spawned++
		return exec.Command("sh", "-c", "exit 0")
	}
	runStageLookPath = func(_ string) (string, error) { return "/fake/fishhawk-runner", nil }
	t.Cleanup(func() { runStageCommand = origCmd })

	_, out, err := r.dispatchStage(context.Background(), nil, DispatchStageInput{
		RunID: f.runID.String(), Workflow: "feature_change", Stage: "acceptance",
		GitHubRepo: "x/y", PushAndOpenPR: boolPtr(false),
	})
	if err != nil {
		t.Fatalf("dispatchStage must fail open on an admission error, got: %v", err)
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

// TestDispatchStage_AcceptanceAdmissionAuthzRejection_FailsClosed pins the #1928
// authz concern: a 4xx admission rejection (403 cross_run_admission) is NOT a
// fail-open condition — the dispatch HALTS with a tool error and spawns NO runner
// rather than proceed after the run-subject authorization boundary rejected it.
func TestDispatchStage_AcceptanceAdmissionAuthzRejection_FailsClosed(t *testing.T) {
	f := &dispatchAutoDriveFake{runID: uuid.New(), stageID: uuid.New(), stageType: "acceptance", admissionStatus: http.StatusForbidden}
	srv := httptest.NewServer(f.handler())
	defer srv.Close()
	r := &runResolver{
		api:    newAPIClient(config{backendURL: srv.URL, apiToken: "tok"}),
		getenv: func(string) string { return "" },
	}

	spawned := 0
	origCmd := runStageCommand
	runStageCommand = func(_ string, _ ...string) *exec.Cmd {
		spawned++
		return exec.Command("sh", "-c", "exit 0")
	}
	runStageLookPath = func(_ string) (string, error) { return "/fake/fishhawk-runner", nil }
	t.Cleanup(func() { runStageCommand = origCmd })

	_, _, err := r.dispatchStage(context.Background(), nil, DispatchStageInput{
		RunID: f.runID.String(), Workflow: "feature_change", Stage: "acceptance",
		GitHubRepo: "x/y", PushAndOpenPR: boolPtr(false),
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
	f.mu.Lock()
	acts := f.actCalledN
	f.mu.Unlock()
	if acts != 0 {
		t.Errorf("a fail-closed admission rejection must record NO spawn-evidence act, got %d", acts)
	}
}

// TestDispatchStage_AcceptanceAdmissionError_StageLeftRunning_FailsClosed pins the
// #1928 mid-walk concern: when admission 500s AND the failed short-circuit walk
// left the target stage 'running', the fail-open re-check observes the
// non-dispatchable state and HALTS rather than spawning a second runner against a
// partially-settled acceptance stage.
func TestDispatchStage_AcceptanceAdmissionError_StageLeftRunning_FailsClosed(t *testing.T) {
	f := &dispatchAutoDriveFake{
		runID: uuid.New(), stageID: uuid.New(), stageType: "acceptance",
		admissionStatus: http.StatusInternalServerError, stageStateAfterAdmission: "running",
	}
	srv := httptest.NewServer(f.handler())
	defer srv.Close()
	r := &runResolver{
		api:    newAPIClient(config{backendURL: srv.URL, apiToken: "tok"}),
		getenv: func(string) string { return "" },
	}

	spawned := 0
	origCmd := runStageCommand
	runStageCommand = func(_ string, _ ...string) *exec.Cmd {
		spawned++
		return exec.Command("sh", "-c", "exit 0")
	}
	runStageLookPath = func(_ string) (string, error) { return "/fake/fishhawk-runner", nil }
	t.Cleanup(func() { runStageCommand = origCmd })

	_, _, err := r.dispatchStage(context.Background(), nil, DispatchStageInput{
		RunID: f.runID.String(), Workflow: "feature_change", Stage: "acceptance",
		GitHubRepo: "x/y", PushAndOpenPR: boolPtr(false),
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

// TestDispatchStage_AcceptanceShortCircuit_PostFetchFailure pins the #1928
// untested-error-path concern: when the short-circuit fires but the
// post-short-circuit stage fetch fails, the dispatch still returns success with NO
// spawn — the degraded output omits stage_wait_status and carries the warning.
func TestDispatchStage_AcceptanceShortCircuit_PostFetchFailure(t *testing.T) {
	f := &dispatchAutoDriveFake{
		runID: uuid.New(), stageID: uuid.New(), stageType: "acceptance",
		admissionShortCircuit: true, stagesFailAfterAdmission: true,
	}
	srv := httptest.NewServer(f.handler())
	defer srv.Close()
	r := &runResolver{
		api:    newAPIClient(config{backendURL: srv.URL, apiToken: "tok"}),
		getenv: func(string) string { return "" },
	}

	spawned := 0
	origCmd := runStageCommand
	runStageCommand = func(_ string, _ ...string) *exec.Cmd {
		spawned++
		return exec.Command("sh", "-c", "exit 0")
	}
	runStageLookPath = func(_ string) (string, error) { return "/fake/fishhawk-runner", nil }
	t.Cleanup(func() { runStageCommand = origCmd })

	_, out, err := r.dispatchStage(context.Background(), nil, DispatchStageInput{
		RunID: f.runID.String(), Workflow: "feature_change", Stage: "acceptance",
		GitHubRepo: "x/y", PushAndOpenPR: boolPtr(false),
	})
	if err != nil {
		t.Fatalf("a post-short-circuit fetch failure must still return success, got: %v", err)
	}
	if spawned != 0 {
		t.Errorf("a short-circuited acceptance dispatch must spawn NO runner, got %d", spawned)
	}
	if out.StageWaitStatus != nil {
		t.Errorf("StageWaitStatus = %+v, want nil (degraded fetch)", out.StageWaitStatus)
	}
	if out.LogPath != "" {
		t.Errorf("LogPath = %q, want empty (no runner spawned)", out.LogPath)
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
}

// --- #2479: transport-conditional working_dir resolution ---

// TestDispatchStage_HTTPTransportRefusesOmittedWorkingDir drives the handler on
// an httpTransport resolver with working_dir OMITTED and asserts the OUTCOME,
// not the schema text: the call errors naming working_dir, no runner is spawned,
// and NO state is committed (the fakeBackend recorded no host-dispatch marker and
// the output carries no log_path). The no-state assertion is required by the
// counterfactual rule's committed-state clause — a refusal that fired then
// rolled back would return a byte-identical error, so error identity alone
// cannot distinguish it; the assertion must land on state (#2479).
func TestDispatchStage_HTTPTransportRefusesOmittedWorkingDir(t *testing.T) {
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)
	r.httpTransport = true
	calls := captureAllArgv(t)

	runID := uuid.New()
	stageID := uuid.New()
	seedStageOfType(fb, runID, stageID, "implement", "awaiting_host_dispatch")

	_, out, err := r.dispatchStage(context.Background(), nil, DispatchStageInput{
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
	// No runner spawned.
	if len(*calls) != 0 {
		t.Errorf("runner spawned despite the refusal: %v", *calls)
	}
	// No committed state: no host-dispatch marker, no log_path.
	if n := fb.hostDispatchCalledByID[stageID]; n != 0 {
		t.Errorf("host-dispatch marker called %d times, want 0 (refusal must commit no state)", n)
	}
	if out.LogPath != "" {
		t.Errorf("log_path = %q, want empty (no spawn)", out.LogPath)
	}
}

// TestDispatchStage_StdioTransportOmittedResolvesToAbsoluteCwd asserts the
// shipped stdio default: an omitted working_dir resolves to the ABSOLUTE process
// cwd, and the spawned argv carries `--working-dir <cwd>`, never the literal "."
// (#2479).
func TestDispatchStage_StdioTransportOmittedResolvesToAbsoluteCwd(t *testing.T) {
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil) // httpTransport:false (stdio)
	calls := captureAllArgv(t)

	cwd, err := os.Getwd()
	if err != nil {
		t.Fatalf("os.Getwd: %v", err)
	}
	runID := uuid.New()
	stageID := uuid.New()
	seedStageOfType(fb, runID, stageID, "implement", "pending")

	_, out, err := r.dispatchStage(context.Background(), nil, DispatchStageInput{
		RunID: runID.String(), Workflow: "feature_change", Stage: "implement",
		GitHubRepo: "x/y", PushAndOpenPR: boolPtr(false),
		// working_dir intentionally omitted.
	})
	if err != nil {
		t.Fatalf("dispatchStage: %v", err)
	}
	if len(*calls) != 1 {
		t.Fatalf("expected 1 spawn, got %d", len(*calls))
	}
	joined := strings.Join((*calls)[0], " ")
	if !strings.Contains(joined, "--working-dir "+cwd) {
		t.Errorf("argv missing --working-dir %q: %v", cwd, (*calls)[0])
	}
	if strings.Contains(joined, "--working-dir .") {
		t.Errorf("argv carries the literal \".\" working dir: %v", (*calls)[0])
	}
	if out.ResolvedWorkingDir != cwd {
		t.Errorf("resolved_working_dir = %q, want %q", out.ResolvedWorkingDir, cwd)
	}
}

// TestDispatchStage_ExplicitWorkingDirEchoedAndUnchanged passes an explicit
// absolute working_dir and asserts resolved_working_dir echoes it and the
// spawned argv still carries `--working-dir <that path>` — the
// existing-callers-unaffected criterion (#2479).
func TestDispatchStage_ExplicitWorkingDirEchoedAndUnchanged(t *testing.T) {
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)
	r.httpTransport = true // explicit absolute path is accepted on EITHER transport
	calls := captureAllArgv(t)

	dir := t.TempDir() // absolute
	// E66.63 / #3589: the fixture's own temp root is the allowed checkout root,
	// so this ACCEPT case keeps pinning what it was written to pin instead of
	// tripping on the confinement fail-closed default.
	r.allowedRoots = []string{dir}
	runID := uuid.New()
	stageID := uuid.New()
	seedStageOfType(fb, runID, stageID, "implement", "pending")

	_, out, err := r.dispatchStage(context.Background(), nil, DispatchStageInput{
		RunID: runID.String(), Workflow: "feature_change", Stage: "implement",
		WorkingDir: dir, GitHubRepo: "x/y", PushAndOpenPR: boolPtr(false),
	})
	if err != nil {
		t.Fatalf("dispatchStage: %v", err)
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

// --- E66.42 / #2482: working_dir bound at start_run, inherited here ---

// TestDispatchStage_InheritsBoundWorkingDir is the full end-to-end inheritance
// vehicle: an httptest backend serving a run whose working_dir is a bound
// absolute path, an HTTP-transport resolver, dispatch_stage called with
// working_dir OMITTED, asserting the spawn recorder received --working-dir
// <bound> and the tool output's resolved_working_dir is <bound>.
func TestDispatchStage_InheritsBoundWorkingDir(t *testing.T) {
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)
	r.httpTransport = true
	calls := captureAllArgv(t)

	bound := t.TempDir() // absolute
	// E66.63 / #3589: the fixture's own temp root is the allowed checkout root,
	// so this ACCEPT case keeps pinning what it was written to pin instead of
	// tripping on the confinement fail-closed default.
	r.allowedRoots = []string{bound}
	runID := uuid.New()
	stageID := uuid.New()
	seedRunWorkingDir(fb, runID, bound)
	seedStageOfType(fb, runID, stageID, "implement", "pending")

	_, out, err := r.dispatchStage(context.Background(), nil, DispatchStageInput{
		RunID: runID.String(), Workflow: "feature_change", Stage: "implement",
		GitHubRepo: "x/y", PushAndOpenPR: boolPtr(false),
		// working_dir OMITTED — inherits the run's binding.
	})
	if err != nil {
		t.Fatalf("dispatchStage: %v", err)
	}
	if out.ResolvedWorkingDir != bound {
		t.Errorf("resolved_working_dir = %q, want the inherited binding %q", out.ResolvedWorkingDir, bound)
	}
	if len(*calls) != 1 {
		t.Fatalf("expected 1 spawn, got %d", len(*calls))
	}
	if !strings.Contains(strings.Join((*calls)[0], " "), "--working-dir "+bound) {
		t.Errorf("argv missing inherited --working-dir %q: %v", bound, (*calls)[0])
	}
}

// TestDispatchStage_UnboundRunOverHTTPStillRefuses (C1): a run whose working_dir
// is "" (the legacy pre-change row), called with the parameter omitted over
// HTTP, is refused naming working_dir AND the spawn seam is NEVER called — the
// counterfactual proving inheritance did not reintroduce the daemon-cwd
// fallback. Deleting the ladder's fall-through-to-resolveWorkingDir("") refusal
// turns it red.
func TestDispatchStage_UnboundRunOverHTTPStillRefuses(t *testing.T) {
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)
	r.httpTransport = true
	calls := captureAllArgv(t)

	runID := uuid.New()
	stageID := uuid.New()
	seedRunWorkingDir(fb, runID, "") // explicit empty binding — the unbound legacy row
	seedStageOfType(fb, runID, stageID, "implement", "awaiting_host_dispatch")

	_, out, err := r.dispatchStage(context.Background(), nil, DispatchStageInput{
		RunID: runID.String(), Workflow: "feature_change", Stage: "implement",
		GitHubRepo: "x/y", PushAndOpenPR: boolPtr(false),
		// working_dir omitted AND the run is unbound.
	})
	if err == nil {
		t.Fatal("expected a refusal for an omitted working_dir on an unbound run over HTTP")
	}
	if !strings.Contains(err.Error(), "working_dir") {
		t.Errorf("error should name working_dir; got %v", err)
	}
	if len(*calls) != 0 {
		t.Errorf("spawn seam called despite the refusal: %v", *calls)
	}
	if n := fb.hostDispatchCalledByID[stageID]; n != 0 {
		t.Errorf("host-dispatch marker called %d times, want 0 (refusal commits no state)", n)
	}
	if out.LogPath != "" {
		t.Errorf("log_path = %q, want empty (no spawn)", out.LogPath)
	}
}

// TestDispatchStage_PollIntervalStaysAtFloor pins the deliberate call-site
// decision behind E48.62 / #2489: the spawn path does NOT hold the run row, so
// it passes a zero prediction and the derivation takes its elapsed branch. A
// freshly dispatched stage has ~0 elapsed, so the advertised cadence is the
// floor — byte-identical to pre-#2489 — even when the run itself carries a
// large prediction. The operator's NEXT get_run_status poll (which does hold
// the run row) is what carries the derived value.
//
// Seeded BY CONSTRUCTION: the run row is stamped with 115 predicted minutes, so
// a call site that wrongly reached for it would advertise the 900s ceiling here
// and fail.
func TestDispatchStage_PollIntervalStaysAtFloor(t *testing.T) {
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)
	withFakeRunner(t, "true")

	runID := uuid.New()
	stageID := uuid.New()
	fb.getRunByID[runID] = Run{
		ID: runID.String(), Repo: "x/y", State: "running",
		PredictedRuntimeMinutes: 115,
	}
	seedStageOfType(fb, runID, stageID, "implement", "pending")

	_, out, err := r.dispatchStage(context.Background(), nil, DispatchStageInput{
		RunID:      runID.String(),
		Workflow:   "feature_change",
		Stage:      "implement",
		GitHubRepo: "x/y",
	})
	if err != nil {
		t.Fatalf("dispatchStage: %v", err)
	}
	if out.StageWaitStatus == nil {
		t.Fatal("StageWaitStatus is nil")
	}
	if out.StageWaitStatus.PollIntervalSeconds != suggestedStageWaitPollIntervalSeconds {
		t.Errorf("PollIntervalSeconds = %d, want %d (the spawn path derives from a zero prediction by design)",
			out.StageWaitStatus.PollIntervalSeconds, suggestedStageWaitPollIntervalSeconds)
	}
}

// noPRGuardBackend is the wire-level fixture for the #2691 call-site tests. It
// serves a run (decomposed or standalone, per decomposedFrom) plus one pending
// implement stage, and COUNTS every mutating POST it receives — the
// auto-drive-attribution row and the host-dispatch marker are the two state
// commits the guard must precede, so counting POSTs at the wire proves "no
// state committed" directly rather than by inspecting a fake's fields.
func noPRGuardBackend(t *testing.T, runID, stageID uuid.UUID, decomposedFrom *string) (*httptest.Server, *int) {
	t.Helper()
	var posts int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/host-dispatch"):
			posts++
			_ = json.NewEncoder(w).Encode(HostDispatchResult{Transitioned: true, StageState: "dispatched"})
		case r.Method == http.MethodPost:
			posts++
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
		case strings.HasSuffix(r.URL.Path, "/stages"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []Stage{{ID: stageID.String(), RunID: runID.String(), Type: "implement", State: "pending"}},
			})
		default:
			// GET /v0/runs/{id}: read by guardHostDispatch, the working_dir
			// resolver and guardNoPRImplement.
			_ = json.NewEncoder(w).Encode(Run{
				ID: runID.String(), Repo: "x/y", State: "running", DecomposedFrom: decomposedFrom,
				DefaultBranch: "main",
			})
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &posts
}

// countingSpawnSeam swaps dispatchSpawnDetached for a counting stub (and stubs
// the binary lookup that precedes it), so a test can assert the refusal spawned
// NOTHING through the seam itself rather than by observing processes.
func countingSpawnSeam(t *testing.T) *int {
	t.Helper()
	var spawns int
	savedSpawn := dispatchSpawnDetached
	dispatchSpawnDetached = func(_ string, _, _ []string, _, _ string, _ detachedFailureReporter, _ detachedStageStateProbe) (string, error) {
		spawns++
		return "/dev/null", nil
	}
	savedLook := runStageLookPath
	runStageLookPath = func(_ string) (string, error) { return "/fake/fishhawk-runner", nil }
	t.Cleanup(func() {
		dispatchSpawnDetached = savedSpawn
		runStageLookPath = savedLook
	})
	return &spawns
}

// TestDispatchStage_RefusesNoPROnDecomposedChild is the #2691 done-means at the
// dispatch verb: a decomposition child dispatched with push_and_open_pr=false
// is refused, NO runner is spawned (proven through the dispatchSpawnDetached
// seam, not by observing processes), and the refusal commits NO state — neither
// the auto-drive attribution row nor the host-dispatch marker POSTs.
func TestDispatchStage_RefusesNoPROnDecomposedChild(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()
	parent := uuid.New().String()
	srv, posts := noPRGuardBackend(t, runID, stageID, &parent)
	spawns := countingSpawnSeam(t)

	r := &runResolver{
		api:    newAPIClient(config{backendURL: srv.URL, apiToken: "tok-test"}),
		getenv: func(string) string { return "" },
	}

	_, _, err := r.dispatchStage(context.Background(), nil, DispatchStageInput{
		RunID: runID.String(), Workflow: "feature_change", Stage: "implement",
		GitHubRepo: "x/y", WorkingDir: t.TempDir(), PushAndOpenPR: boolPtr(false),
	})
	// t.Error, NOT t.Fatal: the load-bearing assertions here are the STATE ones
	// below (no spawn, no committed state), and a Fatal would short-circuit them
	// out of the counterfactual RED — leaving the deletion evidenced only by the
	// error identity, the trap the counterfactual discipline warns about.
	if err == nil {
		t.Error("expected a refusal for a decomposition child dispatched with push_and_open_pr=false")
	} else if !strings.Contains(err.Error(), "fishhawk_run_children") {
		t.Errorf("refusal must name the remedy verb: %v", err)
	}
	if *spawns != 0 {
		t.Errorf("detached spawns = %d, want 0 — the refusal must spawn no runner at all", *spawns)
	}
	if *posts != 0 {
		t.Errorf("mutating POSTs = %d, want 0 — the refusal must commit no state (no auto-drive act, no host-dispatch marker)", *posts)
	}
}

// TestDispatchStage_AdmitsNoPROnStandaloneRun is the E22.8/#406 pin at the same
// call site: the guard is scoped to decomposition children, so a STANDALONE run
// dispatched with push_and_open_pr=false still spawns.
func TestDispatchStage_AdmitsNoPROnStandaloneRun(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()
	srv, _ := noPRGuardBackend(t, runID, stageID, nil)
	spawns := countingSpawnSeam(t)

	r := &runResolver{
		api:    newAPIClient(config{backendURL: srv.URL, apiToken: "tok-test"}),
		getenv: func(string) string { return "" },
	}

	if _, _, err := r.dispatchStage(context.Background(), nil, DispatchStageInput{
		RunID: runID.String(), Workflow: "feature_change", Stage: "implement",
		GitHubRepo: "x/y", WorkingDir: t.TempDir(), PushAndOpenPR: boolPtr(false),
	}); err != nil {
		t.Fatalf("a standalone --no-pr dispatch must be admitted: %v", err)
	}
	if *spawns != 1 {
		t.Errorf("detached spawns = %d, want 1 — the commit-yourself flow must keep working", *spawns)
	}
}

// TestDispatchStage_NoPRRunnerRefusal_SettlesCategoryC is the #2691 approval
// condition 4 evidence: the runner's L1 refusal SETTLES the stage rather than
// stranding it.
//
// The two halves of that claim are proven by two tests joined on the reason
// string. The runner half
// (TestRun_ImplementStage_NoPR_RefusesSharedBranchPushPaths) proves the real
// runner emits exactly {"event":"runner_failed","reason":
// "no_pr_unsupported_push_path",...} and exits non-zero before invoking the
// agent. THIS test proves that exact line, produced by a real detached child
// through the real spawn path, drives the #1747 reaper to a TERMINAL category-C
// failure report — so the refusal lands the stage `failed`, not `running`.
//
// The fix-up case is the one modelled here deliberately: the MCP guard cannot
// see fix-up status, so a fix-up --no-pr dispatch is ADMITTED at L2 and refused
// at L1 — the exact path this settle claim has to cover.
func TestDispatchStage_NoPRRunnerRefusal_SettlesCategoryC(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()

	gotCh := make(chan reapFailureRequest, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/host-dispatch"):
			_ = json.NewEncoder(w).Encode(HostDispatchResult{Transitioned: true, StageState: "dispatched"})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/reap-failure"):
			var b reapFailureRequest
			_ = json.NewDecoder(r.Body).Decode(&b)
			gotCh <- b
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"transitioned":true,"stage_state":"failed"}`))
		case strings.HasSuffix(r.URL.Path, "/stages"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []Stage{{ID: stageID.String(), RunID: runID.String(), Type: "implement", State: "pending"}},
			})
		default:
			// A STANDALONE run: the L2 guard admits, exactly as it does for the
			// fix-up dispatch this models (fix-up status is invisible pre-spawn).
			_ = json.NewEncoder(w).Encode(Run{ID: runID.String(), Repo: "x/y", State: "running", DefaultBranch: "main"})
		}
	}))
	defer srv.Close()

	r := &runResolver{
		api:    newAPIClient(config{backendURL: srv.URL, apiToken: "tok-test"}),
		getenv: func(string) string { return "" },
	}

	// The runner's L1 refusal, byte-for-byte as main.go emits it.
	withFakeRunner(t, `echo '{"event":"runner_failed","reason":"no_pr_unsupported_push_path","detail":"stage is a fix-up pass"}'; exit 1`)

	if _, _, err := r.dispatchStage(context.Background(), nil, DispatchStageInput{
		RunID: runID.String(), Workflow: "feature_change", Stage: "implement",
		GitHubRepo: "x/y", PushAndOpenPR: boolPtr(false),
	}); err != nil {
		t.Fatalf("dispatchStage: %v", err)
	}

	select {
	case b := <-gotCh:
		if b.Category != "C" {
			t.Errorf("category = %q, want C (a terminal, named failure — not a strand)", b.Category)
		}
		if b.Reason != "no_pr_unsupported_push_path" {
			t.Errorf("reason = %q, want the runner's named refusal reason", b.Reason)
		}
		if b.ExitCode != 1 {
			t.Errorf("exit_code = %d, want 1", b.ExitCode)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the reaper never reported the L1 refusal — the stage would be STRANDED, not settled")
	}
}

// TestDispatchStage_PushAndOpenPRDescription_DescribesPerCaseBehavior is the
// done-means behavioral test for the user-facing text: the advertised
// push_and_open_pr description — the SAME jsonschema.For inference AddTool uses
// — must describe the REAL per-case behavior. The weight is on the POSITIVE
// assertions (each per-case claim the field now makes); the negative check is a
// backstop only, since byte-level phrasing checks are brittle to benign
// rewording. Also pins the base_branch correction: the flag applies regardless
// of push_and_open_pr.
func TestDispatchStage_PushAndOpenPRDescription_DescribesPerCaseBehavior(t *testing.T) {
	schema, err := jsonschema.For[DispatchStageInput](nil)
	if err != nil {
		t.Fatalf("infer DispatchStageInput schema: %v", err)
	}
	assertPushAndOpenPRDescription(t, "fishhawk_dispatch_stage", schema)
}

// assertPushAndOpenPRDescription is shared by the dispatch_stage and run_stage
// description pins: both verbs expose the identical flag and reach the identical
// runner path, so both descriptions must make the same per-case claims.
func assertPushAndOpenPRDescription(t *testing.T, tool string, schema *jsonschema.Schema) {
	t.Helper()
	prop, ok := schema.Properties["push_and_open_pr"]
	if !ok {
		t.Fatalf("%s schema has no push_and_open_pr property", tool)
	}
	desc := prop.Description
	// POSITIVE assertions — one per per-case claim the field guards.
	for _, want := range []struct{ claim, substr string }{
		{"the standalone flow is still supported", "STANDALONE"},
		{"the standalone flow is still supported", "supported"},
		{"the standalone flow leaves the work in the tree", "working tree"},
		{"a decomposition child is refused", "DECOMPOSITION CHILD"},
		{"a fix-up is refused", "FIX-UP"},
		{"the refusal is named as such", "REFUSED"},
		{"the child remedy verb is named", "fishhawk_run_children"},
		{"the fix-up remedy is named", "re-dispatch without push_and_open_pr=false"},
	} {
		if !strings.Contains(desc, want.substr) {
			t.Errorf("%s push_and_open_pr description must state %s (missing %q):\n%s", tool, want.claim, want.substr, desc)
		}
	}
	// NEGATIVE backstop: the description must never claim the flag discards an
	// implement result — it does not, on any path.
	for _, forbidden := range []string{"discard", "throw away"} {
		if strings.Contains(strings.ToLower(desc), forbidden) {
			t.Errorf("%s push_and_open_pr description must not claim the flag %qs an implement result:\n%s", tool, forbidden, desc)
		}
	}
	// base_branch correction: it is NOT a no-op under push_and_open_pr=false.
	base, ok := schema.Properties["base_branch"]
	if !ok {
		t.Fatalf("%s schema has no base_branch property", tool)
	}
	if strings.Contains(base.Description, "no effect when push_and_open_pr is false") {
		t.Errorf("%s base_branch description still claims no effect under push_and_open_pr=false, which is wrong (--base-branch and --check-base-ref are passed unconditionally):\n%s", tool, base.Description)
	}
}

// --- runner self-host bootstrap advisory (E64.5 / #3086), verb boundary ---

// TestDispatchStage_RunnerScope_SurfacesBootstrapWarning drives the real
// dispatchStage handler end to end (fake backend -> guard -> DispatchStageOutput)
// with the detached spawn stubbed, asserting BOTH that the advisory string
// reaches DispatchStageOutput.Warnings AND that the dispatch still succeeds (a
// resolved stage_id returned, the spawn seam invoked) — so the advisory is
// proven non-blocking at the verb boundary. scope.files spans the guard, this
// verb, and the operator-visible tool output, so the per-layer guard unit is not
// sufficient.
func TestDispatchStage_RunnerScope_SurfacesBootstrapWarning(t *testing.T) {
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)
	withStubbedDispatchSpawn(t)

	runID := uuid.New()
	planScopeForRun(fb, runID, "runner/internal/agent/claudecode/claudecode.go")

	_, out, err := r.dispatchStage(context.Background(), nil, DispatchStageInput{
		RunID:      runID.String(),
		Workflow:   "feature_change",
		Stage:      "implement",
		GitHubRepo: "x/y",
	})
	if err != nil {
		t.Fatalf("the self-host advisory must NOT block a dispatch: %v", err)
	}
	if out.StageID == "" {
		t.Error("dispatch must still succeed with a resolved stage_id")
	}
	if out.LogPath != "/dev/null" {
		t.Errorf("the spawn seam must have been invoked (LogPath=%q, want /dev/null)", out.LogPath)
	}
	found := false
	for _, w := range out.Warnings {
		if strings.Contains(w, "runner/README.md") && strings.Contains(w, "fix-up budget") {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("advisory not surfaced in DispatchStageOutput.Warnings: %v", out.Warnings)
	}
}

// --- (E68.43 / #3321) auto_preview: verb -> gate -> spawn-env -------------

// autoPreviewSpawnCapture substitutes the detached-spawn seam and records every
// (binary, argv, env) it is handed WITHOUT launching a runner or a reaper. It
// returns the recorder; calls is the invocation count, so a test can assert the
// seam was NEVER reached.
type autoPreviewSpawnCapture struct {
	calls int
	envs  [][]string
}

func captureAutoPreviewSpawn(t *testing.T) *autoPreviewSpawnCapture {
	t.Helper()
	cap := &autoPreviewSpawnCapture{}
	saved := dispatchSpawnDetached
	dispatchSpawnDetached = func(binary string, argv, env []string, runID, stageID string, report detachedFailureReporter, probe detachedStageStateProbe) (string, error) {
		cap.calls++
		cap.envs = append(cap.envs, append([]string(nil), env...))
		return "/dev/null", nil
	}
	t.Cleanup(func() { dispatchSpawnDetached = saved })
	return cap
}

// envValue reads the LAST occurrence of key in an exec-style env slice, which is
// the value the OS resolves when a key appears more than once.
func envValue(env []string, key string) (string, bool) {
	val, found := "", false
	for _, kv := range env {
		if strings.HasPrefix(kv, key+"=") {
			val, found = strings.TrimPrefix(kv, key+"="), true
		}
	}
	return val, found
}

// autoPreviewStaleTargetFake returns a fake backend serving a needs_target
// acceptance admission against a REACHABLE target that serves a STALE git_sha.
// That is the input that REFUSES without the preview-cmd proceed branch, so a
// spawned handle here cannot be explained by anything but the branch under test.
func autoPreviewStaleTargetFake(t *testing.T) (*dispatchAutoDriveFake, *httptest.Server) {
	t.Helper()
	return autoPreviewTargetFake(t, "9f2c1ab")
}

// autoPreviewTargetFake is autoPreviewStaleTargetFake with the served git_sha
// chosen by the caller (probeExpectedSHA makes the probe verify).
func autoPreviewTargetFake(t *testing.T, servedSHA string) (*dispatchAutoDriveFake, *httptest.Server) {
	t.Helper()
	origAttempts := acceptanceQuickProbeAttempts
	acceptanceQuickProbeAttempts = 1
	t.Cleanup(func() { acceptanceQuickProbeAttempts = origAttempts })

	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"git_sha":"` + servedSHA + `"}`))
	}))
	t.Cleanup(target.Close)

	f := &dispatchAutoDriveFake{
		runID: uuid.New(), stageID: uuid.New(), stageType: "acceptance",
		admissionNeedsTarget:     true,
		admissionTargetHosts:     []string{hostOf(target.URL)},
		admissionExpectedHeadSHA: probeExpectedSHA,
	}
	srv := httptest.NewServer(f.handler())
	t.Cleanup(srv.Close)
	return f, srv
}

// TestDispatchStage_DeclaredProvisionerSpawnsWithoutInjection (#3796): a
// declared and registered provisioner proceeds against a stale REACHABLE
// target (which refuses without the proceed branch), and the spawn env is
// exactly os.Environ() plus the token: no FISHHAWK_ACCEPTANCE_PREVIEW_* entry
// is appended. The registry variable rides os.Environ().
func TestDispatchStage_DeclaredProvisionerSpawnsWithoutInjection(t *testing.T) {
	t.Setenv("FISHHAWK_ACCEPTANCE_PROVISIONER_SANDBOX_CMD", "SENTINEL-up")
	t.Setenv(acceptancePreviewCmdEnv, "")
	t.Setenv("FISHHAWK_ACCEPTANCE_PREVIEW_TEARDOWN_CMD", "")
	f, srv := autoPreviewStaleTargetFake(t)
	f.acceptanceProvisioner = "sandbox"
	r := &runResolver{api: newAPIClient(config{backendURL: srv.URL, apiToken: "tok"}), getenv: os.Getenv}
	cap := captureAutoPreviewSpawn(t)

	_, out, err := r.dispatchStage(context.Background(), nil, DispatchStageInput{
		RunID: f.runID.String(), Workflow: "feature_change", Stage: "acceptance",
		GitHubRepo: "x/y", WorkingDir: t.TempDir(), PushAndOpenPR: boolPtr(false),
		RunnerBinary: "/fake/fishhawk-runner", AutoPreview: true,
	})
	if err != nil {
		t.Fatalf("dispatchStage: %v", err)
	}
	if out.NeedsTarget != nil {
		t.Fatalf("NeedsTarget = %+v, want a spawned handle", out.NeedsTarget)
	}
	if cap.calls != 1 {
		t.Fatalf("spawn seam invoked %d times, want 1", cap.calls)
	}
	want := append(os.Environ(), "FISHHAWK_API_TOKEN=tok")
	if !reflect.DeepEqual(cap.envs[0], want) {
		t.Errorf("spawn env differs from os.Environ()+token:\n got %v\nwant %v", cap.envs[0], want)
	}
	joined := strings.Join(out.Warnings, "\n")
	if strings.Contains(joined, "SENTINEL") {
		t.Errorf("warnings carry command text: %q", joined)
	}
}

// TestDispatchStage_AutoPreviewUndeclaredRefusesPreviewUnconfigured (#4659):
// an undeclared stage under auto_preview with no legacy variable refuses
// preview_unconfigured. The target serves the EXPECTED sha, so without the
// control the probe verifies and the stage spawns. Committed state is read
// after the call: no record-act, no marker, no spawn.
func TestDispatchStage_AutoPreviewUndeclaredRefusesPreviewUnconfigured(t *testing.T) {
	f, srv := autoPreviewTargetFake(t, probeExpectedSHA)
	r := &runResolver{api: newAPIClient(config{backendURL: srv.URL, apiToken: "tok"}), getenv: func(string) string { return "" }}
	cap := captureAutoPreviewSpawn(t)

	_, out, err := r.dispatchStage(context.Background(), nil, DispatchStageInput{
		RunID: f.runID.String(), Workflow: "feature_change", Stage: "acceptance",
		GitHubRepo: "x/y", WorkingDir: t.TempDir(), PushAndOpenPR: boolPtr(false),
		RunnerBinary: "/fake/fishhawk-runner", AutoPreview: true,
	})
	if err != nil {
		t.Fatalf("dispatchStage: %v", err)
	}
	if out.NeedsTarget == nil || out.NeedsTarget.Code != acceptancePreviewUnconfiguredCode {
		t.Fatalf("NeedsTarget = %+v, want Code %s", out.NeedsTarget, acceptancePreviewUnconfiguredCode)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.actCalledN != 0 || f.hostDispatchCalledN != 0 {
		t.Errorf("record-act calls = %d, marker calls = %d, want 0 and 0", f.actCalledN, f.hostDispatchCalledN)
	}
	if cap.calls != 0 {
		t.Errorf("spawn seam invoked %d times, want 0", cap.calls)
	}
}

// TestDispatchStage_ProvisionerUnregisteredRefuses: a declared provisioner
// whose _CMD variable is unset refuses acceptance_provisioner_unregistered
// even without auto_preview, with no marker and no spawn.
func TestDispatchStage_ProvisionerUnregisteredRefuses(t *testing.T) {
	f, srv := autoPreviewTargetFake(t, probeExpectedSHA)
	f.acceptanceProvisioner = "sandbox"
	r := &runResolver{api: newAPIClient(config{backendURL: srv.URL, apiToken: "tok"}), getenv: func(string) string { return "" }}
	cap := captureAutoPreviewSpawn(t)

	_, out, err := r.dispatchStage(context.Background(), nil, DispatchStageInput{
		RunID: f.runID.String(), Workflow: "feature_change", Stage: "acceptance",
		GitHubRepo: "x/y", WorkingDir: t.TempDir(), PushAndOpenPR: boolPtr(false),
		RunnerBinary: "/fake/fishhawk-runner",
	})
	if err != nil {
		t.Fatalf("dispatchStage: %v", err)
	}
	if out.NeedsTarget == nil || out.NeedsTarget.Code != acceptanceProvisionerUnregisteredCode {
		t.Fatalf("NeedsTarget = %+v, want Code %s", out.NeedsTarget, acceptanceProvisionerUnregisteredCode)
	}
	if !strings.Contains(out.NeedsTarget.Detail, "FISHHAWK_ACCEPTANCE_PROVISIONER_SANDBOX_CMD") {
		t.Errorf("detail = %q, want the variable named", out.NeedsTarget.Detail)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.hostDispatchCalledN != 0 || cap.calls != 0 {
		t.Errorf("marker calls = %d, spawns = %d, want 0 and 0", f.hostDispatchCalledN, cap.calls)
	}
}

// TestDispatchStage_AutoPreviewTextIsToolNeutral: the AutoPreview jsonschema
// tag and the tool description name target.provisioner and
// preview_unconfigured and no `scripts/dev` command.
func TestDispatchStage_AutoPreviewTextIsToolNeutral(t *testing.T) {
	f, _ := reflect.TypeOf(DispatchStageInput{}).FieldByName("AutoPreview")
	tag := f.Tag.Get("jsonschema")
	for _, txt := range []string{tag, dispatchStageToolDescriptionForTest()} {
		if strings.Contains(txt, "scripts/dev preview") {
			t.Errorf("text names scripts/dev preview: %q", txt)
		}
		if !strings.Contains(txt, "target.provision takes precedence") || !strings.Contains(txt, "target.provisioner") || !strings.Contains(txt, "preview_unconfigured") {
			t.Errorf("update dispatch_stage.go AutoPreview and tool description for spec precedence and legacy preview refusals: %q", txt)
		}
	}
}

// TestDispatchStage_AutoPreviewInertOnImplementStage is #3321 failure mode (d):
// the `in.Stage == "acceptance"` conjunct confines the flag. An implement
// dispatch with auto_preview:true injects NOTHING. Deleting the conjunct
// reddens it.
func TestDispatchStage_AutoPreviewInertOnImplementStage(t *testing.T) {
	f := &dispatchAutoDriveFake{runID: uuid.New(), stageID: uuid.New()} // implement
	srv := httptest.NewServer(f.handler())
	defer srv.Close()
	r := &runResolver{
		api:    newAPIClient(config{backendURL: srv.URL, apiToken: "tok"}),
		getenv: func(string) string { return "" },
	}
	cap := captureAutoPreviewSpawn(t)

	if _, _, err := r.dispatchStage(context.Background(), nil, DispatchStageInput{
		RunID: f.runID.String(), Workflow: "feature_change", Stage: "implement",
		GitHubRepo: "x/y", WorkingDir: t.TempDir(), PushAndOpenPR: boolPtr(false),
		RunnerBinary: "/fake/fishhawk-runner",
		AutoPreview:  true,
	}); err != nil {
		t.Fatalf("dispatchStage: %v", err)
	}
	if cap.calls != 1 {
		t.Fatalf("spawn seam invoked %d times, want exactly 1", cap.calls)
	}
	if got, found := envValue(cap.envs[0], acceptancePreviewCmdEnv); found {
		t.Errorf("%s = %q injected on an IMPLEMENT dispatch; auto_preview must be inert outside the acceptance stage",
			acceptancePreviewCmdEnv, got)
	}
	if got, found := envValue(cap.envs[0], "FISHHAWK_ACCEPTANCE_PREVIEW_TEARDOWN_CMD"); found {
		t.Errorf("%s = %q injected on an IMPLEMENT dispatch; auto_preview must be inert outside the acceptance stage",
			"FISHHAWK_ACCEPTANCE_PREVIEW_TEARDOWN_CMD", got)
	}
}

// TestDispatchStage_AutoPreviewPassesOperatorEnvThroughUnchanged pins that an
// operator-set FISHHAWK_ACCEPTANCE_PREVIEW_CMD wins: the value the runner
// resolves is the operator's, never overwritten by the built-in default, even
// with auto_preview:true. The assertion reads the LAST occurrence, which is what
// the OS resolves — so an appended default that shadowed the operator's value
// would be caught rather than hidden by an earlier matching entry.
func TestDispatchStage_AutoPreviewPassesOperatorEnvThroughUnchanged(t *testing.T) {
	const operatorCmd = "make preview-target"
	f, srv := autoPreviewStaleTargetFake(t)
	r := &runResolver{
		api: newAPIClient(config{backendURL: srv.URL, apiToken: "tok"}),
		getenv: func(k string) string {
			if k == acceptancePreviewCmdEnv {
				return operatorCmd
			}
			return ""
		},
	}
	cap := captureAutoPreviewSpawn(t)
	// os.Environ() is what the verb builds the spawn env from, so the operator's
	// value must genuinely be there for the pass-through claim to be observable.
	t.Setenv(acceptancePreviewCmdEnv, operatorCmd)

	_, out, err := r.dispatchStage(context.Background(), nil, DispatchStageInput{
		RunID: f.runID.String(), Workflow: "feature_change", Stage: "acceptance",
		GitHubRepo: "x/y", WorkingDir: t.TempDir(), PushAndOpenPR: boolPtr(false),
		RunnerBinary: "/fake/fishhawk-runner",
		AutoPreview:  true,
	})
	if err != nil {
		t.Fatalf("dispatchStage: %v", err)
	}
	if out.NeedsTarget != nil {
		t.Fatalf("NeedsTarget = %+v, want the proceed branch", out.NeedsTarget)
	}
	if cap.calls != 1 {
		t.Fatalf("spawn seam invoked %d times, want exactly 1", cap.calls)
	}
	got, found := envValue(cap.envs[0], acceptancePreviewCmdEnv)
	if !found {
		t.Fatalf("spawn env carries no %s", acceptancePreviewCmdEnv)
	}
	if got != operatorCmd {
		t.Errorf("%s = %q, want the OPERATOR value %q — auto_preview must never overwrite it", acceptancePreviewCmdEnv, got, operatorCmd)
	}
}

// TestDispatchStage_AutoPreviewCannotReachNonLocalRunnerKind is the behavioural
// pin for the local-only-by-construction finding (#3321 constraint item 2,
// failure mode (e)). A run LOCKED to runner_kind=github_actions draws
// guardHostDispatch's refusal BEFORE any spawn, so the spawn seam is NEVER
// invoked and no FISHHAWK_ACCEPTANCE_PREVIEW_CMD can reach a non-local channel.
//
// This is the regression alarm the "no runner_kind conjunct needed" conclusion
// rests on: if a future change adds a remote-dispatch branch to this verb, the
// seam-call count goes non-zero and this test goes red.
func TestDispatchStage_AutoPreviewCannotReachNonLocalRunnerKind(t *testing.T) {
	f, srv := autoPreviewStaleTargetFake(t)
	f.runnerKind = "github_actions"
	f.runnerKindResolved = true
	r := &runResolver{
		api:    newAPIClient(config{backendURL: srv.URL, apiToken: "tok"}),
		getenv: func(string) string { return "" },
	}
	cap := captureAutoPreviewSpawn(t)

	_, _, err := r.dispatchStage(context.Background(), nil, DispatchStageInput{
		RunID: f.runID.String(), Workflow: "feature_change", Stage: "acceptance",
		GitHubRepo: "x/y", WorkingDir: t.TempDir(), PushAndOpenPR: boolPtr(false),
		RunnerBinary: "/fake/fishhawk-runner",
		AutoPreview:  true,
	})
	// t.Error (not t.Fatal) so the SEAM-COUNT assertion below still runs when the
	// refusal is missing: the load-bearing claim is that nothing spawned, and a
	// Fatal here would hide whether it did.
	if err == nil {
		t.Error("dispatchStage returned nil error; want the guardHostDispatch refusal against a github_actions-locked run")
	} else if !strings.Contains(err.Error(), "github_actions") {
		t.Errorf("error = %v, want it to name the locked kind", err)
	}
	if cap.calls != 0 {
		t.Errorf("spawn seam invoked %d times, want 0 — no env injection may reach a non-local channel", cap.calls)
	}
	for _, env := range cap.envs {
		if got, found := envValue(env, acceptancePreviewCmdEnv); found {
			t.Errorf("%s = %q reached a spawn on a NON-LOCAL-locked run", acceptancePreviewCmdEnv, got)
		}
	}
}

// TestDispatchStage_NoAutoPreviewStillParksAtNeedsTarget is the control for the
// two tests above: the SAME stale reachable target WITHOUT auto_preview still
// refuses, with the refusal now naming the concrete bring-up command. Without
// this, a spawned handle in the auto_preview tests could be explained by the
// fixture no longer refusing at all.
func TestDispatchStage_NoAutoPreviewStillParksAtNeedsTarget(t *testing.T) {
	f, srv := autoPreviewStaleTargetFake(t)
	r := &runResolver{
		api:    newAPIClient(config{backendURL: srv.URL, apiToken: "tok"}),
		getenv: func(string) string { return "" },
	}
	cap := captureAutoPreviewSpawn(t)

	_, out, err := r.dispatchStage(context.Background(), nil, DispatchStageInput{
		RunID: f.runID.String(), Workflow: "feature_change", Stage: "acceptance",
		GitHubRepo: "x/y", WorkingDir: "/repo", PushAndOpenPR: boolPtr(false),
		RunnerBinary: "/fake/fishhawk-runner",
		// AutoPreview omitted -> false
	})
	if err != nil {
		t.Fatalf("dispatchStage: %v", err)
	}
	if out.NeedsTarget == nil {
		t.Fatal("NeedsTarget = nil, want the stale-target park without auto_preview")
	}
	if cap.calls != 0 {
		t.Errorf("spawn seam invoked %d times, want 0 on a needs_target park", cap.calls)
	}
	if out.NeedsTarget.PreviewAction == nil {
		t.Fatal("PreviewAction = nil, want the park to name the bring-up step")
	}
	if out.NeedsTarget.Code != "" {
		t.Errorf("Code = %q, want none on a stale park", out.NeedsTarget.Code)
	}
	if _, ok := out.NeedsTarget.PreviewAction.Params["command"]; ok {
		t.Errorf("PreviewAction carries a command param: %v", out.NeedsTarget.PreviewAction.Params)
	}
	if got := out.NeedsTarget.PreviewAction.Params["expected_head_sha"]; got != probeExpectedSHA {
		t.Errorf("preview expected_head_sha = %q, want %q", got, probeExpectedSHA)
	}
	if got := out.NeedsTarget.PreviewAction.Params["working_dir"]; got != "/repo" {
		t.Errorf("preview working_dir = %q, want the dispatch working dir", got)
	}
}

// --- forge target (E45.46 / #3463) -------------------------------------------

// TestDispatchStage_GitLab_ArgvMatchesRunStage: for the SAME gitlab-run input
// (github_repo omitted → the run row's path_with_namespace), the detached
// dispatch argv is byte-identical to fishhawk_run_stage's and carries the two
// gitlab flags — the shared composeRunnerArgv + resolveRunForgeTarget path.
func TestDispatchStage_GitLab_ArgvMatchesRunStage(t *testing.T) {
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)
	calls := captureAllArgv(t)
	withFakeGitRemote(t, "git@gitlab.example.com:acme/platform/widgets.git", nil) // github.com-only detector would refuse

	runID := uuid.New()
	stageID := uuid.New()
	seedStageOfType(fb, runID, stageID, "implement", "pending")
	seedGitLabRun(fb, runID, "acme/platform/widgets", "https://gitlab.example.com")

	// A gitlab run reports forge_unsupported, so base_branch is passed (#4758).
	if _, _, err := r.dispatchStage(context.Background(), nil, DispatchStageInput{
		RunID: runID.String(), Workflow: "feature_change", Stage: "implement", WorkingDir: "/tmp/checkout",
		BaseBranch: "main",
	}); err != nil {
		t.Fatalf("dispatchStage: %v", err)
	}
	// The detached spawn flips the stage to dispatched; re-park it so the
	// blocking verb's sibling guard admits the second spawn.
	seedStageOfType(fb, runID, stageID, "implement", "pending")
	if _, _, err := r.runStage(context.Background(), nil, RunStageInput{
		RunID: runID.String(), Workflow: "feature_change", Stage: "implement", WorkingDir: "/tmp/checkout",
		BaseBranch: "main",
	}); err != nil {
		t.Fatalf("runStage: %v", err)
	}
	if len(*calls) != 2 {
		t.Fatalf("expected 2 spawn invocations (dispatch + run_stage), got %d", len(*calls))
	}
	dispatchArgv, runStageArgv := (*calls)[0], (*calls)[1]
	if strings.Join(dispatchArgv, "\x00") != strings.Join(runStageArgv, "\x00") {
		t.Errorf("dispatch argv != run_stage argv\n dispatch: %v\n run_stage: %v", dispatchArgv, runStageArgv)
	}
	if !argvHasPair(dispatchArgv, "--github-repo", "acme/platform/widgets") {
		t.Errorf("dispatch argv should default --github-repo from the run row: %v", dispatchArgv)
	}
	if !argvHasPair(dispatchArgv, "--forge", "gitlab") || !argvHasPair(dispatchArgv, "--gitlab-base-url", "https://gitlab.example.com") {
		t.Errorf("dispatch argv should carry the gitlab forge flags: %v", dispatchArgv)
	}
}

// TestDispatchStage_ForgeTarget_ReadViaSingleRunGet: the detached spawn carried
// the base URL the fake serves ONLY on GET /v0/runs/{id}; the list route was
// never read. Counterfactual: derive the target from a list read and this goes
// RED on the base-URL refusal.
func TestDispatchStage_ForgeTarget_ReadViaSingleRunGet(t *testing.T) {
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)
	calls := captureAllArgv(t)

	runID := uuid.New()
	stageID := uuid.New()
	seedStageOfType(fb, runID, stageID, "implement", "pending")
	seedGitLabRun(fb, runID, "acme/widgets", "https://gitlab.example.com")
	fb.mu.Lock()
	fb.listResp = listRunsResult{Items: []Run{fb.getRunByID[runID]}}
	fb.mu.Unlock()

	if _, _, err := r.dispatchStage(context.Background(), nil, DispatchStageInput{
		RunID: runID.String(), Workflow: "feature_change", Stage: "implement",
		WorkingDir: "/tmp/checkout", GitHubRepo: "acme/widgets", BaseBranch: "main",
	}); err != nil {
		t.Fatalf("dispatchStage: %v", err)
	}
	if len(*calls) != 1 || !argvHasPair((*calls)[0], "--gitlab-base-url", "https://gitlab.example.com") {
		t.Fatalf("spawn did not carry the single-run-route base URL: %v", *calls)
	}
	fb.mu.Lock()
	gets, lists := fb.getRunCalledByID[runID], fb.listRunCalls
	fb.mu.Unlock()
	if gets < 1 || lists != 0 {
		t.Fatalf("single-run GETs = %d, list GETs = %d; the forge target must come from the single-run route only", gets, lists)
	}
}

// TestDispatchStage_GitLabRun_NoBaseURL_RefusesBeforeMarker: the detached
// verb's parity refusal — no marker POST, no record-act, no spawn.
func TestDispatchStage_GitLabRun_NoBaseURL_RefusesBeforeMarker(t *testing.T) {
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)
	calls := captureAllArgv(t)

	runID := uuid.New()
	stageID := uuid.New()
	seedStageOfType(fb, runID, stageID, "implement", "pending")
	seedGitLabRun(fb, runID, "acme/widgets", "")

	_, _, err := r.dispatchStage(context.Background(), nil, DispatchStageInput{
		RunID: runID.String(), Workflow: "feature_change", Stage: "implement",
		WorkingDir: "/tmp/checkout", GitHubRepo: "acme/widgets",
	})
	if err == nil || !strings.Contains(err.Error(), "forge_base_url") {
		t.Fatalf("expected the empty-base-URL refusal; got %v", err)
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

// --- local concurrency slots (#3964 / ADR-087) -------------------------------

// slotDispatchFake is a minimal backend for the concurrency-slot dispatch
// tests: GET run (unlocked), GET stages (one implement stage), the best-effort
// record-act, a host-dispatch marker answering markerStatus/markerBody, and a
// reap-failure endpoint recording each body.
type slotDispatchFake struct {
	mu           sync.Mutex
	runID        uuid.UUID
	stageID      uuid.UUID
	stageState   string
	markerStatus int
	markerBody   string
	reapStatus   int    // injected failure before processing
	beforeReport string // winner advances between admission and report
	noopReply    bool   // defensive wire case, even if the server normally returns 409
	held         bool
	markers      int
	reaps        []reapFailureRequest
}

func newSlotDispatchFake(t *testing.T, markerStatus int, markerBody string) (*slotDispatchFake, *runResolver) {
	t.Helper()
	f := &slotDispatchFake{runID: uuid.New(), stageID: uuid.New(), stageState: "awaiting_host_dispatch", markerStatus: markerStatus, markerBody: markerBody}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/host-dispatch"):
			f.markers++
			if f.markerStatus == http.StatusOK {
				var result HostDispatchResult
				_ = json.Unmarshal([]byte(f.markerBody), &result)
				f.held = result.Concurrency != nil
				f.stageState = "dispatched"
			}
			w.WriteHeader(f.markerStatus)
			_, _ = w.Write([]byte(f.markerBody))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/reap-failure"):
			var b reapFailureRequest
			_ = json.NewDecoder(r.Body).Decode(&b)
			f.reaps = append(f.reaps, b)
			if f.reapStatus != 0 {
				http.Error(w, "report unavailable", f.reapStatus)
				return
			}
			if f.beforeReport != "" {
				f.stageState = f.beforeReport
				f.held = f.stageState == "running"
			}
			if f.noopReply {
				_ = json.NewEncoder(w).Encode(ReapFailureResult{StageState: f.stageState})
				return
			}
			if b.ExpectedState != nil && *b.ExpectedState != f.stageState {
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(`{"error":{"code":"stage_state_precondition_failed","message":"stage advanced"}}`))
				return
			}
			f.held = false
			f.stageState = "failed"
			_, _ = w.Write([]byte(`{"transitioned":true,"stage_state":"failed"}`))
		case strings.HasSuffix(r.URL.Path, "/stages"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []Stage{{ID: f.stageID.String(), RunID: f.runID.String(), Type: "implement", State: f.stageState}},
			})
		default:
			_ = json.NewEncoder(w).Encode(Run{ID: f.runID.String(), Repo: "x/y", State: "running", DefaultBranch: "main"})
		}
	}))
	t.Cleanup(srv.Close)
	return f, &runResolver{
		api:    newAPIClient(config{backendURL: srv.URL, apiToken: "tok-test"}),
		getenv: func(string) string { return "" },
	}
}

func (f *slotDispatchFake) input() DispatchStageInput {
	return DispatchStageInput{
		RunID: f.runID.String(), StageID: f.stageID.String(), Workflow: "feature_change", Stage: "implement",
		WorkingDir: "/tmp/checkout", GitHubRepo: "x/y", PushAndOpenPR: boolPtr(false), RunnerBinary: "/fake/fishhawk-runner",
	}
}

// countingSpawn swaps the detached-spawn seam for a counter returning err.
func countingSpawn(t *testing.T, err error) *int {
	t.Helper()
	n := new(int)
	saved := dispatchSpawnDetached
	dispatchSpawnDetached = func(string, []string, []string, string, string, detachedFailureReporter, detachedStageStateProbe) (string, error) {
		*n++
		if err != nil {
			return "", err
		}
		return "/dev/null", nil
	}
	t.Cleanup(func() { dispatchSpawnDetached = saved })
	return n
}

const slotQueuedBody = `{"error":{"code":"concurrency_slot_queued","message":"queued","details":{"group":"local-implement:h1","limit":1,"position":2,"holders":[{"run_id":"11111111-1111-1111-1111-111111111111","stage_id":"22222222-2222-2222-2222-222222222222","since":"2026-10-05T00:00:00Z"}],"enqueued_at":"2026-10-05T00:01:00Z","contended":false,"queue_ttl_seconds":60,"poll_interval_seconds":5}}}`

// TestDispatchStage_QueuedReturnsAwaitingConcurrencySlotNoSpawn: a 409
// concurrency_slot_queued marker answer spawns NOTHING, starts this process's
// slot waiter with the queued episode, and returns the queue state plus a
// fishhawk_await_stage next step — not a tool error.
func TestDispatchStage_QueuedReturnsAwaitingConcurrencySlotNoSpawn(t *testing.T) {
	f, r := newSlotDispatchFake(t, http.StatusConflict, slotQueuedBody)
	r.api.hostLabel = fixedHostLabel("h1")
	runnerBin := "/old/fishhawk-runner"
	r.getenv = func(k string) string {
		if k == "FISHHAWK_RUNNER_BIN" {
			return runnerBin
		}
		return ""
	}
	spawns := countingSpawn(t, nil)
	var started []slotWaiterSpec
	saved := startSlotWaiter
	startSlotWaiter = func(spec slotWaiterSpec) (string, <-chan struct{}) {
		started = append(started, spec)
		return slotWaiterAlreadyWaiting, nil
	}
	t.Cleanup(func() { startSlotWaiter = saved })

	in := f.input()
	in.RunnerBinary = ""
	_, out, err := r.dispatchStage(context.Background(), nil, in)
	if err != nil {
		t.Fatalf("dispatchStage on a queued marker: %v (a queued dispatch is not a failure)", err)
	}
	if *spawns != 0 {
		t.Fatalf("spawns = %d, want 0 while queued", *spawns)
	}
	slot := out.ConcurrencySlot
	if slot == nil || slot.Status != concurrencyStatusAwaitingSlot || slot.Position != 2 || slot.Group != "local-implement:h1" ||
		slot.Waiter != slotWaiterAlreadyWaiting || len(slot.Holders) != 1 || slot.EnqueuedAt == nil {
		t.Fatalf("concurrency_slot = %+v, want the queued block with the waiter status", slot)
	}
	if out.LogPath != "" {
		t.Errorf("log_path = %q, want empty (no runner)", out.LogPath)
	}
	if out.NextStep == nil || out.NextStep.Action != "fishhawk_await_stage" || !strings.Contains(out.NextStep.Precondition, "QUEUED") {
		t.Fatalf("next_step = %+v, want fishhawk_await_stage naming the queue", out.NextStep)
	}
	if !strings.Contains(strings.Join(out.Warnings, "\n"), "NO runner was spawned") {
		t.Errorf("warnings = %q, want the no-spawn queue warning", out.Warnings)
	}
	if len(started) != 1 {
		t.Fatalf("waiter starts = %d, want 1", len(started))
	}
	spec := started[0]
	if spec.runID != f.runID || spec.stageID != f.stageID || len(spec.nonce) != 36 || spec.contended ||
		spec.jitter == nil || spec.spawn == nil || spec.prepare == nil {
		t.Fatalf("waiter spec = %+v, want the stage, a fresh admission nonce, the uncontended answer, the poll jitter and spawn inputs", spec)
	}
	if spec.verb != "fishhawk_dispatch_stage" || !strings.Contains(strings.Join(out.Warnings, "\n"), "re-invoke fishhawk_dispatch_stage") {
		t.Errorf("waiter verb = %q, warnings = %q; want fishhawk_dispatch_stage named as the recovery", spec.verb, out.Warnings)
	}
	// prepare REBUILDS the spawn inputs at admission: a runner binary changed
	// while queued is the one spawned.
	runnerBin = "/new/fishhawk-runner"
	got, perr := spec.prepare(nil)
	if perr != nil || got.binary != "/new/fishhawk-runner" || !strings.Contains(strings.Join(got.argv, " "), "--check-base-ref main") {
		t.Fatalf("prepare = binary %q argv %v, %v; want the binary current at admission and the implement argv", got.binary, got.argv, perr)
	}
	if len(f.reaps) != 0 {
		t.Errorf("reaps = %+v, want none", f.reaps)
	}
}

// Marker answers carrying the ADR-094 A5 capacity_warning (#5615): this
// process sent 2, the server governed at 3 from its default.
const (
	capacityWarningAdmitBody  = `{"transitioned":true,"stage_state":"dispatched","concurrency":{"group":"host:h1:capacity","limit":3},"capacity_warning":{"request_capacity":2,"governing_capacity":3,"source":"default"}}`
	capacityWarningQueuedBody = `{"error":{"code":"concurrency_slot_queued","message":"queued","details":{"group":"host:h1:capacity","limit":3,"position":1,"holders":[],"capacity_warning":{"request_capacity":2,"governing_capacity":3,"source":"default"}}}}`
	capacityPlainAdmitBody    = `{"transitioned":true,"stage_state":"dispatched","concurrency":{"group":"host:h1:capacity","limit":3}}`
	capacityPlainQueuedBody   = `{"error":{"code":"concurrency_slot_queued","message":"queued","details":{"group":"host:h1:capacity","limit":3,"position":1,"holders":[]}}}`
	capacityWarningWant       = "this process sent capacity 2 via FISHHAWK_HOST_CAPACITY, but the server admitted host:h1:capacity against 3 (source default"
)

// TestDispatchStage_SurfacesCapacityWarning (#5615): the marker's
// capacity_warning reaches fishhawk_dispatch_stage's warnings on the
// immediate arm and on the queued arm; a warning-free answer adds nothing.
func TestDispatchStage_SurfacesCapacityWarning(t *testing.T) {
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
			f, r := newSlotDispatchFake(t, tc.status, tc.body)
			r.api.hostLabel = fixedHostLabel("h1")
			countingSpawn(t, nil)
			saved := startSlotWaiter
			startSlotWaiter = func(slotWaiterSpec) (string, <-chan struct{}) { return slotWaiterAlreadyWaiting, nil }
			t.Cleanup(func() { startSlotWaiter = saved })
			_, out, err := r.dispatchStage(context.Background(), nil, f.input())
			if err != nil {
				t.Fatalf("dispatchStage: %v", err)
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

// Pin the report request and the independently observed disposition.
// The conditional server returns 409 on a race. Inject a defensive 200/false
// too, since a successful submission alone must never be called a release.
func TestDispatchStage_ImmediateAdmissionSpawnFailureReaps(t *testing.T) {
	const grouped = `{"transitioned":true,"stage_state":"dispatched","concurrency":{"group":"local-implement:h1","limit":1,"queued_before":false,"waited_seconds":0}}`
	for _, tc := range []struct {
		name, body, final string
		attempts, reports int
		held              bool
	}{
		{"grouped", grouped, "failed", 1, 1, false},
		{"capacity-only", `{"transitioned":true,"stage_state":"dispatched","concurrency":{"group":"host:h1:capacity","limit":3}}`, "failed", 1, 1, false},
		{"ungrouped", `{"transitioned":true,"stage_state":"dispatched"}`, "dispatched", 1, 0, false},
		{"lost race", `{"transitioned":false,"stage_state":"dispatched","concurrency":{"group":"local-implement:h1","limit":1}}`, "dispatched", 0, 0, true},
		{"report no-op", grouped, "succeeded", 1, 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, r := newSlotDispatchFake(t, http.StatusOK, tc.body)
			if tc.final == "succeeded" {
				f.beforeReport, f.noopReply = tc.final, true
			}
			attempts := countingSpawn(t, errors.New("spawn boom"))
			_, _, err := r.dispatchStage(t.Context(), nil, f.input())
			if err == nil {
				t.Fatal("expected error")
			}
			f.checkReport(t, *attempts, tc.attempts, tc.reports, tc.final, tc.held, err)
			if tc.attempts == 0 {
				checkDispatchText(t, err.Error(), "transitioned")
				return
			}
			checkDispatchText(t, err.Error(), "spawn boom")
			if tc.reports == 1 {
				checkDispatchText(t, err.Error(), "Submitted", "conditional category C")
			}
		})
	}
}

func (f *slotDispatchFake) checkReport(t *testing.T, attempts, wantAttempts, reports int, state string, held bool, err error) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	checkDispatchText(t, err.Error(), f.runID.String(), f.stageID.String(), "fishhawk_get_run_status", "slot")
	if strings.Contains(err.Error(), "slot released") || strings.Contains(err.Error(), "was failed category C") {
		t.Errorf("unverified disposition: %v", err)
	}
	if attempts != wantAttempts || f.markers != 1 || len(f.reaps) != reports || f.stageState != state || f.held != held {
		t.Fatalf("attempts=%d markers=%d reports=%v stage=%s held=%v", attempts, f.markers, f.reaps, f.stageState, f.held)
	}
	if reports == 1 {
		b := f.reaps[0]
		if b.Category != "C" || b.ExpectedState == nil || *b.ExpectedState != "dispatched" || !strings.Contains(b.Reason, "spawn failed after admission") {
			t.Fatalf("expected conditional category C report, got %+v", b)
		}
	}
}

func TestDispatchStage_ImmediateAdmissionReleaseFailureNamed(t *testing.T) {
	for _, tc := range []struct {
		name, advance, want, cause string
		status                     int
	}{
		{"precondition", "running", "running", "stage_state_precondition_failed", 0},
		{"before processing", "", "dispatched", "HTTP 500", 500},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, r := newSlotDispatchFake(t, http.StatusOK, `{"transitioned":true,"stage_state":"dispatched","concurrency":{"group":"local-implement:h1","limit":1}}`)
			f.beforeReport, f.reapStatus = tc.advance, tc.status
			attempts := countingSpawn(t, errors.New("spawn boom"))
			_, _, err := r.dispatchStage(t.Context(), nil, f.input())
			if err == nil {
				t.Fatal("expected error")
			}
			f.checkReport(t, *attempts, 1, 1, tc.want, true, err)
			checkDispatchText(t, err.Error(), "spawn boom", "report failed", tc.cause)
		})
	}
}

// --- base branch (#4758) -----------------------------------------------------

// newBaseBranchDispatchFake is a dispatchAutoDriveFake whose single-run read
// carries the given #4660 base-branch fields, with a resolver against it.
func newBaseBranchDispatchFake(t *testing.T, branch, unresolved string) (*dispatchAutoDriveFake, *runResolver) {
	t.Helper()
	f := &dispatchAutoDriveFake{
		runID: uuid.New(), stageID: uuid.New(),
		defaultBranch: branch, defaultBranchUnresolvedReason: unresolved,
	}
	srv := httptest.NewServer(f.handler())
	t.Cleanup(srv.Close)
	return f, &runResolver{
		api:    newAPIClient(config{backendURL: srv.URL, apiToken: "tok"}),
		getenv: func(string) string { return "" },
	}
}

// TestDispatchStage_OmittedBaseBranch_SpawnsAgainstRunDefaultBranch: base_branch
// omitted on a run whose forge default_branch is "trunk" → the detached spawn
// argv carries --base-branch trunk AND --check-base-ref trunk (#4758).
func TestDispatchStage_OmittedBaseBranch_SpawnsAgainstRunDefaultBranch(t *testing.T) {
	f, r := newBaseBranchDispatchFake(t, "trunk", "")
	calls := captureAllArgv(t)

	if _, _, err := r.dispatchStage(context.Background(), nil, DispatchStageInput{
		RunID: f.runID.String(), Workflow: "feature_change", Stage: "implement",
		GitHubRepo: "x/y", PushAndOpenPR: boolPtr(false),
	}); err != nil {
		t.Fatalf("dispatchStage: %v", err)
	}
	if len(*calls) != 1 {
		t.Fatalf("expected exactly one spawn, got %d", len(*calls))
	}
	argv := (*calls)[0]
	if !argvHasPair(argv, "--base-branch", "trunk") || !argvHasPair(argv, "--check-base-ref", "trunk") {
		t.Fatalf("argv should carry --base-branch trunk and --check-base-ref trunk from the run's default_branch; got %v", argv)
	}
}

// TestDispatchStage_UnresolvedDefaultBranch_RefusesBeforeMarker: base_branch
// omitted on a run whose default branch is unresolved → a refusal naming the
// reason, with NO run_auto_driven record-act POST, NO host-dispatch marker and
// NO dispatchSpawnDetached call: the refusal commits no state.
func TestDispatchStage_UnresolvedDefaultBranch_RefusesBeforeMarker(t *testing.T) {
	f, r := newBaseBranchDispatchFake(t, "", "repository_not_visible")
	spawns := 0
	savedSpawn, savedLook := dispatchSpawnDetached, runStageLookPath
	dispatchSpawnDetached = func(string, []string, []string, string, string, detachedFailureReporter, detachedStageStateProbe) (string, error) {
		spawns++
		return "/dev/null", nil
	}
	runStageLookPath = func(string) (string, error) { return "/fake/fishhawk-runner", nil }
	t.Cleanup(func() { dispatchSpawnDetached, runStageLookPath = savedSpawn, savedLook })

	_, _, err := r.dispatchStage(context.Background(), nil, DispatchStageInput{
		RunID: f.runID.String(), Workflow: "feature_change", Stage: "implement",
		GitHubRepo: "x/y", PushAndOpenPR: boolPtr(false),
	})
	if err == nil {
		t.Fatal("expected a base_branch_unresolved refusal")
	}
	for _, want := range []string{"base_branch_unresolved", "repository_not_visible", "Pass base_branch explicitly"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal should name %q: %v", want, err)
		}
	}
	f.mu.Lock()
	acts, marks := f.actCalledN, f.hostDispatchCalledN
	f.mu.Unlock()
	if acts != 0 || marks != 0 || spawns != 0 {
		t.Fatalf("record-act POSTs = %d, host-dispatch markers = %d, spawns = %d; the refusal must commit nothing", acts, marks, spawns)
	}
}

// TestDispatchStage_Description_HostCapacity pins the #4241 (ADR-094 D4/A2/A4)
// concurrency sentences, which supersede #5214 rule 11: every host-dispatched
// stage holds a host capacity slot, review stages included, an earlier queued
// stage reserves a capacity slot only while it is capacity-bound (A4), the
// capacity-3 example, that every host-spawn verb queues (#3969), and A5's
// governing order (this process's FISHHAWK_HOST_CAPACITY is sent but ignored;
// the dispatcher declaration, else fishhawkd's default, else 3). It also pins
// that the old "only implement is grouped" sentences, the #3969 interim, A2's
// withdrawn reservation reading and the per-request sizing claim are gone.
// ADR-094 A8 (#4650): it pins the acceptance preview-target default and that
// the declared-only and capacity-only acceptance claims are gone.
func TestDispatchStage_Description_HostCapacity(t *testing.T) {
	desc := strings.Join(strings.Fields(listToolDescriptions(t)["fishhawk_dispatch_stage"]), " ")
	for _, want := range []string{
		"every host-dispatched plan, implement, acceptance and verify pass holds one slot of host:<host>:capacity",
		"The server governs the capacity (ADR-094 A5): this process's FISHHAWK_HOST_CAPACITY is sent but ignored for admission; the host dispatcher's fresh heartbeat declaration governs, else fishhawkd's --default-host-capacity, else 3",
		"a dispatcher-declared host_implement_limit, else fishhawkd's --default-host-implement-limit, caps it, never raising it",
		"so do agent review stages and any other agent-executed host-dispatched stage",
		"ADR-094 D6 (#4242)",
		"An implement also holds local-implement:<host>",
		"holds local-verify:<host>",
		"ADDS groups to these defaults",
		"an earlier queued stage reserves a slot only while it is capacity-bound (every other group of its set would admit it now) and is never a FIFO barrier there",
		"capacity blocks only when holders plus earlier capacity-bound reservations reach the limit",
		"A stage queued only on another group reserves no capacity slot (ADR-094 A4)",
		"at capacity 3 with implement limit 2, two holding implements and any number of queued implements leave one capacity slot for a plan, acceptance or verify pass",
		"Every host-spawn verb queues the same way (#3969): fishhawk_run_stage returns outcome awaiting_concurrency_slot, fishhawk_drive_run stops awaiting_concurrency_slot, and fishhawk_run_children marks the child queued",
		"this session's slot waiter spawns the runner on admission",
		"A plan stage queues only when holders plus earlier capacity-bound reservations reach the limit; an acceptance stage queues then too, or when it holds host:<host>:preview-target and another stage holds that slot",
		// #5615 R8: specialist jobs hold no host capacity slot, and every
		// host-spawn verb surfaces the marker's capacity_warning.
		"specialist jobs admit through local-verify:<host> and hold no host capacity slot either",
		"A differing sent value only earns a capacity_warning, which every host-spawn verb surfaces in its warnings",
		// #4019 (ADR-115) and #4650 (ADR-094 A8): an acceptance stage holds
		// preview-target when it declares the host group, or by default when
		// it is undeclared, not opted in and host-local; a
		// stage_environment opt-in cannot declare it and is exempt, and an
		// all-off-host stage holds none.
		"An acceptance stage also holds host:<host>:preview-target and serializes on that shared preview slot when it declares the host preview-target group, or by default when it is undeclared, has not opted in and is host-local (ADR-094 A8: its served egress target list is empty or names a host-local entry",
		"an acceptance stage whose target opts into the per-stage environment (target.stage_environment, ADR-115) cannot declare it, gets its own runner-allocated port block and does not serialize on the slot, and one whose targets are all off-host holds no preview-target group",
		"capacity blocks only when holders plus earlier capacity-bound reservations reach the limit, and a stage queues on capacity only then",
	} {
		if !strings.Contains(desc, want) {
			t.Errorf("fishhawk_dispatch_stage description missing %q:\n%s", want, desc)
		}
	}
	for _, gone := range []string{
		// ADR-094 A8 (#4650): acceptance serializes on preview-target when it
		// declares the host group OR by the host-local default, so neither an
		// unconditional claim (pre-#4019) nor a capacity-only queue claim for
		// acceptance (pre-A8) may return.
		"Acceptance also serializes on its shared preview slot",
		"For plan and acceptance stages a queue happens only when",
		"An acceptance stage that declares the host preview-target group also serializes on that shared preview slot;",
		"a plan, acceptance or verify pass queues only then",
		"Only a local implement",
		"plan stages may overlap",
		"never blocks later stages on capacity",
		"only when host capacity is actually full",
		"Until #3969",
		"fail closed on a queued dispatch",
		// Withdrawn by ADR-094 A4: a waiter blocked on another group
		// reserves no capacity slot.
		"at capacity 4 one slot stays free",
		"two holding implements plus one queued implement fill capacity",
		"each earlier queued stage reserves one slot",
		"holders plus earlier reservations fill capacity",
		// Withdrawn by ADR-094 A5: the request value no longer sizes
		// admission.
		"process's environment sets it",
		"sent per request",
	} {
		if strings.Contains(desc, gone) {
			t.Errorf("fishhawk_dispatch_stage description still says %q", gone)
		}
	}
}

// --- marker base for a dependent decomposition child (#5299) ---------------

// TestDispatchStage_DependentChild_SpawnsOnMarkerBaseBranch: an IMMEDIATE
// admission whose 200 marker names the parent's consolidated branch spawns
// against it, not the run's default branch "main" (the #5214 failure), and
// warns naming the override. base_branch is omitted.
func TestDispatchStage_DependentChild_SpawnsOnMarkerBaseBranch(t *testing.T) {
	f, r := newBaseBranchDispatchFake(t, "main", "")
	f.hostDispatchBaseBranch = markerBaseFixture
	calls := captureAllArgv(t)

	_, out, err := r.dispatchStage(context.Background(), nil, DispatchStageInput{
		RunID: f.runID.String(), Workflow: "feature_change", Stage: "implement",
		GitHubRepo: "x/y", PushAndOpenPR: boolPtr(false),
	})
	if err != nil {
		t.Fatalf("dispatchStage: %v", err)
	}
	if len(*calls) != 1 {
		t.Fatalf("expected exactly one spawn, got %d", len(*calls))
	}
	assertSpawnedOnMarkerBase(t, (*calls)[0], "main")
	if joined := strings.Join(out.Warnings, "\n"); !strings.Contains(joined, "DEPENDENT decomposition child") || !strings.Contains(joined, markerBaseFixture) {
		t.Errorf("warnings = %q, want the marker-base override warning", out.Warnings)
	}
}

// TestDispatchStage_DependentChild_MarkerBaseOverridesExplicitBaseBranch: an
// explicit base_branch is NOT authoritative for a dependent child; the
// marker's consolidated branch still wins.
func TestDispatchStage_DependentChild_MarkerBaseOverridesExplicitBaseBranch(t *testing.T) {
	f, r := newBaseBranchDispatchFake(t, "main", "")
	f.hostDispatchBaseBranch = markerBaseFixture
	calls := captureAllArgv(t)

	_, out, err := r.dispatchStage(context.Background(), nil, DispatchStageInput{
		RunID: f.runID.String(), Workflow: "feature_change", Stage: "implement",
		GitHubRepo: "x/y", BaseBranch: "main", PushAndOpenPR: boolPtr(false),
	})
	if err != nil {
		t.Fatalf("dispatchStage: %v", err)
	}
	if len(*calls) != 1 {
		t.Fatalf("expected exactly one spawn, got %d", len(*calls))
	}
	assertSpawnedOnMarkerBase(t, (*calls)[0], "main")
	if !strings.Contains(strings.Join(out.Warnings, "\n"), "DEPENDENT decomposition child") {
		t.Errorf("warnings = %q, want the marker-base override warning", out.Warnings)
	}
}

// TestDispatchStage_DependentChild_QueuedSpawnsOnAdmittingBaseBranch: the
// queue-time 409 carries no base, so the ADMITTING 200 (a RAW JSON body
// carrying "base_branch", approval condition NN6) is the one that counts. The
// waiter's detached spawn carries the consolidated branch; without the
// queued-arm call it carries "main", which prepareSpawn composed.
func TestDispatchStage_DependentChild_QueuedSpawnsOnAdmittingBaseBranch(t *testing.T) {
	f, r := newSlotDispatchFake(t, http.StatusConflict, slotQueuedBody)
	r.api.hostLabel = fixedHostLabel("h1")
	rec, _ := queuedRunStageSeams(t) // shrinks the poll BEFORE the call; records the detached spawn
	var captured []slotWaiterSpec
	saved := startSlotWaiter
	startSlotWaiter = func(spec slotWaiterSpec) (string, <-chan struct{}) {
		captured = append(captured, spec)
		return slotWaiterStarted, nil
	}
	t.Cleanup(func() { startSlotWaiter = saved })

	_, out, err := r.dispatchStage(context.Background(), nil, f.input())
	if err != nil {
		t.Fatalf("dispatchStage on a queued marker: %v", err)
	}
	if out.ConcurrencySlot == nil || len(captured) != 1 || len(rec.snapshot()) != 0 {
		t.Fatalf("concurrency_slot = %+v, waiter starts %d, spawns %d; want one queued waiter and no spawn yet", out.ConcurrencySlot, len(captured), len(rec.snapshot()))
	}
	f.mu.Lock()
	f.markerStatus = http.StatusOK
	f.markerBody = `{"transitioned":true,"stage_state":"dispatched","base_branch":"fishhawk/run-p-consolidated"}`
	f.mu.Unlock()
	_, done := slotWaiters.start(captured[0])
	waitDone(t, done)
	calls := rec.snapshot()
	if len(calls) != 1 {
		t.Fatalf("detached spawns = %d, want exactly one on admission", len(calls))
	}
	assertSpawnedOnMarkerBase(t, calls[0].argv, "main")
}

// TestDispatchStage_DependentChild_WaveNotIntegratedRefusesNoSpawn pins the
// EXISTING fail-closed marker branch that completes the #5299 done-means: a
// dependent child whose predecessors are not merged is refused 409
// wave_not_integrated, the tool returns an error naming it, and NO runner is
// spawned or queued. Unchanged behaviour, so it has no counterfactual.
func TestDispatchStage_DependentChild_WaveNotIntegratedRefusesNoSpawn(t *testing.T) {
	f, r := newSlotDispatchFake(t, http.StatusConflict,
		`{"error":{"code":"wave_not_integrated","message":"dependency slices have succeeded but are not yet integrated onto the consolidated branch"}}`)
	spawns := countingSpawn(t, nil)
	waiters := 0
	saved := startSlotWaiter
	startSlotWaiter = func(slotWaiterSpec) (string, <-chan struct{}) {
		waiters++
		return slotWaiterStarted, nil
	}
	t.Cleanup(func() { startSlotWaiter = saved })

	_, _, err := r.dispatchStage(context.Background(), nil, f.input())
	if err == nil || !strings.Contains(err.Error(), "wave_not_integrated") || !strings.Contains(err.Error(), "NOT spawning") {
		t.Fatalf("err = %v, want the fail-closed wave_not_integrated refusal", err)
	}
	if *spawns != 0 || waiters != 0 {
		t.Fatalf("spawns = %d, waiter starts = %d; want neither on a wave_not_integrated refusal", *spawns, waiters)
	}
}

// TestDispatchStage_Description_DependentChildBase pins the #5299 tool
// description paragraph: prefer fishhawk_run_children for a decomposition
// child, and a dependent child dispatched here spawns against the marker's
// consolidated base_branch when the server names one, or is refused
// wave_not_integrated. It never overclaims "never against main" (NN1).
func TestDispatchStage_Description_DependentChildBase(t *testing.T) {
	desc := strings.Join(strings.Fields(listToolDescriptions(t)["fishhawk_dispatch_stage"]), " ")
	for _, want := range []string{
		"prefer fishhawk_run_children, the parent's fan-out verb, for a decomposition child",
		"a DEPENDENT child (a non-empty depends_on) spawns against the host-dispatch marker's base_branch, the parent's consolidated branch, when the server names one, or is refused",
		"the marker answers wave_not_integrated until the predecessor slices are merged",
		"The marker's base wins over the base_branch input and over the run's default branch",
	} {
		if !strings.Contains(desc, want) {
			t.Errorf("fishhawk_dispatch_stage description missing %q:\n%s", want, desc)
		}
	}
	if strings.Contains(strings.ToLower(desc), "never against main") {
		t.Errorf("fishhawk_dispatch_stage description overclaims %q (NN1):\n%s", "never against main", desc)
	}
}

// dispatchStageToolDescriptionForTest reads the acceptance paragraph of
// fishhawk_dispatch_stage's tool description from its registration source.
func dispatchStageToolDescriptionForTest() string {
	raw, err := os.ReadFile("dispatch_stage.go")
	if err != nil {
		return ""
	}
	src := string(raw)
	i := strings.Index(src, "For a local ACCEPTANCE stage")
	if i < 0 {
		return ""
	}
	rest := src[i:]
	if j := strings.Index(rest, "\n\n"); j >= 0 {
		rest = rest[:j]
	}
	return rest
}

// TestDispatchStage_LegacyShadowWarns: a declared provisioner beside a set
// legacy FISHHAWK_ACCEPTANCE_PREVIEW_CMD warns that the declaration wins,
// naming the variable and never its value.
func TestDispatchStage_LegacyShadowWarns(t *testing.T) {
	t.Setenv("FISHHAWK_ACCEPTANCE_PROVISIONER_SANDBOX_CMD", "x")
	t.Setenv(acceptancePreviewCmdEnv, "SENTINEL-legacy")
	f, srv := autoPreviewStaleTargetFake(t)
	f.acceptanceProvisioner = "sandbox"
	r := &runResolver{api: newAPIClient(config{backendURL: srv.URL, apiToken: "tok"}), getenv: os.Getenv}
	captureAutoPreviewSpawn(t)
	_, out, err := r.dispatchStage(context.Background(), nil, DispatchStageInput{
		RunID: f.runID.String(), Workflow: "feature_change", Stage: "acceptance",
		GitHubRepo: "x/y", WorkingDir: t.TempDir(), PushAndOpenPR: boolPtr(false),
		RunnerBinary: "/fake/fishhawk-runner",
	})
	if err != nil {
		t.Fatalf("dispatchStage: %v", err)
	}
	joined := strings.Join(out.Warnings, "\n")
	if !strings.Contains(joined, "takes precedence over "+acceptancePreviewCmdEnv) {
		t.Errorf("warnings = %q, want the legacy-shadow note", joined)
	}
	if strings.Contains(joined, "SENTINEL") {
		t.Errorf("warnings carry command text: %q", joined)
	}
}

// Use the same accepting backend and recording spawner for both detached
// verbs. Supply the acts route the general fake lacks, and let the next
// drive poll observe completion after a launch or server settlement.
type detachedSpecCase struct {
	fb     *fakeBackend
	srv    *httptest.Server
	in     RunStageInput
	health *int64
	acts   atomic.Int32
	rec    *queuedSpawnLog
}

func newDetachedSpecCase(t *testing.T) *detachedSpecCase {
	t.Helper()
	fb, srv, in, hits := seedSpecDispatch(t, "enabled")
	in.BaseBranch = "main"
	id := uuid.MustParse(in.RunID)
	rec, _ := queuedRunStageSeams(t)
	c := &detachedSpecCase{fb: fb, in: in, health: hits, rec: rec}
	c.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method == http.MethodPost && req.URL.Path == "/v0/runs/"+in.RunID+"/auto-drive/acts" {
			c.acts.Add(1)
			_ = json.NewEncoder(w).Encode(RecordAutoDriveActResult{})
			return
		}
		if req.URL.Path == "/v0/runs/"+in.RunID {
			fb.mu.Lock()
			st := fb.stagesByRun[id][1]
			if st.State == "succeeded" || len(rec.snapshot()) != 0 && st.State == "dispatched" {
				run := fb.getRunByID[id]
				run.State = "succeeded"
				fb.getRunByID[id] = run
			}
			fb.mu.Unlock()
		}
		srv.Config.Handler.ServeHTTP(w, req)
	}))
	t.Cleanup(c.srv.Close)
	return c
}

func (c *detachedSpecCase) dispatch(ctx context.Context, r *runResolver, auto bool) (DispatchStageOutput, error) {
	in := c.in
	_, out, err := r.dispatchStage(ctx, nil, DispatchStageInput{
		RunID: in.RunID, StageID: in.StageID, Stage: in.Stage, Workflow: in.Workflow, WorkingDir: in.WorkingDir,
		GitHubRepo: in.GitHubRepo, BaseBranch: in.BaseBranch, AutoPreview: auto,
	})
	return out, err
}

func TestDispatchStage_SpecProvision(t *testing.T) {
	detachedSpecChecks(t, false)
}

type detachedSpecScenario struct {
	name, code string
}

type detachedSpecDirs struct {
	dir, link, wrong string
}

func detachedSpecChecks(t *testing.T, drive bool) {
	t.Helper()
	const (
		off      = "spec_provisioner_capability_missing"
		denied   = "acceptance_provisioner_not_enabled"
		mismatch = "acceptance_provisioner_checkout_mismatch"
		host     = "acceptance_target_unverifiable"
		head     = "acceptance_expected_head_unresolved"
	)
	dir := specProvisionCheckout(t, specDispatchRepo)
	wrong := specProvisionCheckout(t, "Other/ORIGIN_CANARY")
	link := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []detachedSpecScenario{
		{"denied", denied}, {"supply_off", off}, {"wrong_origin", mismatch}, {"unusable", mismatch},
		{"missing_host", host}, {"unresolved_head", head}, {"success", ""}, {"inherited", ""},
		{"order_off", off}, {"order_denied", denied}, {"order_host", host}, {"order_head", head}, {"order_checkout", mismatch},
		{"fresh_denied", denied}, {"fresh_enabled", ""}, {"connection_fresh_denied", denied},
		{"connection_off", off}, {"connection_denied", denied}, {"connection_wrong_origin", mismatch}, {"connection_success", ""},
		{"connection_running", ""}, {"connection_succeeded", ""}, {"connection_failed", ""}, {"connection_legacy_park", ""},
		{"noop_off", off}, {"noop_denied", denied}, {"noop_wrong_origin", mismatch}, {"noop_success", ""},
		{"hard_4xx", ""}, {"unbound_matching_cwd", mismatch}, {"unbound_denied", denied}, {"unbound_head", head},
		{"short_circuit_no_working_dir", ""}, {"short_circuit_no_binary", ""}, {"short_circuit_bound_http", ""},
		{"http_omitted", mismatch}, {"child", mismatch}, {"redacted_child", mismatch}, {"http_denied", denied}, {"http_off", off},
		{"conflict", ""}, {"outside", ""}, {"relative", ""}, {"unreadable", ""}, {"nonlocal", ""},
		{"wrong_stage", ""}, {"earlier_stage", ""}, {"http_auto_id", mismatch}, {"symlink", ""}, {"unsupported_executor", ""}, {"no_binary", ""},
	} {
		if drive && (tc.name == "wrong_stage" || tc.name == "unsupported_executor") || !drive && tc.name == "earlier_stage" {
			continue
		}
		t.Run(tc.name, func(t *testing.T) {
			dirs := detachedSpecDirs{dir: dir, link: link, wrong: wrong}
			if drive {
				tc.check(t, dirs, true, false)
				return
			}
			for _, auto := range []bool{false, true} {
				t.Run(fmt.Sprintf("auto_preview=%t", auto), func(t *testing.T) { tc.check(t, dirs, false, auto) })
			}
		})
	}
}

func (tc detachedSpecScenario) check(t *testing.T, dirs detachedSpecDirs, drive, auto bool) {
	dir, link, wrong := dirs.dir, dirs.link, dirs.wrong
	t.Helper()
	t.Setenv(specProvisionersEnv, "1")
	t.Setenv(acceptancePreviewCmdEnv, "true # HOOK_CANARY")
	t.Setenv("FISHHAWK_ACCEPTANCE_PROVISIONER_SANDBOX_CMD", "true # REGISTRY_CANARY")
	c := newDetachedSpecCase(t)
	fb, in := c.fb, &c.in
	id, sid := uuid.MustParse(in.RunID), uuid.MustParse(in.StageID)
	run := fb.getRunByID[id]
	st := &fb.stagesByRun[id][1]
	st.AcceptanceProvisioner = "sandbox"
	r := newResolver(c.srv, nil)
	in.WorkingDir = link
	if strings.HasSuffix(tc.name, "off") {
		t.Setenv(specProvisionersEnv, "0")
	}
	if strings.HasSuffix(tc.name, "denied") {
		st.AcceptanceProvisionEntitlement = "not_enabled"
	}
	if strings.HasSuffix(tc.name, "wrong_origin") {
		in.WorkingDir, in.GitHubRepo = wrong, "Other/ORIGIN_CANARY"
	}
	if strings.HasPrefix(tc.name, "order_") {
		in.WorkingDir = wrong
		if tc.name == "order_off" {
			st.AcceptanceProvisionEntitlement = "not_enabled"
		}
		if tc.name != "order_checkout" {
			fb.admissionExpectedHeadSHA = ""
		}
		if tc.name != "order_checkout" && tc.name != "order_head" {
			fb.admissionTargetHosts = nil
		}
	}
	settle := strings.HasPrefix(tc.name, "short_circuit")
	if settle {
		fb.admissionShortCircuit = true
		st.AcceptanceProvisionEntitlement = "not_enabled"
		t.Setenv(specProvisionersEnv, "0")
	}
	if strings.HasPrefix(tc.name, "unbound") || tc.name == "short_circuit_no_working_dir" {
		in.WorkingDir = ""
		t.Chdir(dir)
	}
	if strings.HasPrefix(tc.name, "noop_") {
		fb.admissionNeedsTarget = false
	}
	connection := strings.HasPrefix(tc.name, "connection_")
	noPost := false
	wantErr := ""
	wantState := "awaiting_host_dispatch"
	switch tc.name {
	case "fresh_denied", "fresh_enabled":
		verdict := st.AcceptanceProvisionEntitlement
		st.AcceptanceProvisionEntitlement, st.AcceptanceProvisioner = "", ""
		// Only the last same-ID read sees the verdict. The earlier
		// sibling and self-host reads must not drive this case.
		before := 3
		if drive {
			before = 1
		}
		fb.stagesFlip = func(_ uuid.UUID, n int) {
			if n == before {
				st.AcceptanceProvisionEntitlement = verdict
			}
		}
	case "connection_fresh_denied", "connection_legacy_park":
		st.AcceptanceProvisionEntitlement, st.AcceptanceProvisioner = "", ""
		if tc.name == "connection_legacy_park" {
			wantErr = "not dispatchable"
		}
	case "connection_running", "connection_succeeded", "connection_failed":
		t.Setenv(specProvisionersEnv, "0")
		wantState = strings.TrimPrefix(tc.name, "connection_")
		wantErr = "not dispatchable"
	case "unusable":
		in.WorkingDir = t.TempDir()
	case "missing_host":
		fb.admissionTargetHosts = nil
	case "unresolved_head", "unbound_head":
		fb.admissionExpectedHeadSHA = ""
	case "inherited", "short_circuit_bound_http":
		run.WorkingDir, in.WorkingDir = link, ""
		r.httpTransport, r.allowedRoots = true, []string{dir}
	case "http_omitted", "child", "redacted_child", "http_off", "http_denied", "wrong_stage", "earlier_stage", "nonlocal", "unreadable", "http_auto_id":
		in.WorkingDir, fb.admissionShortCircuit, noPost = "", true, true
		r.httpTransport = true
		switch tc.name {
		case "child", "redacted_child":
			r.httpTransport = false
			parent := uuid.NewString()
			if tc.name == "child" {
				run.DecomposedFrom = &parent
			} else {
				run.DecomposedFromRedacted = true
			}
		case "nonlocal":
			run.RunnerKind, wantErr = "github_actions", "working_dir is required"
		case "unreadable":
			fb.getStatus, wantErr = 500, "cannot read run"
		case "http_auto_id":
			in.StageID = ""
		case "wrong_stage":
			in.StageID, wantErr = uuid.NewString(), "working_dir is required"
		case "earlier_stage":
			fb.stagesByRun[id][0].State, wantErr = "pending", "working_dir is required"
		}
	case "conflict":
		run.WorkingDir, noPost, wantErr = dir, true, "conflict"
	case "relative", "outside", "symlink":
		root := t.TempDir()
		noPost, r.httpTransport, r.allowedRoots, wantErr = true, true, []string{root}, "path_outside_allowed_roots"
		in.WorkingDir = dir
		if tc.name == "symlink" {
			in.WorkingDir = filepath.Join(root, "escape")
			if err := os.Symlink(dir, in.WorkingDir); err != nil {
				t.Fatal(err)
			}
		}
		if tc.name == "relative" {
			in.WorkingDir = "relative"
		}
	case "hard_4xx":
		fb.admissionStatus, wantErr = 403, "acceptance-admission rejected"
	case "unsupported_executor":
		st.Executor = StageExecutor{Kind: "agent", Ref: "unsupported"}
		noPost, wantErr = true, "unsupported_executor_agent"
	case "no_binary":
		wantErr = "fishhawk-runner not on PATH"
	}
	fb.getRunByID[id] = run
	attempts := 0
	if connection {
		failSpecAdmission(r, func() {
			attempts++
			fb.mu.Lock()
			defer fb.mu.Unlock()
			st.State = wantState
			if tc.name == "connection_fresh_denied" {
				st.AcceptanceProvisionEntitlement = "not_enabled"
			}
		})
	}
	seedMarkerBase(fb, sid, "parent/base")
	waiters := captureSlotWaiterStarts(t)
	oldExe, oldLook, oldDetect, oldGit := runStageExecutable, runStageLookPath, runStageGitRemoteOriginURL, checkoutGit
	t.Cleanup(func() {
		runStageExecutable, runStageLookPath, runStageGitRemoteOriginURL, checkoutGit = oldExe, oldLook, oldDetect, oldGit
	})
	hooks, cwd, detect, git, lookup := 0, 0, 0, 0, 0
	r.getwd = func() (string, error) { cwd++; return dir, nil }
	r.getenv = func(key string) string {
		if key == acceptancePreviewCmdEnv || strings.HasPrefix(key, acceptanceProvisionerVarPrefix) {
			hooks++
			return "true # HOOK_CANARY"
		}
		return ""
	}
	noBinary := settle || tc.name == "no_binary"
	runStageExecutable = func() (string, error) { lookup++; return "", os.ErrNotExist }
	runStageLookPath = func(string) (string, error) {
		lookup++
		if noBinary {
			return "", os.ErrNotExist
		}
		return "/fake/runner", nil
	}
	runStageGitRemoteOriginURL = func(string) (string, error) { detect++; return "https://github.com/Other/Auto", nil }
	checkoutGit = func(ctx context.Context, path string, args ...string) (string, error) {
		git++
		t.Setenv(specProvisionersEnv, "0")
		return oldGit(ctx, path, args...)
	}
	wantEnv := append(os.Environ(), "FISHHAWK_API_TOKEN=tok-test")
	var warnings []string
	var err error
	launch := !settle && wantErr == "" && tc.code == ""
	if drive {
		out, e := c.drive(t.Context(), r, noBinary)
		err, warnings = e, out.Warnings
		if e == nil && wantErr == "" {
			checkDriveSpecResult(t, out, tc.code, settle, link, in.WorkingDir == "")
		}
	} else {
		out, e := c.dispatch(t.Context(), r, auto)
		err, warnings = e, out.Warnings
		if !launch && (out.LogPath != "" || out.NextStep != nil || out.ConcurrencySlot != nil || out.ResolvedWorkingDir != "") {
			t.Errorf("refusal or settlement returned launch handle: %+v", out)
		}
		if settle && (out.StageWaitStatus == nil || out.StageWaitStatus.Status != "succeeded" || out.NeedsTarget != nil) {
			t.Errorf("settlement=%+v", out)
		}
		if tc.name == "http_auto_id" && (out.StageID != sid.String() || out.StageWaitStatus == nil || out.StageWaitStatus.Status != "pending") {
			t.Errorf("unbound refusal stage_id=%q wait=%+v, want %s pending", out.StageID, out.StageWaitStatus, sid)
		}
		if launch && (out.ResolvedWorkingDir != dir || out.LogPath == "" || out.StageID != in.StageID) {
			t.Errorf("dispatch handle=%+v", out)
		}
		if tc.code != "" {
			n := out.NeedsTarget
			if n == nil || n.Code != tc.code || !strings.HasPrefix(n.Detail, tc.code+":") || !slices.Contains(warnings, n.Detail+" "+n.Remediation) ||
				n.PreviewAction == nil || n.PreviewAction.Params["provisioner_source"] != "spec_argv" {
				t.Errorf("want %s, got %+v, warnings=%v", tc.code, n, warnings)
			} else {
				assertSpecProvisionSetup(t, n.Remediation, specDispatchRepo)
				if in.WorkingDir == "" && n.PreviewAction.Params["working_dir"] != "" {
					t.Error("implicit checkout advertised")
				}
			}
		}
	}
	if (err == nil) != (wantErr == "") || err != nil && !strings.Contains(err.Error(), wantErr) {
		t.Errorf("want error %q, got %v", wantErr, err)
	}
	calls := c.rec.snapshot()
	if hooks+cwd+detect != 0 || atomic.LoadInt64(c.health) != 0 || len(*waiters) != 0 {
		t.Errorf("hooks=%d cwd=%d detect=%d health=%d waiters=%d", hooks, cwd, detect, atomic.LoadInt64(c.health), len(*waiters))
	}
	if (noPost || settle || tc.code != "acceptance_provisioner_checkout_mismatch" && tc.code != "" || in.WorkingDir == "" && tc.name != "inherited") && git != 0 {
		t.Errorf("unexpected git probes=%d", git)
	}
	if settle && ((!drive && lookup != 0) || (drive && lookup != 2)) {
		t.Errorf("runner lookup during settlement: drive=%t calls=%d", drive, lookup)
	}
	joined := strings.Join(warnings, " ")
	if strings.Contains(joined, "CANARY") || settle && (strings.Contains(joined, "working_dir") || strings.Contains(joined, "target.provision")) {
		t.Errorf("unexpected warning %q", joined)
	}
	if connection && wantErr == "" && (!strings.Contains(joined, "pre-check failed") || strings.Contains(joined, "proceeding to spawn")) {
		t.Errorf("connection warning %q", joined)
	}
	fb.mu.Lock()
	defer fb.mu.Unlock()
	wantAdmissions := 1
	if noPost {
		wantAdmissions = 0
	}
	if got := fb.admissionCalledByID[sid] + attempts; got != wantAdmissions {
		t.Errorf("admissions=%d, want %d", got, wantAdmissions)
	}
	if launch {
		if len(calls) != 1 || c.acts.Load() != 1 || fb.hostDispatchCalledByID[sid] != 1 || st.State != "dispatched" || git != 2 {
			t.Fatalf("launches=%d acts=%d markers=%d state=%s git=%d", len(calls), c.acts.Load(), fb.hostDispatchCalledByID[sid], st.State, git)
		}
		call := calls[0]
		if call.stg != in.StageID || call.runID != in.RunID || !argvHasPair(call.argv, "--working-dir", dir) || !argvHasPair(call.argv, "--base-branch", "parent/base") ||
			!argvHasPair(call.argv, "--github-repo", specDispatchRepo) || !argvHasPair(call.argv, "--stage-id", in.StageID) {
			t.Errorf("wrong spawn argv %v", call.argv)
		}
		if !slices.Equal(call.env, wantEnv) {
			t.Error("runner did not receive the original launch environment and token")
		}
	} else {
		if settle {
			wantState = "succeeded"
		}
		if len(calls) != 0 || c.acts.Load() != 0 || len(fb.hostDispatchCalledByID) != 0 || st.State != wantState {
			t.Errorf("launches=%d acts=%d markers=%d state=%s, want zero effects and %s", len(calls), c.acts.Load(), fb.hostDispatchCalledByID[sid], st.State, wantState)
		}
	}
}

func TestDispatchStage_SpecProvisionQueuedPrepare(t *testing.T) {
	detachedSpecQueuedChecks(t, false)
}

// Exercise the callback actually handed to the slot waiter. End the
// initiating request before changing one prerequisite and granting a slot.
func detachedSpecQueuedChecks(t *testing.T, drive bool) {
	t.Helper()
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
			c := newDetachedSpecCase(t)
			fb, srv, in, hits := c.fb, c.srv, &c.in, c.health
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
			rec := c.rec
			waiters := captureSlotWaiterStarts(t)
			ctx, cancel := context.WithCancel(t.Context())
			var queued bool
			var err error
			if drive {
				var out DriveRunOutput
				out, err = c.drive(ctx, r, false)
				queued = out.StoppedReason == "awaiting_concurrency_slot"
			} else {
				var out DispatchStageOutput
				out, err = c.dispatch(ctx, r, true)
				queued = out.ConcurrencySlot != nil && out.ConcurrencySlot.Status == "awaiting_concurrency_slot" && out.LogPath == ""
			}
			cancel()
			if err != nil || !queued || len(*waiters) != 1 || len(rec.snapshot()) != 0 || held.Load() || sc.queuedAnswers() != 1 || c.acts.Load() != 1 {
				t.Fatalf("queued=%t, %v waiters=%d acts=%d", queued, err, len(*waiters), c.acts.Load())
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
			if c.acts.Load() != 1 || fb.admissionCalledByID[sid] != 1 || fb.hostDispatchCalledByID[sid] != 1 || atomic.LoadInt64(hits) != 0 {
				t.Fatalf("acts=%d admission=%d marker=%d health=%d", c.acts.Load(), fb.admissionCalledByID[sid], fb.hostDispatchCalledByID[sid], atomic.LoadInt64(hits))
			}
			if tc.reason == "" {
				if len(calls) != 1 || len(reports) != 0 || !held.Load() || state != "dispatched" || !argvHasPair(calls[0].argv, "--base-branch", "parent/admitting") ||
					!argvHasPair(calls[0].argv, "--working-dir", dir) || !argvHasPair(calls[0].argv, "--github-repo", "Override/Unused") || !strings.Contains(strings.Join(calls[0].env, "\n"), "FISHHAWK_QUEUE_SENTINEL=after") ||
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

func TestDispatchStage_SpecProvisionSafeDetail(t *testing.T) {
	detachedSpecSafeDetail(t, false)
}

func detachedSpecSafeDetail(t *testing.T, drive bool) {
	t.Helper()
	t.Setenv(specProvisionersEnv, "1")
	dir := specProvisionCheckout(t, "Other/Project")
	prefix := "Group/" + strings.Repeat("a", 74)
	const mismatch = "acceptance_provisioner_checkout_mismatch: the checkout's origin does not match the run repository "
	const invalid = "acceptance_provisioner_checkout_mismatch: the checkout's origin is unusable"
	for _, tc := range []struct{ name, repo, origin, want string }{
		{"bounded_origin", prefix + "Expected", "https://example.invalid/" + prefix + "Actual.git", mismatch + `"` + prefix[:77] + `..."`},
		{"credentials", specDispatchRepo, "https://U_CANARY:P_CANARY@h.invalid/FirstCanary/Group/Other.git", mismatch + `"Acme/Widgets"`},
		{"control", specDispatchRepo, "https://h.invalid/FirstCanary/%0aOther.git", invalid},
		{"invalid", specDispatchRepo, "file:///FirstCanary/Other.git", invalid},
		{"formatting", "Acme/\u202e\nWidgets", "git@h.invalid:FirstCanary/Other.git", mismatch + `"Acme/Widgets"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			realGit(t, dir, "config", "remote.origin.url", tc.origin)
			c := newDetachedSpecCase(t)
			id := uuid.MustParse(c.in.RunID)
			run := c.fb.getRunByID[id]
			run.Repo = tc.repo
			c.fb.getRunByID[id] = run
			c.in.WorkingDir = dir
			r := newResolver(c.srv, nil)
			var raw string
			if drive {
				out, err := c.drive(t.Context(), r, false)
				if err != nil || out.StoppedReason != "acceptance_needs_target" || len(out.StepsTaken) != 1 || !strings.HasPrefix(out.StepsTaken[0].Note, tc.want+" acceptance_provisioner_checkout_mismatch:") {
					t.Fatalf("want %q, got %+v, %v", tc.want, out, err)
				}
				raw = string(mustMarshal(t, out))
			} else {
				out, err := c.dispatch(t.Context(), r, false)
				if err != nil || out.NeedsTarget == nil || out.NeedsTarget.Detail != tc.want {
					t.Fatalf("want %q, got %+v, %v", tc.want, out.NeedsTarget, err)
				}
				raw = string(mustMarshal(t, out))
			}
			for _, bad := range []string{"CANARY", "FirstCanary", "Actual", "Expected", "Other.git", "h.invalid", "%0a", "\u202e", `\u202e`, `\n`} {
				if strings.Contains(raw, bad) {
					t.Errorf("leaked %q in %s", bad, raw)
				}
			}
			if len(c.rec.snapshot()) != 0 || c.acts.Load() != 0 || len(c.fb.hostDispatchCalledByID) != 0 {
				t.Error("mismatch allowed dispatch")
			}
		})
	}
}

// The optional status read must not turn a known refusal into a tool error.
func TestDispatchStage_SpecProvisionRefusalReadback(t *testing.T) {
	t.Setenv(specProvisionersEnv, "1")
	c := newDetachedSpecCase(t)
	id := uuid.MustParse(c.in.RunID)
	c.fb.stagesByRun[id][1].AcceptanceProvisionEntitlement = "not_enabled"
	// Resolution, sibling guard, self-host advisory, then status.
	c.fb.stagesFailOnCall = 4
	out, err := c.dispatch(t.Context(), newResolver(c.srv, nil), false)
	if err != nil || out.NeedsTarget == nil || out.NeedsTarget.Code != "acceptance_provisioner_not_enabled" ||
		out.StageWaitStatus != nil || !strings.Contains(strings.Join(out.Warnings, " "), "post-needs-target stage fetch failed") ||
		len(c.rec.snapshot()) != 0 || c.acts.Load() != 0 || len(c.fb.hostDispatchCalledByID) != 0 {
		t.Fatalf("refusal or readback warning lost: %+v, %v", out, err)
	}
}

func TestDetachedAcceptance_OrdinaryCwdFailure(t *testing.T) {
	for _, drive := range []bool{false, true} {
		t.Run(fmt.Sprintf("drive=%t", drive), func(t *testing.T) {
			c := newDetachedSpecCase(t)
			c.fb.stagesByRun[uuid.MustParse(c.in.RunID)][1].AcceptanceProvisionEntitlement = ""
			r := newResolver(c.srv, nil)
			r.getwd = func() (string, error) { return "", errors.New("cwd unavailable") }
			var err error
			if drive {
				_, err = c.drive(t.Context(), r, false)
			} else {
				_, err = c.dispatch(t.Context(), r, false)
			}
			if err == nil || !strings.Contains(err.Error(), "resolve working_dir from process cwd: cwd unavailable") ||
				c.fb.admissionCalledByID[uuid.MustParse(c.in.StageID)] != 1 || c.acts.Load() != 0 ||
				len(c.fb.hostDispatchCalledByID) != 0 || len(c.rec.snapshot()) != 0 {
				t.Fatalf("expected cwd error after admission without launch effects, got %v", err)
			}
		})
	}
}
