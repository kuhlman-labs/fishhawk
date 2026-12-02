package main

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/kuhlman-labs/fishhawk/cli/internal/spec"
)

// verifyRungLabel is the doctor rung's display label.
const verifyRungLabel = "verify command"

// freshWorktreeCaveat is the one-sentence explanation of WHY a command
// that passes in the operator's checkout can still fail here. It is the
// same sentence the shipped presets carry above `command:`.
const freshWorktreeCaveat = "a fresh worktree contains only TRACKED files, so gitignored build " +
	"artifacts and downloaded dependencies are absent by construction"

// Output-tail bounds for a failing command's captured output. The
// remediation must be readable in a terminal, so the tail is capped by
// BOTH a line count and a byte count and marks any truncation.
const (
	verifyOutputTailLines = 20
	verifyOutputTailBytes = 2000
)

// defaultVerifyTimeout is the doctor-side cap on how long EACH configured
// verify command may run. The presets ship `timeout: "15m"` because the
// runner's gate is the real test run; `doctor` is a preflight that should
// cost seconds, so the cap — not the spec value — is the default ceiling.
// An operator who wants the spec value to win outright passes a larger
// --verify-timeout.
const defaultVerifyTimeout = 5 * time.Minute

// verifyCleanupTimeout bounds the two git cleanup commands, which must
// run even after the caller's context was cancelled to kill a wedged
// verify command. They are detached from that cancellation but never
// unbounded.
const verifyCleanupTimeout = 30 * time.Second

// verifyProvisionHeadroom is the fixed allowance added to the per-command cap
// to produce the throwaway worktree's PROVISIONING budget.
//
// The budget is derived from the operator's own cap (--verify-timeout min'd
// against the spec's executor.verify.timeout) because that number is where the
// operator already expressed their patience for this rung — deriving from it
// means the one knob they reached for also raises provisioning, with no second
// flag to discover. It is ADDITIVE headroom rather than a share of the cap
// because provisioning is a fixed-cost checkout that is not part of the
// command's own budget: taking a slice out of the cap would let a slow checkout
// silently shorten the command's run and misreport a healthy command as a
// timeout fail (#2505).
const verifyProvisionHeadroom = 30 * time.Second

// verifyProvisionTimeout returns the provisioning budget for one candidate,
// given the effective per-command cap that candidate's child will run under.
// effective is expected to be positive — checkVerifyCommand normalises a
// non-positive --verify-timeout to defaultVerifyTimeout before the loop, so the
// derivation never sees one.
//
// It is a package var in the doctorLookPath / doctorRunOutput seam style purely
// so the deadline-fires test can shrink the budget to milliseconds: the headroom
// is a fixed 30s ADDED to the cap, so no --verify-timeout value makes the real
// budget expire inside a test's wall clock. The derivation itself is pinned
// unstubbed by TestVerifyProvisionTimeout_DerivedFromEffectiveCap.
var verifyProvisionTimeout = func(effective time.Duration) time.Duration {
	return effective + verifyProvisionHeadroom
}

// effectiveVerifyTimeout resolves the per-command cap for one candidate: the
// doctor-side cap (maxTimeout), except that the spec's own
// executor.verify.timeout wins when it is set AND shorter. Extracted so
// checkVerifyCommand can size the PROVISIONING budget from the SAME number the
// verify child will be capped at (#2505).
func effectiveVerifyTimeout(maxTimeout, specTimeout time.Duration) time.Duration {
	if specTimeout > 0 && specTimeout < maxTimeout {
		return specTimeout
	}
	return maxTimeout
}

// doctorVerifyGitRun runs one of provisionDoctorWorktree's git invocations. It
// is a package var in the established doctorLookPath / doctorRunOutput seam
// style so a test can observe the CONTEXT each provisioning call receives —
// which is what pins the bounded-provisioning property of #2505 without wedging
// real git. combineOutput selects CombinedOutput (the `worktree add` case,
// whose stderr is part of the error message) over Output.
//
// The cleanup closure is deliberately NOT routed through this seam: cleanup is
// already bounded by verifyCleanupTimeout, must survive the caller's
// cancellation, and routing it here would make every fake observe cleanup
// traffic it has no reason to see.
var doctorVerifyGitRun = func(ctx context.Context, dir string, combineOutput bool, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...) //nolint:gosec
	if combineOutput {
		return cmd.CombinedOutput()
	}
	return cmd.Output()
}

// verifySpecState enumerates why collectVerifyCommands produced no
// runnable command. Each value maps to exactly one warn branch in
// checkVerifyCommand's outcome table.
type verifySpecState int

const (
	// verifySpecRunnable — at least one non-empty verify command was found.
	verifySpecRunnable verifySpecState = iota
	// verifySpecNoSpec — no .fishhawk/workflows.yaml under the working dir.
	verifySpecNoSpec
	// verifySpecReadError — the spec exists but could not be read.
	verifySpecReadError
	// verifySpecResolveError — same-document reuse could not be resolved.
	verifySpecResolveError
	// verifySpecParseError — the resolved document is not parseable YAML.
	verifySpecParseError
	// verifySpecNoVerifyBlock — no stage declares an executor.verify block.
	verifySpecNoVerifyBlock
	// verifySpecEmptyCommand — a verify block exists but its command is empty.
	verifySpecEmptyCommand
)

