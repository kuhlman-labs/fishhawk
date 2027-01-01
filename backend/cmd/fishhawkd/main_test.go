package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kuhlman-labs/fishhawk/backend/internal/account"
	accountdb "github.com/kuhlman-labs/fishhawk/backend/internal/account/db"
	"github.com/kuhlman-labs/fishhawk/backend/internal/anthropic"
	"github.com/kuhlman-labs/fishhawk/backend/internal/antigravity"
	"github.com/kuhlman-labs/fishhawk/backend/internal/auth"
	"github.com/kuhlman-labs/fishhawk/backend/internal/claudecode"
	"github.com/kuhlman-labs/fishhawk/backend/internal/codex"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/planreview"
	"github.com/kuhlman-labs/fishhawk/backend/internal/postgres"
	"github.com/kuhlman-labs/fishhawk/backend/internal/server"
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
	for _, verb := range []string{"invite", "list", "bind", "revoke"} {
		t.Run("member/"+verb, func(t *testing.T) {
			var out strings.Builder
			code := run([]string{"member", verb, "--help"}, &out)
			memberCheck(t, "help exit", code, exitUsage)
			banner, _, _ := strings.Cut(out.String(), "\n")
			memberCheck(t, "help banner", banner, "Usage of fishhawkd member "+verb+":")
		})
	}
}

