package main

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kuhlman-labs/fishhawk/runner/internal/agent"
	"github.com/kuhlman-labs/fishhawk/runner/internal/gateiso"
	"github.com/kuhlman-labs/fishhawk/runner/internal/gitops"
	"github.com/kuhlman-labs/fishhawk/runner/internal/upload"
)

// ---------------------------------------------------------------------------
// ADR-102 Amendment A2 (#5807), slice 1: the implement gate SITES that read
// the gateOOMKilled disposition — the verify-fix loop, the single-shot
// committed gate, the #960 strict re-verify and the diff-coverage
// measurement. Every case runs on the scripted memory-bounded container
// runtime: the scripted `container inspect` answer is the ONLY thing that
// makes a run OOM-attested, so no test calls a control in its own setup.
// ---------------------------------------------------------------------------

// oomStep is one scripted gate_run of a sequence and the gate inspect's
// answer for it.
type oomStep struct {
	text    string
	code    int
	attests bool // the gate inspect after this run answers `true`
}

// scriptOOMSequence scripts a sequence of marked gate_runs: run n answers
// steps[n-1] (the last step repeats), and the gate inspect that follows it
// answers that step's attestation. Every other label is the healthy path.
func scriptOOMSequence(t *testing.T, steps ...oomStep) *gateExecScript {
	t.Helper()
	var g *gateExecScript
	cur := 0
	g = scriptGateExec(t, func(label string, n int) (string, int, bool) {
		switch label {
		case "gate_run":
			cur = min(n, len(steps)) - 1
			s := steps[cur]
			out := s.text
			if nonce := launchMarkerNonce(g.argv[label]); nonce != "" {
				out = gateiso.LaunchMarkerLine(nonce) + "\n" + s.text
			}
			return out, s.code, false
		case "oom_inspect":
			if steps[cur].attests {
				return "true\n", 0, false
			}
			return "false\n", 0, false
		case "service_oom_inspect":
			return "false\n", 0, false
		}
		return serviceHappyPath(label, n)
	})
	return g
}

// lastVerifyRunNoVerdict returns the no_verdict of the LAST verify_run event.
func lastVerifyRunNoVerdict(t *testing.T, events []agent.Event) string {
	t.Helper()
	for i := len(events) - 1; i >= 0; i-- {
		if events[i].Kind != "verify_run" {
			continue
		}
		var p struct {
			NoVerdict string `json:"no_verdict"`
		}
		if err := json.Unmarshal(events[i].Payload, &p); err != nil {
			t.Fatal(err)
		}
		return p.NoVerdict
	}
	t.Fatal("no verify_run event")
	return ""
}

func oomVerifySummaryOf(t *testing.T, events []agent.Event) (outcome, detail string) {
	t.Helper()
	n := 0
	for _, ev := range events {
		if ev.Kind != "verify_summary" {
			continue
		}
		n++
		var s struct {
			Outcome string `json:"outcome"`
			Detail  string `json:"detail"`
		}
		_ = json.Unmarshal(ev.Payload, &s)
		outcome, detail = s.Outcome, s.Detail
	}
	if n != 1 {
		t.Fatalf("verify_summary events = %d, want exactly 1", n)
	}
	return outcome, detail
}

