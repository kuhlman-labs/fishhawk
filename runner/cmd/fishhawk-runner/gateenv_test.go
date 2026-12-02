package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/kuhlman-labs/fishhawk/runner/internal/agent"
	"github.com/kuhlman-labs/fishhawk/runner/internal/gateiso"
)

// TestSanitizeEnv_StripsSecretsKeepsToolchain feeds sanitizeEnv a base slice
// carrying each known runner secret alongside the allow-listed system/toolchain
// vars and asserts every secret is dropped while every allow-listed key
// survives with its value intact.
func TestSanitizeEnv_StripsSecretsKeepsToolchain(t *testing.T) {
	base := []string{
		// Secrets — must all be stripped.
		"FISHHAWK_GITHUB_TOKEN=ghs_secret",
		"FISHHAWK_GITLAB_TOKEN=glpat_secret",
		"GITHUB_TOKEN=gh_secret",
		"GH_TOKEN=gh_secret2",
		"ANTHROPIC_API_KEY=sk-ant-secret",
		"OPENAI_API_KEY=sk-oai-secret",
		"FISHHAWK_API_TOKEN=mcp-secret",
		// Allow-listed — must survive.
		"PATH=/usr/bin:/bin",
		"HOME=/home/runner",
		"GOCACHE=/tmp/gocache",
		"GOMODCACHE=/tmp/gomodcache",
	}
	got := sanitizeEnv(base)
	gotMap := envSliceToMap(t, got)

	for _, secret := range []string{
		"FISHHAWK_GITHUB_TOKEN", "FISHHAWK_GITLAB_TOKEN", "GITHUB_TOKEN", "GH_TOKEN",
		"ANTHROPIC_API_KEY", "OPENAI_API_KEY", "FISHHAWK_API_TOKEN",
	} {
		if _, present := gotMap[secret]; present {
			t.Errorf("secret %s must be stripped, but it survived", secret)
		}
	}
	want := map[string]string{
		"PATH":       "/usr/bin:/bin",
		"HOME":       "/home/runner",
		"GOCACHE":    "/tmp/gocache",
		"GOMODCACHE": "/tmp/gomodcache",
	}
	for k, v := range want {
		if gotMap[k] != v {
			t.Errorf("allow-listed %s = %q, want %q", k, gotMap[k], v)
		}
	}
}

// TestSanitizeEnv_EdgeCases covers the parser/allow-list edge cases: a
// malformed entry with no '=', an empty key, an empty value, an LC_* prefix
// match, a GO-prefixed var (GOFLAGS), and a non-allow-listed innocuous var
// (AWS_REGION) that must be dropped despite carrying no secret.
func TestSanitizeEnv_EdgeCases(t *testing.T) {
	base := []string{
		"MALFORMED_NO_EQUALS",  // no '=' — dropped
		"=novalue",             // empty key — dropped
		"TZ=",                  // allow-listed key, empty value — kept
		"LC_ALL=en_US.UTF-8",   // LC_* prefix — kept
		"GOFLAGS=-mod=mod",     // GO* prefix, value contains '=' — kept whole
		"AWS_REGION=us-east-1", // not allow-listed, not secret — dropped
	}
	got := sanitizeEnv(base)
	gotMap := envSliceToMap(t, got)

	for _, dropped := range []string{"MALFORMED_NO_EQUALS", "", "AWS_REGION"} {
		if _, present := gotMap[dropped]; present {
			t.Errorf("%q should have been dropped, but survived", dropped)
		}
	}
	if v, present := gotMap["TZ"]; !present || v != "" {
		t.Errorf("TZ should survive with empty value, got present=%v value=%q", present, v)
	}
	if gotMap["LC_ALL"] != "en_US.UTF-8" {
		t.Errorf("LC_ALL = %q, want en_US.UTF-8", gotMap["LC_ALL"])
	}
	// GOFLAGS value contains a '=' — the parser must split on the FIRST '='
	// only, preserving the full value.
	if gotMap["GOFLAGS"] != "-mod=mod" {
		t.Errorf("GOFLAGS = %q, want -mod=mod (split on first '=' only)", gotMap["GOFLAGS"])
	}
}

// TestSanitizeEnv_RedactsGoproxyUserinfo asserts that embedded URL userinfo is
// stripped from credentialed GO* values (notably GOPROXY) before they reach
// gate code, while non-credentialed forms (off, direct, bare host, no-userinfo
// URL) and the proxy host/path survive byte-identical.
func TestSanitizeEnv_RedactsGoproxyUserinfo(t *testing.T) {
	base := []string{
		// Single credentialed proxy — userinfo redacted, host/path kept.
		"GOPROXY=https://user:tok@proxy.example.com",
		// Comma-separated list — each credentialed entry redacted, the
		// uncredentialed 'direct' fall-through untouched, order/separators kept.
		"GOSUMDB=https://u:p@sum.example.com,direct",
		// '|'-separated list — same, with the alternate separator preserved.
		"GONOSUMCHECK=https://a:b@one.example.com|https://two.example.com",
		// No userinfo — must be byte-identical.
		"GOPRIVATE=https://proxy.example.com/path",
		// Non-URL GO* forms — must be byte-identical.
		"GO111MODULE=on",
		"GOFLAGS=-mod=mod",
		// Allow-listed non-GO var — never run through the transform.
		"PATH=/usr/bin:/bin",
	}
	got := sanitizeEnv(base)
	gotMap := envSliceToMap(t, got)

	want := map[string]string{
		"GOPROXY":      "https://proxy.example.com",
		"GOSUMDB":      "https://sum.example.com,direct",
		"GONOSUMCHECK": "https://one.example.com|https://two.example.com",
		"GOPRIVATE":    "https://proxy.example.com/path",
		"GO111MODULE":  "on",
		"GOFLAGS":      "-mod=mod",
		"PATH":         "/usr/bin:/bin",
	}
	for k, v := range want {
		if gotMap[k] != v {
			t.Errorf("%s = %q, want %q", k, gotMap[k], v)
		}
	}
}

