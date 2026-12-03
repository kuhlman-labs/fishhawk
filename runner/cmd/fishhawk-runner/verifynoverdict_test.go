package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/kuhlman-labs/fishhawk/runner/internal/agent"
)

// --- #5812: the committed-tree verify no-verdict declaration ---------------

// noVerdictOf decodes a verify_run payload's no_verdict key and whether it is
// PRESENT. Presence matters: an executed run must carry no key at all, not an
// empty one.
func noVerdictOf(t *testing.T, ev agent.Event) (string, bool) {
	t.Helper()
	var fields map[string]any
	if err := json.Unmarshal(ev.Payload, &fields); err != nil {
		t.Fatalf("decode verify_run payload: %v\n%s", err, ev.Payload)
	}
	v, ok := fields["no_verdict"]
	if !ok {
		return "", false
	}
	s, isString := v.(string)
	if !isString {
		t.Fatalf("no_verdict = %#v, want a string", v)
	}
	return s, true
}

// TestNoVerdictWire_EveryDisposition pins the mapping for EVERY gate
// disposition: the six no-verdict dispositions (oom_killed since #5807)
// declare their wire value, and the three that carry (or route) a verdict
// declare nothing.
func TestNoVerdictWire_EveryDisposition(t *testing.T) {
	want := map[gateDisposition]string{
		gateExecuted:        "",
		gateCheckoutRefused: "",
		gateRefused:         noVerdictRefused,
		gateUnavailable:     noVerdictUnavailable,
		gateTimedOut:        noVerdictTimedOut,
		gateTempFail:        "",
		gateLockRefused:     noVerdictLockContended,
		gateLaunchFailed:    noVerdictLaunchFailed,
		gateOOMKilled:       noVerdictOOMKilled,
	}
	for d := gateExecuted; d <= gateOOMKilled; d++ {
		w, ok := want[d]
		if !ok {
			t.Fatalf("disposition %s has no expected mapping: a new gateDisposition must be classified here and in noVerdictWire (#5812)", d)
		}
		if got := noVerdictWire(d); got != w {
			t.Errorf("noVerdictWire(%s) = %q, want %q", d, got, w)
		}
	}
	if got := noVerdictWire(gateOOMKilled + 1); got != "" {
		t.Errorf("noVerdictWire(out of range) = %q, want \"\"", got)
	}
}

// TestStampVerifyRunNoVerdict pins the stamper's own guards on direct inputs,
// including the outcome=="failed" guard production masks (no executed
// disposition maps to a value and every no-verdict disposition is "failed").
func TestStampVerifyRunNoVerdict(t *testing.T) {
	const head = "0123456789abcdef0123456789abcdef01234567"
	failed := verifyRunEvent("scripts/verify-change", head, "t", -1, "gate isolation refused: x", "failed")

	t.Run("failed_refused_declares", func(t *testing.T) {
		got := stampVerifyRunNoVerdict(failed, gateRefused)
		if v, ok := noVerdictOf(t, got); !ok || v != noVerdictRefused {
			t.Fatalf("no_verdict = %q (present %v), want %q", v, ok, noVerdictRefused)
		}
		var p struct {
			HeadSHA  string `json:"head_sha"`
			ExitCode int    `json:"exit_code"`
			Outcome  string `json:"outcome"`
		}
		if err := json.Unmarshal(got.Payload, &p); err != nil {
			t.Fatal(err)
		}
		if p.HeadSHA != head || p.ExitCode != -1 || p.Outcome != "failed" {
			t.Errorf("stamping lost a field: %+v", p)
		}
	})
	t.Run("passed_payload_never_declares", func(t *testing.T) {
		passed := verifyRunEvent("scripts/verify-change", head, "t", 0, "ok", "passed")
		got := stampVerifyRunNoVerdict(passed, gateRefused)
		if _, ok := noVerdictOf(t, got); ok {
			t.Fatalf("a passed verify_run was declared no-verdict: %s", got.Payload)
		}
		if !bytes.Equal(got.Payload, passed.Payload) {
			t.Errorf("payload changed:\n got %s\nwant %s", got.Payload, passed.Payload)
		}
	})
	t.Run("non_verify_run_untouched", func(t *testing.T) {
		other := agent.Event{Kind: "verify_summary", Payload: agent.MakePayload(map[string]any{"outcome": "failed"})}
		got := stampVerifyRunNoVerdict(other, gateRefused)
		if !bytes.Equal(got.Payload, other.Payload) || got.Kind != other.Kind {
			t.Errorf("a non-verify_run event was stamped: %s", got.Payload)
		}
	})
	t.Run("executed_byte_identical", func(t *testing.T) {
		for _, d := range []gateDisposition{gateExecuted, gateCheckoutRefused, gateTempFail} {
			got := stampVerifyRunNoVerdict(failed, d)
			if !bytes.Equal(got.Payload, failed.Payload) {
				t.Errorf("%s: payload changed:\n got %s\nwant %s", d, got.Payload, failed.Payload)
			}
		}
	})
	t.Run("undecodable_payload_untouched", func(t *testing.T) {
		bad := agent.Event{Kind: "verify_run", Payload: json.RawMessage(`not json`)}
		if got := stampVerifyRunNoVerdict(bad, gateRefused); string(got.Payload) != "not json" {
			t.Errorf("an undecodable payload was rewritten: %s", got.Payload)
		}
	})
}

