package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/kuhlman-labs/fishhawk/runner/internal/upload"
)

// Test origins use the reserved .invalid TLD (RFC 2606 §2): nothing here ever
// reaches the network.
const (
	specTestOrigin = "https://example.invalid/acme/widgets.git"
	specTestRepo   = "ACME/Widgets"
)

// fixtureGit runs git for FIXTURE setup under a fixed, hermetic env that is
// independent of the production probe env under test.
func fixtureGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + dir,
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null"}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
}

// newCheckout creates a git repository in a fresh temp dir with the given
// origin ("" = no origin remote).
func newCheckout(t *testing.T, origin string) string {
	t.Helper()
	dir := t.TempDir()
	fixtureGit(t, dir, "init", "-q")
	if origin != "" {
		fixtureGit(t, dir, "remote", "add", "origin", origin)
	}
	return dir
}

// writeExec writes an executable shell script, creating parent dirs.
func writeExec(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil { //nolint:gosec // test fixture must be executable
		t.Fatal(err)
	}
}

// appendMarkerScript writes a script that appends tag to marker on each run.
func appendMarkerScript(t *testing.T, path, marker, tag string) {
	t.Helper()
	writeExec(t, path, "echo "+tag+" >> '"+marker+"'")
}

// switchOn is a getenv with only the supply switch set to "1".
func switchOn(k string) string {
	if k == specProvisionersEnv {
		return "1"
	}
	return ""
}

// specGateCfg builds a spec_argv config (switch on) with fast timings.
func specGateCfg(dir string, argv, teardownArgv []string) previewGateConfig {
	gcfg := specProvisionGateConfig(switchOn, nil, &upload.AcceptanceProvision{
		Argv: argv, TeardownArgv: teardownArgv, Repo: specTestRepo,
	})
	gcfg.hookDir = dir
	gcfg.provisionTimeout = 10 * time.Second
	gcfg.readyTimeout = 300 * time.Millisecond
	gcfg.pollInterval = 20 * time.Millisecond
	gcfg.quickInterval = 20 * time.Millisecond
	return gcfg
}

func readMarker(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path) //nolint:gosec // test-owned temp path
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return ""
		}
		t.Fatal(err)
	}
	return string(b)
}

func TestSpecProvisionersEnabled_ExactOne(t *testing.T) {
	cases := []struct {
		name, value string
		set, want   bool
	}{
		{"one", "1", true, true},
		{"unset", "", false, false},
		{"empty", "", true, false},
		{"zero", "0", true, false},
		{"true", "true", true, false},
		{"yes", "yes", true, false},
		{"leading space", " 1", true, false},
		{"trailing space", "1 ", true, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			getenv := func(k string) string {
				if k == specProvisionersEnv && tc.set {
					return tc.value
				}
				return ""
			}
			if got := specProvisionersEnabled(getenv); got != tc.want {
				t.Errorf("specProvisionersEnabled(%q) = %v, want %v", tc.value, got, tc.want)
			}
		})
	}
}

