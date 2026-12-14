package main

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kuhlman-labs/fishhawk/backend/internal/anthropic"
	"github.com/kuhlman-labs/fishhawk/backend/internal/antigravity"
	"github.com/kuhlman-labs/fishhawk/backend/internal/claudecode"
	"github.com/kuhlman-labs/fishhawk/backend/internal/codex"
	"github.com/kuhlman-labs/fishhawk/backend/internal/planreview"
	"github.com/kuhlman-labs/fishhawk/backend/internal/version"
)

// TestRun_NoArgs falls through to serve — but we don't actually want
// the test to bind a port. Substitute --help to short-circuit through
// flag parsing without booting a listener.
func TestRun_HelpExitsZero(t *testing.T) {
	if got := run([]string{"help"}, io.Discard); got != exitOK {
		t.Errorf("run(help) = %d, want %d", got, exitOK)
	}
}

// TestRunVersion pins both spellings of the version surface (#4117). Not
// parallel: it swaps the package-level versionOut seam. `--version` must be
// handled BEFORE splitCommand — which routes any "-"-prefixed first arg to the
// implicit serve — so nothing may reach logSink (serve was never entered).
func TestRunVersion(t *testing.T) {
	for _, arg := range []string{"version", "--version"} {
		t.Run(arg, func(t *testing.T) {
			var stdout, logs strings.Builder
			orig := versionOut
			versionOut = &stdout
			t.Cleanup(func() { versionOut = orig })

			if got := run([]string{arg}, &logs); got != exitOK {
				t.Fatalf("run(%s) = %d, want %d (logs: %s)", arg, got, exitOK, logs.String())
			}
			if got, want := stdout.String(), version.String()+"\n"; got != want {
				t.Errorf("run(%s) stdout = %q, want %q", arg, got, want)
			}
			if logs.Len() != 0 {
				t.Errorf("run(%s) wrote to logSink (serve entered?): %s", arg, logs.String())
			}
		})
	}
}

func TestRun_UnknownSubcommand(t *testing.T) {
	var out strings.Builder
	got := run([]string{"banana"}, &out)
	if got != exitUsage {
		t.Errorf("exit = %d, want %d", got, exitUsage)
	}
	if !strings.Contains(out.String(), "unknown subcommand") {
		t.Errorf("output missing usage error: %s", out.String())
	}
}

// TestRun_AccountInstallationDispatch pins that command groups are
// dispatched to their own usage path (not the top-level `unknown subcommand`
// error): a bare `account` / `installation` reaches its own usage banner.
func TestRun_AccountInstallationDispatch(t *testing.T) {
	for _, cmd := range []string{"account", "installation", "member", "oauth", "decision-index", "repo"} {
		t.Run(cmd, func(t *testing.T) {
			var out strings.Builder
			got := run([]string{cmd}, &out)
			if got != exitUsage {
				t.Fatalf("run(%s) exit = %d, want %d", cmd, got, exitUsage)
			}
			if strings.Contains(out.String(), "unknown subcommand") && !strings.Contains(out.String(), cmd+":") {
				t.Errorf("run(%s) hit the top-level unknown-subcommand path, want the %s usage banner: %s", cmd, cmd, out.String())
			}
			if !strings.Contains(out.String(), "Usage: fishhawkd "+cmd) {
				t.Errorf("run(%s) output missing the %s usage line: %s", cmd, cmd, out.String())
			}
		})
	}
}

// TestPrintUsage_NamesNewSubcommands pins the advertised operational commands.
func TestPrintUsage_NamesNewSubcommands(t *testing.T) {
	var out strings.Builder
	printUsage(&out)
	for _, want := range []string{"account create", "account list", "installation register", "installation list", "member invite", "member list", "oauth client register", "oauth client list", "oauth client remove", "decision-index backfill", "decision-index check", "approver-members", "reconcile-orphan-children", "sweep-stale-runs", "repo backfill", "ops-probe"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("printUsage output missing %q (keep backend/cmd/fishhawkd/README.md in sync):\n%s", want, out.String())
		}
	}
}