// verifyCandidate is one distinct verify command discovered in the spec,
// carrying the stage that declared it (so a failure can name WHICH
// command failed) and the stage's own configured timeout.
type verifyCandidate struct {
	command string
	stage   string
	// timeout is the spec's configured `executor.verify.timeout`, or 0
	// when absent or unparseable — the doctor-side cap then applies.
	timeout time.Duration
}

// collectVerifyCommands discovers the DISTINCT `executor.verify.command`
// values configured by the working dir's committed workflow spec.
//
// It reads the RESOLVED document (spec.ResolveReuse) rather than the raw
// author bytes, for the same reason checkExecutionPath does (#2340): a
// workflow-v2 stage may inherit its whole executor — including the verify
// block — from a file- or workflow-level `defaults` block or an `extends`
// base. Reading the raw bytes would report "no verify block" on a spec
// that genuinely configures one, silently reinstating the blind spot this
// rung exists to close.
//
// Commands are deduped by command string and returned in a deterministic
// order (workflow name, then stage order) so the rung's output does not
// depend on Go's randomized map iteration.
func collectVerifyCommands(workingDir string) ([]verifyCandidate, verifySpecState) {
	ds, err := discoverSpec(workingDir, "")
	if err != nil {
		return nil, verifySpecReadError
	}
	if ds == nil {
		return nil, verifySpecNoSpec
	}
	resolved, err := spec.ResolveReuse(ds.Contents)
	if err != nil {
		return nil, verifySpecResolveError
	}

	var parsed struct {
		Workflows map[string]struct {
			Stages []struct {
				ID       string `yaml:"id"`
				Executor struct {
					// Pointer so an ABSENT verify block is
					// distinguishable from one whose command is empty.
					Verify *struct {
						Command string `yaml:"command"`
						Timeout string `yaml:"timeout"`
					} `yaml:"verify"`
				} `yaml:"executor"`
			} `yaml:"stages"`
		} `yaml:"workflows"`
	}
	if err := yaml.Unmarshal(resolved, &parsed); err != nil {
		return nil, verifySpecParseError
	}

	wfNames := make([]string, 0, len(parsed.Workflows))
	for name := range parsed.Workflows {
		wfNames = append(wfNames, name)
	}
	sort.Strings(wfNames)

	var out []verifyCandidate
	seen := map[string]bool{}
	sawVerifyBlock := false
	for _, wfName := range wfNames {
		for i, st := range parsed.Workflows[wfName].Stages {
			if st.Executor.Verify == nil {
				continue
			}
			sawVerifyBlock = true
			cmdStr := strings.TrimSpace(st.Executor.Verify.Command)
			if cmdStr == "" || seen[cmdStr] {
				continue
			}
			seen[cmdStr] = true
			stage := st.ID
			if stage == "" {
				stage = fmt.Sprintf("%s[%d]", wfName, i)
			}
			var d time.Duration
			if parsedDur, derr := time.ParseDuration(strings.TrimSpace(st.Executor.Verify.Timeout)); derr == nil && parsedDur > 0 {
				d = parsedDur
			}
			out = append(out, verifyCandidate{command: cmdStr, stage: wfName + "/" + stage, timeout: d})
		}
	}
	if len(out) == 0 {
		if sawVerifyBlock {
			return nil, verifySpecEmptyCommand
		}
		return nil, verifySpecNoVerifyBlock
	}
	return out, verifySpecRunnable
}

// doctorVerifyWorktreeName is the throwaway worktree's directory name.
// Keyed by pid so two concurrent doctor invocations on one checkout never
// collide. Exposed as a function so a test can compute the same path.
func doctorVerifyWorktreeName() string {
	return fmt.Sprintf("doctor-verify-%d", os.Getpid())
}