func TestSpecProvisionGateConfig_SourceBudgetsAndShadowedNames(t *testing.T) {
	intp := func(n int) *int { return &n }
	environ := []string{
		"FISHHAWK_ACCEPTANCE_PREVIEW_CMD=legacy-provision-VALUE",
		"FISHHAWK_ACCEPTANCE_PREVIEW_TEARDOWN_CMD=legacy-teardown-VALUE",
		"FISHHAWK_ACCEPTANCE_PREVIEW_READY_TIMEOUT_SECS=9",
		"FISHHAWK_ACCEPTANCE_PROVISIONER_DEV_PREVIEW_CMD=registry-VALUE",
		"FISHHAWK_ACCEPTANCE_PROVISIONER_DEV_PREVIEW_CMD=registry-VALUE",
		"UNRELATED=1",
	}
	getenv := func(k string) string {
		for _, kv := range environ {
			if key, v, _ := strings.Cut(kv, "="); key == k {
				return v
			}
		}
		return ""
	}
	argv := []string{"./bin/provision", "a"}
	prov := &upload.AcceptanceProvision{Argv: argv, TeardownArgv: []string{"./bin/teardown"},
		TimeoutSecs: intp(42), ReadyTimeoutSecs: intp(7), Repo: specTestRepo}
	gcfg := specProvisionGateConfig(getenv, environ, prov)

	if gcfg.provisionerSource != provisionerSourceSpecArgv {
		t.Errorf("source = %q, want %q", gcfg.provisionerSource, provisionerSourceSpecArgv)
	}
	if gcfg.provisionTimeout != 42*time.Second || gcfg.readyTimeout != 7*time.Second {
		t.Errorf("budgets = %s / %s, want 42s / 7s", gcfg.provisionTimeout, gcfg.readyTimeout)
	}
	// C1: the poll pacing is seeded; a zero pollInterval would spin on /healthz.
	if gcfg.pollInterval <= 0 || gcfg.quickInterval <= 0 || gcfg.quickAttempts <= 0 {
		t.Errorf("poll pacing not seeded: pollInterval=%s quickInterval=%s quickAttempts=%d",
			gcfg.pollInterval, gcfg.quickInterval, gcfg.quickAttempts)
	}
	if gcfg.checkoutRepo != specTestRepo || !gcfg.requireIdentity {
		t.Errorf("checkoutRepo=%q requireIdentity=%v, want %q / true", gcfg.checkoutRepo, gcfg.requireIdentity, specTestRepo)
	}
	if gcfg.specSupplyOn {
		t.Error("specSupplyOn = true with the switch unset")
	}
	wantShadowed := []string{
		"FISHHAWK_ACCEPTANCE_PREVIEW_CMD",
		"FISHHAWK_ACCEPTANCE_PREVIEW_READY_TIMEOUT_SECS",
		"FISHHAWK_ACCEPTANCE_PREVIEW_TEARDOWN_CMD",
		"FISHHAWK_ACCEPTANCE_PROVISIONER_DEV_PREVIEW_CMD",
	}
	if !reflect.DeepEqual(gcfg.shadowed, wantShadowed) {
		t.Errorf("shadowed = %q, want %q", gcfg.shadowed, wantShadowed)
	}
	// No host-family value is read into the config.
	if gcfg.provisionCmd != "" || gcfg.teardownCmd != "" || gcfg.provisioner != "" {
		t.Errorf("host-family read: provisionCmd=%q teardownCmd=%q provisioner=%q", gcfg.provisionCmd, gcfg.teardownCmd, gcfg.provisioner)
	}
	if strings.Contains(strings.Join(gcfg.shadowed, ","), "VALUE") {
		t.Errorf("shadowed carries a value: %q", gcfg.shadowed)
	}
	// Defensive copy: mutating the served block does not reach the config.
	argv[0] = "mutated"
	if gcfg.provisionArgv[0] != "./bin/provision" {
		t.Errorf("provisionArgv aliases the served slice: %q", gcfg.provisionArgv)
	}

	for _, tc := range []struct {
		name string
		v    *int
	}{{"nil", nil}, {"zero", intp(0)}, {"negative", intp(-5)}} {
		t.Run("default_"+tc.name, func(t *testing.T) {
			g := specProvisionGateConfig(switchOn, nil, &upload.AcceptanceProvision{Argv: []string{"x"}, TimeoutSecs: tc.v, ReadyTimeoutSecs: tc.v})
			if g.provisionTimeout != 300*time.Second || g.readyTimeout != 60*time.Second {
				t.Errorf("budgets = %s / %s, want 300s / 60s", g.provisionTimeout, g.readyTimeout)
			}
			if !g.specSupplyOn {
				t.Error("specSupplyOn = false with the switch at 1")
			}
		})
	}
}

func TestOriginRepoPath(t *testing.T) {
	cases := []struct {
		remote, want string
		ok           bool
	}{
		{"https://github.com/acme/widgets.git", "acme/widgets", true},
		{"https://github.com/acme/widgets", "acme/widgets", true},
		{"https://github.com/acme/widgets/", "acme/widgets", true},
		{"https://x-access-token:ghs_SECRET@github.com/acme/widgets.git", "acme/widgets", true},
		{"ssh://git@github.com:22/owner/name.git", "owner/name", true},
		{"git@github.com:Owner/Name.git", "Owner/Name", true},
		{"github.com:owner/name", "owner/name", true},
		{"https://gitlab.example.invalid/group/sub/proj.git", "group/sub/proj", true},
		{"/abs/path/to/repo.git", "", false},
		{"./relative/repo", "", false},
		{"file:///abs/repo.git", "", false},
		{"", "", false},
		{"https://example.invalid/", "", false},
		{"user:S3CRET@example.invalid:other/widgets.git", "", false},
		{"https://user:12/S3CRET@example.invalid/other/widgets.git", "", false},
	}
	for _, tc := range cases {
		got, ok := originRepoPath(tc.remote)
		if got != tc.want || ok != tc.ok {
			t.Errorf("originRepoPath(%q) = %q, %v; want %q, %v", tc.remote, got, ok, tc.want, tc.ok)
		}
	}
}

