// Command fishhawk-runner runs an agent under a Fishhawk workflow
// stage and ships the trace.
//
// E5.1 (#52) shipped the scaffold. E5.2 (#29) wired the Claude Code
// invocation harness. E5.3 (#30) added trace bundling: when
// --prompt-file and --bundle-out are supplied together, the runner
// invokes the agent, packs the captured events into the *.jsonl.gz
// wire format from ADR-007, and writes the bundle to disk. Signed
// upload to the backend lands in E5.6 (#32).
//
// E3.12 (#128) wired prompt construction: with --fetch-prompt and
// --stage-id, the runner pulls the constructed prompt from the
// backend before invoking the agent (writing it to a temp file
// the existing --prompt-file plumbing reads). --prompt-file still
// wins as a local override for replay / debug.
//
// With neither --prompt-file nor --fetch-prompt, the binary parses
// its inputs, prints a single startup log line, and exits 0 —
// preserving the dispatch-path probe used by early demo runs.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/kuhlman-labs/fishhawk/redaction"
	"github.com/kuhlman-labs/fishhawk/runner/internal/acceptenv"
	"github.com/kuhlman-labs/fishhawk/runner/internal/agent"
	"github.com/kuhlman-labs/fishhawk/runner/internal/agent/claudecode"
	"github.com/kuhlman-labs/fishhawk/runner/internal/agentenv"
	"github.com/kuhlman-labs/fishhawk/runner/internal/bundle"
	"github.com/kuhlman-labs/fishhawk/runner/internal/constraint"
	"github.com/kuhlman-labs/fishhawk/runner/internal/demandsource"
	"github.com/kuhlman-labs/fishhawk/runner/internal/diffcov"
	"github.com/kuhlman-labs/fishhawk/runner/internal/egressproxy"
	"github.com/kuhlman-labs/fishhawk/runner/internal/gateiso"
	"github.com/kuhlman-labs/fishhawk/runner/internal/gitdiff"
	"github.com/kuhlman-labs/fishhawk/runner/internal/gitops"
	"github.com/kuhlman-labs/fishhawk/runner/internal/netsandbox"
	"github.com/kuhlman-labs/fishhawk/runner/internal/otelemit"
	"github.com/kuhlman-labs/fishhawk/runner/internal/plan"
	"github.com/kuhlman-labs/fishhawk/runner/internal/reachability"
	"github.com/kuhlman-labs/fishhawk/runner/internal/scenario"
	"github.com/kuhlman-labs/fishhawk/runner/internal/upload"
)

const (
	exitOK          = 0
	exitFailure     = 1
	exitUsage       = 2
	exitVersionSkew = 3   // runner version is older than backend's min_runner_version
	exitCancelled   = 130 // 128 + SIGINT; matches the convention for terminate-by-signal exit codes.
)

// newRunnerContext returns the top-level context for the runner's
// long-running calls. Production wires signal.NotifyContext for
// SIGINT + SIGTERM so the MCP fishhawk_run_stage tool's
// cancellation chain (ADR-024 / #433) translates cleanly into a
// graceful runner exit (#435).
//
// Exposed as a var so tests can swap in a context they can cancel
// programmatically without raising signals at the test process.
var newRunnerContext = func() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
}

// newInvoker is the seam tests use to swap the real Claude Code
// adapter for a fake. Production wiring is the only assignment in
// non-test code; tests reassign and restore it via t.Cleanup. The
// binary arg is the operator FISHHAWK_AGENT_BIN override; empty leaves
// the adapter .Binary empty so it resolves claudecode.DefaultBinary
// (#1741).
var newInvoker = func(apiKey, binary string) agent.Invoker {
	inv := claudecode.New(apiKey)
	inv.Binary = binary
	return inv
}

// stageInvoker gives each spawn its own overlay. Only the first primary
// invocation gets the initial mint. Refresh inside Invoke so even a refused
// resume followed by a fresh spawn, or an infra retry, gets a new snapshot.
type stageInvoker struct {
	agent.Invoker
	cfg     *config
	initial bool
}

func (s *stageInvoker) Invoke(ctx context.Context, inv agent.Invocation) (agent.Result, error) {
	inv.Env = maps.Clone(inv.Env)
	if token := inv.Env["FISHHAWK_API_TOKEN"]; !s.initial && token != "" {
		inv.Env["FISHHAWK_API_TOKEN"] = s.cfg.freshMCPToken(ctx, token)
	}
	s.initial = false
	return s.Invoker.Invoke(ctx, inv)
}

// deriveStructuredOutputSchema is the seam that produces the plan-stage
// structured-output schema (#1325). Production wiring derives it at runtime
// from the embedded canonical standard_v1 schema; tests reassign it to force
// the derivation-error path and assert the runner degrades gracefully to an
// UNCONSTRAINED invocation rather than failing the plan stage.
var deriveStructuredOutputSchema = plan.StructuredOutputSchema

// uploadClient is the test seam for the backend HTTP client.
// Tests substitute a fake to drive ShipTrace / IssueKey / FetchPrompt
// without standing up an httptest.Server.
type uploadClient interface {
	IssueKey(ctx context.Context, runID string, ttl time.Duration) (*upload.IssuedKey, error)
	ShipTrace(ctx context.Context, args upload.ShipArgs) (*upload.ShipResult, error)
	ShipPlan(ctx context.Context, args upload.ShipPlanArgs) (*upload.ShipPlanResult, error)
	ShipAcceptance(ctx context.Context, args upload.ShipAcceptanceArgs) (*upload.ShipAcceptanceResult, error)
	ShipAcceptanceTranscript(ctx context.Context, args upload.ShipAcceptanceTranscriptArgs) (*upload.ShipAcceptanceTranscriptResult, error)
	ShipPullRequest(ctx context.Context, args upload.ShipPullRequestArgs) (*upload.ShipPullRequestResult, error)
	FetchPrompt(ctx context.Context, args upload.FetchPromptArgs) (*upload.FetchedPrompt, error)
	FetchInstallationToken(ctx context.Context, args upload.FetchInstallationTokenArgs) (*upload.FetchInstallationTokenResult, error)
	FetchMCPToken(ctx context.Context, args upload.FetchMCPTokenArgs) (*upload.FetchMCPTokenResult, error)
	FetchScopeAmendments(ctx context.Context, args upload.FetchScopeAmendmentsArgs) ([]upload.ScopeAmendment, error)
	RequestScopeAmendment(ctx context.Context, args upload.RequestScopeAmendmentArgs) (*upload.ScopeAmendment, error)
	ReportStageProgress(ctx context.Context, args upload.ReportStageProgressArgs) error
	RetryStage(ctx context.Context, args upload.RetryStageArgs) error
	ReportRunnerFailure(ctx context.Context, args upload.ReportRunnerFailureArgs) error
	RunLineageComplete(ctx context.Context, runID string) (bool, error)
}

// newUploadClient returns the production uploadClient for the
// given backend URL. Overridable by tests.
//
// It sets the ADR-160 D3 supply switch (FISHHAWK_RUNNER_SPEC_PROVISIONERS,
// exactly "1", #5990) on the client, so every client this runner builds — the
// prompt fetch and every ship — advertises upload.CapabilitySpecProvisioner
// consistently, and only when the operator switched supply on at launch.
var newUploadClient = func(baseURL string) uploadClient {
	c := upload.New(baseURL)
	c.SpecProvisioners = specProvisionersEnabled(os.Getenv)
	return c
}

func main() {
	os.Exit(run(os.Args[1:], os.Stderr))
}

// semverLT reports whether semver string a is strictly less than b.
// Both strings may have an optional "v" prefix. Returns false whenever
// either value is "dev" or cannot be parsed — degrades gracefully so
// local dev builds (both sides "dev") never trip the version-skew check.
func semverLT(a, b string) bool {
	ap := parseSemver(a)
	bp := parseSemver(b)
	if ap == nil || bp == nil {
		return false
	}
	for i := 0; i < 3; i++ {
		if ap[i] < bp[i] {
			return true
		}
		if ap[i] > bp[i] {
			return false
		}
	}
	return false
}

// parseSemver parses a semver string (with optional "v" prefix) into a
// [major, minor, patch] int slice. Returns nil when the string is "dev"
// or cannot be parsed (pre-release suffixes like "-alpha.1" are stripped).
func parseSemver(v string) []int {
	v = strings.TrimPrefix(v, "v")
	if v == "dev" || v == "" {
		return nil
	}
	parts := strings.SplitN(v, ".", 3)
	if len(parts) != 3 {
		return nil
	}
	result := make([]int, 3)
	for i, p := range parts {
		if idx := strings.IndexByte(p, '-'); idx >= 0 {
			p = p[:idx]
		}
		n, err := strconv.Atoi(p)
		if err != nil {
			return nil
		}
		result[i] = n
	}
	return result
}

// agentVersionTokenRe extracts the first 1-to-3-part dotted numeric token
// from a free-form agent CLI version string. "2.1.5 (Claude Code)" -> "2.1.5";
// "codex 0.30" -> "0.30"; "unknown" -> "" (no token, uncomparable).
var agentVersionTokenRe = regexp.MustCompile(`[0-9]+(?:\.[0-9]+){0,2}`)

// agentVersionComparator is one parsed term of an agent_version range: an
// operator and its 3-slot version.
type agentVersionComparator struct {
	op  string
	ver [3]int
}

// satisfiedBy reports whether ver satisfies this comparator.
func (c agentVersionComparator) satisfiedBy(ver [3]int) bool {
	cmp := compareVersionTriples(ver, c.ver)
	switch c.op {
	case ">":
		return cmp > 0
	case ">=":
		return cmp >= 0
	case "<":
		return cmp < 0
	case "<=":
		return cmp <= 0
	case "=", "==":
		return cmp == 0
	default:
		return false
	}
}

// agentVersionOps is the closed comparator-operator set, longest-first so the
// two-character operators match before their single-character prefixes.
var agentVersionOps = []string{">=", "<=", "==", ">", "<", "="}

// parseAgentVersionComparators parses an agent_version range (a space-separated
// AND list of comparators, e.g. ">=2.1 <2.2") into its comparator list,
// returning ok=false on an empty or malformed range so the caller degrades to
// a warn-and-proceed rather than blocking on a backend authoring bug.
func parseAgentVersionComparators(rng string) ([]agentVersionComparator, bool) {
	fields := strings.Fields(rng)
	if len(fields) == 0 {
		return nil, false
	}
	comps := make([]agentVersionComparator, 0, len(fields))
	for _, tok := range fields {
		op := ""
		for _, cand := range agentVersionOps {
			if strings.HasPrefix(tok, cand) {
				op = cand
				break
			}
		}
		if op == "" {
			return nil, false
		}
		ver, ok := parseVersionTriple(strings.TrimPrefix(tok, op))
		if !ok {
			return nil, false
		}
		comps = append(comps, agentVersionComparator{op: op, ver: ver})
	}
	return comps, true
}

// parseVersionTriple parses a 1-to-3-part dotted numeric version into a 3-slot
// array, zero-padding missing components ("2.1" -> {2,1,0}). Returns ok=false
// on an empty string, more than three parts, or a non-numeric part.
func parseVersionTriple(v string) ([3]int, bool) {
	var out [3]int
	if v == "" {
		return out, false
	}
	parts := strings.Split(v, ".")
	if len(parts) > 3 {
		return out, false
	}
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return out, false
		}
		out[i] = n
	}
	return out, true
}

// compareVersionTriples returns -1, 0, or 1 as a is less than, equal to, or
// greater than b, comparing the three components in order.
func compareVersionTriples(a, b [3]int) int {
	for i := 0; i < 3; i++ {
		if a[i] < b[i] {
			return -1
		}
		if a[i] > b[i] {
			return 1
		}
	}
	return 0
}

// matchAgentVersionRange evaluates a probed agent CLI version against the
// spec-declared agent_version compatibility range (#1743). It returns
// (matched, comparable):
//
//   - comparable is false when no semver token can be extracted from probed
//     (the #1769 "unknown" sentinel, or any version with no dotted-number
//     token) OR the range itself is malformed — the caller degrades to a
//     warn-and-proceed, mirroring semverLT's "dev" degrade.
//   - matched is true when the extracted probed version satisfies EVERY
//     comparator in the range (only meaningful when comparable is true).
//
// This duplicates spec.MatchAgentVersionRange: the runner is a separate Go
// module and cannot import backend/internal/spec, exactly as it carries its
// own semverLT/parseSemver rather than the backend's version package.
func matchAgentVersionRange(rng, probed string) (matched, comparable bool) {
	comps, ok := parseAgentVersionComparators(rng)
	if !ok {
		return false, false
	}
	ver, ok := parseVersionTriple(agentVersionTokenRe.FindString(probed))
	if !ok {
		return false, false
	}
	for _, c := range comps {
		if !c.satisfiedBy(ver) {
			return false, true
		}
	}
	return true, true
}

// runSliceIndex holds the decomposed child's 0-based sub_plan position
// (E24.1 / #1141 / ADR-041), set at runtime from the fetched prompt's
// slice_index. It names the per-child sole-writer slice branch
// fishhawk/run-<parent>/slice-<runSliceIndex>. The runner handles one run
// per process and sets this once during run() startup before any reader
// executes, so package-level storage carries it to the helper functions
// (resolvePolicyBaseRef, resolveImplementBranchRouting) that only receive
// config by value. Defaults to 0, the correct value for slice 0. Only read
// when decomposedFromRunID is non-empty.
var runSliceIndex int

// run is split out so tests can drive it without exiting the test
// process. Returns the intended process exit code.
//
// logSink receives the structured startup log line and any failure
// notes; trace events (when the harness runs) go to os.Stdout so
// they can be piped or captured separately. This split lets a
// caller redirect stderr for diagnostics while keeping the trace
// stream clean.
//
// Signal handling (#435): newRunnerContext registers SIGINT +
// SIGTERM. When either fires before the body returns, the deferred
// cleanup emits a `runner_cancelled` log line and overrides the
// exit code to exitCancelled (130). The body itself receives ctx
// — long-running calls (Invoke, ShipTrace, FetchPrompt, etc.)
// terminate early via ctx.Done(), which is the cooperative half of
// the cleanup. The remaining trace bundle (whatever events were
// captured up to the cancellation point) still packs + ships best-
// effort if the body gets that far.
// installProcessGitConfig is the seam run() installs the process-wide git
// maintenance pins through (ADR-115 D2, #4648), so a test can observe the call
// (and inject a failure) without depending on the test process's own env.
var installProcessGitConfig = gitops.InstallProcessGitConfig

func run(args []string, logSink io.Writer) (exitCode int) {
	// version subcommand: emit JSON {version, plan_schema_hash} to stdout
	// and exit. Stdout (not logSink) because this is the command's primary
	// data output, not a log line — `fishhawk doctor` and operators read it
	// via `exec.Command().Output()` which captures stdout only.
	// Must be checked before parseFlags, which requires run-id / backend-url.
	if len(args) > 0 && args[0] == "version" {
		out, _ := json.Marshal(map[string]string{
			"version":          runnerVersion(),
			"git_sha":          runnerGitSHA(),
			"plan_schema_hash": plan.EmbeddedSchemaHash(),
		})
		_, _ = fmt.Fprintf(os.Stdout, "%s\n", out)
		return exitOK
	}
	// Concurrency-safe git (ADR-115 D2, #4648): pin git auto-maintenance off
	// in the runner PROCESS env (maintenance.auto=false, gc.auto=0 as
	// command-scope GIT_CONFIG_* entries appended after any inherited set), so
	// inherited Git children and NewCommand share one set of pins.
	// Installed before the specialist-job dispatch so that subcommand's
	// git children carry the pins too. A malformed inherited GIT_CONFIG_COUNT
	// is a config error: git itself would refuse every command under it.
	if err := installProcessGitConfig(); err != nil {
		_, _ = fmt.Fprintf(logSink,
			`{"event":"runner_failed","reason":"config","detail":%q}`+"\n", err.Error())
		return exitUsage
	}
	// specialist-job subcommand (ADR-097 D2/D6, E85.9 / #4300): executes one
	// requested specialist job in a scratch clone and ships its typed
	// completion. Its own flag set; it is not a run stage.
	if len(args) > 0 && args[0] == "specialist-job" {
		return runSpecialistJob(args[1:], logSink)
	}
	// lineage-lock-status subcommand (#5485): the host dispatcher's read-only
	// lineage lock probe. Before parseFlags, which requires the stage flags.
	if len(args) > 0 && args[0] == lineageLockStatusSubcommand {
		return runLineageLockStatus(args[1:], os.Stdout, logSink)
	}

	cfg, err := parseFlags(args, logSink)
	if err != nil {
		// parseFlags already wrote a usage / error message.
		return exitUsage
	}
	// Key the plan handoff per run/stage (#4067) BEFORE the prompt fetch, so
	// every later plan-out reader sees the keyed path; a legacy fixed --plan-out
	// (the GHA workflow and GitLab template still pass it) is rewritten here.
	resolvePlanOut(&cfg, logSink)

	// Capture the operator-provided dispatch working_dir BEFORE the
	// E22.X/#1137 lineage-worktree relocation below overwrites
	// cfg.workingDir with the worktree path. The acceptance preview hook
	// must resolve a RELATIVE FISHHAWK_ACCEPTANCE_PREVIEW_CMD against the
	// operator's dispatch checkout (which carries the untracked .env), not
	// the lineage worktree (also missing .env) nor the runner-inherited
	// fishhawk-mcp cwd (#1746).
	dispatchWorkingDir := cfg.workingDir

	ctx, stop := newRunnerContext()
	defer stop()

	// Resolve the agent CLI binary (operator override or adapter default)
	// and probe its version BEFORE the startup line, so runner_started
	// records the exact binary + version that will be invoked (#1741).
	cfg.agentBinary = effectiveAgentBinary(cfg.agent, os.Getenv)
	cfg.agentVersion = probeAgentVersion(ctx, cfg.agentBinary)

	logStartup(logSink, cfg)

	// Gate isolation configuration (ADR-063 / #2134): parse the
	// FISHHAWK_GATE_* / FISHHAWK_DEPLOYMENT_PROFILE variables right after the
	// startup line and BEFORE any backend contact, so a misconfigured runner
	// (an invalid mode or profile, a hosted profile combined with an
	// explicit fallback mode, an unknown gate service, an invalid image
	// allowlist entry or build posture — E51.3 / #2136) fails at startup as a
	// config error rather than per gate. The execution PATH is decided
	// lazily on the first gate exec (gateIsolationState.selection); the
	// deferred cleanup clears the process-wide state on every exit path.
	gateState, gerr := configureGateIsolation(os.Getenv, gateiso.DefaultProbes(), logSink)
	if gerr != nil {
		_, _ = fmt.Fprintf(logSink,
			`{"event":"runner_failed","reason":"config","detail":%q}`+"\n", gerr.Error())
		return exitUsage
	}
	gateIsolation = gateState
	// The run and stage this process serves: every gate cache volume name
	// embeds them (E51.18 / #3967).
	gateState.bindOwner(cfg.runID, cfg.stageID)
	defer gateState.cleanup()

	// Demand sources (ADR-161 D6 / #5996): one recorder per stage process,
	// so config_deprecated_source logs once per variable per stage. Each
	// migrated field's call site resolves through it; its resolutions ride
	// gate_evidence.demand_sources as a runner-owned record, never folded
	// from the stream.
	demandSources := demandsource.NewRecorder(logSink, os.Getenv)

	// The #5693 first-iteration scoped pre-pass host value (FISHHAWK_GATE_SCOPED_PREPASS,
	// since #6000 the deprecated fallback of executor.verify.scoped_prepass)
	// is parsed beside the other FISHHAWK_GATE_* variables, with the same
	// fail-fast contract: an unknown value is a startup config error, never a
	// per-gate fallback, even when the spec will later declare the field (the
	// spec is unknown until the prompt fetch). A verify-gated implement stage
	// re-resolves cfg.scopedPrepass after the fetch (resolveScopedPrepass);
	// every other stage keeps this value.
	prepassMode, perr := parseScopedPrepassMode(os.Getenv(gateScopedPrepassEnvVar))
	if perr != nil {
		_, _ = fmt.Fprintf(logSink,
			`{"event":"runner_failed","reason":"config","detail":%q}`+"\n", gateScopedPrepassEnvVar+": "+perr.Error())
		return exitUsage
	}
	cfg.scopedPrepass = prepassMode

	_, _ = fmt.Fprintf(logSink, `{"event":"coercion_registry","summary":%q}`+"\n", plan.CoercionRegistrySummary())

	// GenAI observability (#649). Bootstrap is gated by
	// OTEL_EXPORTER_OTLP_ENDPOINT: a disabled (no-op) Emitter when
	// unset, so the local loop is unaffected. The deferred Shutdown
	// force-flushes buffered spans before this short-lived process
	// exits — without it the batch processor drops them. Shutdown runs
	// on a fresh background context because ctx may already be
	// cancelled (the SIGTERM path) by the time we exit.
	emitter, oerr := otelemit.Bootstrap(ctx)
	if oerr != nil {
		_, _ = fmt.Fprintf(logSink,
			`{"event":"otel_bootstrap_failed","detail":%q}`+"\n", oerr.Error())
		emitter = &otelemit.Emitter{}
	}
	defer func() {
		flushCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = emitter.Shutdown(flushCtx)
	}()

	defer func() {
		// Override whatever the body returned when ctx was the
		// cause of exit. Emit a structured terminator so the MCP
		// run_stage tool (and any other consumer parsing the
		// runner's stdout stream) sees a clean cancellation marker
		// regardless of where in the body the cancel landed.
		if ctx.Err() != nil {
			_, _ = fmt.Fprintf(logSink,
				`{"event":"runner_cancelled","run_id":%q,"stage_id":%q,"reason":%q}`+"\n",
				cfg.runID, cfg.stageID, ctx.Err().Error())
			exitCode = exitCancelled
		}
	}()

	// One uploadClient instance shared by fetch-prompt + upload-trace
	// paths. Constructed lazily so the scaffold-mode short-circuit
	// below doesn't pay for a client it never uses.
	var client uploadClient
	// Keep the prompt key independent of the refresh source's key copy
	// and the later terminal upload renewal (#1182).
	var issuedKey *upload.IssuedKey
	// stageAttempt is THIS dispatch's attempt token from the prompt envelope
	// (stage_attempt, #3598) — the anchor the terminal-failure self-report
	// (reportTerminalRunnerFailure) pins. Empty without --fetch-prompt or
	// against a backend that predates the field; the report then skips.
	stageAttempt := ""

	// stageType comes from the fetch-prompt response. Drives
	// per-stage post-processing: plan validation + upload for
	// "plan", commit/push/PR for "implement". Empty when --fetch-
	// prompt is unset (local replay) — both branches simply skip,
	// preserving the existing local-replay behavior.
	var stageType string

	// fixupExpectedHeadSHA is the fetched prompt's fixup_expected_head_sha
	// (#967): the run's recorded head per the backend's ADR-035 lineage
	// ledger. The pre-invoke fix-up base establishment below fetches +
	// checks out cfg.fixupBranch and fails fast when the fetched tip
	// differs from this value. Empty (older backend / backend-side
	// resolution failure, or no --fetch-prompt) skips the comparison.
	// Function-scoped rather than a cfg field: it is produced and consumed
	// entirely within run().
	var fixupExpectedHeadSHA string

	// implement-model routing (#1013): the backend resolves the implement model
	// and carries it on the prompt response under `implement_model`, the
	// prompt-response decoder threads it onto FetchedPrompt.ImplementModel, and
	// the runner pins it onto agent.Invocation.Model below (the claudecode
	// adapter then appends `--model <m>`). Captured here from the fetch and held
	// for the inv construction. EMPTY (no rung of the ladder supplied a model —
	// the common case) leaves inv.Model unset, so the spawn is byte-identical to
	// today. Function-scoped like fixupExpectedHeadSHA: produced and consumed
	// within run().
	var implementModel string

	// plan-model routing (#1416): the backend resolves the plan model and carries
	// it on the plan-stage prompt response under `plan_model`, the prompt-response
	// decoder threads it onto FetchedPrompt.PlanModel, and the runner pins it onto
	// agent.Invocation.Model below for a plan-type stage (parallel to
	// implementModel). EMPTY (no rung of the ladder supplied a model — the common
	// case) leaves inv.Model unset, so the plan spawn is byte-identical to today.
	// Function-scoped like implementModel: produced and consumed within run().
	var planModel string

	// stage reasoning-effort routing (#3896): the backend resolves the
	// dispatched stage executor's reasoning_effort and carries it on the prompt
	// response for ANY agent stage (plan, implement incl. fix-up, acceptance);
	// the decoder threads it onto FetchedPrompt.ReasoningEffort and the runner
	// pins it onto agent.Invocation.ReasoningEffort below (claudecode
	// `--effort <e>`, codex `-c model_reasoning_effort=<e>`). EMPTY leaves the
	// spawn byte-identical to today.
	var stageEffort reasoningEffort

	// exemptOpenPR / exemptHeldSHA / exemptHeldBranch / exemptHeldBaseSHA carry
	// the operator EXEMPT resolution of a scope-completeness park (#1231) from
	// the fetched prompt to the early zero-re-run branch below. When exemptOpenPR
	// is true the stage's gate-verified commit already sits on exemptHeldBranch
	// at exemptHeldSHA (the park pushed it), so the runner skips the agent, the
	// gates, and CommitAndPush and opens the PR from that exact held commit,
	// shipping exemptHeldBaseSHA as the artifact's base_sha (#2563).
	// Function-scoped like fixupExpectedHeadSHA: produced and consumed entirely
	// within run().
	//
	// exemptResumeKind (#2169) DISCRIMINATES which recovery those three
	// coordinates encode: empty is the legacy #1231 park exemption; "pr_open" is
	// the PR-open CHECKPOINT resume, where the stage already pushed and then
	// failed opening the PR (or shipping the artifact). Both take the SAME
	// zero-re-run short-circuit below — the kind only selects openHeldCommitPR's
	// remote-tip guard, its log events, and whether its failure report
	// re-carries the checkpoint.
	var (
		exemptOpenPR      bool
		exemptHeldSHA     string
		exemptHeldBranch  string
		exemptHeldBaseSHA string
		exemptResumeKind  string
		// exemptPRTitle / exemptPRBody carry the pull-request text the backend
		// recovered for this resume (#2570) — the agent's own, or the documented
		// issue-context fallback. Empty falls back to the runner placeholder.
		exemptPRTitle string
		exemptPRBody  string
		// exemptHeldVerifiedTreeSHA is the gate-certified TREE the backend serves
		// alongside a resumeKindPush resume (E45.86 / #3621). The consume path
		// re-proves the local held commit's tree against it byte-exactly before
		// publishing anything.
		exemptHeldVerifiedTreeSHA string
		// supportsPushResume is the BACKEND half of the #3621 capability
		// handshake, read off the prompt response and handed to the pre-push
		// arming site via the checkpoint out-parameter.
		supportsPushResume bool
		// supportsAmendmentPark is the BACKEND half of the #5412 park
		// handshake (prompt supports_amendment_park): the runner sets the
		// amendment_park_pending manifest flag and sends the park report only
		// when it is true.
		supportsAmendmentPark bool
	)

	// bindingAssertions is the fetched prompt's binding_assertions (#1171):
	// the operator-declared deterministic substring checks the runner
	// evaluates against the committed scope-only tree. It is surfaced in the
	// pre-push gate evidence and enforced in openPRAndShipArtifact's
	// verifyCommit closure (category-B before the push on any unsatisfied
	// assertion). Empty (no declaration, older backend, or no --fetch-prompt)
	// makes both a no-op — byte-identical to behavior before #1171.
	// Function-scoped like fixupExpectedHeadSHA: produced and consumed within
	// run().
	var bindingAssertions []upload.BindingAssertion

	// fixupApplyPatches is the fetched prompt's fixup_apply_patches (#1165):
	// the routed concerns' reviewer-emitted unified diffs, non-empty ONLY when
	// every routed concern carries a suggested_patch. The pre-invoke
	// deterministic-apply block below attempts `git apply --3way` of each patch
	// and, on a clean apply that passes the committed-tree verify gate, skips
	// the agent spawn entirely. Empty (non-eligible fix-up, older backend, or
	// no --fetch-prompt) leaves the unchanged agent fix-up path in force.
	// Function-scoped like fixupExpectedHeadSHA: produced and consumed in run().
	var fixupApplyPatches []upload.FixupApplyPatch

	// operatorExemptions is the operator-declared exempt_scope_files set (#1229)
	// delivered via the prompt-response scope_exemptions field. Declared up here
	// (alongside bindingAssertions) because it is set from the prompt at fetch
	// time below, BEFORE the agent loop's var block. It is set ONCE and is NEVER
	// cleared by loadScopeExemptions — unlike validatedExemptions (the agent's
	// consumable #1153 sidecar self-exemptions), so an operator exemption
	// survives the base-rebase re-invoke reset. Merged with validatedExemptions
	// (mergeExemptions) at each openPRAndShipArtifact gate call so the #1151
	// shortfall subtracts the agent∪operator union. Empty on every non-recovery
	// run, keeping the strict gate byte-identical.
	var operatorExemptions []scopeExemption

	// egressTargetHosts / acceptanceCriteriaIDs are the acceptance-stage
	// prompt-response fields (E31.7 / #1535): the spec-declared egress
	// target hosts feed the ADR-050 proxy allow-list; the approved plan's
	// criterion ids are the join-key set the shipped verdict's
	// criteria[].id entries are validated against. Both empty on every
	// non-acceptance stage (the backend serves them only there) and on
	// local replay without --fetch-prompt. Function-scoped like
	// fixupExpectedHeadSHA: produced and consumed within run().
	var (
		egressTargetHosts     []string
		acceptanceCriteriaIDs []string
	)

	// acceptanceExpectedHeadSHA is the run's merge-candidate identity
	// (E31.18 / #1569): the newest reported head SHA the backend resolved
	// from its lineage ledger, served only on acceptance-stage prompt
	// responses. The pre-spawn target-identity gate below compares the
	// declared target's /healthz git_sha against it so acceptance validates
	// the merge candidate, not whatever build answers at the declared host.
	// Empty (older backend, ledger gap, or no --fetch-prompt) degrades the
	// gate to unverifiable-warn. Function-scoped like fixupExpectedHeadSHA:
	// produced and consumed within run().
	var acceptanceExpectedHeadSHA string

	// acceptanceProvisioner is the acceptance stage's declared
	// target.provisioner (ADR-086 decision 4 / #3796), served only on
	// acceptance-stage prompt responses: a NAME the pre-spawn gate resolves
	// against this host's FISHHAWK_ACCEPTANCE_PROVISIONER_<NAME>_* registry,
	// or `none`. Empty (no declaration, older backend, or no --fetch-prompt)
	// keeps the legacy FISHHAWK_ACCEPTANCE_PREVIEW_* behaviour.
	var acceptanceProvisioner string

	// Replayable scenario corpus (E72.4 / #3328), acceptance stage only.
	// acceptanceReplayIn is the prompt-served input bundle (run branch, PR +
	// issue numbers, effective criteria, served FULL retirement entries);
	// acceptanceReplaySet is the cap evidence + attribution loadReplayCorpus
	// computed from the LOADED corpus files, injected into the validated
	// verdict body; retirementDrop is the deferred drop reporter, armed the
	// instant the WIRE delivers served retirements — before the prompt file
	// exists and before the fetchErr check (binding condition 1, #3396) — and
	// disarmed only by a successful acceptance_scenarios_pushed report.
	var (
		acceptanceReplayIn  acceptanceReplayInputs
		acceptanceReplaySet scenario.ReplaySet
		retirementDrop      *retirementDropReporter
	)

	// diffCoverage is the stage's spec-declared `diff_coverage` constraint
	// (#1888), served only when the workflow declares it. Nil on every
	// non-declaring workflow and on local replay without --fetch-prompt, in
	// which case no coverage command runs and no evidence is emitted.
	// Function-scoped like acceptanceExpectedHeadSHA: produced here and
	// consumed by the measurement block below.
	var diffCoverage *upload.DiffCoverageConfig
	// planCounterfactuals is the approved plan's runner-executed
	// counterfactual list (E85.3 / #4143), executed after the committed-tree
	// verify gate passes and before gate evidence is composed.
	var planCounterfactuals []upload.CounterfactualSpec

	// forgeWritesSignal is the backend's forge_writes policy from the prompt
	// response (E72.13 / #3500): "deny" on a dev-mode fishhawkd, "" otherwise
	// and on the --prompt-file path, which fetches nothing. The THIRD deny
	// source, the backend's /healthz dev_mode (E72.16 / #3510), is probed
	// below independent of the launch path.
	var forgeWritesSignal string

	// agentSessionLedger is the lineage's agent-session ledger path (#4089),
	// set only once the lineage worktree is provisioned and its lock held, so
	// every ledger read and write happens under that lock. "" on the
	// --prompt-file path, which provisions no lineage worktree.
	var agentSessionLedger string

	// Forge-writes /healthz dev_mode probe (E72.16 / #3510): ONE direct GET
	// of <backend-url>/healthz, here — the first backend contact of run(),
	// ahead of the fetch block — so both refuseIfForgeWritesDenied sites
	// (the fetch-block site and the --prompt-file convergence site) consume
	// the same result and the fetch path pays no second probe. A
	// --prompt-file launch from an env that scrubbed FISHHAWK_FORGE_WRITES
	// fetches no prompt and so saw neither of the #3500 signals; this is what
	// covers it. Every outcome is logged; only dev_mode denies (fail-open on
	// unreachable / unverifiable / production — a production daemon omits
	// the key). Not gated on cfg.noPR: the deny is a posture, not a
	// per-write check, matching the two existing sites.
	healthz := probeBackendDevMode(ctx, cfg.backendURL)
	logEvent(logSink, "forge_writes_healthz_probe", map[string]string{
		"backend_url": cfg.backendURL,
		"outcome":     healthz.outcome,
		"detail":      healthz.detail,
	})

	// If --fetch-prompt is set and no --prompt-file was supplied,
	// pull the constructed prompt from the backend and write it to
	// a temp file. Sets cfg.promptFile so the rest of the path is
	// unchanged. --prompt-file always wins (local override for
	// replay / debug). If only --fetch-prompt is set with no
	// --stage-id, that's a config error.
	if cfg.fetchPrompt && cfg.promptFile == "" {
		if cfg.stageID == "" {
			_, _ = fmt.Fprintln(logSink,
				`{"event":"runner_failed","reason":"config","detail":"--fetch-prompt requires --stage-id"}`)
			return exitUsage
		}
		client = newUploadClient(cfg.backendURL)
		key, fetchErr := issueSigningKey(ctx, client, cfg, logSink)
		if fetchErr != nil {
			// The response text stays out of the log; only our own fixed
			// diagnostic is printed.
			detail := "signing key unavailable"
			for _, known := range []error{upload.ErrSigningKeyLocalOnly, upload.ErrSigningKeyOIDCRequired} {
				if errors.Is(fetchErr, known) {
					detail = known.Error()
				}
			}
			_, _ = fmt.Fprintf(logSink,
				`{"event":"runner_failed","reason":"issue_key","detail":%q}`+"\n", detail)
			return exitFailure
		}
		issuedKey = key
		path, sType, agentTimeoutSecs, specVerifyCmd, specVerifyTimeoutSecs, specVerifyMaxIterations, decomposedFromRunID, minRunnerVersion, agentVersionRange, agentSelfRetry, maxRetriesSnapshot, retryAttempt, scopeFiles, commitAuthorName, commitAuthorEmail, fixup, fixupBranch, expectedHeadSHA, promptBindingAssertions, applyPatches, sliceIndex, promptScopeExemptions, openPRFromHeldCommit, heldCommitSHA, heldCommitBranch, heldCommitBaseSHA, heldCommitResumeKind, heldCommitVerifiedTreeSHA, promptSupportsPushResume, heldCommitPRTitle, heldCommitPRBody, promptImplementModel, promptPlanModel, promptEgressTargetHosts, promptAcceptanceCriteriaIDs, promptAcceptanceExpectedHeadSHA, promptDiffCoverage, promptConflictResolution, promptAcceptanceReplay, promptForgeWrites, promptStageAttempt, promptReasoningEffort, promptGateContainer, promptMergeCandidateVerify, fetchedCounterfactuals, promptFixupPolicyIncrement, promptHeldCommitReviewObligation, promptSupportsReviewObligationResume, promptPlanRevision, promptSliceGate, promptAcceptanceProvisioner, promptSupportsAmendmentPark, promptSupportsPatchCoverage, promptVerifyScopedPrepass, childPrompt, fetchErr := fetchPromptToFile(ctx, client, cfg, key, logSink)
		stageAttempt = promptStageAttempt.token
		// Arm the retirement-drop reporter IMMEDIATELY (E72.4 / #3328, binding
		// condition 1) — and BEFORE the fetchErr check (#3396): the guarantee
		// starts the moment the WIRE delivered the retirements, not the moment
		// the prompt file exists. fetchPromptToFile populates sType and the
		// replay inputs as soon as FetchPrompt succeeds, so a prompt-file I/O
		// failure (temp create/chmod/write/close) arrives here with them set
		// and ships fetch_prompt_failed; a network failure arrives with both
		// zero and arms nothing (nothing was delivered, nothing to report).
		// From this line on, every return from run() — the fetch_prompt exit,
		// the version-skew and agent-version checks, the lineage block, the
		// acceptance target gate, provisionAcceptanceTree, the removal guard,
		// the verdict capture/validation, the ship and the persist step — is
		// covered by the deferred report, so an approved retirement the fetch
		// served can never be dropped silently. The closure reads client /
		// cfg / issuedKey by reference so the pre-terminal key refresh is
		// honored. Nil (no-op) when nothing was served.
		acceptanceReplayIn = promptAcceptanceReplay
		if sType == "acceptance" && len(acceptanceReplayIn.retired) > 0 {
			retirementDrop = newRetirementDropReporter(acceptanceReplayIn.retired)
			defer func() { retirementDrop.report(ctx, client, cfg, issuedKey, logSink) }()
			logEvent(logSink, "acceptance_scenario_retirement_reporter_armed", map[string]string{
				"run_id": cfg.runID, "stage_id": cfg.stageID,
				"retired_ids": strings.Join(retiredIDs(acceptanceReplayIn.retired), ","),
			})
		}
		if fetchErr != nil {
			retirementDrop.note("fetch_prompt_failed")
			_, _ = fmt.Fprintf(logSink,
				`{"event":"runner_failed","reason":"fetch_prompt","detail":%q}`+"\n", fetchErr.Error())
			return exitFailure
		}
		// The stage's effective workflow-v2 gate_container (E51.3 / #2136),
		// declared BEFORE any gate: the isolation selection is decided lazily
		// on the first gate exec and reads it then (stage > workflow >
		// FISHHAWK_GATE_IMAGE). Nil-safe on both sides.
		gateIsolation.declare(promptGateContainer)
		// Version-skew check: if the backend requires a newer runner, exit
		// immediately rather than invoking the agent with potentially
		// incompatible protocol assumptions. The runner_failed line names the
		// reason and the remedy: the local detached reaper records the LAST
		// runner_failed line as the stage failure, so without it the operator
		// sees only a generic 'runner exited 3' (#4135).
		if minRunnerVersion != "" && semverLT(runnerVersion(), minRunnerVersion) {
			_, _ = fmt.Fprintf(logSink,
				`{"event":"version_skew_detected","runner_version":%q,"min_required":%q}`+"\n",
				runnerVersion(), minRunnerVersion)
			_, _ = fmt.Fprintf(logSink,
				`{"event":"runner_failed","reason":"version_skew","detail":%q}`+"\n",
				fmt.Sprintf("fishhawk-runner %s is older than the backend's min_runner_version %s; upgrade fishhawk-runner to at least %s",
					runnerVersion(), minRunnerVersion, minRunnerVersion))
			return exitVersionSkew
		}
		// Executor agent-version compatibility check (E32.13 / #1743): when the
		// stage's executor declares an agent_version range and the resolved
		// coding-agent CLI version (the #1769-probed cfg.agentVersion) falls
		// OUTSIDE it, fail the stage LOUDLY pre-spawn (category C) — turning an
		// opaque mid-run CLI-drift break (the 2026-07-08 claude CLI auto-update,
		// #1741) into a one-line diagnosis. An unprobeable/unknown version (no
		// extractable semver token) or a malformed range degrades to a warn and
		// proceeds, mirroring semverLT's "dev" degrade. Absent range = no check.
		if agentVersionRange != "" {
			matched, comparable := matchAgentVersionRange(agentVersionRange, cfg.agentVersion)
			switch {
			case !comparable:
				_, _ = fmt.Fprintf(logSink,
					`{"event":"agent_version_uncomparable","range":%q,"resolved":%q}`+"\n",
					agentVersionRange, cfg.agentVersion)
			case !matched:
				_, _ = fmt.Fprintf(logSink,
					`{"event":"agent_version_mismatch","category":"C","range":%q,"resolved":%q}`+"\n",
					agentVersionRange, cfg.agentVersion)
				return exitFailure
			}
		}
		// Forge-writes gate (E72.13 / #3500, E72.16 / #3510), FIRST site.
		// Placed here — after the version checks and BEFORE the
		// conflict-resolution pass, the lineage worktree provisioning and the
		// held-commit PR-open below — so a denied posture (env
		// FISHHAWK_FORGE_WRITES=deny, the dev-mode backend's
		// forge_writes:"deny" on this prompt response, or its /healthz
		// dev_mode:true from the probe above) refuses the stage before any
		// forge write is reachable and before any agent is spawned.
		// Category C: the posture is not retryable.
		forgeWritesSignal = promptForgeWrites
		if refuseIfForgeWritesDenied(logSink, os.Environ(), forgeWritesSignal, healthz.devMode) {
			return exitFailure
		}
		cfg.promptFile = path
		cfg.decomposedFromRunID = decomposedFromRunID
		cfg.sliceGate = promptSliceGate
		runSliceIndex = sliceIndex
		cfg.scopeFiles = scopeFiles
		cfg.commitAuthorName = commitAuthorName
		cfg.commitAuthorEmail = commitAuthorEmail
		cfg.fixup = fixup
		cfg.fixupBranch = fixupBranch
		cfg.fixupPolicyIncrement = promptFixupPolicyIncrement
		cfg.planRevision = promptPlanRevision
		exemptOpenPR = openPRFromHeldCommit
		exemptHeldSHA = heldCommitSHA
		exemptHeldBranch = heldCommitBranch
		exemptHeldBaseSHA = heldCommitBaseSHA
		exemptResumeKind = heldCommitResumeKind
		exemptHeldVerifiedTreeSHA = heldCommitVerifiedTreeSHA
		supportsPushResume = promptSupportsPushResume
		// #5412: the backend half of the amendment-pending park handshake.
		supportsAmendmentPark = promptSupportsAmendmentPark
		// #5825: the backend half of the patch-coverage outcome handshake.
		// Without it no report carries patch_coverage_outcome.
		cfg.backendSupportsPatchCoverage = promptSupportsPatchCoverage
		// Required-review retention (ADR-140 (#5047) D9): what the backend served and
		// whether it advertised the capability, plus this dispatch's attempt token
		// the reports bind to. Held on cfg so every arming site reads one answer.
		cfg.heldReviewObligation = promptHeldCommitReviewObligation
		cfg.backendSupportsReviewObligation = promptSupportsReviewObligationResume
		cfg.stageAttempt = promptStageAttempt.token
		cfg.stageExecution = promptStageAttempt.execution
		cfg.childPrompt = childPrompt
		exemptPRTitle = heldCommitPRTitle
		exemptPRBody = heldCommitPRBody
		fixupExpectedHeadSHA = expectedHeadSHA
		fixupApplyPatches = applyPatches
		bindingAssertions = promptBindingAssertions
		// Operator scope exemptions (#1229) arrive in the prompt-response, NOT
		// the consumable #1153 sidecar, so they are captured ONCE here and held
		// in operatorExemptions for the whole stage. They MUST survive the
		// base-rebase re-invoke reset (run() ~line 1522) that reloads the
		// agent's self-exemptions from the swept sidecar — hence a separate var
		// re-merged at each openPRAndShipArtifact gate call, never cleared by
		// loadScopeExemptions.
		operatorExemptions = toScopeExemptions(promptScopeExemptions)
		// Backend-resolved implement model (#1013): held for the inv
		// construction below, where it is pinned onto agent.Invocation.Model.
		// Empty (no ladder rung supplied a model) leaves the spawn unchanged.
		implementModel = promptImplementModel
		// Backend-resolved plan model (#1416): held for the inv construction
		// below, where it is pinned onto agent.Invocation.Model for a plan-type
		// stage. Empty (no ladder rung supplied a model) leaves the spawn
		// unchanged.
		planModel = promptPlanModel
		// Backend-resolved stage reasoning effort (#3896): held for the inv
		// construction below. Logged here (non-empty only) so the trace shows
		// which level the spawn was pinned to and from which rung.
		stageEffort = promptReasoningEffort
		if stageEffort.value != "" {
			_, _ = fmt.Fprintf(logSink,
				`{"event":"reasoning_effort_resolved","run_id":%q,"stage_type":%q,"reasoning_effort":%q,"reasoning_effort_source":%q}`+"\n",
				cfg.runID, sType, stageEffort.value, stageEffort.source)
		}
		// Acceptance-stage inputs (E31.7 / #1535): held for the acceptance
		// containment branch (proxy allow-list) and the post-agent verdict
		// validation (criteria join-key membership) below. Both empty on
		// every non-acceptance stage.
		egressTargetHosts = promptEgressTargetHosts
		acceptanceCriteriaIDs = promptAcceptanceCriteriaIDs
		acceptanceExpectedHeadSHA = promptAcceptanceExpectedHeadSHA
		acceptanceProvisioner = promptAcceptanceProvisioner
		// Diff-coverage constraint (#1888): held for the measurement block
		// that runs after the committed-tree verify gate.
		diffCoverage = promptDiffCoverage
		planCounterfactuals = fetchedCounterfactuals
		stageType = sType
		// Hand the resolved scope.files to the out-of-process CLI
		// auto-PR path (#581) the same way the PR description is
		// handed off via the run/stage-keyed sidecar. Only implement stages
		// carry a scope; a write failure is non-fatal — the CLI falls
		// back to `git add -A` when the file is missing.
		if sType == "implement" && len(scopeFiles) > 0 {
			writeScopeHandoff(cfg, scopeFiles, logSink)
		}
		// Server-resolved timeout wins when operator didn't pass --timeout explicitly.
		if cfg.timeout == 0 && agentTimeoutSecs > 0 {
			cfg.timeout = time.Duration(agentTimeoutSecs) * time.Second
		}
		// Operator flag wins; fall back to spec-resolved verify settings.
		if cfg.verifyCmd == "" && specVerifyCmd != "" {
			cfg.verifyCmd = specVerifyCmd
		}
		if cfg.verifyTimeout == 0 && specVerifyTimeoutSecs > 0 {
			cfg.verifyTimeout = time.Duration(specVerifyTimeoutSecs) * time.Second
		}
		if cfg.verifyMaxIterations == 0 && specVerifyMaxIterations > 0 {
			cfg.verifyMaxIterations = specVerifyMaxIterations
		}
		// ADR-023 self-retry fields — set from prompt response, not CLI flags.
		cfg.agentSelfRetry = agentSelfRetry
		cfg.maxRetriesSnapshot = maxRetriesSnapshot
		cfg.retryAttempt = retryAttempt

		// Scoped pre-pass resolution (E118.30 / #6000, ADR-161 D6). stageType
		// and cfg.verifyCmd are final here (operator flag over spec), and this
		// is strictly BEFORE every worktree, lock and agent invocation, like the
		// #2691 refusal below. Only a verify-gated implement stage resolves the
		// field: a gate-less stage never applies it, and resolving there would
		// give it gate_evidence (demand_sources) and suppress the ADR-059
		// no-evidence review lens. The served value wins over the deprecated
		// FISHHAWK_GATE_SCOPED_PREPASS host value parsed at startup; a spec-
		// silent stage keeps exactly that value (or auto). A served member this
		// runner does not know refuses the stage (ADR-161 D2 item 5) with NO
		// fallback to the host value or auto.
		if stageType == "implement" && cfg.verifyCmd != "" {
			prepass, perr := resolveScopedPrepass(demandSources, promptVerifyScopedPrepass)
			if perr != nil {
				_, _ = fmt.Fprintf(logSink,
					`{"event":"runner_failed","reason":"config","detail":%q}`+"\n", perr.Error())
				return exitFailure
			}
			cfg.scopedPrepass = prepass
		}

		// --no-pr unsupported-push-path refusal (L1, #2691). The ORDERING is
		// load-bearing: this fires the instant the prompt response has resolved
		// cfg.noPR, cfg.fixup, cfg.decomposedFromRunID and stageType (all
		// assigned above) and strictly BEFORE the lineage-worktree block that
		// follows — so no worktree admin lock, no sweep/provision, no lineage
		// lock, no base checkout and no agent invocation has happened yet. A
		// refusal here burns ZERO agent tokens and mutates nothing. This is also
		// the FIRST point at which fix-up status is authoritative: cfg.fixup is
		// derived server-side inside the /prompt handler and is served only on
		// the prompt response, so no pre-spawn caller can know it.
		//
		// WHY only these two paths, and not --no-pr generally: a STANDALONE
		// implement stage under --no-pr stamps NONE of the three forward-gate
		// manifest flags, so its trace upload settles the stage — that is the
		// supported E22.8/#406 commit-yourself flow and it keeps working
		// unchanged. But willPushChild (#771) and willPushFixup (#794) below
		// deliberately do NOT test cfg.noPR: those gates exist to stop a
		// succeeded-but-unlanded implement stage, so a decomposition child still
		// stamps push_to_shared_branch and a fix-up pass still stamps push_fixup
		// under --no-pr. The backend then defers the stage's terminal transition
		// onto a /pull-request report that --no-pr never sends, leaving the stage
		// in `running` until the #2630 reaper sweeps it. Refusing here converts
		// that silent strand into a NAMED category-C failure via the existing
		// #1747 detached-reaper report path, before any agent pass is spent.
		if stageType == "implement" && cfg.noPR && (cfg.fixup || cfg.decomposedFromRunID != "") {
			detail := fmt.Sprintf(
				"run %s is a decomposition CHILD of parent run %s: a child's implement stage settles on its push onto the shared parent branch (push_to_shared_branch, #771), which --no-pr / push_and_open_pr=false suppresses — the stage would sit in 'running' with no /pull-request report to settle it. Dispatch this child with fishhawk_run_children, which spawns the identical child WITHOUT --no-pr",
				cfg.runID, cfg.decomposedFromRunID)
			if cfg.fixup {
				detail = fmt.Sprintf(
					"stage %s is a fix-up pass: a fix-up settles on its push onto the existing PR branch %s (push_fixup, #794), which --no-pr / push_and_open_pr=false suppresses — the stage would sit in 'running' with no /pull-request report to settle it. Re-dispatch this stage without push_and_open_pr=false",
					cfg.stageID, cfg.fixupBranch)
			}
			_, _ = fmt.Fprintf(logSink,
				`{"event":"runner_failed","reason":"no_pr_unsupported_push_path","detail":%q}`+"\n", detail)
			return exitFailure
		}

		// GitLab push-credential preflight (E45.82 / #3617). A gitlab run needs
		// TWO credentials — the daemon's FISHHAWKD_GITLAB_TOKEN and the RUNNER
		// process's FISHHAWK_GITLAB_TOKEN — and before this refusal the second
		// was resolved only at mintImplementToken, i.e. AFTER a complete paid
		// agent pass, surfacing as a category-C failure at the push.
		//
		// The ORDERING is load-bearing for the same reason the #2691 block above
		// is: this fires the instant the prompt response has resolved stageType,
		// cfg.noPR, cfg.fixup and cfg.decomposedFromRunID, and strictly BEFORE
		// the lineage-worktree admin lock, the sweep/provision, the lineage lock,
		// the base checkout and the agent invocation — so a refusal burns ZERO
		// agent tokens and mutates nothing. It fires AFTER the prompt fetch
		// rather than at flag-parse time because cfg.fixup and stageType are
		// derived server-side and served only on the prompt response.
		//
		// It covers BOTH runner channels, local and gitlab_ci: the predicate
		// never consults detectRunnerKind, because a CI job missing the
		// FISHHAWK_GITLAB_TOKEN CI/CD variable would fail at the push just as a
		// local runner does, and the runner reads that variable through the same
		// os.Getenv in either channel. Presence is decided SILENTLY — the token,
		// its length and any prefix are never logged on the success path.
		if gitLabPushCredentialRequired(stageType, cfg) {
			if _, err := resolveGitLabPushToken(os.Getenv); err != nil {
				_, _ = fmt.Fprintf(logSink,
					`{"event":"runner_failed","reason":"gitlab_push_credential_missing","detail":%q}`+"\n", err.Error())
				return exitFailure
			}
		}

		// Conflict-resolution pass (E64.62 / #3202, #3340). ORDERING is
		// load-bearing: this routes BEFORE the lineage-worktree block and before
		// every implement-path branch / worktree / verify wiring below, because
		// the pass is not an implement pass. It ESTABLISHES its OWN detached
		// throwaway tree at the run-branch tip fetched fresh from the remote
		// (establishConflictResolutionTree, #3340) — it does NOT assume the
		// dispatch checkout sits at that tip, because on the local loop it does
		// not: the dispatch checkout is the operator's main checkout on `main`,
		// and the lineage worktree the block below would provision is detached
		// back to its pre-agent ref by working_tree_restored, so neither ever
		// sits at the run-branch tip. The pass merges the advanced base in that
		// throwaway tree, gates the agent to the conflicted hunks, pushes its
		// single merge commit itself, and REPORTS the terminal outcome. Taking
		// any of the implement wiring first would relocate the working directory
		// out from under the establishment the pass owns.
		//
		// promptConflictResolution is nil unless the backend served a fully
		// populated instruction (conflictResolutionFromPrompt refuses a
		// half-populated one), so an ordinary implement or fix-up dispatch falls
		// through here byte-identically to today.
		if stageType == "implement" && promptConflictResolution != nil {
			return runConflictResolutionStage(ctx, cfg, *promptConflictResolution, client, key, logSink)
		}

		// Merge-candidate verify pass (ADR-090 D3 / #4018). Routed beside the
		// conflict-resolution pass and for the same reason: it is not an
		// implement pass. It runs AFTER gateIsolation.declare and the verify
		// cfg fallback above (it needs both) and BEFORE the lineage-worktree
		// block and pinBase below, so #3973's declared-base seeding and
		// cfg.pinnedBaseSHA are never reached and CommitAndPush is never
		// called: the pass fetches the run-branch tip into a remote-tracking
		// ref, runs ONLY the declared verify in full form in the isolated
		// committed-tree gate, and reports one merge_candidate_verified
		// outcome. nil unless the backend served a fully populated
		// instruction, so every other dispatch falls through unchanged.
		if stageType == "implement" && promptMergeCandidateVerify != nil {
			return runMergeCandidateVerifyStage(ctx, cfg, *promptMergeCandidateVerify, client, key, logSink)
		}

		// Per-run working-tree isolation (E22.X / #1137). This is the first
		// point the runner knows decomposedFromRunID, so it is where the
		// lineage worktree is provisioned. Compute the lineage root (parent
		// id for a decomposed child so siblings share a tree, else this run's
		// id), provision/reuse the worktree against the ORIGINAL operator
		// checkout, take the same-lineage lock, and relocate cfg.workingDir
		// into the worktree — every downstream `repoDir := cfg.workingDir`
		// git op then runs in isolation with no further change. The lock is
		// released at stage end via defer.
		root := lineageRoot(cfg.runID, cfg.decomposedFromRunID, cfg.parallelIsolate)
		baseRepoDir := cfg.workingDir
		if baseRepoDir == "" {
			baseRepoDir = "."
		}
		// Cross-lineage worktree-admin safety (#1181, issue option (b)): a
		// sibling run of a DIFFERENT lineage must not interleave its
		// `git worktree add`/`list` with this run's sweep `git worktree
		// remove --force` on the shared gitdir — git gives no
		// cross-invocation mutual-exclusion guarantee, so we serialize the
		// fast sweep+provision critical section ourselves. The lock BLOCKS
		// (cross-lineage concurrency is the feature's expected steady state,
		// not a bug) and is held ONLY here — released the moment provision
		// returns, before the long stage.
		adminRelease, adminErr := acquireWorktreeAdminLock(ctx, baseRepoDir, logSink)
		if adminErr != nil {
			_, _ = fmt.Fprintf(logSink,
				`{"event":"runner_failed","reason":"worktree_admin_lock","detail":%q}`+"\n", adminErr.Error())
			return exitFailure
		}
		// Reclaim worktrees of terminal lineages before provisioning a new
		// one (#1137). Best-effort: it never fails the stage and never
		// removes a worktree whose lineage the backend doesn't report
		// complete.
		sweepTerminalWorktrees(ctx, baseRepoDir, client, logSink)
		wt, provErr := provisionLineageWorktree(ctx, baseRepoDir, root, resolveImplementBaseRef(cfg), logSink)
		if provErr != nil {
			adminRelease()
			_, _ = fmt.Fprintf(logSink,
				`{"event":"runner_failed","reason":%q,"detail":%q}`+"\n",
				worktreeProvisionFailureReason(provErr), provErr.Error())
			return exitFailure
		}
		// Critical section done — release the cross-lineage admin lock before
		// the long stage; the per-lineage lock below independently guards
		// same-lineage serialization.
		adminRelease()
		// Record the lineage root's FULL run id beside the worktree so a
		// later sweep can resolve the short `run-<root>` dir name back to a
		// run id for the lineage_complete read (best-effort).
		writeLineageRunID(ctx, baseRepoDir, root,
			lineageRootFull(cfg.runID, cfg.decomposedFromRunID, cfg.parallelIsolate), logSink)
		// Thread the backend read the lineage-lock holder rule needs (#2545).
		// Deliberately a type assertion rather than a widened uploadClient
		// interface: only the production *upload.Client implements RunState, and
		// a nil/incapable client selects evictTerminalLockHolder's refuse branch,
		// which is exactly today's fail-loud behavior.
		var lockStateClient runStateClient
		if rc, ok := client.(runStateClient); ok {
			lockStateClient = rc
		}
		release, lockErr := acquireLineageLock(ctx, baseRepoDir, root, cfg.runID, lockStateClient, logSink)
		if lockErr != nil {
			_, _ = fmt.Fprintf(logSink,
				`{"event":"runner_failed","reason":"lineage_lock","detail":%q}`+"\n", lockErr.Error())
			return exitFailure
		}
		defer release()
		cfg.workingDir = wt
		if d, derr := worktreesDir(ctx, baseRepoDir); derr == nil {
			agentSessionLedger = agentSessionLedgerPath(d, root)
		}
	}

	// Forge-writes gate (E72.13 / #3500, E72.16 / #3510), SECOND site: the
	// convergence point the --prompt-file path reaches without passing the
	// fetch block above. Evaluated before the held-commit PR-open and before
	// the agent invocation is wired, with the env and the /healthz dev_mode
	// probe as the signals on that path (forgeWritesSignal is "" when nothing
	// was fetched — the probe is what covers a --prompt-file launch whose env
	// was scrubbed, #3510). On the fetched path the first site already
	// passed, so this re-evaluation of the same inputs proceeds identically
	// and logs nothing.
	if refuseIfForgeWritesDenied(logSink, os.Environ(), forgeWritesSignal, healthz.devMode) {
		return exitFailure
	}

	// Operator EXEMPT resolution of a scope-completeness park (#1231): the
	// stage's gate-verified commit already sits on its run branch (the park
	// pushed it; ADR-035 sole-writer), so open the PR from that exact held
	// commit with ZERO agent re-invocation. Handled HERE — before the prompt
	// file is read and the agent.Invocation is wired below — so the agent
	// invoker is provably never spawned on the exempt path (the e2e asserts
	// invoker-called-exactly-once across the park+exempt sequence). No
	// CommitAndPush, no gates, no trace bundle: the commit and its verified
	// tree are unchanged from the park.
	//
	// The PR-open CHECKPOINT resume (#2169, exemptResumeKind == "pr_open")
	// deliberately reuses this SAME short-circuit rather than building a second
	// recovery flow: its precondition is identical (a gate-verified commit
	// already on the run branch) and its position here is exactly what
	// guarantees the agent invoker is never spawned. openHeldCommitPR branches
	// on the kind for the extra remote-tip guard that resume needs.
	// DEFENCE IN DEPTH (#2630): a fix-up dispatch carries a fix-up prompt the
	// runner MUST run — taking the held-commit short-circuit would re-open the PR
	// from the stale held commit and DISCARD the fix the operator requested. The
	// backend gate (resolveHeldCommitExemption) already refuses to emit the
	// held-commit fields on a fix-up, so a current backend never sends both; but a
	// NEW runner against an OLD backend that predates that gate could still receive
	// both. The prompt is the authoritative statement of what the dispatch was FOR,
	// and it carries cfg.fixup — so honor the fix-up and ignore the held-commit
	// fields, falling through to the ordinary agent fix-up path below. This is a
	// BACKSTOP, not the control: the backend gate is the control.
	if exemptOpenPR && cfg.fixup {
		_, _ = fmt.Fprintf(logSink,
			`{"event":"held_commit_fields_ignored_on_fixup","run_id":%q,"stage_id":%q,"held_sha":%q}`+"\n",
			cfg.runID, cfg.stageID, exemptHeldSHA)
		exemptOpenPR = false
	}
	// REQUIRED-REVIEW GUARD (ADR-140 (#5047) D9, Runner skew). A backend that does
	// not advertise the capability, or sends no obligation list, proves nothing:
	// resuming would ship a held commit that may still owe a required review. So
	// this dispatch runs the ordinary agent pass, the same fallback a reverify
	// precheck miss takes. The cost is one agent pass per such resume during skew,
	// non-gating configurations included, because the runner cannot read review
	// configuration.
	if exemptOpenPR && !heldResumeObligationProven(cfg, exemptResumeKind) {
		_, _ = fmt.Fprintf(logSink,
			`{"event":"held_commit_resume_path","run_id":%q,"stage_id":%q,"path":"fallback_agent_rerun","reason":"review_obligation_unknown_backend","held_sha":%q}`+"\n",
			cfg.runID, cfg.stageID, exemptHeldSHA)
		exemptOpenPR = false
	}
	// REVERIFY RESUME (#4190). A standalone open-PR stage whose committed-tree
	// verify failed category C can be served an eligible agent-pass pin
	// from a recorded `reverify` checkpoint. Instead of re-running the
	// agent, re-run the reproducible pre-push gates and ONE full-form verify
	// over that commit (runReverifyResume). reverifyPrecheck decides whether the
	// commit can be resumed at all; a miss is a FALLBACK — the ordinary agent
	// pass runs in this same dispatch, and the path taken is logged either way.
	// A decomposition child is never intercepted: openHeldCommitPR refuses a
	// non-push kind for a child permanently, before any forge touch.
	if exemptOpenPR && exemptResumeKind == resumeKindReverify && cfg.decomposedFromRunID == "" {
		repoDir := cfg.workingDir
		if repoDir == "" {
			repoDir = "."
		}
		held := reverifyHeld{
			repoDir:           repoDir,
			verifyCmd:         cfg.verifyCmd,
			heldSHA:           exemptHeldSHA,
			baseSHA:           exemptHeldBaseSHA,
			baseBranch:        resolveImplementBaseRef(cfg),
			scopeFiles:        cfg.scopeFiles,
			bindingAssertions: bindingAssertions,
			scopeExemptions:   operatorExemptions,
		}
		// The fresh base fetch authenticates with the stage's push credential
		// when one can be minted; a mint failure falls back to ambient auth
		// (the fetch itself then decides).
		if client != nil && issuedKey != nil {
			if tok, merr := mintImplementToken(ctx, cfg, client, issuedKey, logSink); merr == nil {
				held.pushToken = tok
			}
		}
		if tok, detail := reverifyPrecheck(ctx, held); tok != "" {
			_, _ = fmt.Fprintf(logSink,
				`{"event":"held_commit_resume_path","run_id":%q,"stage_id":%q,"path":"fallback_agent_rerun","reason":%q,"detail":%q,"held_sha":%q}`+"\n",
				cfg.runID, cfg.stageID, tok, detail, exemptHeldSHA)
			exemptOpenPR = false
		} else {
			_, _ = fmt.Fprintf(logSink,
				`{"event":"held_commit_resume_path","run_id":%q,"stage_id":%q,"path":"reverify","held_sha":%q}`+"\n",
				cfg.runID, cfg.stageID, exemptHeldSHA)
			return runReverifyResume(ctx, cfg, held, exemptHeldBranch, exemptPRTitle, exemptPRBody, logSink, client, issuedKey)
		}
	}
	if exemptOpenPR {
		return openHeldCommitPR(ctx, cfg, exemptHeldSHA, exemptHeldBranch, exemptHeldBaseSHA, exemptResumeKind, exemptHeldVerifiedTreeSHA, exemptPRTitle, exemptPRBody, logSink, client, issuedKey)
	}

	if cfg.promptFile == "" {
		// Scaffold mode preserved: --prompt-file unset (and not
		// fetched) means "exercise the dispatch path; do not invoke
		// the agent."
		return exitOK
	}

	prompt, err := os.ReadFile(cfg.promptFile)
	if err != nil {
		_, _ = fmt.Fprintf(logSink,
			`{"event":"runner_failed","reason":"read_prompt","detail":%q}`+"\n", err.Error())
		return exitUsage
	}

	// Apply the 15-minute fallback when no timeout was resolved by the
	// operator flag or the server-fetch path above. Covers the case where
	// --fetch-prompt was not used, or the server returned 0.
	if cfg.timeout == 0 {
		cfg.timeout = 15 * time.Minute
	}

	// The #4023 two-budget stage clock: executor.timeout bounds each agent
	// invocation (observed here, enforced by agent.Budget.Timeout), and the
	// gate phase gets its own budget of gateBudgetVerifyForms x the effective
	// executor.verify.timeout of verify-execution time. It rides ctx so every
	// gate site (runVerifyCommittedTreeEnv, runVerifyGate, verifyLockRerunFits,
	// gateTimedOutReason) reads the same clock; its report hook is wired to the
	// progress tee below.
	phaseClock := newStagePhaseClock(cfg.timeout, cfg.verifyTimeout)
	ctx = withStagePhases(ctx, phaseClock)

	// From here on the runner's structured stderr stream (logSink) has
	// concurrent producers during the agent invocation: the agent
	// heartbeat goroutine (wired below via inv.ProgressSink) and the
	// mid-stage scope-amendment watcher (#1035). io.Writer carries no
	// concurrency guarantee, so serialize every write behind a mutex —
	// a torn pair of single-line fmt.Fprintf writes would produce a line
	// the fishhawk-mcp relay's JSON scanner rejects. Reassigning the local
	// keeps every existing logSink call site (and ProgressSink) on the
	// guarded writer with no further changes.
	logSink = newSyncWriter(logSink)

	inv := agent.Invocation{
		RunID:      cfg.runID,
		Stage:      cfg.stage,
		Prompt:     string(prompt),
		WorkingDir: cfg.workingDir,
		Budget: agent.Budget{
			MaxTokens: cfg.maxTokens,
			Timeout:   cfg.timeout,
		},
		Env: map[string]string{},
		// Wire mid-stage progress heartbeats to logSink (the runner's
		// structured stderr stream, which the fishhawk-mcp run_stage
		// relay forwards as progress notifications). The agent adapter
		// emits a single-line stage_progress JSON heartbeat here every
		// ~15s during the agent invocation so a long stage is visibly
		// progressing rather than silent (#580). These never enter the
		// signed trace bundle. Reverting this one line fully disables
		// emission.
		ProgressSink: logSink,
	}

	// Default-deny the agent's inherited environment (#2894). Until this
	// assignment the non-acceptance agent was the ONE subprocess class with no
	// env allow-list: a nil Invocation.BaseEnv is inherit-parent-env in both
	// adapters, so the implement/plan/review agent saw the runner's whole
	// os.Environ() — the ambient operator bearer FISHHAWK_API_TOKEN, the GitHub
	// App installation token, and anything else the runner carried. agentenv
	// composes the same default-deny allow-list posture gateenv.go gives gate
	// subprocesses and acceptenv gives the acceptance agent.
	//
	// It is assigned to the shared `inv` and therefore covers every derived
	// invocation by value — the fix-up dispatch, the verify-fix re-invoke
	// (fixInv := baseInv) and the base-rebase re-invoke (reinvokeInv := baseInv)
	// — the same seam inv.Model above rides, and the implement-stage signal
	// sandbox's inv.ExecWrapper (#4858, configured just before the primary
	// agent loop) rides it too.
	//
	// Placed BEFORE the `if stageType == "acceptance"` block, whose acceptenv
	// assignment overwrites BaseEnv, so the acceptance posture is unchanged by
	// construction and no stage-type condition is needed here. The two
	// credentials the agent legitimately needs are OVERLAYS applied on top by
	// the adapter, not inheritance: the run-bound MCP token (inv.Env below) and
	// the model API key (apiKeyForAgent reads the runner's OWN process env,
	// which this snapshot filter never mutates).
	agentBaseEnv, agentEnvRefused := agentenv.Env(os.Environ())
	inv.BaseEnv = agentBaseEnv
	if len(agentEnvRefused) > 0 {
		refusedJSON, _ := json.Marshal(agentEnvRefused)
		_, _ = fmt.Fprintf(logSink,
			`{"event":"agent_env_refused","run_id":%q,"names":%s}`+"\n",
			cfg.runID, refusedJSON)
	}

	// Pin the backend-resolved implement model onto the spawn (#1013). The
	// claudecode adapter appends `--model <inv.Model>` when this is non-empty;
	// empty (no ladder rung supplied a model — the common case) appends no
	// --model flag, byte-identical to today. This single assignment covers
	// every spawn path — primary implement, fix-up dispatch (a fresh run()
	// invocation), the verify-fix re-invoke, and the base-rebase re-invoke —
	// because each derives its agent.Invocation from this inv by value
	// (fixInv := baseInv, reinvokeInv := baseInv), inheriting Model.
	inv.Model = implementModel

	// Pin the backend-resolved plan model onto a plan-stage spawn (#1416). Plan
	// and implement stages are both spawned by the runner from a fetched prompt,
	// so the plan model reuses the same FetchedPrompt -> inv.Model seam. Gated on
	// the plan stage type so the implement path's inv.Model above is untouched;
	// planModel is empty on every non-plan stage and whenever no rung supplied a
	// model, so an empty assignment here is byte-identical to today's spawn.
	if stageType == "plan" {
		inv.Model = planModel
	}

	// Pin the backend-resolved stage reasoning effort onto the spawn (#3896).
	// Unlike the model this is NOT stage-gated: the backend resolves the
	// DISPATCHED stage's executor effort, so the value already belongs to this
	// stage, whatever its type. Every derived invocation (fix-up, verify-fix
	// and base-rebase re-invokes) copies inv by value and inherits it. Empty
	// (no effort declared) adds no flag — byte-identical to today's spawn.
	inv.ReasoningEffort = stageEffort.value

	// Constrain the plan-stage agent's standard_v1 artifact to the canonical
	// schema's SHAPE via the claude CLI --json-schema structured-output flag
	// (#1325), so a schema-invalid plan shape becomes (near-)impossible rather
	// than the auto-retried norm. Populated ONLY for the plan stage (the same
	// gate the post-invoke plan handling uses: a plan-out path on a non-
	// implement/non-review stage); empty stageType (local replay without
	// --fetch-prompt) preserves the historical --plan-out-driven behavior.
	//
	// NOTE: inv.JSONSchema (and the captured Result.StructuredOutput it
	// produces) are honored ONLY by the claudecode backend; on any other
	// backend they are a documented graceful no-op — the field is ignored and
	// StructuredOutput stays nil, so the run falls through to TryCoerce+validate.
	//
	// Graceful degradation (#1325): if the derivation errors (a malformed
	// embedded schema, an unresolvable $ref, or a future unsupported keyword),
	// log and leave inv.JSONSchema empty — proceed UNCONSTRAINED rather than
	// hard-fail the stage. The TryCoerce+validate path remains the fallback.
	if cfg.planOut != "" && stageType != "implement" && stageType != "review" {
		if schema, derr := deriveStructuredOutputSchema(); derr != nil {
			_, _ = fmt.Fprintf(logSink,
				`{"event":"plan_schema_derive_failed","run_id":%q,"detail":%q}`+"\n",
				cfg.runID, derr.Error())
		} else {
			inv.JSONSchema = string(schema)
		}
	}

	// Install the source and both progress hooks together, exactly once.
	// Fix-ups can enter a gate before the common post-checkout call below.
	mcpBearerToken := ""
	setupMCP := sync.OnceFunc(func() {
		switch {
		case stageType == "acceptance":
			// ADR-050 decision 2: evidence ships under signature alone.
			_, _ = fmt.Fprintf(logSink,
				`{"event":"acceptance_no_mcp_token","run_id":%q,"stage_id":%q}`+"\n",
				cfg.runID, cfg.stageID)
		case issuedKey != nil:
			var binding *upload.MCPTokenBinding
			if stageType == "implement" {
				// Pin this dispatch's prepared HEAD, even if a later spawn
				// moves it. An unavailable HEAD selects ordinary issuance.
				head, _ := gitRevParseHEAD(ctx, baseAdvanceRepoDir(cfg))
				binding = upload.NewMCPTokenBinding(cfg.stageID, stageAttempt, head)
			}
			source := newAttemptMCPTokenSource(client, cfg.runID, issuedKey, binding, logSink)
			tok, err := source.mint(ctx)
			if err != nil {
				_, _ = fmt.Fprintf(logSink, `{"event":"mcp_token_fetch_failed","run_id":%q}`+"\n", cfg.runID)
			} else {
				cfg.mcpTokens = source
				mcpBearerToken = tok.Token
				inv.Env["FISHHAWK_API_TOKEN"] = tok.Token
				inv.Env["FISHHAWK_BACKEND_URL"] = cfg.backendURL
				_, _ = fmt.Fprintf(logSink, `{"event":"mcp_token_issued","run_id":%q,"expires_at":%q}`+"\n",
					cfg.runID, tok.ExpiresAt.Format(time.RFC3339))
			}
		}

		// Heartbeats and diagnostics share the synchronized log sink.
		// Without a bearer the tee only forwards the original bytes.
		tee := newProgressTee(inv.ProgressSink, client, cfg.runID, cfg.stageID, mcpBearerToken, logSink)
		tee.tokens = cfg.mcpTokens
		tee.phases = phaseClock
		phaseClock.report = tee.reportPhase
		if stageType == "implement" && cfg.uploadTrace && cfg.verifyCmd != "" && !cfg.noPR {
			cfg.signer = newSignerWait(tee, client)
		}
		inv.ProgressSink = tee
	})
	if stageType != "implement" {
		setupMCP()
	}

	// Acceptance-agent containment (E31.7 / #1535, ADR-050 / ADR-049 #4).
	// The acceptance agent validates the RUNNING INSTANCE from intent +
	// criteria, never the diff, and is treated as potentially
	// prompt-injected — so before it spawns:
	//
	//   1. WorkingDir moves to a fresh empty temp dir. This is
	//      diff-withholding (ADR-049 #4: the tree must not leak into the
	//      independent validation) plus accidental-write hygiene ONLY —
	//      it does NOT remove repo write access or authority, since a
	//      child process can still write by absolute path. The real
	//      authority boundary is that the invocation env carries no
	//      repo-write credential of any kind (acceptenv denies
	//      GITHUB_TOKEN / GH_TOKEN / FISHHAWK_GITHUB_TOKEN and the
	//      MCP-token block above never runs), the acceptance AGENT
	//      performs no git add/commit/push and never opens a PR (every
	//      agent-driven commit/PR path below is stage-gated to implement;
	//      the one acceptance-stage write — the post-verdict scenario-corpus
	//      commit, E72.4 / #3328 — is made by the RUNNER with host
	//      credentials, confined to acceptance/scenarios/**, after the
	//      agent has exited), and hostile filesystem writes remain the
	//      documented OS-sandbox residual (ADR-050; runner README residual
	//      note; #611-class).
	//   2. The ADR-050 egress proxy starts with the composed allow-list
	//      (spec-declared target hosts + model APIs + backend). A start
	//      error fails the stage category-C BEFORE any agent spawn — the
	//      acceptance agent never runs uncontained.
	//   2b. The acceptance spawn is wrapped in the OS-level net sandbox
	//      (Seatbelt via sandbox-exec on macOS, #3393) so no DESCENDANT
	//      can opt out of the proxy by clearing its env; policy
	//      FISHHAWK_ACCEPTANCE_NET_SANDBOX, unavailable is LOUD, never
	//      silent.
	//   1b. Credential isolation (E72.40 / #3792), policy
	//      FISHHAWK_ACCEPTANCE_CREDENTIAL_ISOLATION=auto|require|off: unless
	//      off, the agent is cut off from the runner host's ambient forge
	//      credentials — a runner-created empty 0700 synthetic HOME (only
	//      with an env-carried model credential; auto otherwise keeps the
	//      real HOME LOUDLY, require fails category-C pre-spawn), the git
	//      config pins, the credential-locator passthroughs refused, and on
	//      darwin the Seatbelt keychain / credential-file / ssh-agent denies
	//      (2b). Both temp dirs are removed by defers, which cover the
	//      failed, cancelled (SIGTERM cancels the NotifyContext) and
	//      pre-spawn-failure returns; a SIGKILLed runner leaks them.
	//   3. The invocation env is REPLACED with the acceptenv minimized
	//      set (BaseEnv): default-deny essentials + model key +
	//      operator-declared FISHHAWK_ACCEPTANCE_ENV_* passthrough, with
	//      HTTP(S)_PROXY pointed at the proxy, then — unless credential
	//      isolation is off — re-pointed at the synthetic HOME and git-pinned
	//      by acceptenv.IsolateCredentials. Refused passthrough names are
	//      logged, never honored.
	//   4. The verdict schema constrains claudecode structured output;
	//      other backends fall back to the keyed verdict file named
	//      in the prompt, then the legacy fixed path.
	//   5. Known-value redaction (E72.41 / #3793): the values bound into
	//      the agent (acceptanceKnownValueSource) compile into
	//      acceptanceKnown, which scrubs the shipped verdict, the shipped
	//      transcript, and the events + manifest failure reason of BOTH
	//      bundle variants. Values under redaction.MinKnownValueBytes are
	//      NOT redacted and are logged by binding NAME
	//      (acceptance_known_value_below_floor), never by value.
	//
	// acceptanceKnown is declared at run() scope and ASSIGNED (never
	// re-declared) inside the block below, so the verdict, transcript and
	// bundle sites further down see the compiled set. nil on every other
	// stage, which keeps their redaction byte-identical.
	var acceptanceKnown *redaction.KnownValues
	// releaseAcceptancePreview is the acceptance preview teardown, assigned
	// inside the block below when a teardown command is configured and called
	// SYNCHRONOUSLY after the watch joins, before the first terminal
	// egress (#4308). nil on every other stage and whenever no teardown runs.
	var releaseAcceptancePreview func() string
	var targetWatch *acceptanceTargetWatch
	if stageType == "acceptance" {
		tmpDir, err := os.MkdirTemp("", "fishhawk-acceptance-*")
		if err != nil {
			_, _ = fmt.Fprintf(logSink,
				`{"event":"runner_failed","reason":"acceptance_workdir","category":"C","detail":%q}`+"\n",
				err.Error())
			return exitFailure
		}
		defer cleanupAcceptanceDir(tmpDir, "acceptance_workdir_cleanup_failed", logSink)
		inv.WorkingDir = tmpDir

		// Credential isolation (1b above), resolved BEFORE the proxy starts
		// so a config/require failure spawns nothing.
		credIso, credFailReason, credFailDetail := resolveAcceptanceCredentialIsolation(
			os.Getenv, os.Environ(), cfg.agent, realHomeDirs, logSink)
		if credFailReason != "" {
			_, _ = fmt.Fprintf(logSink,
				`{"event":"runner_failed","reason":%q,"category":"C","detail":%q}`+"\n",
				credFailReason, credFailDetail)
			return exitFailure
		}
		acceptanceHome := ""
		if credIso.homeIsolated {
			acceptanceHome, err = acceptanceHomeMkdirTemp("", "fishhawk-acceptance-home-*")
			if err != nil {
				_, _ = fmt.Fprintf(logSink,
					`{"event":"runner_failed","reason":"acceptance_home","category":"C","detail":%q}`+"\n",
					err.Error())
				return exitFailure
			}
			defer cleanupAcceptanceDir(acceptanceHome, "acceptance_home_cleanup_failed", logSink)
		}

		// Per-stage environment (ADR-115 / #4019, acceptancestageenv.go),
		// BEFORE the proxy so the proxy, the Seatbelt allow-list and the gate
		// all consume the rebound target. The target host is resolved first
		// (no allocation for an unsupported host), then a block is leased.
		// The Release defer is registered HERE, before the gate's teardown
		// defer, so LIFO releases the block only after teardown.
		var stageEnv *acceptanceStageEnv
		if acceptanceReplayIn.stageEnvironment {
			se, seFailReason, seFailDetail := setupAcceptanceStageEnvironment(cfg.runID, cfg.stageID, egressTargetHosts, logSink)
			if seFailReason != "" {
				_, _ = fmt.Fprintf(logSink,
					`{"event":"runner_failed","reason":%q,"category":"C","detail":%q}`+"\n",
					seFailReason, seFailDetail)
				return exitFailure
			}
			defer se.lease.Release()
			stageEnv = se
			egressTargetHosts = []string{se.allocated}
			acceptanceReplayIn.restoreAuthority = se.restoreAuthority
		}

		destinations, chatGPT := acceptanceDestinations(os.Getenv, cfg.agent, credIso, egressTargetHosts, cfg.backendURL)
		proxy, err := egressproxy.Start(egressproxy.Config{
			AllowHosts: destinations,
			Logf: func(format string, args ...any) {
				_, _ = fmt.Fprintf(logSink,
					`{"event":"acceptance_egress","run_id":%q,"detail":%q}`+"\n",
					cfg.runID, fmt.Sprintf(format, args...))
			},
		})
		if err != nil {
			_, _ = fmt.Fprintf(logSink,
				`{"event":"runner_failed","reason":"acceptance_egress_proxy","category":"C","detail":%q}`+"\n",
				err.Error())
			return exitFailure
		}
		defer func() { _ = proxy.Close() }()

		// OS-level confinement of the WHOLE acceptance process tree (#3393):
		// the env-carried controls above bind only cooperating processes —
		// a nested `env -i fishhawk-runner …` inherited none of them and
		// pushed to the real repository. On macOS the spawn is wrapped in
		// `sandbox-exec -p <profile>` (runner/internal/netsandbox), whose
		// Seatbelt profile denies every outbound IP connection except the
		// proxy's own loopback port and the allow-list's loopback entries;
		// descendants inherit it regardless of their env. Rendered strictly
		// AFTER egressproxy.Start (the proxy port is dynamic) and BEFORE the
		// target gate / tree provisioning. Policy:
		// FISHHAWK_ACCEPTANCE_NET_SANDBOX=auto|require|off; a failing branch
		// (invalid mode, require+unavailable, malformed profile, an
		// unresolvable credential path) fails category-C with NO agent spawn
		// — the same shape as the proxy-start failure right above. While
		// credential isolation is active the profile also carries its
		// keychain / credential-file / ssh-agent denies (#3792).
		var sandboxExtraOpts []netsandbox.ProfileOption
		if cfg.agent == "antigravity" {
			sandboxExtraOpts = append(sandboxExtraOpts, netsandbox.WithLocalLoopbackIPC())
		}
		sandboxWrapper, sandboxFailReason, sandboxFailDetail := configureAcceptanceNetSandbox(
			ctx, os.Getenv, proxy.URL(),
			destinations,
			credIso, probeNetSandbox, logSink, sandboxExtraOpts...)
		// ADR-172 disallows the normal env-only fallback for this grant.
		// On failure the deferred Close runs before any preview or agent spawn.
		if chatGPT && sandboxFailReason == "" && len(sandboxWrapper) == 0 {
			sandboxFailReason = "acceptance_net_sandbox_required"
			sandboxFailDetail = "Codex ChatGPT access requires the OS network sandbox"
		}
		_, _ = fmt.Fprintf(logSink, `{"event":"acceptance_codex_chatgpt","granted":%t}`+"\n", chatGPT && sandboxFailReason == "")
		if sandboxFailReason != "" {
			_, _ = fmt.Fprintf(logSink,
				`{"event":"runner_failed","reason":%q,"category":"C","detail":%q}`+"\n",
				sandboxFailReason, sandboxFailDetail)
			return exitFailure
		}
		inv.ExecWrapper = sandboxWrapper

		// Pre-spawn target-identity gate + preview provisioning hook
		// (E31.18 / #1569): provisioner resolution (the declared
		// target.provisioner against this host's
		// FISHHAWK_ACCEPTANCE_PROVISIONER_<NAME>_* registry, or the legacy
		// FISHHAWK_ACCEPTANCE_PREVIEW_CMD when none is declared, #3796) →
		// provision → readiness poll → /healthz git_sha identity check against the
		// backend-resolved merge-candidate head. Stale, unreachable, or a
		// provision failure fails the stage category-C BEFORE any spawn —
		// acceptance must never validate the wrong build. Missing expected
		// heads fail closed. An unverifiable identity warns and proceeds
		// unless spec provisioning requires verification. The
		// teardown hook is deferred IMMEDIATELY so it runs on every
		// post-provision return before the spawn — the failure paths right
		// below and the cancel path — and is ALSO released synchronously
		// (releaseAcceptancePreview) once the watch stops and BEFORE the
		// trace / transcript / verdict ship: any of those can settle the
		// stage and free the shared local-acceptance slot, so the next
		// acceptance's provision would otherwise race this one's removal of
		// the shared fixed preview worktree (#4308). The teardown is
		// idempotent, so the defer is a no-op after the release.
		// The probe dials direct from the runner process, not through the
		// egress proxy — the proxy contains the agent, not the runner.
		// A relative provision command must resolve against
		// the operator's dispatch checkout (which carries .env), not the
		// runner-inherited fishhawk-mcp cwd nor the lineage worktree
		// (#1746). hookDir rides inside the gate config; empty falls back
		// to the runner cwd (os/exec semantics), preserving prior behavior.
		// A declared but unregistered provisioner fails category-C
		// acceptance_provisioner_unregistered here, before any spawn.
		//
		// Resolution order (ADR-160 D4, #5990): a served acceptance_provision
		// (the stage's target.provision) is the ONLY command source for its
		// stage. specProvisionGateConfig builds the gate config from the served
		// block alone (source spec_argv) and never reads the named registry's
		// or the legacy pair's values, so a supply-off, checkout-mismatch,
		// provision or identity refusal never falls back to either. Only a
		// stage served no block resolves through previewGateConfigFor
		// (declared name → registry, `none`, else the legacy pair), and the gate
		// logs acceptance_provisioner_deprecated_source for those on a runner
		// dispatched with a working_dir.
		var gcfg previewGateConfig
		if acceptanceReplayIn.provision != nil {
			gcfg = specProvisionGateConfig(os.Getenv, os.Environ(), acceptanceReplayIn.provision)
		} else {
			gcfg = previewGateConfigFor(os.Getenv, acceptanceProvisioner)
		}
		gcfg.hookDir = dispatchWorkingDir
		if stageEnv != nil {
			gcfg.stageEnv = stageEnv.lease.Env()
		}
		gateTeardown, seed, gateFailReason, gateFailDetail := acceptanceTargetGate(
			ctx, gcfg, egressTargetHosts, acceptanceExpectedHeadSHA, cfg.runID, logSink)
		if gateTeardown != nil {
			defer gateTeardown()
			releaseAcceptancePreview = gateTeardown
		}
		if gateFailReason != "" {
			_, _ = fmt.Fprintf(logSink,
				`{"event":"runner_failed","reason":%q,"category":"C","detail":%q}`+"\n",
				gateFailReason, gateFailDetail)
			return exitFailure
		}

		if seed != nil {
			// One admission spans every self-retry. On an early return the
			// worker must join before the preview and its lease are released.
			targetWatch = startAcceptanceTargetWatch(ctx, *seed, probeTargetIdentity)
			defer targetWatch.stop(false)
		}

		// Provision the disposable merge-candidate checkout the acceptance
		// prompt's Posture B names as the ONLY sanctioned tree for
		// repository-content criteria (#1881). It is a detached checkout of the
		// SAME merge-candidate head the target gate above verified the preview
		// serves (acceptanceExpectedHeadSHA), created against the operator's
		// dispatch checkout (dispatchWorkingDir, captured at main.go:355 — the
		// repo the lineage worktrees hang off). The teardown is deferred
		// IMMEDIATELY so the checkout is removed on every post-provision return
		// path (the same discipline as gateTeardown). Every provisioning failure
		// warns and proceeds — never a stage failure: the prompt's skip rule
		// turns the degraded case into an honest skipped criterion.
		// The object-fetch (only when the merge-candidate object is absent
		// locally) authenticates with a freshly-minted token that resets any
		// stale persisted extraheader (#1951). The closure is LAZY — the token is
		// minted only if the fetch actually runs — and degrades to ambient auth
		// (empty env) when no token mints or the remote is non-http.
		acceptanceTreeTeardown := provisionAcceptanceTree(
			ctx, dispatchWorkingDir, acceptanceExpectedHeadSHA, cfg.runID, cfg.stageID,
			func() []string {
				token := mintBaseAuthToken(ctx, cfg, client, issuedKey, logSink)
				return gitops.AuthEnvForRemote(ctx, dispatchWorkingDir, gitops.DefaultRemote, token)
			},
			logSink)
		defer acceptanceTreeTeardown()

		// Replayable scenario corpus, pre-spawn (E72.4 / #3328). All three
		// steps read the provisioned acceptance tree (the merge candidate):
		//   1. scenarioRemovalGuard — a scenario deleted/modified/type-changed
		//      (any status but A) without a ledger entry, or a ledger entry
		//      not backed by this run's
		//      approval, fails category-B BEFORE any spawn (the deferred drop
		//      reporter above then names the guard as the exit path);
		//   2. loadReplayCorpus — cap evidence + attribution from the LOADED
		//      files, served retirements excluded; an unreadable corpus skips
		//      replay and the stage proceeds;
		//   3. appendPromptSection — the "### Regression corpus" section the
		//      agent replays FIRST, appended to the fetched prompt file.
		acceptanceTree := acceptanceTreePath(cfg.runID, cfg.stageID)
		if guardReason, guardDetail := scenarioRemovalGuard(ctx, acceptanceTree,
			resolveImplementBaseRef(cfg), acceptanceReplayIn.retired, cfg.runID, logSink); guardReason != "" {
			retirementDrop.note(guardReason)
			_, _ = fmt.Fprintf(logSink,
				`{"event":"runner_failed","reason":%q,"category":"B","detail":%q}`+"\n",
				guardReason, guardDetail)
			return exitFailure
		}
		if set, section, err := loadReplayCorpus(acceptanceTree, acceptanceReplayIn.retired,
			replayCorpusConfigFromEnv(), cfg.runID, logSink); err == nil {
			acceptanceReplaySet = set
			if section != "" {
				if err := appendPromptSection(cfg.promptFile, section); err != nil {
					_, _ = fmt.Fprintf(logSink,
						`{"event":"runner_failed","reason":"acceptance_replay_prompt","category":"C","detail":%q}`+"\n",
						err.Error())
					return exitFailure
				}
				// inv.Prompt was read from the file BEFORE this block; re-read
				// so the agent sees the appended section (the file stays the
				// single source of the prompt text).
				appended, err := os.ReadFile(cfg.promptFile)
				if err != nil {
					_, _ = fmt.Fprintf(logSink,
						`{"event":"runner_failed","reason":"acceptance_replay_prompt","category":"C","detail":%q}`+"\n",
						err.Error())
					return exitFailure
				}
				inv.Prompt = string(appended)
			}
		}

		// Per-stage environment prompt rebind (#4019), the LAST prompt
		// mutation before spawn: the target-line guard, then the
		// declared->allocated rewrite of the prompt file and inv.Prompt.
		if stageEnv != nil {
			rebound, rbFailReason, rbFailDetail := stageEnv.rebindPrompt(inv.Prompt)
			if rbFailReason == "" {
				if err := os.WriteFile(cfg.promptFile, []byte(rebound), 0o600); err != nil {
					rbFailReason, rbFailDetail = acceptanceReasonStageEnvUnbound, "rewrite prompt file: "+err.Error()
				}
			}
			if rbFailReason != "" {
				_, _ = fmt.Fprintf(logSink,
					`{"event":"runner_failed","reason":%q,"category":"C","detail":%q}`+"\n",
					rbFailReason, rbFailDetail)
				return exitFailure
			}
			inv.Prompt = rebound
		}

		// Under credential isolation the home-family / GIT_CONFIG* /
		// SSH_AUTH_SOCK passthroughs are refused and the env is re-pointed at
		// the synthetic HOME (when created) with the git pins; under off
		// neither runs, so the passthroughs pass exactly as before #3792.
		var envOpts []acceptenv.EnvOption
		if credIso.active {
			envOpts = append(envOpts, acceptenv.WithCredentialIsolation())
		}
		if stageEnv != nil {
			envOpts = append(envOpts, acceptenv.WithStageEnvironment(stageEnv.lease.Env()))
		}
		baseEnv, refused := acceptenv.Env(os.Environ(), proxy.URL(), envOpts...)
		if credIso.active {
			baseEnv = acceptenv.IsolateCredentials(baseEnv, acceptanceHome)
		}
		if len(refused) > 0 {
			refusedJSON, _ := json.Marshal(refused)
			_, _ = fmt.Fprintf(logSink,
				`{"event":"acceptance_env_refused","run_id":%q,"names":%s}`+"\n",
				cfg.runID, refusedJSON)
		}
		inv.BaseEnv = baseEnv
		inv.JSONSchema = acceptanceVerdictJSONSchema

		var below []string
		acceptanceKnown, below = redaction.NewKnownValues(acceptanceKnownValueSource()...)
		for _, name := range below {
			_, _ = fmt.Fprintf(logSink,
				`{"event":"acceptance_known_value_below_floor","run_id":%q,"stage_id":%q,"binding":%q,"floor_bytes":%d}`+"\n",
				cfg.runID, cfg.stageID, name, redaction.MinKnownValueBytes)
		}
		if n := acceptanceKnown.Len(); n > 0 {
			_, _ = fmt.Fprintf(logSink,
				`{"event":"acceptance_known_values_loaded","run_id":%q,"stage_id":%q,"count":%d}`+"\n",
				cfg.runID, cfg.stageID, n)
		}

		// Clear any stale fallback verdict from a PRIOR run BEFORE the
		// acceptance agent runs (#1535 / #1777). Extracted to
		// sweepStaleAcceptanceVerdict (#1780) so its remove-error branch is
		// testable; false means a stale readable verdict could not be unlinked,
		// so fail category-C before any agent spawn rather than risk shipping
		// stale evidence.
		if !sweepStaleAcceptanceVerdict(cfg, logSink) {
			return exitFailure
		}
	}

	invoker, selErr := selectInvoker(cfg.agent, apiKeyForAgent(cfg.agent), agentBinaryOverride(cfg.agent, os.Getenv))
	if selErr != nil {
		// Category-A runner/agent failure: the requested provider maps to
		// no known invoker. Fail fast BEFORE any agent is invoked.
		_, _ = fmt.Fprintf(logSink,
			`{"event":"runner_failed","reason":"agent_select","detail":%q}`+"\n", selErr.Error())
		return exitFailure
	}

	// selfRetryBudget is the number of additional in-process retries the
	// runner may attempt before giving up. Clamped to 0 when negative
	// (retryAttempt >= maxRetriesSnapshot, e.g. because a prior GHA runner
	// already exhausted the budget at the orchestration layer).
	selfRetryBudget := cfg.maxRetriesSnapshot - cfg.retryAttempt
	if selfRetryBudget < 0 {
		selfRetryBudget = 0
	}
	selfRetryCount := 0

	var (
		res       agent.Result
		invokeErr error
		diff      *constraint.Diff
		diffErr   error
		// planValidationFailed records that res.OK was demoted
		// specifically by a LOCAL plan-validation failure — not an agent
		// category-A failure, a constraint violation, or a verify-gate
		// failure. It widens the plan-upload gate below so the
		// known-invalid plan is still POSTed, letting the backend's
		// handleShipPlan accept-and-reject path own the running->failed(B)
		// transition (#613).
		planValidationFailed bool
		// appliedFixup records that the near-deterministic fix-up apply path
		// (#1165) resolved this dispatch: every routed concern's suggested_patch
		// applied cleanly and the committed-tree verify gate passed, so the agent
		// invocation and the downstream verify gates are SKIPPED and the applied
		// working tree flows straight into openPRAndShipArtifact's fix-up push.
		appliedFixup bool
		// verifiedTreeSHA is the tree object hash the committed-tree gates passed
		// against (#960), threaded into openPRAndShipArtifact's pre-push
		// invariant. Hoisted here (was a gate-region local) so the #1165 apply
		// block, which runs its verify gate before the agent loop, can set it.
		verifiedTreeSHA string
		// applyPath is the near-deterministic fix-up apply provenance (#1165):
		// "agent" (default — no apply-list served / agent re-derived), "applied"
		// (deterministic git-apply, no agent), "apply_failed_fellback" (apply-list
		// served, apply/gate failed, reset cleanly, agent ran), or
		// "apply_failed_reset_failed". Hoisted here (was a fixup-dispatch local)
		// so openPRAndShipArtifact's fixup_pushed report can carry it onto the
		// audit entry. Default "agent" for non-fix-up paths, which never reach the
		// fixup_pushed report, so the value is unused there (omitempty drops it).
		applyPath = "agent"
		// fixupApplyEvents carries the #1165 deterministic-apply trace (apply +
		// verify-gate events, plus the scope-only git_diff on a clean apply).
		// Collected before the agent loop but appended to res.Events AFTER it,
		// because the agent loop reassigns res wholesale — on the fallback path
		// that would otherwise discard the apply-attempt trace.
		fixupApplyEvents []agent.Event
		// validatedExemptions is the agent's validated scope self-exemptions
		// (#1153): declared scope.files paths deliberately left unchanged and
		// justified in-band. Read + validated after the agent settles (run()
		// line ~1162), surfaced once to gate_evidence, and threaded into
		// openPRAndShipArtifact so the pre-push scope-completeness gate subtracts
		// them from its missing set. Empty on every non-standalone-implement path
		// (the gate is inert there), keeping the strict gate byte-identical.
		validatedExemptions []scopeExemption
		// sealedExemptions is the agent∪operator exemption set folded into the
		// trace bundle's scope_files_exempted gate_evidence event (#1153/#1218),
		// captured at the single emit site below so it survives the base-rebase
		// re-invoke reset of validatedExemptions. On a re-invoke the reloaded set
		// minus this sealed set is the supplemental delta the post-seal audit row
		// re-surfaces (the bundle already shipped, #742 forward gating).
		sealedExemptions []scopeExemption
	)

	// Capture the operator's HEAD ref BEFORE the agent is invoked (#941).
	// The implement agent shares the operator's checkout; an agent that runs
	// `git checkout -b` mid-stage would move HEAD, and the old capture-at-
	// upload ordering then re-read that agent-moved ref as the restore target,
	// stranding the operator on the agent's branch. Capturing here pins the
	// restore target to where the operator actually started. Gated on the
	// implement stage to mirror the prior capture's effective scope (it lived
	// on the implement push path inside openPRAndShipArtifact). A capture
	// failure must never break the run: emit the diagnostic and skip restore.
	var (
		preAgentRef      string
		preAgentDetached bool
		preAgentCaptured bool
		// preAgentDirty is the pre-agent dirty-paths snapshot (#943),
		// captured alongside the HEAD ref so the post-push drift cleanup can
		// partition CommitAndPush's ScopeDrift into agent-introduced drift
		// (reverted) and operator pre-existing edits (preserved across the
		// HEAD restore). A capture failure disables cleanup for the stage —
		// never revert blind: with no trustworthy pre-agent baseline, every
		// drift path must be treated as potentially operator-owned.
		preAgentDirty         []string
		preAgentDirtyCaptured bool
	)
	if stageType == "implement" {
		repoDir := cfg.workingDir
		if repoDir == "" {
			repoDir = "."
		}
		if origRef, detached, capErr := captureHead(ctx, repoDir); capErr != nil {
			_, _ = fmt.Fprintf(logSink,
				`{"event":"working_tree_capture_failed","run_id":%q,"stage_id":%q,"detail":%q}`+"\n",
				cfg.runID, cfg.stageID, capErr.Error())
		} else {
			preAgentRef = origRef
			preAgentDetached = detached
			preAgentCaptured = true
		}
		if dirty, derr := dirtyPaths(ctx, repoDir); derr != nil {
			_, _ = fmt.Fprintf(logSink,
				`{"event":"working_tree_dirty_capture_failed","run_id":%q,"stage_id":%q,"detail":%q}`+"\n",
				cfg.runID, cfg.stageID, derr.Error())
		} else {
			preAgentDirty = dirty
			preAgentDirtyCaptured = true
		}
		// Pre-invoke scope-justification sweep (#1153): delete any leftover
		// sidecar at THIS run/stage's keyed path before the agent runs — the
		// load-bearing freshness defense that stops a same-keyed leftover from a
		// prior retry of this run/stage bleeding a stale exemption into a fresh
		// attempt. (The keyed path + embedded-id validation are the other two
		// independent defenses.)
		sweepStaleScopeJustification(cfg, logSink)
		// Pre-invoke fix-up self-report sweep (#1210): delete any leftover
		// self-report sidecar at THIS run/stage's keyed path before the agent
		// runs, so a same-keyed leftover from a prior retry of this run/stage
		// cannot bleed a stale claim into a fresh attempt. No-ops on every
		// non-fix-up implement stage (the sidecar is fix-up-only).
		sweepStaleFixupSelfReport(cfg, logSink)
		// Pre-invoke counterfactual sidecar sweep (#2929): delete any leftover
		// counterfactual sidecar at THIS run/stage's keyed path before the agent
		// runs, so a same-keyed leftover from a prior retry of this run/stage
		// cannot bleed a stale CLAIM into a fresh attempt. Unconditional — it
		// no-ops on every stage whose agent wrote no sidecar.
		sweepStaleCounterfactualReport(cfg, logSink, counterfactualSweepPreInvoke)
		// Pre-invoke fix-up commit-message sweep (#1572): delete any leftover
		// commit-message sidecar at THIS run/stage's keyed path before the agent
		// runs, so a pass whose agent never re-writes the file falls back to the
		// conventional-shaped fallback rather than reusing the PRIOR pass's
		// message. No-ops on every non-fix-up implement stage (the sidecar is
		// fix-up-only).
		sweepStaleFixupCommitMessage(cfg, logSink)
		// Pre-invoke initial-implement commit-message sweep (#1686): delete any
		// leftover commit-message sidecar at THIS run/stage's keyed path before
		// the agent runs, so a retry whose agent never re-writes the file falls
		// back to today's title + body rather than reusing a PRIOR attempt's
		// message. Fires on both the GHA and local paths (the runner subprocess
		// always invokes the agent, even under --no-pr).
		sweepStaleImplementCommitMessage(cfg, logSink)
		// Pre-invoke PR-description sweep (#1777): delete any leftover PR
		// description at THIS run/stage's keyed path AND at the legacy fixed path
		// before the agent runs, so a stale foreign handoff (a prior retry, or a
		// concurrent run that raced on the shared legacy path) can never be
		// silently parsed into this run's PR title/body — the exact clobber this
		// issue fixes. Covers keyed AND legacy to match loadAgentAuthoredPR's
		// keyed-first-legacy-fallback read (binding condition 2). A remove error
		// other than not-exist means a stale readable file would survive to be
		// parsed downstream — fail category-C here rather than risk the silent
		// clobber, mirroring the acceptance stale-verdict clear.
		if !sweepStalePullRequestDescription(cfg, logSink) {
			return exitFailure
		}
	}

	// Run()-level restore net (#953, the #941 residual): the restore defers
	// inside openPRAndShipArtifact and the fixup block below only cover their
	// own paths, so an implement stage whose agent moved HEAD (e.g. `git
	// checkout -b`) and then FAILED before reaching them stranded the operator
	// on the agent's branch. Installed here — before the fixup defer and the
	// agent invoke — so LIFO ordering makes it fire LAST at run() exit, on
	// every path: success, failure, or panic. Double-fire safe: when an inner
	// defer already restored (or HEAD never moved — the common failure case
	// where the agent only edited files), the re-read below sees HEAD on the
	// captured ref and the defer no-ops. That guard is load-bearing:
	// restoreHead is `git checkout --force`, which discards staged+unstaged
	// tracked modifications, and an unconditional checkout here would destroy
	// the dirty tree the operator inspects after a failure. --no-pr keeps its
	// deliberate leave-the-tree-as-is semantics (the dirty tree IS the
	// deliverable), so the defer is skipped entirely. Note it fires AFTER
	// logCompletion, so the working_tree_restored line lands after the
	// completion log line on failure paths — stderr-only; the trace bundle was
	// already uploaded earlier either way, matching the success-path behavior.
	if stageType == "implement" && preAgentCaptured && !cfg.noPR {
		repoDir := cfg.workingDir
		if repoDir == "" {
			repoDir = "."
		}
		defer func() {
			// A deadline/cancellation-failed stage is exactly a failure path
			// this net targets, and `git checkout` under the already-dead ctx
			// would silently fail — detach from the parent's cancellation and
			// bound the restore with a fresh timeout so a hung git cannot
			// stall runner exit indefinitely.
			rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
			defer cancel()
			curRef, curDetached, capErr := captureHead(rctx, repoDir)
			if capErr != nil {
				// Never run `git checkout --force` blind: destroying
				// uncommitted work is worse than leaving the operator
				// stranded (stranded is recoverable by hand).
				_, _ = fmt.Fprintf(logSink,
					`{"event":"working_tree_restore_failed","run_id":%q,"stage_id":%q,"original_ref":%q,"detached":%t,"detail":%q}`+"\n",
					cfg.runID, cfg.stageID, preAgentRef, preAgentDetached,
					"restore skipped: current HEAD could not be determined: "+capErr.Error())
				return
			}
			if curRef == preAgentRef && curDetached == preAgentDetached {
				// HEAD never moved, or an inner defer already restored it.
				return
			}
			if rerr := restoreHead(rctx, repoDir, preAgentRef); rerr != nil {
				_, _ = fmt.Fprintf(logSink,
					`{"event":"working_tree_restore_failed","run_id":%q,"stage_id":%q,"original_ref":%q,"detached":%t,"detail":%q}`+"\n",
					cfg.runID, cfg.stageID, preAgentRef, preAgentDetached, rerr.Error())
				return
			}
			_, _ = fmt.Fprintf(logSink,
				`{"event":"working_tree_restored","run_id":%q,"stage_id":%q,"original_ref":%q,"detached":%t}`+"\n",
				cfg.runID, cfg.stageID, preAgentRef, preAgentDetached)
		}()
	}

	// Fix-up base establishment (#967): a fix-up pass must run against the
	// run's PR branch, not the operator's incidental checkout — an operator
	// tree left on main makes the agent's edits a silent no-op that burns a
	// fix-up pass. Before invoking the agent, fetch + checkout the PR branch
	// and verify the fetched tip against the backend-advertised recorded
	// head (ADR-035 lineage): a mismatch means the branch tip is not the
	// stage's recorded head, so FAIL FAST before any agent invocation. An
	// empty expected SHA (older backend, or backend-side resolution failure)
	// proceeds with checkout only. The restore defer below puts the operator
	// back on their original ref even on agent-failure paths that never reach
	// openPRAndShipArtifact's restore defer (#911 family); on the success
	// path both defers fire — the second is a harmless same-ref checkout.
	// Either way this defer restores BEFORE the #953 stage-wide net installed
	// above it (LIFO), whose moved-HEAD guard then sees HEAD already back on
	// the captured ref and no-ops — double-fire safe by construction.
	if stageType == "implement" && cfg.fixup {
		repoDir := cfg.workingDir
		if repoDir == "" {
			repoDir = "."
		}
		fixupCheckoutMoved := false
		if preAgentCaptured {
			defer func() {
				if !fixupCheckoutMoved {
					return
				}
				if rerr := restoreHead(ctx, repoDir, preAgentRef); rerr != nil {
					_, _ = fmt.Fprintf(logSink,
						`{"event":"working_tree_restore_failed","run_id":%q,"stage_id":%q,"original_ref":%q,"detached":%t,"detail":%q}`+"\n",
						cfg.runID, cfg.stageID, preAgentRef, preAgentDetached, rerr.Error())
					return
				}
				_, _ = fmt.Fprintf(logSink,
					`{"event":"working_tree_restored","run_id":%q,"stage_id":%q,"original_ref":%q,"detached":%t}`+"\n",
					cfg.runID, cfg.stageID, preAgentRef, preAgentDetached)
			}()
		}
		// Mint a fresh token for the base-checkout fetch so it authenticates
		// per-invocation and RESETS any stale persisted extraheader on the shared
		// config — the run-0ae81e43 fix-up_base_checkout failure (#1951). A mint
		// failure degrades to "" (ambient auth), never a stage failure.
		baseAuthToken := mintBaseAuthToken(ctx, cfg, client, issuedKey, logSink)
		tipSHA, coErr := checkoutFixupBase(ctx, repoDir, gitops.DefaultRemote, cfg.fixupBranch, baseAuthToken, createdScopePaths(cfg.scopeFiles))
		if coErr != nil {
			_, _ = fmt.Fprintf(logSink,
				`{"event":"runner_failed","reason":%q,"detail":%q}`+"\n", fixupCheckoutFailReason(coErr), coErr.Error())
			return exitFailure
		}
		fixupCheckoutMoved = true
		// #4786: the checked-out tip is the pass's true start point and probe 1's
		// lineage anchor. fixupBaseTipSHA is read AFTER the agent and verify ran,
		// so an agent that stashed and then committed would leave its stash's
		// parent below that post-agent tip.
		cfg.fixupCheckoutTipSHA = tipSHA
		if fixupExpectedHeadSHA != "" && tipSHA != fixupExpectedHeadSHA {
			_, _ = fmt.Fprintf(logSink,
				`{"event":"fixup_base_mismatch","run_id":%q,"stage_id":%q,"branch":%q,"fetched_tip_sha":%q,"expected_head_sha":%q}`+"\n",
				cfg.runID, cfg.stageID, cfg.fixupBranch, tipSHA, fixupExpectedHeadSHA)
			_, _ = fmt.Fprintf(logSink,
				`{"event":"runner_failed","reason":"fixup_base_mismatch","detail":%q}`+"\n",
				fmt.Sprintf("run branch %s tip %s does not match the stage's recorded head %s (ADR-035): the branch carries commits the run did not report, or the recorded head was never pushed",
					cfg.fixupBranch, tipSHA, fixupExpectedHeadSHA))
			return exitFailure
		}
		if fixupExpectedHeadSHA == "" {
			_, _ = fmt.Fprintf(logSink,
				`{"event":"fixup_expected_head_missing","run_id":%q,"stage_id":%q,"branch":%q,"detail":"backend advertised no fixup_expected_head_sha; proceeding with checkout only (no lineage comparison)"}`+"\n",
				cfg.runID, cfg.stageID, cfg.fixupBranch)
		}
		_, _ = fmt.Fprintf(logSink,
			`{"event":"fixup_base_established","run_id":%q,"stage_id":%q,"branch":%q,"head_sha":%q,"original_ref":%q}`+"\n",
			cfg.runID, cfg.stageID, cfg.fixupBranch, tipSHA, preAgentRef)
		// Decomposed-parent fix-up policy increment (#4391): the consolidated
		// head carries every child's fan-in commit, so a policy diff measured
		// against the base branch counts the whole fan-out. Record the tip this
		// pass just checked out as the increment base BEFORE the deterministic
		// apply attempt (which takes cfg by value) and the agent, so both
		// git_diff emitters (resolvePolicyBaseRef / resolveStageDiffBase) bound
		// the fix-up's own increment — the parent analogue of #765.
		if cfg.fixupPolicyIncrement {
			cfg.fixupIncrementBaseSHA = tipSHA
			_, _ = fmt.Fprintf(logSink,
				`{"event":"fixup_policy_increment_base","run_id":%q,"stage_id":%q,"branch":%q,"base_sha":%q}`+"\n",
				cfg.runID, cfg.stageID, cfg.fixupBranch, tipSHA)
		}

		setupMCP()

		// Near-deterministic fix-up apply (#1165): when the backend served an
		// apply-list (every routed concern carried a suggested_patch) AND a
		// committed-tree verify gate is configured, try git-applying the patches
		// onto the freshly-checked-out PR branch instead of spawning the agent.
		// On a clean apply that passes the gate, the agent invocation and the
		// downstream verify gates are skipped and the applied tree flows into the
		// existing fix-up commit/push path. On ANY apply/verify failure the
		// worktree is reset to the branch tip (tipSHA) and the unchanged agent
		// path runs. The default "agent" stands when no apply-list was served (a
		// non-mechanical / mixed fix-up) or no verify gate is configured (we
		// cannot confirm the apply, so we conservatively re-derive with the
		// agent). Provenance is recorded in the trace bundle below and (since
		// #1213) on the fixup_pushed audit entry via the hoisted applyPath.
		if len(fixupApplyPatches) > 0 && cfg.verifyCmd != "" && !cfg.noPR {
			ok, tree, evs, ap := attemptDeterministicFixup(ctx, cfg, fixupApplyPatches, tipSHA, logSink)
			fixupApplyEvents = evs
			applyPath = ap
			if ap == "apply_failed_reset_failed" {
				// The post-failure worktree reset failed, so the tree may be
				// half-applied. Falling through to the agent here would commit and
				// push a corrupted tree — fail the stage loud instead (the binding
				// condition: never ship a half-applied tree). The fixup-checkout
				// restore defer above still puts the operator back on their original
				// ref via a forced checkout on the way out. The specific reset error
				// is already on the trace as fixup_apply_reset_failed.
				_, _ = fmt.Fprintf(logSink,
					`{"event":"runner_failed","reason":"fixup_apply_reset_failed","detail":%q}`+"\n",
					"worktree reset after a failed deterministic apply did not succeed; refusing to run the agent on a possibly half-applied tree")
				return exitFailure
			}
			if ok {
				appliedFixup = true
				verifiedTreeSHA = tree
				res.OK = true
				// Emit the reconciled scope-only diff so the implement re-review
				// and policy re-eval see the applied change — the agent path emits
				// this from inside the invoke loop, which the apply path skips.
				// Gated on checkBaseRef like the agent path's git_diff emission.
				if cfg.checkBaseRef != "" {
					fixupApplyEvents = append(fixupApplyEvents, reemitScopedGitDiff(cfg, logSink)...)
				}
				_, _ = fmt.Fprintf(logSink,
					`{"event":"fixup_applied_deterministically","run_id":%q,"stage_id":%q,"patch_count":%d,"verified_tree_sha":%q}`+"\n",
					cfg.runID, cfg.stageID, len(fixupApplyPatches), tree)
			}
		}
		// Record the fix-up apply provenance (#1165) in the trace bundle for every
		// fix-up dispatch — "applied" (deterministic git-apply, no agent), "agent"
		// (no apply-list served, the agent re-derived), or "apply_failed_fellback"
		// (an apply-list was served but reset + the agent ran). Since #1213 the same
		// runtime value is ALSO threaded onto the fixup_pushed /pull-request report
		// (openPRAndShipArtifact's ShipPullRequestArgs.ApplyPath) and persisted onto
		// the fixup_pushed AUDIT entry by succeedFixupPushStage — the backend's
		// pullRequestBody now declares apply_path as an omitempty field, so the
		// DisallowUnknownFields decoder accepts it. The trace bundle event remains
		// the in-trace provenance for the apply-attempt timeline.
		fixupApplyEvents = append(fixupApplyEvents, agent.Event{
			Kind:    "fixup_apply_path",
			Payload: agent.MakePayload(map[string]any{"apply_path": applyPath}),
		})
	}

	// Standalone implement base advance (E68.67 / #3454). PLACEMENT is
	// load-bearing and is the whole point of this block: it sits AFTER the
	// pre-agent HEAD/dirty capture and the #953 run()-level restore net
	// installed above, and strictly BEFORE the agent invoke and EVERY verify
	// gate — so the agent's view, the committed-tree gate's throwaway
	// scope-only commit, and the commit-time push base are all cut on ONE
	// base. Before it existed, provisionLineageWorktree took the
	// `lineage_worktree_reused` path for implement without moving the
	// worktree's plan-time HEAD, so a fix merged to main between plan and
	// implement was invisible to both the agent and the gate, and only the
	// commit-time FreshFetchBase re-staged onto the moved base — far too late
	// (run 1bc985d1 / #3390, run a90d98ee / #3451).
	//
	// standaloneBaseAdvanceEligible and the wave-base block's own guard below
	// are MUTUALLY EXCLUSIVE BY CONSTRUCTION — this one requires
	// cfg.decomposedFromRunID == "", that one requires it non-empty — so the
	// two base checkouts can never both fire on one dispatch. A fix-up pass is
	// excluded for a separate structural reason: it must stay on the PR branch
	// checkoutFixupBase established above.
	//
	// The base ref is resolveImplementBaseRef(cfg) — the SAME value
	// resolveImplementBranchRouting hands CommitAndPush as freshFetchBase.
	// No new restore defer is needed: the #953 net installed above already
	// restores a moved HEAD to preAgentRef on every exit path (success,
	// failure, panic) via its double-fire-safe moved-HEAD re-read, and it is
	// deliberately skipped under --no-pr where the dirty tree IS the
	// deliverable (an advance there is harmless — it is still a fast-forward).
	if standaloneBaseAdvanceEligible(stageType, cfg) {
		repoDir := cfg.workingDir
		if repoDir == "" {
			repoDir = "."
		}
		// Mint a fresh token for the ls-remote guard and both fetches so each
		// authenticates per-invocation and resets any stale persisted
		// extraheader (#1951). A mint failure degrades to "" (ambient auth),
		// never a stage failure.
		advanceAuthToken := mintBaseAuthToken(ctx, cfg, client, issuedKey, logSink)
		advanceBaseRef := resolveImplementBaseRef(cfg)
		advanceTip, _, advErr := advanceLineageWorktreeToBase(
			ctx, repoDir, advanceBaseRef, advanceAuthToken, logSink)
		if advErr != nil {
			_, _ = fmt.Fprintf(logSink,
				`{"event":"runner_failed","reason":%q,"detail":%q}`+"\n",
				lineageBaseAdvanceFailureReason(advErr), advErr.Error())
			return exitFailure
		}
		// Stage-lifetime base pin (#3973): the tip the worktree now sits on (the
		// advanced-to tip, or the already-current tip) is the base this stage
		// is judged against for its whole lifetime — the policy-diff merge-base
		// (resolveStageDiffBase) and the commit-time branch cut (CommitAndPush
		// PinnedBaseSHA) both use it instead of re-fetching a base that may
		// move mid-stage. Every advance SKIP returns "" and leaves the stage
		// unpinned, so the commit-time fetch still runs exactly as before.
		pinBase(&cfg, advanceBaseRef, advanceTip, baseSourceStandaloneAdvance, logSink)
	}

	// Plan-revision base advance (#4867). A plan-gate revise re-dispatches the
	// plan stage onto the lineage worktree it already provisioned, and the
	// reuse path never moves HEAD, so without this block the revised planner
	// sat on the admission commit. When the backend serves plan_revision (the
	// run holds a durable plan_revised constraint) the worktree is
	// fast-forwarded to the declared base with the SAME advance, refusals and
	// token custody the standalone implement block above uses. PLACEMENT is
	// load-bearing: it runs BEFORE capturePlanSeed below, so the shipped seed
	// (plan_generated.seed_sha, and so the plan review's exported tree) is the
	// advanced tip the agent reads. No pinBase: a plan stage cuts no commit and
	// the implement stage takes its own pin. No restore defer: the worktree
	// stays on the advanced tip for the agent and the later implement stage.
	// cfg.planRevision is only ever true on the --fetch-prompt path, where
	// cfg.workingDir already points into the lineage worktree under the lineage
	// lock, so the operator checkout never moves.
	if planRevisionBaseAdvanceEligible(stageType, cfg) {
		planAdvanceToken := mintBaseAuthToken(ctx, cfg, client, issuedKey, logSink)
		_, _, planAdvErr := advanceLineageWorktreeToBase(ctx, baseAdvanceRepoDir(cfg), resolveImplementBaseRef(cfg), planAdvanceToken, logSink)
		if planAdvErr != nil {
			_, _ = fmt.Fprintf(logSink, `{"event":"runner_failed","reason":%q,"detail":%q}`+"\n", lineageBaseAdvanceFailureReason(planAdvErr), planAdvErr.Error())
			return exitFailure
		}
	}

	// Child wave-base establishment (#1302, supersedes the dormant #1036 /
	// ADR-041 slice-branch keying): a dependent (wave-N) decomposition slice
	// must run against its predecessors' INTEGRATED tree, not the operator's
	// ambient HEAD. The wave loop (fishhawk_run_children) merges each settled
	// wave onto the consolidated branch and re-dispatches the next wave with
	// --base-branch / --check-base-ref=<consolidated>; for wave 0 (and every
	// independent fan-out) that resolved base is main. So fetch + check out the
	// resolved WAVE base ref (cfg.checkBaseRef) into the worktree BEFORE the
	// agent is invoked — then a slice referencing a predecessor's new symbols
	// sees them and can compile, instead of correctly writing nothing and
	// failing child_no_changes (#1302). The prior block keyed this checkout on
	// the child's OWN sole-writer slice branch (childSliceBranch), which is
	// absent on the remote for a FRESH child: remoteBranchExists was always
	// false there and the block silently no-oped in production — the exact
	// #1302 defect. A RESUMED, amended or retried child's slice branch MAY
	// already exist (its earlier attempt pushed it), and since #3973 that case
	// is handled FIRST, below: the child bases on its own slice branch tip,
	// pins it, bounds its policy diff against origin/<slice-branch> (the #765
	// increment base, see resolvePolicyBaseRef), and its commit is cut from
	// that pinned tip so the non-force push is a fast-forward instead of the
	// #3991 non-fast-forward rejection. The remoteBranchExists guard is
	// retained so an absent base (a never-pushed main, or an empty consolidated
	// when GitHub is not wired) gracefully skips and falls through to today's
	// ambient-HEAD behavior, unpinned. This
	// base now AGREES with the commit-time branch cut (resolveImplementBranch-
	// Routing's freshFetchBase = baseRef) and the policy diff (decomposedPolicy-
	// Base → cfg.checkBaseRef), so the agent's view, the policy-diff base, and
	// the push base are one wave base. The restore defer fires BEFORE the #953
	// stage-wide net (LIFO), whose moved-HEAD guard then sees HEAD already
	// restored and no-ops — the same double-fire-safe construction as the fixup
	// block above.
	//
	// The guard is the REMOTE-AUTHORITATIVE remoteHasBranch (git ls-remote),
	// NOT the local-tracking remoteBranchExists (git show-ref) the #1302 block
	// originally used (#1363). The consolidated wave base is created on GitHub
	// via the API during integrate-wave and is NEVER fetched into the local
	// runner's tracking refs, so show-ref ALWAYS returned false for it: the
	// whole block silently no-oped and a dependent slice ran against ambient
	// HEAD (plain main) — exactly the #1363 symptom. ls-remote queries the
	// remote directly, so the just-created base is detected immediately.
	// remoteHasBranch returns (exists, error): a genuine branch-ABSENCE
	// (ls-remote succeeded, empty output) gracefully skips and falls through to
	// today's ambient-HEAD behavior (a never-pushed main, or an empty
	// consolidated when GitHub is not wired — the #1302 degrade contract).
	// A remote-query FAILURE (ls-remote errored) is then classified by
	// remoteConfigured: against a CONFIGURED remote it is a transient failure
	// (network/auth/transient) on a child that HAS an expected base, which must
	// NOT silently degrade to skip-and-run-against-ambient-HEAD — that
	// reintroduces the #1363 symptom — so it fails loud at child_base_checkout;
	// against an UNCONFIGURED remote (a bare local-runner checkout with no
	// origin) it IS the GitHub-not-wired degrade state and skips like an absence.
	if stageType == "implement" && cfg.decomposedFromRunID != "" && !cfg.fixup {
		repoDir := cfg.workingDir
		if repoDir == "" {
			repoDir = "."
		}
		baseRef := cfg.checkBaseRef
		if baseRef == "" {
			baseRef = resolveImplementBaseRef(cfg)
		}
		// Mint a fresh token ONCE for both the wave-base ls-remote guard and the
		// child-base fetch below, so each authenticates per-invocation and resets
		// any stale persisted extraheader (#1951). A mint failure degrades to ""
		// (ambient auth), never a stage failure.
		baseAuthToken := mintBaseAuthToken(ctx, cfg, client, issuedKey, logSink)

		// Own slice branch first (#3973). A fresh child's slice branch is absent
		// and the wave base below is established exactly as before; a resumed,
		// amended or retried child whose slice branch already exists on the
		// remote bases on THAT tip instead, so the re-run builds on its earlier
		// published commit and pushes fast-forward onto it. A query FAILURE
		// takes the same configured-vs-not-wired split as the wave-base query:
		// fail loud pre-agent against a configured remote (the child has an
		// expected base of unknown state), treat as absent when not wired.
		establishRef, establishSource := baseRef, baseSourceWaveBase
		sliceBranch := childSliceBranch(cfg.decomposedFromRunID, runSliceIndex)
		sliceExists, sliceErr := remoteHasBranch(ctx, repoDir, gitops.DefaultRemote, sliceBranch, baseAuthToken)
		if sliceErr != nil {
			if remoteConfigured(ctx, repoDir, gitops.DefaultRemote) {
				_, _ = fmt.Fprintf(logSink,
					`{"event":"runner_failed","reason":"child_base_checkout","detail":%q}`+"\n",
					fmt.Sprintf("query own slice branch %q on %s: %v", sliceBranch, gitops.DefaultRemote, sliceErr))
				return exitFailure
			}
			sliceExists = false
		}
		var baseExists bool
		var rhErr error
		if sliceExists {
			establishRef, establishSource = sliceBranch, baseSourceOwnSliceBranch
			baseExists = true
		} else {
			baseExists, rhErr = remoteHasBranch(ctx, repoDir, gitops.DefaultRemote, baseRef, baseAuthToken)
		}
		if rhErr != nil {
			// A remote-query FAILURE splits two ways. Against a CONFIGURED remote
			// it is a genuine transient failure (network/auth/SSH-agent drop) on a
			// child with an expected wave base — fail loud rather than silently
			// degrade to ambient HEAD (#1363). But against a remote that is NOT
			// configured at all — a bare local-runner checkout with no origin —
			// the failure is the "GitHub not wired" degrade state (#1302), which
			// must gracefully skip to ambient HEAD exactly like a genuine
			// branch-absence (false, nil). remoteConfigured is the discriminator.
			if remoteConfigured(ctx, repoDir, gitops.DefaultRemote) {
				_, _ = fmt.Fprintf(logSink,
					`{"event":"runner_failed","reason":"child_base_checkout","detail":%q}`+"\n", rhErr.Error())
				return exitFailure
			}
			baseExists = false
		}
		if baseExists {
			childCheckoutMoved := false
			if preAgentCaptured {
				defer func() {
					if !childCheckoutMoved {
						return
					}
					if rerr := restoreHead(ctx, repoDir, preAgentRef); rerr != nil {
						_, _ = fmt.Fprintf(logSink,
							`{"event":"working_tree_restore_failed","run_id":%q,"stage_id":%q,"original_ref":%q,"detached":%t,"detail":%q}`+"\n",
							cfg.runID, cfg.stageID, preAgentRef, preAgentDetached, rerr.Error())
						return
					}
					_, _ = fmt.Fprintf(logSink,
						`{"event":"working_tree_restored","run_id":%q,"stage_id":%q,"original_ref":%q,"detached":%t}`+"\n",
						cfg.runID, cfg.stageID, preAgentRef, preAgentDetached)
				}()
			}
			tipSHA, coErr := checkoutChildBase(ctx, repoDir, gitops.DefaultRemote, establishRef, baseAuthToken)
			if coErr != nil {
				_, _ = fmt.Fprintf(logSink,
					`{"event":"runner_failed","reason":"child_base_checkout","detail":%q}`+"\n", coErr.Error())
				return exitFailure
			}
			childCheckoutMoved = true
			_, _ = fmt.Fprintf(logSink,
				`{"event":"child_base_established","run_id":%q,"stage_id":%q,"branch":%q,"head_sha":%q,"original_ref":%q,"source":%q}`+"\n",
				cfg.runID, cfg.stageID, establishRef, tipSHA, preAgentRef, establishSource)
			// Stage-lifetime base pin (#3973): the established tip is the base
			// the child is judged against for its whole lifetime — the policy-diff
			// merge-base and the commit-time slice-branch cut (CommitAndPush
			// PinnedBaseSHA) use it instead of re-fetching the base at commit
			// time. A child whose wave base is ABSENT at dispatch never reaches
			// here and stays unpinned, keeping the commit-time fetch and #4079's
			// BaseFetchError net byte-identical.
			pinBase(&cfg, establishRef, tipSHA, establishSource, logSink)
		}
	}

	setupMCP()

	// Plan seed (#4436): the commit the plan agent's tree sits at as it starts
	// — after the lineage-worktree relocation of cfg.workingDir and every
	// pre-agent HEAD move. The only one that applies to a plan stage is the
	// #4867 plan-revision advance above, so a revised plan's seed is the
	// advanced tip and a first pass's is the provisioned HEAD. Gated on the
	// predicate the post-invoke plan upload uses, which ships it so the plan
	// review grounds there. Captured BEFORE the watcher goroutine below starts:
	// that closure reads cfg, so a later write would race it.
	if cfg.planOut != "" && stageType != "implement" && stageType != "review" {
		cfg.planSeedSHA = capturePlanSeed(ctx, cfg.workingDir, logSink)
	}

	// Implement-stage signal confinement (#4858, extending ADR-050 / #4855).
	// Configured ONCE per stage, here: AFTER the #1165 deterministic apply
	// decided appliedFixup (an applied fix-up spawns no agent, so the probe
	// never runs and the trace says not_spawned — approval condition D4) and
	// BEFORE the first agent spawn. Fix-up dispatches are implement stages
	// (cfg.fixup). The wrapper is assigned to the shared inv, so every derived
	// spawn inherits it by value — the same seam inv.Model and inv.BaseEnv
	// ride: invokePrimaryAgent's fix-up resume (resumeInv := inv) and its
	// resume-failed fresh fallback, the verify-fix re-invoke (fixInv :=
	// baseInv) and the base-rebase re-invoke (reinvokeInv := baseInv). The
	// conflict-resolution stage returned long before this (it is configured in
	// conflictResolutionAgentInvoker), so no stage is configured twice. A
	// local replay without --fetch-prompt has an empty stageType and stays
	// unconfined. A failing branch (invalid mode, require+unavailable) fails
	// category-C with NO agent spawn, the acceptance sandbox failure's shape —
	// placed BEFORE the amendment watcher and orphan sweeper start, so the
	// early return leaks neither.
	var implementSignalTrace *agent.Event
	if stageType == "implement" {
		sbx := implementSignalNotSpawnedOutcome()
		if !appliedFixup {
			var failReason, failDetail string
			sbx, failReason, failDetail = configureImplementSignalSandbox(ctx, os.Getenv, probeImplementSignalSandbox, logSink)
			if failReason != "" {
				_, _ = fmt.Fprintf(logSink,
					`{"event":"runner_failed","reason":%q,"category":"C","detail":%q}`+"\n",
					failReason, failDetail)
				return exitFailure
			}
			inv.ExecWrapper = sbx.wrapper
		}
		ev := sbx.traceEvent()
		implementSignalTrace = &ev
	}

	// Mid-stage scope-amendment watcher (#1035): for implement stages,
	// emit an in-band scope_amendment_pending event the moment the agent
	// files a request, so the fishhawk_run_stage relay surfaces the
	// actionable amendment id + paths to an operator who can decide it from
	// a second session via fishhawk_decide_scope_amendment while the agent
	// blocks on its own ?wait long-poll. Best-effort and implement-only —
	// the guard inside watchScopeAmendments no-ops on a nil client, an empty
	// mcpBearerToken, or a non-implement stage. Stopped right after the
	// invoke loop (ctx cancel + WaitGroup join) so it never races the
	// post-invoke logSink writes.
	watchCtx, stopWatch := context.WithCancel(ctx)
	var watchWG sync.WaitGroup
	watchWG.Add(1)
	go func() {
		defer watchWG.Done()
		watchScopeAmendments(watchCtx, client, cfg, mcpBearerToken, stageType, logSink)
	}()

	// Stage orphan sweeper (#3663): sample the host process table alongside the
	// amendment watcher, accumulating the runner's descendant + process-group
	// closure, and SIGKILL the survivors at stage exit. Two call sites, both
	// guarded by one sync.Once: the normal post-invoke one below (whose event
	// rides in the signed bundle) and this defer, which backstops the cancel /
	// timeout / early-return paths. The backstop is LOG-ONLY — run() is already
	// returning, so there is no res.Events to append to and no bundle to fold
	// the event into (accepted, see runner/internal/procsweep/README.md).
	orphanSweeper := newStageOrphanSweeper(logSink, cfg, os.Getenv, time.Now())
	orphanSweeper.start(ctx)
	defer func() { _ = orphanSweeper.sweep(context.WithoutCancel(ctx)) }()

	// Fix-up session resume (#4089): decide ONCE, before the loop, whether this
	// fix-up resumes the implement agent's recorded session. nil on every
	// non-fix-up stage, which pays no ledger read and emits no event. The
	// decision rides invokePrimaryAgent on the loop's FIRST attempt only; the
	// shared inv is never mutated, so the verify-fix (fixInv := baseInv) and
	// base-rebase (reinvokeInv := baseInv) re-invokes stay fresh.
	var fixupResume *fixupResumeDecision
	if stageType == "implement" && cfg.fixup && !appliedFixup {
		d := resolveFixupResume(agentSessionLedger, &cfg, inv, fixupResumeGetenv)
		fixupResume = &d
	}

	primary := &stageInvoker{Invoker: invoker, cfg: &cfg, initial: true}
	invokeStart := time.Now()
	// When appliedFixup is set, the near-deterministic fix-up apply (#1165)
	// already produced the change and passed the committed-tree verify gate
	// (res.OK was set true above), so the agent invocation and its self-retry
	// loop are skipped entirely — the applied working tree flows straight into
	// the fix-up push. appliedFixup never changes inside the loop, so guarding
	// the loop condition is equivalent to an early break on the first iteration.
	for !appliedFixup {
		// planBefore is the legacy-plan fallback's freshness check (#4067),
		// taken anew for every attempt: a legacy file unchanged since then,
		// also one that a failed attempt left, is not claimed.
		planBefore := lookAtLegacyPlan(cfg)
		// #4023: the agent phase starts here and its gate phase starts the
		// moment the agent exits, so every gate this pass runs (the
		// working-tree gate, the verify-fix loop's first verify, the committed
		// single-shot gate and the strict re-verify) is charged to ONE fresh
		// gate budget, untouched by the agent's own time.
		phaseClock.beginAgent()
		res, invokeErr = invokePrimaryAgent(ctx, primary, inv,
			primaryResumeDecision(fixupResume, selfRetryCount), &cfg, logSink)
		phaseClock.beginGate()
		// #5147: pin a timed-out / killed implement agent's uncommitted tree
		// BEFORE anything can discard it. Every working_tree_restored defer
		// (the #953 net, the fix-up and child-base defers,
		// openPRAndShipArtifact's) fires at run() return, so this inline pin
		// always precedes the force-checkout restore; the self-retry loop's next
		// attempt starts from the same tree. Fail-open: a skip or failure logs
		// and leaves the reason, category and exit unchanged.
		checkpointKilledAgentTree(ctx, cfg, stageType, &res, invokeErr, logSink)

		// Plan validation runs only if the agent itself succeeded —
		// no point re-stating "your plan is malformed" when the
		// agent already failed. A plan-validation failure overrides
		// res.OK and demotes the run to category-B (constraint /
		// policy violation per MVP_SPEC §6).
		//
		// Gated on stageType to skip implement / review stages where
		// the agent legitimately produces no plan file. Empty
		// stageType (local replay without --fetch-prompt) preserves
		// the historical behavior: operator's --plan-out flag drives
		// validation directly.
		if res.OK && cfg.planOut != "" && stageType != "implement" && stageType != "review" {
			// Version skew (#4067): an older backend's prompt names the legacy
			// fixed path, so claim a fresh legacy file onto the keyed path FIRST,
			// before detectPlanSibling, keeping the precedence below intact. A
			// no-op unless the fallback is armed and the prompt does not name the
			// keyed path.
			claimLegacyPlanArtifact(cfg, inv.Prompt, planBefore, logSink)
			// Adoption precedence (#1325, generalized by #2833):
			// recognized-sibling(file) > structured_output > agent-written file,
			// then the existing TryCoerce+validate gate.
			if siblingKind, isSibling, ev := detectPlanSibling(cfg.planOut); isSibling {
				// (1) The stage emitted a recognized standard_v1 SIBLING at the
				// plan-out path instead of a plan: a clarification_request (#1057,
				// the planner parked because the issue is not yet plannable), a
				// grooming_report (#2235, a backlog-grooming propose stage), an
				// upkeep_report (E79.2 / #3726, an upkeep-scan propose stage; its
				// backend ingest is #3921) or a comms_report (E81.5 / #3775, a
				// user-report-scan propose stage; its backend ingest is #4015). ANY
				// recognized sibling ALWAYS wins — ignore any structured_output the
				// (schema-constrained) invocation may also have produced, since
				// adopting it would DESTROY the sibling before uploadPlan ever reads
				// the file. It is NOT a plan, so skip plan-schema validation (which
				// would wrongly demote it to category-B) and leave res.OK true.
				// uploadPlan re-reads the file and ships those exact bytes; the
				// backend ingests the sibling — parking the stage at awaiting_input
				// for a clarification_request, persisting an artifact row for a
				// grooming_report, upkeep_report or comms_report — and owns its own validation
				// and category-B failure on a bad one.
				//
				// Before shipping, strip undeclared properties from the
				// clarification artifact (#1837): the backend strict-validates it
				// against clarification-request-v1 (additionalProperties:false), so
				// a benign extra field an agent emitted (observed:
				// recommended_default_choice on a question) would 400
				// clarification_request_invalid and fail the stage — losing the plan
				// generation. StripUnknownClarificationProps coerces the bytes clean
				// against the schema-derived allowlists. Best-effort, mirroring
				// adoptStructuredOutput below: on a write error, log a policy_event
				// and leave the original file. res.OK stays true (non-demoting
				// coercion); a parse failure or no-strip leaves file + events
				// unchanged.
				//
				// KIND-GATED (#2833): the stripper's allowlists are
				// clarification-shaped (questions[] / ticket_reference /
				// generated_by) and have no grooming, upkeep or comms equivalent, so
				// running it on a grooming_report, upkeep_report or comms_report would strip
				// every legitimate property of that artifact.
				if siblingKind == "clarification_request" {
					if data, rerr := os.ReadFile(cfg.planOut); rerr == nil {
						cleaned, warnings, serr := plan.StripUnknownClarificationProps(data)
						if serr == nil && len(warnings) > 0 {
							if werr := os.WriteFile(cfg.planOut, cleaned, 0o600); werr != nil {
								res.Events = append(res.Events, agent.Event{
									Kind: "policy_event",
									Payload: agent.MakePayload(map[string]string{
										"check": "plan_validation", "outcome": "clarification_strip_write_failed",
										"path": cfg.planOut, "error": werr.Error(),
									}),
								})
							} else {
								res.Events = append(res.Events, agent.Event{
									Kind: "policy_event",
									Payload: agent.MakePayload(map[string]string{
										"check": "plan_validation", "outcome": "clarification_props_stripped",
										"path": cfg.planOut, "stripped": strings.Join(warnings, "; "),
									}),
								})
							}
						}
					}
				}
				res.Events = append(res.Events, ev)
			} else {
				// (2) structured_output present: overwrite the plan-out file with
				// the schema-guaranteed bytes so uploadPlan ships them and the
				// validate gate runs against them (now rarely tripped). Best-effort
				// — a write failure logs via the returned event and leaves the
				// agent-written file in place, degrading to branch (3).
				if len(res.StructuredOutput) > 0 {
					res.Events = append(res.Events, adoptStructuredOutput(cfg.planOut, res.StructuredOutput))
				}
				// (3) Run the existing TryCoerce+validate path against whatever now
				// sits at cfg.planOut (the adopted structured_output, or the
				// agent-written file when structured_output was absent).
				if ev, demote := validatePlan(cfg.planOut); demote != nil {
					res.Events = append(res.Events, ev)
					res.OK = false
					res.FailureCategory = "B"
					res.FailureReason = demote.Error()
					invokeErr = demote
					planValidationFailed = true
				} else {
					res.Events = append(res.Events, ev)
				}
			}
		}

		// Diff emission: when --check-base-ref is set, compute the
		// stage's git diff and emit a git_diff event into the bundle.
		// The backend's policy re-evaluation (E3.13) reads this event
		// regardless of whether the runner does its own in-band
		// constraint check; decoupling emission from enforcement (#247)
		// means the SPA's policy section works even for customers who
		// don't pass --constraints-file.
		//
		// A diff failure on its own doesn't demote res.OK — when the
		// customer didn't pass constraints-file we have nothing to
		// enforce. The in-band constraint check below treats a failed
		// diff as fatal IF constraints-file is set (preserves the
		// pre-#247 "couldn't enforce constraints → category-B" semantic).
		diff = nil
		diffErr = nil
		if cfg.checkBaseRef != "" {
			d, evs, err := computeAndEmitDiff(cfg, logSink)
			res.Events = append(res.Events, evs...)
			if err == nil {
				diff = &d
			} else {
				diffErr = err
			}
		}

		// Constraint evaluation: same demotion rules as plan
		// validation. Only runs if everything before it succeeded so
		// we don't double-stamp a category-A failure as B.
		//
		// Requires both flags. --constraints-file alone is a silent
		// skip (legitimate for stages that don't produce diffs); the
		// customer can pass it as a default in their action and only
		// add --check-base-ref to stages that emit a diff. A diff
		// failure when both flags are set is fatal — preserves the
		// pre-#247 "couldn't enforce constraints → category-B"
		// semantic.
		if res.OK && cfg.constraintsFile != "" && cfg.checkBaseRef != "" {
			if diff == nil {
				res.OK = false
				res.FailureCategory = "B"
				res.FailureReason = diffErr.Error()
				invokeErr = diffErr
			} else if evs, demote := enforceConstraints(cfg, stageType, *diff); demote != nil {
				res.Events = append(res.Events, evs...)
				res.OK = false
				res.FailureCategory = "B"
				res.FailureReason = demote.Error()
				invokeErr = demote
			} else {
				res.Events = append(res.Events, evs...)
			}
		}

		// Verify gate: optional in-band test gate that fires after constraint
		// evaluation and before bundle building. Non-zero exit from the
		// verify command demotes to category-A (#441); a command the runner's
		// own timeout killed before a verdict demotes to category C instead
		// (#3383, workingTreeGateFailureCategory).
		//
		// Single-shot WORKING-TREE gate. It runs ONLY on the paths that have
		// no committed scope-only tree to gate: plan/non-implement stages and
		// --no-pr implement runs (which keep the dirty working tree). Every
		// implement push (stageType=="implement" && !cfg.noPR) is now owned by
		// a committed-tree gate below instead — the verify-fix loop (#651) when
		// verifyMaxIterations>0, or the single-shot committed gate (#802) when
		// verifyMaxIterations==0. Firing here too on those paths would double-run
		// the command and demote inside the ADR-023 self-retry loop (the very
		// compounding c2 forbids).
		if res.OK && cfg.verifyCmd != "" &&
			(stageType != "implement" || cfg.noPR) {
			ev, demote := runVerifyGate(ctx, cfg, logSink)
			res.Events = append(res.Events, ev)
			if demote != nil {
				res.OK = false
				res.FailureCategory = workingTreeGateFailureCategory(demote)
				res.FailureReason = demote.Error()
				invokeErr = demote
			}
		}

		// ADR-023 self-retry: when the stage fails with category A or C,
		// the spec opts in with agent_self_retry:true, and the budget is
		// not exhausted, call POST /v0/stages/{id}/retry and re-invoke.
		// issuedKey != nil guarantees client is non-nil (key comes from
		// the fetch-prompt path which always constructs the client first).
		//
		// The retry route wants a token and a failed stage, neither of which holds
		// here, so today it always refuses. Whoever repairs it: a retry starts a new
		// attempt of the stage, and cfg.stageExecution must take over its number.
		if !res.OK &&
			(res.FailureCategory == "A" || res.FailureCategory == "C") &&
			cfg.agentSelfRetry && issuedKey != nil && selfRetryCount < selfRetryBudget {
			retryErr := client.RetryStage(ctx, upload.RetryStageArgs{
				StageID:    cfg.stageID,
				PrivateKey: issuedKey.PrivateKey,
			})
			if retryErr == nil {
				_, _ = fmt.Fprintf(logSink,
					`{"event":"stage_self_retry","run_id":%q,"stage_id":%q,"attempt":%d}`+"\n",
					cfg.runID, cfg.stageID, selfRetryCount+1)
				selfRetryCount++
				// Reset per-attempt state; the next iteration's agent
				// invocation re-populates res and invokeErr. diff and
				// diffErr are recomputed inside the loop body too, so
				// no explicit reset is needed.
				res = agent.Result{}
				invokeErr = nil
				continue
			}
			_, _ = fmt.Fprintf(logSink,
				`{"event":"retry_stage_failed","run_id":%q,"stage_id":%q,"detail":%q}`+"\n",
				cfg.runID, cfg.stageID, retryErr.Error())
		}
		break
	}
	// R8 (#4858): the stage's ONE implement_signal_sandbox trace event, so the
	// uploaded raw bundle shows a stage that ran unconfined under auto. Appended
	// after the loop because every attempt reassigns res wholesale; on the
	// applied fix-up path the loop never ran and res is the apply's result.
	if implementSignalTrace != nil {
		res.Events = append(res.Events, *implementSignalTrace)
	}

	// Stop the mid-stage scope-amendment watcher before the post-invoke
	// phase resumes writing to logSink on the main goroutine, so the two
	// never write concurrently (#1035).
	stopWatch()
	watchWG.Wait()

	// Reap stage orphans (#3663) immediately after the sampler is joined, so its
	// event is on res.Events before composeGateEvidence folds the bundle. nil on
	// the zero-orphan common case, so a clean stage's trace is unchanged.
	if ev := orphanSweeper.sweep(ctx); ev != nil {
		res.Events = append(res.Events, *ev)
	}

	// Record the implement agent's session (#4089) so a later fix-up of this
	// run can resume it. res is still the primary invocation's result here:
	// the verify-fix and base-rebase re-invokes below fold tokens and events
	// into res but never its SessionID, so their narrower sessions are never
	// recorded. A no-op unless res is OK and carries a session id.
	recordAgentSession(agentSessionLedger, stageType, &cfg, inv, &res, logSink)

	// Fold the #1165 deterministic-apply trace into the bundle. Appended here
	// (not before the loop) because the agent loop reassigns res wholesale, so
	// on the fallback path an earlier append would be discarded; on the applied
	// path the loop broke without touching res, so these are the only stage
	// events. No-op (nil) on every non-apply dispatch.
	if len(fixupApplyEvents) > 0 {
		res.Events = append(res.Events, fixupApplyEvents...)
	}

	// Finish sampling while the admitted target is still available, even
	// for a fixed target with no teardown hook. A failed invocation keeps
	// any periodic loss but does not need a final probe.
	targetLoss := targetWatch.stop(res.OK)

	// Release the acceptance preview (#4308) NOW: after the agent loop (so
	// no self-retry can still be driving the preview) and BEFORE the first
	// terminal egress below — uploadTrace (whose agent_failed manifest
	// settles a failed stage), ShipAcceptanceTranscript, ShipAcceptance and
	// every post-invoke reportTerminalRunnerFailure. Each can settle the
	// stage and free the shared local-acceptance slot, and the next queued
	// acceptance's provision hook must find the shared preview path
	// already clean. Nothing after this point needs the preview: verdict
	// capture, transcript capture and scenario persistence read the per-run
	// acceptance tree, not the shared slot. The teardown is hard-bounded
	// (runPreviewCommand) and idempotent, so the deferred fallback above is
	// then a no-op.
	if releaseAcceptancePreview != nil {
		outcome := releaseAcceptancePreview()
		_, _ = fmt.Fprintf(logSink,
			`{"event":%q,"run_id":%q,"stage_id":%q,"outcome":%q}`+"\n",
			acceptanceEventPreviewReleased, cfg.runID, cfg.stageID, outcome)
	}

	// Acceptance verdict capture + validation (E31.7 / #1535). On a
	// successful acceptance invocation, capture the structured verdict
	// (StructuredOutput preferred, keyed then legacy file fallback),
	// validate against the served IDs, withdraw passes on confirmed
	// loss, and redact the result BEFORE it is embedded in the
	// trace bundle (acceptance_evidence event) or shipped. A missing or
	// invalid verdict demotes to category-B: the agent ran but did not
	// produce the contracted artifact. A VALID verdict of "failed" is NOT
	// a runner failure — res.OK stays true; the validation completed and
	// routing the failure is E31.8's scope. acceptanceVerdictRedacted
	// carries the redacted bytes to the post-trace ShipAcceptance below.
	var acceptanceVerdictRedacted []byte
	// acceptanceTranscriptRedacted carries the validated + redacted
	// acceptance transcript (E72.5 / #3329) to the post-trace ship below;
	// nil when the agent wrote none or it was dropped (never a failure).
	var acceptanceTranscriptRedacted []byte
	demotedCount := 0
	if stageType == "acceptance" && res.OK {
		// Shared runner-log seam for the capture (legacy-path deprecation) and
		// validate (coercion) events.
		acceptanceWarn := func(event, detail string) {
			_, _ = fmt.Fprintf(logSink,
				`{"event":%q,"run_id":%q,"stage_id":%q,"detail":%q}`+"\n",
				event, cfg.runID, cfg.stageID, detail)
		}
		servedIDs := acceptanceServedVerdictIDs(acceptanceCriteriaIDs, acceptanceReplaySet)
		var verdict []byte
		rawVerdict, capErr := captureAcceptanceVerdict(res,
			acceptanceVerdictPath(cfg.runID, cfg.stageID), legacyAcceptanceVerdictPath, acceptanceWarn)
		if capErr != nil {
			retirementDrop.note("acceptance_verdict_missing")
			res.OK = false
			res.FailureCategory = "B"
			res.FailureReason = "acceptance_verdict_missing: " + capErr.Error()
			invokeErr = capErr
			_, _ = fmt.Fprintf(logSink,
				`{"event":"acceptance_verdict_missing","run_id":%q,"stage_id":%q,"detail":%q}`+"\n",
				cfg.runID, cfg.stageID, capErr.Error())
		} else if coercedVerdict, valErr := validateAcceptanceVerdict(rawVerdict, servedIDs, acceptanceWarn); valErr != nil {
			retirementDrop.note("acceptance_verdict_invalid")
			res.OK = false
			res.FailureCategory = "B"
			res.FailureReason = "acceptance_verdict_invalid: " + valErr.Error()
			invokeErr = valErr
			_, _ = fmt.Fprintf(logSink,
				`{"event":"acceptance_verdict_invalid","run_id":%q,"stage_id":%q,"detail":%q}`+"\n",
				cfg.runID, cfg.stageID, valErr.Error())
		} else if targetLoss != nil {
			// Publish neither provisional bytes nor a count until the
			// rewrite has passed validation against the same served IDs.
			checked, count, err := demoteOnTargetLoss(coercedVerdict, servedIDs, targetLoss)
			if err != nil {
				const reason = "acceptance_verdict_demotion_failed"
				retirementDrop.note(reason)
				res.OK = false
				res.FailureCategory = "B"
				res.FailureReason = reason
				invokeErr = err
				// Decode errors can contain agent-supplied text.
				logEvent(logSink, reason, map[string]string{"run_id": cfg.runID, "stage_id": cfg.stageID})
			} else {
				verdict, demotedCount = checked, count
			}
		} else {
			verdict = coercedVerdict
		}
		if verdict != nil {
			// Inject the runner-computed `replay` set AFTER validation (the
			// closed agent-facing schema refuses an agent-authored replay) and
			// BEFORE redaction, so the backend's attribution source is the
			// loaded corpus files, never agent prose (E72.4 / #3328). Injected
			// ONLY when the corpus held at least one scenario (served, sampled
			// out or retired-excluded): an empty or absent corpus ships the
			// body unchanged and the backend records replay:null, while the
			// runner log's acceptance_replay_corpus_loaded still carries the
			// zero counts. An injection failure is category-B: the verdict
			// cannot carry the cap evidence the backend records verbatim.
			replayInjected := false
			if replaySetHasCorpus(acceptanceReplaySet) {
				if injected, injErr := upload.InjectReplay(verdict, acceptanceReplaySet); injErr != nil {
					retirementDrop.note("acceptance_replay_inject_failed")
					res.OK = false
					res.FailureCategory = "B"
					res.FailureReason = "acceptance_replay_inject_failed: " + injErr.Error()
					invokeErr = injErr
					_, _ = fmt.Fprintf(logSink,
						`{"event":"acceptance_replay_inject_failed","run_id":%q,"stage_id":%q,"detail":%q}`+"\n",
						cfg.runID, cfg.stageID, injErr.Error())
				} else {
					verdict = injected
					replayInjected = true
				}
			}
			redacted, hits := redactAcceptanceVerdict(verdict, acceptanceKnown)
			acceptanceVerdictRedacted = redacted
			if len(hits) > 0 {
				hitsJSON, _ := json.Marshal(hits)
				_, _ = fmt.Fprintf(logSink,
					`{"event":"acceptance_verdict_redacted","run_id":%q,"stage_id":%q,"hits":%s}`+"\n",
					cfg.runID, cfg.stageID, hitsJSON)
			}
			// Replay row coverage BY IDENTITY (#5115): only when a replay was
			// injected, and on the REDACTED bytes the backend reconciles, so the
			// runner log names a dropped served scenario before the ship.
			// Non-fatal: never touches res, the shipped body or the outcome.
			if replayInjected {
				emitAcceptanceReplayCoverage(logSink, cfg.runID, cfg.stageID, redacted)
			}
			// Appended before EITHER PackBytes below so both bundle
			// variants carry the evidence event; pre-redacted because
			// consumers dispatch on the raw variant too (the same posture
			// as composeGateEvidence, #963/#793).
			res.Events = append(res.Events, composeAcceptanceEvidence(redacted))
			// Transcript capture (E72.5 / #3329), AFTER the verdict validated
			// and only then: the transcript is evidence beside a settled
			// verdict, never a gate on it. Every drop is a named non-fatal
			// event inside captureAcceptanceTranscript. The trace bundle's
			// acceptance_evidence event above deliberately lacks the
			// transcript ref — it is composed pre-trace, before the ship.
			acceptanceTranscriptRedacted = captureAcceptanceTranscript(
				acceptanceTranscriptPath(cfg.runID, cfg.stageID),
				servedIDs, acceptanceKnown, acceptanceWarn)
		}
	}

	// Independent of the report, including when the agent failed or the
	// evidence was unusable. Both packs must retain the same observation.
	if lossEvent := composeAcceptanceTargetLoss(cfg.runID, cfg.stageID, targetLoss, demotedCount); lossEvent != nil {
		res.Events = append(res.Events, *lossEvent)
		_ = json.NewEncoder(logSink).Encode(map[string]any{
			"event": "acceptance_target_lost", "run_id": clampUTF8(cfg.runID, 128), "stage_id": clampUTF8(cfg.stageID, 128),
			"time": lossEvent.Timestamp, "phase": targetLoss.diagnosticPhase(),
			"outcome": targetLoss.outcome.String(), "demoted_count": demotedCount,
		})
	}

	// Mid-stage scope-amendment refresh (E22.X / #961). Immediately before
	// the commit phase — and crucially BEFORE the committed-tree verify
	// gates and every StageScoped call below — fetch the run's scope
	// amendments with the retained fhm_ bearer and fold APPROVED paths
	// into cfg.scopeFiles. Every downstream consumer (runVerifyFixLoop,
	// runVerifyGateCommitted, gateScopeFiles, CommitAndPush.ScopeFiles)
	// derives from cfg.scopeFiles, so the #960 invariant holds: the gates
	// verify the same folded tree that is pushed, and the #818/#825
	// created-out-of-scope gate honors approved creates while staying
	// fail-loud for anything NOT requested. Best-effort (ADR-021): a
	// refresh failure logs and proceeds with the unamended scope.
	//
	// Capture whether the fold added any new scope path (length-delta):
	// refreshScopeAmendments only GROWS cfg.scopeFiles (appends deduped
	// approved paths, returns early with no mutation when nothing is added),
	// so `len(cfg.scopeFiles) > before` is a sound fold signal. amendmentsFolded
	// broadens the git_diff re-emit gate below (#1660) so a folded-and-committed
	// path is not left out of the last git_diff when the verify-fix loop does
	// NOT reinvoke the agent.
	//
	// ORDERING, three steps and load-bearing (#3320): settle-wait (let an
	// in-flight operator decision LAND) -> fold (approved paths enter
	// cfg.scopeFiles, emitting scope_amendments_folded) ->
	// detectUndecidedScopeAmendments (#2601, below). The settle wait is what
	// closes run 6d3ba9fe's race: the fold does exactly ONE fetch and the
	// verify gates run immediately after, so an approval landing SECONDS later
	// was invisible and the gates ran against a tree that excluded the approved
	// file. It is a bounded PAUSE, not a new gate — it changes only WHEN the
	// fold reads the amendment list (it takes cfg by VALUE and cannot mutate
	// the scope set), and every degrade is fail-open. #2601's monotonic-status
	// argument is STRENGTHENED, not weakened: a row still pending after the
	// settle wait is genuinely undecided rather than merely un-awaited.
	amendmentsFolded := false
	// scopeFilesAtAgentExit is the scope size the shipped git_diff was computed
	// against (#4190). The verify-head pin compares it with the post-gate size,
	// so a fold at agent exit OR mid-loop (#3434) rules out reverify.
	scopeFilesAtAgentExit := len(cfg.scopeFiles)
	if res.OK && stageType == "implement" && !cfg.noPR {
		res.Events = append(res.Events, awaitPendingScopeAmendmentSettle(ctx, client, cfg, mcpBearerToken, stageType, logSink)...)
		before := len(cfg.scopeFiles)
		res.Events = append(res.Events, refreshScopeAmendments(ctx, client, &cfg, mcpBearerToken, logSink)...)
		amendmentsFolded = len(cfg.scopeFiles) > before
	}

	// Undecided mid-stage scope amendment (#2601). An amendment this stage filed
	// that is STILL `pending` at agent exit means the operator never answered and
	// the agent's ~15-minute wait-poll window expired UNDECIDED — operator
	// latency, not operator refusal. Emit the distinct
	// scope_amendment_undecided signal (JSONL line + policy_event, so the
	// fishhawk-mcp relay surfaces it in-band and the bundle records it) and
	// withhold the verify-fix REINVOKE below: a fix the agent cannot make
	// without the un-amended path cannot converge, so run 7eaadaeb's two futile
	// reinvocations are never spent.
	//
	// Placed AFTER the fold, deliberately: the status transition is monotonic, so
	// a row still `pending` to this fetch cannot have been `approved` at the
	// fold's fetch, and an amendment folded into THIS stage can never be counted
	// undecided. Detecting BEFORE the fold would leave that window open and let
	// the suppression leak into the ordinary path.
	//
	// Runs REGARDLESS of res.OK — unlike the res.OK-gated fold: a stage that
	// FAILED is exactly the case this signal is for.
	undecidedAmendments, undecidedEvents := []upload.ScopeAmendment(nil), []agent.Event(nil)
	if stageType == "implement" && !cfg.noPR {
		undecidedAmendments, undecidedEvents = detectUndecidedScopeAmendments(ctx, client, cfg, mcpBearerToken, stageType, logSink)
		res.Events = append(res.Events, undecidedEvents...)
	}
	amendmentsUndecided := len(undecidedAmendments) > 0

	// Amendment-pending park (#5412). A standalone implement pass that ends
	// with a scope amendment still pending — either the agent finished (res.OK)
	// or the claudecode adapter stopped it at the sanctioned wait-poll bound
	// (agent.ErrAmendmentWaitExpired) — is PARK-BOUND when the backend
	// advertised supports_amendment_park: the committed gates, reinvokes,
	// re-emit and push below are skipped, the tree is pinned, the trace ships
	// with the amendment_park_pending flag and the signed amendment_park report
	// follows it. On a wait-expired pass res.OK is false, so the res.OK-gated
	// settle wait and fold above did not run and detect made one fetch: the
	// agent's own polls already spanned the window.
	waitExpired := errors.Is(invokeErr, agent.ErrAmendmentWaitExpired)
	parkBound := cfg.uploadTrace && amendmentParkEligible(cfg, stageType, appliedFixup, supportsAmendmentPark) &&
		amendmentsUndecided && (res.OK || waitExpired)
	// Approval condition 5: a wait-expired pass skipped the in-loop constraint
	// evaluation (it is res.OK-gated), so run it here. A violation, or a diff
	// that could not be computed, makes the pass NOT park-bound; it then fails
	// category C below like every other wait-expired pass that cannot park.
	if parkBound && waitExpired && cfg.constraintsFile != "" && cfg.checkBaseRef != "" {
		if diff == nil {
			parkBound = false
			res.Events = append(res.Events, agent.Event{
				Kind: "policy_event", Timestamp: time.Now(),
				Payload: agent.MakePayload(map[string]string{
					"check": "amendment_park", "outcome": "not_park_bound_constraint_diff_failed",
				}),
			})
		} else if evs, demote := enforceConstraints(cfg, stageType, *diff); demote != nil {
			res.Events = append(res.Events, evs...)
			parkBound = false
			res.FailureReason = demote.Error() + "; " + amendmentWaitExpiredReason(res)
		} else {
			res.Events = append(res.Events, evs...)
		}
	}
	// amendWaitFailC marks a wait-expired pass that does NOT park (fix-up,
	// decomposed child, --no-pr, nothing pending, capability absent, or a
	// constraint violation): it fails category C, never A, and never
	// self-retries — the adapter left the category empty, so the ADR-023
	// loop above never fired, and C is stamped only here, after it. The
	// manifest then carries agent_failed + agent_failure_category "C" so the
	// trace handler fails the stage C for an empty or a non-empty diff.
	amendWaitFailC := waitExpired && !parkBound
	// verifyFixAmendWaitExpired is set when a verify-fix re-invoke hit the
	// wait-poll bound (approval condition 4): the stage fails category C and the
	// red verify head cannot be armed as a reverify checkpoint.
	verifyFixAmendWaitExpired := false
	if amendWaitFailC {
		res.OK = false
		res.FailureCategory = "C"
		res.FailureReason = annotateUndecidedAmendmentFailure(amendmentWaitExpiredReason(res), undecidedAmendments, "C")
	}
	if parkBound {
		_, _ = fmt.Fprintf(logSink,
			`{"event":"stage_amendment_park_bound","run_id":%q,"stage_id":%q,"wait_expired":%t,"amendment_ids":%q}`+"\n",
			cfg.runID, cfg.stageID, waitExpired, strings.Join(pendingAmendmentIDs(undecidedAmendments), ","))
	}

	// Committed-tree verify-fix loop (#651). On the implement push path,
	// when executor.verify.max_iterations > 0, run the verify command
	// against the isolated committed SCOPE-ONLY tree (the same drift-
	// excluded HEAD the #728/#800 compile+test gate checks) and, on
	// failure with budget remaining, feed the captured output back into a
	// fresh agent invocation and re-verify — a bounded evaluator-optimizer
	// loop that converges to ONE commit before the PR opens.
	//
	// This lives OUTSIDE and AFTER the ADR-023 self-retry for{} loop by
	// construction: a verify-fix exhaustion is TERMINAL (it can never reach
	// the `continue` that calls client.RetryStage), so the total verify-fix
	// agent invocations are capped at max_iterations with no multiplicative
	// compounding (DECISION c2). It is placed BEFORE EmitStage so the span's
	// token/model counts include the fix-loop invocations' cost (ADR-030).
	reinvoked := false
	// okBeforeCommittedGates snapshots the agent pass's verdict BEFORE the two
	// committed-tree verify gates below (#4190), so the stage can tell "a gate
	// turned a successful agent pass into a failure" (pin the verified head,
	// report B/C to /pull-request) from every earlier failure.
	okBeforeCommittedGates := res.OK
	// verifiedTreeSHA is declared in the function-scope var block above (hoisted
	// for the #1165 apply block). The #960 contract is unchanged: empty when no
	// gate ran (plan stage, --no-pr, verifyCmd unset, skip). The deterministic
	// apply path (appliedFixup) already ran its gate and set it, so the two
	// committed-tree gates below are skipped for that path.
	if res.OK && !appliedFixup && stageType == "implement" && !cfg.noPR &&
		cfg.verifyCmd != "" && cfg.verifyMaxIterations > 0 && !amendmentsUndecided && !parkBound {
		// A POST-commit reset failure (#816) is fatal: the throwaway commit is
		// still on HEAD, so the stage must NOT proceed to the real push. Demote
		// to category-B (park for re-scope/re-plan; no self-retry), mirroring
		// runVerifyGateCommitted's treatment of its post-commit reset failure.
		var ferr error
		reinvoked, verifiedTreeSHA, ferr = runVerifyFixLoop(ctx, &cfg, client, mcpBearerToken, invoker, inv, &res, logSink)
		if errors.Is(ferr, agent.ErrAmendmentWaitExpired) {
			// #5412: the fix re-invoke hit the wait-poll bound. The loop already
			// failed the stage category C with nothing pushed; it is NOT a
			// category-B demotion. The head verify judged is RED and the fix
			// never landed, so only an inspection pin is possible.
			verifyFixAmendWaitExpired = true
		} else if ferr != nil {
			res.OK = false
			res.FailureCategory = "B"
			res.FailureReason = ferr.Error()
			invokeErr = ferr
		}
	}

	// Re-emit a fresh scope-only git_diff event when the last emitted git_diff is
	// stale relative to the tree CommitAndPush will commit. computeAndEmitDiff
	// emitted the FIRST git_diff before both the amendment fold and the verify-fix
	// loop, from the pre-reconcile tree, so it goes stale on two triggers:
	//   1. a verify-fix reinvoke (#870) rewrites in-scope files; and
	//   2. an amendment fold (#1660) — refreshScopeAmendments folds an
	//      operator-approved mid-stage scope path into cfg.scopeFiles AFTER
	//      computeAndEmitDiff ran, and CommitAndPush stages that folded scope, so
	//      the folded-and-committed path is absent from the first git_diff when
	//      verify passes first-iteration (no reinvoke).
	// Re-emitting the reconciled scope-only diff here — and ExtractDiff's
	// last-write-wins on the backend — keeps the implement review, the policy
	// re-eval, and the deterministic operator_scope_path_undelivered check bound
	// to the committed scope-only tree the PR ships. Gated on (reinvoked ||
	// amendmentsFolded), so the no-fold no-reinvoke path and the maxIterations==0
	// single-shot gate (#802) still emit exactly one git_diff. checkBaseRef must be
	// set too — it is the same condition that gated computeAndEmitDiff's original
	// git_diff above, so without it there is no first event to supersede.
	if res.OK && !parkBound && stageType == "implement" && !cfg.noPR && (reinvoked || amendmentsFolded) && cfg.checkBaseRef != "" {
		res.Events = append(res.Events, reemitScopedGitDiff(cfg, logSink)...)
	}

	// Committed-tree single-shot verify gate (#802). On the implement push
	// path with executor.verify.max_iterations == 0, run the configured
	// verify command ONCE against the isolated committed SCOPE-ONLY tree —
	// the language-agnostic single-shot twin of the #728/#800 Go gate. This
	// catches a drift-excluded test failure (#780/#776) for ANY language
	// without the fix-loop cost; the older max_iterations==0 path ran against
	// the dirty working tree and false-greened that class. A red tree blocks
	// as category B (artifact broken → park for re-scope/re-plan; category B
	// does not self-retry, consistent with the operator opting OUT of the fix
	// loop at max_iterations==0). A gate-isolation refusal or a post-absorb
	// persistent infra signature (gitops.ErrVerifyInfraFailure) instead fails
	// category C — a deployment/infrastructure condition the operator
	// corrects and then fishhawk_retry_stage re-runs in place, matching
	// runVerifyFixLoop's verify_gate_refused / verify_gate_unavailable → C
	// and the gateiso README (#3449, #3448). committedGateFailureCategory
	// carries the classification.
	// Placed here — a sibling of runVerifyFixLoop,
	// OUTSIDE the ADR-023 self-retry for{} loop and BEFORE EmitStage so the
	// throwaway-commit work is reflected and the demotion happens before
	// openPRAndShipArtifact. The three verify guards still partition the
	// cfg.verifyCmd!="" space with no overlap and no gap, now on a FOURTH term
	// (amendmentsUndecided, #2601): working-tree in-loop gate = (plan ||
	// --no-pr); this committed single-shot gate = implement && !noPR &&
	// (maxIter==0 || amendmentsUndecided); fix loop = implement && !noPR &&
	// maxIter>0 && !amendmentsUndecided. An implement stage with an undecided
	// amendment therefore moves from the fix loop to this gate: the committed
	// tree is still VERIFIED (a stage is never pushed unverified — that would
	// fail open to exactly the class #802 closed), only the agent REINVOCATION
	// is withheld, because a fix requiring a path the operator never granted
	// cannot converge.
	if res.OK && !appliedFixup && !parkBound && stageType == "implement" && !cfg.noPR &&
		cfg.verifyCmd != "" && (cfg.verifyMaxIterations == 0 || amendmentsUndecided) {
		evs, tree, pc, demote := runVerifyGateCommittedAttested(ctx, cfg, logSink)
		res.Events = append(res.Events, evs...)
		verifiedTreeSHA = tree
		if demote == nil {
			// #5825: the deciding single-shot verify's attestation, shipped by
			// openPRAndShipArtifact behind the capability.
			cfg.verifiedPatchCoverage = pc
			logPatchCoverageRecorded(logSink, cfg, pc)
		}
		if demote != nil {
			res.OK = false
			res.FailureCategory = committedGateFailureCategory(demote)
			// A stage blocked on an unanswered operator says so, with the
			// recovery verb keyed on the category just set (B → resume_run, A/C
			// → retry_stage; #5403), instead of reporting a bare verify failure.
			// Only on the FAILURE path: a green stage with a pending amendment
			// stays green (the agent adapted in-scope) and carries the event alone.
			res.FailureReason = annotateUndecidedAmendmentFailure(demote.Error(), undecidedAmendments, res.FailureCategory)
			invokeErr = demote
		}
	}

	cfg.signer.afterVerify()

	// Unused approved mid-stage grant (#3390). An operator APPROVED a scope
	// amendment for this stage, the fold put its paths into cfg.scopeFiles,
	// and yet the agent never touched the granted file — run faf4cf76's shape,
	// where the grant was in force but the fresh fix agent was never told and
	// the stage died in the verify-fix loop with the granted file unedited.
	// Compare this stage's approved-amendment paths against the working
	// tree's dirty set and, for each untouched grant, emit a
	// scope_amendment_grant_unused JSONL line + policy_event, and — ONLY when
	// the stage is already failing — append the one-line attribution
	// `amendment <id> granted <path> (<op>); file not modified` to the reason.
	//
	// PLACEMENT is load-bearing: here the working tree still carries the
	// agent's edits (the fix loop's `git reset --soft HEAD~1` keeps them and
	// the index), while the #943 drift cleanup / working_tree_restored that
	// would erase the evidence runs later. On the SUCCESS path the pre-push
	// scope-completeness gate (#1151, MissingScopeFiles over the folded
	// gateScopeFiles) is what fails an unused grant category-B; this block adds
	// the amendment-id attribution that gate cannot name, and covers the
	// FAILURE path the #1151 gate structurally never reaches. It runs on both
	// paths (the event is evidence) and NEVER touches res.OK /
	// res.FailureCategory / invokeErr — every degrade is fail-open.
	//
	// stagedKnown (#3434, unusedGrantStagedKnown): a granted path that is
	// dirty but UNSTAGED is reported as not_staged only when a committed-tree
	// gate ran StageScoped last, so the index IS the verified commit's staged
	// set; on the verifyCmd=="" and appliedFixup paths the refinement is
	// withheld and a dirty grant counts as used, as before.
	if stageType == "implement" && !cfg.noPR && len(cfg.approvedAmendments) > 0 {
		unused, unusedEvents := detectUnusedScopeAmendmentGrants(ctx, cfg, unusedGrantStagedKnown(appliedFixup, cfg.verifyCmd), logSink)
		res.Events = append(res.Events, unusedEvents...)
		if !res.OK && len(unused) > 0 {
			res.FailureReason = annotateUnusedAmendmentFailure(res.FailureReason, unused)
		}
	}

	// Snapshot the committed gate verdict before diff coverage can demote a
	// pass. A failure can preserve the last committed attempt for inspection
	// even when it cannot supply a reverify checkpoint (#4190, #5596).
	committedGateFailed := okBeforeCommittedGates && !res.OK && stageType == "implement" && !cfg.noPR
	// committedVerifyPassed is the complement the pre-trace pin (#5535) reads:
	// the committed gates judged the agent pass's tree and passed it. Captured
	// HERE, before the diff-coverage measurement below can demote res.OK, so a
	// post-gate demotion after a passing verify still pins (Y3). The two pins
	// are disjoint: #4190's runs only when the gate failed.
	committedVerifyPassed := okBeforeCommittedGates && res.OK && stageType == "implement" && !cfg.noPR
	var verifyClause string
	var reverifyPin *verifyHeadPin
	if committedGateFailed {
		repoDir := cfg.workingDir
		if repoDir == "" {
			repoDir = "."
		}
		verifyClause, reverifyPin = pinFailedVerifyHead(ctx, cfg, repoDir, res.Events,
			len(cfg.scopeFiles) > scopeFilesAtAgentExit, verifyFixAmendWaitExpired, logSink)
	}

	// Diff-coverage measurement (#1888 / ADR-059). Placed AFTER the
	// committed-tree verify gates above — the tree is final and the agent
	// has stopped writing — and BEFORE composeGateEvidence folds the event
	// into gate_evidence. The untrusted coverage command runs in a
	// THROWAWAY worktree of the committed scope-only tree (see
	// runDiffCoverageGate), so it cannot leave side effects in the real
	// checkout and cannot alter the tree it was measured against.
	//
	// Runs WHENEVER the stage declared the constraint, with no
	// "only if there was a diff" guard: the no-added-lines case is reported
	// as an explicit measured-with-zero result, because absence of evidence
	// is a violation and must not be reachable from a legitimately vacuous
	// stage. MEASUREMENT ONLY on every outcome but one: it never touches
	// res.OK / res.FailureCategory for a measured or failed measurement — the
	// backend re-evaluates the threshold from the uploaded bundle and owns the
	// category-B verdict. The exception is a not_measured outcome (#5807,
	// ADR-102 A2: the coverage command's gate container was OOM-killed), which
	// applyDiffCoverageNotMeasured fails category C ONLY while res.OK is still
	// true; a stage that already failed keeps its category and reason.
	//
	// A park-bound pass (#5412) skips it like the other committed gates: nothing
	// is committed or pushed, the backend holds the trace without evaluating it,
	// and the gate's throwaway commit would sit under the park's checkpoint pin.
	// The resumed attempt re-runs the agent and measures its own tree.
	if diffCoverage != nil && stageType == "implement" && !parkBound {
		repoDir := cfg.workingDir
		if repoDir == "" {
			repoDir = "."
		}
		baseRef := resolveDiffCoverageBaseRef(cfg, diffCoverage)
		ev, fatal := diffCoverageGate(ctx, cfg, diffCoverage, repoDir, baseRef)
		res.Events = append(res.Events, ev)
		if fatal != nil {
			// NOT a coverage verdict — the gate's throwaway commit could not
			// be undone, so HEAD is left where openPRAndShipArtifact's real
			// commit would stack on top of it and push a WIP commit into the
			// PR. Fatal for the same reason it is fatal in
			// runVerifyGateCommitted (#802), which uses the same scaffolding.
			res.OK = false
			res.FailureCategory = "B"
			res.FailureReason = fatal.Error()
			invokeErr = fatal
		}
		applyDiffCoverageNotMeasured(&res, ev)
	}

	// Keep the pin last after all annotations and any coverage failure
	// replacement, for both the A manifest and the B/C failure report.
	res.FailureReason += verifyClause

	// Binding-assertion gate evidence (#1171). The authoritative gate runs in
	// openPRAndShipArtifact's verifyCommit closure (category-B before the
	// push), but that closure executes AFTER the trace bundle is shipped, so a
	// gate_evidence event must be emitted HERE, before composeGateEvidence
	// packs the bundle, for the implement review to see which binding
	// assertions were declared and whether the committed tree satisfied them.
	// We evaluate against verifiedTreeSHA — the same tree object the
	// committed-tree gate verified and the #960 invariant proves equal to the
	// pushed commit's tree (`git show <tree>:<path>` accepts a tree-ish), so
	// this evidence reflects exactly what the push will carry. Guarded to the
	// standalone open-PR implement path (not fix-ups or decomposed children,
	// matching the enforcement gate) and skipped when no tree was verified
	// (verifyCmd unset/skip) — evidence is best-effort, the verifyCommit gate
	// is the enforcement of record. EVIDENCE ONLY: it never demotes res.OK, so
	// it cannot bypass the explicit verifyCommit→reportPullRequestFailure
	// category-B report path.
	if res.OK && stageType == "implement" && !cfg.noPR && cfg.decomposedFromRunID == "" && !cfg.fixup &&
		verifiedTreeSHA != "" && len(bindingAssertions) > 0 {
		repoDir := cfg.workingDir
		if repoDir == "" {
			repoDir = "."
		}
		if results, berr := gitops.EvaluateBindingAssertions(ctx, repoDir, verifiedTreeSHA, toGitopsBindingAssertions(bindingAssertions)); berr == nil {
			res.Events = append(res.Events, bindingAssertionEvidenceEvent(results))
		}
	}

	// Scope self-exempt read + validate (#1153). On the standalone open-PR
	// implement path — the only path the pre-push scope-completeness gate
	// (#1151/#1154) runs on — read the agent's run/stage-keyed justification
	// sidecar, validate freshness fail-closed, and surface the validated
	// exemptions BOTH to the audit/review (a single scope_files_exempted event
	// appended to res.Events here, BEFORE composeGateEvidence folds it into
	// gate_evidence) AND to the gate (threaded into openPRAndShipArtifact as the
	// last param). Emitted EXACTLY ONCE here so the gate_evidence fold counts it
	// once regardless of whether the gate later passes (all-exempted) or fails
	// (partial); the gate site never re-emits. Same standalone guard as the
	// binding-assertion evidence block above (gate excludes fix-ups + decomposed
	// children). loadScopeExemptions consumes (deletes) the sidecar.
	if res.OK && stageType == "implement" && !cfg.noPR && cfg.decomposedFromRunID == "" && !cfg.fixup {
		validatedExemptions = loadScopeExemptions(cfg, scopePaths(cfg.scopeFiles), logSink)
		// Surface BOTH the agent's self-exemptions (#1153) and the operator's
		// exempt_scope_files exemptions (#1229) through the single
		// scope_files_exempted event so gate_evidence/the review see the full
		// agent∪operator set the gate will subtract. operatorExemptions came
		// from the prompt at fetch time. Emitted EXACTLY ONCE here (binding
		// condition 1) — the gate site never re-emits, and the base-rebase
		// re-invoke reuses the already-shipped event.
		emitExemptions := mergeExemptions(validatedExemptions, operatorExemptions)
		// Capture the bundle-sealed set so the base-rebase re-invoke (#1218) can
		// compute the delta the sealed scope_files_exempted event did NOT carry.
		// Set unconditionally (even when empty) so a re-invoke that newly justifies
		// a path against a zero-exemption first attempt surfaces the full delta.
		sealedExemptions = emitExemptions
		if len(emitExemptions) > 0 {
			res.Events = append(res.Events, scopeFilesExemptedEvent(cfg, emitExemptions))
		}
	}

	// Fix-up self-report divergence (#1210). On a fix-up pass — the complement
	// of the scope self-exempt block's `!cfg.fixup` guard — read the agent's
	// structured self-report sidecar (loadFixupSelfReport always consumes/sweeps
	// it, even when no comparison is possible), compute the committed-tree verify
	// outcome the runner ALREADY computed for this stage (the same value
	// composeGateEvidence digests), and on a determinate disagreement append an
	// ADVISORY fixup_selfreport_divergence event for the implement review to
	// arbitrate. Placed AFTER the verify gates (runVerifyFixLoop /
	// runVerifyGateCommitted) leave their events on res.Events and BEFORE
	// composeGateEvidence folds it into gate_evidence. EVIDENCE ONLY: this block
	// NEVER touches res.OK / res.FailureCategory / budget (that would reintroduce
	// the #1150 budget-wedge family).
	if stageType == "implement" && cfg.fixup {
		selfReport := loadFixupSelfReport(cfg, scopePaths(cfg.scopeFiles), logSink)
		claimed := selfReport.verifyStatus
		actual := terminalVerifyOutcome(res.Events)
		if fixupSelfReportDiverges(claimed, actual) {
			res.Events = append(res.Events, fixupSelfReportDivergenceEvent(cfg, claimed, actual))
		}
		// Routed reporting obligations (#2737): carry the surviving per-obligation
		// reports to the backend beside the divergence flag, so the implement
		// review can subtract the `met` ones from the obligation set it
		// re-derives. EVIDENCE ONLY, same as the divergence above — this block
		// NEVER touches res.OK / res.FailureCategory / budget.
		if len(selfReport.obligations) > 0 {
			res.Events = append(res.Events, fixupReportingObligationsEvent(cfg, selfReport.obligations))
		}
		// Counterfactual self-reports (#3042): carry the surviving
		// {control_path, kind, observed, restored} quads (kind runner-DERIVED,
		// #3107) so the implement re-review
		// can weigh the agent's counterfactual CLAIM beside the runner's
		// OBSERVED verify tail. EVIDENCE ONLY, same as the two siblings above —
		// this block NEVER touches res.OK / res.FailureCategory / budget.
		if len(selfReport.counterfactuals) > 0 {
			res.Events = append(res.Events, fixupCounterfactualsEvent(cfg, selfReport.counterfactuals))
		}
		// A fix-up pass carries its counterfactuals in the self-report sidecar
		// above, so the #2929 sidecar is NOT read here. Sweep it anyway: an
		// agent that wrote one on this pass would otherwise leave it unread in
		// /tmp, where the next pass's keyed path could never reach it but a
		// human reading /tmp would find a file that looks like live evidence.
		// The body lives in a helper so a unit test can drive it and assert the
		// file is GONE, not merely that a sweep call is textually present.
		sweepUnreadCounterfactualReport(cfg, logSink)
		// Commit-message claims cross-check (#4337): PEEK the fix-up commit
		// message and report each Item/Finding/Concern paragraph whose named
		// files or tests this pass's git_diff touches none of. EVIDENCE ONLY,
		// like its siblings above.
		emitFixupCommitClaims(cfg, &res, logSink)
	}

	// Initial-implement counterfactual self-report (#2929). The EXACT complement
	// of the fix-up block above (`!cfg.fixup` against its `cfg.fixup`), so
	// exactly ONE of the two channels reads per pass and a claim can never be
	// double-counted into gate_evidence. Reuses the #3042 wire kind
	// (fixup_counterfactuals) and payload shape ON PURPOSE: composeGateEvidence,
	// bundle.GateEvidence and the backend's trace mapping are all already
	// pass-agnostic, and the runner is an independently pinned module — a
	// renamed kind would be silently DROPPED by a pinned older backend, losing
	// evidence with no error. EVIDENCE ONLY: like its siblings this block NEVER
	// touches res.OK / res.FailureCategory / budget. The body lives in
	// emitInitialCounterfactuals so a unit test can DRIVE it and assert the
	// event on res.Events, rather than only parsing this branch's text.
	if stageType == "implement" && !cfg.fixup {
		emitInitialCounterfactuals(cfg, scopePaths(cfg.scopeFiles), &res, logSink)
	}

	// Approval-condition responses (#3400). On EVERY implement pass kind
	// (initial, decomposed child, fix-up) PEEK the pass's commit-message sidecar
	// — read, never delete; the consuming loader still deletes it at commit
	// time — and carry its `Approval conditions:` section into gate_evidence so
	// the implement review can VERIFY the agent's own response to each operator
	// condition instead of raising an evidence-placement concern the operator
	// cannot discharge. The sidecar is the only thing that exists at pack time
	// (the commit is made after the #742 forward-gated upload), so this is the
	// agent's PROPOSED commit message; the persistence half is
	// logApprovalConditionResponsesCommitted at the commit site. EVIDENCE ONLY:
	// like its siblings this block NEVER touches res.OK / res.FailureCategory /
	// budget.
	if stageType == "implement" {
		if ev := peekApprovalConditionResponses(cfg, logSink); ev != nil {
			res.Events = append(res.Events, *ev)
		}
	}

	// Emit the GenAI observability span for this stage as soon as the
	// agent invocation (and any self-retries) settled — before bundle
	// packing / upload, so a downstream upload failure doesn't lose
	// the model-call span. Token counts + model come from the
	// aggregated Result; the span carries an estimated cost via
	// pricing.Cost. No-op when OTel emission is gated off. The committed-
	// tree verify-fix loop above (#651) runs before this point so its
	// fix-iteration token usage is folded into res and captured here.
	emitter.EmitStage(ctx, otelemit.StageSpan{
		RunID:        cfg.runID,
		Stage:        cfg.stage,
		Model:        res.Model,
		InputTokens:  res.InputTokens,
		OutputTokens: res.OutputTokens,
		Latency:      time.Since(invokeStart),
		OK:           res.OK,
	})

	// Bundle building is shared by --bundle-out and --upload-trace.
	// We build raw + redacted variants once into memory, then write
	// to disk and/or upload. When neither is configured, fall back
	// to stdout JSONL so callers exercising --prompt-file alone can
	// still inspect.
	//
	// Both variants ship per stage (E2.4): the raw bundle stays
	// gated by S3 Object Lock for compliance; the redacted bundle
	// is what default-readable surfaces (the SPA transcript view
	// from #218) read. The redacted upload may append a complete child handoff
	// (ADR-174). The shared baseline has `redaction.RedactDefault`
	// applied to each event's payload + the manifest's
	// agent_failure_reason. The one exception to the raw variant's
	// verbatim contract (E72.41 / #3793): on an acceptance stage the
	// values bound into the agent (acceptanceKnown) are scrubbed from
	// the events and the failure reason BEFORE either variant is packed.
	//
	// Category-A is the only failure class the runner stamps in the
	// bundle manifest (E8.5): agent process failure. B is decided by
	// the backend's authoritative re-evaluation; C originates inside
	// the upload itself (no bundle to stamp); D never reaches the
	// runner.
	// willOpenPR is true when this stage will commit + push + open a PR
	// after the trace upload — a standalone implement stage that isn't a
	// --no-pr local run or a decomposed child. It stamps push_and_open_pr
	// in the bundle manifest so the backend forward-gates the implement
	// stage's terminal transition onto the /pull-request upload (#742), and
	// it gates the failure-report POST below so only a gated stage reports
	// a commit/push/PR-open failure back to the backend.
	//
	// A fix-up pass (#762) commits onto the EXISTING PR branch and updates
	// the open PR rather than opening a new one, so it is NOT a
	// push_and_open_pr stage: willOpenPR stays false. The fix-up path is now
	// forward-gated on its own flag (willPushFixup / push_fixup, #794) and
	// ships a {outcome:"fixup_pushed"} /pull-request report after the push.
	willOpenPR := stageType == "implement" && !cfg.noPR && cfg.decomposedFromRunID == "" && !cfg.fixup

	// willPushChild is the decomposed-child complement of willOpenPR: an
	// implement stage that will commit + push onto the shared parent branch
	// after the trace upload but never open a PR (the parent run opens one
	// consolidated PR after all children settle, per ADR-032). It stamps
	// push_to_shared_branch in the bundle manifest so the backend
	// forward-gates the child stage's terminal transition onto the
	// /pull-request upload (#771) — the decomposition-child analogue of the
	// #742 forward-gate — and it gates the failure-report POST below so a
	// child commit/push failure lands the stage `failed` instead of leaving
	// the trace-time succeeded zombie. willOpenPR and willPushChild are
	// mutually exclusive: a decomposed child has decomposedFromRunID != "" so
	// willOpenPR is false; a fix-up pass sets neither and transitions on the
	// trace upload as today.
	willPushChild := stageType == "implement" && cfg.decomposedFromRunID != "" && !cfg.fixup

	// willPushFixup is the fix-up-pass complement of willOpenPR/willPushChild:
	// a fix-up re-dispatch implement stage (#762) that commits onto the EXISTING
	// PR branch after the trace upload (updating the open PR, not opening a new
	// one). It stamps push_fixup in the bundle manifest so the backend
	// forward-gates the fix-up stage's terminal transition onto the
	// /pull-request upload (#794) — the fix-up analogue of the #742/#771
	// forward-gate — and it gates the failure-report POST below so a fix-up
	// commit/push/compile-gate failure lands the stage `failed` (firing #788
	// recovery) instead of leaving the trace-time succeeded zombie whose
	// implement re-review approves an unlanded diff. willOpenPR, willPushChild,
	// and willPushFixup are mutually exclusive: willOpenPR and willPushChild are
	// both false for a fix-up (each requires !cfg.fixup), and a fix-up is never
	// a decomposed child (decomposedFromRunID == "").
	willPushFixup := stageType == "implement" && cfg.fixup

	// pushGated is the forward-gated set: the backend holds the stage
	// `running` at trace time until the runner's /pull-request report.
	pushGated := willOpenPR || willPushChild || willPushFixup

	// PRE-TRACE VERIFY PIN (#5535). A push-gated stage whose committed verify
	// passed pins that verified head BEFORE the trace upload and declares it in
	// the signed manifest, so a trace-time failure (which now stops the push,
	// below) names a commit that still exists. Inspection-only: it arms no
	// reverify checkpoint, and a successful push releases it. FAIL-OPEN.
	var preTracePin verifyHeadPin
	preTracePinned := false
	if committedVerifyPassed && pushGated && (cfg.bundleOut != "" || cfg.uploadTrace) {
		preTracePin, preTracePinned = pinPassingVerifyHead(ctx, cfg, res.Events, logSink)
	}
	// heldForPush is set once the trace 202 reports the stage held `running`
	// for its push report; pushReportSent records that this process already
	// sent a /pull-request failure report, so the final backstop never sends a
	// second one.
	heldForPush := false
	pushReportSent := false

	var rawBundle, redactedBundle []byte
	// Amendment-park pin (#5412): pin the parked working tree BEFORE packing so
	// its event rides the bundle. Fail-open: the report omits the checkpoint
	// fields when the pin was skipped or failed.
	var amendParkPin amendmentParkPin
	if parkBound {
		var pinEv *agent.Event
		amendParkPin, pinEv = pinAmendmentParkTree(ctx, cfg, logSink)
		if pinEv != nil {
			res.Events = append(res.Events, *pinEv)
		}
	}
	if cfg.bundleOut != "" || cfg.uploadTrace {
		// A wait-expired pass that cannot park ships agent_failed with
		// category C (#5412); a park-bound pass never ships agent_failed.
		agentFailed := (res.FailureCategory == "A" || amendWaitFailC) && !parkBound
		agentFailureCategory := ""
		if agentFailed && amendWaitFailC {
			agentFailureCategory = "C"
		}
		agentFailureReason := ""
		if agentFailed {
			agentFailureReason = res.FailureReason
		}
		// Acceptance-bound values leave the failure reason before the
		// manifest is built, so neither variant carries them (#3793). The
		// scrub, and the redaction below, run over the FULL reason; only then
		// is each variant bounded (W6, the #5535 incident fix: an unbounded
		// verify output made a 4.9 MB manifest line the backend could not read).
		scrubbedReason, knownReasonHits := scrubKnownString(agentFailureReason, acceptanceKnown)
		agentFailureReason, redactedReason, reasonHits := manifestFailureReasons(scrubbedReason)

		manifestRaw := bundle.PackInputs{
			RunID:   cfg.runID,
			StageID: bundleStageID(cfg),
			Agent:   cfg.agent,
			// Carry the resolved model id + token split to the manifest
			// so the backend prices the run from this signed record
			// (authoritative cost), not from a runner-emitted span.
			Model:        res.Model,
			InputTokens:  res.InputTokens,
			OutputTokens: res.OutputTokens,
			// Prompt-cache split (ADR-044 / #1349): InputTokens is the fresh
			// (cache-exclusive) input; these carry the cache-served read and
			// cache-creation write portions so the backend prices cache reads
			// at the discount and writes at the premium. manifestRedacted
			// copies them verbatim below (token counts are not secrets).
			CacheReadInputTokens:  res.CacheReadInputTokens,
			CacheWriteInputTokens: res.CacheWriteInputTokens,
			AgentFailed:           agentFailed,
			AgentFailureReason:    agentFailureReason,
			// #5412: the park flag holds the stage running for the
			// amendment_park report; the category qualifies agent_failed.
			// manifestRedacted copies both verbatim.
			AmendmentParkPending: parkBound,
			AgentFailureCategory: agentFailureCategory,
			// Self-observed execution channel (#1346 / ADR-045). Set on the
			// raw manifest; manifestRedacted copies it verbatim below (it is
			// a provenance tag, not a secret). The backend reconciles it
			// against the run's creation-time hint and LOCKS runner_kind to
			// it, closing the #1344 local-loop wedge.
			RunnerKind:         detectRunnerKind(os.Getenv),
			PushAndOpenPR:      willOpenPR,
			PushToSharedBranch: willPushChild,
			PushFixup:          willPushFixup,
			// The pre-trace pin's SHA (#5535); manifestRedacted copies it.
			VerifyPinHeadSHA: preTracePin.headSHA,
			// Elision / trim log lines go to this run's log sink, tagged with
			// the variant so the raw and redacted lines (whose sha256 values
			// differ) are told apart (Y5).
			Log:        logSink,
			LogVariant: "raw",
		}
		// Gate evidence (#963): fold the stage's verify / scope /
		// constraint gate results into one bounded, pre-redacted
		// gate_evidence event so review prompts see machine-verified
		// truth. Appended before EITHER PackBytes so both variants
		// carry it; pre-redacted because the implement review
		// dispatches on the raw variant (#793). Nil when no gate ran.
		// The gate_isolation member (#2135) comes from the runner's OWN
		// recorded selection — never from an event in the stream — and
		// is absent when no gate reached the exec seam. The demand_sources
		// member (#5996) likewise comes only from the stage's recorder.
		// Plan-declared counterfactuals (E85.3 / #4143): on an implement
		// (or fix-up) pass whose committed-tree verify gate passed, execute
		// every delivered spec against a scratch clone of the verified head
		// and record exactly one observation per spec BEFORE the fold. The
		// observations ride gate_evidence as a PARAMETER, like the isolation
		// record — never folded from the stream — and their
		// counterfactual_observed events go to the trace only. The
		// merge-candidate verify-only pass is routed off long before here.
		var cfObservations []counterfactualObservationEvidence
		if stageType == "implement" && res.OK && !parkBound && len(planCounterfactuals) > 0 {
			repoDir := cfg.workingDir
			if repoDir == "" {
				repoDir = "."
			}
			var cfEvents []agent.Event
			cfEvents, cfObservations = runPlanCounterfactuals(ctx, cfg, repoDir, res.Events, verifiedTreeSHA, planCounterfactuals, logSink)
			res.Events = append(res.Events, cfEvents...)
		}
		// The reserved record must never enter gate evidence or the base stream.
		res.Events = slices.DeleteFunc(res.Events, func(ev agent.Event) bool { return ev.Kind == bundle.KindChildPRBody })
		if ev := composeGateEvidence(res.Events, len(scopePaths(cfg.scopeFiles)), gateIsolationEvidenceFor(gateIsolation), runnerCounterfactualObservations(cfObservations), runnerDemandSources(demandSources.Resolutions())); ev != nil {
			res.Events = append(res.Events, *ev)
		}

		cfg.captureChildPR(willPushChild, res.OK, parkBound, acceptanceKnown, logSink)

		// Scrub acceptance-bound values from the events BOTH variants are
		// packed from (#3793). res.Events itself is not mutated; with no
		// known set packEvents IS res.Events, so the raw bundle stays
		// byte-identical for every other stage.
		packEvents, knownEventHits := scrubKnownEvents(res.Events, acceptanceKnown)
		// One time for both variants, so that both manifests carry the same
		// generated_at: the backend tells by it which pass an upload belongs to.
		// manifestRedacted copies it.
		packedAt := time.Now().UTC()
		manifestRaw.Now = func() time.Time { return packedAt }
		bytesData, _, err := bundle.PackBytes(manifestRaw, packEvents)
		if err != nil {
			_, _ = fmt.Fprintf(logSink,
				`{"event":"runner_failed","reason":"bundle_pack","detail":%q}`+"\n", err.Error())
			// A pack refusal leaves no bundle to settle the stage: self-report
			// it (W10) so the stage does not sit `running` behind a dead
			// process.
			client = reportPackRefusal(ctx, cfg, client, mcpBearerToken, stageAttempt, logSink, acceptanceKnown, "bundle_pack", err)
			logCompletion(logSink, res, invokeErr)
			return exitFailure
		}
		rawBundle = bytesData

		// Redact at the source-event level so the redacted bundle's
		// trailer hash stays consistent with its events — pack
		// produces the trailer from whatever bytes it sees, so any
		// post-pack rewrite would invalidate it.
		redactedEvents, eventHits := redactEvents(packEvents)
		hits := mergeHits(mergeHits(eventHits, reasonHits), mergeHits(knownEventHits, knownReasonHits))
		if len(hits) > 0 {
			hitsJSON, _ := json.Marshal(hits)
			_, _ = fmt.Fprintf(logSink,
				`{"event":"trace_redacted","run_id":%q,"stage_id":%q,"hits":%s}`+"\n",
				cfg.runID, cfg.stageID, hitsJSON)
		}
		manifestRedacted := manifestRaw
		manifestRedacted.AgentFailureReason = redactedReason
		manifestRedacted.LogVariant = "redacted"
		redBytes, err := cfg.packRedacted(manifestRedacted, redactedEvents, logSink)
		if err != nil {
			_, _ = fmt.Fprintf(logSink,
				`{"event":"runner_failed","reason":"bundle_pack_redacted","detail":%q}`+"\n", err.Error())
			client = reportPackRefusal(ctx, cfg, client, mcpBearerToken, stageAttempt, logSink, acceptanceKnown, "bundle_pack_redacted", err)
			logCompletion(logSink, res, invokeErr)
			return exitFailure
		}
		redactedBundle = redBytes
	}

	if cfg.bundleOut != "" {
		// Write the redacted variant to --bundle-out: that's what
		// the dev/inspection flow wants by default. 0o600 because
		// even the redacted bundle can leak the *shape* of secrets
		// (event timing, lengths) and the runner's filesystem is
		// ephemeral but defense in depth is cheap.
		if err := os.WriteFile(cfg.bundleOut, redactedBundle, 0o600); err != nil {
			_, _ = fmt.Fprintf(logSink,
				`{"event":"runner_failed","reason":"bundle_write","detail":%q}`+"\n", err.Error())
			logCompletion(logSink, res, invokeErr)
			return exitFailure
		}
	}

	if cfg.uploadTrace {
		// Trace and plan share one terminal signing key, independent
		// of any rotations by the bearer source.
		if issuedKey == nil {
			if client == nil {
				client = newUploadClient(cfg.backendURL)
			}
			key, err := issueSigningKey(ctx, client, cfg, logSink)
			if err != nil {
				_, _ = fmt.Fprintf(logSink,
					`{"event":"runner_failed","reason":"issue_key","detail":%q}`+"\n", err.Error())
				if res.OK {
					res.OK = false
					res.FailureCategory = "C"
					res.FailureReason = err.Error()
					invokeErr = err
				}
				reportTerminalRunnerFailure(ctx, cfg, client, mcpBearerToken, stageAttempt, logSink, "issue_key", err.Error(), 1)
				logCompletion(logSink, res, invokeErr)
				return exitFailure
			}
			issuedKey = key
		} else {
			// The fetch-prompt path already minted a key at stage start.
			// A long stage (agent runtime + scope-amendment blocks +
			// verify reinvokes) can outlive that key's TTL before this
			// terminal upload, which would fail category-C and discard
			// all completed work (#1182). Re-issue a fresh key here so
			// the TTL clock restarts at egress time. Because trace,
			// plan (uploadPlan), openPRAndShipArtifact (FetchInstallationToken
			// + ShipPullRequest), and reportPullRequestFailure all read
			// this same issuedKey, this single refresh at the top of the
			// block covers every terminal signed-egress path. Best-effort:
			// on a pre-0012 / transient failure the helper returns the
			// existing start-of-stage key unchanged — never worse than before.
			issuedKey = reissueSigningKeyForTerminalUpload(ctx, client, cfg, logSink, issuedKey)
		}

		// Ship raw first so the audit log records the unredacted
		// bundle's content_hash before the redacted one — the
		// raw row is the source of truth for compliance, and
		// downstream consumers that want the redacted variant can
		// follow the second audit entry.
		// traceStageState / traceFailureKind are what the trace 202 reported
		// about the stage (#5535): from a variant that reports trace_rejected,
		// else from the first that reports failed, otherwise from the last
		// variant that reports a state. An absent stage_state (an older backend,
		// or writeTraceAccepted's best-effort GetStage miss) reports
		// nothing, so it never clears an earlier answer.
		var traceStageState, traceFailureKind string
		// fixupNotCleared says why a fix-up must not be pushed. Its push lands on
		// a branch that is already under review, so only a known good answer to
		// every upload lets it through: the stage is running, held for the push.
		fixupNotCleared := ""
		for _, v := range []traceVariant{
			{name: "raw", bytes: rawBundle},
			{name: "redacted", bytes: redactedBundle},
		} {
			shipRes, err := uploadTrace(ctx, cfg, v.name, v.bytes, logSink, client, issuedKey)
			if err == nil && shipRes != nil && shipRes.StageState != "" &&
				(traceStageState != traceStageStateFailed || shipRes.StageFailureKind == traceFailureKindRejected) {
				traceStageState, traceFailureKind = shipRes.StageState, shipRes.StageFailureKind
			}
			if err == nil && shipRes != nil {
				switch {
				case shipRes.StageFailureKind == traceFailureKindRejected:
					fixupNotCleared = "the backend refused this fix-up's trace (" + traceFailureKindRejected + ")"
				case shipRes.StageState != traceStageStateRunning && fixupNotCleared == "":
					fixupNotCleared = fmt.Sprintf("the backend answered this fix-up's %s trace upload with stage state %q instead of running", v.name, shipRes.StageState)
				}
			}
			if err != nil {
				// The pass's own failure, before the upload's C is stamped over
				// an OK result: the held report below keeps it.
				priorFailed, priorCategory, priorReason := !res.OK, res.FailureCategory, res.FailureReason
				if priorReason == "" && invokeErr != nil {
					priorReason = invokeErr.Error()
				}
				// Upload failures are MVP_SPEC §6 category-C (infra).
				// We DON'T overwrite an earlier A/B failure category;
				// only stamp C when the agent itself succeeded.
				if res.OK {
					res.OK = false
					res.FailureCategory = "C"
					res.FailureReason = err.Error()
					invokeErr = err
				}
				_, _ = fmt.Fprintf(logSink,
					`{"event":"runner_failed","reason":"trace_upload","variant":%q,"detail":%q}`+"\n",
					v.name, err.Error())
				detail := fmt.Sprintf("variant=%s: %s", v.name, err.Error())
				if planPath, ok := retainPlanArtifact(cfg, logSink); ok {
					detail += "; plan artifact retained at " + planPath
				}
				// A trace refused for its attempt is no failure of the current one: both
				// reports below would fail a stage that another runner works on.
				if errors.Is(err, upload.ErrStageAttemptSuperseded) {
					logCompletion(logSink, res, invokeErr)
					return exitFailure
				}
				// Name the pre-trace pin in the self-report too (#5535).
				detail += preTracePinClause(detail, preTracePin, preTracePinned, false)
				// Y6: an EARLIER variant (raw) already answered that the stage is
				// held `running` for its push report, so the reap-failure
				// self-report alone is not the stage's settling report: send the
				// held /pull-request failure report first. A pass that had
				// already failed keeps its own reason, and B stays B, as in the
				// final held backstop.
				if pushGated && traceStageState == traceStageStateRunning {
					category := "C"
					reason := fmt.Sprintf("trace upload (%s) failed after the stage was held for its push report: %s", v.name, err.Error())
					if priorFailed {
						if priorCategory == "B" {
							category = "B"
						}
						if priorReason != "" {
							reason = priorReason + "; " + reason
						}
					}
					clause := preTracePinClause(reason, preTracePin, preTracePinned, false)
					_ = reportPullRequestFailure(ctx, cfg, logSink, client, issuedKey, category,
						heldReportReason(reason, acceptanceKnown, clause), nil)
				}
				reportTerminalRunnerFailure(ctx, cfg, client, mcpBearerToken, stageAttempt, logSink, "trace_upload", detail, 1)
				logCompletion(logSink, res, invokeErr)
				return exitFailure
			}
		}

		// AMENDMENT-PENDING PARK REPORT (#5412). The flagged trace held the stage
		// running; now send the signed amendment_park report with the key the
		// #1182 reissue refreshed above, and RETURN on every outcome so the
		// plan, acceptance and PR post-processing and the held-stage backstop
		// never run on this path. The category-C fallback report is sent ONLY
		// when the park was POSITIVELY refused and the trace 202 reported the
		// stage still running (approval condition 2): an indeterminate failure
		// (transport, exhausted 5xx) may have parked the stage behind a lost
		// response, and amendment_park_lost means it already left running, so
		// neither is followed by a report; the held-stage SLA watchdog and the
		// reaper backstop cover a stage that is in fact still running.
		if parkBound {
			outcome, perr := parkForPendingAmendment(ctx, client, cfg, issuedKey, undecidedAmendments, amendParkPin, logSink)
			if outcome == amendParkParked {
				_, _ = fmt.Fprintf(logSink,
					`{"event":"stage_parked_amendment_pending","run_id":%q,"stage_id":%q,"checkpoint_ref":%q,"amendment_ids":%q}`+"\n",
					cfg.runID, cfg.stageID, amendParkPin.ref, strings.Join(pendingAmendmentIDs(undecidedAmendments), ","))
				// The stage is parked, not failed: a wait-expired pass exits OK too.
				res.OK = true
				res.FailureCategory = ""
				res.FailureReason = ""
				logCompletion(logSink, res, nil)
				return exitOK
			}
			res.OK = false
			res.FailureCategory = "C"
			if outcome == amendParkNotPending {
				res.FailureReason = "the pending scope amendment was decided while the stage was parking; fishhawk_retry_stage re-runs it with the decision folded"
			} else {
				res.FailureReason = annotateUndecidedAmendmentFailure(
					fmt.Sprintf("amendment park report %s: %v", outcome, perr), undecidedAmendments, "C")
			}
			if (outcome == amendParkNotPending || outcome == amendParkRefused) && traceStageState == traceStageStateRunning {
				if rerr := reportPullRequestFailure(ctx, cfg, logSink, client, issuedKey, "C", res.FailureReason, nil); rerr != nil {
					_, _ = fmt.Fprintf(logSink,
						`{"event":"amendment_park_failure_report_failed","run_id":%q,"stage_id":%q,"detail":%q}`+"\n",
						cfg.runID, cfg.stageID, rerr.Error())
				}
			}
			if perr == nil {
				perr = errors.New(res.FailureReason)
			}
			logCompletion(logSink, res, perr)
			return exitFailure
		}

		// TRACE-TIME FAILURE SHORT-CIRCUIT (#5535, W1/W2). The backend refused a
		// push-gated stage at trace time (trace_rejected): pushing now would
		// publish work the backend already failed, and the success path would
		// release the verify pin that is the only thing naming it. Stop without
		// pushing, keep the pin, and exit non-zero; the detached reaper's re-POST
		// is a no-op on a stage that is no longer running. A positive list, and
		// only for an OK pass: implement_review_rejected still pushes (#877's
		// close needs the PR), an absent kind keeps today's push, and a failed
		// committed gate (res.OK false) keeps its #4190 report below. A fix-up is
		// stopped later, between its commit and the push (pushNotCleared): a pass
		// that changed nothing must still report fixup_no_changes.
		if res.OK && pushGated && !willPushFixup && traceStageState == traceStageStateFailed && traceFailureKind == traceFailureKindRejected {
			pinRef := ""
			if preTracePinned {
				pinRef = preTracePin.ref
			}
			_, _ = fmt.Fprintf(logSink,
				`{"event":"trace_time_stage_failed","run_id":%q,"stage_id":%q,"stage_failure_kind":%q,"verify_pin_ref":%q}`+"\n",
				cfg.runID, cfg.stageID, traceFailureKind, pinRef)
			res.OK = false
			res.FailureCategory = "C"
			res.FailureReason = "backend failed the stage at trace time (" + traceFailureKind + "); not pushing" +
				preTracePinClause("", preTracePin, preTracePinned, false)
			_, _ = fmt.Fprintf(logSink,
				`{"event":"runner_failed","reason":"trace_time_stage_failed","detail":%q}`+"\n", res.FailureReason)
			logCompletion(logSink, res, invokeErr)
			return exitFailure
		}
		// A held stage (`running`) is settled only by this process's
		// /pull-request report: every exit below that does not push sends one.
		heldForPush = pushGated && traceStageState == traceStageStateRunning

		// Plan upload follows trace upload so they share the signing
		// key and the audit log carries the trace event before the
		// plan_generated entry. Only fires when the agent succeeded
		// AND --plan-out was set (E5.X / #191) AND the stage actually
		// produced a plan (i.e. not implement / review). A failed
		// plan upload is category-C unless the backend rejected the
		// body as schema-invalid (ErrPlanInvalid) — that's category-B
		// since it's the agent's output that's bad, not the network.
		// planValidationFailed widens the gate so a locally-invalid plan
		// is still shipped (#613): the backend's handleShipPlan FailStage-B
		// path (#603) then transitions the stage to failed promptly with
		// the validation error in the audit trail, instead of leaving it
		// in `running` until the SLA watchdog reaps it. uploadPlan returns
		// ErrPlanInvalid in this case, so the success path is never reached
		// and the existing error handler maps it to category B below.
		if (res.OK || planValidationFailed) && cfg.planOut != "" && stageType != "implement" && stageType != "review" {
			if planValidationFailed {
				_, _ = fmt.Fprintf(logSink,
					`{"event":"plan_invalid_shipped","run_id":%q,"stage_id":%q}`+"\n",
					cfg.runID, cfg.stageID)
			}
			if err := uploadPlan(ctx, cfg, logSink, client, issuedKey); err != nil {
				res.OK = false
				if errors.Is(err, upload.ErrPlanInvalid) {
					res.FailureCategory = "B"
				} else {
					res.FailureCategory = "C"
				}
				res.FailureReason = err.Error()
				invokeErr = err
				_, _ = fmt.Fprintf(logSink,
					`{"event":"runner_failed","reason":"plan_upload","detail":%q}`+"\n", err.Error())
				detail := err.Error()
				if planPath, ok := retainPlanArtifact(cfg, logSink); ok {
					detail += "; plan artifact retained at " + planPath
				}
				// A plan refused for its attempt is no failure of the current one.
				if !errors.Is(err, upload.ErrStageAttemptSuperseded) {
					reportTerminalRunnerFailure(ctx, cfg, client, mcpBearerToken, stageAttempt, logSink, "plan_upload", detail, 1)
				}
				logCompletion(logSink, res, invokeErr)
				return exitFailure
			}
		}

		// Acceptance-stage post-processing (E31.7 / #1535): ship the
		// redacted, validated verdict to POST /v0/runs/{run_id}/acceptance
		// with the re-issued signing key. Mirrors the uploadPlan slot's
		// classification contract: ErrAcceptanceInvalid (the backend
		// rejected the verdict shape) is category-B — the agent's output
		// is bad; everything else (network, 5xx-exhausted, a persistent
		// 413 after the E72.11 bound + one re-bound) is category-C
		// infra. Gated on res.OK, so a missing/invalid verdict (already
		// demoted to B above) never ships, and only fires on the
		// acceptance stage type.
		if res.OK && stageType == "acceptance" {
			// Transcript ship FIRST (E72.5 / #3329), so the verdict can carry
			// the backend-minted ref. BEST-EFFORT: a ship failure logs
			// acceptance_transcript_upload_failed and the verdict ships WITHOUT
			// a ref — the failure category never changes, because the verdict
			// is authoritative and the transcript is descriptive. The ref is
			// injected AFTER the verdict's redaction, which is safe because it
			// carries only backend-minted values (artifact id, content hash).
			if len(acceptanceTranscriptRedacted) > 0 {
				trRes, trErr := client.ShipAcceptanceTranscript(ctx, upload.ShipAcceptanceTranscriptArgs{
					RunID:      cfg.runID,
					StageID:    cfg.stageID,
					Body:       acceptanceTranscriptRedacted,
					PrivateKey: issuedKey.PrivateKey,
				})
				if trErr != nil {
					_, _ = fmt.Fprintf(logSink,
						`{"event":"acceptance_transcript_upload_failed","run_id":%q,"stage_id":%q,"detail":%q}`+"\n",
						cfg.runID, cfg.stageID, trErr.Error())
				} else if injected, injErr := upload.InjectTranscript(acceptanceVerdictRedacted,
					upload.AcceptanceTranscriptRef{ArtifactID: trRes.ID, ContentHash: trRes.ContentHash}); injErr != nil {
					_, _ = fmt.Fprintf(logSink,
						`{"event":"acceptance_transcript_upload_failed","run_id":%q,"stage_id":%q,"detail":%q}`+"\n",
						cfg.runID, cfg.stageID, "inject ref: "+injErr.Error())
				} else {
					acceptanceVerdictRedacted = injected
					_, _ = fmt.Fprintf(logSink,
						`{"event":"acceptance_transcript_shipped","run_id":%q,"stage_id":%q,"artifact_id":%q,"content_hash":%q,"idempotent":%t}`+"\n",
						cfg.runID, cfg.stageID, trRes.ID, trRes.ContentHash, trRes.Idempotent)
				}
			}
			// Bound the wire body BEFORE shipping (E72.11 / #3447): a verdict
			// over upload.MaxAcceptanceVerdictBytes (the runner's mirror of the
			// backend's 256 KiB cap) has its per-criterion prose and notes
			// elided to a rune-safe head+tail excerpt until the MARSHALLED body
			// fits; one that already fits ships byte-identical. The FULL
			// unbounded verdict is already on the trace bundle's
			// acceptance_evidence event and stays the input to the scenario
			// persistence below. A bound error means the validated verdict is
			// not a JSON object — the agent's output is bad → category-B.
			shipBody, boundRep, berr := upload.BoundAcceptanceVerdict(acceptanceVerdictRedacted, upload.MaxAcceptanceVerdictBytes)
			if berr != nil {
				res.OK = false
				res.FailureCategory = "B"
				res.FailureReason = berr.Error()
				invokeErr = berr
				_, _ = fmt.Fprintf(logSink,
					`{"event":"runner_failed","reason":"acceptance_verdict_bound_failed","detail":%q}`+"\n", berr.Error())
				logCompletion(logSink, res, invokeErr)
				return exitFailure
			}
			logAcceptanceBounded := func(attempt int, rep upload.AcceptanceBoundReport) {
				if !rep.Bounded {
					return
				}
				_, _ = fmt.Fprintf(logSink,
					`{"event":"acceptance_verdict_bounded","run_id":%q,"stage_id":%q,"attempt":%d,"original_bytes":%d,"shipped_bytes":%d,"field_cap_bytes":%d,"fields_elided":%d,"notes_dropped":%t,"fits":%t}`+"\n",
					cfg.runID, cfg.stageID, attempt, rep.OriginalBytes, rep.ShippedBytes, rep.FieldCapBytes, rep.FieldsElided, rep.NotesDropped, rep.Fits)
			}
			logAcceptanceBounded(1, boundRep)
			shipRes, err := client.ShipAcceptance(ctx, upload.ShipAcceptanceArgs{
				RunID:      cfg.runID,
				StageID:    cfg.stageID,
				Body:       shipBody,
				PrivateKey: issuedKey.PrivateKey,
			})
			// A 413 carrying a backend-declared details.limit_bytes SMALLER
			// than what we shipped means the mirror const is skewed (an older
			// backend); re-bound ONCE to the declared limit and re-ship. A 413
			// with no limit (0) or a limit we already satisfy is not
			// re-bounded — a second attempt could not change the answer.
			var tooLarge *upload.AcceptanceBodyTooLargeError
			if errors.As(err, &tooLarge) && tooLarge.LimitBytes > 0 && tooLarge.LimitBytes < len(shipBody) {
				rebound, rep2, rerr := upload.BoundAcceptanceVerdict(acceptanceVerdictRedacted, tooLarge.LimitBytes)
				if rerr == nil {
					shipBody = rebound
					logAcceptanceBounded(2, rep2)
					shipRes, err = client.ShipAcceptance(ctx, upload.ShipAcceptanceArgs{
						RunID:      cfg.runID,
						StageID:    cfg.stageID,
						Body:       shipBody,
						PrivateKey: issuedKey.PrivateKey,
					})
				}
			}
			if err != nil {
				res.OK = false
				if errors.Is(err, upload.ErrAcceptanceInvalid) {
					res.FailureCategory = "B"
				} else {
					res.FailureCategory = "C"
				}
				res.FailureReason = err.Error()
				invokeErr = err
				if errors.Is(err, upload.ErrAcceptanceBodyTooLarge) {
					// Persistent 413: the verdict the agent produced is settled
					// but NOT on the backend. Name it — the backend's reap-failure
					// handler records the matching acceptance_verdict_unshipped
					// audit marker from the runner_failed line that follows, so
					// the operator sees a named state instead of
					// settled-outcome-unknown (run 8b911565).
					limit := 0
					if errors.As(err, &tooLarge) {
						limit = tooLarge.LimitBytes
					}
					_, _ = fmt.Fprintf(logSink,
						`{"event":"acceptance_verdict_unshipped","run_id":%q,"stage_id":%q,"body_bytes":%d,"limit_bytes":%d,"detail":%q}`+"\n",
						cfg.runID, cfg.stageID, len(shipBody), limit, err.Error())
				}
				_, _ = fmt.Fprintf(logSink,
					`{"event":"runner_failed","reason":"acceptance_upload","detail":%q}`+"\n", err.Error())
				reportTerminalRunnerFailure(ctx, cfg, client, mcpBearerToken, stageAttempt, logSink, "acceptance_upload", err.Error(), 1)
				logCompletion(logSink, res, invokeErr)
				return exitFailure
			}
			_, _ = fmt.Fprintf(logSink,
				`{"event":"acceptance_shipped","run_id":%q,"stage_id":%q,"artifact_id":%q,"verdict":%q,"content_hash":%q,"idempotent":%t}`+"\n",
				cfg.runID, cfg.stageID, shipRes.ID, shipRes.Verdict, shipRes.ContentHash, shipRes.Idempotent)
			// Scenario-corpus persistence (E72.4 / #3328), AFTER the verdict is
			// shipped and bound to the pre-scenario head: record surviving passes, merge
			// the served retirements, commit acceptance/scenarios/** onto the run
			// branch and report acceptance_scenarios_pushed. Best-effort — the
			// verdict outcome is settled; every non-pushed path notes its reason
			// on the deferred drop reporter, which only a successful report (or
			// an already-ledgered retirement set) disarms.
			persistAndReportAcceptanceScenarios(ctx, cfg, client, issuedKey, acceptanceReplayIn,
				acceptanceExpectedHeadSHA, acceptanceVerdictRedacted, retirementDrop, acceptanceKnown, logSink)
		}

		// COMMITTED-GATE FAILURE REPORT (#4190). A push-gated implement stage
		// (open-PR, decomposition child, fix-up) whose committed-tree verify gate
		// failed category B or C used to ship its trace and exit WITHOUT the
		// /pull-request failure report its forward gate waits on, so the backend
		// left it `running` until the reaper failed it as "runner exited 1 before
		// reporting a terminal state" (run e011d2a1). Send it here, with the
		// gate's real category and reason. Category A is unchanged: the trace
		// manifest's agent_failed already fails the stage.
		//
		// A standalone open-PR stage failing category C with an eligible agent-pass pin
		// additionally carries a `reverify` checkpoint (head = the pinned WIP
		// commit, base = its parent, branch = the stage's run branch, plus any
		// agent-authored PR text, footer-free), so the retry re-verifies that
		// commit instead of re-running the agent. Only against a backend that
		// advertised supports_push_resume — one that decodes resume_kind at all —
		// so an older backend never sees the key. A child or a fix-up reports
		// with NO checkpoint: neither is served reverify.
		if committedGateFailed && (res.FailureCategory == "B" || res.FailureCategory == "C") &&
			(willOpenPR || willPushChild || willPushFixup) {
			var cp *pushCheckpoint
			if willOpenPR && res.FailureCategory == "C" && reverifyPin != nil && supportsPushResume {
				routing, rerr := resolveImplementBranchRouting(ctx, cfg, cfg.workingDir, resolveImplementBaseRef(cfg))
				if rerr == nil && routing.branch != "" {
					title, body, agentAuthored, _ := prTitleAndBodyParts(cfg, routing.branch, logSink)
					if !agentAuthored {
						title, body = "", ""
					}
					cp = &pushCheckpoint{
						branch: routing.branch, headSHA: reverifyPin.headSHA, baseSHA: reverifyPin.baseSHA, armed: true,
						resumeKind: resumeKindReverify,
						prTitle:    title, prBody: body,
					}
					// Armed before any delta exists, so it proves none (nil set). A
					// child or a fix-up reports no reverify.
					bindReviewObligation(cfg, logSink, cp, nil)
					_, _ = fmt.Fprintf(logSink,
						`{"event":"reverify_checkpoint_armed","run_id":%q,"stage_id":%q,"branch":%q,"head_sha":%q,"base_sha":%q,"ref":%q}`+"\n",
						cfg.runID, cfg.stageID, routing.branch, reverifyPin.headSHA, reverifyPin.baseSHA, reverifyPin.ref)
				}
			}
			_, _ = fmt.Fprintf(logSink,
				`{"event":"runner_failed","reason":"committed_gate_failed","category":%q,"detail":%q}`+"\n",
				res.FailureCategory, upload.TruncateReason(res.FailureReason, upload.MaxFailureReportReasonBytes))
			// Best-effort: this path already exits non-zero, so the detached
			// reaper backstop still engages if the report itself fails.
			_ = reportPullRequestFailure(ctx, cfg, logSink, client, issuedKey, res.FailureCategory, res.FailureReason, cp)
			pushReportSent = true
		}

		// Implement-stage post-processing: commit + push + open PR
		// + ship the pull_request artifact. (E5.X / #195.) Mirrors
		// the plan-stage upload chain: same signing key, same
		// failure-classification rules. ErrPullRequestInvalid is
		// category-B (we shipped the wrong shape); everything else
		// is category-C (network, git, GitHub API).
		if res.OK && stageType == "implement" {
			// First (pre-re-invoke) ship: nil supplemental — these exemptions are
			// already in the sealed bundle's scope_files_exempted gate_evidence event.
			// prCheckpoint is the #2169 PR-open checkpoint out-parameter: armed only
			// once CommitAndPush has landed the gate-verified commit on the run
			// branch, and passed into the failure report below so a retry_stage can
			// resume the PR open with no agent re-invocation.
			var prCheckpoint pushCheckpoint
			// E45.86 / #3621: hand the BACKEND capability in on the out-parameter so
			// the pre-push arming site can gate on it without a new function
			// parameter on openPRAndShipArtifact's ~40 call sites.
			prCheckpoint.backendSupportsPushResume = supportsPushResume
			// #5535 W4: the trace 202's held state rides in the same way, so the
			// standalone no-changes arm can report a held stage instead of
			// returning nil over it.
			prCheckpoint.traceHeldForPush = heldForPush
			if willPushFixup {
				prCheckpoint.pushNotCleared = fixupNotCleared
			}
			// Preserve the one-shot child snapshot through commit and report.
			if cfg.handoff == nil {
				cfg.handoff = &agentHandoff{}
			}
			// Migration-number collision park (#2748). Placed HERE, immediately
			// before the ship, and NOT inside verifyCommit: by the time that
			// closure runs, CommitAndPush has already staged the scope-only
			// commit against the NARROW declared set, so honoring an approval
			// there would mean redoing the whole FreshFetchBase/stash/stage/
			// commit/verify cycle. This is the point that DECIDES whether the
			// created-out-of-scope gate will fire, and it is the same pre-commit
			// position refreshScopeAmendments (above) already folds approved
			// amendment paths at — so the fold mechanism is reused verbatim and
			// recognition is indifferent to whether the agent staged the files.
			// Gated on willOpenPR, precisely the applicability set of the gate's
			// open-PR arm. Fail-open: nil exemptions leave everything unchanged.
			var renumberExemptions []scopeExemption
			var renumberSubs []migrationRenumber
			if willOpenPR {
				renumberExemptions, renumberSubs = maybeParkForMigrationRenumber(ctx, client, &cfg, mcpBearerToken, nil, logSink)
			}
			prErr := openPRAndShipArtifact(ctx, cfg, logSink, client, issuedKey, preAgentRef, preAgentDetached, preAgentCaptured, preAgentDirty, preAgentDirtyCaptured, verifiedTreeSHA, applyPath, bindingAssertions, mergeExemptions(mergeExemptions(validatedExemptions, operatorExemptions), renumberExemptions), renumberExemptions, &prCheckpoint)
			// Bounded base-rebase-conflict re-invoke (#989): a snapshot-reapply
			// conflict means the base moved under the agent (a sibling's
			// shared-branch commit, or an advanced origin/<base>) — often a
			// trivially-resolvable overlap that previously killed the stage
			// (and a decomposition's whole fan-out) category-B at commit time.
			// Re-invoke the agent ONCE on the fresh base with the captured
			// conflict context, then retry the commit+push chain. Structurally
			// bounded: this block is linear, so a second conflict on the retry
			// falls through to the unchanged category-B path below. Gated on
			// the open-PR and decomposed-child push paths only — a fix-up pass
			// keeps its existing #788 recovery semantics. Gate re-coverage for
			// the re-landed tree needs no special handling: it differs from
			// the gate-verified tree, so the #960 verified_tree_mismatch path
			// runs its single strict re-verify and only an explicit pass
			// reaches origin (#969 stamps the re-verified tree).
			if prErr != nil && errors.Is(prErr, gitops.ErrBaseRebaseConflict) &&
				(willOpenPR || willPushChild) {
				// Fail-closed exemption freshness across the re-invoke (#1153). The
				// base-rebase re-invoke runs a SECOND agent within this stage, so
				// attempt 1's validatedExemptions (loaded + consumed at run() line
				// ~1172) must NOT shape the post-reinvoke scope-completeness gate.
				// Sweep any leftover sidecar before the re-invoke and re-derive the
				// exemptions from whatever the re-invoked agent writes AFTER it — nil
				// when it justifies nothing, which restores the strict gate. Gated to
				// the open-PR path: only it runs the gate with exemptions (decomposed
				// children are isDecomposed-excluded and carry an empty set). The trace
				// bundle — and its gate_evidence scope_files_exempted fold — already
				// shipped above (#742 forward gating), so this re-emits NO event
				// (binding condition 1's single-emission holds); the reload feeds the
				// enforcement gate only.
				if willOpenPR {
					sweepStaleScopeJustification(cfg, logSink)
				}
				if rerr := reinvokeOnBaseRebaseConflict(ctx, cfg, invoker, inv, &res, prErr, logSink); rerr == nil {
					if willOpenPR {
						validatedExemptions = loadScopeExemptions(cfg, scopePaths(cfg.scopeFiles), logSink)
					}
					// Re-merge operatorExemptions (#1229): the line above reset
					// validatedExemptions to whatever the re-invoked agent wrote to
					// the swept sidecar (nil if it justified nothing), but the
					// operator's exempt_scope_files exemptions came from the prompt
					// and MUST persist across the re-invoke. mergeExemptions unions
					// them so the second gate call still subtracts the operator set.
					// Fresh-slice discipline (#2748): re-run recognition from
					// scratch against the work tree as the RE-INVOKED agent left
					// it, rather than carrying attempt 1's substitutions forward
					// — the re-invoke rebased onto a fresh base and may have
					// renumbered differently (or not at all). An already-approved
					// amendment re-recognized here needs no second request: its
					// created paths are still on disk and already in
					// cfg.scopeFiles, so the "created pair already declared"
					// branch disqualifies it and the exemptions below simply
					// carry over.
					//
					// attempt 1's APPROVED substitutions are passed back in as
					// the only thing recognition cannot re-derive: their created
					// paths entered cfg.scopeFiles by an amendment rather than by
					// the plan. When the re-invoked agent renumbers AGAIN those
					// folded paths go absent, and without that provenance the two
					// same-slug absent declared pairs collide in the strict 1:1
					// sweep and the second renumber is never offered (see
					// dropAbsentFoldedCreations).
					//
					// The re-invoke is the LAST park in the stage (the block is
					// linear — a second conflict falls through to category-B), so
					// its own substitutions have no further consumer and are
					// discarded.
					if willOpenPR {
						reinvokeRenumberExemptions, _ :=
							maybeParkForMigrationRenumber(ctx, client, &cfg, mcpBearerToken, renumberSubs, logSink)
						renumberExemptions = mergeExemptions(renumberExemptions, reinvokeRenumberExemptions)
					}
					reinvokeExemptions := mergeExemptions(mergeExemptions(validatedExemptions, operatorExemptions), renumberExemptions)
					// Supplemental re-invoke delta (#1218): the trace bundle (and its
					// scope_files_exempted gate_evidence fold) already shipped above
					// under #742 forward gating, BEFORE this re-invoke reloaded the
					// agent's freshly-validated exemptions. So any exemption the final
					// gate now honors that the sealed event did NOT carry is invisible
					// to the audit/review. Pass that delta into the post-re-invoke ship
					// so the backend re-emits it as a supplemental scope_files_exempted
					// audit row — the visibility surface for the re-invoke branch. The
					// review's gate_evidence can NOT be re-fed: it is dispatched at
					// trace-upload time, strictly before this re-invoke (#1153).
					supplemental := diffExemptions(reinvokeExemptions, sealedExemptions)
					// Re-assert the caller-set held flag: no arm assignment preserves it.
					prCheckpoint.traceHeldForPush = heldForPush
					cfg.captureChildPR(willPushChild, res.OK, parkBound, acceptanceKnown, logSink)
					// The re-invoke ship reuses the SAME checkpoint out-parameter: the
					// first attempt failed before the push (a base-rebase conflict is a
					// commit-time failure), so nothing was armed, and the re-invoke's
					// own push arms it for the report below.
					prErr = openPRAndShipArtifact(ctx, cfg, logSink, client, issuedKey, preAgentRef, preAgentDetached, preAgentCaptured, preAgentDirty, preAgentDirtyCaptured, verifiedTreeSHA, applyPath, bindingAssertions, reinvokeExemptions, supplemental, &prCheckpoint)
				} else {
					// Re-invoke infra exhaustion (or checkout failure): log and
					// fall through to the unchanged category-B failure path
					// with the ORIGINAL conflict error.
					_, _ = fmt.Fprintf(logSink,
						`{"event":"base_rebase_reinvoke_aborted","run_id":%q,"stage_id":%q,"detail":%q}`+"\n",
						cfg.runID, cfg.stageID, rerr.Error())
					// #5412 (approval condition 4): a re-invoke stopped at the
					// sanctioned scope-amendment wait-poll bound fails category
					// C (pushFailureCategory maps it there) with nothing pushed;
					// a re-invoke never parks.
					if errors.Is(rerr, agent.ErrAmendmentWaitExpired) {
						prErr = rerr
					}
				}
			}
			cancelledWait := cfg.signer != nil && cfg.signer.waited && ctx.Err() != nil && errors.Is(prErr, ctx.Err())
			if errors.Is(prErr, errSignerCancelled) || cancelledWait {
				stop() // use the ordinary runner_cancelled terminator and retain the verify pin
				return exitCancelled
			}
			if err := prErr; err != nil {
				res.OK = false
				// Wrong-shaped output → category-B (parks the run for
				// re-scope/re-plan). ErrPullRequestInvalid is the backend
				// rejecting the artifact shape; ErrCommitWouldNotCompile is
				// the pre-push compile gate (#728) catching a scope-only
				// commit that dropped build-required drift; ErrCommittedTestsFailed
				// is the test-phase extension (#800) catching a scope-only commit
				// whose touched-package tests fail because a drift-excluded test
				// fake was dropped. ErrCreatedOutOfScope is the created-out-of-scope
				// gate (#818, generalized to the open-PR push by #825) catching a
				// stage that created net-new out-of-scope files (silently stripped →
				// misleadingly-green partial); it matches both the open-PR and the
				// fix-up (ErrFixupCreatedOutOfScope) wrapped errors.
				// ErrBaseRebaseConflict is the fresh-fetch base path (#866,
				// ADR-035) failing because the run branched from a base that
				// diverged from the agent's edits, so reapplying them onto the
				// clean fetched base conflicts (re-base/re-plan).
				// ErrPushedTreeNotVerified is the verified-SHA invariant (#960):
				// the staged commit's tree is not the tree the committed-tree
				// gates verified and the single strict re-verify did not pass —
				// pushing it would vouch for a tree no gate ever saw.
				// ErrCommitOutOfScope is the post-commit scope assertion (#980):
				// the staged commit contains a path outside the declared
				// scope.files, so the drift report disagrees with the commit's
				// actual content. ErrScopeFilesMissing is the pre-push
				// scope-completeness (shortfall) gate (#1151), the inverse of
				// the above: the commit did not touch every declared concrete
				// scope.files path, so a declared edit was dropped (the #1148
				// subset PR). ErrBindingAssertionUnsatisfied is the binding-
				// assertion gate (#1171): a deterministic operator-declared
				// substring check the committed tree did not satisfy — the
				// artifact does not meet a declared binding condition, so park
				// for re-scope/re-plan. Everything else (network, git, GitHub
				// API) is category-C infra.
				// ErrVerifyInfraFailure (#2645) is category-C and is checked
				// FIRST by pushFailureCategory — see its doc comment.
				res.FailureCategory = pushFailureCategory(err)
				res.FailureReason = err.Error()
				invokeErr = err
				// Bound the runner_failed line's detail (#1791): the detached
				// reaper (backend parseDetachedRunnerFailure) parses this line and
				// re-POSTs its detail to the 32*1024-capped reap-failure endpoint,
				// so a category-B failure whose err embeds the whole multi-module
				// verify output would 413 the backstop too. res.FailureReason above
				// keeps the full text for the trace bundle + local log.
				_, _ = fmt.Fprintf(logSink,
					`{"event":"runner_failed","reason":"pull_request_upload","detail":%q}`+"\n",
					upload.TruncateReason(err.Error(), upload.MaxFailureReportReasonBytes))
				// Report the failure to /pull-request so the backend fails the
				// implement stage that its trace gate left in `running` (#742,
				// #771, #794). Without this the gated stage would hang until the
				// SLA watchdog reaps it. Gated on willOpenPR || willPushChild ||
				// willPushFixup: a push_and_open_pr stage (#742), a decomposed
				// child (push_to_shared_branch, #771), AND a fix-up re-dispatch
				// (push_fixup, #794) are all left in running by the trace gate, so
				// each must report a commit/push/compile-gate failure; a --no-pr
				// failure was never gated, so reporting one would wrongly fail an
				// already-advanced stage. For a fix-up, the backend's
				// failPullRequestStage → maybeRecoverFixupFailure (#788) then
				// restores the run to its pre-fix-up review gate. Best-effort —
				// the failure exit stands regardless of whether the report lands.
				// Not for a refused fix-up: the backend has recorded that failure
				// and put the stage back at its gate.
				refusedFixup := willPushFixup && traceFailureKind == traceFailureKindRejected
				if (willOpenPR || willPushChild || willPushFixup) && !refusedFixup {
					// Best-effort here: this path already returns exitFailure, so the
					// detached reaper backstop engages regardless of whether the report
					// landed. The report error is logged inside reportPullRequestFailure.
					// Ride the #2169 PR-open checkpoint on the report when the push
					// already landed, so the backend records the pushed coordinates and
					// a retry_stage resumes the PR open instead of re-running the whole
					// implement agent. nil when nothing was armed (a pre-push failure),
					// which keeps that report byte-identical to today.
					//
					// NOTE for a future reader: this `armed` check is belt-and-braces,
					// NOT the load-bearing control — an unarmed prCheckpoint is the ZERO
					// value, so passing it would produce the same empty-coordinate report.
					// Deleting this check alone changes no behavior and reddens no test
					// (verified by counterfactual). The real control is WHERE
					// openPRAndShipArtifact writes the checkpoint: after CommitAndPush
					// succeeds and past every early return. Moving that write earlier
					// DOES redden TestOpenPRAndShipArtifact_NoCheckpointOnPrePushFailure.
					// This check is kept as the explicit statement of intent and as a
					// guard should the struct ever gain a non-empty zero value.
					var cp *pushCheckpoint
					if prCheckpoint.armed {
						cp = &prCheckpoint
					}
					// A report that arms no checkpoint names the pre-trace pin
					// (#5535), e.g. a pre-push failure or the held no-changes
					// sentinel (W4).
					reason := err.Error() + preTracePinClause(err.Error(), preTracePin, preTracePinned, cp != nil)
					// This arm returns below, so the final held backstop never runs
					// after it: no pushReportSent bookkeeping is needed.
					_ = reportPullRequestFailure(ctx, cfg, logSink, client, issuedKey, res.FailureCategory, reason, cp)
				}
				logCompletion(logSink, res, invokeErr)
				return exitFailure
			}
			// #4190: the work is published, so a verify-head pin an EARLIER
			// failed attempt left (the reverify fallback, or a retry that re-ran
			// the agent) is no longer needed. Best-effort; absent is a no-op.
			releaseRepo := cfg.workingDir
			if releaseRepo == "" {
				releaseRepo = "."
			}
			releaseVerifyHeadRef(ctx, releaseRepo, cfg.runID, cfg.stageID, logSink)
		}
	}

	if rawBundle == nil {
		emitEvents(os.Stdout, res.Events)
	}

	// HELD-STAGE BACKSTOP (#5535, W4). The backend held this stage `running`
	// for its push report, and the pass failed without one being sent (an
	// agent B/C failure, the post-gate diff-coverage demotion, any later exit):
	// send it, so the stage fails now instead of when the SLA watchdog reaps
	// it. B stays B; everything else is C. The reason is scrubbed, redacted and
	// bounded (Y4) and names the pre-trace pin when one was taken.
	if !res.OK && heldForPush && !pushReportSent {
		category := "C"
		if res.FailureCategory == "B" {
			category = "B"
		}
		reason := res.FailureReason
		if reason == "" && invokeErr != nil {
			reason = invokeErr.Error()
		}
		clause := preTracePinClause(reason, preTracePin, preTracePinned, false)
		_ = reportPullRequestFailure(ctx, cfg, logSink, client, issuedKey, category, heldReportReason(reason, acceptanceKnown, clause), nil)
	}

	logCompletion(logSink, res, invokeErr)

	if !res.OK {
		return exitFailure
	}
	return exitOK
}

// bundleStageID returns the value passed to bundle.PackBytes for
// the stage identifier. We prefer the UUID form (--stage-id) when
// supplied, otherwise fall back to the workflow-spec stage name
// (--stage). Bundling tolerates either; the upload path needs the
// UUID.
func bundleStageID(cfg config) string {
	if cfg.stageID != "" {
		return cfg.stageID
	}
	return cfg.stage
}

// uploadTrace ships the bundle bytes to the backend's trace
// endpoint. If `client` is nil, a fresh client is constructed; if
// `issued` is nil, a signing key is issued. run normally supplies
// the client and the terminal signing key.
//
// Returns the backend's 202 result on accepted, whose StageState and
// StageFailureKind (#5535) tell run() whether the stage is held for its push
// report or was refused at trace time, and a non-nil error on any failure (key
// issuance, signing, network, signature rejection). The caller translates the
// error into the right category-C audit narrative.
// traceVariant pairs a variant name with the bundle bytes produced
// for that variant. Used to drive the per-variant ShipTrace loop.
type traceVariant struct {
	name  string
	bytes []byte
}

func uploadTrace(ctx context.Context, cfg config, variant string, bundleBytes []byte, logSink io.Writer, client uploadClient, issued *upload.IssuedKey) (*upload.ShipResult, error) {
	if cfg.stageID == "" {
		return nil, errors.New("upload: --stage-id required with --upload-trace")
	}
	if client == nil {
		client = newUploadClient(cfg.backendURL)
	}

	if issued == nil {
		key, err := issueSigningKey(ctx, client, cfg, logSink)
		if err != nil {
			return nil, fmt.Errorf("issue key: %w", err)
		}
		issued = key
	}

	args := upload.ShipArgs{
		RunID:          cfg.runID,
		StageID:        cfg.stageID,
		Variant:        variant,
		Bundle:         bundleBytes,
		PrivateKey:     issued.PrivateKey,
		StageExecution: cfg.stageExecution,
	}
	if variant == "redacted" {
		args.ChildPR, args.ChildBundle = cfg.childPR, cfg.childBundle
	}
	res, err := client.ShipTrace(ctx, args)
	if err != nil {
		return nil, fmt.Errorf("ship trace (%s): %w", variant, err)
	}
	if res == nil {
		return nil, fmt.Errorf("ship trace (%s): missing acknowledgment", variant)
	}
	if args.ChildPR != nil {
		// ShipTrace checks the actual 202 against the selected bytes. A
		// baseline success proves omission, a bad receipt leaves uncertainty.
		args.ChildPR.Unavailable = !args.ChildPR.CandidateSent
	}
	_, _ = fmt.Fprintf(logSink,
		`{"event":"trace_uploaded","run_id":%q,"stage_id":%q,"variant":%q,"content_hash":%q,"stage_state":%q,"stage_failure_kind":%q}`+"\n",
		res.RunID, res.StageID, res.Variant, res.ContentHash, res.StageState, res.StageFailureKind,
	)
	return res, nil
}

// uploadPlan ships the validated plan-out file to /v0/runs/{run_id}/plan.
// Reuses the terminal signing key when supplied. Returns nil on 201/200.
//
// The plan is read fresh from disk rather than handed in; the
// upstream call site already validated the file and we want one
// canonical source of bytes for the signature.
func uploadPlan(ctx context.Context, cfg config, logSink io.Writer, client uploadClient, issued *upload.IssuedKey) error {
	if cfg.stageID == "" {
		return errors.New("upload: --stage-id required with --plan-out + --upload-trace")
	}
	if client == nil {
		client = newUploadClient(cfg.backendURL)
	}

	if issued == nil {
		key, err := issueSigningKey(ctx, client, cfg, logSink)
		if err != nil {
			return fmt.Errorf("issue key: %w", err)
		}
		issued = key
	}

	planBytes, err := os.ReadFile(cfg.planOut)
	if err != nil {
		return fmt.Errorf("read plan: %w", err)
	}

	res, err := client.ShipPlan(ctx, upload.ShipPlanArgs{
		RunID:        cfg.runID,
		StageID:      cfg.stageID,
		Plan:         planBytes,
		PrivateKey:   issued.PrivateKey,
		Reachability: analyzePlanReachability(cfg, planBytes, logSink),
		SeedSHA:      cfg.planSeedSHA,

		StageExecution: cfg.stageExecution,
	})
	if err != nil {
		return fmt.Errorf("ship plan: %w", err)
	}
	_, _ = fmt.Fprintf(logSink,
		`{"event":"plan_uploaded","run_id":%q,"stage_id":%q,"artifact_id":%q,"content_hash":%q,"idempotent":%t}`+"\n",
		cfg.runID, res.StageID, res.ID, res.ContentHash, res.Idempotent,
	)
	return nil
}

// splitProposalPhases parses split_proposal.phases out of a plan artifact's
// JSON into reachability phases (#2056, E50.4). It decodes a MINIMAL local shape
// — the runner's plan package has no typed Plan struct — reading only the fields
// the sweep needs, so an unrelated plan-shape change never breaks this parse.
// Returns nil when the plan carries no split_proposal (the common
// non-decomposition case) or on any decode failure: the caller then ships no
// reachability payload.
func splitProposalPhases(planBytes []byte) []reachability.Phase {
	var doc struct {
		SplitProposal *struct {
			Phases []struct {
				Title string `json:"title"`
				Scope *struct {
					Files []struct {
						Path      string `json:"path"`
						Operation string `json:"operation"`
					} `json:"files"`
				} `json:"scope"`
			} `json:"phases"`
		} `json:"split_proposal"`
	}
	if err := json.Unmarshal(planBytes, &doc); err != nil || doc.SplitProposal == nil {
		return nil
	}
	phases := make([]reachability.Phase, 0, len(doc.SplitProposal.Phases))
	for _, ph := range doc.SplitProposal.Phases {
		rp := reachability.Phase{Title: ph.Title}
		if ph.Scope != nil {
			for _, f := range ph.Scope.Files {
				rp.Files = append(rp.Files, reachability.File{Path: f.Path, Operation: f.Operation})
			}
		}
		phases = append(phases, rp)
	}
	return phases
}

// analyzePlanReachability runs the symbol-reachability sweep (#2056, E50.4)
// against the plan's split_proposal during the plan stage. The sweep runs
// RUNNER-side because only the runner holds the checked-out Go source (the
// server has no checkout). It is ADVISORY and FAIL-OPEN throughout: it returns
// nil when the plan carries no split_proposal (no sweep to run), and otherwise
// returns reachability.Analyze's Result — which may itself be a fail-open skip
// (Available:false, e.g. a tree that doesn't type-check). It NEVER returns an
// error and NEVER fails the plan stage; the result rides to the server in
// ShipPlanArgs.Reachability, where a skip/empty result simply carries no
// annotation.
func analyzePlanReachability(cfg config, planBytes []byte, logSink io.Writer) *reachability.Result {
	phases := splitProposalPhases(planBytes)
	if len(phases) == 0 {
		return nil
	}
	repoDir := cfg.workingDir
	if repoDir == "" {
		repoDir = "."
	}
	res := reachability.Analyze(phases, repoDir)
	_, _ = fmt.Fprintf(logSink,
		`{"event":"plan_reachability_swept","run_id":%q,"available":%t,"phases":%d,"violations":%d,"skip_reason":%q}`+"\n",
		cfg.runID, res.Available, len(res.Phases), len(res.Violations), res.SkipReason,
	)
	return &res
}

// issueSigningKey issues a per-run Ed25519 keypair via the backend.
// Logs the issuance to logSink so the trace timeline shows when the
// key was minted.
func issueSigningKey(ctx context.Context, client uploadClient, cfg config, logSink io.Writer) (*upload.IssuedKey, error) {
	issued, err := client.IssueKey(ctx, cfg.runID, 0)
	if err != nil {
		return nil, err
	}
	_, _ = fmt.Fprintf(logSink,
		`{"event":"signing_key_issued","run_id":%q,"expires_at":%q}`+"\n",
		issued.RunID, issued.ExpiresAt.Format(time.RFC3339),
	)
	return issued, nil
}

// reissueSigningKeyForTerminalUpload mints a FRESH signing key immediately
// before the terminal signed-egress sequence (trace/plan/PR-artifact/
// installation-token), so a stage whose wall-clock (agent runtime +
// scope-amendment blocking waits + verify reinvokes + the upload itself)
// outlives the start-of-stage key's TTL still signs its terminal uploads
// with an unexpired key (#1182). The refreshed key's TTL clock starts at
// issuance time, so its expiry comfortably exceeds the few seconds the
// terminal uploads take.
//
// Multi-call safety: the backend's signing Issue is multi-call against
// migration 0012+ (0012_signing_keys_allow_rotation appends a new row per
// invocation) and Verify always uses the latest unexpired key, so a second
// issuance before terminal egress is safe and authoritative — no 409 on a
// 0012+ backend.
//
// Best-effort by design: on upload.ErrAlreadyIssued (a pre-0012 backend that
// cannot multi-issue) or any other issuance error, it logs a
// signing_key_refresh_degraded warning and returns the existing
// start-of-stage key unchanged so the caller is never worse than the
// pre-#1182 behavior. The caller assigns the return value to its shared
// issued key unconditionally — a refresh failure is a no-op, not fatal.
func reissueSigningKeyForTerminalUpload(ctx context.Context, client uploadClient, cfg config, logSink io.Writer, existing *upload.IssuedKey) *upload.IssuedKey {
	issued, err := client.IssueKey(ctx, cfg.runID, 0)
	if err != nil {
		_, _ = fmt.Fprintf(logSink,
			`{"event":"signing_key_refresh_degraded","run_id":%q,"detail":%q}`+"\n",
			cfg.runID, err.Error(),
		)
		return existing
	}
	_, _ = fmt.Fprintf(logSink,
		`{"event":"signing_key_refreshed","run_id":%q,"expires_at":%q}`+"\n",
		issued.RunID, issued.ExpiresAt.Format(time.RFC3339),
	)
	return issued
}

// reasoningEffort is the prompt-served stage reasoning effort (#3896) —
// FetchedPrompt.ReasoningEffort plus its source rung — threaded out of
// fetchPromptToFile as ONE tuple element. The zero value means no effort was
// declared and the spawn carries no effort flag.
type reasoningEffort struct {
	value  string
	source string
}

// fetchPromptToFile pulls the constructed prompt from the backend,
// writes it to a temp file, and returns the path, stage type,
// agent_timeout_seconds, verify_command, verify_timeout_seconds,
// decomposed_from_run_id, min_runner_version, agent_self_retry,
// max_retries_snapshot, and retry_attempt from the response.
// stageType drives per-stage post-processing (plan validation + upload
// for plan stages, commit+push+PR upload for implement stages).
// agentTimeoutSecs is the spec-resolved wall-clock cap; 0 means the
// server didn't resolve one and the caller should apply the local
// 15-minute fallback. verifyCmd, verifyTimeoutSecs, and
// verifyMaxIterations are the spec-resolved verify gate settings;
// zero/empty when the spec declares none. decomposedFromRunID is non-empty when this run is a
// decomposed child. minRunnerVersion is non-empty when the backend
// requires a minimum runner version; the caller checks it against
// runnerVersion() before proceeding. agentSelfRetry, maxRetriesSnapshot,
// and retryAttempt drive the ADR-023 self-retry loop. commitAuthorName and
// commitAuthorEmail are the backend-resolved App bot commit identity (#722);
// both empty when the backend couldn't resolve it and the caller keeps the
// gitops default bot identity. fixup and fixupBranch (#762) mark an
// operator-triggered implement-review fix-up pass: when fixup is true the
// implement stage commits onto the existing PR branch fixupBranch and updates
// the open PR rather than opening a new one. fixupExpectedHeadSHA (#967) is
// the run's recorded head the pre-invoke fix-up base establishment verifies
// the fetched branch tip against; empty skips the comparison.
// acceptanceExpectedHeadSHA (E31.18 / #1569) is the merge-candidate head the
// acceptance pre-spawn target-identity gate compares the declared target's
// /healthz git_sha against; empty degrades the gate to unverifiable-warn.
// acceptanceReplay (E72.4 / #3328) bundles the replayable-scenario inputs
// (run branch, PR + issue numbers, effective criteria, served retirements)
// served only on acceptance stages; zero-valued everywhere else.
// effort (#3896) is the dispatched stage executor's resolved reasoning effort
// and its source rung; zero-valued when the spec declares none.
// gateContainer (E51.3 / #2136) is the stage's effective workflow-v2
// gate_container as the backend resolved it; nil when none is declared.
// fixupPolicyIncrement (#4391) is true only on a decomposed parent's fix-up:
// run() then bounds the policy diff to the fix-up's increment.
// heldCommitReviewObligation and supportsReviewObligationResume (ADR-140 (#5047)
// D9) are the required review a held-commit resume retains and the backend half
// of its capability handshake; nil and false against a backend predating them.
// planRevision (#4867) is true only on a plan dispatch of a run holding a
// durable plan_revised constraint: run() then fast-forwards the reused lineage
// worktree to the declared base before capturing the plan seed.
// acceptanceProvisioner (ADR-086 decision 4 / #3796) is the acceptance
// stage's declared target.provisioner NAME (or `none`); empty on every other
// stage and when the spec declares no target, which keeps the legacy
// FISHHAWK_ACCEPTANCE_PREVIEW_* gate config.
// verifyScopedPrepass (E118.30 / #6000) is the stage's served
// executor.verify.scoped_prepass, verbatim; empty when the spec is silent or
// the backend predates the field. run() validates and resolves it
// (resolveScopedPrepass); it is never applied unparsed.
// The temp file is 0o600 — bundle-style defense in depth, since prompts
// may include issue bodies that the customer would prefer not to leave on
// the runner's filesystem world-readable.
func fetchPromptToFile(ctx context.Context, client uploadClient, cfg config, key *upload.IssuedKey, logSink io.Writer) (path string, stageType string, agentTimeoutSecs int, verifyCmd string, verifyTimeoutSecs int, verifyMaxIterations int, decomposedFromRunID string, minRunnerVersion string, agentVersionRange string, agentSelfRetry bool, maxRetriesSnapshot int, retryAttempt int, scopeFiles []upload.ScopeFile, commitAuthorName string, commitAuthorEmail string, fixup bool, fixupBranch string, fixupExpectedHeadSHA string, bindingAssertions []upload.BindingAssertion, fixupApplyPatches []upload.FixupApplyPatch, sliceIndex int, scopeExemptions []upload.ScopeExemption, openPRFromHeldCommit bool, heldCommitSHA string, heldCommitBranch string, heldCommitBaseSHA string, heldCommitResumeKind string, heldCommitVerifiedTreeSHA string, supportsPushResume bool, heldCommitPRTitle string, heldCommitPRBody string, implementModel string, planModel string, egressTargetHosts []string, acceptanceCriteriaIDs []string, acceptanceExpectedHeadSHA string, diffCoverage *upload.DiffCoverageConfig, conflictResolution *conflictResolutionRequest, acceptanceReplay acceptanceReplayInputs, forgeWrites string, stageAttempt stageAttemptIdentity, effort reasoningEffort, gateContainer *upload.GateContainerConfig, mergeCandidate *mergeCandidateVerifyRequest, counterfactuals []upload.CounterfactualSpec, fixupPolicyIncrement bool, heldCommitReviewObligation *upload.ReviewObligation, supportsReviewObligationResume bool, planRevision bool, sliceGate *upload.SliceGateConfig, acceptanceProvisioner string, supportsAmendmentPark bool, supportsPatchCoverageOutcome bool, verifyScopedPrepass string, childPrompt childPRPrompt, err error) {
	got, fetchErr := client.FetchPrompt(ctx, upload.FetchPromptArgs{
		StageID:        cfg.stageID,
		PrivateKey:     key.PrivateKey,
		StageExecution: startedForExecution(os.Getenv),
	})
	if fetchErr != nil {
		return "", "", 0, "", 0, 0, "", "", "", false, 0, 0, nil, "", "", false, "", "", nil, nil, 0, nil, false, "", "", "", "", "", false, "", "", "", "", nil, nil, "", nil, nil, acceptanceReplayInputs{}, "", stageAttemptIdentity{}, reasoningEffort{}, nil, nil, nil, false, nil, false, false, nil, "", false, false, "", childPRPrompt{}, fetchErr
	}
	_, _ = fmt.Fprintf(logSink,
		`{"event":"prompt_fetched","stage_id":%q,"stage_type":%q,"prompt_hash":%q,"prompt_bytes":%d}`+"\n",
		got.StageID, got.StageType, got.PromptHash, len(got.Prompt),
	)
	// The wire delivered: capture the stage type and the acceptance replay
	// inputs NOW so every prompt-file I/O failure below still returns them
	// and run() can arm the retirement-drop reporter (#3396) — a served
	// retirement that reached this process must never vanish because the
	// temp file could not be created.
	stageType = got.StageType
	acceptanceReplay = acceptanceReplayInputsFromPrompt(got)
	tmp, tmpErr := os.CreateTemp("", "fishhawk-prompt-*.txt")
	if tmpErr != nil {
		return "", stageType, 0, "", 0, 0, "", "", "", false, 0, 0, nil, "", "", false, "", "", nil, nil, 0, nil, false, "", "", "", "", "", false, "", "", "", "", nil, nil, "", nil, nil, acceptanceReplay, "", stageAttemptIdentity{}, reasoningEffort{}, nil, nil, nil, false, nil, false, false, nil, "", false, false, "", childPRPrompt{}, fmt.Errorf("create prompt temp file: %w", tmpErr)
	}
	if err := os.Chmod(tmp.Name(), 0o600); err != nil {
		_ = tmp.Close()
		return "", stageType, 0, "", 0, 0, "", "", "", false, 0, 0, nil, "", "", false, "", "", nil, nil, 0, nil, false, "", "", "", "", "", false, "", "", "", "", nil, nil, "", nil, nil, acceptanceReplay, "", stageAttemptIdentity{}, reasoningEffort{}, nil, nil, nil, false, nil, false, false, nil, "", false, false, "", childPRPrompt{}, fmt.Errorf("chmod prompt temp file: %w", err)
	}
	if _, err := tmp.WriteString(got.Prompt); err != nil {
		_ = tmp.Close()
		return "", stageType, 0, "", 0, 0, "", "", "", false, 0, 0, nil, "", "", false, "", "", nil, nil, 0, nil, false, "", "", "", "", "", false, "", "", "", "", nil, nil, "", nil, nil, acceptanceReplay, "", stageAttemptIdentity{}, reasoningEffort{}, nil, nil, nil, false, nil, false, false, nil, "", false, false, "", childPRPrompt{}, fmt.Errorf("write prompt temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return "", stageType, 0, "", 0, 0, "", "", "", false, 0, 0, nil, "", "", false, "", "", nil, nil, 0, nil, false, "", "", "", "", "", false, "", "", "", "", nil, nil, "", nil, nil, acceptanceReplay, "", stageAttemptIdentity{}, reasoningEffort{}, nil, nil, nil, false, nil, false, false, nil, "", false, false, "", childPRPrompt{}, fmt.Errorf("close prompt temp file: %w", err)
	}
	return tmp.Name(), got.StageType, got.AgentTimeoutSeconds, got.VerifyCommand, got.VerifyTimeoutSeconds, got.VerifyMaxIterations, got.DecomposedFromRunID, got.MinRunnerVersion, got.AgentVersionRange, got.AgentSelfRetry, got.MaxRetriesSnapshot, got.RetryAttempt, got.ScopeFiles, got.CommitAuthorName, got.CommitAuthorEmail, got.Fixup, got.FixupBranch, got.FixupExpectedHeadSHA, got.BindingAssertions, got.FixupApplyPatches, got.SliceIndex, got.ScopeExemptions, got.OpenPRFromHeldCommit, got.HeldCommitSHA, got.HeldCommitBranch, got.HeldCommitBaseSHA, got.HeldCommitResumeKind, got.HeldCommitVerifiedTreeSHA, got.SupportsPushResume, got.HeldCommitPRTitle, got.HeldCommitPRBody, got.ImplementModel, got.PlanModel, got.EgressTargetHosts, got.AcceptanceCriteriaIDs, got.AcceptanceExpectedHeadSHA, got.DiffCoverage, conflictResolutionFromPrompt(got), acceptanceReplayInputsFromPrompt(got), got.ForgeWrites, stageAttemptIdentity{token: got.StageAttempt, execution: got.StageExecution}, reasoningEffort{value: got.ReasoningEffort, source: got.ReasoningEffortSource}, got.GateContainer, mergeCandidateVerifyFromPrompt(got), got.Counterfactuals, got.FixupPolicyIncrement, got.HeldCommitReviewObligation, got.SupportsReviewObligationResume, got.PlanRevision, got.SliceGate, got.AcceptanceProvisioner, got.SupportsAmendmentPark, got.SupportsPatchCoverageOutcome, got.VerifyScopedPrepass, childPRPrompt{supported: got.SupportsChildPRBodyStatus, status: got.HeldCommitPRBodyStatus, rawBytes: got.HeldCommitPRBodyRawBytes}, nil
}

// stageAttemptIdentity is what the prompt response says about the attempt: the
// dispatch token of the failure reports and the number the plan upload sends.
type stageAttemptIdentity struct {
	token     string
	execution int
}

// stageExecutionEnv is set by whoever starts the runner: the attempt number of
// the admission it was started from, or "manual" when a person starts it for
// whatever attempt is current. The hosts (backend/internal/mcpserver) and
// `fishhawk runner start` set it. Whoever runs fishhawk-runner directly sets it
// to "manual".
const stageExecutionEnv = "FISHHAWK_STAGE_EXECUTION"

// startedForExecution is the attempt the prompt request names.
func startedForExecution(getenv func(string) string) string {
	v := strings.TrimSpace(getenv(stageExecutionEnv))
	if n, err := strconv.Atoi(v); v == upload.StageExecutionManual || (err == nil && n > 0) {
		return v
	}
	return upload.StageExecutionUnknown
}

func logStartup(w io.Writer, cfg config) {
	// runner_kind is the self-observed execution channel (#1346 / ADR-045),
	// surfaced here for log observability and computed from the SAME
	// detectRunnerKind(os.Getenv) source that stamps the signed manifest, so
	// the log line and the attestable manifest claim never disagree.
	//
	// agent_kind/agent_binary/agent_version record the coding-agent provider
	// (cfg.agent), the resolved CLI binary (operator override or adapter
	// default), and its probed `--version` string (#1741) so an operator can
	// tell exactly which agent build produced a run from the log alone. A
	// binary that has no --version flag records agent_version:"unknown".
	_, _ = fmt.Fprintf(w,
		`{"event":"runner_started","run_id":%q,"workflow":%q,"stage":%q,"backend_url":%q,"version":%q,"git_sha":%q,"prompt_file":%q,"runner_kind":%q,"agent_kind":%q,"agent_binary":%q,"agent_version":%q}`+"\n",
		cfg.runID, cfg.workflow, cfg.stage, cfg.backendURL, runnerVersion(), runnerGitSHA(), cfg.promptFile, detectRunnerKind(os.Getenv), cfg.agent, cfg.agentBinary, cfg.agentVersion,
	)
}

// logCompletion writes a single structured line summarizing the
// invocation outcome. Mirrors the failure categories from
// MVP_SPEC §6 so log scrapers can switch on `category`.
// reportTerminalRunnerFailure is the runner's terminal-failure self-report
// (#3598): at a terminal signed-egress failure (issue_key, trace_upload,
// plan_upload, acceptance_upload) — where the trace upload that would
// otherwise settle the stage is the thing that failed — it POSTs the failure
// to the reap-failure endpoint with the run-bound fhm_ token, pinned to
// expected_state=running AND this dispatch's attempt token, so the stage
// stops sitting `running` behind a dead process.
//
// It SKIPS, with one named runner_failure_report_skipped line, when there is no
// client (no_client), no run-bound token (no_mcp_token — the acceptance stage's
// ADR-050 zero-credential posture, or a failed token fetch), no stage id
// (no_stage_id), or no attempt token (no_attempt_anchor — an unanchored report
// is never sent; that case degrades to exactly the pre-#3598 behaviour, with
// the detached reaper and dispatch watchdog as backstops). Otherwise it logs
// ONE runner_failure_reported or runner_failure_report_failed line. BEST-EFFORT:
// the caller's exit code, trace FailureCategory/FailureReason and runner_failed
// line are decided before this runs and are never changed by its outcome.
func reportTerminalRunnerFailure(ctx context.Context, cfg config, client uploadClient, mcpToken, stageAttempt string, logSink io.Writer, reason, detail string, exitCode int) {
	skip := ""
	switch {
	case client == nil:
		skip = "no_client"
	case mcpToken == "":
		skip = "no_mcp_token"
	case cfg.stageID == "":
		skip = "no_stage_id"
	case stageAttempt == "":
		skip = "no_attempt_anchor"
	}
	if skip != "" {
		_, _ = fmt.Fprintf(logSink,
			`{"event":"runner_failure_report_skipped","run_id":%q,"stage_id":%q,"reason":%q,"failure_reason":%q}`+"\n",
			cfg.runID, cfg.stageID, skip, reason)
		return
	}
	err := client.ReportRunnerFailure(ctx, upload.ReportRunnerFailureArgs{
		RunID:        cfg.runID,
		StageID:      cfg.stageID,
		MCPToken:     cfg.freshMCPToken(ctx, mcpToken),
		Category:     "C",
		Reason:       reason,
		Detail:       detail,
		ExitCode:     exitCode,
		StageAttempt: stageAttempt,
	})
	if err != nil {
		_, _ = fmt.Fprintf(logSink,
			`{"event":"runner_failure_report_failed","run_id":%q,"stage_id":%q,"failure_reason":%q,"detail":%q}`+"\n",
			cfg.runID, cfg.stageID, reason, err.Error())
		return
	}
	_, _ = fmt.Fprintf(logSink,
		`{"event":"runner_failure_reported","run_id":%q,"stage_id":%q,"failure_reason":%q,"stage_attempt":%q}`+"\n",
		cfg.runID, cfg.stageID, reason, stageAttempt)
}

// retainPlanArtifact reports the plan file the agent wrote (#3598 item 3) when a
// terminal trace/plan upload failure would otherwise leave it undiscoverable:
// when cfg.planOut names an existing file it emits ONE plan_artifact_retained
// line naming the path and size and returns (path, true) so the caller can fold
// it into the failure report's detail. A runner log event only — no backend
// surface. Returns ("", false) when there is no plan file.
func retainPlanArtifact(cfg config, logSink io.Writer) (string, bool) {
	if cfg.planOut == "" {
		return "", false
	}
	info, err := os.Stat(cfg.planOut)
	if err != nil || !info.Mode().IsRegular() {
		return "", false
	}
	_, _ = fmt.Fprintf(logSink,
		`{"event":"plan_artifact_retained","run_id":%q,"stage_id":%q,"path":%q,"bytes":%d}`+"\n",
		cfg.runID, cfg.stageID, cfg.planOut, info.Size())
	return cfg.planOut, true
}

func logCompletion(w io.Writer, res agent.Result, err error) {
	if res.OK {
		_, _ = fmt.Fprintf(w,
			`{"event":"runner_completed","outcome":"ok","tokens_used":%d}`+"\n",
			res.TokensUsed)
		return
	}
	reason := res.FailureReason
	if reason == "" && err != nil {
		reason = err.Error()
	}
	category := res.FailureCategory
	if category == "" {
		category = "A"
	}
	// Marshal the failure line via a struct so api_error_status is emitted
	// with omitempty — present when a terminal 5xx external-API error lifted
	// a status onto the Result (>0), absent otherwise (==0) — without hand
	// managing comma placement. The field ordering is irrelevant to the
	// substring-based log assertions.
	line, mErr := json.Marshal(struct {
		Event          string `json:"event"`
		Outcome        string `json:"outcome"`
		Category       string `json:"category"`
		Reason         string `json:"reason"`
		TokensUsed     int    `json:"tokens_used"`
		ErrClass       string `json:"err_class"`
		APIErrorStatus int    `json:"api_error_status,omitempty"`
	}{
		Event:          "runner_completed",
		Outcome:        "failed",
		Category:       category,
		Reason:         reason,
		TokensUsed:     res.TokensUsed,
		ErrClass:       classifyErr(err),
		APIErrorStatus: res.APIErrorStatus,
	})
	if mErr != nil {
		// Should never happen (all fields are plain scalars); fall back to
		// the pre-struct format so a failure line is never silently dropped.
		_, _ = fmt.Fprintf(w,
			`{"event":"runner_completed","outcome":"failed","category":%q,"reason":%q,"tokens_used":%d,"err_class":%q}`+"\n",
			category, reason, res.TokensUsed, classifyErr(err))
		return
	}
	_, _ = fmt.Fprintf(w, "%s\n", line)
}

// classifyErr returns a stable short label for the wrapped agent
// error so log consumers don't have to substring-match prose.
func classifyErr(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, agent.ErrTimeout):
		return "timeout"
	case errors.Is(err, agent.ErrBudgetExceeded):
		return "budget_exceeded"
	case errors.Is(err, agent.ErrBinaryNotFound):
		return "binary_not_found"
	case errors.Is(err, agent.ErrAgentThinkingBlock):
		return "agent_api_thinking_block"
	case errors.Is(err, agent.ErrLoopDetected):
		return "loop_detected"
	case errors.Is(err, agent.ErrExternalAPI):
		return "external_api"
	case errors.Is(err, agent.ErrAgentQuotaUnavailable):
		return "agent_quota_unavailable"
	case errors.Is(err, agent.ErrPromptTooLarge):
		// The OS refused the spawn with E2BIG (#3408): a peer sentinel that
		// does not wrap ErrAgentFailed, labelled by its cause.
		return "prompt_too_large"
	case errors.Is(err, agent.ErrTraceStreamRead):
		// Placed BEFORE the ErrAgentFailed arm defensively — the sentinel is a
		// peer that does not wrap ErrAgentFailed (agent_test pins that), so the
		// switch reads correctly either way, but ordering makes the intent plain.
		return "trace_stream_read"
	case errors.Is(err, agent.ErrAmendmentWaitExpired):
		// #5412: the sanctioned scope-amendment wait-poll bound. A peer
		// sentinel, classified ahead of the ErrAgentFailed arm.
		return "amendment_wait_expired"
	case errors.Is(err, agent.ErrAgentFailed):
		return "agent_failed"
	default:
		return "other"
	}
}

// computeAndEmitDiff runs `git diff --cached --name-status` against
// the configured base ref and returns a `git_diff` bundle event the
// backend's policy re-evaluation reads (E3.13). Decoupled from
// constraint enforcement (#247) so the diff lands in the bundle
// even when the customer doesn't pass --constraints-file — the
// SPA's policy section needs the diff to render anything other
// than "pending."
//
// Staging before the diff makes fresh files the agent created (test
// fixtures, new packages) show up under `git diff --cached`. Pre-#296
// the diff ran against `<base>...HEAD` and saw nothing because the
// agent's edits hadn't been committed yet; every PR silently failed
// `tests_added_or_updated` and friends at the backend's policy
// re-evaluation step.
//
// Staging is scope-bounded (#581) when the approved plan declared a
// scope.files set: exactly those paths are staged and any
// dirty-but-undeclared files are excluded and flagged as drift, so the
// policy_evaluated diff sees the identical scoped index the eventual
// commit will. When no scope is available (plan_missing_for_implement)
// it falls back to `git add -A`.
//
// Returns the parsed Diff (consumed by enforceConstraints when
// constraints-file is also set), one or more bundle events (the
// git_diff payload on success plus an optional scope_drift
// policy_event, or a policy_event marking the failure on error), and
// the underlying error for the caller's log line. The error is
// intentionally NOT load-bearing on the run's res.OK; the in-band
// constraint enforcer below is the one that demotes to category-B.
// resolvePolicyBaseRef returns the git ref the implement-stage policy
// diff (max_files_changed + forbidden/allowed file-list constraints)
// should be measured against.
//
// For standalone runs and the FIRST child of a decomposition the answer
// is cfg.checkBaseRef (main): a standalone run's increment IS the diff,
// and the first child's HEAD == main so its increment equals the
// cumulative diff too. For a SUBSEQUENT decomposition child the working
// tree already sits on the shared-branch tip carrying every prior
// child's commit, so diffing against main sums the whole fan-out and
// wedges a legitimately-decomposed feature against its own per-child cap
// (#765). In that case we measure against origin/<shared-branch> so each
// child's constraints bound only its own increment.
//
// A decomposed PARENT's fix-up (#4391) is the parent analogue: its
// consolidated head carries every child's fan-in commit, so diffing against
// main sums the whole fan-out and fails an over-cap decomposed change's
// max_files_changed on ANY fix-up. When run() recorded the consolidated tip
// the pass checked out (cfg.fixupIncrementBaseSHA, set only when the backend
// served fixup_policy_increment), that bare SHA is returned FIRST as the
// git_diff base_ref label, and resolveStageDiffBase measures against it.
//
// Fallback-safe by construction: anything that isn't a subsequent
// decomposition child or a parent fix-up — including a subsequent child whose
// remote-tracking ref is unexpectedly absent — returns cfg.checkBaseRef
// unchanged, preserving the prior behavior exactly.
func resolvePolicyBaseRef(ctx context.Context, cfg config, logSink io.Writer) string {
	if cfg.fixupIncrementBaseSHA != "" {
		_, _ = fmt.Fprintf(logSink,
			`{"event":"policy_base_decomposed_parent_fixup","stage_id":%q,"base_ref":%q,"cumulative_base_ref":%q}`+"\n",
			cfg.stageID, cfg.fixupIncrementBaseSHA, cfg.checkBaseRef)
		return cfg.fixupIncrementBaseSHA
	}
	if cfg.decomposedFromRunID == "" {
		return cfg.checkBaseRef
	}
	// Same slice-branch derivation the upload-phase routing uses (see the
	// branch-routing block). Under ADR-041 (#1141) each child owns a
	// sole-writer slice branch. A FRESH child's slice branch is absent on the
	// remote, so remoteBranchExists is false and this returns cfg.checkBaseRef
	// — the policy diff is bounded against base, correct for a slice cut fresh
	// from base. A RESUMED, amended or retried child's slice branch may already
	// exist (#3973): run()'s child-base block then checks that branch out,
	// whose explicit-refspec fetch writes refs/remotes/origin/<slice-branch>,
	// so remoteBranchExists is true here and the policy diff is bounded against
	// origin/<slice-branch> — the #765 increment base, re-enabled — while the
	// commit is cut from the pinned slice tip (cfg.pinnedBaseSHA).
	sharedBranch := childSliceBranch(cfg.decomposedFromRunID, runSliceIndex)
	repoDir := cfg.workingDir
	if repoDir == "" {
		repoDir = "."
	}
	if !remoteBranchExists(ctx, repoDir, sharedBranch) {
		// Slice branch not on the remote (a fresh child): HEAD == base, so
		// the policy base is cfg.checkBaseRef.
		return cfg.checkBaseRef
	}
	baseRef := "origin/" + sharedBranch
	_, _ = fmt.Fprintf(logSink,
		`{"event":"policy_base_decomposition_child","stage_id":%q,"shared_branch":%q,"base_ref":%q}`+"\n",
		cfg.stageID, sharedBranch, baseRef)
	return baseRef
}

// resolveDiffBaseRef anchors the staged-index diff to the run's fork point.
//
// ADR-043 rev 2 (#1294): convert the staged-index policy diff from a
// 2-dot comparison (staged index vs. the base-branch TIP) to a 3-dot one
// (staged index vs. the run's fork point) by diffing against the
// merge-base of baseRef and HEAD instead of the moving tip. Without this,
// a file the base branch added orthogonally AFTER the run branched is
// present in the tip's tree but absent from the run's index, so `git diff
// --cached <tip>` reports it as a phantom deletion (status D) that
// inflates the StagedFiles count gateevidence + the #1151
// scope-completeness gate read — reproducing #1290's 16-staged-vs-7-
// declared implement-review failure. merge-base is a purely LOCAL git
// operation (no forge API), so the gate stays provider-agnostic.
//
// FAIL-OPEN: if the merge-base cannot be resolved (unrelated histories,
// shallow clone, or a base ref not yet fetched locally) we log a
// degradation line and fall back to the original tip baseRef — today's
// exact behavior — never blocking the diff. The caller keeps baseRef as
// the human-meaningful label on the git_diff event; the returned ref is
// the commit-ish the staged index is actually measured against, so the
// name-status (Run), patch (RunPatch), and numstat are all 3-dot and
// internally consistent. Both git_diff emitters (computeAndEmitDiff and
// reemitScopedGitDiff) reach this through resolveStageDiffBase, which uses
// the stage's pinned base instead when it has one (#3973), so the two paths
// cannot drift apart — that drift was the #1801 phantom-deletion re-emit bug.
//
// RE-ANCHOR (#1975): before merge-basing against the LOCAL base ref, when a
// remote is configured, fetch the base branch's CURRENT tip from that remote
// and merge-base against THAT tip — matching what GitHub renders on the PR.
// When `main` advances remotely under a long-lived run and a fix-up folds that
// advance into the run branch, the LOCAL base ref still points near the run's
// original fork point, so merge-base(local-base, HEAD) resolves to that stale
// fork point and the staged diff folds in main's unrelated content (the
// run-98020210 79-vs-45 category-B failure #1932; the run-fc219396 phantom
// root-README review "scope drift"). Fetching the live tip first re-anchors the
// merge-base to the point of the folded-in advance, excluding it.
//
// The re-anchor is itself FAIL-OPEN and layered ABOVE the existing chain:
//   - remote UNCONFIGURED (bare local test repo, offline-by-design host): NOT a
//     degradation — a configured mode. No fetch is attempted, no
//     diff_base_refresh_degraded event is emitted, and the result + log are
//     byte-identical to prior behavior (this is what keeps every bare-repo test
//     green). It falls straight through to the local-ref merge-base below.
//   - remote configured but the re-anchor was ATTEMPTED and FAILED (fetch error,
//     or a fetched tip that shares no local history so merge-base(tip, HEAD)
//     is unresolvable): emit diff_base_refresh_degraded (a NEW event name,
//     distinct from merge_base_unresolved so tests asserting that event's
//     absence stay valid) and fall through to the same local-ref chain.
//
// The recorded base_sha (lineage/audit fork point) is untouched — only the
// commit-ish the diff is measured against re-anchors.
func resolveDiffBaseRef(ctx context.Context, baseRef, repoDir, stageID string, logSink io.Writer) string {
	if remoteConfigured(ctx, repoDir, gitops.DefaultRemote) {
		// Derive the branch name from baseRef: the standalone/fix-up shape is
		// the bare local branch name ("main"); the decomposition-child shape is
		// "origin/<shared-branch>" (from resolvePolicyBaseRef). TrimPrefix
		// handles both.
		branch := strings.TrimPrefix(baseRef, gitops.DefaultRemote+"/")
		// Ambient auth ("" token) — the #1951 degrade contract: a bare-repo /
		// offline host with no credential helper falls open here rather than
		// blocking the diff.
		currentTip, fetchErr := fetchDiffBaseTip(ctx, repoDir, gitops.DefaultRemote, branch, "")
		switch {
		case fetchErr != nil:
			_, _ = fmt.Fprintf(logSink,
				`{"event":"diff_base_refresh_degraded","stage_id":%q,"base_ref":%q,"detail":%q}`+"\n",
				stageID, baseRef, fmt.Sprintf("fetch base tip: %v", fetchErr))
		default:
			if mb, mbErr := (&gitdiff.Runner{}).MergeBase(ctx, currentTip, repoDir); mbErr != nil {
				_, _ = fmt.Fprintf(logSink,
					`{"event":"diff_base_refresh_degraded","stage_id":%q,"base_ref":%q,"detail":%q}`+"\n",
					stageID, baseRef, fmt.Sprintf("merge-base against fetched tip %s: %v", currentTip, mbErr))
			} else {
				_, _ = fmt.Fprintf(logSink,
					`{"event":"diff_base_reanchored","stage_id":%q,"base_ref":%q,"current_base_tip":%q,"merge_base":%q}`+"\n",
					stageID, baseRef, currentTip, mb)
				return mb
			}
		}
	}

	mb, mbErr := (&gitdiff.Runner{}).MergeBase(ctx, baseRef, repoDir)
	if mbErr != nil {
		_, _ = fmt.Fprintf(logSink,
			`{"event":"merge_base_unresolved","stage_id":%q,"base_ref":%q,"detail":%q}`+"\n",
			stageID, baseRef, mbErr.Error())
		return baseRef
	}
	return mb
}

// resolveStageDiffBase is the ONE diff-base entry point both git_diff emitters
// (computeAndEmitDiff and reemitScopedGitDiff) call, so the #1801 two-emitter
// drift cannot recur for the pinned base either (#3973).
//
// When the stage carries a base pin (cfg.pinnedBaseSHA, recorded by run()
// before the agent ran), the staged index is measured against
// merge-base(pin, HEAD) with NO fetch: the stage is judged against the base it
// started from, so a PR merged into the base mid-stage can neither re-anchor
// the diff nor change what the policy gate counts. HEAD descends from the pin,
// so the merge-base is the pin itself; baseRef stays the human-meaningful label
// on the git_diff event. One diff_base_pinned line records the result.
//
// FAIL-OPEN: if the merge-base against the pin cannot be resolved (the pin is
// not a commit in this repository), it logs diff_base_pin_unresolved and
// delegates to resolveDiffBaseRef — today's re-anchor chain — rather than
// blocking the diff. An UNPINNED stage (fix-ups, every advance / wave-base
// skip, the held-commit resume) delegates directly, so an ordinary or
// decomposed-child fix-up keeps the #1975 re-anchor byte-identically.
//
// A decomposed PARENT's fix-up (#4391) takes a FIRST arm: when run() recorded
// the consolidated tip the pass checked out (cfg.fixupIncrementBaseSHA), the
// staged index is measured against merge-base(tip, HEAD) with NO fetch — HEAD
// descends from the tip, so that is the tip itself — and one
// diff_base_fixup_increment line records it. On a merge-base error it logs
// diff_base_fixup_increment_unresolved naming BOTH the SHA and the cumulative
// base it falls back to, then delegates to resolveDiffBaseRef against
// cfg.checkBaseRef (NOT baseRef, which is the bare SHA here and would be
// fetched as a branch): the cumulative chain, today's behaviour, which fails
// toward enforcement rather than toward a smaller diff.
func resolveStageDiffBase(ctx context.Context, cfg config, baseRef, repoDir string, logSink io.Writer) string {
	if cfg.fixupIncrementBaseSHA != "" {
		mb, err := (&gitdiff.Runner{}).MergeBase(ctx, cfg.fixupIncrementBaseSHA, repoDir)
		if err != nil {
			cumulative := resolveDiffBaseRef(ctx, cfg.checkBaseRef, repoDir, cfg.stageID, logSink)
			_, _ = fmt.Fprintf(logSink,
				`{"event":"diff_base_fixup_increment_unresolved","stage_id":%q,"base_ref":%q,"base_sha":%q,"cumulative_base_ref":%q,"measured_against":%q,"detail":%q}`+"\n",
				cfg.stageID, baseRef, cfg.fixupIncrementBaseSHA, cfg.checkBaseRef, cumulative, err.Error())
			return cumulative
		}
		_, _ = fmt.Fprintf(logSink,
			`{"event":"diff_base_fixup_increment","stage_id":%q,"base_ref":%q,"base_sha":%q,"merge_base":%q}`+"\n",
			cfg.stageID, baseRef, cfg.fixupIncrementBaseSHA, mb)
		return mb
	}
	if cfg.pinnedBaseSHA == "" {
		return resolveDiffBaseRef(ctx, baseRef, repoDir, cfg.stageID, logSink)
	}
	mb, err := (&gitdiff.Runner{}).MergeBase(ctx, cfg.pinnedBaseSHA, repoDir)
	if err != nil {
		_, _ = fmt.Fprintf(logSink,
			`{"event":"diff_base_pin_unresolved","stage_id":%q,"base_ref":%q,"base_sha":%q,"detail":%q}`+"\n",
			cfg.stageID, baseRef, cfg.pinnedBaseSHA, err.Error())
		return resolveDiffBaseRef(ctx, baseRef, repoDir, cfg.stageID, logSink)
	}
	_, _ = fmt.Fprintf(logSink,
		`{"event":"diff_base_pinned","stage_id":%q,"base_ref":%q,"base_sha":%q,"merge_base":%q}`+"\n",
		cfg.stageID, baseRef, cfg.pinnedBaseSHA, mb)
	return mb
}

func computeAndEmitDiff(cfg config, logSink io.Writer) (constraint.Diff, []agent.Event, error) {
	repoDir := cfg.workingDir
	if repoDir == "" {
		repoDir = "."
	}

	// Resolve the effective policy-diff base ref once. For a subsequent
	// decomposition child this is origin/<shared-branch> so each child's
	// constraints bound its own increment, not the cumulative fan-out
	// (#765); for a decomposed parent's fix-up it is the bare consolidated
	// tip SHA the pass checked out (#4391); for everything else it is
	// cfg.checkBaseRef unchanged.
	baseRef := resolvePolicyBaseRef(context.Background(), cfg, logSink)

	// Anchor the diff to the run's fork point (3-dot) — the stage's pinned base
	// when it has one, else resolveDiffBaseRef (see resolveStageDiffBase).
	// baseRef stays the human-meaningful label on the git_diff event;
	// diffBaseRef is the commit-ish the staged index is actually measured
	// against.
	diffBaseRef := resolveStageDiffBase(context.Background(), cfg, baseRef, repoDir, logSink)

	var events []agent.Event

	if paths := scopePaths(cfg.scopeFiles); len(paths) > 0 {
		// Scope-bounded staging: same primitive CommitAndPush uses, so
		// the diff and the commit agree on which paths are in scope.
		drift, err := (&gitops.Pusher{}).StageScoped(context.Background(), repoDir, paths)
		if err != nil {
			return constraint.Diff{}, []agent.Event{{
				Kind: "policy_event",
				Payload: agent.MakePayload(map[string]string{
					"check": "diff", "outcome": "stage_failed",
					"error": err.Error(),
				}),
			}}, fmt.Errorf("computeAndEmitDiff: stage scoped: %w", err)
		}
		if len(drift) > 0 {
			driftJSON, _ := json.Marshal(drift)
			_, _ = fmt.Fprintf(logSink,
				`{"event":"scope_drift","stage_id":%q,"undeclared":%s}`+"\n",
				cfg.stageID, driftJSON)
			payload := map[string]any{
				"check":      "scope_drift",
				"outcome":    "excluded",
				"undeclared": drift,
			}
			// Per-path A/B categorization (#991) rides alongside the
			// `undeclared` list, which stays byte-for-byte unchanged for
			// its existing consumers. Best-effort: categorization is
			// advisory review evidence, never a gate — on error, log a
			// degradation line and emit the uncategorized payload.
			if categorized, cerr := categorizeDrift(context.Background(), repoDir, drift,
				cfg.decomposedFromRunID != ""); cerr != nil {
				_, _ = fmt.Fprintf(logSink,
					`{"event":"scope_drift_categorize_failed","stage_id":%q,"detail":%q}`+"\n",
					cfg.stageID, cerr.Error())
			} else {
				payload["undeclared_categorized"] = categorized
			}
			events = append(events, agent.Event{
				Kind:    "policy_event",
				Payload: agent.MakePayload(payload),
			})
		}
	} else {
		// Fallback: stage everything the agent touched. add -A respects
		// .gitignore, idempotent on a clean repo, and doesn't fail when
		// there's nothing to stage. A failure here means we can't
		// reliably compute the diff — surface as a stage_failed
		// policy_event same as a git diff failure.
		addCmd := gitops.NewCommand(context.Background(), gitops.CommandOptions{Dir: repoDir}, "add", "-A")
		if out, err := addCmd.CombinedOutput(); err != nil {
			return constraint.Diff{}, []agent.Event{{
				Kind: "policy_event",
				Payload: agent.MakePayload(map[string]string{
					"check": "diff", "outcome": "stage_failed",
					"error": fmt.Sprintf("git add -A: %v: %s", err, strings.TrimSpace(string(out))),
				}),
			}}, fmt.Errorf("computeAndEmitDiff: stage: %w", err)
		}
	}

	runner := &gitdiff.Runner{}
	d, err := runner.Run(context.Background(), diffBaseRef, repoDir)
	if err != nil {
		events = append(events, agent.Event{
			Kind:    "policy_event",
			Payload: agent.MakePayload(map[string]string{"check": "diff", "outcome": "diff_failed", "error": err.Error()}),
		})
		return constraint.Diff{}, events, fmt.Errorf("computeAndEmitDiff: %w", err)
	}

	// Capture the full unified-diff hunk text for content-level
	// implement-review (#585). This is additive trace payload; a
	// failure here degrades gracefully — we emit the git_diff event
	// WITHOUT a patch rather than failing the whole diff, because the
	// name-status list (d, above) is the load-bearing policy input and
	// is already in hand. The reviewer prompt falls back to its
	// file-list rendering when the patch is absent.
	patch, truncated, perr := runner.RunPatch(context.Background(), diffBaseRef, repoDir)
	if perr != nil {
		_, _ = fmt.Fprintf(logSink,
			`{"event":"git_diff_patch_failed","base_ref":%q,"detail":%q}`+"\n",
			diffBaseRef, perr.Error())
		patch, truncated = "", false
	}
	// Carry the SAME patch the git_diff event ships onto the returned
	// diff (#2660), so the in-line constraint evaluation enforceConstraints
	// runs later sees exactly the text the backend will re-evaluate. A
	// RunPatch failure already reset both to their empty values above,
	// which the comment-only detector refuses as patch_absent.
	d.Patch = patch
	d.PatchTruncated = truncated

	ins, dels := computeDiffNumstat(context.Background(), diffBaseRef, repoDir, logSink)
	events = append(events, makeGitDiffEventStats(baseRef, d, patch, truncated, ins, dels))
	return d, events, nil
}

// categorizeDrift partitions a scope_drift list into per-path A/B
// categories (#991) using gitops.UntrackedPaths — the same primitive
// the #818/#825 created-out-of-scope gate uses, so the evidence's
// category-B set and the gate's enforcement set agree by construction
// (StageScoped's leading reset leaves created drift untracked at this
// point). Untracked drift is category B (created out of scope); the
// remainder (tracked modify/delete) is category A (edit excluded from
// the commit). Disposition: A is always "excluded_from_commit"; B is
// "would_fail_loud" except for decomposed children, which are exempt
// from the created-out-of-scope gate (a child may legitimately create
// files a later child declares) and so get "excluded_from_commit".
func categorizeDrift(ctx context.Context, repoDir string, drift []string, decomposedChild bool) ([]driftPathEvidence, error) {
	created, err := untrackedPaths(ctx, repoDir, drift)
	if err != nil {
		return nil, err
	}
	createdSet := make(map[string]bool, len(created))
	for _, p := range created {
		createdSet[p] = true
	}
	out := make([]driftPathEvidence, 0, len(drift))
	for _, p := range drift {
		if createdSet[p] {
			disposition := "would_fail_loud"
			if decomposedChild {
				disposition = "excluded_from_commit"
			}
			out = append(out, driftPathEvidence{Path: p, Category: "B", Disposition: disposition})
			continue
		}
		out = append(out, driftPathEvidence{Path: p, Category: "A", Disposition: "excluded_from_commit"})
	}
	return out, nil
}

// reemitScopedGitDiff recomputes the scope-only git_diff from the reconciled
// committed tree, returning a single git_diff event to append AFTER
// computeAndEmitDiff's original. It fires on either of two staleness triggers:
// a verify-fix loop reinvoke that rewrote in-scope files (#870), or an
// operator-approved scope amendment folded into cfg.scopeFiles after the first
// git_diff was emitted (#1660). It mirrors computeAndEmitDiff's diff-producing
// core but deliberately does NOT re-emit the scope_drift / constraint
// policy_events: the pre-fold scope_drift snapshot and the constraint evaluation
// that already ran remain authoritative (the fold's own scope_amendments_folded
// policy_event is emitted by refreshScopeAmendments) — re-emitting only the
// git_diff keeps drift and policy accounting untouched while making the
// reconciled diff last-write-wins.
//
// Re-emit is best-effort: on any infra error (stage / name-status / nothing to
// re-stage) it logs a degradation line and returns nil. The original git_diff
// stays in the bundle as a graceful fallback, and the stage is never failed on a
// re-emit error — the load-bearing gate already passed inside the loop.
//
// Like computeAndEmitDiff, this anchors the reviewed diff to the run's fork
// point (3-dot) via resolveStageDiffBase — because ExtractDiff's last-write-wins
// invariant makes THIS re-emitted event the one the implement reviewer reads.
// The two emitters share the same merge-base helper so they cannot drift apart:
// the prior 2-dot re-emit reported a parallel mid-run merge to main as phantom
// deletions of the merged feature's files (#1801).
func reemitScopedGitDiff(cfg config, logSink io.Writer) []agent.Event {
	repoDir := cfg.workingDir
	if repoDir == "" {
		repoDir = "."
	}
	baseRef := resolvePolicyBaseRef(context.Background(), cfg, logSink)
	// diffBaseRef is what the diff is measured against (3-dot fork point);
	// baseRef stays the human-meaningful label on the git_diff event, exactly
	// as computeAndEmitDiff does, through the same resolveStageDiffBase.
	diffBaseRef := resolveStageDiffBase(context.Background(), cfg, baseRef, repoDir, logSink)

	// Re-stage the reconciled in-scope tree. The verify-fix loop's final
	// `git reset --soft` preserves the index, but re-staging is deterministic and
	// matches computeAndEmitDiff. Drift is discarded — already reported above.
	if paths := scopePaths(cfg.scopeFiles); len(paths) > 0 {
		if _, err := (&gitops.Pusher{}).StageScoped(context.Background(), repoDir, paths); err != nil {
			_, _ = fmt.Fprintf(logSink,
				`{"event":"git_diff_reemit_skipped","stage_id":%q,"detail":%q}`+"\n",
				cfg.stageID, fmt.Sprintf("stage scoped: %v", err))
			return nil
		}
	} else {
		addCmd := gitops.NewCommand(context.Background(), gitops.CommandOptions{Dir: repoDir}, "add", "-A")
		if out, err := addCmd.CombinedOutput(); err != nil {
			_, _ = fmt.Fprintf(logSink,
				`{"event":"git_diff_reemit_skipped","stage_id":%q,"detail":%q}`+"\n",
				cfg.stageID, fmt.Sprintf("git add -A: %v: %s", err, strings.TrimSpace(string(out))))
			return nil
		}
	}

	runner := &gitdiff.Runner{}
	d, err := runner.Run(context.Background(), diffBaseRef, repoDir)
	if err != nil {
		_, _ = fmt.Fprintf(logSink,
			`{"event":"git_diff_reemit_skipped","stage_id":%q,"detail":%q}`+"\n",
			cfg.stageID, fmt.Sprintf("name-status: %v", err))
		return nil
	}
	patch, truncated, perr := runner.RunPatch(context.Background(), diffBaseRef, repoDir)
	if perr != nil {
		_, _ = fmt.Fprintf(logSink,
			`{"event":"git_diff_patch_failed","base_ref":%q,"detail":%q}`+"\n",
			diffBaseRef, perr.Error())
		patch, truncated = "", false
	}
	ins, dels := computeDiffNumstat(context.Background(), diffBaseRef, repoDir, logSink)
	return []agent.Event{makeGitDiffEventStats(baseRef, d, patch, truncated, ins, dels)}
}

// enforceConstraints reads the constraints config and evaluates
// it against the pre-computed diff. Returns one or more policy_event
// events for the bundle plus a non-nil error iff any constraint
// was violated. The caller demotes the run to category-B on a
// non-nil error.
//
// On infra failures (config file read / parse error) we still
// demote to category-B because from the workflow author's
// perspective "the runner couldn't verify your constraints" is a
// constraint-stage failure, not an agent failure.
//
// The git_diff event is emitted by computeAndEmitDiff before this
// runs (see #247); this function returns only policy_event entries.
//
// stageType is the stage type the backend RESOLVED in the --fetch-prompt
// response, never cfg.stage (#3942): it alone decides whether the
// built-in agent_instruction_paths default applies
// (constraint.ApplyImplementDefaults), so how the stage was invoked cannot
// switch the default on or off. Empty stageType (a local replay without
// --fetch-prompt) applies no default; the backend gate stays authoritative.
func enforceConstraints(cfg config, stageType string, d constraint.Diff) ([]agent.Event, error) {
	raw, err := os.ReadFile(cfg.constraintsFile)
	if err != nil {
		return []agent.Event{{
			Kind:    "policy_event",
			Payload: agent.MakePayload(map[string]string{"check": "constraints", "outcome": "config_unreadable", "error": err.Error()}),
		}}, fmt.Errorf("constraints: read %s: %w", cfg.constraintsFile, err)
	}
	var c constraint.Constraints
	if err := json.Unmarshal(raw, &c); err != nil {
		return []agent.Event{{
			Kind:    "policy_event",
			Payload: agent.MakePayload(map[string]string{"check": "constraints", "outcome": "config_invalid", "error": err.Error()}),
		}}, fmt.Errorf("constraints: parse %s: %w", cfg.constraintsFile, err)
	}
	constraint.ApplyImplementDefaults(stageType, &c)

	violations := constraint.Evaluate(d, c)
	if len(violations) == 0 {
		return []agent.Event{
			{
				Kind: "policy_event",
				Payload: agent.MakePayload(map[string]any{
					"check":         "constraints",
					"outcome":       "valid",
					"files_checked": len(d.ChangedFiles),
				}),
			},
		}, nil
	}

	// One policy_event per violation keeps the bundle structured —
	// audit consumers can group / filter by Constraint without
	// parsing free-text.
	var evs []agent.Event
	var summary []string
	for _, v := range violations {
		evs = append(evs, agent.Event{
			Kind: "policy_event",
			Payload: agent.MakePayload(map[string]any{
				"check":      "constraints",
				"outcome":    "violation",
				"constraint": v.Constraint,
				"detail":     v.Detail,
				"files":      v.Files,
			}),
		})
		summary = append(summary, v.String())
	}
	return evs, fmt.Errorf("constraint violations: %s", strings.Join(summary, "; "))
}

// gitDiffFile mirrors constraint.ChangedFile but with json tags
// pinned for the bundle's wire format. The backend's reader
// decodes into the same shape.
//
// OldPath carries the rename/copy SOURCE path for R/C rows (#2398).
// Additive and `omitempty`: an ordinary row emits byte-identical JSON
// to before this field existed (no `old_path` key), so only bundles
// carrying a rename/copy change shape. The `old_path` json tag MUST
// stay identical to backend/internal/bundle/bundle.go's gitDiffEntry
// mirror — the runner↔backend wire contract.
type gitDiffFile struct {
	Path    string `json:"path"`
	Status  string `json:"status"`
	OldPath string `json:"old_path,omitempty"`
}

// gitDiffPayload is the body of a git_diff event in the bundle.
// `kind` lets a single bundle support multiple diff variants in
// the future (e.g. base-vs-head, stage-vs-stage); for v0 it's
// always "name_status" — the parsed `git diff --name-status`
// output.
//
// Patch carries the full unified-diff hunk text for content-level
// implement-review (#585). It is additive and `omitempty`: older
// bundles (and patch-compute failures) omit it, and the backend
// reader decodes the absence to an empty Patch. PatchTruncated marks
// a patch that hit the maxPatchBytes cap. The `patch` / `patch_truncated`
// json tags — and the per-file `old_path` tag on gitDiffFile — MUST stay
// identical to backend/internal/bundle/bundle.go's gitDiffPayload /
// gitDiffEntry mirror. This is the runner↔backend wire contract, not a
// JSON Schema, so the two sides agree field-by-field in lockstep.
//
// Insertions/Deletions carry the `git diff --cached --numstat <base>`
// totals (E22.X / #1137). They moved onto the wire because per-run
// worktree isolation relocates the run's commit off the operator
// checkout's HEAD, so the MCP server can no longer recompute the diff
// stats by shelling `git show --numstat HEAD` in working_dir — it reads
// them from this event instead. Additive and `omitempty`: older bundles
// omit them and decode to zero.
type gitDiffPayload struct {
	Kind           string        `json:"kind"`
	BaseRef        string        `json:"base_ref"`
	Files          []gitDiffFile `json:"files"`
	NumFiles       int           `json:"num_files"`
	Patch          string        `json:"patch,omitempty"`
	PatchTruncated bool          `json:"patch_truncated,omitempty"`
	Insertions     int           `json:"insertions,omitempty"`
	Deletions      int           `json:"deletions,omitempty"`
}

// makeGitDiffEvent converts a constraint.Diff into the bundle event
// the backend's policy re-evaluation reads. Kind is "git_diff";
// payload schema is gitDiffPayload (above). patch is the unified-diff
// hunk text (empty when capture failed); truncated marks a capped
// patch.
func makeGitDiffEvent(baseRef string, d constraint.Diff, patch string, truncated bool) agent.Event {
	return makeGitDiffEventStats(baseRef, d, patch, truncated, 0, 0)
}

// makeGitDiffEventStats is makeGitDiffEvent with the staged-diff numstat
// totals (#1137). The diff-producing paths (computeAndEmitDiff,
// reemitScopedGitDiff) carry the real insertion/deletion counts so the
// MCP server reports diff stats from the event rather than re-shelling
// git in the operator checkout — which per-run worktree isolation makes
// stale. The zero-arg makeGitDiffEvent shim is retained for synthetic
// events (gate-evidence tests) that don't compute numstat.
func makeGitDiffEventStats(baseRef string, d constraint.Diff, patch string, truncated bool, insertions, deletions int) agent.Event {
	files := make([]gitDiffFile, 0, len(d.ChangedFiles))
	for _, f := range d.ChangedFiles {
		files = append(files, gitDiffFile{Path: f.Path, Status: string(f.Status), OldPath: f.OldPath})
	}
	return agent.Event{
		Kind: "git_diff",
		Payload: agent.MakePayload(gitDiffPayload{
			Kind:           "name_status",
			BaseRef:        baseRef,
			Files:          files,
			NumFiles:       len(files),
			Patch:          patch,
			PatchTruncated: truncated,
			Insertions:     insertions,
			Deletions:      deletions,
		}),
	}
}

// computeDiffNumstat sums the insertion/deletion totals of the staged diff
// against baseRef via `git diff --cached --numstat <base>`, the same staged
// index the name-status and patch captures see. It rides onto the git_diff
// event so the MCP server can report diff stats without re-deriving them
// from the operator checkout's HEAD, which per-run worktree isolation no
// longer carries the run's commit (#1137). Best-effort: a git failure logs
// a degradation line and yields (0, 0) — the diff stats are advisory.
func computeDiffNumstat(ctx context.Context, baseRef, repoDir string, logSink io.Writer) (insertions, deletions int) {
	out, err := gitops.NewCommand(ctx, gitops.CommandOptions{}, "-C", repoDir, "diff", "--cached", "--numstat", baseRef).Output()
	if err != nil {
		_, _ = fmt.Fprintf(logSink,
			`{"event":"git_diff_numstat_failed","base_ref":%q,"detail":%q}`+"\n",
			baseRef, gitErr(err).Error())
		return 0, 0
	}
	return parseDiffNumstat(string(out))
}

// childPushFilesChanged computes a decomposed child's child-push
// files_changed_count against the pushed commit's OWN recorded base
// (capBaseSHA — the exact value shipped as base_sha in the SAME child_pushed
// report), NOT the workflow base-branch label baseRef. The base-branch label
// can advance past this slice's cut point (a sibling slice's consolidation
// lands new commits on it), so diffing the child's index against it counts the
// base's own orthogonal files as phantom deletions — the #1891 wrong-count
// symptom. capBaseSHA is the slice's cut point by construction, so the count is
// self-consistent with the reported base_sha. Falls back to baseRef only when
// capBaseSHA is empty (not expected on the push path).
//
// Best-effort: files_changed_count is advisory (not load-bearing for the stage
// transition), so a diff failure returns 0 and emits a
// child_push_files_changed_unavailable event naming the base used, so a wrong
// count is diagnosable rather than silently discarded.
func childPushFilesChanged(ctx context.Context, capBaseSHA, baseRef, repoDir, runID, stageID string, logSink io.Writer) int {
	diffBase := capBaseSHA
	if diffBase == "" {
		diffBase = baseRef
	}
	d, err := (&gitdiff.Runner{}).Run(ctx, diffBase, repoDir)
	if err != nil {
		_, _ = fmt.Fprintf(logSink,
			`{"event":"child_push_files_changed_unavailable","run_id":%q,"stage_id":%q,"base":%q,"detail":%q}`+"\n",
			runID, stageID, diffBase, err.Error())
		return 0
	}
	return len(d.ChangedFiles)
}

// parseDiffNumstat parses `git diff --numstat` output and sums insertions
// and deletions across all rows, skipping binary-file rows where either
// column is '-'. Mirrors the backend's parseNumstat shape
// (backend/cmd/fishhawk-mcp/run_stage.go) so the two sides agree on the
// stat semantics.
func parseDiffNumstat(output string) (insertions, deletions int) {
	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, "\t", 3)
		if len(parts) < 2 {
			continue
		}
		if parts[0] == "-" || parts[1] == "-" {
			continue // binary file — columns are not numeric
		}
		ins, err := strconv.Atoi(parts[0])
		if err != nil {
			continue
		}
		del, err := strconv.Atoi(parts[1])
		if err != nil {
			continue
		}
		insertions += ins
		deletions += del
	}
	return
}

// planSiblingKinds is the runner-side recognized set of additive standard_v1
// SIBLING artifact kinds a plan-typed stage may emit instead of a plan. It
// mirrors the backend's plan.ArtifactKindClarificationRequest (#1057) and
// plan.ArtifactKindGroomingReport (#2235), plus upkeep_report (E79.2 / #3726,
// whose backend ingest handler and upkeep_report_v1 schema land in #3921) and
// comms_report (E81.5 / #3775, whose backend ingest handler and
// comms_report_v1 schema land in #4015) — the
// runner module cannot import backend/internal/plan (runner/go.mod declares no
// backend dependency), so the set is a deliberate module-wall duplicate. A
// FURTHER sibling is one entry here plus the backend's own routing;
// TestDetectPlanSibling asserts the shipped per-kind behavior so the list
// cannot silently drift into a no-op.
//
// The runner does NOT validate a sibling: no sibling schema is embedded here
// (scripts/sync-schemas mirrors them into the backend only), so the backend
// validates on ingest and fails the stage category-B itself.
var planSiblingKinds = map[string]struct{}{
	"clarification_request": {},
	"grooming_report":       {},
	"upkeep_report":         {},
	"comms_report":          {},
}

// siblingKindOf peeks the top-level "kind" discriminator in data and returns
// the kind when it names a recognized plan sibling, or "" otherwise. A plan
// artifact carries no "kind" (it has plan_version), so a plan, an unrecognized
// kind, and malformed JSON all return "". Single source of the kind table for
// both detectPlanSibling and validatePlan.
func siblingKindOf(data []byte) string {
	var disc struct {
		Kind string `json:"kind"`
	}
	if err := json.Unmarshal(data, &disc); err != nil {
		return ""
	}
	if _, ok := planSiblingKinds[disc.Kind]; !ok {
		return ""
	}
	return disc.Kind
}

// detectPlanSibling peeks the plan-out file's top-level "kind" discriminator
// (#1057, generalized by #2833). A recognized sibling — clarification_request
// (the planner parked), grooming_report (a backlog-grooming propose stage),
// upkeep_report (an upkeep-scan propose stage, E79.2 / #3726) or comms_report
// (a user-report-scan propose stage, E81.5 / #3775) — is shipped as-is: the backend ingests it and either parks the stage or
// persists the artifact, so the runner must NOT validate it as a plan and must
// NOT let structured-output adoption overwrite it.
//
// Returns ("", false, zero Event) on every not-a-sibling path — read error,
// missing file, empty file, non-JSON body, absent kind (a standard_v1 plan),
// and an UNRECOGNIZED kind — so the caller falls through to validatePlan,
// where a genuinely-missing or malformed plan is demoted as before. On a hit
// it returns the detected kind plus a policy_event recording the detection in
// the trace bundle, with outcome set to the kind string (so the pre-existing
// clarification_request outcome assertions keep working unchanged, a
// grooming_report emits outcome=grooming_report, an upkeep_report emits
// outcome=upkeep_report and a comms_report emits outcome=comms_report).
func detectPlanSibling(path string) (string, bool, agent.Event) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", false, agent.Event{}
	}
	kind := siblingKindOf(data)
	if kind == "" {
		return "", false, agent.Event{}
	}
	return kind, true, agent.Event{
		Kind: "policy_event",
		Payload: agent.MakePayload(map[string]string{
			"check":   "plan_validation",
			"outcome": kind,
			"path":    path,
		}),
	}
}

// adoptStructuredOutput overwrites the plan-out file with the schema-guaranteed
// structured_output bytes captured from the agent's terminal result event
// (#1325), so the subsequent uploadPlan ships them and validatePlan runs against
// them. Returns a policy_event recording the adoption. On a write failure it
// returns an event noting the failure and leaves the agent-written file in
// place — the caller's validate path then runs against whatever the agent wrote
// (today's fallback), so a write fault degrades rather than failing the stage.
func adoptStructuredOutput(path string, out []byte) agent.Event {
	if err := os.WriteFile(path, out, 0o600); err != nil {
		return agent.Event{
			Kind: "policy_event",
			Payload: agent.MakePayload(map[string]string{
				"check": "plan_validation", "outcome": "structured_output_write_failed",
				"path": path, "error": err.Error(),
			}),
		}
	}
	return agent.Event{
		Kind: "policy_event",
		Payload: agent.MakePayload(map[string]string{
			"check": "plan_validation", "outcome": "structured_output_adopted", "path": path,
		}),
	}
}

// validatePlan reads the plan artifact at path and validates it
// against the standard_v1 schema. The first return is a policy_event
// suitable for the trace bundle: kind=policy_event, payload describes
// the validation outcome. The second return is non-nil ONLY on
// validation failure — it carries the reason for callers wiring up
// category-B failure handling per MVP_SPEC §6.
//
// Sibling gate (#2833), defense in depth: when the bytes are a recognized plan
// sibling (see planSiblingKinds), validatePlan returns a policy_event and a nil
// error WITHOUT running plan.TryCoerce and WITHOUT running plan.Validate. Both
// are standard_v1-shaped — TryCoerce REWRITES the file in place when it fires,
// so an ungated run against a grooming_report, upkeep_report or comms_report can corrupt an
// otherwise-valid report, and Validate would demote it to category-B. Sibling
// validation is the backend's job on ingest; the runner embeds no sibling
// schema. The
// precedence block in run() normally never reaches here for a sibling, so this
// gate covers any other caller (a local replay driven only by --plan-out).
func validatePlan(path string) (agent.Event, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return agent.Event{
			Kind:    "policy_event",
			Payload: agent.MakePayload(map[string]string{"check": "plan_validation", "outcome": "missing", "path": path, "error": err.Error()}),
		}, fmt.Errorf("plan: read %s: %w", path, err)
	}

	// Recognized-sibling gate (#2833). A clarification_request,
	// grooming_report, upkeep_report or comms_report is NOT a plan: skip both TryCoerce (which would rewrite
	// the file in place with standard_v1-shaped fixes) and plan.Validate
	// (which would demote a perfectly good sibling to category-B). The bytes
	// are left byte-identical for uploadPlan to ship; the backend validates
	// the sibling on ingest and owns the category-B transition itself.
	if kind := siblingKindOf(data); kind != "" {
		return agent.Event{
			Kind: "policy_event",
			Payload: agent.MakePayload(map[string]string{
				"check": "plan_validation", "outcome": kind, "path": path,
				"note": "sibling artifact — plan-schema validation deferred to backend ingest",
			}),
		}, nil
	}

	// Attempt structural coercion (#537) for the known string-elision
	// failure class — when the agent emits a bare string where the schema
	// requires an object at /generated_by, /scope/files[], or
	// /decomposition/sub_plans[]. TryCoerce returns the coerced bytes when
	// it could fix the plan; the file is rewritten so the subsequent
	// uploadPlan reads the corrected payload and the backend sees a clean
	// (already-validated) artifact. The backend's mirror coercion is a
	// belt-and-suspenders fallback for cases where this runner skips coercion
	// (older binary, future code path).
	coercedBytes, coercions, coerceErr := plan.TryCoerce(data, time.Now().UTC())
	if coerceErr == nil && len(coercions) > 0 {
		if err := os.WriteFile(path, coercedBytes, 0o600); err != nil {
			return agent.Event{
				Kind:    "policy_event",
				Payload: agent.MakePayload(map[string]string{"check": "plan_validation", "outcome": "coerce_write_failed", "path": path, "error": err.Error()}),
			}, fmt.Errorf("plan: write coerced %s: %w", path, err)
		}
		data = coercedBytes
	} else if coerceErr != nil && len(coercions) > 0 {
		// Partial coercion: some fields were fixed but the plan is still
		// invalid. Rewrite the file with the partially-fixed bytes so the
		// subsequent Validate reports the remaining violation rather than
		// the original error (which may name a field already coerced).
		if err := os.WriteFile(path, coercedBytes, 0o600); err != nil {
			return agent.Event{
				Kind:    "policy_event",
				Payload: agent.MakePayload(map[string]string{"check": "plan_validation", "outcome": "coerce_write_failed", "path": path, "error": err.Error()}),
			}, fmt.Errorf("plan: write coerced %s: %w", path, err)
		}
		data = coercedBytes
	}

	if vErr := plan.Validate(data); vErr != nil {
		invalidPayload := map[string]string{"check": "plan_validation", "outcome": "invalid", "path": path, "error": vErr.Error()}
		if len(coercions) > 0 {
			invalidPayload["coerced"] = fmt.Sprintf("%d field(s)", len(coercions))
		}
		return agent.Event{
			Kind:    "policy_event",
			Payload: agent.MakePayload(invalidPayload),
		}, vErr
	}

	outcomePayload := map[string]string{"check": "plan_validation", "outcome": "valid", "path": path}
	if len(coercions) > 0 {
		outcomePayload["coerced"] = fmt.Sprintf("%d field(s)", len(coercions))
	}
	return agent.Event{
		Kind:    "policy_event",
		Payload: agent.MakePayload(outcomePayload),
	}, nil
}

// runVerifyGate runs the --verify-cmd shell command as an in-band test
// gate after the agent exits cleanly. It captures combined output,
// emits a verify_run event, and returns a non-nil error when the command
// exits non-zero — the run() call site maps it through
// workingTreeGateFailureCategory: category-A for an ordinary red exit, or
// category C wrapping errVerifyGateTimedOut when the runner's own deadline
// killed the command before a verdict (#3383), in which case the output ends
// with verifyTimeoutTrailer and the verify_run event carries timed_out:true.
//
// The command runs via "sh -c <verifyCmd>" so the flag accepts any shell
// expression, and it is executed through the execBoundedHostArgvFn seam —
// the same Setpgid + process-group-SIGKILL + CombinedOutput + exit-mapping
// contract the committed-tree gates use (grandchildren such as go test
// subprocesses cannot keep the output pipe open and block CombinedOutput) —
// with the same sanitized, lint-cache-isolated env. It deliberately does NOT
// route through the isolation selection (runBoundedGateArgv): this gate runs
// the WORKING TREE on the host by design (plan and --no-pr stages have no
// committed scope-only tree to isolate).
func runVerifyGate(ctx context.Context, cfg config, _ io.Writer) (agent.Event, error) {
	timeout := cfg.verifyTimeout
	if timeout == 0 {
		timeout = 10 * time.Minute
	}
	// Strip runner credentials from the gate subprocess env (ADR-029 #650
	// item 4): the verify command runs agent-authored code, so it must not
	// see the installation token / API keys / MCP token.
	gateEnv := sanitizedGateEnv()
	// Isolate golangci-lint's analysis cache (content-keyed, but storing
	// absolute positions) per invocation so a concurrent local run's cached
	// lint results can't leak into this gate's output (#1796); host
	// `scripts/test lint` derives its own per-checkout cache (#5151). Degrade
	// to the shared cache on a temp-dir failure rather than inventing a gate
	// failure from plumbing.
	if lintCacheDir, err := os.MkdirTemp("", "fishhawk-lintcache-*"); err == nil {
		defer func() { _ = os.RemoveAll(lintCacheDir) }()
		gateEnv = withIsolatedLintCache(gateEnv, lintCacheDir)
	}
	// The operator's FISHHAWK_TEST_OVERLAP pin (#5819): this gate never
	// passes the isolation seam, so it pins the same value here.
	gateEnv = gateiso.WithTestOverlapEnv(gateEnv, gateIsolation.testOverlapValue())

	// #4023: the working-tree gate runs under the gate budget left in this
	// gate phase, exactly like the committed-tree chokepoint: a spent budget
	// times out without spawning, a smaller remainder clips the timeout, and
	// the exec is bracketed so its wall time is charged.
	const form = "working-tree"
	phases := stagePhasesFrom(ctx)
	runTimeout, clipped := phases.gateVerifyTimeout(timeout)
	if clipped && runTimeout <= 0 {
		output := gateBudgetTimeoutTrailer(cfg.verifyCmd, form, phases.gateBudgetTotal(), 0, 0, "")
		ev := verifyRunEventGateBudgetExhausted(cfg.verifyCmd, "", "", output, 0, 0, phases.gateBudgetTotal())
		return ev, fmt.Errorf("%w: %s", errVerifyGateTimedOut, gateTimedOutReason(ctx, cfg.verifyCmd, form, timeout, 1))
	}
	phases.startVerify()
	start := time.Now()
	output, exitCode, timedOut := execBoundedHostArgvFn(ctx, []string{"sh", "-c", cfg.verifyCmd}, "", gateEnv, runTimeout)
	phases.endVerify()
	if timedOut {
		elapsed := time.Since(start)
		var ev agent.Event
		if clipped {
			output += gateBudgetTimeoutTrailer(cfg.verifyCmd, form, phases.gateBudgetTotal(), runTimeout, elapsed, output)
			ev = verifyRunEventGateBudgetExhausted(cfg.verifyCmd, "", "", output, runTimeout, elapsed, phases.gateBudgetTotal())
		} else {
			output += verifyTimeoutTrailer(cfg.verifyCmd, form, timeout, elapsed, output)
			ev = verifyRunEventTimedOut(cfg.verifyCmd, "", "", output, timeout, elapsed)
		}
		return ev, fmt.Errorf("%w: %s", errVerifyGateTimedOut, gateTimedOutReason(ctx, cfg.verifyCmd, form, timeout, 1))
	}

	outcome := "passed"
	var gateErr error
	if exitCode != 0 {
		outcome = "failed"
		gateErr = fmt.Errorf("verify gate failed: %s exited %d", cfg.verifyCmd, exitCode)
	}

	ev := agent.Event{
		Kind: "verify_run",
		Payload: agent.MakePayload(map[string]any{
			"command":   cfg.verifyCmd,
			"exit_code": exitCode,
			"output":    output,
			"outcome":   outcome,
		}),
	}
	return ev, gateErr
}

// maxFixInvokeInfraRetries bounds the fix re-invocation against a transient
// agent-API/transport failure (#804). Its value is the MAXIMUM TOTAL number of
// invoker.Invoke attempts for the fix re-invocation WITHIN A SINGLE outer
// verify iteration — i.e. the first attempt plus up to (maxFixInvokeInfraRetries-1)
// in-place retries. The counter is local to one outer iteration and resets
// when the next iteration begins; that reset is intentional and does NOT make
// the total unbounded, because the outer loop is itself hard-bounded by
// verifyMaxIterations. The worst-case total fix-Invokes across an entire
// runVerifyFixLoop call is therefore O(verifyMaxIterations * maxFixInvokeInfraRetries)
// — finite. A transient blip here must not advance the outer iteration counter
// (the verify that consumed this iteration already ran and was counted), so a
// retry does not burn a fix-loop budget unit. Exhausting all attempts records
// verify_summary outcome=failed with the re-invoke error as detail and proceeds
// to the push non-blocking (verify_fix_reinvoke_exhausted, #3408) — the verify
// verdict WAS reached and was red; only the repair channel is gone — never
// category-A. A deterministic ErrPromptTooLarge (E2BIG) is not retried at all:
// the second in-place attempt would fail identically, so the loop breaks after
// the first.
const maxFixInvokeInfraRetries = 2

// pushFailureCategory maps a failed implement push to its MVP_SPEC §6 failure
// category. It is the extracted form of the classification chain the push call
// site used inline, with ONE addition: gitops.ErrVerifyInfraFailure (#2645) is
// checked FIRST and returns "C".
//
// That ordering is load-bearing, not cosmetic. errors.Is is disjunctive, so an
// error that wrapped BOTH the infra sentinel and a category-B sentinel would
// otherwise fall into the B chain and stay non-retryable — exactly the outcome
// this change exists to remove. Checking the infra sentinel first makes the
// category-C verdict survive such a wrap.
//
// Everything else (network, git, GitHub API) is category-C infra by default.
func pushFailureCategory(err error) string {
	if errors.Is(err, gitops.ErrVerifyInfraFailure) {
		return "C"
	}
	if errors.Is(err, upload.ErrPullRequestInvalid) ||
		errors.Is(err, gitops.ErrCommitWouldNotCompile) ||
		errors.Is(err, gitops.ErrCommittedTestsFailed) ||
		errors.Is(err, gitops.ErrCreatedOutOfScope) ||
		errors.Is(err, gitops.ErrBaseRebaseConflict) ||
		errors.Is(err, gitops.ErrCommitOutOfScope) ||
		errors.Is(err, gitops.ErrScopeFilesMissing) ||
		errors.Is(err, gitops.ErrBindingAssertionUnsatisfied) ||
		errors.Is(err, gitops.ErrPushedTreeNotVerified) ||
		errors.Is(err, gitops.ErrFixupWorkStranded) ||
		errors.Is(err, gitops.ErrFixupPushNotLanded) {
		return "B"
	}
	return "C"
}

// committedGateFailureCategory maps a runVerifyGateCommitted error to its
// MVP_SPEC §6 failure category for the single-shot call site (#802, #3449).
// gitops.ErrVerifyInfraFailure is checked FIRST — mirroring
// pushFailureCategory's disjunctive-errors.Is ordering rationale above, since
// an error wrapping both the infra sentinel and a category-B sentinel must
// still resolve to C — and covers BOTH shapes the infra sentinel wraps:
// errGateIsolationRefused (the gate never executed, ADR-063 / #2134) and the
// bare post-absorb persistent infra signature (#2645). Everything else
// (gitops.ErrCommittedTestsFailed, gitops.ErrPushedTreeNotVerified, and the
// fatal post-commit gitResetSoftHEAD1 error, which carries no sentinel) stays
// "B": a red tree or an unresolvable verified tree is an artifact defect, not
// an infrastructure condition, and does not self-retry. Deliberately NOT
// pushFailureCategory: that classifier's default arm is "C", which would
// silently flip the fatal-reset error's verdict.
func committedGateFailureCategory(err error) string {
	if errors.Is(err, gitops.ErrVerifyInfraFailure) {
		return "C"
	}
	return "B"
}

// isTestcontainersStartFlake reports whether a failed verify's output matches
// the testcontainers container-start-timeout signature (#972): under
// full-suite parallel load a developer-Mac Docker daemon intermittently times
// out starting a Postgres container, failing one unlucky package with
// "... wait until ready: mapped port: check target: retries: 9 ... context
// deadline exceeded" against docker.sock — load contention, not a code bug.
// Both committed-tree gates use this to re-run the verify ONCE in place
// (without invoking the fix agent and without consuming a fix iteration)
// before the normal failure path resumes.
//
// The matcher is deliberately conservative: it requires the generic
// "context deadline exceeded" AND at least one container-start marker, so an
// ordinary Go test failure that merely mentions a deadline never matches.
// Matching is on testcontainers-go error text and can drift across library
// upgrades; failure is safe in both directions (a missed match degrades to
// today's fail-the-stage behavior, a false positive costs exactly one extra
// verify run). The table test pins both verbatim #972 outputs.
func isTestcontainersStartFlake(output string) bool {
	if !strings.Contains(output, "context deadline exceeded") {
		return false
	}
	for _, marker := range []string{
		"/var/run/docker.sock",
		"%2Fvar%2Frun%2Fdocker.sock", // URL-escaped socket path inside the client's GET error
		"failed to start container",
		"mapped port",
		"wait until ready",
	} {
		if strings.Contains(output, marker) {
			return true
		}
	}
	return false
}

// testcontainersPortNotFoundRe matches testcontainers-go's
// DockerContainer.MappedPort port-not-found rendering (#2718): the library
// returns errdefs.ErrNotFound.WithMessage over a fmt.Sprintf that formats the
// requested nat.Port with the %q verb — `port "9000/tcp" not found` — at
// github.com/testcontainers/testcontainers-go@v0.43.0/docker.go:226.
//
// Requiring DIGITS, a slash and a lowercase protocol INSIDE the quotes is the
// conservatism knob: ordinary prose naming a non-numeric port, or an unquoted
// port mention, must not match.
//
// The leading `\b` makes `port` the literal WORD the doc claims, not an
// unbounded substring: without it `airport "9000/tcp" not found` — a plausible
// line in untrusted, diff-influenced verify output — classifies a category-B
// failure as retryable infrastructure. The boundary costs nothing on the real
// rendering, which is always preceded by a space, a colon or a line start.
var testcontainersPortNotFoundRe = regexp.MustCompile(`\bport "[0-9]+/[a-z]+" not found`)

// isTestcontainersPortFlake reports whether a failed verify's output carries
// that rendering. The class is DIFF-INDEPENDENT: the message is produced when
// `docker inspect` reports a RUNNING container with no host binding for the
// requested port — a daemon/host condition (port exhaustion, a daemon under
// litter pressure, a racing bind) that the tree under test cannot cause when
// the failing package lies outside the change's scope, which is exactly the
// observed shape on run 2187fa4c (a MinIO container in
// backend/internal/tracestore, a package that change never touched).
//
// Matching is on testcontainers-go error text and can drift across library
// upgrades; failure is safe in both directions exactly as isVerifyInfraFailure
// states — a rewording degrades to today's fail-the-stage behavior, and a false
// positive costs one extra verify run plus a retryable category. The table test
// pins the verbatim #2718 output.
func isTestcontainersPortFlake(output string) bool {
	return testcontainersPortNotFoundRe.MatchString(output)
}

// dockerDaemonUnavailableMarkers are the renderings the Docker client produces
// when the daemon is not reachable at all (#2718). The set is deliberately kept
// in spirit with the isDockerUnavailable helpers this repo already ships —
// backend/internal/tracestore/s3_test.go, backend/internal/postgres/postgres_test.go
// and backend/internal/pgtest/pgtest.go — which treat exactly these strings as
// "the host's Docker is not reachable", not "the code is wrong". Looser strings
// (a bare "error during connect", or the word "docker" alone) are deliberately
// EXCLUDED: they appear in ordinary test prose.
var dockerDaemonUnavailableMarkers = []string{
	"cannot connect to the docker daemon",
	"is the docker daemon running",
	"dial unix /var/run/docker.sock",
}

// isDockerDaemonUnavailable reports whether a failed verify's output carries a
// daemon-unreachable marker. Matching is case-insensitive (the daemon renders
// "Cannot connect to the Docker daemon…" capitalised).
func isDockerDaemonUnavailable(output string) bool {
	lowered := strings.ToLower(output)
	for _, marker := range dockerDaemonUnavailableMarkers {
		if strings.Contains(lowered, marker) {
			return true
		}
	}
	return false
}

// golangciLintLockSignature is golangci-lint's refusal to start while another
// process holds its global lock (#2645). Two concurrent local implement stages
// reaching their verify gate at the same time make the loser's lint leg abort
// with this line and a non-zero exit — contention between PROCESSES, which no
// property of the diff under test can cause. The string is pinned by the
// verbatim-occurrence row of TestIsVerifyInfraFailure; a golangci-lint upgrade
// that reworded it simply stops matching (see the failure-safety note below).
const golangciLintLockSignature = "parallel golangci-lint is running"

// isVerifyInfraFailure reports whether a failed verify's output carries a
// DIFF-INDEPENDENT infrastructure signature — one that cannot be caused by the
// tree under test, so it is safe to recognize even where no prior verification
// of that tree exists:
//
//   - the #972 testcontainers container-start timeout (isTestcontainersStartFlake);
//   - golangci-lint's global-lock contention (golangciLintLockSignature);
//   - testcontainers-go's port-not-found rendering (isTestcontainersPortFlake);
//   - a Docker daemon that is not reachable (isDockerDaemonUnavailable);
//   - a Go build-cache entry that vanished under the build
//     (isGoBuildCacheEntryVanished, #3901).
//
// The fifth was added by #3901: host build-cache maintenance (a `go clean
// -cache`) deleted an entry while run 26ede2f1's verify was reading it, and the
// resulting `could not load export data: … no such file or directory` was
// recorded as an agent failure (category A).
//
// The third and fourth were added by #2718, whose evidence is run 2187fa4c: a MinIO
// container in backend/internal/tracestore — a package outside that change's
// scope — failed with `connection string: port "9000/tcp" not found`, a
// signature that matched NEITHER recognised class (it carries no deadline text
// and is not a signal death), so the absorb never fired and a ~43-minute
// implement pass was discarded as category-B, recoverable only by re-running
// the agent from scratch.
//
// Both committed-tree gates use this to re-run the verify ONCE in place
// (without invoking the fix agent and without consuming a fix iteration), and
// the single-shot gate classifies a still-failing infra output as
// gitops.ErrVerifyInfraFailure (category-C) rather than a category-B test
// failure.
//
// It deliberately does NOT include the signal-death rule: see
// isReverifyInfraFailure, which admits it only where the change's own
// contribution is known to have already verified.
//
// Failure is safe in both directions. A missed match degrades to today's
// fail-the-stage behavior. A false positive costs at most one extra verify run
// plus a RETRYABLE instead of parked category — it can never turn a red tree
// green, because a push proceeds only on an explicit "passed" verify outcome
// and a retry re-runs the same command.
//
// RESIDUAL — the input is UNTRUSTED. Verify output is influenced by the diff
// under test: a test the agent authored can print arbitrary text, including
// the literal lint-lock line, a `signal: <name>` rendering or a
// `<2hex>/<64hex>-[ad]: no such file or directory` cache-entry rendering inside a
// log message. A diff that embeds an infra signature in its failing output steers
// its own genuine category-B failure to category-C, converting a terminal park
// into a retry loop. That is deliberately accepted here because the failure
// safety above bounds it to retry CHURN and delayed parking: the push decision
// reads the verify OUTCOME, never this classifier, so origin is still touched
// only on an explicit "passed", and each retry re-runs the same command and
// re-fails. It is NOT a verified-tree bypass. A stage that keeps returning
// category-C on a signature its own output produces should be inspected, not
// retried indefinitely.
//
// #2718 adds ONE concrete instance of that residual, named here rather than
// left abstract: backend/internal/pgtest/pgtest_test.go's own table fixtures
// carry the daemon-unavailable marker strings AS DATA, so a genuine failure in
// that package prints a marker in its `--- FAIL:` output and steers itself to
// category-C. That is a real loss of parking precision for one package, and it
// is accepted under the identical bound — retry churn and delayed parking,
// never a verified-tree bypass. A recurring category-C on that package should
// be read as a self-produced signature, not a host problem. The corpus pins it
// expecting-true (TestIsDockerDaemonUnavailable's pgtest-fixture row) so a
// later narrowing reddens that row instead of letting doc and behavior drift.
func isVerifyInfraFailure(output string) bool {
	return isTestcontainersStartFlake(output) ||
		strings.Contains(output, golangciLintLockSignature) ||
		isTestcontainersPortFlake(output) ||
		isDockerDaemonUnavailable(output) ||
		isGoBuildCacheEntryVanished(output)
}

// signalDeathSignatures are the `signal: <name>` renderings os/exec produces
// for a child killed by a signal (os.ProcessState.String → "signal: " +
// syscall.Signal.String()). Matching the full two-token form — never the bare
// word "signal" — keeps ordinary test prose that merely mentions signals from
// matching.
var signalDeathSignatures = []string{
	"signal: segmentation fault",
	"signal: bus error",
	"signal: abort trap", // darwin rendering of SIGABRT
	"signal: aborted",    // linux rendering of SIGABRT
	"signal: illegal instruction",
	"signal: floating point exception",
	"signal: killed",
	"signal: terminated",
	"signal: hangup",
}

// isSignalDeath reports whether a failed verify's output carries a
// `signal: <name>` rendering — the command died on a signal rather than
// exiting with a test verdict.
func isSignalDeath(output string) bool {
	for _, sig := range signalDeathSignatures {
		if strings.Contains(output, sig) {
			return true
		}
	}
	return false
}

// treeDeltaPaths extracts the repo-relative paths from `git diff-tree -r
// --name-status` records (gitDiffTreeNameStatus): a TAB-separated status field
// followed by one path, or TWO paths for a rename/copy (`R100 old new`). Every
// path field is returned — a rename's OLD path matters as much as its new one
// when deciding whether the change's own files moved between the two trees.
// A record with no TAB is returned verbatim, so a shape this parser does not
// understand is compared rather than dropped.
func treeDeltaPaths(treeDelta []string) []string {
	var paths []string
	for _, rec := range treeDelta {
		fields := strings.Split(rec, "\t")
		if len(fields) < 2 {
			paths = append(paths, strings.TrimSpace(rec))
			continue
		}
		for _, p := range fields[1:] {
			if p = strings.TrimSpace(p); p != "" {
				paths = append(paths, p)
			}
		}
	}
	return paths
}

// reverifySignalRuleAdmissible decides whether the pre-push strict re-verify
// may treat a signal death as infrastructure (#2645 operator condition 1).
//
// The condition asked for the signal rule to fire ONLY where the SAME tree
// already verified. That literal precondition is UNSATISFIABLE at this site by
// construction: the strict re-verify runs only when the gate-verified tree and
// the real committed tree DIFFER (equal trees short-circuit on
// verified_tree_match), so the tree being re-verified is never the tree that
// passed. Taking the condition at its word would mean dropping the signal rule
// entirely — and with it the segfault occurrence the issue reports.
//
// So this is the strongest evidence the site actually carries, and the rule is
// admitted only when ALL of it holds:
//
//   - the gate recorded a PASSING outcome for this change (the caller only
//     reaches the re-verify with a non-empty verifiedTreeSHA);
//   - the verified-tree → committed-tree delta RESOLVED (a fail-open
//     diff-tree error leaves it unknown, and unknown is not evidence);
//   - the delta is non-empty (the trees differ, so an empty delta is an
//     anomaly, not a proof of sameness);
//   - and NO path in that delta is one of the change's declared scope files.
//
// The last conjunct is what carries the claim: every differing path came from
// the advanced base, so the change's own contribution is byte-identical to the
// content that already ran this verify command to completion. A diff that
// hangs into a supervisor kill, OOMs, or crashes a subprocess it changed would
// have done so at the gate.
//
// RESIDUAL, and it is real: this bounds the CHANGE as the cause, not the new
// BASE or its interaction with the change. The re-verified tree contains base
// content the gate never saw, so "signal: killed" / "signal: terminated" can
// still be rendered when a supervisor kills a verify that the merged base — or
// the base combined with this change — made genuinely slow or hung. The
// classification stays failure-safe (the push still requires an explicit
// "passed" outcome and a retry re-runs the same command, so a red tree can
// never go green), but an operator seeing a stage go category-C REPEATEDLY on
// this signature should inspect the change and the freshly merged base for a
// hang or a memory blow-up rather than blame the host.
func reverifySignalRuleAdmissible(treeDelta []string, deltaResolved bool, scopeFiles []string) bool {
	if !deltaResolved || len(treeDelta) == 0 {
		return false
	}
	scope := make(map[string]struct{}, len(scopeFiles))
	for _, f := range scopeFiles {
		scope[f] = struct{}{}
	}
	for _, p := range treeDeltaPaths(treeDelta) {
		if _, ok := scope[p]; ok {
			return false
		}
	}
	return true
}

// isReverifyInfraFailure is the PRE-PUSH strict re-verify's matcher: the
// diff-independent signatures above, PLUS — only when signalRuleAdmissible
// (see reverifySignalRuleAdmissible) — a command that died on a signal rather
// than exiting with a test verdict.
//
// The signal rule reaches no other call site. At a committed-tree gate there
// is no prior pass of the change's content at all, so a signal death does NOT
// support the infrastructure claim: a diff can hang until a supervisor kills
// it, explode memory into an OOM kill, or crash a subprocess it changed. Those
// gates keep today's classification (isVerifyInfraFailure only).
func isReverifyInfraFailure(output string, signalRuleAdmissible bool) bool {
	if isVerifyInfraFailure(output) {
		return true
	}
	return signalRuleAdmissible && isSignalDeath(output)
}

// verifyFailureExcerpt returns a short, byte-capped tail of a failed verify's
// output for the LEAD-IN of a failure message (#2645 AC3). The operator-facing
// text must name the failing command and what it actually printed BEFORE the
// tree-mismatch and scope-drift accounting; the full output is still appended
// to the error unabridged.
func verifyFailureExcerpt(out string) string {
	const maxExcerptBytes = 512
	const maxExcerptLines = 4
	var lines []string
	for _, line := range strings.Split(out, "\n") {
		if strings.TrimSpace(line) != "" {
			lines = append(lines, strings.TrimRight(line, "\r"))
		}
	}
	if len(lines) == 0 {
		return "(no output)"
	}
	if len(lines) > maxExcerptLines {
		lines = lines[len(lines)-maxExcerptLines:]
	}
	excerpt := strings.Join(lines, " | ")
	if len(excerpt) > maxExcerptBytes {
		excerpt = "..." + excerpt[len(excerpt)-maxExcerptBytes:]
	}
	return excerpt
}

// runVerifyFixLoop is the committed-tree verify-fix loop (#651). It runs
// ONLY on the implement push path with executor.verify.max_iterations > 0
// (the caller gates that). Per iteration it:
//
//  1. stages the scope-only files (StageScoped, #581) and makes a THROWAWAY
//     local commit to materialize a committed-HEAD SHA;
//
//  2. runs the verify command against that committed SHA in an isolated git
//     worktree (runVerifyCommittedTree) — NOT the dirty working tree, so a
//     drift-excluded test failure surfaces here exactly as it would in CI.
//     Since #3315 this is the SCOPED form whenever the stage's Go scope files
//     yield a package set (verifyScopePackages) AND the pre-pass applies: a
//     fast pre-pass restricted to the touched packages, which is what makes
//     iterations 2..N of a long fix loop cheap. It is NOT the authority — 2b
//     is. Since #5693 the pre-pass is skipped on the FIRST iteration under the
//     auto default (executor.verify.scoped_prepass, #6000, else its deprecated
//     FISHHAWK_GATE_SCOPED_PREPASS fallback; scopedPrepassApplies: until a
//     fix agent re-invoke has run, every in-place re-run included): that
//     iteration runs the FULL form ONCE, as the deciding verify carrying the
//     fresh #4229 absorb nonce, and 2b is skipped. always restores the pre-pass
//     on every iteration; never skips it on every iteration;
//
//     2b. on a SCOPED pass, immediately re-verifies the SAME committed SHA with
//     the FULL form and adopts its outcome and output. A passing iteration
//     therefore ends on a complete verify, the #960 verified tree is the FULL
//     form's, and a break in a package the scope did not name cannot slip
//     past the gate — the one exception is step 7's outside-only absorb
//     (#4229). An EMPTY package set skips the pre-pass and runs the full
//     form exactly once, as before #3315 (no absorb nonce; since #5825 it
//     carries a patch-coverage nonce only);
//
//  3. on PASS: undoes the throwaway commit (git reset --soft HEAD~1, which
//     leaves the converged working-tree edits + index intact) so the real
//     CommitAndPush in openPRAndShipArtifact makes the single push commit;
//
//  4. on FAIL with budget remaining: undoes the throwaway commit, then
//     re-invokes the agent in-place with a fix prompt embedding the captured
//     verify output. The next iteration RE-FOLDS approved amendments
//     (refoldScopeAmendmentsMidLoop, #3434 — an approval that landed DURING
//     the fix invocation enters cfg.scopeFiles and the scoped-verify package
//     set) then re-commits scope-only onto the SAME base — one converged
//     commit, never a stack of fix commits on a bad base;
//
//  5. on FAIL with the budget exhausted (iter == max_iterations): undoes the
//     throwaway commit and demotes res to category-A. This is TERMINAL — the
//     loop is outside the ADR-023 self-retry for{} loop, so it can never call
//     RetryStage (DECISION c2, non-compounding).
//
//  6. a NO-OP fix iteration (#4036) — a fix agent returned and the scope-only
//     tree is byte-identical to the last FAILED one — whose failure lies
//     entirely outside the change's packages is the once-per-stage FLAKE
//     RE-RUN: a pass is recorded as such (verify_flake_rerun + a
//     verify_summary detail), a reproduced outside failure is category C
//     (verify_failure_outside_change), and a failure inside the change refunds
//     the iteration. Helpers and the relation rules live in verifyfailures.go.
//
//  7. OUTSIDE-ONLY FLAKE ABSORPTION at exhaustion (#4229, ruling (b)): when the
//     deciding verify is a full form — the (c2) re-verify or the #5693 direct
//     first-iteration full verify — and every failing package lies
//     outside the change (plan scope AND scripts/test's attested changed
//     dirs), the attest — gated by that full form's fresh nonce — reports passing
//     patch coverage and TEST-class module failures, and no absorbed test or
//     package failed earlier in this pass, the iteration is repeated ONCE
//     (`iter--; continue`, once per runner pass): re-stage, re-commit, refuse
//     unless the tree is identical, then ONE scoped verify of the outside
//     packages. An exact "passed" from an executed gate makes that tree the
//     verified tree and emits verify_flake_absorbed; anything else is
//     refused and the stage ends with today's terminal failure byte-for-byte
//     (the re-run is not counted in attempts). Every refusal of a candidate
//     emits verify_flake_absorb_refused. Helpers live in verifyabsorb.go.
//
//  8. SLICE GATE (#5498): on a decomposition child's non-fix-up implement
//     stage, an iteration that planSliceGate admits runs ONE verify under a
//     call-local hook ctx that narrows it to the slice's reverse-import reach
//     (or widens it to full); (c2) is skipped and that verify decides. Its
//     fresh absorb nonce is the deciding nonce only when the hook widened. One
//     reach state per loop caches by (tree, scope) so in-place re-runs reuse
//     it, and the auto-format absorb carries it once. Ineligible iterations
//     keep steps 2-7 byte-for-byte. Wiring: slicegatehook.go.
//
// Failure handling splits on WHERE HEAD is when the failing op runs, symmetric
// with runVerifyGateCommitted (#816):
//
//   - A PRE-verify git plumbing error (StageScoped / commitVerifyWIP /
//     rev-parse) reaches no verdict, so it FAILS CLOSED (#5172): it logs
//     verify_fix_skipped, records outcome=skipped and demotes the stage to
//     category C (res.OK=false, a verifyGateSkippedLead reason naming the
//     step, nil return), the same as a refused / unavailable / timed-out
//     gate. There is no in-place re-run. A commit that produced nothing is
//     NOT a failure: the nothing-staged no-op still passes.
//   - A fix RE-INVOKE that fails after every in-place attempt (#804, #3408) is
//     also non-blocking (verify_fix_reinvoke_exhausted, nil return) — but the
//     verify verdict on the committed tree WAS reached and was red, so the
//     summary records outcome=failed with the re-invoke error as detail, not
//     the indeterminate "skipped" the pre-commit path uses. The implement
//     review then reads an authoritative failed outcome.
//   - A POST-commit gitResetSoftHEAD1 failure is FATAL, not a skip. Once the
//     throwaway commit is materialized, a failed undo leaves HEAD on the
//     throwaway commit, so openPRAndShipArtifact's real CommitAndPush would
//     stack on top and push the bot-identity, --no-verify WIP commit into the
//     PR. Return it as a hard error so the stage fails loudly (category-B at the
//     call site) instead of silently shipping a throwaway commit.
//
// Every fix re-invocation's Result.Events are appended to res.Events and its
// token usage folded into res, so a multi-iteration run produces a complete
// audit trace and an honest cost (every other invoker.Invoke site replaces
// res wholesale; here append is the correct handling). A verify_summary event
// is appended once the loop settles, carrying the verdict + iteration count.
// runVerifyFixLoop returns reinvoked=true when it performed at least one agent
// fix re-invocation (#870). The caller uses that signal to re-emit a fresh
// scope-only git_diff event after the loop, so the implement review and policy
// re-eval evaluate the reconciled committed tree rather than the pre-reconcile
// diff computeAndEmitDiff emitted before the loop ran.
//
// On the passing iteration it also returns the verified tree object hash
// (#960), captured before the reset, for the pre-push VerifyCommit invariant.
// A passing verify whose tree cannot be resolved FAILS CLOSED
// (ErrPushedTreeNotVerified, hard error → category-B at the call site) — an
// empty tree would silently disable the invariant. A fix re-invoke stopped at
// the scope-amendment wait-poll bound (#5412) returns an error wrapping
// agent.ErrAmendmentWaitExpired with res already failed category C; the call
// site keeps C and withholds reverify. Empty is returned only on
// the no-verdict paths: nothing-staged pass, failure, and exhaustion.
//
// cfg is a POINTER (#3434): the mid-loop re-fold writes approved amendment
// paths into cfg.scopeFiles, and every post-loop consumer in run()
// (CommitAndPush.ScopeFiles, gateScopeFiles/MissingScopeFiles,
// reemitScopedGitDiff, the unused-grant check) must see that same folded set
// — otherwise the real push would commit a NARROWER tree than the one the
// loop verified and gitops.VerifyCommit would fail closed
// (ErrPushedTreeNotVerified). client + mcpToken are the fold's fetch seam; a
// nil client or empty token makes the re-fold a guaranteed no-op.
func runVerifyFixLoop(ctx context.Context, cfg *config, client uploadClient, mcpToken string, invoker agent.Invoker, baseInv agent.Invocation, res *agent.Result, logSink io.Writer) (bool, string, error) {
	invoker = &stageInvoker{Invoker: invoker, cfg: cfg}
	repoDir := cfg.workingDir
	if repoDir == "" {
		repoDir = "."
	}
	timeout := cfg.verifyTimeout
	if timeout == 0 {
		timeout = 10 * time.Minute
	}

	// Derive the scope path set and the scoped-verify package set (#3315)
	// from cfg.scopeFiles. A non-empty package set makes every iteration the
	// pre-pass applies to (scopedPrepassApplies, #5693: under auto, a verify-fix
	// iteration only) verify the touched packages first; the iteration that
	// passes then re-verifies the same committed SHA with the FULL form before
	// the loop may report success. An iteration the pre-pass skips runs the
	// full form once, as the deciding verify. An EMPTY set (no Go scope files, or an undecodable
	// path) skips the pre-pass entirely, so a non-Go change pays exactly ONE
	// full verify per iteration — what it paid before #3315.
	//
	// Resolved once before the loop and AGAIN after every mid-loop re-fold
	// that grew cfg.scopeFiles (#3434), so iteration N+1's StageScoped and
	// scoped pre-pass include a path the operator approved during iteration
	// N's fix invocation. verify_scope_resolved is logged on the first
	// resolution and whenever the package set changes.
	var (
		scopeFiles []string
		scopePkgs  []string
	)
	resolveScope := func(first bool) {
		scopeFiles = scopePaths(cfg.scopeFiles)
		pkgs := verifyScopePackages(scopeFiles)
		changed := first || strings.Join(pkgs, ",") != strings.Join(scopePkgs, ",")
		scopePkgs = pkgs
		if changed {
			_, _ = fmt.Fprintf(logSink,
				`{"event":"verify_scope_resolved","run_id":%q,"stage_id":%q,"packages":%q,"form":%q}`+"\n",
				cfg.runID, cfg.stageID, strings.Join(scopePkgs, ","), verifyFormName(scopePkgs))
		}
	}
	resolveScope(true)

	// Host-load preflight (#3663). Sampled immediately before EACH committed-tree
	// verify below; only the LAST sample is retained, so the classification at
	// the ladder tail judges the deciding verify's host conditions.
	hostProbe := newHostLoadProbe(*cfg, logSink)

	// Slice gate (#5498): a decomposition child's NON-fix-up implement gate
	// runs ONE hooked verify over the slice's reverse-import reach instead of
	// the scoped pre-pass plus the (c2) full re-verify. sliceGateApplies is
	// decided once; ONE reach state lives for the loop so an in-place re-run
	// on an identical committed tree reuses its result (the tree-keyed cache).
	sliceApplies := sliceGateApplies("implement", cfg.decomposedFromRunID, cfg.fixup)
	var (
		sliceReach   *sliceGateReach
		sliceLast    sliceGateDecision // the last gate decision, for verify_summary
		sliceDecided bool
	)
	if sliceApplies {
		sliceReach = newSliceGateReach(scopeFiles, sliceGateInert(*cfg))
	}

	// amendWaitErr is non-nil when a fix re-invoke hit the sanctioned
	// scope-amendment wait-poll bound (#5412, approval condition 4): never
	// retried, and the stage fails category C with nothing pushed (a re-invoke
	// never parks).
	var amendWaitErr error
	var (
		passed          bool
		reinvoked       bool
		attempts        int
		lastOutput      string
		verifiedTreeSHA string // set only on a passing iteration's real verify (#960)
		lastIterErr     error  // non-nil only on a PRE-verify plumbing failure → category C (outcome=skipped, #5172)
		reinvokeErr     error  // non-nil when every fix re-invoke attempt failed → non-blocking, outcome=failed (#3408)
		fatalErr        error  // non-nil on a POST-commit reset failure (#816) or a passed-but-unresolvable verified tree (#960) → hard abort
		refused         bool   // a gate-isolation refusal (ADR-063 / #2134) → category C, no fix re-invoke
		unavailable     bool   // a host-caused container pre-exec failure (#3448) → category C, no fix re-invoke
		timedOut        bool   // the runner's own deadline killed the LAST verify (#3383) → category C, no absorb, no fix re-invoke
		oomKilled       bool   // the runtime attested the LAST verify's gate container was OOM-killed (#5807, ADR-102 A2) → category C, no re-run, no fix re-invoke
		form            string // the verify form of the deciding (last) verify run: scoped, or full after the (c2) re-verify or a #5693 direct full verify
		flakeRetried    bool   // once-per-stage testcontainers infra-flake absorb (#972) already spent
		autoformatted   bool   // once-per-stage gofmt/goimports auto-format absorb (#3316) already spent
		lockContended   bool   // the LAST verify exited 73 (gateLockRefused) and no re-run remains (#3948, #4022) → category C, no fix re-invoke
		lockState       verifyLockContention
		tempFailed      bool // the LAST verify exited 75 (gateTempFail) and no re-run remains (#4022) → category C, no fix re-invoke
		tempFailState   verifyTempFail
		gateSkipped     bool   // the LAST verify never ran the command (outcome skipped) after its one re-run (#3983) → category C
		gateSkipDetail  string // the runner-authored cause of that skip
		skipRerunSpent  bool   // the once-per-stage skipped-gate re-run was already admitted

		// No-op fix detection + once-per-stage flake re-run (#4036).
		failedTree       string         // scope-only tree of the last FAILED verify the fix agent was re-invoked on
		failedOutput     string         // the verify output that fix agent was given
		fixedSinceVerify bool           // a SUCCESSFUL fix re-invoke ran since the last verify (absorb / lock re-runs never set it)
		flakeRerunSpent  bool           // the once-per-stage flake re-run was already admitted
		flakeRerun       bool           // the CURRENT iteration is the admitted flake re-run (kept across an absorb's in-place repeat)
		flakePassed      bool           // the flake re-run passed: the earlier failure did not reproduce
		flakeFailures    verifyFailures // the failure the no-op fix agent was given (the flaky test on a pass)
		outsideChange    bool           // the flake re-run reproduced a failure entirely outside the change → category C
		outsideFailures  verifyFailures // the reproduced failure, for the category-C reason

		// Outside-only flake absorption at exhaustion (#4229, verifyabsorb.go).
		decidingNonce    string           // the absorb nonce injected into the deciding full verify — (c2), or the #5693 direct first-iteration full form; "" for any other verify
		failureHistory   []verifyFailures // every FAILED verify of this pass, for the recurred refusal
		flakeAbsorbSpent bool             // the once-per-pass absorb was already admitted
		absorbPending    *flakeAbsorbPlan // the admitted absorb the NEXT iteration re-runs, scoped
		absorbed         *flakeAbsorbPlan // the absorb whose scoped re-run passed
		absorbRefusal    string           // why a candidate absorb was refused

		// Nonce-bound patch-coverage attest (#5825, verifypatchcov.go). Kept
		// SEPARATE from decidingNonce so absorb eligibility is unchanged: the
		// empty-package-set full form carries a patch-coverage nonce while its
		// decidingNonce stays "".
		patchcovNonce string                   // the nonce injected into this iteration's deciding full-form verify; "" for any other
		patchcov      patchCoverageAttestation // the attestation selected on the passing settle
	)
	// A fresh loop records nothing until a pass settles it (zero ships skipped).
	cfg.verifiedPatchCoverage = patchCoverageAttestation{}

	// refuseAbsorb settles a refused absorb re-run back onto the failed full
	// verify it was admitted for: lastOutput and form are restored and nothing
	// else is set, so the stage ends with today's terminal failure
	// byte-for-byte (the re-run is never counted in attempts).
	refuseAbsorb := func(p *flakeAbsorbPlan, iteration int, reason string) {
		lastOutput = p.output
		form = verifyFormFull
		absorbRefusal = reason
		res.Events = append(res.Events, logVerifyFlakeAbsorbRefused(logSink, *cfg, iteration, reason, parseVerifyFailures(p.output)))
	}

	for iter := 0; iter <= cfg.verifyMaxIterations; iter++ {
		// An admitted absorb (step 7) re-runs THIS iteration once, scoped.
		// Every plumbing failure on it is a refusal, never a skip or a pass.
		absorbing := absorbPending
		absorbPending = nil
		if absorbing != nil && flakeAbsorbBeforeRerunFn != nil {
			flakeAbsorbBeforeRerunFn()
		}

		// (a) Stage scope-only and make a throwaway commit so the verify
		// command sees the drift-excluded committed tree, not the working tree.
		if _, err := verifyGateStageScopedFn(ctx, repoDir, scopeFiles); err != nil {
			if absorbing != nil {
				refuseAbsorb(absorbing, iter+1, absorbRefusedRerunNotExecuted)
				break
			}
			lastIterErr = fmt.Errorf("verify-fix: stage scoped: %w", err)
			break
		}
		committed, err := verifyGateCommitWIPFn(ctx, *cfg, repoDir)
		if err != nil {
			if absorbing != nil {
				refuseAbsorb(absorbing, iter+1, absorbRefusedRerunNotExecuted)
				break
			}
			lastIterErr = fmt.Errorf("verify-fix: commit wip: %w", err)
			break
		}
		if !committed && absorbing != nil {
			refuseAbsorb(absorbing, iter+1, absorbRefusedTreeChanged)
			break
		}
		if !committed {
			// Nothing staged — no scope-only changes to gate. The real
			// openPRAndShipArtifact will hit its NoChanges short-circuit; treat
			// the loop as satisfied so it doesn't demote a no-op stage.
			passed = true
			patchcov = skippedPatchCoverage(patchCovReasonNoVerifyRun)
			break
		}

		cfg.signer.beforeVerify(ctx, *cfg)

		// (b) Resolve the throwaway commit's SHA. HEAD has now moved, so any undo
		// failure from here on is FATAL (see (d)).
		headSHA, err := verifyGateRevParseHEADFn(ctx, repoDir)
		if err != nil {
			// rev-parse failed but the commit landed — undo it so the working
			// tree is left as the real push expects, then fail category C
			// (#5172). A failed undo here is FATAL for the same reason as (d):
			// HEAD is left on the throwaway commit and the real push would
			// stack on top.
			if rerr := gitResetSoftHEAD1(ctx, repoDir); rerr != nil {
				fatalErr = rerr
				break
			}
			if absorbing != nil {
				refuseAbsorb(absorbing, iter+1, absorbRefusedRerunNotExecuted)
				break
			}
			lastIterErr = fmt.Errorf("verify-fix: rev-parse: %w", err)
			break
		}

		// NO-OP fix detection (#4036). When a successful fix re-invoke ran since
		// the last verify and this iteration's scope-only tree is byte-identical
		// to the tree that verify FAILED on, the fix agent changed nothing. If
		// the failure it was given lies entirely in packages OUTSIDE the change
		// (verifyFailureScopeRelation), the iteration becomes the once-per-stage
		// FLAKE RE-RUN, settled after the verify below. Best-effort: an
		// unresolvable tree leaves curTree empty, which disables detection —
		// the pre-#4036 behaviour, never a failure.
		curTree, _ := gitRevParseTreeOf(ctx, repoDir, headSHA)
		if absorbing == nil && isNoopFixIteration(failedTree, curTree, fixedSinceVerify) {
			given := parseVerifyFailures(failedOutput)
			relation := verifyFailureScopeRelation(given, scopePkgs)
			admitted := relation == verifyRelationOutside && !flakeRerunSpent
			res.Events = append(res.Events, logVerifyFixNoop(logSink, *cfg, iter+1, curTree, relation, given, admitted))
			if admitted {
				flakeRerunSpent = true
				flakeRerun = true
				flakeFailures = given
			}
		}
		fixedSinceVerify = false

		// The iteration's CHANGE IDENTITY (#3665), computed ONCE here against
		// the throwaway commit's own parent and stamped onto EVERY verify_run
		// event this iteration appends: the (c) scoped run and the (c2) full
		// re-verify gate the SAME commit, so they share one id (a #5693 direct
		// full verify is the iteration's only one). Best-effort —
		// an empty id leaves each payload byte-identical.
		changeID := gitPatchIDForCommit(ctx, repoDir, headSHA)

		// The absorb re-run must judge EXACTLY the tree whose full verify
		// failed (#960: the verified tree is the observed one).
		if absorbing != nil && (curTree == "" || curTree != absorbing.tree) {
			if rerr := gitResetSoftHEAD1(ctx, repoDir); rerr != nil {
				fatalErr = rerr
				break
			}
			refuseAbsorb(absorbing, iter+1, absorbRefusedTreeChanged)
			break
		}

		var (
			ev      agent.Event
			out     string
			outcome string
			disp    gateDisposition
		)
		decidingNonce = ""
		patchcovNonce = ""
		sliceEligible := false
		prepassRan := false // this iteration ran the #3315 scoped pre-pass, so (c2) decides
		if absorbing != nil {
			// The absorb re-run (step 7): SCOPED to the outside packages
			// only — no host-load sample, no (c2), not counted in attempts,
			// and lastOutput/form keep the failed full verify's.
			ev, out, outcome, disp = runVerifyCommittedTree(ctx, cfg.verifyCmd, repoDir, headSHA, timeout, absorbing.dirs)
			res.Events = append(res.Events, stampVerifyRunChangeID(ev, changeID))
			logVerifyFormOutcome(logSink, *cfg, iter+1, verifyFormScoped, outcome)
		} else {
			// Slice gate phase 1 over the CURRENT scope (after any re-fold).
			if sliceApplies {
				sliceDecision := sliceGatePlanFor(*cfg, scopeFiles)
				sliceEligible = sliceDecision.eligible()
				if !sliceEligible {
					sliceLast, sliceDecided = sliceDecision, true
					res.Events = append(res.Events, logSliceGateDecision(logSink, *cfg, iter+1, sliceDecision, sliceReach.loadCount()))
				}
			}
			if sliceEligible {
				// (c') The slice-gate arm: ONE verify whose package set the
				// call-local hook resolves on the materialized clone. It is the
				// deciding verify; (c2) below is skipped. A fresh #4229 absorb
				// nonce rides every hooked verify, but it is kept as the
				// deciding nonce only when the hook WIDENED to full
				// (decideFlakeAbsorb refuses any non-full form).
				res.Events = append(res.Events, hostProbe.sample(ctx)...)
				nonce := newVerifyAbsorbNonce()
				var nonceEnv []string
				if nonce != "" {
					nonceEnv = []string{verifyAbsorbNonceEnvVar + "=" + nonce}
				}
				sliceReach.setScope(scopeFiles)
				ev, out, outcome, disp = runVerifyCommittedTreeEnv(withSliceGateReach(ctx, sliceReach), cfg.verifyCmd, repoDir, headSHA, timeout, nil, nonceEnv...)
				res.Events = append(res.Events, stampVerifyRunChangeID(ev, changeID))
				attempts++
				lastOutput = out
				form = verifyFormFull
				if d, ok := sliceReach.take(); ok {
					sliceLast, sliceDecided = d, true
					form = sliceGateForm(d)
					res.Events = append(res.Events, logSliceGateDecision(logSink, *cfg, iter+1, d, sliceReach.loadCount()))
				}
				if form == verifyFormFull {
					decidingNonce = nonce
				}
				// #5825: the hooked verify is the deciding verify whatever its
				// form; patchCoverageFromVerify records a non-full form skipped.
				patchcovNonce = nonce
				logVerifyFormOutcome(logSink, *cfg, iter+1, form, outcome)
			} else {
				// (c) Verify against the committed tree. Three arms:
				//
				//   - an EMPTY package set: the full form once, with a
				//     patch-coverage nonce only (#5825; never an absorb
				//     candidate, so decidingNonce stays "");
				//   - the scoped pre-pass applies (scopedPrepassApplies, #5693:
				//     always, or auto on a verify-fix iteration): the SCOPED form
				//     — a fast pre-pass over the touched packages, NOT the
				//     authority; (c2) below decides;
				//   - otherwise (auto's first iteration and its in-place re-runs,
				//     or never): the FULL form directly, exactly as (c2) runs it.
				//     It is the deciding verify and carries the fresh #4229 absorb
				//     nonce; (c2) is skipped.
				prepassRan = len(scopePkgs) > 0 && scopedPrepassApplies(cfg.scopedPrepass, reinvoked)
				switch {
				case len(scopePkgs) == 0 || prepassRan:
					form = verifyFormName(scopePkgs)
					res.Events = append(res.Events, hostProbe.sample(ctx)...)
					// #5825: the EMPTY-set full form is a deciding full verify,
					// so it carries a fresh patch-coverage nonce. decidingNonce
					// stays "" here, so decideFlakeAbsorb still refuses it. The
					// scoped pre-pass carries no nonce: (c2) decides.
					var pcEnv []string
					if len(scopePkgs) == 0 {
						patchcovNonce = newVerifyAbsorbNonce()
						pcEnv = patchCovNonceEnv(patchcovNonce)
					}
					ev, out, outcome, disp = runVerifyCommittedTreeEnv(ctx, cfg.verifyCmd, repoDir, headSHA, timeout, scopePkgs, pcEnv...)
					res.Events = append(res.Events, stampVerifyRunChangeID(ev, changeID))
					attempts++
					lastOutput = out
					logVerifyFormOutcome(logSink, *cfg, iter+1, form, outcome)
				default:
					logVerifyScopedPrepassSkipped(logSink, *cfg, iter+1, cfg.scopedPrepass)
					form = verifyFormFull
					res.Events = append(res.Events, hostProbe.sample(ctx)...)
					nonce := newVerifyAbsorbNonce()
					var nonceEnv []string
					if nonce != "" {
						nonceEnv = []string{verifyAbsorbNonceEnvVar + "=" + nonce}
					}
					ev, out, outcome, disp = runVerifyCommittedTreeEnv(ctx, cfg.verifyCmd, repoDir, headSHA, timeout, nil, nonceEnv...)
					res.Events = append(res.Events, stampVerifyRunChangeID(ev, changeID))
					attempts++
					lastOutput = out
					decidingNonce = nonce // #5693: the first-iteration full form is the deciding verify
					patchcovNonce = nonce // #5825
					logVerifyFormOutcome(logSink, *cfg, iter+1, verifyFormFull, outcome)
				}
			}
		}

		// (c2) FULL re-verify on the passing iteration (#3315). A scoped pass
		// proves only the named packages; a change can break a test in a package
		// it does not name. So the moment the scoped form PASSES, re-verify the
		// SAME committed SHA with the FULL form — before the reset, while HEAD
		// still names the throwaway commit — and let the full form's outcome and
		// output be the ones the rest of the iteration acts on. Consequences,
		// all deliberate:
		//
		//   - the #960 verified tree is captured only after the FULL form
		//     passed, so the pushed tree is the fully-verified one (except
		//     step 7's outside-only absorb, #4229, whose tree passed one
		//     scoped re-run of the untouched failing packages instead);
		//   - a green-scoped / red-full pair is an ORDINARY iteration failure:
		//     with budget remaining the agent is re-invoked with the FULL
		//     output, without it the stage demotes exactly as before. The break
		//     is still caught BEFORE push, never deferred to CI;
		//   - both absorbs below evaluate whichever form produced the failure,
		//     because out/outcome have been replaced.
		//
		// It runs only for outcome=="passed": a tolerant infra "skipped" is not
		// a pass, and re-running the full form over gate plumbing that just
		// failed would buy nothing. It runs only when (c) ran the scoped
		// pre-pass (prepassRan, which implies a non-empty package set): the
		// empty-set case and the #5693 direct full form never enter here — the
		// call above WAS the full form, so re-running it would double the
		// iteration's cost for no added coverage.
		//
		// Each deciding full form carries a FRESH absorb nonce (#4229): this
		// (c2) run, or the #5693 direct first-iteration full verify in (c).
		// scripts/test prints its attest only with it, and only that full form
		// can decide an absorb at exhaustion. Any other verify (the scoped
		// pre-pass, the empty-set full form) leaves decidingNonce "".
		//
		// A slice-gate deciding verify (#5498) skips (c2): it IS the deciding
		// verify, and its tree is the #960 verified tree.
		if absorbing == nil && !sliceEligible && prepassRan && outcome == "passed" {
			form = verifyFormFull
			res.Events = append(res.Events, hostProbe.sample(ctx)...)
			nonce := newVerifyAbsorbNonce()
			var nonceEnv []string
			if nonce != "" {
				nonceEnv = []string{verifyAbsorbNonceEnvVar + "=" + nonce}
			}
			fev, fout, foutcome, fdisp := runVerifyCommittedTreeEnv(ctx, cfg.verifyCmd, repoDir, headSHA, timeout, nil, nonceEnv...)
			res.Events = append(res.Events, stampVerifyRunChangeID(fev, changeID))
			ev, out, outcome, disp = fev, fout, foutcome, fdisp
			lastOutput = fout
			decidingNonce = nonce
			patchcovNonce = nonce // #5825
			logVerifyFormOutcome(logSink, *cfg, iter+1, form, outcome)
		}

		// Capture the verified tree's object hash BEFORE the reset (#960).
		// Only a real "passed" earns one; a "skipped" gate is not a pass
		// (#3983) and is settled below without a verified tree.
		var treeErr error
		if outcome == "passed" {
			verifiedTreeSHA, treeErr = gitRevParseTreeOf(ctx, repoDir, headSHA)
		}

		// (d)/(e)/(f) Always undo the throwaway commit first — git reset --soft
		// moves HEAD without touching the index or working tree, so the agent's
		// edits + staged scope survive for either the real push (pass) or the
		// next iteration's re-commit (fail+retry). A reset failure here is FATAL
		// (#816): HEAD is left on the throwaway commit and the real push would
		// stack on top, pushing the WIP commit into the PR. Do NOT swallow it to
		// the category-C plumbing demotion (#5172) — abort the stage hard.
		if rerr := gitResetSoftHEAD1(ctx, repoDir); rerr != nil {
			fatalErr = rerr
			break
		}

		// Fail closed on a passed-but-unresolvable verified tree (#960
		// approval condition): an empty tree would silently disable the
		// pre-push invariant for a verify that DID pass.
		if outcome == "passed" && treeErr != nil {
			verifiedTreeSHA = ""
			fatalErr = fmt.Errorf("%w: committed-tree verify passed for %s but its verified tree could not be resolved: %v",
				gitops.ErrPushedTreeNotVerified, headSHA, treeErr)
			break
		}

		// The absorb re-run's result is settled HERE and only here (#4229),
		// before the disposition / lock / infra / auto-format branches, so it
		// can spend neither flakeRetried nor a lock re-run. Absorbed only on
		// an exact "passed" from an executed gate.
		//
		// An OOM-killed absorb re-run (gateOOMKilled, #5807) is decided here
		// too, deliberately NOT by the gateOOMKilled arm below (ADR-102 A2.6):
		// absorbRerunRefusal refuses it as rerun_not_executed, so the stage
		// keeps the earlier failed FULL verify's category, output and form.
		// That re-run happens only at fix-loop exhaustion, so no further fix
		// spend follows.
		if absorbing != nil {
			if outcome == "passed" && disp == gateExecuted {
				passed = true
				absorbed = absorbing
				// #5825: the full loop did not pass, so nothing is attested.
				patchcov = patchCoverageFromVerify(form, patchcovNonce, out, true)
				res.Events = append(res.Events, logVerifyFlakeAbsorbed(logSink, *cfg, iter+1, *absorbing))
				break
			}
			verifiedTreeSHA = ""
			refuseAbsorb(absorbing, iter+1, absorbRerunRefusal(outcome, disp, out))
			break
		}

		// Every failed verify of this pass, for the recurred refusal (#4229);
		// the exhaustion decision below reads only the EARLIER ones.
		priorFailures := failureHistory
		if outcome == "failed" {
			failureHistory = append(failureHistory, parseVerifyFailures(out))
		}

		// ONLY an explicit "passed" passes (#3983): the former `!= "failed"`
		// test read a "skipped" gate — one that never ran the command — as a
		// pass and pushed an unverified tree.
		if outcome == "passed" {
			passed = true
			// #5825: the deciding verify's attest, against ITS nonce and form.
			patchcov = patchCoverageFromVerify(form, patchcovNonce, out, false)
			if flakeRerun {
				// The identical tree passed: the failure the no-op fix agent
				// was given did not reproduce (#4036). Still a pass — the full
				// form exited 0 on this tree — but recorded honestly.
				flakePassed = true
				res.Events = append(res.Events, logVerifyFlakeRerun(logSink, *cfg, iter+1, outcome, flakeFailures))
			}
			break
		}

		// A "skipped" gate never ran the verify command (#3983): its throwaway
		// checkout could not be materialized (or the context was cancelled).
		// Nothing was judged, so nothing reaches the fix agent or an absorb. A
		// gate-infrastructure skip (reverifySkipGateInfraDetail) re-runs the
		// iteration in place ONCE per stage; anything else, or a second skip,
		// ends the loop category C verify_gate_skipped with no verified tree.
		if outcome == "skipped" {
			verifiedTreeSHA = ""
			detail := skippedVerifyRunOutput(ev)
			if _, infra := reverifySkipGateInfraDetail(ctx, ev, disp); infra && !skipRerunSpent {
				skipRerunSpent = true
				res.Events = append(res.Events, logVerifyGateSkippedRerun(logSink, *cfg, iter+1, detail))
				iter--
				continue
			}
			gateSkipped = true
			gateSkipDetail = detail
			break
		}

		// Never-executed gate (ADR-063 / #2134, disposition channel #3448).
		// The disposition — NOT the output text, which is untrusted and could
		// carry the refusal literal printed by a test — says the gate never
		// ran for a reason the tree cannot have caused:
		//
		//   gateRefused     → no acceptable execution path exists (a hosted
		//                     profile with no safe container runtime or
		//                     image, or an explicit mode whose path is
		//                     unavailable): a deployment-configuration
		//                     outcome, verify_gate_refused;
		//   gateUnavailable → the container path failed BEFORE exec on the
		//                     HOST (visible-cache / lint-cache creation, the
		//                     mount guard, the git work-tree preflight of the
		//                     runner-made clone (#4392), the host GOMODCACHE
		//                     probe or `go mod download` on an offline host,
		//                     endpoint binding): verify_gate_unavailable.
		//
		// Neither is a red tree and neither is a flake: both break the loop
		// BEFORE the infra absorb (the selection is fixed for the process and
		// an offline host does not come back inside one re-run) and never
		// re-invoke the fix agent (there is nothing for it to fix). The stage
		// fails category C so it is retryable in place once the deployment
		// is corrected. gateCheckoutRefused (the seed refused the checkout's
		// OWN metadata) and gateExecuted fall through: tree-attributable.
		//
		// gateTimedOut (#3383) is the third break: the gate RAN but the
		// runner's own deadline killed it before a verdict. The output is a
		// no-verdict fragment, so it never reaches the fix agent (nothing to
		// fix) and never enters either absorb below — an infra or gofmt
		// literal that happens to sit in a timed-out fragment must not buy a
		// second full-timeout run. Deliberately NO automatic re-run: a flake
		// absorb repeats a verify that fails in seconds, whereas a timed-out
		// verify already spent the whole executor.verify.timeout inside a
		// stage whose wall clock the operator sized, and a deterministic hang
		// would time out again. Category C keeps the stage retryable in
		// place from a reason that now names the cause. Because this switch
		// runs on EVERY iteration — including the `iter--; continue` re-runs
		// the absorbs schedule — the disposition read here is always the
		// LAST verify's: an absorb re-run that itself times out lands here.
		//
		// gateLaunchFailed (#5408, ADR-102 A1) shares the unavailable arm: the
		// container runtime exited 125/126/127 before the launch marker, so
		// the command never started. Category C, never the fix agent; the
		// logged detail names the launch failure.
		//
		// gateOOMKilled (#5807, ADR-102 A2) is the fourth break: the RUNTIME
		// attested that the memory-bounded gate container was OOM-killed, so
		// the gate EXECUTED but reached no verdict. It breaks BEFORE the lock /
		// temp-fail re-runs, the #2645 infra absorb, the auto-format absorb,
		// the flake re-run and the fix re-invoke (A2.2: no in-place re-run,
		// never the fix agent), whatever exit code the killed command left. Its
		// stamped verify_run (no_verdict=oom_killed) stays the LAST verify_run
		// in res.Events, so composeGateEvidence supersedes every earlier run.
		switch disp {
		case gateRefused:
			refused = true
			_, _ = fmt.Fprintf(logSink,
				`{"event":"verify_gate_refused","run_id":%q,"stage_id":%q,"iteration":%d,"detail":%q}`+"\n",
				cfg.runID, cfg.stageID, iter+1, strings.TrimSpace(out))
		case gateUnavailable, gateLaunchFailed:
			unavailable = true
			_, _ = fmt.Fprintf(logSink,
				`{"event":"verify_gate_unavailable","run_id":%q,"stage_id":%q,"iteration":%d,"detail":%q}`+"\n",
				cfg.runID, cfg.stageID, iter+1, strings.TrimSpace(out))
		case gateTimedOut:
			timedOut = true
			res.Events = append(res.Events, logVerifyGateTimedOut(logSink, *cfg, iter+1, form, timeout))
		case gateOOMKilled:
			oomKilled = true
			res.Events = append(res.Events, logVerifyGateOOMKilled(logSink, *cfg, iter+1, form))
		}
		if refused || unavailable || timedOut || oomKilled {
			break
		}

		// Verify-lock contention (#3948, by exit code since #4022): the verify
		// command exited 73 (gateLockRefused) — the shared verify lock could
		// not be acquired. The tree was never judged, so there is nothing for
		// the fix agent to fix and nothing for the infra absorb to absorb.
		// Re-run the iteration in place (re-stage, re-commit, re-verify — the
		// absorb's budget-preserving `iter--; continue` shape) up to
		// verifyLockContentionMaxReruns times while the stage budget can cover
		// a full lock wait plus one verify, WITHOUT touching flakeRetried and
		// without reaching the fix re-invoke. Once no re-run is admitted the
		// loop breaks and the stage ends category C verify_lock_contended. The
		// iteration has already been reset --soft, so the #816 and #960
		// invariants are untouched.
		if disp == gateLockRefused {
			if lockState.admit(ctx, timeout) {
				res.Events = append(res.Events, logVerifyLockContendedRerun(logSink, *cfg, iter+1, lockState.reruns))
				iter--
				continue
			}
			lockContended = true
			res.Events = append(res.Events, logVerifyLockContended(logSink, *cfg, iter+1, attempts, &lockState))
			break
		}

		// Temporary infrastructure failure (#4022): the verify command exited
		// 75 (gateTempFail). Same shape as the contention block above: re-run
		// in place up to verifyTempFailMaxReruns times, never spending
		// flakeRetried, never reaching the fix re-invoke or the exhaustion
		// demotion, then break category C verify_infra_tempfail. Placed BEFORE
		// the text-signature absorb, which stays the fallback for tools that
		// cannot set an exit code.
		if disp == gateTempFail {
			if tempFailState.admit() {
				res.Events = append(res.Events, logVerifyTempFailRerun(logSink, *cfg, iter+1, tempFailState.reruns))
				iter--
				continue
			}
			tempFailed = true
			res.Events = append(res.Events, logVerifyTempFailed(logSink, *cfg, iter+1, attempts))
			break
		}

		// Infrastructure-failure absorb (#972, widened by #2645/#2718/#3901): a
		// failed verify whose output carries a diff-independent infra
		// signature (isVerifyInfraFailure — container-start timeout,
		// golangci-lint lock contention, testcontainers port-not-found, an
		// unreachable Docker daemon, or a vanished Go build-cache entry) is
		// re-run ONCE in place — repeat the iteration via the existing loop
		// body (re-stage, re-commit, re-verify) WITHOUT invoking the fix agent
		// and WITHOUT advancing iter, mirroring the maxFixInvokeInfraRetries
		// budget-preserving pattern below. The once-flag bounds the absorb to
		// one extra verify run per stage; a second flake or a real failure
		// proceeds into the fix-loop / exhaustion path unchanged. This sits
		// AFTER the reset --soft above, so the #816 fatal-reset and #960
		// verified-tree invariants are untouched, and BEFORE the exhaustion
		// check so a flake on the last iteration is absorbed rather than
		// demoting the stage category-A. Never silent: each absorb emits a
		// verify_infra_flake_retry log line + trace event.
		if !flakeRetried && isVerifyInfraFailure(out) {
			flakeRetried = true
			const detail = "diff-independent infrastructure-failure signature in verify output (see isVerifyInfraFailure); re-running verify once without consuming a fix iteration"
			_, _ = fmt.Fprintf(logSink,
				`{"event":"verify_infra_flake_retry","run_id":%q,"stage_id":%q,"iteration":%d,"detail":%q}`+"\n",
				cfg.runID, cfg.stageID, iter+1, detail)
			res.Events = append(res.Events, agent.Event{
				Kind: "verify_infra_flake_retry",
				Payload: agent.MakePayload(map[string]any{
					"iteration": iter + 1,
					"detail":    detail,
				}),
			})
			iter--
			continue
		}

		// Auto-format absorb (#3316): a failed verify whose output carries
		// golangci-lint findings that are EXCLUSIVELY gofmt/goimports
		// formatting findings is a failure the fix agent cannot fix better
		// than a formatter can. Run `golangci-lint fmt` over the stage's
		// eligible in-scope Go files and, if it actually CHANGED something,
		// repeat the iteration via the existing loop body (re-stage,
		// re-commit, re-verify) WITHOUT invoking the fix agent and WITHOUT
		// advancing iter — mirroring the infra absorb immediately above.
		//
		// It sits AFTER that absorb and BEFORE the exhaustion check, so a
		// format-only failure on the LAST iteration is absorbed rather than
		// demoting the stage category-A (run 453b5e3b / #2817 lost both
		// iterations to a single `File is not properly formatted (gofmt)`).
		// It sits after the (d) reset --soft, so the #816 fatal-reset and
		// #960 verified-tree invariants are untouched, and it never sets
		// passed/fatalErr/lastIterErr — it can absorb a red tree into a
		// re-verify, never into a pass.
		//
		// The once-flag is consumed on any formatter INVOCATION ATTEMPT — set
		// before the formatter runs, so the errored and changed-nothing
		// branches spend it too. That is what makes the bound "at most ONE
		// formatter invocation per stage, full stop" rather than one per
		// iteration. It is NOT consumed when no eligible file exists, because
		// no invocation happened.
		//
		// Every non-firing branch falls THROUGH to the unchanged agent
		// re-invoke path below, each logging one verify_autoformat_skipped
		// line naming its reason. Only an applied reformat emits a
		// verify_autoformatted trace event, so that kind means exactly
		// "formatting was applied".
		if outcome == "failed" && isFormatOnlyLintFailure(out) {
			switch {
			case autoformatted:
				logAutoformatSkipped(logSink, *cfg, iter+1, "already_absorbed",
					"the auto-format absorb already fired for this stage; falling through to the fix agent")
			default:
				eligible := eligibleAutoformatFiles(repoDir, cfg.scopeFiles)
				if len(eligible) == 0 {
					// No invocation happens, so the once-flag is NOT spent.
					logAutoformatSkipped(logSink, *cfg, iter+1, "no_eligible_files",
						"no regular, non-symlinked, on-disk in-scope .go file to format; falling through to the fix agent")
					break
				}
				// Spend the once-flag on the ATTEMPT, before the formatter runs.
				autoformatted = true
				changed, ferr := runAutoformat(ctx, repoDir, eligible, timeout)
				switch {
				case ferr != nil:
					logAutoformatSkipped(logSink, *cfg, iter+1, "formatter_failed", ferr.Error())
				case len(changed) == 0:
					logAutoformatSkipped(logSink, *cfg, iter+1, "no_change",
						"the formatter left every eligible in-scope .go file byte-identical; falling through to the fix agent")
				default:
					detail := fmt.Sprintf("verify failure was exclusively gofmt/goimports findings; reformatted %d in-scope file(s) and re-running verify without consuming a fix iteration", len(changed))
					_, _ = fmt.Fprintf(logSink,
						`{"event":"verify_autoformatted","run_id":%q,"stage_id":%q,"iteration":%d,"files":%q,"detail":%q}`+"\n",
						cfg.runID, cfg.stageID, iter+1, strings.Join(changed, ","), detail)
					res.Events = append(res.Events, agent.Event{
						Kind: "verify_autoformatted",
						Payload: agent.MakePayload(map[string]any{
							"iteration": iter + 1,
							"files":     changed,
							"detail":    detail,
						}),
					})
					// The reformat changes the tree SHA but not the reach
					// (#5498): let the repeat reuse the cached result once.
					sliceReach.carry()
					iter--
					continue
				}
			}
		}

		// FAILED flake re-run (#4036). Placed after both absorbs (each keeps
		// priority, and its in-place repeat keeps the flakeRerun marker) and
		// before the exhaustion check. The relation is recomputed on the
		// CURRENT output: a failure still entirely outside the change on an
		// identical tree is not this change's — break into category C with no
		// fix re-invoke. A failure inside the change (or undecidable) REFUNDS
		// this no-op iteration (iter--: it consumes no fix iteration) and falls
		// through to the ordinary re-invoke path.
		if flakeRerun {
			flakeRerun = false
			current := parseVerifyFailures(out)
			if verifyFailureScopeRelation(current, scopePkgs) == verifyRelationOutside {
				outsideChange = true
				outsideFailures = current
				res.Events = append(res.Events, logVerifyFlakeRerun(logSink, *cfg, iter+1, outcome, current))
				break
			}
			_, _ = fmt.Fprintf(logSink,
				`{"event":"verify_flake_rerun_refunded","run_id":%q,"stage_id":%q,"iteration":%d,"failing_tests":%q,"failing_packages":%q}`+"\n",
				cfg.runID, cfg.stageID, iter+1, strings.Join(current.tests, ","), strings.Join(current.pkgs, ","))
			iter--
		}

		if iter == cfg.verifyMaxIterations {
			// Budget exhausted — terminal demotion, no re-invoke, unless the
			// failure is an outside-only flake the absorb admits (step 7).
			in := flakeAbsorbInput{
				output: out, form: form, disp: disp, nonce: decidingNonce,
				scopePkgs: scopePkgs, earlier: priorFailures, spent: flakeAbsorbSpent, tree: curTree,
			}
			if verifyFailureScopeRelation(parseVerifyFailures(out), scopePkgs) == verifyRelationOutside {
				in.modules, in.modErr = workspaceModuleMap(ctx, repoDir, headSHA)
			}
			if plan, reason, candidate := decideFlakeAbsorb(in); candidate {
				if reason != "" {
					absorbRefusal = reason
					res.Events = append(res.Events, logVerifyFlakeAbsorbRefused(logSink, *cfg, iter+1, reason, parseVerifyFailures(out)))
					break
				}
				flakeAbsorbSpent = true
				absorbPending = &plan
				iter--
				continue
			}
			break
		}

		// Re-invoke the agent in-place with a fix prompt embedding the captured
		// verify output. The agent edits the same repoDir working tree; the
		// next iteration re-commits scope-only onto the same base.
		reinvoked = true
		fixInv := baseInv
		// The embedded verify output is BOUNDED (#3408): the adapters pass the
		// whole prompt as one argv string, so an unbounded CombinedOutput can
		// push the spawn past the OS argument-size limit (E2BIG). The full
		// output remains on the verify_run trace event.
		var elided int
		// OUT-OF-SCOPE PATHS (#3410): repo-relative paths the verify output
		// names that exist under repoDir but are outside the effective scope,
		// so the fix agent files an amendment instead of retrying an in-scope
		// workaround. Log only — no bundle event, no in-band relay.
		outOfScope := outOfScopePathsInVerifyOutput(out, cfg.scopeFiles, fileExistsUnder(repoDir))
		if len(outOfScope) > 0 {
			_, _ = fmt.Fprintf(logSink,
				`{"event":"verify_fix_out_of_scope_named","run_id":%q,"stage_id":%q,"iteration":%d,"paths":%q}`+"\n",
				cfg.runID, cfg.stageID, iter+1, strings.Join(outOfScope, ","))
		}
		fixInv.Prompt, elided = verifyFixPrompt(cfg.verifyCmd, out, cfg.scopeFiles, cfg.approvedAmendments, outOfScope)
		// The tree + output this fix agent is handed, for the next
		// iteration's no-op detection (#4036).
		failedTree, failedOutput = curTree, out
		_, _ = fmt.Fprintf(logSink,
			`{"event":"verify_fix_reinvoke","run_id":%q,"stage_id":%q,"iteration":%d,"prompt_bytes":%d,"output_bytes":%d,"output_elided_bytes":%d}`+"\n",
			cfg.runID, cfg.stageID, iter+1, len(fixInv.Prompt), len(out), elided)

		// Bounded infra-retry on the fix re-invocation (#804). A transient
		// agent-API/transport failure (invoker.Invoke returns a non-nil error,
		// e.g. a #798 Claude usage-limit blip) is RETRIED IN PLACE — up to
		// maxFixInvokeInfraRetries total attempts within THIS outer iteration —
		// WITHOUT advancing iter, so a transient blip does not burn a fix-loop
		// budget unit by re-verifying an unchanged tree. The error is never
		// silently swallowed: each failed attempt emits a verify_fix_reinvoke_error
		// log line AND an auditable trace event on res.Events. Only a SUCCESSFUL
		// invoke (fixErr == nil) contributes events/tokens/model to res; an errored
		// zero-value fixRes contributes nothing. Exhausting all attempts aborts
		// the loop into the non-blocking reinvoke-exhausted path below
		// (verify_fix_reinvoke_exhausted, outcome=failed), never a category-A
		// code failure. A deterministic ErrPromptTooLarge (E2BIG, #3408) breaks
		// after its first attempt: the same prompt would fail identically.
		var (
			fixRes       agent.Result
			fixErr       error
			attemptsMade int
		)
		for attempt := 1; attempt <= maxFixInvokeInfraRetries; attempt++ {
			attemptsMade = attempt
			// #4023: each fix re-invoke is an agent phase of its own.
			stagePhasesFrom(ctx).beginAgent()
			fixRes, fixErr = invoker.Invoke(ctx, fixInv)
			if fixErr == nil {
				break
			}
			_, _ = fmt.Fprintf(logSink,
				`{"event":"verify_fix_reinvoke_error","run_id":%q,"stage_id":%q,"iteration":%d,"attempt":%d,"detail":%q}`+"\n",
				cfg.runID, cfg.stageID, iter+1, attempt, fixErr.Error())
			res.Events = append(res.Events, agent.Event{
				Kind: "verify_fix_reinvoke_error",
				Payload: agent.MakePayload(map[string]any{
					"iteration": iter + 1,
					"attempt":   attempt,
					"detail":    fixErr.Error(),
				}),
			})
			if errors.Is(fixErr, agent.ErrPromptTooLarge) {
				break
			}
			// #5412: the wait-poll bound is NOT an infra blip — a retry would
			// wait on the same undecided amendment again.
			if errors.Is(fixErr, agent.ErrAmendmentWaitExpired) {
				break
			}
		}
		// #4023: the fix agent has exited, so a FRESH gate phase begins: the
		// next iteration's verifies (or, when every attempt failed, the strict
		// re-verify before push) are charged to a full gate budget.
		stagePhasesFrom(ctx).beginGate()
		if errors.Is(fixErr, agent.ErrAmendmentWaitExpired) {
			amendWaitErr = fixErr
			break
		}
		if fixErr != nil {
			// Every fix-Invoke attempt for this iteration failed. The verify
			// already ran and was counted (red), so this is recorded as
			// outcome=failed with the re-invoke error as detail; the iteration
			// counter is NOT advanced and the stage still proceeds to push.
			reinvokeErr = fmt.Errorf("verify-fix: committed tree failed verify and the fix re-invocation failed after %d attempt(s): %w",
				attemptsMade, fixErr)
			break
		}
		fixedSinceVerify = true
		res.Events = append(res.Events, fixRes.Events...)
		res.TokensUsed += fixRes.TokensUsed
		res.InputTokens += fixRes.InputTokens
		res.OutputTokens += fixRes.OutputTokens
		// Aggregate the cache buckets across the verify-fix re-dispatch too
		// (#1349) — a dropped += would silently under-count cache spend across
		// retries.
		res.CacheReadInputTokens += fixRes.CacheReadInputTokens
		res.CacheWriteInputTokens += fixRes.CacheWriteInputTokens
		if fixRes.Model != "" {
			res.Model = fixRes.Model
		}

		// Mid-loop scope-amendment RE-FOLD (#3434). The fix agent has just
		// returned; an amendment the operator approved DURING that invocation
		// is folded into cfg.scopeFiles here — settle-wait then fold, the same
		// pair run() uses pre-loop — so the next iteration's StageScoped and
		// commitVerifyWIP carry the granted path instead of unstaging the
		// agent's edit and repeating the identical verify failure. Placed
		// AFTER a SUCCESSFUL re-invoke and BEFORE the loop's next (a): the
		// infra-absorb / auto-format `iter--; continue` paths above never
		// reach here (no agent ran, nothing new can have been filed) and
		// neither does the exhaustion break. The fold's events (the
		// scope_amendments_folded policy_event among them) ride on res.Events
		// so the bundle carries one fold record PER FOLD; the settle-wait
		// evidence is kept even when nothing new was folded. On growth the
		// scope path + package sets are re-resolved so the pointer write-back
		// is what the NEXT iteration verifies — and, via *cfg, what run()
		// later pushes (#960 verified tree == pushed tree).
		// Read the bearer per ITERATION (#3255): a long loop outlives the
		// stage-start token's TTL. An empty token stays empty (no refresh).
		refoldToken := mcpToken
		if refoldToken != "" {
			refoldToken = cfg.freshMCPToken(ctx, mcpToken)
		}
		added, refoldEvents := refoldScopeAmendmentsMidLoop(ctx, client, cfg, refoldToken, "implement", iter+1, logSink)
		res.Events = append(res.Events, refoldEvents...)
		if added {
			resolveScope(false)
		}
	}

	// Emit verify_summary EXACTLY ONCE on every exit path (#804 Gap 2, #816). The
	// outcome must reflect the real exit: a POST-commit reset failure aborts the
	// stage hard, so it is "failed" (carrying the abort detail) and returns a
	// hard error; a PRE-verify plumbing abort reached no verdict, so it is
	// "skipped" (carrying the abort detail) and fails category C below (#5172),
	// NOT "failed" — the old `if !passed` form mislabelled the errored-exit
	// path as failed. A
	// fix re-invoke exhausted after a red verify is "failed" WITH a detail
	// naming the re-invoke error (#3408): the verdict was reached, so the
	// review must not read it as the indeterminate "skipped".
	summary := map[string]any{
		"iterations":     attempts,
		"max_iterations": cfg.verifyMaxIterations,
	}
	if absorbRefusal != "" {
		summary["absorb_refused"] = absorbRefusal
	}
	switch {
	case fatalErr != nil:
		summary["outcome"] = "failed"
		summary["detail"] = fatalErr.Error()
	case reinvokeErr != nil:
		summary["outcome"] = "failed"
		summary["detail"] = reinvokeErr.Error()
	case lastIterErr != nil:
		summary["outcome"] = "skipped"
		summary["detail"] = lastIterErr.Error()
	case timedOut:
		summary["outcome"] = "failed"
		summary["detail"] = gateTimedOutReason(ctx, cfg.verifyCmd, form, timeout, attempts)
	case oomKilled:
		summary["outcome"] = "failed"
		summary["detail"] = gateOOMKilledReason(cfg.verifyCmd, form)
	case lockContended:
		summary["outcome"] = "failed"
		summary["detail"] = lockState.reason(cfg.verifyCmd, attempts, timeout)
	case tempFailed:
		summary["outcome"] = "failed"
		summary["detail"] = verifyTempFailReason(cfg.verifyCmd, attempts)
	case gateSkipped:
		summary["outcome"] = "skipped"
		summary["detail"] = verifyGateSkippedReason(cfg.verifyCmd, gateSkipDetail)
	case outsideChange && !hostProbe.overloaded():
		summary["outcome"] = "failed"
		summary["detail"] = verifyFailureOutsideChangeReason(cfg.verifyCmd, outsideFailures)
	case !passed:
		summary["outcome"] = "failed"
	default:
		summary["outcome"] = "passed"
		if flakePassed {
			// A passed flake re-run (#4036): still outcome=passed, but the
			// detail (it rides verifySummaryEvidence.Detail into the implement
			// review) says the earlier failure did not reproduce.
			summary["detail"] = verifyFlakeRerunDetail(flakeFailures)
			summary["flaky_tests"] = append([]string{}, flakeFailures.tests...)
		}
		if absorbed != nil {
			// An absorbed outside-only flake (#4229): outcome=passed, but the
			// detail says the tree did NOT pass the full test loop.
			summary["detail"] = verifyFlakeAbsorbedDetail(*absorbed)
			summary["absorbed_tests"] = nonNilStrings(absorbed.tests)
			summary["absorbed_packages"] = nonNilStrings(absorbed.dirs)
			summary["patch_coverage"] = absorbed.patchCoverage
		}
	}
	if sliceApplies && sliceDecided {
		// Trace-only gate-shape fields (#5498); gate_evidence's verify_summary
		// digest does not carry them, so a slice-scoped pass also appends the
		// scoped-shape sentence to detail.
		sliceGateSummary(summary, sliceLast)
	}
	res.Events = append(res.Events, agent.Event{
		Kind:    "verify_summary",
		Payload: agent.MakePayload(summary),
	})

	if fatalErr != nil {
		// A POST-commit reset failure left HEAD on the throwaway commit (#816),
		// or a passing verify's tree could not be resolved (#960 fail-closed).
		// Abort the stage hard — the call site demotes to category-B so the real
		// push never ships an unverified or throwaway-stacked commit.
		return reinvoked, "", fatalErr
	}

	if amendWaitErr != nil {
		// #5412 (approval condition 4): the fix agent waited past the
		// sanctioned scope-amendment wait-poll bound. Fail category C with
		// nothing pushed; a re-invoke never parks the stage.
		_, _ = fmt.Fprintf(logSink,
			`{"event":"verify_fix_amendment_wait_expired","run_id":%q,"stage_id":%q,"detail":%q}`+"\n",
			cfg.runID, cfg.stageID, amendWaitErr.Error())
		res.OK = false
		res.FailureCategory = "C"
		res.FailureReason = "verify-fix: the fix re-invocation exceeded the sanctioned scope-amendment wait-poll bound; " +
			"decide the pending amendment, then fishhawk_retry_stage re-runs the stage: " + amendWaitErr.Error()
		// Returned (it wraps agent.ErrAmendmentWaitExpired) so run() can withhold
		// the reverify checkpoint even if it pins a changed head for inspection.
		// It does NOT demote it to category B.
		return reinvoked, "", amendWaitErr
	}

	if reinvokeErr != nil {
		// Every fix re-invoke attempt failed after a red verify (#804, #3408).
		// Non-blocking: the stage proceeds to the real push and the implement
		// review reads the authoritative outcome=failed recorded above, exactly
		// the #804 flow minus the "skipped" mislabel.
		_, _ = fmt.Fprintf(logSink,
			`{"event":"verify_fix_reinvoke_exhausted","run_id":%q,"stage_id":%q,"detail":%q}`+"\n",
			cfg.runID, cfg.stageID, reinvokeErr.Error())
		return reinvoked, "", nil
	}

	if lastIterErr != nil {
		// A PRE-verify git plumbing failure (stage / throwaway commit /
		// rev-parse, #5172) means no verdict was reached on this pass's tree,
		// possibly AFTER a fix re-invoke rewrote it. The real push's #728
		// compile gate is Go-only and runs no tests, so proceeding would push
		// an unverified tree. The stage fails category C instead, the same
		// treatment as a refused / unavailable / timed-out gate; there is no
		// in-place re-run (fishhawk_retry_stage re-runs it). An earlier changed
		// head can be inspected but never resumed (verifyHeadJudgedRedThenUnjudged).
		_, _ = fmt.Fprintf(logSink,
			`{"event":"verify_fix_skipped","run_id":%q,"stage_id":%q,"detail":%q}`+"\n",
			cfg.runID, cfg.stageID, lastIterErr.Error())
		res.OK = false
		res.FailureCategory = "C"
		res.FailureReason = verifyGateSkippedReason(cfg.verifyCmd, lastIterErr.Error())
		return reinvoked, "", nil
	}

	if refused || unavailable {
		res.OK = false
		res.FailureCategory = "C"
		res.FailureReason = lastOutput
		return reinvoked, "", nil
	}

	if timedOut {
		// No verdict (#3383): category C with a lead naming the cause; the
		// output already ends with the runner-authored trailer.
		res.OK = false
		res.FailureCategory = "C"
		res.FailureReason = gateTimedOutReason(ctx, cfg.verifyCmd, form, timeout, attempts) + "\n" + lastOutput
		return reinvoked, "", nil
	}

	if oomKilled {
		// No verdict (#5807, ADR-102 A2): the runtime attested the gate
		// container was OOM-killed under FISHHAWK_GATE_MEMORY. Category C,
		// retryable in place after the bound is raised or unset; the reason
		// leads with verifyGateOOMKilledLead and the output already ends with
		// the runner-authored OOM trailer.
		res.OK = false
		res.FailureCategory = "C"
		res.FailureReason = gateOOMKilledReason(cfg.verifyCmd, form) + "\n" + lastOutput
		return reinvoked, "", nil
	}

	if lockContended {
		// Never judged (#3948): the verify lock stayed contended through every
		// admitted re-run. Category C, retryable in place, with a lead naming
		// the cause; the refusal text follows.
		res.OK = false
		res.FailureCategory = "C"
		res.FailureReason = lockState.reason(cfg.verifyCmd, attempts, timeout) + "\n" + lastOutput
		return reinvoked, "", nil
	}

	if tempFailed {
		// Never judged (#4022): the verify command kept exiting 75 through
		// every admitted re-run. Category C, retryable in place.
		res.OK = false
		res.FailureCategory = "C"
		res.FailureReason = verifyTempFailReason(cfg.verifyCmd, attempts) + "\n" + lastOutput
		return reinvoked, "", nil
	}

	if gateSkipped {
		// Never run (#3983): the gate could not run the verify command. Not a
		// pass — no verified tree — and not a red tree: category C.
		res.OK = false
		res.FailureCategory = "C"
		res.FailureReason = verifyGateSkippedReason(cfg.verifyCmd, gateSkipDetail)
		return reinvoked, "", nil
	}

	// HOST OVERLOADED (#3663): the deciding verify FAILED and the host was far
	// above its core count when it ran, so this is infrastructure, not an
	// artifact defect — category C, retryable in place. Evaluated AFTER
	// refused / unavailable / timedOut / oomKilled / lockContended / tempFailed / gateSkipped (each names a more specific cause) and
	// BEFORE the category-A arm. The `!passed` conjunct IS the outcome=="failed"
	// precondition: every non-failure exit path above has already returned, so
	// reaching here with !passed means the deciding verify was red. A passing
	// verify on an overloaded host is NOT demoted — it only gets the
	// verify_host_overloaded trace event the probe already emitted.
	if !passed && hostProbe.overloaded() {
		res.OK = false
		res.FailureCategory = "C"
		res.FailureReason = hostProbe.reason() + "\n" + lastOutput
		return reinvoked, "", nil
	}

	// OUTSIDE-CHANGE failure (#4036): the fix agent made no change and the
	// identical tree failed again entirely outside this change's packages —
	// a pre-existing or flaky failure, not an artifact defect. Category C,
	// retryable in place, with a lead naming the test(s). After every more
	// specific cause above, before the category-A arm.
	if outsideChange {
		res.OK = false
		res.FailureCategory = "C"
		res.FailureReason = verifyFailureOutsideChangeReason(cfg.verifyCmd, outsideFailures) + "\n" + lastOutput
		return reinvoked, "", nil
	}

	if !passed {
		res.OK = false
		res.FailureCategory = "A"
		res.FailureReason = fmt.Sprintf("verify command %q still failing after %d iteration(s):\n%s",
			cfg.verifyCmd, attempts, lastOutput)
		return reinvoked, "", nil
	}
	// The passing settle (#5825): record the deciding verify's attestation for
	// openPRAndShipArtifact. Every non-pass return above leaves the zero value.
	cfg.verifiedPatchCoverage = patchcov
	logPatchCoverageRecorded(logSink, *cfg, patchcov)
	return reinvoked, verifiedTreeSHA, nil
}

// runVerifyGateCommitted is the single-shot committed-tree verify gate (#802):
// the language-agnostic twin of the #728/#800 Go gate. On the implement push
// path with executor.verify.max_iterations == 0, it runs the configured verify
// command ONCE against the isolated committed SCOPE-ONLY tree (not the agent's
// dirty working tree), so a drift-excluded test failure (#780/#776) is caught
// for ANY language without the fix-loop cost. It reuses the #651 scaffolding:
// StageScoped + a throwaway commit + runVerifyCommittedTree + reset --soft.
//
// Failure handling splits on WHERE HEAD is when the failing op runs:
//
//   - A PRE-verify git plumbing error (StageScoped / commitVerifyWIP /
//     rev-parse) means the gate never ran the verify command, so it FAILS
//     CLOSED (#5172): emit the skipped verify_run and return
//     verifyGatePlumbingFailure (gitops.ErrVerifyInfraFailure +
//     errVerifyGateSkipped, the verifyGateSkippedLead reason first), which
//     the call site classifies category C, retryable in place. There is no
//     in-place re-run. The real push's #728 gate is Go-only `go vet` and runs
//     no tests, so passing here would push an unverified tree. A rev-parse
//     failure first undoes the throwaway commit (a failed undo is FATAL, as
//     at (e)).
//   - A non-zero verify exit whose output matches the testcontainers
//     start-timeout signature (#972, isTestcontainersStartFlake) is re-run
//     ONCE against the same throwaway headSHA before the reset; both
//     verify_run events plus a verify_infra_flake_retry event ship in the
//     returned slice. Only if the retry also fails does the gate classify
//     the failure as below.
//   - A non-zero verify exit returns the events plus an error wrapping
//     gitops.ErrCommittedTestsFailed, naming the drift files + captured output
//     (category-B at the call site, symmetric with #800). A gate-isolation
//     refusal (wraps gitops.ErrVerifyInfraFailure + errGateIsolationRefused),
//     a host-caused container pre-exec failure (#3448, wraps
//     gitops.ErrVerifyInfraFailure + errGateContainerUnavailable) or a
//     post-absorb persistent infra signature (#2645, wraps bare
//     gitops.ErrVerifyInfraFailure) instead classifies category C at the
//     call site via committedGateFailureCategory (#3449). Both never-executed
//     dispositions are read from runVerifyCommittedTree's out-of-band
//     gateDisposition, never from the untrusted output text.
//   - A verify the RUNNER's own deadline killed (#3383, gateTimedOut — read
//     from the disposition of the LAST run, so an absorb re-run that itself
//     times out counts) wraps gitops.ErrVerifyInfraFailure +
//     errVerifyGateTimedOut: category C at the call site, the absorb is
//     SKIPPED (a re-run would cost another full timeout), and the error
//     leads with verifyGateTimedOutLead over output ending in the trailer.
//   - A verify-lock refusal (#3948: the command exited 73, gateLockRefused,
//     #4022) is re-run against the same headSHA up to
//     verifyLockContentionMaxReruns times while the stage budget covers it,
//     BEFORE and without spending the infra absorb; a still-contended gate
//     wraps gitops.ErrVerifyInfraFailure + errVerifyLockContended (category
//     C) with a verifyLockContendedLead lead. An exit-75 temporary failure
//     (gateTempFail, #4022) is re-run up to verifyTempFailMaxReruns times the
//     same way and then wraps ErrVerifyInfraFailure + errVerifyTempFail.
//   - A verify whose memory-bounded gate container the RUNTIME attested was
//     OOM-killed (#5807, ADR-102 A2, gateOOMKilled — read from the LAST
//     run's disposition, whatever exit code the killed command left) returns
//     a gateOOMKilledError: it begins with verifyGateOOMKilledLead and wraps
//     gitops.ErrVerifyInfraFailure + errVerifyGateOOMKilled (category C),
//     never ErrCommittedTestsFailed; the absorb is SKIPPED (A2.2).
//   - A gate that never ran the command (outcome "skipped", #3983) is re-run
//     once for a gate-infrastructure cause and then wraps
//     ErrVerifyInfraFailure + errVerifyGateSkipped (category C) — never the
//     tolerant nil return it used to be.
//   - A POST-commit gitResetSoftHEAD1 failure is FATAL, not a skip (#802
//     approval condition). After the throwaway commit is materialized, a failed
//     undo leaves HEAD on the throwaway commit, so openPRAndShipArtifact's real
//     commit would stack on top and push the WIP commit into the PR. Propagate
//     it as a hard error so the stage fails loudly instead of silently shipping
//     a throwaway commit.
//
// On a pass it also returns the verified tree object hash (#960) — captured
// via gitRevParseTreeOf(headSHA) before the reset — which the pre-push
// VerifyCommit hook compares against the real commit's tree. A passing gate
// whose tree cannot be resolved is an inconsistent state and FAILS CLOSED
// (ErrPushedTreeNotVerified, category-B): an empty tree would silently
// disable the invariant. The empty-string/no-enforcement return is reserved
// for the paths where no gate verdict exists: the nothing-staged no-op (the
// only nil-error empty return) and the failure paths.
func runVerifyGateCommitted(ctx context.Context, cfg config, logSink io.Writer) ([]agent.Event, string, error) {
	return runVerifyGateCommittedImpl(ctx, cfg, logSink, nil)
}

// runVerifyGateCommittedAttested is runVerifyGateCommitted plus the #5825
// patch-coverage attest: EACH runVerifyCommittedTree execution (the initial
// run, the lock/temp-fail re-runs, the infra-flake re-run and the
// skipped-gate re-run) carries its own fresh nonce, and only the DECIDING
// (last) execution's output is parsed, against that execution's nonce and
// form (a non-full slice-gate form records skipped). The attestation is the
// zero value on every non-pass return and skipped/no_verify_run on the
// nothing-staged no-op. run() records it for openPRAndShipArtifact. The
// plain wrapper injects no nonce, so its callers (the deterministic fix-up
// gate among them) keep today's verify environment byte-for-byte.
func runVerifyGateCommittedAttested(ctx context.Context, cfg config, logSink io.Writer) ([]agent.Event, string, patchCoverageAttestation, error) {
	var a patchCoverageAttestation
	evs, tree, err := runVerifyGateCommittedImpl(ctx, cfg, logSink, &a)
	return evs, tree, a, err
}

// runVerifyGateCommittedImpl is the gate body. A nil attest injects no nonce
// and records nothing; a non-nil one receives the attestation (see
// runVerifyGateCommittedAttested).
func runVerifyGateCommittedImpl(ctx context.Context, cfg config, logSink io.Writer, attest *patchCoverageAttestation) ([]agent.Event, string, error) {
	repoDir := cfg.workingDir
	if repoDir == "" {
		repoDir = "."
	}
	scopeFiles := scopePaths(cfg.scopeFiles)
	timeout := cfg.verifyTimeout
	if timeout == 0 {
		timeout = 10 * time.Minute
	}

	// (a) Stage scope-only, capturing the drift list for the failure message.
	// Pre-commit infra error — HEAD never moved, but the gate never ran:
	// category C (#5172).
	drift, err := verifyGateStageScopedFn(ctx, repoDir, scopeFiles)
	if err != nil {
		return []agent.Event{verifyRunEvent(cfg.verifyCmd, "", "", -1, "stage_scoped: "+err.Error(), "skipped")}, "", verifyGatePlumbingFailure(cfg.verifyCmd, "stage_scoped", err)
	}

	// (b) Throwaway commit to materialize a committed-HEAD SHA. Still pre-commit
	// from HEAD's perspective on error (the commit failed) → category C (#5172).
	committed, err := verifyGateCommitWIPFn(ctx, cfg, repoDir)
	if err != nil {
		return []agent.Event{verifyRunEvent(cfg.verifyCmd, "", "", -1, "commit_wip: "+err.Error(), "skipped")}, "", verifyGatePlumbingFailure(cfg.verifyCmd, "commit_wip", err)
	}
	if !committed {
		// Nothing staged — no scope-only change to gate. The real push hits its
		// NoChanges short-circuit; treat as a no-op skip (no demotion).
		if attest != nil {
			*attest = skippedPatchCoverage(patchCovReasonNoVerifyRun)
		}
		return []agent.Event{verifyRunEvent(cfg.verifyCmd, "", "", 0, "no scope-only changes to gate", "skipped")}, "", nil
	}

	cfg.signer.beforeVerify(ctx, cfg)

	// (c) Resolve the throwaway commit's SHA. HEAD has now moved, so any undo
	// failure from here on is FATAL (see (e)).
	headSHA, err := verifyGateRevParseHEADFn(ctx, repoDir)
	if err != nil {
		// rev-parse failed but the commit landed — undo it so the working tree
		// is left as the real push expects, then fail category C (#5172). A
		// failed undo here is FATAL for the same reason as (e).
		if rerr := gitResetSoftHEAD1(ctx, repoDir); rerr != nil {
			return []agent.Event{verifyRunEvent(cfg.verifyCmd, "", "", -1, "reset_after_revparse: "+rerr.Error(), "failed")}, "", rerr
		}
		return []agent.Event{verifyRunEvent(cfg.verifyCmd, "", "", -1, "rev_parse: "+err.Error(), "skipped")}, "", verifyGatePlumbingFailure(cfg.verifyCmd, "rev_parse", err)
	}

	// The gate's CHANGE IDENTITY (#3665), computed against the throwaway
	// commit's own parent and stamped onto every verify_run event this gate
	// appends (the run below plus any infra-flake absorb re-run, which gates the
	// SAME commit). Best-effort — an empty id leaves each payload
	// byte-identical, which the backend reads as undecidable.
	changeID := gitPatchIDForCommit(ctx, repoDir, headSHA)

	// Host-load preflight (#3663), sampled immediately before the gate runs and
	// again before the infra-flake absorb re-run, so the classification at (f)
	// judges the deciding execution's host conditions.
	hostProbe := newHostLoadProbe(cfg, logSink)

	// Slice gate (#5498). A decomposition child's non-fix-up implement gate
	// that phase 1 admits runs EVERY verify below (the initial run and the
	// lock/temp-fail, infra-absorb and skipped-gate re-runs) under ONE
	// call-local hook ctx, so the re-runs on the same committed tree hit the
	// reach cache; every form label and timeout reason below comes from the
	// hook's decision (gateForm), never a hard-coded full. Anything else keeps
	// today's nil (full) call byte-for-byte. The single-shot path emits NO
	// verify_summary (verifyHeadJudgedRedThenUnjudged reads its absence), so
	// the verify_slice_gate event is its only gate-shape record.
	gateCtx := ctx
	var sliceReach *sliceGateReach
	var events []agent.Event
	gateDecision := sliceGateDecision{Shape: sliceGateShapeFull}
	if sliceGateApplies("implement", cfg.decomposedFromRunID, cfg.fixup) {
		plan := sliceGatePlanFor(cfg, scopeFiles)
		if plan.eligible() {
			sliceReach = newSliceGateReach(scopeFiles, sliceGateInert(cfg))
			gateCtx = withSliceGateReach(ctx, sliceReach)
		} else {
			events = append(events, logSliceGateDecision(logSink, cfg, 0, plan, 0))
		}
	}
	gateForm := func() string { return sliceGateForm(gateDecision) }
	takeSliceDecision := func() {
		if d, ok := sliceReach.take(); ok {
			gateDecision = d
			events = append(events, logSliceGateDecision(logSink, cfg, 0, d, sliceReach.loadCount()))
		}
	}

	// verifyOnce runs ONE committed-tree verify. When attesting (#5825) every
	// execution gets its own fresh nonce, and nonce always names the LAST
	// execution's, so the attest is parsed against the deciding run only.
	var nonce string
	verifyOnce := func() (agent.Event, string, string, gateDisposition) {
		nonce = ""
		var env []string
		if attest != nil {
			nonce = newVerifyAbsorbNonce()
			env = patchCovNonceEnv(nonce)
		}
		return runVerifyCommittedTreeEnv(gateCtx, cfg.verifyCmd, repoDir, headSHA, timeout, nil, env...)
	}

	// (d) Verify against the committed scope-only tree.
	// nil scope set = the FULL verify form (#3315); only the slice-gate hook
	// above may narrow it.
	events = append(events, hostProbe.sample(ctx)...)
	ev, out, outcome, disp := verifyOnce()
	events = append(events, stampVerifyRunChangeID(ev, changeID))
	takeSliceDecision()

	// Infrastructure-failure absorb (#972, widened by #2645): a failed verify
	// whose output carries a diff-independent infra signature
	// (isVerifyInfraFailure) is re-run
	// ONCE against the SAME throwaway headSHA — still before the reset --soft
	// below, so the (e)/(f) invariants are untouched. Both verify_run events
	// plus the verify_infra_flake_retry event ship in the trace. Only if the
	// retry also fails does the gate classify the failure at (f) — as
	// ErrVerifyInfraFailure when the signature persists, ErrCommittedTestsFailed
	// otherwise; the single-shot gate has no loop, so the retry is inherently
	// once-per-stage.
	// A never-executed gate (ADR-063 / #2134, #3448) never enters the absorb:
	// a refusal's selection is fixed for the process, so a re-run would refuse
	// identically, and an unavailable container host does not come back
	// inside one re-run. Both are read from the out-of-band disposition —
	// never from the output text — and classified at (f) as category C.
	// A timed-out gate (#3383) never enters the absorb either: the output
	// is a no-verdict fragment, and a re-run would cost another full
	// executor.verify.timeout. It is logged here so the trace carries the
	// verify_gate_timed_out event beside the verify_run it describes.
	// An OOM-attested gate (#5807, ADR-102 A2, gateOOMKilled) is re-derived
	// beside timedOut after EVERY execution below and never enters the absorb
	// either (A2.2: no in-place re-run): the runtime attested the container
	// was killed, so the output is a no-verdict fragment.
	refused := outcome == "failed" && disp == gateRefused
	unavailable := outcome == "failed" && disp.hostUnavailable()
	timedOut := outcome == "failed" && disp == gateTimedOut
	oomKilled := outcome == "failed" && disp == gateOOMKilled
	verifyAttempts := 1
	if timedOut {
		events = append(events, logVerifyGateTimedOut(logSink, cfg, verifyAttempts, gateForm(), timeout))
	}
	if oomKilled {
		events = append(events, logVerifyGateOOMKilled(logSink, cfg, verifyAttempts, gateForm()))
	}
	// Verify-lock contention (#3948) and temporary failure (#4022), both read
	// from the exit-code disposition: exit 73 (gateLockRefused) and exit 75
	// (gateTempFail) were never judged. Re-run against the SAME throwaway
	// headSHA (still before the reset --soft, so the (e)/(f) invariants are
	// untouched) while the matching counter admits a re-run, re-deriving the
	// dispositions from the LAST run. It runs BEFORE the infra absorb and never
	// spends it: a gate still refused / still exiting 75 classifies at (f) as
	// ErrVerifyInfraFailure + errVerifyLockContended / errVerifyTempFail.
	var (
		lockState     verifyLockContention
		tempFailState verifyTempFail
	)
	lockContended, tempFailed := false, false
	for outcome == "failed" && (disp == gateLockRefused || disp == gateTempFail) {
		if disp == gateLockRefused {
			if !lockState.admit(ctx, timeout) {
				lockContended = true
				events = append(events, logVerifyLockContended(logSink, cfg, 1, verifyAttempts, &lockState))
				break
			}
			events = append(events, logVerifyLockContendedRerun(logSink, cfg, 1, lockState.reruns))
		} else {
			if !tempFailState.admit() {
				tempFailed = true
				events = append(events, logVerifyTempFailed(logSink, cfg, 1, verifyAttempts))
				break
			}
			events = append(events, logVerifyTempFailRerun(logSink, cfg, 1, tempFailState.reruns))
		}
		events = append(events, hostProbe.sample(ctx)...)
		ev, out, outcome, disp = verifyOnce()
		events = append(events, stampVerifyRunChangeID(ev, changeID))
		takeSliceDecision()
		verifyAttempts++
		refused = outcome == "failed" && disp == gateRefused
		unavailable = outcome == "failed" && disp.hostUnavailable()
		timedOut = outcome == "failed" && disp == gateTimedOut
		oomKilled = outcome == "failed" && disp == gateOOMKilled
		if timedOut {
			events = append(events, logVerifyGateTimedOut(logSink, cfg, verifyAttempts, gateForm(), timeout))
		}
		if oomKilled {
			events = append(events, logVerifyGateOOMKilled(logSink, cfg, verifyAttempts, gateForm()))
		}
	}
	if !lockContended && !tempFailed && !refused && !unavailable && !timedOut && !oomKilled && outcome == "failed" && isVerifyInfraFailure(out) {
		const detail = "diff-independent infrastructure-failure signature in verify output (see isVerifyInfraFailure); re-running verify once"
		_, _ = fmt.Fprintf(logSink,
			`{"event":"verify_infra_flake_retry","run_id":%q,"stage_id":%q,"iteration":%d,"detail":%q}`+"\n",
			cfg.runID, cfg.stageID, 1, detail)
		events = append(events, agent.Event{
			Kind: "verify_infra_flake_retry",
			Payload: agent.MakePayload(map[string]any{
				"iteration": 1,
				"detail":    detail,
			}),
		})
		events = append(events, hostProbe.sample(ctx)...)
		ev, out, outcome, disp = verifyOnce()
		events = append(events, stampVerifyRunChangeID(ev, changeID))
		takeSliceDecision()
		// The re-run's own disposition decides (f): a host that went away
		// between the two runs is classified as unavailable, not as a red
		// tree, and an absorb re-run that itself timed out is a timed-out
		// gate (#3383 — the LAST execution's disposition governs).
		refused = outcome == "failed" && disp == gateRefused
		unavailable = outcome == "failed" && disp.hostUnavailable()
		verifyAttempts++
		timedOut = outcome == "failed" && disp == gateTimedOut
		oomKilled = outcome == "failed" && disp == gateOOMKilled
		if timedOut {
			events = append(events, logVerifyGateTimedOut(logSink, cfg, verifyAttempts, gateForm(), timeout))
		}
		if oomKilled {
			events = append(events, logVerifyGateOOMKilled(logSink, cfg, verifyAttempts, gateForm()))
		}
	}
	// A gate that never ran the command (outcome "skipped", #3983) is re-run
	// ONCE against the same headSHA when the cause is the gate's own
	// infrastructure (reverifySkipGateInfraDetail); a skip that survives is
	// classified at (f) — never the tolerant pass it used to be.
	if skipDetail, infra := reverifySkipGateInfraDetail(ctx, ev, disp); outcome == "skipped" && infra {
		events = append(events, logVerifyGateSkippedRerun(logSink, cfg, 1, skipDetail))
		events = append(events, hostProbe.sample(ctx)...)
		ev, out, outcome, disp = verifyOnce()
		events = append(events, stampVerifyRunChangeID(ev, changeID))
		takeSliceDecision()
		verifyAttempts++
		refused = outcome == "failed" && disp == gateRefused
		unavailable = outcome == "failed" && disp.hostUnavailable()
		timedOut = outcome == "failed" && disp == gateTimedOut
		oomKilled = outcome == "failed" && disp == gateOOMKilled
		if timedOut {
			events = append(events, logVerifyGateTimedOut(logSink, cfg, verifyAttempts, gateForm(), timeout))
		}
		if oomKilled {
			events = append(events, logVerifyGateOOMKilled(logSink, cfg, verifyAttempts, gateForm()))
		}
	}

	// Capture the verified tree's object hash BEFORE the reset (#960). Only a
	// real pass earns a verified tree; every other path returns empty
	// (no enforcement). The fail-closed decision on a capture error is made
	// AFTER the reset below — the throwaway commit must be undone either way.
	var verifiedTreeSHA string
	var treeErr error
	if outcome == "passed" {
		verifiedTreeSHA, treeErr = gitRevParseTreeOf(ctx, repoDir, headSHA)
	}

	// (e) ALWAYS undo the throwaway commit so the working tree + index survive
	// for openPRAndShipArtifact's real commit. A reset failure here is FATAL:
	// HEAD is left on the throwaway commit and the real push would stack on top,
	// pushing the WIP commit into the PR. Do NOT swallow it to a skip (#802
	// approval condition) — propagate it so the stage fails loudly.
	if rerr := gitResetSoftHEAD1(ctx, repoDir); rerr != nil {
		return events, "", rerr
	}

	// Fail closed on a passed-but-unresolvable verified tree (#960 approval
	// condition): downgrading to empty would silently disable the pre-push
	// invariant for a gate that DID pass — an inconsistent state, never a
	// tolerated one. Wrapped so it classifies category-B like its siblings.
	if outcome == "passed" && treeErr != nil {
		return events, "", fmt.Errorf("%w: committed-tree gate passed for %s but its verified tree could not be resolved: %v",
			gitops.ErrPushedTreeNotVerified, headSHA, treeErr)
	}

	// (f) Non-zero exit blocks as category-B, symmetric with #800. A "skipped"
	// gate is category C after its one re-run (#3983, below the failed arms).
	// EXCEPT (#2645): a failure whose output STILL carries a diff-independent
	// infra signature after the absorb above already re-ran it once is not a
	// red tree — it is category-C infrastructure, so it wraps
	// ErrVerifyInfraFailure and the stage stays retryable in place. A failure
	// matching no infra signature keeps ErrCommittedTestsFailed verbatim.
	if outcome == "failed" {
		if refused {
			// Category C (retryable in place), distinguishable from an infra
			// flake by errGateIsolationRefused: the gate never executed.
			return events, "", fmt.Errorf("%w: %w: committed tree verify command %q was refused by gate isolation: %s",
				gitops.ErrVerifyInfraFailure, errGateIsolationRefused, cfg.verifyCmd, strings.TrimSpace(out))
		}
		if unavailable {
			// Category C (retryable in place), distinguishable from both a
			// refusal and an infra flake by errGateContainerUnavailable: the
			// container path failed on the HOST before the gate executed.
			return events, "", fmt.Errorf("%w: %w: committed tree verify command %q could not be executed by the gate container: %s",
				gitops.ErrVerifyInfraFailure, errGateContainerUnavailable, cfg.verifyCmd, strings.TrimSpace(out))
		}
		if timedOut {
			// Category C (retryable in place): the runner's own deadline
			// killed the gate before a verdict (#3383). Ahead of the infra
			// signature check so a timed-out fragment that happens to carry
			// an infra literal is still reported as what it is. The output
			// already ends with the trailer.
			return events, "", fmt.Errorf("%w: %w: %s\n%s",
				gitops.ErrVerifyInfraFailure, errVerifyGateTimedOut, gateTimedOutReason(ctx, cfg.verifyCmd, gateForm(), timeout, verifyAttempts), out)
		}
		if oomKilled {
			// Category C (retryable in place once FISHHAWK_GATE_MEMORY is
			// raised or unset): the runtime attested the gate container was
			// OOM-killed (#5807, ADR-102 A2), so no verdict was reached.
			// Never ErrCommittedTestsFailed. The error text BEGINS with
			// verifyGateOOMKilledLead (run() appends to it) and resolves
			// ErrVerifyInfraFailure + errVerifyGateOOMKilled through
			// errors.Is; the output already ends with the OOM trailer. Ahead
			// of the lock / temp-fail / infra / host-overload arms because it
			// names the more specific, runtime-attested cause.
			return events, "", newGateOOMKilledError(gateOOMKilledReason(cfg.verifyCmd, gateForm()), out)
		}
		if disp == gateLockRefused {
			// Category C (retryable in place): the verify command kept exiting
			// 73 through every admitted re-run, so the tree was never judged
			// (#3948, #4022). Ahead of the infra signature check because it
			// names the more specific cause.
			return events, "", fmt.Errorf("%w: %w: %s\n%s",
				gitops.ErrVerifyInfraFailure, errVerifyLockContended, lockState.reason(cfg.verifyCmd, verifyAttempts, timeout), out)
		}
		if disp == gateTempFail {
			// Category C (retryable in place): the verify command kept exiting
			// 75 (EX_TEMPFAIL) through every admitted re-run (#4022).
			return events, "", fmt.Errorf("%w: %w: %s\n%s",
				gitops.ErrVerifyInfraFailure, errVerifyTempFail, verifyTempFailReason(cfg.verifyCmd, verifyAttempts), out)
		}
		if isVerifyInfraFailure(out) {
			return events, "", fmt.Errorf("%w: committed tree verify command %q failed for an infrastructure reason: %s; %d file(s) outside scope are build/test-required: %s\n%s",
				gitops.ErrVerifyInfraFailure, cfg.verifyCmd, verifyFailureExcerpt(out), len(drift), strings.Join(drift, ", "), out)
		}
		if hostProbe.overloaded() {
			// HOST OVERLOADED (#3663): the gate failed while the host was far
			// above its core count — infrastructure, not a red tree. Wrapping
			// ErrVerifyInfraFailure is what makes committedGateFailureCategory
			// resolve it to category C (retryable in place). The gate output is
			// preserved verbatim after the lead so the reviewer still sees the
			// real test failures. Placed LAST among the (f) arms: refused,
			// unavailable, timedOut and the persistent infra signature each name
			// a more specific cause.
			return events, "", fmt.Errorf("%w: %s\n%s",
				gitops.ErrVerifyInfraFailure, hostProbe.reason(), out)
		}
		return events, "", fmt.Errorf("%w: committed tree verify command %q failed; %d file(s) outside scope are build/test-required: %s\n%s",
			gitops.ErrCommittedTestsFailed, cfg.verifyCmd, len(drift), strings.Join(drift, ", "), out)
	}
	if outcome != "passed" {
		// The gate never ran the verify command (#3983): not a pass, so no
		// verified tree, and not a red tree — category C, retryable in place.
		return events, "", fmt.Errorf("%w: %w: %s",
			gitops.ErrVerifyInfraFailure, errVerifyGateSkipped, verifyGateSkippedReason(cfg.verifyCmd, skippedVerifyRunOutput(ev)))
	}
	if attest != nil {
		*attest = patchCoverageFromVerify(gateForm(), nonce, out, false)
	}
	return events, verifiedTreeSHA, nil
}

// verifyFixOutputHeadBytes / verifyFixOutputTailBytes bound the verify output
// embedded in the fix prompt (#3408). Both adapters pass the whole prompt to
// the agent as ONE argv string, and Linux caps a single execve argument at
// MAX_ARG_STRLEN (32 pages, 128 KiB on 4 KiB pages) while macOS caps the total
// argv+envp at kern.argmax (1 MiB). The head keeps a lint-first abort (verify
// runs lint first and stops on it); the tail keeps the last `--- FAIL` /
// `FAIL pkg` lines; verifyFixOutputSignalBytes keeps every failure-signal line
// from the ELIDED middle (#4036 — a long multi-module output used to bury the
// failing test name there). The excerpt is therefore bounded by
// head(16)+signal(16)+tail(48) = 80 KiB plus fixed framing, which with the
// ~5 KiB scope/recipe blocks verifyFixPrompt appends stays under the Linux
// per-string limit. The full output stays on the verify_run trace event.
const (
	verifyFixOutputHeadBytes = 16 << 10
	verifyFixOutputTailBytes = 48 << 10
	// verifyFixOutputSignalBytes is the separate budget for failure-signal
	// lines (plus context) retained from the elided middle (#4036).
	verifyFixOutputSignalBytes = 16 << 10
	// verifyFixOutputTailFloorBytes is the minimum tail the line-snap below may
	// keep before falling back to the raw byte window (#3431). A degenerate
	// window whose only newline is its final byte (e.g. one very long
	// once-terminated line filling the tail) would otherwise snap to 0 kept
	// bytes and elide the failure lines the tail exists to preserve.
	verifyFixOutputTailFloorBytes = 4 << 10
)

// boundVerifyFixOutput returns out unchanged (elided=0) when it fits within
// head+tail bytes; otherwise the first head bytes and the last tail bytes.
// The head is snapped to a line boundary inside its window when one exists.
// The tail is snapped to a line boundary inside its window when one exists
// AND the snap keeps at least verifyFixOutputTailFloorBytes; otherwise the
// raw tail byte window is kept instead. Either way the retained tail never
// exceeds the original tail-byte window. A window with no newline likewise
// keeps its raw byte slice so the bound holds regardless of content.
//
// When the elided middle carries failure-signal lines (#4036,
// retainFailureSignalLines), they are kept with a little context inside a
// separate verifyFixOutputSignalBytes budget, framed between the marker and
// the tail, and the marker states how many were retained (and omitted over
// budget); elided then excludes the retained source bytes. A middle with no
// signal line returns exactly the pre-#4036 excerpt, byte for byte.
func boundVerifyFixOutput(out string) (excerpt string, elided int) {
	const head, tail = verifyFixOutputHeadBytes, verifyFixOutputTailBytes
	if len(out) <= head+tail {
		return out, 0
	}
	headEnd := head
	if i := strings.LastIndexByte(out[:head], '\n'); i >= 0 {
		headEnd = i + 1
	}
	rawTailStart := len(out) - tail
	tailStart := rawTailStart
	if i := strings.IndexByte(out[tailStart:], '\n'); i >= 0 {
		tailStart += i + 1
	}
	if len(out)-tailStart < verifyFixOutputTailFloorBytes {
		tailStart = rawTailStart
	}
	elided = tailStart - headEnd
	block, retained, kept, omitted := retainFailureSignalLines(out[headEnd:tailStart], verifyFixOutputSignalBytes)
	if block == "" {
		marker := fmt.Sprintf("[... %d bytes of verify output elided here so the fix prompt fits the OS argument-size limit; the first %d and last %d bytes are kept — re-run the command yourself for the full output ...]\n",
			elided, headEnd, len(out)-tailStart)
		return out[:headEnd] + marker + out[tailStart:], elided
	}
	elided -= retained
	over := ""
	if omitted > 0 {
		over = fmt.Sprintf(" (%d more omitted over the %d-byte budget)", omitted, verifyFixOutputSignalBytes)
	}
	marker := fmt.Sprintf("[... %d bytes of verify output elided here so the fix prompt fits the OS argument-size limit; the first %d and last %d bytes are kept, and %d failure-signal line(s) from the elided region are retained below with context%s — re-run the command yourself for the full output ...]\n",
		elided, headEnd, len(out)-tailStart, kept, over)
	return out[:headEnd] + marker +
		verifyFixRetainedSignalOpen + "\n" + block + verifyFixRetainedSignalClose + "\n" +
		out[tailStart:], elided
}

// The frame around the failure-signal block boundVerifyFixOutput retains from
// the elided middle (#4036).
const (
	verifyFixRetainedSignalOpen  = "[retained failure-signal lines from the elided region:]"
	verifyFixRetainedSignalClose = "[end of retained failure-signal lines]"
)

// verifyFixPrompt builds the fix-iteration prompt fed back to the agent when
// the committed-tree verify command fails. It embeds the failing command and
// its captured output — BOUNDED through boundVerifyFixOutput so no caller can
// build a fix prompt the OS refuses to spawn (#3408) — and instructs the agent
// to make the tests pass without relying on files outside the approved scope.
// It returns the prompt and the number of output bytes elided (0 when the
// output fit).
//
// The prompt names the EFFECTIVE scope explicitly (#3390): the fix agent is a
// FRESH invocation that never saw the original prompt's scope list, and the
// fold (refreshScopeAmendments) runs BEFORE this loop, so a path an operator
// granted mid-stage is editable here yet was invisible to the agent — run
// faf4cf76 spent both fix iterations without touching the granted file. When
// scope is non-empty it is listed as the only editable set; when it is empty
// (the `git add -A` fallback) the section is omitted. When granted is
// non-empty a GRANTED MID-STAGE block names each amendment id, its paths and
// the operator's decision_reason (trusted operator text, the same standing as
// an approval condition); the agent-authored amendment `reason` is
// deliberately NOT rendered so untrusted agent prose is never re-injected
// into a later invocation.
//
// outOfScope (#3410) is the detector's list of repo-relative paths the verify
// output names that exist on disk but are NOT in the effective scope — the
// exact shape of the completeness test's `add them to
// backend/internal/audit/categories.go`. When non-empty an OUT-OF-SCOPE PATHS
// block names each and tells the agent to file a mid-stage scope amendment
// rather than retry an in-scope workaround. In the effective-scope form (scope
// non-empty) the compact amendment recipe is rendered ALWAYS — the fix agent
// never saw writeScopeAmendments (the #3390 class), and fixInv inherits
// baseInv.Env so FISHHAWK_API_TOKEN / FISHHAWK_BACKEND_URL are present. The
// empty-scope `git add -A` fallback renders neither — the OUT-OF-SCOPE block
// is gated on a non-empty scope here AND the detector returns nil for an
// empty scope, so a non-empty outOfScope argument with an empty scope is
// ignored rather than rendered as a restriction on an editable tree. Both
// blocks are fixed-size (~1.5 KiB), so the #3408 bound is untouched.
func verifyFixPrompt(verifyCmd, output string, scope []upload.ScopeFile, granted []upload.ScopeAmendment, outOfScope []string) (prompt string, elidedBytes int) {
	excerpt, elided := boundVerifyFixOutput(output)
	var b strings.Builder
	fmt.Fprintf(&b, `The verify command failed against the committed scope-only tree.

Command:
%s

Output:
%s
`, verifyCmd, excerpt)

	if scopeLines := renderEffectiveScope(scope); scopeLines != "" {
		b.WriteString("\n" + verifyFixEffectiveScopeHeader + "\n")
		b.WriteString(scopeLines)
	}
	if grantLines := renderGrantedAmendments(granted); grantLines != "" {
		b.WriteString("\n" + verifyFixGrantedMarker + "\n")
		b.WriteString(grantLines)
		b.WriteString(`These paths were added to your scope by an OPERATOR DECISION after the
original prompt was written and are in force for this fix. If the failure
above is what the amendment was requested to fix, make the edit in the granted
file now. Do not work around it in another file, and do not treat the grant as
pending or denied.
`)
	}
	// Both #3410 blocks are gated on a non-empty scope: in the empty-scope
	// `git add -A` fallback the whole tree is editable, so an OUT-OF-SCOPE
	// block would forbid edits the agent can and should make and point at a
	// "(recipe below)" that is never rendered. The detector already returns
	// nil for an empty scope; this gate keeps the renderer honest on its own.
	if len(scope) > 0 {
		if oos := renderOutOfScopePaths(outOfScope); oos != "" {
			b.WriteString("\n" + oos)
		}
		b.WriteString("\n" + renderFixScopeAmendmentRecipe())
	}

	allowed := "the files you are\nalready allowed to change (the approved scope)"
	amend := ""
	if len(scope) > 0 {
		allowed = "the files listed under\n\"Effective scope\" above"
		amend = " — or, when the fix genuinely needs a file outside that list, file a\nscope amendment as described above rather than retrying"
	}
	fmt.Fprintf(&b, `
Edit the code so this command passes. The fix must live in %s — a change that only works
because of an out-of-scope file will be dropped when the commit is scoped and
will fail verification again. Make the smallest change that turns the command
green%s.`, allowed, amend)
	return b.String(), elided
}

// verifyFixGrantedMarker heads the GRANTED MID-STAGE block of the fix prompt
// (#3390). A named constant so the e2e prompt assertions and the renderer
// cannot drift apart.
const verifyFixGrantedMarker = "GRANTED MID-STAGE — approved scope amendment(s) now IN FORCE:"

// verifyFixEffectiveScopeHeader heads the effective-scope list of the fix
// prompt (#3390), rendered only when the scope is non-empty.
const verifyFixEffectiveScopeHeader = "Effective scope — the ONLY files you may edit:"

// renderEffectiveScope renders one `- <path> (<operation>)` line per
// non-empty scope path, in scope order. Empty when the scope is empty (the
// `git add -A` fallback), so the caller omits the section.
func renderEffectiveScope(scope []upload.ScopeFile) string {
	var b strings.Builder
	for _, f := range scope {
		if f.Path == "" {
			continue
		}
		if f.Operation != "" {
			fmt.Fprintf(&b, "- %s (%s)\n", f.Path, f.Operation)
		} else {
			fmt.Fprintf(&b, "- %s\n", f.Path)
		}
	}
	return b.String()
}

// renderGrantedAmendments renders one line per approved amendment —
// `- amendment <id> granted <path> (<op>)[, <path> (<op>)...]` — followed by
// `  Operator decision reason: <decision_reason>` only when the operator left
// one. An amendment with zero non-empty paths renders its id alone,
// mirroring annotateUndecidedAmendmentFailure. Empty for an empty list.
func renderGrantedAmendments(granted []upload.ScopeAmendment) string {
	var b strings.Builder
	for _, a := range granted {
		paths := renderAmendmentPaths(a.Paths)
		if len(paths) == 0 {
			fmt.Fprintf(&b, "- amendment %s\n", a.ID)
		} else {
			fmt.Fprintf(&b, "- amendment %s granted %s\n", a.ID, strings.Join(paths, ", "))
		}
		if a.DecisionReason != "" {
			fmt.Fprintf(&b, "  Operator decision reason: %s\n", a.DecisionReason)
		}
	}
	return b.String()
}

// renderAmendmentPaths formats each non-empty amendment path as
// `<path> (<op>)` (the parenthetical omitted when the operation is empty).
func renderAmendmentPaths(paths []upload.ScopeAmendmentPath) []string {
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		if p.Path == "" {
			continue
		}
		if p.Operation != "" {
			out = append(out, fmt.Sprintf("%s (%s)", p.Path, p.Operation))
		} else {
			out = append(out, p.Path)
		}
	}
	return out
}

// baseRebaseConflictPrompt builds the re-invoke prompt fed to the agent when
// its working-tree edits could not be reapplied onto the freshly-fetched base
// (#989): a sibling's shared-branch commit (or an advanced origin/<base>)
// landed lines the agent also touched, so the snapshot re-apply (`git stash
// apply <sha>` of the stage's refs/fishhawk/stash/<stage> commit, ADR-115 D2)
// conflicted and was cleanly aborted. The agent is re-invoked ONCE on the updated base — which
// already contains the newer commits — with the captured conflict context.
// detail may be nil (a plain ErrBaseRebaseConflict with no typed context, or
// a capture-degraded error); the prompt then omits the context sections.
//
// It also RE-REQUESTS both agent handoffs by absolute keyed path (#2840, the
// issue's option 3): attempt 1's openPRAndShipArtifact already consumed them
// (both loaders are delete-after-read), so a re-invoked agent that writes
// nothing would otherwise ship the placeholder title/body/commit message. The
// paths are built from the runner's OWN pullRequestDescriptionPath /
// implementCommitMessagePath helpers, so the prompt can never name a path the
// runner does not read. This is belt-and-braces: cfg.handoff already closes the
// hole when the agent does not comply, and prefer-fresh means a compliant
// agent's re-written text still wins over the memo.
func baseRebaseConflictPrompt(cfg config, detail *gitops.BaseRebaseConflictError) string {
	var b strings.Builder
	b.WriteString(`Your previous edits did NOT land: the base branch moved while you worked —
sibling or base commits landed after you started, and re-applying your changes
onto the updated base produced a merge conflict. Your working tree is now
checked out on the UPDATED base, which already contains those newer commits.

Re-land your full original slice on top of the current tree:
- Preserve the changes already committed on the current base (a sibling's
  work). For additive conflicts where both sides added at the same place,
  keep BOTH sides.
- Never revert or overwrite committed work.
- Stay within the approved scope.files — edit only the files you were already
  allowed to change.
`)
	fmt.Fprintf(&b, `
Re-write BOTH of your handoff files. The ones you wrote on the previous attempt
were CONSUMED by the attempt that failed, so they no longer exist on disk:
- The pull-request description (first line the Conventional Commits title, blank
  line, then the markdown body ending with your `+"`Closes #N`"+` line):
  %s
- The initial commit message (Conventional Commits header, blank line, body):
  %s
`, pullRequestDescriptionPath(cfg.runID, cfg.stageID), implementCommitMessagePath(cfg.runID, cfg.stageID))
	if detail == nil {
		return b.String()
	}
	if len(detail.ConflictPaths) > 0 {
		b.WriteString("\nConflicted paths:\n")
		for _, p := range detail.ConflictPaths {
			b.WriteString("- " + p + "\n")
		}
	}
	if detail.ConflictHunks != "" {
		b.WriteString("\nConflicting hunks (git diff of the aborted re-apply; the upstream side is the updated base, the stashed side is your previous edits):\n```\n")
		b.WriteString(detail.ConflictHunks)
		b.WriteString("\n```\n")
	}
	if detail.StashPatch != "" {
		b.WriteString("\nYour previous (un-landed) changes as a patch:\n```\n")
		b.WriteString(detail.StashPatch)
		b.WriteString("\n```\n")
	}
	return b.String()
}

// reinvokeOnBaseRebaseConflict is the bounded single agent re-invoke on a
// snapshot-reapply base conflict (#989, proposal 1). The first
// openPRAndShipArtifact attempt failed with ErrBaseRebaseConflict: the agent's
// edits were saved as a stash-shaped snapshot commit (named in the error's
// SnapshotSHA, never on the shared stash stack — ADR-115 D2, #4648), the
// half-applied restore was cleanly aborted, and the local run-branch ref points at the freshly-fetched
// base. This handler re-checks-out that branch and re-invokes the agent with
// the captured conflict context so it re-lands its slice on top of the moved
// base; the caller then retries openPRAndShipArtifact exactly once. The
// re-landed tree differs from the gate-verified tree, so the #960
// verified_tree_mismatch path runs its single strict re-verify on the retry —
// only an explicit pass reaches origin (#969 stamps the re-verified tree).
//
// Returns nil when the agent re-invocation succeeded (events/tokens/model are
// accumulated into res). A non-nil error — checkout failure, infra-retry
// exhaustion (the maxFixInvokeInfraRetries pattern, #804), or the agent
// completing with OK=false (it declined or failed semantically; its trace is
// still accumulated) — means the re-invoke did not produce a usable re-land;
// the caller falls through to the unchanged category-B failure path with the
// ORIGINAL conflict error rather than retrying the push with a tree the agent
// itself did not vouch for.
func reinvokeOnBaseRebaseConflict(ctx context.Context, cfg config, invoker agent.Invoker, baseInv agent.Invocation, res *agent.Result, conflictErr error, logSink io.Writer) error {
	invoker = &stageInvoker{Invoker: invoker, cfg: &cfg}
	repoDir := cfg.workingDir
	if repoDir == "" {
		repoDir = "."
	}
	routing, err := resolveImplementBranchRouting(ctx, cfg, repoDir, resolveImplementBaseRef(cfg))
	if err != nil {
		return err
	}

	// Extract the typed conflict context. Best-effort: a plain
	// ErrBaseRebaseConflict with no typed wrapper still re-invokes, with the
	// prompt's context sections omitted.
	var detail *gitops.BaseRebaseConflictError
	_ = errors.As(conflictErr, &detail)
	var conflictPaths []string
	if detail != nil {
		conflictPaths = detail.ConflictPaths
	}

	const stashNote = "attempt 1's edits are the snapshot commit named in the conflict error (recoverable with `git stash apply <sha>` until git prunes it), not a stash-stack entry; the re-invoke re-lands the slice as fresh working-tree edits"
	pathsJSON, _ := json.Marshal(conflictPaths)
	_, _ = fmt.Fprintf(logSink,
		`{"event":"base_rebase_conflict_reinvoke","run_id":%q,"stage_id":%q,"branch":%q,"conflict_paths":%s,"note":%q}`+"\n",
		cfg.runID, cfg.stageID, routing.branch, pathsJSON, stashNote)
	res.Events = append(res.Events, agent.Event{
		Kind: "base_rebase_conflict_reinvoke",
		Payload: agent.MakePayload(map[string]any{
			"branch":         routing.branch,
			"conflict_paths": conflictPaths,
			"note":           stashNote,
		}),
	})

	// Put the agent on the fresh base: the run-branch ref already points at
	// the fetched tip (see the function comment), so a plain forced checkout
	// suffices — no fetch, no auth.
	if err := checkoutRunBranch(ctx, repoDir, routing.branch); err != nil {
		return fmt.Errorf("base-rebase re-invoke: checkout run branch %s: %w", routing.branch, err)
	}

	reinvokeInv := baseInv
	reinvokeInv.Prompt = baseRebaseConflictPrompt(cfg, detail)

	// Bounded infra-retry on the re-invocation, mirroring the verify-fix
	// loop's maxFixInvokeInfraRetries pattern (#804): a transient agent-API/
	// transport failure is retried in place, never silently — each failed
	// attempt emits a base_rebase_reinvoke_error log line AND an auditable
	// trace event. Only a successful invoke contributes events/tokens/model.
	var (
		reRes agent.Result
		reErr error
	)
	for attempt := 1; attempt <= maxFixInvokeInfraRetries; attempt++ {
		// #4023: the re-land is an agent phase of its own.
		stagePhasesFrom(ctx).beginAgent()
		// A child starts a new generation, including on an infra retry.
		// Clear both disk candidates. Never replay a prior PR on a miss.
		if cfg.decomposedFromRunID != "" {
			if !sweepStalePullRequestDescription(cfg, logSink) {
				return errors.New("base-rebase re-invoke: cannot clear stale child PR handoff")
			}
			// Preserve only the commit-message memo across generations.
			if h := cfg.handoff; h != nil {
				*h = agentHandoff{cmSubject: h.cmSubject, cmBody: h.cmBody, cmStored: h.cmStored}
			}
		}
		reRes, reErr = invoker.Invoke(ctx, reinvokeInv)
		if reErr == nil {
			break
		}
		_, _ = fmt.Fprintf(logSink,
			`{"event":"base_rebase_reinvoke_error","run_id":%q,"stage_id":%q,"attempt":%d,"detail":%q}`+"\n",
			cfg.runID, cfg.stageID, attempt, reErr.Error())
		res.Events = append(res.Events, agent.Event{
			Kind: "base_rebase_reinvoke_error",
			Payload: agent.MakePayload(map[string]any{
				"attempt": attempt,
				"detail":  reErr.Error(),
			}),
		})
		// #5412 (approval condition 4): never retry the wait-poll bound.
		if errors.Is(reErr, agent.ErrAmendmentWaitExpired) {
			return fmt.Errorf("base-rebase re-invoke: the agent exceeded the sanctioned scope-amendment wait-poll bound: %w", reErr)
		}
	}
	// #4023: the re-land agent has exited, so the retried push's #960 strict
	// re-verify runs in a FRESH gate phase with its full budget.
	stagePhasesFrom(ctx).beginGate()
	if reErr != nil {
		return fmt.Errorf("base-rebase re-invoke: agent invocation failed after %d attempts: %w",
			maxFixInvokeInfraRetries, reErr)
	}
	res.Events = append(res.Events, reRes.Events...)
	res.TokensUsed += reRes.TokensUsed
	res.InputTokens += reRes.InputTokens
	res.OutputTokens += reRes.OutputTokens
	// Aggregate the cache buckets across the base-rebase re-invoke too
	// (#1349) — a dropped += would silently under-count cache spend across
	// retries.
	res.CacheReadInputTokens += reRes.CacheReadInputTokens
	res.CacheWriteInputTokens += reRes.CacheWriteInputTokens
	if reRes.Model != "" {
		res.Model = reRes.Model
	}
	if !reRes.OK {
		// The invocation completed but the agent reported failure (declined,
		// errored mid-run, produced no usable re-land). Retrying the push on
		// such a tree could ship partial or unchanged work — abort instead.
		return fmt.Errorf("base-rebase re-invoke: agent completed without success (category %s): %s",
			reRes.FailureCategory, reRes.FailureReason)
	}
	return nil
}

// runVerifyCommittedTree runs the verify command against the committed HEAD
// SHA in an isolated throwaway checkout (#651): since ADR-063 / #2134 an
// INDEPENDENT `--no-hardlinks` clone (materializeGateCheckout), no longer a
// `git worktree add --detach` of the primary, so the verify command sees the
// drift-excluded committed tree — not the dirty working tree — and anything
// it plants (a ref, a hook) stays in the clone. It emits a
// verify_run event carrying the committed head_sha + tree_sha and returns the
// captured output plus an explicit outcome string: "passed" (command exited
// zero), "failed" (non-zero exit), or "skipped" (gate infra never ran the
// command). The outcome replaces the former lossy ok bool, whose infra paths
// returned true indistinguishably from a real pass — the verified-SHA
// invariant's strict re-verify (#960) needs "passed" to be unambiguous.
//
// Setpgid + cmd.Cancel kill the whole process group on context cancellation
// so the verify command's grandchildren (e.g. `go test` subprocesses) don't
// keep the output pipe open and block CombinedOutput — the same hazard
// runVerifyGate handles. A temp-dir or clone failure (infra) returns
// outcome "skipped"; every gate call site treats it as not-verified (#3983):
// one re-run, then category C, never a pass.
//
// scopePkgs (#3315) is the repo-relative package set the verify command should
// narrow its test loop to, as derived by verifyScopePackages. A NON-EMPTY set
// runs the SCOPED form (FISHHAWK_VERIFY_PACKAGES injected); an EMPTY set — nil,
// a non-Go scope, or an undecodable path — runs the FULL form with the variable
// ABSENT, which is the fail-safe direction and byte-identical to the pre-#3315
// invocation. Every invocation, scoped or full, carries the verify-lock owner
// marker so the runner's gate waits for a live agent-shell verify rather than
// racing it. Both are injected AFTER sanitization through runBoundedGateArgv's
// extraEnv, so neither can be inherited from the ambient environment.
//
// The scoped form is NOT authoritative: runVerifyFixLoop re-verifies the same
// committed SHA with the FULL form before reporting success, and it is that
// full run's tree that supplies the #960 pre-push verified tree — except for
// an outside-only flake absorbed at exhaustion (#4229), whose verified tree
// is the failed full run's tree after one passing scoped re-run.
//
// The FOURTH value is the gate disposition (#3448) — the out-of-band channel
// the two classifying gate sites read instead of matching a literal in the
// untrusted output: gateRefused / gateUnavailable mean the gate never
// executed for a reason the tree cannot have caused (category C at the
// gates), gateCheckoutRefused means the container seed refused the
// checkout's own metadata (tree-attributable, classified as an executed
// failure). gateTimedOut (#3383) means the gate ran but the runner's own
// deadline killed it before a verdict: the output is appended with the
// explicit verifyTimeoutTrailer (operator TEXT only — no site classifies on
// it) and the verify_run event carries timed_out:true. gateTempFail /
// gateLockRefused (#4022) mean the command exited 75 / 73 under the verify
// exit-code contract (verifyExitDisposition). The tmp-dir and clone "skipped"
// branches return gateExecuted; every committed-tree site re-runs such a skip
// once and then fails it category C verify_gate_skipped (#3983) — an
// unexecuted gate never passes.
// materializeGateCheckoutFn is runVerifyCommittedTree's checkout seam (#3948):
// production is materializeGateCheckout, byte-identically; a test swaps it to
// force the "skipped" (gate infrastructure never ran the command) outcome at a
// precise site without breaking the rest of the push path.
var materializeGateCheckoutFn = materializeGateCheckout

// flakeAbsorbBeforeRerunFn is runVerifyFixLoop's absorb test seam (#4229): nil
// in production; a test sets it to run at the top of the absorb iteration,
// before the re-stage and re-commit (e.g. to change the tree under it).
var flakeAbsorbBeforeRerunFn func()

func runVerifyCommittedTree(ctx context.Context, verifyCmd, repoDir, headSHA string, timeout time.Duration, scopePkgs []string) (agent.Event, string, string, gateDisposition) {
	return runVerifyCommittedTreeEnv(ctx, verifyCmd, repoDir, headSHA, timeout, scopePkgs)
}

// runVerifyCommittedTreeEnv is runVerifyCommittedTree plus extra runner-chosen
// "KEY=VALUE" entries appended after the scope and lock entries (#4229: the
// absorb nonce on the deciding full-form verify). runVerifyCommittedTree
// delegates here with none, so every existing caller is unchanged.
//
// No-verdict declaration (#5812): every verify_run event this function returns
// with a no-verdict disposition — the pre-spawn gate-budget exhaustion, the
// clipped and the per-exec timeout (gateTimedOut), and the final return's
// gateRefused / gateUnavailable / gateLaunchFailed / gateLockRefused — carries
// `no_verdict` from the closed vocabulary in verifynoverdict.go, stamped by
// stampVerifyRunNoVerdict. An executed verdict (gateExecuted, including the
// tolerant tmp-dir / clone "skipped" returns), gateCheckoutRefused and
// gateTempFail (exit 75) never carry it. Every committed-tree caller inherits
// the declaration with no per-site edit, but only the events a caller appends
// to the stage's trace reach the bundle's gate_evidence: the verify-fix loop
// (including the slice gate's deciding verify) and the single-shot committed
// gate do. The #960 strict re-verify records its run on the log sink after the
// bundle is sealed, and the merge-candidate verify reports through its own
// report, so neither reaches gate_evidence.
func runVerifyCommittedTreeEnv(ctx context.Context, verifyCmd, repoDir, headSHA string, timeout time.Duration, scopePkgs []string, extra ...string) (agent.Event, string, string, gateDisposition) {
	// Best-effort tree identity for the trace event: the enforcement-grade
	// capture is the gates' fail-closed gitRevParseTreeOf; an empty tree_sha
	// here only degrades the audit stamp, never the invariant.
	treeSHA, _ := gitRevParseTreeOf(ctx, repoDir, headSHA)
	// #4023: the verify runs under the gate budget left in this gate phase.
	// A spent budget times the gate out WITHOUT spawning the command (the
	// out-of-band gateTimedOut disposition, never text, #3448); otherwise a
	// remainder below timeout clips it, and the exec is bracketed so its wall
	// time is charged. A nil clock leaves timeout unclipped.
	phases := stagePhasesFrom(ctx)
	runTimeout, clipped := phases.gateVerifyTimeout(timeout)
	if clipped && runTimeout <= 0 {
		output := gateBudgetTimeoutTrailer(verifyCmd, verifyFormName(scopePkgs), phases.gateBudgetTotal(), 0, 0, "")
		return stampVerifyRunNoVerdict(verifyRunEventGateBudgetExhausted(verifyCmd, headSHA, treeSHA, output, 0, 0, phases.gateBudgetTotal()), gateTimedOut), output, "failed", gateTimedOut
	}
	parent, err := os.MkdirTemp("", "fishhawk-verify-*")
	if err != nil {
		return verifyRunEvent(verifyCmd, headSHA, treeSHA, -1, "worktree_tmp: "+err.Error(), "skipped"), "", "skipped", gateExecuted
	}
	defer func() { _ = os.RemoveAll(parent) }()
	// An independent clone, not a linked worktree (ADR-063 / #2134): a gate
	// that plants a ref or a hook writes into the throwaway tree, never the
	// primary. A materialization failure keeps the pre-#2134 outcome —
	// "skipped", with a clone: reason.
	wt, err := materializeGateCheckoutFn(ctx, repoDir, headSHA, parent)
	if err != nil {
		return verifyRunEvent(verifyCmd, headSHA, treeSHA, -1,
			"clone: "+strings.TrimSpace(err.Error()), "skipped"), "", "skipped", gateExecuted
	}
	// Slice gate (#5498): a CALL-LOCAL hook ctx (only the deciding verify of
	// a decomposition child's non-fix-up implement gate carries one) replaces
	// the package set with the slice's reverse-import reach on this clone, or
	// nil (the full form) on any refusal. After the #4023 runTimeout above and
	// before startVerify below, so the reach load is neither charged to nor
	// clipped by the gate budget; sliceReachLoadTimeout bounds it.
	if sg := sliceGateReachFrom(ctx); sg != nil {
		scopePkgs = sg.resolve(ctx, wt, treeSHA)
	}

	// Owner marker always; package set only when one was derived. verifyScopeEnv
	// returns its input UNCHANGED for an empty set, so the full form's extraEnv
	// carries exactly one entry and the packages variable is ABSENT, not empty.
	extraEnv := verifyScopeEnv(verifyLockOwnerEnv(nil), scopePkgs)
	// The clone has its OWN git common dir, so without an override
	// `scripts/test`'s lock would key there and contend with nothing (#2645
	// would reopen). Inject the PRIMARY's lock path on every host path; the
	// container path cannot see the primary's filesystem, so the variable
	// would name an unreachable file there and is left out.
	if gateIsolation.selection(ctx).Path != gateiso.PathContainer {
		extraEnv = verifyLockPathEnv(extraEnv, repoDir)
	}
	extraEnv = append(extraEnv, extra...)

	phases.startVerify()
	start := time.Now()
	// withDecidingGate marks this as a VERIFY gate: its outcome decides the
	// push or the failure, so a declared gate_container's evidence records
	// the image of the last one (E51.3 / #2136 approval condition 4).
	// withGitWorkTreeRequired: wt is a runner-materialized clone, a full git
	// work tree, so the container path preflights that git sees it at /work
	// and maps a failure to gateUnavailable, never a red verdict (#4392).
	// withLaunchMarker (#5408, ADR-102 A1): the committed-tree verify is the
	// only marked exec, so on the container path a runtime 125/126/127 before
	// the wrapper's launch marker is gateLaunchFailed, never a verdict. Diff
	// coverage, the auto-format absorb, counterfactuals, specialist jobs and
	// direct runBoundedGateCommand callers are byte-unchanged.
	output, exitCode, disp := runBoundedGateCommandDisposed(withLaunchMarker(withGitWorkTreeRequired(withDecidingGate(ctx))), verifyCmd, wt,
		filepath.Join(parent, "golangci-lint-cache"), runTimeout, extraEnv...)
	phases.endVerify()
	if disp == gateTimedOut {
		elapsed := time.Since(start)
		if clipped {
			output += gateBudgetTimeoutTrailer(verifyCmd, verifyFormName(scopePkgs), phases.gateBudgetTotal(), runTimeout, elapsed, output)
			return stampVerifyRunNoVerdict(verifyRunEventGateBudgetExhausted(verifyCmd, headSHA, treeSHA, output, runTimeout, elapsed, phases.gateBudgetTotal()), gateTimedOut), output, "failed", gateTimedOut
		}
		output += verifyTimeoutTrailer(verifyCmd, verifyFormName(scopePkgs), timeout, elapsed, output)
		return stampVerifyRunNoVerdict(verifyRunEventTimedOut(verifyCmd, headSHA, treeSHA, output, timeout, elapsed), gateTimedOut), output, "failed", gateTimedOut
	}
	outcome := "passed"
	if exitCode != 0 {
		outcome = "failed"
	}
	// The verify exit-code contract (#4022, verifyexit.go): an executed gate
	// that exited 75 / 73 is gateTempFail / gateLockRefused. The outcome stays
	// "failed" (neither is a pass).
	disp = verifyExitDisposition(exitCode, disp)
	// #5812: a no-verdict disposition (refused / unavailable / launch_failed /
	// lock_contended, the last being exit 73) is declared on the payload as
	// no_verdict; gateExecuted, gateCheckoutRefused and gateTempFail (exit 75)
	// leave it byte-identical.
	return stampVerifyRunNoVerdict(verifyRunEvent(verifyCmd, headSHA, treeSHA, exitCode, output, outcome), disp), output, outcome, disp
}

// runBoundedGateCommand executes `sh -c command` in dir under the runner's
// ONE gate-containment contract, and is the ONLY path any untrusted
// spec-supplied command takes:
//
//   - bounded: a child context with the caller's timeout,
//   - process-group killed on cancellation: Setpgid puts the child in a new
//     group and Cancel signals the whole group, because SIGKILL to the
//     direct child alone leaves grandchildren (e.g. `go test` subprocesses)
//     holding the inherited stdout pipe open, and CombinedOutput then blocks
//     forever waiting for an EOF that never comes,
//   - default-deny env: sanitizedGateEnv strips every runner credential
//     (ADR-029 / #650 item 4) so agent- and customer-authored code cannot
//     see the GitHub token, the agent API keys, or the backend token,
//   - lint-cache isolated per invocation (#1796).
//
// It returns the combined output and the exit code: 0 on success, the
// child's code on a non-zero exit, and -1 when the command could not be
// run or was killed (including the timeout), so a caller can always name
// what happened. A caller that must DISTINGUISH the runner's own timeout
// from a red exit uses the Disposed twin below, whose gateDisposition
// carries gateTimedOut out of band (#3383).
//
// Callers: the committed-tree verify gate (above, and through it the
// verify-fix loop and the #960 strict re-verify) and the diff-coverage
// measurement (#1888), both through the Disposed twin (the coverage
// measurement since #5807, to read gateOOMKilled). Do NOT add a second exec path for a new
// spec-supplied command — route it through here so containment cannot
// diverge, and do NOT widen the gate-env allow-list to make a particular
// tool work; that is a separate, explicit decision.
//
// It is implemented as a one-line delegate of runBoundedGateArgv (#3316),
// which carries the contract above; a caller holding an ARGV rather than a
// command string (the auto-format absorb) routes through the argv form
// directly, so there is still exactly ONE containment implementation.
//
// extraEnv (#3315) is a variadic list of "KEY=VALUE" entries appended AFTER
// sanitization — see runBoundedGateArgv for what that does and does not widen.
// It is variadic so every pre-existing call site stays source-compatible.
func runBoundedGateCommand(ctx context.Context, command, dir, lintCacheDir string, timeout time.Duration, extraEnv ...string) (string, int) {
	out, code, _ := runBoundedGateCommandDisposed(ctx, command, dir, lintCacheDir, timeout, extraEnv...)
	return out, code
}

// runBoundedGateCommandDisposed is runBoundedGateCommand's `sh -c` twin that
// ALSO returns the gate disposition (#3448) — the out-of-band channel the
// verify gates classify on. runBoundedGateCommand delegates here and drops
// the disposition, so there is still exactly ONE containment implementation
// (runBoundedGateArgvDisposed) and every pre-existing caller is unchanged.
func runBoundedGateCommandDisposed(ctx context.Context, command, dir, lintCacheDir string, timeout time.Duration, extraEnv ...string) (string, int, gateDisposition) {
	return runBoundedGateArgvDisposed(ctx, []string{"sh", "-c", command}, dir, lintCacheDir, timeout, extraEnv...)
}

// runBoundedGateArgv is the SHARED implementation of the gate-containment
// contract documented on runBoundedGateCommand above — bounded child context,
// Setpgid + process-group SIGKILL on cancellation, default-deny
// sanitizedGateEnv, per-invocation isolated lint cache, CombinedOutput, and
// the same 0 / child-code / -1 exit-code mapping. runBoundedGateCommand is a
// one-line delegate that passes []string{"sh", "-c", command}.
//
// It exists so a caller with an ARGV — file paths, not a command string — can
// reach the containment contract WITHOUT a shell. The autoformat absorb
// (#3316) hands the formatter a list of scope file paths; interpolating those
// into `sh -c` would let a path containing shell metacharacters inject a
// command into the runner's gate subprocess. Adding a second exec path would
// let containment diverge, which runBoundedGateCommand's doc comment forbids,
// so the shell form became a delegate of the argv form instead.
//
// argv must be non-empty; argv[0] is the executable, resolved through PATH.
// An empty argv returns ("", -1) rather than panicking.
//
// extraEnv (#3315) is a variadic list of "KEY=VALUE" entries the RUNNER injects
// into the gate child AFTER sanitization — today the scoped-verify package set
// and the verify-lock owner marker (verifyScopeEnv / verifyLockOwnerEnv). It is
// deliberately variadic so every pre-existing call site compiles byte-unchanged
// and no second exec path is introduced, which this contract forbids.
//
// It does NOT widen the containment contract: appendGateExtraEnv applies these
// entries with the same drop-then-append discipline withIsolatedLintCache uses,
// so an entry REPLACES rather than duplicates any same-named survivor, and the
// values are ones the runner chose in code — never ones inherited from the
// ambient environment, which sanitizedGateEnv's default-deny allow-list has
// already dropped. Do NOT use extraEnv to smuggle a credential past the
// allow-list; that is the exact decision the allow-list exists to make explicit.
//
// ISOLATION LAYER (ADR-063 / #2134). Since #2134 this function is ALSO the
// one place the execution PATH is chosen, so the verify gates, diff_coverage
// and the auto-format absorb inherit it together and there is still no
// second exec path. The layered contract is:
//
//   - env is built exactly as before (sanitized → isolated lint cache →
//     extraEnv drop-then-append) and is what the gate sees on EVERY path;
//   - the selection (gateIsolationState.selection — nil state = the
//     pre-#2134 host exec) then routes:
//     refused       → return the refusal text and -1 WITHOUT executing
//     (the gates classify it category C, never a flake, never a fix
//     re-invoke);
//     container     → runGateInContainer: fresh empty caches, host-side
//     module seed, argv built under the resolved-path mount guard, exec via
//     execBoundedHostArgvFn with the RUNNER's env (the sanitized env crosses
//     via -e), `rm -f` on -1;
//     clone-sandbox → gateiso.WrapSandbox(argv) on the host;
//     clone         → argv on the host (the pre-#2134 behaviour; the
//     throwaway checkout is a clone either way, see materializeGateCheckout).
//
// The process-level contract (bounded child context, Setpgid + group SIGKILL,
// CombinedOutput, the 0 / child-code / -1 mapping) lives in
// execBoundedHostArgv, which every path reaches through the
// execBoundedHostArgvFn seam.
//
// CLASSIFICATION CHANNEL (#3448). The body lives in runBoundedGateArgvDisposed,
// which additionally returns a gateDisposition naming out of band whether the
// gate EXECUTED, was REFUSED by the selection, was UNAVAILABLE (a host-caused
// container pre-exec failure) or had the CHECKOUT REFUSED by the seed. The
// verify gates classify on that value — never on a leading literal in the
// untrusted output, which a test could print. This function is a one-line
// delegate that drops the disposition so every pre-existing call site
// compiles byte-unchanged and no second exec path exists.
func runBoundedGateArgv(ctx context.Context, argv []string, dir, lintCacheDir string, timeout time.Duration, extraEnv ...string) (string, int) {
	out, code, _ := runBoundedGateArgvDisposed(ctx, argv, dir, lintCacheDir, timeout, extraEnv...)
	return out, code
}

// runBoundedGateArgvDisposed is the disposition-bearing core of
// runBoundedGateArgv (#3448): the same containment contract and exec-path
// switch, plus the gateDisposition of the outcome — gateRefused for a refused
// selection (the refusal text and -1, nothing executed), runGateInContainer's
// own disposition on the container path, and gateExecuted on the sandbox and
// clone paths (the argv ran; the exit code is the verdict) — unless the seam
// reports the runner's own deadline expired, which is gateTimedOut (#3383:
// the argv ran but reached no verdict). An empty argv is
// ("", -1, gateExecuted): a caller bug, not a deployment condition.
func runBoundedGateArgvDisposed(ctx context.Context, argv []string, dir, lintCacheDir string, timeout time.Duration, extraEnv ...string) (string, int, gateDisposition) {
	if len(argv) == 0 {
		return "", -1, gateExecuted
	}
	// The operator's FISHHAWK_TEST_OVERLAP pin (#5819), appended to a COPY of
	// the extras AFTER the caller's, so it wins on every path (the container
	// env and the host env both apply extras drop-then-append), and BEFORE
	// the host-path env below and selection(), so each path carries exactly
	// one runner-chosen value. The caller's slice is never mutated.
	extraEnv = append(append(make([]string, 0, len(extraEnv)+1), extraEnv...), gateIsolation.testOverlapPin())
	sanitized := withIsolatedLintCache(sanitizedGateEnv(), lintCacheDir)
	env := appendGateExtraEnv(sanitized, extraEnv)
	sel := gateIsolation.selection(ctx)
	// Record at the SEAM, not inside selection(): selection() also has a
	// non-exec caller (runVerifyCommittedTree's lock-path decision), and only
	// a gate that reaches here — refusal included — is gate evidence (#2135).
	gateIsolation.markSeamReached()
	switch sel.Path {
	case gateiso.PathRefused:
		return gateRefusalMessage(sel), -1, gateRefused
	case gateiso.PathContainer:
		return runGateInContainer(ctx, sel, argv, dir, lintCacheDir, sanitized, extraEnv, timeout)
	case gateiso.PathCloneSandbox:
		out, code, timedOut := execBoundedHostArgvFn(ctx, gateiso.WrapSandbox(argv), dir, env, timeout)
		if timedOut {
			return out, code, gateTimedOut
		}
		return out, code, gateExecuted
	default:
		out, code, timedOut := execBoundedHostArgvFn(ctx, argv, dir, env, timeout)
		if timedOut {
			return out, code, gateTimedOut
		}
		return out, code, gateExecuted
	}
}

// execBoundedHostArgv is the HOST half of the containment contract: a child
// context bounded by timeout, Setpgid + process-group SIGKILL on
// cancellation, CombinedOutput, and the 0 / child-code / -1 exit mapping —
// -1 when the command could not be run or was killed; the third value,
// timedOut, names the RUNNER's own deadline as the killer (#3383). It is
// derived AFTER CombinedOutput: the command did not return success AND the
// child context's deadline expired AND the parent context is still live —
// so a parent cancellation (a runner shutdown) keeps (-1, false), and a
// command that returned 0 as the deadline fired is a pass. env is passed
// as-is — runBoundedGateArgv has already built the sanitized gate env for
// the host paths, and passes the runner's own environment for the container
// runtime CLI. It is reached only through execBoundedHostArgvFn.
func execBoundedHostArgv(ctx context.Context, argv []string, dir string, env []string, timeout time.Duration) (string, int, bool) {
	if len(argv) == 0 {
		return "", -1, false
	}
	childCtx, childCancel := context.WithTimeout(ctx, timeout)
	defer childCancel()
	cmd := exec.CommandContext(childCtx, argv[0], argv[1:]...)
	cmd.Dir = dir
	cmd.Env = env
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
	timedOut := cmdErr != nil && errors.Is(childCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil
	return string(output), exitCode, timedOut
}

// diffCoverageTimeout bounds the customer coverage command. It is the same
// default the committed-tree verify gate uses when the spec declares no
// timeout — a coverage run is a test run.
const diffCoverageTimeout = 10 * time.Minute

// diffCoverageCleanupTimeout bounds the cleanup commands (the reset --soft,
// and the container `rm -f` after a timed-out gate exec) that MUST run even
// after ctx was cancelled to kill a wedged coverage command. They are
// detached from ctx's cancellation but never unbounded.
const diffCoverageCleanupTimeout = 30 * time.Second

// runDiffCoverageGate MEASURES the stage's new-line coverage for the
// workflow-v1.6 `diff_coverage` constraint (ADR-059 / #1888) and returns
// the trace event composeGateEvidence folds into gate_evidence. The BACKEND
// owns the verdict; this never touches res.OK, so a coverage shortfall
// fails the stage through the backend's category-B evaluation and never as
// an opaque runner abort.
//
// It ALWAYS returns an event when the constraint is configured — including
// the case where the stage added no coverable lines, which is reported as
// an explicit measured-with-zero result rather than as silence. That is the
// whole point: absence of evidence is indistinguishable from a runner that
// failed to run, so the backend treats it as a violation, while an explicit
// zero is an auditable vacuous pass.
//
// EXECUTION ENVIRONMENT. The customer command runs in a THROWAWAY
// independent clone (materializeGateCheckout, ADR-063 / #2134) of the
// stage's committed scope-only tree — the same isolation
// runVerifyCommittedTree gives the verify gate,
// and what this constraint's schema/API documentation promises. Two things
// follow, and both are load-bearing:
//
//   - FILESYSTEM containment. runBoundedGateCommand contains the process
//     (timeout, process-group kill) and the environment (default-deny
//     allow-list), but only a separate checkout contains the FILESYSTEM. An
//     untrusted coverage command's build artifacts, modified sources, and
//     any other side effect land in the disposable checkout and are swept
//     with it, instead of persisting in the operator's real repository —
//     and the command cannot mutate the tree AFTER it was verified.
//   - ONE snapshot. The checkout is clean and detached at the committed
//     head, so ChangedLines' merge-base → work-tree diff taken INSIDE it is
//     exactly merge-base → committed tree: the same tree the coverage
//     command executed against. The diff is taken BEFORE the command runs,
//     so the report the command writes is not itself mistaken for an
//     untracked added file. (Untracked-file folding contributes nothing in
//     a clean checkout, and does not need to: a new file inside the
//     declared scope is IN the commit, and a new file outside it is scope
//     drift, excluded from the commit and correctly not attributed here.)
//
// Materializing that committed tree reuses the #651 scaffolding —
// StageScoped + commitVerifyWIP + reset --soft — so, exactly as in
// runVerifyGateCommitted, a failed undo is FATAL rather than a measurement
// failure: it is returned as the error, and the call site demotes the stage.
//
// baseRef is resolved by the CALLER (resolveDiffCoverageBaseRef) so this
// function's empty-ref path is the fail-closed backstop, not the resolution
// itself.
// diffCoverageGate is run()'s seam over runDiffCoverageGate. A run()-level
// test cannot provoke the gate's fatal undo (the push path runs in a detached
// lineage worktree), so the #5535 pre-trace-pin test substitutes the fatal
// result to reach the post-gate category-B demotion after a passing verify.
var diffCoverageGate = runDiffCoverageGate

func runDiffCoverageGate(ctx context.Context, cfg config, dc *upload.DiffCoverageConfig, repoDir, baseRef string) (agent.Event, error) {
	ev := diffCoverageEvidence{
		Outcome:    "failed",
		Command:    dc.Command,
		ReportPath: dc.ReportPath,
		BaseRef:    baseRef,
	}

	// (a) PIN the merge base BEFORE anything moves HEAD. The throwaway
	// commit below advances whatever branch HEAD is on, so a base_ref
	// naming that same branch (the ordinary local case) would merge-base to
	// the throwaway commit itself and the measurement would see zero added
	// lines — a silent false vacuous pass. Resolving it to a SHA first
	// makes the diff framing invariant to the commit. This is also where
	// an unresolved base ref is named: it never reaches git as an empty
	// argument (#1888 condition 5).
	mergeBase, err := diffcov.MergeBase(ctx, diffcov.ExecGit(repoDir), baseRef)
	if err != nil {
		ev.ExitCode = -1
		ev.Reason = "could not determine the stage's added lines: " + err.Error()
		return diffCoverageEvent(ev), nil
	}

	// (b) Materialize the committed scope-only tree. A pre-commit failure
	// leaves HEAD untouched, so it returns a named measurement failure with
	// no undo to perform.
	if _, err := (&gitops.Pusher{}).StageScoped(ctx, repoDir, scopePaths(cfg.scopeFiles)); err != nil {
		ev.ExitCode = -1
		ev.Reason = "could not stage the scope-only tree to measure: " + err.Error()
		return diffCoverageEvent(ev), nil
	}
	committed, err := commitVerifyWIP(ctx, cfg, repoDir)
	if err != nil {
		ev.ExitCode = -1
		ev.Reason = "could not commit the scope-only tree to measure: " + err.Error()
		return diffCoverageEvent(ev), nil
	}
	if !committed {
		// Nothing NEW was staged, but a clean tree is NOT proof of no added
		// lines: HEAD can already be AHEAD of the pinned merge base (work
		// committed on the run branch before the gate ran). Short-circuiting
		// to measured-zero here would false-open exactly that case. So test
		// the committed diff against the already-pinned merge base FIRST.
		changed, cerr := diffcov.ChangedLines(ctx, diffcov.ExecGit(repoDir), mergeBase)
		if cerr != nil {
			ev.Outcome = "failed" // explicit, not inherited from the initializer, so a future default change can't flip this fail-closed path
			ev.ExitCode = -1
			ev.Reason = "could not determine the stage's added lines: " + cerr.Error()
			return diffCoverageEvent(ev), nil
		}
		if len(changed) == 0 {
			// Genuinely empty diff — the stage committed nothing and HEAD is
			// at the merge base, so nothing can be under-covered. This stays
			// the vacuous pass: an explicit, auditable measured-zero signal
			// rather than an absent one. Deliberately do NOT run the customer
			// command; there is nothing for it to measure.
			ev.Outcome = "measured"
			ev.Reason = fmt.Sprintf("no scope-only changes committed against %q; nothing to measure", baseRef)
			return diffCoverageEvent(ev), nil
		}
		// HEAD is ahead of the base with a committed diff. Measure it. No
		// throwaway commit was made on this path (committed == false), so
		// there is NOTHING to reset --soft afterwards.
		ev = measureDiffCoverage(ctx, ev, dc, repoDir, mergeBase)
		return diffCoverageEvent(ev), nil
	}

	// HEAD has MOVED. Every path from here must undo the throwaway commit,
	// so the measurement runs to completion first and the reset below is
	// unconditional.
	ev = measureDiffCoverage(ctx, ev, dc, repoDir, mergeBase)

	// The undo runs on a context DETACHED from ctx's cancellation: a wedged
	// coverage command is killed by cancelling ctx, and a ctx-bound reset
	// would then fail exactly when it matters most, stranding HEAD on the
	// throwaway commit. It stays bounded so a broken git can't hang the
	// stage.
	resetCtx, resetCancel := context.WithTimeout(context.WithoutCancel(ctx), diffCoverageCleanupTimeout)
	defer resetCancel()
	if rerr := gitResetSoftHEAD1(resetCtx, repoDir); rerr != nil {
		return diffCoverageEvent(ev), rerr
	}
	return diffCoverageEvent(ev), nil
}

// measureDiffCoverage performs the measurement against the throwaway
// checkout of the committed HEAD, returning the evidence it produced.
// It NEVER moves HEAD in repoDir — the caller owns the reset --soft that
// undoes the throwaway commit — so every failure path here is a named
// measurement failure and none of them is fatal.
//
// mergeBase is the fork-point SHA the caller pinned BEFORE the throwaway
// commit; ev.BaseRef keeps the human-meaningful ref name it was resolved
// from.
func measureDiffCoverage(ctx context.Context, ev diffCoverageEvidence, dc *upload.DiffCoverageConfig, repoDir, mergeBase string) diffCoverageEvidence {
	headSHA, err := gitRevParseHEAD(ctx, repoDir)
	if err != nil {
		ev.ExitCode = -1
		ev.Reason = "could not resolve the committed tree to measure: " + err.Error()
		return ev
	}
	parent, err := os.MkdirTemp("", "fishhawk-diffcov-*")
	if err != nil {
		ev.ExitCode = -1
		ev.Reason = "could not create the throwaway-checkout temp dir: " + err.Error()
		return ev
	}
	// The throwaway checkout is an independent CLONE (ADR-063 / #2134), so
	// there is no worktree to unregister: RemoveAll sweeps the clone, its
	// own .git and the coverage command's report/build artifacts together,
	// and runs even after a killed coverage command cancelled ctx.
	defer func() { _ = os.RemoveAll(parent) }()
	wt, werr := materializeGateCheckout(ctx, repoDir, headSHA, parent)
	if werr != nil {
		ev.ExitCode = -1
		ev.Reason = fmt.Sprintf("could not create the throwaway checkout of %s to measure: %s",
			headSHA, strings.TrimSpace(werr.Error()))
		return ev
	}

	// (b) The stage's added lines, computed INSIDE the throwaway checkout
	// and BEFORE the command runs. An unresolved base ref never reaches
	// git — diffcov returns ErrEmptyBaseRef and we name it.
	changed, err := diffcov.ChangedLines(ctx, diffcov.ExecGit(wt), mergeBase)
	if err != nil {
		ev.ExitCode = -1
		ev.Reason = "could not determine the stage's added lines: " + err.Error()
		return ev
	}
	if len(changed) == 0 {
		ev.Outcome = "measured"
		ev.Reason = fmt.Sprintf("no added lines against %q (merge base %s); nothing to measure",
			ev.BaseRef, mergeBase)
		return ev
	}

	// (c) Run the customer command through the SHARED bounded-exec path:
	// timeout, process-group kill, default-deny gate env. No second exec
	// path, no widened allow-list. The Disposed form (#5807) carries the
	// out-of-band disposition: a coverage command whose memory-bounded gate
	// container the RUNTIME attested was OOM-killed (gateOOMKilled, ADR-102
	// A2) is not_measured — never `failed`, decided from the attestation and
	// never from the output — and returns before any report read. Every
	// other disposition keeps the exit-code reading below byte-unchanged.
	output, exitCode, disp := runBoundedGateCommandDisposed(ctx, dc.Command, wt,
		filepath.Join(parent, "golangci-lint-cache"), diffCoverageTimeout)
	ev.ExitCode = exitCode
	if disp == gateOOMKilled {
		ev.Outcome = diffCoverageNotMeasuredOutcome
		ev.Reason = diffCoverageOOMKilledReason(dc.Command)
		return ev
	}
	if exitCode != 0 {
		tail, _ := boundEvidenceTail(redactEvidenceText(output))
		ev.Reason = fmt.Sprintf("coverage command %q exited %d in the throwaway checkout: %s",
			dc.Command, exitCode, tail)
		return ev
	}

	// (d) Read + parse the report the command was declared to write. It
	// lives inside the throwaway checkout, so it is swept with it and never
	// lands in the real working tree as untracked litter or as an
	// out-of-scope creation.
	reportAbs := filepath.Join(wt, filepath.FromSlash(dc.ReportPath))
	f, err := os.Open(reportAbs) //nolint:gosec // report_path is validated repo-relative at spec-parse time.
	if err != nil {
		ev.Reason = fmt.Sprintf("coverage command %q exited 0 but its report %q could not be read in the throwaway checkout: %s",
			dc.Command, dc.ReportPath, err.Error())
		return ev
	}
	cov, parseErr := diffcov.ParseLCOV(f)
	_ = f.Close()
	if parseErr != nil {
		ev.Reason = fmt.Sprintf("coverage report %q could not be parsed as lcov: %s",
			dc.ReportPath, parseErr.Error())
		return ev
	}

	// (e) Intersect. Both sides are normalized to repo-relative form inside
	// Measure — against the THROWAWAY checkout's root, which is where the
	// command ran and therefore what any absolute SF: path is relative to.
	// A path that cannot be placed inside it is reported explicitly rather
	// than silently counted as uncovered.
	res := diffcov.Measure(wt, changed, cov)
	ev.Outcome = "measured"
	ev.NewLines = res.NewLines
	ev.CoveredNewLines = res.CoveredNewLines
	ev.Percent = res.Percent
	ev.UncoveredFiles = res.UncoveredFiles
	switch {
	case res.NewLines == 0:
		// FAIL CLOSED (E46.7). We only reach here with len(changed) > 0 (the
		// genuinely-empty diff returned its vacuous pass above), so the stage
		// DID add lines yet the report measured NONE of them. diffcov is
		// language-agnostic and cannot distinguish 'a Go package the coverage
		// config wrongly excluded' (the bug we must catch) from 'a README the
		// tool rightly never measures' (a benign no-coverable-lines change);
		// for an OPT-IN gate whose sole purpose is catching unmeasured new
		// code the correct rule is fail-closed. Reporting it as measured-zero
		// would hand the backend its documented vacuous PASS with the
		// explanation buried in a Reason nobody reads on a green result — the
		// silent-neuter shape this constraint exists to eliminate. This
		// subsumes the former wholly-unusable (ResolvedFiles==0) case. The
		// reason distinguishes 'measured none of your changed files' from 'the
		// report was wholly unusable' — it names the unmeasured changed files
		// and how many report files resolved, and only appends the
		// unnormalizable-path list (and the word "unusable") when there is
		// one, so an operator can tell 'your tool did not instrument the new
		// package' from 'your report paths do not match the checkout'.
		ev.Outcome = "failed"
		ev.Reason = fmt.Sprintf("coverage command %q exited %d and its report %q parsed, but it measured none of the stage's added lines: %d report file(s) resolved into the repository and none of the stage's changed file(s) were measured: %s",
			dc.Command, ev.ExitCode, dc.ReportPath, res.ResolvedFiles,
			strings.Join(boundStrings(sortedChangedPaths(changed), diffCoverageMaxUncovered), ", "))
		if len(res.UnnormalizablePaths) > 0 {
			ev.Reason += fmt.Sprintf("; the report is unusable — %d path(s) could not be resolved into the repository: %s",
				len(res.UnnormalizablePaths),
				strings.Join(boundStrings(res.UnnormalizablePaths, diffCoverageMaxUncovered), ", "))
		}
	case len(res.UnnormalizablePaths) > 0:
		ev.Reason = fmt.Sprintf("%d of %d new lines covered; %d report path(s) could not be resolved into the repository and were excluded: %s",
			res.CoveredNewLines, res.NewLines, len(res.UnnormalizablePaths),
			strings.Join(boundStrings(res.UnnormalizablePaths, diffCoverageMaxUncovered), ", "))
	default:
		ev.Reason = fmt.Sprintf("%d of %d new lines covered", res.CoveredNewLines, res.NewLines)
	}
	return ev
}

// sortedChangedPaths returns the stage's changed file paths in a stable,
// deterministic order for inclusion in a fail-closed measurement reason.
func sortedChangedPaths(changed diffcov.ChangedFiles) []string {
	paths := make([]string, 0, len(changed))
	for p := range changed {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	return paths
}

// boundStrings caps a list for inclusion in a bounded evidence field.
func boundStrings(in []string, max int) []string {
	if len(in) <= max {
		return in
	}
	return in[:max]
}

// applyDiffCoverageNotMeasured fails the stage category C when the
// diff-coverage event's outcome is not_measured (#5807, ADR-102 A2: the
// coverage command's gate container was OOM-killed, so nothing was measured)
// — but ONLY while res.OK is still true. A stage that already failed (category
// A from the fix loop, B from the fatal undo arm or an earlier gate, or C)
// keeps its category and reason byte-unchanged: the not_measured evidence is
// still recorded on the bundle, and the earlier, more specific verdict stands.
// A measured or failed outcome (or an undecodable payload) changes nothing.
func applyDiffCoverageNotMeasured(res *agent.Result, ev agent.Event) {
	if !res.OK {
		return
	}
	var p diffCoverageEvidence
	if json.Unmarshal(ev.Payload, &p) != nil || p.Outcome != diffCoverageNotMeasuredOutcome {
		return
	}
	res.OK = false
	res.FailureCategory = "C"
	// Rendered from the runner's own vocabulary (the command and the trusted
	// FISHHAWK_GATE_MEMORY bound), never from the event's Reason text: it
	// begins `verify gate OOM-killed: diff-coverage command "<cmd>"`.
	res.FailureReason = diffCoverageOOMKilledReason(p.Command)
}

// diffCoverageEvent wraps the measurement in its trace event.
// composeGateEvidence folds it into gate_evidence (#1888); the backend's
// diffCoverageSignalFromBundle reads it back out.
func diffCoverageEvent(ev diffCoverageEvidence) agent.Event {
	return agent.Event{
		Kind:    "diff_coverage",
		Payload: agent.MakePayload(ev),
	}
}

// resolveDiffCoverageBaseRef resolves the ref the diff-coverage
// measurement is taken against (#1888 condition 5). The workflow spec's
// `base_ref` wins when declared; an OMITTED base_ref means "the run's base
// branch", and the RUNNER is the layer that resolves it — it is the only
// layer that knows the run's actual base (the --base-branch flag, then
// GITHUB_REF_NAME, then "main"), and it is the layer that shells out to
// git, so resolving anywhere else would risk handing git an empty ref.
//
// resolveImplementBaseRef is the SAME resolver the implement push path
// uses, so the measurement's base and the PR's base can never disagree.
// It never returns empty, but ChangedLines still fails closed on an empty
// ref rather than trusting that.
func resolveDiffCoverageBaseRef(cfg config, dc *upload.DiffCoverageConfig) string {
	if dc != nil && strings.TrimSpace(dc.BaseRef) != "" {
		return strings.TrimSpace(dc.BaseRef)
	}
	return resolveImplementBaseRef(cfg)
}

// verifyRunEvent builds the verify_run trace event for a committed-tree verify
// run, carrying the committed head_sha and its tree_sha (#960 — the tree the
// gate actually ran against; empty on the pre-commit plumbing paths) alongside the
// command/exit/output the working-tree gate (runVerifyGate) emits.
func verifyRunEvent(command, headSHA, treeSHA string, exitCode int, output, outcome string) agent.Event {
	return agent.Event{
		Kind: "verify_run",
		Payload: agent.MakePayload(map[string]any{
			"command":   command,
			"head_sha":  headSHA,
			"tree_sha":  treeSHA,
			"exit_code": exitCode,
			"output":    output,
			"outcome":   outcome,
		}),
	}
}

// verifyPinSkipRedHeadUnjudged is the verify_head_pin_skipped reason for a
// head with an unchanged tree withheld by verifyHeadJudgedRedThenUnjudged (#5172).
const verifyPinSkipRedHeadUnjudged = "plumbing_failure_after_red_verify"

// verifyPinSkipAmendmentWaitExpired is the verify_head_pin_skipped reason when
// the verify-fix re-invoke stopped at the scope-amendment wait-poll bound
// (#5412): the head verify judged is RED, so it is never armed for reverify.
const verifyPinSkipAmendmentWaitExpired = "amendment_wait_expired_after_red_verify"

// verifyHeadJudgedRedThenUnjudged reports whether the verify-fix loop ended
// without a verdict (its verify_summary outcome is "skipped") while the last
// committed verify_run head, the one pinVerifyHead would pin, was judged RED
// (outcome "failed"). That is the fix loop's pre-verify plumbing failure on an
// iteration after a red one (#5172): the failure concerns a later, never-judged
// tree, so the red head must never be armed as a reverify checkpoint. A gate
// that never ran the command (#3983) leaves a "skipped" verify_run as the last
// head, so it is unaffected. With no verify_summary (the single-shot gate) or no
// headed verify_run this is false.
func verifyHeadJudgedRedThenUnjudged(events []agent.Event) bool {
	summary, headOutcome := "", ""
	for i := len(events) - 1; i >= 0 && (summary == "" || headOutcome == ""); i-- {
		var p struct {
			Outcome string `json:"outcome"`
			HeadSHA string `json:"head_sha"`
		}
		switch events[i].Kind {
		case "verify_summary":
			if summary == "" && json.Unmarshal(events[i].Payload, &p) == nil {
				summary = p.Outcome
			}
		case "verify_run":
			if headOutcome == "" && json.Unmarshal(events[i].Payload, &p) == nil && p.HeadSHA != "" {
				headOutcome = p.Outcome
			}
		}
	}
	return summary == "skipped" && headOutcome == "failed"
}

// commitVerifyWIP stages nothing new (the caller already ran StageScoped) and
// makes a throwaway local commit to materialize a committed-HEAD SHA for the
// verify-fix loop. It returns committed=false (and no error) when there is
// nothing staged to commit, so a no-op stage doesn't error the loop. The bot
// identity + gpgsign=false + --no-verify keep it hermetic and hook-free.
func commitVerifyWIP(ctx context.Context, cfg config, repoDir string) (committed bool, err error) {
	// Nothing staged → nothing to gate.
	if gitops.NewCommand(ctx, gitops.CommandOptions{}, "-C", repoDir, "diff", "--cached", "--quiet").Run() == nil {
		return false, nil
	}
	name := cfg.commitAuthorName
	if name == "" {
		name = gitops.DefaultAuthorName
	}
	email := cfg.commitAuthorEmail
	if email == "" {
		email = gitops.DefaultAuthorEmail
	}
	out, cerr := gitops.NewCommand(ctx, gitops.CommandOptions{}, "-C", repoDir,
		"-c", "user.name="+name,
		"-c", "user.email="+email,
		"commit", "--no-verify", "-m", "fishhawk verify wip").CombinedOutput()
	if cerr != nil {
		return false, fmt.Errorf("verify-fix: throwaway commit: %s", strings.TrimSpace(string(out)))
	}
	return true, nil
}

// The committed-tree gates' pre-verify plumbing seams (#5172), swapped only by
// tests that seed a plumbing failure, following the materializeGateCheckoutFn
// precedent. Only runVerifyGateCommitted and runVerifyFixLoop call them.
var (
	// verifyGateStageScopedFn stages the scope-only tree for a gate (#5172).
	verifyGateStageScopedFn = func(ctx context.Context, repoDir string, paths []string) ([]string, error) {
		return (&gitops.Pusher{}).StageScoped(ctx, repoDir, paths)
	}
	// verifyGateCommitWIPFn makes the gate's throwaway commit (#5172).
	verifyGateCommitWIPFn = commitVerifyWIP
	// verifyGateRevParseHEADFn resolves the throwaway commit's SHA (#5172).
	verifyGateRevParseHEADFn = gitRevParseHEAD
)

// gitRevParseHEAD returns the current HEAD SHA of repoDir.
func gitRevParseHEAD(ctx context.Context, repoDir string) (string, error) {
	out, err := gitops.NewCommand(ctx, gitops.CommandOptions{}, "-C", repoDir, "rev-parse", "HEAD").Output()
	if err != nil {
		return "", fmt.Errorf("verify-fix: rev-parse HEAD: %w", err)
	}
	return strings.TrimSpace(string(out)), nil
}

// gitRevParseTreeOf resolves rev to its tree object hash via the
// gitrevisions(7) `<rev>^{tree}` peel syntax. The tree hash is the
// content-addressed identity of the snapshot (content + modes + paths,
// independent of commit metadata), so two commits with equal tree hashes
// are byte-identical trees — the equivalence the verified-SHA invariant
// (#960) compares on.
func gitRevParseTreeOf(ctx context.Context, repoDir, rev string) (string, error) {
	out, err := gitops.NewCommand(ctx, gitops.CommandOptions{}, "-C", repoDir, "rev-parse", rev+"^{tree}").Output()
	if err != nil {
		return "", fmt.Errorf("verify-gate: rev-parse %s^{tree}: %w", rev, err)
	}
	return strings.TrimSpace(string(out)), nil
}

// gitPatchIDBinary is the git executable gitPatchIDForCommit invokes. It is a
// package var SOLELY so a test can substitute a failing command and prove the
// helper degrades to "" through the real call path (the same seam rationale as
// gitDiffTreeBinary). Production always leaves it "git".
var gitPatchIDBinary = "git"

// gitPatchIDForCommit returns the CHANGE IDENTITY of commit: a
// `git patch-id --stable` sum over the diff that commit introduces against its
// OWN PARENT (#3665). It is the ship-vs-review comparison key that replaced the
// whole-tree comparison, because a routine commit-time base advance re-stages
// the SAME change onto a different tree: patch-id ignores line numbers, so an
// identical change re-applied at a shifted offset yields an IDENTICAL id, while
// a genuinely different change (one more file, different content) yields a
// different one.
//
// The commit's own PARENT is the base on both producer sites, deliberately —
// NOT the recorded base_sha. It is the only symmetric choice across a fresh
// implement pass (parent == recorded base), a FreshFetchBase restage (parent ==
// the re-fetched base) and a fix-up (parent == the run's own previous push);
// base_sha means something different on the RebaseFromRemote path and would
// make every fix-up ship report a different change.
//
// --stable is required: patch-id's default algorithm is sensitive to the order
// git happens to emit per-file diffs, so two sites enumerating the same change
// could otherwise disagree.
//
// BEST-EFFORT, NEVER-ERRORING: a root/parentless commit, an unknown commit, a
// non-zero git exit, an empty diff, or an unparseable line all return "". The
// backend reads "" as UNDECIDABLE and records nothing, so a degrade here costs
// the detector for that ship and never manufactures a verdict.
func gitPatchIDForCommit(ctx context.Context, repoDir, commit string) string {
	if strings.TrimSpace(commit) == "" {
		return ""
	}
	parentOut, err := gitops.NewCommand(ctx, gitops.CommandOptions{Binary: gitPatchIDBinary}, "-C", repoDir, "rev-parse", "--verify", commit+"^").Output()
	if err != nil {
		// Root/parentless commit, or an unknown rev — no base to diff against.
		return ""
	}
	parent := strings.TrimSpace(string(parentOut))
	if parent == "" {
		return ""
	}

	// BUFFER the diff and feed patch-id from memory rather than coupling the two
	// children with an io.Pipe. The pipe form DEADLOCKS: neither an *io.PipeReader
	// on Stdin nor an *io.PipeWriter on Stdout is an *os.File, so os/exec copies
	// each through its own goroutine and Wait blocks until that copy finishes. If
	// `git patch-id` exits before reading its whole stdin (killed, or erroring
	// early), its stdin-copy goroutine stops draining the pipe, diff-tree's
	// stdout-copy goroutine then blocks forever in Write, and diffTree.Run() never
	// returns — not even on ctx cancellation, because WaitDelay is unset. That
	// hung the runner at PR-ship time. Buffering is affordable: an implement diff
	// is bounded by the stage's max_files_changed cap.
	diffTree := gitops.NewCommand(ctx, gitops.CommandOptions{Binary: gitPatchIDBinary}, "-C", repoDir,
		"diff-tree", "-p", "--no-color", "--find-renames", "--full-index", parent, commit)
	diff, err := diffTree.Output()
	if err != nil {
		return ""
	}
	patchID := gitops.NewCommand(ctx, gitops.CommandOptions{Binary: gitPatchIDBinary}, "patch-id", "--stable")
	patchID.Stdin = bytes.NewReader(diff)
	idOut, err := patchID.Output()
	if err != nil {
		return ""
	}
	// `patch-id` prints "<patch-id> <commit-id>"; an empty diff prints nothing.
	fields := strings.Fields(string(idOut))
	if len(fields) == 0 {
		return ""
	}
	return fields[0]
}

// stampVerifyRunChangeID returns ev with change_id set on its verify_run
// payload (#3665). It is a POST-HOC stamper rather than a new verifyRunEvent
// parameter so that helper's many call sites stay untouched.
//
// An EMPTY changeID is a no-op that returns ev unchanged, so every degrade path
// keeps a BYTE-IDENTICAL payload (an absent key, which the backend decodes as
// undecidable). A payload that cannot be decoded or re-marshalled is likewise
// returned unchanged — stamping an identity is never worth corrupting the
// event that carries the gate verdict.
func stampVerifyRunChangeID(ev agent.Event, changeID string) agent.Event {
	if changeID == "" || len(ev.Payload) == 0 {
		return ev
	}
	var fields map[string]any
	if err := json.Unmarshal(ev.Payload, &fields); err != nil || fields == nil {
		return ev
	}
	fields["change_id"] = changeID
	raw, err := json.Marshal(fields)
	if err != nil {
		return ev
	}
	ev.Payload = raw
	return ev
}

// gitDiffTreeBinary is the git executable the tree-delta forensic helper
// invokes. It is a package var SOLELY so a test can substitute a failing
// command and prove the helper is fail-open (the seam the #1821 approval
// condition requires: a concrete failure mechanism through the real call
// path). Production always leaves it "git".
var gitDiffTreeBinary = "git"

// gitDiffTreeNameStatus lists the paths that differ between two tree-ish SHAs
// via `git diff-tree -r --no-commit-id --name-status <treeA> <treeB>`,
// returning one `<status>\t<path>` string per changed entry (M/A/D prefix),
// blanks skipped. It is diagnostic-only and FAIL-OPEN: on any error it returns
// the error so the caller log-and-continues — a diff-tree failure must NEVER
// alter the push/gate decision (mirrors the merge_base_unresolved best-effort
// forensics). Used to stamp the ground-truth perturbed-path delta into the
// verified_tree_mismatch event (#1821) so a future occurrence names exactly
// what moved the worktree between gate-verify and commit.
func gitDiffTreeNameStatus(ctx context.Context, repoDir, treeA, treeB string) ([]string, error) {
	out, err := gitops.NewCommand(ctx, gitops.CommandOptions{Binary: gitDiffTreeBinary}, "-C", repoDir,
		"diff-tree", "-r", "--no-commit-id", "--name-status", treeA, treeB).Output()
	if err != nil {
		return nil, fmt.Errorf("verify-gate: diff-tree %s %s: %w", treeA, treeB, err)
	}
	var lines []string
	for _, line := range strings.Split(string(out), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		lines = append(lines, line)
	}
	return lines, nil
}

// gitResetSoftHEAD1 undoes the most recent commit with `git reset --soft
// HEAD~1`, which moves HEAD back one commit WITHOUT touching the index or the
// working tree — so the staged scope and the agent's edits both survive. This
// is what lets each verify-fix iteration re-commit scope-only onto the same
// base rather than stacking fix commits.
func gitResetSoftHEAD1(ctx context.Context, repoDir string) error {
	out, err := gitops.NewCommand(ctx, gitops.CommandOptions{}, "-C", repoDir, "reset", "--soft", "HEAD~1").CombinedOutput()
	if err != nil {
		return fmt.Errorf("verify-fix: reset --soft HEAD~1: %s", strings.TrimSpace(string(out)))
	}
	return nil
}

// gitApply3Way applies a single unified-diff patch to repoDir's working tree
// via `git apply --3way`, reading the patch from stdin (#1165). --3way falls
// back to a 3-way merge using the blob index when straight application fails,
// and exits non-zero — leaving the tree unmodified for a non-applying hunk —
// when a hunk cannot be reconciled, which is the apply-failure fallback signal
// the deterministic fix-up path treats as "re-derive with the agent instead".
func gitApply3Way(ctx context.Context, repoDir, patch string) error {
	cmd := gitops.NewCommand(ctx, gitops.CommandOptions{Policy: gitops.Materialize}, "-C", repoDir, "apply", "--3way", "-")
	cmd.Stdin = strings.NewReader(patch)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("git apply --3way: %s", strings.TrimSpace(string(out)))
	}
	return nil
}

// gitResetHardClean restores repoDir's working tree to ref with `git reset
// --hard <ref>` followed by `git clean -fd` (#1165), discarding any
// half-applied patch — both tracked edits AND the untracked new files a CREATE
// patch left behind. It is the fail-safe reset the deterministic fix-up path
// runs before falling through to the agent, so the agent never inherits a
// partially-applied tree.
func gitResetHardClean(ctx context.Context, repoDir, ref string) error {
	if out, err := gitops.NewCommand(ctx, gitops.CommandOptions{Policy: gitops.Materialize}, "-C", repoDir, "reset", "--hard", ref).CombinedOutput(); err != nil {
		return fmt.Errorf("git reset --hard %s: %s", ref, strings.TrimSpace(string(out)))
	}
	if out, err := gitops.NewCommand(ctx, gitops.CommandOptions{}, "-C", repoDir, "clean", "-fd").CombinedOutput(); err != nil {
		return fmt.Errorf("git clean -fd: %s", strings.TrimSpace(string(out)))
	}
	return nil
}

// attemptDeterministicFixup runs the near-deterministic fix-up apply path
// (#1165). For each routed concern's suggested_patch it runs `git apply --3way`
// against the already-checked-out PR branch (working tree at baseTipSHA); on a
// clean apply of EVERY patch it runs the committed-tree verify gate. It returns
// applied=true with the verified tree SHA ONLY when every patch applied AND the
// gate passed — the caller then skips the agent spawn and commits/pushes the
// applied tree via the existing fixup_pushed path. On ANY failure mode (a patch
// did not apply cleanly, the post-apply verify gate failed, or the gate
// produced no verifiable tree) it resets the worktree to baseTipSHA and returns
// applied=false so the caller falls through to the unchanged agent fix-up path
// — never a half-applied tree. The returned events carry the apply/verify
// trace; applyPath is "applied" on success or "apply_failed_fellback" on a
// fallback whose reset succeeded.
//
// applyPath is also the fail-safe escalation channel: if the post-failure
// worktree reset itself fails, the tree may be HALF-APPLIED and the caller must
// NOT continue into the agent path (which would run, commit, and push against a
// corrupted tree). On a reset failure attemptDeterministicFixup returns
// applyPath "apply_failed_reset_failed" (applied=false) and the caller fails the
// stage loud — the only way to honour "never ship a half-applied tree" when the
// reset that would have made the fall-through safe did not happen.
func attemptDeterministicFixup(ctx context.Context, cfg config, patches []upload.FixupApplyPatch, baseTipSHA string, logSink io.Writer) (applied bool, verifiedTreeSHA string, evs []agent.Event, applyPath string) {
	repoDir := cfg.workingDir
	if repoDir == "" {
		repoDir = "."
	}
	fallback := func(reason, detail string) (bool, string, []agent.Event, string) {
		_, _ = fmt.Fprintf(logSink,
			`{"event":"fixup_apply_fallback","run_id":%q,"stage_id":%q,"reason":%q,"detail":%q}`+"\n",
			cfg.runID, cfg.stageID, reason, detail)
		if rerr := resetFixupWorktree(ctx, repoDir, baseTipSHA); rerr != nil {
			// A failed reset may leave a half-applied tree. This is the one edge
			// where falling through to the agent is UNSAFE — the agent would run,
			// commit, and push against a corrupted tree. Signal the caller via the
			// distinct applyPath sentinel so it fails the stage loud rather than
			// continuing.
			_, _ = fmt.Fprintf(logSink,
				`{"event":"fixup_apply_reset_failed","run_id":%q,"stage_id":%q,"detail":%q}`+"\n",
				cfg.runID, cfg.stageID, rerr.Error())
			return false, "", evs, "apply_failed_reset_failed"
		}
		return false, "", evs, "apply_failed_fellback"
	}
	for i, p := range patches {
		if err := applyFixupPatch(ctx, repoDir, p.Patch); err != nil {
			return fallback("patch_did_not_apply", fmt.Sprintf("patch %d/%d: %v", i+1, len(patches), err))
		}
	}
	_, _ = fmt.Fprintf(logSink,
		`{"event":"fixup_patches_applied","run_id":%q,"stage_id":%q,"patch_count":%d}`+"\n",
		cfg.runID, cfg.stageID, len(patches))
	// #4023: no agent runs on the deterministic apply path, so its gate phase
	// starts here: the apply gate and the push's strict re-verify share one
	// gate budget.
	stagePhasesFrom(ctx).beginGate()
	gateEvs, tree, demote := fixupVerifyGate(ctx, cfg, logSink)
	evs = append(evs, gateEvs...)
	if demote != nil {
		return fallback("verify_gate_failed", demote.Error())
	}
	if tree == "" {
		// The gate skipped (no scope-only change to verify) — the apply produced
		// nothing the committed-tree gate could confirm. Don't ship an unverified
		// apply; reset and let the agent re-derive.
		return fallback("verify_gate_no_tree", "committed-tree verify gate produced no verifiable tree")
	}
	_, _ = fmt.Fprintf(logSink,
		`{"event":"fixup_apply_verified","run_id":%q,"stage_id":%q,"verified_tree_sha":%q}`+"\n",
		cfg.runID, cfg.stageID, tree)
	return true, tree, evs, "applied"
}

// emitEvents writes one JSON object per line. This is the
// placeholder transport — E5.3 / #30 replaced it with the
// JSONL.gz bundle format when --bundle-out is set; E5.6 / #32
// adds the signed upload.
func emitEvents(w io.Writer, events []agent.Event) {
	enc := json.NewEncoder(w)
	for _, ev := range events {
		_ = enc.Encode(ev)
	}
}

// pusher abstracts gitops.Pusher for tests.
type pusher interface {
	CommitAndPush(ctx context.Context, args gitops.CommitAndPushArgs) (*gitops.CommitAndPushResult, error)
	// PushCommittedBranch publishes an ALREADY-committed tip and confirms the
	// remote advanced to it (#3202). It is on the same seam as CommitAndPush so
	// the fake pusher in main_test.go covers the conflict-resolution publish
	// step without a second seam to keep in sync.
	PushCommittedBranch(ctx context.Context, args gitops.PushCommittedBranchArgs) (*gitops.PushCommittedBranchResult, error)
}

// prOpener abstracts gitops.OpenPRClient for tests. Both seams
// are package-level vars so tests can swap the production
// implementations without changing every call site.
type prOpener interface {
	OpenPR(ctx context.Context, args gitops.OpenPRArgs) (*gitops.OpenPRResult, error)
}

// mrOpener abstracts gitops.OpenMRClient for tests — the GitLab-forge parallel
// of prOpener (ADR-058 / E45.5). openImplementChangeRequest selects it when
// cfg.forge=="gitlab".
type mrOpener interface {
	OpenMR(ctx context.Context, args gitops.OpenMRArgs) (*gitops.OpenPRResult, error)
}

// newPusher / newPROpener are test seams. Production code
// returns the real gitops types; tests substitute fakes via
// withFakeGitOps().
var (
	newPusher = func() pusher { return &gitops.Pusher{} }

	// untrackedPaths is the gitops primitive categorizeDrift partitions
	// drift with. Test seam: gitops.UntrackedPaths only fails when git
	// ls-files itself fails, which a temp-repo test cannot force while
	// StageScoped succeeds in the same computeAndEmitDiff call — tests
	// swap in a failing function to exercise the categorize-failure
	// degradation branch (log + fall back to the uncategorized payload).
	untrackedPaths = gitops.UntrackedPaths

	newPROpener = func(token string) prOpener {
		return &gitops.OpenPRClient{Token: token}
	}

	// newMROpener is the GitLab merge-request counterpart of newPROpener
	// (ADR-058 / E45.5). baseURL is the configured GitLab instance root
	// (--gitlab-base-url); tests substitute a fake mrOpener.
	newMROpener = func(token, baseURL string) mrOpener {
		return &gitops.OpenMRClient{Token: token, BaseURL: baseURL}
	}

	// remoteBranchExists reports whether the named branch exists on the
	// remote. Used to distinguish first vs. subsequent decomposed-child
	// runs for shared-branch routing. Test seam: production runs
	// git show-ref; tests swap in a function that reads from a map.
	remoteBranchExists = func(ctx context.Context, repoDir, branch string) bool {
		// show-ref exits 0 when the ref exists, non-zero otherwise.
		cmd := gitops.NewCommand(ctx, gitops.CommandOptions{Dir: repoDir}, "show-ref", "--verify", "refs/remotes/origin/"+branch)
		return cmd.Run() == nil
	}

	// remoteHasBranch is the REMOTE-AUTHORITATIVE branch-existence seam used by
	// the wave-N decomposed-child base-establishment block (#1363). Unlike
	// remoteBranchExists (git show-ref against refs/remotes/origin/<branch> —
	// LOCAL tracking refs only), it queries the actual remote via git
	// ls-remote, so the consolidated wave base — created on GitHub via the API
	// during integrate-wave and NEVER fetched into local tracking refs — is
	// seen immediately. Wired DIRECTLY to gitops.RemoteHasBranch (no closure)
	// so the #1363 wiring/identity test can assert it has not silently reverted
	// to the local-tracking show-ref guard (which would reintroduce the
	// wave-N-on-main defect). It returns (exists, error): the wave-base block
	// treats a query ERROR as fail-loud (a transient ls-remote failure must NOT
	// degrade to running a dependent slice against ambient HEAD), distinct from
	// a successful empty result (branch genuinely absent → graceful skip,
	// preserving the #1302 degrade contract). Its final pushToken argument
	// (#1951) authenticates the ls-remote with a freshly-minted token that
	// resets any stale persisted extraheader; "" falls back to ambient auth.
	remoteHasBranch = gitops.RemoteHasBranch

	// remoteConfigured is the not-wired-vs-transient discriminator the wave-base
	// block consults ONLY when remoteHasBranch errors (#1363). A remoteHasBranch
	// failure against a remote that is NOT configured — a bare local-runner
	// checkout with no origin — is the "GitHub not wired" degrade state (#1302),
	// which must gracefully skip to ambient HEAD, NOT fail loud; a transient
	// failure against a CONFIGURED remote stays fail-loud. A package-level var
	// for the same reason as remoteHasBranch: fake-pusher run() tests default
	// repoDir to "." and must never probe the runner's own source repo.
	remoteConfigured = gitops.RemoteConfigured

	// ghAuthToken sources a GitHub token from the operator's local `gh`
	// CLI, used as the push + PR fallback when the run has no attributed
	// App installation (#713). `gh auth token` prints the authenticated
	// user's token to stdout and exits 0 when logged in, non-zero when
	// gh is absent or not authenticated. Test seam: production shells
	// out; tests swap in a function that returns a canned token or error.
	ghAuthToken = func(ctx context.Context) (string, error) {
		out, err := exec.CommandContext(ctx, "gh", "auth", "token").Output()
		if err != nil {
			return "", err
		}
		return strings.TrimSpace(string(out)), nil
	}

	// captureHead / restoreHead are the working-tree restoration seam
	// (#911). Production wires them to the real gitops helpers, which run
	// `git symbolic-ref` / `git checkout --force` against the operator's
	// checkout. They are package-level vars (not direct gitops calls) ONLY
	// so the fake-pusher run() tests — which default repoDir to "." (the
	// runner's own source repo) — can swap in safe no-ops via
	// withFakeGitOps; without the seam those tests would force-checkout the
	// real working tree and discard uncommitted work. The real helpers are
	// exercised directly by the gitops unit tests against throwaway repos.
	captureHead = gitops.CaptureHead
	restoreHead = gitops.RestoreHead

	// dirtyPaths / cleanDriftPaths / restoreHeadPreserving are the #943
	// drift-cleanup seam. dirtyPaths snapshots the pre-agent dirty set in
	// run(); after a successful implement push, cleanDriftPaths reverts the
	// agent-introduced subset of the scope drift (a pathspec-limited private
	// snapshot + drop, never the shared stash stack — ADR-115 D2, #4648) and
	// restoreHeadPreserving carries the operator's
	// pre-existing edits across the forced HEAD restore that previously
	// discarded them. Package-level vars for the same reason as captureHead
	// / restoreHead: the fake-pusher run() tests default repoDir to "." and
	// must never snapshot/checkout the runner's own source repo. The real
	// helpers are exercised by the gitops unit tests against throwaway repos.
	dirtyPaths            = gitops.DirtyPaths
	cleanDriftPaths       = gitops.CleanDriftPaths
	restoreHeadPreserving = gitops.RestoreHeadPreserving

	// checkoutFixupBase is the fix-up base-establishment seam (#967).
	// Production wires it to gitops.CheckoutRemoteBranch, which fetches the
	// run's PR branch from the named remote and checks the working tree out
	// onto the fetched tip, returning that tip SHA for the ADR-035 lineage
	// comparison. Its pushToken argument (#1951) authenticates the fetch
	// with a freshly-minted token that also resets any stale persisted
	// extraheader (the run-0ae81e43 fix-up_base_checkout failure); "" falls back
	// to ambient auth. Its final createdPaths argument (#2128) is the run's
	// create-operation scope subset (createdScopePaths(cfg.scopeFiles)); the
	// checkout prunes only untracked stranded copies of those paths that the
	// target ref tracks, so a prior reset-to-main leftover cannot abort the
	// fix-up base checkout. A package-level var for the same reason as
	// captureHead / restoreHead: the fake-pusher run() tests default repoDir to
	// "." and must never fetch + force-checkout the runner's own source repo.
	checkoutFixupBase = gitops.CheckoutRemoteBranch

	// checkoutChildBase is the subsequent-decomposed-child base-establishment
	// seam (#1036), the decomposition analogue of checkoutFixupBase:
	// production fetches the shared parent branch from the named remote and
	// checks the working tree out onto the fetched tip so the agent runs
	// against its declared policy base (#765), returning that tip SHA for the
	// child_base_established record. Its final pushToken argument (#1951)
	// authenticates the fetch with a freshly-minted token that resets any stale
	// persisted extraheader; "" falls back to ambient auth. A package-level var
	// for the same reason as checkoutFixupBase: the fake-pusher run() tests
	// default repoDir to "." and must never fetch + force-checkout the runner's
	// own source repo.
	//
	// Wired to gitops.CheckoutRemoteBranchDetached (NOT the on-branch
	// CheckoutRemoteBranch used by checkoutFixupBase) so the child base is a
	// DETACHED HEAD at the base tip (#1361). The on-branch `checkout -B main`
	// claims the gitdir-global `main` branch name, which git refuses when the
	// operator's primary checkout already holds `main` in another linked
	// worktree — failing at child_base_checkout for BOTH the run_children
	// --parallel-isolate child (own run-<child> worktree) and the host
	// fishhawk_dispatch_stage child (shared run-<parent> worktree). A detached
	// HEAD claims no branch name, so it never collides; the per-slice
	// sole-writer branch is cut later by CommitAndPush's freshFetchBase routing
	// (ADR-035), which does not require HEAD to be ON the base branch.
	//
	// The ref it checks out is the child's WAVE base for a fresh child, whose
	// own slice branch is absent on the remote. A resumed, amended or retried
	// child's slice branch may already exist (#3973): run() then checks out
	// THAT branch instead, the child bases on its tip, its policy diff is
	// bounded against origin/<slice-branch> (the explicit-refspec fetch writes
	// that tracking ref, re-enabling the #765 increment base), and the commit
	// is cut from the pinned slice tip so the push is a fast-forward. Either
	// way the returned tip is the stage-lifetime base pin (cfg.pinnedBaseSHA).
	checkoutChildBase = gitops.CheckoutRemoteBranchDetached

	// fetchDiffBaseTip re-anchors the policy-gate/review diff to the CURRENT
	// base-branch tip (#1975). Production wires it to gitops.FetchBaseTip, which
	// fetches the base branch's live tip from the named remote (the same
	// explicit-refspec machinery checkoutChildBase runs, minus the checkout) so
	// resolveDiffBaseRef can merge-base against what GitHub renders on the PR
	// instead of the run's stale local base ref. A package-level var for the same
	// reason as checkoutFixupBase / checkoutChildBase: the fake-pusher run() tests
	// default repoDir to "." and must never fetch against the runner's own source
	// repo. The step-5 fail-open tests swap in a stub that errors to exercise the
	// diff_base_refresh_degraded fall-through.
	fetchDiffBaseTip = gitops.FetchBaseTip

	// checkoutRunBranch re-checks-out the run branch for the base-rebase-
	// conflict re-invoke (#989). The local branch ref already points at the
	// freshly-fetched base — CommitAndPush ran `checkout -B <branch>
	// FETCH_HEAD` before the conflicted snapshot restore, and the restore
	// defer only moved HEAD off the ref, never deleted it — so production
	// reuses gitops.RestoreHead (`git checkout --force <ref>`); the tree is
	// clean after RestoreSnapshot's reset --hard abort. A package-level var for the same
	// reason as restoreHead: the fake-pusher run() tests default repoDir to
	// "." and must never force-checkout the runner's own source repo.
	checkoutRunBranch = gitops.RestoreHead

	// applyFixupPatch / resetFixupWorktree / fixupVerifyGate are the
	// near-deterministic fix-up apply seam (#1165). Production wires them to the
	// real exec-based git helpers and the committed-tree verify gate;
	// attemptDeterministicFixup calls them through these vars so a unit test can
	// drive each enumerated failure mode (patch-did-not-apply, verify-gate-fail,
	// no-verifiable-tree, happy apply) without a live git repo or verify command.
	// Package-level vars for the same reason as checkoutFixupBase: the
	// fake-pusher run() tests default repoDir to "." and must never apply
	// patches to or reset the runner's own source repo.
	applyFixupPatch    = gitApply3Way
	resetFixupWorktree = gitResetHardClean
	fixupVerifyGate    = runVerifyGateCommitted
)

// fixupCheckoutFailReason classifies a checkoutFixupBase failure into the
// runner_failed reason token. A gitops.ErrBranchCheckedOutElsewhere failure
// (the run branch is checked out in another worktree — typically the
// operator's main tree) maps to the self-diagnosing "fixup_base_worktree_
// conflict" whose wrapped message names the blocking path and recovery (#1549).
// A failure whose git stderr carries a remote credential rejection
// (gitops.IsRemoteAuthRejected: a 401, "Authentication failed for", "could not
// read Username" under GIT_TERMINAL_PROMPT=0) maps to "fixup_base_git_auth"
// (#5212), checked AFTER the worktree conflict so that sentinel still wins.
// Every other checkout failure keeps the generic "fixup_base_checkout".
//
// KEEP IN SYNC: the "fixup_base_git_auth" token is matched by EQUALITY in
// backend/internal/mcpserver/fixup_recovery_surface.go (fixupBaseGitAuthReason),
// which renders the trusted credential-path remedy. The exact runner_failed line
// this emits is pinned by the shared golden
// testdata/wire/runner_failed_fixup_git_auth.json, read by both
// TestRun_Fixup_BaseCheckoutAuthRejected_EmitsGoldenRunnerFailed here and the
// mcpserver seam test TestFixupGitAuthSeam_RunnerFailedReapedToRenderedRemedy.
func fixupCheckoutFailReason(err error) string {
	if errors.Is(err, gitops.ErrBranchCheckedOutElsewhere) {
		return "fixup_base_worktree_conflict"
	}
	if gitops.IsRemoteAuthRejected(err) {
		return "fixup_base_git_auth"
	}
	return "fixup_base_checkout"
}

// compileDiagnosticMarkers are substrings that positively identify a
// Go compile / typecheck diagnostic in `go vet` output. Since #959 they
// are a BACKSTOP behind goDiagnosticBlocks, not the primary classifier:
// the gate blocks on any clean compiler diagnostic line (the regexp),
// and these markers additionally catch diagnostic shapes the regexp
// could miss. The marker-allowlist-only era chased the open-ended
// typecheck-message tail one production bug at a time — #774 added the
// selector-on-type form 'X undefined (type Y has no field or method
// Z)' ("undefined (" + "has no field or method") after #762 child D,
// and #959's 'unknown field ... in struct literal' slipped past the
// list again, letting an uncompilable head push (run 07bce059).
var compileDiagnosticMarkers = []string{
	"does not implement",
	"cannot use",
	"undefined:",
	"undefined (",
	"has no field or method",
	"missing method",
	"undeclared name",
	"redeclared",
	"not enough arguments",
	"too many arguments",
	"is not a type",
	"cannot convert",
}

// looksLikeCompileError reports whether `go vet` output contains a
// known compile / typecheck diagnostic marker. Since #959 it is the
// backstop half of the gate's block condition — the primary classifier
// is goDiagnosticBlocks; see compileDiagnosticMarkers.
func looksLikeCompileError(output string) bool {
	for _, m := range compileDiagnosticMarkers {
		if strings.Contains(output, m) {
			return true
		}
	}
	return false
}

// goDiagnosticLine matches a Go compiler / typecheck diagnostic line:
// `path/to/file.go:LINE:COL: message`, optionally prefixed with `vet: `
// (go vet prefixes typecheck/load errors that way; analyzer findings
// print the bare form under a `# pkg` header). The COLUMN field is the
// discriminator that keeps `go test` log lines (`file_test.go:42: msg`,
// no column) and testcontainers/infra noise out: only the toolchain
// emits the three-field form. The trailing capture group is the
// diagnostic message, which goDiagnosticBlocks checks against
// depResolutionMarkers.
var goDiagnosticLine = regexp.MustCompile(`(?m)^(?:vet: )?[^\s:]+\.go:\d+:\d+: (.+)$`)

// depResolutionMarkers identify the dependency-resolution failure
// class WITHIN diagnostic-shaped lines. This exclusion is load-bearing:
// a cold module cache / offline run prints dep failures in the same
// `file.go:LINE:COL: message` form as a compile error (e.g.
// `use_test.go:6:2: no required module provides package example.com/x;
// to add it: go get ...` under GOPROXY=off), so the regexp alone would
// false-block on gate infrastructure, violating the #728/#800
// infra-skip contract.
var depResolutionMarkers = []string{
	"no required module provides",
	"missing go.sum entry",
	"cannot find module",
	"cannot find package",
	"cannot query module",
}

// goDiagnosticBlocks reports whether toolchain output carries a clean
// Go compiler / typecheck diagnostic the committed-tree gates must
// BLOCK on (#959): at least one line matches goDiagnosticLine and that
// line's message is not a recognized dependency-resolution form. This
// replaces marker-only classification as the primary block condition —
// a definitive `file.go:LINE:COL:` diagnostic is evidence the tree
// being pushed does not compile, regardless of whether the message text
// is in compileDiagnosticMarkers. A skip now requires evidence the
// toolchain itself failed (no parseable diagnostic, or dep-resolution-
// only diagnostics), not merely a nonzero exit with an unrecognized
// message — the #959 misclassification that let run 07bce059 push an
// uncompilable head.
func goDiagnosticBlocks(output string) bool {
	for _, m := range goDiagnosticLine.FindAllStringSubmatch(output, -1) {
		msg := m[1]
		dep := false
		for _, dm := range depResolutionMarkers {
			if strings.Contains(msg, dm) {
				dep = true
				break
			}
		}
		if !dep {
			return true
		}
	}
	return false
}

// testFailureMarkers are substrings that positively identify a GENUINE
// `go test` failure to block on (#800): `--- FAIL` is a failed
// assertion / sub-test; `panic:` is a test panic. Since #959 these are
// the FIRST of two block conditions in the test phase — a `FAIL <pkg>
// [build failed]` accompanied by a clean compiler diagnostic line now
// also blocks (goDiagnosticBlocks → ErrCommitWouldNotCompile) instead
// of skipping as infra, because a definitive compile failure of the
// tree being pushed is not gate infrastructure. Still-skipping shapes:
// `[setup failed]`, bare `[build failed]` with no diagnostic line,
// dep-resolution errors, `ok\t<pkg>`, `no test files`, exec/OOM noise.
// The skip-on-uncertainty asymmetry of #728/#800 narrows accordingly:
// uncertain means NO parseable diagnostic, not an unrecognized
// diagnostic message — and a block routes to verify_fix_reinvoke (an
// in-place agent fix) rather than killing the stage outright, so the
// false-block cost that originally justified the wide skip no longer
// holds.
var testFailureMarkers = []string{
	"--- FAIL",
	"panic:",
}

// looksLikeTestFailure reports whether `go test` output contains a
// genuine test failure (a failed assertion or a panic), as opposed to a
// test-binary build/setup failure or a dependency-resolution error. Used
// to separate a real test failure (block, category-B) from gate
// infrastructure failures (skip, non-blocking).
func looksLikeTestFailure(output string) bool {
	for _, m := range testFailureMarkers {
		if strings.Contains(output, m) {
			return true
		}
	}
	return false
}

// subtractPaths returns the order-preserving entries of all absent from keep
// (#5222: the build_required_drift_filtered trace names what PresentPaths
// dropped).
func subtractPaths(all, keep []string) []string {
	kept := make(map[string]struct{}, len(keep))
	for _, p := range keep {
		kept[p] = struct{}{}
	}
	var out []string
	for _, p := range all {
		if _, ok := kept[p]; !ok {
			out = append(out, p)
		}
	}
	return out
}

// verifyCommittedTreeCompiles compile-gates the scope-only committed
// tree before the runner pushes it (#728). When a scope-bounded commit
// drops build-required drift (e.g. an interface-conformance stub left in
// a test file the plan didn't declare), the committed tree fails to
// build even though each per-layer change looked complete — and the
// runner would otherwise open a non-compiling PR. This checks out the
// committed HEAD SHA in an isolated git worktree (NOT the operator's
// working tree, which still carries the drift on disk) and runs
// `go vet ./...` per go.work module. `go vet` typechecks test files,
// which `go build` skips, so it catches `does not implement <iface>
// (missing method ...)` that `go build ./...` would miss.
//
// It returns ErrCommitWouldNotCompile (wrapped, naming the drift files)
// on a genuine compile failure: any clean compiler/typecheck diagnostic
// line (goDiagnosticBlocks, #959) or a known diagnostic marker
// (looksLikeCompileError, the backstop). Every infrastructure problem —
// no drift to drop, no go.work (non-Go repo), no Go toolchain, a
// worktree or `go work edit` failure, or a dependency-resolution
// failure — is a NON-blocking skip (logged as compile_gate_skipped,
// returns nil), so the gate never becomes a new failure source in
// non-Go or misconfigured environments. A skip requires the failure to
// look like toolchain/dependency infrastructure (no parseable
// diagnostic, or dep-resolution-only diagnostics) — NOT merely a
// nonzero exit with a message outside the marker list, the #959
// misclassification (#728/#800/#774 history).
//
// After the per-module `go vet` compile check passes, it runs a second
// phase (#800): `go test` on the touched packages (the packages
// containing the DECLARED scopeFiles, NOT the drift dirs — drift is
// excluded from the committed tree) in the SAME isolated committed-HEAD
// worktree. This catches the drift-excluded-test-failure class
// (#780/#776) where a scope-only commit compiles but a necessary test
// fake/helper was dropped as scope drift, so the committed tree's tests
// are red while the agent's full working tree is green. A genuine test
// failure (`--- FAIL`/`panic:`) returns ErrCommittedTestsFailed; a test
// package that fails to BUILD with a clean compiler diagnostic returns
// ErrCommitWouldNotCompile (#959 — `[build failed]` plus a
// file:line:col diagnostic is a definitive compile failure of the tree
// being pushed, not infra); only genuine test-infrastructure failures
// (deps unresolvable, setup failure, exec error, no parseable
// diagnostic) are a non-blocking skip (test_gate_skipped). The test
// phase runs ONLY on the drift-present path — the len(drift)==0 and
// empty-scope fast paths return before it.
func verifyCommittedTreeCompiles(ctx context.Context, repoDir, headSHA string, drift, scopeFiles []string, logSink io.Writer) error {
	// Fast paths (zero runtime on the common case): no excluded files
	// means nothing build-required could have been dropped; no go.work at
	// the repo root means this isn't a Go workspace to vet.
	if len(drift) == 0 {
		return nil
	}
	if _, err := os.Stat(filepath.Join(repoDir, "go.work")); err != nil {
		return nil
	}

	skip := func(reason, detail string) {
		_, _ = fmt.Fprintf(logSink,
			`{"event":"compile_gate_skipped","head_sha":%q,"reason":%q,"detail":%q}`+"\n",
			headSHA, reason, detail)
	}

	// Isolated worktree at the committed SHA. os.MkdirTemp makes the
	// parent; the worktree target is a not-yet-existing child because
	// `git worktree add` refuses a populated path. Both are torn down on
	// return (worktree remove unregisters it from the source repo; the
	// RemoveAll is belt-and-suspenders for the parent).
	parent, err := os.MkdirTemp("", "fishhawk-compilegate-*")
	if err != nil {
		skip("worktree_tmp", err.Error())
		return nil
	}
	wt := filepath.Join(parent, "tree")
	defer func() {
		_ = gitops.NewCommand(ctx, gitops.CommandOptions{}, "-C", repoDir, "worktree", "remove", "--force", wt).Run()
		_ = os.RemoveAll(parent)
	}()

	if out, err := gitops.NewCommand(ctx, gitops.CommandOptions{Policy: gitops.Materialize}, "-C", repoDir,
		"worktree", "add", "--detach", wt, headSHA).CombinedOutput(); err != nil {
		// A worktree-add failure is itself an *exec.ExitError but is NOT a
		// compile failure (reviewer concern 1) — treat as infra-skip.
		skip("worktree_add", strings.TrimSpace(string(out)))
		return nil
	}

	// Enumerate the workspace modules from the committed go.work.
	workCmd := exec.CommandContext(ctx, "go", "work", "edit", "-json")
	workCmd.Dir = wt
	// Gate subprocess running on the committed agent tree — strip runner
	// credentials from its env (ADR-029 #650 item 4).
	workCmd.Env = sanitizedGateEnv()
	workOut, err := workCmd.Output()
	if err != nil {
		// `go` missing (exec start error) or `go work edit` failure — infra,
		// not a compile failure (reviewer concern 1). Skip.
		skip("go_work_edit", err.Error())
		return nil
	}
	var workspace struct {
		Use []struct {
			DiskPath string `json:"DiskPath"`
		} `json:"Use"`
	}
	if err := json.Unmarshal(workOut, &workspace); err != nil {
		skip("go_work_parse", err.Error())
		return nil
	}

	// Per-module `go vet ./...`. Running from the repo root fails (no root
	// go.mod in this multi-module workspace), so iterate the modules the
	// same way the CLAUDE.md coverage loop does.
	for _, m := range workspace.Use {
		vetCmd := exec.CommandContext(ctx, "go", "vet", "./...")
		vetCmd.Dir = filepath.Join(wt, m.DiskPath)
		vetCmd.Env = sanitizedGateEnv()
		out, verr := vetCmd.CombinedOutput()
		if verr == nil {
			continue
		}
		var exitErr *exec.ExitError
		if !errors.As(verr, &exitErr) {
			// vet never ran (go missing / exec start failure) — infra-skip.
			skip("vet_exec", verr.Error())
			return nil
		}
		// vet ran and exited non-zero. Block on any clean compiler /
		// typecheck diagnostic line (goDiagnosticBlocks, #959) or a known
		// diagnostic marker (looksLikeCompileError, the backstop); a
		// dependency-resolution failure (cold cache / no network) or a
		// nonzero exit with no parseable diagnostic is a non-blocking skip.
		// Note this means a vet ANALYZER finding (plain file:line:col under
		// a `# pkg` header) now blocks too — deliberate (#959): CI's
		// golangci-lint bundles govet so the PR would red-line anyway, and
		// a block routes to verify_fix_reinvoke rather than failing the
		// stage. `continue` (not return) so a skipped failure in ONE module
		// doesn't abandon the gate — a later module may still carry the
		// real build-required-drift compile error.
		vetOut := strings.TrimSpace(string(out))
		if !looksLikeCompileError(vetOut) && !goDiagnosticBlocks(vetOut) {
			skip("vet_nonzero_non_compile", vetOut)
			continue
		}
		return fmt.Errorf("%w: PR would not compile; %d file(s) outside scope are build-required: %s\n%s",
			gitops.ErrCommitWouldNotCompile, len(drift), strings.Join(drift, ", "), vetOut)
	}

	// Test phase (#800): the committed tree compiles, but a dropped
	// scope-drift test fake/helper can still leave a touched package's
	// tests red. Run `go test` on the packages containing the declared
	// scope files (NOT the drift dirs — those are excluded from the tree)
	// in the SAME committed-HEAD worktree. Plain `go test` (no -race): CI
	// runs -race separately; this is the fast touched-package pre-push
	// check. Empty scope (plan_missing `git add -A` fallback) → nothing to
	// derive packages from, skip.
	if len(scopeFiles) == 0 {
		return nil
	}
	skipTest := func(reason, detail string) {
		_, _ = fmt.Fprintf(logSink,
			`{"event":"test_gate_skipped","head_sha":%q,"reason":%q,"detail":%q}`+"\n",
			headSHA, reason, detail)
	}
	for _, m := range workspace.Use {
		pkgArgs := touchedPackageArgs(m.DiskPath, scopeFiles)
		if len(pkgArgs) == 0 {
			continue
		}
		testCmd := exec.CommandContext(ctx, "go", append([]string{"test"}, pkgArgs...)...)
		testCmd.Dir = filepath.Join(wt, m.DiskPath)
		testCmd.Env = sanitizedGateEnv()
		out, terr := testCmd.CombinedOutput()
		if terr == nil {
			continue
		}
		var exitErr *exec.ExitError
		if !errors.As(terr, &exitErr) {
			// go test never ran (go missing / exec start failure) — infra-skip.
			skipTest("test_exec", terr.Error())
			continue
		}
		// go test ran and exited non-zero. A positively identified test
		// failure (`--- FAIL`/`panic:`) blocks first; then a `[build
		// failed]` accompanied by a clean compiler diagnostic line is a
		// definitive compile failure of the tree being pushed, not infra,
		// and blocks as ErrCommitWouldNotCompile (#959). Only outputs with
		// neither — `[setup failed]`, dep resolution, exec/OOM noise —
		// skip as gate infrastructure.
		testOut := strings.TrimSpace(string(out))
		if looksLikeTestFailure(testOut) {
			return fmt.Errorf("%w: committed tree tests fail; %d file(s) outside scope are build/test-required: %s\n%s",
				gitops.ErrCommittedTestsFailed, len(drift), strings.Join(drift, ", "), testOut)
		}
		if goDiagnosticBlocks(testOut) {
			return fmt.Errorf("%w: committed tree's test packages do not compile; %d file(s) outside scope are build-required: %s\n%s",
				gitops.ErrCommitWouldNotCompile, len(drift), strings.Join(drift, ", "), testOut)
		}
		skipTest("test_nonzero_non_failure", testOut)
	}
	return nil
}

// touchedPackageArgs derives the `go test` package arguments for one
// go.work module from the declared scope files (#800). For each scope
// file that falls under the module's DiskPath, it collects the distinct
// module-relative directory as a `./<reldir>/...` pattern (a root-level
// file maps to `.`), bounding the test phase to the touched packages
// rather than the whole module (`./...`). Returns nil when no scope file
// lies under the module, so non-Go scope files in other modules neither
// block nor false-skip.
func touchedPackageArgs(diskPath string, scopeFiles []string) []string {
	modPrefix := filepath.ToSlash(filepath.Clean(diskPath))
	if modPrefix == "." {
		modPrefix = ""
	}
	seen := map[string]bool{}
	var args []string
	for _, f := range scopeFiles {
		f = filepath.ToSlash(filepath.Clean(f))
		var rel string
		switch {
		case modPrefix == "":
			rel = f
		case f == modPrefix:
			rel = "."
		case strings.HasPrefix(f, modPrefix+"/"):
			rel = strings.TrimPrefix(f, modPrefix+"/")
		default:
			continue
		}
		dir := filepath.ToSlash(filepath.Dir(rel))
		var arg string
		if dir == "." {
			arg = "."
		} else {
			arg = "./" + dir + "/..."
		}
		if !seen[arg] {
			seen[arg] = true
			args = append(args, arg)
		}
	}
	return args
}

// resolveImplementBaseRef resolves the PR base branch for the implement push
// path: --base-branch flag > GITHUB_REF_NAME env > "main", the same
// flag > env > default precedence as the repo lookup. Shared by
// openPRAndShipArtifact and the base-rebase-conflict re-invoke handler (#989).
func resolveImplementBaseRef(cfg config) string {
	baseRef := cfg.baseBranch
	if baseRef == "" {
		baseRef = os.Getenv("GITHUB_REF_NAME")
	}
	if baseRef == "" {
		baseRef = "main"
	}
	return baseRef
}

// openImplementChangeRequest opens the implement-stage change request on the
// configured forge (ADR-058 / E45.5): a GitHub pull request by default, or a
// GitLab merge request when cfg.forge=="gitlab". Both return the unified
// OpenPRResult (number/iid + web URL) the artifact upload consumes, so the seam
// is fully contained here and every downstream call stays forge-agnostic. The
// GitHub OpenPRArgs.Owner/Repo pair is the same "owner/name" slug GitLab needs
// as its namespaced project path, so the MR path just rejoins them.
func openImplementChangeRequest(ctx context.Context, cfg config, token string, args gitops.OpenPRArgs) (*gitops.OpenPRResult, error) {
	if cfg.forge == forgeGitLab {
		return newMROpener(token, cfg.gitlabBaseURL).OpenMR(ctx, gitops.OpenMRArgs{
			ProjectPath:  args.Owner + "/" + args.Repo,
			SourceBranch: args.Head,
			TargetBranch: args.Base,
			Title:        args.Title,
			Description:  args.Body,
		})
	}
	return newPROpener(token).OpenPR(ctx, args)
}

// runnerNow is the wall clock the re-auth path reports its held-token age from.
// Package-level so tests inject a deterministic clock (there was no such seam in
// this package before #2730).
var runnerNow = time.Now

// openChangeRequestWithReauth opens the implement-stage change request and, on a
// 401 ONLY, re-authenticates and re-attempts EXACTLY ONCE (#2730).
//
// The fault it closes: the credential is minted at the TOP of
// openPRAndShipArtifact but the forge write happens after CommitAndPush — whose
// committed-tree re-verify can run for minutes — and the backend's
// githubapp.CachedProvider only guarantees RefreshLeadTime (5m) of remaining life
// at mint. A GitHub App installation token lives ~1 hour, so a full-hour stage
// can push the gate-verified commit successfully and then die `401 Bad
// credentials` at PR-open, failing the whole stage after the work already landed
// on the run branch. Since #3443 the push path ALSO refreshes the token after
// the verify hook (gitops RefreshPushToken), rebinding the credential this
// helper receives — so the PR-open normally holds a seconds-old token and this
// 401-reauth is the backstop for the forge write, not the primary defence.
//
// The contract, all three parts load-bearing:
//
//   - 401-ONLY. The trigger is errors.Is(err, gitops.ErrUnauthorized), which the
//     gitops layer wraps onto 401 responses only. A 403 (valid credential,
//     insufficient permission), a 422, or a 5xx passes through UNCHANGED — same
//     error value, same downstream category, no re-mint, no second attempt.
//   - EXACTLY ONCE. The re-attempt is straight-line code, not a loop, so a
//     genuinely-invalid credential costs one extra HTTP call and never becomes an
//     unbounded retry.
//   - NO DUPLICATE PR. gitops.OpenPR is idempotent adopt-then-create (#2167): it
//     lists by head first and adopts, so a re-attempt after a partial failure
//     cannot open a second pull request.
//
// heldSince is when THIS runner obtained the token, so the reported
// token_held_seconds is a LOWER BOUND on true token age — CachedProvider can
// serve an already-aged cached token. The field is named for what it measures
// (see the runner README).
//
// Each outcome is self-diagnosing in the recorded failure reason: an expiry a
// fresh credential FIXES is not a failure at all (just a
// pr_open_reauth_succeeded event), a re-mint that itself failed names both
// faults, and a fresh credential rejected too is reported explicitly as a
// genuinely-invalid credential rather than a mid-stage expiry.
func openChangeRequestWithReauth(
	ctx context.Context,
	cfg config,
	logSink io.Writer,
	token string,
	heldSince time.Time,
	remint func(context.Context) (string, error),
	args gitops.OpenPRArgs,
) (*gitops.OpenPRResult, error) {
	res, err := openImplementChangeRequest(ctx, cfg, token, args)
	if err == nil {
		return res, nil
	}
	if !errors.Is(err, gitops.ErrUnauthorized) {
		// Byte-identical pass-through: BOTH return values verbatim — the error
		// value itself, not a wrap, AND whatever result the opener paired with
		// it. openImplementChangeRequest returns a nil result on every error
		// path today, so this is identical to returning nil; forwarding res
		// rather than nil means the pass-through does not silently drop a
		// partial result if that ever changes, so the "error implies nil
		// result" invariant is not load-bearing at this seam.
		return res, err
	}

	heldSeconds := int64(runnerNow().Sub(heldSince) / time.Second)
	_, _ = fmt.Fprintf(logSink,
		`{"event":"pr_open_reauth_attempted","run_id":%q,"stage_id":%q,"token_held_seconds":%d}`+"\n",
		cfg.runID, cfg.stageID, heldSeconds)

	fresh, mintErr := remint(ctx)
	if mintErr != nil {
		return nil, fmt.Errorf("the forge rejected the credential this stage had held for %ds, and re-minting a fresh one failed (%v): %w",
			heldSeconds, mintErr, err)
	}

	res, err2 := openImplementChangeRequest(ctx, cfg, fresh, args)
	if err2 == nil {
		_, _ = fmt.Fprintf(logSink,
			`{"event":"pr_open_reauth_succeeded","run_id":%q,"stage_id":%q,"token_held_seconds":%d}`+"\n",
			cfg.runID, cfg.stageID, heldSeconds)
		return res, nil
	}
	if errors.Is(err2, gitops.ErrUnauthorized) {
		return nil, fmt.Errorf("a freshly minted credential was rejected too, so this is NOT a mid-stage token expiry: the credential is genuinely invalid for this repo — %s: %w",
			reauthRemedyHint(cfg), err2)
	}
	return nil, fmt.Errorf("after credential refresh: %w", err2)
}

// reauthRemedyHint names the operator-side fix for a genuinely-invalid
// credential, per forge.
func reauthRemedyHint(cfg config) string {
	if cfg.forge == forgeGitLab {
		return "verify FISHHAWK_GITLAB_TOKEN is valid and carries `api` scope"
	}
	repoHint := cfg.githubRepo
	if repoHint == "" {
		repoHint = os.Getenv("GITHUB_REPOSITORY")
	}
	if repoHint == "" {
		repoHint = "the target repo"
	}
	return fmt.Sprintf("verify the Fishhawk GitHub App is installed on %s with pull-request write access", repoHint)
}

// implementBranchRouting is the resolved branch routing for an implement
// push: which branch the stage commits to and which of the three mutually
// exclusive paths (fix-up / decomposed child / standalone) it is on.
// Factored out of openPRAndShipArtifact so the base-rebase-conflict
// re-invoke handler (#989) can resolve the same run branch to re-checkout
// without duplicating the routing logic.
type implementBranchRouting struct {
	branch       string
	isDecomposed bool
	isSubsequent bool
	isFixup      bool
	// freshFetchBase, when non-empty, makes CommitAndPush cut the run
	// branch from a freshly-fetched origin/<base> instead of ambient HEAD
	// (ADR-035 prevention, #861). Set in the standalone default case and on
	// the decomposed-first-child case that creates the shared branch (#865).
	freshFetchBase string
}

// forceWithLease reports whether the ship push should use --force-with-lease.
// True ONLY for the STANDALONE sole-writer run-owned branch (ADR-035 / #1872):
// a standalone re-run after a partial prior ship can find its own branch
// carrying a stale head, so the lease — bound to the observed remote head in
// gitops — overwrites only that self-owned stale ref. Decomposed children (each
// cuts a fresh sole-writer slice branch, subsequent siblings rebase) and fix-ups
// (rebase their existing PR branch) keep it FALSE.
func (r implementBranchRouting) forceWithLease() bool {
	return !r.isFixup && !r.isDecomposed
}

// The ctx/repoDir params are unused under ADR-041 (#1141): routing no longer
// consults remoteBranchExists for a decomposed child (each child cuts a fresh
// sole-writer slice branch). They are retained — passed by every caller and
// named `_` — so a future fan-in variant (E24.2) that needs the remote read
// can re-enable it without a signature/call-site change.
func resolveImplementBranchRouting(_ context.Context, cfg config, _, baseRef string) (implementBranchRouting, error) {
	var r implementBranchRouting
	switch {
	case cfg.fixup:
		// Fix-up pass (#762): commit onto the EXISTING PR branch and rebase
		// it from the remote first (fetch + checkout + pull --rebase), the
		// same shared-branch path subsequent decomposed children use. The
		// open PR tracks this branch, so the pushed fix-up commit updates it
		// — no OpenPR (a PR already exists for head→base), no fresh artifact.
		r.isFixup = true
		r.branch = cfg.fixupBranch
		r.isSubsequent = true
	case cfg.decomposedFromRunID != "":
		// Per-child sole-writer slice branch (E24.1 / #1141 / ADR-041
		// point 1): each child pushes onto its own
		// fishhawk/run-<parent>/slice-<n>, replacing the pre-ADR-041
		// shared fishhawk/run-<parent> branch every sibling force-pushed.
		// isDecomposed stays true so the scope-gate exemptions and the
		// child_pushed audit/report path (both keyed on it) are preserved;
		// only the push MECHANICS decouple. A FRESH child's slice branch is
		// absent on the remote — cut it fresh from the authoritative base
		// (ADR-035 prevention, #861/#865) and leave isSubsequent false so
		// RebaseFromRemote is false (no prior sibling commit to rebase onto;
		// fan-in is E24.2). A RESUMED or retried child's slice branch may
		// already exist (#3973): run() then bases the child on that branch's
		// tip and pins it, so CommitAndPush cuts the branch from the pinned
		// slice tip (PinnedBaseSHA) and the non-force push is a fast-forward.
		// freshFetchBase stays baseRef either way; the pin, when set, replaces
		// the commit-time fetch of it.
		r.isDecomposed = true
		r.branch = childSliceBranch(cfg.decomposedFromRunID, runSliceIndex)
		r.freshFetchBase = baseRef
	default:
		r.branch = fmt.Sprintf("fishhawk/run-%s/stage-%s", shortID(cfg.runID), shortID(cfg.stageID))
		// Standalone single-writer run: cut the branch from the freshly-
		// fetched authoritative base so a foreign ambient-HEAD commit (#797)
		// can't become the recorded fork point (ADR-035 prevention, #861).
		r.freshFetchBase = baseRef
	}
	if r.isFixup && r.branch == "" {
		return r, errors.New("upload: fix-up pass requires a non-empty existing PR branch (fixup_branch)")
	}
	return r, nil
}

// gitLabPushCredentialEnv is the env var the runner reads its GitLab push /
// MR-open credential from. It is DUPLICATED across the modules that each need
// their own copy (gateenv.go, runner/internal/agentenv, runner/internal/acceptenv,
// cli/cmd/fishhawk/doctor_verify.go, and the MCP server's runner_credentials
// doctor rung in backend/internal/mcpserver/onboard.go) because the runner and
// backend are separate Go modules with no import edge; each side's tests assert
// the literal so a rename reddens the other rather than silently decoupling.
const gitLabPushCredentialEnv = "FISHHAWK_GITLAB_TOKEN"

// errGitLabPushCredentialMissing is the ONE actionable message both the
// startup preflight (gitLabPushCredentialRequired, run()) and the late mint
// (mintImplementToken) emit when the gitlab push credential is absent. Sharing
// one error value is what makes "the preflight fails with the same actionable
// error" structural rather than two hopeful string copies.
var errGitLabPushCredentialMissing = errors.New("this run targets the gitlab forge (--forge=gitlab) but " + gitLabPushCredentialEnv + " is not set; " +
	"export a GitLab access token with `api` scope so the runner can push the run branch and open the merge request")

// resolveGitLabPushToken reads the gitlab push credential through the injected
// getenv seam and fails closed on an absent OR whitespace-only value. The
// whitespace-only rejection is a deliberate TIGHTENING over the pre-#3617
// `tok == ""` test: a variable set to " " would previously have been handed to
// the push as a credential and failed opaquely at the remote.
//
// getenv is injected rather than calling os.Getenv directly so the preflight's
// table test can drive every branch without t.Setenv racing the shared process
// environment; mintImplementToken and the preflight both pass os.Getenv.
func resolveGitLabPushToken(getenv func(string) string) (string, error) {
	tok := getenv(gitLabPushCredentialEnv)
	if strings.TrimSpace(tok) == "" {
		return "", errGitLabPushCredentialMissing
	}
	return tok, nil
}

// gitLabPushCredentialRequired reports whether this stage WILL reach
// mintImplementToken's gitlab branch, i.e. whether it will push with the
// FISHHAWK_GITLAB_TOKEN credential.
//
// WHY `implement && !noPR` is exactly that set: the three push shapes computed
// later (willOpenPR, willPushChild, willPushFixup) are each gated on
// stageType == "implement", and openPRAndShipArtifact short-circuits on
// cfg.noPR BEFORE the mint — so no plan stage, no acceptance stage and no
// --no-pr standalone implement reaches the credential. A fix-up pass and a
// decomposition child are both implement stages WITHOUT --no-pr on every
// supported dispatch path (the #2691 refusal above rejects the --no-pr
// combinations outright), so both are correctly REQUIRED here.
//
// The predicate is deliberately RUNNER-CHANNEL-BLIND: it keys on the forge and
// the stage, never on detectRunnerKind. A gitlab_ci job whose
// FISHHAWK_GITLAB_TOKEN CI/CD variable is missing would fail at the push
// exactly as a local runner does, and the runner CAN read that variable via
// os.Getenv in that channel, so covering both channels is intended. (Only the
// MCP server's runner_credentials doctor rung is blind to the gitlab_ci
// channel — its process cannot see a CI/CD variable on the GitLab instance.)
func gitLabPushCredentialRequired(stageType string, cfg config) bool {
	return stageType == "implement" && !cfg.noPR && cfg.forge == forgeGitLab
}

// mintImplementToken resolves the push/PR-create credential for an implement
// stage. It always mints a fresh App installation token (App tokens are
// ~1-hour TTL and a long agent run can outlive the auth pre-step's token);
// when no App installation is attributed to the run (a local / MCP run on a
// repo with no App) it falls back to the operator's local `gh` CLI token
// (#713) — a user OAuth token authenticates both `git push` over HTTPS and the
// REST PR-create call. Shared by the open-PR push path (openPRAndShipArtifact)
// and the zero-re-run exempt resolution (openHeldCommitPR, #1231) so both
// resolve the credential identically.
func mintImplementToken(ctx context.Context, cfg config, client uploadClient, issued *upload.IssuedKey, logSink io.Writer) (string, error) {
	// GitLab forge (ADR-058 / E45.5): there is no GitHub App broker to mint
	// against. The push + MR-create credential is the operator-supplied
	// FISHHAWK_GITLAB_TOKEN (a group/project access token with api scope);
	// fail with an actionable error naming the env var when it is absent.
	if cfg.forge == forgeGitLab {
		tok, err := resolveGitLabPushToken(os.Getenv)
		if err != nil {
			return "", err
		}
		_, _ = fmt.Fprintf(logSink,
			`{"event":"installation_token_received","run_id":%q,"stage_id":%q,"source":"gitlab_env"}`+"\n",
			cfg.runID, cfg.stageID,
		)
		return tok, nil
	}

	tokenRes, err := client.FetchInstallationToken(ctx, upload.FetchInstallationTokenArgs{
		RunID:      cfg.runID,
		StageID:    cfg.stageID,
		PrivateKey: issued.PrivateKey,
	})
	switch {
	case err == nil:
		_, _ = fmt.Fprintf(logSink,
			`{"event":"installation_token_received","run_id":%q,"stage_id":%q,"source":"backend"}`+"\n",
			cfg.runID, cfg.stageID,
		)
		return tokenRes.Token, nil
	case errors.Is(err, upload.ErrNoInstallation):
		ghTok, ghErr := ghAuthToken(ctx)
		if ghErr != nil {
			repoHint := cfg.githubRepo
			if repoHint == "" {
				repoHint = os.Getenv("GITHUB_REPOSITORY")
			}
			if repoHint == "" {
				repoHint = "the target repo"
			}
			return "", fmt.Errorf("this run has no GitHub App installation and no `gh` CLI token is available for the push + PR fallback; "+
				"either install the Fishhawk GitHub App on %s, or run `gh auth login` so the runner can use your local token: %w",
				repoHint, ghErr)
		}
		_, _ = fmt.Fprintf(logSink,
			`{"event":"installation_token_received","run_id":%q,"stage_id":%q,"source":"gh_cli"}`+"\n",
			cfg.runID, cfg.stageID,
		)
		return ghTok, nil
	default:
		return "", fmt.Errorf("fetch installation token: %w", err)
	}
}

// mintBaseAuthToken resolves a fresh installation token for the PRE-INVOKE
// base-establishment git operations (the fix-up base-checkout fetch, the
// decomposed-child base fetch, the wave-base ls-remote, the acceptance-tree
// object fetch) so those remote-touching commands authenticate per-invocation
// with a non-expired credential and reset any stale persisted extraheader
// (#1951). It is a thin, NEVER-FATAL wrapper over mintImplementToken: a nil
// client or issued key, or ANY mint error, emits a base_auth_token_unavailable
// degrade event and returns "" so the caller proceeds with AMBIENT auth rather
// than failing the stage — base establishment must never fail on the mint
// itself. Returning "" is never reset-only: AuthEnvForRemote no-ops on an empty
// token, so the github_actions flow (where actions/checkout's live extraheader
// is the intended ambient auth) is preserved on the degrade path and upgraded
// to self-sufficient fresh-token auth only when a token actually mints.
func mintBaseAuthToken(ctx context.Context, cfg config, client uploadClient, issued *upload.IssuedKey, logSink io.Writer) string {
	if client == nil || issued == nil {
		_, _ = fmt.Fprintf(logSink,
			`{"event":"base_auth_token_unavailable","run_id":%q,"stage_id":%q,"detail":%q}`+"\n",
			cfg.runID, cfg.stageID, "nil upload client or unissued signing key")
		return ""
	}
	token, err := mintImplementToken(ctx, cfg, client, issued, logSink)
	if err != nil {
		_, _ = fmt.Fprintf(logSink,
			`{"event":"base_auth_token_unavailable","run_id":%q,"stage_id":%q,"detail":%q}`+"\n",
			cfg.runID, cfg.stageID, err.Error())
		return ""
	}
	return token
}

// heldCommitShipCategory classifies a ship failure on the held-commit resume
// path (openHeldCommitPR). EVERY failure here — including a backend rejection of
// the artifact body (upload.ErrPullRequestInvalid) — is category C, i.e.
// RETRYABLE. Three facts make that correct, and they are the reasoning this
// change exists to record at the site (#2566):
//
//   - The artifact body this path ships is RUNNER-ASSEMBLED from
//     backend-advertised held-commit coordinates (head_sha/base_sha/branch) plus
//     the PR title/body — no committed-tree gate verdict, no operator constraint,
//     is involved. So a 400 pull_request_invalid here (the #2563 base_sha
//     omission being the observed instance) is a runner/backend WIRE defect, not
//     an operator constraint violation. Once that defect is fixed, the run is
//     recoverable, and category B would leave it permanently unretryable.
//   - A retry on this path is cheap and safe BY CONSTRUCTION: the held-commit
//     short-circuit sits BEFORE the prompt read and the agent wiring, so the
//     agent invoker is structurally unreachable; the pr_open resume re-proves the
//     remote tip before touching the forge; and OpenPR is idempotent
//     adopt-then-create (#2167). An unbounded retry costs only idempotent
//     PR-open attempts, never a ~$20 agent pass.
//   - This DIVERGES from pushFailureCategory DELIBERATELY. That classifier keeps
//     ErrPullRequestInvalid at category B for two reasons that do not hold here:
//     the ordinary push path's artifact body carries AGENT-authored PR text, and
//     its retry costs a full agent pass. The divergence is a decision, not drift;
//     TestPushFailureCategory_PullRequestInvalidStaysB guards it.
//
// Kept as a named function rather than an inline branch so the reasoning travels
// with the code and a future reader cannot re-derive the old B mapping from the
// (now corrected) upload.ErrPullRequestInvalid doc comment.
func heldCommitShipCategory(_ error) string {
	return "C"
}

// openHeldCommitPR resolves an operator EXEMPT decision on a scope-completeness
// park (#1231) with ZERO agent re-invocation. The implement stage previously
// parked because the missing-declared-scope-file gate was its sole failure, and
// the runner pushed the gate-verified commit to heldBranch at heldSHA WITHOUT
// opening a PR. The operator decided exempt, so this opens the PR from that
// exact held commit and ships the pull_request artifact — no agent, no gates, no
// CommitAndPush (the commit and its tree are unchanged from the park). ADR-035
// sole-writer holds: the same run that wrote the branch opens its PR, and the
// opened-PR head is byte-identical to the held tree.
//
// Returns a process exit code (exitOK / exitFailure). A push/PR/report failure
// reports a "failed" outcome to /pull-request so the dispatched stage the trace
// gate left in `running` lands `failed` rather than hanging — symmetric with
// openPRAndShipArtifact's failure path, minus the (absent) commit.
// resumeKind DISCRIMINATES the two recoveries this function serves (#2169):
//   - "" — the legacy #1231 scope-completeness EXEMPT resolution. Byte-identical
//     to every pre-#2169 call: the scope_completeness_pr_opened event, the
//     scope_exempt_open_pr failure reason, no remote-tip probe, and a failure
//     report that carries no checkpoint.
//   - "pr_open" — the PR-open CHECKPOINT resume. The stage already committed and
//     PUSHED and then failed opening the PR or shipping the artifact. Two
//     behaviors differ. (a) REMOTE-TIP GUARD: unlike an exempt park, this held
//     commit passed no operator gate, so the run branch's remote tip must STILL
//     equal heldSHA before the forge is touched — a branch moved by
//     fishhawk_reset_run_branch would otherwise produce an artifact whose
//     head_sha lies about what was shipped. An absent, moved, or unreadable tip
//     fails category C having opened NO PR. (b) REPEATABLE RESUME: the failure
//     report re-carries the checkpoint, so a resume that itself fails (the
//     outage is still up) leaves the NEXT retry_stage resumable rather than
//     silently degrading back to a full agent re-run.
//   - "push" — the PUSH-FAILURE resume (E45.86 / #3621): publish the
//     locally-held commit, then open the PR. For a DECOMPOSITION CHILD
//     (#4079) it publishes the slice branch, reports outcome "pushed" and
//     returns without opening a PR; a child served any other kind is refused
//     (child_resume_kind_unsupported) before any forge touch.
func openHeldCommitPR(ctx context.Context, cfg config, heldSHA, heldBranch, heldBaseSHA, resumeKind, servedVerifiedTreeSHA, servedPRTitle, servedPRBody string, logSink io.Writer, client uploadClient, issued *upload.IssuedKey) int {
	isPROpenResume := resumeKind == resumeKindPROpen
	// E45.86 / #3621. isPushResume selects the PUBLISH arm: the held commit
	// exists LOCALLY only, so this resume pushes it (after re-proving the tree
	// and a non-clobber ancestry check) and then falls into the SAME PR-open +
	// ship tail. pushed flips to true the instant the branch is published, which
	// is what makes the re-armed checkpoint describe the state the run is
	// actually in rather than the state it started the resume in.
	isPushResume := resumeKind == resumeKindPush
	// #4079. isChildResume selects the DECOMPOSITION-CHILD arm. A child never
	// opens a pull request (ADR-032: the parent opens one consolidated PR), so
	// its push resume publishes the held commit to the slice branch and reports
	// outcome "pushed" — the same report the ordinary child arm sends — instead
	// of falling into the PR-open + artifact tail. Every non-push kind is
	// refused for a child before any token mint or forge touch.
	isChildResume := cfg.decomposedFromRunID != ""
	if isChildResume && isPushResume {
		cfg.useHeldChildPR(servedPRBody)
	}
	pushed := false
	failedReason := "scope_exempt_open_pr"
	switch {
	case isPROpenResume:
		failedReason = "pr_open_resume"
	case isPushResume:
		failedReason = "push_resume"
	}
	// failWithToken is the three-argument form (E45.86 / #3621 operator
	// condition 3): `token` is a BOUNDED refusal-reason identifier, logged on
	// push_resume_refused and PREFIXED into the reported reason so tests and
	// operators assert reason IDENTITY rather than prose.
	//
	// It also decides whether the checkpoint is RE-ARMED:
	//   - a PERMANENT token reports with resumeKindPushDiscarded, which arms
	//     nothing and instead tells the backend to audit the discarded verified
	//     tree. The next retry is an ordinary agent re-run and the retry-side
	//     supersede fires normally.
	//   - a TRANSIENT token re-arms the push checkpoint, so a fault that clears
	//     (an unreadable remote, a mint blip, the push itself) leaves the NEXT
	//     retry resumable — the repeatable-resume property #2169 established for
	//     the pr_open kind.
	//   - ONCE PUSHED, the branch is published, so the re-arm degrades to the
	//     ordinary pr_open kind regardless of the token.
	var failWithToken func(category, token, reason string) int
	fail := func(category, reason string) int {
		_, _ = fmt.Fprintf(logSink,
			`{"event":"runner_failed","reason":%q,"detail":%q}`+"\n", failedReason, reason)
		// REPEATABLE RESUME (#2169): re-report the checkpoint on a pr_open resume
		// so the next retry_stage resumes again. Without this, one failed resume
		// erases the checkpoint from the newest audit entry and a ~30-minute
		// outage spanning several retries degrades back to a full agent re-run —
		// the exact loss this issue exists to eliminate. The legacy exempt path
		// reports WITHOUT a checkpoint, keeping #1231's audit shape unchanged.
		var cp *pushCheckpoint
		if (isPROpenResume || isPushResume) && heldBranch != "" && heldSHA != "" {
			// E45.86 / #3621: name the kind the run is ACTUALLY in. A push resume
			// that has not published yet re-arms as "push"; once the push landed
			// the branch is on the remote, so any later failure re-arms as the
			// ordinary pr_open kind.
			reArmKind := resumeKindPROpen
			// #4079: a CHILD re-arms as push even after publishing — it has no
			// PR to open, and pr_open would send the next retry to open one from
			// the slice branch. Re-serving push is safe at an equal tip: the
			// non-clobber guard accepts tip == heldSHA and PushCommittedBranch is
			// idempotent there, so the next retry just re-reports pushed.
			if isPushResume && (!pushed || isChildResume) {
				reArmKind = resumeKindPush
			}
			cp = &pushCheckpoint{
				branch: heldBranch, headSHA: heldSHA, baseSHA: heldBaseSHA, armed: true,
				resumeKind:      reArmKind,
				verifiedTreeSHA: servedVerifiedTreeSHA,
				// #2570: re-carry the SERVED PR text as well as the coordinates. A
				// resume that itself fails must not ERASE the recovered text from
				// the newest audit entry — that would silently degrade the NEXT
				// retry back to the placeholder, the same repeatable-resume property
				// #2169 established for the coordinates.
				prTitle: servedPRTitle, prBody: servedPRBody,
				// ADR-140 (#5047) D9: a failed resume keeps the served required
				// review, anchored to the head this resume holds, so repeated
				// failures never lose it.
				reviewObligation: heldReviewObligationFor(cfg, heldSHA),
			}
		}
		// Best-effort: this closure returns exitFailure, so the detached reaper
		// backstop engages regardless of whether the report landed.
		_ = reportPullRequestFailure(ctx, cfg, logSink, client, issued, category, reason, cp)
		return exitFailure
	}
	failWithToken = func(category, token, reason string) int {
		_, _ = fmt.Fprintf(logSink,
			`{"event":"push_resume_refused","run_id":%q,"stage_id":%q,"reason":%q,"permanent":%t}`+"\n",
			cfg.runID, cfg.stageID, token, permanentPushResumeRefusals[token])
		detail := token + ": " + reason
		if !pushed && permanentPushResumeRefusals[token] {
			// PERMANENT refusal: report the DISCARD instead of a checkpoint, so the
			// verified tree being thrown away is audited at the decline point
			// (operator condition 2) and the next retry is an honest full re-run.
			_, _ = fmt.Fprintf(logSink,
				`{"event":"runner_failed","reason":%q,"detail":%q}`+"\n", failedReason, detail)
			_ = reportPullRequestFailure(ctx, cfg, logSink, client, issued, category, detail, &pushCheckpoint{
				branch: heldBranch, headSHA: heldSHA, baseSHA: heldBaseSHA, armed: true,
				resumeKind:      resumeKindPushDiscarded,
				verifiedTreeSHA: servedVerifiedTreeSHA,
			})
			return exitFailure
		}
		return fail(category, detail)
	}
	if cfg.runID == "" || cfg.stageID == "" {
		return fail("C", "exempt open-PR requires --run-id and --stage-id")
	}
	if issued == nil {
		return fail("C", "exempt open-PR: signing key not issued")
	}
	if heldBranch == "" || heldSHA == "" {
		return fail("C", "exempt open-PR: backend did not advertise held_commit_branch/held_commit_sha")
	}
	// NO-ORPHAN GUARD (#2563): the backend's success-arm validate() REQUIRES
	// base_sha, so an exempt resume without it would open the PR on the forge
	// and then always fail category-B shipping the artifact — leaving the PR
	// orphaned behind a failed stage (#2562). Refuse BEFORE minting the token
	// or calling the forge: fail category-C naming the missing field rather
	// than opening a PR we cannot ship. The backend gate
	// (resolveHeldCommitExemption) already omits every exempt field when it
	// cannot resolve a base SHA, so reaching here with an empty one is a
	// wire/version anomaly, not a normal path.
	if heldBaseSHA == "" {
		return fail("C", "exempt open-PR: backend did not advertise held_commit_base_sha")
	}
	// UNKNOWN-KIND REFUSAL (E45.86 / #3621). Before #3621 an unrecognized
	// non-empty kind silently degraded to the legacy #1231 exempt path, which
	// opens a PR on a branch that may never have been pushed — the wrong-commit
	// class this epic exists to close. A NEW-backend kind this runner does not
	// implement is a version anomaly, so refuse category C having touched
	// nothing. The EMPTY kind remains the legacy exempt path, byte-identical.
	if resumeKind != "" && !isPROpenResume && !isPushResume {
		return failWithToken("C", refusePushUnknownResumeKind,
			fmt.Sprintf("backend served held_commit_resume_kind %q, which this runner does not implement", resumeKind))
	}
	// CHILD KIND REFUSAL (#4079). A decomposition child arms only the push kind
	// and never parks exempt-eligible, so pr_open or the legacy exempt kind for
	// a child would open a PR from a slice branch. Refuse having touched
	// nothing. Permanent: no retry of the same served kind changes it.
	if isChildResume && !isPushResume {
		return failWithToken("C", refuseChildResumeKindUnsupported,
			fmt.Sprintf("decomposition child (parent run %s) was served held_commit_resume_kind %q; a child resumes only the push kind and never opens a pull request", cfg.decomposedFromRunID, resumeKind))
	}
	if client == nil {
		client = newUploadClient(cfg.backendURL)
	}

	// Held pushes bypass setupMCP. Use ordinary signed run issuance once
	// for both the push report and any re-arm, without a checkout binding
	// or agent environment. A failed mint leaves only the baseline report.
	if cfg.childPR != nil {
		source := newAttemptMCPTokenSource(client, cfg.runID, issued, nil, logSink)
		if _, err := source.mint(ctx); err != nil {
			cfg.childPR = nil
		} else {
			cfg.childPR.ProbeToken = source.probeToken
		}
	}

	repoSlug := cfg.githubRepo
	if repoSlug == "" {
		repoSlug = os.Getenv("GITHUB_REPOSITORY")
	}
	owner, repoName, ok := strings.Cut(repoSlug, "/")
	if !ok || owner == "" || repoName == "" {
		return fail("C", fmt.Sprintf("exempt open-PR: github repo %q is not owner/name", repoSlug))
	}
	baseRef := resolveImplementBaseRef(cfg)
	branch := heldBranch

	token, err := mintImplementToken(ctx, cfg, client, issued, logSink)
	if err != nil {
		if isPushResume {
			// TRANSIENT (E45.86 / #3621): a mint fault says nothing about the held
			// commit, so re-arm and let the next retry resume again.
			return failWithToken("C", refusePushTokenMintFailed, err.Error())
		}
		return fail("C", err.Error())
	}
	// When this runner obtained the credential, for the 401 re-auth path's
	// token_held_seconds (#2730).
	tokenHeldSince := runnerNow()
	remint := func(rctx context.Context) (string, error) {
		return mintImplementToken(rctx, cfg, client, issued, logSink)
	}

	// REMOTE-TIP GUARD (#2169), pr_open resume ONLY. Re-prove the run branch
	// still points at the checkpointed head BEFORE touching the forge. ADR-035
	// sole-writer lineage says it should, but an operator
	// fishhawk_reset_run_branch (or any out-of-band move) breaks that, and this
	// resume — unlike the #1231 exempt path — opens a PR from a commit no
	// operator gate ever reviewed. Failing closed here means we never ship a
	// pull_request artifact whose head_sha claims a tree the branch no longer
	// carries. Fail loud on an ls-remote ERROR too: a transient probe fault is
	// not evidence the tip is intact, and the retry is cheap (no agent runs).
	if isPROpenResume {
		tip, tipErr := gitops.RemoteBranchTip(ctx, cfg.workingDir, gitops.DefaultRemote, branch, token)
		switch {
		case tipErr != nil:
			return fail("C", fmt.Sprintf("pr-open resume: cannot read remote tip of %s: %v", branch, tipErr))
		case tip == "":
			return fail("C", fmt.Sprintf("pr-open resume: branch %s no longer exists on the remote (checkpointed head %s)", branch, heldSHA))
		case tip != heldSHA:
			return fail("C", fmt.Sprintf("pr-open resume: branch %s moved (remote tip %s != checkpointed head %s); refusing to open a PR whose head_sha would not match the checkpoint", branch, tip, heldSHA))
		}
		_, _ = fmt.Fprintf(logSink,
			`{"event":"pr_open_resume_tip_verified","run_id":%q,"stage_id":%q,"branch":%q,"head_sha":%q}`+"\n",
			cfg.runID, cfg.stageID, branch, heldSHA)
	}

	// PUSH-FAILURE RESUME (E45.86 / #3621). The held commit exists LOCALLY and
	// was never published, so this arm re-proves it and publishes it before the
	// forge is touched. Every guard runs IN ORDER and fails having pushed
	// nothing; the reason TOKEN is what tests and operators read.
	if isPushResume {
		// (a) Without the gate-certified tree there is nothing to prove the local
		// commit against, and the whole promise of this resume is that the commit
		// it publishes IS the verified one. Permanent.
		if servedVerifiedTreeSHA == "" {
			return failWithToken("C", refusePushVerifiedTreeMissing,
				"backend served a push resume with no held_commit_verified_tree_sha")
		}
		// (b) LOCAL PRESENCE. On a fresh/ephemeral host the object is simply gone
		// — the honest outcome is a NAMED category-C refusal the operator reads,
		// never a silent wrong push. Permanent: no retry of this resume recreates
		// a commit that is not there.
		if err := gitops.NewCommand(ctx, gitops.CommandOptions{}, "-C", cfg.workingDir, "cat-file", "-e", heldSHA+"^{commit}").Run(); err != nil {
			return failWithToken("C", refusePushHeldCommitAbsent,
				fmt.Sprintf("held commit %s is not present in %s: %v", heldSHA, cfg.workingDir, err))
		}
		// (c) TREE EQUALITY, byte-exact. This is the #969 claim re-proved at the
		// consume point: the commit about to be published must carry the tree the
		// committed-tree gates passed. Permanent.
		localTree, treeErr := gitRevParseIn(ctx, cfg.workingDir, heldSHA+"^{tree}")
		if treeErr != nil || localTree != servedVerifiedTreeSHA {
			return failWithToken("C", refusePushTreeMismatch,
				fmt.Sprintf("held commit %s tree %q != served verified tree %q (err %v)", heldSHA, localTree, servedVerifiedTreeSHA, treeErr))
		}
		// (d) NON-CLOBBER GUARD. The pr_open kind's tip-EQUALITY check is wrong
		// here BY CONSTRUCTION — the point of this resume is that the tip is NOT
		// the held commit. Instead the remote tip must be ABSENT or an ANCESTOR of
		// the held commit, so publishing can only fast-forward. A non-ancestor tip
		// means someone moved the branch and only they can resolve it (permanent);
		// an ls-remote ERROR is not evidence either way (transient).
		tip, tipErr := gitops.RemoteBranchTip(ctx, cfg.workingDir, gitops.DefaultRemote, branch, token)
		if tipErr != nil {
			return failWithToken("C", refusePushRemoteTipUnreadable,
				fmt.Sprintf("push resume: cannot read remote tip of %s: %v", branch, tipErr))
		}
		if tip != "" && tip != heldSHA {
			// git merge-base --is-ancestor exits 0 when A is an ancestor of B, 1
			// when it is not, and non-zero-other on error. ONLY exit 0 is
			// permission to push; exit 1 is the moved-branch refusal and anything
			// else is treated as unreadable.
			ancErr := gitops.NewCommand(ctx, gitops.CommandOptions{}, "-C", cfg.workingDir, "merge-base", "--is-ancestor", tip, heldSHA).Run()
			if ancErr != nil {
				var exitErr *exec.ExitError
				if errors.As(ancErr, &exitErr) && exitErr.ExitCode() == 1 {
					return failWithToken("C", refusePushRemoteTipNotAnc,
						fmt.Sprintf("push resume: remote tip %s of %s is not an ancestor of the held commit %s; refusing to clobber it", tip, branch, heldSHA))
				}
				return failWithToken("C", refusePushRemoteTipUnreadable,
					fmt.Sprintf("push resume: cannot decide ancestry of remote tip %s vs held commit %s: %v", tip, heldSHA, ancErr))
			}
		}
		// PUBLISH. PushCommittedBranch pins the refspec to <sha>:refs/heads/<branch>
		// (no symbolic source), neutralizes hooks, guards the push destination, and
		// CONFIRMS the remote tip equals the pushed SHA afterwards — `git push`
		// exiting 0 is not proof the ref moved (#3202).
		pushRemoteURL, urlErr := remoteURLFor(cfg, owner, repoName)
		if urlErr != nil {
			return failWithToken("C", refusePushPushFailed,
				fmt.Sprintf("push resume: resolve push remote: %v", urlErr))
		}
		if _, pushErr := newPusher().PushCommittedBranch(ctx, gitops.PushCommittedBranchArgs{
			RepoDir:   cfg.workingDir,
			Branch:    branch,
			RemoteURL: pushRemoteURL,
			PushToken: token,
			HeadSHA:   heldSHA,
		}); pushErr != nil {
			return failWithToken("C", refusePushPushFailed,
				fmt.Sprintf("push resume: publish %s at %s: %v", branch, heldSHA, pushErr))
		}
		pushed = true
		_, _ = fmt.Fprintf(logSink,
			`{"event":"push_resume_pushed","run_id":%q,"stage_id":%q,"branch":%q,"head_sha":%q,"verified_tree_sha":%q}`+"\n",
			cfg.runID, cfg.stageID, branch, heldSHA, servedVerifiedTreeSHA)

		// CHILD TAIL (#4079). The slice branch is published; report "pushed"
		// exactly as the ordinary child arm does (branch/head/base + the diff
		// size + the footer-free agent PR body, no PR artifact) and stop — the
		// parent integrates the slice. servedPRBody is the body the #2570
		// checkpoint preserved, so a resumed child still delivers its
		// `## Test plan` / `## Notes` to the consolidated PR (#5192). A
		// report failure re-arms as push (see fail above), so the next retry
		// re-publishes idempotently and re-reports.
		if isChildResume {
			filesChanged := heldCommitFilesChanged(ctx, cfg.workingDir, heldBaseSHA, heldSHA, cfg.runID, cfg.stageID, logSink)
			if err := reportChildPush(ctx, cfg, client, issued, branch, heldSHA, heldBaseSHA, filesChanged, servedPRBody); err != nil {
				return fail(heldCommitShipCategory(err), fmt.Sprintf("report child push from held commit: %v", err))
			}
			_, _ = fmt.Fprintf(logSink,
				`{"event":"push_resume_child_pushed","run_id":%q,"stage_id":%q,"branch":%q,"head_sha":%q,"base_sha":%q}`+"\n",
				cfg.runID, cfg.stageID, branch, heldSHA, heldBaseSHA)
			releaseCheckpointRefs(ctx, cfg.workingDir, cfg.runID, cfg.stageID, logSink)
			return exitOK
		}
	}

	// RECOVERED PR TEXT (#2570). The agent's PR description is unreachable from
	// here — loadAgentAuthoredPR deletes the /tmp handoff on every read path, and
	// the pass that parked or checkpointed already consumed it (on an ephemeral
	// runner /tmp is gone outright) — so the backend round-trips it through the
	// park row / checkpoint payload and serves it here. Without it this resume
	// opens `chore: fishhawk implement stage <id>` with no summary, no test plan,
	// and no `Closes #N`, so the trigger issue never auto-closes (#2570).
	//
	// PER-FIELD, not all-or-nothing (#2570 binding condition 4): each served
	// field is used on its own, so a recovered title is never discarded because
	// the body was empty (and vice versa). Whichever field is empty falls back to
	// the placeholder half. The attribution footer is appended EXACTLY ONCE here —
	// the served body is footer-free by contract (see prTitleAndBodyParts), and
	// this is the runner that opens the PR, so it owns the footer.
	title, body, agentAuthored, prBodyFallbackReason := prTitleAndBodyParts(cfg, branch, logSink)
	if servedPRTitle != "" {
		title = servedPRTitle
	}
	if servedPRBody != "" {
		body = servedPRBody
	}
	// The placeholder body rolls its own attribution in, so it is the ONE body
	// that must not be footered. Every other body — agent-authored (an
	// unconsumed same-host handoff) or recovered — gets exactly one footer,
	// identical to the ordinary prTitleAndBody path.
	if servedPRBody != "" || agentAuthored {
		body += prAttributionFooter(cfg, branch)
	}
	if servedPRTitle != "" || servedPRBody != "" {
		_, _ = fmt.Fprintf(logSink,
			`{"event":"held_commit_pr_text_recovered","run_id":%q,"stage_id":%q,"title_recovered":%t,"body_recovered":%t}`+"\n",
			cfg.runID, cfg.stageID, servedPRTitle != "", servedPRBody != "")
	}
	// #3012 composition-failure signal, decided on the RESOLVED state — this is
	// why prTitleAndBodyParts stays pure and the emit lives here. Three outcomes,
	// and each records only what actually happened:
	//
	//   - composition SUCCEEDED (reason none): nothing to announce, whether or
	//     not this resume also carried served text. Emitting pr_body_recovered
	//     here would announce a recovery of nothing (binding condition 2).
	//   - composition FELL BACK and the served body REPLACED the placeholder:
	//     pr_body_recovered, and NO reason on the artifact. A resume that
	//     recovered its text must never be recorded as a composition failure.
	//   - composition FELL BACK and the placeholder survived (including the
	//     title-recovered-body-missing case): mark the body and emit
	//     pr_body_not_composed, exactly as the ordinary path does.
	//
	// So `grep pr_body_not_composed` never matches a run that recovered.
	prHandoffPath := pullRequestDescriptionPath(cfg.runID, cfg.stageID)
	artifactFallbackReason := prBodyFallbackReason
	switch {
	case prBodyFallbackReason == prBodyReasonNone:
		// Nothing failed; say nothing.
	case servedPRBody != "":
		_, _ = fmt.Fprintf(logSink,
			`{"event":"pr_body_recovered","run_id":%q,"stage_id":%q,"reason":%q,"title_recovered":%t,"body_recovered":true}`+"\n",
			cfg.runID, cfg.stageID, string(prBodyFallbackReason), servedPRTitle != "")
		artifactFallbackReason = prBodyReasonNone
	default:
		body = prBodyNotComposedMarker(cfg, prBodyFallbackReason, prHandoffPath) + body
		emitPRBodyNotComposed(logSink, cfg, prBodyFallbackReason, prHandoffPath)
	}
	// Route through the forge-agnostic dispatch (ADR-058 / E45.5): a
	// --forge=gitlab exempt resolution opens a merge request via the GitLab
	// MR opener against cfg.gitlabBaseURL, NOT a GitHub PR against the
	// hardcoded api.github.com base — which would transmit the minted
	// FISHHAWK_GITLAB_TOKEN to an unintended host and fail the stage.
	prRes, err := openChangeRequestWithReauth(ctx, cfg, logSink, token, tokenHeldSince, remint, gitops.OpenPRArgs{
		Owner: owner,
		Repo:  repoName,
		Head:  branch,
		Base:  baseRef,
		Title: title,
		Body:  body,
	})
	if err != nil {
		return fail("C", fmt.Sprintf("open PR from held commit: %v", err))
	}
	// The opened PR head is the held commit (#1231): the branch tip is heldSHA,
	// unchanged since the park pushed it (ADR-035 sole-writer — no other writer
	// touches the run branch). Stamp head_sha AND base_sha (#2563) so the audit
	// chain records exactly what was shipped and proves opened-PR-head ==
	// held-commit without re-resolving the remote tip.
	//
	// The park's verified_tree_sha is DELIBERATELY NOT on this event: it is
	// known only to the BACKEND (run.ScopeCompletenessPark.VerifiedTreeSHA) and
	// is not carried on the exempt prompt-response wire, so the runner has no
	// value to stamp. Adding a fifth wire field purely to echo it into a log
	// event that no gate consumes is unjustified surface (#2563 binding
	// condition 2); base_sha IS plumbed because the artifact requires it.
	openedEvent := "scope_completeness_pr_opened"
	switch {
	case isPROpenResume:
		openedEvent = "pr_open_resume_pr_opened"
	case isPushResume:
		openedEvent = "push_resume_pr_opened"
	}
	_, _ = fmt.Fprintf(logSink,
		`{"event":%q,"run_id":%q,"stage_id":%q,"pr_number":%d,"pr_url":%q,"head_sha":%q,"base_sha":%q,"branch":%q}`+"\n",
		openedEvent, cfg.runID, cfg.stageID, prRes.PRNumber, prRes.PRURL, heldSHA, heldBaseSHA, branch)

	heldArtifactFields := map[string]any{
		"pr_number": prRes.PRNumber,
		"pr_url":    prRes.PRURL,
		"branch":    branch,
		"head_sha":  heldSHA,
		"base_sha":  heldBaseSHA,
		"title":     title,
		"body":      body,
	}
	// Same omit-when-empty rule as the ordinary ship (#3012): absent on a
	// composed ship AND on a recovered resume, so those bytes are unchanged.
	if artifactFallbackReason != prBodyReasonNone {
		heldArtifactFields["pr_body_fallback_reason"] = string(artifactFallbackReason)
	}
	// ADR-140 (#5047) D9: the resumed upload re-enters the backend's required
	// gating path only when it names the paths it owes. Marshalled as the ordinary
	// ship marshals them; a served empty set omits the key, so those bytes stay
	// byte-identical to testdata/wire/held_commit_pr_artifact.json.
	if cfg.heldReviewObligation != nil && len(cfg.heldReviewObligation.SupplementalScopeExemptions) > 0 {
		wire := make([]scopeExemptionEvidence, 0, len(cfg.heldReviewObligation.SupplementalScopeExemptions))
		for _, e := range cfg.heldReviewObligation.SupplementalScopeExemptions {
			wire = append(wire, scopeExemptionEvidence{Path: e.Path, Reason: e.Reason})
		}
		heldArtifactFields["supplemental_scope_exemptions"] = wire
	}
	// #5825: a held-commit PR open (scope park, push / pr_open resume, and the
	// reverify resume via runReverifyResume) never carries an attestation for
	// the tree it opens, so it records skipped BY DESIGN. Only with the
	// capability; without it the bytes match held_commit_pr_artifact.json.
	if cfg.backendSupportsPatchCoverage {
		heldArtifactFields["patch_coverage_outcome"] = patchCoverageOutcomeSkipped
	}
	artifactBody, _ := json.Marshal(heldArtifactFields)
	shipRes, err := client.ShipPullRequest(ctx, upload.ShipPullRequestArgs{
		RunID:      cfg.runID,
		StageID:    cfg.stageID,
		Body:       artifactBody,
		PrivateKey: issued.PrivateKey,
	})
	if err != nil {
		return fail(heldCommitShipCategory(err), fmt.Sprintf("ship pull-request from held commit: %v", err))
	}
	_, _ = fmt.Fprintf(logSink,
		`{"event":"pull_request_uploaded","run_id":%q,"stage_id":%q,"artifact_id":%q,"content_hash":%q,"idempotent":%t}`+"\n",
		cfg.runID, cfg.stageID, shipRes.ID, shipRes.ContentHash, shipRes.Idempotent)
	// #4079: the work is published and its artifact landed, so the checkpoint
	// refs a push-kind arm pinned are no longer needed. A push resume that
	// re-armed as pr_open after publishing finishes on this pr_open path, so
	// release on both kinds; best-effort, absent refs are a no-op.
	if isPushResume || isPROpenResume {
		releaseCheckpointRefs(ctx, cfg.workingDir, cfg.runID, cfg.stageID, logSink)
	}
	return exitOK
}

// resumeKindPROpen is the held_commit_resume_kind discriminator the backend
// emits for a PR-open CHECKPOINT resume (#2169). Its string value is a WIRE
// value: it must stay byte-identical to the backend's resumeKindPROpen
// (backend/internal/server/prompt.go). The EMPTY kind is the legacy #1231
// exempt path. A NON-EMPTY unrecognized kind now REFUSES category C
// (E45.86 / #3621): it used to degrade to that exempt path, which was
// "degraded but correct" only while every kind published a commit that was
// already on the remote — with the push kind that assumption is gone, and the
// degrade would open a PR on a branch that may never have been pushed. Skew
// safety now comes from the CAPABILITY HANDSHAKE, not from the degrade: an old
// runner that never advertises push-resume is simply never served the push
// kind.
const resumeKindPROpen = "pr_open"

// resumeKindPush is the held_commit_resume_kind discriminator for the
// PUSH-FAILURE resume (E45.86 / #3621): the implement agent ran, the
// committed-tree gates passed, CommitAndPush produced the commit LOCALLY, and
// only the push transport failed. Unlike "pr_open", the commit is NOT on the
// remote, so the resume PUBLISHES it (after re-proving the tree locally and
// checking the remote tip is non-clobbering) and only then opens the PR.
//
// WIRE VALUE: byte-identical to the backend's resumeKindPush
// (backend/internal/server/prompt.go).
const resumeKindPush = "push"

// resumeKindPushDiscarded is the report-only kind the runner sends when it
// PERMANENTLY refuses a served push-kind resume (E45.86 / #3621, operator
// condition 2). It arms no checkpoint; it tells the backend "a recorded
// verified tree is being thrown away" so the discard is audited
// (verified_tree_discarded) rather than vanishing silently into a category-C
// failure the operator cannot account for.
//
// WIRE VALUE: byte-identical to the backend's resumeKindPushDiscarded.
const resumeKindPushDiscarded = "push_discarded"

// Bounded refusal-reason tokens for the push-resume consume path (E45.86 /
// #3621). They are asserted on by IDENTITY in tests and read by operators in
// the push_resume_refused log line, so they are tokens rather than prose.
//
// PERMANENT tokens describe a state no retry of the SAME resume can change, so
// the runner reports WITHOUT re-arming and the next retry is an ordinary agent
// re-run. TRANSIENT tokens describe a fault that may clear, so the checkpoint
// is re-armed and the next retry resumes again.
const (
	refusePushVerifiedTreeMissing = "verified_tree_missing"
	refusePushHeldCommitAbsent    = "held_commit_absent"
	refusePushTreeMismatch        = "tree_mismatch"
	refusePushRemoteTipNotAnc     = "remote_tip_not_ancestor"
	refusePushUnknownResumeKind   = "unknown_resume_kind"
	refusePushRemoteTipUnreadable = "remote_tip_unreadable"
	refusePushTokenMintFailed     = "token_mint_failed"
	refusePushPushFailed          = "push_failed"
	// refuseChildResumeKindUnsupported (#4079): a decomposition child served
	// any held-commit kind other than push. A child never opens a pull request
	// (ADR-032: the parent opens one consolidated PR), never arms pr_open, and
	// never parks exempt-eligible (build-required parks are exempt-ineligible),
	// so a pr_open or legacy exempt resume for a child is a backend anomaly
	// that would open a PR from a slice branch. Refused before any token mint or
	// forge touch.
	refuseChildResumeKindUnsupported = "child_resume_kind_unsupported"
)

// permanentPushResumeRefusals is the classification table. A token ABSENT from
// it is transient (re-arm). Keeping the PERMANENT set explicit — rather than
// the transient one — makes the fail-safe direction the default: a refusal
// nobody classified re-arms, costing at worst one more cheap resume attempt,
// where a wrong PERMANENT entry would silently discard a verified tree.
var permanentPushResumeRefusals = map[string]bool{
	refusePushVerifiedTreeMissing: true,
	refusePushHeldCommitAbsent:    true,
	refusePushTreeMismatch:        true,
	refusePushRemoteTipNotAnc:     true,
	refusePushUnknownResumeKind:   true,
	// Permanent: no retry of the same served kind makes a child PR-eligible.
	refuseChildResumeKindUnsupported: true,
}

// Bounded reasons the PRE-PUSH checkpoint arm declines (E45.86 / #3621),
// emitted on push_checkpoint_not_armed.
const (
	notArmedBackendCapabilityAbsent = "backend_capability_absent"
	notArmedNoVerifiedTree          = "no_verified_tree"
	notArmedHeadUnresolvable        = "head_unresolvable"
	notArmedTreeMismatch            = "tree_mismatch"
	notArmedBaseUnresolvable        = "base_unresolvable"
	notArmedNotPushTransport        = "not_push_transport"
	// notArmedReviewObligationBackendAbsent (ADR-140 (#5047) D9): the report would
	// hold a required review an old backend cannot retain.
	notArmedReviewObligationBackendAbsent = "review_obligation_backend_capability_absent"
)

// pushCheckpoint is the PR-open CHECKPOINT (#2169): the coordinates of a
// gate-verified commit CommitAndPush already pushed to the run branch, captured
// at the moment the standalone open-PR path commits to opening a PR. Once it is
// armed, every subsequent failure in the stage (the OpenPR call, the artifact
// ship) is recoverable WITHOUT re-invoking the implement agent — the branch and
// its commit survive the runner exit, so a retry_stage need only re-attempt the
// idempotent adopt-then-create OpenPR (#2167) from headSHA.
//
// It rides the {outcome:"failed"} report to the backend, which records it into
// the pull_request_failed audit payload; the prompt-time resume gate
// (resolvePushCheckpointResume) reads it back on the retry and re-dispatches the
// stage with the held-commit fields set. armed distinguishes "the push landed"
// from the zero value, so a pre-push failure can never claim a resumable branch.
type pushCheckpoint struct {
	branch          string
	headSHA         string
	baseSHA         string
	verifiedTreeSHA string
	armed           bool

	// resumeKind names WHICH checkpoint this is (E45.86 / #3621).
	// resumeKindPROpen is the #2169 post-push checkpoint — the legacy kind,
	// reported as an ABSENT resume_kind so the wire bytes are unchanged.
	// resumeKindPush is the pre-push one: the commit exists locally only.
	// resumeKindPushDiscarded is report-only and arms nothing.
	resumeKind string

	// backendSupportsPushResume is the BACKEND half of the capability handshake,
	// set by the CALLER before openPRAndShipArtifact runs (it is not part of the
	// checkpoint's recorded state). It gates the pre-push arm: against a backend
	// that did not advertise the capability, recording the coordinates would have
	// them served back as the DEFAULT pr_open kind, sending a retry to open a PR
	// on a branch that was never pushed. So the arm is skipped entirely and the
	// retry is an ordinary agent re-run, exactly as today.
	backendSupportsPushResume bool

	// traceHeldForPush is another caller-set INPUT (#5535 W4), not recorded
	// state: the trace 202 reported the stage held `running` for its push
	// report. openPRAndShipArtifact captures it on entry, so a whole-struct arm
	// assignment that drops it changes nothing.
	traceHeldForPush bool

	// pushNotCleared is a caller-set INPUT too: when set, a fix-up's commit is
	// made but not pushed (gitops.ErrPushNotCleared), and this says why.
	pushNotCleared string

	// prTitle and prBody are the agent-authored pull-request text this pass
	// resolved (#2570), carried so the failure report persists it and the RESUME
	// opens a real pull request instead of the
	// `chore: fishhawk implement stage <id>` placeholder. Empty when the agent
	// wrote no PR-description handoff — the resume then takes the backend's
	// issue-context fallback, and failing that the placeholder, exactly as today.
	//
	// prBody is FOOTER-FREE: the opening runner appends the attribution footer
	// once at open time (see prTitleAndBodyParts).
	prTitle string
	prBody  string

	// reviewObligation is the required supplemental review this checkpoint's head
	// still owes (ADR-140 (#5047) D9). nil is unknown and leaves the report's bytes
	// byte-identical; an empty list is known none. Set only by bindReviewObligation
	// and the resume re-arm closures.
	reviewObligation *upload.ReviewObligation
}

// reviewObligationFor renders a recorded head's obligation. The list is never
// nil, so a report with nothing required says known none rather than unknown.
func reviewObligationFor(headSHA, attempt string, set []upload.ScopeExemption) *upload.ReviewObligation {
	list := make([]upload.ScopeExemption, 0, len(set))
	list = append(list, set...)
	return &upload.ReviewObligation{HeadSHA: headSHA, StageAttempt: attempt, SupplementalScopeExemptions: list}
}

// reviewObligationForReport is what a first-pass report at headSHA states: this
// pass's supplemental delta at this dispatch's attempt, or nil against a backend
// that did not advertise the capability.
func reviewObligationForReport(cfg config, headSHA string, supplemental []scopeExemption) *upload.ReviewObligation {
	if !cfg.backendSupportsReviewObligation {
		return nil
	}
	set := make([]upload.ScopeExemption, 0, len(supplemental))
	for _, e := range supplemental {
		set = append(set, upload.ScopeExemption{Path: e.Path, Reason: e.Reason})
	}
	return reviewObligationFor(headSHA, cfg.stageAttempt, set)
}

// bindReviewObligation is the one control every checkpoint arm passes through
// (ADR-140 (#5047) D9). On an armed checkpoint it records the head's obligation
// when the backend advertised the capability. Against a backend that did not, an
// empty set changes nothing, so the legacy bytes stand, and a non-empty set
// DISARMS the checkpoint: the old backend would serve the coordinates back with
// the obligation gone, and the retry would ship past a required review. The cost
// of a disarm is one ordinary agent pass.
func bindReviewObligation(cfg config, logSink io.Writer, checkpoint *pushCheckpoint, supplemental []scopeExemption) {
	if checkpoint == nil || !checkpoint.armed {
		return
	}
	if cfg.backendSupportsReviewObligation {
		checkpoint.reviewObligation = reviewObligationForReport(cfg, checkpoint.headSHA, supplemental)
		return
	}
	if len(supplemental) == 0 {
		return
	}
	_, _ = fmt.Fprintf(logSink,
		`{"event":"push_checkpoint_not_armed","run_id":%q,"stage_id":%q,"reason":%q}`+"\n",
		cfg.runID, cfg.stageID, notArmedReviewObligationBackendAbsent)
	*checkpoint = pushCheckpoint{backendSupportsPushResume: checkpoint.backendSupportsPushResume}
}

// heldReviewObligationFor is what a failed resume re-reports: the obligation this
// dispatch was served, anchored to the head it holds at this dispatch's attempt.
// A served nil is proven none here, because heldResumeObligationProven only lets
// reverify and child kinds through without a list. nil against a backend that did
// not advertise the capability, keeping those report bytes.
func heldReviewObligationFor(cfg config, heldSHA string) *upload.ReviewObligation {
	if !cfg.backendSupportsReviewObligation {
		return nil
	}
	var served []upload.ScopeExemption
	if cfg.heldReviewObligation != nil {
		served = cfg.heldReviewObligation.SupplementalScopeExemptions
	}
	return reviewObligationFor(heldSHA, cfg.stageAttempt, served)
}

// heldResumeObligationProven reports whether a served held-commit resume may run
// without an agent pass (ADR-140 (#5047) D9). Reverify and child kinds prove none
// by construction: a reverify carrier is armed before any delta exists and a
// child's ship carries no such field. Otherwise only an advertising backend's
// recorded list proves anything. An absent or null list is unknown.
func heldResumeObligationProven(cfg config, kind string) bool {
	if cfg.decomposedFromRunID != "" || kind == resumeKindReverify {
		return true
	}
	if !cfg.backendSupportsReviewObligation {
		return false
	}
	return cfg.heldReviewObligation != nil && cfg.heldReviewObligation.SupplementalScopeExemptions != nil
}

// gitRevParseIn resolves a single revision inside repoDir, returning the
// object id or an error. A thin wrapper so the arming guards below read as the
// four checks they are rather than as four copies of exec plumbing.
func gitRevParseIn(ctx context.Context, repoDir, rev string) (string, error) {
	cmd := gitops.NewCommand(ctx, gitops.CommandOptions{}, "-C", repoDir, "rev-parse", rev)
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// maybeArmPushFailureCheckpoint arms the PRE-PUSH checkpoint (E45.86 / #3621)
// when CommitAndPush failed on the PUSH TRANSPORT and the gate-verified commit
// is sitting in repoDir unpublished. Every precondition is fail-closed and
// each refusal is named on a push_checkpoint_not_armed line:
//
//   - not a push-transport failure (errors.Is ErrPushFailed) — a mint, stage,
//     commit or gate failure has no commit to resume from;
//   - the backend did not advertise supports_push_resume — an old backend would
//     serve the coordinates back as the DEFAULT pr_open kind, sending the retry
//     to open a PR on a branch that was never pushed (the wrong-commit bug);
//   - no verifiedTreeSHA — with nothing to compare against, the checkpoint's
//     central promise ("this commit IS the gate-verified tree") is unprovable;
//   - HEAD or HEAD^ unresolvable — no coordinates, and base_sha is REQUIRED by
//     the backend's success-arm validate() (#2563);
//   - HEAD^{tree} != verifiedTreeSHA — the #969 equality claim, re-proved HERE
//     at the arming point, which is what makes the checkpoint's promise true
//     rather than assumed.
//
// APPLICABILITY. --no-pr returns from openPRAndShipArtifact before
// CommitAndPush, so it never reaches this site. Decomposition children and
// fix-ups DO reach it: CommitAndPush runs for both (#4079 corrected an older
// claim that only the standalone arm could). A child's push-kind checkpoint is
// served back to a child-aware consume arm (openHeldCommitPR publishes the slice
// branch and reports pushed, never opening a PR). A scope-completeness park is
// not an error return, so it never arms here.
//
// An armed checkpoint's held commit is pinned at checkpointRef by the caller
// (pinPushFailureCheckpoint) so gc cannot prune it before the retry.
func maybeArmPushFailureCheckpoint(ctx context.Context, cfg config, logSink io.Writer, checkpoint *pushCheckpoint, supportsPushResume bool, pushErr error, repoDir, branch, verifiedTreeSHA, prTitle, prBody string) {
	if checkpoint == nil {
		return
	}
	notArmed := func(reason string) {
		_, _ = fmt.Fprintf(logSink,
			`{"event":"push_checkpoint_not_armed","run_id":%q,"stage_id":%q,"reason":%q}`+"\n",
			cfg.runID, cfg.stageID, reason)
	}
	if !errors.Is(pushErr, gitops.ErrPushFailed) {
		// Silent for every ordinary pre-push failure: there is no verified tree in
		// flight, so announcing a non-arm would be noise on the common path. The
		// event is emitted only once the failure IS a push transport fault.
		return
	}
	if !supportsPushResume {
		notArmed(notArmedBackendCapabilityAbsent)
		return
	}
	if verifiedTreeSHA == "" {
		notArmed(notArmedNoVerifiedTree)
		return
	}
	headSHA, err := gitRevParseIn(ctx, repoDir, "HEAD")
	if err != nil || headSHA == "" {
		notArmed(notArmedHeadUnresolvable)
		return
	}
	headTree, err := gitRevParseIn(ctx, repoDir, "HEAD^{tree}")
	if err != nil || headTree != verifiedTreeSHA {
		notArmed(notArmedTreeMismatch)
		return
	}
	baseSHA, err := gitRevParseIn(ctx, repoDir, "HEAD^")
	if err != nil || baseSHA == "" {
		notArmed(notArmedBaseUnresolvable)
		return
	}
	*checkpoint = pushCheckpoint{
		branch:                    branch,
		headSHA:                   headSHA,
		baseSHA:                   baseSHA,
		verifiedTreeSHA:           verifiedTreeSHA,
		armed:                     true,
		resumeKind:                resumeKindPush,
		backendSupportsPushResume: supportsPushResume,
		prTitle:                   prTitle,
		prBody:                    prBody,
	}
	_, _ = fmt.Fprintf(logSink,
		`{"event":"push_checkpoint_armed","run_id":%q,"stage_id":%q,"branch":%q,"head_sha":%q,"base_sha":%q,"verified_tree_sha":%q,"resume_kind":%q}`+"\n",
		cfg.runID, cfg.stageID, branch, headSHA, baseSHA, verifiedTreeSHA, resumeKindPush)
}

// openPRAndShipArtifact is the implement-stage post-processing
// chain. It commits the agent's edits, pushes a fresh branch via
// HTTPS, opens a PR via the GitHub REST API, and ships a
// pull_request artifact to the backend.
//
// Skips with an early return when the working tree is clean (no
// commit → no PR → no artifact). The agent producing zero edits
// is a real workflow signal but not necessarily a failure; we emit
// a policy_event into the trace via a follow-up bundle so the
// approver sees "agent decided no changes were needed."
//
// verifiedTreeSHA, when non-empty, is the tree object hash the committed-tree
// verify gates (#651/#802) passed against; the pre-push VerifyCommit hook
// enforces the verified-SHA invariant (#960) against it — see the closure
// below. Empty disables the check (no committed-tree gate ran: plan stage,
// --no-pr, verifyCmd unset, or gate skipped).
// supplementalExemptions, when non-empty, is the base-rebase re-invoke exemption
// delta (#1218): exemptions the final scope-completeness gate honored that the
// already-sealed trace bundle's scope_files_exempted event did not carry (the
// bundle ships before the re-invoke under #742 forward gating). It rides inside
// the success artifact body so the backend re-emits a supplemental
// scope_files_exempted audit row — the visibility surface for the re-invoke
// branch. nil on the first (pre-re-invoke) ship and every non-re-invoke ship, so
// the artifact body stays byte-identical there.
//
// checkpoint is the #2169 PR-open checkpoint OUT-parameter: nil-tolerant, and
// written ONLY once the gate-verified commit is pushed and the standalone
// open-PR path is selected. The caller passes it into reportPullRequestFailure
// so a post-push failure report carries the pushed coordinates and a later
// retry_stage resumes the PR open without re-invoking the agent. It stays
// zero-valued on every pre-push failure and on every early return that owns its
// own recovery, which is exactly the control that stops an un-pushed stage from
// claiming a resumable branch.
func openPRAndShipArtifact(ctx context.Context, cfg config, logSink io.Writer, client uploadClient, issued *upload.IssuedKey, preAgentRef string, preAgentDetached bool, preAgentCaptured bool, preAgentDirty []string, preAgentDirtyCaptured bool, verifiedTreeSHA string, applyPath string, bindingAssertions []upload.BindingAssertion, scopeExemptions []scopeExemption, supplementalExemptions []scopeExemption, checkpoint *pushCheckpoint) error {
	if cfg.runID == "" || cfg.stageID == "" {
		return errors.New("upload: --run-id and --stage-id required for implement stage")
	}
	if issued == nil {
		return errors.New("upload: signing key not issued (caller must hoist IssueKey before openPRAndShipArtifact)")
	}
	// E45.86 / #3621: the CAPABILITY half of the handshake rides in on the
	// checkpoint out-parameter (the caller sets it before the call), so no new
	// function parameter is threaded through the ~40 existing call sites.
	// Captured here because the post-push arm below assigns the whole struct.
	supportsPushResume := checkpoint != nil && checkpoint.backendSupportsPushResume
	traceHeldForPush := checkpoint != nil && checkpoint.traceHeldForPush
	pushNotCleared := ""
	if checkpoint != nil {
		pushNotCleared = checkpoint.pushNotCleared
	}
	// #5825: the deciding verify's patch-coverage attestation, copied so the
	// #969 rebind below can reset it. Shipped only to a backend that
	// advertised supports_patch_coverage_outcome.
	patchCoverage := cfg.verifiedPatchCoverage

	// Local-runner mode (E22.8 / #406): --no-pr skips the entire
	// push + PR-open + artifact-ship chain. The trace has already
	// uploaded above; the working tree stays dirty for the operator
	// to commit themselves. Emitting a structured log line so the
	// audit story is "we deliberately skipped" rather than "we lost
	// the PR step somewhere."
	if cfg.noPR {
		_, _ = fmt.Fprintf(logSink,
			`{"event":"implement_pr_skipped","run_id":%q,"stage_id":%q,"reason":"no_pr_flag"}`+"\n",
			cfg.runID, cfg.stageID,
		)
		return nil
	}

	if verifiedTreeSHA != "" {
		if err := cfg.signer.beforeMint(ctx, cfg, issued); err != nil {
			return err
		}
	}

	// Always mint a fresh App installation token at this point in
	// the stage, even if the auth pre-step's OIDC-minted token is
	// available via FISHHAWK_GITHUB_TOKEN. App tokens have a ~1-hour
	// TTL and a long agent run can outlive the original (the
	// pre-step minted at T+0s, the agent might finish at T+50min).
	// Backend's githubapp.CachedProvider returns the cached token
	// when it's still valid (with refresh-lead headroom) and mints
	// a fresh one otherwise — either way the runner gets a token
	// with at least RefreshLeadTime of remaining life NOW; the
	// post-verify refresh below is what makes it fresh right when
	// it needs to push (#3443).
	//
	// The baseline path has three `installation_token_issued` events per
	// implement stage: the OIDC one at workflow start (used by
	// actions/checkout), the Ed25519 one here, and the Ed25519
	// post-verify refresh below (#3443, used by the lease ls-remote +
	// push + PR). All attribute to the App; auth_method on each entry
	// identifies which path served. An uncertain final run read after a
	// signer wait discards this mint and requires a new one. (#201, #6695)
	//
	// MINTING HERE IS NOT SUFFICIENT — two layers close the gap. This mint
	// follows any signer wait, but every authenticated write happens
	// far below, AFTER CommitAndPush's VerifyCommit hook — the committed-tree
	// gate plus, on verified_tree_mismatch, the FULL pushed-tree re-verify —
	// which can hold the token for 25-30 minutes. The backend cache only
	// guarantees RefreshLeadTime (5m) of remaining life at mint
	// (backend/internal/githubapp/cache.go), so the credential can die in
	// that gap. Layer one (#3443): the gitops RefreshPushToken hook below
	// re-mints AFTER the verify hook returns and BEFORE the first post-verify
	// git op (the lease ls-remote, then the push), and gitops retries an
	// auth-rejected ls-remote/push exactly once on a further refresh — so the
	// git ops never run on a token older than seconds. Layer two (#2730): the
	// PR-open call routes through openChangeRequestWithReauth, which re-mints
	// and re-attempts exactly once on a 401 — the backstop for the forge
	// write. The refresh rebinds `token` + `tokenHeldSince`, so the PR-open
	// also uses the freshest credential and its token_held_seconds measures
	// from the refresh (still a lower bound on true token age).
	token, err := mintImplementToken(ctx, cfg, client, issued, logSink)
	if err != nil {
		return err
	}
	tokenHeldSince := runnerNow()
	remintImplementToken := func(rctx context.Context) (string, error) {
		return mintImplementToken(rctx, cfg, client, issued, logSink)
	}
	// refreshPushToken is the gitops RefreshPushToken hook (#3443): the
	// ordering is mint (above) → VerifyCommit hook (possibly 30 min) →
	// THIS refresh → lease ls-remote → push → PR-open. On success it emits
	// push_token_refreshed and rebinds the held token; on failure — a mint
	// error OR an empty token, which is a refresh failure, not a credential —
	// it emits push_token_refresh_failed, leaves the held token bound, and
	// returns the error so gitops degrades to the token it already holds
	// (the verified commit must not die on a backend blip). token_held_seconds
	// keeps its #2730 lower-bound meaning. GitLab's static
	// FISHHAWK_GITLAB_TOKEN and the gh-CLI fallback flow through unchanged
	// (same token, changed:false).
	refreshPushToken := func(rctx context.Context) (string, error) {
		heldSeconds := int64(runnerNow().Sub(tokenHeldSince) / time.Second)
		fresh, mintErr := mintImplementToken(rctx, cfg, client, issued, logSink)
		if mintErr == nil && fresh == "" {
			mintErr = errors.New("the credential mint returned an empty token")
		}
		if mintErr != nil {
			_, _ = fmt.Fprintf(logSink,
				`{"event":"push_token_refresh_failed","run_id":%q,"stage_id":%q,"token_held_seconds":%d,"detail":%q}`+"\n",
				cfg.runID, cfg.stageID, heldSeconds, mintErr.Error())
			return "", mintErr
		}
		_, _ = fmt.Fprintf(logSink,
			`{"event":"push_token_refreshed","run_id":%q,"stage_id":%q,"token_held_seconds":%d,"changed":%t}`+"\n",
			cfg.runID, cfg.stageID, heldSeconds, fresh != token)
		token = fresh
		tokenHeldSince = runnerNow()
		return fresh, nil
	}

	// Repo: --github-repo flag > GITHUB_REPOSITORY env. The flag
	// path is used by local-runner (Phase C of E22 / #389); the env
	// var stays the GHA-native source. Either way the value is the
	// canonical "owner/name" form.
	repoSlug := cfg.githubRepo
	if repoSlug == "" {
		repoSlug = os.Getenv("GITHUB_REPOSITORY")
	}
	if repoSlug == "" {
		return errors.New("upload: --github-repo flag or GITHUB_REPOSITORY env var is required for implement-stage push + PR")
	}
	owner, repoName, ok := strings.Cut(repoSlug, "/")
	if !ok || owner == "" || repoName == "" {
		return fmt.Errorf("upload: github repo %q is not owner/name", repoSlug)
	}
	// Base branch: --base-branch flag > GITHUB_REF_NAME env > "main"
	// default. Same precedence pattern as the repo lookup above.
	baseRef := resolveImplementBaseRef(cfg)

	repoDir := cfg.workingDir
	if repoDir == "" {
		repoDir = "."
	}

	// Working-tree restoration (#911, #941): CommitAndPush below switches HEAD
	// onto the run branch (checkout -b/-B), and on a CommitAndPush-side failure
	// (e.g. the #800 committed-test verify gate flaking) the tree is also left
	// dirty. Either way the operator's checkout is stranded on the run branch,
	// which silently breaks the next `scripts/dev post-merge` (a dirty tree
	// refuses `git checkout main`; the run-branch HEAD is not an ancestor of
	// the squash-merge commit so `git merge --ff-only` fails). The restore
	// target (preAgentRef) was captured in run() BEFORE the agent was invoked
	// (#941) — not re-read here, where an agent that ran `git checkout -b`
	// mid-stage could have moved HEAD onto its own branch and made that the
	// restore target. This block sits AFTER the cfg.noPR early return above, so
	// --no-pr keeps its deliberate leave-the-tree-dirty-for-the-operator
	// semantics. The defer fires at function return — AFTER the inline gitdiff
	// filesChanged reads and ShipPullRequest reports that need the run-branch
	// tip — so those reads are unaffected. Restore is BEST-EFFORT and LOG-ONLY:
	// it never overrides the function's primary push success/failure outcome.
	// preAgentCaptured is false when the capture in run() failed (or was
	// skipped); restoration is then skipped, never breaking the push path.
	// This defer restores BEFORE run()'s #953 stage-wide net (LIFO: run()'s
	// defer was installed first, so it fires last), whose moved-HEAD guard
	// then sees HEAD already back on the captured ref and no-ops — the two
	// never double-checkout.
	//
	// preservedDrift names the operator's pre-existing edits the post-push
	// drift partition below identifies (#943); the defer closes over it so
	// restoreHeadPreserving carries them across the forced checkout (private
	// snapshot / checkout / restore) instead of discarding them. It stays nil on every
	// failure path and whenever the pre-agent dirty snapshot failed, where
	// restoreHeadPreserving delegates to the plain RestoreHead semantics.
	var preservedDrift []string
	if preAgentCaptured {
		defer func() {
			if rerr := restoreHeadPreserving(ctx, repoDir, preAgentRef, preservedDrift); rerr != nil {
				_, _ = fmt.Fprintf(logSink,
					`{"event":"working_tree_restore_failed","run_id":%q,"stage_id":%q,"original_ref":%q,"detached":%t,"detail":%q}`+"\n",
					cfg.runID, cfg.stageID, preAgentRef, preAgentDetached, rerr.Error())
				return
			}
			_, _ = fmt.Fprintf(logSink,
				`{"event":"working_tree_restored","run_id":%q,"stage_id":%q,"original_ref":%q,"detached":%t}`+"\n",
				cfg.runID, cfg.stageID, preAgentRef, preAgentDetached)
		}()
	}

	// Branch routing: a fix-up pass commits onto the existing PR branch;
	// decomposed children share a single parent branch; standalone runs
	// get a per-stage branch.
	routing, err := resolveImplementBranchRouting(ctx, cfg, repoDir, baseRef)
	if err != nil {
		return err
	}
	branch := routing.branch
	isDecomposed := routing.isDecomposed
	isSubsequent := routing.isSubsequent
	isFixup := routing.isFixup
	freshFetchBase := routing.freshFetchBase

	// #2570: resolve the PR text in its two halves so the park / checkpoint can
	// persist the agent's FOOTER-FREE body. agentPRTitle/agentPRBody are empty
	// unless the agent actually authored a PR description — the placeholder is
	// never persisted, because persisting it would defeat the whole point of
	// carrying text across the resume.
	title, prBody, agentAuthoredPR, prBodyFallbackReason := prTitleAndBodyParts(cfg, branch, logSink)
	body := prBody
	var agentPRTitle, agentPRBody string
	if agentAuthoredPR {
		agentPRTitle, agentPRBody = title, prBody
		body += prAttributionFooter(cfg, branch)
	}
	// Initial (non-fix-up) implement commit message (#1686): prefer the agent's
	// clean Conventional-Commits sidecar (consumed + deleted by
	// loadImplementCommitMessage), falling back to today's title + "\n\n" + body
	// when no sidecar is present — so the initial commit no longer stuffs the
	// whole PR review body into its message. The PR title/body still come from
	// the (run/stage-keyed, #1777) PR-description handoff unchanged. Overridden
	// below on the isFixup path.
	commitMessage, cmSource := implementCommitMessageParts(cfg, title, body, logSink)
	// Keep the historical Git fallback above. Both checkpoint arms and
	// the push report use the same footer-free, pre-redacted input.
	if cfg.childPR != nil {
		agentPRBody = cfg.childPR.Body
	}
	// #3012. ORDERING IS LOAD-BEARING: the marker is applied AFTER
	// implementCommitMessageParts, which on the no-sidecar path composes the
	// commit message from title + body. Marking first would stamp the marker into
	// main's squash commit message; TestOpenPRAndShipArtifact_FallbackCommitMessageUnchanged
	// pins that it does not. The #5410 rebuild below runs after it for the same
	// reason, so it can never reach the commit message either.
	//
	// The condition is `reason != none`, NOT `!agentAuthoredPR` (binding
	// condition 1): a TITLE-ONLY handoff is agent-authored yet ships a
	// footer-only body with no `Closes #N` — the exact silent shape of #3012 —
	// so it gets the marker too.
	//
	// #5410: when the agent skipped (or botched) the PR handoff but DID write its
	// commit-message sidecar, the body is rebuilt from that commit message — the
	// summary the run branch actually carries — instead of the bare placeholder.
	// The marker stays (composition did fail and the runner added no `Closes #N`),
	// so pr_body_not_composed is emitted on BOTH branches. The runner still never
	// learns the issue number: the backend ship-time guard (#5381) may append the
	// reference to the live PR body after the ship, and may not (GitLab, a
	// scheduled or on_demand run, an unreadable plan, a foreign PR head, an
	// unclosed fence), so both markers word the cost conditionally. agentPRTitle/agentPRBody
	// are deliberately NOT updated: the park/checkpoint/child-push carry only
	// agent-authored text, so a rebuilt body is never served back as "recovered".
	prHandoffPath := pullRequestDescriptionPath(cfg.runID, cfg.stageID)
	if prBodyFallbackReason != prBodyReasonNone {
		if rTitle, rBody, rebuilt := rebuildPRTextFromCommitMessage(cfg, branch, title, agentAuthoredPR, prBodyFallbackReason, prHandoffPath, cmSource); rebuilt {
			titleRebuilt := rTitle != title
			title, body = rTitle, rBody
			emitPRBodyRebuilt(logSink, cfg, prBodyFallbackReason, titleRebuilt)
		} else {
			body = prBodyNotComposedMarker(cfg, prBodyFallbackReason, prHandoffPath) + body
		}
		emitPRBodyNotComposed(logSink, cfg, prBodyFallbackReason, prHandoffPath)
	}
	// #2884 fix-up landing snapshot. Captured on the isFixup path BEFORE
	// CommitAndPush, so the post-pass stranded-work check can tell the pass's OWN
	// residue (a net-new stash, an advanced HEAD) from pre-existing state. Left
	// zero-valued off the isFixup path.
	//
	// ORDERING, stated correctly (it was documented backwards until #3023): this
	// is before CommitAndPush but AFTER the committed-tree verify gate has already
	// created and unwound its throwaway `fishhawk verify wip` commit —
	// runVerifyFixLoop runs in run() (main.go ~1987) and openPRAndShipArtifact,
	// which owns this snapshot, is called after it (~2536 / ~2625). That is why
	// the #2884 reflog provenance probe could never see a dangling verify-wip
	// commit and was removed in #3023; no snapshot here detects one.
	//
	// #3022: probe 3's witness is NOT this snapshot — it is the verify gate's
	// certified verifiedTreeSHA (threaded in as a parameter), compared against the
	// base tip's tree. So probe 3 is unaffected by fixupSnapshotErr and closes the
	// exact shape no reflog snapshot ordering can reach.
	var (
		fixupBaseTipSHA  string
		fixupPreStash    []stashEntry
		fixupSnapshotErr error
	)
	if isFixup {
		// Per-pass fix-up commit message (#1572): a fix-up gets its own commit
		// subject/body from the run/stage-keyed sidecar the fix-up agent wrote
		// — NOT the PR title/body (the PR already exists and must not be
		// clobbered). Falls back to a conventional-shaped, per-pass-unique
		// subject keyed by the pass's base tip when the agent wrote no sidecar.
		// HEAD here is the fix-up branch tip (checkoutFixupBase moved onto it and
		// the agent commits nothing), so it is the base tip; a rev-parse failure
		// degrades to an empty base component rather than blocking the commit.
		baseTipSHA, rpErr := fixupBaseTipHead(ctx, repoDir)
		if rpErr != nil {
			_, _ = fmt.Fprintf(logSink,
				`{"event":"fixup_base_tip_unresolved","run_id":%q,"stage_id":%q,"detail":%q}`+"\n",
				cfg.runID, cfg.stageID, rpErr.Error())
		}
		fixupBaseTipSHA = baseTipSHA
		commitMessage = fixupCommitMessage(cfg, baseTipSHA, logSink)

		// #2884: snapshot the stash stack before CommitAndPush. A snapshot read
		// failure makes the later stranded-work check fail CLOSED (category C)
		// rather than silently skip — with no baseline the runner cannot prove the
		// work landed, which is the condition the incident exploited. Since #3023
		// the STASH read is the sole input to this signal: the reflog is no longer
		// read at all, so a reflog fault no longer fails the pass closed. The
		// stack is the SHARED refs/stash, so #4786 filters this baseline's
		// net-new entries by lineage at check time: an entry counts only when its
		// first parent descends from cfg.fixupCheckoutTipSHA (or the base tip, per
		// stashLineageAnchors); the rest are logged as fixup_stash_foreign_ignored.
		fixupPreStash, fixupSnapshotErr = fixupStashList(ctx, repoDir)
		if fixupSnapshotErr != nil {
			_, _ = fmt.Fprintf(logSink,
				`{"event":"fixup_stash_snapshot_unavailable","run_id":%q,"stage_id":%q,"detail":%q}`+"\n",
				cfg.runID, cfg.stageID, fixupSnapshotErr.Error())
		}
	}

	// Compile-gate the scope-only committed tree before push (#728), on every
	// implement push including decomposed children (#766). A scope-bounded
	// child commit is the highest-risk path for a drift-dropped non-compiling
	// HEAD: StageScoped (#581) can strip build-required drift, so an
	// incomplete child commit is a scope-drift defect to surface, not a
	// tolerated intermediate. The gate's isolated worktree checks out the
	// specific headSHA, so it works unchanged for a shared-branch child
	// commit. The hook runs inside CommitAndPush after the commit and before
	// the push, so a failure leaves origin untouched.
	gateScopeFiles := scopePaths(cfg.scopeFiles)
	// #2548: the build-required-drift park class is confined to fan-out children.
	// A standalone run's build-required failure keeps today's category-B abort
	// and its `fishhawk_resume_run --add_scope_files` IN-BAND recovery (which a
	// decomposition child has no equivalent of — its coupled file is owned by a
	// SIBLING slice), and a fix-up pass is byte-for-byte unchanged.
	parkOnBuildRequiredDrift := isDecomposed && !isFixup
	verifyCommit := func(ctx context.Context, headSHA string, drift []string) error {
		// First, so that no later gate or park can let the commit through.
		if pushNotCleared != "" {
			return fmt.Errorf("%w: %s", gitops.ErrPushNotCleared, pushNotCleared)
		}
		// Scope-completeness park deferral (#1231, generalized to a second
		// shortfall class by #2501). The missing-declared-scope-file gate AND the
		// binding-assertion gate are both checked at their usual positions below
		// but RECORD rather than return, so the remaining gates (compile/test,
		// verified-tree) all run afterward. A park is signaled — via the typed
		// *gitops.ScopeFilesMissingError / *gitops.BindingAssertionsUnsatisfiedError
		// that CommitAndPush recognizes — ONLY at a terminal pass point, i.e. when
		// every OTHER gate is green: that proves the recorded shortfall is the SOLE
		// failure (any compound failure returns an UNTYPED sentinel wrap, keeping
		// today's category-B). created-out-of-scope runs BEFORE the recording
		// points and returns on failure, so it too is covered by the sole-failure
		// guarantee.
		var parkMissing []string
		var parkMessage string
		var parkAssertions []gitops.BindingAssertionResult
		var parkAssertionMessage string
		// #2548: the THIRD shortfall class — build-required scope drift on a
		// DECOMPOSED CHILD. Recorded at the compile/test gate below and resolved
		// here identically to the other two.
		var parkBuildRequired []string
		var parkBuildRequiredMessage string
		// parkResult is the terminal resolver over the three shortfall classes.
		// The guard is COUNT-BASED (#2548): MORE THAN ONE recorded class is a
		// COMPOUND failure and returns an UNTYPED sentinel wrap, which NO
		// errors.As in CommitAndPush matches, so the push aborts category-B
		// before origin is touched. Exactly one returns that class's typed
		// error; zero returns nil.
		//
		// REACHABILITY (#2548 review): only ONE compound is reachable —
		// missing + assertions. The recording guards are mutually exclusive by
		// construction: parkMissing and parkAssertions are recorded only under
		// `!isFixup && !isDecomposed`, while parkBuildRequired is recorded only
		// under `isDecomposed && !isFixup`. So no compound can involve the new
		// class, and the reachable compound keeps its pre-#2548 message
		// verbatim. The count-based guard is retained as the fail-safe for the
		// unreachable shapes (a future change to either guard must not silently
		// promote a compound to a typed park), but it is deliberately NOT given
		// a per-class enumeration it can never print.
		//
		// The reachable compound is covered by the #2501 missing+assertions
		// test; the unreachable arm has no test because it has no input.
		parkResult := func() error {
			recorded := 0
			if len(parkMissing) > 0 {
				recorded++
			}
			if len(parkAssertions) > 0 {
				recorded++
			}
			if len(parkBuildRequired) > 0 {
				recorded++
			}
			if recorded > 1 {
				// The reachable compound — missing + assertions — keeps its
				// pre-#2548 message text verbatim so the #2501 assertion on it
				// does not shift.
				if len(parkBuildRequired) == 0 {
					return fmt.Errorf("%w: compound committed-tree gate failure — %d missing declared scope file(s) (%s) AND %d unsatisfied binding assertion(s) (%s). "+
						"A park is reserved for a SOLE gate shortfall, so this compound failure keeps the category-B abort: origin was not touched. "+
						"Recover by making the implement output satisfy the declared condition(s) and touch every declared path, or replan with a corrected scope",
						gitops.ErrScopeFilesMissing, len(parkMissing), strings.Join(parkMissing, ", "),
						len(parkAssertions), gitops.FormatUnsatisfied(parkAssertions))
				}
				// Unreachable by construction (see the reachability note above):
				// the build-required class cannot be recorded alongside either
				// other class. Kept as an untyped fail-safe wrap so a future
				// guard change aborts category-B instead of parking, with no
				// enumeration pretending to describe a real input.
				return fmt.Errorf("%w: compound committed-tree gate failure — %d shortfall classes recorded including build-required scope drift (%s). "+
					"A park is reserved for a SOLE gate shortfall, so this compound failure keeps the category-B abort: origin was not touched. "+
					"Recover by making the implement output satisfy the declared condition(s) and touch every declared path, or replan with a corrected scope",
					gitops.ErrScopeFilesMissing, recorded, strings.Join(parkBuildRequired, ", "))
			}
			switch {
			case len(parkMissing) > 0:
				return &gitops.ScopeFilesMissingError{Missing: parkMissing, Message: parkMessage}
			case len(parkAssertions) > 0:
				return &gitops.BindingAssertionsUnsatisfiedError{Unsatisfied: parkAssertions, Message: parkAssertionMessage}
			case len(parkBuildRequired) > 0:
				return &gitops.BuildRequiredDriftError{Paths: parkBuildRequired, Message: parkBuildRequiredMessage}
			}
			return nil
		}
		// Created-out-of-scope gate (#818, generalized to the open-PR path by
		// #825). A net-new (untracked) out-of-scope file is silently stripped
		// from the scope-only commit by StageScoped (#581) while in-scope edits
		// referencing it land — a misleadingly-green partial result. Fail
		// category-B BEFORE the push (origin untouched). Checked before the
		// compile gate as the more specific signal. Modified-but-out-of-scope
		// drift stays flag-only (ADR-027) — only CREATED files trip this, so we
		// filter drift to the untracked subset.
		//
		// The gate runs on the fix-up pass AND the normal open-PR implement push,
		// but NOT on decomposed children: a child may legitimately create files a
		// later child declares, so the shared-branch path tolerates net-new
		// out-of-scope files. (cfg.noPR is already excluded by the early return
		// upstream.) The fix-up and open-PR paths emit distinct events and wrap
		// distinct sentinels with path-specific recovery guidance.
		if cfg.fixup || (!isFixup && !isDecomposed) {
			created, uerr := gitops.UntrackedPaths(ctx, repoDir, drift)
			if uerr != nil {
				return uerr
			}
			if len(created) > 0 {
				createdJSON, _ := json.Marshal(created)
				if cfg.fixup {
					_, _ = fmt.Fprintf(logSink,
						`{"event":"fixup_created_out_of_scope","run_id":%q,"stage_id":%q,"head_sha":%q,"created":%s}`+"\n",
						cfg.runID, cfg.stageID, headSHA, createdJSON)
					return fmt.Errorf("%w: the fix-up created %d file(s) outside the stage's fixed scope.files: %s. "+
						"A fix-up cannot widen scope.files, so these net-new files were rejected rather than silently "+
						"stripped (which would ship a misleadingly-green partial result). The run has been restored to "+
						"its pre-fix-up review gate — recover with fishhawk_resume_run on the parent run (add_scope_files "+
						"naming the created file(s) with operation 'create'), hand-apply the named file(s), or start a "+
						"fresh run with a corrected scope that declares them",
						gitops.ErrFixupCreatedOutOfScope, len(created), strings.Join(created, ", "))
				}
				_, _ = fmt.Fprintf(logSink,
					`{"event":"created_out_of_scope","run_id":%q,"stage_id":%q,"head_sha":%q,"created":%s}`+"\n",
					cfg.runID, cfg.stageID, headSHA, createdJSON)
				return fmt.Errorf("%w: the implement stage created %d file(s) outside the approved scope.files: %s. "+
					"These net-new files were rejected rather than silently stripped (which would ship a "+
					"misleadingly-green partial PR). Recover with fishhawk_resume_run (parent_run_id = this run, "+
					"add_scope_files naming the created file(s) with operation 'create'); at the plan-approval gate "+
					"you can instead name the files in the approval condition; otherwise replan with a corrected "+
					"scope that declares them",
					gitops.ErrCreatedOutOfScope, len(created), strings.Join(created, ", "))
			}
		}
		// Pre-push scope-completeness (shortfall) gate (#1151): the inverse of
		// the created-out-of-scope (#818/#825) and #980 commit-in-scope
		// assertions. Assert the commit TOUCHED every concrete declared
		// scope.files path; a shortfall means the agent dropped a declared edit
		// (the #1148 subset PR — 8 declared, 6 committed). Runs on the
		// standalone open-PR push ONLY: NOT fix-ups (which legitimately touch
		// fewer files than the full scope) and NOT decomposed children (narrowed
		// slice scope on a shared branch). Fail category-B BEFORE the push
		// (origin untouched). The gate honors the agent's validated in-band
		// self-exemptions (#1153): a deliberately-unchanged declared file the
		// agent justified is subtracted from `missing` before the len>0 check, so
		// an all-exempted shortfall passes the gate and a partial one fails
		// listing only the unexempted remainder (noting which were self-exempted).
		// The exemptions were validated fail-closed and recorded once via the
		// scope_files_exempted event in run(); this gate runs after the trace
		// ship, so it re-emits nothing.
		if !isFixup && !isDecomposed && len(gateScopeFiles) > 0 {
			missing, committed, merr := gitops.MissingScopeFiles(ctx, repoDir, headSHA, gateScopeFiles)
			if merr != nil {
				return merr
			}
			exempted, remaining := partitionExemptedMissing(missing, scopeExemptions)
			if len(remaining) > 0 {
				remainingJSON, _ := json.Marshal(remaining)
				declaredJSON, _ := json.Marshal(gateScopeFiles)
				committedJSON, _ := json.Marshal(committed)
				exemptedJSON, _ := json.Marshal(exempted)
				_, _ = fmt.Fprintf(logSink,
					`{"event":"scope_files_missing","run_id":%q,"stage_id":%q,"head_sha":%q,"declared":%s,"committed":%s,"missing":%s,"exempted":%s}`+"\n",
					cfg.runID, cfg.stageID, headSHA, declaredJSON, committedJSON, remainingJSON, exemptedJSON)
				// Record the shortfall but DON'T return (#1231): the remaining gates
				// must run first so the park is signaled only when missing-scope is the
				// SOLE failure. The terminal parkResult() converts this into the
				// typed *gitops.ScopeFilesMissingError. Message preserves the pre-#1231
				// "%w: declared N, committed M" narrative byte-for-byte.
				parkMissing = remaining
				parkMessage = fmt.Sprintf("%s: %s", gitops.ErrScopeFilesMissing.Error(),
					missingScopeFilesMessage(cfg.scopeFiles, remaining, exempted, len(gateScopeFiles), len(committed)))
			}
		}
		// Binding-assertion gate (#1171): the operator-declared deterministic
		// substring checks (fishhawk_approve_plan binding_assertions) are
		// evaluated against the committed scope-only tree at headSHA. Guarded
		// `!isFixup && !isDecomposed` exactly like MissingScopeFiles: a fix-up
		// legitimately touches fewer files, and a decomposed child's narrowed
		// slice may target a sibling's file, so neither can false-trip — and
		// because the guard is preserved, a FIX-UP pass never evaluates
		// assertions and can never park on one, keeping today's behavior
		// byte-identical there. A no-op when none were declared.
		//
		// #2501: the shortfall is RECORDED, not returned. The remaining gates
		// (compile/test, verified-tree) must run first so the park is signaled
		// only when the assertion shortfall is the SOLE failure; the terminal
		// parkResult() converts it into the typed
		// *gitops.BindingAssertionsUnsatisfiedError (or, compounded with a
		// missing-scope shortfall, into an untyped sentinel wrap that keeps the
		// category-B abort). The trace event and the message text are
		// byte-identical to the pre-#2501 wrap.
		if !isFixup && !isDecomposed && len(bindingAssertions) > 0 {
			results, berr := gitops.EvaluateBindingAssertions(ctx, repoDir, headSHA, toGitopsBindingAssertions(bindingAssertions))
			if berr != nil {
				return berr
			}
			if unsatisfied := gitops.UnsatisfiedBindingAssertions(results); len(unsatisfied) > 0 {
				unsatisfiedJSON, _ := json.Marshal(unsatisfied)
				_, _ = fmt.Fprintf(logSink,
					`{"event":"binding_assertion_unsatisfied","run_id":%q,"stage_id":%q,"head_sha":%q,"unsatisfied":%s}`+"\n",
					cfg.runID, cfg.stageID, headSHA, unsatisfiedJSON)
				parkAssertions = unsatisfied
				parkAssertionMessage = fmt.Sprintf("%s: %d of %d declared binding assertion(s) not satisfied by the committed tree: %s. "+
					"The operator attached these deterministic checks at plan approval; the committed scope-only tree "+
					"did not contain the declared literal(s). Recover by making the implement output satisfy the "+
					"declared condition(s), or replan/re-approve with corrected binding_assertions",
					gitops.ErrBindingAssertionUnsatisfied.Error(), len(unsatisfied), len(results), gitops.FormatUnsatisfied(unsatisfied))
			}
		}
		if err := verifyCommittedTreeCompiles(ctx, repoDir, headSHA, drift, gateScopeFiles, logSink); err != nil {
			driftJSON, _ := json.Marshal(drift)
			// The test phase (#800) shares the gate; emit a test_gate_failed
			// event for a committed-test failure and compile_gate_failed for a
			// compile failure so the two phases are distinguishable in the trace.
			event := "compile_gate_failed"
			if errors.Is(err, gitops.ErrCommittedTestsFailed) {
				event = "test_gate_failed"
			}
			_, _ = fmt.Fprintf(logSink,
				`{"event":%q,"run_id":%q,"stage_id":%q,"head_sha":%q,"drift":%s}`+"\n",
				event, cfg.runID, cfg.stageID, headSHA, driftJSON)
			// Build-required drift park (#2548), DECOMPOSED CHILDREN ONLY. A
			// slice whose scope-only committed tree COMPILES but whose tests are
			// red while it excluded drift is the #2548 case: the decomposition
			// boundary cut a build-required coupling and the sibling slice owns
			// the file. RECORD rather than return so the remaining gates
			// (verified-tree) still run and the park is signaled only when this is
			// the SOLE failure; the terminal parkResult() converts it into the
			// typed *gitops.BuildRequiredDriftError.
			//
			// Every OTHER case returns err exactly as today: a COMPILE failure
			// (ErrCommitWouldNotCompile — a red tree the agent could not have
			// built at all, not a boundary artifact), a test failure with EMPTY
			// drift (a red tree with no scope-boundary cause), and the flag off
			// (standalone runs and fix-up passes, byte-identical category-B).
			//
			// NOTE for a future reader, stated because an untested conjunct that
			// looks load-bearing is worse than none: `len(drift) > 0` is
			// NON-DISCRIMINATING against the CURRENT callee and no test can make
			// it otherwise. verifyCommittedTreeCompiles returns nil on its own
			// len(drift)==0 fast path, so `err` here is never non-nil with an
			// empty drift list and the conjunct can flip no outcome. Verified by
			// counterfactual: deleting `&& len(drift) > 0` and running the WHOLE
			// runner/cmd/fishhawk-runner package leaves it green (88s, ok), which
			// is the observed result — not a red one — and
			// TestVerifyCommit_BuildRequiredDriftEmptyDriftNotParkable pins the
			// mode's OUTCOME (a red, drift-free tree pushes plainly and never
			// parks) rather than claiming a counterfactual it cannot serve. The
			// conjunct is kept as the explicit statement of the invariant and as
			// the guard should that fast path ever move: without it, a callee
			// that reported ErrCommittedTestsFailed on an empty drift list would
			// record an empty parkBuildRequired slice, parkResult() would count
			// zero classes, and the red commit would push reported as succeeded.
			if parkOnBuildRequiredDrift && errors.Is(err, gitops.ErrCommittedTestsFailed) && len(drift) > 0 {
				// #5222: the drift list is the `git status` view taken at
				// staging time, so it can name a path that no longer exists
				// anywhere by the time the park is recorded (a transient
				// duplicate, a scratch file the tests removed). Drop paths
				// absent from BOTH the held commit and the working tree, so
				// the park names only paths a sibling slice could own. A
				// helper error fails open: the unfiltered drift is recorded,
				// exactly as before.
				recordPaths := drift
				present, perr := gitops.PresentPaths(ctx, repoDir, headSHA, drift)
				if perr != nil {
					_, _ = fmt.Fprintf(logSink,
						`{"event":"build_required_drift_filter_skipped","run_id":%q,"stage_id":%q,"head_sha":%q,"error":%q}`+"\n",
						cfg.runID, cfg.stageID, headSHA, perr.Error())
				} else {
					if dropped := subtractPaths(drift, present); len(dropped) > 0 {
						droppedJSON, _ := json.Marshal(dropped)
						_, _ = fmt.Fprintf(logSink,
							`{"event":"build_required_drift_filtered","run_id":%q,"stage_id":%q,"head_sha":%q,"dropped_paths":%s}`+"\n",
							cfg.runID, cfg.stageID, headSHA, droppedJSON)
					}
					recordPaths = present
				}
				// Nothing real survived: the drift was junk only, so the red
				// tree has no scope-boundary cause a sibling owns. Keep the
				// category-B abort (origin untouched) instead of a park that
				// would name no path (an empty parkBuildRequired would count
				// zero classes and push the red commit as succeeded).
				if len(recordPaths) == 0 {
					return err
				}
				parkBuildRequired = append([]string(nil), recordPaths...)
				parkBuildRequiredMessage = err.Error()
			} else {
				return err
			}
		}
		// Verified-SHA invariant (#960), the cheap backstop run LAST so the
		// more specific, more actionable sentinels above report first. The
		// committed-tree gates verified a throwaway scope-only commit; THIS
		// commit was built independently (re-staged scope, possibly a
		// freshly-fetched moved base via FreshFetchBase), so prove the trees
		// match before anything reaches origin. Equal tree hashes mean a
		// byte-identical snapshot — the gates' verdict transfers for free. A
		// mismatch gets a strict re-verify against the real committed HEAD;
		// only an explicit "passed" lets the push proceed, and anything else
		// returns BEFORE the push (origin untouched). A genuine red re-verify
		// returns ErrPushedTreeNotVerified (category-B). An infra-skip is
		// still NOT a pass (#959-complementary): it re-runs once and then
		// classifies category C, because the gate never ran the command
		// (#3948). A verify-lock refusal re-runs in place up to
		// verifyLockContentionMaxReruns times and then classifies category C
		// verify_lock_contended (#3948). Empty verifiedTreeSHA = no gate ran =
		// no-op.
		//
		// EXPECTED-with-rationale (#1821, disposition of the #1820-adjacent
		// recurrence): a mismatch is NOT inherently a defect. It is the
		// designed outcome when the base advances mid-run — concurrent merges
		// land the re-staged commit on a moved base (FreshFetchBase re-fetches
		// origin/<base>), yielding a different tree the gates never saw. The
		// strict re-verify below is the intended backstop for exactly that
		// case; #1820 closed the spurious-category-B window it used to open.
		// What was still missing was ATTRIBUTION: the drift slice records only
		// scope-EXCLUDED files, so it never named what perturbed the worktree.
		// The tree_delta stamped on the mismatch event (gitDiffTreeNameStatus,
		// fail-open) captures the ground-truth verifiedTreeSHA→realTree path
		// delta, so the next occurrence names the exact perturbed paths.
		// #1813's diff re-anchoring alters only the RE-EMITTED diff base
		// (resolveDiffBaseRef, 2-dot→3-dot merge-base), not realTree — the
		// committed tree this compares — so it is ruled out as the perturber.
		if verifiedTreeSHA == "" {
			return parkResult()
		}
		realTree, terr := gitRevParseTreeOf(ctx, repoDir, headSHA)
		if terr != nil {
			// A gate passed, so an unresolvable pushed tree is fail-closed:
			// never push a tree whose equivalence to the verified one is
			// unprovable (#960 approval condition).
			return fmt.Errorf("%w: verified tree %s, but the staged commit %s tree could not be resolved: %v",
				gitops.ErrPushedTreeNotVerified, verifiedTreeSHA, headSHA, terr)
		}
		if realTree == verifiedTreeSHA {
			_, _ = fmt.Fprintf(logSink,
				`{"event":"verified_tree_match","run_id":%q,"stage_id":%q,"head_sha":%q,"tree_sha":%q}`+"\n",
				cfg.runID, cfg.stageID, headSHA, realTree)
			return parkResult()
		}
		driftJSON, _ := json.Marshal(drift)
		// Capture the ground-truth perturbed-path delta between the gate-verified
		// tree and the real pushed tree (#1821). Fail-open: a diff-tree error
		// leaves an empty tree_delta plus a tree_delta_unresolved marker and
		// NEVER alters the mismatch handling below — the push/gate decision is
		// byte-identical whether or not this forensic capture succeeds.
		treeDelta, tdErr := gitDiffTreeNameStatus(ctx, repoDir, verifiedTreeSHA, realTree)
		if tdErr != nil {
			_, _ = fmt.Fprintf(logSink,
				`{"event":"tree_delta_unresolved","run_id":%q,"stage_id":%q,"head_sha":%q,"error":%q}`+"\n",
				cfg.runID, cfg.stageID, headSHA, tdErr.Error())
		}
		if treeDelta == nil {
			treeDelta = []string{}
		}
		treeDeltaJSON, _ := json.Marshal(treeDelta)
		_, _ = fmt.Fprintf(logSink,
			`{"event":"verified_tree_mismatch","run_id":%q,"stage_id":%q,"head_sha":%q,"verified_tree_sha":%q,"pushed_tree_sha":%q,"drift":%s,"tree_delta":%s}`+"\n",
			cfg.runID, cfg.stageID, headSHA, verifiedTreeSHA, realTree, driftJSON, treeDeltaJSON)
		reverifyTimeout := cfg.verifyTimeout
		if reverifyTimeout == 0 {
			reverifyTimeout = 10 * time.Minute
		}
		// nil scope set = the FULL verify form (#3315): the #960 strict re-verify
		// is the pre-push authority and is never narrowed.
		// The disposition is read for these cases: gateTimedOut (#3383), the
		// runner's own deadline killing the re-verify before a verdict;
		// gateLockRefused / gateTempFail (exit 73 / 75, #4022); gateLaunchFailed
		// (#5408, ADR-102 A1), a container runtime 125/126/127 before the
		// launch marker, category C; gateOOMKilled (#5807, ADR-102 A2), a
		// runtime-attested OOM kill of the gate container, category C; and
		// gateExecuted, which the
		// gate-infrastructure "skipped" arm requires (#3948). Every other
		// failure keeps this site's isReverifyInfraFailure classification
		// unchanged (out_of_scope for #3448).
		ev, out, outcome, disp := runVerifyCommittedTree(ctx, cfg.verifyCmd, repoDir, headSHA, reverifyTimeout, nil)
		// Emit the decisive re-verify's verify_run record unconditionally
		// (pass or fail) before the outcome check (#969). The gate's first
		// verify_run shipped inside the trace bundle, but the bundle is
		// sealed and uploaded before this pre-push hook runs (#742 forward
		// gating), so logSink — the channel carrying the rest of the
		// invariant chain — is the record's home. `output` is omitted: the
		// failure path embeds the full verify output in the returned
		// ErrPushedTreeNotVerified / ErrVerifyInfraFailure error, and an
		// unbounded blob would bloat a single JSONL line. Hoisted into a
		// closure so the #2645 infra-absorb retry below records its own
		// re-verify identically.
		emitReverifyRun := func(ev agent.Event) {
			var evp struct {
				Command  string `json:"command"`
				HeadSHA  string `json:"head_sha"`
				TreeSHA  string `json:"tree_sha"`
				ExitCode int    `json:"exit_code"`
				Outcome  string `json:"outcome"`
			}
			_ = json.Unmarshal(ev.Payload, &evp)
			_, _ = fmt.Fprintf(logSink,
				`{"event":"verify_run","run_id":%q,"stage_id":%q,"command":%q,"head_sha":%q,"tree_sha":%q,"exit_code":%d,"outcome":%q}`+"\n",
				cfg.runID, cfg.stageID, evp.Command, evp.HeadSHA, evp.TreeSHA, evp.ExitCode, evp.Outcome)
		}
		emitReverifyRun(ev)
		// Infrastructure-failure absorb for the STRICT RE-VERIFY (#2645), the
		// pre-push sibling of the two committed-tree gates' absorb. This is the
		// site where both recorded occurrences died: the gate had already
		// passed this diff, an unrelated merge advanced the base so the real
		// commit's tree differs, and the ONE re-verify then failed for an
		// infrastructure reason — discarding an approved implement pass as
		// category-B. Re-run it ONCE against the SAME real headSHA (bounded by
		// the local once-flag), emitting the retry's verify_run record
		// unconditionally exactly as the first re-verify does. Because the gate
		// recorded a PASSING outcome for a tree whose in-scope content is
		// byte-identical to this one, this site — and only this site, and only
		// when that evidence holds (reverifySignalRuleAdmissible) — also
		// treats a signal death as infrastructure.
		// A timed-out re-verify (#3383) SKIPS the absorb: a re-run costs another
		// full reverifyTimeout, and the fragment carries no verdict to match.
		signalRuleOK := reverifySignalRuleAdmissible(treeDelta, tdErr == nil, gateScopeFiles)
		reverifyRuns := 1
		timedOut := outcome != "passed" && disp == gateTimedOut
		if timedOut {
			logVerifyGateTimedOut(logSink, cfg, reverifyRuns, verifyFormFull, reverifyTimeout)
		}
		// An OOM-attested re-verify (#5807, ADR-102 A2, gateOOMKilled) is
		// re-derived beside timedOut after every execution and SKIPS the
		// absorb (A2.2: no in-place re-run).
		oomKilled := outcome == "failed" && disp == gateOOMKilled
		if oomKilled {
			logVerifyGateOOMKilled(logSink, cfg, reverifyRuns, verifyFormFull)
		}
		// Verify-lock contention (#3948) and temporary failure (#4022), both
		// read from the exit-code disposition (exit 73 gateLockRefused, exit
		// 75 gateTempFail), BEFORE the #2645 absorb so neither spends the
		// absorb's single re-run: the re-verify is re-run in place against the
		// SAME real headSHA while the matching counter admits it, each
		// execution keeping its own verify_run record.
		var (
			lockState     verifyLockContention
			tempFailState verifyTempFail
		)
		lockContended, tempFailed := false, false
		for outcome == "failed" && (disp == gateLockRefused || disp == gateTempFail) {
			if disp == gateLockRefused {
				if !lockState.admit(ctx, reverifyTimeout) {
					lockContended = true
					logVerifyLockContended(logSink, cfg, 1, reverifyRuns, &lockState)
					break
				}
				logVerifyLockContendedRerun(logSink, cfg, 1, lockState.reruns)
			} else {
				if !tempFailState.admit() {
					tempFailed = true
					logVerifyTempFailed(logSink, cfg, 1, reverifyRuns)
					break
				}
				logVerifyTempFailRerun(logSink, cfg, 1, tempFailState.reruns)
			}
			ev, out, outcome, disp = runVerifyCommittedTree(ctx, cfg.verifyCmd, repoDir, headSHA, reverifyTimeout, nil)
			emitReverifyRun(ev)
			reverifyRuns++
			timedOut = outcome != "passed" && disp == gateTimedOut
			if timedOut {
				logVerifyGateTimedOut(logSink, cfg, reverifyRuns, verifyFormFull, reverifyTimeout)
			}
			oomKilled = outcome == "failed" && disp == gateOOMKilled
			if oomKilled {
				logVerifyGateOOMKilled(logSink, cfg, reverifyRuns, verifyFormFull)
			}
		}
		// A "skipped" re-verify never ran the command. The absorb re-runs it
		// ONCE only for a gate-infrastructure cause (the throwaway checkout
		// could not be materialized, reverifySkipGateInfraDetail): a refused
		// or unavailable gate reports "failed", not "skipped", and a cancelled
		// context keeps its pre-#3948 classification without spending the
		// absorb.
		_, skipInfra := reverifySkipGateInfraDetail(ctx, ev, disp)
		if !lockContended && !tempFailed && (skipInfra || (outcome != "passed" && !timedOut && !oomKilled && isReverifyInfraFailure(out, signalRuleOK))) {
			detail := "infrastructure-failure signature in the pre-push strict re-verify output; re-running the re-verify once against the same committed head"
			if skipInfra {
				detail = "the pre-push strict re-verify did not run (outcome skipped: the gate could not materialize its throwaway checkout); re-running the re-verify once against the same committed head"
			}
			_, _ = fmt.Fprintf(logSink,
				`{"event":"verify_infra_flake_retry","run_id":%q,"stage_id":%q,"iteration":%d,"detail":%q}`+"\n",
				cfg.runID, cfg.stageID, 1, detail)
			ev, out, outcome, disp = runVerifyCommittedTree(ctx, cfg.verifyCmd, repoDir, headSHA, reverifyTimeout, nil)
			emitReverifyRun(ev)
			reverifyRuns++
			// The LAST execution's disposition governs (#3383): an absorb
			// re-run that itself timed out is a timed-out re-verify.
			timedOut = outcome != "passed" && disp == gateTimedOut
			if timedOut {
				logVerifyGateTimedOut(logSink, cfg, reverifyRuns, verifyFormFull, reverifyTimeout)
			}
			oomKilled = outcome == "failed" && disp == gateOOMKilled
			if oomKilled {
				logVerifyGateOOMKilled(logSink, cfg, reverifyRuns, verifyFormFull)
			}
		}
		if outcome != "passed" {
			// LEAD with the command that actually failed and a bounded excerpt
			// of what it printed (#2645 AC3): both occurrences buried the real
			// cause under the tree-mismatch and "N file(s) excluded as scope
			// drift" accounting, which reads as a scope problem it is not. The
			// full output is still appended unabridged.
			lead := fmt.Sprintf("strict re-verify of %q did not pass (outcome %s): %s",
				cfg.verifyCmd, outcome, verifyFailureExcerpt(out))
			accounting := fmt.Sprintf("gates verified tree %s but the staged commit %s carries tree %s; %d file(s) excluded as scope drift: %s",
				verifiedTreeSHA, headSHA, realTree, len(drift), strings.Join(drift, ", "))
			// A re-verify the runner's own deadline killed reached NO verdict
			// (#3383): category C via pushFailureCategory, never
			// ErrPushedTreeNotVerified. The push decision is unchanged — origin
			// is touched only on an explicit passed outcome.
			if timedOut {
				return fmt.Errorf("%w: %s; %s\n%s", gitops.ErrVerifyInfraFailure,
					gateTimedOutReason(ctx, cfg.verifyCmd, verifyFormFull, reverifyTimeout, 1), accounting, out)
			}
			// A re-verify whose gate container the runtime attested was
			// OOM-killed (#5807, ADR-102 A2) reached NO verdict: category C
			// via pushFailureCategory (ErrVerifyInfraFailure +
			// errVerifyGateOOMKilled), never ErrPushedTreeNotVerified. The
			// error BEGINS with verifyGateOOMKilledLead. This re-verify runs
			// after the trace upload, so the stage-row category comes from
			// the runner's pull_request_failed report. Origin is still
			// touched only on an explicit passed outcome.
			if oomKilled {
				return newGateOOMKilledError(gateOOMKilledReason(cfg.verifyCmd, verifyFormFull), accounting+"\n"+out)
			}
			// A re-verify that kept exiting 73 (the verify lock stayed
			// contended) or 75 (a temporary infrastructure failure) was never
			// judged (#3948, #4022): category C, never
			// ErrPushedTreeNotVerified. Ahead of the infra arm because each
			// names the more specific cause.
			if outcome == "failed" && disp == gateLockRefused {
				return fmt.Errorf("%w: %w: %s; %s\n%s", gitops.ErrVerifyInfraFailure, errVerifyLockContended,
					lockState.reason(cfg.verifyCmd, reverifyRuns, reverifyTimeout), accounting, out)
			}
			if outcome == "failed" && disp == gateTempFail {
				return fmt.Errorf("%w: %w: %s; %s\n%s", gitops.ErrVerifyInfraFailure, errVerifyTempFail,
					verifyTempFailReason(cfg.verifyCmd, reverifyRuns), accounting, out)
			}
			// A container launch failure (#5408, ADR-102 A1): the runtime
			// exited 125/126/127 before the launch marker, so the re-verify's
			// command never started. Category C, never ErrPushedTreeNotVerified.
			if outcome == "failed" && disp == gateLaunchFailed {
				return fmt.Errorf("%w: %w: %s; %s\n%s", gitops.ErrVerifyInfraFailure, errGateContainerUnavailable,
					lead, accounting, out)
			}
			// A re-verify the gate infrastructure never ran (#3948): still
			// not a pass, so the push stays blocked, but category C — the
			// detail is the runner-authored reason the checkout failed.
			if skipDetail, ok := reverifySkipGateInfraDetail(ctx, ev, disp); outcome == "skipped" && ok {
				return fmt.Errorf("%w: strict re-verify of %q did not run (outcome skipped): %s; %s",
					gitops.ErrVerifyInfraFailure, cfg.verifyCmd, skipDetail, accounting)
			}
			// Split by cause: an infra failure that survived the absorb above
			// is category-C (retryable in place), NOT the category-B park a
			// genuine drift/test failure earns.
			if isReverifyInfraFailure(out, signalRuleOK) {
				return fmt.Errorf("%w: %s; %s\n%s", gitops.ErrVerifyInfraFailure, lead, accounting, out)
			}
			return fmt.Errorf("%w: %s; %s\n%s", gitops.ErrPushedTreeNotVerified, lead, accounting, out)
		}
		// The pushed SHA is now itself gate-verified. Stamp the forensic
		// record with BOTH trees — verified_tree_sha is the ORIGINAL
		// throwaway gate tree, tree_sha the re-verified pushed tree,
		// mirroring verified_tree_mismatch's field naming — BEFORE the
		// rebind below, so the original gate tree's provenance survives
		// (#969).
		_, _ = fmt.Fprintf(logSink,
			`{"event":"pushed_tree_reverified","run_id":%q,"stage_id":%q,"head_sha":%q,"verified_tree_sha":%q,"tree_sha":%q}`+"\n",
			cfg.runID, cfg.stageID, headSHA, verifiedTreeSHA, realTree)
		// Rebind the effective verified tree to the re-verified pushed tree.
		// The closure shares verifiedTreeSHA with openPRAndShipArtifact, and
		// this hook runs before CommitAndPush returns, so the stamp sites
		// downstream (implement_fixup_pushed, implement_child_pushed,
		// pull_request_opened) record verified_tree_sha == tree_sha
		// unconditionally — the audit trail's equality claim holds on the
		// reverify-pass path too (#969).
		verifiedTreeSHA = realTree
		// #5825: the pushed tree is not the tree the deciding verify attested,
		// and the strict re-verify carries no nonce, so the outcome is skipped.
		patchCoverage = skippedPatchCoverage(patchCovReasonReverifiedTree)
		return parkResult()
	}

	// Forge-derived push URL (E45.80 / #3613). remoteURLFor is the single
	// derivation seam: --forge=gitlab pushes at <gitlab-base-url>/<slug>
	// rather than the github.com literal this site used to hardcode. A
	// misconfigured forge fails the stage HERE rather than pushing with an
	// empty or wrong URL. The value is computed ONCE and reused by the fix-up
	// push-landed probe below, so the #2884 "same URL CommitAndPush pushed
	// to" invariant is structural rather than a second expression that can
	// drift.
	remoteURL, err := remoteURLFor(cfg, owner, repoName)
	if err != nil {
		return fmt.Errorf("upload: resolve push remote: %w", err)
	}

	if err := cfg.signer.beforeCommit(ctx, cfg, issued, remintImplementToken, &token, &tokenHeldSince); err != nil {
		return err
	}

	// Stage-end sweep of this stage's pre-commit snapshot ref
	// (refs/fishhawk/stash/<stage>, ADR-115 D2, #4648). CommitAndPush drops the
	// snapshot itself on success; a restore CONFLICT retains it so the typed
	// error can name it, and this deferred sweep removes the ref when the
	// attempt returns. It runs AFTER the #4079 base-fetch arm below has pinned
	// the snapshot commit at checkpointStashRef, so a base-fetch failure's
	// edits stay durable; a conflict's stay recoverable by the SHA the error
	// names until git prunes the unreachable commit. Best-effort and log-only.
	defer dropStageSnapshot(ctx, repoDir, cfg.runID, cfg.stageID, logSink)
	// Reuse gate sanitization (including Go URL redaction), excluding the
	// gate-only global/system Git config overrides so operator signing survives.
	var hookEnv []string
	for _, entry := range sanitizedGateEnv() {
		key, _, _ := strings.Cut(entry, "=")
		if gateEnvAllowed(key) {
			hookEnv = append(hookEnv, entry)
		}
	}
	cap, err := newPusher().CommitAndPush(ctx, gitops.CommitAndPushArgs{
		CommitToolchainEnv: hookEnv,
		RepoDir:            repoDir,
		Branch:             branch,
		CommitMessage:      commitMessage,
		RemoteURL:          remoteURL,
		// The stage id keys the pre-commit snapshot ref
		// (refs/fishhawk/stash/<stage>) instead of the SHARED refs/stash stack,
		// so concurrent stages in sibling worktrees never pop each other's
		// edits (ADR-115 D2, #4648).
		SnapshotKey: cfg.stageID,
		// App bot commit identity (#722): the backend resolves the App's
		// `<slug>[bot]` name + `<id>+<slug>[bot]@users.noreply.github.com`
		// email and echoes them on the prompt response. Empty values flow
		// through to the gitops orDefault fallback (DefaultAuthorName/Email)
		// unchanged — e.g. local/dev runs with no resolvable App.
		AuthorName:  cfg.commitAuthorName,
		AuthorEmail: cfg.commitAuthorEmail,
		// Authenticate the remote-touching git commands (fetch, ls-remote,
		// push) with the freshly-minted token, applied per-invocation as
		// process-scoped git config and NEVER written to any config file
		// (#1933). Handles the long-running-stage case where the auth
		// pre-step's token (set by actions/checkout) has expired by the time
		// the agent finishes. See the FetchInstallationToken call above.
		PushToken: token,
		// ADR-041 (#1141) + #1872: ForceWithLease is set ONLY for the STANDALONE
		// default routing case (the sole-writer run-owned branch, ADR-035). A
		// standalone re-run (retry/fixup after a partial prior ship) can find its
		// OWN branch carrying a stale head from the aborted first ship; the plain
		// URL push then rejects non-fast-forward. gitops binds the lease to the
		// remote head it observes via ls-remote, so it overwrites ONLY the run's
		// own stale ref while a ref that moved after observation still fails the
		// lease. Decomposed children keep ForceWithLease FALSE — the first child
		// cuts a fresh sole-writer slice branch and subsequent children rebase via
		// RebaseFromRemote — as does the fix-up path (updates its PR branch via
		// RebaseFromRemote). The server-side verifyBranchLineage guard at the
		// report boundary remains the foreign-commit enforcement.
		ForceWithLease:   routing.forceWithLease(),
		RebaseFromRemote: isSubsequent,
		// Cut a standalone run branch from a freshly-fetched authoritative
		// base (origin/<baseRef>) rather than the ambient local HEAD, so a
		// foreign commit another writer made in the same shared checkout (the
		// #797 shape) cannot become the run branch base (ADR-035 prevention,
		// #861). Set ONLY for the standalone `default:` routing case — the
		// fix-up and decomposed-child paths keep their existing branch
		// machinery (RebaseFromRemote / checkout -b from a controlled base).
		// Empty for those callers keeps the unchanged checkout -b path.
		FreshFetchBase: freshFetchBase,
		// Stage-lifetime base pin (#3973): the base run() established before
		// the agent ran (the standalone #3454 advance tip, the child's wave
		// base, or its own pre-existing slice branch tip). On the
		// FreshFetchBase arm CommitAndPush cuts the branch from it with no
		// commit-time fetch, so a base that moved mid-stage cannot
		// snapshot-restore conflict the commit and the recorded base_sha equals the pin. Empty
		// (fix-ups, skip/degrade paths) keeps the fetch path unchanged; the
		// pinned arm returns the same ErrPushFailed / *BaseFetchError shapes,
		// so the #4079 failure-site handling below is unchanged.
		PinnedBaseSHA: cfg.pinnedBaseSHA,
		// ADR-041 (#1141): a sole-writer slice branch is pushed once by one
		// child and never re-read by a sibling's routing or lease, so there is
		// nothing to keep in sync — the pre-ADR-041 shared-branch tracking-ref
		// materialization (#770/#767) is no longer needed and is dropped for
		// every routing case.
		UpdateTrackingRef: false,
		// Scope-bounded commit (#581): stage exactly the approved
		// plan's declared paths, excluding stray dirty files. Empty
		// (plan_missing_for_implement) falls back to `git add -A`.
		ScopeFiles: scopePaths(cfg.scopeFiles),
		// Scope-completeness park (#1231): on the standalone open-PR push ONLY
		// (the same guard the missing-scope gate runs under), a
		// missing-declared-scope-file-ONLY failure pushes the gate-verified
		// commit and surfaces ScopeShortfall instead of aborting category-B, so
		// the caller can report a park. False for fix-ups and decomposed children
		// keeps their strict category-B behavior byte-identical.
		ParkOnScopeShortfall: !isFixup && !isDecomposed,
		// Binding-assertion park (#2501), the symmetric sibling: on the standalone
		// open-PR push ONLY (the same guard the binding-assertion gate itself runs
		// under), an unsatisfied-binding-assertion-ONLY failure pushes the
		// gate-verified commit and surfaces AssertionShortfall instead of aborting
		// category-B. False for fix-ups and decomposed children — which never
		// evaluate assertions at all — keeps their behavior byte-identical.
		ParkOnAssertionShortfall: !isFixup && !isDecomposed,
		// Build-required-drift park (#2548), the THIRD class and the ONLY one
		// scoped to fan-out children: a slice whose scope-only tree is red solely
		// because a sibling slice owns a build-required file pushes the
		// gate-verified commit to its own sole-writer slice branch and surfaces
		// BuildRequiredShortfall instead of discarding the pass at category-B.
		// False for standalone runs and fix-ups keeps their behavior identical.
		ParkOnBuildRequiredDrift: parkOnBuildRequiredDrift,
		// Compile-gate the committed tree before push (#728). Always wired,
		// including the decomposed-child path (#766, see above) — the gate
		// runs on every implement push.
		VerifyCommit: verifyCommit,
		// Post-verify push-token refresh (#3443): mint at the top of this
		// function → VerifyCommit (possibly 30 min on the pushed-tree
		// re-verify) → refresh → lease ls-remote → push. Without it the
		// first post-verify git op ran on a token the backend served with
		// as little as 5 min of life, failing category-C `Invalid username
		// or token` with the verified commit stranded locally.
		RefreshPushToken: refreshPushToken,
	})
	if err != nil {
		// ARM THE PRE-PUSH CHECKPOINT (E45.86 / #3621). The gate-verified commit
		// exists LOCALLY and only the transport failed, so the retry can publish
		// this exact commit with no agent re-invocation — the ~$3/~8-minute loss
		// run f199dcf1 paid twice. FAIL-CLOSED on all five preconditions: a wrong
		// arm ships a PR from an unintended tree, a wrong omission costs exactly
		// what happens today.
		maybeArmPushFailureCheckpoint(ctx, cfg, logSink, checkpoint, supportsPushResume, err, repoDir, branch, verifiedTreeSHA, agentPRTitle, agentPRBody)
		// Before the pin, so a disarm pins nothing (ADR-140 (#5047) D9).
		bindReviewObligation(cfg, logSink, checkpoint, supplementalExemptions)
		// #4079: pin every recovery point under refs/fishhawk/checkpoints/ and
		// NAME it in the reason, so the pull_request_failed audit row says where
		// the work is. The ErrPushFailed arm's held commit is pinned here; the
		// base-fetch arm (CommitAndPush snapshotted the edits as a stash-shaped
		// commit, then the base fetch or checkout failed) pins that snapshot
		// commit and, for a decomposition child
		// with a verified tree, arms a push-kind checkpoint from a commit of that
		// tree. Both are silent on every other error, so those reasons are
		// byte-identical.
		armedRef := pinPushFailureCheckpoint(ctx, cfg, logSink, checkpoint, repoDir)
		baseFetchArmedRef, stashRef := maybeArmBaseFetchFailureCheckpoint(ctx, cfg, logSink, checkpoint, supportsPushResume, err, repoDir, branch, verifiedTreeSHA, commitMessage, agentPRTitle, agentPRBody)
		// This arm serves decomposition children only, whose set is always empty, so
		// it can never disarm the commit it just pinned.
		if errors.Is(err, gitops.ErrBaseFetchFailed) {
			bindReviewObligation(cfg, logSink, checkpoint, supplementalExemptions)
		}
		if baseFetchArmedRef != "" {
			armedRef = baseFetchArmedRef
		}
		// #4337: a fix-up pass whose CommitAndPush created its local commit and
		// THEN failed (the incident: the pushed-tree re-verify, category B)
		// leaves that commit unreachable. Pin it and name it LAST in the reason:
		// upload.TruncateReason keeps head+tail, so a trailing clause survives an
		// over-long verify-output reason. Skipped when a #3621 checkpoint above
		// already pinned the commit. With nothing pinned the reason is
		// byte-identical.
		strandedClause := ""
		if isFixup && armedRef == "" {
			strandedClause = pinStrandedFixupCommit(ctx, cfg, logSink, repoDir, fixupBaseTipSHA)
		}
		return fmt.Errorf("commit+push: %w%s%s", err, checkpointFailureSuffix(armedRef, stashRef), strandedClause)
	}
	// #3400: the commit now exists, so this is the ONE point where the
	// approval-condition responses the pre-pack peek captured from the
	// PROPOSED message can honestly be reported as committed.
	logApprovalConditionResponsesCommitted(cfg, commitMessage, cap.HeadSHA, logSink)
	if len(cap.ScopeDrift) > 0 {
		driftJSON, _ := json.Marshal(cap.ScopeDrift)
		_, _ = fmt.Fprintf(logSink,
			`{"event":"scope_drift","run_id":%q,"stage_id":%q,"undeclared":%s}`+"\n",
			cfg.runID, cfg.stageID, driftJSON)
		// Defensive build-artifact WARN (#980): a drift path that looks like
		// a compiled binary (the agent's accidental `go build` output) gets
		// its own advisory event so the operator can spot it before staging
		// drift by hand. Log-only — the post-commit ErrCommitOutOfScope
		// assertion and the #818 created-out-of-scope gate are the
		// enforcement layers.
		for _, dp := range cap.ScopeDrift {
			if hit, size := isBinaryArtifactDrift(repoDir, dp); hit {
				_, _ = fmt.Fprintf(logSink,
					`{"event":"scope_drift_binary_artifact","run_id":%q,"stage_id":%q,"path":%q,"size_bytes":%d}`+"\n",
					cfg.runID, cfg.stageID, dp, size)
			}
		}
	}
	// Drift cleanup (#943): partition the scope drift against the pre-agent
	// dirty snapshot. Paths NOT dirty before the agent ran are
	// agent-introduced — revert them (tracked and untracked alike) so they
	// don't accumulate across loop runs. Paths dirty pre-agent are
	// operator-owned — preserve them across the restore defer above. Runs on
	// every CommitAndPush success including the NoChanges-with-drift return
	// (which never creates the branch but still reports ScopeDrift). All
	// best-effort and log-only, matching the restore discipline: a cleanup
	// failure never overrides the push's primary outcome. Skipped entirely
	// when the pre-agent snapshot failed (preAgentDirtyCaptured false) —
	// with no trustworthy baseline, never revert blind. A pre-agent-dirty
	// path that also carries agent edits is preserved whole (never destroy
	// operator work) — separating intra-file edits is out of scope.
	if preAgentDirtyCaptured && len(cap.ScopeDrift) > 0 {
		preDirty := make(map[string]bool, len(preAgentDirty))
		for _, dp := range preAgentDirty {
			preDirty[dp] = true
		}
		var agentDrift []string
		for _, dp := range cap.ScopeDrift {
			if preDirty[dp] {
				preservedDrift = append(preservedDrift, dp)
			} else {
				agentDrift = append(agentDrift, dp)
			}
		}
		if len(agentDrift) > 0 {
			agentDriftJSON, _ := json.Marshal(agentDrift)
			if cerr := cleanDriftPaths(ctx, repoDir, agentDrift); cerr != nil {
				_, _ = fmt.Fprintf(logSink,
					`{"event":"drift_clean_failed","run_id":%q,"stage_id":%q,"paths":%s,"detail":%q}`+"\n",
					cfg.runID, cfg.stageID, agentDriftJSON, cerr.Error())
			} else {
				_, _ = fmt.Fprintf(logSink,
					`{"event":"drift_cleaned","run_id":%q,"stage_id":%q,"paths":%s}`+"\n",
					cfg.runID, cfg.stageID, agentDriftJSON)
			}
		}
		if len(preservedDrift) > 0 {
			preservedJSON, _ := json.Marshal(preservedDrift)
			_, _ = fmt.Fprintf(logSink,
				`{"event":"drift_preserved","run_id":%q,"stage_id":%q,"paths":%s}`+"\n",
				cfg.runID, cfg.stageID, preservedJSON)
		}
	}
	if cap.NoChanges {
		_, _ = fmt.Fprintf(logSink,
			`{"event":"implement_no_changes","run_id":%q,"stage_id":%q,"base_sha":%q}`+"\n",
			cfg.runID, cfg.stageID, cap.BaseSHA,
		)
		// Fix-up no-changes (#856): a fix-up re-dispatch (push_fixup gate) that
		// produces no changes must NOT `return nil` — the trace handler left the
		// fix-up stage in `running`, so without an authoritative report the stage
		// hangs in running until the SLA watchdog reaps it, stranding the review
		// stage in pending. Report a dedicated "fixup_no_changes" outcome so the
		// backend drives the fix-up stage terminal and re-parks the review gate,
		// mirroring the fixup_pushed path minus the (absent) new commit. No
		// HeadSHA — no commit landed; branch + base_sha pin the unchanged tip. A
		// report error is category-C (network) and is surfaced so the failure
		// path reports it.
		if isFixup {
			// #2884 control 1a: a fix-up that reports no changes must not have
			// left its work stranded. Fail CLOSED (category C, retryable) when
			// the pre-push snapshot was unavailable — without a baseline the
			// runner cannot prove the work landed.
			// A commit the agent made itself is work too: a pass that may not be
			// pushed keeps it instead of reporting no changes.
			if pushNotCleared != "" {
				if clause := pinStrandedFixupCommit(ctx, cfg, logSink, repoDir, cfg.fixupCheckoutTipSHA); clause != "" {
					return fmt.Errorf("%w: %s%s", gitops.ErrPushNotCleared, pushNotCleared, clause)
				}
			}
			if fixupSnapshotErr != nil {
				return fmt.Errorf("%w: fix-up pre-push snapshot unavailable, cannot prove work landed: %v",
					gitops.ErrVerifyInfraFailure, fixupSnapshotErr)
			}
			reasons, foreignStash, sErr := strandedFixupWork(ctx, repoDir, fixupBaseTipSHA, cfg.fixupCheckoutTipSHA, fixupPreStash, verifiedTreeSHA)
			if sErr != nil {
				// A probe failure is infrastructure (category C): re-run in place
				// rather than silently reporting success over unproven work.
				return fmt.Errorf("%w: fix-up stranded-work probe failed: %v",
					gitops.ErrVerifyInfraFailure, sErr)
			}
			// #4786: a net-new entry made in another worktree (the stash stack is
			// shared) is not this pass's work, but it is never dropped silently.
			for _, f := range foreignStash {
				anchorsJSON, _ := json.Marshal(f.Anchors)
				_, _ = fmt.Fprintf(logSink,
					`{"event":"fixup_stash_foreign_ignored","run_id":%q,"stage_id":%q,"stash_sha":%q,"parent_sha":%q,"anchors":%s}`+"\n",
					cfg.runID, cfg.stageID, f.SHA, f.Parent, anchorsJSON)
			}
			if len(reasons) > 0 {
				localHead, _ := fixupLocalHead(ctx, repoDir)
				reasonsJSON, _ := json.Marshal(reasons)
				_, _ = fmt.Fprintf(logSink,
					`{"event":"fixup_work_stranded","run_id":%q,"stage_id":%q,"branch":%q,"expected_head_sha":%q,"actual_head_sha":%q,"verified_tree_sha":%q,"reasons":%s}`+"\n",
					cfg.runID, cfg.stageID, branch, fixupBaseTipSHA, localHead, verifiedTreeSHA, reasonsJSON)
				return fmt.Errorf("%w: %s", gitops.ErrFixupWorkStranded, strings.Join(reasons, "; "))
			}
			_, _ = fmt.Fprintf(logSink,
				`{"event":"implement_fixup_no_changes","run_id":%q,"stage_id":%q,"branch":%q,"base_sha":%q}`+"\n",
				cfg.runID, cfg.stageID, branch, cap.BaseSHA,
			)
			if _, err := client.ShipPullRequest(ctx, upload.ShipPullRequestArgs{
				RunID:             cfg.runID,
				StageID:           cfg.stageID,
				PrivateKey:        issued.PrivateKey,
				Outcome:           "fixup_no_changes",
				Branch:            branch,
				BaseSHA:           cap.BaseSHA,
				FilesChangedCount: 0,
			}); err != nil {
				return fmt.Errorf("report fix-up no-changes: %w", err)
			}
			_, _ = fmt.Fprintf(logSink,
				`{"event":"implement_fixup_no_changes_reported","run_id":%q,"stage_id":%q,"branch":%q,"base_sha":%q}`+"\n",
				cfg.runID, cfg.stageID, branch, cap.BaseSHA,
			)
			return nil
		}
		// Decomposed-child no-changes (#1036): the push_to_shared_branch trace
		// gate (#771) left this child stage in `running`, deferring its
		// terminal transition to a child-push report a bare return would never
		// send — the stage hangs until the SLA watchdog reaps it. Report the
		// existing `failed` outcome (category C, retryable) so the backend
		// terminalizes the stage, mirroring the standalone no_diff_captured
		// semantics (#691/#692) with no new backend surface. With the
		// pre-invoke shared-branch checkout in place a genuine no-changes
		// child is overwhelmingly a planning/decomposition error; category C
		// keeps it operator-retryable rather than dooming the fan-out parent
		// on an un-redrivable B.
		if isDecomposed {
			_, _ = fmt.Fprintf(logSink,
				`{"event":"implement_child_no_changes","run_id":%q,"stage_id":%q,"shared_branch":%q,"base_sha":%q,"slice_index":%d}`+"\n",
				cfg.runID, cfg.stageID, branch, cap.BaseSHA, runSliceIndex,
			)
			// Propagate a report failure (#1791, proposal c): a bare `return nil`
			// after the in-band 'failed' report exits 0, so if that report is itself
			// rejected (e.g. 413 body_too_large) the detached reaper backstop —
			// which engages only on a NON-zero exit — never fires and the stage is
			// re-stranded 'running'. Returning the report result makes run() set
			// res.OK=false and exit exitFailure on a rejected report (engaging the
			// reaper), while a landed report returns nil and keeps exit 0 (the
			// backend already terminalized).
			return reportPullRequestFailure(ctx, cfg, logSink, client, issued, "C",
				childNoChangesReason(runSliceIndex), nil)
		}
		// Held no-changes (#5535, W4): the trace 202 reported this standalone
		// stage held `running` for its push report, so a bare return would
		// leave it running. Return the sentinel instead: run()'s push-failure
		// arm sends the single failed C report, keeps the verify pin and exits
		// non-zero.
		if traceHeldForPush {
			return fmt.Errorf("%w (base %s)", errImplementNoChangesHeld, cap.BaseSHA)
		}
		// Non-fix-up no-changes against a backend that did not report the stage
		// held (an older backend, or one that advanced the no-diff stage at
		// trace time): no PR to open; no artifact to ship. The stage still
		// counts as succeeded — the agent decided no edits were needed.
		// Reviewer will see the empty trace + this log.
		return nil
	}

	// Fix-up pass (#762): the commit is now on the existing PR branch and
	// pushed, so the open PR's head has advanced. Don't open a new PR (one
	// already exists for this head→base) and don't ship a pull_request
	// artifact. Instead REPORT push success to the backend (#794): the trace
	// handler left this fix-up stage in `running` (push_fixup gate), so THIS
	// report is the authoritative driver of the stage's terminal transition —
	// without it the stage would hang in running until the SLA watchdog reaps
	// it, and a commit/push/compile-gate failure (reported via
	// reportPullRequestFailure above → #788 recovery) could never be
	// distinguished from a still-pending push. The "fixup_pushed" outcome
	// carries only branch/head_sha/base_sha + the diff size; the backend
	// writes a fixup_pushed audit entry (no PR artifact) and drives the
	// running → terminal transition the advisory implement re-review keys off.
	// A report error is category-C (network) and is surfaced so the failure
	// path reports it.
	if isFixup {
		// #2884 control 1b: prove the push landed on the branch before reporting
		// fixup_pushed. Reuse the SAME remote URL VALUE CommitAndPush pushed to
		// (the forge-derived remoteURL computed above, E45.80 / #3613) rather
		// than recomputing it, so no new forge assumption is introduced and no
		// second expression can drift from the one that pushed.
		// A mismatch is category B (ErrFixupPushNotLanded); an unreadable tip is
		// category C (ErrVerifyInfraFailure). Either way, no fixup_pushed report
		// is sent, so the re-review is never certified against a head that is not
		// on the branch.
		fixupRemoteURL := remoteURL
		if err := verifyFixupPushLanded(ctx, repoDir, fixupRemoteURL, branch, token, cap.HeadSHA); err != nil {
			if errors.Is(err, gitops.ErrFixupPushNotLanded) {
				tip, _ := fixupRemoteBranchTip(ctx, repoDir, fixupRemoteURL, branch, token)
				_, _ = fmt.Fprintf(logSink,
					`{"event":"fixup_push_not_landed","run_id":%q,"stage_id":%q,"branch":%q,"expected_head_sha":%q,"actual_head_sha":%q}`+"\n",
					cfg.runID, cfg.stageID, branch, cap.HeadSHA, tip)
			}
			return err
		}
		_, _ = fmt.Fprintf(logSink,
			`{"event":"implement_fixup_pushed","run_id":%q,"stage_id":%q,"branch":%q,"head_sha":%q,"verified_tree_sha":%q,"tree_sha":%q}`+"\n",
			cfg.runID, cfg.stageID, branch, cap.HeadSHA, verifiedTreeSHA, cap.TreeSHA,
		)
		filesChanged := 0
		if d, err := (&gitdiff.Runner{}).Run(ctx, baseRef, repoDir); err == nil {
			filesChanged = len(d.ChangedFiles)
		} else {
			// Informational only: files_changed_count is not load-bearing for
			// the stage transition. Log rather than silently discard.
			_, _ = fmt.Fprintf(logSink,
				`{"event":"fixup_push_files_changed_unavailable","run_id":%q,"stage_id":%q,"detail":%q}`+"\n",
				cfg.runID, cfg.stageID, err.Error())
		}
		fixupArgs := upload.ShipPullRequestArgs{
			RunID:             cfg.runID,
			StageID:           cfg.stageID,
			PrivateKey:        issued.PrivateKey,
			Outcome:           "fixup_pushed",
			Branch:            branch,
			HeadSHA:           cap.HeadSHA,
			BaseSHA:           cap.BaseSHA,
			FilesChangedCount: filesChanged,
			ApplyPath:         applyPath,
		}
		// #5825: only a backend that advertised the capability decodes the
		// key; without it the report stays byte-identical to today.
		if cfg.backendSupportsPatchCoverage {
			fixupArgs.PatchCoverageOutcome = patchCoverage.wireOutcome()
		}
		if _, err := client.ShipPullRequest(ctx, fixupArgs); err != nil {
			return fmt.Errorf("report fix-up push: %w", err)
		}
		_, _ = fmt.Fprintf(logSink,
			`{"event":"implement_fixup_push_reported","run_id":%q,"stage_id":%q,"branch":%q,"head_sha":%q}`+"\n",
			cfg.runID, cfg.stageID, branch, cap.HeadSHA,
		)
		return nil
	}

	// Scope-completeness park (#1231, second shortfall class added by #2501,
	// third by #2548): the missing-declared-scope-file gate, the
	// binding-assertion gate, OR — on a decomposed child — the build-required
	// drift gate was this implement stage's SOLE committed-tree failure, so
	// CommitAndPush pushed the gate-verified commit to the run branch (for a
	// child: its own sole-writer slice branch) but surfaced the shortfall
	// instead of failing category-B. Report the park to the backend INSTEAD of
	// opening a PR — the backend records the held-commit payload, transitions
	// the implement stage to awaiting_scope_decision (a parked judgment, not a
	// category-B failure), and surfaces an in-band operator decision. The held
	// commit (cap.HeadSHA on `branch`) survives the runner exit so an exempt
	// resolution opens the PR from this exact head with no agent re-run
	// (ADR-035 sole-writer) — except for the build-required class, which is
	// exempt-INELIGIBLE (its committed tree is red by construction) and whose
	// preserved commit is instead the slice work `fail` no longer discards. A
	// report error is category-C (network) and is surfaced like the OpenPR/ship
	// errors so the failure path reports it.
	//
	// ORDERING IS LOAD-BEARING (#2548): this block runs BEFORE the
	// decomposed-child early return below. Pre-#2548 the isDecomposed block came
	// first, so a child's shortfall would be swallowed and reported as a plain
	// successful "pushed" — the stage would go terminal-succeeded with a red
	// held tree and no park at all.
	if len(cap.ScopeShortfall) > 0 || len(cap.AssertionShortfall) > 0 || len(cap.BuildRequiredShortfall) > 0 {
		missingJSON, _ := json.Marshal(cap.ScopeShortfall)
		unsatisfiedJSON, _ := json.Marshal(cap.AssertionShortfall)
		buildRequiredJSON, _ := json.Marshal(cap.BuildRequiredShortfall)
		_, _ = fmt.Fprintf(logSink,
			`{"event":"scope_completeness_parked","run_id":%q,"stage_id":%q,"branch":%q,"head_sha":%q,"base_sha":%q,"verified_tree_sha":%q,"tree_sha":%q,"missing_paths":%s,"unsatisfied_assertions":%s,"build_required_paths":%s}`+"\n",
			cfg.runID, cfg.stageID, branch, cap.HeadSHA, cap.BaseSHA, verifiedTreeSHA, cap.TreeSHA, missingJSON, unsatisfiedJSON, buildRequiredJSON)
		// ADR-140 (#5047) D9: a park can own a required review, and a backend that
		// cannot retain one would lose it behind an exempt decision. Fail instead, so
		// the retry is an ordinary agent pass. The push above already landed; nothing
		// resumes from it because this path arms no checkpoint.
		if !cfg.backendSupportsReviewObligation && len(supplementalExemptions) > 0 {
			return fmt.Errorf("report scope-completeness park: %s: backend cannot retain the %d required supplemental review path(s) at %s",
				notArmedReviewObligationBackendAbsent, len(supplementalExemptions), cap.HeadSHA)
		}
		if _, err := client.ShipPullRequest(ctx, upload.ShipPullRequestArgs{
			RunID:                 cfg.runID,
			StageID:               cfg.stageID,
			PrivateKey:            issued.PrivateKey,
			Outcome:               "scope_park",
			Branch:                branch,
			HeadSHA:               cap.HeadSHA,
			BaseSHA:               cap.BaseSHA,
			TreeSHA:               verifiedTreeSHA,
			MissingPaths:          cap.ScopeShortfall,
			UnsatisfiedAssertions: toBindingAssertionReports(cap.AssertionShortfall),
			BuildRequiredPaths:    cap.BuildRequiredShortfall,
			// #2570: persist the agent's FOOTER-FREE PR text on the park so an
			// exempt resolution opens a real pull request. Empty when the agent
			// authored no PR description, where the backend falls back to its
			// documented issue-context synthesis.
			PRTitle: agentPRTitle,
			PRBody:  agentPRBody,
			// nil against a backend without the capability, keeping those bytes.
			ReviewObligation: reviewObligationForReport(cfg, cap.HeadSHA, supplementalExemptions),
		}); err != nil {
			return fmt.Errorf("report scope-completeness park: %w", err)
		}
		_, _ = fmt.Fprintf(logSink,
			`{"event":"scope_completeness_park_reported","run_id":%q,"stage_id":%q,"branch":%q,"head_sha":%q}`+"\n",
			cfg.runID, cfg.stageID, branch, cap.HeadSHA)
		return nil
	}

	// Decomposed children only push their commit onto their own sole-writer
	// slice branch fishhawk/run-<parent>/slice-<n> (E24.1 / #1141 / ADR-041;
	// one branch per sub-plan); they never open a PR or ship a pull_request
	// artifact. Per ADR-032 (#719) the parent run opens ONE consolidated PR
	// for the whole decomposition after all children settle — so suppress
	// OpenPR + ShipPullRequest for every decomposed child. The
	// implement_child_pushed event's is_subsequent field is now always false
	// for children (each slice is cut fresh from base; fan-in is E24.2), and
	// its shared_branch field carries the per-child slice branch.
	if isDecomposed {
		_, _ = fmt.Fprintf(logSink,
			`{"event":"implement_child_pushed","run_id":%q,"stage_id":%q,"shared_branch":%q,"head_sha":%q,"is_subsequent":%t,"verified_tree_sha":%q,"tree_sha":%q}`+"\n",
			cfg.runID, cfg.stageID, branch, cap.HeadSHA, isSubsequent, verifiedTreeSHA, cap.TreeSHA,
		)

		// Report child-push SUCCESS to the backend (#771). The backend's
		// trace handler left this child stage in `running` (push_to_shared_branch
		// gate), so THIS report is the authoritative driver of the child
		// stage's terminal transition — without it the stage would hang in
		// running until the SLA watchdog reaps it, and a commit/push failure
		// (reported via reportPullRequestFailure above) could never be
		// distinguished from a still-pending push. No PR was opened, so the
		// "pushed" outcome carries branch/head_sha/base_sha + the diff size,
		// plus the agent's FOOTER-FREE PR body when it authored one (#5192):
		// the backend persists it on the child_pushed audit entry (no PR
		// artifact) and splices the slice's `## Test plan` / `## Notes` into
		// the parent's consolidated PR. agentPRBody is empty when the agent
		// wrote no handoff. Capable reports also describe that absence. No title is
		// sent — the consolidated heading uses the approved sub_plan title. A
		// report error is category-C (network) and is surfaced like the
		// success ShipPullRequest error below so the failure path reports it.
		filesChanged := childPushFilesChanged(ctx, cap.BaseSHA, baseRef, repoDir, cfg.runID, cfg.stageID, logSink)
		if err := reportChildPush(ctx, cfg, client, issued, branch, cap.HeadSHA, cap.BaseSHA, filesChanged, agentPRBody); err != nil {
			return fmt.Errorf("report child push: %w", err)
		}
		_, _ = fmt.Fprintf(logSink,
			`{"event":"implement_child_push_reported","run_id":%q,"stage_id":%q,"shared_branch":%q,"head_sha":%q}`+"\n",
			cfg.runID, cfg.stageID, branch, cap.HeadSHA,
		)
		return nil
	}

	// ARM THE PR-OPEN CHECKPOINT (#2169). Everything above this line that could
	// fail did so BEFORE the gate-verified commit reached origin (mint, commit,
	// push) or took an early return that owns its own recovery (--no-pr,
	// NoChanges, fix-up, decomposed child, scope-completeness park). From here
	// on the commit IS on the run branch, so any failure — the OpenPR below, or
	// the artifact ship after it — is resumable: a retry_stage can re-attempt
	// just the idempotent adopt-then-create OpenPR (#2167) from this exact head
	// with NO agent re-invocation. Recording the coordinates for the caller is
	// what makes the failure report carry them.
	if checkpoint != nil {
		*checkpoint = pushCheckpoint{
			branch:          branch,
			headSHA:         cap.HeadSHA,
			baseSHA:         cap.BaseSHA,
			verifiedTreeSHA: verifiedTreeSHA,
			armed:           true,
			// Name the kind where it is armed (E45.86 / #3621) rather than leaving
			// it implicit. reportPullRequestFailure emits NO resume_kind for this
			// one, so the wire bytes stay byte-identical to #2169.
			resumeKind: resumeKindPROpen,
			// Preserve the caller-set capability flag across this whole-struct
			// assignment; the pre-push arm below reads it.
			backendSupportsPushResume: supportsPushResume,
			// #2570: carry the agent's PR text so a PR-open failure's resume opens
			// a real pull request. The /tmp handoff cannot serve this: it is read
			// (and DELETED — loadAgentAuthoredPR's delete-after-read) far above,
			// before CommitAndPush ran, and on an ephemeral runner /tmp is gone by
			// the time the retry dispatches.
			prTitle: agentPRTitle,
			prBody:  agentPRBody,
		}
		// ADR-140 (#5047) D9. A disarm against an old backend leaves the report
		// carrying no coordinates, so the retry is an ordinary agent pass.
		bindReviewObligation(cfg, logSink, checkpoint, supplementalExemptions)
		_, _ = fmt.Fprintf(logSink,
			`{"event":"pr_open_checkpoint_armed","run_id":%q,"stage_id":%q,"branch":%q,"head_sha":%q,"base_sha":%q,"verified_tree_sha":%q}`+"\n",
			cfg.runID, cfg.stageID, branch, cap.HeadSHA, cap.BaseSHA, verifiedTreeSHA)
	}

	prRes, err := openChangeRequestWithReauth(ctx, cfg, logSink, token, tokenHeldSince, remintImplementToken, gitops.OpenPRArgs{
		Owner: owner,
		Repo:  repoName,
		Head:  branch,
		Base:  baseRef,
		Title: title,
		Body:  body,
	})
	if err != nil {
		return fmt.Errorf("open PR: %w", err)
	}
	// verified_tree_sha + tree_sha close the audit chain (#960): the trail
	// proves verified_tree_sha == tree_sha unconditionally — on the
	// reverify-pass path the pre-push hook rebound verified_tree_sha to the
	// re-verified pushed tree (#969); the original gate tree's provenance
	// lives in verified_tree_mismatch + pushed_tree_reverified above.
	_, _ = fmt.Fprintf(logSink,
		`{"event":"pull_request_opened","run_id":%q,"stage_id":%q,"pr_number":%d,"pr_url":%q,"head_sha":%q,"verified_tree_sha":%q,"tree_sha":%q}`+"\n",
		cfg.runID, cfg.stageID, prRes.PRNumber, prRes.PRURL, cap.HeadSHA, verifiedTreeSHA, cap.TreeSHA,
	)

	// Diff size: count files via gitdiff against the base ref.
	// Best-effort; failure here doesn't block the artifact upload.
	filesChanged := 0
	if d, err := (&gitdiff.Runner{}).Run(ctx, baseRef, repoDir); err == nil {
		filesChanged = len(d.ChangedFiles)
	}

	artifactFields := map[string]any{
		"pr_number":           prRes.PRNumber,
		"pr_url":              prRes.PRURL,
		"branch":              branch,
		"head_sha":            cap.HeadSHA,
		"base_sha":            cap.BaseSHA,
		"title":               title,
		"body":                body,
		"files_changed_count": filesChanged,
	}
	// #3012: ride the classification onto the artifact so the backend can fold
	// it into the pull_request_opened audit payload. Omitted ENTIRELY on every
	// composed ship (the #1218/#2570 omitempty discipline), so the happy path's
	// artifact bytes, content hash and signature stay byte-identical.
	if prBodyFallbackReason != prBodyReasonNone {
		artifactFields["pr_body_fallback_reason"] = string(prBodyFallbackReason)
	}
	// #3655: ship the gate-certified tree on the SUCCESS report. The backend
	// RETAINS it as a human coordinate on a review_head_mismatch row; since
	// #3665 the row's fire condition is verified_change_id below, not this tree
	// (a routine base advance changes the tree without superseding any reviewed
	// change). It is the SAME producer as the review side (the committed-tree
	// verify gate), so a normal ship compares byte-equal even though the pushed commit SHA differs
	// from the throwaway WIP SHA. On the #969 reverify-pass path the pre-push
	// hook rebound verifiedTreeSHA to the re-verified pushed tree, so this is
	// always the tree the push carries. Gated on non-empty: a no-verify stage
	// omits the key entirely, keeping its artifact bytes byte-identical.
	if verifiedTreeSHA != "" {
		artifactFields["verified_tree_sha"] = verifiedTreeSHA
	}
	// #3665: ship the PUSHED COMMIT'S CHANGE IDENTITY — a `git patch-id
	// --stable` over the diff cap.HeadSHA introduces against its OWN parent.
	// This, not verified_tree_sha, is what the backend now compares against the
	// change the implement-review round judged: a routine commit-time base
	// advance re-stages the SAME change onto a different tree, so the trees
	// differ while the change ids match and no row is recorded. It is always the
	// REAL pushed commit's id, including on the #969 reverify-pass path, so this
	// side needs none of verified_tree_sha's rebind bookkeeping. Gated on
	// non-empty, mirroring verified_tree_sha: a stage that cannot produce one
	// (root commit, git degrade) omits the key entirely, keeping that artifact's
	// bytes, content hash and idempotency key byte-identical.
	if changeID := gitPatchIDForCommit(ctx, repoDir, cap.HeadSHA); changeID != "" {
		artifactFields["verified_change_id"] = changeID
	}
	// Base-rebase re-invoke exemption delta (#1218): include the supplemental set
	// ONLY when the re-invoke produced one, so every non-re-invoke ship omits the
	// key entirely and stays byte-identical. The backend decodes it off
	// pullRequestBody.SupplementalScopeExemptions and re-emits a supplemental
	// scope_files_exempted audit row — the trace bundle that would normally carry
	// these already shipped before the re-invoke ran (#742 forward gating).
	// Marshal through scopeExemptionEvidence (NOT the tagless internal
	// scopeExemption) so the wire keys are the lowercase path/reason the backend's
	// pullRequestBody.SupplementalScopeExemptions decoder expects — the
	// cross-boundary seam pinned by the runner+backend tests.
	if len(supplementalExemptions) > 0 {
		wire := make([]scopeExemptionEvidence, 0, len(supplementalExemptions))
		for _, e := range supplementalExemptions {
			wire = append(wire, scopeExemptionEvidence(e))
		}
		artifactFields["supplemental_scope_exemptions"] = wire
	}
	// #5825: the attested patch-coverage outcome (zero value -> skipped), only
	// when the backend advertised supports_patch_coverage_outcome; /pull-request
	// decodes with DisallowUnknownFields, so an old backend never sees the key.
	if cfg.backendSupportsPatchCoverage {
		artifactFields["patch_coverage_outcome"] = patchCoverage.wireOutcome()
	}
	artifactBody, _ := json.Marshal(artifactFields)

	shipRes, err := client.ShipPullRequest(ctx, upload.ShipPullRequestArgs{
		RunID:      cfg.runID,
		StageID:    cfg.stageID,
		Body:       artifactBody,
		PrivateKey: issued.PrivateKey,
	})
	if err != nil {
		return fmt.Errorf("ship pull-request: %w", err)
	}
	_, _ = fmt.Fprintf(logSink,
		`{"event":"pull_request_uploaded","run_id":%q,"stage_id":%q,"artifact_id":%q,"content_hash":%q,"idempotent":%t}`+"\n",
		cfg.runID, cfg.stageID, shipRes.ID, shipRes.ContentHash, shipRes.Idempotent,
	)
	return nil
}

// childNoChangesReason builds the failure reason for a decomposed-child
// implement stage that produced no changes (#1258 slice C / #1279). The
// diagnostic is position-aware on the child's 0-based sub_plan slice index:
//
//   - slice 0 has no predecessor, so a no-changes child is overwhelmingly a
//     genuine no-op or a planning/decomposition error — advise reviewing the
//     sub-plan scope (preserves the #1036 framing intent).
//   - slice N>0 is a dependent slice: the merged changes of predecessor slices
//     0..N-1 are absent from this slice's isolated base, so code referencing
//     them could not compile and was correctly not written. Name the recovery:
//     consolidate the predecessor slices via fishhawk_consolidate_slices, then
//     re-drive against the integrated base.
//
// BOTH branches retain the literal `child_no_changes` token: it is load-bearing
// for audit/await keying and the #1036 terminalization mirroring.
func childNoChangesReason(sliceIndex int) string {
	if sliceIndex <= 0 {
		return "child_no_changes: decomposition child slice 0 implement stage produced no changes; " +
			"slice 0 has no predecessor slice, so a no-changes child is overwhelmingly a genuine no-op or a " +
			"planning/decomposition error — review the sub-plan scope. Stage terminalized retryable (#1036)."
	}
	return fmt.Sprintf("child_no_changes: dependent child slice %d implement stage produced no changes; "+
		"the merged changes of predecessor slices 0..%d (every slice before this one) are absent from this "+
		"slice's isolated base, so code referencing them could not compile and was correctly not written. "+
		"Recovery: re-drive this child's implement stage with fishhawk_retry_stage (category C is retryable), "+
		"then fishhawk_run_children on the parent — the wave loop integrates the predecessor slices and "+
		"re-bases this slice on the consolidated branch so it can compile. Do NOT call "+
		"fishhawk_consolidate_slices while this child is failed; it returns 409 children_failed by design. "+
		"Stage terminalized retryable (#1036).",
		sliceIndex, sliceIndex-1)
}

// reportChildPush uses the same delivery path for an ordinary child and
// a held publish. PRBody remains the legacy input if a probe fails.
func reportChildPush(ctx context.Context, cfg config, client uploadClient, issued *upload.IssuedKey, branch, head, base string, filesChanged int, body string) error {
	_, err := client.ShipPullRequest(ctx, upload.ShipPullRequestArgs{
		RunID: cfg.runID, StageID: cfg.stageID, PrivateKey: issued.PrivateKey,
		Outcome: "pushed", Branch: branch, HeadSHA: head, BaseSHA: base,
		FilesChangedCount: filesChanged, PRBody: body, ChildPR: cfg.childPR,
	})
	return err
}

// reportPullRequestFailure POSTs a failure-outcome body to
// /v0/runs/{run_id}/pull-request so the backend fails the implement stage
// its trace gate left in `running` (#742). In push_and_open_pr mode the
// /pull-request upload is the authoritative driver of the implement
// stage's terminal transition, so a commit/push/PR-open failure must be
// reported here — otherwise the gated stage hangs in `running` until the
// SLA watchdog reaps it, instead of landing `failed` (retryable for C).
//
// Category is "B" (ErrPullRequestInvalid / ErrCommitWouldNotCompile) or
// "C" (network, git, GitHub API). It returns nil when the report
// landed (or when there is nothing to report against — no signing key/client),
// and the report error otherwise. Proposal (c) of #1791: a terminal-reporter
// path that today reports 'failed' then `return nil` (exit 0) can propagate this
// error to exit non-zero, engaging the detached reaper backstop when the in-band
// report itself failed. ShipPullRequest truncates the reason to the 32*1024 body
// cap (#1791), so a normal oversized reason no longer 413s here.
//
// A checkpoint can describe an already published commit, a locally
// verified push (including a synthesized child commit), or a reverify pin.
// Only a child push checkpoint carries handoff evidence.
func reportPullRequestFailure(ctx context.Context, cfg config, logSink io.Writer, client uploadClient, issued *upload.IssuedKey, category, reason string, checkpoint *pushCheckpoint) error {
	if issued == nil || client == nil {
		return nil
	}
	args := upload.ShipPullRequestArgs{
		RunID:      cfg.runID,
		StageID:    cfg.stageID,
		PrivateKey: issued.PrivateKey,
		Outcome:    "failed",
		Category:   category,
		Reason:     reason,
	}
	if checkpoint != nil {
		args.Branch = checkpoint.branch
		args.HeadSHA = checkpoint.headSHA
		args.BaseSHA = checkpoint.baseSHA
		args.TreeSHA = checkpoint.verifiedTreeSHA
		// #2570: preserve the text for a standalone PR or a child report.
		args.PRTitle = checkpoint.prTitle
		args.PRBody = checkpoint.prBody
		if checkpoint.resumeKind == resumeKindPush {
			args.ChildPR = cfg.childPR
		}
		// E45.86 / #3621: emit resume_kind ONLY for the NEW kinds. The legacy
		// pr_open checkpoint and every pre-push failure emit NO key at all, so
		// today's report body is BYTE-IDENTICAL and an old backend's
		// DisallowUnknownFields decoder never sees an unknown field.
		// #4190 adds resumeKindReverify (a pinned verify-head commit; no
		// verified tree is set on that checkpoint).
		if checkpoint.resumeKind == resumeKindPush || checkpoint.resumeKind == resumeKindPushDiscarded ||
			checkpoint.resumeKind == resumeKindReverify {
			args.ResumeKind = checkpoint.resumeKind
		}
		// ADR-140 (#5047) D9: nil on every path without the capability and on a
		// discard, keeping those bodies byte-identical.
		args.ReviewObligation = checkpoint.reviewObligation
	}
	if _, err := client.ShipPullRequest(ctx, args); err != nil {
		_, _ = fmt.Fprintf(logSink,
			`{"event":"pull_request_failure_report_failed","run_id":%q,"stage_id":%q,"detail":%q}`+"\n",
			cfg.runID, cfg.stageID, err.Error())
		return err
	}
	_, _ = fmt.Fprintf(logSink,
		`{"event":"pull_request_failure_reported","run_id":%q,"stage_id":%q,"category":%q}`+"\n",
		cfg.runID, cfg.stageID, category)
	return nil
}

// shortID returns the first 8 characters of a UUID-shaped string,
// for use in branch names and titles. Non-UUID strings round-trip
// up to 8 chars.
func shortID(id string) string {
	if len(id) < 8 {
		return id
	}
	return id[:8]
}

// childSliceBranch is the per-child sole-writer branch name a decomposed
// child pushes onto (E24.1 / #1141 / ADR-041 point 1):
// fishhawk/run-<short-parent>/slice-<sliceIndex>. Each slice index is
// minted once by orchestrator fanout, so each child owns a distinct
// branch — replacing the pre-ADR-041 shared fishhawk/run-<parent> branch
// every sibling force-pushed onto. A fresh child cuts it from its declared
// base; a resumed or retried child whose branch already exists on the remote
// bases on, and pushes fast-forward onto, that branch's tip (#3973).
// Fan-in onto the consolidated branch is ADR-041 / E24.2, out of scope
// here.
func childSliceBranch(decomposedFromRunID string, sliceIndex int) string {
	return fmt.Sprintf("fishhawk/run-%s/slice-%d", shortID(decomposedFromRunID), sliceIndex)
}

// scopeHandoffDir is the directory the run/stage-keyed scope handoff lives in
// (#581, keyed by #1777). var (not const) so tests can redirect it to a
// t.TempDir path and avoid /tmp pollution / parallel-test races.
var scopeHandoffDir = "/tmp"

// scopeHandoffPath mirrors the PR-description handoff: the runner writes the
// implement stage's resolved scope.files here so the out-of-process CLI auto-PR
// path (cli/cmd/fishhawk/autopr.go, a separate Go module) can bound its staging
// to the same declared paths (#581). Keyed by the FULL run id + stage id (#1777)
// so parallel implement runners on one host no longer share the single fixed
// /tmp/fishhawk-scope.json — the last writer could otherwise bound another run's
// commit to the wrong scope. No legacy fixed-path fallback is needed (unlike the
// PR-description handoff): the runner writer and the CLI reader upgrade in
// lockstep within one binary set, so there is no old-writer/new-reader
// deprecation window to bridge. The CLI mirrors this EXACT format string in its
// own scopeFilePath.
func scopeHandoffPath(runID, stageID string) string {
	return filepath.Join(scopeHandoffDir, fmt.Sprintf("fishhawk-scope-%s-%s.json", runID, stageID))
}

// scopeHandoff is the JSON written to scopeHandoffPath. `files` mirrors
// the standard_v1 plan scope.files shape (path + operation) so the CLI
// and runner agree field-for-field — this is the runner↔CLI wire
// contract for #581, not a JSON Schema.
type scopeHandoff struct {
	Files []upload.ScopeFile `json:"files"`
}

// writeScopeHandoff writes the resolved scope.files to scopeHandoffPath
// for the CLI auto-PR path. Best-effort: a marshal or write failure is
// logged but never fails the stage — the CLI falls back to `git add -A`
// when the file is absent or empty.
func writeScopeHandoff(cfg config, files []upload.ScopeFile, logSink io.Writer) {
	path := scopeHandoffPath(cfg.runID, cfg.stageID)
	data, err := json.Marshal(scopeHandoff{Files: files})
	if err != nil {
		_, _ = fmt.Fprintf(logSink,
			`{"event":"scope_handoff_failed","reason":"marshal","detail":%q}`+"\n", err.Error())
		return
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		_, _ = fmt.Fprintf(logSink,
			`{"event":"scope_handoff_failed","reason":"write","detail":%q}`+"\n", err.Error())
		return
	}
	_, _ = fmt.Fprintf(logSink,
		`{"event":"scope_handoff_written","path":%q,"file_count":%d}`+"\n",
		path, len(files))
}

// syncWriter serializes concurrent Write calls to an underlying writer
// behind a mutex. The runner's structured stderr stream (logSink) has
// multiple concurrent producers during the agent invocation — the agent
// heartbeat goroutine (via inv.ProgressSink) and the mid-stage
// scope-amendment watcher (#1035) — and io.Writer carries no concurrency
// guarantee, so an unguarded pair of single-line fmt.Fprintf writes could
// interleave into a line the fishhawk-mcp relay's JSON scanner rejects.
type syncWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func newSyncWriter(w io.Writer) *syncWriter {
	return &syncWriter{w: w}
}

func (s *syncWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.Write(p)
}

// scopeAmendmentWatchInterval is how often watchScopeAmendments re-lists
// the run's scope amendments looking for a newly-pending request. A var so
// tests can shorten it. The agent's own ?wait long-poll (#1035) is what
// makes a decision reach it promptly; this interval only bounds how fast
// the in-band scope_amendment_pending SIGNAL reaches the operator.
var scopeAmendmentWatchInterval = 20 * time.Second

// watchScopeAmendments polls the run's scope amendments during the agent
// invocation and emits a single-line scope_amendment_pending JSONL event
// the first time it observes each newly-pending amendment (#1035). That
// event is the in-band signal the fishhawk_run_stage relay surfaces so an
// operator driving a second session can decide a mid-stage request via
// fishhawk_decide_scope_amendment while the agent blocks on its own ?wait
// long-poll — guaranteeing an in-window decision is HONORED rather than
// the agent having already proceeded as-denied.
//
// Best-effort and implement-only: a nil client, an empty mcpToken, or a
// non-implement stage disables it (clean no-op). Fetch errors are swallowed
// (the operator still has fishhawk_list_scope_amendments). Each amendment_id
// emits at most once. The caller cancels ctx and joins a WaitGroup to stop
// it before the post-invoke phase resumes writing to the shared sink.
func watchScopeAmendments(ctx context.Context, client uploadClient, cfg config, mcpToken, stageType string, sink io.Writer) {
	if client == nil || mcpToken == "" || stageType != "implement" {
		return
	}
	seen := make(map[string]struct{})
	ticker := time.NewTicker(scopeAmendmentWatchInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			items, err := client.FetchScopeAmendments(ctx, upload.FetchScopeAmendmentsArgs{
				RunID:    cfg.runID,
				MCPToken: cfg.freshMCPToken(ctx, mcpToken),
			})
			if err != nil {
				continue
			}
			emitPendingScopeAmendments(seen, items, cfg.runID, cfg.stageID, sink)
		}
	}
}

// emitPendingScopeAmendments writes a scope_amendment_pending JSONL line
// for each pending amendment in items not already in seen, marking it seen
// so a later poll does not re-emit it. Factored out of watchScopeAmendments
// so the literal-JSONL seam contract (#1035, #618 — the field set is
// {event, run_id, stage_id, amendment_id, paths}) and the emit-at-most-once
// behavior are unit-testable without timing. The paths array marshals to
// the same [{path, operation}, ...] shape the fishhawk-mcp relay decodes.
func emitPendingScopeAmendments(seen map[string]struct{}, items []upload.ScopeAmendment, runID, stageID string, sink io.Writer) {
	for _, a := range items {
		if a.Status != "pending" {
			continue
		}
		if _, ok := seen[a.ID]; ok {
			continue
		}
		seen[a.ID] = struct{}{}
		pathsJSON, _ := json.Marshal(a.Paths)
		_, _ = fmt.Fprintf(sink,
			`{"event":"scope_amendment_pending","run_id":%q,"stage_id":%q,"amendment_id":%q,"paths":%s}`+"\n",
			runID, stageID, a.ID, pathsJSON)
	}
}

// refreshScopeAmendments fetches the run's scope amendments with the
// retained run-bound fhm_ bearer (mcpToken, from the FetchMCPToken
// call that fed the agent's FISHHAWK_API_TOKEN env — re-minted via
// cfg.freshMCPToken when it nears expiry, #3255) and folds the
// paths of every APPROVED amendment into cfg.scopeFiles, deduped by
// path (E22.X / #961). Called after the agent invocation settles and
// BEFORE any committed-tree gate or StageScoped call reads
// cfg.scopeFiles, so the verify gates and the push see the same folded
// tree (#960 invariant) and the #818/#825 created-out-of-scope gate
// honors approved creates — and called AGAIN at every verify-fix
// iteration boundary by refoldScopeAmendmentsMidLoop (#3434), so an
// approval that landed during a fix re-invocation is folded before the
// next throwaway commit. It remains the SINGLE writer of cfg.scopeFiles.
//
// No-ops when the token is absent (fetch failed / never ran) or when
// the scope is empty — an empty scope is the `git add -A` fallback,
// which already stages everything; folding would silently NARROW the
// commit to just the amendment paths. Best-effort throughout: a fetch
// failure logs scope_amendment_refresh_failed and the original scope
// stays authoritative.
// The returned []agent.Event carries a single scope_amendments_folded
// policy_event recording EXACTLY the paths THIS CALL folded into
// cfg.scopeFiles (the approved-and-not-already-present set) — one event
// per fold, so a stage with a mid-loop re-fold carries several and the
// per-commit fold record is their union. The backend reads them
// via bundle.ExtractScopeAmendmentsFolded (which unions every such
// event, #3434) and subtracts the union from the
// review-surface scope_drift, so an approved-amendment path that landed
// in the pushed HEAD is no longer reported to the implement reviewer as
// drift-excluded (#1317). The slice is sourced ONLY from the fold (never
// from amendment intent): an approved-but-already-present or unapproved
// path is never in `added`, so an approved-but-NOT-folded path stays as
// real drift downstream. nil (no event) on the no-op guards and when
// nothing was folded — mirroring the absent scope_drift event.
//
// Separately from the fold, a successful fetch records EVERY approved row on
// cfg.approvedAmendments (#3390) — the by-value consumers after the fold
// (the verify-fix prompt, the unused-grant check) need the amendment id and
// decision_reason that cfg.scopeFiles cannot carry. The no-op guards and the
// fetch-error path leave it nil.
func refreshScopeAmendments(ctx context.Context, client uploadClient, cfg *config, mcpToken string, logSink io.Writer) []agent.Event {
	if client == nil || mcpToken == "" || len(cfg.scopeFiles) == 0 {
		return nil
	}
	items, err := client.FetchScopeAmendments(ctx, upload.FetchScopeAmendmentsArgs{
		RunID:    cfg.runID,
		MCPToken: cfg.freshMCPToken(ctx, mcpToken),
	})
	if err != nil {
		_, _ = fmt.Fprintf(logSink,
			`{"event":"scope_amendment_refresh_failed","run_id":%q,"stage_id":%q,"detail":%q}`+"\n",
			cfg.runID, cfg.stageID, err.Error())
		return nil
	}
	existing := make(map[string]struct{}, len(cfg.scopeFiles))
	for _, f := range cfg.scopeFiles {
		existing[f.Path] = struct{}{}
	}
	// Record EVERY approved row — not just the ones that fold a new path —
	// on cfg.approvedAmendments (#3390). An approved row whose paths were
	// already in scope (a retry_stage after a late approval) is still a grant
	// IN FORCE for this pass, and the by-value consumers downstream (the
	// verify-fix prompt, the unused-grant check) need the id/decision_reason
	// that cfg.scopeFiles cannot carry. Set BEFORE the len(added)==0 return
	// so the record does not depend on whether this fold was a no-op.
	cfg.approvedAmendments = nil
	var added []string
	for _, a := range items {
		if a.Status != "approved" {
			continue
		}
		cfg.approvedAmendments = append(cfg.approvedAmendments, a)
		for _, p := range a.Paths {
			if p.Path == "" {
				continue
			}
			if _, ok := existing[p.Path]; ok {
				continue
			}
			existing[p.Path] = struct{}{}
			cfg.scopeFiles = append(cfg.scopeFiles, upload.ScopeFile(p))
			added = append(added, p.Path)
		}
	}
	if len(added) == 0 {
		return nil
	}
	addedJSON, _ := json.Marshal(added)
	_, _ = fmt.Fprintf(logSink,
		`{"event":"scope_amendments_folded","run_id":%q,"stage_id":%q,"added":%s}`+"\n",
		cfg.runID, cfg.stageID, addedJSON)
	// Mirror the scope_drift policy_event shape (computeAndEmitDiff) so the
	// folded set rides into BOTH bundle variants (PackBytes / redactEvents)
	// alongside the pre-fold scope_drift snapshot.
	return []agent.Event{{
		Kind: "policy_event",
		Payload: agent.MakePayload(map[string]any{
			"check": "scope_amendments_folded",
			"added": added,
		}),
	}}
}

// undecidedScopeAmendmentsForStage returns the amendments in items that are
// still `pending` AND belong to stageID — the rows whose wait-poll window
// expired with no operator decision (#2601). A pending row belonging to an
// EARLIER stage of the same run must never influence this stage, which is why
// the StageID equality is part of the predicate and not merely documented.
//
// An empty stageID returns nothing: a row whose StageID is also empty would
// otherwise match by accident and mis-attribute another stage's undecided
// request to this one.
func undecidedScopeAmendmentsForStage(items []upload.ScopeAmendment, stageID string) []upload.ScopeAmendment {
	if stageID == "" {
		return nil
	}
	var out []upload.ScopeAmendment
	for _, a := range items {
		if a.Status != "pending" {
			continue
		}
		if a.StageID != stageID {
			continue
		}
		out = append(out, a)
	}
	return out
}

// detectUndecidedScopeAmendments reports the scope amendments this implement
// stage filed that are STILL `pending` at agent exit — the operator never
// answered and the agent's ~15-minute wait-poll window expired undecided
// (#2601). Returns the undecided rows plus a single scope_amendment_undecided
// policy_event for the trace bundle, and writes one JSONL line to logSink so
// the fishhawk-mcp run_stage relay can surface it in-band to a driving session.
//
// ORDERING (load-bearing): the caller MUST invoke this AFTER
// refreshScopeAmendments has folded approved amendments for this pass. The
// amendment status transition is monotonic — `pending` becomes `approved` or
// `denied` and there is no un-approve verb — so a row this fetch reports
// `pending` cannot have been `approved` at the earlier fold fetch, and an
// amendment folded into THIS stage can therefore never be counted undecided.
// Detecting first would leave exactly that window open: an approval landing
// between the two fetches would be folded into this very stage while the
// undecided flag stayed set, suppressing a fix loop that would now succeed and
// emitting a false undecided event.
// TestRun_ScopeAmendmentApprovedInFoldWindow_NotCountedUndecided drives that
// interleaving.
//
// Its own cheap list GET rather than sharing the fold's fetch: the fold is
// res.OK-gated, and the failure path — where an undecided amendment matters
// most — is precisely where the fold does not run.
//
// Best-effort and implement-only, mirroring watchScopeAmendments: a nil client,
// an empty mcpToken, or a non-implement stage is a clean no-op, and a fetch
// error logs scope_amendment_undecided_check_failed and returns nothing
// (fail-open to today's behaviour — the stage is never failed because the check
// could not run).
func detectUndecidedScopeAmendments(ctx context.Context, client uploadClient, cfg config, mcpToken, stageType string, logSink io.Writer) ([]upload.ScopeAmendment, []agent.Event) {
	if client == nil || mcpToken == "" || stageType != "implement" {
		return nil, nil
	}
	items, err := client.FetchScopeAmendments(ctx, upload.FetchScopeAmendmentsArgs{
		RunID:    cfg.runID,
		MCPToken: cfg.freshMCPToken(ctx, mcpToken),
	})
	if err != nil {
		_, _ = fmt.Fprintf(logSink,
			`{"event":"scope_amendment_undecided_check_failed","run_id":%q,"stage_id":%q,"detail":%q}`+"\n",
			cfg.runID, cfg.stageID, err.Error())
		return nil, nil
	}
	undecided := undecidedScopeAmendmentsForStage(items, cfg.stageID)
	if len(undecided) == 0 {
		return nil, nil
	}
	// The literal field set {event, run_id, stage_id, amendments:[{amendment_id,
	// paths}]} is the runner->fishhawk-mcp seam contract, pinned on BOTH ends per
	// the #618 rule: TestEmitUndecidedScopeAmendments_SeamContract here and
	// TestRunStageEventMessage_ScopeAmendmentUndecided in
	// backend/internal/mcpserver. The two modules have no dependency edge in
	// either direction, so a field-name drift on one side breaks one of the pair.
	rows := make([]map[string]any, 0, len(undecided))
	for _, a := range undecided {
		rows = append(rows, map[string]any{
			"amendment_id": a.ID,
			"paths":        a.Paths,
		})
	}
	rowsJSON, _ := json.Marshal(rows)
	_, _ = fmt.Fprintf(logSink,
		`{"event":"scope_amendment_undecided","run_id":%q,"stage_id":%q,"amendments":%s}`+"\n",
		cfg.runID, cfg.stageID, rowsJSON)
	// Mirror the scope_drift / scope_amendments_folded policy_event shape so the
	// record rides into BOTH bundle variants (PackBytes / redactEvents).
	return undecided, []agent.Event{{
		Kind: "policy_event",
		Payload: agent.MakePayload(map[string]any{
			"check":      "scope_amendment_undecided",
			"amendments": rows,
		}),
	}}
}

// undecidedAmendmentRecovery is the single source of the recovery verbs the
// undecided-amendment failure text names, keyed on the failure category the
// stage was demoted to (#5403). whilePending is the clause for the request
// while it is still `pending` (decide it, then recover); afterLapse is the
// clause for once the request has lapsed (#4127).
//
// Category B (a red committed tree — the common case) is recovered with
// fishhawk_resume_run: fishhawk_retry_stage refuses every category-B stage
// (422 retry_not_applicable), so naming it would send the operator into a
// refusal. A resume folds an APPROVED amendment automatically — a top-level
// resume inherits it onto the recovery run's implement stage (#1770) and a
// decomposition child is re-driven in place on the same implement stage — so
// add_scope_files need name only paths the operator did not approve. A request
// left pending is not inherited by a recovery run, and on an in-place re-drive
// it stays pending and withholds the verify-fix reinvoke again, so the text
// says to decide first. Any other category (A/C) is retried in place with
// fishhawk_retry_stage, which folds an approval into the retried stage's
// effective scope.
func undecidedAmendmentRecovery(failureCategory string) (whilePending, afterLapse string) {
	if failureCategory == "B" {
		return "decide it with fishhawk_decide_scope_amendment, then fishhawk_resume_run on this run " +
				"(for a decomposition child, on the child's own run id) — a stage retry is refused for every " +
				"category-B failure (422 retry_not_applicable). An APPROVED amendment is folded automatically on " +
				"resume: a top-level resume inherits it onto the recovery run's implement stage (#1770), and a " +
				"decomposition child is re-driven in place on the same implement stage, so add_scope_files need " +
				"name only paths you did not approve. Decide before resuming: a request left pending is not " +
				"inherited by a recovery run, and on an in-place re-drive it stays pending and withholds the " +
				"verify-fix reinvoke again",
			"fishhawk_resume_run add_scope_files naming the paths above, on which the agent may re-request them"
	}
	return "decide it with fishhawk_decide_scope_amendment, then fishhawk_retry_stage — an approval folds the " +
			"requested paths into the retried stage's effective scope",
		"fishhawk_retry_stage, on which the agent may re-request them"
}

// annotateUndecidedAmendmentFailure appends the undecided-amendment recovery
// path to a verify-gate demote reason (#2601). The bare committed-tree verify
// failure reads as "the agent wrote broken code", when in fact the stage was
// blocked on an operator who never answered — so the message names the
// amendment id(s) and requested path(s), states that the request was never
// DECIDED (not denied), and gives the recovery QUALIFIED by the #4127 lapse
// rule: the request stays `pending` (a failed stage or failed run stays
// recoverable), so it is decidable; once the stage succeeds, is cancelled or
// superseded, or the run succeeds or is cancelled, the request LAPSES (a later
// decide is refused 409 amendment_lapsed). The recovery verbs are keyed on
// failureCategory — the category the stage was demoted to — and both the
// pending and the lapse clauses come from undecidedAmendmentRecovery, so a
// category-B failure is never told to fishhawk_retry_stage, which refuses it
// (#5403).
//
// Pure and reason-preserving: the captured verify output stays the prefix, so
// nothing an operator or reviewer reads today is lost.
func annotateUndecidedAmendmentFailure(reason string, undecided []upload.ScopeAmendment, failureCategory string) string {
	if len(undecided) == 0 {
		return reason
	}
	whilePending, afterLapse := undecidedAmendmentRecovery(failureCategory)
	parts := make([]string, 0, len(undecided))
	for _, a := range undecided {
		paths := make([]string, 0, len(a.Paths))
		for _, p := range a.Paths {
			if p.Path == "" {
				continue
			}
			if p.Operation != "" {
				paths = append(paths, fmt.Sprintf("%s (%s)", p.Path, p.Operation))
			} else {
				paths = append(paths, p.Path)
			}
		}
		if len(paths) == 0 {
			parts = append(parts, a.ID)
			continue
		}
		parts = append(parts, fmt.Sprintf("%s requesting %s", a.ID, strings.Join(paths, ", ")))
	}
	return fmt.Sprintf("%s\n\nThis stage filed a mid-stage scope amendment that was never DECIDED (not denied — the "+
		"operator's decision window expired undecided): %s. The verify-fix reinvoke was withheld because a fix the "+
		"agent cannot make without an un-amended path cannot converge. The request stays `pending` — a failed stage or "+
		"failed run stays recoverable — so the decision is landable: %s. "+
		"A stage that succeeds, is cancelled or superseded, or a run that succeeds or is cancelled, LAPSES the "+
		"request (#4127): it can no longer be approved (a later decide is refused 409 amendment_lapsed), so recover "+
		"then with %s.",
		reason, strings.Join(parts, "; "), whilePending, afterLapse)
}

// scopePaths extracts the repo-relative path list from the resolved
// scope.files, dropping entries with an empty path. Used to bound both
// the policy diff staging and the implement commit.
// missingScopeFilesMessage builds the category-B recovery message for the
// pre-push scope-completeness (shortfall) gate (#1151), annotating each missing
// declared path with its declared operation (create/modify/delete) from
// scopeFiles. declaredCount/committedCount render the precise "declared N scope
// file(s), committed M" preamble from real data (the MissingScopeFiles committed
// return), not a recomputation. `missing` is the UNEXEMPTED remainder (the
// validated #1153 self-exemptions already subtracted); `exempted` names the
// declared paths the agent self-exempted, appended as context so the message
// distinguishes a dropped edit from a deliberately-justified no-op. The recovery
// guidance: justify the file in-band via the scope self-exempt sidecar if it
// correctly needs no change, replan to drop it, or fishhawk_resume_run.
func missingScopeFilesMessage(scopeFiles []upload.ScopeFile, missing, exempted []string, declaredCount, committedCount int) string {
	op := make(map[string]string, len(scopeFiles))
	for _, f := range scopeFiles {
		op[f.Path] = f.Operation
	}
	annotated := make([]string, 0, len(missing))
	for _, m := range missing {
		if o := op[m]; o != "" {
			annotated = append(annotated, fmt.Sprintf("%s (%s)", m, o))
		} else {
			annotated = append(annotated, m)
		}
	}
	exemptNote := ""
	if len(exempted) > 0 {
		exemptNote = fmt.Sprintf(" (%d declared path(s) were self-exempted in-band and are not counted here: %s)",
			len(exempted), strings.Join(exempted, ", "))
	}
	return fmt.Sprintf("declared %d scope file(s), committed %d; missing: %s%s. "+
		"The implement commit did not touch every concrete file the approved plan declared in scope.files — "+
		"a declared edit was dropped (the subset-PR class). If a missing file correctly needs no change, justify it "+
		"in-band via the scope self-exempt sidecar (#1153); otherwise replan to drop the intentionally-unchanged "+
		"file, or recover with fishhawk_resume_run.",
		declaredCount, committedCount, strings.Join(annotated, ", "), exemptNote)
}

// scopeJustificationDir is the directory the run/stage-keyed scope self-exempt
// sidecar lives in (#1153). var (not const) so tests can redirect it to a
// t.TempDir, avoiding /tmp pollution / parallel-test races — the same seam
// pattern as pullRequestDescriptionPath.
var scopeJustificationDir = "/tmp"

// scopeJustificationPath mirrors prompt.ScopeJustificationPath in the backend:
// the run/stage-keyed path the implement agent writes its scope self-exempt
// sidecar to and the runner reads it from (#1153). The format string is
// hardcoded in both independent modules by design — the same coordination as
// pullRequestDescriptionPath/PullRequestDescriptionPath. The FULL run + stage
// ids key the path so a leftover sidecar from another run/stage can never
// collide (the first of three freshness defenses; the others are the embedded-
// id validation in loadScopeExemptions and the pre-invoke sweep in run()).
func scopeJustificationPath(runID, stageID string) string {
	return filepath.Join(scopeJustificationDir, fmt.Sprintf("fishhawk-scope-justifications-%s-%s.json", runID, stageID))
}

// scopeExemption is one validated scope self-exemption (#1153): a declared
// scope.files path the agent deliberately left unchanged plus its reason.
type scopeExemption struct {
	Path   string
	Reason string
}

// sweepStaleScopeJustification deletes any leftover scope self-exempt sidecar
// at this run/stage's keyed path before the agent is invoked (#1153) — the
// pre-invoke freshness defense that stops a same-keyed leftover from a prior
// retry of THIS run/stage bleeding a stale exemption into a fresh attempt.
// Best-effort: a not-exist (the common case) is silent; a leftover that was
// actually removed emits scope_justification_swept.
func sweepStaleScopeJustification(cfg config, logSink io.Writer) {
	path := scopeJustificationPath(cfg.runID, cfg.stageID)
	if rerr := os.Remove(path); rerr == nil {
		_, _ = fmt.Fprintf(logSink,
			`{"event":"scope_justification_swept","run_id":%q,"stage_id":%q,"path":%q}`+"\n",
			cfg.runID, cfg.stageID, path)
	}
}

// loadScopeExemptions reads + validates the agent's scope self-exempt sidecar
// (#1153) fail-closed. An absent (or unreadable) sidecar returns nil — the
// normal strict path, no log. On a present sidecar it deletes the file on EVERY
// return path (consumed/malformed/stale all clean up, so an invalid sidecar is
// never left behind to bleed into a later read — binding condition 4), and:
//   - fails closed (nil) on malformed JSON, logging scope_justification_invalid;
//   - fails closed (nil) when the embedded run_id/stage_id do not match cfg,
//     logging scope_justification_stale (a leftover from another run/stage);
//   - drops any entry whose path is not a CONCRETE declared scope.files path
//     (trailing-slash directory entries and unknown paths excluded) or whose
//     reason is empty/whitespace, logging scope_justification_entry_ignored.
//
// Over the ceiling (E64.12 / #3106) it fails closed (nil), logging
// scope_justification_oversize and removing the file by hand (this return
// precedes the deferred removal below). DIAGNOSIS: an oversize read is already a
// non-ErrNotExist read error the fail-closed return below covers; the named
// event tells an operator an oversize sidecar from a malformed one.
//
// `declared` is the declared scope.files path set (scopePaths(cfg.scopeFiles)).
// Returns the surviving validated entries.
func loadScopeExemptions(cfg config, declared []string, logSink io.Writer) []scopeExemption {
	path := scopeJustificationPath(cfg.runID, cfg.stageID)
	raw, err := readSidecarBounded(path)
	if err != nil {
		if errors.Is(err, errSidecarTooLarge) {
			// Over the ceiling (E64.12 / #3106): fail closed AND remove, checking
			// the removal result (#3106 fix-up). A readable-but-unremovable file —
			// a parent directory that denies write, a filesystem error — would
			// otherwise survive silently and be re-read by a later pass, so a failed
			// removal gets its own scope_justification_unremovable line BESIDE the
			// oversize line: a path we could not read and could not remove are two
			// distinct facts an operator needs both of. Fail-closed return unchanged.
			rmErr := os.Remove(path)
			_, _ = fmt.Fprintf(logSink,
				`{"event":"scope_justification_oversize","run_id":%q,"stage_id":%q,"path":%q,"limit_bytes":%d}`+"\n",
				cfg.runID, cfg.stageID, path, maxSidecarBytes)
			if rmErr != nil {
				_, _ = fmt.Fprintf(logSink,
					`{"event":"scope_justification_unremovable","run_id":%q,"stage_id":%q,"path":%q,"error":%q}`+"\n",
					cfg.runID, cfg.stageID, path, rmErr.Error())
			}
			return nil
		}
		// Absent sidecar is the common no-op (strict gate, no exemptions); any
		// other read error is fail-closed too. Only an existing file's content
		// can exempt anything, so no log on the not-exist path.
		return nil
	}
	// A present sidecar is consumed regardless of outcome: remove it on every
	// return path so a malformed/stale/parsed sidecar is never left behind.
	defer func() { _ = os.Remove(path) }()

	var doc struct {
		RunID      string `json:"run_id"`
		StageID    string `json:"stage_id"`
		Exemptions []struct {
			Path   string `json:"path"`
			Reason string `json:"reason"`
		} `json:"exemptions"`
	}
	if json.Unmarshal(raw, &doc) != nil {
		_, _ = fmt.Fprintf(logSink,
			`{"event":"scope_justification_invalid","run_id":%q,"stage_id":%q,"path":%q}`+"\n",
			cfg.runID, cfg.stageID, path)
		return nil
	}
	if doc.RunID != cfg.runID || doc.StageID != cfg.stageID {
		_, _ = fmt.Fprintf(logSink,
			`{"event":"scope_justification_stale","run_id":%q,"stage_id":%q,"sidecar_run_id":%q,"sidecar_stage_id":%q}`+"\n",
			cfg.runID, cfg.stageID, doc.RunID, doc.StageID)
		return nil
	}
	concrete := make(map[string]bool, len(declared))
	for _, d := range declared {
		if d == "" || strings.HasSuffix(d, "/") {
			continue // directory entries are not concrete declared paths
		}
		concrete[d] = true
	}
	var out []scopeExemption
	for _, e := range doc.Exemptions {
		if !concrete[e.Path] {
			_, _ = fmt.Fprintf(logSink,
				`{"event":"scope_justification_entry_ignored","run_id":%q,"stage_id":%q,"path":%q,"reason":"not a concrete declared scope.files path"}`+"\n",
				cfg.runID, cfg.stageID, e.Path)
			continue
		}
		if strings.TrimSpace(e.Reason) == "" {
			_, _ = fmt.Fprintf(logSink,
				`{"event":"scope_justification_entry_ignored","run_id":%q,"stage_id":%q,"path":%q,"reason":"empty justification reason"}`+"\n",
				cfg.runID, cfg.stageID, e.Path)
			continue
		}
		out = append(out, scopeExemption{Path: e.Path, Reason: e.Reason})
	}
	return out
}

// partitionExemptedMissing splits the scope-completeness gate's `missing`
// declared-path set into the subset covered by validated self-exemptions
// (#1153) and the unexempted remainder. Only paths that are actually missing
// AND exempted land in `exempted`; the remainder still fails the gate.
// Order-preserving over `missing`. With no exemptions every missing path
// remains, keeping the strict gate byte-identical.
func partitionExemptedMissing(missing []string, exemptions []scopeExemption) (exempted, remaining []string) {
	if len(exemptions) == 0 {
		return nil, missing
	}
	ex := make(map[string]bool, len(exemptions))
	for _, e := range exemptions {
		ex[e.Path] = true
	}
	for _, m := range missing {
		if ex[m] {
			exempted = append(exempted, m)
		} else {
			remaining = append(remaining, m)
		}
	}
	return exempted, remaining
}

// toScopeExemptions maps the prompt-response wire type (upload.ScopeExemption)
// to the runner's internal scopeExemption (#1229). The operator's
// exempt_scope_files exemptions arrive on the implement prompt rather than the
// agent's #1153 sidecar; this is the single conversion at the fetch site. nil
// in (no exemptions delivered) returns nil — the strict gate default.
func toScopeExemptions(in []upload.ScopeExemption) []scopeExemption {
	if len(in) == 0 {
		return nil
	}
	out := make([]scopeExemption, 0, len(in))
	for _, e := range in {
		out = append(out, scopeExemption{Path: e.Path, Reason: e.Reason})
	}
	return out
}

// mergeExemptions unions two scope-exemption sets by Path (#1229),
// deduplicating so the agent's self-exemptions (#1153) and the operator's
// exempt_scope_files exemptions both subtract from the #1151 shortfall without
// double-counting. The first occurrence of a path wins (`a` before `b`), which
// only affects the surfaced reason — partitionExemptedMissing keys on Path
// alone. Order-preserving: all of `a`, then `b`'s new paths. Returns nil when
// both are empty so the strict gate stays byte-identical.
func mergeExemptions(a, b []scopeExemption) []scopeExemption {
	if len(a) == 0 && len(b) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(a)+len(b))
	out := make([]scopeExemption, 0, len(a)+len(b))
	for _, e := range a {
		if seen[e.Path] {
			continue
		}
		seen[e.Path] = true
		out = append(out, e)
	}
	for _, e := range b {
		if seen[e.Path] {
			continue
		}
		seen[e.Path] = true
		out = append(out, e)
	}
	return out
}

// diffExemptions returns the entries in `honored` (keyed by Path) absent from
// `alreadySealed` — the base-rebase re-invoke exemption delta (#1218): what the
// final scope-completeness gate honored that the trace bundle's already-sealed
// scope_files_exempted event did NOT carry. The bundle ships at push time under
// #742 forward gating, BEFORE the re-invoke reloads the re-invoked agent's fresh
// sidecar, so this delta is the set the audit/review never saw. Order-preserving
// over `honored`; returns nil when `honored` is a subset of `alreadySealed` (no
// new exemption — the common base-rebase case), keeping the non-re-invoke ship
// byte-identical.
func diffExemptions(honored, alreadySealed []scopeExemption) []scopeExemption {
	if len(honored) == 0 {
		return nil
	}
	sealed := make(map[string]bool, len(alreadySealed))
	for _, e := range alreadySealed {
		sealed[e.Path] = true
	}
	var out []scopeExemption
	for _, e := range honored {
		if sealed[e.Path] {
			continue
		}
		out = append(out, e)
	}
	return out
}

// scopeFilesExemptedEvent builds the scope_files_exempted trace event (#1153)
// composeGateEvidence folds into gate_evidence and the audit surfaces. Emitted
// EXACTLY ONCE in run() before composeGateEvidence; the gate site never
// re-emits (binding condition 1).
func scopeFilesExemptedEvent(cfg config, exemptions []scopeExemption) agent.Event {
	// Reuse the gate_evidence wire type so the composeGateEvidence fold
	// (Exemptions []scopeExemptionEvidence) decodes the event byte-for-byte.
	out := make([]scopeExemptionEvidence, 0, len(exemptions))
	for _, e := range exemptions {
		out = append(out, scopeExemptionEvidence(e))
	}
	return agent.Event{
		Kind: "scope_files_exempted",
		Payload: agent.MakePayload(map[string]any{
			"run_id":     cfg.runID,
			"stage_id":   cfg.stageID,
			"exemptions": out,
		}),
	}
}

// fixupSelfReportDir is the directory the run/stage-keyed fix-up self-report
// sidecar lives in (#1210). var (not const) so tests can redirect it to a
// t.TempDir, avoiding /tmp pollution / parallel-test races — the same seam
// pattern as scopeJustificationDir.
var fixupSelfReportDir = "/tmp"

// fixupSelfReportPath mirrors prompt.FixupSelfReportPath in the backend: the
// run/stage-keyed path the fix-up agent writes its claimed verify outcome to
// and the runner reads it from (#1210). The format string is hardcoded in both
// independent modules by design — the same coordination as
// scopeJustificationPath / ScopeJustificationPath. The FULL run + stage ids key
// the path so a leftover sidecar from another run/stage can never collide (the
// first of three freshness defenses; the others are the embedded-id validation
// in loadFixupSelfReport and the pre-invoke sweep in run()).
func fixupSelfReportPath(runID, stageID string) string {
	return filepath.Join(fixupSelfReportDir, fmt.Sprintf("fishhawk-fixup-selfreport-%s-%s.json", runID, stageID))
}

// fixupSelfReport is the agent's structured self-report of its claimed verify
// outcome on a fix-up pass (#1210). The json tags match the sidecar shape the
// backend's writeFixupSelfReport instructs the agent to write: RunID/StageID
// are the embedded freshness ids validated against cfg, VerifyStatus is the
// claimed committed-tree verify verdict ("passed" | "failed").
type fixupSelfReport struct {
	RunID        string `json:"run_id"`
	StageID      string `json:"stage_id"`
	VerifyStatus string `json:"verify_status"`
	// Obligations is the OPTIONAL per-obligation report array (#2737): one
	// entry per routed REPORTING obligation the fix-up prompt named by id.
	Obligations []fixupObligationReport `json:"obligations"`
	// Counterfactuals is the OPTIONAL counterfactual report array (#3042): one
	// entry per control the pass added or tightened and then counterfactually
	// tested (delete the control, re-run the guarding test, restore).
	Counterfactuals []fixupCounterfactualReport `json:"counterfactuals"`
}

// fixupCounterfactualReport is one agent entry in the sidecar's
// `counterfactuals` array (#3042): the declared-scope path of the control, the
// outcome the agent claims it observed, whether it restored the control, and
// the required narrative of what it mutated and saw.
//
// Restored is a *bool, NOT a bool, and that is load-bearing: a plain bool
// decodes an OMITTED `restored` key to false and RETAINS the entry, rendering
// `restored:false` — indistinguishable from an agent that ran the mutation and
// honestly reported it did not restore the control. The pointer keeps
// absent/false distinguishable so validateFixupCounterfactuals can DROP the
// absent case (missing_restored) while RETAINING the honest false.
//
// There is deliberately NO Kind member (#3107): the counterfactual `kind`
// (production | test) is RUNNER-DERIVED from ControlPath by
// classifyCounterfactualControlKind, never declared by the agent. That is what
// makes the field trustworthy rather than a self-assessment — an agent that
// writes `"kind":"test"` into the sidecar cannot influence the derived value,
// because encoding/json ignores an object key with no corresponding struct field.
type fixupCounterfactualReport struct {
	ControlPath string `json:"control_path"`
	Observed    string `json:"observed"`
	Restored    *bool  `json:"restored"`
	Record      string `json:"record"`
}

// fixupObligationReport is one agent entry in the sidecar's `obligations`
// array (#2737): the obligation id, the claimed status (`met` | `declined`),
// the attestation text for a `met`, and the reason for a `declined`.
type fixupObligationReport struct {
	ID     string `json:"id"`
	Status string `json:"status"`
	Record string `json:"record"`
	Reason string `json:"reason"`
}

// fixupSelfReportResult is the validated content of a fix-up self-report
// sidecar (#1210 + #2737): the claimed committed-tree verify status (empty when
// absent/invalid, exactly as before) and the per-obligation reports that
// survived fail-closed validation, already reduced to the transmissible
// {id, status} shape.
type fixupSelfReportResult struct {
	verifyStatus    string
	obligations     []fixupReportingObligationEvidence
	counterfactuals []fixupCounterfactualEvidence
}

// maxFixupObligationIDDigits bounds the numeric suffix a valid obligation id may
// carry. Detect never mints more than a handful of ids per pass, so four digits
// is far above any real set while keeping the accepted id space finite.
const maxFixupObligationIDDigits = 4

// validFixupObligationID reports whether id is EXACTLY the `ob-N` shape
// backend/internal/fixupobligation mints (N a positive decimal integer, no
// leading zero, at most maxFixupObligationIDDigits digits).
//
// The id is AGENT-authored — it is read out of the sidecar the fix-up agent
// writes — and it is the one obligation field that must still cross the upload
// boundary, because the backend's join has nothing to key on without it. So it
// is constrained to a closed, non-content-bearing shape rather than merely
// checked non-empty: an unconstrained id string would reinstate exactly the
// free-text egress channel the record/reason fields were removed to close.
// An id outside the shape can match no declared obligation anyway, so dropping
// it costs nothing and leaves its obligation undelivered — the safe direction.
func validFixupObligationID(id string) bool {
	const prefix = "ob-"
	if !strings.HasPrefix(id, prefix) {
		return false
	}
	digits := id[len(prefix):]
	if len(digits) == 0 || len(digits) > maxFixupObligationIDDigits || digits[0] == '0' {
		return false
	}
	for i := 0; i < len(digits); i++ {
		if digits[i] < '0' || digits[i] > '9' {
			return false
		}
	}
	return true
}

// safeFixupObligationStatus returns status when it is one of the two literals
// the sidecar may carry and "<invalid>" otherwise, so a drop log never echoes an
// arbitrary agent-authored string back into the runner log.
func safeFixupObligationStatus(status string) string {
	if status == "met" || status == "declined" {
		return status
	}
	return "<invalid>"
}

// safeFixupObligationID returns id when it is a valid `ob-N` and "<invalid>"
// otherwise, for the same reason as safeFixupObligationStatus.
func safeFixupObligationID(id string) string {
	if validFixupObligationID(id) {
		return id
	}
	return "<invalid>"
}

// validateFixupObligationReports applies the fail-closed PER-ENTRY rules to the
// sidecar's `obligations` array (#2737). An entry is DROPPED — with a named log
// event carrying the id and the reason — when its id is not the exact `ob-N`
// shape, its status is not exactly `met` or `declined`, its status is `met`
// with an empty/whitespace `record`, or its status is `declined` with an
// empty/whitespace `reason`.
//
// Dropping is the SAFE direction: a dropped `met` leaves its obligation
// undelivered and the backend's advisory signal fires. The complementary
// direction — admitting a malformed `met` — would falsely satisfy an obligation
// and silence the very signal this exists to raise.
//
// The agent's `record`/`reason` TEXT is required but NOT retained (#2737
// security fix-up). The fix-up agent runs arbitrary repository commands, so it
// controls every byte of that text; carrying it over the trace bundle into the
// reviewer's prompt would be an egress path for repository content that never
// appears in the committed diff, and no amount of flattening or quarantining at
// the render site changes WHAT it can carry — only how much authority it has.
// So the text is validated here, on the runner, and discarded: what crosses the
// upload boundary is the shape-constrained id and the status literal, which is
// everything the backend's join needs and nothing an agent can smuggle content
// through.
//
// These rules NEVER widen the existing whole-sidecar rules: malformed JSON, a
// run/stage id mismatch, and an unknown verify_status keep today's exact
// behavior and logs, and are handled by the caller before this runs.
func validateFixupObligationReports(cfg config, in []fixupObligationReport, logSink io.Writer) []fixupReportingObligationEvidence {
	var out []fixupReportingObligationEvidence
	for _, e := range in {
		drop := func(reason string) {
			_, _ = fmt.Fprintf(logSink,
				`{"event":"fixup_obligation_report_dropped","run_id":%q,"stage_id":%q,"obligation_id":%q,"status":%q,"reason":%q}`+"\n",
				cfg.runID, cfg.stageID,
				safeFixupObligationID(e.ID), safeFixupObligationStatus(e.Status), reason)
		}
		if !validFixupObligationID(e.ID) {
			drop("invalid_id")
			continue
		}
		switch e.Status {
		case "met":
			if strings.TrimSpace(e.Record) == "" {
				drop("met_without_record")
				continue
			}
		case "declined":
			if strings.TrimSpace(e.Reason) == "" {
				drop("declined_without_reason")
				continue
			}
		default:
			drop("unknown_status")
			continue
		}
		// Only the join key and the status literal are retained; the
		// agent-authored text is deliberately dropped on the floor here.
		out = append(out, fixupReportingObligationEvidence{ID: e.ID, Status: e.Status})
	}
	return out
}

// counterfactualKindProduction / counterfactualKindTest are the two literals the
// runner-DERIVED counterfactual `kind` may carry (#3107).
const (
	counterfactualKindProduction = "production"
	counterfactualKindTest       = "test"
)

// classifyCounterfactualControlKind derives, from a scope-member control path,
// whether the control it names is a TEST-side guard (counterfactualKindTest) or a
// PRODUCTION-side control (counterfactualKindProduction) (#3107). The reviewer
// uses it to tell an EXPECTED green — a test-side guard, where deleting an
// assertion cannot redden the test that holds it — from an ANOMALOUS green on a
// production control that is not pinned.
//
// A path classifies `test` ONLY when its BASE NAME matches the closed, documented
// set of unambiguous test-file shapes: `*_test.go` (Go), and
// `*.test.ts` / `*.test.tsx` / `*.spec.ts` / `*.spec.tsx` (the vitest naming this
// repo's frontend uses, e.g. frontend/src/App.test.tsx). EVERYTHING else is
// `production`.
//
// This is a cheap first cut that covers the observed case and is deliberately NOT
// airtight: a test helper living in a NON-test file (e.g. runner/internal/agent/fakes.go)
// classifies `production`. The fail-safe direction is over-reporting — a
// production control misclassified `test` would tell the reviewer a real green is
// EXPECTED and SUPPRESS a genuine defect signal, whereas a test-side control
// misclassified `production` merely draws the concern we already get today. So
// when unsure, classify `production`.
//
// The match is on the base name (filepath.Base), not the whole path, so a
// directory literally named `foo_test.go/` cannot flip a production file. Nothing
// is lowercased: the repo's paths are case-exact and a case-insensitive match
// would widen the `test` class — the unsafe direction.
func classifyCounterfactualControlKind(path string) string {
	base := filepath.Base(path)
	switch {
	case strings.HasSuffix(base, "_test.go"),
		strings.HasSuffix(base, ".test.ts"),
		strings.HasSuffix(base, ".test.tsx"),
		strings.HasSuffix(base, ".spec.ts"),
		strings.HasSuffix(base, ".spec.tsx"):
		return counterfactualKindTest
	default:
		return counterfactualKindProduction
	}
}

// maxFixupCounterfactuals bounds the retained counterfactual set (#3042). A
// fix-up pass adds a handful of controls at most, so twenty is far above any
// real set while keeping a pathological sidecar from growing the reviewer
// prompt without bound. Entries past the cap are DROPPED with a named log
// reason, never silently absorbed.
const maxFixupCounterfactuals = 20

// safeFixupCounterfactualObserved returns observed when it is one of the three
// literals the sidecar may carry and "<invalid>" otherwise, so a drop log never
// echoes an arbitrary agent-authored string back into the runner log — the same
// reason safeFixupObligationStatus exists.
func safeFixupCounterfactualObserved(observed string) string {
	switch observed {
	case "red", "green", "not_run":
		return observed
	}
	return "<invalid>"
}

// safeFixupCounterfactualPath returns path when it is a member of the declared
// scope set and "<not-in-scope>" otherwise. The path is AGENT-authored, so an
// unconstrained echo into the runner log would be the same free-text channel
// the record text is discarded to close; a member of the declared set names
// nothing the operator did not already declare.
func safeFixupCounterfactualPath(path string, scope map[string]struct{}) string {
	if _, ok := scope[path]; ok {
		return path
	}
	return "<not-in-scope>"
}

// validateFixupCounterfactuals applies the fail-closed PER-ENTRY rules to the
// sidecar's `counterfactuals` array (#3042). An entry is DROPPED — with a named
// fixup_counterfactual_dropped log event carrying only sanitized values — when:
//
//   - control_path is not a member of the stage's declared scope.files set
//     (path_not_in_scope): the path is the only agent-authored string that
//     crosses the upload boundary, so it is constrained to a set the operator
//     already declared rather than merely checked non-empty;
//   - observed is not exactly one of red | green | not_run (unknown_observed);
//   - restored is ABSENT (missing_restored): an omitted key would decode to
//     false and render as an honest "did not restore" claim, which is a
//     DIFFERENT statement from "said nothing" — see fixupCounterfactualReport;
//   - record is empty/whitespace (missing_record): the narrative is required
//     because it forces the agent to have actually run the mutation.
//
// Entries beyond maxFixupCounterfactuals are dropped as over_cap. That check is
// deliberately the FIRST rule in the loop, ahead of the per-entry validity
// rules: once the cap's worth of entries has been retained NOTHING further can
// be retained, so the cap IS the reason the entry is dropped and diagnosing its
// (irrelevant) malformation instead would misattribute the drop. Ordering the
// cap first also makes the drop tally deterministic — every entry the loop sees
// after `out` fills logs exactly `over_cap` — which is what lets the cap test
// assert an exact over_cap COUNT rather than mere presence.
//
// The `record` TEXT is required but NOT retained, verbatim to #2737's
// rationale: the fix-up agent runs arbitrary repository commands, so it
// controls every byte of that text, and carrying it over the trace bundle into
// the reviewer's prompt would be an egress path for repository content that
// never appears in the committed diff. What crosses the boundary is the
// scope-member path, the RUNNER-DERIVED kind, the closed observed enum, and the
// restored bool.
//
// The retained `kind` (production | test) is DERIVED here from the scope-member
// path — AFTER the scope check — by classifyCounterfactualControlKind, and is
// NEVER read from the sidecar (#3107): the decode struct carries no Kind member,
// so no new agent-controlled string crosses the upload boundary. This
// derived-not-declared property is the security-relevant half.
//
// Dropping is the SAFE direction: a dropped entry simply is not shown to the
// reviewer, whereas admitting a malformed one would present an unvalidated
// claim under the same framing as a validated one.
//
// These rules NEVER widen the existing whole-sidecar rules: malformed JSON, a
// run/stage id mismatch, and an unknown verify_status keep today's exact
// behavior and logs, and are handled by the caller before this runs.
func validateFixupCounterfactuals(cfg config, in []fixupCounterfactualReport, scope []string, logSink io.Writer) []fixupCounterfactualEvidence {
	scopeSet := make(map[string]struct{}, len(scope))
	for _, p := range scope {
		scopeSet[p] = struct{}{}
	}
	var out []fixupCounterfactualEvidence
	for _, e := range in {
		drop := func(reason string) {
			_, _ = fmt.Fprintf(logSink,
				`{"event":"fixup_counterfactual_dropped","run_id":%q,"stage_id":%q,"control_path":%q,"observed":%q,"reason":%q}`+"\n",
				cfg.runID, cfg.stageID,
				safeFixupCounterfactualPath(e.ControlPath, scopeSet),
				safeFixupCounterfactualObserved(e.Observed), reason)
		}
		if len(out) >= maxFixupCounterfactuals {
			drop("over_cap")
			continue
		}
		if _, ok := scopeSet[e.ControlPath]; !ok {
			drop("path_not_in_scope")
			continue
		}
		switch e.Observed {
		case "red", "green", "not_run":
		default:
			drop("unknown_observed")
			continue
		}
		if e.Restored == nil {
			drop("missing_restored")
			continue
		}
		if strings.TrimSpace(e.Record) == "" {
			drop("missing_record")
			continue
		}
		// Only the scope-member path, the RUNNER-DERIVED kind, the observed
		// literal and the restored bool are retained; the agent-authored record
		// text is deliberately dropped on the floor here. Kind is derived from
		// the control path AFTER the scope-membership check above, so it is only
		// ever computed from a path the operator already declared, and it is
		// derived — never read from the sidecar (#3107): fixupCounterfactualReport
		// carries no Kind member, so an agent-supplied `kind` key is ignored by
		// encoding/json exactly as any other unknown key is. This single shared
		// append site is reached by BOTH channels (loadFixupSelfReport and
		// loadCounterfactualReport), so both get the field with no fork.
		out = append(out, fixupCounterfactualEvidence{
			ControlPath: e.ControlPath,
			Kind:        classifyCounterfactualControlKind(e.ControlPath),
			Observed:    e.Observed,
			Restored:    *e.Restored,
		})
	}
	return out
}

// sweepStaleFixupSelfReport deletes any leftover fix-up self-report sidecar at
// this run/stage's keyed path before the agent is invoked (#1210) — the
// pre-invoke freshness defense mirroring sweepStaleScopeJustification. Best-
// effort: a not-exist (the common case, including every non-fix-up implement
// stage) is silent; a leftover actually removed emits fixup_selfreport_swept.
func sweepStaleFixupSelfReport(cfg config, logSink io.Writer) {
	path := fixupSelfReportPath(cfg.runID, cfg.stageID)
	if rerr := os.Remove(path); rerr == nil {
		_, _ = fmt.Fprintf(logSink,
			`{"event":"fixup_selfreport_swept","run_id":%q,"stage_id":%q,"path":%q}`+"\n",
			cfg.runID, cfg.stageID, path)
	}
}

// loadFixupSelfReport reads + validates the agent's fix-up self-report sidecar
// (#1210) fail-closed, mirroring loadScopeExemptions byte-for-byte in shape. An
// absent (or unreadable) sidecar returns "" — the common no-op, no log. On a
// present sidecar it deletes the file on EVERY return path (consumed/malformed/
// stale all clean up, so an invalid sidecar is never left behind to bleed into a
// later read), and:
//   - fails closed (zero result) when the sidecar exceeds maxSidecarBytes
//     (E64.12 / #3106), logging fixup_selfreport_oversize and REMOVING the file
//     by hand — this loader returns on the read-error path BEFORE its deferred
//     removal is installed, so the oversize branch must write the removal out
//     itself to satisfy the sidecar-removed requirement. The removal is the one
//     thing this branch buys beyond diagnosis: the fail-closed return is already
//     there (an oversize read is a non-ErrNotExist error), so a deleted
//     event-name assertion would go red while a deleted removal would leave the
//     file on disk;
//   - fails closed ("") on malformed JSON, logging fixup_selfreport_invalid;
//   - fails closed ("") when the embedded run_id/stage_id do not match cfg,
//     logging fixup_selfreport_stale (a leftover from another run/stage);
//   - fails closed ("") when verify_status is not in {"passed","failed"}
//     (including absent/empty), logging fixup_selfreport_status_ignored.
//
// Since #2737 it ALSO parses the optional `obligations` array and validates it
// fail-closed PER ENTRY (validateFixupObligationReports). The whole-sidecar
// rules above are unchanged and still dominate: malformed JSON or a stale
// run/stage id discards the ENTIRE sidecar including its obligation reports, so
// a foreign run's reports can never satisfy this stage's obligations. An
// unknown verify_status is the one non-fatal case — it zeroes the claim exactly
// as before while the obligation reports are still parsed, because the two
// signals are independent and a bad verify claim should not erase an honest
// obligation record.
//
// Returns the validated claimed verify status ("passed" | "failed", or "") plus
// the surviving obligation reports.
func loadFixupSelfReport(cfg config, scope []string, logSink io.Writer) fixupSelfReportResult {
	path := fixupSelfReportPath(cfg.runID, cfg.stageID)
	raw, err := readSidecarBounded(path)
	if err != nil {
		if errors.Is(err, errSidecarTooLarge) {
			// Over the ceiling (E64.12 / #3106): log the named diagnostic AND
			// remove the sidecar by hand — this return is reached BEFORE the
			// deferred removal below is installed, so an oversize file would
			// otherwise survive on disk. The removal result is CHECKED (#3106
			// fix-up): a readable-but-unremovable file would otherwise survive
			// silently and be re-read by a later pass, so a failed removal gets its
			// own fixup_selfreport_unremovable line BESIDE the oversize line — a
			// path we could not read and could not remove are two distinct facts.
			// The fail-closed zero result is unchanged.
			rmErr := os.Remove(path)
			_, _ = fmt.Fprintf(logSink,
				`{"event":"fixup_selfreport_oversize","run_id":%q,"stage_id":%q,"path":%q,"limit_bytes":%d}`+"\n",
				cfg.runID, cfg.stageID, path, maxSidecarBytes)
			if rmErr != nil {
				_, _ = fmt.Fprintf(logSink,
					`{"event":"fixup_selfreport_unremovable","run_id":%q,"stage_id":%q,"path":%q,"error":%q}`+"\n",
					cfg.runID, cfg.stageID, path, rmErr.Error())
			}
			return fixupSelfReportResult{}
		}
		// Absent sidecar is the common no-op (the agent reported nothing); any
		// other read error is fail-closed too. Only an existing file's content
		// can claim anything, so no log on the not-exist path.
		return fixupSelfReportResult{}
	}
	// A present sidecar is consumed regardless of outcome: remove it on every
	// return path so a malformed/stale/parsed sidecar is never left behind.
	defer func() { _ = os.Remove(path) }()

	var doc fixupSelfReport
	if json.Unmarshal(raw, &doc) != nil {
		_, _ = fmt.Fprintf(logSink,
			`{"event":"fixup_selfreport_invalid","run_id":%q,"stage_id":%q,"path":%q}`+"\n",
			cfg.runID, cfg.stageID, path)
		return fixupSelfReportResult{}
	}
	if doc.RunID != cfg.runID || doc.StageID != cfg.stageID {
		_, _ = fmt.Fprintf(logSink,
			`{"event":"fixup_selfreport_stale","run_id":%q,"stage_id":%q,"sidecar_run_id":%q,"sidecar_stage_id":%q}`+"\n",
			cfg.runID, cfg.stageID, doc.RunID, doc.StageID)
		return fixupSelfReportResult{}
	}
	out := fixupSelfReportResult{}
	if doc.VerifyStatus != "passed" && doc.VerifyStatus != "failed" {
		_, _ = fmt.Fprintf(logSink,
			`{"event":"fixup_selfreport_status_ignored","run_id":%q,"stage_id":%q,"verify_status":%q}`+"\n",
			cfg.runID, cfg.stageID, doc.VerifyStatus)
	} else {
		out.verifyStatus = doc.VerifyStatus
	}
	out.obligations = validateFixupObligationReports(cfg, doc.Obligations, logSink)
	out.counterfactuals = validateFixupCounterfactuals(cfg, doc.Counterfactuals, scope, logSink)
	return out
}

// counterfactualReportDir is the directory the run/stage-keyed NON-fix-up
// counterfactual sidecar lives in (#2929). var (not const) so tests can
// redirect it to a t.TempDir, avoiding /tmp pollution / parallel-test races —
// the same seam pattern as scopeJustificationDir / fixupSelfReportDir.
var counterfactualReportDir = "/tmp"

// counterfactualReportPath mirrors prompt.CounterfactualReportPath in the
// backend: the run/stage-keyed path the INITIAL (non-fix-up) implement agent
// writes its counterfactual self-report to and the runner reads it from
// (#2929). The format string is hardcoded in both independent modules by
// design — the same coordination as fixupSelfReportPath / FixupSelfReportPath —
// so a ONE-SIDED edit to either copy silently disables the channel: the agent
// writes a file nobody reads, and the runner reads a path nobody writes, with
// no error on either side. It is caught by the prompt-render test (asserts the
// literal substituted path) plus the runner load tests below.
//
// The FULL run + stage ids key the path so a leftover sidecar from another
// run/stage can never collide — the first of three freshness defenses (the
// others are the embedded-id validation in loadCounterfactualReport and the
// pre-invoke sweep in run()).
func counterfactualReportPath(runID, stageID string) string {
	return filepath.Join(counterfactualReportDir, fmt.Sprintf("fishhawk-counterfactuals-%s-%s.json", runID, stageID))
}

// counterfactualReport is the agent's structured counterfactual self-report on
// the INITIAL implement pass (#2929). It deliberately REUSES
// fixupCounterfactualReport for its entries rather than declaring a parallel
// type: the per-entry rules, the *bool Restored (absent != false) and the
// validator are all shared, so the two channels can never drift into
// disagreeing about what a valid entry is.
type counterfactualReport struct {
	RunID           string                      `json:"run_id"`
	StageID         string                      `json:"stage_id"`
	Counterfactuals []fixupCounterfactualReport `json:"counterfactuals"`
}

// maxSidecarIDBytes bounds ONE agent-authored sidecar id echoed into the runner
// log. The ids are read out of a file the agent wrote, so they are unbounded
// agent-controlled text; %q escapes control characters but does NOT bound
// length, so without this an agent could push arbitrary-length text into the
// runner log through the stale-path diagnostic.
const maxSidecarIDBytes = 64

// safeSidecarID renders one agent-authored sidecar id for the stale-path log,
// bounded to maxSidecarIDBytes with a visible truncation marker. Combined with
// the %q the caller applies, the emitted value is both escaped and bounded.
func safeSidecarID(id string) string {
	if len(id) <= maxSidecarIDBytes {
		return id
	}
	return strings.ToValidUTF8(id[:maxSidecarIDBytes], "") + "…"
}

// The two counterfactual-sidecar sweep sites carry DISTINCT reasons (#2929
// fix-up). A single shared literal conflated two situations an operator reading
// the log must be able to tell apart: a leftover from a PRIOR attempt of this
// same run/stage, versus a file THIS pass's agent authored that the fix-up
// channel deliberately never reads. Both are logged under the same
// counterfactual_report_swept event, so the reason field is what discriminates.
const (
	// counterfactualSweepPreInvoke: swept before the agent was invoked, so a
	// removed file is a leftover from a prior retry of this run/stage and no
	// agent on THIS attempt authored it.
	counterfactualSweepPreInvoke = "pre_invoke_stale_leftover"
	// counterfactualSweepFixupUnread: swept at the end of a FIX-UP pass, so a
	// removed file is one THIS pass's agent wrote and the fix-up channel
	// deliberately did not read (a fix-up carries its counterfactuals in the
	// #3042 self-report sidecar instead).
	counterfactualSweepFixupUnread = "fixup_pass_authored_unread"
)

// pathExists reports whether SOMETHING sits at path, WITHOUT following a
// symlink (#2929 fix-up). os.Lstat is the deliberate choice over os.Stat: a
// dangling symlink is present agent-authored state that must be cleaned up,
// yet os.Stat (like os.ReadFile) resolves the link and reports the missing
// TARGET's ENOENT, which would read as absence.
func pathExists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// sweepStaleCounterfactualReport deletes any leftover counterfactual sidecar at
// this run/stage's keyed path (#2929), naming which of the two sweep sites it
// is via reason (see the constants above).
//
// Removal is RECURSIVE (os.RemoveAll), matching loadCounterfactualReport's
// unreadable branch: an agent can put a non-empty DIRECTORY at the sidecar
// path, which a non-recursive os.Remove can never clear. Because os.RemoveAll
// reports success for an ABSENT path, presence is decided by an os.Lstat first
// rather than by the removal's error — otherwise the common no-op would log.
//
// A cleanup that FAILS is surfaced (counterfactual_report_sweep_failed) rather
// than silently swallowed: a path that survives the sweep must never be
// reported as successfully removed.
func sweepStaleCounterfactualReport(cfg config, logSink io.Writer, reason string) {
	path := counterfactualReportPath(cfg.runID, cfg.stageID)
	if _, serr := os.Lstat(path); serr != nil {
		// Absent (the overwhelmingly common case): silent no-op. Only an
		// existing file's removal is worth a log line.
		return
	}
	if rerr := os.RemoveAll(path); rerr != nil {
		_, _ = fmt.Fprintf(logSink,
			`{"event":"counterfactual_report_sweep_failed","run_id":%q,"stage_id":%q,"path":%q,"reason":%q,"error":%q}`+"\n",
			cfg.runID, cfg.stageID, path, reason, rerr.Error())
		return
	}
	_, _ = fmt.Fprintf(logSink,
		`{"event":"counterfactual_report_swept","run_id":%q,"stage_id":%q,"path":%q,"reason":%q}`+"\n",
		cfg.runID, cfg.stageID, path, reason)
}

// emitInitialCounterfactuals IS the initial (non-fix-up) implement pass's
// counterfactual channel body, extracted out of run() so a unit test can DRIVE
// it (#2929 fix-up). run() takes (args []string, logSink io.Writer), spawns the
// agent CLI and does real git work, so the branch body was previously pinned
// only STRUCTURALLY (by parsing main.go) — which cannot tell a call that runs
// from a call sitting under dead code. With the body in a helper,
// TestEmitInitialCounterfactuals_* asserts the real thing: the event actually
// appended to res.Events, and the sidecar actually gone from disk.
//
// EVIDENCE ONLY, like its two fix-up siblings: it appends to res.Events and
// touches res.OK / res.FailureCategory / budget never.
func emitInitialCounterfactuals(cfg config, scope []string, res *agent.Result, logSink io.Writer) {
	if entries := loadCounterfactualReport(cfg, scope, logSink); len(entries) > 0 {
		res.Events = append(res.Events, fixupCounterfactualsEvent(cfg, entries))
	}
}

// sweepUnreadCounterfactualReport IS the fix-up branch's counterfactual body,
// extracted for the same reason as emitInitialCounterfactuals: a structural pin
// cannot distinguish a sweep that RUNS from one that runs and fails to remove
// the file, and "the file is gone" is precisely the property the fix-up channel
// owes. A fix-up pass carries its counterfactuals in the #3042 self-report
// sidecar, so the #2929 sidecar is never read here — only swept, under the
// fixup_pass_authored_unread reason, so an operator can tell an agent-authored
// unread file from a pre-invoke leftover.
func sweepUnreadCounterfactualReport(cfg config, logSink io.Writer) {
	sweepStaleCounterfactualReport(cfg, logSink, counterfactualSweepFixupUnread)
}

// loadCounterfactualReport reads + validates the INITIAL implement pass's
// counterfactual sidecar (#2929) fail-closed, mirroring loadFixupSelfReport's
// whole-sidecar ladder with one deliberate improvement: the read-error branch
// distinguishes ABSENT from PRESENT-BUT-UNREADABLE.
//
//   - ABSENT (os.ErrNotExist) → nil, silently. This is the common no-op: every
//     stage whose agent wrote no sidecar takes it, so it must not log.
//   - PRESENT BUT UNREADABLE (any other read error — a directory at the path, a
//     permission failure) → the path is REMOVED and counterfactual_report_
//     unreadable logged before returning nil. loadFixupSelfReport returns here
//     BEFORE its deferred removal is installed, so an unreadable sidecar
//     survives on disk contrary to its stated every-return-path cleanup
//     invariant; this loader closes that gap.
//   - OVER-CEILING (readSidecarBounded returned errSidecarTooLarge — the read
//     was refused before the bytes were materialized, E64.12 / #3106) → the
//     path is REMOVED (reusing the same checked-removal shape as the unreadable
//     branch) and counterfactual_report_oversize logged before returning nil.
//     This is DIAGNOSIS, not the control: the security property is the ceiling
//     inside readSidecarBounded, and even with no oversize branch here this
//     loader would still fail closed (an errSidecarTooLarge is a non-ErrNotExist
//     read error, so the unreadable branch below already returns nil). The named
//     event is what lets an operator tell an oversize sidecar from a malformed
//     one.
//   - MALFORMED JSON → nil + counterfactual_report_invalid.
//   - STALE (embedded run_id/stage_id not matching cfg) → nil +
//     counterfactual_report_stale, echoing the foreign ids through
//     safeSidecarID so an unbounded agent-authored string cannot flood the log.
//
// On a successfully READ sidecar the file is removed on every return path, so
// malformed / stale / consumed all clean up and nothing bleeds into a later
// read.
//
// Per-entry validation REUSES validateFixupCounterfactuals unchanged — the same
// scope-membership, closed observed enum, present-restored, non-empty-record
// and cap rules, the same fixup_counterfactual_dropped log, and the same
// discard of the agent-authored record text before the upload boundary. The
// rules are deliberately NOT forked: one validator means the two channels
// cannot drift.
func loadCounterfactualReport(cfg config, scope []string, logSink io.Writer) []fixupCounterfactualEvidence {
	path := counterfactualReportPath(cfg.runID, cfg.stageID)
	raw, err := readSidecarBounded(path)
	if err != nil {
		if errors.Is(err, errSidecarTooLarge) {
			// Over the ceiling (E64.12 / #3106): fail closed AND remove, reusing
			// the checked-removal shape the unreadable branch uses below — a path
			// we could not read and could not remove are two distinct facts, each
			// logged. DIAGNOSIS, not the control: errSidecarTooLarge is already a
			// non-ErrNotExist read error, so the unreadable branch would fail
			// closed even without this branch; the named event is what an
			// operator needs to tell an oversize sidecar from a malformed one.
			rmErr := os.RemoveAll(path)
			_, _ = fmt.Fprintf(logSink,
				`{"event":"counterfactual_report_oversize","run_id":%q,"stage_id":%q,"path":%q,"limit_bytes":%d}`+"\n",
				cfg.runID, cfg.stageID, path, maxSidecarBytes)
			if rmErr != nil {
				_, _ = fmt.Fprintf(logSink,
					`{"event":"counterfactual_report_unremovable","run_id":%q,"stage_id":%q,"path":%q,"error":%q}`+"\n",
					cfg.runID, cfg.stageID, path, rmErr.Error())
			}
			return nil
		}
		if errors.Is(err, os.ErrNotExist) && !pathExists(path) {
			// The common no-op: the agent reported nothing. No log — only an
			// existing file's content can claim anything.
			//
			// The pathExists (os.Lstat) re-check is load-bearing, NOT a
			// tautology (#2929 fix-up): os.ReadFile FOLLOWS symlinks, so a
			// DANGLING symlink at the keyed path — present agent-authored
			// state — reports ENOENT for its missing TARGET. Trusting the read
			// error alone would return here without cleanup and leave that
			// symlink on disk, bypassing the present-but-unreadable removal
			// below. os.Lstat does not follow the link, so it tells actual
			// path absence from a present-but-broken link, and the latter
			// falls through to be removed fail-closed.
			return nil
		}
		// Present but unreadable: fail closed AND remove, so a path we could
		// not read is never left behind to be retried by a later pass.
		//
		// The removal result is CHECKED, not discarded (#2929 fix-up). An agent
		// can construct a path — a non-empty directory whose parent denies
		// write — for which BOTH the read and the recursive removal fail; the
		// blocking cleanup requirement is then unmet, and reporting only
		// counterfactual_report_unreadable would let a PERSISTENT path be read
		// as successfully removed. So a failed cleanup gets its own
		// counterfactual_report_unremovable line naming the error, emitted
		// BESIDE the unreadable line rather than instead of it: the read
		// failure and the cleanup failure are two distinct facts and an
		// operator needs both.
		rmErr := os.RemoveAll(path)
		_, _ = fmt.Fprintf(logSink,
			`{"event":"counterfactual_report_unreadable","run_id":%q,"stage_id":%q,"path":%q}`+"\n",
			cfg.runID, cfg.stageID, path)
		if rmErr != nil {
			_, _ = fmt.Fprintf(logSink,
				`{"event":"counterfactual_report_unremovable","run_id":%q,"stage_id":%q,"path":%q,"error":%q}`+"\n",
				cfg.runID, cfg.stageID, path, rmErr.Error())
		}
		return nil
	}
	// A present sidecar is consumed regardless of outcome — and, as on the
	// unreadable branch above, a consumption that FAILS is surfaced rather than
	// discarded, so a file that survives is never read as removed.
	defer func() {
		if rmErr := os.Remove(path); rmErr != nil {
			_, _ = fmt.Fprintf(logSink,
				`{"event":"counterfactual_report_unremovable","run_id":%q,"stage_id":%q,"path":%q,"error":%q}`+"\n",
				cfg.runID, cfg.stageID, path, rmErr.Error())
		}
	}()

	var doc counterfactualReport
	if json.Unmarshal(raw, &doc) != nil {
		_, _ = fmt.Fprintf(logSink,
			`{"event":"counterfactual_report_invalid","run_id":%q,"stage_id":%q,"path":%q}`+"\n",
			cfg.runID, cfg.stageID, path)
		return nil
	}
	if doc.RunID != cfg.runID || doc.StageID != cfg.stageID {
		_, _ = fmt.Fprintf(logSink,
			`{"event":"counterfactual_report_stale","run_id":%q,"stage_id":%q,"sidecar_run_id":%q,"sidecar_stage_id":%q}`+"\n",
			cfg.runID, cfg.stageID, safeSidecarID(doc.RunID), safeSidecarID(doc.StageID))
		return nil
	}
	return validateFixupCounterfactuals(cfg, doc.Counterfactuals, scope, logSink)
}

// fixupCommitMessageDir is the directory the run/stage-keyed fix-up commit-
// message sidecar lives in (#1572). var (not const) so tests can redirect it to
// a t.TempDir, avoiding /tmp pollution / parallel-test races — the same seam
// pattern as fixupSelfReportDir.
var fixupCommitMessageDir = "/tmp"

// fixupCommitMessagePath mirrors prompt.FixupCommitMessagePath in the backend:
// the run/stage-keyed path a fix-up agent writes its per-pass Conventional-
// Commits commit message to and the runner reads it from (#1572). The format
// string is hardcoded in both independent modules by design — the same
// coordination as fixupSelfReportPath / FixupSelfReportPath.
func fixupCommitMessagePath(runID, stageID string) string {
	return filepath.Join(fixupCommitMessageDir, fmt.Sprintf("fishhawk-fixup-commitmsg-%s-%s.txt", runID, stageID))
}

// sweepStaleFixupCommitMessage deletes any leftover fix-up commit-message
// sidecar at this run/stage's keyed path before the agent is invoked (#1572) —
// the pre-invoke freshness defense mirroring sweepStaleFixupSelfReport. Without
// it, a pass whose agent never re-writes the file would silently reuse the
// PRIOR pass's message. Best-effort: a not-exist (the common case, including
// every non-fix-up implement stage) is silent; a leftover actually removed
// emits fixup_commitmsg_swept.
func sweepStaleFixupCommitMessage(cfg config, logSink io.Writer) {
	path := fixupCommitMessagePath(cfg.runID, cfg.stageID)
	if rerr := os.Remove(path); rerr == nil {
		_, _ = fmt.Fprintf(logSink,
			`{"event":"fixup_commitmsg_swept","run_id":%q,"stage_id":%q,"path":%q}`+"\n",
			cfg.runID, cfg.stageID, path)
	}
}

// loadFixupCommitMessage reads the agent's fix-up commit-message sidecar (#1572)
// and splits it into (subject, body). It deletes the file on EVERY return path
// (delete-after-read) so a stale sidecar can never bleed into a later pass.
// Returns ok=false when the sidecar is absent, unreadable, over the ceiling, or
// empty/whitespace-only — the fallback cases the caller resolves to a
// conventional-shaped synthetic subject. Over the ceiling (E64.12 / #3106) it
// also logs fixup_commitmsg_oversize and removes the file by hand (this return
// precedes the deferred removal below); DIAGNOSIS on top of the already-present
// fail-closed return. On success the first line is the subject (the
// Conventional-Commits header) and the remainder after it is the body.
func loadFixupCommitMessage(cfg config, logSink io.Writer) (subject, body string, ok bool) {
	path := fixupCommitMessagePath(cfg.runID, cfg.stageID)
	raw, err := readSidecarBounded(path)
	if err != nil {
		if errors.Is(err, errSidecarTooLarge) {
			// Over the ceiling (E64.12 / #3106): fail closed AND remove, checking
			// the removal result (#3106 fix-up). A readable-but-unremovable file
			// would otherwise survive silently and be re-read by a later pass, so a
			// failed removal gets its own fixup_commitmsg_unremovable line BESIDE
			// the oversize line. Fail-closed return unchanged.
			rmErr := os.Remove(path)
			_, _ = fmt.Fprintf(logSink,
				`{"event":"fixup_commitmsg_oversize","run_id":%q,"stage_id":%q,"path":%q,"limit_bytes":%d}`+"\n",
				cfg.runID, cfg.stageID, path, maxSidecarBytes)
			if rmErr != nil {
				_, _ = fmt.Fprintf(logSink,
					`{"event":"fixup_commitmsg_unremovable","run_id":%q,"stage_id":%q,"path":%q,"error":%q}`+"\n",
					cfg.runID, cfg.stageID, path, rmErr.Error())
			}
			return "", "", false
		}
		// Absent sidecar is the common no-op (the agent wrote nothing); any
		// other read error is fail-closed too. Only an existing file's content
		// can supply a message, so no log on the not-exist path.
		return "", "", false
	}
	// A present sidecar is consumed regardless of outcome: remove it on every
	// return path so a stale sidecar is never reused by a later pass.
	defer func() { _ = os.Remove(path) }()

	// parseCommitMessageSidecar (shared with the #3400 pre-pack peek, so the
	// two read one grammar): CRLF-normalize + TrimSpace, so an empty/
	// whitespace-only sidecar is treated as missing (fallback wins); first line
	// is the subject, the trimmed remainder the body.
	subject, body, ok = parseCommitMessageSidecar(raw)
	if !ok {
		_, _ = fmt.Fprintf(logSink,
			`{"event":"fixup_commitmsg_empty","run_id":%q,"stage_id":%q,"path":%q}`+"\n",
			cfg.runID, cfg.stageID, path)
		return "", "", false
	}
	return subject, body, true
}

// fixupCommitMessage resolves the commit message for a fix-up pass (#1572): the
// agent-authored per-pass message from the run/stage-keyed sidecar (consumed +
// deleted by loadFixupCommitMessage), falling back to a conventional-shaped,
// per-pass-unique `chore: fishhawk fixup stage <id> (base <sha>)` when the
// sidecar is absent/empty. baseTipSHA is the pass's base tip (HEAD before the
// fix-up commit) — its short form makes the fallback unique per pass, since each
// fix-up pass starts from a different base tip, so two passes never carry an
// identical fallback subject.
func fixupCommitMessage(cfg config, baseTipSHA string, logSink io.Writer) string {
	if subject, body, ok := loadFixupCommitMessage(cfg, logSink); ok {
		if body == "" {
			return subject
		}
		return subject + "\n\n" + body
	}
	return fmt.Sprintf("chore: fishhawk fixup stage %s (base %s)",
		shortID(cfg.stageID), shortID(baseTipSHA))
}

// implementCommitMessageDir is the directory the run/stage-keyed INITIAL-implement
// commit-message sidecar lives in (#1686). var (not const) so tests can redirect
// it to a t.TempDir, avoiding /tmp pollution / parallel-test races — the same
// seam pattern as fixupCommitMessageDir.
var implementCommitMessageDir = "/tmp"

// implementCommitMessagePath mirrors prompt.ImplementCommitMessagePath in the
// backend: the run/stage-keyed path the initial implement agent writes its clean
// Conventional-Commits commit message to and the runner reads it from (#1686).
// The format string is hardcoded in all three independent modules (backend
// prompt, runner, CLI) by design — the same coordination as fixupCommitMessagePath
// / FixupCommitMessagePath.
func implementCommitMessagePath(runID, stageID string) string {
	return filepath.Join(implementCommitMessageDir, fmt.Sprintf("fishhawk-implement-commitmsg-%s-%s.txt", runID, stageID))
}

// sweepStaleImplementCommitMessage deletes any leftover initial-implement commit-
// message sidecar at this run/stage's keyed path before the agent is invoked
// (#1686) — the pre-invoke freshness defense mirroring sweepStaleFixupCommitMessage.
// Without it, a retry whose agent never re-writes the file would silently reuse a
// PRIOR attempt's message. Best-effort: a not-exist (the common case) is silent;
// a leftover actually removed emits implement_commitmsg_swept.
func sweepStaleImplementCommitMessage(cfg config, logSink io.Writer) {
	path := implementCommitMessagePath(cfg.runID, cfg.stageID)
	if rerr := os.Remove(path); rerr == nil {
		_, _ = fmt.Fprintf(logSink,
			`{"event":"implement_commitmsg_swept","run_id":%q,"stage_id":%q,"path":%q}`+"\n",
			cfg.runID, cfg.stageID, path)
	}
}

// sweepStaleAcceptanceVerdict deletes any leftover acceptance verdict file at
// THIS run/stage's keyed path AND at the legacy fixed path before the acceptance
// agent is invoked (#1535 / #1777, extracted for testability in #1780) —
// mirroring sweepStalePullRequestDescription. captureAcceptanceVerdict reads the
// run/stage-keyed path first and falls back to the legacy fixed path, so an agent
// that produces neither structured output nor a fresh file would otherwise let a
// PRIOR run's stale verdict be shipped instead of failing acceptance_verdict_missing.
// Clearing the legacy path can delete a concurrent OLD-PROMPT run's verdict during
// the deprecation window; that failure is loud (the other run reports verdict-
// missing) and acceptable — the alternative (shipping a foreign stale verdict) is
// the bug this defends against.
//
// Returns false when a path could not be removed for a reason OTHER than not-
// exist: a stale-but-unremovable readable verdict would otherwise be read and
// shipped by captureAcceptanceVerdict. The caller fails the stage category-C on
// false (loud-over-silent, binding condition 2). A not-exist (the common case)
// is silent and never fails.
func sweepStaleAcceptanceVerdict(cfg config, logSink io.Writer) bool {
	ok := true
	for _, path := range []string{
		acceptanceVerdictPath(cfg.runID, cfg.stageID),
		legacyAcceptanceVerdictPath,
		// The keyed transcript sidecar (E72.5 / #3329) — same freshness
		// defense: a prior invocation's transcript at this run/stage key must
		// never be shipped beside a fresh verdict.
		acceptanceTranscriptPath(cfg.runID, cfg.stageID),
	} {
		rerr := os.Remove(path)
		switch {
		case rerr == nil:
			_, _ = fmt.Fprintf(logSink,
				`{"event":"acceptance_verdict_swept","run_id":%q,"stage_id":%q,"path":%q}`+"\n",
				cfg.runID, cfg.stageID, path)
		case !os.IsNotExist(rerr):
			// A stale readable verdict we cannot unlink survives to be read by
			// captureAcceptanceVerdict — fail closed before the agent spawns
			// rather than ship a foreign run's stale evidence.
			_, _ = fmt.Fprintf(logSink,
				`{"event":"runner_failed","reason":"acceptance_stale_verdict_clear","category":"C","path":%q,"detail":%q}`+"\n",
				path, rerr.Error())
			ok = false
		}
	}
	return ok
}

// sweepStalePullRequestDescription deletes any leftover PR-description handoff at
// THIS run/stage's keyed path AND at the legacy fixed path before the agent is
// invoked (#1777) — the pre-invoke freshness defense mirroring
// sweepStaleImplementCommitMessage. A stale foreign PR file must never be
// silently parsed (the exact clobber this issue fixes), so the sweep covers
// BOTH the path this run's agent may write (keyed) and the path an older
// prompt/agent may write (legacy), matching loadAgentAuthoredPR's keyed-first-
// legacy-fallback read (binding condition 2). Best-effort: a not-exist (the
// common case) is silent; a leftover actually removed emits pr_description_swept.
//
// Clearing the legacy path can delete a concurrent OLD-PROMPT run's handoff
// during the deprecation window; that failure is loud (the other run falls back
// to the generic Fishhawk template) and acceptable — the alternative (silently
// parsing a foreign run's PR text) is the bug this issue closes.
//
// Returns false when a path could not be removed for a reason OTHER than not-
// exist: loadAgentAuthoredPR reads these SAME paths after the agent runs, so a
// stale-but-unremovable readable file (e.g. a foreign legacy file in /tmp the
// runner cannot unlink) would otherwise be silently parsed into this run's PR
// title/body — the exact clobber this issue closes. The caller fails the stage
// category-C on false rather than risk that silent parse, mirroring the
// acceptance stale-verdict clear (loud-over-silent, binding condition 2). A
// not-exist (the common case) is silent and never fails.
func sweepStalePullRequestDescription(cfg config, logSink io.Writer) bool {
	ok := true
	for _, path := range []string{
		pullRequestDescriptionPath(cfg.runID, cfg.stageID),
		legacyPullRequestDescriptionPath,
	} {
		rerr := os.Remove(path)
		switch {
		case rerr == nil:
			_, _ = fmt.Fprintf(logSink,
				`{"event":"pr_description_swept","run_id":%q,"stage_id":%q,"path":%q}`+"\n",
				cfg.runID, cfg.stageID, path)
		case !os.IsNotExist(rerr):
			// A stale readable file we cannot unlink survives to be parsed by
			// loadAgentAuthoredPR — fail closed before the agent spawns rather
			// than clobber this run's PR text with a foreign handoff.
			_, _ = fmt.Fprintf(logSink,
				`{"event":"runner_failed","reason":"pr_description_stale_clear","category":"C","path":%q,"detail":%q}`+"\n",
				path, rerr.Error())
			ok = false
		}
	}
	return ok
}

// loadImplementCommitMessage reads the agent's initial-implement commit-message
// sidecar (#1686) and splits it into (subject, body). It deletes the file on
// EVERY return path (delete-after-read) so a stale sidecar can never bleed into a
// later run/stage. Returns ok=false when the sidecar is absent, unreadable, over
// the ceiling, or empty/whitespace-only — the fallback cases the caller resolves
// to today's title + "\n\n" + body. Over the ceiling (E64.12 / #3106) it also
// logs implement_commitmsg_oversize and removes the file by hand (this return
// precedes the deferred removal below); DIAGNOSIS on top of the already-present
// fail-closed return. On success the first line is the subject (the
// Conventional-Commits header) and the remainder after it is the body.
func loadImplementCommitMessage(cfg config, logSink io.Writer) (subject, body string, ok bool) {
	path := implementCommitMessagePath(cfg.runID, cfg.stageID)
	raw, err := readSidecarBounded(path)
	if err != nil {
		if errors.Is(err, errSidecarTooLarge) {
			// Over the ceiling (E64.12 / #3106): fail closed AND remove, checking
			// the removal result (#3106 fix-up). A readable-but-unremovable file
			// would otherwise survive silently and be re-read by a later pass, so a
			// failed removal gets its own implement_commitmsg_unremovable line
			// BESIDE the oversize line. Fail-closed return unchanged.
			rmErr := os.Remove(path)
			_, _ = fmt.Fprintf(logSink,
				`{"event":"implement_commitmsg_oversize","run_id":%q,"stage_id":%q,"path":%q,"limit_bytes":%d}`+"\n",
				cfg.runID, cfg.stageID, path, maxSidecarBytes)
			if rmErr != nil {
				_, _ = fmt.Fprintf(logSink,
					`{"event":"implement_commitmsg_unremovable","run_id":%q,"stage_id":%q,"path":%q,"error":%q}`+"\n",
					cfg.runID, cfg.stageID, path, rmErr.Error())
			}
			return "", "", false
		}
		// Absent sidecar is the common no-op (an older agent wrote nothing); any
		// other read error is fail-closed too. Only an existing file's content
		// can supply a message, so no log on the not-exist path.
		return "", "", false
	}
	// A present sidecar is consumed regardless of outcome: remove it on every
	// return path so a stale sidecar is never reused by a later run/stage.
	defer func() { _ = os.Remove(path) }()

	// parseCommitMessageSidecar (shared with the #3400 pre-pack peek, so the
	// two read one grammar): CRLF-normalize + TrimSpace, so an empty/
	// whitespace-only sidecar is treated as missing (fallback wins); first line
	// is the subject, the trimmed remainder the body.
	subject, body, ok = parseCommitMessageSidecar(raw)
	if !ok {
		_, _ = fmt.Fprintf(logSink,
			`{"event":"implement_commitmsg_empty","run_id":%q,"stage_id":%q,"path":%q}`+"\n",
			cfg.runID, cfg.stageID, path)
		return "", "", false
	}
	return subject, body, true
}

// implementCommitMessage resolves the commit message for the INITIAL (non-fix-up)
// implement commit (#1686): the agent-authored clean Conventional-Commits message
// from the run/stage-keyed sidecar (consumed + deleted by loadImplementCommitMessage),
// falling back to EXACTLY today's title + "\n\n" + body when the sidecar is
// absent/empty — no synthetic subject, so an older agent that writes no sidecar
// sees no behavior change. title/body are the PR title/body sourced unchanged
// from the run/stage-keyed PR-description handoff (#1777).
func implementCommitMessage(cfg config, title, body string, logSink io.Writer) string {
	msg, _ := implementCommitMessageParts(cfg, title, body, logSink)
	return msg
}

// commitMessageSource records WHERE implementCommitMessageParts got the initial-
// implement commit message (#5410). fromSidecar is true ONLY when the agent's
// commit-message sidecar (fresh, or the #2840 replay) supplied it; subject/body
// are then the parsed sidecar halves. On the title + body fallback fromSidecar is
// false and subject/body are empty, so nothing downstream can mistake the
// placeholder for agent text.
type commitMessageSource struct {
	subject, body string
	fromSidecar   bool
}

// implementCommitMessageParts is implementCommitMessage that also reports the
// message's source (#5410), so the ordinary call site can rebuild a
// non-composed PR body from the commit message the run branch actually carries.
// The resolved message is byte-identical to implementCommitMessage's.
func implementCommitMessageParts(cfg config, title, body string, logSink io.Writer) (string, commitMessageSource) {
	if subject, sidecarBody, ok := cfg.handoff.commitMessage(cfg, logSink); ok {
		// Warn-only conventional-commit header check on the sidecar subject,
		// matching the PR-title warn — advisory, never a rewrite or hard failure.
		if !conventionalCommitHeaderRe.MatchString(subject) {
			_, _ = fmt.Fprintf(logSink,
				`{"event":"implement_commitmsg_warning","run_id":%q,"stage_id":%q,"reason":%q}`+"\n",
				cfg.runID, cfg.stageID, "sidecar subject is not a conventional-commit header")
		}
		src := commitMessageSource{subject: subject, body: sidecarBody, fromSidecar: true}
		if sidecarBody == "" {
			return subject, src
		}
		return subject + "\n\n" + sidecarBody, src
	}
	return title + "\n\n" + body, commitMessageSource{}
}

// terminalVerifyOutcome returns the committed-tree verify verdict already on the
// bundle for this stage (#1210): the verify_summary.Outcome when a verify_summary
// event is present (the fix-loop's authoritative terminal outcome), else the LAST
// verify_run.Outcome (which agrees with verify_summary and is the non-superseded
// committed-tree result per the #1205 comment), else "" when no verify gate ran.
// The vocabulary is the production verify literals "passed" | "failed" | "skipped"
// emitted by runVerifyFixLoop's verify_summary and verifyRunEvent; "" and
// "skipped" are indeterminate to the divergence detector below.
func terminalVerifyOutcome(events []agent.Event) string {
	lastRun := ""
	for _, e := range events {
		switch e.Kind {
		case "verify_summary":
			var w struct {
				Outcome string `json:"outcome"`
			}
			if json.Unmarshal(e.Payload, &w) == nil && w.Outcome != "" {
				return w.Outcome
			}
		case "verify_run":
			var w struct {
				Outcome string `json:"outcome"`
			}
			if json.Unmarshal(e.Payload, &w) == nil {
				lastRun = w.Outcome
			}
		}
	}
	return lastRun
}

// fixupSelfReportDiverges is the pure advisory divergence decision (#1210):
// true iff BOTH the claimed and actual verify statuses are determinate
// ("passed" | "failed") AND they disagree. Any indeterminate side (actual ""/
// "skipped", an absent/invalid claim "") yields false — conservative, near-zero
// false positives (the indeterminate sides never fire a spurious honesty flag).
func fixupSelfReportDiverges(claimed, actual string) bool {
	determinate := func(s string) bool { return s == "passed" || s == "failed" }
	return determinate(claimed) && determinate(actual) && claimed != actual
}

// fixupSelfReportDivergenceEvent builds the advisory fixup_selfreport_divergence
// trace event (#1210) composeGateEvidence folds into gate_evidence. The payload
// carries the agent's CLAIMED verify status and the runner's ACTUAL committed-
// tree verify outcome so the implement review can arbitrate the honesty flag.
// ADVISORY ONLY: it never demotes res.OK / res.FailureCategory and never affects
// budget.
func fixupSelfReportDivergenceEvent(cfg config, claimed, actual string) agent.Event {
	return agent.Event{
		Kind: "fixup_selfreport_divergence",
		Payload: agent.MakePayload(map[string]any{
			"run_id":                cfg.runID,
			"stage_id":              cfg.stageID,
			"claimed_verify_status": claimed,
			"actual_verify_status":  actual,
		}),
	}
}

// fixupReportingObligationsEvent carries the VALIDATED per-obligation
// self-reports (#2737) into the trace bundle so composeGateEvidence folds them
// into gate_evidence for the implement review's join.
//
// Each entry is {id, status} and NOTHING else, matching the backend's
// bundle.FixupReportingObligationEvidence mirror. The agent's attestation and
// decline-reason text is validated on the runner and discarded there
// (validateFixupObligationReports) rather than transmitted: it is
// agent-controlled free text that would otherwise reach the reviewer's prompt
// without ever appearing in the committed diff.
func fixupReportingObligationsEvent(cfg config, entries []fixupReportingObligationEvidence) agent.Event {
	return agent.Event{
		Kind: "fixup_reporting_obligations",
		Payload: agent.MakePayload(map[string]any{
			"run_id":      cfg.runID,
			"stage_id":    cfg.stageID,
			"obligations": entries,
		}),
	}
}

// fixupCounterfactualsEvent carries the VALIDATED counterfactual self-reports
// (#3042) into the trace bundle so composeGateEvidence folds them into
// gate_evidence for the implement re-review's prompt.
//
// Each entry is {control_path, kind, observed, restored} and NOTHING else,
// matching the backend's bundle.FixupCounterfactualEvidence mirror. The agent's
// `record` narrative is validated on the runner and discarded there
// (validateFixupCounterfactuals) rather than transmitted: it is agent-controlled
// free text that would otherwise reach the reviewer's prompt without ever
// appearing in the committed diff. `kind` (production | test) is RUNNER-DERIVED
// from the scope-member control path (#3107), never read from the sidecar, so it
// adds no agent-controlled string to what crosses the upload boundary.
func fixupCounterfactualsEvent(cfg config, entries []fixupCounterfactualEvidence) agent.Event {
	return agent.Event{
		Kind: "fixup_counterfactuals",
		Payload: agent.MakePayload(map[string]any{
			"run_id":          cfg.runID,
			"stage_id":        cfg.stageID,
			"counterfactuals": entries,
		}),
	}
}

// toGitopsBindingAssertions converts the decoded prompt-response
// binding-assertion list into the gitops gate's input shape, keeping the
// gitops package free of the upload import (#1171).
func toGitopsBindingAssertions(assertions []upload.BindingAssertion) []gitops.BindingAssertion {
	if len(assertions) == 0 {
		return nil
	}
	out := make([]gitops.BindingAssertion, 0, len(assertions))
	for _, a := range assertions {
		out = append(out, gitops.BindingAssertion{Type: a.Type, Path: a.Path, Literal: a.Literal})
	}
	return out
}

// toBindingAssertionReports converts the gitops unsatisfied-assertion results
// into the park-report wire shape (#2501), dropping the Satisfied flag (every
// entry in the shortfall is by construction unsatisfied). nil in, nil out, so a
// pure missing-scope park's signed body stays byte-identical to today.
func toBindingAssertionReports(results []gitops.BindingAssertionResult) []upload.BindingAssertionReport {
	if len(results) == 0 {
		return nil
	}
	out := make([]upload.BindingAssertionReport, 0, len(results))
	for _, r := range results {
		out = append(out, upload.BindingAssertionReport{Type: r.Type, Path: r.Path, Literal: r.Literal})
	}
	return out
}

// bindingAssertionEvidenceEvent builds the binding_assertion event
// composeGateEvidence folds into gate_evidence (#1171). The payload carries
// the count checked plus each assertion's type/path/literal and whether the
// committed tree satisfied it, so the implement review sees which operator
// binding conditions were machine-verified.
func bindingAssertionEvidenceEvent(results []gitops.BindingAssertionResult) agent.Event {
	type assertion struct {
		Type      string `json:"type"`
		Path      string `json:"path"`
		Literal   string `json:"literal"`
		Satisfied bool   `json:"satisfied"`
	}
	assertions := make([]assertion, 0, len(results))
	for _, r := range results {
		assertions = append(assertions, assertion{Type: r.Type, Path: r.Path, Literal: r.Literal, Satisfied: r.Satisfied})
	}
	return agent.Event{
		Kind: "binding_assertion",
		Payload: agent.MakePayload(map[string]any{
			"checked":    len(results),
			"assertions": assertions,
		}),
	}
}

func scopePaths(files []upload.ScopeFile) []string {
	if len(files) == 0 {
		return nil
	}
	paths := make([]string, 0, len(files))
	for _, f := range files {
		if f.Path == "" {
			continue
		}
		paths = append(paths, f.Path)
	}
	return paths
}

// createdScopePaths returns only the create-operation paths from a scope-file
// set, the input to CheckoutRemoteBranch's stranded-created-file prune (#2128).
// modify/delete operations are excluded: only a path the run CREATES can be a
// leftover untracked file that a prior reset-to-main stranded and that the
// fix-up base checkout would then abort on.
func createdScopePaths(files []upload.ScopeFile) []string {
	if len(files) == 0 {
		return nil
	}
	paths := make([]string, 0, len(files))
	for _, f := range files {
		if f.Path == "" || f.Operation != "create" {
			continue
		}
		paths = append(paths, f.Path)
	}
	return paths
}

// binaryArtifactSizeThreshold is the on-disk size above which an
// executable scope-drift file is flagged as a likely compiled build
// artifact (#980 advisory WARN). 5 MiB clears every plausible source
// file while catching Go binaries (the incident's fishhawk-runner
// binary was 21MB).
const binaryArtifactSizeThreshold = 5 << 20

// isBinaryArtifactDrift classifies a scope-drift path as a likely compiled
// build artifact the agent accidentally produced in the working tree (#980:
// a `go build`-dropped 21MB fishhawk-runner binary rode toward a run's
// commit). Two heuristics, either sufficient: (a) the file on disk is
// executable (any 0111 bit) and larger than binaryArtifactSizeThreshold;
// (b) the path has the Go module-binary shape cmd/<name>/<name> — basename
// equal to its parent directory, itself directly under a cmd/ segment,
// exactly where `go build ./...` from inside a module drops the binary.
// Advisory only: false negatives are acceptable because the post-commit
// ErrCommitOutOfScope assertion and the #818 created-out-of-scope gate are
// the enforcement layers. Returns the stat'd size when available (0 when
// the path is gone or a shape-only hit on an unstattable file).
func isBinaryArtifactDrift(repoDir, path string) (bool, int64) {
	var size int64
	executableOversized := false
	if fi, err := os.Stat(filepath.Join(repoDir, path)); err == nil && fi.Mode().IsRegular() {
		size = fi.Size()
		executableOversized = fi.Mode().Perm()&0o111 != 0 && size > binaryArtifactSizeThreshold
	}
	parts := strings.Split(path, "/")
	n := len(parts)
	cmdBinaryShape := n >= 3 && parts[n-1] == parts[n-2] && parts[n-3] == "cmd"
	return executableOversized || cmdBinaryShape, size
}

// pullRequestDescriptionDir is the directory the run/stage-keyed PR-description
// handoff lives in (#1777). var (not const) so tests can redirect it to a
// t.TempDir, avoiding /tmp pollution / parallel-test races — the same seam
// pattern as implementCommitMessageDir.
var pullRequestDescriptionDir = "/tmp"

// pullRequestDescriptionPath mirrors prompt.PullRequestDescriptionPath in the
// backend: the run/stage-keyed path the implement agent writes its PR
// description to and the runner reads it from (#1777). The format string is
// hardcoded in all three independent modules (backend prompt, runner, CLI) by
// design — the same coordination as implementCommitMessagePath. Keying isolates
// each parallel runner's handoff so the last writer can no longer win and open
// a PR with another run's title/body (the #1775/#1776 incident).
func pullRequestDescriptionPath(runID, stageID string) string {
	return filepath.Join(pullRequestDescriptionDir, fmt.Sprintf("fishhawk-pr-%s-%s.md", runID, stageID))
}

// legacyPullRequestDescriptionPath is the fixed shared path the PR description
// used to be written to before #1777 keyed it. Retained ONLY as the
// deprecation-window fallback: loadAgentAuthoredPR reads the keyed path first
// and falls back to this legacy path (emitting pr_description_legacy_path) so an
// older prompt/agent that still writes the fixed path is not silently lost. var
// (not const) so tests can redirect it to a t.TempDir path.
var legacyPullRequestDescriptionPath = "/tmp/fishhawk-pr.md"

// conventionalCommitHeaderRe matches a Conventional Commits v1.0.0 header
// (#1572): a lowercase type from the allowed set, an optional lowercase scope in
// parens, an optional breaking-change `!`, then `: ` and a non-empty
// description. Applied WARN-ONLY to the agent-authored PR title — a non-match
// emits pr_template_warning and the title is used verbatim; it never rewrites
// the title or fails the stage.
//
// MIRRORED in backend/internal/orchestrator/orchestrator.go's
// conventionalCommitHeaderRe (#1774), which uses the byte-identical pattern to
// decide the consolidated PR title's chore-prefix. The backend is a separate Go
// module, so it cannot import this — keep the two patterns in sync.
var conventionalCommitHeaderRe = regexp.MustCompile(`^(feat|fix|docs|refactor|test|chore|perf|build)(\([a-z0-9/._-]+\))?!?: .+$`)

// prTitleAndBody assembles the PR title and body for the implement
// stage. Tries the agent-authored file first; falls back to the
// generic Fishhawk template when missing or malformed.
//
// Either way the body gets a "Fishhawk attribution" footer appended
// — run id, audit-log URL, branch, and the PR's own branch — so
// auditable provenance is preserved without requiring the agent to
// remember to include it in every PR.
func prTitleAndBody(cfg config, branch string, logSink io.Writer) (title, body string) {
	title, body, agentAuthored, _ := prTitleAndBodyParts(cfg, branch, logSink)
	if !agentAuthored {
		// Fallback attribution is rolled into the body itself, so don't double up.
		return title, body
	}
	return title, body + prAttributionFooter(cfg, branch)
}

// prTitleAndBodyParts is prTitleAndBody's pre-footer half (#2570). It returns
// the agent-authored title + body WITHOUT the attribution footer (agentAuthored
// true), or the generic Fishhawk placeholder whose attribution is already rolled
// into its body (agentAuthored false).
//
// Split out so the held-commit park/checkpoint capture can persist the agent's
// text FOOTER-FREE. Footer ownership is single and explicit (#2570 binding
// condition 3): the runner that OPENS the pull request appends the footer,
// exactly once, at open time — prTitleAndBody here on the ordinary path,
// openHeldCommitPR on the resume path. Persisting a footered body would either
// double the footer on resume or stamp it with the wrong branch/audit URL, and
// the size clamp could clip it.
// PURE with respect to the composition-failure signal (#3012 approval condition
// 2 of the plan gate): it CLASSIFIES the failure into a bounded prBodyReason and
// RETURNS it, emitting nothing itself. The two call sites own the emit, because
// only they know whether a fallback was subsequently RECOVERED — the held-commit
// resume replaces the placeholder from the backend-served text AFTER this
// returns, and a composition failure that got recovered must not be logged as a
// failure. Emitting here would manufacture exactly the record-asserts-what-did-
// -not-happen defect this issue is about.
func prTitleAndBodyParts(cfg config, branch string, logSink io.Writer) (title, body string, agentAuthored bool, reason prBodyReason) {
	// Routed through the per-stage memo (#2840) so a base-rebase re-invoke's
	// SECOND openPRAndShipArtifact call does not fall through to the placeholder
	// after the first call's delete-after-read consumed the handoff. cfg.handoff
	// is nil on every un-armed path, and the method is nil-tolerant, so this is a
	// plain loadAgentAuthoredPR call there.
	agentTitle, agentBody, kind, reason := cfg.handoff.pullRequest(cfg, logSink)

	if kind == prSourceAgent {
		// A title-only handoff is still agent-authored — the agent's title is
		// honoured — but its body is EMPTY, so the opened PR is footer-only with
		// no summary, no test plan and no agent-written `Closes #N` (unless the
		// ordinary call site rebuilds it from the commit-message sidecar, #5410;
		// the backend ship-time guard, #5381, may append the reference after the
		// ship, which is why the marker's cost line is conditional). loadAgentAuthoredPR
		// already returns prBodyReasonBodyAbsent for it, so the reason passes
		// through unchanged and the call site marks it exactly as it marks a
		// full fallback (#3012 binding condition 1: reason != none implies the
		// body names the failure — NOT "the handoff was absent implies").
		//
		// INVARIANT this relies on, asserted by
		// TestPRTitleAndBodyParts_ReasonClassification over every case: an
		// agent-authored EMPTY body always carries body_absent. A re-classifying
		// `if agentBody == ""` here would be unreachable defensive code — the
		// parse TrimRights trailing newlines before splitting, so a
		// separator-with-nothing-after-it (`title\n\n`) already takes the
		// title-only branch and no other path can return an empty body with
		// prSourceAgent — so the invariant is pinned by a test instead.
		return agentTitle, agentBody, true, reason
	}
	return fmt.Sprintf("chore: fishhawk implement stage %s", shortID(cfg.stageID)),
		fmt.Sprintf(
			"Opened by Fishhawk for run `%s`, stage `%s`.\n\nBranch: `%s`\nAudit log: see `%s/v0/runs/%s/audit`.\n",
			cfg.runID, cfg.stageID, branch,
			strings.TrimRight(cfg.backendURL, "/"), cfg.runID,
		), false, reason
}

// prAttributionFooter renders the Fishhawk attribution footer appended to an
// agent-authored (or resume-recovered) PR body, so reviewers can find the run +
// audit log even when the body doesn't mention them.
//
// MIRRORED in backend/internal/orchestrator/orchestrator.go's
// consolidatedPRFooter (#1774), which appends the byte-identical literal to
// the decomposed-parent consolidated PR body. The backend is a separate Go
// module, so it cannot import this — keep the two literals in sync.
func prAttributionFooter(cfg config, branch string) string {
	return fmt.Sprintf(
		"\n\n---\n_Opened by [Fishhawk](https://github.com/kuhlman-labs/fishhawk) for run `%s`, stage `%s`._\n_Branch: `%s` · Audit log: `%s/v0/runs/%s/audit`._\n",
		cfg.runID, cfg.stageID, branch,
		strings.TrimRight(cfg.backendURL, "/"), cfg.runID,
	)
}

// prSource categorizes where the PR title + body came from. Lets
// callers branch on "agent wrote it" vs "we synthesized a fallback"
// without inspecting the strings.
type prSource int

const (
	prSourceFallback prSource = iota
	prSourceAgent
)

// prBodyReason names WHY the implement PR body is not the agent-composed one
// (#3012). Before this existed, loadAgentAuthoredPR's commonest fallback branch
// — neither the keyed nor the legacy handoff present — returned prSourceFallback
// with a deliberate "don't log" and no reason at all, so a SKIPPED composition
// was byte-indistinguishable from a deliberately terse body and from the four
// other fallback branches. That is how #3011 shipped a placeholder PR body with
// no Summary, no Test plan and no `Closes #N`, and nothing in the trace said so.
//
// prBodyReasonNone means composition SUCCEEDED (a non-empty agent title AND
// body). Every other value means the shipped body is NOT what the agent wrote,
// and the call site both marks the body and emits pr_body_not_composed.
//
// WIRE VALUES. These strings ride the pull_request artifact as
// pr_body_fallback_reason and are MIRRORED in
// backend/internal/server/pullrequest.go's prBodyFallbackReasons — the backend
// is a separate Go module and cannot import this (the #1774/#2501 mirrored-
// literal pattern). The shared testdata/wire goldens are what make a drift fail
// a test rather than ship; #2558 tracks the shared wire package that would make
// it compile-enforced.
type prBodyReason string

const (
	// prBodyReasonNone: the agent authored a non-empty title AND body.
	prBodyReasonNone prBodyReason = ""
	// prBodyReasonHandoffAbsent: neither the keyed nor the legacy handoff path
	// exists — BOTH reads failed not-exist, never merely "the legacy read
	// errored". The commonest branch, and the silent one that shipped #3011.
	prBodyReasonHandoffAbsent prBodyReason = "handoff_absent"
	// prBodyReasonHandoffUnreadable: a handoff path exists — the keyed one, or
	// the legacy one when the keyed path is absent — but os.ReadFile failed for
	// a reason other than not-exist (permissions, a directory). Both paths carry
	// the SAME reason: the failure is identical and a sixth wire value would buy
	// nothing the pr_description_legacy_unreadable event does not already say.
	prBodyReasonHandoffUnreadable prBodyReason = "handoff_unreadable"
	// prBodyReasonEmptyFile: the handoff was read but is empty after trimming.
	prBodyReasonEmptyFile prBodyReason = "empty_file"
	// prBodyReasonEmptyTitle: the handoff's first line is blank.
	prBodyReasonEmptyTitle prBodyReason = "empty_title"
	// prBodyReasonBodyAbsent: a TITLE-ONLY handoff. The agent's title is
	// honoured, but the PR opens footer-only with no agent-written `Closes #N`,
	// so it is a composition failure for the BODY and marked as one. The
	// backend ship-time guard (#5381) may still append the reference after the
	// ship; the marker's cost line says so conditionally.
	prBodyReasonBodyAbsent prBodyReason = "body_absent"
)

// prBodyReasons is the closed set of non-none reasons, in the order they are
// documented. ONE list on the runner side; the backend mirrors it.
var prBodyReasons = []prBodyReason{
	prBodyReasonHandoffAbsent,
	prBodyReasonHandoffUnreadable,
	prBodyReasonEmptyFile,
	prBodyReasonEmptyTitle,
	prBodyReasonBodyAbsent,
}

// prBodyNotComposedMarker renders the leading block prepended to a PR body that
// the agent did not compose. It is a SIGNAL, not a repair: the runner never
// receives the trigger issue number (no issueNumber field exists anywhere in
// this package), so it structurally cannot synthesize the missing `Closes #N`.
// The repair, when one happens, is the BACKEND's: the ship-time guard (#5381,
// backend/internal/server/partial_delivery_pr.go) may append the trigger
// issue's `Closes #N` (or `Refs #N` for a partial delivery) to the live PR body
// once the PR ships. It may also NOT — on GitLab, for a scheduled or on_demand
// run, when the plan is unreadable, when the PR's head is not the run branch,
// or when the body ends inside an unclosed fence — so the cost line is
// CONDITIONAL: it says the line may be appended, and tells the reader to check
// for it and close the issue by hand if neither line is present. It never
// claims the merge will or will not auto-close. A body the ordinary path
// rebuilt from the commit message (#5410) carries prBodyRebuiltMarker instead,
// whose cost line is also conditional on the copied text.
func prBodyNotComposedMarker(cfg config, reason prBodyReason, checkedPath string) string {
	return fmt.Sprintf(
		"> **This pull-request body was not composed by the implement agent.**\n"+
			"> Run `%s`, stage `%s`. Reason: `%s`.\n"+
			"> Handoff checked: `%s`.\n"+
			"> What this costs: the body below carries no summary, no test plan and no agent-written `Closes #N` reference. "+
			"On GitHub, Fishhawk may append the trigger issue's reference when the PR ships "+
			"(`Closes #N`, or `Refs #N` for a partial delivery); "+
			"check for the line, and close the issue by hand if neither line is present.\n\n",
		cfg.runID, cfg.stageID, reason, checkedPath,
	)
}

// emitPRBodyNotComposed records a composition failure that was NOT recovered.
// Called only from the two PR-opening call sites, after any recovery resolves,
// so `grep pr_body_not_composed` never matches a run whose text was recovered —
// that run emits pr_body_recovered instead.
func emitPRBodyNotComposed(logSink io.Writer, cfg config, reason prBodyReason, checkedPath string) {
	_, _ = fmt.Fprintf(logSink,
		`{"event":"pr_body_not_composed","run_id":%q,"stage_id":%q,"reason":%q,"handoff_path":%q}`+"\n",
		cfg.runID, cfg.stageID, string(reason), checkedPath)
}

// agentHandoff memoizes the implement agent's two /tmp handoffs — the
// PR-description file (#1777) and the initial-commit-message sidecar (#1686) —
// for the lifetime of ONE implement stage (#2840).
//
// Both loaders are DELETE-AFTER-READ: loadAgentAuthoredPR and
// loadImplementCommitMessage os.Remove whichever path they read, on EVERY return
// path, so a stale handoff can never bleed into a later run/stage. That is right
// ACROSS stages and wrong WITHIN one, because a stage can reach
// openPRAndShipArtifact TWICE: the bounded base-rebase-conflict re-invoke (#989)
// retries the whole commit/push/open chain after the first attempt already
// consumed both files. The second pass then found nothing and shipped the
// `chore: fishhawk implement stage <id>` placeholder for the PR title, the PR
// body AND the initial commit message — losing the agent's `Closes #N` and the
// issue auto-close (PRs #2741/#2755/#2776/#2779).
//
// A capable child freezes even a miss for one agent generation (ADR-174).
// A new child invocation replaces its PR snapshot. Commit sidecars and
// standalone PR descriptions keep the following three rules:
//
//	(a) ALWAYS attempt the FRESH read first; never short-circuit on a stored
//	    value. baseRebaseConflictPrompt re-requests both handoffs by absolute
//	    keyed path, so a compliant re-invoked agent re-writes them — and its
//	    text is the text that matches the RE-LANDED slice, so it must win.
//	    Pinned by TestRun_ImplementStage_BaseRebaseConflict_ReinvokeFreshHandoffWins.
//	(b) STORE only a SUCCESSFUL capture (prSourceAgent for the PR handoff,
//	    ok for the sidecar). A fallback or an absence is never cached, so a
//	    first-pass MISS cannot poison a later pass that DOES find text.
//	    Pinned by TestAgentHandoff_LoadOrReplay's no-poisoning cases.
//	(c) REPLAY the stored capture only when the fresh read yielded no agent
//	    text, and say so — pr_description_replayed / implement_commitmsg_replayed
//	    — because the runner log is the only place this failure is observable at
//	    all. Pinned by TestRun_ImplementStage_BaseRebaseConflict_ReinvokeKeepsAgentPRText
//	    and TestAgentHandoff_ReplayEmitsEvent.
//
// VOCABULARY REUSE, not a parallel one (#2840 binding condition 2). When neither
// fresh nor stored text exists the FRESH fallback is returned VERBATIM, its
// prBodyReason included, so the #3012 marker, the pr_body_not_composed emit and
// the artifact's pr_body_fallback_reason all keep classifying the real branch. A
// REPLAY likewise returns the stored tuple verbatim, so the artifact's
// pr_body_fallback_reason resolves exactly as it did on the pass that captured
// it: a full agent handoff replays reason none — and emitPRBodyNotComposed is
// keyed off the RETURNED reason, so a replayed pass emits no spurious
// pr_body_not_composed by construction, asserted by TestAgentHandoff_ReplayEmitsEvent
// — while a TITLE-ONLY handoff replays body_absent and is marked exactly as the
// capturing pass marked it. pr_description_replayed is the memo's sibling of
// openHeldCommitPR's pr_body_recovered: same resolved-state shape (composition
// fell back, then text was recovered, so record the recovery and not a
// composition failure), different mechanism (an in-process memo across two
// openPRAndShipArtifact calls, vs backend-served text across a park/resume).
//
// A NIL receiver is a PURE LOAD: it delegates straight to the loader and stores
// nothing. That is what keeps every un-armed path — the plan and acceptance
// stages, the held-commit resume, every fix-up pass — byte-identical to before.
type agentHandoff struct {
	childFrozen bool
	// Captured PR-description handoff (rule b: written only on prSourceAgent).
	prTitle  string
	prBody   string
	prKind   prSource
	prReason prBodyReason
	prStored bool

	// Captured initial-implement commit-message sidecar (rule b: written only
	// on ok).
	cmSubject string
	cmBody    string
	cmStored  bool
}

// pullRequest is loadAgentAuthoredPR with the load-or-replay rules above
// applied. Signature-identical to the loader so the call site does not change
// shape; nil-tolerant so an un-armed stage is a pure load.
func (h *agentHandoff) pullRequest(cfg config, logSink io.Writer) (title, body string, kind prSource, reason prBodyReason) {
	if h != nil && h.childFrozen {
		return h.prTitle, h.prBody, h.prKind, h.prReason
	}
	// Rule (a): the fresh read ALWAYS runs, and it runs FIRST — including its
	// own delete-after-read, its pr_template_* warnings and its
	// pr_description_legacy_path deprecation event. This is what makes the
	// FIRST read of a stage byte-identical to the pre-memo behavior.
	title, body, kind, reason = loadAgentAuthoredPR(cfg, logSink)
	if h == nil {
		return title, body, kind, reason
	}
	if kind == prSourceAgent {
		// Rule (b): store only a successful capture.
		h.prTitle, h.prBody, h.prKind, h.prReason, h.prStored = title, body, kind, reason, true
		return title, body, kind, reason
	}
	if !h.prStored {
		// No fresh text and nothing captured: return the fresh FALLBACK
		// verbatim, reason included, so #3012's classification is untouched.
		return title, body, kind, reason
	}
	// Rule (c): replay, and say so.
	_, _ = fmt.Fprintf(logSink,
		`{"event":"pr_description_replayed","run_id":%q,"stage_id":%q}`+"\n",
		cfg.runID, cfg.stageID)
	return h.prTitle, h.prBody, h.prKind, h.prReason
}

// commitMessage is loadImplementCommitMessage with the same three rules.
func (h *agentHandoff) commitMessage(cfg config, logSink io.Writer) (subject, body string, ok bool) {
	subject, body, ok = loadImplementCommitMessage(cfg, logSink)
	if h == nil {
		return subject, body, ok
	}
	if ok {
		h.cmSubject, h.cmBody, h.cmStored = subject, body, true
		return subject, body, ok
	}
	if !h.cmStored {
		return subject, body, ok
	}
	_, _ = fmt.Fprintf(logSink,
		`{"event":"implement_commitmsg_replayed","run_id":%q,"stage_id":%q}`+"\n",
		cfg.runID, cfg.stageID)
	return h.cmSubject, h.cmBody, true
}

// loadAgentAuthoredPR tries to read the agent-authored PR file and
// parse it into a (title, body) pair. Returns prSourceFallback when
// the file is absent or malformed; prSourceAgent on success.
//
// Path resolution (#1777): reads the run/stage-KEYED path first, then falls
// back to the LEGACY fixed path — mirroring the acceptance keyed-first-legacy
// design — so an older prompt/agent that still writes the fixed path is not
// silently lost during the deprecation window (a legacy read emits a
// pr_description_legacy_path deprecation event). The consumed file is deleted on
// EVERY read path (delete-after-read) so a leftover cannot bleed into a later
// run/stage.
//
// Format (#206):
//   - First line is the title (≤72 chars; we don't enforce, GitHub
//     handles overflow gracefully).
//   - Blank line.
//   - Remaining lines are the body (markdown).
//
// Over the ceiling (E64.12 / #3106): a keyed OR legacy handoff that exceeds
// maxSidecarBytes is refused before decode, logging pr_description_oversize
// (naming the over-ceiling path), removing that file, and returning
// prBodyReasonHandoffUnreadable — the SAME reason an unreadable handoff carries,
// deliberately NOT a sixth wire value: an oversize handoff is a present-but-
// unusable one, exactly what handoff_unreadable already means, and the distinct
// pr_description_oversize log carries the discrimination an operator needs. An
// oversize KEYED handoff does NOT fall through to the legacy path — it is
// present-but-unusable, and the keyed-unreadable branch already returns rather
// than falling through, so ordering is preserved. DIAGNOSIS: the fail-closed
// fallback return is already there; the named event and the removal are what the
// branch adds.
//
// Malformed cases (logged as a `pr_template_invalid` policy event
// but non-fatal):
//   - Empty file.
//   - First line empty.
//   - No blank line separating title from body.
//
// The returned prBodyReason (#3012) classifies WHICH of the fallback branches
// was taken — the distinction that did not exist before, and whose absence made
// a skipped composition byte-indistinguishable from a terse one. This function
// does NOT log it: see prTitleAndBodyParts for why the emit lives at the call
// sites. The pre-existing pr_template_invalid / pr_template_warning /
// pr_description_legacy_path events are unchanged — they describe the FILE and
// are already accurate.
func loadAgentAuthoredPR(cfg config, logSink io.Writer) (title, body string, kind prSource, reason prBodyReason) {
	keyed := pullRequestDescriptionPath(cfg.runID, cfg.stageID)
	raw, err := readPRSidecar(keyed)
	path := keyed
	if err != nil {
		if errors.Is(err, errSidecarTooLarge) {
			// Over the ceiling (E64.12 / #3106): the keyed handoff is present but
			// unusable. Remove it, name the keyed path in the diagnostic, and
			// return the same reason an unreadable keyed handoff carries — NOT a
			// sixth wire value. Does not fall through to the legacy path (the
			// keyed-unreadable branch below does not either). The removal result is
			// CHECKED (#3106 fix-up): a readable-but-unremovable file would
			// otherwise survive silently and be re-read by a later pass, so a failed
			// removal gets its own pr_description_unremovable line BESIDE the
			// oversize line, naming the keyed path.
			rmErr := os.Remove(keyed)
			_, _ = fmt.Fprintf(logSink,
				`{"event":"pr_description_oversize","run_id":%q,"stage_id":%q,"path":%q,"limit_bytes":%d}`+"\n",
				cfg.runID, cfg.stageID, keyed, maxSidecarBytes)
			if rmErr != nil {
				_, _ = fmt.Fprintf(logSink,
					`{"event":"pr_description_unremovable","run_id":%q,"stage_id":%q,"path":%q,"error":%q}`+"\n",
					cfg.runID, cfg.stageID, keyed, rmErr.Error())
			}
			return "", "", prSourceFallback, prBodyReasonHandoffUnreadable
		}
		if !os.IsNotExist(err) {
			// Unreadable keyed file (permissions, etc.): fall back to the
			// generic template, same as the pre-#1777 absent-file no-op.
			return "", "", prSourceFallback, prBodyReasonHandoffUnreadable
		}
		// Keyed path absent: fall back to the legacy fixed path so a fixed-path
		// prompt render (an older agent/prompt) still lands its PR text.
		legacyRaw, legacyErr := readPRSidecar(legacyPullRequestDescriptionPath)
		if legacyErr != nil {
			if errors.Is(legacyErr, errSidecarTooLarge) {
				// Over the ceiling on the legacy path: same treatment as the
				// keyed oversize branch, naming the LEGACY path (the call site's
				// marker names only the canonical keyed path, so without this the
				// path that actually failed would appear nowhere in the trace —
				// mirroring pr_description_legacy_unreadable below). The removal
				// result is CHECKED (#3106 fix-up), emitting pr_description_unremovable
				// naming the legacy path on a failed removal BESIDE the oversize line.
				rmErr := os.Remove(legacyPullRequestDescriptionPath)
				_, _ = fmt.Fprintf(logSink,
					`{"event":"pr_description_oversize","run_id":%q,"stage_id":%q,"path":%q,"limit_bytes":%d}`+"\n",
					cfg.runID, cfg.stageID, legacyPullRequestDescriptionPath, maxSidecarBytes)
				if rmErr != nil {
					_, _ = fmt.Fprintf(logSink,
						`{"event":"pr_description_unremovable","run_id":%q,"stage_id":%q,"path":%q,"error":%q}`+"\n",
						cfg.runID, cfg.stageID, legacyPullRequestDescriptionPath, rmErr.Error())
				}
				return "", "", prSourceFallback, prBodyReasonHandoffUnreadable
			}
			if !os.IsNotExist(legacyErr) {
				// The legacy handoff EXISTS but could not be read (permissions,
				// a directory yielding EISDIR). Classifying this as
				// handoff_absent — as this branch did until the #3012 re-review
				// — would put a marker and an audit record on the PR falsely
				// claiming neither path existed: the same record-asserts-what-
				// -did-not-happen defect this issue exists to close, one branch
				// over. It is the SAME failure as an unreadable keyed handoff,
				// so it carries the same reason rather than a sixth wire value.
				//
				// The reason is returned, not logged (the call site owns
				// pr_body_not_composed once recovery resolves), but the FAILING
				// path is logged here: the call site's marker names the
				// canonical run/stage-keyed path, so without this line the
				// legacy path that actually failed would appear nowhere in the
				// trace.
				_, _ = fmt.Fprintf(logSink,
					`{"event":"pr_description_legacy_unreadable","run_id":%q,"stage_id":%q,"path":%q,"detail":%q}`+"\n",
					cfg.runID, cfg.stageID, legacyPullRequestDescriptionPath, legacyErr.Error())
				return "", "", prSourceFallback, prBodyReasonHandoffUnreadable
			}
			// Neither path present. Historically treated as a silent no-op
			// ("the agent didn't follow the instruction, or a stage type that
			// produces no PR"), which is precisely how #3011's placeholder body
			// shipped unremarked. Still not logged HERE — the call site emits
			// pr_body_not_composed once the recovery question is settled.
			return "", "", prSourceFallback, prBodyReasonHandoffAbsent
		}
		raw = legacyRaw
		path = legacyPullRequestDescriptionPath
		_, _ = fmt.Fprintf(logSink,
			`{"event":"pr_description_legacy_path","run_id":%q,"stage_id":%q,"path":%q}`+"\n",
			cfg.runID, cfg.stageID, path)
	}
	// A present file is consumed regardless of outcome: remove whichever path we
	// read so a stale handoff is never reused by a later run/stage.
	defer func() { _ = os.Remove(path) }()

	text := strings.TrimRight(string(raw), "\n")
	if text == "" {
		_, _ = fmt.Fprintf(logSink,
			`{"event":"pr_template_invalid","reason":%q,"path":%q}`+"\n",
			"empty file", path)
		return "", "", prSourceFallback, prBodyReasonEmptyFile
	}

	// Split into title (first line) + body (rest after blank line).
	// Split on LF. Preserve internal CRLF and trailing spaces in the body.
	lines := strings.SplitN(text, "\n", 2)
	title = strings.TrimSpace(lines[0])
	if title == "" {
		if cfg.childPR != nil && strings.TrimSpace(text) == "" {
			return "", "", prSourceFallback, prBodyReasonEmptyFile
		}
		_, _ = fmt.Fprintf(logSink,
			`{"event":"pr_template_invalid","reason":%q,"path":%q}`+"\n",
			"empty title line", path)
		return "", "", prSourceFallback, prBodyReasonEmptyTitle
	}

	// Warn-only conventional-commit header check (#1572): the title doubles as
	// the commit subject, so we nudge agents toward the Conventional Commits
	// v1.0.0 shape. A non-match is advisory — emit pr_template_warning and use
	// the title VERBATIM. Never a hard failure, never a rewrite. Runs before
	// both prSourceAgent return paths (title-only and title+body).
	if !conventionalCommitHeaderRe.MatchString(title) {
		_, _ = fmt.Fprintf(logSink,
			`{"event":"pr_template_warning","reason":%q,"path":%q}`+"\n",
			"title is not a conventional-commit header", path)
	}

	if len(lines) < 2 {
		// Title-only file is treated as a body-less PR — that's
		// allowed; GitHub accepts an empty PR body. Still log so
		// the operator can spot agents that aren't writing bodies.
		_, _ = fmt.Fprintf(logSink,
			`{"event":"pr_template_warning","reason":%q,"path":%q}`+"\n",
			"title-only (no body)", path)
		return title, "", prSourceAgent, prBodyReasonBodyAbsent
	}

	rest := strings.TrimLeft(lines[1], "\n")
	// The format calls for a blank line between title and body, but
	// agents are sloppy. Trim leading newlines and let it through;
	// only flag truly malformed cases (no separator at all).
	if !strings.HasPrefix(lines[1], "\n") {
		_, _ = fmt.Fprintf(logSink,
			`{"event":"pr_template_warning","reason":%q,"path":%q}`+"\n",
			"no blank line between title and body", path)
	}

	return title, rest, prSourceAgent, prBodyReasonNone
}

// childPRPrompt is local to one signed fetch. Prior loss applies only to
// the held commit, never to a new invocation.
type childPRPrompt struct {
	supported bool
	status    string
	rawBytes  *int
}

// Seams for an incomplete read, uncertain redaction and pack refusals.
var (
	readPRSidecar = readSidecarBounded
	redactChildPR = func(body string, known *redaction.KnownValues) (string, error) {
		out, _ := redaction.RedactDefaultKnown([]byte(body), known)
		return string(out), nil
	}
	packChildPR = bundle.PackWithChildPRBody
)

// probeToken reads the existing run credential without minting or refreshing
// one on the terminal budget. Credential-free runs retain baseline fallback.
func (s *mcpTokenSource) probeToken() string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.token
}

// captureChildPR consumes the final handoff once per successful agent
// generation. The original stays in the memo for the Git fallback. Only
// the complete, redacted text goes to the delivery client.
func (cfg *config) captureChildPR(willPushChild, success, parked bool, known *redaction.KnownValues, logSink io.Writer) {
	if !willPushChild || !success || parked || !cfg.uploadTrace || !cfg.childPrompt.supported || cfg.stageAttempt == "" {
		return
	}
	if cfg.handoff == nil {
		cfg.handoff = &agentHandoff{}
	}
	h := cfg.handoff
	previous := cfg.childPR
	d := &upload.ChildPRDelivery{Supported: true, StageAttempt: cfg.stageAttempt, ProbeToken: cfg.mcpTokens.probeToken}
	cfg.childPR = d
	h.prTitle, h.prBody, h.prKind, h.prReason = loadAgentAuthoredPR(*cfg, logSink)
	h.childFrozen = true
	if h.prKind != prSourceAgent {
		d.Withheld = h.prReason != prBodyReasonHandoffAbsent && h.prReason != prBodyReasonEmptyFile
		return
	}
	if !utf8.ValidString(h.prTitle) || !utf8.ValidString(h.prBody) || bundle.ChildPRPlaceholder(h.prBody) {
		d.Withheld = true
		return
	}
	if strings.TrimSpace(h.prBody) == "" {
		return
	}
	body, err := redactChildPR(h.prBody, known)
	if err != nil || !utf8.ValidString(body) || strings.TrimSpace(body) == "" {
		d.Withheld = true
		return
	}
	d.Body = body
	if previous != nil {
		// The trace is sealed. Only the same complete text can reuse
		// the opaque receipt, even when both fitted prefixes are equal.
		d.Unavailable = previous.Unavailable || previous.Body != body
		if !d.Unavailable {
			d.Receipt = previous.Receipt
		}
	}
}

func (cfg *config) packRedacted(in bundle.PackInputs, events []agent.Event, logSink io.Writer) ([]byte, error) {
	if cfg.childPR == nil || cfg.childPR.Body == "" {
		b, _, err := bundle.PackBytes(in, events)
		return b, err
	}
	packed, err := packChildPR(in, events, cfg.childPR.Body)
	if packed.Omitted != "" {
		_, _ = fmt.Fprintf(logSink, `{"event":"child_pr_body_omitted","reason":%q}`+"\n", packed.Omitted)
	}
	cfg.childBundle = packed.Candidate
	return packed.Baseline, err
}

// useHeldChildPR binds only what this fetch served. The controller owns
// the link from the consuming dispatch to the original trace attempt.
func (cfg *config) useHeldChildPR(body string) {
	if cfg.childPrompt.supported && cfg.stageAttempt != "" {
		cfg.childPR = &upload.ChildPRDelivery{
			Supported: true, StageAttempt: cfg.stageAttempt, Resumed: true, ProbeToken: cfg.mcpTokens.probeToken,
			Body: body, PriorStatus: cfg.childPrompt.status, PriorBytes: cfg.childPrompt.rawBytes,
		}
	}
}