// (r) TestVerifyFixLoop_OOMKilled: an OOM-attested deciding verify ends the
// loop category C with the OOM lead, never re-invoking the fix agent for it
// and never re-running it in place (A2.2). Mechanism: the OOM run's output is
// an ordinary failing-test red with exit 1, so without the gateOOMKilled arm
// the loop reads an executed red and calls the fix stub.
func TestVerifyFixLoop_OOMKilled(t *testing.T) {
	red := oomStep{text: oomGateText, code: 1}
	oom := oomStep{text: oomGateText, code: 1, attests: true}
	cases := []struct {
		name          string
		steps         []oomStep
		wantFixCalls  int
		wantGateRuns  int
		wantInfraLine int
	}{
		{name: "r1_first_deciding_verify", steps: []oomStep{oom}, wantFixCalls: 0, wantGateRuns: 1},
		{name: "r2_red_fix_then_oom", steps: []oomStep{red, oom}, wantFixCalls: 1, wantGateRuns: 2},
		{name: "r3_infra_absorb_rerun_oom", steps: []oomStep{{text: lintLockOutput2645, code: 1}, oom}, wantFixCalls: 0, wantGateRuns: 2, wantInfraLine: 1},
		{name: "r4_tempfail_rerun_oom", steps: []oomStep{{text: "temporary failure\n", code: 75}, oom}, wantFixCalls: 0, wantGateRuns: 2},
		{name: "r4b_exit75_attested", steps: []oomStep{{text: oomGateText, code: 75, attests: true}}, wantFixCalls: 0, wantGateRuns: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			boundedContainerState(t, "512m", false)
			g := scriptOOMSequence(t, tc.steps...)
			repo, _, _ := verifiedTreeRepo(t)
			cfg := verifiedTreeCfg(repo, "make verify")
			cfg.verifyMaxIterations = 1
			res := agent.Result{OK: true}
			invoker := &fakeInvoker{canned: agent.Result{OK: true}}
			var logSink strings.Builder
			reinvoked, tree, err := runVerifyFixLoop(context.Background(), &cfg, nil, "", invoker, agent.Invocation{}, &res, &logSink)
			logs := logSink.String()
			if err != nil {
				t.Fatalf("runVerifyFixLoop: %v\n%s", err, logs)
			}
			if invoker.callIdx != tc.wantFixCalls {
				t.Errorf("fix agent invoked %d time(s), want %d", invoker.callIdx, tc.wantFixCalls)
			}
			if reinvoked != (tc.wantFixCalls > 0) || tree != "" {
				t.Errorf("reinvoked=%v tree=%q", reinvoked, tree)
			}
			if g.counts["gate_run"] != tc.wantGateRuns {
				t.Errorf("gate runs = %d, want %d (no in-place re-run of an OOM-attested verify): %q", g.counts["gate_run"], tc.wantGateRuns, g.order)
			}
			if res.OK || res.FailureCategory != "C" {
				t.Fatalf("res = OK:%v cat:%q, want category C:\n%s", res.OK, res.FailureCategory, res.FailureReason)
			}
			if !strings.HasPrefix(res.FailureReason, verifyGateOOMKilledLead+": ") || !strings.Contains(res.FailureReason, "FISHHAWK_GATE_MEMORY=512m") {
				t.Errorf("FailureReason must begin with the OOM lead and name the bound:\n%s", res.FailureReason)
			}
			if !strings.Contains(res.FailureReason, "gate container OOM-killed, no verdict") {
				t.Errorf("FailureReason must carry the OOM trailer:\n%s", res.FailureReason)
			}
			if got := lastVerifyRunNoVerdict(t, res.Events); got != noVerdictOOMKilled {
				t.Errorf("last verify_run no_verdict = %q, want %q", got, noVerdictOOMKilled)
			}
			if n := countEvents(res.Events, "verify_gate_oom_killed"); n != 1 {
				t.Errorf("verify_gate_oom_killed trace events = %d, want 1", n)
			}
			if n := strings.Count(logs, `"event":"verify_gate_oom_killed"`); n != 1 {
				t.Errorf("verify_gate_oom_killed log lines = %d, want 1:\n%s", n, logs)
			}
			if n := countEvents(res.Events, "verify_infra_flake_retry"); n != tc.wantInfraLine {
				t.Errorf("verify_infra_flake_retry events = %d, want %d", n, tc.wantInfraLine)
			}
			outcome, detail := oomVerifySummaryOf(t, res.Events)
			if outcome != "failed" || !strings.HasPrefix(detail, verifyGateOOMKilledLead+": ") {
				t.Errorf("verify_summary = %q / %q, want failed with the OOM lead", outcome, detail)
			}
		})
	}

	// Control: the same red NOT attested is an ordinary executed red — the
	// fix agent IS invoked and the stage ends category A.
	t.Run("control_not_attested_is_category_A", func(t *testing.T) {
		boundedContainerState(t, "512m", false)
		scriptOOMSequence(t, red)
		repo, _, _ := verifiedTreeRepo(t)
		cfg := verifiedTreeCfg(repo, "make verify")
		cfg.verifyMaxIterations = 1
		res := agent.Result{OK: true}
		invoker := &fakeInvoker{canned: agent.Result{OK: true}}
		if _, _, err := runVerifyFixLoop(context.Background(), &cfg, nil, "", invoker, agent.Invocation{}, &res, &strings.Builder{}); err != nil {
			t.Fatal(err)
		}
		if invoker.callIdx != 1 || res.FailureCategory != "A" {
			t.Errorf("fix calls=%d category=%q, want 1 / A", invoker.callIdx, res.FailureCategory)
		}
	})
}