// provisionDoctorWorktree provisions a throwaway DETACHED git worktree at
// the working dir's current HEAD — the same shape the runner provisions
// for its committed-tree verify gate (`git worktree add --detach <path>
// <pinned sha>`, runner/cmd/fishhawk-runner/worktree.go). A fresh worktree
// materializes only TRACKED files, which is the entire point of the rung.
//
// The worktree lands under the SHARED git dir so a doctor run launched
// from a linked worktree still lands under the one shared root — the same
// reason the runner's worktreesDir uses --git-common-dir rather than
// --git-dir. The path is read with `--path-format=absolute` because a
// bare `rev-parse --git-common-dir` returns a RELATIVE path (".git") even
// under `-C <dir>`, which resolved against the DOCTOR PROCESS's cwd rather
// than the target checkout would provision the worktree — and point
// cmd.Dir — at the wrong place entirely.
//
// The returned cleanup is safe to call more than once and never depends
// on the caller's (possibly already-cancelled) context.
func provisionDoctorWorktree(ctx context.Context, workingDir string) (string, func(), error) {
	if _, err := doctorLookPath("git"); err != nil {
		return "", nil, fmt.Errorf("git executable not found: %w", err)
	}
	dir := workingDir
	if dir == "" {
		dir = "."
	}

	out, err := doctorVerifyGitRun(ctx, dir, false,
		"rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return "", nil, fmt.Errorf("git rev-parse --git-common-dir: %w", err)
	}
	common := strings.TrimSpace(string(out))
	if common == "" || !filepath.IsAbs(common) {
		return "", nil, fmt.Errorf("git rev-parse --git-common-dir returned a non-absolute path %q", common)
	}

	// Pin HEAD ONCE: the same immutable commit is handed to `worktree add`
	// rather than re-resolving the mutable symbolic HEAD.
	headOut, err := doctorVerifyGitRun(ctx, dir, false, "rev-parse", "HEAD")
	if err != nil {
		return "", nil, fmt.Errorf("git rev-parse HEAD: %w", err)
	}
	headSHA := strings.TrimSpace(string(headOut))
	if headSHA == "" {
		return "", nil, errors.New("git rev-parse HEAD returned an empty SHA")
	}

	parent := filepath.Join(common, "fishhawk-worktrees")
	if err := os.MkdirAll(parent, 0o750); err != nil {
		return "", nil, fmt.Errorf("create %s: %w", parent, err)
	}
	target := filepath.Join(parent, doctorVerifyWorktreeName())

	gitCleanup := func(args ...string) {
		cctx, ccancel := context.WithTimeout(context.Background(), verifyCleanupTimeout)
		defer ccancel()
		_ = exec.CommandContext(cctx, "git", append([]string{"-C", dir}, args...)...).Run() //nolint:gosec
	}
	// deregister clears the registration of THIS doctor worktree only. Double
	// --force also removes a locked entry and one whose tree is already gone
	// (git-worktree(1)). Never a repo-wide `git worktree prune`: it deletes the
	// admin dir of ANY worktree whose .git this process cannot see, breaking
	// live worktrees outside the repo (#4281).
	deregister := func() { gitCleanup("worktree", "remove", "--force", "--force", target) }

	// Best-effort reclaim of a leftover from a SIGKILLed earlier doctor on
	// the same pid. Deliberately NOT an os.RemoveAll: an unregistered
	// directory here is not ours to delete, and `worktree add` failing on
	// it is an honest warn.
	deregister()

	if addOut, addErr := doctorVerifyGitRun(ctx, dir, true,
		"worktree", "add", "--detach", target, headSHA); addErr != nil {
		deregister()
		return "", nil, fmt.Errorf("git worktree add: %v: %s", addErr, strings.TrimSpace(string(addOut)))
	}

	cleanup := func() {
		deregister()
		// `worktree remove` can fail on a tree git refuses to touch; the
		// throwaway is ours by construction, so remove what remains, then
		// deregister again so a registration whose first removal failed is
		// cleared once the tree is gone.
		_ = os.RemoveAll(target)
		deregister()
	}
	return target, cleanup, nil
}

// --- credential stripping for the spec-supplied child ------------------------
//
// This rung executes a command string read from the repository's committed
// workflow spec. That is the same `sh -c <verifyCmd>` child the RUNNER executes
// during every implement stage — and the runner does NOT let it inherit the
// runner's process environment, for the reason ADR-029 (#650) item 4 states:
// agent-authored code plus network plus the invoking process's credentials is
// the lethal-trifecta shape. Running the same string from `doctor` without the
// same stripping would move that execution to the OPERATOR's machine while
// handing the child the operator's `FISHHAWK_API_TOKEN`, GitHub token, and
// agent API keys — a strictly larger exfiltration surface than the runner's,
// which is what makes the stripping load-bearing here and not merely tidy.
//
// The policy mirrors runner/cmd/fishhawk-runner/gateenv.go: DEFAULT-DENY
// (allow-list), so a credential env var introduced later is dropped
// automatically, plus an explicit known-secret denylist as belt-and-suspenders.
// The two lists are deliberately duplicated rather than shared: `cli` and
// `runner` are separate Go modules and the runner's copy lives in package main.
// They are pinned IDENTICAL — the allow-exact, allow-Go, allow-prefix,
// deny-exact and deny-prefix sets — by the runner's TestGateEnvListsMatchCLICopy,
// which reads THIS file through the workspace root; a single-copy edit fails the
// runner suite. Adding a Go toolchain variable means adding it to BOTH copies.

// verifyEnvAllowExact is the set of system-essential variable names a verify
// command needs to run at all: PATH to find its interpreter and tools, HOME for
// the default GOPATH/GOCACHE when those are unset, plus the usual
// locale/terminal/temp essentials.
var verifyEnvAllowExact = map[string]struct{}{
	"PATH":    {},
	"HOME":    {},
	"USER":    {},
	"LOGNAME": {},
	"SHELL":   {},
	"TMPDIR":  {},
	"TMP":     {},
	"TEMP":    {},
	"TERM":    {},
	"TZ":      {},
	"LANG":    {},
	"CC":      {},
	"CXX":     {},
}