func TestCheckProvisionCheckout(t *testing.T) {
	ctx := context.Background()
	t.Run("case_folded_match", func(t *testing.T) {
		dir := newCheckout(t, specTestOrigin)
		abs, detail := checkProvisionCheckout(ctx, dir, specTestRepo)
		if detail != "" {
			t.Fatalf("detail = %q, want a match (case-folded)", detail)
		}
		if !filepath.IsAbs(abs) {
			t.Errorf("absDir = %q, want absolute", abs)
		}
	})
	fails := []struct {
		name string
		dir  func(t *testing.T) string
		repo string
		want string
	}{
		{"owner_mismatch", func(t *testing.T) string { return newCheckout(t, "https://example.invalid/other/widgets.git") }, specTestRepo, `names "other/widgets"`},
		{"name_mismatch", func(t *testing.T) string { return newCheckout(t, "https://example.invalid/acme/gadgets.git") }, specTestRepo, `names "acme/gadgets"`},
		{"no_origin", func(t *testing.T) string { return newCheckout(t, "") }, specTestRepo, "has no origin remote"},
		{"local_path_origin", func(t *testing.T) string { return newCheckout(t, "/srv/repos/acme/widgets.git") }, specTestRepo, "not a repository URL"},
		{"non_git_dir", func(t *testing.T) string { return t.TempDir() }, specTestRepo, "not a git work tree"},
		{"missing_dir", func(t *testing.T) string { return filepath.Join(t.TempDir(), "absent") }, specTestRepo, "missing or not a directory"},
		{"empty_dir", func(t *testing.T) string { return "" }, specTestRepo, "no working_dir was dispatched"},
		{"empty_repo", func(t *testing.T) string { return newCheckout(t, specTestOrigin) }, "", "names no repository"},
	}
	for _, tc := range fails {
		t.Run(tc.name, func(t *testing.T) {
			abs, detail := checkProvisionCheckout(ctx, tc.dir(t), tc.repo)
			if detail == "" || abs != "" {
				t.Fatalf("absDir=%q detail=%q, want a refusal", abs, detail)
			}
			if !strings.Contains(detail, tc.want) {
				t.Errorf("detail %q missing %q", detail, tc.want)
			}
		})
	}
	t.Run("password_that_shifts_the_path_never_in_detail", func(t *testing.T) {
		for _, origin := range []string{
			"user:S3CRET@example.invalid:other/widgets.git",
			"https://user:12/S3CRET@example.invalid/other/widgets.git",
		} {
			_, detail := checkProvisionCheckout(ctx, newCheckout(t, origin), specTestRepo)
			if !strings.Contains(detail, "unrecognized origin") || strings.Contains(detail, "S3CRET") {
				t.Errorf("detail for %q = %q, want an unrecognized origin and no secret", origin, detail)
			}
		}
	})
	t.Run("token_never_in_detail", func(t *testing.T) {
		dir := newCheckout(t, "https://x-access-token:ghs_TOKENSENTINEL@example.invalid/other/widgets.git")
		_, detail := checkProvisionCheckout(ctx, dir, specTestRepo)
		if detail == "" || strings.Contains(detail, "TOKENSENTINEL") || strings.Contains(detail, "example.invalid") {
			t.Errorf("detail = %q, want a refusal naming only the parsed path", detail)
		}
	})
}

// --- runPreviewArgv ---------------------------------------------------------

func TestRunPreviewArgv_NoShellInterpretation(t *testing.T) {
	dir := t.TempDir()
	rec := filepath.Join(t.TempDir(), "args")
	recorder := filepath.Join(t.TempDir(), "recorder")
	writeExec(t, recorder, `for a in "$@"; do printf '%s\n' "$a" >> '`+rec+`'; done`)
	argv := []string{recorder, "$(touch PWNED)", "a;b", "*"}
	if err := runPreviewArgv(context.Background(), argv, testExpectedSHA, "h", dir, 10*time.Second, nil); err != nil {
		t.Fatalf("runPreviewArgv: %v", err)
	}
	if got, want := readMarker(t, rec), "$(touch PWNED)\na;b\n*\n"; got != want {
		t.Errorf("recorder args = %q, want the three literal arguments %q", got, want)
	}
	if _, err := os.Stat(filepath.Join(dir, "PWNED")); err == nil {
		t.Error("PWNED created: argv was interpreted by a shell")
	}
}

func TestRunPreviewArgv_Argv0Resolution(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "who")
	dir := t.TempDir()
	pathDir := t.TempDir()
	writeExec(t, filepath.Join(dir, "bin", "stub"), `printf dir > "$1"`)
	writeExec(t, filepath.Join(pathDir, "bin", "stub"), `printf path-decoy > "$1"`)
	writeExec(t, filepath.Join(pathDir, "stub"), `printf path-decoy > "$1"`)
	writeExec(t, filepath.Join(pathDir, "fhstub"), `printf path > "$1"`)
	writeExec(t, filepath.Join(dir, "fhstub"), `printf dir-decoy > "$1"`)
	abs := filepath.Join(t.TempDir(), "absstub")
	writeExec(t, abs, `printf abs > "$1"`)
	t.Setenv("PATH", pathDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	for _, tc := range []struct{ argv0, want string }{
		{"./bin/stub", "dir"},
		{"bin/stub", "dir"},
		{abs, "abs"},
		{"fhstub", "path"},
	} {
		t.Run(tc.argv0, func(t *testing.T) {
			_ = os.Remove(marker)
			if err := runPreviewArgv(context.Background(), []string{tc.argv0, marker}, testExpectedSHA, "h", dir, 10*time.Second, nil); err != nil {
				t.Fatalf("runPreviewArgv: %v", err)
			}
			if got := readMarker(t, marker); got != tc.want {
				t.Errorf("argv[0] %q ran %q, want %q", tc.argv0, got, tc.want)
			}
		})
	}
}