// TestPrintUsage_NamesNewSubcommands pins the advertised operational commands.
func TestPrintUsage_NamesNewSubcommands(t *testing.T) {
	var out strings.Builder
	printUsage(&out)
	for _, want := range []string{
		"account create", "account list", "installation register", "installation list",
		"member invite", "member list", "member bind", "member revoke",
		"oauth client register", "oauth client list", "oauth client remove",
		"decision-index backfill", "decision-index check", "approver-members",
		"reconcile-orphan-children", "sweep-stale-runs", "repo backfill", "ops-probe",
	} {
		if !strings.Contains(out.String(), "\n  "+want+" ") {
			t.Errorf("printUsage output missing %q (check backend/cmd/fishhawkd/README.md, backend/internal/account/README.md, docs/deploy/self-hosted.md and docs/ARCHITECTURE.md):\n%s", want, out.String())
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

// Use a separate pool to observe committed state after the command returns.
func memberDB(t *testing.T) memberCLI {
	t.Helper()
	db := pgtest.NewURL(t)
	pool, err := pgxpool.New(t.Context(), db)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return memberCLI{db, pool}
}

func (c memberCLI) read(t *testing.T, query string, args ...any) string {
	t.Helper()
	var result string
	if err := c.pool.QueryRow(t.Context(), query, args...).Scan(&result); err != nil {
		t.Fatal(err)
	}
	return result
}

func memberCheck[T comparable](t *testing.T, what string, got, want T) {
	t.Helper()
	if got != want {
		t.Fatalf("%s = %v, want %v", what, got, want)
	}
}

func TestMemberMigrationCLI(t *testing.T) {
	// The filename suffix identifies this boundary even after a later
	// migration lands. Take the predecessor from the same ordered inventory.
	files := postgres.Migrations()
	names, err := fs.Glob(files, "*.up.sql")
	if err != nil {
		t.Fatal(err)
	}
	match, err := fs.Glob(files, "*_account_member_forge_identity.up.sql")
	if err != nil || len(match) != 1 {
		t.Fatalf("grant migration = %v, %v", match, err)
	}
	i := slices.Index(names, match[0])
	if i < 1 {
		t.Fatal("missing grant migration predecessor")
	}
	version := func(name string) (v uint) {
		if _, err := fmt.Sscanf(name, "%d_", &v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	target, previous := version(match[0]), version(names[i-1])
	for _, tc := range []struct{ name, seed, reason string }{
		{"clean", "", ""},
		{"bind-only", "UPDATE account_members SET forge_host='github.com', forge_user_id=42", "bound account members exist"},
		{"revoke-only", "UPDATE account_members SET revoked_at=now()", "revoked account members exist"},
		{"link-only", "UPDATE sessions SET admitted_grant_id=(SELECT id FROM account_members)", "session admission links exist"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := memberDB(t)
			for {
				v, dirty, err := postgres.MigrateVersion(c.db)
				if err != nil || dirty || v < target {
					t.Fatalf("locating migration %d: version %d, dirty %t, err %v", target, v, dirty, err)
				}
				if v == target {
					break
				}
				if err := postgres.MigrateDown(c.db); err != nil {
					t.Fatal(err)
				}
			}
			c.exec(t, `INSERT INTO accounts(id,account_key) VALUES(gen_random_uuid(),'acme');
				INSERT INTO account_members(id,account_id,provider,member_ref,role,origin)
				SELECT gen_random_uuid(),id,'github','alice','admin','invited' FROM accounts;
				INSERT INTO users(id,github_user_id,github_login,name) VALUES(gen_random_uuid(),42,'alice','Alice');
				INSERT INTO sessions(id,user_id,account_id,token_hash,sliding_expires_at,absolute_expires_at,forge_subject,forge_host,forge_user_id)
				SELECT gen_random_uuid(),u.id,a.id,'legacy',now(),now(),'github:alice','github.com',42 FROM users u CROSS JOIN accounts a`)
			blocked := tc.seed != ""
			rows := "SELECT jsonb_build_array(to_jsonb(m),to_jsonb(s))::text FROM account_members m CROSS JOIN sessions s"
			if blocked {
				c.exec(t, tc.seed)
			} else {
				rows = `SELECT jsonb_build_array(to_jsonb(m)-ARRAY['forge_host','forge_user_id','revoked_at','retired_member_ref','grant_revision'],
					to_jsonb(s)-'admitted_grant_id')::text FROM account_members m CROSS JOIN sessions s`
			}
			before := c.read(t, rows)
			defer slog.SetDefault(slog.Default())
			var log strings.Builder
			code := run([]string{"migrate", "down", "--db", c.db}, &log)
			var record struct{ Msg, Error string }
			if err := json.Unmarshal([]byte(log.String()), &record); err != nil {
				t.Fatalf("migration log %q: %v", log.String(), err)
			}
			wantColumns := "0"
			if blocked {
				wantColumns = "6"
				memberCheck(t, "exit", code, exitFailure)
				memberCheck(t, "message", record.Msg, "migrate down failed")
				// The driver echoes the whole SQL file, including every RAISE.
				// Match the actual exception, not a string in the echoed SQL.
				reason := fmt.Sprintf("%04d down: %s", target, tc.reason)
				memberCheck(t, "expected "+reason+" in "+record.Error, strings.Contains(record.Error, "ERROR: "+reason), true)
			} else {
				memberCheck(t, "exit", code, exitOK)
				memberCheck(t, "message", record.Msg, "migrate down complete")
			}
			v, dirty, err := postgres.MigrateVersion(c.db)
			if err != nil {
				t.Fatal(err)
			}
			memberCheck(t, "journal version", v, previous)
			memberCheck(t, "dirty journal", dirty, blocked)
			memberCheck(t, "migration columns", c.read(t, `SELECT count(*)::text FROM information_schema.columns
				WHERE table_schema='public' AND ((table_name='account_members' AND column_name IN
				('forge_host','forge_user_id','revoked_at','retired_member_ref','grant_revision'))
				OR (table_name='sessions' AND column_name='admitted_grant_id'))`), wantColumns)
			memberCheck(t, "preserved grant and session", c.read(t, rows), before)
		})
	}
}

// Each case has a fresh migrated database. Keep the CLI, HTTP server and
// observation pool independent so a test never reads uncommitted writes.
type memberBrowser struct {
	memberCLI
	t                                *testing.T
	provider, grain, host, accountID string
	handler                          http.Handler
	log                              strings.Builder
	lists                            atomic.Int32
	tokens                           string
}

func newMemberBrowser(t *testing.T, provider string, unsupported bool) *memberBrowser {
	t.Helper()
	memberEnvironment(t)
	b := &memberBrowser{memberCLI: memberDB(t), t: t, provider: provider, grain: "organization", accountID: uuid.NewString()}
	pool, err := pgxpool.New(t.Context(), b.db)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	start := httptest.NewTLSServer
	if unsupported {
		start = httptest.NewServer // a coherent, non-HTTPS self-managed forge
	}
	forge := start(http.HandlerFunc(b.forge))
	t.Cleanup(forge.Close)
	b.host = forge.Listener.Addr().String()
	transport := auth.WithOAuthTransport(forge.Client().Transport)
	q := accountdb.New(pool)
	cfg := server.Config{
		Logger:                 slog.New(slog.NewJSONHandler(&b.log, nil)),
		AuthRepo:               auth.NewPostgresRepository(pool),
		AccountRoles:           account.NewStore(q),
		AuthRedirectAfterLogin: "/app",
	}
	var lister auth.ForgeMembershipLister
	if provider == "gitlab" {
		b.grain = "group"
		t.Setenv("FISHHAWKD_GITLAB_BASE_URL", forge.URL)
		cfg.GitLabOAuth = auth.NewGitLabOAuth(forge.URL, "client", "secret", "", auth.GitLabOAuthURLs{}, transport)
		lister = auth.NewGitLabMembershipLister(forge.URL, transport)
	} else {
		urls := auth.OAuthURLs{
			AuthorizeURL: forge.URL + "/authorize", TokenURL: forge.URL + "/oauth/token",
			UserURL: forge.URL + "/user", OrgsURL: forge.URL + "/orgs",
		}
		t.Setenv("FISHHAWKD_OAUTH_AUTHORIZE_URL", urls.AuthorizeURL)
		t.Setenv("FISHHAWKD_OAUTH_TOKEN_URL", urls.TokenURL)
		t.Setenv("FISHHAWKD_OAUTH_USER_URL", urls.UserURL)
		t.Setenv("FISHHAWKD_OAUTH_ORGS_URL", urls.OrgsURL)
		cfg.GitHubOAuth = auth.NewGitHubOAuth("client", "secret", "", urls, transport)
		lister = cfg.GitHubOAuth
	}
	cfg.AuthMembership = auth.NewMembershipResolver(auth.NewAccountMembershipStore(q), map[string]auth.ForgeMembershipLister{provider: lister})
	cfg.SingleTenantProfile = account.SingleTenantConfig{Provider: provider, AccountKey: "acme", Granularity: b.grain, AutoJoinRole: "member"}
	b.handler = server.New(cfg).Handler()
	b.exec(t, `INSERT INTO accounts(id,provider,account_key,granularity,auto_join_role)
		VALUES ($1,$2,'acme',$3,'member'),(gen_random_uuid(),$2,'other',$3,NULL)`, b.accountID, provider, b.grain)
	b.seedTokens()
	return b
}

// The exchanged code selects the profile without mutable shared state.
// The redirect lands on a successful profile on this same server.
func (b *memberBrowser) forge(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	switch r.URL.Path {
	case "/oauth/token":
		fmt.Fprintf(w, `{"access_token":%q}`, r.FormValue("code"))
	case "/user", "/api/v4/user", "/redirected":
		if token == "redirect" && r.URL.Path != "/redirected" {
			http.Redirect(w, r, "/redirected", http.StatusFound)
			return
		}
		login, id := "alice", 42
		switch token {
		case "renamed":
			login = "alicia"
		case "replacement":
			id = 43
		}
		fmt.Fprintf(w, `{"id":%d,"login":%q,"username":%q}`, id, login, login)
	case "/orgs", "/api/v4/groups":
		b.lists.Add(1)
		fmt.Fprint(w, `[{"login":"acme","full_path":"acme"}]`)
	default:
		http.NotFound(w, r)
	}
}

func (b *memberBrowser) command(verb, flags string, want int) string {
	b.t.Helper()
	args := []string{"member", verb, "--db", b.db, "--provider", b.provider, "--account-key", "acme"}
	var log strings.Builder
	var code int
	out := captureStdout(b.t, func() { code = run(append(args, strings.Fields(flags)...), &log) })
	memberCheck(b.t, verb+" exit ("+log.String()+")", code, want)
	memberCheck(b.t, "API and OAuth tokens after "+verb, b.read(b.t, memberTokens), b.tokens)
	if want != exitOK {
		memberCheck(b.t, "failed command stdout", out, "")
		return log.String()
	}
	memberCheck(b.t, verb+" stderr", log.String(), "")
	out = strings.TrimSpace(out)
	if verb == "list" {
		// Check the warning separately so a copy edit can preserve its meaning.
		lines := strings.Split(out, "\n")
		for i, line := range lines {
			if prefix, warning, found := strings.Cut(line, " unbound"); found {
				for _, phrase := range []string{"ineligible for ratification", "login reuse"} {
					memberCheck(b.t, "missing "+phrase+" in "+warning, strings.Contains(warning, phrase), true)
				}
				lines[i] = prefix + " unbound"
			}
		}
		return strings.Join(lines, "\n")
	}
	return out
}

func (b *memberBrowser) list() string {
	b.t.Helper()
	return b.command("list", "", exitOK)
}

func (b *memberBrowser) proof(id int) string {
	return fmt.Sprintf("--forge-host %s --forge-user-id %d", b.host, id)
}

// Always take the complete current selection from a fresh printed inventory.
// An invitation without a selection is create-only.
func (b *memberBrowser) change(verb, flags string, ended int) {
	b.t.Helper()
	out := b.command(verb, b.selection(verb)+" "+flags, exitOK)
	first, _, _ := strings.Cut(out, "\n")
	memberCheck(b.t, first, strings.HasSuffix(first, fmt.Sprintf(" ended_sessions=%d", ended)), true)
}

func (b *memberBrowser) selection(verb string) string {
	b.t.Helper()
	roster := b.list()
	if verb == "invite" {
		memberCheck(b.t, "before invitation", roster, "no members granted")
		return "--member-ref alice"
	}
	for line := range strings.Lines(roster) {
		var id, ref string
		var rev int
		if _, err := fmt.Sscanf(line, "id=%s revision=%d account_key=acme provider="+b.provider+" member_ref=%s", &id, &rev, &ref); err != nil {
			b.t.Fatalf("select current grant from %q: %v", line, err)
		}
		if ref == "alice" || ref == "alicia" {
			return fmt.Sprintf("--member-ref %s --grant-id %s --revision %d", ref, id, rev)
		}
	}
	b.t.Fatalf("missing current member in %q", roster)
	return ""
}

func (b *memberBrowser) grantID() string {
	b.t.Helper()
	return b.read(b.t, "SELECT id::text FROM account_members WHERE account_id=$1 AND member_ref IN ('alice','alicia')", b.accountID)
}

func (b *memberBrowser) row(id string, rev int, details string, holder int) string {
	binding := "unbound"
	if holder != 0 {
		binding = fmt.Sprintf("forge_host=%s forge_user_id=%d", b.host, holder)
	}
	return fmt.Sprintf("id=%s revision=%d account_key=acme provider=%s %s %s", id, rev, b.provider, details, binding)
}

func (b *memberBrowser) callback(code string) *httptest.ResponseRecorder {
	b.t.Helper()
	b.log.Reset()
	req := httptest.NewRequest(http.MethodGet, "/v0/auth/"+b.provider+"/callback?code="+code+"&state=valid", nil)
	req.AddCookie(&http.Cookie{Name: auth.StateCookieName, Value: "valid"})
	w := httptest.NewRecorder()
	b.handler.ServeHTTP(w, req)
	memberCheck(b.t, "callback status ("+w.Body.String()+")", w.Code, http.StatusFound)
	return w
}

func (b *memberBrowser) me(cookie string, status int) {
	b.t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/v0/auth/me", nil)
	req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: cookie})
	w := httptest.NewRecorder()
	b.handler.ServeHTTP(w, req)
	memberCheck(b.t, "GET /v0/auth/me ("+w.Body.String()+")", w.Code, status)
	if status == http.StatusUnauthorized {
		memberCheck(b.t, "auth_required", strings.Contains(w.Body.String(), `"auth_required"`), true)
		return
	}
	var me struct {
		ID        string
		AccountID string `json:"account_id"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &me); err != nil {
		b.t.Fatal(err)
	}
	hash, err := auth.HashPlaintext(cookie)
	if err != nil {
		b.t.Fatal(err)
	}
	want := b.read(b.t, "SELECT user_id::text || '/' || account_id::text FROM sessions WHERE token_hash=$1", hash)
	memberCheck(b.t, "authenticated user and workspace", me.ID+"/"+me.AccountID, want)
}

func (b *memberBrowser) login(code string) string {
	b.t.Helper()
	w := b.callback(code)
	memberCheck(b.t, "successful redirect", w.Header().Get("Location"), "/app")
	cookies := map[string]string{}
	for _, c := range w.Result().Cookies() {
		cookies[c.Name] = c.Value
	}
	memberCheck(b.t, "CSRF cookie", cookies[server.CSRFCookieName] != "", true)
	token := cookies[auth.SessionCookieName]
	hash, err := auth.HashPlaintext(token)
	if err != nil {
		b.t.Fatal(err)
	}
	memberCheck(b.t, "session admission", b.read(b.t, `SELECT admitted_grant_id::text FROM sessions
		WHERE token_hash=$1 AND account_id=$2`, hash, b.accountID), b.grantID())
	b.me(token, http.StatusOK)
	return token
}

const memberState = `SELECT jsonb_build_array(
	(SELECT jsonb_agg(m ORDER BY id) FROM account_members m),
	(SELECT jsonb_agg(u ORDER BY id) FROM users u),
	(SELECT jsonb_agg(s ORDER BY id) FROM sessions s))::text`

func (b *memberBrowser) deny(code string) {
	b.t.Helper()
	before, roster, calls := b.read(b.t, memberState), b.list(), b.lists.Load()
	w := b.callback(code)
	memberCheck(b.t, "denial", w.Header().Get("Location"), "/access-denied?reason=no_admitting_account")
	for _, c := range w.Result().Cookies() {
		memberCheck(b.t, "denial set "+c.Name, c.Name == auth.SessionCookieName || c.Name == server.CSRFCookieName, false)
	}
	memberCheck(b.t, "live membership list calls", b.lists.Load()-calls, 1)
	memberCheck(b.t, "grants, users and sessions after denial", b.read(b.t, memberState), before)
	memberCheck(b.t, "roster after denial", b.list(), roster)
	var denied bool
	for line := range strings.Lines(b.log.String()) {
		var record map[string]any
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			b.t.Fatal(err)
		}
		if record["msg"] == "oauth sign-in denied: no admitting account" {
			denied = true
			for key, want := range map[string]string{
				"provider": b.provider, "login": "alice", "configured_provider": b.provider,
				"configured_account_key": "acme", "configured_granularity": b.grain,
			} {
				memberCheck(b.t, "denial log "+key, record[key], any(want))
			}
		}
	}
	memberCheck(b.t, "denial log in "+b.log.String(), denied, true)
}

func (b *memberBrowser) legacy(origin string) string {
	b.t.Helper()
	id := uuid.NewString()
	b.exec(b.t, `INSERT INTO account_members(id,account_id,provider,member_ref,role,origin)
		VALUES ($1,$2,$3,'alice','admin',$4)`, id, b.accountID, b.provider, origin)
	return id
}

// Construct historical sessions directly, including combinations a fresh
// callback would refuse. Prove each cookie works before changing its grant.
func (b *memberBrowser) live(accountKey, grant, host string, id int) string {
	b.t.Helper()
	token := auth.SessionTokenPrefix + uuid.NewString()
	hash, err := auth.HashPlaintext(token)
	if err != nil {
		b.t.Fatal(err)
	}
	b.exec(b.t, `INSERT INTO users(id,provider,github_user_id,github_login,name)
		VALUES(gen_random_uuid(),$1,$2,'alice','Alice') ON CONFLICT (provider,github_user_id) DO NOTHING`, b.provider, id)
	b.exec(b.t, `INSERT INTO sessions(id,user_id,account_id,token_hash,sliding_expires_at,absolute_expires_at,
			admitted_grant_id,forge_subject,forge_host,forge_user_id)
		SELECT gen_random_uuid(),u.id,a.id,$1,now()+interval '1 day',now()+interval '7 days',
			NULLIF($2,'')::uuid,CASE WHEN $3<>'' THEN u.provider||':alice' END,NULLIF($3,''),
			CASE WHEN $3<>'' THEN u.github_user_id END
		FROM users u JOIN accounts a ON a.provider=u.provider
		WHERE a.account_key=$4 AND u.provider=$5 AND u.github_user_id=$6`, hash, grant, host, accountKey, b.provider, id)
	b.me(token, http.StatusOK)
	return token
}

func TestMemberCommandBrowserAccess(t *testing.T) {
	for _, provider := range []string{"github", "gitlab"} {
		t.Run(provider, func(t *testing.T) {
			testMemberBrowser(t, provider)
		})
	}
}

func testMemberBrowser(t *testing.T, provider string) {
	const invited = "member_ref=alice role=admin origin=invited status=active"
	const automatic = "member_ref=alice role=member origin=auto_join status=active"
	t.Run("roster", func(t *testing.T) {
		b := newMemberBrowser(t, provider, false)
		id := b.legacy("invited")
		want := b.row(id, 1, invited, 0)
		memberCheck(t, "legacy grant", b.list(), want)
		memberCheck(t, "exact list", b.command("list", b.selection("list"), exitOK), want)
		b.login("alice")
		memberCheck(t, "no implicit enrollment", b.list(), want)
	})
	t.Run("first-auto", func(t *testing.T) {
		b := newMemberBrowser(t, provider, false)
		memberCheck(t, "before mint", b.list(), "no members granted")
		b.login("alice")
		memberCheck(t, "live list", b.lists.Load(), 1)
		want := b.row(b.grantID(), 1, automatic, 42)
		memberCheck(t, "first grant", b.list(), want)
		b.login("alice")
		memberCheck(t, "repeat sign-in", b.list(), want)
	})
	t.Run("unbound-redirect", func(t *testing.T) {
		b := newMemberBrowser(t, provider, false)
		memberCheck(t, "before redirect", b.list(), "no members granted")
		b.deny("redirect")
		id := b.legacy("auto_join")
		want := b.row(id, 1, "member_ref=alice role=admin origin=auto_join status=active", 0)
		memberCheck(t, "before legacy redirect", b.list(), want)
		b.login("redirect")
		memberCheck(t, "no upgrade", b.list(), want)
		b.change("revoke", "--acknowledge-login-only", 1)
		b.deny("redirect")
	})
	t.Run("unsupported-redirect", func(t *testing.T) {
		b := newMemberBrowser(t, provider, true)
		b.deny("redirect")
		memberCheck(t, "no automatic grant after redirect", b.list(), "no members granted")
	})
	t.Run("unsupported-auto", func(t *testing.T) {
		b := newMemberBrowser(t, provider, true)
		b.login("alice")
		memberCheck(t, "unsupported mint", b.list(), b.row(b.grantID(), 1, automatic, 0))
	})
	t.Run("unsupported-invite", func(t *testing.T) {
		b := newMemberBrowser(t, provider, true)
		b.change("invite", "--unbound --role admin", 0)
		b.login("alice")
		memberCheck(t, "unsupported invitation", b.list(), b.row(b.grantID(), 1, invited, 0))
		memberCheck(t, "invited list calls", b.lists.Load(), 0)
	})
	t.Run("bad-config", func(t *testing.T) {
		b := newMemberBrowser(t, provider, false)
		t.Setenv("FISHHAWKD_GITLAB_BASE_URL", "")
		t.Setenv("FISHHAWKD_OAUTH_USER_URL", "://malformed")
		log := b.command("invite", b.selection("invite")+" --unbound", exitUsage)
		memberCheck(t, log, strings.Contains(log, "invalid "+provider+" web OAuth configuration"), true)
		memberCheck(t, "incomplete configuration", b.list(), "no members granted")
	})
	t.Run("invite-bind", func(t *testing.T) {
		b := newMemberBrowser(t, provider, false)
		id := b.legacy("invited")
		old := b.login("alice")
		conflict := b.login("replacement")
		legacy := b.live("acme", "", "", 42)
		b.change("bind", b.proof(42), 1)
		memberCheck(t, "enrolled", b.list(), b.row(id, 2, invited, 42))
		b.me(conflict, 401)
		b.me(old, 200)
		b.me(legacy, 200)
		fresh := b.login("alice")
		b.change("revoke", "", 3)
		b.me(fresh, 401)
		b.me(old, 401)
		b.me(legacy, 401)
	})
	t.Run("rename-renew", func(t *testing.T) {
		b := newMemberBrowser(t, provider, false)
		b.change("invite", b.proof(42)+" --role admin", 0)
		id := b.grantID()
		memberCheck(t, "invitation", b.list(), b.row(id, 1, invited, 42))
		before := b.login("alice")
		b.change("bind", b.proof(42)+" --new-member-ref alicia", 0)
		const renamed = "member_ref=alicia role=admin origin=invited status=active"
		memberCheck(t, "renamed", b.list(), b.row(id, 2, renamed, 42))
		b.deny("alice")
		after := b.login("renamed")
		b.change("revoke", "", 2)
		b.me(before, 401)
		b.me(after, 401)
		b.change("bind", b.proof(42)+" --renew", 0)
		memberCheck(t, "renewed", b.list(), b.row(id, 4, renamed, 42))
		b.login("renamed")
		b.me(before, 401)
	})
	t.Run("revoke", func(t *testing.T) {
		b := newMemberBrowser(t, provider, false)
		// The same live membership and policy just minted this grant.
		linked := b.login("alice")
		id := b.grantID()
		legacy := b.live("acme", "", "", 42)
		conflict := b.live("acme", id, b.host, 43)
		b.change("revoke", "", 3)
		memberCheck(t, "revoked", b.list(), b.row(id, 2, "member_ref=alice role=member origin=auto_join status=revoked", 42))
		b.me(linked, 401)
		b.me(legacy, 401)
		b.me(conflict, 401)
		b.deny("alice")
	})
	t.Run("bound-missing-proof", func(t *testing.T) {
		b := newMemberBrowser(t, provider, false)
		b.change("invite", b.proof(42), 0)
		b.deny("redirect")
	})
	t.Run("bound-other-host", func(t *testing.T) {
		b := newMemberBrowser(t, provider, false)
		b.change("invite", b.proof(42), 0)
		b.exec(t, "UPDATE account_members SET forge_host='previous.example' WHERE id=$1", b.grantID())
		b.deny("alice")
	})
	t.Run("wrong-holder", func(t *testing.T) {
		b := newMemberBrowser(t, provider, false)
		b.change("invite", b.proof(42), 0)
		old := b.login("alice")
		b.deny("replacement")
		b.me(old, 200)
	})
	t.Run("unbound-ack", func(t *testing.T) {
		b := newMemberBrowser(t, provider, false)
		id := b.legacy("invited")
		linked := b.login("alice")
		legacy := b.live("acme", "", "", 42)
		sel := b.selection("revoke")
		log := b.command("revoke", sel, exitUsage)
		memberCheck(t, "missing acknowledgement", strings.Contains(log, "verify the holder or use --acknowledge-login-only"), true)
		b.me(linked, 200)
		b.change("revoke", "--acknowledge-login-only", 2)
		memberCheck(t, "login-only removal", b.list(), b.row(id, 2, "member_ref=alice role=admin origin=invited status=revoked", 0))
		b.me(linked, 401)
		b.me(legacy, 401)
		b.deny("alice")
	})
	t.Run("replace", func(t *testing.T) {
		b := newMemberBrowser(t, provider, false)
		b.change("invite", b.proof(42)+" --role admin", 0)
		id := b.grantID()
		old := b.login("alice")
		b.change("revoke", "", 1)
		b.me(old, 401)
		// A second sweep must find both an unlinked old holder and a
		// contradictory observation linked to the displaced grant.
		late := b.live("acme", "", b.host, 42)
		conflict := b.live("acme", id, b.host, 43)
		other := b.live("acme", "", b.host, 43)
		b.change("bind", "--replace "+b.proof(43), 2)
		b.me(late, 401)
		b.me(conflict, 401)
		b.me(other, 200)
		replacement := b.grantID()
		memberCheck(t, "fresh UUID", replacement != id, true)
		retired := b.row(id, 3, "retired_member_ref=alice role=admin origin=invited status=retired", 42)
		current := b.row(replacement, 1, "member_ref=alice role=member origin=invited status=active", 43)
		memberCheck(t, "replacement history", b.list(), retired+"\n"+current)
		b.deny("alice")
		b.login("replacement")
		memberCheck(t, "persisted replacement role", b.read(t, "SELECT role FROM account_members WHERE id=$1", replacement), "member")
	})
	for _, verb := range []string{"revoke", "replace"} {
		t.Run(verb+"-rollback", func(t *testing.T) {
			b := newMemberBrowser(t, provider, false)
			b.change("invite", b.proof(42), 0)
			cookie := b.login("alice")
			cmd, flags := "revoke", ""
			if verb == "replace" {
				b.change("revoke", "", 1)
				cookie = b.live("acme", b.grantID(), b.host, 42)
				cmd, flags = "bind", " --replace "+b.proof(43)
			}
			// Abort at commit, after the grant and session writes.
			b.exec(t, `CREATE FUNCTION reject_change() RETURNS trigger LANGUAGE plpgsql AS $$
				BEGIN RAISE EXCEPTION 'member commit blocked'; END $$;
				CREATE CONSTRAINT TRIGGER reject_change AFTER UPDATE ON account_members
				DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION reject_change()`)
			before := b.read(t, memberState)
			log := b.command(cmd, b.selection(cmd)+flags, exitFailure)
			memberCheck(t, "commit exception: "+log, strings.Contains(log, "member commit blocked"), true)
			memberCheck(t, "rolled-back grants and sessions", b.read(t, memberState), before)
			b.me(cookie, 200)
		})
	}
	t.Run("other-account", func(t *testing.T) {
		b := newMemberBrowser(t, provider, false)
		here := b.login("alice")
		away := b.live("other", "", b.host, 42)
		b.change("revoke", "", 1)
		b.me(here, 401)
		b.me(away, 200)
	})
	t.Run("other-holder", func(t *testing.T) {
		b := newMemberBrowser(t, provider, false)
		here := b.login("alice")
		differentID := b.live("acme", "", b.host, 43)
		differentHost := b.live("acme", "", "other.example", 42)
		otherID := uuid.NewString()
		b.exec(t, `INSERT INTO account_members(id,account_id,provider,member_ref,origin)
			VALUES($1,$2,$3,'bob','invited')`, otherID, b.accountID, provider)
		differentGrant := b.live("acme", otherID, b.host, 42)
		b.change("revoke", "", 1)
		b.me(here, 401)
		b.me(differentID, 200)
		b.me(differentHost, 200)
		b.me(differentGrant, 200)
	})
}

const memberTokens = `SELECT jsonb_build_array(
	(SELECT jsonb_agg(a ORDER BY id) FROM api_tokens a),
	(SELECT jsonb_agg(a ORDER BY id) FROM oauth_access_tokens a),
	(SELECT jsonb_agg(r ORDER BY id) FROM oauth_refresh_tokens r))::text`

func (b *memberBrowser) seedTokens() {
	b.t.Helper()
	subject := b.provider + ":alice"
	b.exec(b.t, `INSERT INTO api_tokens(id,subject,token_hash,account_id,forge_host,forge_user_id)
		VALUES(gen_random_uuid(),$1,'workspace',$2,$3,42),(gen_random_uuid(),$1,'personal',NULL,NULL,NULL)`, subject, b.accountID, b.host)
	b.exec(b.t, `WITH code AS (
		INSERT INTO oauth_authorization_codes(id,code_hash,client_id,redirect_uri,code_challenge,code_challenge_method,subject,provider,expires_at)
		VALUES(gen_random_uuid(),'code','client','https://example.test','challenge','S256',$1,$2,now()) RETURNING id
	), access AS (
		INSERT INTO oauth_access_tokens(id,token_hash,subject,provider,client_id,audience,authorization_code_id,expires_at)
		SELECT gen_random_uuid(),'access',$1,$2,'client','aud',id,now()+interval '1 day' FROM code RETURNING id,authorization_code_id
	)
	INSERT INTO oauth_refresh_tokens(id,token_hash,subject,provider,client_id,audience,authorization_code_id,access_token_id,expires_at)
	SELECT gen_random_uuid(),'refresh',$1,$2,'client','aud',authorization_code_id,id,now()+interval '1 day' FROM access`, subject, b.provider)
	b.tokens = b.read(b.t, memberTokens)
}