// verifyEnvAllowGo is the explicit set of Go toolchain / runtime variable names
// admitted by EXACT match. It replaces an earlier bare "GO" allow-prefix, which
// was broader than the Go namespace it was written for: GOOGLE_API_KEY,
// GOOGLE_APPLICATION_CREDENTIALS, and every other GOOGLE_* value matched it and
// passed through verbatim (the redactVerifyGoEnvUserinfo transform only rewrites
// URL-shaped values, so a bare API key was forwarded unchanged) — #2504. The set
// is the union of `go env` output and the GO-prefixed names in
// `go help environment` on the Go toolchain this repo pins, plus the runtime
// knobs the bare prefix used to admit (GOMAXPROCS/GOGC/GOTRACEBACK/GOMEMLIMIT).
// GOLANGCI_LINT_CACHE is admitted so an operator whose verify command runs
// golangci-lint keeps their inherited cache location — the CLI has no
// withIsolatedLintCache equivalent, and it is a path, not a secret (#2504). Kept
// sorted, one per line, and pinned IDENTICAL to
// runner/cmd/fishhawk-runner/gateenv.go's gateEnvAllowGo by the runner's
// TestGateEnvListsMatchCLICopy — adding a Go variable means adding it to BOTH.
var verifyEnvAllowGo = map[string]struct{}{
	"GO111MODULE":         {},
	"GO386":               {},
	"GOAMD64":             {},
	"GOARCH":              {},
	"GOARM":               {},
	"GOARM64":             {},
	"GOAUTH":              {},
	"GOBIN":               {},
	"GOCACHE":             {},
	"GOCACHEPROG":         {},
	"GOCOVERDIR":          {},
	"GODEBUG":             {},
	"GOENV":               {},
	"GOEXE":               {},
	"GOEXPERIMENT":        {},
	"GOFIPS140":           {},
	"GOFLAGS":             {},
	"GOGC":                {},
	"GOGCCFLAGS":          {},
	"GOHOSTARCH":          {},
	"GOHOSTOS":            {},
	"GOINSECURE":          {},
	"GOLANGCI_LINT_CACHE": {},
	"GOMAXPROCS":          {},
	"GOMEMLIMIT":          {},
	"GOMIPS":              {},
	"GOMIPS64":            {},
	"GOMOD":               {},
	"GOMODCACHE":          {},
	"GONOPROXY":           {},
	"GONOSUMCHECK":        {},
	"GONOSUMDB":           {},
	"GOOS":                {},
	"GOPATH":              {},
	"GOPPC64":             {},
	"GOPRIVATE":           {},
	"GOPROXY":             {},
	"GORISCV64":           {},
	"GOROOT":              {},
	"GOSUMDB":             {},
	"GOTELEMETRY":         {},
	"GOTELEMETRYDIR":      {},
	"GOTMPDIR":            {},
	"GOTOOLCHAIN":         {},
	"GOTOOLDIR":           {},
	"GOTRACEBACK":         {},
	"GOVCS":               {},
	"GOVERSION":           {},
	"GOWASM":              {},
	"GOWORK":              {},
	"GO_EXTLINK_ENABLED":  {},
}

// verifyEnvAllowPrefix lists key prefixes admitted wholesale: every CGO_* var
// and every LC_* locale var. The Go toolchain namespace is NO LONGER a prefix
// rule (see verifyEnvAllowGo) — a bare "GO" prefix also admitted GOOGLE_*
// credentials, which are far more likely to be present on an operator's own
// machine than on the runner (#2504).
var verifyEnvAllowPrefix = []string{"CGO_", "LC_"}