func TestRun_ServeBadFlag(t *testing.T) {
	if got := run([]string{"serve", "--no-such-flag"}, io.Discard); got != exitFailure {
		t.Errorf("run(serve --no-such-flag) = %d, want %d", got, exitFailure)
	}
}

func TestRun_MigrateNoDirection(t *testing.T) {
	var out strings.Builder
	got := run([]string{"migrate"}, &out)
	if got != exitUsage {
		t.Errorf("exit = %d, want %d", got, exitUsage)
	}
	if !strings.Contains(out.String(), "direction") {
		t.Errorf("output missing direction hint: %s", out.String())
	}
}

func TestRun_MigrateNoDBURL(t *testing.T) {
	t.Setenv("FISHHAWKD_DATABASE_URL", "")
	var out strings.Builder
	got := run([]string{"migrate", "up"}, &out)
	if got != exitUsage {
		t.Errorf("exit = %d, want %d", got, exitUsage)
	}
	if !strings.Contains(out.String(), "--db") {
		t.Errorf("output missing --db hint: %s", out.String())
	}
}

func TestRun_MigrateUnknownDirection(t *testing.T) {
	var out strings.Builder
	got := run([]string{"migrate", "sideways", "--db", "postgres://x:y@nowhere/db"}, &out)
	if got != exitUsage {
		t.Errorf("exit = %d, want %d", got, exitUsage)
	}
	if !strings.Contains(out.String(), "unknown direction") {
		t.Errorf("output missing direction error: %s", out.String())
	}
}

func TestSplitCommand(t *testing.T) {
	cases := []struct {
		name string
		args []string
		cmd  string
		rest []string
	}{
		{"empty", nil, "", nil},
		{"flag only goes to implicit serve", []string{"--addr=:9090"}, "", []string{"--addr=:9090"}},
		{"serve subcommand", []string{"serve", "--addr=:9090"}, "serve", []string{"--addr=:9090"}},
		{"migrate up", []string{"migrate", "up"}, "migrate", []string{"up"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cmd, rest := splitCommand(tc.args)
			if cmd != tc.cmd {
				t.Errorf("cmd = %q, want %q", cmd, tc.cmd)
			}
			if len(rest) != len(tc.rest) {
				t.Errorf("rest len = %d, want %d", len(rest), len(tc.rest))
			}
		})
	}
}

func TestEnvOr(t *testing.T) {
	const key = "FISHHAWKD_TEST_X"
	t.Run("empty env returns default", func(t *testing.T) {
		t.Setenv(key, "")
		if got := envOr(key, "fallback"); got != "fallback" {
			t.Errorf("got %q, want fallback", got)
		}
	})
	t.Run("set env returns env value", func(t *testing.T) {
		t.Setenv(key, "explicit")
		if got := envOr(key, "fallback"); got != "explicit" {
			t.Errorf("got %q, want explicit", got)
		}
	})
}

// TestEnvOr_StartNonce pins the FISHHAWKD_START_NONCE env name the
// --start-nonce flag default resolves through envOr (#1018), so the env
// name scripts/dev exports for the spawned child can't silently drift
// from the flag wiring in runServe.
func TestEnvOr_StartNonce(t *testing.T) {
	const key = "FISHHAWKD_START_NONCE"
	t.Run("unset resolves to empty (field omitted)", func(t *testing.T) {
		t.Setenv(key, "")
		if got := envOr(key, ""); got != "" {
			t.Errorf("got %q, want empty", got)
		}
	})
	t.Run("set env resolves the nonce verbatim", func(t *testing.T) {
		t.Setenv(key, "cafe1234")
		if got := envOr(key, ""); got != "cafe1234" {
			t.Errorf("got %q, want cafe1234", got)
		}
	})
}