// TestRunVerifyCommittedTree_NoVerdictDeclared drives the REAL
// runVerifyCommittedTree to its final return for the two no-verdict
// dispositions a host test can reach: a refused isolation selection
// (gateRefused) and a verify that exits 73 (gateLockRefused). unavailable and
// launch_failed need the container path; they share this return and are
// pinned through TestNoVerdictWire_EveryDisposition. The three timed-out
// returns each have their own test below (approval condition C2).
func TestRunVerifyCommittedTree_NoVerdictDeclared(t *testing.T) {
	t.Run("refused", func(t *testing.T) {
		installGateState(t, refusedState(io.Discard))
		repo, head := gateRepoWithCommit(t)
		ev, _, outcome, disp := runVerifyCommittedTree(context.Background(), "true", repo, head, time.Minute, nil)
		if outcome != "failed" || disp != gateRefused {
			t.Fatalf("outcome/disp = %q/%s, want failed/refused", outcome, disp)
		}
		if v, ok := noVerdictOf(t, ev); !ok || v != noVerdictRefused {
			t.Errorf("no_verdict = %q (present %v), want %q:\n%s", v, ok, noVerdictRefused, ev.Payload)
		}
	})
	t.Run("lock_contended", func(t *testing.T) {
		installGateState(t, nil)
		repo, head := gateRepoWithCommit(t)
		ev, _, outcome, disp := runVerifyCommittedTree(context.Background(), "exit 73", repo, head, time.Minute, nil)
		if outcome != "failed" || disp != gateLockRefused {
			t.Fatalf("outcome/disp = %q/%s, want failed/lock_refused", outcome, disp)
		}
		if v, ok := noVerdictOf(t, ev); !ok || v != noVerdictLockContended {
			t.Errorf("no_verdict = %q (present %v), want %q:\n%s", v, ok, noVerdictLockContended, ev.Payload)
		}
	})
}

// timedOutRunPayload decodes the keys that tell the three timed-out returns
// of runVerifyCommittedTreeEnv apart.
type timedOutRunPayload struct {
	Outcome             string `json:"outcome"`
	TimedOut            bool   `json:"timed_out"`
	Output              string `json:"output"`
	GateBudgetExhausted bool   `json:"gate_budget_exhausted"`
}

func decodeTimedOutRun(t *testing.T, ev agent.Event) timedOutRunPayload {
	t.Helper()
	var p timedOutRunPayload
	if err := json.Unmarshal(ev.Payload, &p); err != nil {
		t.Fatalf("decode verify_run: %v\n%s", err, ev.Payload)
	}
	return p
}

// noVerdictSentinelCmd is a hanging verify that FIRST creates a sentinel file
// outside the clone, so a test can prove whether the command was spawned.
func noVerdictSentinelCmd(t *testing.T) (cmd, sentinel string) {
	t.Helper()
	dir := t.TempDir()
	sentinel = filepath.Join(dir, "spawned")
	script := filepath.Join(dir, "hang.sh")
	mustWrite(t, script, "#!/bin/sh\n: > "+sentinel+"\necho '>> > ./runner'\nsleep 300\n")
	return "sh " + script, sentinel
}

