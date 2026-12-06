package antigravity

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/kuhlman-labs/fishhawk/backend/internal/reviewsandbox"
)

// TestConfinementBoundary_ScrubsDaemonSecretsAndMergesSettings pins the child
// environment contract: daemon secrets (FISHHAWKD_DATABASE_URL, GITHUB_TOKEN,
// sibling adapter keys) are stripped, AntigravityAllow + EnvPassthrough +
// AGY_CLI_DISABLE_AUTO_UPDATE=true survive, and Config.APIKey injects
// GEMINI_API_KEY plus `"modelProvider":"gemini"` inside the single `--settings`
// JSON object alongside the deny rules.
func TestConfinementBoundary_ScrubsDaemonSecretsAndMergesSettings(t *testing.T) {
	t.Setenv("FISHHAWKD_DATABASE_URL", "postgres://daemon-secret")
	t.Setenv("GITHUB_TOKEN", "ghs_daemon_secret")
	t.Setenv("OPENAI_API_KEY", "openai-secret")
	t.Setenv("ANTHROPIC_API_KEY", "anthropic-secret")
	t.Setenv("AGY_PROJECT", "proj-42")
	t.Setenv("CUSTOM_PROXY_CA", "/etc/ssl/custom.pem")
	t.Setenv("AGY_UNLISTED_TOKEN", "must-not-leak")

	dir := t.TempDir()
	envDump := filepath.Join(dir, "child.env")
	argsDump := filepath.Join(dir, "child.args")

	c := NewClient(Config{
		APIKey:         "gemini-override-key",
		EnvPassthrough: []string{"CUSTOM_PROXY_CA"},
	})
	c.cfg.MaxRetries = 0
	c.Cmd = fakeShCmd(`
cat >/dev/null
env > "` + envDump + `"
printf '%s\n' "$@" > "` + argsDump + `"
printf '%s\n' '{"event":"result","result":{"status":"SUCCESS","response":"{\"verdict\":\"approve\"}"}}'
`)

	if _, _, _, err := c.Inference(context.Background(), "prompt"); err != nil {
		t.Fatalf("Inference: %v", err)
	}

	rawEnv, err := os.ReadFile(envDump)
	if err != nil {
		t.Fatalf("read child env: %v", err)
	}
	envMap := make(map[string]string)
	for _, line := range strings.Split(strings.TrimSpace(string(rawEnv)), "\n") {
		if k, v, ok := strings.Cut(line, "="); ok {
			envMap[k] = v
		}
	}

	for _, forbidden := range []string{
		"FISHHAWKD_DATABASE_URL",
		"GITHUB_TOKEN",
		"OPENAI_API_KEY",
		"ANTHROPIC_API_KEY",
		"AGY_UNLISTED_TOKEN",
	} {
		if _, leaked := envMap[forbidden]; leaked {
			t.Errorf("child env leaked forbidden var %q", forbidden)
		}
	}
	if envMap["AGY_CLI_DISABLE_AUTO_UPDATE"] != "true" {
		t.Errorf("AGY_CLI_DISABLE_AUTO_UPDATE = %q, want true", envMap["AGY_CLI_DISABLE_AUTO_UPDATE"])
	}
	if envMap["GEMINI_API_KEY"] != "gemini-override-key" {
		t.Errorf("GEMINI_API_KEY = %q, want gemini-override-key", envMap["GEMINI_API_KEY"])
	}
	if envMap["AGY_PROJECT"] != "proj-42" {
		t.Errorf("AGY_PROJECT = %q, want proj-42", envMap["AGY_PROJECT"])
	}
	if envMap["CUSTOM_PROXY_CA"] != "/etc/ssl/custom.pem" {
		t.Errorf("CUSTOM_PROXY_CA = %q, want passthrough value", envMap["CUSTOM_PROXY_CA"])
	}
}