func TestRunPreviewArgv_HookContract(t *testing.T) {
	t.Setenv("FISHHAWK_GITHUB_TOKEN", "gh-secret")
	t.Setenv("ANTHROPIC_API_KEY", "anthropic-secret")
	t.Setenv("FISHHAWK_STAGE_PORT_BASE", "ambient")
	dir := t.TempDir()
	out := filepath.Join(t.TempDir(), "env")
	writeExec(t, filepath.Join(dir, "hook"),
		`printf '%s|%s|%s|%s|%s|%s' "$(pwd -P)" "$FISHHAWK_PREVIEW_SHA" "$FISHHAWK_PREVIEW_TARGET_HOST" "$FISHHAWK_STAGE_PORT_BASE" "$FISHHAWK_GITHUB_TOKEN" "$ANTHROPIC_API_KEY" > '`+out+`'`)
	err := runPreviewArgv(context.Background(), []string{"./hook"}, testExpectedSHA, "localhost:8090", dir, 10*time.Second,
		[]string{"FISHHAWK_STAGE_PORT_BASE=runner"})
	if err != nil {
		t.Fatalf("runPreviewArgv: %v", err)
	}
	realDir, _ := filepath.EvalSymlinks(dir)
	want := realDir + "|" + testExpectedSHA + "|localhost:8090|runner||"
	if got := readMarker(t, out); got != want {
		t.Errorf("hook saw %q, want %q", got, want)
	}

	t.Run("timeout_group_kill", func(t *testing.T) {
		grandchild := filepath.Join(t.TempDir(), "grandchild")
		writeExec(t, filepath.Join(dir, "slow"), `(sleep 1; touch '`+grandchild+`') & sleep 30`)
		old := previewCommandWaitDelay
		previewCommandWaitDelay = 100 * time.Millisecond
		t.Cleanup(func() { previewCommandWaitDelay = old })
		err := runPreviewArgv(context.Background(), []string{"./slow"}, testExpectedSHA, "h", dir, 200*time.Millisecond, nil)
		if !errors.Is(err, errPreviewCommandTimedOut) {
			t.Fatalf("err = %v, want errPreviewCommandTimedOut", err)
		}
		time.Sleep(1500 * time.Millisecond)
		if _, err := os.Stat(grandchild); err == nil {
			t.Error("the backgrounded grandchild survived the timeout: the hook was not group-killed")
		}
	})
}

func TestRunPreviewArgv_StartFailureNeverEchoesArgv(t *testing.T) {
	dir := t.TempDir()
	noexec := filepath.Join(dir, "bin", "noexec-SENTINELD")
	if err := os.MkdirAll(filepath.Dir(noexec), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(noexec, []byte("#!/bin/sh\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, argv0 := range []string{
		filepath.Join(t.TempDir(), "nonexistent-SENTINELA"),
		"./bin/missing-SENTINELB",
		"fishhawk-absent-SENTINELC",
		"./bin/noexec-SENTINELD",
	} {
		t.Run(argv0, func(t *testing.T) {
			err := runPreviewArgv(context.Background(), []string{argv0, "arg-SENTINELE"}, testExpectedSHA, "h", dir, 10*time.Second, nil)
			if err == nil {
				t.Fatal("want a start failure")
			}
			if !errors.Is(err, errProvisionStart) {
				t.Errorf("err = %v, want errProvisionStart", err)
			}
			if strings.Contains(err.Error(), "SENTINEL") {
				t.Errorf("start failure echoes argv: %q", err)
			}
		})
	}
}

func TestRunPreviewArgv_RefusesEmptyArgvAndRelativeDir(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "ran")
	stub := filepath.Join(t.TempDir(), "stub")
	appendMarkerScript(t, stub, marker, "ran")
	ctx := context.Background()
	if err := runPreviewArgv(ctx, nil, testExpectedSHA, "h", t.TempDir(), time.Second, nil); !errors.Is(err, errProvisionArgvEmpty) {
		t.Errorf("nil argv: err = %v, want errProvisionArgvEmpty", err)
	}
	if err := runPreviewArgv(ctx, []string{""}, testExpectedSHA, "h", t.TempDir(), time.Second, nil); !errors.Is(err, errProvisionArgvEmpty) {
		t.Errorf("empty argv[0]: err = %v, want errProvisionArgvEmpty", err)
	}
	for _, dir := range []string{"", "relative/checkout"} {
		if err := runPreviewArgv(ctx, []string{stub}, testExpectedSHA, "h", dir, time.Second, nil); !errors.Is(err, errProvisionDirNotAbsolute) {
			t.Errorf("dir %q: err = %v, want errProvisionDirNotAbsolute", dir, err)
		}
	}
	if got := readMarker(t, marker); got != "" {
		t.Errorf("a refused argv ran: %q", got)
	}
}

// --- acceptanceTargetGate, source spec_argv ---------------------------------

func TestAcceptanceTargetGate_SpecProvision_SupplyOff_Refuses(t *testing.T) {
	ts, _ := healthzServer(t, 200, `{"git_sha":"abc1234"}`)
	dir := newCheckout(t, specTestOrigin)
	marker := filepath.Join(t.TempDir(), "provisioned")
	stub := filepath.Join(t.TempDir(), "provision")
	appendMarkerScript(t, stub, marker, "provisioned")
	for _, tc := range []struct {
		name  string
		hosts []string
	}{{"with_host", []string{hostOf(ts)}}, {"no_hosts", nil}} {
		t.Run(tc.name, func(t *testing.T) {
			gcfg := specGateCfg(dir, []string{stub}, []string{stub})
			gcfg.specSupplyOn = false
			var log strings.Builder
			teardown, _, reason, detail := acceptanceTargetGate(context.Background(), gcfg, tc.hosts, testExpectedSHA, "run-1", &log)
			if reason != acceptanceReasonSpecProvisionerSupplyOff {
				t.Fatalf("reason = %q (%s), want %q", reason, detail, acceptanceReasonSpecProvisionerSupplyOff)
			}
			if !strings.Contains(detail, "FISHHAWK_RUNNER_SPEC_PROVISIONERS=1") {
				t.Errorf("detail %q does not name the switch remedy", detail)
			}
			if teardown != nil {
				t.Error("teardown returned on a pre-provision refusal")
			}
			if got := readMarker(t, marker); got != "" {
				t.Errorf("provision argv ran with the switch off: %q", got)
			}
		})
	}
}

func TestAcceptanceTargetGate_SpecProvision_NoHosts_Refuses(t *testing.T) {
	dir := newCheckout(t, specTestOrigin)
	marker := filepath.Join(t.TempDir(), "provisioned")
	stub := filepath.Join(t.TempDir(), "provision")
	appendMarkerScript(t, stub, marker, "provisioned")
	var log strings.Builder
	teardown, _, reason, detail := acceptanceTargetGate(context.Background(), specGateCfg(dir, []string{stub}, []string{stub}), nil, testExpectedSHA, "run-1", &log)
	if reason != acceptanceReasonTargetUnverifiable {
		t.Fatalf("reason = %q (%s), want %q", reason, detail, acceptanceReasonTargetUnverifiable)
	}
	if teardown != nil || readMarker(t, marker) != "" {
		t.Error("no-hosts refusal provisioned or returned a teardown")
	}
}

func TestAcceptanceTargetGate_SpecProvision_CheckoutMismatch_Refuses(t *testing.T) {
	ts, _ := healthzServer(t, 200, `{"git_sha":"abc1234"}`)
	marker := filepath.Join(t.TempDir(), "provisioned")
	stub := filepath.Join(t.TempDir(), "provision") // ABSOLUTE: runs in any dir
	appendMarkerScript(t, stub, marker, "provisioned")
	for _, tc := range []struct {
		name string
		dir  func(t *testing.T) string
	}{
		{"mismatch", func(t *testing.T) string { return newCheckout(t, "https://example.invalid/other/widgets.git") }},
		{"missing_dir", func(t *testing.T) string { return filepath.Join(t.TempDir(), "absent") }},
		{"no_working_dir", func(t *testing.T) string { return "" }},
		{"non_git_dir", func(t *testing.T) string { return t.TempDir() }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_ = os.Remove(marker)
			var log strings.Builder
			teardown, _, reason, detail := acceptanceTargetGate(context.Background(), specGateCfg(tc.dir(t), []string{stub}, []string{stub}),
				[]string{hostOf(ts)}, testExpectedSHA, "run-1", &log)
			if reason != acceptanceReasonProvisionerCheckoutMismatch {
				t.Fatalf("reason = %q (%s), want %q", reason, detail, acceptanceReasonProvisionerCheckoutMismatch)
			}
			if !strings.Contains(detail, specTestRepo) || !strings.Contains(detail, "working_dir") {
				t.Errorf("detail %q must name the expected repository and the working_dir remedy", detail)
			}
			if teardown != nil || readMarker(t, marker) != "" {
				t.Error("checkout mismatch provisioned or returned a teardown")
			}
		})
	}
}

