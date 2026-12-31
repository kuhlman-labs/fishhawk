package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/kuhlman-labs/fishhawk/runner/internal/agent"
	"github.com/kuhlman-labs/fishhawk/runner/internal/upload"
)

// ---------------------------------------------------------------------------
// #4036 — pure helpers.
// ---------------------------------------------------------------------------

func TestIsFailureSignalLine(t *testing.T) {
	cases := []struct {
		line string
		want bool
	}{
		{"--- FAIL: TestX (0.00s)", true},
		{"    --- FAIL: TestX/sub (0.00s)", true},
		{"FAIL\texample.com/m/pkg\t0.12s", true},
		{"FAIL\texample.com/m/pkg [build failed]", true},
		{"FAIL\texample.com/m/pkg [setup failed]", true},
		{"FAIL", true},
		{"FAIL\r", true},
		{"panic: runtime error: index out of range", true},
		{"WARNING: DATA RACE", true},
		{"==================\tWARNING: DATA RACE", true},
		{"FAILED to connect", false},
		{"--- PASS: TestX (0.00s)", false},
		{"ok  \texample.com/m/pkg\t0.1s", false},
		{"some FAIL text", false},
		{"  panic: indented is a stack frame, not the banner", false},
		{"", false},
	}
	for _, c := range cases {
		if got := isFailureSignalLine(c.line); got != c.want {
			t.Errorf("isFailureSignalLine(%q) = %t, want %t", c.line, got, c.want)
		}
	}
}

func TestParseVerifyFailures(t *testing.T) {
	t.Run("tests, subtests, packages, dedupe in order", func(t *testing.T) {
		out := strings.Join([]string{
			"=== RUN   TestA",
			"    --- FAIL: TestA/sub (0.00s)",
			"--- FAIL: TestA (0.00s)",
			"--- FAIL: TestA (0.00s)",
			"FAIL",
			"FAIL\texample.com/m/pkg/a\t0.10s",
			"FAIL\texample.com/m/pkg/a\t0.10s",
			"--- FAIL: TestB (0.00s)\r",
			"FAIL\texample.com/m/pkg/b\t0.20s\r",
		}, "\n")
		got := parseVerifyFailures(out)
		if want := []string{"TestA/sub", "TestA", "TestB"}; !reflect.DeepEqual(got.tests, want) {
			t.Errorf("tests = %q, want %q", got.tests, want)
		}
		if want := []string{"example.com/m/pkg/a", "example.com/m/pkg/b"}; !reflect.DeepEqual(got.pkgs, want) {
			t.Errorf("pkgs = %q, want %q", got.pkgs, want)
		}
		if len(got.buildFailed) != 0 {
			t.Errorf("buildFailed = %q, want none", got.buildFailed)
		}
	})
	t.Run("build and setup failures are recorded", func(t *testing.T) {
		out := "# example.com/m/pkg/b\npkg/b/b.go:3: undefined: a.Old\nFAIL\texample.com/m/pkg/b [build failed]\nFAIL\texample.com/m/pkg/c [setup failed]\n"
		got := parseVerifyFailures(out)
		if want := []string{"example.com/m/pkg/b", "example.com/m/pkg/c"}; !reflect.DeepEqual(got.pkgs, want) || !reflect.DeepEqual(got.buildFailed, want) {
			t.Errorf("pkgs = %q buildFailed = %q, want both %q", got.pkgs, got.buildFailed, want)
		}
	})
	t.Run("entry count and entry length are capped", func(t *testing.T) {
		var b strings.Builder
		for i := 0; i < 15; i++ {
			fmt.Fprintf(&b, "--- FAIL: Test%02d (0.00s)\nFAIL\texample.com/m/p%02d\t0.1s\n", i, i)
		}
		long := strings.Repeat("L", 300)
		got := parseVerifyFailures(b.String())
		if len(got.tests) != verifyFailureParseMaxEntries || len(got.pkgs) != verifyFailureParseMaxEntries {
			t.Errorf("len(tests)=%d len(pkgs)=%d, want both %d", len(got.tests), len(got.pkgs), verifyFailureParseMaxEntries)
		}
		got = parseVerifyFailures("--- FAIL: " + long + " (0.00s)\n")
		if len(got.tests) != 1 || len(got.tests[0]) != verifyFailureParseMaxEntryBytes {
			t.Errorf("tests = %q, want one entry capped at %d bytes", got.tests, verifyFailureParseMaxEntryBytes)
		}
	})
	t.Run("a lossy package list is flagged", func(t *testing.T) {
		pkgLines := func(n int) string {
			var b strings.Builder
			for i := 0; i < n; i++ {
				fmt.Fprintf(&b, "FAIL\texample.com/m/p%02d\t0.1s\n", i)
			}
			return b.String()
		}
		testLines := func(n int) string {
			var b strings.Builder
			for i := 0; i < n; i++ {
				fmt.Fprintf(&b, "--- FAIL: T%02d (0.00s)\n", i)
			}
			return b.String()
		}
		cases := []struct {
			name string
			out  string
			want bool
		}{
			{"exactly the cap is complete", pkgLines(verifyFailureParseMaxEntries), false},
			{"a repeat past the cap drops nothing", pkgLines(verifyFailureParseMaxEntries) + "FAIL\texample.com/m/p00\t0.1s\n", false},
			{"a distinct package past the cap is dropped", pkgLines(verifyFailureParseMaxEntries + 1), true},
			{"a path cut at the byte cap", "FAIL\texample.com/" + strings.Repeat("x", verifyFailureParseMaxEntryBytes) + "/pkg/a\t0.1s\n", true},
			{"tests past the cap do not flag packages", testLines(verifyFailureParseMaxEntries+5) + "FAIL\texample.com/m/pkg/b\t0.1s\n", false},
		}
		for _, c := range cases {
			if got := parseVerifyFailures(c.out).pkgsLossy; got != c.want {
				t.Errorf("%s: pkgsLossy = %t, want %t", c.name, got, c.want)
			}
		}
	})
	t.Run("no failure lines", func(t *testing.T) {
		got := parseVerifyFailures("ok  \texample.com/m/pkg\t0.1s\nlint: 1 issue\n")
		if len(got.tests)+len(got.pkgs)+len(got.buildFailed) != 0 {
			t.Errorf("got %+v, want nothing parsed", got)
		}
	})
}

func TestVerifyFailureScopeRelation(t *testing.T) {
	scope := []string{"pkg/a"}
	cases := []struct {
		name  string
		f     verifyFailures
		scope []string
		want  string
	}{
		{"outside", verifyFailures{pkgs: []string{"example.com/m/pkg/b"}}, scope, verifyRelationOutside},
		{"every package outside", verifyFailures{pkgs: []string{"example.com/m/pkg/b", "example.com/m/pkg/c"}}, scope, verifyRelationOutside},
		{"inside by import-path suffix", verifyFailures{pkgs: []string{"example.com/m/pkg/a"}}, scope, verifyRelationInside},
		{"inside by equality", verifyFailures{pkgs: []string{"pkg/a"}}, scope, verifyRelationInside},
		{"one inside among outside", verifyFailures{pkgs: []string{"example.com/m/pkg/b", "example.com/m/pkg/a"}}, scope, verifyRelationInside},
		{"suffix collision errs inside", verifyFailures{pkgs: []string{"example.com/other/pkg/a"}}, scope, verifyRelationInside},
		{"partial segment is not a suffix match", verifyFailures{pkgs: []string{"example.com/m/xpkg/a"}}, scope, verifyRelationOutside},
		{"subpackage of a scope dir is outside", verifyFailures{pkgs: []string{"example.com/m/pkg/a/sub"}}, scope, verifyRelationOutside},
		{"unknown: no failing package", verifyFailures{tests: []string{"TestX"}}, scope, verifyRelationUnknown},
		{"unknown: empty scope", verifyFailures{pkgs: []string{"example.com/m/pkg/b"}}, nil, verifyRelationUnknown},
		{"unknown: root scope", verifyFailures{pkgs: []string{"example.com/m/pkg/b"}}, []string{".", "pkg/a"}, verifyRelationUnknown},
		// #4036 approval condition 1: a build/setup failure is never a flake.
		{"build failed outside is inside", verifyFailures{pkgs: []string{"example.com/m/pkg/b"}, buildFailed: []string{"example.com/m/pkg/b"}}, scope, verifyRelationInside},
		{"setup failed outside is inside", verifyFailures{pkgs: []string{"example.com/m/pkg/c"}, buildFailed: []string{"example.com/m/pkg/c"}}, scope, verifyRelationInside},
		{"build failed beats an empty scope", verifyFailures{pkgs: []string{"example.com/m/pkg/b"}, buildFailed: []string{"example.com/m/pkg/b"}}, nil, verifyRelationInside},
		// A lossy package list (an entry dropped past the cap, or a path cut
		// at the byte cap) can never answer outside.
		{"lossy all-outside is unknown", verifyFailures{pkgs: []string{"example.com/m/pkg/b"}, pkgsLossy: true}, scope, verifyRelationUnknown},
		{"lossy with a parsed inside package is inside", verifyFailures{pkgs: []string{"example.com/m/pkg/b", "example.com/m/pkg/a"}, pkgsLossy: true}, scope, verifyRelationInside},
	}
	for _, c := range cases {
		if got := verifyFailureScopeRelation(c.f, c.scope); got != c.want {
			t.Errorf("%s: verifyFailureScopeRelation(%+v, %q) = %q, want %q", c.name, c.f, c.scope, got, c.want)
		}
	}
	// End to end through the parser: a `[build failed]` line for an outside
	// package must classify inside.
	if got := verifyFailureScopeRelation(parseVerifyFailures("FAIL\texample.com/m/pkg/b [build failed]\n"), scope); got != verifyRelationInside {
		t.Errorf("parsed [build failed] outside package = %q, want inside", got)
	}
	// End to end at the parse caps: classification stays conservative when a
	// package entry is omitted or truncated.
	outsideLines := func(n int) string {
		var b strings.Builder
		for i := 0; i < n; i++ {
			fmt.Fprintf(&b, "FAIL\texample.com/m/out%02d\t0.1s\n", i)
		}
		return b.String()
	}
	longScope := []string{"pkg/" + strings.Repeat("d", verifyFailureParseMaxEntryBytes)}
	ends := []struct {
		name  string
		out   string
		scope []string
		want  string
	}{
		{"exactly the cap, all outside", outsideLines(verifyFailureParseMaxEntries), scope, verifyRelationOutside},
		{"the cap of outside, then an in-scope package", outsideLines(verifyFailureParseMaxEntries) + "FAIL\texample.com/m/pkg/a\t0.1s\n", scope, verifyRelationUnknown},
		{"one past the cap, all outside", outsideLines(verifyFailureParseMaxEntries + 1), scope, verifyRelationUnknown},
		{"a path whose scope suffix is cut at the byte cap", "FAIL\texample.com/m/" + longScope[0] + "\t0.1s\n", longScope, verifyRelationUnknown},
	}
	for _, e := range ends {
		if got := verifyFailureScopeRelation(parseVerifyFailures(e.out), e.scope); got != e.want {
			t.Errorf("%s: relation = %q, want %q", e.name, got, e.want)
		}
	}
}

