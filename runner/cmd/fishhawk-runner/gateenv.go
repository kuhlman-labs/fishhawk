package main

import (
	"net/url"
	"os"
	"strings"

	"github.com/kuhlman-labs/fishhawk/runner/internal/agent"
)

// ADR-029 (#650) item 4 — gate-subprocess credential stripping.
//
// The compile/test/verify gates execute committed AGENT-AUTHORED code
// (`go vet`, `go test`, and the spec-supplied `sh -c <verifyCmd>`). If those
// children inherited the runner's process environment (os.Environ()), agent
// code would see the runner's secrets: the GitHub App installation token
// (FISHHAWK_GITHUB_TOKEN / GITHUB_TOKEN / GH_TOKEN), the agent API keys
// (ANTHROPIC_API_KEY / OPENAI_API_KEY), and the MCP backend token
// (FISHHAWK_API_TOKEN). That is the lethal-trifecta shape: agent code + network
// + runner credentials. sanitizedGateEnv builds a minimal environment with the
// secrets stripped so no runner credential is visible to gate code.
//
// The policy is DEFAULT-DENY (allow-list), not denylist-only: an entry survives
// only if its key is explicitly recognized as a system essential or a Go
// toolchain variable. A secret env var added to the runner LATER is dropped
// automatically because it will not be on the allow-list — a denylist would
// silently leak any newly-introduced secret until someone remembered to add it.
// The explicit denylist below is belt-and-suspenders: it guarantees the known
// secret keys are dropped even if some future allow-rule would otherwise admit
// one of them.