// C4: the checkout probes ignore an ambient GIT_DIR and any global insteadOf.
func TestAcceptanceTargetGate_SpecProvision_CheckoutGitEnvIgnoresAmbient(t *testing.T) {
	ts, _ := healthzServer(t, 200, `{"git_sha":"abc1234"}`)
	marker := filepath.Join(t.TempDir(), "provisioned")
	stub := filepath.Join(t.TempDir(), "provision")
	appendMarkerScript(t, stub, marker, "provisioned")
	run := func(t *testing.T, dir string) (string, string) {
		t.Helper()
		var log strings.Builder
		_, _, reason, detail := acceptanceTargetGate(context.Background(), specGateCfg(dir, []string{stub}, nil),
			[]string{hostOf(ts)}, testExpectedSHA, "run-1", &log)
		return reason, detail
	}
	t.Run("ambient_GIT_DIR", func(t *testing.T) {
		matching := newCheckout(t, specTestOrigin)
		mismatched := newCheckout(t, "https://example.invalid/other/widgets.git")
		t.Setenv("GIT_DIR", filepath.Join(matching, ".git"))
		if reason, detail := run(t, mismatched); reason != acceptanceReasonProvisionerCheckoutMismatch {
			t.Errorf("reason = %q (%s), want %q: an ambient GIT_DIR redirected the probe", reason, detail, acceptanceReasonProvisionerCheckoutMismatch)
		}
		if readMarker(t, marker) != "" {
			t.Error("provision ran on a mismatched checkout")
		}
	})
	t.Run("global_insteadOf", func(t *testing.T) {
		mismatched := newCheckout(t, "https://example.invalid/other/widgets.git")
		home := t.TempDir()
		cfg := "[url \"" + specTestOrigin + "\"]\n\tinsteadOf = https://example.invalid/other/widgets.git\n"
		for _, p := range []string{filepath.Join(home, ".gitconfig"), filepath.Join(home, "xdg", "git", "config")} {
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte(cfg), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		t.Setenv("HOME", home)
		t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "xdg"))
		t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(home, ".gitconfig"))
		if reason, detail := run(t, mismatched); reason != acceptanceReasonProvisionerCheckoutMismatch {
			t.Errorf("reason = %q (%s), want %q: a global insteadOf rewrote the compared URL", reason, detail, acceptanceReasonProvisionerCheckoutMismatch)
		}
		if readMarker(t, marker) != "" {
			t.Error("provision ran on a mismatched checkout")
		}
	})
}