func TestIsNoopFixIteration(t *testing.T) {
	cases := []struct {
		name      string
		prev, cur string
		fixed     bool
		want      bool
	}{
		{"empty previous tree", "", "t1", true, false},
		{"empty current tree", "t1", "", true, false},
		{"no fix since the last verify", "t1", "t1", false, false},
		{"tree changed", "t1", "t2", true, false},
		{"identical tree after a fix", "t1", "t1", true, true},
	}
	for _, c := range cases {
		if got := isNoopFixIteration(c.prev, c.cur, c.fixed); got != c.want {
			t.Errorf("%s: isNoopFixIteration(%q, %q, %t) = %t, want %t", c.name, c.prev, c.cur, c.fixed, got, c.want)
		}
	}
}

func TestRetainFailureSignalLines(t *testing.T) {
	numbered := func(n int, signals map[int]string) []string {
		lines := make([]string, n)
		for i := range lines {
			if s, ok := signals[i]; ok {
				lines[i] = s
			} else {
				lines[i] = fmt.Sprintf("ctx-%02d", i)
			}
		}
		return lines
	}
	join := func(lines []string) string { return strings.Join(lines, "\n") + "\n" }

	t.Run("no signal line yields an empty block", func(t *testing.T) {
		block, retained, kept, omitted := retainFailureSignalLines(join(numbered(30, nil)), 1<<10)
		if block != "" || retained != 0 || kept != 0 || omitted != 0 {
			t.Errorf("got (%q, %d, %d, %d), want all zero", block, retained, kept, omitted)
		}
	})
	t.Run("overlapping windows merge", func(t *testing.T) {
		lines := numbered(12, map[int]string{3: "--- FAIL: TestA (0.00s)", 5: "FAIL\tex/pkg\t0.1s"})
		block, retained, kept, _ := retainFailureSignalLines(join(lines), 1<<10)
		want := join(lines[1:10]) // [3-2, 5+4]
		if block != want {
			t.Errorf("block =\n%s\nwant\n%s", block, want)
		}
		if retained != len(want) || kept != 2 {
			t.Errorf("retained=%d kept=%d, want %d, 2", retained, kept, len(want))
		}
	})
	t.Run("disjoint windows are separated", func(t *testing.T) {
		lines := numbered(30, map[int]string{2: "panic: boom", 20: "WARNING: DATA RACE"})
		block, retained, kept, _ := retainFailureSignalLines(join(lines), 1<<10)
		want := join(lines[0:7]) + verifyFixSignalSeparator + join(lines[18:25])
		if block != want {
			t.Errorf("block =\n%s\nwant\n%s", block, want)
		}
		if retained != len(want)-len(verifyFixSignalSeparator) || kept != 2 {
			t.Errorf("retained=%d kept=%d, want %d, 2", retained, kept, len(want)-len(verifyFixSignalSeparator))
		}
	})
	t.Run("long lines are capped with a truncation suffix", func(t *testing.T) {
		long := "--- FAIL: TestLong " + strings.Repeat("x", 3000)
		block, retained, kept, _ := retainFailureSignalLines(long+"\n", 8<<10)
		if kept != 1 || !strings.HasPrefix(block, long[:verifyFixSignalLineMaxBytes]) {
			t.Fatalf("kept=%d block=%.80q, want the capped signal line", kept, block)
		}
		if !strings.Contains(block, fmt.Sprintf("[... line truncated, %d more bytes]", len(long)-verifyFixSignalLineMaxBytes)) {
			t.Errorf("block lacks the truncation suffix: %.200q", block[len(block)-100:])
		}
		if retained != verifyFixSignalLineMaxBytes+1 {
			t.Errorf("retained = %d, want %d (capped prefix + newline)", retained, verifyFixSignalLineMaxBytes+1)
		}
	})
	t.Run("budget overflow counts omitted lines and stays bounded", func(t *testing.T) {
		var b strings.Builder
		for i := 0; i < 100; i++ {
			fmt.Fprintf(&b, "FAIL\texample.com/m/pkg%03d\t0.01s\n", i)
		}
		const budget = 1000
		block, _, kept, omitted := retainFailureSignalLines(b.String(), budget)
		if len(block) > budget {
			t.Errorf("len(block) = %d, want <= budget %d", len(block), budget)
		}
		if kept == 0 || omitted == 0 || kept+omitted != 100 {
			t.Errorf("kept=%d omitted=%d, want both > 0 summing to 100", kept, omitted)
		}
	})
}

// ---------------------------------------------------------------------------
// #4036 — the no-op fix detection and the flake re-run, driven through the
// REAL runVerifyFixLoop.
//
// The fixture is a real repo whose base commit carries pkg/a/a.go; the
// agent's in-scope edit MODIFIES it, so StageScoped commits and the scoped
// package set is [pkg/a]. The verify command is scripted per CALL from an
// invocation counter outside the throwaway clone, against the real
// scoped-then-full sequence: an iteration whose scoped form passes makes two
// calls (FISHHAWK_VERIFY_PACKAGES set on the first only), one whose scoped
// form fails makes one. Every call is recorded and checked against the
// script, so a fixture that drifts from the loop's real call sequence fails.
// ---------------------------------------------------------------------------

type noopVerifyStep struct {
	scoped bool // the call must carry FISHHAWK_VERIFY_PACKAGES
	out    string
	rc     int
	hang   bool // print out, then sleep past the verify timeout
}

const (
	noopPassOut    = "ok  \texample.com/m/pkg/a\t0.01s\n"
	noopOutsideOut = "=== RUN   TestFlaky\n--- FAIL: TestFlaky (0.01s)\n    flaky_test.go:9: timing\nFAIL\nFAIL\texample.com/m/pkg/b\t0.02s\n"
	noopInsideOut  = "--- FAIL: TestInside (0.00s)\nFAIL\nFAIL\texample.com/m/pkg/a\t0.01s\n"
	noopBuildOut   = "# example.com/m/pkg/b\npkg/b/b.go:3:9: undefined: a.Old\nFAIL\texample.com/m/pkg/b [build failed]\n"
	// noopLintOut is a lint-leg failure: no `FAIL\t<pkg>` line, so the
	// relation is unknown.
	noopLintOut = "pkg/a/a.go:3:1: exported const X should have comment (revive)\n1 issues:\n* revive: 1\nscripts/test: lint failed in runner\n"
)

