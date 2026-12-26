package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

/*
 * Acceptance target-identity gate + preview provisioning hook
 * (E31.18 / #1569). Acceptance validates the RUNNING INSTANCE at the
 * spec-declared egress.target_hosts — which, without this gate, is
 * whatever build happens to answer there (in the dogfood spec: the
 * orchestrating fishhawkd running current main). Before the acceptance
 * agent spawns, the runner:
 *
 *   resolve   — picks the provisioner (ADR-086 decision 4 / #3796). The
 *               acceptance stage's declared target.provisioner, served on
 *               the prompt as acceptance_provisioner, NAMES an
 *               operator-registered provisioner this runner resolves from
 *               its own env: FISHHAWK_ACCEPTANCE_PROVISIONER_<NAME>_CMD /
 *               _TEARDOWN_CMD / _TIMEOUT_SECS / _READY_TIMEOUT_SECS (NAME
 *               uppercased). The reserved `none` declares an externally
 *               managed target: nothing is provisioned, the identity gate
 *               still runs. A declaration beats the legacy
 *               FISHHAWK_ACCEPTANCE_PREVIEW_* variables (logged
 *               acceptance_provisioner_legacy_ignored); an undeclared stage
 *               keeps the legacy variables exactly as before. The
 *               resolution is logged acceptance_provisioner_resolved with the
 *               provisioner NAME and source only, never a command; a declared
 *               name with no registered _CMD (or a malformed / reserved-suffix
 *               name) fails category-C acceptance_provisioner_unregistered
 *               naming the missing variable. A served target.provision
 *               (ADR-160, source spec_argv) is instead the stage's ONLY
 *               command source: supply switch, checkout check, argv exec and
 *               strict identity are described in specprovision.go. The named
 *               and legacy sources log acceptance_provisioner_deprecated_source
 *               on a runner dispatched with a working_dir.
 *   provision — when a provision command resolved, runs it via `sh -c` in
 *               the operator's dispatch working_dir (falling back to the
 *               runner cwd when none was dispatched) with
 *               FISHHAWK_PREVIEW_SHA / FISHHAWK_PREVIEW_TARGET_HOST in its
 *               env so the operator's hook can build+serve the merge
 *               candidate. Anchoring to the dispatch checkout (not the
 *               runner-inherited fishhawk-mcp cwd) is what makes a RELATIVE
 *               hook command resolve the operator's .env-carrying checkout
 *               from a worktree-launched session (#1746). A stage whose
 *               target opts into the per-stage environment
 *               (target.stage_environment, ADR-115 / #4019) also passes
 *               FISHHAWK_STAGE_PORT_BASE / FISHHAWK_STAGE_NAMESPACE /
 *               FISHHAWK_STAGE_ID (gcfg.stageEnv) to provision AND teardown,
 *               appended last so they win over any ambient value; with no
 *               opt-in stageEnv is nil and the hook env is unchanged.
 *   readiness — polls probeTargetIdentity until the target serves the
 *               expected head SHA or the ready budget expires.
 *   gate      — verified proceeds; stale/unreachable (and a provision
 *               failure) fail the stage category-C BEFORE any spawn; a
 *               MISSING expectation (older backend, or backend-side ledger
 *               resolution failure) also fails category-C
 *               acceptance_expected_head_unresolved before provisioning
 *               (#3091); unverifiable (the target answered but exposes no
 *               build identifier) warns and proceeds unless the spec
 *               provisioner requires identity. Admission seeds the watch.
 *   teardown  — the resolved teardown command runs best-effort
 *               and at most ONCE (sync.Once). On the spawn path the call site
 *               runs it SYNCHRONOUSLY after the watch stops and BEFORE
 *               the runner's first terminal egress (trace, transcript,
 *               verdict), logging acceptance_preview_released{outcome}: any
 *               terminal egress can settle the stage and free the shared
 *               local-acceptance slot, and the next acceptance's provision
 *               must not race this one's removal of the shared fixed preview
 *               worktree (#4308). A defer at the call site stays as the
 *               fallback for every pre-spawn failure return and the cancel
 *               path. It runs DETACHED from the
 *               runner's cancellation (context.WithoutCancel) but still
 *               bounded by the provision timeout (#3394): exec.CommandContext
 *               refuses to Start on an already-done context, so a stage
 *               cancelled or killed mid-validation (the SIGTERM chain from the
 *               MCP verb) would otherwise have its teardown refused and leak
 *               the preview instance on the target port. Because it now gates
 *               the verdict, runPreviewCommand hard-bounds it: the hook runs
 *               in its own process group, SIGKILLed as a group on timeout,
 *               and WaitDelay stops a pipe-holding grandchild from holding
 *               the output read past the bound. The residual is a
 *               SIGKILL of the runner process itself, which no defer survives
 *               — covered only when the operator's provision hook reclaims the
 *               target slot on the NEXT provision. A teardown failure logs an
 *               event and never changes the stage outcome.
 *
 * The probe dials DIRECT from the runner process, never through the
 * ADR-050 egress proxy — the proxy contains the agent, not the runner.
 * The FISHHAWK_ACCEPTANCE_PREVIEW_* and FISHHAWK_ACCEPTANCE_PROVISIONER_*
 * variables are runner-process config and never reach the agent:
 * acceptenv's default-deny allow-list drops them by omission (asserted in
 * acceptance_test.go). Command text never leaves this process through the
 * gate's own events; a FAILING hook's output tail (which may echo its
 * command) is the documented residual, so a registered command must reach
 * secrets through env indirection, never inline.
 */