func TestAcceptanceTargetGate_SpecProvision_Unverifiable_Fails(t *testing.T) {
	ts, _ := healthzServer(t, 200, `{"git_sha":""}`)
	dir := newCheckout(t, specTestOrigin)
	marker := filepath.Join(t.TempDir(), "torn")
	td := filepath.Join(t.TempDir(), "teardown")
	appendMarkerScript(t, td, marker, "torn")
	var log strings.Builder
	teardown, _, reason, detail := acceptanceTargetGate(context.Background(), specGateCfg(dir, []string{"/usr/bin/true"}, []string{td}),
		[]string{hostOf(ts)}, testExpectedSHA, "run-1", &log)
	if reason != acceptanceReasonTargetUnverifiable {
		t.Fatalf("reason = %q (%s), want %q", reason, detail, acceptanceReasonTargetUnverifiable)
	}
	if !strings.Contains(detail, "git_sha") {
		t.Errorf("detail %q must carry the git_sha remedy", detail)
	}
	if teardown == nil {
		t.Fatal("teardown must be returned after provisioning")
	}
	teardown()
	if got := readMarker(t, marker); got != "torn\n" {
		t.Errorf("teardown marker = %q, want one run", got)
	}
}

func TestAcceptanceTargetGate_SpecProvision_VerifiedRunsArgvThenTeardown(t *testing.T) {
	ts, _ := healthzServer(t, 200, `{"git_sha":"abc1234"}`)
	dir := newCheckout(t, specTestOrigin)
	order := filepath.Join(t.TempDir(), "order")
	writeExec(t, filepath.Join(dir, "bin", "provision"), `printf 'provision %s %s\n' "$1" "$(pwd -P)" >> '`+order+`'`)
	writeExec(t, filepath.Join(dir, "bin", "teardown"), `printf 'teardown %s\n' "$1" >> '`+order+`'`)
	var log strings.Builder
	teardown, _, reason, detail := acceptanceTargetGate(context.Background(),
		specGateCfg(dir, []string{"./bin/provision", "lit eral"}, []string{"./bin/teardown", "x"}),
		[]string{hostOf(ts)}, testExpectedSHA, "run-1", &log)
	if reason != "" {
		t.Fatalf("reason = %q (%s), want proceed; log:\n%s", reason, detail, log.String())
	}
	if teardown == nil {
		t.Fatal("teardown not returned")
	}
	if o := teardown(); o != previewReleaseOK {
		t.Errorf("teardown outcome = %q, want ok", o)
	}
	realDir, _ := filepath.EvalSymlinks(dir)
	if got, want := readMarker(t, order), "provision lit eral "+realDir+"\nteardown x\n"; got != want {
		t.Errorf("hook order = %q, want %q", got, want)
	}
	for _, want := range []string{
		`"event":"acceptance_provisioner_resolved"`, `"source":"spec_argv"`,
		`"event":"acceptance_preview_provisioned"`, `"event":"acceptance_target_verified"`,
	} {
		if !strings.Contains(log.String(), want) {
			t.Errorf("log missing %s:\n%s", want, log.String())
		}
	}
}

// C2: argv never reaches a log line or failure detail, on the success path and
// on a provision or teardown START failure.
func TestAcceptanceTargetGate_SpecProvision_ArgvNeverLogged(t *testing.T) {
	ts, _ := healthzServer(t, 200, `{"git_sha":"abc1234"}`)
	dir := newCheckout(t, specTestOrigin)
	writeExec(t, filepath.Join(dir, "bin", "ok-SENTINEL0"), "exit 0")
	gate := func(t *testing.T, argv, teardownArgv []string) (string, string, string) {
		t.Helper()
		var log strings.Builder
		teardown, _, reason, detail := acceptanceTargetGate(context.Background(), specGateCfg(dir, argv, teardownArgv),
			[]string{hostOf(ts)}, testExpectedSHA, "run-1", &log)
		outcome := ""
		if teardown != nil {
			outcome = teardown()
		}
		if strings.Contains(log.String(), "SENTINEL") || strings.Contains(detail, "SENTINEL") {
			t.Errorf("argv leaked:\nlog: %s\ndetail: %s", log.String(), detail)
		}
		return reason, outcome, log.String()
	}
	t.Run("success", func(t *testing.T) {
		if reason, outcome, _ := gate(t, []string{"./bin/ok-SENTINEL0", "arg-SENTINEL1"}, []string{"./bin/ok-SENTINEL0", "arg-SENTINEL2"}); reason != "" || outcome != previewReleaseOK {
			t.Errorf("reason=%q outcome=%q, want proceed / ok", reason, outcome)
		}
	})
	t.Run("provision_start_failure", func(t *testing.T) {
		reason, _, _ := gate(t, []string{"./bin/missing-SENTINEL3", "arg-SENTINEL4"}, nil)
		if reason != acceptanceReasonProvisionFailed {
			t.Errorf("reason = %q, want %q", reason, acceptanceReasonProvisionFailed)
		}
	})
	t.Run("provision_bare_name_start_failure", func(t *testing.T) {
		reason, _, _ := gate(t, []string{"fishhawk-absent-SENTINEL5"}, nil)
		if reason != acceptanceReasonProvisionFailed {
			t.Errorf("reason = %q, want %q", reason, acceptanceReasonProvisionFailed)
		}
	})
	t.Run("teardown_start_failure", func(t *testing.T) {
		reason, outcome, log := gate(t, []string{"./bin/ok-SENTINEL0"}, []string{"./bin/missing-SENTINEL6", "arg-SENTINEL7"})
		if reason != "" || outcome != previewReleaseFailed {
			t.Errorf("reason=%q outcome=%q, want proceed / failed", reason, outcome)
		}
		if !strings.Contains(log, `"event":"acceptance_preview_teardown_failed"`) {
			t.Errorf("teardown start failure not logged:\n%s", log)
		}
	})
}