// noopOverflowOut is a multi-module aggregate failure whose in-scope package
// is reported AFTER verifyFailureParseMaxEntries outside packages.
var noopOverflowOut = func() string {
	var b strings.Builder
	for i := 0; i < verifyFailureParseMaxEntries; i++ {
		fmt.Fprintf(&b, "--- FAIL: TestOut%02d (0.00s)\nFAIL\texample.com/m/out%02d\t0.01s\n", i, i)
	}
	b.WriteString("--- FAIL: TestInside (0.00s)\nFAIL\texample.com/m/pkg/a\t0.01s\n")
	return b.String()
}()

func scopedPass() noopVerifyStep           { return noopVerifyStep{scoped: true, out: noopPassOut} }
func scopedFail(out string) noopVerifyStep { return noopVerifyStep{scoped: true, out: out, rc: 1} }
func fullPass() noopVerifyStep             { return noopVerifyStep{out: noopPassOut} }
func fullFail(out string) noopVerifyStep   { return noopVerifyStep{out: out, rc: 1} }

type noopLoopFixture struct {
	cfg   config
	repo  string
	dir   string
	steps []noopVerifyStep
}

func newNoopLoopFixture(t *testing.T, maxIter int, steps ...noopVerifyStep) *noopLoopFixture {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	repo, runGit := compileGateRepo(t)
	if err := os.MkdirAll(filepath.Join(repo, "pkg", "a"), 0o755); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(repo, "pkg", "a", "a.go"), "package a\n")
	runGit("add", "-A")
	runGit("commit", "-m", "base", "--no-verify")
	// The agent's in-scope edit: MODIFY the tracked Go file.
	mustWrite(t, filepath.Join(repo, "pkg", "a", "a.go"), "package a\n\n// agent change\n")

	dir := t.TempDir()
	for i, s := range steps {
		mustWrite(t, filepath.Join(dir, fmt.Sprintf("out.%d", i+1)), s.out)
		mustWrite(t, filepath.Join(dir, fmt.Sprintf("rc.%d", i+1)), fmt.Sprintf("%d\n", s.rc))
		if s.hang {
			mustWrite(t, filepath.Join(dir, fmt.Sprintf("hang.%d", i+1)), "")
		}
	}
	script := filepath.Join(dir, "verify.sh")
	mustWrite(t, script, fmt.Sprintf(`#!/bin/sh
d=%q
n=$(cat "$d/count" 2>/dev/null || echo 0)
n=$((n+1))
echo "$n" > "$d/count"
printf '%%s pkgs=[%%s]\n' "$n" "$%s" >> "$d/calls.log"
if [ -f "$d/out.$n" ]; then cat "$d/out.$n"; if [ -f "$d/hang.$n" ]; then sleep 300; fi; exit "$(cat "$d/rc.$n")"; fi
echo "verify fixture: unscripted call $n"
exit 97
`, dir, verifyPackagesEnvVar))
	return &noopLoopFixture{
		cfg: config{
			runID:               verifiedTreeRunID,
			stageID:             verifiedTreeStageID,
			workingDir:          repo,
			verifyCmd:           "sh " + script,
			verifyMaxIterations: maxIter,
			scopeFiles:          []upload.ScopeFile{{Path: "pkg/a/a.go", Operation: "modify"}},
			// The scripts below pin the scoped-then-full pair on every
			// iteration; their subject is the no-op / flake behaviour, not
			// the #5693 first-iteration skip.
			scopedPrepass: scopedPrepassAlways,
		},
		repo:  repo,
		dir:   dir,
		steps: steps,
	}
}

// assertCalls checks the recorded verify calls against the script: the same
// count, and FISHHAWK_VERIFY_PACKAGES set exactly on the scoped calls.
func (f *noopLoopFixture) assertCalls(t *testing.T) {
	t.Helper()
	lines := readVerifyFormLog(t, filepath.Join(f.dir, "calls.log"))
	if len(lines) != len(f.steps) {
		t.Errorf("verify calls = %d, want %d scripted: %q", len(lines), len(f.steps), lines)
	}
	for i, l := range lines {
		if i >= len(f.steps) {
			break
		}
		if scoped := !strings.Contains(l, "pkgs=[]"); scoped != f.steps[i].scoped {
			t.Errorf("verify call %d = %q, want scoped=%t", i+1, l, f.steps[i].scoped)
		}
	}
}

// cappedInvoker is a fix agent that changes nothing (unless edit is set) and
// FAILS the test past a hard call cap, so a missing refund bound reddens
// instead of looping.
func cappedInvoker(t *testing.T, limit int, edit func(callIdx int)) *fakeInvoker {
	return &fakeInvoker{
		canned: agent.Result{OK: true},
		onInvoke: func(i int, _ agent.Invocation) {
			if i >= limit {
				t.Fatalf("fix invoker called %d times, past the hard cap %d — the no-op refund is unbounded", i+1, limit)
			}
			if edit != nil {
				edit(i)
			}
		},
	}
}

func (f *noopLoopFixture) run(t *testing.T, inv *fakeInvoker) (agent.Result, string, string) {
	t.Helper()
	res := agent.Result{OK: true}
	var logSink strings.Builder
	_, tree, err := runVerifyFixLoop(context.Background(), &f.cfg, nil, "", inv, agent.Invocation{}, &res, &logSink)
	if err != nil {
		t.Fatalf("runVerifyFixLoop: %v\n%s", err, logSink.String())
	}
	f.assertCalls(t)
	return res, tree, logSink.String()
}

func eventPayloads(t *testing.T, res agent.Result, kind string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, ev := range res.Events {
		if ev.Kind != kind {
			continue
		}
		var p map[string]any
		if err := json.Unmarshal(ev.Payload, &p); err != nil {
			t.Fatalf("%s payload: %v", kind, err)
		}
		out = append(out, p)
	}
	return out
}

func noopSummaryOf(t *testing.T, res agent.Result) map[string]any {
	t.Helper()
	s := eventPayloads(t, res, "verify_summary")
	if len(s) != 1 {
		t.Fatalf("verify_summary events = %d, want 1", len(s))
	}
	return s[0]
}

func countAdmitted(noops []map[string]any) (admitted int) {
	for _, p := range noops {
		if p["admitted"] == true {
			admitted++
		}
	}
	return admitted
}

// M1: a no-op fix of an outside-change failure, and the identical tree then
// passes — recorded as a flake re-run, not as a fix.
func TestRunVerifyFixLoop_NoopOutsideFailureRerunPasses(t *testing.T) {
	f := newNoopLoopFixture(t, 1, scopedPass(), fullFail(noopOutsideOut), scopedPass(), fullPass())
	inv := cappedInvoker(t, 3, nil)
	res, tree, log := f.run(t, inv)

	if !res.OK || tree == "" {
		t.Fatalf("the identical tree passed the full form, so the stage passes with a verified tree: OK=%t tree=%q\n%s", res.OK, tree, log)
	}
	if inv.callIdx != 1 {
		t.Errorf("fix invokes = %d, want exactly 1", inv.callIdx)
	}
	noops := eventPayloads(t, res, verifyFixNoopEvent)
	if len(noops) != 1 || noops[0]["admitted"] != true || noops[0]["relation"] != verifyRelationOutside {
		t.Fatalf("verify_fix_noop = %v, want one admitted=true relation=outside\n%s", noops, log)
	}
	if !reflect.DeepEqual(noops[0]["failing_tests"], []any{"TestFlaky"}) || noops[0]["tree_sha"] == "" {
		t.Errorf("verify_fix_noop payload = %v, want failing_tests [TestFlaky] and a tree_sha", noops[0])
	}
	reruns := eventPayloads(t, res, verifyFlakeRerunEvent)
	if len(reruns) != 1 || reruns[0]["outcome"] != "passed" {
		t.Errorf("verify_flake_rerun = %v, want one outcome=passed", reruns)
	}
	sum := noopSummaryOf(t, res)
	detail, _ := sum["detail"].(string)
	if sum["outcome"] != "passed" || !strings.HasPrefix(detail, verifyFlakeRerunLead) || !strings.Contains(detail, "TestFlaky") {
		t.Errorf("verify_summary = %v, want outcome=passed with a %s detail naming TestFlaky", sum, verifyFlakeRerunLead)
	}
	if !reflect.DeepEqual(sum["flaky_tests"], []any{"TestFlaky"}) {
		t.Errorf("verify_summary flaky_tests = %v, want [TestFlaky]", sum["flaky_tests"])
	}
}