// TestEnvOrInt_PlanReviewMaxRetries covers the FISHHAWKD_PLAN_REVIEW_MAX_RETRIES
// resolution through envOrInt: unset->default, explicit "0"->0 (the retry-
// disable path, NOT treated as empty), a positive value, and a non-integer
// falling back to the default.
func TestEnvOrInt_PlanReviewMaxRetries(t *testing.T) {
	const key = "FISHHAWKD_PLAN_REVIEW_MAX_RETRIES"
	t.Run("unset returns default 1", func(t *testing.T) {
		t.Setenv(key, "")
		if got := envOrInt(key, 1); got != 1 {
			t.Errorf("got %d, want 1", got)
		}
	})
	t.Run("explicit 0 resolves to 0", func(t *testing.T) {
		t.Setenv(key, "0")
		if got := envOrInt(key, 1); got != 0 {
			t.Errorf("got %d, want 0 (explicit 0 must reach the setter as disable)", got)
		}
	})
	t.Run("positive value resolves verbatim", func(t *testing.T) {
		t.Setenv(key, "3")
		if got := envOrInt(key, 1); got != 3 {
			t.Errorf("got %d, want 3", got)
		}
	})
	t.Run("non-integer falls back to default", func(t *testing.T) {
		t.Setenv(key, "notanint")
		if got := envOrInt(key, 1); got != 1 {
			t.Errorf("got %d, want 1 (garbage falls back to default)", got)
		}
	})
}

// TestResolveBudgetLocation covers the FISHHAWKD_BUDGET_TIMEZONE
// resolution (#688): a valid IANA name resolves to that zone, while a
// bogus name (missing zoneinfo / typo) falls back to time.UTC rather
// than crashing startup.
func TestResolveBudgetLocation(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	t.Run("valid zone resolves", func(t *testing.T) {
		loc := resolveBudgetLocation("America/New_York", logger)
		if loc == nil || loc.String() != "America/New_York" {
			t.Errorf("got %v, want America/New_York", loc)
		}
	})
	t.Run("UTC resolves", func(t *testing.T) {
		loc := resolveBudgetLocation("UTC", logger)
		if loc == nil || loc.String() != "UTC" {
			t.Errorf("got %v, want UTC", loc)
		}
	})
	t.Run("bogus zone falls back to UTC", func(t *testing.T) {
		loc := resolveBudgetLocation("Not/AZone", logger)
		if loc != time.UTC {
			t.Errorf("got %v, want time.UTC fallback", loc)
		}
	})
}