// TestSanitizeEnv_RedactsMixedSeparatorGoproxy exercises a GOPROXY list that
// mixes both fall-through separators (',' and '|') alongside a bare 'direct'
// entry: each credentialed entry must be redacted, the uncredentialed/'direct'
// entries untouched, and BOTH separators plus the entry order preserved exactly.
func TestSanitizeEnv_RedactsMixedSeparatorGoproxy(t *testing.T) {
	const in = "GOPROXY=https://u:p@a.example.com,https://b.example.com|direct"
	const want = "https://a.example.com,https://b.example.com|direct"

	got := sanitizeEnv([]string{in})
	gotMap := envSliceToMap(t, got)
	if gotMap["GOPROXY"] != want {
		t.Errorf("GOPROXY = %q, want %q", gotMap["GOPROXY"], want)
	}
}

// TestSanitizeEnv_PinsGitConfigNeutralization is the DONE-MEANS behavioral test
// for the git-config pin (#3102): sanitizeEnv must emit GIT_CONFIG_GLOBAL and
// GIT_CONFIG_SYSTEM at /dev/null so a gate child's temp-repo `git commit` cannot
// inherit the operator's global commit.gpgsign. One assertion per named mode:
// (a) both keys present at /dev/null when the base has NEITHER; (b) an inherited
// hostile value is REPLACED, not honoured; (c) exactly ONE entry per key in both
// cases, so no duplicate the platform's undocumented Cmd.Env dedup could resolve
// to the ambient value; (d) the pins do not displace PATH/HOME/Go-toolchain vars.
func TestSanitizeEnv_PinsGitConfigNeutralization(t *testing.T) {
	// (a) neither key inherited — both pinned to /dev/null.
	absent := []string{"PATH=/usr/bin:/bin", "HOME=/home/runner", "GOCACHE=/tmp/gocache"}
	gotAbsent := sanitizeEnv(absent)
	mapAbsent := envSliceToMap(t, gotAbsent)
	for _, k := range []string{"GIT_CONFIG_GLOBAL", "GIT_CONFIG_SYSTEM"} {
		if mapAbsent[k] != "/dev/null" {
			t.Errorf("(a) %s = %q, want /dev/null", k, mapAbsent[k])
		}
		if n := countKey(gotAbsent, k); n != 1 {
			t.Errorf("(a/c) expected exactly 1 %s entry, got %d in %v", k, n, gotAbsent)
		}
	}
	// (d) the pins do not displace the allow-listed essentials.
	for k, v := range map[string]string{"PATH": "/usr/bin:/bin", "HOME": "/home/runner", "GOCACHE": "/tmp/gocache"} {
		if mapAbsent[k] != v {
			t.Errorf("(d) allow-listed %s = %q, want %q", k, mapAbsent[k], v)
		}
	}

	// (b) inherited hostile values — replaced, not honoured, still one entry each.
	hostile := []string{
		"GIT_CONFIG_GLOBAL=/home/op/.gitconfig",
		"GIT_CONFIG_SYSTEM=/etc/gitconfig",
		"PATH=/usr/bin:/bin",
	}
	gotHostile := sanitizeEnv(hostile)
	mapHostile := envSliceToMap(t, gotHostile)
	for _, k := range []string{"GIT_CONFIG_GLOBAL", "GIT_CONFIG_SYSTEM"} {
		if mapHostile[k] != "/dev/null" {
			t.Errorf("(b) inherited %s = %q, want it replaced by /dev/null", k, mapHostile[k])
		}
		if n := countKey(gotHostile, k); n != 1 {
			t.Errorf("(b/c) expected exactly 1 %s entry after replacing inherited, got %d in %v", k, n, gotHostile)
		}
	}
}

// TestRunBoundedGateCommand_ChildSeesNeutralizedGitConfig observes the REAL child
// process env, not the sanitizer's return value (binding condition test): it
// seeds a hostile GIT_CONFIG_GLOBAL/GIT_CONFIG_SYSTEM into the runner process via
// t.Setenv, drives runBoundedGateCommand — which assigns
// withIsolatedLintCache(sanitizedGateEnv(), …) to cmd.Env and spawns `sh -c` — and
// asserts the child observes /dev/null for both AND still has PATH. Unwiring the
// sanitized slice from the exec.Cmd.Env, not just breaking the sanitizer, turns
// this red.
func TestRunBoundedGateCommand_ChildSeesNeutralizedGitConfig(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", "/home/op/.gitconfig")
	t.Setenv("GIT_CONFIG_SYSTEM", "/etc/gitconfig")

	dir := t.TempDir()
	lintCache := t.TempDir()
	const command = `echo "global=[$GIT_CONFIG_GLOBAL] system=[$GIT_CONFIG_SYSTEM] path=[${PATH:+set}]"`

	output, exitCode := runBoundedGateCommand(context.Background(), command, dir, lintCache, 30*time.Second)
	if exitCode != 0 {
		t.Fatalf("gate command exited %d; output: %s", exitCode, output)
	}
	if !strings.Contains(output, "global=[/dev/null] system=[/dev/null] path=[set]") {
		t.Errorf("output = %q, want both git-config vars pinned to /dev/null AND PATH still set", output)
	}
}