// gateEnvAllowExact is the set of system-essential variable names the Go
// build/test toolchain (and the spec verify command) needs to run: PATH to
// find `go`/`git`/the C compiler, HOME for the default GOPATH/GOCACHE when
// those are unset, plus the usual locale/terminal/temp essentials.
var gateEnvAllowExact = map[string]struct{}{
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

// gateEnvAllowGo is the explicit set of Go toolchain / runtime variable names
// admitted by EXACT match. It replaces an earlier bare "GO" allow-prefix, which
// was broader than the Go namespace it was written for: GOOGLE_API_KEY,
// GOOGLE_APPLICATION_CREDENTIALS, and every other GOOGLE_* value matched it and
// passed through verbatim (the redactGoEnvUserinfo transform only rewrites
// URL-shaped values, so a bare API key was forwarded unchanged) — #2504. The set
// is the union of `go env` output and the GO-prefixed names in
// `go help environment` on the Go toolchain this repo pins, plus the runtime
// knobs the bare prefix used to admit (GOMAXPROCS/GOGC/GOTRACEBACK/GOMEMLIMIT).
// GOLANGCI_LINT_CACHE is admitted too so an operator's inherited linter-cache
// path survives; on the runner withIsolatedLintCache strips any inherited value
// and appends its own AFTER sanitization (#1796), so admitting it here is
// behaviour-neutral. Kept sorted, one per line, and pinned IDENTICAL to
// cli/cmd/fishhawk/doctor_verify.go's verifyEnvAllowGo by
// TestGateEnvListsMatchCLICopy — adding a Go variable means adding it to BOTH.
var gateEnvAllowGo = map[string]struct{}{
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

// gateEnvAllowPrefix lists key prefixes admitted wholesale: every CGO_* var and
// every LC_* locale var. The Go toolchain namespace is NO LONGER a prefix rule
// (see gateEnvAllowGo) — a bare "GO" prefix also admitted GOOGLE_* credentials.
//
// An allowed GO* value can be URL-valued (notably GOPROXY/GOSUMDB), and an
// operator may embed userinfo credentials in that URL (scheme://user:pass@host).
// Those credentials would otherwise be visible to the agent-authored code the
// gates execute, re-opening the #940 gap that #931's allow-list preserved.
// Before a GO* value reaches gate code, sanitizeEnv runs it through
// redactGoEnvUserinfo, which strips embedded userinfo from each credentialed URL
// entry while keeping the proxy host/path so dependency resolution still works.
// Non-URL GO* forms (off, direct, bare host, GOFLAGS, GOPATH, GO111MODULE, …)
// pass through byte-identical.
var gateEnvAllowPrefix = []string{"CGO_", "LC_"}

// gateEnvDeny is the explicit known-secret denylist (belt-and-suspenders on top
// of the default-deny allow-list). These keys are dropped unconditionally.
// The last three entries are not secrets: they are the #3315 scoped-verify
// control variables (verifyPackagesEnvVar / verifyLockOwnerEnvVar) and the
// ADR-063 / #2134 lock-location override (verifyLockPathEnvVar). The PRIMARY
// protection for them is the default-deny allow-list — none of the names is on
// gateEnvAllowExact, gateEnvAllowGo, nor gateEnvAllowPrefix (which is CGO_/LC_
// only), so an ambient value is ALREADY dropped and these entries are redundant
// defence. They are listed anyway so a future allow-rule that re-widened (the
// #2504 shape) could not silently let an agent's ambient value narrow the
// runner's authoritative pre-push gate, claim runner-kind ownership of the
// verify lock, or re-key the lock to a path nothing else contends on (which
// would reopen #2645 while looking locked). Because BOTH layers hold independently, the attainable
// counterfactual for this control mutates BOTH — widen the allow-list AND
// delete these entries — which is what TestGateEnvBothLayersStripVerifyControls
// documents and gateenv_test.go's counterfactual note records.
//
// Note honestly what this does NOT do: the agent's OWN shell environment is not
// the runner's, so an agent can still set either variable in its own shell. The
// refusal is a CONTENTION guard, not an adversarial control. What an agent
// cannot do is narrow the AUTHORITATIVE gate: the runner invokes that one
// itself with the packages variable unset.
//
// agent.RunAgentEnvVar (FISHHAWK_RUN_AGENT, #3945) is the run-agent marker the
// adapters stamp on every agent spawn. Default-deny already drops it (no allow
// rung admits FISHHAWK_*), so this entry is the same redundant defence: an
// operator's ambient marker, or one inherited by a runner spawned under an
// agent, can never reach the verify gate, where scripts/test-is-run-agent and
// TestIsRunAgentMatchesAcceptanceTreePath run and where a reached marker would
// flip their "operator" cases once scripts/is-run-agent reads it (#3947).
//
// verifyAbsorbNonceEnvVar (FISHHAWK_VERIFY_ABSORB_NONCE, #4229) is the
// per-invocation nonce that gates scripts/test's flake-absorption attest and,
// since #5825, its patch-coverage attest (ADR-157 D2(b)). The runner injects a
// FRESH value through extraEnv, appended after this sanitization, at exactly
// these sites:
//
//   - runVerifyFixLoop: the (c2) full re-verify and the #5693 direct full
//     form (each also the absorb's decidingNonce); every slice-gate hooked
//     verify (the decidingNonce only when the hook widened it to full); and
//     the empty-package-set full form, which gets a patch-coverage nonce only
//     (decidingNonce stays "", so it never absorbs);
//   - runVerifyGateCommittedAttested: EACH runVerifyCommittedTree execution of
//     the single-shot committed gate (the initial run and every re-run), the
//     attest parsed from the deciding execution only;
//   - mergeCandidateVerify: every EXECUTED merge-candidate pass, depth-1 and
//     train.
//
// No other verify carries one: the scoped pre-pass, the absorb re-run, the
// #960 strict re-verify and the plain runVerifyGateCommitted wrapper. This
// entry (redundant with default-deny, like the three above) keeps an ambient
// value from ever reaching any gate child, where a known value would let
// printed output forge either attest. scripts/test captures and unsets the
// variable before any child runs, and prints no nonce-bearing line until
// every `go test` child of the run has exited (#5825 approval condition 1):
// a test that reads the output stream back cannot learn the nonce from it.
// Its EXIT trap stops a live narrow lane only best effort, so an abort that
// had to stop one prints NO patchcov line rather than risk a surviving child
// (scripts/README.md § "Patch-coverage attest (#5825)").
var gateEnvDeny = map[string]struct{}{
	"FISHHAWK_GITHUB_TOKEN": {},
	"FISHHAWK_GITLAB_TOKEN": {},
	"GITHUB_TOKEN":          {},
	"GH_TOKEN":              {},
	"ANTHROPIC_API_KEY":     {},
	"OPENAI_API_KEY":        {},
	"FISHHAWK_API_TOKEN":    {},
	verifyPackagesEnvVar:    {},
	verifyLockOwnerEnvVar:   {},
	verifyLockPathEnvVar:    {},
	agent.RunAgentEnvVar:    {},
	verifyAbsorbNonceEnvVar: {},
}

// gateEnvDenyPrefix lists key prefixes dropped unconditionally — the
// belt-and-suspenders layer on top of the default-deny allow-list. There is no
// Go toolchain variable named GOOGLE_*, so this entry is unambiguous: it keeps
// GOOGLE_API_KEY / GOOGLE_APPLICATION_CREDENTIALS (and any future GOOGLE_*
// credential) out of gate children even if a later allow-rule re-widens (#2504).
var gateEnvDenyPrefix = []string{"GOOGLE_"}

// gateEnvGitConfigPins neutralizes global and system git config for every gate
// subprocess by pinning both git config-file environment variables at /dev/null
// (git reads an empty configuration from an empty file rather than erroring;
// git-config(1) ENVIRONMENT). It exists because #912 / #3102: a gate child's
// temp-repo `git commit` must not inherit the OPERATOR's global
// commit.gpgsign + gpg.ssh.program, whose signing agent may be unavailable —
// when it is, every such commit fails and the stage is misclassified category B
// (#3102, run 34252f17 / #2929).
//
// Default-deny alone does NOT achieve this: the allow-list loop drops any
// inherited GIT_CONFIG_GLOBAL / GIT_CONFIG_SYSTEM (neither key is on the
// gate allow-list), but HOME IS allow-listed, so with GIT_CONFIG_GLOBAL unset git
// falls back to $HOME/.gitconfig and picks the operator's settings back up. The
// pin closes that fallback. It is a no-op on CI, where neither config file
// exists, and matches the mitigation scripts/test — the very command the
// runner's verify gate runs — has exported since #912.
//
// NewCommand filters runner Git separately. Clone and build-source reads
// pin both files themselves. The final commit and ordinary push also take
// sanitized gate entries accepted by gateEnvAllowed, excluding these pins.
// Adding a gate allow-list entry therefore widens both hook environments.
//
// Kept IDENTICAL to cli/cmd/fishhawk/doctor_verify.go's verifyEnvGitConfigPins
// by TestGateEnvListsMatchCLICopy — editing one copy fails the runner suite.
var gateEnvGitConfigPins = []string{
	"GIT_CONFIG_GLOBAL=/dev/null",
	"GIT_CONFIG_SYSTEM=/dev/null",
}

// sanitizedGateEnv returns the allow-listed environment to assign to a gate
// subprocess's cmd.Env. Assigning a non-nil cmd.Env replaces the child's
// environment wholesale (os/exec.Cmd.Env: "If Env is nil, the new process uses
// the current process's environment."), so the child sees only these entries.
func sanitizedGateEnv() []string {
	return sanitizeEnv(os.Environ())
}

// sanitizeEnv applies the default-deny allow-list to base (a slice of "KEY=VALUE"
// entries). It is the testable inner core of sanitizedGateEnv.
func sanitizeEnv(base []string) []string {
	out := make([]string, 0, len(base)+len(gateEnvGitConfigPins))
	for _, kv := range base {
		eq := strings.IndexByte(kv, '=')
		if eq <= 0 {
			// No '=' (malformed) or empty key — not a usable assignment; drop.
			continue
		}
		key := kv[:eq]
		if gateEnvDenied(key) {
			continue
		}
		if gateEnvAllowed(key) {
			if strings.HasPrefix(key, "GO") {
				// Redact embedded URL userinfo (e.g. credentials in a GOPROXY
				// URL) before it reaches gate code; non-URL values are
				// unchanged, so kv is reconstructed byte-identical in that case.
				out = append(out, key+"="+redactGoEnvUserinfo(kv[eq+1:]))
				continue
			}
			out = append(out, kv)
		}
	}
	// Pin git config-file env to /dev/null AFTER the allow-list loop. GIT_CONFIG_*
	// is outside the gate allow-list, so the loop dropped inherited values. The
	// append therefore REPLACES rather than duplicates it, and cannot produce a
	// second entry the platform's undocumented Cmd.Env dedup could resolve to the
	// ambient value. Do NOT add these keys to gateEnvAllowExact: admitting the
	// inherited value would defeat the determinism the pin exists for.
	return append(out, gateEnvGitConfigPins...)
}

// redactGoEnvUserinfo strips embedded URL userinfo from a GO* env value. The
// value may be a list of proxy entries separated by ',' (fall through on
// 404/410) or '|' (fall through on any error) per the GOPROXY protocol
// (https://go.dev/ref/mod#goproxy-protocol); both separators and the entry
// order are preserved exactly. Each entry is redacted independently and the
// transform is pure/deterministic so the gate env stays replay-stable.
func redactGoEnvUserinfo(value string) string {
	var b strings.Builder
	start := 0
	for i := 0; i < len(value); i++ {
		if c := value[i]; c == ',' || c == '|' {
			b.WriteString(redactURLEntryUserinfo(value[start:i]))
			b.WriteByte(c)
			start = i + 1
		}
	}
	b.WriteString(redactURLEntryUserinfo(value[start:]))
	return b.String()
}

// redactURLEntryUserinfo returns entry with any embedded URL userinfo removed.
// It rewrites only entries that parse as a credentialed URL — one with both a
// scheme AND non-nil userinfo. net/url.Parse populates URL.User only when the
// entry has a scheme, so non-URL forms (off, direct, a bare 'user:pass@host'
// with no scheme, or a parse error) have User==nil and pass through verbatim.
// Setting URL.User=nil drops the userinfo and its '@', yielding
// 'scheme://host/path' (https://pkg.go.dev/net/url#URL.String).
func redactURLEntryUserinfo(entry string) string {
	u, err := url.Parse(entry)
	if err != nil || u.Scheme == "" || u.User == nil {
		return entry
	}
	u.User = nil
	return u.String()
}

// withIsolatedLintCache returns a copy of env with GOLANGCI_LINT_CACHE forced to
// cacheDir, dropping any inherited GOLANGCI_LINT_CACHE= entry first so the
// override cannot be undercut by an ambient value regardless of the platform's
// os/exec.Cmd duplicate-key env semantics (which are not documented to be
// "last wins"; see https://pkg.go.dev/os/exec#Cmd — Env is passed as-is with no
// dedup guarantee).
//
// golangci-lint keys its issue cache by package CONTENT, which is
// path-INDEPENDENT, but stores each finding's ABSOLUTE position, and it shares
// one cache dir across processes when GOLANGCI_LINT_CACHE is unset (falling back
// to os.UserCacheDir()/golangci-lint). So an identical package linted in another
// worktree inherits that tree's paths, and the //nolint processor then resolves
// suppressions against the OTHER tree's file: run A's cached lint results could
// surface in run B's strict re-verify — a spurious category-B (#1796).
// Isolating the linter cache per verify-gate invocation makes that leak
// impossible. Host `scripts/test lint` derives its own per-checkout cache for
// the same reason (#5151). GOCACHE is deliberately left SHARED: the Go build
// cache is SAFE across worktrees (a hit is keyed by an action ID covering every
// input, so it can never serve a stale artifact), and sharing it keeps the
// standard library and module-cache dependencies warm; only the linter analysis
// re-runs cold. It is NOT path-independent, though: without -trimpath cmd/go
// hashes the package directory into each compile action ID (go1.25.6
// src/cmd/go/internal/work/exec.go buildActionID, `dir %s`), so a workspace
// package compiled in a fresh per-run worktree path misses and adds new entries
// every run — the unbounded host growth #3901 measured and `scripts/dev
// gocache` bounds.
func withIsolatedLintCache(env []string, cacheDir string) []string {
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		if strings.HasPrefix(kv, "GOLANGCI_LINT_CACHE=") {
			continue
		}
		out = append(out, kv)
	}
	return append(out, "GOLANGCI_LINT_CACHE="+cacheDir)
}

// gateEnvAllowed reports whether key is on the allow-list: a system essential
// (gateEnvAllowExact), a Go toolchain/runtime name (gateEnvAllowGo), or an
// allowed prefix (gateEnvAllowPrefix). It does NOT consult the denylist — that
// is a separate layer applied first in sanitizeEnv — so a test that restores a
// broadening allow-rule turns red on this predicate alone.
func gateEnvAllowed(key string) bool {
	if _, ok := gateEnvAllowExact[key]; ok {
		return true
	}
	if _, ok := gateEnvAllowGo[key]; ok {
		return true
	}
	for _, p := range gateEnvAllowPrefix {
		if strings.HasPrefix(key, p) {
			return true
		}
	}
	return false
}

// gateEnvDenied reports whether key is on the known-secret denylist: an exact
// match (gateEnvDeny) or a denied prefix (gateEnvDenyPrefix). It is the
// belt-and-suspenders layer sanitizeEnv applies BEFORE the allow-list, so a
// denied key is dropped regardless of any allow-rule.
func gateEnvDenied(key string) bool {
	if _, ok := gateEnvDeny[key]; ok {
		return true
	}
	for _, p := range gateEnvDenyPrefix {
		if strings.HasPrefix(key, p) {
			return true
		}
	}
	return false
}

// appendGateExtraEnv folds the runner's post-sanitization env injections
// (#3315) into a gate child's environment, applying each "KEY=VALUE" entry with
// the SAME drop-then-append discipline withIsolatedLintCache uses: any
// same-named survivor is removed first, so the injected entry REPLACES it and
// cannot be undercut by the platform's undocumented duplicate-key resolution
// (https://pkg.go.dev/os/exec#Cmd — Env is passed as-is with no dedup
// guarantee).
//
// An entry with no '=' or an empty key is not a usable assignment and is
// DROPPED, matching sanitizeEnv's treatment of the same malformed shape rather
// than passing a byte the child would parse unpredictably.
//
// This does not widen the allow-list: the values here are ones the runner chose
// in code (the scoped-verify package set, the verify-lock owner marker), and an
// AMBIENT value of either name was already stripped by sanitizeEnv — both are
// on gateEnvDeny and on none of the allow-lists.
func appendGateExtraEnv(env []string, extra []string) []string {
	if len(extra) == 0 {
		return env
	}
	out := env
	for _, kv := range extra {
		eq := strings.IndexByte(kv, '=')
		if eq <= 0 {
			continue
		}
		out = dropEnvKey(out, kv[:eq])
		out = append(out, kv)
	}
	return out
}