// TestReviewBudgetEnvWiring asserts the #747 size-aware review budget resolves
// from FISHHAWKD_PLAN_REVIEW_TIMEOUT (floor), FISHHAWKD_REVIEW_BUDGET_PER_KB
// (per-KB allowance), and FISHHAWKD_REVIEW_BUDGET_CAP (ceiling) — and that the
// floor input still feeds planReviewTimeoutBelowDefault so the warn predicate
// continues to track the Floor.
func TestReviewBudgetEnvWiring(t *testing.T) {
	t.Run("unset falls back to documented defaults", func(t *testing.T) {
		t.Setenv("FISHHAWKD_PLAN_REVIEW_TIMEOUT", "")
		t.Setenv("FISHHAWKD_REVIEW_BUDGET_PER_KB", "")
		t.Setenv("FISHHAWKD_REVIEW_BUDGET_CAP", "")
		b := planreview.ReviewBudget{
			Floor: envOrDuration("FISHHAWKD_PLAN_REVIEW_TIMEOUT", defaultPlanReviewTimeout),
			PerKB: envOrDuration("FISHHAWKD_REVIEW_BUDGET_PER_KB", planreview.DefaultReviewBudget.PerKB),
			Cap:   envOrDuration("FISHHAWKD_REVIEW_BUDGET_CAP", planreview.DefaultReviewBudget.Cap),
		}
		if b != planreview.DefaultReviewBudget {
			t.Errorf("budget = %+v, want defaults %+v", b, planreview.DefaultReviewBudget)
		}
	})

	t.Run("explicit env values resolve and scale", func(t *testing.T) {
		t.Setenv("FISHHAWKD_PLAN_REVIEW_TIMEOUT", "120s")
		t.Setenv("FISHHAWKD_REVIEW_BUDGET_PER_KB", "5s")
		t.Setenv("FISHHAWKD_REVIEW_BUDGET_CAP", "600s")
		b := planreview.ReviewBudget{
			Floor: envOrDuration("FISHHAWKD_PLAN_REVIEW_TIMEOUT", defaultPlanReviewTimeout),
			PerKB: envOrDuration("FISHHAWKD_REVIEW_BUDGET_PER_KB", planreview.DefaultReviewBudget.PerKB),
			Cap:   envOrDuration("FISHHAWKD_REVIEW_BUDGET_CAP", planreview.DefaultReviewBudget.Cap),
		}
		if b.Floor != 120*time.Second || b.PerKB != 5*time.Second || b.Cap != 600*time.Second {
			t.Fatalf("budget = %+v, want {120s 5s 600s}", b)
		}
		// 10KB prompt: 120s + 10*5s = 170s, under the cap.
		if got := b.Budget(10 * 1024); got != 170*time.Second {
			t.Errorf("Budget(10KB) = %v, want 170s", got)
		}
		// The floor input still drives the #664 warn predicate.
		if !planReviewTimeoutBelowDefault(b.Floor) {
			t.Errorf("floor %v should trip the below-default warn predicate", b.Floor)
		}
	})

	t.Run("per-kb zero collapses to a flat floor", func(t *testing.T) {
		t.Setenv("FISHHAWKD_PLAN_REVIEW_TIMEOUT", "")
		t.Setenv("FISHHAWKD_REVIEW_BUDGET_PER_KB", "0s")
		t.Setenv("FISHHAWKD_REVIEW_BUDGET_CAP", "")
		b := planreview.ReviewBudget{
			Floor: envOrDuration("FISHHAWKD_PLAN_REVIEW_TIMEOUT", defaultPlanReviewTimeout),
			PerKB: envOrDuration("FISHHAWKD_REVIEW_BUDGET_PER_KB", planreview.DefaultReviewBudget.PerKB),
			Cap:   envOrDuration("FISHHAWKD_REVIEW_BUDGET_CAP", planreview.DefaultReviewBudget.Cap),
		}
		if got := b.Budget(500 * 1024); got != defaultPlanReviewTimeout {
			t.Errorf("Budget with PerKB=0 = %v, want flat floor %v", got, defaultPlanReviewTimeout)
		}
	})
}

// TestPlanReviewTimeoutBelowDefault pins the #664 warn-threshold predicate:
// strictly-below the 300s #606 floor warns; at-or-above does not. Driving the
// boundary through the pure helper keeps the assertion off startup-log
// capture and guarantees the warn threshold tracks defaultPlanReviewTimeout.
func TestPlanReviewTimeoutBelowDefault(t *testing.T) {
	cases := []struct {
		name       string
		configured time.Duration
		want       bool
	}{
		{"below", 180 * time.Second, true},
		{"just_below", defaultPlanReviewTimeout - time.Second, true},
		{"equal", defaultPlanReviewTimeout, false},
		{"above", 600 * time.Second, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := planReviewTimeoutBelowDefault(tc.configured); got != tc.want {
				t.Errorf("planReviewTimeoutBelowDefault(%v) = %v, want %v", tc.configured, got, tc.want)
			}
		})
	}
}