// TestSanitizedGateEnv_StripsLiveSecret is a thin check that the public
// entrypoint reads the live process env and drops a planted secret while
// keeping PATH.
func TestSanitizedGateEnv_StripsLiveSecret(t *testing.T) {
	t.Setenv("FISHHAWK_GITHUB_TOKEN", "leak-canary")
	got := sanitizedGateEnv()
	for _, kv := range got {
		if strings.HasPrefix(kv, "FISHHAWK_GITHUB_TOKEN=") {
			t.Fatalf("sanitizedGateEnv leaked the secret: %q", kv)
		}
	}
	if os.Getenv("PATH") != "" {
		var sawPath bool
		for _, kv := range got {
			if strings.HasPrefix(kv, "PATH=") {
				sawPath = true
				break
			}
		}
		if !sawPath {
			t.Error("sanitizedGateEnv dropped PATH, which must be preserved")
		}
	}
}

// TestWithIsolatedLintCache pins the pure helper that forces
// GOLANGCI_LINT_CACHE to a per-invocation dir: a base env without the var gains
// exactly one entry equal to the override; an inherited GOLANGCI_LINT_CACHE is
// dropped and replaced (a single entry, never a duplicate the platform might
// resolve to the ambient value); unrelated entries are preserved untouched.
func TestWithIsolatedLintCache(t *testing.T) {
	const override = "/tmp/iso-lint-cache"

	// (a) No inherited GOLANGCI_LINT_CACHE — exactly one entry is appended.
	base := []string{"PATH=/usr/bin:/bin", "HOME=/home/runner"}
	got := withIsolatedLintCache(base, override)
	if n := countKey(got, "GOLANGCI_LINT_CACHE"); n != 1 {
		t.Errorf("expected exactly 1 GOLANGCI_LINT_CACHE entry, got %d in %v", n, got)
	}
	gotMap := envSliceToMap(t, got)
	if gotMap["GOLANGCI_LINT_CACHE"] != override {
		t.Errorf("GOLANGCI_LINT_CACHE = %q, want %q", gotMap["GOLANGCI_LINT_CACHE"], override)
	}

	// (b) Inherited GOLANGCI_LINT_CACHE=/shared — dropped and replaced by the
	// override, leaving a single entry (no ambient value can win).
	inherited := []string{"PATH=/usr/bin:/bin", "GOLANGCI_LINT_CACHE=/shared", "HOME=/home/runner"}
	got = withIsolatedLintCache(inherited, override)
	if n := countKey(got, "GOLANGCI_LINT_CACHE"); n != 1 {
		t.Errorf("expected exactly 1 GOLANGCI_LINT_CACHE entry after replacing inherited, got %d in %v", n, got)
	}
	gotMap = envSliceToMap(t, got)
	if gotMap["GOLANGCI_LINT_CACHE"] != override {
		t.Errorf("inherited GOLANGCI_LINT_CACHE not overridden: = %q, want %q", gotMap["GOLANGCI_LINT_CACHE"], override)
	}

	// (c) Unrelated entries survive with their values intact.
	for k, v := range map[string]string{"PATH": "/usr/bin:/bin", "HOME": "/home/runner"} {
		if gotMap[k] != v {
			t.Errorf("unrelated %s = %q, want %q", k, gotMap[k], v)
		}
	}
}

// --- #2504: GOOGLE_* no longer rides the bare "GO" allow-prefix --------------

// TestGateEnvAllowed_RejectsGoogleCredentialKeys is the DIRECT counterfactual
// vehicle for control 1 (the narrowed allow rule). gateEnvAllowed does not
// consult the denylist, so restoring "GO" to gateEnvAllowPrefix turns this red
// on its own — the layered GOOGLE_ deny cannot mask an allow-list regression.
func TestGateEnvAllowed_RejectsGoogleCredentialKeys(t *testing.T) {
	for _, k := range []string{"GOOGLE_API_KEY", "GOOGLE_APPLICATION_CREDENTIALS", "GOOGLE_CLOUD_PROJECT"} {
		if gateEnvAllowed(k) {
			t.Errorf("gateEnvAllowed(%q) = true, want false — the allow-list must not admit Google credential keys", k)
		}
	}
}

// TestGateEnvDenied_GooglePrefix is the DIRECT counterfactual vehicle for
// control 2 (the GOOGLE_ deny prefix). Deleting the "GOOGLE_" entry from
// gateEnvDenyPrefix turns this red on its own while the narrowed allow-list
// still stands. It also asserts every existing exact denylist key stays denied
// and that a legitimate toolchain var (GOPATH) is NOT swept up by the prefix.
func TestGateEnvDenied_GooglePrefix(t *testing.T) {
	for _, k := range []string{"GOOGLE_API_KEY", "GOOGLE_APPLICATION_CREDENTIALS", "GOOGLE_ANYTHING"} {
		if !gateEnvDenied(k) {
			t.Errorf("gateEnvDenied(%q) = false, want true", k)
		}
	}
	for k := range gateEnvDeny {
		if !gateEnvDenied(k) {
			t.Errorf("existing denylist key %q is no longer denied", k)
		}
	}
	if gateEnvDenied("GOPATH") {
		t.Error("gateEnvDenied(GOPATH) = true, want false — a legitimate toolchain var must not be denied")
	}
}