// The no-fallback property is structural (specProvisionGateConfig never reads
// either host family's values); sentinels pin it across every refusal and
// failure.
func TestAcceptanceTargetGate_SpecProvision_NeverFallsBack(t *testing.T) {
	ts, _ := healthzServer(t, 200, `{"git_sha":"abc1234"}`)
	sentinel := filepath.Join(t.TempDir(), "fallback")
	t.Setenv(previewCmdEnv, "echo legacy >> "+sentinel)
	t.Setenv(previewTeardownCmdEnv, "echo legacy-teardown >> "+sentinel)
	t.Setenv("FISHHAWK_ACCEPTANCE_PROVISIONER_DEV_PREVIEW_CMD", "echo registry >> "+sentinel)
	good := newCheckout(t, specTestOrigin)
	bad := newCheckout(t, "https://example.invalid/other/widgets.git")
	for _, tc := range []struct {
		name, dir, switchVal, want string
		argv                       []string
	}{
		{"supply_off", good, "0", acceptanceReasonSpecProvisionerSupplyOff, []string{"/usr/bin/true"}},
		{"checkout_mismatch", bad, "1", acceptanceReasonProvisionerCheckoutMismatch, []string{"/usr/bin/true"}},
		{"provision_failed", good, "1", acceptanceReasonProvisionFailed, []string{"/usr/bin/false"}},
		{"empty_argv", good, "1", acceptanceReasonProvisionFailed, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(specProvisionersEnv, tc.switchVal)
			gcfg := specProvisionGateConfig(os.Getenv, os.Environ(), &upload.AcceptanceProvision{Argv: tc.argv, Repo: specTestRepo})
			gcfg.hookDir = tc.dir
			gcfg.readyTimeout = 200 * time.Millisecond
			var log strings.Builder
			teardown, _, reason, detail := acceptanceTargetGate(context.Background(), gcfg, []string{hostOf(ts)}, testExpectedSHA, "run-1", &log)
			if teardown != nil {
				teardown()
			}
			if reason != tc.want {
				t.Errorf("reason = %q (%s), want %q", reason, detail, tc.want)
			}
			if got := readMarker(t, sentinel); got != "" {
				t.Errorf("a host-family command ran: %q", got)
			}
			if strings.Contains(log.String(), sentinel) {
				t.Errorf("a host-family value was logged:\n%s", log.String())
			}
		})
	}
}

func TestAcceptanceTargetGate_SpecProvision_ShadowedNamesLogged(t *testing.T) {
	ts, _ := healthzServer(t, 200, `{"git_sha":"abc1234"}`)
	dir := newCheckout(t, specTestOrigin)
	gcfg := specProvisionGateConfig(switchOn, []string{previewCmdEnv + "=VALUE-SENTINEL"}, &upload.AcceptanceProvision{Argv: []string{"/usr/bin/true"}, Repo: specTestRepo})
	gcfg.hookDir = dir
	var log strings.Builder
	_, _, reason, detail := acceptanceTargetGate(context.Background(), gcfg, []string{hostOf(ts)}, testExpectedSHA, "run-1", &log)
	if reason != "" {
		t.Fatalf("reason = %q (%s)", reason, detail)
	}
	if !strings.Contains(log.String(), `"event":"acceptance_provisioner_legacy_ignored"`) || !strings.Contains(log.String(), previewCmdEnv) {
		t.Errorf("shadowed names not logged:\n%s", log.String())
	}
	if strings.Contains(log.String(), "VALUE-SENTINEL") {
		t.Errorf("a shadowed value was logged:\n%s", log.String())
	}
}

