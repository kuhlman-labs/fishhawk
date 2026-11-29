package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kuhlman-labs/fishhawk/runner/internal/agent"
	"github.com/kuhlman-labs/fishhawk/runner/internal/gitops"
	"github.com/kuhlman-labs/fishhawk/runner/internal/upload"
)

// --- #3383 timed-out verify gate ----------------------------------------
//
// Every timed-out case below runs a REAL hanging process (`sleep` under
// `sh`), never a stub that merely prints the trailer or the lead: a control
// that inspected text could not pass them. Every deadline-competing duration
// (the verify timeout, the elapsed upper bound, the sleeper length) derives
// from scaledD (lockholder_test.go) per the #1984 rule; 20ms polls stay
// unscaled.

// A timed-out-gate FIXTURE runs two KINDS of invocation under one deadline,
// and they need DIFFERENT budgets (#3587):
//
//   - The invocation whose expected verdict IS the timeout. A slow spawn
//     cannot change that verdict — a late start still gets killed — so
//     hangVerifyTimeout stays cheap and the suite pays it only once per case.
//   - The invocation that must COMPLETE inside the deadline for the assertion
//     to mean anything: the absorbed first failure (`exit 3`), the passing
//     scoped pre-pass, the fast red control row. Here the deadline is racing
//     `sh` fork/exec plus a file create and a heredoc cat, and 500ms has no
//     margin over spawn latency on a host running the 4-module `go test -race`
//     loop and the gate harnesses. When such an invocation is deadline-killed,
//     runVerifyFixLoop's gateTimedOut break (main.go) fires BEFORE both
//     absorbs, so the fixture's absorb never runs and the test reports a
//     misleading DOWNSTREAM symptom (`formatter invocations = 0, want 1`)
//     rather than the deadline. scaledD does not rescue it: the CI-only 5x
//     factor is 1 on the loaded developer host where it actually fires.
//
// hangVerifyTimeout serves the first role, fastExitSafeVerifyTimeout the
// second. Both stay scaledD-derived per the #1984 rule.

// hangVerifyTimeout is the verify timeout the hanging scripts are run under —
// the invocation whose expected verdict IS the timeout.
func hangVerifyTimeout() time.Duration { return scaledD(500 * time.Millisecond) }

// fastExitSafeVerifyTimeout is the verify timeout for any fixture whose
// verdict depends on an invocation COMPLETING inside the deadline. It is 10x
// hangVerifyTimeout — an order of magnitude over process-spawn jitter, and
// still ~60x under the 300s sleeper, so the LAST invocation's hang remains
// unmistakable. Expressed as a multiple rather than a literal so it
// auto-tracks any future change to the base. A case that also runs the
// stubbed formatter is covered by the same margin: runAutoformat is bounded
// by this very `timeout` at its main.go call site.
func fastExitSafeVerifyTimeout() time.Duration { return 10 * hangVerifyTimeout() }

// hangElapsedBound is the wall-clock bound a timed-out gate must return
// within — an order of magnitude over hangVerifyTimeout so a loaded host
// cannot slip past it, and two orders under the sleeper so a leaked sleeper is
// unmistakable. Every call site asserting it has a HANGING invocation bounded
// by hangVerifyTimeout (or, in TestRunVerifyGate_TimedOutIsCategoryC, the
// row-local scaledD(time.Second)), so the stated ratio holds. It is
// deliberately NOT asserted by a case whose LAST invocation hangs under the
// 10x fastExitSafeVerifyTimeout, where 15s would be only ~3x of margin rather
// than the order of magnitude this rationale claims; those cases rely on the
// group-kill coverage of the seam test above instead. A fast-exit invocation
// under fastExitSafeVerifyTimeout is unaffected — it costs milliseconds.
func hangElapsedBound() time.Duration { return scaledD(15 * time.Second) }

// hangingVerifyScript writes a verify script that prints `prelude` (a
// partial fragment, possibly carrying an infra literal) and then sleeps far
// past every timeout in this file, so only the runner's process-group kill
// can end it.
func hangingVerifyScript(t *testing.T, prelude string) string {
	t.Helper()
	script := filepath.Join(t.TempDir(), "hang.sh")
	mustWrite(t, script, "#!/bin/sh\ncat <<'FISHHAWK_VERIFY_EOF'\n"+prelude+"\nFISHHAWK_VERIFY_EOF\nsleep 300\n")
	return "sh " + script
}

// failThenHangVerifyCmd writes a verify script that prints `first` and exits
// 3 on its FIRST invocation (sentinel outside the worktree), then prints the
// partial `>> > ./runner` fragment and HANGS on every later invocation — the
// shape approval condition (1) names: an absorbable failure whose absorb
// re-run itself times out.
func failThenHangVerifyCmd(t *testing.T, first string) string {
	t.Helper()
	return slowFailThenHangVerifyCmd(t, first, 0)
}

// slowFailThenHangVerifyCmd is failThenHangVerifyCmd with a deliberate
// firstDelay before the FIRST invocation prints and exits 3 — the synthetic
// stand-in for spawn latency on a loaded host. It must be run under
// fastExitSafeVerifyTimeout: a delay over hangVerifyTimeout makes the first
// invocation deadline-killed, which is exactly the #3587 shape.
func slowFailThenHangVerifyCmd(t *testing.T, first string, firstDelay time.Duration) string {
	t.Helper()
	dir := t.TempDir()
	sentinel := filepath.Join(dir, "failed-once")
	script := filepath.Join(dir, "verify.sh")
	delay := ""
	if firstDelay > 0 {
		delay = fmt.Sprintf("  sleep %g\n", firstDelay.Seconds())
	}
	mustWrite(t, script, "#!/bin/sh\n"+
		"if [ ! -e "+sentinel+" ]; then\n"+
		delay+
		"  : > "+sentinel+"\n"+
		"  cat <<'FISHHAWK_VERIFY_EOF'\n"+first+"\nFISHHAWK_VERIFY_EOF\n"+
		"  exit 3\n"+
		"fi\n"+
		"echo '>> > ./runner'\n"+
		"sleep 300\n")
	return "sh " + script
}

// verifyRunPayload decodes the fields of a verify_run event this file asserts on.
type verifyRunPayload struct {
	ExitCode       int    `json:"exit_code"`
	Outcome        string `json:"outcome"`
	Output         string `json:"output"`
	TimedOut       bool   `json:"timed_out"`
	TimeoutSeconds int    `json:"timeout_seconds"`
}

func decodeVerifyRun(t *testing.T, ev agent.Event) verifyRunPayload {
	t.Helper()
	var p verifyRunPayload
	if err := json.Unmarshal(ev.Payload, &p); err != nil {
		t.Fatalf("decode verify_run payload: %v\n%s", err, ev.Payload)
	}
	return p
}

// firstVerifyKilledMsg is the diagnosis every completing-invocation fixture
// shares. Without it a first invocation killed by the deadline reports only a
// downstream symptom (a zero absorb count, a one-short verify_run count), and
// the reader looks for a defect in the absorb branch that is not there.
const firstVerifyKilledMsg = "the fixture's FIRST verify invocation was killed by the deadline " +
	"instead of exiting fast, so the absorb branch was never reached: this is the #3587 shape " +
	"(host load vs. a too-tight fixture deadline), NOT a defect in the absorb branch. " +
	"Raise fastExitSafeVerifyTimeout or reduce host load; see TestRunVerifyFixLoop_AbsorbFixtureToleratesSlowFirstInvocation"

// assertFirstVerifyCompleted is the precondition every absorb-then-hang
// fixture asserts BEFORE its absorb/count assertions: the FIRST verify_run
// must have exited on its own, not been deadline-killed.
func assertFirstVerifyCompleted(t *testing.T, events []agent.Event) {
	t.Helper()
	for _, ev := range events {
		if ev.Kind != "verify_run" {
			continue
		}
		if p := decodeVerifyRun(t, ev); p.TimedOut {
			t.Fatalf("first verify_run timed_out = true (timeout_seconds=%d): %s", p.TimeoutSeconds, firstVerifyKilledMsg)
		}
		return
	}
}

// assertFirstVerifyCompletedInLogs is the same precondition for the one
// fixture that only has a log sink (openPRAndShipArtifact's strict re-verify
// emits verify_run RECORDS, not trace events): a deadline-killed invocation
// reports exit_code -1, a red one its real status.
func assertFirstVerifyCompletedInLogs(t *testing.T, logs string) {
	t.Helper()
	for _, line := range strings.Split(logs, "\n") {
		if !strings.Contains(line, `"event":"verify_run"`) {
			continue
		}
		if strings.Contains(line, `"exit_code":-1`) {
			t.Fatalf("first verify_run record carries exit_code -1: %s\n%s", firstVerifyKilledMsg, line)
		}
		return
	}
}