// TestSanitizeEnv_DropsGoogleCredentials is the end-to-end pin over sanitizeEnv:
// both Google credential keys are dropped while PATH and the toolchain vars
// survive with their values intact.
func TestSanitizeEnv_DropsGoogleCredentials(t *testing.T) {
	base := []string{
		"GOOGLE_API_KEY=leak-api",
		"GOOGLE_APPLICATION_CREDENTIALS=/path/creds.json",
		"PATH=/usr/bin:/bin",
		"GOPATH=/home/runner/go",
		"GOPROXY=https://proxy.example.com",
	}
	got := sanitizeEnv(base)
	gotMap := envSliceToMap(t, got)
	for _, k := range []string{"GOOGLE_API_KEY", "GOOGLE_APPLICATION_CREDENTIALS"} {
		if _, present := gotMap[k]; present {
			t.Errorf("%s survived sanitizeEnv, want it dropped", k)
		}
	}
	for k, v := range map[string]string{
		"PATH":    "/usr/bin:/bin",
		"GOPATH":  "/home/runner/go",
		"GOPROXY": "https://proxy.example.com",
	} {
		if gotMap[k] != v {
			t.Errorf("%s = %q, want %q", k, gotMap[k], v)
		}
	}
}

// TestGateEnvAllowsGoToolchainVars is the OVER-NARROWING guard: every name in
// gateEnvAllowGo must survive sanitizeEnv with its value byte-intact, so an
// over-narrow set (a legitimate toolchain var dropped) red-lines here rather
// than surfacing later as an infra-shaped gate failure.
func TestGateEnvAllowsGoToolchainVars(t *testing.T) {
	for key := range gateEnvAllowGo {
		val := "value-for-" + key
		got := sanitizeEnv([]string{key + "=" + val})
		gotMap := envSliceToMap(t, got)
		if gotMap[key] != val {
			t.Errorf("Go toolchain var %s = %q, want %q — sanitizeEnv dropped or altered an allow-listed name", key, gotMap[key], val)
		}
	}
}

// TestSanitizedGateEnv_StripsLiveGoogleCredential seeds GOOGLE_API_KEY into the
// live process env and asserts sanitizedGateEnv() drops it while keeping PATH.
func TestSanitizedGateEnv_StripsLiveGoogleCredential(t *testing.T) {
	t.Setenv("GOOGLE_API_KEY", "live-google-leak-canary")
	got := sanitizedGateEnv()
	for _, kv := range got {
		if strings.HasPrefix(kv, "GOOGLE_API_KEY=") {
			t.Fatalf("sanitizedGateEnv leaked GOOGLE_API_KEY: %q", kv)
		}
	}
	if os.Getenv("PATH") != "" {
		sawPath := false
		for _, kv := range got {
			if strings.HasPrefix(kv, "PATH=") {
				sawPath = true
				break
			}
		}
		if !sawPath {
			t.Error("sanitizedGateEnv dropped PATH, which must be preserved")
		}
	}
}

// TestRunBoundedGateCommand_ChildDoesNotInheritGoogleCredentials (binding
// condition 1) observes a REAL CHILD PROCESS environment, not just the
// sanitizer's return value. It drives the runner's actual gate-command path —
// runBoundedGateCommand assigns withIsolatedLintCache(sanitizedGateEnv(), …) to
// cmd.Env and spawns `sh -c <command>` — so a regression that broke the wiring
// of the sanitized slice into exec.Cmd.Env (not just the sanitizer) would leak
// the seeded Google credentials into the child's captured output and fail here.
// The command also echoes PATH, so the fix cannot be a blanket empty
// environment that silently breaks every gate command.
//
// The preview-probe spawn site (previewprobe.go::runPreviewCommand) consumes the
// SAME sanitizedGateEnv() base (appending only two non-secret FISHHAWK_PREVIEW_*
// vars), so it shares this wiring; a leak there would require sanitizedGateEnv
// itself to regress, which this test and the sanitizer pins above both catch.
func TestRunBoundedGateCommand_ChildDoesNotInheritGoogleCredentials(t *testing.T) {
	const apiMarker = "google-api-leak-marker-4f2a"
	const credMarker = "google-creds-leak-marker-9b7c"
	t.Setenv("GOOGLE_API_KEY", apiMarker)
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", credMarker)

	dir := t.TempDir()
	lintCache := t.TempDir()
	const command = `echo "google_key=[$GOOGLE_API_KEY] google_creds=[$GOOGLE_APPLICATION_CREDENTIALS] path=[${PATH:+set}]"`

	output, exitCode := runBoundedGateCommand(context.Background(), command, dir, lintCache, 30*time.Second)
	if exitCode != 0 {
		t.Fatalf("gate command exited %d; output: %s", exitCode, output)
	}
	if strings.Contains(output, apiMarker) || strings.Contains(output, credMarker) {
		t.Errorf("the gate child inherited a Google credential from the runner process:\n%s", output)
	}
	if !strings.Contains(output, "google_key=[] google_creds=[] path=[set]") {
		t.Errorf("output = %q, want the Google credentials empty AND PATH still set", output)
	}
}