// TestResolvePlanReviewers exercises the serve.go reviewer-set seam
// (#844 / #955): Default() keeps the single-adapter precedence the count
// form depends on, while For() resolves every configured provider
// concurrently — the topology the old single-selection resolver could not
// express. A per-package unit on an adapter alone would pass while this
// wiring is wrong, so the seam is asserted against the resolved set.
func TestResolvePlanReviewers(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	t.Run("codex flag selects the codex default adapter", func(t *testing.T) {
		set, _ := resolvePlanReviewers(planReviewerOptions{
			enableCodexReviewer:  true,
			codexBinary:          "codex",
			openAIAPIKey:         "sk-test",
			planReviewMaxRetries: 1,
			planReviewTimeout:    300 * time.Second,
		}, logger)
		got := set.Default()
		if got == nil {
			t.Fatal("Default() = nil, want the codex adapter")
		}
		if _, ok := got.(*codex.Reviewer); !ok {
			t.Errorf("Default() = %T, want *codex.Reviewer", got)
		}
	})

	t.Run("no flags means no default reviewer (nil)", func(t *testing.T) {
		set, _ := resolvePlanReviewers(planReviewerOptions{}, logger)
		if got := set.Default(); got != nil {
			t.Errorf("Default() = %T, want nil when no adapter flag is set", got)
		}
		if _, err := set.For("anthropic", ""); err == nil {
			t.Error("For(anthropic) on an all-empty set should error")
		}
	})

	t.Run("anthropic key wins default over the codex flag", func(t *testing.T) {
		set, _ := resolvePlanReviewers(planReviewerOptions{
			anthropicAPIKey:      "sk-ant",
			planReviewModel:      "claude-sonnet-4-6",
			enableCodexReviewer:  true,
			planReviewMaxRetries: 3,
		}, logger)
		reviewer, ok := set.Default().(*anthropic.Reviewer)
		if !ok {
			t.Fatalf("Default() = %T, want *anthropic.Reviewer (anthropic is top precedence)", set.Default())
		}
		// #901: the env-resolved retry budget must reach the anthropic decode
		// re-roll via SetMaxRetries, mirroring the codex/claudecode forwarding.
		if n := reviewer.MaxDecodeRetries(); n != 3 {
			t.Errorf("anthropic decode-retry budget = %d, want 3 (planReviewMaxRetries forwarded)", n)
		}
	})

	t.Run("local-claude wins default over the codex flag", func(t *testing.T) {
		set, _ := resolvePlanReviewers(planReviewerOptions{
			enableLocalClaudeReviewer: true,
			localClaudeBinary:         "claude",
			enableCodexReviewer:       true,
		}, logger)
		if _, ok := set.Default().(*claudecode.Reviewer); !ok {
			t.Errorf("Default() = %T, want *claudecode.Reviewer (claudecode outranks codex)", set.Default())
		}
	})

	t.Run("For resolves codex alongside anthropic (#955 concurrent topology)", func(t *testing.T) {
		// codexBinary points at an executable stub rather than the bare name
		// `codex`: since #3583 For() resolves the configured binary against PATH
		// and refuses when it is absent, and the host running this suite need not
		// have the Codex CLI installed. resolvePlanReviewers wires the real
		// exec.LookPath, which accepts an absolute path to an executable file.
		stub := filepath.Join(t.TempDir(), "codex-stub")
		if err := os.WriteFile(stub, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatalf("write codex stub: %v", err)
		}
		set, _ := resolvePlanReviewers(planReviewerOptions{
			anthropicAPIKey:     "sk-ant",
			planReviewModel:     "claude-sonnet-4-6",
			enableCodexReviewer: true,
			codexBinary:         stub,
			codexModel:          "gpt-5.2-codex",
		}, logger)
		got, err := set.For("codex", "")
		if err != nil {
			t.Fatalf("For(codex) error = %v, want nil when the codex flag is set", err)
		}
		if _, ok := got.(*codex.Reviewer); !ok {
			t.Errorf("For(codex) = %T, want *codex.Reviewer even though anthropic holds default precedence", got)
		}
	})

	t.Run("For on an unconfigured provider errors and names the knob", func(t *testing.T) {
		set, _ := resolvePlanReviewers(planReviewerOptions{
			anthropicAPIKey: "sk-ant",
		}, logger)
		if _, err := set.For("codex", ""); err == nil || !strings.Contains(err.Error(), "FISHHAWKD_ENABLE_CODEX_REVIEWER") {
			t.Errorf("For(codex) error = %v, want unconfigured error naming FISHHAWKD_ENABLE_CODEX_REVIEWER", err)
		}
		if _, err := set.For("antigravity", ""); err == nil || !strings.Contains(err.Error(), "FISHHAWKD_ENABLE_ANTIGRAVITY_REVIEWER") {
			t.Errorf("For(antigravity) error = %v, want unconfigured error naming FISHHAWKD_ENABLE_ANTIGRAVITY_REVIEWER", err)
		}
		if _, err := set.For("banana", ""); err == nil {
			t.Error("For(banana) should error on an unknown provider")
		}
	})

	t.Run("For resolves antigravity, Default falls back to it, and effort ladder applies", func(t *testing.T) {
		stub := filepath.Join(t.TempDir(), "agy-stub")
		if err := os.WriteFile(stub, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatalf("write agy stub: %v", err)
		}
		set, err := resolvePlanReviewers(planReviewerOptions{
			enableAntigravityReviewer: true,
			antigravityBinary:         stub,
			antigravityModel:          "gemini-2.5-pro",
			antigravityEffort:         "medium",
		}, logger)
		if err != nil {
			t.Fatalf("resolvePlanReviewers: %v", err)
		}
		if _, ok := set.Default().(*antigravity.Reviewer); !ok {
			t.Errorf("Default() = %T, want *antigravity.Reviewer", set.Default())
		}
		got, err := set.For("antigravity", "")
		if err != nil {
			t.Fatalf("For(antigravity, default): %v", err)
		}
		rev, ok := got.(*antigravity.Reviewer)
		if !ok {
			t.Fatalf("For(antigravity) = %T, want *antigravity.Reviewer", got)
		}
		if rev.ReviewerBinaryPath() != stub {
			t.Errorf("ReviewerBinaryPath = %q, want %q", rev.ReviewerBinaryPath(), stub)
		}
		if rev.ReasoningEffort() != "medium" {
			t.Errorf("ReasoningEffort (env default) = %q, want medium", rev.ReasoningEffort())
		}
		gotOverride, err := set.For("antigravity", "gemini-3.1-pro", "high")
		if err != nil {
			t.Fatalf("For(antigravity, override): %v", err)
		}
		if gotOverride.(*antigravity.Reviewer).ReasoningEffort() != "high" {
			t.Errorf("ReasoningEffort (spec override) = %q, want high", gotOverride.(*antigravity.Reviewer).ReasoningEffort())
		}
		if m, ok := set.(*planReviewerSet).ResolvedReviewerModel("antigravity"); !ok || m != "gemini-2.5-pro" {
			t.Errorf("ResolvedReviewerModel(antigravity) = (%q, %v), want (gemini-2.5-pro, true)", m, ok)
		}
	})

	t.Run("For refuses antigravity when binary is missing on PATH", func(t *testing.T) {
		set, _ := resolvePlanReviewers(planReviewerOptions{
			enableAntigravityReviewer: true,
			antigravityBinary:         "/nonexistent/agy-cli-missing",
		}, logger)
		if _, err := set.For("antigravity", ""); err == nil || !strings.Contains(err.Error(), "not found on PATH") {
			t.Errorf("For(antigravity) with missing binary = %v, want PATH refusal", err)
		}
	})

	t.Run("region-scoped cell refuses antigravity without in-region inference", func(t *testing.T) {
		_, err := resolvePlanReviewers(planReviewerOptions{
			homeRegion:                "eu",
			enableAntigravityReviewer: true,
		}, logger)
		if err == nil || !strings.Contains(err.Error(), "region-scoped cell") {
			t.Errorf("resolvePlanReviewers(region-scoped + antigravity) = %v, want refusal", err)
		}
	})

	t.Run("For constructs independent model-overridden instances", func(t *testing.T) {
		set, _ := resolvePlanReviewers(planReviewerOptions{
			anthropicAPIKey: "sk-ant",
			planReviewModel: "claude-sonnet-4-6",
		}, logger)
		a, err := set.For("anthropic", "claude-opus-4-8")
		if err != nil {
			t.Fatalf("For(anthropic, opus): %v", err)
		}
		b, err := set.For("anthropic", "")
		if err != nil {
			t.Fatalf("For(anthropic, default): %v", err)
		}
		if a == b {
			t.Error("For() returned the same instance for two resolves; want independent per-resolve construction")
		}
	})

	t.Run("For threads the spec model into the constructed adapter", func(t *testing.T) {
		// The model-override contract, not just per-resolve allocation,
		// observed behaviorally: claudecode's Review returns the configured
		// model verbatim (its CLI envelope does not echo the model), so a
		// stub binary makes the model that reached the constructed adapter
		// visible without a model accessor on the adapter types.
		stub := filepath.Join(t.TempDir(), "claude-stub")
		envelope := `{"type":"result","subtype":"success","is_error":false,` +
			`"result":"{\"verdict\":\"approve\"}","usage":{"input_tokens":1,"output_tokens":1}}`
		if err := os.WriteFile(stub, []byte("#!/bin/sh\nprintf '%s' '"+envelope+"'\n"), 0o755); err != nil {
			t.Fatalf("write stub binary: %v", err)
		}
		set, _ := resolvePlanReviewers(planReviewerOptions{
			enableLocalClaudeReviewer: true,
			localClaudeBinary:         stub,
			localClaudeModel:          "claude-sonnet-4-6",
		}, logger)

		overridden, err := set.For("claudecode", "claude-opus-4-8")
		if err != nil {
			t.Fatalf("For(claudecode, opus): %v", err)
		}
		if _, model, err := overridden.Review(context.Background(), "review prompt"); err != nil {
			t.Fatalf("Review via overridden adapter: %v", err)
		} else if model != "claude-opus-4-8" {
			t.Errorf("overridden adapter model = %q, want claude-opus-4-8 (spec model must reach the instance)", model)
		}

		fallback, err := set.For("claudecode", "")
		if err != nil {
			t.Fatalf("For(claudecode, default): %v", err)
		}
		if _, model, err := fallback.Review(context.Background(), "review prompt"); err != nil {
			t.Fatalf("Review via default-model adapter: %v", err)
		} else if model != "claude-sonnet-4-6" {
			t.Errorf("default-model adapter model = %q, want claude-sonnet-4-6 (localClaudeModel fallback)", model)
		}
	})
}

// TestRun_TokenIssueMalformedOperatorAgentSubject pins the ADR-040 D4
// issuance gate: an operator-agent subject naming an unrecognized
// role-spec version is rejected before any database dial (the dummy
// --db URL is never connected to), with the recognized versions named.
func TestRun_TokenIssueMalformedOperatorAgentSubject(t *testing.T) {
	cases := []struct {
		name    string
		subject string
	}{
		{"unknown version", "operator-agent/operator-role-v9"},
		{"bare prefix", "operator-agent/"},
		{"missing version", "operator-agent"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var out strings.Builder
			got := run([]string{"token", "issue",
				"--db", "postgres://x:y@nowhere/db",
				"--subject", tc.subject}, &out)
			if got != exitUsage {
				t.Errorf("exit = %d, want %d:\n%s", got, exitUsage, out.String())
			}
			if !strings.Contains(out.String(), "operator-role-v0") {
				t.Errorf("output does not name the recognized versions: %s", out.String())
			}
		})
	}
}