// verifyEnvDeny is the explicit known-secret denylist layered on top of the
// default-deny allow-list. These keys are dropped unconditionally.
//
// The last three entries are not secrets: they are the #3315 scoped-verify
// control variables plus the ADR-063 / #2134 lock-location override.
// FISHHAWK_VERIFY_PACKAGES narrows `scripts/test verify`'s test loop,
// FISHHAWK_VERIFY_LOCK_OWNER claims runner-kind ownership of the verify lock,
// and FISHHAWK_VERIFY_LOCK_PATH re-keys that lock to an arbitrary path (one
// nothing else contends on would reopen #2645 while looking locked), so none
// may be inherited from an ambient environment into a gate child. The PRIMARY
// protection is the default-deny allow-list (no name is on verifyEnvAllowExact,
// verifyEnvAllowGo, nor verifyEnvAllowPrefix, which is CGO_/LC_ only); these
// entries are redundant defence against a future allow-rule re-widening, the
// #2504 shape.
//
// Kept IDENTICAL to runner/cmd/fishhawk-runner/gateenv.go's gateEnvDeny by the
// runner's TestGateEnvListsMatchCLICopy — editing one copy fails that suite.
// The runner copy spells these three via its verifyPackagesEnvVar /
// verifyLockOwnerEnvVar / verifyLockPathEnvVar consts; the VALUES must match
// these literals. TestVerifyEnvDenied_VerifyControlVariables pins each BY NAME
// on this side, so a dropped entry reddens here without the runner's suite.
//
// FISHHAWK_RUN_AGENT is the run-agent marker the runner stamps on every agent
// spawn (#3945; the runner copy spells it agent.RunAgentEnvVar). Default-deny
// already drops it; the entry is the same redundant defence, so an ambient
// marker can never reach a verify child, where scripts/test-is-run-agent would
// read it once scripts/is-run-agent consults the marker (#3947).
// TestVerifyEnvDenied_RunAgentMarker pins it BY NAME on this side.
//
// FISHHAWK_VERIFY_ABSORB_NONCE gates scripts/test's flake-absorption attest
// (#4229) and its patch-coverage attest (#5825); the runner copy spells it
// verifyAbsorbNonceEnvVar. Only the runner injects it, with a fresh value per
// verify: on the fix loop's deciding full-form verify, on each run of the
// single-shot committed gate, and on every executed merge-candidate pass. The
// entry keeps an ambient value out of every verify child, including this
// command's. TestVerifyEnvDenied_AbsorbNonce pins it BY NAME on this side.
var verifyEnvDeny = map[string]struct{}{
	"FISHHAWK_GITHUB_TOKEN":      {},
	"FISHHAWK_GITLAB_TOKEN":      {},
	"GITHUB_TOKEN":               {},
	"GH_TOKEN":                   {},
	"ANTHROPIC_API_KEY":          {},
	"OPENAI_API_KEY":             {},
	"FISHHAWK_API_TOKEN":         {},
	"FISHHAWK_VERIFY_PACKAGES":   {},
	"FISHHAWK_VERIFY_LOCK_OWNER": {},
	"FISHHAWK_VERIFY_LOCK_PATH":  {},
	"FISHHAWK_RUN_AGENT":         {},

	"FISHHAWK_VERIFY_ABSORB_NONCE": {},
}

// verifyEnvDenyPrefix lists key prefixes dropped unconditionally — the
// belt-and-suspenders layer on top of the default-deny allow-list. There is no
// Go toolchain variable named GOOGLE_*, so this entry is unambiguous: it keeps
// GOOGLE_API_KEY / GOOGLE_APPLICATION_CREDENTIALS (and any future GOOGLE_*
// credential) out of the verify child even if a later allow-rule re-widens
// (#2504).
var verifyEnvDenyPrefix = []string{"GOOGLE_"}

// verifyEnvGitConfigPins neutralizes global and system git config for the verify
// child by pinning both git config-file environment variables at /dev/null (git
// reads an empty configuration from an empty file rather than erroring;
// git-config(1) ENVIRONMENT). It exists for the same reason as the runner's
// gateEnvGitConfigPins (#912 / #3102): a spec-supplied verify command that runs
// `git commit` in a temp repo must not inherit the OPERATOR's global
// commit.gpgsign + gpg.ssh.program, whose signing agent may be unavailable.
// Default-deny alone does not achieve it — HOME is allow-listed, so git falls
// back to $HOME/.gitconfig when GIT_CONFIG_GLOBAL is unset. It is a no-op where
// the config files do not exist. Kept IDENTICAL to
// runner/cmd/fishhawk-runner/gateenv.go's gateEnvGitConfigPins by the runner's
// TestGateEnvListsMatchCLICopy — editing one copy fails that test.
var verifyEnvGitConfigPins = []string{
	"GIT_CONFIG_GLOBAL=/dev/null",
	"GIT_CONFIG_SYSTEM=/dev/null",
}

// sanitizedVerifyEnv returns the allow-listed environment assigned to the
// verify child's cmd.Env. Assigning a non-nil cmd.Env replaces the child's
// environment wholesale (os/exec.Cmd.Env: "If Env is nil, the new process uses
// the current process's environment"), so the child sees only these entries.
func sanitizedVerifyEnv() []string {
	return sanitizeVerifyEnv(os.Environ())
}

// sanitizeVerifyEnv applies the default-deny allow-list to base (a slice of
// "KEY=VALUE" entries). It is the testable inner core of sanitizedVerifyEnv.
func sanitizeVerifyEnv(base []string) []string {
	out := make([]string, 0, len(base)+len(verifyEnvGitConfigPins))
	for _, kv := range base {
		eq := strings.IndexByte(kv, '=')
		if eq <= 0 {
			// No '=' (malformed) or an empty key — not a usable assignment.
			continue
		}
		key := kv[:eq]
		if verifyEnvDenied(key) {
			continue
		}
		if !verifyEnvAllowed(key) {
			continue
		}
		if strings.HasPrefix(key, "GO") {
			// GOPROXY/GOSUMDB may embed operator credentials in a URL; strip
			// the userinfo before the value reaches spec-supplied code.
			out = append(out, key+"="+redactVerifyGoEnvUserinfo(kv[eq+1:]))
			continue
		}
		out = append(out, kv)
	}
	// Pin git config-file env to /dev/null AFTER the allow-list loop. GIT_CONFIG_*
	// is on no allow-list, so the loop already dropped any inherited value — the
	// append REPLACES rather than duplicates it (#3102).
	return append(out, verifyEnvGitConfigPins...)
}