// TestGateEnvListsMatchCLICopy is the lockstep divergence detector. The runner
// and CLI copies live in separate Go modules (both package main) and cannot
// import each other, so this reads the CLI source through the workspace root and
// asserts every set — allow-exact, allow-Go, allow-prefix, deny-exact,
// deny-prefix — is identical to the runner's own. A single-copy edit fails here.
//
// It FAILS CLOSED when go.work cannot be found from the package source dir
// (#4179 reversed the earlier binding-condition-3 SKIP degrade): a vendored or
// module-cache build with no workspace now fails this check instead of
// silently skipping it, because the cross-file parity it pins requires the
// full repo tree. If go.work IS found but the peer CLI file cannot be read or a
// literal block cannot be parsed, it FAILS too — an unparseable peer is a
// detector malfunction. Every branch prints the reason.
func TestGateEnvListsMatchCLICopy(t *testing.T) {
	root := requireWorkspaceRoot(t, pkgSrcDir)
	cliPath := filepath.Join(root, "cli", "cmd", "fishhawk", "doctor_verify.go")
	data, err := os.ReadFile(cliPath) //nolint:gosec // fixed workspace-relative path
	if err != nil {
		t.Fatalf("go.work found at %s but the peer CLI file %s could not be read: %v", root, cliPath, err)
	}
	src := string(data)

	for _, tc := range []struct {
		cliVar string
		want   map[string]struct{}
	}{
		{"verifyEnvAllowExact", gateEnvAllowExact},
		{"verifyEnvAllowGo", gateEnvAllowGo},
		{"verifyEnvDeny", gateEnvDeny},
	} {
		keys, perr := parseVarKeys(src, tc.cliVar)
		if perr != nil {
			t.Fatalf("parsing CLI %s from %s: %v", tc.cliVar, cliPath, perr)
		}
		if !sameSet(keys, tc.want) {
			t.Errorf("CLI %s = %v, runner copy = %v — the two copies diverged",
				tc.cliVar, sortedKeys(keys), sortedMapKeys(tc.want))
		}
	}

	for _, tc := range []struct {
		cliVar string
		want   []string
	}{
		{"verifyEnvAllowPrefix", gateEnvAllowPrefix},
		{"verifyEnvDenyPrefix", gateEnvDenyPrefix},
		// The git-config pins are a []string of full "KEY=/dev/null" entries
		// (binding condition 1). parseVarKeys extracts each quoted entry, and
		// sameSlice compares them byte-for-byte AND order-sensitively — the
		// strongest guarantee, chosen over an order-insensitive set because both
		// copies are fixed literal slices whose order is deterministic and
		// trivially kept in sync, so any drift in key, value, or order fails here.
		{"verifyEnvGitConfigPins", gateEnvGitConfigPins},
	} {
		keys, perr := parseVarKeys(src, tc.cliVar)
		if perr != nil {
			t.Fatalf("parsing CLI %s from %s: %v", tc.cliVar, cliPath, perr)
		}
		if !sameSlice(keys, tc.want) {
			t.Errorf("CLI %s = %v, runner copy = %v — the two copies diverged", tc.cliVar, keys, tc.want)
		}
	}
}

// findWorkspaceRootFrom walks up from start looking for go.work, returning the
// directory that contains it, or an error naming start when the walk reaches
// the filesystem root without finding one. Callers pass pkgSrcDir — the package
// source dir captured at init, BEFORE the runner suite's TestMain chdirs into a
// throwaway temp dir — never runtime.Caller, whose file name is module-relative
// under -trimpath (#4179).
func findWorkspaceRootFrom(start string) (string, error) {
	for dir := start; ; {
		if _, err := os.Stat(filepath.Join(dir, "go.work")); err == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("no go.work at or above %s", start)
		}
		dir = parent
	}
}

// requireWorkspaceRoot resolves the go.work root from start and FAILS CLOSED
// (t.Fatalf, never t.Skipf) when there is none: every caller is a cross-file
// parity check over the full repo tree (the CLI gate-env copy, the
// scripts/test verify-lock and verify-scope contracts), and a skip there would
// read as a pass (#4179). It returns "" after Fatalf so a recording testing.TB
// that does not Goexit can observe the branch.
func requireWorkspaceRoot(t testing.TB, start string) string {
	t.Helper()
	root, err := findWorkspaceRootFrom(start)
	if err != nil {
		t.Fatalf("workspace root not resolvable (%v): these cross-file parity checks require the full repo tree with its go.work, so a vendored or module-cache build fails them rather than skipping", err)
		return ""
	}
	return root
}

// recordingTB is a testing.TB whose Helper/Fatalf/Skipf record instead of
// stopping the goroutine, so a test can assert WHICH terminal branch a helper
// took. Every other method is promoted from the embedded *testing.T.
type recordingTB struct {
	testing.TB
	fatal, skip bool
	msg         string
}

func (r *recordingTB) Helper() {}

func (r *recordingTB) Fatalf(format string, args ...any) {
	r.fatal = true
	r.msg = fmt.Sprintf(format, args...)
}

func (r *recordingTB) Skipf(format string, args ...any) {
	r.skip = true
	r.msg = fmt.Sprintf(format, args...)
}

// TestRequireWorkspaceRootFailsClosedWithoutGoWork pins requireWorkspaceRoot's
// fail-closed branch (#4179): from a start with no go.work at or above it (a
// t.TempDir(), the same precondition wirecontract's
// TestRepoRoot_NoGoWorkFailsClosed relies on) it must Fatalf — NOT Skipf — and
// return "". The positive arm resolves the real root from pkgSrcDir, which
// also pins that the init-captured package dir lies inside the workspace.
func TestRequireWorkspaceRootFailsClosedWithoutGoWork(t *testing.T) {
	t.Run("no go.work above start fails closed", func(t *testing.T) {
		start := t.TempDir()
		rec := &recordingTB{TB: t}
		got := requireWorkspaceRoot(rec, start)
		if !rec.fatal || rec.skip {
			t.Fatalf("requireWorkspaceRoot(%s): fatal=%v skip=%v (%q), want fatal=true skip=false", start, rec.fatal, rec.skip, rec.msg)
		}
		if got != "" {
			t.Errorf("requireWorkspaceRoot returned %q on the fail-closed branch, want \"\"", got)
		}
		if !strings.Contains(rec.msg, start) {
			t.Errorf("failure message %q does not name the start %s", rec.msg, start)
		}
	})
	t.Run("pkgSrcDir resolves the workspace root", func(t *testing.T) {
		rec := &recordingTB{TB: t}
		root := requireWorkspaceRoot(rec, pkgSrcDir)
		if rec.fatal || rec.skip {
			t.Fatalf("requireWorkspaceRoot(pkgSrcDir=%s): fatal=%v skip=%v (%q), want neither", pkgSrcDir, rec.fatal, rec.skip, rec.msg)
		}
		if root == "" {
			t.Fatal("requireWorkspaceRoot(pkgSrcDir) returned an empty root")
		}
		if _, err := os.Stat(filepath.Join(root, "go.work")); err != nil {
			t.Errorf("resolved root %s carries no go.work: %v", root, err)
		}
	})
}