// TestRunVerifyFixLoop_AutoNoopFlakeRerunAfterDirectFullFailure (#5693): under
// the auto default the first iteration runs the FULL form directly; when it
// fails outside the change and the fix agent changes nothing, the #4036 flake
// re-run follows a fix re-invoke, so it keeps the scoped pre-pass then (c2):
// full, then scoped and full.
func TestRunVerifyFixLoop_AutoNoopFlakeRerunAfterDirectFullFailure(t *testing.T) {
	f := newNoopLoopFixture(t, 1, fullFail(noopOutsideOut), scopedPass(), fullPass())
	f.cfg.scopedPrepass = "" // the production (auto) default
	inv := cappedInvoker(t, 3, nil)
	res, tree, log := f.run(t, inv)

	if !res.OK || tree == "" {
		t.Fatalf("the identical tree passed the full form: OK=%t tree=%q\n%s", res.OK, tree, log)
	}
	if inv.callIdx != 1 {
		t.Errorf("fix invokes = %d, want exactly 1", inv.callIdx)
	}
	noops := eventPayloads(t, res, verifyFixNoopEvent)
	if len(noops) != 1 || noops[0]["admitted"] != true {
		t.Errorf("verify_fix_noop = %v, want one admitted\n%s", noops, log)
	}
	if reruns := eventPayloads(t, res, verifyFlakeRerunEvent); len(reruns) != 1 || reruns[0]["outcome"] != "passed" {
		t.Errorf("verify_flake_rerun = %v, want one outcome=passed", reruns)
	}
	if n := strings.Count(log, `"event":"verify_scoped_prepass_skipped"`); n != 1 {
		t.Errorf("verify_scoped_prepass_skipped lines = %d, want 1 (iteration 1 only)\n%s", n, log)
	}
}

// M2: the identical tree fails again entirely outside the change — category
// C with the outside-change lead, and no further fix re-invoke.
func TestRunVerifyFixLoop_NoopOutsideFailureReproducedIsCategoryC(t *testing.T) {
	f := newNoopLoopFixture(t, 2, scopedPass(), fullFail(noopOutsideOut), scopedPass(), fullFail(noopOutsideOut))
	inv := cappedInvoker(t, 3, nil)
	res, tree, log := f.run(t, inv)

	if res.OK || res.FailureCategory != "C" {
		t.Fatalf("OK=%t category=%q, want a category-C failure\n%s", res.OK, res.FailureCategory, log)
	}
	if !strings.HasPrefix(res.FailureReason, verifyFailureOutsideChangeLead) || !strings.Contains(res.FailureReason, "TestFlaky") {
		t.Errorf("FailureReason = %.300q, want the %s lead naming TestFlaky", res.FailureReason, verifyFailureOutsideChangeLead)
	}
	if tree != "" {
		t.Errorf("verified tree = %q, want empty", tree)
	}
	if inv.callIdx != 1 {
		t.Errorf("fix invokes = %d, want exactly 1 (a reproduced outside failure is not re-invoked)", inv.callIdx)
	}
	reruns := eventPayloads(t, res, verifyFlakeRerunEvent)
	if len(reruns) != 1 || reruns[0]["outcome"] != "failed" {
		t.Errorf("verify_flake_rerun = %v, want one outcome=failed", reruns)
	}
	sum := noopSummaryOf(t, res)
	if detail, _ := sum["detail"].(string); sum["outcome"] != "failed" || !strings.HasPrefix(detail, verifyFailureOutsideChangeLead) {
		t.Errorf("verify_summary = %v, want outcome=failed with the outside-change detail", sum)
	}
}

// M3: the flake re-run fails INSIDE the change — the no-op iteration is
// refunded, so max_iterations=1 still yields a second fix re-invoke.
func TestRunVerifyFixLoop_NoopFlakeRerunFailingInsideIsRefunded(t *testing.T) {
	f := newNoopLoopFixture(t, 1, scopedPass(), fullFail(noopOutsideOut), scopedFail(noopInsideOut), scopedPass(), fullPass())
	inv := cappedInvoker(t, 3, nil)
	res, tree, log := f.run(t, inv)

	if inv.callIdx != 2 {
		t.Fatalf("fix invokes = %d, want 2 (the refunded no-op iteration consumes no fix iteration)\n%s", inv.callIdx, log)
	}
	if !res.OK || tree == "" {
		t.Errorf("OK=%t tree=%q, want the final pass", res.OK, tree)
	}
	if !strings.Contains(log, `"event":"verify_flake_rerun_refunded"`) {
		t.Errorf("log lacks verify_flake_rerun_refunded:\n%s", log)
	}
	if n := len(eventPayloads(t, res, verifyFlakeRerunEvent)); n != 0 {
		t.Errorf("verify_flake_rerun events = %d, want 0 (the re-run failed inside the change)", n)
	}
	if noops := eventPayloads(t, res, verifyFixNoopEvent); countAdmitted(noops) != 1 {
		t.Errorf("admitted no-ops = %d, want 1: %v", countAdmitted(noops), noops)
	}
}

// M4: a no-op fix of a failure INSIDE the change is recorded but never
// admitted as a flake re-run; exhaustion demotes category A as before.
func TestRunVerifyFixLoop_NoopInsideFailureIsNotAdmitted(t *testing.T) {
	f := newNoopLoopFixture(t, 1, scopedFail(noopInsideOut), scopedFail(noopInsideOut))
	inv := cappedInvoker(t, 3, nil)
	res, _, log := f.run(t, inv)

	noops := eventPayloads(t, res, verifyFixNoopEvent)
	if len(noops) != 1 || noops[0]["admitted"] != false || noops[0]["relation"] != verifyRelationInside {
		t.Fatalf("verify_fix_noop = %v, want one admitted=false relation=inside\n%s", noops, log)
	}
	if n := len(eventPayloads(t, res, verifyFlakeRerunEvent)); n != 0 {
		t.Errorf("verify_flake_rerun events = %d, want 0", n)
	}
	if res.OK || res.FailureCategory != "A" {
		t.Errorf("OK=%t category=%q, want category A on exhaustion", res.OK, res.FailureCategory)
	}
	if inv.callIdx != 1 {
		t.Errorf("fix invokes = %d, want 1", inv.callIdx)
	}
}

// M5: the flake re-run is ONCE per stage. Alternating outside/inside failures
// would re-admit every outside no-op without the bound; with it, a second
// outside no-op is recorded admitted=false and the stage spends exactly one
// refund.
func TestRunVerifyFixLoop_FlakeRerunIsOncePerStage(t *testing.T) {
	f := newNoopLoopFixture(t, 2,
		scopedPass(), fullFail(noopOutsideOut), // iter 0: outside → fix 1 (no-op)
		scopedFail(noopInsideOut),              // iter 1: admitted re-run fails inside → refund, fix 2
		scopedPass(), fullFail(noopOutsideOut), // iter 1: no-op (inside given) → fix 3
		scopedFail(noopInsideOut), // iter 2: outside no-op, bound spent → exhausted
	)
	const maxIter = 2
	inv := cappedInvoker(t, maxIter+1, nil)
	res, _, log := f.run(t, inv)

	if inv.callIdx != maxIter+1 {
		t.Errorf("fix invokes = %d, want max_iterations+1 = %d (exactly one refund)\n%s", inv.callIdx, maxIter+1, log)
	}
	noops := eventPayloads(t, res, verifyFixNoopEvent)
	if countAdmitted(noops) != 1 {
		t.Errorf("admitted no-ops = %d, want 1: %v", countAdmitted(noops), noops)
	}
	spent := false
	for _, p := range noops {
		if p["admitted"] == false && p["relation"] == verifyRelationOutside {
			spent = true
		}
	}
	if !spent {
		t.Errorf("want a second outside no-op recorded admitted=false (bound spent): %v", noops)
	}
	if res.FailureCategory != "A" {
		t.Errorf("category = %q, want A", res.FailureCategory)
	}
}

// M6: a genuine fix (the agent edits the scope file) is never a no-op.
func TestRunVerifyFixLoop_GenuineFixIsNotANoop(t *testing.T) {
	f := newNoopLoopFixture(t, 1, scopedPass(), fullFail(noopOutsideOut), scopedPass(), fullPass())
	inv := cappedInvoker(t, 3, func(int) {
		mustWrite(t, filepath.Join(f.repo, "pkg", "a", "a.go"), "package a\n\n// agent change\n// the fix\n")
	})
	res, tree, log := f.run(t, inv)

	if !res.OK || tree == "" {
		t.Fatalf("OK=%t tree=%q, want a pass\n%s", res.OK, tree, log)
	}
	if n := len(eventPayloads(t, res, verifyFixNoopEvent)); n != 0 {
		t.Errorf("verify_fix_noop events = %d, want 0 for a genuine fix", n)
	}
	if n := len(eventPayloads(t, res, verifyFlakeRerunEvent)); n != 0 {
		t.Errorf("verify_flake_rerun events = %d, want 0", n)
	}
	if sum := noopSummaryOf(t, res); sum["detail"] != nil || sum["flaky_tests"] != nil {
		t.Errorf("verify_summary = %v, want no flake detail on a genuine fix", sum)
	}
}