// gateRunEnvValue returns the value a gate_run argv passes for key as
// `-e key=value`, or "" when the argv does not pass it.
func gateRunEnvValue(argv []string, key string) string {
	for i := 0; i+1 < len(argv); i++ {
		if argv[i] != "-e" {
			continue
		}
		if v, ok := strings.CutPrefix(argv[i+1], key+"="); ok {
			return v
		}
	}
	return ""
}

// (r5) A2.6: an OOM-killed #4229 scoped absorb re-run is settled by the
// absorbing block BEFORE the gateOOMKilled arm, as rerun_not_executed, so the
// stage keeps the earlier full verify's category A, output and form. Driven
// through the REAL runVerifyFixLoop on the memory-bounded container runtime
// with the verifyabsorb_test.go workspace and scope: the scoped pre-pass
// passes, the deciding full verify is an executed red entirely outside the
// change with a valid attest (an absorb candidate at exhaustion), and the
// scoped absorb re-run of modb/b is OOM-attested. Mechanism: the re-run's
// output is an ordinary failing-test red with exit 1 and the inspect answers
// `true`, so with the gateOOMKilled arm ahead of the absorbing block the loop
// would break category C with the OOM lead and a verify_gate_oom_killed event.
func TestVerifyFixLoop_OOMKilledAbsorbRerunKeepsEarlierVerdict(t *testing.T) {
	type step struct {
		pkgs    string // the expected FISHHAWK_VERIFY_PACKAGES ("" = full form)
		out     string // @NONCE@ is replaced with the absorb nonce the run saw
		code    int
		attests bool
	}
	steps := []step{
		{pkgs: "moda/a", out: absorbPassOut},
		{out: absorbOutsideStep(goodAbsorbAttest()).out, code: 1},
		{pkgs: "modb/b", out: oomGateText, code: 1, attests: true},
	}
	boundedContainerState(t, "512m", false)
	f := newAbsorbFixture(t, 0)
	f.cfg.verifyCmd = "make verify"
	var (
		g    *gateExecScript
		cur  int
		pkgs []string
		seen []string // each gate_run's scripted output as the run saw it
	)
	g = scriptGateExec(t, func(label string, n int) (string, int, bool) {
		switch label {
		case "gate_run":
			argv := g.argv[label]
			cur = min(n, len(steps)) - 1
			s := steps[cur]
			out := strings.ReplaceAll(s.out, "@NONCE@", gateRunEnvValue(argv, verifyAbsorbNonceEnvVar))
			pkgs = append(pkgs, gateRunEnvValue(argv, verifyPackagesEnvVar))
			seen = append(seen, out)
			if nonce := launchMarkerNonce(argv); nonce != "" {
				out = gateiso.LaunchMarkerLine(nonce) + "\n" + out
			}
			return out, s.code, false
		case "oom_inspect":
			if steps[cur].attests {
				return "true\n", 0, false
			}
			return "false\n", 0, false
		case "service_oom_inspect":
			return "false\n", 0, false
		}
		return serviceHappyPath(label, n)
	})

	inv := cappedInvoker(t, 1, nil)
	res, tree, log := f.run(t, inv)

	if len(pkgs) != len(steps) {
		t.Fatalf("gate runs = %d, want %d (scoped pre-pass, full, scoped absorb re-run): %q\n%s", len(pkgs), len(steps), pkgs, log)
	}
	for i, s := range steps {
		if pkgs[i] != s.pkgs {
			t.Errorf("gate run %d packages = %q, want %q", i+1, pkgs[i], s.pkgs)
		}
	}
	if inv.callIdx != 0 {
		t.Errorf("fix agent invoked %d time(s), want 0 (max_iterations 0)", inv.callIdx)
	}
	if res.OK || res.FailureCategory != "A" || tree != "" {
		t.Fatalf("OK=%t category=%q tree=%q, want the earlier full verify's category A\n%s\n%s", res.OK, res.FailureCategory, tree, res.FailureReason, log)
	}
	// The earlier FULL verify's output, byte-exact in today's category-A
	// form: refuseAbsorb restores its output and form, and the OOM re-run's
	// output and the OOM lead appear nowhere.
	if want := todaysCategoryA(f.cfg, 1, seen[1]); res.FailureReason != want {
		t.Errorf("FailureReason is not the earlier full verify's:\n got %q\nwant %q", res.FailureReason, want)
	}
	if strings.Contains(res.FailureReason, verifyGateOOMKilledLead) || strings.Contains(res.FailureReason, "TestBig") {
		t.Errorf("FailureReason carries the OOM-killed re-run:\n%s", res.FailureReason)
	}
	if n := countEvents(res.Events, "verify_gate_oom_killed"); n != 0 {
		t.Errorf("verify_gate_oom_killed trace events = %d, want 0", n)
	}
	if strings.Contains(log, `"event":"verify_gate_oom_killed"`) {
		t.Errorf("verify_gate_oom_killed was logged:\n%s", log)
	}
	refused := eventPayloads(t, res, verifyFlakeAbsorbRefusedEvent)
	if len(refused) != 1 || refused[0]["reason"] != absorbRefusedRerunNotExecuted {
		t.Errorf("refused events = %v, want one reason=%s\n%s", refused, absorbRefusedRerunNotExecuted, log)
	}
	if n := len(eventPayloads(t, res, verifyFlakeAbsorbedEvent)); n != 0 {
		t.Errorf("absorbed events = %d, want 0", n)
	}
	if sum := noopSummaryOf(t, res); sum["outcome"] != "failed" || sum["absorb_refused"] != absorbRefusedRerunNotExecuted || sum["detail"] != nil {
		t.Errorf("verify_summary = %v, want outcome=failed absorb_refused=%s and no detail", sum, absorbRefusedRerunNotExecuted)
	}
}