// C2 (a): the PRE-SPAWN gate-budget-exhausted return. The stage clock's gate
// budget is already spent, so gateVerifyTimeout clips the timeout to 0 and the
// verify is never spawned; the event must still declare timed_out.
func TestRunVerifyCommittedTree_NoVerdict_PreSpawnBudgetExhausted(t *testing.T) {
	installGateState(t, nil)
	ctx, clock, _ := gateBudgetClockCtx(time.Hour, gateBudgetSafeVerifyTimeout())
	clock.beginGate()
	clock.gateBudget = 0
	repo, head := gateRepoWithCommit(t)
	cmd, sentinel := noVerdictSentinelCmd(t)
	ev, _, outcome, disp := runVerifyCommittedTree(ctx, cmd, repo, head, gateBudgetSafeVerifyTimeout(), nil)
	if outcome != "failed" || disp != gateTimedOut {
		t.Fatalf("outcome/disp = %q/%s, want failed/timed_out", outcome, disp)
	}
	if _, err := os.Stat(sentinel); err == nil {
		t.Fatal("the verify was spawned: this must be the PRE-SPAWN budget-exhausted return")
	}
	if p := decodeTimedOutRun(t, ev); !p.TimedOut || !p.GateBudgetExhausted {
		t.Fatalf("verify_run = %+v, want the gate-budget-exhausted shape", p)
	}
	if v, ok := noVerdictOf(t, ev); !ok || v != noVerdictTimedOut {
		t.Errorf("no_verdict = %q (present %v), want %q:\n%s", v, ok, noVerdictTimedOut, ev.Payload)
	}
}

// C2 (b): the CLIPPED timeout return. The stage clock leaves a gate budget
// far under the verify's own timeout, so gateVerifyTimeout clips it; the
// hanging verify IS spawned (the budget leaves room for the sentinel write)
// and the budget kills it.
func TestRunVerifyCommittedTree_NoVerdict_ClippedBudgetTimeout(t *testing.T) {
	installGateState(t, nil)
	ctx, clock, _ := gateBudgetClockCtx(time.Hour, gateBudgetSafeVerifyTimeout())
	clock.gateBudget = scaledD(time.Second)
	clock.beginGate()
	repo, head := gateRepoWithCommit(t)
	cmd, sentinel := noVerdictSentinelCmd(t)
	start := time.Now()
	ev, _, outcome, disp := runVerifyCommittedTree(ctx, cmd, repo, head, gateBudgetSafeVerifyTimeout(), nil)
	if elapsed := time.Since(start); elapsed > gateBudgetKillBound() {
		t.Fatalf("returned after %s, want within %s: the budget did not clip the verify", elapsed, gateBudgetKillBound())
	}
	if outcome != "failed" || disp != gateTimedOut {
		t.Fatalf("outcome/disp = %q/%s, want failed/timed_out", outcome, disp)
	}
	if _, err := os.Stat(sentinel); err != nil {
		t.Fatalf("the verify was never spawned (%v): this must be the CLIPPED return, not the pre-spawn one", err)
	}
	p := decodeTimedOutRun(t, ev)
	if !p.TimedOut || !p.GateBudgetExhausted || !strings.HasPrefix(p.Output, ">> > ./runner\n") {
		t.Fatalf("verify_run = %+v, want the clipped gate-budget shape with the captured prelude", p)
	}
	if v, ok := noVerdictOf(t, ev); !ok || v != noVerdictTimedOut {
		t.Errorf("no_verdict = %q (present %v), want %q:\n%s", v, ok, noVerdictTimedOut, ev.Payload)
	}
}