// M7 (#4036 approval condition 2): after an admitted no-op, the re-run's
// output carries an infra signature → the infra absorb repeats the verify on
// the SAME tree without invoking the agent. That repeat must not read as a
// second no-op: exactly ONE verify_fix_noop, no second admission or refund.
func TestRunVerifyFixLoop_InfraAbsorbAfterNoopIsNotASecondNoop(t *testing.T) {
	f := newNoopLoopFixture(t, 1,
		scopedPass(), fullFail(noopOutsideOut), // iter 0 → fix 1 (no-op)
		scopedPass(), fullFail(lintLockOutput2645+"\n"+noopOutsideOut), // iter 1: admitted re-run → infra absorb
		scopedPass(), fullPass(), // absorb repeat on the identical tree passes
	)
	inv := cappedInvoker(t, 3, nil)
	res, tree, log := f.run(t, inv)

	if !res.OK || tree == "" {
		t.Fatalf("OK=%t tree=%q, want a pass\n%s", res.OK, tree, log)
	}
	if inv.callIdx != 1 {
		t.Errorf("fix invokes = %d, want 1", inv.callIdx)
	}
	if n := len(eventPayloads(t, res, "verify_infra_flake_retry")); n != 1 {
		t.Errorf("verify_infra_flake_retry events = %d, want 1", n)
	}
	noops := eventPayloads(t, res, verifyFixNoopEvent)
	if len(noops) != 1 || countAdmitted(noops) != 1 {
		t.Errorf("verify_fix_noop = %v, want exactly ONE (admitted) — an absorb repeat is not a no-op fix\n%s", noops, log)
	}
	if strings.Contains(log, "verify_flake_rerun_refunded") {
		t.Errorf("no refund may fire:\n%s", log)
	}
	if reruns := eventPayloads(t, res, verifyFlakeRerunEvent); len(reruns) != 1 || reruns[0]["outcome"] != "passed" {
		t.Errorf("verify_flake_rerun = %v, want one outcome=passed (the marker survives the absorb)", reruns)
	}
}

// #4036 approval condition 1: a no-op fix of an OUTSIDE `[build failed]`
// package is a deterministic artifact defect — no flake re-run, no category C.
func TestRunVerifyFixLoop_NoopOutsideBuildFailureIsNotAFlake(t *testing.T) {
	f := newNoopLoopFixture(t, 1, scopedPass(), fullFail(noopBuildOut), scopedPass(), fullFail(noopBuildOut))
	inv := cappedInvoker(t, 3, nil)
	res, _, log := f.run(t, inv)

	noops := eventPayloads(t, res, verifyFixNoopEvent)
	if len(noops) != 1 || noops[0]["admitted"] != false || noops[0]["relation"] != verifyRelationInside {
		t.Fatalf("verify_fix_noop = %v, want one admitted=false relation=inside\n%s", noops, log)
	}
	if n := len(eventPayloads(t, res, verifyFlakeRerunEvent)); n != 0 {
		t.Errorf("verify_flake_rerun events = %d, want 0", n)
	}
	if res.OK || res.FailureCategory != "A" {
		t.Errorf("OK=%t category=%q, want category A (never C for a build failure)", res.OK, res.FailureCategory)
	}
	if inv.callIdx != 1 {
		t.Errorf("fix invokes = %d, want 1", inv.callIdx)
	}
}

// The tree-resolution degrade: a scope-only tree that cannot be resolved
// leaves detection OFF (fail-open to the pre-#4036 loop). Driven through the
// pure seam — runVerifyFixLoop discards the gitRevParseTreeOf error and an
// empty curTree can never match.
func TestIsNoopFixIteration_UnresolvableTreeDisablesDetection(t *testing.T) {
	cur, err := gitRevParseTreeOf(context.Background(), t.TempDir(), "HEAD")
	if err == nil || cur != "" {
		t.Fatalf("gitRevParseTreeOf on a non-repo = (%q, %v), want an error and an empty tree", cur, err)
	}
	if isNoopFixIteration("", cur, true) || isNoopFixIteration("t1", cur, true) {
		t.Error("an unresolvable current tree must never detect a no-op")
	}
}

// A more specific cause wins: a reproduced outside-change failure on an
// OVERLOADED host is the host_overloaded category C, and verify_summary does
// not carry the outside-change detail the FailureReason contradicts.
func TestRunVerifyFixLoop_HostOverloadedBeatsOutsideChange(t *testing.T) {
	withHostLoad(t, overloadedSample(), nil)
	f := newNoopLoopFixture(t, 2, scopedPass(), fullFail(noopOutsideOut), scopedPass(), fullFail(noopOutsideOut))
	res, _, log := f.run(t, cappedInvoker(t, 3, nil))

	if res.FailureCategory != "C" || !strings.HasPrefix(res.FailureReason, "host_overloaded:") {
		t.Fatalf("category=%q reason=%.120q, want C with the host_overloaded: lead\n%s", res.FailureCategory, res.FailureReason, log)
	}
	if detail, _ := noopSummaryOf(t, res)["detail"].(string); strings.HasPrefix(detail, verifyFailureOutsideChangeLead) {
		t.Errorf("verify_summary detail = %q, want no outside-change detail when host_overloaded decides", detail)
	}
}

// A refund on an UNKNOWN relation: the admitted re-run fails in the lint leg
// (no `FAIL\t<pkg>` line — lint runs before the tests, so this is a realistic
// failure). Unknown is refunded exactly like inside: max_iterations=1 still
// yields a second fix re-invoke, and it is never category C.
func TestRunVerifyFixLoop_NoopFlakeRerunFailingUnknownIsRefunded(t *testing.T) {
	f := newNoopLoopFixture(t, 1,
		scopedPass(), fullFail(noopOutsideOut), // iter 0 → fix 1 (no-op)
		scopedFail(noopLintOut),  // iter 1: admitted re-run fails in lint → refund, fix 2
		scopedPass(), fullPass(), // iter 1 again → pass
	)
	inv := cappedInvoker(t, 3, nil)
	res, tree, log := f.run(t, inv)

	if inv.callIdx != 2 {
		t.Fatalf("fix invokes = %d, want 2 (an unknown re-run failure refunds the no-op iteration)\n%s", inv.callIdx, log)
	}
	if !res.OK || tree == "" {
		t.Errorf("OK=%t tree=%q, want the final pass", res.OK, tree)
	}
	if !strings.Contains(log, `"event":"verify_flake_rerun_refunded"`) {
		t.Errorf("log lacks verify_flake_rerun_refunded:\n%s", log)
	}
	if n := len(eventPayloads(t, res, verifyFlakeRerunEvent)); n != 0 {
		t.Errorf("verify_flake_rerun events = %d, want 0 (the re-run failed, undecidably)", n)
	}
	noops := eventPayloads(t, res, verifyFixNoopEvent)
	if countAdmitted(noops) != 1 {
		t.Errorf("admitted no-ops = %d, want 1: %v", countAdmitted(noops), noops)
	}
	if len(noops) != 2 || noops[1]["relation"] != verifyRelationUnknown {
		t.Errorf("verify_fix_noop = %v, want a second, unadmitted no-op with relation=unknown", noops)
	}
}

// The flakeRerun marker survives a verify-lock contention re-run at the
// admitted iteration: the contended verify never judged the tree, its in-place
// repeat is not a second no-op, and the repeat's pass settles the flake re-run.
func TestRunVerifyFixLoop_FlakeRerunSurvivesVerifyLockContention(t *testing.T) {
	f := newNoopLoopFixture(t, 1,
		scopedPass(), fullFail(noopOutsideOut), // iter 0 → fix 1 (no-op)
		// iter 1: admitted re-run is lock-contended (exit 73) → in-place repeat
		noopVerifyStep{scoped: true, out: lockRefusalFixtureOutput, rc: verifyExitLockRefused},
		scopedPass(), fullPass(), // the repeat on the identical tree passes
	)
	inv := cappedInvoker(t, 3, nil)
	res, tree, log := f.run(t, inv)

	if !res.OK || tree == "" {
		t.Fatalf("OK=%t tree=%q, want a pass\n%s", res.OK, tree, log)
	}
	if inv.callIdx != 1 {
		t.Errorf("fix invokes = %d, want 1", inv.callIdx)
	}
	if n := countEvents(res.Events, "verify_lock_contended_retry"); n != 1 {
		t.Errorf("verify_lock_contended_retry events = %d, want 1", n)
	}
	noops := eventPayloads(t, res, verifyFixNoopEvent)
	if len(noops) != 1 || countAdmitted(noops) != 1 {
		t.Errorf("verify_fix_noop = %v, want exactly ONE (admitted) — a lock re-run is not a no-op fix\n%s", noops, log)
	}
	if strings.Contains(log, "verify_flake_rerun_refunded") {
		t.Errorf("no refund may fire:\n%s", log)
	}
	if reruns := eventPayloads(t, res, verifyFlakeRerunEvent); len(reruns) != 1 || reruns[0]["outcome"] != "passed" {
		t.Errorf("verify_flake_rerun = %v, want one outcome=passed (the marker survives the lock re-run)", reruns)
	}
	if detail, _ := noopSummaryOf(t, res)["detail"].(string); !strings.HasPrefix(detail, verifyFlakeRerunLead) {
		t.Errorf("verify_summary detail = %q, want the %s lead", detail, verifyFlakeRerunLead)
	}
}