// (s) TestVerifyGateCommitted_OOMKilled: the single-shot committed gate
// returns the OOM error (category C, never ErrCommittedTestsFailed) and does
// NOT run the #2645 infra absorb. Mechanism for the absorb guard: the OOM
// output ALSO carries an infra-failure signature, so isVerifyInfraFailure
// would match it.
func TestVerifyGateCommitted_OOMKilled(t *testing.T) {
	if !isVerifyInfraFailure(lintLockOutput2645) {
		t.Fatal("fixture precondition: the OOM output must match the absorb predicate")
	}
	boundedContainerState(t, "512m", false)
	g := scriptOOMSequence(t, oomStep{text: lintLockOutput2645, code: 1, attests: true})
	repo, _, _ := verifiedTreeRepo(t)
	var logSink strings.Builder
	events, tree, err := runVerifyGateCommitted(context.Background(), verifiedTreeCfg(repo, "make verify"), &logSink)
	if !errors.Is(err, gitops.ErrVerifyInfraFailure) || !errors.Is(err, errVerifyGateOOMKilled) {
		t.Fatalf("err = %v, want ErrVerifyInfraFailure + errVerifyGateOOMKilled", err)
	}
	if errors.Is(err, gitops.ErrCommittedTestsFailed) || errors.Is(err, errVerifyGateTimedOut) {
		t.Errorf("an OOM-killed gate must wrap neither ErrCommittedTestsFailed nor the timeout: %v", err)
	}
	if got := committedGateFailureCategory(err); got != "C" {
		t.Errorf("committedGateFailureCategory = %q, want C", got)
	}
	if !strings.HasPrefix(err.Error(), verifyGateOOMKilledLead+": ") || !strings.Contains(err.Error(), "FISHHAWK_GATE_MEMORY=512m") {
		t.Errorf("error must begin with the OOM lead and name the bound: %v", err)
	}
	if tree != "" {
		t.Errorf("verified tree = %q, want empty", tree)
	}
	if g.counts["gate_run"] != 1 || countEvents(events, "verify_run") != 1 {
		t.Errorf("gate runs = %d verify_run = %d, want 1 / 1 (no absorb re-run)", g.counts["gate_run"], countEvents(events, "verify_run"))
	}
	if n := countEvents(events, "verify_infra_flake_retry"); n != 0 {
		t.Errorf("verify_infra_flake_retry events = %d, want 0", n)
	}
	if n := countEvents(events, "verify_gate_oom_killed"); n != 1 {
		t.Errorf("verify_gate_oom_killed events = %d, want 1", n)
	}
	if got := lastVerifyRunNoVerdict(t, events); got != noVerdictOOMKilled {
		t.Errorf("verify_run no_verdict = %q, want %q", got, noVerdictOOMKilled)
	}

	// The absorb's own re-run that is OOM-attested is logged too: a first
	// NON-attested infra red absorbs, and the attested re-run decides.
	t.Run("absorb_rerun_oom", func(t *testing.T) {
		boundedContainerState(t, "512m", false)
		g := scriptOOMSequence(t, oomStep{text: lintLockOutput2645, code: 1}, oomStep{text: oomGateText, code: 1, attests: true})
		repo, _, _ := verifiedTreeRepo(t)
		events, _, err := runVerifyGateCommitted(context.Background(), verifiedTreeCfg(repo, "make verify"), &strings.Builder{})
		if !errors.Is(err, errVerifyGateOOMKilled) || committedGateFailureCategory(err) != "C" {
			t.Fatalf("err = %v, want the OOM error, category C", err)
		}
		if g.counts["gate_run"] != 2 || countEvents(events, "verify_infra_flake_retry") != 1 || countEvents(events, "verify_gate_oom_killed") != 1 {
			t.Errorf("runs=%d absorb=%d oom events=%d, want 2 / 1 / 1", g.counts["gate_run"], countEvents(events, "verify_infra_flake_retry"), countEvents(events, "verify_gate_oom_killed"))
		}
	})
	// The temp-fail re-run that is OOM-attested.
	t.Run("tempfail_rerun_oom", func(t *testing.T) {
		boundedContainerState(t, "512m", false)
		g := scriptOOMSequence(t, oomStep{text: "temporary failure\n", code: 75}, oomStep{text: oomGateText, code: 1, attests: true})
		repo, _, _ := verifiedTreeRepo(t)
		events, _, err := runVerifyGateCommitted(context.Background(), verifiedTreeCfg(repo, "make verify"), &strings.Builder{})
		if !errors.Is(err, errVerifyGateOOMKilled) || errors.Is(err, errVerifyTempFail) {
			t.Fatalf("err = %v, want the OOM error, not the temp-fail one", err)
		}
		if g.counts["gate_run"] != 2 || countEvents(events, "verify_gate_oom_killed") != 1 {
			t.Errorf("runs=%d oom events=%d, want 2 / 1", g.counts["gate_run"], countEvents(events, "verify_gate_oom_killed"))
		}
	})
	// Control: the same infra red NOT attested runs the absorb (two runs) and
	// stays the persistent-infra error, never the OOM one.
	t.Run("control_not_attested_absorbs", func(t *testing.T) {
		boundedContainerState(t, "512m", false)
		g := scriptOOMSequence(t, oomStep{text: lintLockOutput2645, code: 1})
		repo, _, _ := verifiedTreeRepo(t)
		_, _, err := runVerifyGateCommitted(context.Background(), verifiedTreeCfg(repo, "make verify"), &strings.Builder{})
		if errors.Is(err, errVerifyGateOOMKilled) || !errors.Is(err, gitops.ErrVerifyInfraFailure) {
			t.Fatalf("err = %v, want the persistent-infra error", err)
		}
		if g.counts["gate_run"] != 2 {
			t.Errorf("gate runs = %d, want 2 (the absorb re-ran)", g.counts["gate_run"])
		}
	})
}