// (a) The seam under a REAL hanging grandchild: returns within the bound,
// code -1, timedOut true, and the partial line the child printed before the
// kill is retained — which also proves the group kill closed the grandchild's
// inherited pipe (a kill of the direct child alone would block CombinedOutput
// on the sleeper until the 300s expired, failing the bound).
func TestExecBoundedHostArgv_TimeoutKillsGroupAndReportsTimedOut(t *testing.T) {
	start := time.Now()
	out, code, timedOut := execBoundedHostArgv(context.Background(),
		[]string{"sh", "-c", `echo ">> > ./runner"; sleep 300`}, t.TempDir(), os.Environ(), hangVerifyTimeout())
	if elapsed := time.Since(start); elapsed > hangElapsedBound() {
		t.Fatalf("seam returned after %s, want within %s (the process group was not killed)", elapsed, hangElapsedBound())
	}
	if !timedOut {
		t.Errorf("timedOut = false, want true for the runner's own deadline")
	}
	if code != -1 {
		t.Errorf("exit code = %d, want -1 for a killed command", code)
	}
	if !strings.Contains(out, ">> > ./runner") {
		t.Errorf("partial output before the kill must be retained, got %q", out)
	}

	// Control row: a fast non-zero exit is NOT a timeout. It must COMPLETE
	// inside its deadline or the row asserts nothing, so it takes the
	// fast-exit-safe budget (which costs nothing: it exits immediately).
	out, code, timedOut = execBoundedHostArgv(context.Background(),
		[]string{"sh", "-c", "echo red; exit 3"}, t.TempDir(), os.Environ(), fastExitSafeVerifyTimeout())
	if timedOut || code != 3 || strings.TrimSpace(out) != "red" {
		t.Errorf("fast exit 3 = (%q, %d, %v), want (red, 3, false)", out, code, timedOut)
	}
}

// (b) A PARENT-context cancellation mid-run (a runner shutdown) with a long
// timeout is (-1, false): only the runner's OWN per-exec deadline is a
// timeout.
func TestExecBoundedHostArgv_ParentCancelIsNotTimedOut(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(scaledD(200 * time.Millisecond))
		cancel()
	}()
	start := time.Now()
	_, code, timedOut := execBoundedHostArgv(ctx,
		[]string{"sh", "-c", "sleep 300"}, t.TempDir(), os.Environ(), scaledD(time.Hour))
	if elapsed := time.Since(start); elapsed > hangElapsedBound() {
		t.Fatalf("seam returned after %s, want within %s", elapsed, hangElapsedBound())
	}
	if timedOut {
		t.Errorf("timedOut = true for a parent cancellation, want false")
	}
	if code != -1 {
		t.Errorf("exit code = %d, want -1", code)
	}
}

// (c) runVerifyCommittedTree on a hanging script: disposition gateTimedOut,
// outcome failed, the output ENDS with the trailer naming the timeout, the
// elapsed time, the form and the last captured line, and the verify_run
// payload carries timed_out:true / exit_code -1.
func TestRunVerifyCommittedTree_TimedOutDispositionAndTrailer(t *testing.T) {
	repo, _, _ := verifiedTreeRepo(t)
	head := commitAgentChange(t, repo)
	cmd := hangingVerifyScript(t, ">> > ./runner")
	start := time.Now()
	ev, out, outcome, disp := runVerifyCommittedTree(context.Background(), cmd, repo, head, hangVerifyTimeout(), nil)
	if elapsed := time.Since(start); elapsed > hangElapsedBound() {
		t.Fatalf("gate returned after %s, want within %s", elapsed, hangElapsedBound())
	}
	if disp != gateTimedOut {
		t.Fatalf("disposition = %s, want timed_out", disp)
	}
	if outcome != "failed" {
		t.Errorf("outcome = %q, want failed", outcome)
	}
	trailerStart := strings.Index(out, "--- fishhawk-runner: verify TERMINATED, no verdict ---")
	if trailerStart < 0 {
		t.Fatalf("output lacks the trailer marker:\n%s", out)
	}
	if !strings.HasPrefix(out, ">> > ./runner\n") {
		t.Errorf("the partial fragment must precede the trailer: %q", out)
	}
	trailer := out[trailerStart:]
	for _, want := range []string{
		verifyGateTimedOutLead + ": " + fmt.Sprintf("%q", cmd),
		"(full form)",
		"executor.verify.timeout (" + hangVerifyTimeout().String() + ")",
		`last captured line: ">> > ./runner"`,
		"NO verdict was reached",
		"output above is INCOMPLETE",
		"ABSENCE of FAIL lines proves nothing",
	} {
		if !strings.Contains(trailer, want) {
			t.Errorf("trailer lacks %q:\n%s", want, trailer)
		}
	}
	if !strings.HasSuffix(out, "\n") || strings.TrimSpace(out[trailerStart:]) == "" {
		t.Errorf("the trailer must be the LAST thing in the output: %q", out)
	}
	p := decodeVerifyRun(t, ev)
	if !p.TimedOut || p.ExitCode != -1 || p.Outcome != "failed" {
		t.Errorf("verify_run payload = %+v, want timed_out:true exit_code:-1 outcome:failed", p)
	}
	if p.TimeoutSeconds != int(hangVerifyTimeout()/time.Second) {
		t.Errorf("timeout_seconds = %d, want %d", p.TimeoutSeconds, int(hangVerifyTimeout()/time.Second))
	}
	if !strings.HasSuffix(p.Output, trailer) {
		t.Errorf("verify_run output must carry the trailer")
	}
}