// A gateTimedOut verify at the admitted iteration breaks BEFORE the flake
// block: the stage ends with the timed-out category C, never the outside-change
// lead, and neither a flake-rerun verdict nor a refund is recorded.
func TestRunVerifyFixLoop_FlakeRerunTimedOutIsTimedOutNotOutsideChange(t *testing.T) {
	f := newNoopLoopFixture(t, 2,
		scopedPass(), fullFail(noopOutsideOut), // iter 0 → fix 1 (no-op)
		noopVerifyStep{scoped: true, out: noopOutsideOut, rc: 1, hang: true}, // iter 1: admitted re-run hangs
	)
	// Every call but the last must COMPLETE inside the deadline (#3587).
	f.cfg.verifyTimeout = fastExitSafeVerifyTimeout()
	inv := cappedInvoker(t, 3, nil)
	res, tree, log := f.run(t, inv)

	if res.OK || tree != "" || res.FailureCategory != "C" || !strings.HasPrefix(res.FailureReason, verifyGateTimedOutLead+": ") {
		t.Fatalf("OK=%t tree=%q category=%q reason=%.160q, want C with the %q lead\n%s", res.OK, tree, res.FailureCategory, res.FailureReason, verifyGateTimedOutLead, log)
	}
	if inv.callIdx != 1 {
		t.Errorf("fix invokes = %d, want 1 (a timed-out verify never reaches the fix agent)", inv.callIdx)
	}
	if noops := eventPayloads(t, res, verifyFixNoopEvent); len(noops) != 1 || countAdmitted(noops) != 1 {
		t.Errorf("verify_fix_noop = %v, want one admitted", noops)
	}
	if n := len(eventPayloads(t, res, verifyFlakeRerunEvent)); n != 0 {
		t.Errorf("verify_flake_rerun events = %d, want 0 (a timeout is no verdict)", n)
	}
	if strings.Contains(log, "verify_flake_rerun_refunded") {
		t.Errorf("no refund may fire on a timeout:\n%s", log)
	}
	if detail, _ := noopSummaryOf(t, res)["detail"].(string); strings.HasPrefix(detail, verifyFailureOutsideChangeLead) || strings.HasPrefix(detail, verifyFlakeRerunLead) {
		t.Errorf("verify_summary detail = %q, want neither flake-rerun lead", detail)
	}
}

// The parse cap must not admit a flake: a multi-module aggregate whose
// in-scope failure follows verifyFailureParseMaxEntries outside packages is
// unknown, so the no-op is NOT admitted and a reproduced failure stays
// category A, never verify_failure_outside_change.
func TestRunVerifyFixLoop_NoopOverflowingFailureListIsNotAdmitted(t *testing.T) {
	f := newNoopLoopFixture(t, 1, scopedPass(), fullFail(noopOverflowOut), scopedPass(), fullFail(noopOverflowOut))
	inv := cappedInvoker(t, 3, nil)
	res, _, log := f.run(t, inv)

	noops := eventPayloads(t, res, verifyFixNoopEvent)
	if len(noops) != 1 || noops[0]["admitted"] != false || noops[0]["relation"] != verifyRelationUnknown {
		t.Fatalf("verify_fix_noop = %v, want one admitted=false relation=unknown\n%s", noops, log)
	}
	if n := len(eventPayloads(t, res, verifyFlakeRerunEvent)); n != 0 {
		t.Errorf("verify_flake_rerun events = %d, want 0", n)
	}
	if res.OK || res.FailureCategory != "A" || strings.HasPrefix(res.FailureReason, verifyFailureOutsideChangeLead) {
		t.Errorf("OK=%t category=%q reason=%.120q, want category A on exhaustion, never outside-change", res.OK, res.FailureCategory, res.FailureReason)
	}
	if inv.callIdx != 1 {
		t.Errorf("fix invokes = %d, want 1", inv.callIdx)
	}
}

// ---------------------------------------------------------------------------
// #4250 — the merge-candidate failure-signal excerpt.
// ---------------------------------------------------------------------------

// TestFailureSignalExcerpt_KeepsSignalsWithContext: every signal line is kept
// in order with its trailing context (the non-verbose `--- FAIL:` assertion
// lines), and an output with no signal line yields "".
func TestFailureSignalExcerpt_KeepsSignalsWithContext(t *testing.T) {
	out := "ok  \tm/a\t0.1s\n" +
		"--- FAIL: TestOne (0.01s)\n" +
		"    one_test.go:10: want 1, got 2\n" +
		"FAIL\n" +
		"FAIL\tm/one\t0.2s\n" +
		strings.Repeat("ok  \tm/filler\t0.1s\n", 20) +
		"panic: boom\n" +
		"goroutine 1 [running]:\n"
	got := failureSignalExcerpt(out, upload.MaxMergeCandidateFailuresBytes)
	order := []string{"--- FAIL: TestOne", "one_test.go:10: want 1, got 2", "FAIL\tm/one\t0.2s", "...\n", "panic: boom", "goroutine 1 [running]:"}
	at := 0
	for _, w := range order {
		i := strings.Index(got[at:], w)
		if i < 0 {
			t.Fatalf("excerpt missing %q after offset %d:\n%s", w, at, got)
		}
		at += i + len(w)
	}
	if strings.Contains(got, "omitted over the") {
		t.Errorf("an excerpt that fits must carry no omitted marker:\n%s", got)
	}
	if got := failureSignalExcerpt(strings.Repeat("ok  \tm/a\t0.1s\n", 50)+"lint: 3 issues\n", 4096); got != "" {
		t.Errorf("no signal line: excerpt = %q, want empty", got)
	}
}

// TestFailureSignalExcerpt_BudgetFillsExactly is approval condition C7: the
// fixture's signal windows are DISJOINT (a signal every 8 lines, windows of 2
// before + 4 after), the 1-byte context lines fill the remainder exactly, and
// the context pass's last line lands as an isolated before-context fragment,
// so EVERY separator retainSignalLines reserved (one per kept signal) is
// rendered; the omitted count has as many digits as the signal total the
// marker allowance was sized for — the result fills the budget EXACTLY.
// Without the marker allowance the result overruns it.
func TestFailureSignalExcerpt_BudgetFillsExactly(t *testing.T) {
	const budget, signals = 2048, 200
	var b strings.Builder
	b.WriteString("\n\n")
	for i := 0; i < signals; i++ {
		fmt.Fprintf(&b, "--- FAIL: Test%04d (0.00s)\n", i) // 27 bytes rendered
		b.WriteString("\n\n\n\n\n\n\n")                    // 7 one-byte context lines
	}
	got := failureSignalExcerpt(b.String(), budget)
	if len(got) > budget {
		t.Fatalf("excerpt = %d bytes, over the %d-byte budget", len(got), budget)
	}
	if len(got) != budget {
		t.Errorf("excerpt = %d bytes, want exactly %d (disjoint windows, every reserved separator rendered)", len(got), budget)
	}
	kept := strings.Count(got, "--- FAIL: ")
	want := failureSignalExcerptMarker(signals-kept, budget)
	if !strings.HasSuffix(got, want) {
		t.Errorf("excerpt must end with %q; tail %q", want, got[len(got)-90:])
	}
	if seps := strings.Count(got, verifyFixSignalSeparator); seps != kept {
		t.Errorf("rendered separators = %d, want %d (every reserved separator rendered)", seps, kept)
	}
}

// TestFailureSignalExcerpt_TinyBudgets: a budget too small for the marker
// allowance yields ""; one with room for the marker but not for any signal
// line yields the marker alone.
func TestFailureSignalExcerpt_TinyBudgets(t *testing.T) {
	out := "--- FAIL: " + strings.Repeat("T", 500) + "\n"
	if got := failureSignalExcerpt(out, 10); got != "" {
		t.Errorf("budget under the marker allowance: excerpt = %q, want empty", got)
	}
	budget := len(failureSignalExcerptMarker(1, 200)) + 50
	got := failureSignalExcerpt(out, budget)
	if got != failureSignalExcerptMarker(1, budget) {
		t.Errorf("no signal fits: excerpt = %q, want the marker alone", got)
	}
}