// (t) TestStrictReverify_OOMKilled: an OOM-attested #960 strict re-verify is
// category C (never ErrPushedTreeNotVerified), runs no absorb (the output
// carries an infra signature), and never touches origin.
func TestStrictReverify_OOMKilled(t *testing.T) {
	h := newStrictReverifyHarness(t)
	boundedContainerState(t, "512m", false)
	scriptOOMSequence(t, oomStep{text: lintLockOutput2645, code: 1, attests: true})
	logs, err := h.ship(t, context.Background(), "make verify")
	if !errors.Is(err, gitops.ErrVerifyInfraFailure) || !errors.Is(err, errVerifyGateOOMKilled) {
		t.Fatalf("err = %s, want ErrVerifyInfraFailure + errVerifyGateOOMKilled", redactErr(err))
	}
	if errors.Is(err, gitops.ErrPushedTreeNotVerified) {
		t.Errorf("an OOM-killed re-verify must NOT wrap ErrPushedTreeNotVerified: %s", redactErr(err))
	}
	if got := pushFailureCategory(err); got != "C" {
		t.Errorf("pushFailureCategory = %q, want C", got)
	}
	if !strings.Contains(err.Error(), verifyGateOOMKilledLead+": ") || !strings.Contains(err.Error(), "FISHHAWK_GATE_MEMORY=512m") {
		t.Errorf("error must carry the OOM lead naming the bound: %s", redactErr(err))
	}
	if n := strings.Count(logs, `"event":"verify_run"`); n != 1 {
		t.Errorf("re-verify verify_run records = %d, want 1 (no absorb re-run)", n)
	}
	if n := strings.Count(logs, `"event":"verify_infra_flake_retry"`); n != 0 {
		t.Errorf("verify_infra_flake_retry log lines = %d, want 0", n)
	}
	if n := strings.Count(logs, `"event":"verify_gate_oom_killed"`); n != 1 {
		t.Errorf("verify_gate_oom_killed log lines = %d, want 1:\n%s", n, logs)
	}
	h.assertOriginUntouched(t)
}