// commitAgentChange commits the fixture's dirty in-scope edit and returns
// HEAD, so runVerifyCommittedTree has a committed SHA to clone.
func commitAgentChange(t *testing.T, repo string) string {
	t.Helper()
	for _, args := range [][]string{{"add", "-A"}, {"commit", "-m", "agent change", "--no-verify"}} {
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	head, err := gitRevParseHEAD(context.Background(), repo)
	if err != nil {
		t.Fatal(err)
	}
	return head
}

// assertFixLoopTimedOut holds the assertions every timed-out fix-loop case
// shares: category C, the timed-out lead, the fix agent never invoked, exactly
// wantVerifyRuns verify_run events, no absorb events after the timeout, one
// verify_gate_timed_out log line + trace event, verify_summary failed with the
// lead as detail, and an empty verified tree.
func assertFixLoopTimedOut(t *testing.T, res agent.Result, invoker *fakeInvoker, reinvoked bool, tree string, logs, form string, wantVerifyRuns int) {
	t.Helper()
	if invoker.callIdx != 0 {
		t.Errorf("fix agent invoked %d time(s), want 0 — a no-verdict output must never reach it", invoker.callIdx)
	}
	if reinvoked {
		t.Error("reinvoked = true, want false")
	}
	if tree != "" {
		t.Errorf("verified tree = %q, want empty", tree)
	}
	if res.OK {
		t.Error("res.OK = true, want false")
	}
	if res.FailureCategory != "C" {
		t.Errorf("FailureCategory = %q, want C", res.FailureCategory)
	}
	if !strings.HasPrefix(res.FailureReason, verifyGateTimedOutLead+": ") {
		t.Errorf("FailureReason must begin with %q, got %q", verifyGateTimedOutLead+": ", res.FailureReason)
	}
	if !strings.Contains(res.FailureReason, "NO verdict") {
		t.Errorf("FailureReason must carry the trailer's NO verdict statement:\n%s", res.FailureReason)
	}
	if !strings.Contains(res.FailureReason, "("+form+" form)") {
		t.Errorf("FailureReason must name the %s form:\n%s", form, res.FailureReason)
	}
	if n := countEvents(res.Events, "verify_run"); n != wantVerifyRuns {
		t.Errorf("verify_run events = %d, want %d", n, wantVerifyRuns)
	}
	if n := countEvents(res.Events, "verify_autoformatted"); n != 0 {
		t.Errorf("verify_autoformatted events = %d, want 0", n)
	}
	if n := countEvents(res.Events, "verify_gate_timed_out"); n != 1 {
		t.Errorf("verify_gate_timed_out trace events = %d, want 1", n)
	}
	if n := strings.Count(logs, `"event":"verify_gate_timed_out"`); n != 1 {
		t.Errorf("verify_gate_timed_out log lines = %d, want 1:\n%s", n, logs)
	}
	if !strings.Contains(logs, `"event":"verify_gate_timed_out"`) || !strings.Contains(logs, `"form":"`+form+`"`) {
		t.Errorf("verify_gate_timed_out log line must name form %q:\n%s", form, logs)
	}
	if strings.Contains(logs, `"event":"verify_fix_reinvoke"`) {
		t.Errorf("no verify_fix_reinvoke may be logged for a timed-out gate:\n%s", logs)
	}
	var summaries int
	for _, ev := range res.Events {
		if ev.Kind != "verify_summary" {
			continue
		}
		summaries++
		var s struct {
			Outcome string `json:"outcome"`
			Detail  string `json:"detail"`
		}
		_ = json.Unmarshal(ev.Payload, &s)
		if s.Outcome != "failed" {
			t.Errorf("verify_summary outcome = %q, want failed", s.Outcome)
		}
		if !strings.HasPrefix(s.Detail, verifyGateTimedOutLead+": ") {
			t.Errorf("verify_summary detail must begin with the lead, got %q", s.Detail)
		}
	}
	if summaries != 1 {
		t.Errorf("verify_summary events = %d, want exactly 1", summaries)
	}
}

// (e) The fix loop on a hanging verify: category C without ever invoking the
// fix agent, exactly ONE verify_run, no absorb, the lead + trailer in the
// reason. Counterfactual: deleting the `case gateTimedOut` break in
// runVerifyFixLoop invokes the fake and demotes category A.
func TestRunVerifyFixLoop_TimedOutIsCategoryCWithoutFixInvoke(t *testing.T) {
	repo, _, _ := verifiedTreeRepo(t)
	cfg := verifiedTreeCfg(repo, hangingVerifyScript(t, ">> > ./runner"))
	cfg.verifyMaxIterations = 1
	cfg.verifyTimeout = hangVerifyTimeout()
	res := agent.Result{OK: true}
	invoker := &fakeInvoker{canned: agent.Result{OK: true}}
	var logSink strings.Builder
	start := time.Now()
	reinvoked, tree, err := runVerifyFixLoop(context.Background(), &cfg, nil, "", invoker, agent.Invocation{}, &res, &logSink)
	if elapsed := time.Since(start); elapsed > hangElapsedBound() {
		t.Fatalf("loop returned after %s, want within %s", elapsed, hangElapsedBound())
	}
	if err != nil {
		t.Fatalf("runVerifyFixLoop: %v\n%s", err, logSink.String())
	}
	assertFixLoopTimedOut(t, res, invoker, reinvoked, tree, logSink.String(), verifyFormFull, 1)
	if n := countEvents(res.Events, "verify_infra_flake_retry"); n != 0 {
		t.Errorf("verify_infra_flake_retry events = %d, want 0", n)
	}
	if !strings.Contains(res.FailureReason, "--- fishhawk-runner: verify TERMINATED, no verdict ---") {
		t.Errorf("FailureReason must end with the trailer:\n%s", res.FailureReason)
	}
}

// (f) The scoped/full asymmetry the issue documents: a Go scope whose SCOPED
// pre-pass passes and whose FULL re-verify hangs names form "full" in the
// reason and the log line.
func TestRunVerifyFixLoop_TimedOutFullFormNamesTheForm(t *testing.T) {
	cfg, _ := verifyFixLoopScopeFixture(t, verifyScopeGoFiles, 0, 0)
	script := filepath.Join(t.TempDir(), "scoped-ok-full-hangs.sh")
	mustWrite(t, script, "#!/bin/sh\nif [ -n \"$"+verifyPackagesEnvVar+"\" ]; then exit 0; fi\necho '>> > ./runner'\nsleep 300\n")
	cfg.verifyCmd = "sh " + script
	// The subject is a timed-out FULL form AFTER a passing scoped pre-pass, so
	// pin the pre-#5693 shape (always) rather than the auto first-iteration skip.
	cfg.scopedPrepass = scopedPrepassAlways
	// The SCOPED pre-pass must exit 0 inside the deadline or the test collapses
	// to one verify_run naming the scoped form (#3587).
	cfg.verifyTimeout = fastExitSafeVerifyTimeout()
	res := agent.Result{OK: true}
	invoker := &fakeInvoker{canned: agent.Result{OK: true}}
	var logSink strings.Builder
	reinvoked, tree, err := runVerifyFixLoop(context.Background(), &cfg, nil, "", invoker, agent.Invocation{}, &res, &logSink)
	if err != nil {
		t.Fatalf("runVerifyFixLoop: %v\n%s", err, logSink.String())
	}
	assertFirstVerifyCompleted(t, res.Events)
	// Two verify_run events: the passing scoped pre-pass and the hanging full form.
	assertFixLoopTimedOut(t, res, invoker, reinvoked, tree, logSink.String(), verifyFormFull, 2)
	if strings.Contains(res.FailureReason, "(scoped form)") {
		t.Errorf("the deciding run was the FULL form; reason must not name scoped:\n%s", res.FailureReason)
	}
}

// (g) A timed-out output that HAPPENS to carry an infra literal (the #2645
// lint-lock signature the absorb predicate matches) still does not absorb:
// the timed-out break sits BEFORE the infra absorb, so exactly one verify_run.
func TestRunVerifyFixLoop_TimedOutOutputWithInfraLiteralDoesNotAbsorb(t *testing.T) {
	repo, _, _ := verifiedTreeRepo(t)
	cfg := verifiedTreeCfg(repo, hangingVerifyScript(t, lintLockOutput2645))
	cfg.verifyMaxIterations = 1
	cfg.verifyTimeout = hangVerifyTimeout()
	if !isVerifyInfraFailure(lintLockOutput2645) {
		t.Fatal("fixture precondition: the prelude must match the absorb predicate")
	}
	res := agent.Result{OK: true}
	invoker := &fakeInvoker{canned: agent.Result{OK: true}}
	var logSink strings.Builder
	reinvoked, tree, err := runVerifyFixLoop(context.Background(), &cfg, nil, "", invoker, agent.Invocation{}, &res, &logSink)
	if err != nil {
		t.Fatalf("runVerifyFixLoop: %v\n%s", err, logSink.String())
	}
	assertFixLoopTimedOut(t, res, invoker, reinvoked, tree, logSink.String(), verifyFormFull, 1)
	if n := countEvents(res.Events, "verify_infra_flake_retry"); n != 0 {
		t.Errorf("verify_infra_flake_retry events = %d, want 0 — a timed-out fragment must never buy a second full-timeout run", n)
	}
}

// Approval condition (1), fix-loop INFRA absorb: the first verify fails with
// an infra literal (absorbed, re-run in place), and the absorb re-run itself
// TIMES OUT. The LAST execution's disposition governs: category C with the
// timed-out lead, the fix agent never invoked, two verify_run events, one
// verify_infra_flake_retry (the absorb DID fire) and one verify_gate_timed_out.
func TestRunVerifyFixLoop_InfraAbsorbRerunTimedOutIsCategoryC(t *testing.T) {
	repo, _, _ := verifiedTreeRepo(t)
	cfg := verifiedTreeCfg(repo, failThenHangVerifyCmd(t, lintLockOutput2645))
	cfg.verifyMaxIterations = 1
	// The absorbed FIRST failure must exit 3 inside the deadline (#3587).
	cfg.verifyTimeout = fastExitSafeVerifyTimeout()
	res := agent.Result{OK: true}
	invoker := &fakeInvoker{canned: agent.Result{OK: true}}
	var logSink strings.Builder
	reinvoked, tree, err := runVerifyFixLoop(context.Background(), &cfg, nil, "", invoker, agent.Invocation{}, &res, &logSink)
	if err != nil {
		t.Fatalf("runVerifyFixLoop: %v\n%s", err, logSink.String())
	}
	assertFirstVerifyCompleted(t, res.Events)
	assertFixLoopTimedOut(t, res, invoker, reinvoked, tree, logSink.String(), verifyFormFull, 2)
	if n := countEvents(res.Events, "verify_infra_flake_retry"); n != 1 {
		t.Errorf("verify_infra_flake_retry events = %d, want 1 (the first failure WAS absorbed)", n)
	}
}

// #3587 MARGIN PIN. The fixture's FIRST invocation deliberately sleeps
// scaledD(1s) before printing the infra literal and exiting 3 — well ABOVE
// hangVerifyTimeout's 500ms budget and well BELOW fastExitSafeVerifyTimeout's
// 5s — so the absorb still fires and the LAST invocation's hang still governs.
// Reducing fastExitSafeVerifyTimeout back toward the flaky value fails this
// test DETERMINISTICALLY instead of intermittently under load, which is what
// the #1169 done-means rule requires of a margin.
//
// What it proves and what it does NOT: it pins the COMPLETION MARGIN only.
// It does NOT probe deadline independence across invocations — at a 5s budget
// a hypothetically shared deadline would still leave ~4s after the 1s sleep,
// so the hang would time out and every assertion below would hold either way.
// Deadline independence rests on execBoundedHostArgv building a FRESH
// context.WithTimeout(ctx, timeout) per invocation (main.go).
//
// It uses the INFRA absorb rather than the auto-format absorb so it does not
// also depend on the global autoformatBinary stub.
func TestRunVerifyFixLoop_AbsorbFixtureToleratesSlowFirstInvocation(t *testing.T) {
	slow := scaledD(1 * time.Second)
	if slow <= hangVerifyTimeout() {
		t.Fatalf("pin precondition: the first-invocation delay (%s) must exceed hangVerifyTimeout (%s)", slow, hangVerifyTimeout())
	}
	if slow >= fastExitSafeVerifyTimeout() {
		t.Fatalf("pin precondition: the first-invocation delay (%s) must sit under fastExitSafeVerifyTimeout (%s)", slow, fastExitSafeVerifyTimeout())
	}
	repo, _, _ := verifiedTreeRepo(t)
	cfg := verifiedTreeCfg(repo, slowFailThenHangVerifyCmd(t, lintLockOutput2645, slow))
	cfg.verifyMaxIterations = 1
	cfg.verifyTimeout = fastExitSafeVerifyTimeout()
	res := agent.Result{OK: true}
	invoker := &fakeInvoker{canned: agent.Result{OK: true}}
	var logSink strings.Builder
	reinvoked, tree, err := runVerifyFixLoop(context.Background(), &cfg, nil, "", invoker, agent.Invocation{}, &res, &logSink)
	if err != nil {
		t.Fatalf("runVerifyFixLoop: %v\n%s", err, logSink.String())
	}
	assertFirstVerifyCompleted(t, res.Events)
	assertFixLoopTimedOut(t, res, invoker, reinvoked, tree, logSink.String(), verifyFormFull, 2)
	if n := countEvents(res.Events, "verify_infra_flake_retry"); n != 1 {
		t.Errorf("verify_infra_flake_retry events = %d, want 1 — a slow-but-completing first invocation must still be absorbed", n)
	}
}

// Approval condition (1), fix-loop AUTO-FORMAT absorb: the first verify fails
// with a format-only lint output (absorbed: the stubbed formatter reformats
// the in-scope file and the loop re-verifies), and that re-verify TIMES OUT.
// Category C, timed-out lead, fix agent never invoked, one verify_autoformatted
// event followed by the timed-out verify_run.
func TestRunVerifyFixLoop_AutoformatAbsorbRerunTimedOutIsCategoryC(t *testing.T) {
	_, cfg := autoformatRepo(t, failThenHangVerifyCmd(t, gofmtOnlyLintOutput))
	// The absorbed FIRST failure must exit 3 inside the deadline (#3587). This
	// value ALSO bounds runAutoformat — main.go runs the formatter under the
	// same `timeout` — so the stub formatter's own spawn shares the margin.
	cfg.verifyTimeout = fastExitSafeVerifyTimeout()
	count := stubFormatter(t, `printf 'package p\n' > fmtme.go; exit 0`)
	res := agent.Result{OK: true}
	invoker := &fakeInvoker{canned: agent.Result{OK: true}}
	var logSink strings.Builder
	reinvoked, tree, err := runVerifyFixLoop(context.Background(), &cfg, nil, "", invoker, agent.Invocation{}, &res, &logSink)
	if err != nil {
		t.Fatalf("runVerifyFixLoop: %v\n%s", err, logSink.String())
	}
	assertFirstVerifyCompleted(t, res.Events)
	if n := count(); n != 1 {
		t.Fatalf("formatter invocations = %d, want 1 (the format-only failure WAS absorbed)", n)
	}
	// assertFixLoopTimedOut asserts zero verify_autoformatted; here exactly one
	// is expected, so check the shared invariants by hand for that field.
	if invoker.callIdx != 0 || reinvoked || tree != "" || res.OK {
		t.Errorf("(invoked=%d reinvoked=%v tree=%q ok=%v), want (0 false \"\" false)", invoker.callIdx, reinvoked, tree, res.OK)
	}
	if res.FailureCategory != "C" || !strings.HasPrefix(res.FailureReason, verifyGateTimedOutLead+": ") {
		t.Errorf("category/reason = %q / %q, want C with the timed-out lead", res.FailureCategory, res.FailureReason)
	}
	if n := countEvents(res.Events, "verify_autoformatted"); n != 1 {
		t.Errorf("verify_autoformatted events = %d, want 1", n)
	}
	if n := countEvents(res.Events, "verify_run"); n != 2 {
		t.Errorf("verify_run events = %d, want 2", n)
	}
	if n := countEvents(res.Events, "verify_gate_timed_out"); n != 1 {
		t.Errorf("verify_gate_timed_out events = %d, want 1", n)
	}
}

// (h) The single-shot committed gate on a hanging verify whose partial output
// carries the testcontainers 'context deadline exceeded after' infra literal
// (approval condition 3: the fixture must REACH the guarded absorb branch, so
// deleting the `!timedOut` absorb guard yields a second verify_run): the error
// wraps ErrVerifyInfraFailure AND errVerifyGateTimedOut, NOT
// ErrCommittedTestsFailed; committedGateFailureCategory C; exactly one
// verify_run; no absorb event.
func TestRunVerifyGateCommitted_TimedOutIsCategoryCNoAbsorb(t *testing.T) {
	repo, _, _ := verifiedTreeRepo(t)
	prelude := ">>> ./backend\nwait until ready: mapped port: check target: retries: 9, elapsed: 30s: context deadline exceeded after 9 retries\n>> > ./runner"
	if !isVerifyInfraFailure(prelude) {
		t.Fatal("fixture precondition: the prelude must match the absorb predicate")
	}
	cfg := verifiedTreeCfg(repo, hangingVerifyScript(t, prelude))
	cfg.verifyTimeout = hangVerifyTimeout()
	var logSink strings.Builder
	start := time.Now()
	events, tree, err := runVerifyGateCommitted(context.Background(), cfg, &logSink)
	if elapsed := time.Since(start); elapsed > hangElapsedBound() {
		t.Fatalf("gate returned after %s, want within %s", elapsed, hangElapsedBound())
	}
	if !errors.Is(err, gitops.ErrVerifyInfraFailure) || !errors.Is(err, errVerifyGateTimedOut) {
		t.Fatalf("err = %v, want ErrVerifyInfraFailure + errVerifyGateTimedOut", err)
	}
	if errors.Is(err, gitops.ErrCommittedTestsFailed) {
		t.Errorf("a timed-out gate must NOT wrap ErrCommittedTestsFailed: %v", err)
	}
	if got := committedGateFailureCategory(err); got != "C" {
		t.Errorf("committedGateFailureCategory = %q, want C", got)
	}
	if tree != "" {
		t.Errorf("verified tree = %q, want empty", tree)
	}
	if !strings.Contains(err.Error(), verifyGateTimedOutLead+": ") {
		t.Errorf("error must carry the timed-out lead: %v", err)
	}
	if n := countEvents(events, "verify_run"); n != 1 {
		t.Errorf("verify_run events = %d, want exactly 1 (no absorb re-run)", n)
	}
	if n := countEvents(events, "verify_infra_flake_retry"); n != 0 {
		t.Errorf("verify_infra_flake_retry events = %d, want 0", n)
	}
	if n := countEvents(events, "verify_gate_timed_out"); n != 1 {
		t.Errorf("verify_gate_timed_out events = %d, want 1", n)
	}
	if !strings.Contains(logSink.String(), `"event":"verify_gate_timed_out"`) {
		t.Errorf("missing verify_gate_timed_out log line:\n%s", logSink.String())
	}
}

// Approval condition (1), single-shot gate: the first verify fails with an
// infra literal (absorbed), and the absorb re-run TIMES OUT. The LAST
// execution's disposition governs: ErrVerifyInfraFailure + errVerifyGateTimedOut,
// category C, two verify_run events plus the absorb event.
func TestRunVerifyGateCommitted_InfraAbsorbRerunTimedOutIsCategoryC(t *testing.T) {
	repo, _, _ := verifiedTreeRepo(t)
	cfg := verifiedTreeCfg(repo, failThenHangVerifyCmd(t, lintLockOutput2645))
	// The absorbed FIRST failure must exit 3 inside the deadline (#3587).
	cfg.verifyTimeout = fastExitSafeVerifyTimeout()
	var logSink strings.Builder
	events, _, err := runVerifyGateCommitted(context.Background(), cfg, &logSink)
	assertFirstVerifyCompleted(t, events)
	if !errors.Is(err, gitops.ErrVerifyInfraFailure) || !errors.Is(err, errVerifyGateTimedOut) {
		t.Fatalf("err = %v, want ErrVerifyInfraFailure + errVerifyGateTimedOut", err)
	}
	if errors.Is(err, gitops.ErrCommittedTestsFailed) {
		t.Errorf("must NOT wrap ErrCommittedTestsFailed: %v", err)
	}
	if got := committedGateFailureCategory(err); got != "C" {
		t.Errorf("committedGateFailureCategory = %q, want C", got)
	}
	if !strings.Contains(err.Error(), verifyGateTimedOutLead+": ") {
		t.Errorf("error must lead with the timed-out lead: %v", err)
	}
	if n := countEvents(events, "verify_run"); n != 2 {
		t.Errorf("verify_run events = %d, want 2", n)
	}
	if n := countEvents(events, "verify_infra_flake_retry"); n != 1 {
		t.Errorf("verify_infra_flake_retry events = %d, want 1", n)
	}
	if n := countEvents(events, "verify_gate_timed_out"); n != 1 {
		t.Errorf("verify_gate_timed_out events = %d, want 1", n)
	}
}

// (i) The #960 strict re-verify on the #2645 mismatch fixture with a HANGING
// re-verify — cross-layer: exec seam → disposition → gate classification →
// push decision. ErrVerifyInfraFailure (not ErrPushedTreeNotVerified),
// pushFailureCategory C, OpenPR never called, the branch absent from the bare
// remote, exactly ONE verify_run log record (no absorb re-run), and the lead
// names the timeout.
func TestOpenPRAndShipArtifact_VerifiedTreeMismatch_TimedOutReverifyClassifiesCategoryC(t *testing.T) {
	repo, bare, branch := verifiedTreeRepo(t)
	fpr := withFakePROpenerOnly(t)
	fu := newFakeUploader(t)
	issued, err := fu.IssueKey(context.Background(), verifiedTreeRunID, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	_, verifiedTree, gerr := runVerifyGateCommitted(context.Background(), verifiedTreeCfg(repo, "true"), os.Stderr)
	if gerr != nil || verifiedTree == "" {
		t.Fatalf("gate: tree=%q err=%v", verifiedTree, gerr)
	}
	moveBareMain(t, bare)

	var logSink strings.Builder
	cfg := verifiedTreeCfg(repo, hangingVerifyScript(t, ">> > ./runner"))
	cfg.verifyTimeout = hangVerifyTimeout()
	err = openPRAndShipArtifact(context.Background(), cfg, &logSink, fu, issued, "", false, false, nil, false, verifiedTree, "", nil, nil, nil, nil)
	if !errors.Is(err, gitops.ErrVerifyInfraFailure) {
		t.Fatalf("err = %v, want ErrVerifyInfraFailure", err)
	}
	if errors.Is(err, gitops.ErrPushedTreeNotVerified) {
		t.Errorf("a timed-out re-verify must NOT wrap ErrPushedTreeNotVerified: %v", err)
	}
	if got := pushFailureCategory(err); got != "C" {
		t.Errorf("pushFailureCategory = %q, want C", got)
	}
	if !strings.Contains(err.Error(), verifyGateTimedOutLead+": ") || !strings.Contains(err.Error(), hangVerifyTimeout().String()) {
		t.Errorf("error must lead with the timed-out lead naming the timeout: %v", err)
	}
	logs := logSink.String()
	if n := strings.Count(logs, `"event":"verify_run"`); n != 1 {
		t.Errorf("verify_run log records = %d, want exactly 1 (no absorb re-run)", n)
	}
	if n := strings.Count(logs, `"event":"verify_infra_flake_retry"`); n != 0 {
		t.Errorf("verify_infra_flake_retry log lines = %d, want 0", n)
	}
	if n := strings.Count(logs, `"event":"verify_gate_timed_out"`); n != 1 {
		t.Errorf("verify_gate_timed_out log lines = %d, want 1:\n%s", n, logs)
	}
	if fpr.gotArgs != nil {
		t.Error("OpenPR must not run — the classification changes the recovery verb, never the push decision")
	}
	if out, rerr := exec.Command("git", "--git-dir="+bare, "rev-parse", "--verify", "refs/heads/"+branch).Output(); rerr == nil {
		t.Errorf("run branch %s reached the bare remote despite the blocked push (tip %s)", branch, strings.TrimSpace(string(out)))
	}
}

// Approval condition (1), #960 strict re-verify: the first re-verify fails
// with an infra literal (absorbed), and the absorb re-run TIMES OUT. The LAST
// execution's disposition governs: ErrVerifyInfraFailure with the timed-out
// lead, category C, two verify_run records, one absorb line, OpenPR never
// called, branch absent from the remote.
func TestOpenPRAndShipArtifact_VerifiedTreeMismatch_InfraAbsorbRerunTimedOutIsCategoryC(t *testing.T) {
	repo, bare, branch := verifiedTreeRepo(t)
	fpr := withFakePROpenerOnly(t)
	fu := newFakeUploader(t)
	issued, err := fu.IssueKey(context.Background(), verifiedTreeRunID, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	_, verifiedTree, gerr := runVerifyGateCommitted(context.Background(), verifiedTreeCfg(repo, "true"), os.Stderr)
	if gerr != nil || verifiedTree == "" {
		t.Fatalf("gate: tree=%q err=%v", verifiedTree, gerr)
	}
	moveBareMain(t, bare)

	var logSink strings.Builder
	cfg := verifiedTreeCfg(repo, failThenHangVerifyCmd(t, lintLockOutput2645))
	// The absorbed FIRST re-verify must exit 3 inside the deadline (#3587).
	cfg.verifyTimeout = fastExitSafeVerifyTimeout()
	err = openPRAndShipArtifact(context.Background(), cfg, &logSink, fu, issued, "", false, false, nil, false, verifiedTree, "", nil, nil, nil, nil)
	assertFirstVerifyCompletedInLogs(t, logSink.String())
	if !errors.Is(err, gitops.ErrVerifyInfraFailure) {
		t.Fatalf("err = %v, want ErrVerifyInfraFailure", err)
	}
	if errors.Is(err, gitops.ErrPushedTreeNotVerified) {
		t.Errorf("must NOT wrap ErrPushedTreeNotVerified: %v", err)
	}
	if got := pushFailureCategory(err); got != "C" {
		t.Errorf("pushFailureCategory = %q, want C", got)
	}
	if !strings.Contains(err.Error(), verifyGateTimedOutLead+": ") {
		t.Errorf("error must lead with the timed-out lead: %v", err)
	}
	logs := logSink.String()
	if n := strings.Count(logs, `"event":"verify_run"`); n != 2 {
		t.Errorf("verify_run log records = %d, want 2", n)
	}
	if n := strings.Count(logs, `"event":"verify_infra_flake_retry"`); n != 1 {
		t.Errorf("verify_infra_flake_retry log lines = %d, want 1", n)
	}
	if n := strings.Count(logs, `"event":"verify_gate_timed_out"`); n != 1 {
		t.Errorf("verify_gate_timed_out log lines = %d, want 1:\n%s", n, logs)
	}
	if fpr.gotArgs != nil {
		t.Error("OpenPR must not run")
	}
	if out, rerr := exec.Command("git", "--git-dir="+bare, "rev-parse", "--verify", "refs/heads/"+branch).Output(); rerr == nil {
		t.Errorf("run branch %s reached the bare remote despite the blocked push (tip %s)", branch, strings.TrimSpace(string(out)))
	}
}

// (j) The WORKING-TREE gate driven through the production run() call site —
// the path plan / --no-pr stages take (approval condition 3): a spec-sourced
// verify command that hangs demotes the stage category C with the timed-out
// lead, and the bundle's verify_run carries timed_out:true; the control row
// (a fast `exit 3`) stays category A. Hard-coding `A` back at the call site
// reddens the first row.
func TestRunVerifyGate_TimedOutIsCategoryC(t *testing.T) {
	// Per-row timeout, not one shared value (#3587): the hanging row's verdict
	// IS the timeout so it stays cheap, while the fast-red row must COMPLETE
	// inside its deadline or it silently becomes a second hanging row. Both
	// integer-truncate to a NON-ZERO second count (1/5 and 5/25 under scaledD);
	// VerifyTimeoutSeconds == 0 would fall back to the production 10-minute
	// default and make the row vacuous.
	for _, tc := range []struct {
		name, cmd, wantCategory string
		wantTimedOut            bool
		timeout                 time.Duration
	}{
		{"hanging verify → C", `echo ">> > ./runner"; sleep 300`, "C", true, scaledD(time.Second)},
		{"fast red verify → A", "echo red; exit 3", "A", false, fastExitSafeVerifyTimeout()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if secs := int(tc.timeout / time.Second); secs == 0 {
				t.Fatalf("row timeout %s truncates to 0 seconds — the row would silently take the production 10-minute default", tc.timeout)
			}
			bundlePath := filepath.Join(t.TempDir(), "trace.jsonl.gz")
			withFakeInvoker(t, &fakeInvoker{canned: agent.Result{OK: true}})
			fu := newFakeUploader(t)
			fu.promptResp = &upload.FetchedPrompt{
				StageID:              "22222222-3333-4444-5555-666666666666",
				StageType:            "plan",
				Prompt:               "Hello agent.",
				PromptHash:           "deadbeef",
				VerifyCommand:        tc.cmd,
				VerifyTimeoutSeconds: int(tc.timeout / time.Second),
			}
			withFakeUploader(t, fu)

			var stderr strings.Builder
			start := time.Now()
			got := run([]string{
				"--run-id", "11111111-2222-3333-4444-555555555555",
				"--backend-url", "https://api.fishhawk.test",
				"--workflow", "feature_change", "--stage", "plan",
				"--stage-id", "22222222-3333-4444-5555-666666666666",
				"--fetch-prompt",
				"--bundle-out", bundlePath,
			}, &stderr)
			if elapsed := time.Since(start); elapsed > hangElapsedBound() {
				t.Fatalf("run returned after %s, want within %s", elapsed, hangElapsedBound())
			}
			if got != exitFailure {
				t.Fatalf("run = %d, want exitFailure:\n%s", got, stderr.String())
			}
			logs := stderr.String()
			if !strings.Contains(logs, `"category":"`+tc.wantCategory+`"`) {
				t.Errorf("expected category %s in the completion line:\n%s", tc.wantCategory, logs)
			}
			if tc.wantTimedOut && !strings.Contains(logs, `"reason":"`+verifyGateTimedOutLead+`: `) {
				t.Errorf("completion reason must begin with the timed-out lead:\n%s", logs)
			}
			data, err := os.ReadFile(bundlePath)
			if err != nil {
				t.Fatalf("bundle not written: %v", err)
			}
			_, events, _, err := openBundleForTest(data)
			if err != nil {
				t.Fatalf("open bundle: %v", err)
			}
			var saw bool
			for _, ev := range events {
				if ev.Kind != "verify_run" {
					continue
				}
				saw = true
				var p verifyRunPayload
				_ = json.Unmarshal(ev.Data, &p)
				if p.TimedOut != tc.wantTimedOut || p.Outcome != "failed" {
					t.Errorf("verify_run payload = %+v, want timed_out=%v outcome=failed", p, tc.wantTimedOut)
				}
				if tc.wantTimedOut && !strings.Contains(p.Output, "--- fishhawk-runner: verify TERMINATED, no verdict ---") {
					t.Errorf("verify_run output must end with the trailer:\n%s", p.Output)
				}
			}
			if !saw {
				t.Errorf("no verify_run event in the bundle:\n%+v", events)
			}
		})
	}
}

// TestWorkingTreeGateFailureCategory pins the call-site mapping's table.
func TestWorkingTreeGateFailureCategory(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{
		{fmt.Errorf("%w: killed", errVerifyGateTimedOut), "C"},
		{errors.New("verify gate failed: false exited 1"), "A"},
	} {
		if got := workingTreeGateFailureCategory(tc.err); got != tc.want {
			t.Errorf("workingTreeGateFailureCategory(%v) = %q, want %q", tc.err, got, tc.want)
		}
	}
}

// (k) Pure helpers.
func TestVerifyTimeoutTrailer(t *testing.T) {
	got := verifyTimeoutTrailer("scripts/test verify", "scoped", 40*time.Minute, 40*time.Minute+3*time.Second, "ok\n>> > ./runner\n\n")
	if !strings.HasPrefix(got, "\n--- fishhawk-runner: verify TERMINATED, no verdict ---\n"+verifyGateTimedOutLead+": ") {
		t.Errorf("trailer must open with the marker and the lead:\n%s", got)
	}
	for _, want := range []string{
		`"scripts/test verify" (scoped form)`,
		"after 40m3s",
		"executor.verify.timeout (40m0s)",
		`last captured line: ">> > ./runner"`,
		"NO verdict was reached",
		"output above is INCOMPLETE",
		"any FAIL/panic lines above are real",
		"ABSENCE of FAIL lines proves nothing",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("trailer lacks %q:\n%s", want, got)
		}
	}
	for _, banned := range []string{"NO test failed", "no test failed"} {
		if strings.Contains(got, banned) {
			t.Errorf("trailer must not claim %q (approval condition 2):\n%s", banned, got)
		}
	}
	if !strings.HasSuffix(got, "\n") {
		t.Errorf("trailer must end with a newline")
	}
}

func TestLastNonEmptyLine(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"a\nb\nc\n", "c"},
		{"a\nb\nc\n\n\n", "c"},
		{"a\r\nb\r\n", "b"},
		{"only", "only"},
		{"", ""},
		{"\n\n  \n", ""},
	} {
		if got := lastNonEmptyLine(tc.in); got != tc.want {
			t.Errorf("lastNonEmptyLine(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// --- #4023 gate budget: the two-budget stage clock at every gate site ------
//
// Every case runs REAL verify processes under a ctx-carried stagePhaseClock.
// Every deadline-competing duration derives from scaledD (#1984); a verify
// that must COMPLETE runs under gateBudgetSafeVerifyTimeout, an order of
// magnitude over its own runtime (#3587), and the gate budget a case seeds is
// far below that timeout so only the budget can be what kills it.

// gateBudgetSafeVerifyTimeout is executor.verify.timeout for every #4023 case:
// far above any verify these fixtures expect to complete, so a kill can only
// come from the gate budget.
func gateBudgetSafeVerifyTimeout() time.Duration { return scaledD(5 * time.Second) }

// exhaustedGateBudget is the tiny gate budget the exhaustion cases seed, far
// below gateBudgetSafeVerifyTimeout.
func exhaustedGateBudget() time.Duration { return scaledD(300 * time.Millisecond) }

// gateBudgetKillBound is how long an exhaustion case may take: well over the
// seeded budget plus spawn/kill jitter, well UNDER gateBudgetSafeVerifyTimeout,
// so a verify that ran to its own timeout instead of the budget fails it.
func gateBudgetKillBound() time.Duration { return scaledD(3 * time.Second) }

// gateBudgetReasonMarker is a phrase only gateBudgetExhaustedReason renders
// (the trailer says the budget "expired"), so a REASON assertion on it cannot
// be satisfied by the gate-budget trailer appended to the captured output.
const gateBudgetReasonMarker = "ran out before it reached a verdict"

// phaseRecorder is a stagePhaseClock report hook recording every snapshot.
type phaseRecorder struct {
	mu    sync.Mutex
	snaps []stagePhaseSnapshot
}

func (r *phaseRecorder) record(s stagePhaseSnapshot) {
	r.mu.Lock()
	r.snaps = append(r.snaps, s)
	r.mu.Unlock()
}

func (r *phaseRecorder) all() []stagePhaseSnapshot {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]stagePhaseSnapshot(nil), r.snaps...)
}

// phaseSequence collapses consecutive same-phase snapshots into one entry.
func phaseSequence(snaps []stagePhaseSnapshot) []string {
	var seq []string
	for _, s := range snaps {
		if len(seq) == 0 || seq[len(seq)-1] != s.Phase {
			seq = append(seq, s.Phase)
		}
	}
	return seq
}

// gateBudgetClockCtx returns a ctx carrying a fresh clock for agentBudget /
// verifyTimeout, its recorder wired as the report hook.
func gateBudgetClockCtx(agentBudget, verifyTimeout time.Duration) (context.Context, *stagePhaseClock, *phaseRecorder) {
	clock := newStagePhaseClock(agentBudget, verifyTimeout)
	rec := &phaseRecorder{}
	clock.report = rec.record
	return withStagePhases(context.Background(), clock), clock, rec
}

// exhaustedGateClockCtx returns a ctx whose clock is in a gate phase with the
// seeded exhaustedGateBudget and nothing charged yet.
func exhaustedGateClockCtx() (context.Context, *stagePhaseClock) {
	ctx, clock, _ := gateBudgetClockCtx(time.Hour, gateBudgetSafeVerifyTimeout())
	clock.gateBudget = exhaustedGateBudget()
	clock.beginGate()
	return ctx, clock
}

// gateBudgetRunPayload decodes the #4023 keys of a gate-budget verify_run.
type gateBudgetRunPayload struct {
	TimedOut            bool `json:"timed_out"`
	GateBudgetSeconds   *int `json:"gate_budget_seconds"`
	GateBudgetExhausted bool `json:"gate_budget_exhausted"`
}

func assertNoTimedOutVerifyRun(t *testing.T, events []agent.Event) {
	t.Helper()
	for _, ev := range events {
		if ev.Kind != "verify_run" {
			continue
		}
		if p := decodeVerifyRun(t, ev); p.TimedOut {
			t.Errorf("a verify_run timed out, want none:\n%s", p.Output)
		}
	}
}

// slowPassVerifyCmd writes a verify script that sleeps d and exits 0 — a
// verify that is green but LONG relative to the agent budget's leftover.
func slowPassVerifyCmd(t *testing.T, d time.Duration) string {
	t.Helper()
	script := filepath.Join(t.TempDir(), "slow-pass.sh")
	mustWrite(t, script, fmt.Sprintf("#!/bin/sh\nsleep %g\nexit 0\n", d.Seconds()))
	return "sh " + script
}

// failUntilFixedVerifyCmd writes a verify script that fails fast until the
// committed a.txt says "fixed", then sleeps passDelay and exits 0.
func failUntilFixedVerifyCmd(t *testing.T, passDelay time.Duration) string {
	t.Helper()
	script := filepath.Join(t.TempDir(), "fail-until-fixed.sh")
	mustWrite(t, script, fmt.Sprintf("#!/bin/sh\nif grep -q fixed a.txt; then sleep %g; exit 0; fi\necho '--- FAIL: TestGate (0.00s)'\nexit 1\n", passDelay.Seconds()))
	return "sh " + script
}

// Done-means 1 (#4023): an agent that spends 95%% of its budget leaves the gate
// its FULL budget — a verify that runs 30%% of the agent budget (far over the
// agent's ~5%% leftover) passes. Counterfactual CF-A: restoring the shared
// budget (gateRemainingLocked returning the agent budget's leftover) clips the
// verify to ~5%% of the agent budget and kills it category C.
func TestGateBudget_AgentNearTimeoutThenLongVerifySucceeds(t *testing.T) {
	agentBudget := scaledD(2 * time.Second)
	ctx, clock, _ := gateBudgetClockCtx(agentBudget, gateBudgetSafeVerifyTimeout())
	repo, _, _ := verifiedTreeRepo(t)
	cfg := verifiedTreeCfg(repo, slowPassVerifyCmd(t, agentBudget*30/100))
	cfg.verifyMaxIterations = 1
	cfg.verifyTimeout = gateBudgetSafeVerifyTimeout()

	clock.beginAgent()
	time.Sleep(agentBudget * 95 / 100)
	clock.beginGate()

	res := agent.Result{OK: true}
	var logSink strings.Builder
	_, tree, err := runVerifyFixLoop(ctx, &cfg, nil, "", &fakeInvoker{canned: agent.Result{OK: true}}, agent.Invocation{}, &res, &logSink)
	if err != nil {
		t.Fatalf("runVerifyFixLoop: %v\n%s", err, logSink.String())
	}
	if !res.OK {
		t.Fatalf("res.OK = false (category %q): the agent's spent budget reached the gate:\n%s", res.FailureCategory, res.FailureReason)
	}
	if tree == "" {
		t.Error("verified tree is empty, want the passing tree")
	}
	assertNoTimedOutVerifyRun(t, res.Events)
}

// The fix-up shape of done-means 1: iteration 1 fails fast, the FIX agent
// spends 95%% of the agent budget, and iteration 2's slow verify still passes
// because the fix re-invoke's exit opens a fresh gate phase. CF-A turns it RED
// the same way.
func TestGateBudget_FixReinvokeNearTimeoutThenLongVerifySucceeds(t *testing.T) {
	agentBudget := scaledD(2 * time.Second)
	ctx, clock, _ := gateBudgetClockCtx(agentBudget, gateBudgetSafeVerifyTimeout())
	repo, _, _ := verifiedTreeRepo(t)
	cfg := verifiedTreeCfg(repo, failUntilFixedVerifyCmd(t, agentBudget*30/100))
	cfg.verifyMaxIterations = 2
	cfg.verifyTimeout = gateBudgetSafeVerifyTimeout()
	invoker := &fakeInvoker{
		canned: agent.Result{OK: true},
		onInvoke: func(int, agent.Invocation) {
			time.Sleep(agentBudget * 95 / 100)
			mustWrite(t, filepath.Join(repo, "a.txt"), "fixed\n")
		},
	}

	// The primary agent's quick pass, then its gate phase.
	clock.beginAgent()
	clock.beginGate()
	res := agent.Result{OK: true}
	var logSink strings.Builder
	reinvoked, tree, err := runVerifyFixLoop(ctx, &cfg, nil, "", invoker, agent.Invocation{}, &res, &logSink)
	if err != nil {
		t.Fatalf("runVerifyFixLoop: %v\n%s", err, logSink.String())
	}
	if invoker.callIdx != 1 || !reinvoked {
		t.Fatalf("fix agent calls = %d (reinvoked=%v), want exactly 1 — the fixture's first verify must fail fast", invoker.callIdx, reinvoked)
	}
	if !res.OK {
		t.Fatalf("res.OK = false (category %q): the fix agent's spent budget reached the gate:\n%s", res.FailureCategory, res.FailureReason)
	}
	if tree == "" {
		t.Error("verified tree is empty, want the passing tree")
	}
	assertNoTimedOutVerifyRun(t, res.Events)
}

// Done-means 2 (#4023): a gate phase whose budget runs out is a category-C
// verify-gate timeout naming the GATE budget, never an agent timeout, and the
// verify is killed at the budget, not at its own executor.verify.timeout.
// Counterfactual CF-B: a gateVerifyTimeout that never clips lets the hanging
// verify run to its own timeout, past gateBudgetKillBound, without the
// gate-budget wording.
func TestGateBudget_ExhaustedFixLoopIsGateTimeoutCategoryC(t *testing.T) {
	ctx, _ := exhaustedGateClockCtx()
	repo, _, _ := verifiedTreeRepo(t)
	cfg := verifiedTreeCfg(repo, hangingVerifyScript(t, ">> > ./runner"))
	cfg.verifyMaxIterations = 1
	cfg.verifyTimeout = gateBudgetSafeVerifyTimeout()
	res := agent.Result{OK: true}
	invoker := &fakeInvoker{canned: agent.Result{OK: true}}
	var logSink strings.Builder
	start := time.Now()
	reinvoked, tree, err := runVerifyFixLoop(ctx, &cfg, nil, "", invoker, agent.Invocation{}, &res, &logSink)
	if elapsed := time.Since(start); elapsed > gateBudgetKillBound() {
		t.Fatalf("loop returned after %s, want within %s — the gate budget did not bound the verify", elapsed, gateBudgetKillBound())
	}
	if err != nil {
		t.Fatalf("runVerifyFixLoop: %v\n%s", err, logSink.String())
	}
	assertFixLoopTimedOut(t, res, invoker, reinvoked, tree, logSink.String(), verifyFormFull, 1)
	if lead, _, _ := strings.Cut(res.FailureReason, "\n"); !strings.Contains(lead, gateBudgetReasonMarker) {
		t.Errorf("FailureReason lead must be the gate-budget reason:\n%s", res.FailureReason)
	}
	for _, ev := range res.Events {
		if ev.Kind != "verify_summary" {
			continue
		}
		var sum struct {
			Detail string `json:"detail"`
		}
		_ = json.Unmarshal(ev.Payload, &sum)
		if !strings.Contains(sum.Detail, gateBudgetReasonMarker) {
			t.Errorf("verify_summary detail must be the gate-budget reason, got %q", sum.Detail)
		}
	}
	if strings.Contains(res.FailureReason, "agent timed out") || strings.Contains(res.FailureReason, "agent_timeout") {
		t.Errorf("FailureReason must never report an agent timeout:\n%s", res.FailureReason)
	}
	if !strings.Contains(res.FailureReason, "the stage's gate budget (") || !strings.Contains(res.FailureReason, "--- fishhawk-runner: verify TERMINATED, no verdict ---") {
		t.Errorf("FailureReason must carry the gate-budget trailer:\n%s", res.FailureReason)
	}
	assertGateBudgetExhaustedVerifyRun(t, res.Events)
}

// assertGateBudgetExhaustedVerifyRun requires the LAST verify_run to carry the
// additive #4023 keys.
func assertGateBudgetExhaustedVerifyRun(t *testing.T, events []agent.Event) {
	t.Helper()
	var last *agent.Event
	for i := range events {
		if events[i].Kind == "verify_run" {
			last = &events[i]
		}
	}
	if last == nil {
		t.Fatal("no verify_run event")
	}
	var p gateBudgetRunPayload
	if err := json.Unmarshal(last.Payload, &p); err != nil {
		t.Fatal(err)
	}
	if !p.TimedOut || !p.GateBudgetExhausted || p.GateBudgetSeconds == nil {
		t.Errorf("verify_run = %+v, want timed_out + gate_budget_exhausted + gate_budget_seconds", p)
	}
}

// The single-shot committed gate under an exhausted gate budget.
func TestGateBudget_ExhaustedCommittedGateIsCategoryC(t *testing.T) {
	ctx, _ := exhaustedGateClockCtx()
	repo, _, _ := verifiedTreeRepo(t)
	cfg := verifiedTreeCfg(repo, hangingVerifyScript(t, ">> > ./runner"))
	cfg.verifyTimeout = gateBudgetSafeVerifyTimeout()
	var logSink strings.Builder
	start := time.Now()
	events, tree, err := runVerifyGateCommitted(ctx, cfg, &logSink)
	if elapsed := time.Since(start); elapsed > gateBudgetKillBound() {
		t.Fatalf("gate returned after %s, want within %s", elapsed, gateBudgetKillBound())
	}
	if !errors.Is(err, errVerifyGateTimedOut) {
		t.Fatalf("err = %v, want errVerifyGateTimedOut", err)
	}
	if got := committedGateFailureCategory(err); got != "C" {
		t.Errorf("committedGateFailureCategory = %q, want C", got)
	}
	if tree != "" {
		t.Errorf("verified tree = %q, want empty", tree)
	}
	if !strings.Contains(err.Error(), verifyGateTimedOutLead+": ") || !strings.Contains(err.Error(), gateBudgetReasonMarker) {
		t.Errorf("error must carry the timed-out lead naming the gate budget: %v", err)
	}
	assertGateBudgetExhaustedVerifyRun(t, events)
}

// The #960 strict re-verify before push under an exhausted gate budget.
func TestGateBudget_ExhaustedStrictReverifyIsCategoryC(t *testing.T) {
	repo, bare, _ := verifiedTreeRepo(t)
	withFakePROpenerOnly(t)
	fu := newFakeUploader(t)
	issued, err := fu.IssueKey(context.Background(), verifiedTreeRunID, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	_, verifiedTree, gerr := runVerifyGateCommitted(context.Background(), verifiedTreeCfg(repo, "true"), os.Stderr)
	if gerr != nil || verifiedTree == "" {
		t.Fatalf("gate: tree=%q err=%v", verifiedTree, gerr)
	}
	moveBareMain(t, bare)

	ctx, _ := exhaustedGateClockCtx()
	var logSink strings.Builder
	cfg := verifiedTreeCfg(repo, hangingVerifyScript(t, ">> > ./runner"))
	cfg.verifyTimeout = gateBudgetSafeVerifyTimeout()
	start := time.Now()
	err = openPRAndShipArtifact(ctx, cfg, &logSink, fu, issued, "", false, false, nil, false, verifiedTree, "", nil, nil, nil, nil)
	if elapsed := time.Since(start); elapsed > gateBudgetKillBound()+scaledD(5*time.Second) {
		t.Fatalf("push returned after %s — the gate budget did not bound the strict re-verify", elapsed)
	}
	if !errors.Is(err, gitops.ErrVerifyInfraFailure) {
		t.Fatalf("err = %v, want ErrVerifyInfraFailure", err)
	}
	if got := pushFailureCategory(err); got != "C" {
		t.Errorf("pushFailureCategory = %q, want C", got)
	}
	if !strings.Contains(err.Error(), verifyGateTimedOutLead+": ") || !strings.Contains(err.Error(), gateBudgetReasonMarker) {
		t.Errorf("error must carry the timed-out lead naming the gate budget: %v", err)
	}
	if !strings.Contains(err.Error(), "the stage's gate budget (") {
		t.Errorf("error must carry the gate-budget trailer: %v", err)
	}
}

// The working-tree gate (plan / --no-pr stages) under an exhausted gate budget.
func TestGateBudget_ExhaustedWorkingTreeGateIsCategoryC(t *testing.T) {
	ctx, _ := exhaustedGateClockCtx()
	cfg := config{verifyCmd: `echo ">> > ./runner"; sleep 300`, verifyTimeout: gateBudgetSafeVerifyTimeout()}
	start := time.Now()
	ev, err := runVerifyGate(ctx, cfg, io.Discard)
	if elapsed := time.Since(start); elapsed > gateBudgetKillBound() {
		t.Fatalf("gate returned after %s, want within %s", elapsed, gateBudgetKillBound())
	}
	if !errors.Is(err, errVerifyGateTimedOut) {
		t.Fatalf("err = %v, want errVerifyGateTimedOut", err)
	}
	if got := workingTreeGateFailureCategory(err); got != "C" {
		t.Errorf("workingTreeGateFailureCategory = %q, want C", got)
	}
	if !strings.Contains(err.Error(), verifyGateTimedOutLead+": ") || !strings.Contains(err.Error(), gateBudgetReasonMarker) {
		t.Errorf("error must carry the timed-out lead naming the gate budget: %v", err)
	}
	assertGateBudgetExhaustedVerifyRun(t, []agent.Event{ev})
	if p := decodeVerifyRun(t, ev); !strings.Contains(p.Output, "the stage's gate budget (") {
		t.Errorf("verify_run output must end with the gate-budget trailer:\n%s", p.Output)
	}
}

// An already-spent gate budget times BOTH chokepoints out without spawning
// the verify or materializing its clone. The counting seams isolate the
// short-circuit: without it, a 0 timeout still never starts the command, but
// the clone is materialized and the exec seam is entered.
func TestGateBudget_ExhaustedBeforeStartSpawnsNothing(t *testing.T) {
	ctx, clock := exhaustedGateClockCtx()
	clock.mu.Lock()
	clock.gateUsed = clock.gateBudget
	clock.mu.Unlock()
	if !clock.gateExhausted() {
		t.Fatal("fixture precondition: the gate budget must be spent")
	}
	var mu sync.Mutex
	var execs, clones int
	prevExec, prevClone := execBoundedHostArgvFn, materializeGateCheckoutFn
	execBoundedHostArgvFn = func(ctx context.Context, argv []string, dir string, env []string, timeout time.Duration) (string, int, bool) {
		mu.Lock()
		execs++
		mu.Unlock()
		return prevExec(ctx, argv, dir, env, timeout)
	}
	materializeGateCheckoutFn = func(ctx context.Context, repoDir, headSHA, parent string) (string, error) {
		mu.Lock()
		clones++
		mu.Unlock()
		return prevClone(ctx, repoDir, headSHA, parent)
	}
	t.Cleanup(func() { execBoundedHostArgvFn, materializeGateCheckoutFn = prevExec, prevClone })

	sentinel := filepath.Join(t.TempDir(), "spawned")
	verifyCmd := "touch " + sentinel

	repo, _, _ := verifiedTreeRepo(t)
	head := commitAgentChange(t, repo)
	ev, _, outcome, disp := runVerifyCommittedTree(ctx, verifyCmd, repo, head, gateBudgetSafeVerifyTimeout(), nil)
	if disp != gateTimedOut || outcome != "failed" {
		t.Errorf("committed chokepoint = (%q, %v), want (failed, gateTimedOut)", outcome, disp)
	}
	assertGateBudgetExhaustedVerifyRun(t, []agent.Event{ev})

	wev, werr := runVerifyGate(ctx, config{verifyCmd: verifyCmd, verifyTimeout: gateBudgetSafeVerifyTimeout()}, io.Discard)
	if !errors.Is(werr, errVerifyGateTimedOut) || !strings.Contains(werr.Error(), gateBudgetReasonMarker) {
		t.Errorf("working-tree gate err = %v, want errVerifyGateTimedOut naming the gate budget", werr)
	}
	assertGateBudgetExhaustedVerifyRun(t, []agent.Event{wev})

	mu.Lock()
	defer mu.Unlock()
	if execs != 0 || clones != 0 {
		t.Errorf("exec seam entered %d time(s), clone materialized %d time(s); want 0 and 0 on a spent gate budget", execs, clones)
	}
	if _, err := os.Stat(sentinel); err == nil {
		t.Error("the verify command ran on a spent gate budget")
	}
}

// The fix loop's phase transitions: gate (the primary agent exited), agent
// (the fix re-invoke), gate (the fix agent exited), with a verify bracketed
// inside each gate phase. Counterfactual CF-D: deleting the beginGate after
// the fix re-invoke leaves the second verify reported in the agent phase.
func TestGateBudget_FixLoopReportsGateAgentGate(t *testing.T) {
	ctx, clock, rec := gateBudgetClockCtx(time.Hour, gateBudgetSafeVerifyTimeout())
	repo, _, _ := verifiedTreeRepo(t)
	cfg := verifiedTreeCfg(repo, failUntilFixedVerifyCmd(t, 0))
	cfg.verifyMaxIterations = 2
	cfg.verifyTimeout = gateBudgetSafeVerifyTimeout()
	invoker := &fakeInvoker{
		canned:   agent.Result{OK: true},
		onInvoke: func(int, agent.Invocation) { mustWrite(t, filepath.Join(repo, "a.txt"), "fixed\n") },
	}
	clock.beginGate()
	res := agent.Result{OK: true}
	var logSink strings.Builder
	if _, _, err := runVerifyFixLoop(ctx, &cfg, nil, "", invoker, agent.Invocation{}, &res, &logSink); err != nil {
		t.Fatalf("runVerifyFixLoop: %v\n%s", err, logSink.String())
	}
	if !res.OK || invoker.callIdx != 1 {
		t.Fatalf("fixture precondition: want one fix re-invoke then a pass, got OK=%v calls=%d:\n%s", res.OK, invoker.callIdx, res.FailureReason)
	}
	snaps := rec.all()
	if got, want := strings.Join(phaseSequence(snaps), ","), "gate,agent,gate"; got != want {
		t.Fatalf("phase sequence = %s, want %s (%+v)", got, want, snaps)
	}
	// The verify of the SECOND gate phase is bracketed: verifying true, then
	// false, after the last agent snapshot.
	lastAgent := -1
	for i, s := range snaps {
		if s.Phase == stagePhaseAgent {
			lastAgent = i
		}
	}
	var sawStart, sawEnd bool
	for _, s := range snaps[lastAgent+1:] {
		if s.Verifying {
			sawStart = true
		} else if sawStart {
			sawEnd = true
		}
	}
	if !sawStart || !sawEnd {
		t.Errorf("second gate phase verify not bracketed (start=%v end=%v): %+v", sawStart, sawEnd, snaps)
	}
}