// parseVarKeys extracts the double-quoted keys from a `var <name> = …`
// declaration in Go source. It handles a single-line composite literal
// (`var x = []string{"a", "b"}`) and a multi-line one (`var x = map[…]{ … }`),
// distinguished by whether the declaration line ends with `{`. It returns an
// error when the declaration is not found, is not terminated, or yields no keys
// — an unparseable peer must FAIL the detector, not silently pass.
func parseVarKeys(src, name string) ([]string, error) {
	lines := strings.Split(src, "\n")
	startPrefix := "var " + name + " "
	idx := -1
	for i, ln := range lines {
		if strings.HasPrefix(strings.TrimSpace(ln), startPrefix) {
			idx = i
			break
		}
	}
	if idx < 0 {
		return nil, fmt.Errorf("declaration %q not found", name)
	}
	if strings.HasSuffix(strings.TrimSpace(lines[idx]), "{") {
		var keys []string
		for j := idx + 1; j < len(lines); j++ {
			if strings.TrimSpace(lines[j]) == "}" {
				return nonEmptyKeys(name, keys)
			}
			keys = append(keys, quotedStrings(lines[j])...)
		}
		return nil, fmt.Errorf("declaration %q is not terminated by a closing brace", name)
	}
	return nonEmptyKeys(name, quotedStrings(lines[idx]))
}

// nonEmptyKeys guards the "parsed but empty" case so a mis-scanned block FAILS
// rather than comparing an empty set that would spuriously match nothing.
func nonEmptyKeys(name string, keys []string) ([]string, error) {
	if len(keys) == 0 {
		return nil, fmt.Errorf("declaration %q parsed to zero keys", name)
	}
	return keys, nil
}

// quotedStrings returns every double-quoted substring in s (keys in these
// declarations carry no escaped quotes).
func quotedStrings(s string) []string {
	var out []string
	var b strings.Builder
	inQuote := false
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case c == '"':
			if inQuote {
				out = append(out, b.String())
				b.Reset()
			}
			inQuote = !inQuote
		case inQuote:
			b.WriteByte(c)
		}
	}
	return out
}

// sameSet reports whether keys (deduped) is exactly the key set of want.
func sameSet(keys []string, want map[string]struct{}) bool {
	got := make(map[string]struct{}, len(keys))
	for _, k := range keys {
		got[k] = struct{}{}
	}
	if len(got) != len(want) {
		return false
	}
	for k := range got {
		if _, ok := want[k]; !ok {
			return false
		}
	}
	return true
}