// (u) TestMeasureDiffCoverage_OOMKilled: an OOM-attested coverage command is
// not_measured (never failed), keeps its exit code, names the bound, and
// reads no report. The twin without the attestation is today's failed.
func TestMeasureDiffCoverage_OOMKilled(t *testing.T) {
	dc := &upload.DiffCoverageConfig{Command: "make cover", ReportPath: "lcov.info"}
	run := func(t *testing.T, attests bool) (diffCoverageEvidence, *gateExecScript) {
		t.Helper()
		boundedContainerState(t, "512m", false)
		g := scriptOOMSequence(t, oomStep{text: "coverage run killed\n", code: 1, attests: attests})
		repo, _ := gateRepoWithCommit(t)
		base := strings.TrimSpace(declGit(t, repo, "rev-parse", "HEAD~1"))
		ev := measureDiffCoverage(context.Background(), diffCoverageEvidence{Outcome: "failed", Command: dc.Command, ReportPath: dc.ReportPath, BaseRef: "main"}, dc, repo, base)
		return ev, g
	}
	t.Run("attested", func(t *testing.T) {
		ev, g := run(t, true)
		if g.counts["gate_run"] != 1 || g.counts["oom_inspect"] != 1 {
			t.Fatalf("calls %q: the coverage command must reach the bounded container and its inspect", g.order)
		}
		if ev.Outcome != diffCoverageNotMeasuredOutcome {
			t.Errorf("outcome = %q, want %q", ev.Outcome, diffCoverageNotMeasuredOutcome)
		}
		if ev.ExitCode != 1 {
			t.Errorf("exit code = %d, want 1 (kept)", ev.ExitCode)
		}
		if !strings.HasPrefix(ev.Reason, verifyGateOOMKilledLead+": ") || !strings.Contains(ev.Reason, "FISHHAWK_GATE_MEMORY=512m") || !strings.Contains(ev.Reason, `"make cover"`) {
			t.Errorf("reason = %q, want the OOM lead naming the command and the bound", ev.Reason)
		}
		if ev.NewLines != 0 || ev.Percent != 0 {
			t.Errorf("a not_measured result carries counts: %+v", ev)
		}
	})
	t.Run("control_not_attested_is_failed", func(t *testing.T) {
		ev, _ := run(t, false)
		if ev.Outcome != "failed" || !strings.Contains(ev.Reason, "exited 1") {
			t.Errorf("outcome/reason = %q / %q, want today's failed measurement", ev.Outcome, ev.Reason)
		}
	})
}

