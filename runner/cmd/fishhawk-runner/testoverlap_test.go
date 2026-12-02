package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestTestOverlap_OperatorEnvReachesScriptsTest is the cross-boundary test for
// the module-lane switch (#5819): the operator's FISHHAWK_TEST_OVERLAP, read
// through configureGateIsolation's INJECTED getenv, crosses the REAL gate seam
// and decides what the REAL scripts/test does. The fixture is a two-module
// go.work (./backend, ./cli), a copy of this workspace's scripts/test, a stub
// go that logs its argv and runs a bounded rendezvous (backend waits up to 3 s
// for a marker cli writes on entry, so the marker appears only when the two
// modules run concurrently), and a no-op docker. In EVERY arm the ambient
// FISHHAWK_TEST_OVERLAP is the OPPOSITE of the injected value, so only the
// runner's pin can produce the observed behaviour. The unset arm pins the
// RUNNER's default, 0 (the sequential loop): standalone scripts/test would
// run the lanes for an unset value, so only the runner's pin turns them off.
//
// The clone arms run the script through runBoundedGateArgvDisposed itself.
// The container arm drives the scripted runtime, takes FISHHAWK_TEST_OVERLAP
// from the recorded gate_run argv, and runs the same real script with only
// that value (the TestMergeCandidateVerify_StaleGateImageRealScript pattern).
// FISHHAWK_TEST_LANE_TIME=off reaches the script as a CALLER EXTRA: sanitizeEnv
// drops an ambient FISHHAWK_TEST_* key.
func TestTestOverlap_OperatorEnvReachesScriptsTest(t *testing.T) {
	root := requireBashForLintHost(t)
	zero, one := "0", "1"
	type arm struct {
		name     string
		operator *string
		ambient  string
		lanes    bool
	}
	arms := []arm{
		{"injected 0 with ambient 1", &zero, "1", false},
		{"injected 1 with ambient 0", &one, "0", true},
		{"injected unset with ambient 1", nil, "1", false},
	}
	for _, a := range arms {
		t.Run("clone/"+a.name, func(t *testing.T) {
			fx := overlapFixture(t, root)
			t.Setenv("PATH", filepath.Join(fx, "bin")+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("TMPDIR", t.TempDir())
			t.Setenv(gateTestOverlapEnvVar, a.ambient)
			cloneOverlapState(t, a.operator)
			out, code, disp := runBoundedGateArgvDisposed(context.Background(), []string{"bash", "scripts/test", "test"}, fx,
				filepath.Join(t.TempDir(), "lc"), 2*time.Minute, "FISHHAWK_TEST_LANE_TIME=off")
			if code != 0 || disp != gateExecuted {
				t.Fatalf("scripts/test test = (%d, %s), want a green loop:\n%s", code, disp, out)
			}
			assertOverlapOutcome(t, fx, out, a.lanes)
		})
	}
	for _, a := range arms {
		t.Run("container/"+a.name, func(t *testing.T) {
			pinGateHostCPUs(t, 8)
			t.Setenv(gateTestOverlapEnvVar, a.ambient)
			operator := map[string]string{}
			if a.operator != nil {
				operator[gateTestOverlapEnvVar] = *a.operator
			}
			serviceContainerState(t, "/nonexistent/daemon.sock", io.Discard, operator)
			g := scriptGateExec(t, nil)
			if _, code, disp := runBoundedGateArgvDisposed(context.Background(), []string{"bash", "scripts/test", "test"}, t.TempDir(),
				filepath.Join(t.TempDir(), "lc"), time.Minute, "FISHHAWK_TEST_LANE_TIME=off"); code != 0 || disp != gateExecuted {
				t.Fatalf("scripted container gate = (%d, %s), want executed", code, disp)
			}
			v, ok := lastEnvValue(g.argv["gate_run"], gateTestOverlapEnvVar)
			if !ok {
				t.Fatalf("gate_run argv carries no %s: %q", gateTestOverlapEnvVar, g.argv["gate_run"])
			}
			fx := overlapFixture(t, root)
			cmd := exec.Command("bash", "scripts/test", "test")
			cmd.Dir = fx
			cmd.Env = []string{
				"PATH=" + filepath.Join(fx, "bin") + string(os.PathListSeparator) + os.Getenv("PATH"),
				"HOME=" + t.TempDir(),
				"TMPDIR=" + t.TempDir(),
				"FISHHAWK_TEST_LANE_TIME=off",
				gateTestOverlapEnvVar + "=" + v,
			}
			outb, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("scripts/test test with %s=%s: %v\n%s", gateTestOverlapEnvVar, v, err, outb)
			}
			assertOverlapOutcome(t, fx, string(outb), a.lanes)
		})
	}
}