// verifyEnvAllowed reports whether key is on the allow-list: a system essential
// (verifyEnvAllowExact), a Go toolchain/runtime name (verifyEnvAllowGo), or an
// allowed prefix (verifyEnvAllowPrefix). It does NOT consult the denylist — that
// is a separate layer applied first in sanitizeVerifyEnv — so a test that
// restores a broadening allow-rule turns red on this predicate alone.
func verifyEnvAllowed(key string) bool {
	if _, ok := verifyEnvAllowExact[key]; ok {
		return true
	}
	if _, ok := verifyEnvAllowGo[key]; ok {
		return true
	}
	for _, p := range verifyEnvAllowPrefix {
		if strings.HasPrefix(key, p) {
			return true
		}
	}
	return false
}

// verifyEnvDenied reports whether key is on the known-secret denylist: an exact
// match (verifyEnvDeny) or a denied prefix (verifyEnvDenyPrefix). It is the
// belt-and-suspenders layer sanitizeVerifyEnv applies BEFORE the allow-list, so
// a denied key is dropped regardless of any allow-rule. It mirrors the runner's
// gateEnvDenied.
func verifyEnvDenied(key string) bool {
	if _, ok := verifyEnvDeny[key]; ok {
		return true
	}
	for _, p := range verifyEnvDenyPrefix {
		if strings.HasPrefix(key, p) {
			return true
		}
	}
	return false
}

// redactVerifyGoEnvUserinfo strips embedded URL userinfo from a GO* env value.
// The value may be a list of proxy entries separated by ',' (fall through on
// 404/410) or '|' (fall through on any error) per the GOPROXY protocol
// (https://go.dev/ref/mod#goproxy-protocol); both separators and the entry
// order are preserved exactly.
func redactVerifyGoEnvUserinfo(value string) string {
	var b strings.Builder
	start := 0
	for i := 0; i < len(value); i++ {
		if c := value[i]; c == ',' || c == '|' {
			b.WriteString(redactVerifyURLEntryUserinfo(value[start:i]))
			b.WriteByte(c)
			start = i + 1
		}
	}
	b.WriteString(redactVerifyURLEntryUserinfo(value[start:]))
	return b.String()
}

// redactVerifyURLEntryUserinfo returns entry with any embedded URL userinfo
// removed. net/url.Parse populates URL.User only when the entry has a scheme,
// so non-URL forms (off, direct, a bare 'user:pass@host', or a parse error)
// pass through verbatim.
func redactVerifyURLEntryUserinfo(entry string) string {
	u, err := url.Parse(entry)
	if err != nil || u.Scheme == "" || u.User == nil {
		return entry
	}
	u.User = nil
	return u.String()
}

// runVerifyInWorktree executes `sh -c command` in dir under a bounded
// context, returning the exit code (-1 when the command could not be run
// or was killed), the combined output, and whether the deadline fired.
//
// The child is placed in its own process group and the whole group is
// SIGKILLed on cancellation. SIGKILL to the direct child alone leaves
// grandchildren (a `go test` or `make` subprocess) holding the inherited
// stdout pipe open, and CombinedOutput then blocks forever waiting for an
// EOF that never comes — the same hazard the runner's runBoundedGateCommand
// documents and mitigates the same way.
func runVerifyInWorktree(ctx context.Context, dir, command string, timeout time.Duration) (int, string, bool) {
	childCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.CommandContext(childCtx, "sh", "-c", command) //nolint:gosec
	cmd.Dir = dir
	// The command string comes from the repository's committed spec, so the
	// child never inherits the doctor process's credentials (see above).
	cmd.Env = sanitizedVerifyEnv()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process != nil {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
		return nil
	}

	output, cmdErr := cmd.CombinedOutput()
	exitCode := 0
	if cmdErr != nil {
		var exitErr *exec.ExitError
		if errors.As(cmdErr, &exitErr) {
			exitCode = exitErr.ExitCode()
		} else {
			exitCode = -1
		}
	}
	// The deadline is only a TIMEOUT verdict when it actually cost the command
	// its run. Classifying on childCtx.Err() alone races: a command that exits
	// 0 microseconds before the deadline fires would be reported timedOut with
	// exitCode 0, turning a real pass into a spurious preflight fail. Requiring
	// cmdErr != nil removes that window — a successful run never carries one.
	timedOut := cmdErr != nil && errors.Is(childCtx.Err(), context.DeadlineExceeded)
	return exitCode, string(output), timedOut
}