// Pre-spawn category-C failure reasons the gate maps probe/provision
// outcomes onto (main.go emits them as runner_failed events).
const (
	acceptanceReasonTargetStale   = "acceptance_target_stale"
	acceptanceReasonTargetUnreach = "acceptance_target_unreachable"
	// acceptanceReasonHeadUnresolved fails a declared-target acceptance stage
	// pre-spawn when the backend sent NO expected head SHA (#3091). It
	// byte-mirrors the verb-side constant of the same name in
	// backend/internal/mcpserver/acceptance_target.go, so a dispatch that
	// bypasses the verb (github_actions runner_kind, or an older MCP) refuses
	// for the same named reason instead of validating whatever answers at the
	// shared slot.
	acceptanceReasonHeadUnresolved   = "acceptance_expected_head_unresolved"
	acceptanceReasonProvisionFailed  = "acceptance_preview_provision_failed"
	acceptanceEventTeardownMissing   = "acceptance_preview_teardown_missing"
	previewCmdEnv                    = "FISHHAWK_ACCEPTANCE_PREVIEW_CMD"
	previewTeardownCmdEnv            = "FISHHAWK_ACCEPTANCE_PREVIEW_TEARDOWN_CMD"
	previewProvisionTimeoutSecsEnv   = "FISHHAWK_ACCEPTANCE_PREVIEW_TIMEOUT_SECS"
	previewReadyTimeoutSecsEnv       = "FISHHAWK_ACCEPTANCE_PREVIEW_READY_TIMEOUT_SECS"
	defaultPreviewProvisionTimeout   = 300 * time.Second
	defaultPreviewReadyTimeout       = 60 * time.Second
	defaultPreviewPollInterval       = 2 * time.Second
	defaultPreviewQuickPollInterval  = 500 * time.Millisecond
	defaultPreviewQuickProbeAttempts = 3
)

// Named-provisioner registry (ADR-086 decision 4 / #3796). The acceptance
// stage's declared target.provisioner is a NAME; the runner host registers
// the commands under FISHHAWK_ACCEPTANCE_PROVISIONER_<UPPER(name)>_<suffix>.
const (
	provisionerRegistryPrefix         = "FISHHAWK_ACCEPTANCE_PROVISIONER_"
	provisionerCmdSuffix              = "_CMD"
	provisionerTeardownCmdSuffix      = "_TEARDOWN_CMD"
	provisionerTimeoutSecsSuffix      = "_TIMEOUT_SECS"
	provisionerReadyTimeoutSecsSuffix = "_READY_TIMEOUT_SECS"
	// provisionerNone is the reserved declaration for an externally managed
	// target: nothing is provisioned and no registry variable is consulted.
	provisionerNone = "none"

	// provisionerSource* name where the gate's provisioning came from; the
	// acceptance_provisioner_resolved event carries exactly one of them.
	provisionerSourceSpec         = "spec"
	provisionerSourceLegacyEnv    = "legacy_env"
	provisionerSourceNone         = "none"
	provisionerSourceUnconfigured = "unconfigured"

	// acceptanceReasonProvisionerUnregistered fails a stage whose declared
	// target.provisioner has no registered _CMD on this runner host (or is
	// not a valid provisioner name) pre-spawn (ADR-086 decision 4 / #3796).
	// It byte-mirrors the MCP-side acceptanceProvisionerUnregisteredCode in
	// backend/internal/mcpserver/acceptance_preview.go.
	acceptanceReasonProvisionerUnregistered = "acceptance_provisioner_unregistered"

	// Runner-log events (not audit categories) the resolution emits. Both
	// carry a provisioner NAME and variable NAMES, never a command.
	acceptanceEventProvisionerResolved      = "acceptance_provisioner_resolved"
	acceptanceEventProvisionerLegacyIgnored = "acceptance_provisioner_legacy_ignored"
)

// provisionerNamePattern is the workflow-v2 $defs/stage_target provisioner
// pattern. The schema and both validators already enforce it; the runner
// re-checks it (defence in depth) because the name selects which env
// variables this process reads.
var provisionerNamePattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)

// provisionerReservedSuffixes are refused (H2): `x_teardown`'s _CMD variable
// is `x`'s _TEARDOWN_CMD, and `x_ready`'s _TIMEOUT_SECS is `x`'s
// _READY_TIMEOUT_SECS, so such a name would run another provisioner's
// teardown as a provision command or read its readiness budget.
var provisionerReservedSuffixes = []string{"_teardown", "_ready"}

// validProvisionerName reports whether a declared name may select registry
// variables: the schema pattern and no reserved suffix.
func validProvisionerName(name string) bool {
	if !provisionerNamePattern.MatchString(name) {
		return false
	}
	for _, suffix := range provisionerReservedSuffixes {
		if strings.HasSuffix(name, suffix) {
			return false
		}
	}
	return true
}

// provisionerRegistryVar names a provisioner's registry variable, e.g.
// ("dev_preview", "_CMD") → FISHHAWK_ACCEPTANCE_PROVISIONER_DEV_PREVIEW_CMD.
func provisionerRegistryVar(name, suffix string) string {
	return provisionerRegistryPrefix + strings.ToUpper(name) + suffix
}

// acceptanceEventPreviewReleased is the RUNNER-LOG event (not an audit
// category) main.go emits after the synchronous post-agent teardown (#4308),
// carrying one of the previewRelease* outcomes.
const (
	acceptanceEventPreviewReleased = "acceptance_preview_released"
	previewReleaseOK               = "ok"
	previewReleaseFailed           = "failed"
	previewReleaseTimedOut         = "timed_out"
)

// probeOutcome is the four-way classification of a target-identity probe.
type probeOutcome int

const (
	// probeUnreachable: no scheme produced an HTTP response at all.
	probeUnreachable probeOutcome = iota
	// probeUnverifiable: the target answered but its build identity
	// cannot be compared — non-200, non-JSON, missing/"unknown"/too-short
	// git_sha, or the backend sent no expected SHA (older backend).
	probeUnverifiable
	// probeStale: the target exposes a git_sha and it is NOT the expected
	// merge candidate — including any '-dirty'-suffixed value (a dirty
	// build is not the committed merge candidate; fail closed).
	probeStale
	// probeVerified: git_sha is a >=7-char prefix of the expected head SHA.
	probeVerified
)

func (o probeOutcome) String() string {
	switch o {
	case probeVerified:
		return "verified"
	case probeStale:
		return "stale"
	case probeUnverifiable:
		return "unverifiable"
	default:
		return "unreachable"
	}
}

