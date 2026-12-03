package main

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kuhlman-labs/fishhawk/runner/internal/gateiso"
	"github.com/kuhlman-labs/fishhawk/runner/internal/gitops"
)

// ---------------------------------------------------------------------------
// ADR-102 Amendment A2 (#5807): the runtime-attested OOM kill of a
// memory-bounded gate container. The scripted runtime decides what
// `container inspect` answers, so the attestation is seeded by construction
// and no test calls a control in its own setup.
// ---------------------------------------------------------------------------

// boundedContainerState installs a mode=container state with
// FISHHAWK_GATE_MEMORY=memory ("" = unbounded) and, when services is true,
// the Postgres gate service. Its log lines go to the returned builder.
func boundedContainerState(t *testing.T, memory string, services bool) *strings.Builder {
	t.Helper()
	var log strings.Builder
	extra := map[string]string{}
	if memory != "" {
		extra[gateMemoryEnvVar] = memory
	}
	if services {
		serviceContainerState(t, "/nonexistent/daemon.sock", &log, extra)
		return &log
	}
	installGateState(t, containerStateEnv(t, "img:1", "/nonexistent/daemon.sock", &log, extra))
	return &log
}

// oomGate scripts one gate exec and the runtime's OOM attestation.
type oomGate struct {
	text        string
	code        int
	timedOut    bool
	marker      bool   // echo the argv's launch-marker line before text
	gateOOM     string // the gate inspect's answer ("" = `false`)
	serviceOOM  string // the service inspect's answer ("" = `false`)
	inspectFail bool   // the gate inspect exits 1
	removeFail  bool   // the aux `rm -f` of the retained gate container exits 1
}

// scriptOOMGate scripts both runtime seams for o: healthy passwd / preflight /
// seed / service, the gate run answering o.text / o.code / o.timedOut, and
// each inspect answering as configured.
func scriptOOMGate(t *testing.T, o oomGate) *gateExecScript {
	t.Helper()
	var g *gateExecScript
	answer := func(v string) string {
		if v == "" {
			return "false\n"
		}
		return v + "\n"
	}
	g = scriptGateExec(t, func(label string, n int) (string, int, bool) {
		switch label {
		case "gate_run":
			out := o.text
			if nonce := launchMarkerNonce(g.argv[label]); o.marker && nonce != "" {
				out = gateiso.LaunchMarkerLine(nonce) + "\n" + o.text
			}
			return out, o.code, o.timedOut
		case "oom_inspect":
			if o.inspectFail {
				return "Error: No such container\n", 1, false
			}
			return answer(o.gateOOM), 0, false
		case "service_oom_inspect":
			return answer(o.serviceOOM), 0, false
		case "gate_kill":
			if o.removeFail {
				return "Error response from daemon: removal in progress\n", 1, false
			}
			return "", 0, false
		}
		return serviceHappyPath(label, n)
	})
	return g
}

// gateRunName is the --name a recorded gate_run argv carries.
func gateRunName(argv []string) string {
	if i := slices.Index(argv, "--name"); i >= 0 && i+1 < len(argv) {
		return argv[i+1]
	}
	return ""
}

func runOOMGate(t *testing.T, ctx context.Context, o oomGate) (*gateExecScript, string, int, gateDisposition) {
	t.Helper()
	g := scriptOOMGate(t, o)
	out, code, disp := runBoundedGateCommandDisposed(ctx, "make verify", t.TempDir(), filepath.Join(t.TempDir(), "lc"), time.Minute)
	return g, out, code, disp
}

// subsequence reports whether want appears in order (not necessarily
// adjacent) in got.
func subsequence(got, want []string) bool {
	i := 0
	for _, g := range got {
		if i < len(want) && g == want[i] {
			i++
		}
	}
	return i == len(want)
}

const oomGateText = "--- FAIL: TestBig (0.10s)\nFAIL\n"