// outputTail returns the last verifyOutputTailLines lines of s, further
// bounded to verifyOutputTailBytes, marking any truncation explicitly.
func outputTail(s string) string {
	trimmed := strings.TrimRight(s, "\n")
	if trimmed == "" {
		return "(no output)"
	}
	truncated := false
	lines := strings.Split(trimmed, "\n")
	if len(lines) > verifyOutputTailLines {
		lines = lines[len(lines)-verifyOutputTailLines:]
		truncated = true
	}
	tail := strings.Join(lines, "\n")
	if len(tail) > verifyOutputTailBytes {
		tail = tail[len(tail)-verifyOutputTailBytes:]
		truncated = true
	}
	if truncated {
		return "[output truncated] " + tail
	}
	return tail
}

// checkVerifyCommandGated is the doctor entry point for the `verify command`
// rung, and the DEFAULT-DENY gate in front of it.
//
// Every other doctor rung reads bytes or queries a service; this one executes a
// command string supplied by the checkout under inspection. `doctor` is the
// first thing an operator runs against a repository — including one they have
// just cloned and not yet read — so executing that string by default would make
// `fishhawk doctor` a code-execution primitive for any repository whose
// `.fishhawk/workflows.yaml` an attacker controls. Under Fishhawk's
// lethal-trifecta and uncontrolled-egress threat model the credential stripping
// in sanitizeVerifyEnv bounds what the child can STEAL, but nothing in the CLI
// bounds what it can SEND: the child inherits the operator's network position,
// and the operator's machine is a strictly higher-value execution context than
// the runner's. So execution is off unless the operator asks for it by name.
//
// Precedence: --skip-verify-command wins over --run-verify-command, so an alias
// or wrapper script that opts in can always be overridden on one invocation.
// Both non-executing paths are a warn that names the flag which changes the
// outcome — the rung stays visible on every `doctor` run rather than silently
// disappearing, which is what #2485 is about.
func checkVerifyCommandGated(workingDir string, optIn, skip bool, maxTimeout time.Duration) checkResult {
	if skip {
		return checkVerifyCommand(workingDir, true, maxTimeout)
	}
	if !optIn {
		return checkResult{
			label:  verifyRungLabel,
			detail: "not executed (opt-in)",
			status: "warn",
			remediate: "this rung EXECUTES the command your repository's committed " +
				".fishhawk/workflows.yaml configures as executor.verify.command, so it is off by " +
				"default and never runs code from a checkout you have not reviewed; pass " +
				"--run-verify-command to execute it in a throwaway detached worktree at HEAD",
		}
	}
	return checkVerifyCommand(workingDir, false, maxTimeout)
}