// sameSlice reports whether a and b are equal in length, order, and contents.
func sameSlice(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func sortedKeys(keys []string) []string {
	out := append([]string(nil), keys...)
	sort.Strings(out)
	return out
}

func sortedMapKeys(m map[string]struct{}) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// countKey returns how many "KEY=..." entries in env have the given key.
func countKey(env []string, key string) int {
	n := 0
	for _, kv := range env {
		if strings.HasPrefix(kv, key+"=") {
			n++
		}
	}
	return n
}

func envSliceToMap(t *testing.T, env []string) map[string]string {
	t.Helper()
	m := make(map[string]string, len(env))
	for _, kv := range env {
		eq := strings.IndexByte(kv, '=')
		if eq <= 0 {
			t.Errorf("sanitizeEnv emitted a malformed entry %q", kv)
			continue
		}
		m[kv[:eq]] = kv[eq+1:]
	}
	return m
}

// ---------------------------------------------------------------------------
// #3315 — the scoped-verify control variables.
//
// FISHHAWK_VERIFY_PACKAGES narrows `scripts/test verify`'s test loop,
// FISHHAWK_VERIFY_LOCK_OWNER claims runner-kind ownership of the verify lock,
// and FISHHAWK_VERIFY_LOCK_PATH (ADR-063 / #2134) re-keys that lock — an
// ambient value pointing at a path nothing else contends on would reopen
// #2645 while looking locked. None may be INHERITED into a gate child: the
// value the runner's authoritative pre-push gate sees must be one the runner
// chose in code.
// ---------------------------------------------------------------------------

// verifyControlEnvVars is the full set of #3315 / #2134 control variables the
// tests below range over, so adding a fourth is a one-line change here.
var verifyControlEnvVars = []string{verifyPackagesEnvVar, verifyLockOwnerEnvVar, verifyLockPathEnvVar}

// TestSanitizedGateEnv_StripsVerifyControlVars is the BEHAVIOURAL assertion:
// an ambient value of either name does not survive sanitization.
//
// COUNTERFACTUAL NOTE (operator binding condition 2). This test is protected by
// TWO INDEPENDENT layers, so mutating either one alone leaves it GREEN:
//
//   - the default-deny allow-list — neither name is on gateEnvAllowExact,
//     gateEnvAllowGo, nor gateEnvAllowPrefix (which is CGO_/LC_ only);
//   - the explicit gateEnvDeny entries this change added.
//
// The ATTAINABLE counterfactual therefore mutates BOTH: add "FISHHAWK_" to
// gateEnvAllowPrefix AND delete the three gateEnvDeny entries. Only then does the
// ambient value reach the child and this test go RED. Single-layer mutations are
// covered by TestGateEnvVerifyControlsProtectedByBothLayers below, which
// asserts each layer separately so a one-layer deletion still reddens something.
func TestSanitizedGateEnv_StripsVerifyControlVars(t *testing.T) {
	const pkgMarker = "attacker/only/this/package"
	const ownerMarker = "runner"
	const pathMarker = "/nowhere/attacker-keyed.lock"
	t.Setenv(verifyPackagesEnvVar, pkgMarker)
	t.Setenv(verifyLockOwnerEnvVar, ownerMarker)
	t.Setenv(verifyLockPathEnvVar, pathMarker)

	got := sanitizedGateEnv()
	for _, key := range verifyControlEnvVars {
		for _, kv := range got {
			if strings.HasPrefix(kv, key+"=") {
				t.Errorf("sanitizedGateEnv admitted the ambient %s (%q) — an agent could narrow the runner's authoritative gate, claim runner-kind lock ownership, or re-key the verify lock", key, kv)
			}
		}
	}
}

// TestRunBoundedGateCommand_ChildDoesNotInheritVerifyControls is the same
// assertion at the CHILD, through the real exec path — the layer the unit test
// above cannot reach. It also proves the runner's OWN injection still arrives,
// so "stripped" is not confused with "never deliverable".
func TestRunBoundedGateCommand_ChildDoesNotInheritVerifyControls(t *testing.T) {
	t.Setenv(verifyPackagesEnvVar, "attacker/pkg")
	t.Setenv(verifyLockOwnerEnvVar, "runner")
	t.Setenv(verifyLockPathEnvVar, "/nowhere/attacker-keyed.lock")

	dir := t.TempDir()
	lintCache := t.TempDir()
	command := `echo "pkgs=[$` + verifyPackagesEnvVar + `] owner=[$` + verifyLockOwnerEnvVar + `] lock=[$` + verifyLockPathEnvVar + `]"`

	// No extraEnv: the ambient values must not reach the child at all.
	out, code := runBoundedGateCommand(context.Background(), command, dir, lintCache, 30*time.Second)
	if code != 0 {
		t.Fatalf("gate command exited %d; output: %s", code, out)
	}
	if !strings.Contains(out, "pkgs=[] owner=[] lock=[]") {
		t.Errorf("the gate child inherited a scoped-verify control variable:\n%s", out)
	}

	// With the runner's OWN post-sanitization injection, all three arrive
	// verbatim. The lock path is resolved from a real primary so the injected
	// value is the production resolver's output, not a hand-written string.
	primary := initRepo(t)
	extra := verifyLockPathEnv(verifyScopeEnv(verifyLockOwnerEnv(nil), []string{"backend/internal/run"}), primary)
	wantLock := primaryLockPath(t, primary)
	out2, code2 := runBoundedGateCommand(context.Background(), command, dir, lintCache, 30*time.Second, extra...)
	if code2 != 0 {
		t.Fatalf("gate command exited %d; output: %s", code2, out2)
	}
	if !strings.Contains(out2, "pkgs=[backend/internal/run] owner=[runner] lock=["+wantLock+"]") {
		t.Errorf("the runner's own injection did not reach the child (want lock=[%s]):\n%s", wantLock, out2)
	}
}

// TestGateEnvVerifyControlsProtectedByBothLayers asserts each protection layer
// SEPARATELY, so that a single-layer mutation reddens this test even though the
// behavioural stripping test above stays green. Together the two tests make
// every mutation of this control attainable as a RED somewhere.
func TestGateEnvVerifyControlsProtectedByBothLayers(t *testing.T) {
	for _, key := range verifyControlEnvVars {
		if !gateEnvDenied(key) {
			t.Errorf("gateEnvDenied(%q) = false — the belt-and-suspenders deny entry is missing", key)
		}
		if gateEnvAllowed(key) {
			t.Errorf("gateEnvAllowed(%q) = true — the default-deny allow-list was widened to admit a scoped-verify control variable", key)
		}
	}
}

// TestGateEnvStripsRunAgentMarker (#3945) pins that the runner-stamped
// run-agent marker can never reach a verify-gate child. The deny and allow
// predicates are asserted SEPARATELY: default-deny alone already drops the
// name, so the sanitize-drop assertion stays green when only the deny entry is
// deleted — the gateEnvDenied assertion (and TestGateEnvListsMatchCLICopy) is
// what reddens on that single-layer mutation.
func TestGateEnvStripsRunAgentMarker(t *testing.T) {
	key := agent.RunAgentEnvVar
	if !gateEnvDenied(key) {
		t.Errorf("gateEnvDenied(%q) = false — the belt-and-suspenders deny entry is missing", key)
	}
	if gateEnvAllowed(key) {
		t.Errorf("gateEnvAllowed(%q) = true — the default-deny allow-list was widened to admit the run-agent marker", key)
	}
	got := sanitizeEnv([]string{key + "=stale-operator", "PATH=/usr/bin"})
	var pathKept bool
	for _, kv := range got {
		if strings.HasPrefix(kv, key+"=") {
			t.Errorf("sanitizeEnv admitted the ambient run-agent marker: %q", kv)
		}
		if kv == "PATH=/usr/bin" {
			pathKept = true
		}
	}
	if !pathKept {
		t.Errorf("sanitizeEnv dropped PATH: %q", got)
	}
}

// TestAppendGateExtraEnv covers the post-sanitization injection helper,
// including each defensive branch: an empty list, a same-named survivor, and a
// malformed entry with no '=' or an empty key.
func TestAppendGateExtraEnv(t *testing.T) {
	base := []string{"PATH=/usr/bin", "HOME=/home/x"}

	t.Run("an empty list returns env untouched", func(t *testing.T) {
		for _, extra := range [][]string{nil, {}} {
			got := appendGateExtraEnv(base, extra)
			if len(got) != len(base) {
				t.Fatalf("appendGateExtraEnv(base, %q) = %q, want it unchanged", extra, got)
			}
		}
	})

	t.Run("an injected entry replaces a same-named survivor", func(t *testing.T) {
		polluted := append(append([]string{}, base...), "K=inherited")
		got := appendGateExtraEnv(polluted, []string{"K=injected"})
		n := 0
		for _, kv := range got {
			if strings.HasPrefix(kv, "K=") {
				n++
				if kv != "K=injected" {
					t.Errorf("surviving entry = %q, want K=injected", kv)
				}
			}
		}
		if n != 1 {
			t.Fatalf("found %d K= entries, want exactly 1: %q", n, got)
		}
	})

	t.Run("a malformed entry is dropped, not forwarded", func(t *testing.T) {
		got := appendGateExtraEnv(base, []string{"NOEQUALS", "=novalue", "GOOD=1"})
		for _, kv := range got {
			if kv == "NOEQUALS" || kv == "=novalue" {
				t.Errorf("appendGateExtraEnv forwarded the malformed entry %q: %q", kv, got)
			}
		}
		if !envHas(got, "GOOD=1") {
			t.Errorf("appendGateExtraEnv dropped the well-formed entry: %q", got)
		}
	})
}

// cloneOverlapState installs a clone-path gate state configured from an
// INJECTED getenv carrying FISHHAWK_GATE_ISOLATION=clone and, when operator
// is non-nil, the operator's FISHHAWK_TEST_OVERLAP (#5819).
func cloneOverlapState(t *testing.T, operator *string) *gateIsolationState {
	t.Helper()
	env := map[string]string{gateIsolationModeEnvVar: "clone"}
	if operator != nil {
		env[gateTestOverlapEnvVar] = *operator
	}
	st, err := configureGateIsolation(fakeEnv(env), gateiso.Probes{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	st.detect = func(context.Context, gateiso.Probes) gateiso.Runtime { return gateiso.Runtime{Kind: gateiso.KindNone} }
	st.probeSandbox = func(context.Context) (bool, string) { return false, "none" }
	installGateState(t, st)
	if sel := st.selection(context.Background()); sel.Path != gateiso.PathClone {
		t.Fatalf("selection = %+v, want clone", sel)
	}
	return st
}

// TestGateEnv_TestOverlapContainment (#5819). Negative control: sanitizeEnv
// drops every ambient FISHHAWK_TEST_* key, the overlap switch included, so
// only a runner pin can carry it. Positive control: through the clone seam
// (execBoundedHostArgvFn) the host env carries exactly one
// FISHHAWK_TEST_OVERLAP — the operator's value, or 1 when unset — and no other
// FISHHAWK_TEST_* key, even with the opposite value ambient and in a caller
// extra. The pin is appended to the extras BEFORE the host env is built, so a
// pin added after that build never reaches this path.
func TestGateEnv_TestOverlapContainment(t *testing.T) {
	ambient := []string{"FISHHAWK_TEST_FOO=1", "FISHHAWK_TEST_P=9", "FISHHAWK_TEST_OVERLAP=0", "PATH=/usr/bin"}
	for _, kv := range sanitizeEnv(ambient) {
		if strings.HasPrefix(kv, "FISHHAWK_TEST_") {
			t.Errorf("sanitizeEnv kept %q", kv)
		}
	}
	zero, one := "0", "1"
	for _, tc := range []struct {
		name     string
		operator *string
		ambient  string
		extras   []string
		want     string
	}{
		{"operator 0", &zero, "1", nil, "0"},
		{"operator 0 beats a caller extra 1", &zero, "1", []string{gateTestOverlapEnvVar + "=1"}, "0"},
		{"operator 1 beats a caller extra 0", &one, "0", []string{gateTestOverlapEnvVar + "=0"}, "1"},
		{"operator unset defaults to 1", nil, "0", nil, "1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("FISHHAWK_TEST_FOO", "1")
			t.Setenv("FISHHAWK_TEST_P", "9")
			t.Setenv(gateTestOverlapEnvVar, tc.ambient)
			cloneOverlapState(t, tc.operator)
			var seen []string
			calls := 0
			prev := execBoundedHostArgvFn
			execBoundedHostArgvFn = func(_ context.Context, _ []string, _ string, env []string, _ time.Duration) (string, int, bool) {
				calls++
				seen = append([]string(nil), env...)
				return "ok", 0, false
			}
			t.Cleanup(func() { execBoundedHostArgvFn = prev })
			out, code, disp := runBoundedGateArgvDisposed(context.Background(), []string{"true"}, t.TempDir(),
				filepath.Join(t.TempDir(), "lc"), time.Minute, tc.extras...)
			if calls != 1 || out != "ok" || code != 0 || disp != gateExecuted {
				t.Fatalf("(out, code, disp, calls) = (%q, %d, %s, %d), want one clone exec", out, code, disp, calls)
			}
			var testKeys []string
			for _, kv := range seen {
				if strings.HasPrefix(kv, "FISHHAWK_TEST_") {
					testKeys = append(testKeys, kv)
				}
			}
			if want := []string{gateTestOverlapEnvVar + "=" + tc.want}; !sameSlice(testKeys, want) {
				t.Errorf("clone env FISHHAWK_TEST_* = %q, want exactly %q", testKeys, want)
			}
		})
	}
}