// probeResult carries the classified outcome plus a precise detail string
// (expected vs got, URL probed) and the observed git_sha when present.
type probeResult struct {
	outcome probeOutcome
	detail  string
	gitSHA  string
}

// probeHTTPClient dials the /healthz probe DIRECT (Proxy explicitly nil:
// the runner process must never route its own probe through the agent's
// egress proxy, and must ignore any ambient proxy env). Package var so
// tests can substitute a client that trusts an httptest TLS certificate.
var probeHTTPClient = &http.Client{
	Timeout:   5 * time.Second,
	Transport: &http.Transport{Proxy: nil},
}

// probeSchemeOrder returns the scheme attempt order for a declared egress
// host (the grammar carries no scheme): http first for loopback and
// IP-literal hosts (the dev loop), https first otherwise. The probe always
// falls back to the other scheme.
func probeSchemeOrder(host string) []string {
	name := host
	if h, _, err := net.SplitHostPort(host); err == nil {
		name = h
	}
	name = strings.Trim(name, "[]")
	if strings.EqualFold(name, "localhost") || net.ParseIP(name) != nil {
		return []string{"http", "https"}
	}
	return []string{"https", "http"}
}

// probeTargetIdentity GETs <scheme>://<host>/healthz, decodes the JSON
// body's git_sha build identifier, and classifies the target against
// expectedSHA. Both schemes are attempted in probeSchemeOrder and the
// most informative outcome wins (verified > stale > unverifiable >
// unreachable), so a wrong-scheme artifact (a TLS listener answering a
// plain-HTTP probe with 400, or a handshake failure) never masks the
// other scheme's real answer.
func probeTargetIdentity(ctx context.Context, host, expectedSHA string) probeResult {
	// Defensive only since #3091: acceptanceTargetGate REFUSES an empty
	// expectation before probing, so this branch is unreachable from the gate.
	// Kept because the probe is a standalone classifier — with no expectation
	// the honest classification is unverifiable, never verified.
	if expectedSHA == "" {
		return probeResult{
			outcome: probeUnverifiable,
			detail:  "backend sent no expected head SHA (older backend or ledger resolution failure); target identity not verifiable",
		}
	}

	best := probeResult{
		outcome: probeUnreachable,
		detail:  fmt.Sprintf("no scheme reached host %q", host),
	}
	for _, scheme := range probeSchemeOrder(host) {
		res := probeOnce(ctx, scheme+"://"+host+"/healthz", expectedSHA)
		if res.outcome == probeVerified {
			return res
		}
		if res.outcome > best.outcome {
			best = res
		}
	}
	return best
}