// checkVerifyCommand is the `verify command` doctor rung: it EXECUTES the
// spec's configured `executor.verify.command` in a throwaway detached git
// worktree at HEAD and reports the result before any run is started.
//
// It is reached only through checkVerifyCommandGated, which owns the
// default-deny opt-in gate; `skip` here is the explicit --skip-verify-command
// opt-out.
//
// The outcome table, exhaustively:
//
//   - skip flag set                             -> warn (no subprocess spawned)
//   - no spec / read / resolve / parse error    -> warn (checkSpec and
//     `fishhawk validate` are the authorities on a broken spec; a doctor
//     rung must never be the thing that reports one as a hard fail)
//   - no verify block / empty command           -> warn (the preset
//     explicitly permits removing the block, so this can never be a fail)
//   - git unavailable / not a work tree /
//     HEAD unresolvable / worktree add failed   -> warn (the rung could
//     not reproduce the runner's tree; that is not the operator's spec
//     being wrong)
//   - every command exits 0                     -> ok
//   - any command exits non-zero                -> FAIL, naming WHICH
//   - any command exceeds the deadline          -> FAIL, naming WHICH
//
// Per the operator's binding condition 2, EVERY distinct command runs, the
// effective timeout cap applies PER COMMAND rather than to the collection,
// and the rung is ok only if all of them pass.
func checkVerifyCommand(workingDir string, skip bool, maxTimeout time.Duration) checkResult {
	label := verifyRungLabel
	if skip {
		return checkResult{label: label, detail: "skipped by --skip-verify-command", status: "warn",
			remediate: "drop --skip-verify-command to execute the spec's verify command in a clean worktree"}
	}

	candidates, state := collectVerifyCommands(workingDir)
	switch state {
	case verifySpecNoSpec:
		return checkResult{label: label, detail: "no spec found", status: "warn",
			remediate: "create .fishhawk/workflows.yaml (see docs/spec/workflows-v0.md)"}
	case verifySpecReadError:
		return checkResult{label: label, detail: "spec read error", status: "warn",
			remediate: "fix the read error on .fishhawk/workflows.yaml; `fishhawk validate` is the authority"}
	case verifySpecResolveError:
		return checkResult{label: label, detail: "spec resolve error", status: "warn",
			remediate: "run `fishhawk validate` for details"}
	case verifySpecParseError:
		return checkResult{label: label, detail: "spec parse error", status: "warn",
			remediate: "run `fishhawk validate` for details"}
	case verifySpecNoVerifyBlock:
		return checkResult{label: label, detail: "no verify block configured", status: "warn",
			remediate: "the preset permits removing the verify block, so no test gate will run after the " +
				"implement agent exits; add executor.verify.command to gate the produced tree"}
	case verifySpecEmptyCommand:
		return checkResult{label: label, detail: "verify block declares an empty command", status: "warn",
			remediate: "set executor.verify.command to your repository's test command, or remove the " +
				"verify block entirely"}
	case verifySpecRunnable:
		// fall through to execution.
	}

	if maxTimeout <= 0 {
		maxTimeout = defaultVerifyTimeout
	}

	for _, c := range candidates {
		// Provision a FRESH worktree PER COMMAND, not once for the whole
		// loop (#2485 implement review, high/correctness). Sharing one
		// worktree lets an earlier command leave an untracked artifact
		// behind that a later command then reads, so the later command
		// passes here while still failing in the runner — a FALSE GREEN in
		// the very rung that exists to catch gitignored-dependency
		// failures. Per-command provisioning is also the faithful model:
		// the runner gives each STAGE its own worktree, and these
		// candidates are collected across stages.
		//
		// Provisioning and the verify child get SEPARATE contexts, and the
		// provisioning one is cancelled the instant provisioning returns
		// (#2505). Sharing one context would let the provisioning deadline
		// reach the child and kill a healthy command mid-run, misreporting it
		// as a timeout fail — the thing the additive headroom exists to avoid.
		// Each candidate gets a FRESH provisioning budget for the same reason
		// it already gets a fresh worktree: a slow first checkout must not
		// shrink the second candidate's budget.
		effective := effectiveVerifyTimeout(maxTimeout, c.timeout)
		provBudget := verifyProvisionTimeout(effective)
		provCtx, provCancel := context.WithTimeout(context.Background(), provBudget)
		worktree, cleanup, err := provisionDoctorWorktree(provCtx, workingDir)
		provDeadlineFired := errors.Is(provCtx.Err(), context.DeadlineExceeded)
		provCancel()
		if err != nil {
			remediate := "the verify command was not executed: " + err.Error()
			if provDeadlineFired {
				remediate = fmt.Sprintf("the verify command was not executed: provisioning the "+
					"throwaway worktree (not the verify command itself) exceeded its %s budget: %v; "+
					"that budget is the effective per-command cap (%s) plus %s of checkout headroom, "+
					"so raise --verify-timeout to raise it",
					provBudget, err, effective, verifyProvisionHeadroom)
			}
			return checkResult{label: label, detail: "clean worktree unavailable", status: "warn",
				remediate: remediate}
		}
		res, done := func() (checkResult, bool) {
			defer cleanup()
			// A fresh background context: the child derives its OWN deadline
			// from effective inside runVerifyCandidate.
			return runVerifyCandidate(context.Background(), worktree, c, effective)
		}()
		if done {
			return res
		}
	}

	names := make([]string, 0, len(candidates))
	for _, c := range candidates {
		names = append(names, fmt.Sprintf("%q", c.command))
	}
	return checkResult{
		label:  label,
		detail: strings.Join(names, ", ") + " passed (clean worktree)",
		status: "ok",
	}
}

// runVerifyCandidate executes ONE candidate command in an already-provisioned
// throwaway worktree. It returns (result, true) when the candidate produced a
// terminal verdict for the whole rung (timeout or non-zero exit) and
// (zero, false) when the command passed and the loop should continue.
//
// Split out of checkVerifyCommand so each candidate's worktree cleanup can run
// via defer at the end of ITS OWN iteration rather than accumulating until the
// enclosing function returns (#2485).
//
// effective is the ALREADY-RESOLVED per-command cap (effectiveVerifyTimeout),
// passed in rather than recomputed so checkVerifyCommand can size the
// provisioning budget from the same number (#2505).
func runVerifyCandidate(ctx context.Context, worktree string, c verifyCandidate, effective time.Duration) (checkResult, bool) {
	const label = "verify command"

	exitCode, output, timedOut := runVerifyInWorktree(ctx, worktree, c.command, effective)
	if timedOut {
		return checkResult{
			label:  label,
			detail: fmt.Sprintf("%q (stage %s) timed out after %s", c.command, c.stage, effective),
			status: "fail",
			remediate: fmt.Sprintf("ran in the throwaway worktree %s and exceeded %s; "+
				"raise executor.verify.timeout or --verify-timeout, or make the command faster. "+
				"Note %s.\noutput tail:\n%s",
				worktree, effective, freshWorktreeCaveat, outputTail(output)),
		}, true
	}
	if exitCode != 0 {
		return checkResult{
			label:  label,
			detail: fmt.Sprintf("%q (stage %s) exited %d", c.command, c.stage, exitCode),
			status: "fail",
			remediate: fmt.Sprintf("ran in the throwaway worktree %s: %s, so a command that passes in "+
				"your checkout can still fail here. Commit whatever it needs, or change the command.\n"+
				"output tail:\n%s",
				worktree, freshWorktreeCaveat, outputTail(output)),
		}, true
	}
	return checkResult{}, false
}