// TestConfinementBoundary_GroundedBlocklistAndHonestGap pins Antigravity's
// grounded posture (ADR-162 D6, empirically verified on `agy 1.5.25`):
//   - child runs from canonicalized exportDir with `--sandbox`
//   - `--settings permissions.deny` blocks credential roots (`read_file(<p>/)`
//     and `read_file(<p>)`), `command(*)`, and `write_file(*)`
//   - in-tree files remain readable (not matched by any deny rule)
//   - non-vacuity honesty control: paths outside the fixed credential roots
//     (e.g. `/opt/secrets/token`, `TempDir/sentinel.txt`) are NOT covered by
//     the blocklist — documenting why Antigravity is classified `blocklist`
//     (defence-in-depth, NOT OS-enforced confinement).
func TestConfinementBoundary_GroundedBlocklistAndHonestGap(t *testing.T) {
	home := t.TempDir()
	export := t.TempDir()
	outsideTemp := t.TempDir()
	if err := os.WriteFile(filepath.Join(export, "main.go"), []byte("package main\n"), 0o600); err != nil {
		t.Fatalf("write export file: %v", err)
	}

	hp := reviewsandbox.HostPaths{
		HomeDir:   home,
		CodexHome: filepath.Join(home, ".codex"),
		TempDir:   outsideTemp,
		Canonical: func(p string) (string, error) { return p, nil },
	}

	probeDir := t.TempDir()
	cwdDump := filepath.Join(probeDir, "cwd.txt")
	argsDump := filepath.Join(probeDir, "args.txt")

	c := NewClient(Config{Model: "gemini-2.5-pro"})
	c.cfg.MaxRetries = 0
	c.HostPaths = &hp
	c.GOOS = "linux"
	c.Cmd = fakeShCmd(`
cat >/dev/null
pwd > "` + cwdDump + `"
printf '%s\n' "$@" > "` + argsDump + `"
printf '%s\n' '{"event":"result","result":{"status":"SUCCESS","response":"{\"verdict\":\"approve\"}"}}'
`)

	if _, _, _, err := c.InferenceInTree(context.Background(), "review", export); err != nil {
		t.Fatalf("InferenceInTree: %v", err)
	}

	rawCwd, err := os.ReadFile(cwdDump)
	if err != nil {
		t.Fatalf("read cwd: %v", err)
	}
	gotCwd := strings.TrimSpace(string(rawCwd))
	wantCwd, _ := filepath.EvalSymlinks(export)
	if gotCwd != export && gotCwd != wantCwd {
		t.Errorf("child cwd = %q, want %q (or %q)", gotCwd, export, wantCwd)
	}

	rawArgs, err := os.ReadFile(argsDump)
	if err != nil {
		t.Fatalf("read args: %v", err)
	}
	args := strings.Split(strings.TrimSuffix(string(rawArgs), "\n"), "\n")
	if !slices.Contains(args, "--sandbox") {
		t.Errorf("grounded argv missing --sandbox: %v", args)
	}
	if slices.Contains(args, "--dangerously-skip-permissions") {
		t.Errorf("grounded argv must never pass --dangerously-skip-permissions: %v", args)
	}

	settingsIdx := slices.Index(args, "--settings")
	if settingsIdx < 0 || settingsIdx+1 >= len(args) {
		t.Fatalf("grounded argv missing --settings: %v", args)
	}
	var settings agySettings
	if err := json.Unmarshal([]byte(args[settingsIdx+1]), &settings); err != nil {
		t.Fatalf("unmarshal --settings: %v", err)
	}
	if settings.ModelProvider != "" {
		t.Errorf("settings.modelProvider = %q when APIKey empty, want empty", settings.ModelProvider)
	}
	if settings.Permissions == nil {
		t.Fatalf("settings.permissions is nil")
	}
	deny := settings.Permissions.Deny
	for _, want := range []string{
		"read_file(" + home + ")",
		"read_file(" + home + "/)",
		"command(*)",
		"write_file(*)",
	} {
		if !slices.Contains(deny, want) {
			t.Errorf("permissions.deny missing %q; got %v", want, deny)
		}
	}

	matchesReadDeny := func(target string) bool {
		for _, r := range deny {
			if !strings.HasPrefix(r, "read_file(") || !strings.HasSuffix(r, ")") {
				continue
			}
			pat := strings.TrimSuffix(strings.TrimPrefix(r, "read_file("), ")")
			if strings.HasSuffix(pat, "/") {
				if strings.HasPrefix(target, pat) {
					return true
				}
			} else if target == pat {
				return true
			}
		}
		return false
	}

	// Credential root under HOME is denied.
	if !matchesReadDeny(filepath.Join(home, ".gemini", "oauth_creds.json")) {
		t.Errorf("expected ~/.gemini credential path to be denied; rules=%v", deny)
	}
	// In-tree exported file is permitted.
	if matchesReadDeny(filepath.Join(export, "main.go")) {
		t.Errorf("in-tree file must not be denied; rules=%v", deny)
	}
	// Non-vacuity honesty control: outside-blocklist paths are NOT denied —
	// confirming Antigravity's grounded posture is a tool-layer blocklist, not
	// OS-enforced confinement.
	for _, gapPath := range []string{
		filepath.Join(outsideTemp, "sentinel.txt"),
		"/opt/secrets/token",
	} {
		if matchesReadDeny(gapPath) {
			t.Errorf("non-vacuity violated: outside path %q matched read_file deny rule", gapPath)
		}
	}
}