// overlapFixture builds the two-module fixture and returns its directory.
func overlapFixture(t *testing.T, root string) string {
	t.Helper()
	fx := t.TempDir()
	realSleep, err := exec.LookPath("sleep")
	if err != nil {
		t.Skipf("sleep not on PATH: %v", err)
	}
	for _, d := range []string{"scripts", "bin", "logs", "backend", "cli"} {
		if err := os.MkdirAll(filepath.Join(fx, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	script, err := os.ReadFile(filepath.Join(root, "scripts", "test"))
	if err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(fx, "scripts", "test"), string(script))
	mustWrite(t, filepath.Join(fx, "go.work"), "go 1.25\n\nuse ./backend\nuse ./cli\n")
	mustWrite(t, filepath.Join(fx, "backend", "go.mod"), "module example.com/backend\n\ngo 1.25\n")
	mustWrite(t, filepath.Join(fx, "cli", "go.mod"), "module example.com/cli\n\ngo 1.25\n")
	stub := fmt.Sprintf(`#!/usr/bin/env bash
FX=%q
SLEEP=%q
if [ "$1" = "work" ]; then
  printf '%%s\n' '{"Use":[{"DiskPath":"./backend"},{"DiskPath":"./cli"}]}'
  exit 0
fi
if [ "$1" = "test" ]; then
  mod="$(basename "$PWD")"
  printf '%%s\t%%s\n' "$mod" "$*" >> "$FX/logs/go.log"
  if [ "$mod" = backend ]; then
    i=0; res=no
    while [ "$i" -lt 60 ]; do
      if [ -e "$FX/logs/started.cli" ]; then res=yes; break; fi
      "$SLEEP" 0.05; i=$((i + 1))
    done
    printf '%%s\n' "$res" > "$FX/logs/overlap"
  else
    : > "$FX/logs/started.$mod"
  fi
  exit 0
fi
exit 0
`, fx, realSleep)
	mustWrite(t, filepath.Join(fx, "bin", "go"), stub)
	mustWrite(t, filepath.Join(fx, "bin", "docker"), "#!/usr/bin/env bash\nexit 0\n")
	for _, p := range []string{"scripts/test", "bin/go", "bin/docker"} {
		if err := os.Chmod(filepath.Join(fx, p), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return fx
}

// assertOverlapOutcome checks the real script's observable behaviour: the
// lane note or the FISHHAWK_TEST_OVERLAP=0 reason line, the rendezvous result,
// and cli's -p (1 in the narrow lane, scripts/test's default 4 sequentially).
func assertOverlapOutcome(t *testing.T, fx, out string, lanes bool) {
	t.Helper()
	overlap, _ := os.ReadFile(filepath.Join(fx, "logs", "overlap"))
	goLog, _ := os.ReadFile(filepath.Join(fx, "logs", "go.log"))
	var cliLine string
	for _, l := range strings.Split(string(goLog), "\n") {
		if strings.HasPrefix(l, "cli\t") {
			cliLine = l
		}
	}
	wantOverlap, wantP, wantNote := "no", " -p 4 ", "scripts/test: module lanes off (FISHHAWK_TEST_OVERLAP=0): sequential loop"
	if lanes {
		wantOverlap, wantP, wantNote = "yes", " -p 1 ", "scripts/test: module lanes: ./backend at -p 4; concurrently at -p 1:"
	}
	if got := strings.TrimSpace(string(overlap)); got != wantOverlap {
		t.Errorf("rendezvous overlap = %q, want %q", got, wantOverlap)
	}
	if !strings.Contains(cliLine+" ", wantP) {
		t.Errorf("cli go test line = %q, want %q", cliLine, strings.TrimSpace(wantP))
	}
	if !strings.Contains(out, wantNote) {
		t.Errorf("scripts/test output lacks %q:\n%s", wantNote, out)
	}
}