// TestRunGateInContainer_OOMKilled pins runGateInContainer's ADR-102 A2.1
// arm per mode (rows (a)-(m) of the #5807 test strategy).
func TestRunGateInContainer_OOMKilled(t *testing.T) {
	marked := withLaunchMarker(context.Background())
	bg := context.Background()

	t.Run("a_gate_oom", func(t *testing.T) {
		log := boundedContainerState(t, "512m", false)
		g, out, code, disp := runOOMGate(t, bg, oomGate{text: oomGateText, code: 1, gateOOM: "true"})
		if disp != gateOOMKilled || code != 1 {
			t.Fatalf("(code, disp) = (%d, %s), want (1, oom_killed)", code, disp)
		}
		name := gateRunName(g.argv["gate_run"])
		want := oomGateText + gateOOMKilledTrailer("512m", []string{"gate container " + name})
		if out != want {
			t.Errorf("output = %q, want the gate text then the trailer %q", out, want)
		}
		if !strings.Contains(out, "FISHHAWK_GATE_MEMORY=512m") {
			t.Errorf("trailer does not name the bound: %q", out)
		}
		if !subsequence(g.order, []string{"gate_run", "oom_inspect", "gate_kill"}) || g.counts["gate_kill"] != 1 {
			t.Errorf("order = %v, want gate_run -> oom_inspect -> one gate_kill", g.order)
		}
		if got := g.argv["oom_inspect"]; got[len(got)-1] != name {
			t.Errorf("inspected %q, want the gate container %q", got, name)
		}
		if !strings.Contains(log.String(), `"event":"gate_container_oom_killed","container":"gate"`) {
			t.Errorf("log lacks gate_container_oom_killed:\n%s", log)
		}
	})
	t.Run("b_not_oom", func(t *testing.T) {
		boundedContainerState(t, "512m", false)
		g, out, code, disp := runOOMGate(t, bg, oomGate{text: oomGateText, code: 1})
		if disp != gateExecuted || code != 1 || out != oomGateText {
			t.Fatalf("= (%q, %d, %s), want the gate's own verdict byte-identical", out, code, disp)
		}
		if g.counts["oom_inspect"] != 1 || g.counts["gate_kill"] != 1 {
			t.Errorf("counts = %v, want one oom_inspect and one gate_kill (the retained container is removed)", g.counts)
		}
	})
	for _, tc := range []struct {
		name string
		o    oomGate
	}{
		{"c_inspect_failed", oomGate{text: oomGateText, code: 1, gateOOM: "true", inspectFail: true}},
		{"c_unparsable", oomGate{text: oomGateText, code: 1, gateOOM: "maybe"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log := boundedContainerState(t, "512m", false)
			_, out, code, disp := runOOMGate(t, bg, tc.o)
			if disp != gateExecuted || code != 1 || out != oomGateText {
				t.Fatalf("= (%q, %d, %s), want today's reading (gateExecuted, output unchanged)", out, code, disp)
			}
			if !strings.Contains(log.String(), `"event":"gate_container_oom_inspect_failed"`) {
				t.Errorf("log lacks gate_container_oom_inspect_failed:\n%s", log)
			}
		})
	}
	t.Run("d_service_oom", func(t *testing.T) {
		shortServiceReady(t, time.Second)
		log := boundedContainerState(t, "512m", true)
		g, out, _, disp := runOOMGate(t, bg, oomGate{text: oomGateText, code: 1, serviceOOM: "true"})
		if disp != gateOOMKilled {
			t.Fatalf("disp = %s, want oom_killed (only the service attests)", disp)
		}
		svcName := g.argv["service_oom_inspect"][len(g.argv["service_oom_inspect"])-1]
		if !strings.HasPrefix(svcName, "fishhawk-gate-svc-") {
			t.Fatalf("service inspect named %q", svcName)
		}
		if !strings.HasSuffix(out, gateOOMKilledTrailer("512m", []string{"Postgres service container " + svcName})) {
			t.Errorf("output does not end with the trailer naming the service container: %q", out)
		}
		if !subsequence(g.order, []string{"gate_run", "oom_inspect", "service_oom_inspect", "gate_kill", "service_rm"}) {
			t.Errorf("order = %v, want the service inspect BEFORE the service teardown", g.order)
		}
		if !strings.Contains(log.String(), `"container":"service"`) {
			t.Errorf("log lacks the service attestation:\n%s", log)
		}
	})
	t.Run("e_exit0_never_inspected", func(t *testing.T) {
		boundedContainerState(t, "512m", false)
		g, out, code, disp := runOOMGate(t, bg, oomGate{text: "ok\n", code: 0, gateOOM: "true"})
		if disp != gateExecuted || code != 0 || out != "ok\n" {
			t.Fatalf("= (%q, %d, %s), want (ok, 0, executed)", out, code, disp)
		}
		if g.counts["oom_inspect"] != 0 {
			t.Errorf("an exit-0 gate was inspected: %v", g.order)
		}
	})
	t.Run("f_timed_out_never_inspected", func(t *testing.T) {
		boundedContainerState(t, "512m", false)
		g, _, code, disp := runOOMGate(t, bg, oomGate{text: ">> partial", code: 1, timedOut: true, gateOOM: "true"})
		if disp != gateTimedOut || code != 1 {
			t.Fatalf("(code, disp) = (%d, %s), want (1, timed_out)", code, disp)
		}
		if g.counts["oom_inspect"] != 0 {
			t.Errorf("a timed-out gate was inspected: %v", g.order)
		}
	})
	t.Run("g_marker_absent", func(t *testing.T) {
		boundedContainerState(t, "512m", false)
		g, out, code, disp := runOOMGate(t, marked, oomGate{text: oomGateText, code: 1, gateOOM: "true"})
		if disp != gateExecuted || code != 1 || out != oomGateText {
			t.Fatalf("= (%q, %d, %s), want today's reading (executed)", out, code, disp)
		}
		if g.counts["oom_inspect"] != 0 {
			t.Errorf("a marked exec with no launch marker was inspected: %v", g.order)
		}
	})
	t.Run("h_marker_present", func(t *testing.T) {
		boundedContainerState(t, "512m", false)
		g, out, _, disp := runOOMGate(t, marked, oomGate{text: oomGateText, code: 1, marker: true, gateOOM: "true"})
		if disp != gateOOMKilled {
			t.Fatalf("disp = %s, want oom_killed", disp)
		}
		name := gateRunName(g.argv["gate_run"])
		if want := oomGateText + gateOOMKilledTrailer("512m", []string{"gate container " + name}); out != want {
			t.Errorf("output = %q, want the marker cut and the trailer appended %q", out, want)
		}
	})
	t.Run("i_unbounded_byte_identical", func(t *testing.T) {
		boundedContainerState(t, "", false)
		g, out, code, disp := runOOMGate(t, bg, oomGate{text: oomGateText, code: 1, gateOOM: "true"})
		if disp != gateExecuted || code != 1 || out != oomGateText {
			t.Fatalf("= (%q, %d, %s), want the bare verdict", out, code, disp)
		}
		run := g.argv["gate_run"]
		if len(run) < 5 || run[3] != "run" || run[4] != "--rm" || slices.Contains(run, "--label") {
			t.Errorf("unbounded gate_run = %q, want `run --rm` and no label", run)
		}
		if g.counts["oom_inspect"] != 0 || g.counts["gate_kill"] != 0 {
			t.Errorf("unbounded runner made an extra runtime call: %v", g.order)
		}
	})
	t.Run("j_preflight_keeps_rm", func(t *testing.T) {
		boundedContainerState(t, "512m", false)
		g, _, _, _ := runOOMGate(t, withGitWorkTreeRequired(bg), oomGate{text: "ok\n", code: 0})
		pre := g.argv["worktree_preflight"]
		if pre == nil {
			t.Fatalf("no preflight ran: %v", g.order)
		}
		if !slices.Contains(pre, "--rm") || slices.Contains(pre, "--label") {
			t.Errorf("bounded preflight = %q, want --rm and no label", pre)
		}
		if run := g.argv["gate_run"]; slices.Contains(run, "--rm") {
			t.Errorf("bounded gate_run kept --rm: %q", run)
		}
	})
	t.Run("k1_remove_failed_oom", func(t *testing.T) {
		log := boundedContainerState(t, "512m", false)
		g, out, code, disp := runOOMGate(t, bg, oomGate{text: oomGateText, code: 1, gateOOM: "true", removeFail: true})
		name := gateRunName(g.argv["gate_run"])
		if disp != gateOOMKilled || code != 1 || out != oomGateText+gateOOMKilledTrailer("512m", []string{"gate container " + name}) {
			t.Fatalf("= (%q, %d, %s), want row a's result byte-identical", out, code, disp)
		}
		wantLog := fmt.Sprintf(`"event":"gate_container_remove_failed","name":%q,"label":%q,"exit_code":1`, name, gateiso.GateContainerLabel)
		if !strings.Contains(log.String(), wantLog) {
			t.Errorf("log lacks %s:\n%s", wantLog, log)
		}
	})
	t.Run("k2_remove_failed_not_oom", func(t *testing.T) {
		log := boundedContainerState(t, "512m", false)
		_, out, code, disp := runOOMGate(t, bg, oomGate{text: oomGateText, code: 1, removeFail: true})
		if disp != gateExecuted || code != 1 || out != oomGateText {
			t.Fatalf("= (%q, %d, %s), want the gate text byte-identical", out, code, disp)
		}
		if !strings.Contains(log.String(), `"event":"gate_container_remove_failed"`) || !strings.Contains(log.String(), gateiso.GateContainerLabel) {
			t.Errorf("log lacks gate_container_remove_failed naming the label:\n%s", log)
		}
	})
	t.Run("l_launch_failed_removed", func(t *testing.T) {
		boundedContainerState(t, "512m", false)
		g, _, code, disp := runOOMGate(t, marked, oomGate{text: dockerLaunch127Text, code: 125, gateOOM: "true"})
		if disp != gateLaunchFailed || code != 125 {
			t.Fatalf("(code, disp) = (%d, %s), want (125, launch_failed)", code, disp)
		}
		if g.counts["gate_kill"] != 1 || g.counts["oom_inspect"] != 0 {
			t.Errorf("counts = %v, want exactly one gate_kill and no inspect", g.counts)
		}
	})
	for _, code := range []int{75, 73} {
		t.Run(fmt.Sprintf("m_exit_%d_oom", code), func(t *testing.T) {
			boundedContainerState(t, "512m", false)
			_, _, gotCode, disp := runOOMGate(t, bg, oomGate{text: oomGateText, code: code, gateOOM: "true"})
			if disp != gateOOMKilled || gotCode != code {
				t.Fatalf("(code, disp) = (%d, %s), want (%d, oom_killed): A2.2 precedence over the exit code", gotCode, disp, code)
			}
		})
	}
}