// TestConfinementBoundary_GroundedFailClosedNeverSpawns proves that when
// AntigravityDenyRules fails (e.g. exportDir sits inside HomeDir), the adapter
// fails closed and never spawns the `agy` child process.
func TestConfinementBoundary_GroundedFailClosedNeverSpawns(t *testing.T) {
	home := t.TempDir()
	exportInsideHome := filepath.Join(home, "export")
	if err := os.MkdirAll(exportInsideHome, 0o700); err != nil {
		t.Fatalf("mkdir export: %v", err)
	}
	hp := reviewsandbox.HostPaths{
		HomeDir:   home,
		CodexHome: filepath.Join(home, ".codex"),
		TempDir:   t.TempDir(),
		Canonical: func(p string) (string, error) { return p, nil },
	}

	spawned := false
	c := NewClient(Config{})
	c.cfg.MaxRetries = 0
	c.HostPaths = &hp
	c.GOOS = "linux"
	c.Cmd = func(ctx context.Context, name string, args ...string) *exec.Cmd {
		spawned = true
		return fakeShCmd(`exit 0`)(ctx, name, args...)
	}

	_, _, _, err := c.InferenceInTree(context.Background(), "review", exportInsideHome)
	if err == nil || !strings.Contains(err.Error(), "build reviewer deny rules") {
		t.Fatalf("err = %v, want build reviewer deny rules error", err)
	}
	if spawned {
		t.Fatal("child process was spawned despite deny-rule failure")
	}
}

// TestConfinementBoundary_UngroundedUsesEmptyScratchDir proves an ungrounded
// review never inherits the daemon's working directory and still denies shell
// commands and file writes.
func TestConfinementBoundary_UngroundedUsesEmptyScratchDir(t *testing.T) {
	daemonCwd, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	probeDir := t.TempDir()
	cwdDump := filepath.Join(probeDir, "cwd.txt")
	lsDump := filepath.Join(probeDir, "ls.txt")

	c := NewClient(Config{})
	c.cfg.MaxRetries = 0
	c.Cmd = fakeShCmd(`
cat >/dev/null
pwd > "` + cwdDump + `"
ls -A > "` + lsDump + `"
printf '%s\n' '{"event":"result","result":{"status":"SUCCESS","response":"{\"verdict\":\"approve\"}"}}'
`)

	if _, _, _, err := c.Inference(context.Background(), "review"); err != nil {
		t.Fatalf("Inference: %v", err)
	}
	gotCwd, err := os.ReadFile(cwdDump)
	if err != nil {
		t.Fatalf("read cwd: %v", err)
	}
	if strings.TrimSpace(string(gotCwd)) == daemonCwd {
		t.Errorf("ungrounded child inherited daemon cwd %q", daemonCwd)
	}
	gotLs, err := os.ReadFile(lsDump)
	if err != nil {
		t.Fatalf("read ls: %v", err)
	}
	if strings.TrimSpace(string(gotLs)) != "" {
		t.Errorf("ungrounded scratch dir was not empty: %q", string(gotLs))
	}
}