// probeOnce performs a single-scheme /healthz probe and classifies it.
func probeOnce(ctx context.Context, url, expectedSHA string) probeResult {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return probeResult{outcome: probeUnreachable,
			detail: fmt.Sprintf("build probe request for %s: %v", url, err)}
	}
	req.Header.Set("Accept", "application/json")
	resp, err := probeHTTPClient.Do(req)
	if err != nil {
		return probeResult{outcome: probeUnreachable,
			detail: fmt.Sprintf("probe %s: %v", url, err)}
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return probeResult{outcome: probeUnverifiable,
			detail: fmt.Sprintf("probe %s: status %d, build identity not verifiable", url, resp.StatusCode)}
	}
	var body struct {
		GitSHA string `json:"git_sha"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&body); err != nil {
		return probeResult{outcome: probeUnverifiable,
			detail: fmt.Sprintf("probe %s: non-JSON healthz body (%v), build identity not verifiable", url, err)}
	}
	got := strings.TrimSpace(body.GitSHA)
	switch {
	case got == "" || got == "unknown":
		return probeResult{outcome: probeUnverifiable, gitSHA: got,
			detail: fmt.Sprintf("probe %s: healthz exposes no git_sha build identifier", url)}
	case strings.HasSuffix(got, "-dirty"):
		// A dirty build is NOT the committed merge candidate even when its
		// prefix matches — fail closed.
		return probeResult{outcome: probeStale, gitSHA: got,
			detail: fmt.Sprintf("probe %s: git_sha %q is a dirty build, not the committed merge candidate (expected %s)", url, got, expectedSHA)}
	case len(got) < 7:
		return probeResult{outcome: probeUnverifiable, gitSHA: got,
			detail: fmt.Sprintf("probe %s: git_sha %q too short to verify (need >=7 chars)", url, got)}
	case strings.HasPrefix(expectedSHA, got):
		return probeResult{outcome: probeVerified, gitSHA: got,
			detail: fmt.Sprintf("probe %s: git_sha %q matches expected head %s", url, got, expectedSHA)}
	default:
		return probeResult{outcome: probeStale, gitSHA: got,
			detail: fmt.Sprintf("probe %s: expected head %s, got git_sha %q — target serves a different build", url, expectedSHA, got)}
	}
}

// previewGateConfig is the operator-configurable knob set for the gate.
// Resolved from the runner-process env in production (previewGateConfigFor,
// keyed by the stage's declared target.provisioner); tests inject the struct
// directly to bound timing.
type previewGateConfig struct {
	provisionCmd     string
	teardownCmd      string
	provisionTimeout time.Duration
	readyTimeout     time.Duration
	// pollInterval paces the readiness poll after a provision command.
	pollInterval time.Duration
	// quickInterval / quickAttempts bound the no-provision-command probe:
	// a fixed target either answers or it doesn't, so the gate only
	// absorbs connection blips rather than waiting a full boot budget.
	quickInterval time.Duration
	quickAttempts int
	// hookDir anchors the provision/teardown hooks to the operator's
	// dispatch working_dir (the checkout that carries the untracked .env),
	// so a RELATIVE registered command resolves that checkout instead of
	// the runner-inherited fishhawk-mcp cwd (#1746). NOT an env var — it is set by the
	// acceptance call site from the captured dispatch working_dir, so it
	// defaults to "" (runner cwd, os/exec semantics) everywhere else.
	hookDir string
	// provisioner is the declared target.provisioner NAME ("" when the
	// stage declares none; "none" for an externally managed target), and
	// provisionerSource one of the provisionerSource* values. A hand-built
	// config (tests) leaves the source empty; the gate then derives
	// legacy_env / unconfigured from provisionCmd.
	provisioner       string
	provisionerSource string
	// unregisteredVar is the exact registry variable a declared provisioner
	// needs and this host lacks; non-empty fails the gate category-C
	// acceptance_provisioner_unregistered before any hook runs.
	// invalidProvisioner marks the same failure for a declared name that is
	// not a valid provisioner name (pattern or reserved suffix), so no
	// registry variable was consulted at all.
	unregisteredVar    string
	invalidProvisioner bool
	// legacyIgnored names the set legacy FISHHAWK_ACCEPTANCE_PREVIEW_*
	// command variables a declaration shadows (names only, never values).
	legacyIgnored []string
	// stageEnv is the per-stage environment lease's FISHHAWK_STAGE_*
	// KEY=VALUE entries (ADR-115 / #4019), passed to the provision and
	// teardown hooks. nil for a stage that has not opted in, which keeps the
	// hook env byte-identical. Set by the acceptance call site, never from
	// the runner env.
	stageEnv []string

	// Spec-declared provisioner (ADR-160 / #5990, specprovision.go). Set only
	// by specProvisionGateConfig, whose source is spec_argv.
	//
	// provisionArgv / teardownArgv are the served target.provision argv and
	// teardown_argv, exec'd directly (no shell) in the checked checkout.
	provisionArgv []string
	teardownArgv  []string
	// checkoutRepo is the run's repository (owner/name) the dispatch
	// working_dir's origin remote must name.
	checkoutRepo string
	// requireIdentity turns an unverifiable target into a category-C
	// acceptance_target_unverifiable refusal instead of warn-and-proceed.
	requireIdentity bool
	// specSupplyOn is the D3 supply switch (FISHHAWK_RUNNER_SPEC_PROVISIONERS
	// exactly "1"). Its zero value is OFF, so a spec_argv config built without
	// consulting the switch refuses. previewGateConfigFor also records it so
	// the deprecation log can name the switch as a precondition.
	specSupplyOn bool
	// shadowed names the set host-family variables a served target.provision
	// shadows (names only, never values).
	shadowed []string
}

// isSpecArgv reports whether the config came from a served target.provision.
func (g previewGateConfig) isSpecArgv() bool {
	return g.provisionerSource == provisionerSourceSpecArgv
}

// hasProvision reports whether the gate runs a provision hook. A spec_argv
// config always does: an empty served argv is refused by runPreviewArgv rather
// than silently skipping provisioning.
func (g previewGateConfig) hasProvision() bool {
	return g.isSpecArgv() || g.provisionCmd != ""
}

// hasTeardown reports whether the gate has a teardown hook to run.
func (g previewGateConfig) hasTeardown() bool {
	if g.isSpecArgv() {
		return len(g.teardownArgv) > 0
	}
	return g.teardownCmd != ""
}

// runHook runs one provision or teardown hook from the config's source: the
// served argv for spec_argv, the registered command otherwise.
func (g previewGateConfig) runHook(ctx context.Context, argv []string, command, expectedSHA, host string) error {
	if g.isSpecArgv() {
		return runPreviewArgv(ctx, argv, expectedSHA, host, g.hookDir, g.provisionTimeout, g.stageEnv)
	}
	return runPreviewCommand(ctx, command, expectedSHA, host, g.hookDir, g.provisionTimeout, g.stageEnv)
}

// previewGateConfigFromEnv reads the legacy FISHHAWK_ACCEPTANCE_PREVIEW_*
// knobs off the runner-process env: the undeclared arm of
// previewGateConfigFor (a stage with no target.provisioner keeps exactly
// this behaviour, #3796). These are runner-deployment config, never agent
// env — acceptenv's default-deny allow-list excludes them.
func previewGateConfigFromEnv() previewGateConfig {
	return previewGateConfigFor(os.Getenv, "")
}

// previewGateConfigFor resolves the gate config for the acceptance stage's
// declared target.provisioner (ADR-086 decision 4 / #3796). PURE over
// getenv (production passes os.Getenv):
//
//   - declared "" → the legacy FISHHAWK_ACCEPTANCE_PREVIEW_* values, source
//     legacy_env when FISHHAWK_ACCEPTANCE_PREVIEW_CMD is set, else
//     unconfigured (no provisioning, the identity gate probes a fixed
//     target);
//   - declared `none` → no provision or teardown command, source none; no
//     registry variable (FISHHAWK_ACCEPTANCE_PROVISIONER_NONE_*) and no
//     legacy command is consulted;
//   - any other declared name → the provision / teardown commands and
//     timeouts from FISHHAWK_ACCEPTANCE_PROVISIONER_<NAME>_CMD /
//     _TEARDOWN_CMD / _TIMEOUT_SECS / _READY_TIMEOUT_SECS (same defaults as
//     the legacy pair), source spec, the legacy values ignored. An unset
//     _CMD — or a name failing the schema pattern or ending in a reserved
//     suffix, whose registry variables are never read — sets
//     unregisteredVar so the gate refuses acceptance_provisioner_unregistered.
func previewGateConfigFor(getenv func(string) string, declared string) previewGateConfig {
	gcfg := previewGateConfig{
		provisionTimeout: defaultPreviewProvisionTimeout,
		readyTimeout:     defaultPreviewReadyTimeout,
		pollInterval:     defaultPreviewPollInterval,
		quickInterval:    defaultPreviewQuickPollInterval,
		quickAttempts:    defaultPreviewQuickProbeAttempts,
		provisioner:      declared,
		specSupplyOn:     specProvisionersEnabled(getenv),
	}
	if declared == "" {
		gcfg.provisionCmd = getenv(previewCmdEnv)
		gcfg.teardownCmd = getenv(previewTeardownCmdEnv)
		gcfg.provisionTimeout = envSecondsFrom(getenv, previewProvisionTimeoutSecsEnv, defaultPreviewProvisionTimeout)
		gcfg.readyTimeout = envSecondsFrom(getenv, previewReadyTimeoutSecsEnv, defaultPreviewReadyTimeout)
		gcfg.provisionerSource = provisionerSourceUnconfigured
		if gcfg.provisionCmd != "" {
			gcfg.provisionerSource = provisionerSourceLegacyEnv
		}
		return gcfg
	}

	// A declaration shadows the legacy commands; name the set ones so the
	// gate can log that they were ignored (names only, never values).
	for _, name := range []string{previewCmdEnv, previewTeardownCmdEnv} {
		if getenv(name) != "" {
			gcfg.legacyIgnored = append(gcfg.legacyIgnored, name)
		}
	}
	if declared == provisionerNone {
		gcfg.provisionerSource = provisionerSourceNone
		return gcfg
	}

	gcfg.provisionerSource = provisionerSourceSpec
	cmdVar := provisionerRegistryVar(declared, provisionerCmdSuffix)
	if !validProvisionerName(declared) {
		gcfg.unregisteredVar = cmdVar
		gcfg.invalidProvisioner = true
		return gcfg
	}
	gcfg.provisionCmd = getenv(cmdVar)
	if gcfg.provisionCmd == "" {
		gcfg.unregisteredVar = cmdVar
		return gcfg
	}
	gcfg.teardownCmd = getenv(provisionerRegistryVar(declared, provisionerTeardownCmdSuffix))
	gcfg.provisionTimeout = envSecondsFrom(getenv, provisionerRegistryVar(declared, provisionerTimeoutSecsSuffix), defaultPreviewProvisionTimeout)
	gcfg.readyTimeout = envSecondsFrom(getenv, provisionerRegistryVar(declared, provisionerReadyTimeoutSecsSuffix), defaultPreviewReadyTimeout)
	return gcfg
}

// envSeconds parses an integer-seconds env var, falling back to def on
// unset, unparsable, or non-positive values.
func envSeconds(name string, def time.Duration) time.Duration {
	return envSecondsFrom(os.Getenv, name, def)
}

// envSecondsFrom is envSeconds over an injected getenv.
func envSecondsFrom(getenv func(string) string, name string, def time.Duration) time.Duration {
	v := getenv(name)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		return def
	}
	return time.Duration(n) * time.Second
}

// previewCommandWaitDelay bounds how long runPreviewCommand waits for the
// hook's output pipe to close after the hook exits or is killed (exec.Cmd
// WaitDelay). Without it a backgrounded grandchild that inherited the pipe
// (a wedged hook child) holds CombinedOutput open indefinitely —
// even past the timeout, because once the shell has exited there is nothing
// left for the context to cancel. A var only so tests can shrink it.
var previewCommandWaitDelay = 5 * time.Second

// errPreviewCommandTimedOut marks a runPreviewCommand error as the command's
// own timeout, so the teardown can report outcome timed_out (#4308).
var errPreviewCommandTimedOut = errors.New("timed out")

// runPreviewCommand executes an operator hook via `sh -c` in dir (the
// operator's dispatch working_dir) with a CREDENTIAL-STRIPPED env plus
// FISHHAWK_PREVIEW_SHA / FISHHAWK_PREVIEW_TARGET_HOST, then extraEnv (the
// per-stage environment's FISHHAWK_STAGE_* entries, nil when the stage has not
// opted in). extraEnv is appended LAST, so os/exec's last-wins rule gives the
// runner-supplied values precedence over any same-named entry. When dir is "" the
// hook runs in the runner process cwd (an empty cmd.Dir is os/exec's
// process-cwd default), preserving the pre-#1746 behavior. On a non-zero
// exit or timeout it returns an error carrying the exit state and an
// output tail.
//
// The provisioning hook (this repository registers one that builds and RUNS
// the merge candidate's fishhawkd, `migrate up` / `serve`) executes
// untrusted, committed, agent-authored code before the ADR-050 acceptance
// proxy contains anything. If that hook inherited os.Environ() it would run
// branch code while holding the runner's secrets (FISHHAWK_GITHUB_TOKEN /
// GITHUB_TOKEN / GH_TOKEN, ANTHROPIC_API_KEY / OPENAI_API_KEY,
// FISHHAWK_API_TOKEN) with ordinary network egress — the lethal-trifecta
// shape. sanitizedGateEnv() (ADR-029 item 4, shared with the compile/test/
// verify gates) applies the default-deny allow-list, so those secrets never
// reach the hook or the branch binary it spawns while PATH/HOME/GO* survive
// for the Go build.
//
// The command is HARD-bounded (#4308, where the teardown came to gate the
// verdict ship): Setpgid puts the hook in its own process group and Cancel
// SIGKILLs the whole group on timeout, so a hook's grandchild dies with
// the shell, and WaitDelay closes the output pipe a surviving pipe-holder
// still has open. A hook that exits 0 but leaves such a holder therefore
// returns exec.ErrWaitDelay (a failure) after previewCommandWaitDelay instead
// of blocking until the holder exits. The worst case is timeout +
// previewCommandWaitDelay.
func runPreviewCommand(ctx context.Context, command, expectedSHA, host, dir string, timeout time.Duration, extraEnv []string) error {
	return runPreviewHook(ctx, "sh", []string{"-c", command}, expectedSHA, host, dir, timeout, extraEnv)
}

// runPreviewHook is the ONE hook contract runPreviewCommand (`sh -c`) and
// runPreviewArgv (a spec-declared argv, ADR-160) share: path with args in dir,
// the credential-stripped env plus FISHHAWK_PREVIEW_* and extraEnv last, its
// own process group, a group SIGKILL on timeout and the WaitDelay bound. A
// non-timeout failure wraps the os/exec error with %w, so a caller can still
// classify a start failure by type (runPreviewArgv scrubs the command path
// from those).
func runPreviewHook(ctx context.Context, path string, args []string, expectedSHA, host, dir string, timeout time.Duration, extraEnv []string) error {
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(cctx, path, args...)
	cmd.Dir = dir
	cmd.Env = append(sanitizedGateEnv(),
		"FISHHAWK_PREVIEW_SHA="+expectedSHA,
		"FISHHAWK_PREVIEW_TARGET_HOST="+host,
	)
	cmd.Env = append(cmd.Env, extraEnv...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process != nil {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
		return nil
	}
	cmd.WaitDelay = previewCommandWaitDelay
	out, err := cmd.CombinedOutput()
	if err == nil {
		return nil
	}
	if cctx.Err() == context.DeadlineExceeded {
		return fmt.Errorf("%w after %s: output tail: %s", errPreviewCommandTimedOut, timeout, outputTail(out))
	}
	return fmt.Errorf("%w: output tail: %s", err, outputTail(out))
}

// outputTail returns the last 2KiB of a hook's combined output so a
// failure event carries the actionable end of the log, bounded.
func outputTail(out []byte) string {
	const tail = 2048
	s := strings.TrimSpace(string(out))
	if len(s) > tail {
		s = "…" + s[len(s)-tail:]
	}
	return s
}

// acceptanceTargetGate runs provision → readiness → identity gate for the
// acceptance stage's first declared egress target host. Returns:
//
//	teardown   — non-nil when a teardown command must run. It is
//	             IDEMPOTENT (the body runs at most once) and returns the
//	             outcome (previewRelease*: ok | failed | timed_out). The
//	             CALLER defers it immediately, so it covers EVERY
//	             post-provision failure return and the cancel path, AND
//	             calls it synchronously once the watch stops, before the
//	             first terminal egress (#4308): the shared slot must free
//	             only after the shared preview path is clean. Best-effort:
//	             failures are logged (acceptance_preview_teardown_failed),
//	             never propagated.
//	seed       — the readiness result for the admitted host only. A skip
//	             or refusal returns nil even when teardown is required.
//	failReason — "" to proceed with the spawn; otherwise one of the
//	             acceptanceReason* constants, failed category-C pre-spawn
//	             by the caller with failDetail.
//
// No declared hosts skips the gate entirely (the existing not-declared
// prompt behavior is preserved). An empty expectedSHA (older backend, or
// backend-side ledger resolution failure) fails the stage category-C
// acceptance_expected_head_unresolved BEFORE any provision command runs
// (#3091): with no expectation the target's identity cannot be verified
// against anything, so proceeding would validate whatever build answers at
// the shared slot and record a verdict bound to no tree. Past both, the
// provisioner resolution is logged (acceptance_provisioner_resolved: name and
// source, never a command), a declaration's shadowing of the legacy commands
// is logged (acceptance_provisioner_legacy_ignored), and a declared
// provisioner this host has not registered fails category-C
// acceptance_provisioner_unregistered before any hook runs (#3796).
//
// A served target.provision (source spec_argv, ADR-160 / #5990) is the only
// command source for its stage and adds, in order: the supply-switch refusal
// (spec_provisioner_capability_missing) BEFORE every other branch, the no-hosts
// skip included; a zero-host refusal (acceptance_target_unverifiable); the
// shadowed host-family names logged (names only); the checkout check
// (acceptance_provisioner_checkout_mismatch, nothing provisioned); and an
// unverifiable target refused acceptance_target_unverifiable instead of
// warn-and-proceed. No refusal or failure falls back to another source. A
// resolution through the deprecated named registry or legacy pair logs
// acceptance_provisioner_deprecated_source, only on a runner dispatched with a
// working_dir.
func acceptanceTargetGate(ctx context.Context, gcfg previewGateConfig, targetHosts []string, expectedSHA, runID string, logSink io.Writer) (teardown func() string, seed *targetWatchSeed, failReason, failDetail string) {
	specArgv := gcfg.isSpecArgv()
	if specArgv && !gcfg.specSupplyOn {
		return nil, nil, acceptanceReasonSpecProvisionerSupplyOff, fmt.Sprintf(
			"the acceptance stage declares target.provision (a spec-declared provisioner), but this runner host does not supply spec-declared provisioners; set %s=%s in the runner's launch environment, or dispatch the stage to a runner host that has",
			specProvisionersEnv, specProvisionersEnabledValue)
	}
	if len(targetHosts) == 0 {
		if specArgv {
			return nil, nil, acceptanceReasonTargetUnverifiable,
				"the acceptance stage declares target.provision but serves no egress target host, so the provisioned target's identity cannot be verified; declare exactly one egress.target_hosts entry for the acceptance stage"
		}
		return nil, nil, "", ""
	}
	host := targetHosts[0]

	// Fail CLOSED on a missing expectation (#3091). Placed AFTER the no-hosts
	// early return — a stage with no declared target has nothing to bind to and
	// is unaffected — and BEFORE the provision/teardown block, so no provision
	// command runs for an unknown head. Previously this warned
	// acceptance_target_unverified and proceeded, which let the stage validate
	// whatever build answered at the shared slot and record a `passed` that
	// named no tree.
	if expectedSHA == "" {
		return nil, nil, acceptanceReasonHeadUnresolved, fmt.Sprintf(
			"acceptance target %q is declared but the backend sent no expected head SHA; the target's build identity cannot be verified against anything, so a verdict would bind to no tree",
			host)
	}

	// Provisioner resolution (#3796), AFTER the two early returns so a
	// skipped gate stays silent and BEFORE any hook runs. Name and source
	// only: the event never carries a command (H3).
	source := gcfg.provisionerSource
	if source == "" {
		source = provisionerSourceUnconfigured
		if gcfg.provisionCmd != "" {
			source = provisionerSourceLegacyEnv
		}
	}
	_, _ = fmt.Fprintf(logSink,
		`{"event":%q,"run_id":%q,"host":%q,"provisioner":%q,"source":%q}`+"\n",
		acceptanceEventProvisionerResolved, runID, host, gcfg.provisioner, source)
	if specArgv && len(gcfg.shadowed) > 0 {
		names, _ := json.Marshal(gcfg.shadowed)
		_, _ = fmt.Fprintf(logSink,
			`{"event":%q,"run_id":%q,"host":%q,"provisioner":%q,"variables":%s,"reason":%q}`+"\n",
			acceptanceEventProvisionerLegacyIgnored, runID, host, gcfg.provisioner, names,
			fmt.Sprintf("the acceptance stage declares %s, the only command source for this stage; the runner host's %s are not read", specProvisionReplacement, strings.Join(gcfg.shadowed, " / ")))
	}
	if (source == provisionerSourceSpec || source == provisionerSourceLegacyEnv) && gcfg.hookDir != "" {
		logDeprecatedProvisionerSource(logSink, gcfg, runID, host, source)
	}
	if len(gcfg.legacyIgnored) > 0 {
		names, _ := json.Marshal(gcfg.legacyIgnored)
		_, _ = fmt.Fprintf(logSink,
			`{"event":%q,"run_id":%q,"host":%q,"provisioner":%q,"variables":%s,"reason":%q}`+"\n",
			acceptanceEventProvisionerLegacyIgnored, runID, host, gcfg.provisioner, names,
			fmt.Sprintf("the acceptance stage declares target.provisioner %q, which takes precedence over the runner host's legacy %s; the legacy commands are not run", gcfg.provisioner, strings.Join(gcfg.legacyIgnored, " / ")))
	}
	if gcfg.unregisteredVar != "" {
		if gcfg.invalidProvisioner {
			return nil, nil, acceptanceReasonProvisionerUnregistered, fmt.Sprintf(
				"acceptance stage declares target.provisioner %q, which is not a valid provisioner name (it must match %s and must not end in `_teardown` or `_ready`), so no runner-host registry variable such as %s is consulted; declare a valid name and register it on the runner host",
				gcfg.provisioner, provisionerNamePattern.String(), gcfg.unregisteredVar)
		}
		return nil, nil, acceptanceReasonProvisionerUnregistered, fmt.Sprintf(
			"acceptance stage declares target.provisioner %q but %s is not set on the runner host; register it there (with %s to tear the target down), or declare `none` for an externally managed target",
			gcfg.provisioner, gcfg.unregisteredVar,
			provisionerRegistryVar(gcfg.provisioner, provisionerTeardownCmdSuffix))
	}

	// The checkout check (ADR-160 D2 item 3) runs before either hook, and the
	// ABSOLUTE directory it checked is the one the hooks run in and argv[0]
	// resolves against: the checked value is the used value.
	if specArgv {
		absDir, detail := checkProvisionCheckout(ctx, gcfg.hookDir, gcfg.checkoutRepo)
		if detail != "" {
			return nil, nil, acceptanceReasonProvisionerCheckoutMismatch, detail
		}
		gcfg.hookDir = absDir
	}

	// Advisory diagnostic: a provision command with NO teardown command
	// leaks the provisioned preview instance — nothing tears it down after
	// the verdict ships. Warn (never fail) so an operator who intentionally
	// runs a self-tearing-down provision command is not blocked. Placed AFTER
	// the no-hosts and empty-expectedSHA early returns so it fires only on the
	// path where provisioning actually runs — it never false-warns on a
	// skipped gate. The text names the variables of the source in use, never
	// a command or a tool.
	if specArgv && !gcfg.hasTeardown() {
		_, _ = fmt.Fprintf(logSink,
			`{"event":%q,"run_id":%q,"host":%q,"reason":%q}`+"\n",
			acceptanceEventTeardownMissing, runID, host,
			"the acceptance stage's target.provision declares no teardown_argv — the provisioned preview instance will not be torn down; declare target.provision.teardown_argv in the workflow spec, or make the provision argv release the target itself")
	} else if gcfg.hasProvision() && !gcfg.hasTeardown() {
		cmdVar, teardownVar := previewCmdEnv, previewTeardownCmdEnv
		if source == provisionerSourceSpec {
			cmdVar = provisionerRegistryVar(gcfg.provisioner, provisionerCmdSuffix)
			teardownVar = provisionerRegistryVar(gcfg.provisioner, provisionerTeardownCmdSuffix)
		}
		_, _ = fmt.Fprintf(logSink,
			`{"event":%q,"run_id":%q,"host":%q,"reason":%q}`+"\n",
			acceptanceEventTeardownMissing, runID, host,
			cmdVar+" is set but "+teardownVar+" is not — the provisioned preview instance will not be torn down; set "+teardownVar+" on the runner host (a provision command never receives a default teardown), or make the provision command release the target itself")
	}

	if gcfg.hasTeardown() {
		// sync.Once (#4308): the caller both defers the teardown (fallback)
		// and calls it synchronously after the watch stops, so without the
		// guard the happy path would fork the teardown hook twice.
		var once sync.Once
		outcome := ""
		teardown = func() string {
			once.Do(func() { outcome = runTeardown(ctx, gcfg, expectedSHA, host, runID, logSink) })
			return outcome
		}
	}

	if gcfg.hasProvision() {
		if err := gcfg.runHook(ctx, gcfg.provisionArgv, gcfg.provisionCmd, expectedSHA, host); err != nil {
			what := "preview provision command"
			if specArgv {
				what = "spec-declared provision argv (target.provision)"
			}
			return teardown, nil, acceptanceReasonProvisionFailed,
				fmt.Sprintf("%s failed: %v", what, err)
		}
		_, _ = fmt.Fprintf(logSink,
			`{"event":"acceptance_preview_provisioned","run_id":%q,"host":%q,"expected_sha":%q}`+"\n",
			runID, host, expectedSHA)
	}

	res := awaitTargetReady(ctx, gcfg, host, expectedSHA)
	switch res.outcome {
	case probeVerified:
		_, _ = fmt.Fprintf(logSink,
			`{"event":"acceptance_target_verified","run_id":%q,"host":%q,"git_sha":%q}`+"\n",
			runID, host, res.gitSHA)
		return teardown, &targetWatchSeed{authority: host, expectedSHA: expectedSHA, everVerified: true}, "", ""
	case probeUnverifiable:
		if gcfg.requireIdentity {
			// A spec-declared target must prove it serves the merge
			// candidate (ADR-160 D7); teardown is returned so the caller's
			// defer releases what was provisioned.
			return teardown, nil, acceptanceReasonTargetUnverifiable, res.detail +
				"; a target.provision stage requires the target's /healthz to expose the git_sha build identifier — make the provisioned build report it"
		}
		// The issue's probe-verified clause applies only where the target
		// exposes a build identifier — warn loudly and proceed.
		_, _ = fmt.Fprintf(logSink,
			`{"event":"acceptance_target_unverified","run_id":%q,"host":%q,"reason":%q}`+"\n",
			runID, host, res.detail)
		return teardown, &targetWatchSeed{authority: host, expectedSHA: expectedSHA}, "", ""
	case probeStale:
		return teardown, nil, acceptanceReasonTargetStale, res.detail
	default:
		return teardown, nil, acceptanceReasonTargetUnreach, res.detail
	}
}

// logDeprecatedProvisionerSource emits acceptance_provisioner_deprecated_source
// (ADR-160 D4) for a resolution through the named registry (source spec) or
// the legacy pair (legacy_env). The caller logs it only on a runner dispatched
// with a working_dir. It names target.provision as the replacement and, when
// the supply switch is off, FISHHAWK_RUNNER_SPEC_PROVISIONERS=1 as the
// runner-side precondition: names only, never argv, commands or values.
func logDeprecatedProvisionerSource(logSink io.Writer, gcfg previewGateConfig, runID, host, source string) {
	reason := fmt.Sprintf("the acceptance stage resolved its provisioner through the deprecated %s; declare %s in the workflow spec instead", deprecatedSourceLabel(source), specProvisionReplacement)
	precondition := ""
	if !gcfg.specSupplyOn {
		precondition = specProvisionersEnv + "=" + specProvisionersEnabledValue
		reason += "; a " + specProvisionReplacement + " stage also needs " + precondition + " on this runner host"
	}
	_, _ = fmt.Fprintf(logSink,
		`{"event":%q,"run_id":%q,"host":%q,"provisioner":%q,"source":%q,"replacement":%q,"precondition":%q,"reason":%q}`+"\n",
		acceptanceEventProvisionerDeprecatedSource, runID, host, gcfg.provisioner, source,
		specProvisionReplacement, precondition, reason)
}

// deprecatedSourceLabel describes a deprecated resolution source by its
// variable family (names only).
func deprecatedSourceLabel(source string) string {
	if source == provisionerSourceSpec {
		return "runner-host named provisioner registry (" + provisionerRegistryPrefix + "<NAME>_*)"
	}
	return "legacy runner-host pair (" + previewCmdEnv + " / " + previewTeardownCmdEnv + ")"
}

// runTeardown runs the operator's teardown hook once and maps the result to
// a previewRelease* outcome: ok on success, timed_out when the hook hit its
// own bound, failed otherwise (including exec.ErrWaitDelay, a hook that
// exited but left its output pipe held). Any failure is logged
// acceptance_preview_teardown_failed and never propagated.
func runTeardown(ctx context.Context, gcfg previewGateConfig, expectedSHA, host, runID string, logSink io.Writer) string {
	// DETACHED from the runner's cancellation, deliberately (#3394): the
	// defer runs AFTER a cancelled stage's ctx is already done, and
	// exec.CommandContext returns ctx.Err() from Start on a done context
	// — so under the parent ctx the teardown never even forks and the
	// provisioned instance leaks on exactly the cancel path. The
	// provision timeout still bounds it (runPreviewCommand re-wraps in
	// WithTimeout), so a hung teardown cannot stall runner exit
	// indefinitely. Do NOT collapse this back to ctx: the teardown must
	// outlive the cancellation that triggered it.
	err := gcfg.runHook(context.WithoutCancel(ctx), gcfg.teardownArgv, gcfg.teardownCmd, expectedSHA, host)
	if err == nil {
		return previewReleaseOK
	}
	_, _ = fmt.Fprintf(logSink,
		`{"event":"acceptance_preview_teardown_failed","run_id":%q,"host":%q,"detail":%q}`+"\n",
		runID, host, err.Error())
	if errors.Is(err, errPreviewCommandTimedOut) {
		return previewReleaseTimedOut
	}
	return previewReleaseFailed
}

// awaitTargetReady polls probeTargetIdentity until verified or the budget
// expires, returning the LAST probe result for outcome mapping. With a
// provision command the budget is readyTimeout (the preview instance is
// booting — stale/unreachable/unverifiable can all be transient startup
// states). Without one the target is a fixed instance: retry only
// connection failures, quickAttempts times, so definitive answers gate
// immediately.
func awaitTargetReady(ctx context.Context, gcfg previewGateConfig, host, expectedSHA string) probeResult {
	if !gcfg.hasProvision() {
		res := probeTargetIdentity(ctx, host, expectedSHA)
		for attempt := 1; res.outcome == probeUnreachable && attempt < gcfg.quickAttempts; attempt++ {
			if !sleepCtx(ctx, gcfg.quickInterval) {
				return res
			}
			res = probeTargetIdentity(ctx, host, expectedSHA)
		}
		return res
	}

	deadline := time.Now().Add(gcfg.readyTimeout)
	res := probeTargetIdentity(ctx, host, expectedSHA)
	for res.outcome != probeVerified && time.Now().Add(gcfg.pollInterval).Before(deadline) {
		if !sleepCtx(ctx, gcfg.pollInterval) {
			return res
		}
		res = probeTargetIdentity(ctx, host, expectedSHA)
	}
	if res.outcome != probeVerified {
		res.detail = fmt.Sprintf("preview not ready within %s: %s", gcfg.readyTimeout, res.detail)
	}
	return res
}

// sleepCtx sleeps for d unless ctx is done first; reports whether the
// full sleep elapsed.
func sleepCtx(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}