// TestRunVerifyCommittedTree_NoVerdict_OOMKilled (q) drives the REAL
// runVerifyCommittedTree on the scripted bounded container runtime (launch
// marker present): an OOM-attested exit 1, 75 or 73 is gateOOMKilled with
// outcome failed and no_verdict=oom_killed (A2.2: absent verifyExitDisposition's
// executed-only remap, 75 / 73 would read temp_fail / lock_refused), and the
// same exit 1 with inspect `false` is executed and declares nothing.
func TestRunVerifyCommittedTree_NoVerdict_OOMKilled(t *testing.T) {
	for _, code := range []int{1, 75, 73} {
		t.Run(fmt.Sprintf("exit_%d_attested", code), func(t *testing.T) {
			boundedContainerState(t, "512m", false)
			scriptOOMGate(t, oomGate{text: oomGateText, code: code, marker: true, gateOOM: "true"})
			repo, head := gateRepoWithCommit(t)
			ev, _, outcome, disp := runVerifyCommittedTree(context.Background(), "make verify", repo, head, time.Minute, nil)
			if outcome != "failed" || disp != gateOOMKilled {
				t.Fatalf("outcome/disp = %q/%s, want failed/oom_killed", outcome, disp)
			}
			if v, ok := noVerdictOf(t, ev); !ok || v != noVerdictOOMKilled {
				t.Errorf("no_verdict = %q (present %v), want %q:\n%s", v, ok, noVerdictOOMKilled, ev.Payload)
			}
		})
	}
	t.Run("exit_1_not_attested", func(t *testing.T) {
		boundedContainerState(t, "512m", false)
		scriptOOMGate(t, oomGate{text: oomGateText, code: 1, marker: true})
		repo, head := gateRepoWithCommit(t)
		ev, _, outcome, disp := runVerifyCommittedTree(context.Background(), "make verify", repo, head, time.Minute, nil)
		if outcome != "failed" || disp != gateExecuted {
			t.Fatalf("outcome/disp = %q/%s, want failed/executed", outcome, disp)
		}
		if v, ok := noVerdictOf(t, ev); ok {
			t.Errorf("an executed red declared no_verdict %q:\n%s", v, ev.Payload)
		}
	})
}