// TestFailureSignalExcerpt_CompileErrorIsASignal is approval condition C1 at
// the helper: a column-0 compiler diagnostic far above its package's
// `[build failed]` line is retained by the excerpt — while the #4036
// verify-fix selection (retainFailureSignalLines) is unchanged and does NOT
// treat it as a signal.
func TestFailureSignalExcerpt_CompileErrorIsASignal(t *testing.T) {
	compileErr := "internal/early/early.go:12:2: undefined: frobnicate"
	region := "# m/early\n" + compileErr + "\n" +
		strings.Repeat("ok  \tm/filler\t0.1s\n", 30) +
		"FAIL\tm/early [build failed]\n"
	if got := failureSignalExcerpt(region, 4096); !strings.Contains(got, compileErr) || !strings.Contains(got, "# m/early") {
		t.Errorf("excerpt dropped the compiler diagnostic (or its header):\n%s", got)
	}
	if block, _, _, _ := retainFailureSignalLines(region, 4096); strings.Contains(block, compileErr) {
		t.Errorf("retainFailureSignalLines (#4036) now keeps a compiler line — the verify-fix selection changed:\n%s", block)
	}
	if isMergeCandidateSignalLine("    early_test.go:42: want 1, got 2") {
		t.Error("an indented t.Log assertion line must stay context, not a signal")
	}
}

// TestIsMergeCandidateSignalLine_HarnessFailRow (#5529): a shell / Python test
// harness's column-0 `FAIL: <case>` row is a merge-candidate signal. An
// indented assertion message, `FAILED:` and the harness's PASS / Results rows
// are not.
func TestIsMergeCandidateSignalLine_HarnessFailRow(t *testing.T) {
	cases := []struct {
		line string
		want bool
	}{
		{"FAIL: case alpha should hold", true},
		{"FAIL: case alpha should hold\r", true},
		{"FAIL: ", true},
		{"    FAIL: case alpha (indented assertion message)", false},
		{"FAILED: case alpha", false},
		{"FAIL:no-space", false},
		{"PASS: case alpha", false},
		{"Results: 3 passed, 1 failed", false},
	}
	for _, tc := range cases {
		if got := isMergeCandidateSignalLine(tc.line); got != tc.want {
			t.Errorf("isMergeCandidateSignalLine(%q) = %v, want %v", tc.line, got, tc.want)
		}
	}
}

// TestIsFailureSignalLine_HarnessFailRowNotInVerifyFixSet pins the #4036
// verify-fix prompt's selection byte-identical (#5529): the harness row widens
// ONLY the merge-candidate set, so isFailureSignalLine and the verify-fix
// retention stay as they were.
func TestIsFailureSignalLine_HarnessFailRowNotInVerifyFixSet(t *testing.T) {
	if isFailureSignalLine("FAIL: case x") {
		t.Error("isFailureSignalLine now treats a harness `FAIL: ` row as a signal — the #4036 verify-fix selection changed")
	}
	region := "FAIL: case x\nPASS: case y\n"
	if block, _, kept, omitted := retainFailureSignalLines(region, 4096); block != "" || kept != 0 || omitted != 0 {
		t.Errorf("retainFailureSignalLines kept a harness row: block=%q kept=%d omitted=%d", block, kept, omitted)
	}
	if isHarnessFailRow("--- FAIL: TestX (0.00s)") || isHarnessFailRow("FAIL\tm/x\t0.1s") {
		t.Error("isHarnessFailRow claimed a go-test signal line")
	}
}

// TestFailureSignalExcerpt_HarnessRowsDoNotCrowdOutGoTestSignals is approval
// condition K3 (#5529): 200 early column-0 harness `FAIL: ` rows, each long
// enough that they cannot all fit, followed by one `--- FAIL: TestReal`. The
// go-test signal class and its context are reserved FIRST, so the `--- FAIL:`
// row and the assertion line after it survive under BOTH the 8 KiB
// merge-candidate budget and the 4 KiB gate-evidence budget; the harness rows
// fill the remainder, stay in source order before it, and the rows that did
// not fit are counted in the omitted marker.
func TestFailureSignalExcerpt_HarnessRowsDoNotCrowdOutGoTestSignals(t *testing.T) {
	var b strings.Builder
	for i := 0; i < 200; i++ {
		fmt.Fprintf(&b, "FAIL: x%03d %s\n", i, strings.Repeat("p", 90))
	}
	b.WriteString("--- FAIL: TestReal (0.00s)\n")
	b.WriteString("    real_test.go:42: got 1, want 2\n")
	out := b.String()

	for _, budget := range []int{upload.MaxMergeCandidateFailuresBytes, gateEvidenceFailuresBytes} {
		t.Run(fmt.Sprintf("budget_%d", budget), func(t *testing.T) {
			got := failureSignalExcerpt(out, budget)
			if len(got) > budget {
				t.Errorf("excerpt = %d bytes, over the %d budget", len(got), budget)
			}
			if !strings.Contains(got, "--- FAIL: TestReal (0.00s)\n") {
				t.Fatalf("the go-test signal was evicted by harness rows:\n%s", got)
			}
			if !strings.Contains(got, "    real_test.go:42: got 1, want 2\n") {
				t.Errorf("the go-test context was evicted by harness rows:\n%s", got)
			}
			if !strings.Contains(got, "FAIL: x000 ") {
				t.Errorf("the earliest harness row was not retained in the remainder:\n%s", got)
			}
			if strings.Index(got, "FAIL: x000 ") > strings.Index(got, "--- FAIL: TestReal") {
				t.Errorf("source order lost: the harness rows must precede the go-test line:\n%s", got)
			}
			if !strings.Contains(got, "more failure-signal line(s) omitted over the") {
				t.Errorf("the omitted harness rows were not counted:\n%s", got)
			}
		})
	}

	// The deferred class is the ONLY thing separating the two orders: with it
	// cleared, retainSignalLines is pure appearance order and the go-test line
	// is evicted (the counterfactual the K3 condition names).
	block, _, _, omitted := retainSignalLines(out, gateEvidenceFailuresBytes, isMergeCandidateSignalLine, nil)
	if strings.Contains(block, "--- FAIL: TestReal") || omitted == 0 {
		t.Errorf("control: appearance order should evict the go-test line (omitted=%d)", omitted)
	}
}

// TestRetainSignalLines_DeferredClassAfterContext pins the two edges of
// spending go-test context before harness rows (#5529).
func TestRetainSignalLines_DeferredClassAfterContext(t *testing.T) {
	retain := func(region string, budget int) (string, int, int) {
		block, _, kept, omitted := retainSignalLines(region, budget, isMergeCandidateSignalLine, isHarnessFailRow)
		return block, kept, omitted
	}
	// A harness row already shown as go-test context is kept, not omitted: 24
	// bytes is exactly the go-test line, its separator and that one row.
	region := "FAIL: a\n--- FAIL: T\n"
	if block, kept, omitted := retain(region, 24); block != region || kept != 2 || omitted != 0 {
		t.Errorf("shown row: block=%q kept=%d omitted=%d, want the region, 2, 0", block, kept, omitted)
	}
	// Once go-test context is over budget, no later context is spent.
	region = "hb\nFAIL: h\n" + strings.Repeat("x\n", 7) + "--- FAIL: T\n" + strings.Repeat("a", 200) + "\n"
	want := "FAIL: h\n" + verifyFixSignalSeparator + "x\nx\n--- FAIL: T\n"
	if block, _, _ := retain(region, 100); block != want {
		t.Errorf("trimmed context: block=%q, want %q", block, want)
	}
}

// TestParseVerifyFailures_LossyCoversEveryList: lossy is set when ANY list
// overflows (the merge-candidate summary reads it), while pkgsLossy — what
// verifyFailureScopeRelation reads — still tracks packages alone.
func TestParseVerifyFailures_LossyCoversEveryList(t *testing.T) {
	var b strings.Builder
	for i := 0; i <= verifyFailureParseMaxEntries; i++ {
		fmt.Fprintf(&b, "--- FAIL: TestN%d (0.00s)\n", i)
	}
	b.WriteString("FAIL\tm/a\t0.1s\n")
	f := parseVerifyFailures(b.String())
	if !f.lossy || f.pkgsLossy {
		t.Errorf("tests overflow: lossy=%v pkgsLossy=%v, want true/false", f.lossy, f.pkgsLossy)
	}
	if f := parseVerifyFailures("--- FAIL: TestA (0.00s)\nFAIL\tm/a\t0.1s\n"); f.lossy {
		t.Error("a complete parse must not be lossy")
	}
	var bb strings.Builder
	for i := 0; i <= verifyFailureParseMaxEntries; i++ {
		fmt.Fprintf(&bb, "FAIL\tm/p%d [build failed]\n", i)
	}
	if f := parseVerifyFailures(bb.String()); !f.lossy || !f.pkgsLossy {
		t.Errorf("packages overflow: lossy=%v pkgsLossy=%v, want true/true", f.lossy, f.pkgsLossy)
	}
}