// C2 (c): the ordinary PER-EXEC timeout return. No stage clock, so nothing
// clips; the verify's own executor.verify.timeout kills it.
func TestRunVerifyCommittedTree_NoVerdict_PerExecTimeout(t *testing.T) {
	installGateState(t, nil)
	repo, head := gateRepoWithCommit(t)
	cmd, sentinel := noVerdictSentinelCmd(t)
	ev, _, outcome, disp := runVerifyCommittedTree(context.Background(), cmd, repo, head, hangVerifyTimeout(), nil)
	if outcome != "failed" || disp != gateTimedOut {
		t.Fatalf("outcome/disp = %q/%s, want failed/timed_out", outcome, disp)
	}
	if _, err := os.Stat(sentinel); err != nil {
		t.Fatalf("the verify was never spawned: %v", err)
	}
	if p := decodeTimedOutRun(t, ev); !p.TimedOut || p.GateBudgetExhausted {
		t.Fatalf("verify_run = %+v, want the per-exec timed-out shape (no gate_budget_exhausted)", p)
	}
	if v, ok := noVerdictOf(t, ev); !ok || v != noVerdictTimedOut {
		t.Errorf("no_verdict = %q (present %v), want %q:\n%s", v, ok, noVerdictTimedOut, ev.Payload)
	}
}

// TestRunVerifyCommittedTree_ExecutedNeverDeclares: a verify that reached a
// verdict (pass, red, exit 75 under the ADR-102 exit-code contract) and the
// tolerant clone "skipped" return (a never-executed gate that stays
// category B in this change, #5833) carry NO no_verdict key.
func TestRunVerifyCommittedTree_ExecutedNeverDeclares(t *testing.T) {
	installGateState(t, nil)
	repo, head := gateRepoWithCommit(t)
	for _, tc := range []struct {
		name, cmd, head, outcome string
		disp                     gateDisposition
	}{
		{"passed", "true", head, "passed", gateExecuted},
		{"red_exit_1", "exit 1", head, "failed", gateExecuted},
		{"temp_fail_exit_75", "exit 75", head, "failed", gateTempFail},
		{"clone_skipped", "true", "0000000000000000000000000000000000000000", "skipped", gateExecuted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ev, _, outcome, disp := runVerifyCommittedTree(context.Background(), tc.cmd, repo, tc.head, time.Minute, nil)
			if outcome != tc.outcome || disp != tc.disp {
				t.Fatalf("outcome/disp = %q/%s, want %q/%s", outcome, disp, tc.outcome, tc.disp)
			}
			if v, ok := noVerdictOf(t, ev); ok {
				t.Errorf("an executed verify declared no_verdict %q:\n%s", v, ev.Payload)
			}
		})
	}
}

// verifyNoVerdictValuesGolden is the shared golden
// testdata/wire/verify_no_verdict_values.json the backend's trace.go mirror is
// also pinned to.
type verifyNoVerdictValuesGolden struct {
	Values       []string          `json:"values"`
	Dispositions map[string]string `json:"dispositions"`
}

// TestNoVerdictValues_MatchSharedWireGolden pins the runner half of the
// closed vocabulary: the six constants equal the golden's values, and the
// disposition → value mapping equals its dispositions map exactly (keyed by
// gateDisposition.String()).
func TestNoVerdictValues_MatchSharedWireGolden(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(pkgSrcDir, "..", "..", "..", "testdata", "wire", "verify_no_verdict_values.json"))
	if err != nil {
		t.Fatalf("read shared golden: %v", err)
	}
	var g verifyNoVerdictValuesGolden
	if err := json.Unmarshal(raw, &g); err != nil {
		t.Fatalf("decode shared golden: %v", err)
	}
	got := []string{noVerdictRefused, noVerdictUnavailable, noVerdictLaunchFailed, noVerdictTimedOut, noVerdictLockContended, noVerdictOOMKilled}
	want := append([]string(nil), g.Values...)
	sort.Strings(got)
	sort.Strings(want)
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("runner vocabulary %v != golden values %v", got, want)
	}
	mapped := map[string]string{}
	for d := gateExecuted; d <= gateOOMKilled; d++ {
		if v := noVerdictWire(d); v != "" {
			mapped[d.String()] = v
		}
	}
	if len(mapped) != len(g.Dispositions) {
		t.Errorf("runner maps %v, golden dispositions %v", mapped, g.Dispositions)
	}
	for k, v := range g.Dispositions {
		if mapped[k] != v {
			t.Errorf("disposition %q: runner maps %q, golden %q", k, mapped[k], v)
		}
	}
	values := map[string]bool{}
	for _, v := range g.Values {
		values[v] = true
	}
	for k, v := range g.Dispositions {
		if !values[v] {
			t.Errorf("golden disposition %q maps to %q, which is not in values", k, v)
		}
	}
}