// (v) TestApplyDiffCoverageNotMeasured: not_measured fails the stage C ONLY
// while res.OK is still true; an already-failed stage keeps its category and
// reason byte-unchanged. The A and B rows start res.OK=false with a distinct
// reason, so deleting the res.OK guard overwrites them to C.
func TestApplyDiffCoverageNotMeasured(t *testing.T) {
	boundedContainerState(t, "512m", false)
	event := func(outcome string) agent.Event {
		return diffCoverageEvent(diffCoverageEvidence{Outcome: outcome, Command: "make cover", ExitCode: 1, Reason: "runner reason"})
	}
	cases := []struct {
		name    string
		start   agent.Result
		outcome string
		want    agent.Result
	}{
		{name: "ok_not_measured", start: agent.Result{OK: true}, outcome: diffCoverageNotMeasuredOutcome,
			want: agent.Result{OK: false, FailureCategory: "C", FailureReason: diffCoverageOOMKilledReason("make cover")}},
		{name: "already_failed_A", start: agent.Result{OK: false, FailureCategory: "A", FailureReason: "verify still failing"}, outcome: diffCoverageNotMeasuredOutcome,
			want: agent.Result{OK: false, FailureCategory: "A", FailureReason: "verify still failing"}},
		{name: "already_failed_B", start: agent.Result{OK: false, FailureCategory: "B", FailureReason: "reset of the throwaway commit failed"}, outcome: diffCoverageNotMeasuredOutcome,
			want: agent.Result{OK: false, FailureCategory: "B", FailureReason: "reset of the throwaway commit failed"}},
		{name: "already_failed_C", start: agent.Result{OK: false, FailureCategory: "C", FailureReason: "verify gate timed out"}, outcome: diffCoverageNotMeasuredOutcome,
			want: agent.Result{OK: false, FailureCategory: "C", FailureReason: "verify gate timed out"}},
		{name: "measured_no_change", start: agent.Result{OK: true}, outcome: "measured", want: agent.Result{OK: true}},
		{name: "failed_no_change", start: agent.Result{OK: true}, outcome: "failed", want: agent.Result{OK: true}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := tc.start
			applyDiffCoverageNotMeasured(&res, event(tc.outcome))
			if res.OK != tc.want.OK || res.FailureCategory != tc.want.FailureCategory || res.FailureReason != tc.want.FailureReason {
				t.Errorf("res = {%v %q %q}, want {%v %q %q}", res.OK, res.FailureCategory, res.FailureReason,
					tc.want.OK, tc.want.FailureCategory, tc.want.FailureReason)
			}
		})
	}
	if r := diffCoverageOOMKilledReason("make cover"); !strings.HasPrefix(r, verifyGateOOMKilledLead+`: diff-coverage command "make cover"`) {
		t.Errorf("reason lead = %q", r)
	}
}

// (v) run()-level row: a passing verify followed by a not_measured coverage
// event (res.OK still true) through the diffCoverageGate seam fails the stage
// category C with the OOM lead and pushes nothing. Deleting the
// applyDiffCoverageNotMeasured call in run() reddens it.
func TestRun_DiffCoverageNotMeasured_FailsCategoryC(t *testing.T) {
	repo := gateFailRepo(t)
	fu := passingGate(t, repo)
	fu.promptResp.DiffCoverage = &upload.DiffCoverageConfig{Command: "make cover", ReportPath: "coverage.lcov", MinNewLineCoverage: 80, BaseRef: "main"}
	fu.traceStageState = "running"
	orig := diffCoverageGate
	t.Cleanup(func() { diffCoverageGate = orig })
	diffCoverageGate = func(context.Context, config, *upload.DiffCoverageConfig, string, string) (agent.Event, error) {
		return diffCoverageEvent(diffCoverageEvidence{Outcome: diffCoverageNotMeasuredOutcome, Command: "make cover", ExitCode: 1, Reason: "oom"}), nil
	}
	fp := &fakePusher{}

	code, log := runGateWith(t, repo, fu, fp, &fakePROpener{}, verifyFixRunArgs(repo, filepath.Join(t.TempDir(), "trace.jsonl.gz")))
	if code != exitFailure {
		t.Fatalf("run = %d, want exitFailure:\n%s", code, log)
	}
	reports := failedReports(fu)
	if len(reports) != 1 || reports[0].Category != "C" || !strings.HasPrefix(reports[0].Reason, verifyGateOOMKilledLead+`: diff-coverage command "make cover"`) {
		t.Fatalf("failed reports = %+v, want one C report with the OOM lead:\n%s", reports, log)
	}
	if fp.calls != 0 {
		t.Errorf("pushed %d time(s) after a not_measured demotion", fp.calls)
	}
}