// noisyBlocks leaves exactly five message slots, or three per block in d.
// Each message costs 320 bytes including LF regardless of its site.
func noisyBlocks(budget int, variant string) (input, want string) {
	var raw, selected strings.Builder
	blocks, slots := variant, 5
	if variant == "d" {
		blocks, slots = "abc", 3
	}
	for _, id := range blocks {
		header := "--- FAIL: TestCutoverInstall\n"
		switch id {
		case 'b':
			header = "--- FAIL: TestReceiptCutoverLocks\n    --- FAIL: TestReceiptCutoverLocks/down-tight\n"
		case 'c':
			header = "--- FAIL: TestUniqueSites\n"
		}
		raw.WriteString(header)
		selected.WriteString(header)
		var msgs []string
		add := func(label string, site int) {
			if id == 'c' {
				site = 100 + len(msgs)
			}
			msg := fmt.Sprintf("        helper.go:%d: %c-%s ", site, id, label)
			msgs = append(msgs, msg+strings.Repeat(".", 319-len(msg))+"\n")
		}
		for i := 1; i <= 10; i++ {
			site := 50
			if id == 'b' && i == 9 {
				site = 60
			}
			if i == 10 {
				site = 70
			}
			add(fmt.Sprintf("L%02d", i), site)
		}
		check := 80
		if id == 'b' {
			check = 70
		}
		add("E assertion", check)
		if id == 'e' {
			for i := 1; i <= 7; i++ {
				add(fmt.Sprintf("P%d", i), 90)
			}
		} else {
			add("A", 50)
			add("C", 99)
		}
		raw.WriteString(strings.Join(msgs, ""))
		fmt.Fprintf(&selected, "... [%d lines omitted] ...\n", len(msgs)-slots)
		selected.WriteString(strings.Join(msgs[len(msgs)-slots:], ""))
	}
	const end = "FAIL\tcutover\n"
	raw.WriteString(end)
	selected.WriteString(end)
	n := budget - selected.Len() - len(failureSignalExcerptMarker(10, budget))
	var prefix strings.Builder
	for i := 0; n > 0; i++ {
		line := fmt.Sprintf("p.go:%d:1: ", i+1)
		size := min(960, n)
		if n-size < 32 && size < n {
			size -= 32
		}
		prefix.WriteString(line + strings.Repeat("x", size-len(line)-1) + "\n")
		n -= size
	}
	return prefix.String() + raw.String(), prefix.String() + selected.String()
}

func TestFailureSignalExcerpt_BlockMessages(t *testing.T) {
	for _, budget := range []int{8192, 4096} {
		for _, variant := range []string{"a", "b", "c", "d", "e"} {
			t.Run(fmt.Sprintf("%s/%d", variant, budget), func(t *testing.T) {
				raw, want := noisyBlocks(budget, variant)
				got := failureSignalExcerpt(raw, budget)
				if got != want || len(got) > budget || len(raw) <= budget {
					t.Fatalf("wrong message selection (update runner README, docs/api/v0.md and v0.openapi.yaml if changing priority): checks=%d want %d, first body %.90q", strings.Count(got, "-E assertion"), strings.Count(want, "-E assertion"), got[max(0, strings.Index(got, "--- FAIL:")):])
				}
			})
		}
	}
}

func TestFailureSignalExcerpt_BlockBudget(t *testing.T) {
	const header = "--- FAIL: TestA\n"
	const check = "    f.go:9: assertion\n"
	for _, budget := range []int{8192, 4096} {
		t.Run(fmt.Sprint(budget), func(t *testing.T) {
			for _, report := range []string{"stderr", "panic: boom", "WARNING: DATA RACE"} {
				context := report + "\nstack one\nstack two\nstack three\nstack four\n"
				input := header + check + context + strings.Repeat("other worker\n", 900)
				want := header + check
				if report != "stderr" {
					want += context
				}
				if got := failureSignalExcerpt(input, budget); got != want {
					t.Errorf("%s boundary: %.200q", report, got)
				}
			}
			const continuation = "        detail\n"
			raw := header + check + strings.Repeat(continuation, 1000)
			got := failureSignalExcerpt(raw, budget)
			n := strings.Count(got, continuation)
			want := header + check + strings.Repeat(continuation, n) + fmt.Sprintf("... [%d lines omitted] ...\n", 1000-n)
			free := budget - len(got) - len(failureSignalExcerptMarker(1, budget))
			if n == 0 || n >= 1000 || got != want || free < 0 || free >= len(continuation) {
				t.Errorf("oversized message: %d lines, %d free, %.100q", n, free, got)
			}
			long := header + "    f.go:1: " + strings.Repeat("z", 1600) + "\n"
			if got := failureSignalExcerpt(long, budget); got != header+long[len(header):len(header)+1024]+" [... line truncated, 588 more bytes]\n" {
				t.Errorf("long line suffix: %q", got)
			}
			flood := raw + strings.Repeat("FAIL\n", 3000)
			if got := failureSignalExcerpt(flood, budget); len(got) > budget || !strings.Contains(got, "... [1001 lines omitted] ...") || !strings.HasSuffix(got, failureSignalExcerptMarker(3000-strings.Count(got, "FAIL\n"), budget)) {
				t.Errorf("physical and signal counts: %q", got)
			}
		})
	}
	short := header + "    unlocated\r\n    another\r\n" + check + "\n        detail\r\n    g.go:2: cleanup"
	if got := failureSignalExcerpt(short, 4096); got != short+"\n" {
		t.Errorf("short body: %q", got)
	}
	for _, boundary := range []string{"    --- PASS: TestOther", "    --- SKIP: TestOther", "    === RUN   TestOther", "=== CONT  TestOther", "# build", "ok  m/x", "?   m/x", "FAIL", "FAIL\tm/x", "    --- FAIL: TestOther"} {
		raw := header + check + boundary + "\n" + strings.Repeat("    unrelated\n", 6) + "    alien.go:1: distinct\n"
		got := failureSignalExcerpt(raw, 4096)
		if !strings.Contains(got, check) || strings.Contains(got, "distinct") != strings.Contains(boundary, "--- FAIL:") {
			t.Errorf("boundary %q: %q", boundary, got)
		}
	}

	// A skipped prefix, a middle gap and a skipped suffix. The omitted
	// messages each contain two physical lines. A package window must not
	// sneak the end of the last one back in.
	huge := "    f.go:1: " + strings.Repeat("l", 500) + "\n        more\n"
	raw := header + huge + check + huge + "    h.go:2: second\n" + huge + "FAIL\n"
	const gap = "... [2 lines omitted] ...\n"
	if got := failureSignalExcerpt(raw, 220); got != header+gap+check+gap+"    h.go:2: second\n"+gap+"FAIL\n" {
		t.Errorf("disjoint omissions: %q", got)
	}
	// With no locations, indentation alone does not join adjacent messages.
	unlocated := header + strings.Repeat("    old unlocated output\n", 20) + "    newest unlocated output\n"
	wantUnlocated := header + "... [20 lines omitted] ...\n    newest unlocated output\n"
	if got := failureSignalExcerpt(unlocated, len(wantUnlocated)+len(failureSignalExcerptMarker(1, 150))); got != wantUnlocated {
		t.Errorf("unlocated message: %q", got)
	}
	// The sixth message may be skipped if it cannot fit intact. Continue
	// offering older messages, and recover the entire body given room.
	older := header + check + huge + strings.Repeat(check, 5)
	partial := header + check + gap + strings.Repeat(check, 5)
	if got := failureSignalExcerpt(older, len(partial)+len(failureSignalExcerptMarker(1, 250))); got != partial {
		t.Errorf("older rounds: %q", got)
	}
	if got := failureSignalExcerpt(older, 4096); got != older {
		t.Errorf("lost complete body: %q", got)
	}
	// Paying for a marker instead of a tiny complete body would evict FAIL.
	tiny := header + "  x\nFAIL\n"
	if got := failureSignalExcerpt(tiny, len(tiny)+len(failureSignalExcerptMarker(2, 100))); got != tiny {
		t.Errorf("tiny gap: %q", got)
	}

	const old = "    earlier message that should yield to context and harness rows\n"
	body := header + old + strings.Repeat(check, 5)
	other := "panic: p\n" + strings.Repeat("context line\n", 4)
	harness := "FAIL: case\n" + strings.Repeat("harness line\n", 4)
	for _, withRow := range []bool{false, true} {
		want := header + "... [1 lines omitted] ...\n" + strings.Repeat(check, 5) + other
		if withRow {
			want += harness
		}
		budget := len(want) + len(failureSignalExcerptMarker(3, 300))
		if !withRow {
			want += failureSignalExcerptMarker(1, budget)
		}
		if got := failureSignalExcerpt(body+other+harness, budget); got != want {
			t.Errorf("priority: %q want %q", got, want)
		}
	}
}

const noisySentinel = "only-in-the-middle-of-verify"
const noisyToken = "ghp_0123456789abcdef0123456789abcdef0123"

func noisyVerifyOutput(budget int) string {
	out, _ := noisyBlocks(budget, "d")
	out = strings.Replace(out, "a-E assertion "+strings.Repeat(".", 40), "a-E assertion "+noisyToken, 1)
	return out + strings.Repeat("ok  filler\n", 6) + noisySentinel + "\n" + strings.Repeat("ok  late/module\n", 400)
}