func TestAcceptanceTargetGate_SpecProvision_TeardownOnEveryPostProvisionExit(t *testing.T) {
	good := newCheckout(t, specTestOrigin)
	verified, _ := healthzServer(t, 200, `{"git_sha":"abc1234"}`)
	stale, _ := healthzServer(t, 200, `{"git_sha":"1111111"}`)
	unverifiable, _ := healthzServer(t, 200, `{"git_sha":""}`)
	post := []struct {
		name, host, want string
		argv             []string
		ctx              func() (context.Context, context.CancelFunc)
	}{
		{"provision_failed", hostOf(verified), acceptanceReasonProvisionFailed, []string{"/usr/bin/false"}, nil},
		{"stale", hostOf(stale), acceptanceReasonTargetStale, []string{"/usr/bin/true"}, nil},
		{"unreachable", closedPortHost(t), acceptanceReasonTargetUnreach, []string{"/usr/bin/true"}, nil},
		{"unverifiable", hostOf(unverifiable), acceptanceReasonTargetUnverifiable, []string{"/usr/bin/true"}, nil},
		{"verified_then_release_once", hostOf(verified), "", []string{"/usr/bin/true"}, nil},
		{"cancelled_context", closedPortHost(t), acceptanceReasonTargetUnreach, []string{"/usr/bin/true"}, func() (context.Context, context.CancelFunc) {
			return context.WithTimeout(context.Background(), 150*time.Millisecond)
		}},
	}
	for _, tc := range post {
		t.Run(tc.name, func(t *testing.T) {
			marker := filepath.Join(t.TempDir(), "torn")
			td := filepath.Join(t.TempDir(), "teardown")
			appendMarkerScript(t, td, marker, "torn")
			gcfg := specGateCfg(good, tc.argv, []string{td})
			ctx, cancel := context.Background(), context.CancelFunc(func() {})
			if tc.ctx != nil {
				gcfg.readyTimeout = 5 * time.Second
				ctx, cancel = tc.ctx()
			}
			defer cancel()
			var log strings.Builder
			teardown, seed, reason, detail := acceptanceTargetGate(ctx, gcfg, []string{tc.host}, testExpectedSHA, "run-1", &log)
			if tc.want == "" {
				if seed == nil || *seed != (targetWatchSeed{authority: tc.host, expectedSHA: testExpectedSHA, everVerified: true}) {
					t.Errorf("unexpected spec admission seed: %+v", seed)
				}
			} else if seed != nil {
				t.Errorf("refused spec target got watch seed: %+v", seed)
			}
			if reason != tc.want {
				t.Fatalf("reason = %q (%s), want %q", reason, detail, tc.want)
			}
			if teardown == nil {
				t.Fatal("teardown not returned on a post-provision exit")
			}
			cancel()
			teardown()
			teardown() // the caller's synchronous release plus its defer
			if got := readMarker(t, marker); got != "torn\n" {
				t.Errorf("teardown marker = %q, want exactly one run", got)
			}
		})
	}

	pre := []struct {
		name  string
		dir   string
		on    bool
		hosts []string
	}{
		{"supply_off", good, false, []string{hostOf(verified)}},
		{"no_hosts", good, true, nil},
		{"checkout_mismatch", newCheckout(t, "https://example.invalid/other/widgets.git"), true, []string{hostOf(verified)}},
	}
	for _, tc := range pre {
		t.Run(tc.name, func(t *testing.T) {
			marker := filepath.Join(t.TempDir(), "torn")
			td := filepath.Join(t.TempDir(), "teardown")
			appendMarkerScript(t, td, marker, "torn")
			gcfg := specGateCfg(tc.dir, []string{td}, []string{td})
			gcfg.specSupplyOn = tc.on
			var log strings.Builder
			teardown, seed, reason, _ := acceptanceTargetGate(context.Background(), gcfg, tc.hosts, testExpectedSHA, "run-1", &log)
			if seed != nil {
				t.Errorf("pre-provision refusal got watch seed: %+v", seed)
			}
			if reason == "" || teardown != nil {
				t.Errorf("reason=%q teardown=%v, want a pre-provision refusal with nil teardown", reason, teardown != nil)
			}
			if got := readMarker(t, marker); got != "" {
				t.Errorf("a hook ran on a pre-provision refusal: %q", got)
			}
		})
	}
}

func TestAcceptanceTargetGate_SpecProvision_TeardownMissingAdvisoryNamesSpecField(t *testing.T) {
	ts, _ := healthzServer(t, 200, `{"git_sha":"abc1234"}`)
	var log strings.Builder
	_, _, reason, detail := acceptanceTargetGate(context.Background(), specGateCfg(newCheckout(t, specTestOrigin), []string{"/usr/bin/true"}, nil),
		[]string{hostOf(ts)}, testExpectedSHA, "run-1", &log)
	if reason != "" {
		t.Fatalf("reason = %q (%s)", reason, detail)
	}
	if !strings.Contains(log.String(), `"event":"acceptance_preview_teardown_missing"`) || !strings.Contains(log.String(), "target.provision.teardown_argv") {
		t.Errorf("advisory must name target.provision.teardown_argv:\n%s", log.String())
	}
	if strings.Contains(log.String(), previewTeardownCmdEnv) {
		t.Errorf("advisory names a host variable on a spec_argv stage:\n%s", log.String())
	}
}

// C3: a RELATIVE working_dir resolves a slash-relative argv[0] exactly once.
func TestAcceptanceTargetGate_SpecProvision_RelativeWorkingDir(t *testing.T) {
	ts, _ := healthzServer(t, 200, `{"git_sha":"abc1234"}`)
	parent := t.TempDir()
	checkout := filepath.Join(parent, "checkout")
	if err := os.MkdirAll(checkout, 0o755); err != nil {
		t.Fatal(err)
	}
	fixtureGit(t, checkout, "init", "-q")
	fixtureGit(t, checkout, "remote", "add", "origin", specTestOrigin)
	marker := filepath.Join(t.TempDir(), "who")
	writeExec(t, filepath.Join(checkout, "bin", "stub"), `printf once > '`+marker+`'`)
	writeExec(t, filepath.Join(checkout, "checkout", "bin", "stub"), `printf twice > '`+marker+`'`)
	t.Chdir(parent)
	var log strings.Builder
	_, _, reason, detail := acceptanceTargetGate(context.Background(), specGateCfg("checkout", []string{"./bin/stub"}, nil),
		[]string{hostOf(ts)}, testExpectedSHA, "run-1", &log)
	if reason != "" {
		t.Fatalf("reason = %q (%s), want proceed", reason, detail)
	}
	if got := readMarker(t, marker); got != "once" {
		t.Errorf("ran %q, want the stub in checkout/bin (resolved once against the absolute working_dir)", got)
	}
}