// TestGateOOMKilledVocabulary pins verifyoom.go: the error leads with the OOM
// lead verbatim and resolves BOTH sentinels (category C through
// committedGateFailureCategory / pushFailureCategory), never
// ErrCommittedTestsFailed; every reason names the trusted bound; the trailer
// states no verdict; the log returns the matching trace event.
func TestGateOOMKilledVocabulary(t *testing.T) {
	boundedContainerState(t, "512m", false)
	reason := gateOOMKilledReason("make verify", "full")
	if !strings.HasPrefix(reason, verifyGateOOMKilledLead+":") || !strings.Contains(reason, "FISHHAWK_GATE_MEMORY=512m") {
		t.Errorf("reason = %q, want the lead and the bound", reason)
	}
	err := newGateOOMKilledError(reason, "out tail")
	if err.Error() != reason+"\nout tail" {
		t.Errorf("Error() = %q, want the reason then the output verbatim", err.Error())
	}
	if !errors.Is(err, gitops.ErrVerifyInfraFailure) || !errors.Is(err, errVerifyGateOOMKilled) {
		t.Errorf("err does not resolve both sentinels: %v", err)
	}
	if errors.Is(err, gitops.ErrCommittedTestsFailed) || errors.Is(err, errVerifyGateTimedOut) {
		t.Errorf("err resolves a verdict / timeout sentinel: %v", err)
	}
	if got := committedGateFailureCategory(err); got != "C" {
		t.Errorf("committedGateFailureCategory = %q, want C", got)
	}
	if got := pushFailureCategory(err); got != "C" {
		t.Errorf("pushFailureCategory = %q, want C", got)
	}
	if got := newGateOOMKilledError(reason, "").Error(); got != reason {
		t.Errorf("empty output Error() = %q, want the reason alone", got)
	}
	for _, s := range []string{mergeCandidateOOMKilledDetail(), diffCoverageOOMKilledReason("go test -cover ./...")} {
		if !strings.Contains(s, "FISHHAWK_GATE_MEMORY=512m") {
			t.Errorf("%q does not name the bound", s)
		}
	}
	if r := diffCoverageOOMKilledReason("go test -cover ./..."); !strings.HasPrefix(r, verifyGateOOMKilledLead+": diff-coverage command ") {
		t.Errorf("diff-coverage reason = %q, want the lead naming the coverage command", r)
	}
	if diffCoverageNotMeasuredOutcome != "not_measured" {
		t.Errorf("diffCoverageNotMeasuredOutcome = %q", diffCoverageNotMeasuredOutcome)
	}
	tr := gateOOMKilledTrailer("512m", []string{"gate container a", "Postgres service container b"})
	for _, w := range []string{"--- fishhawk-runner: gate container OOM-killed, no verdict ---", "gate container a and Postgres service container b", "FISHHAWK_GATE_MEMORY=512m", "INCOMPLETE", "proves nothing"} {
		if !strings.Contains(tr, w) {
			t.Errorf("trailer lacks %q: %q", w, tr)
		}
	}
	var log strings.Builder
	cfg := config{runID: "r1", stageID: "s1", verifyCmd: "make verify"}
	ev := logVerifyGateOOMKilled(&log, cfg, 2, "full")
	if ev.Kind != "verify_gate_oom_killed" || !strings.Contains(string(ev.Payload), `"memory":"512m"`) {
		t.Errorf("event = %s %s", ev.Kind, ev.Payload)
	}
	if !strings.Contains(log.String(), `"event":"verify_gate_oom_killed","run_id":"r1","stage_id":"s1","iteration":2,"form":"full","memory":"512m"`) {
		t.Errorf("log line = %q", log.String())
	}
}

// TestGateOOMMemory_UnsetIsDefensive: with no isolation state the bound reads
// `(unset)` rather than an empty value.
func TestGateOOMMemory_UnsetIsDefensive(t *testing.T) {
	installGateState(t, nil)
	if got := gateOOMMemory(); got != "(unset)" {
		t.Errorf("gateOOMMemory() = %q, want (unset)", got)
	}
	if !strings.Contains(gateOOMKilledTrailer("", nil), "FISHHAWK_GATE_MEMORY=(unset)") {
		t.Error("an empty trailer memory must render (unset)")
	}
}
