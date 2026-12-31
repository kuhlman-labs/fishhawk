package main

import (
	"flag"
	"fmt"
	"io"
	"time"

	"github.com/kuhlman-labs/fishhawk/runner/internal/upload"
	"github.com/kuhlman-labs/fishhawk/runner/internal/version"
)

// forge literals for the --forge flag. GitHub is the historical default;
// gitlab selects the GitLab merge-request path (ADR-058 / E45.5).
const (
	forgeGitHub = "github"
	forgeGitLab = "gitlab"
)

// config is the parsed CLI input. Every field has a corresponding
// flag; the action.yml inputs map 1:1 onto the required flags.
//
// E5.2 added the agent-invocation flags (promptFile, workingDir,
// budget). They're optional in the scaffold sense — if promptFile
// is empty, the runner emits a startup line and exits 0, preserving
// the v0.1 dispatch-path probe. Once a prompt is supplied, the
// runner actually invokes Claude Code.
type config struct {
	runID      string
	backendURL string
	workflow   string
	stage      string

	// agentBinary / agentVersion are set at runtime (not flags), in run()
	// after parseFlags. agentBinary is the resolved agent CLI executable —
	// the operator override (FISHHAWK_AGENT_BIN / FISHHAWK_CODEX_BIN) when
	// set, else the adapter DefaultBinary — and agentVersion is that
	// binary's probed `--version` line ("unknown" on any probe error). Both
	// are recorded on the runner_started log line for provenance (#1741).
	agentBinary  string
	agentVersion string

	// handoff is set at runtime (not a flag), in run() after parseFlags: the
	// per-stage memo of the agent's delete-after-read /tmp handoffs (#2840),
	// armed before packing for capable children and at PR time otherwise.
	//
	// config is copied BY VALUE into nearly every callee (runVerifyFixLoop
	// takes *config since #3434 so its mid-loop re-fold writes back), but
	// this field is a POINTER, so both openPRAndShipArtifact calls of a
	// base-rebase-conflict
	// re-invoke share ONE memo — without adding a 16th parameter to a function
	// with 38 test call sites and two shared wire goldens that construct its
	// args directly. A nil handoff is a pure load (agentHandoff's methods are
	// nil-tolerant), so every un-armed path behaves exactly as before.
	handoff *agentHandoff

	// Shared across verify retries, deterministic fallback and both ship attempts.
	signer *signerWait

	// Runtime only. Keep the upload receipt independent of pushCheckpoint:
	// either failure arm may replace that struct, including after a conflict.
	childPrompt childPRPrompt
	childPR     *upload.ChildPRDelivery
	childBundle []byte

	// stageAttempt, heldReviewObligation and backendSupportsReviewObligation are
	// set at runtime (not flags), in run() after the prompt fetch (ADR-140 (#5047)
	// D9): this dispatch's attempt token, the required review a held-commit resume
	// was served (nil is unknown; see upload.ReviewObligation) and whether the
	// backend advertised review-obligation resume. Same runtime-set idiom as
	// agentBinary/agentVersion above. The zero values match an old backend.
	stageAttempt                    string
	stageExecution                  int
	heldReviewObligation            *upload.ReviewObligation
	backendSupportsReviewObligation bool

	// backendSupportsPatchCoverage and verifiedPatchCoverage are set at runtime
	// (not flags), in run() (#5825, ADR-157 D2(b)). backendSupportsPatchCoverage
	// is the prompt's supports_patch_coverage_outcome capability: the runner
	// sends patch_coverage_outcome only when it is true, because /pull-request
	// decodes with DisallowUnknownFields. verifiedPatchCoverage is the attested
	// outcome of the deciding full-form committed-tree verify, set by
	// runVerifyFixLoop or from runVerifyGateCommittedAttested; its zero value
	// ships skipped. Same runtime-set idiom as agentBinary/agentVersion above.
	backendSupportsPatchCoverage bool
	verifiedPatchCoverage        patchCoverageAttestation

	// mcpTokens lazily re-mints the run-bound fhm_ bearer (and the signing
	// key that authorizes minting it) when it nears expiry (#3255). Set at
	// runtime ONLY on the successful FetchMCPToken path in run(); nil for the
	// credential-free acceptance stage and a failed initial fetch. Same
	// POINTER-field rationale as handoff above: config is copied by value but
	// every copy shares ONE source, without a new parameter on functions with
	// dozens of test call sites (runVerifyFixLoop alone has 36). A nil source
	// is a pure load — freshMCPToken returns the caller's token unchanged.
	mcpTokens *mcpTokenSource

	// agent selects the coding-agent provider the runner invokes
	// (E22.X / #839, ADR-162 / #6094). Maps 1:1 onto an agent.Invoker via
	// selectInvoker: "claude-code" (default), "codex", or "antigravity"; any
	// other value fails fast as a category-A runner/agent error. The
	// default preserves the historical Claude-only behavior for
	// invocations that omit the flag. The selected id is also stamped
	// into the trace bundle manifest's Agent field.
	agent string

	promptFile      string
	workingDir      string
	maxTokens       int
	timeout         time.Duration
	bundleOut       string
	planOut         string
	constraintsFile string
	checkBaseRef    string
	uploadTrace     bool
	stageID         string
	fetchPrompt     bool

	// planOutLegacy arms the bounded legacy-plan fallback (#4067): set by
	// resolvePlanOut to the legacy fixed path when planOut was resolved to (or
	// given as) the run/stage-keyed path; empty for a custom --plan-out or a
	// run without --run-id/--stage-id. Never set from a flag.
	planOutLegacy string

	// Local-runner mode (E22.8 / #406). The runner's GHA-specific
	// assumptions are narrow — `GITHUB_REPOSITORY` and
	// `GITHUB_REF_NAME` env vars on the implement-stage push path.
	// These flags substitute for the env vars when the runner runs
	// outside GHA (operator's workstation, future K8s pods, etc.).
	// Flag-precedence on read: explicit flag > env var > default.
	//
	// `noPR`, when true, skips the implement-stage push + PR open
	// entirely — the trace still uploads, but the working tree
	// stays dirty for the operator to commit themselves. Default
	// posture for local-runner dev loops; GHA runs leave it false.
	githubRepo string
	baseBranch string
	noPR       bool

	// forge selects the change-request forge the implement-stage push +
	// open-PR path targets (ADR-058 / E45.5): "github" (default) opens a
	// GitHub pull request; "gitlab" opens a GitLab merge request via the
	// mrOpener seam. The default preserves the historical GitHub-only
	// behavior for invocations that omit the flag.
	forge string

	// gitlabBaseURL is the GitLab instance root (e.g. https://gitlab.com or
	// a self-managed https://gitlab.example.com) the merge-request opener and
	// the FISHHAWK_GITLAB_TOKEN push path target. Required when --forge=gitlab
	// — there is NO gitlab.com default, so a self-managed instance is a
	// first-class target.
	gitlabBaseURL string

	// verifyCmd is the shell command run as the in-band test gate
	// after the agent exits cleanly. Empty (default) skips the gate.
	// Corresponds to executor.verify.command in the workflow spec;
	// delivered via --verify-cmd until the backend wires the field
	// through the prompt-fetch response.
	verifyCmd     string
	verifyTimeout time.Duration
	// verifyMaxIterations is the verify-fix loop budget. 0 (default)
	// preserves the single-shot demote-on-failure gate; >0 enables the
	// bounded fix loop. Corresponds to executor.verify.max_iterations in
	// the workflow spec; operator override via --verify-max-iterations.
	// Threaded through but not yet consumed.
	verifyMaxIterations int

	// parallelIsolate, when true, keys the per-run lineage worktree on
	// the run's OWN id instead of the shared lineage root (E24.4 / #1144).
	// The MCP fishhawk_run_children driver sets it for the concurrent
	// decomposed children it dispatches so each sibling provisions an
	// ISOLATED checkout (run-<child>) instead of racing the one shared
	// run-<parent> tree; the children already own distinct per-slice
	// sole-writer branches (E24.1, fishhawk/run-<parent>/slice-<n>), so
	// isolated checkouts are the correct shape for parallel. Default off
	// preserves the shared lineage-root worktree for serial decomposition
	// drive and is a no-op for solo runs (which already key on their own id).
	parallelIsolate bool

	// decomposedFromRunID is set at runtime (not a flag) when the
	// fetched prompt reveals that this run is a decomposed child.
	// Drives shared-branch routing in openPRAndShipArtifact.
	decomposedFromRunID string

	// sliceGate is set at runtime (not a flag) from the fetched prompt's
	// slice_gate member (#5498): the decomposition-child slice-gate config
	// (full-gate and inert path patterns, or an unavailable reason). nil means
	// the server did not offer it, so the gate keeps the ordinary #3315 path
	// (scoped pre-pass plus full re-verify, subject to the #5693 first-iteration
	// skip under scopedPrepass) with reason slice_gate_not_offered. Read only by
	// the implement gate (slicegatehook.go); see the verify-fix loop section of
	// runner/cmd/fishhawk-runner/README.md.
	sliceGate *upload.SliceGateConfig

	// scopedPrepass is set at runtime (not a flag) by run(): auto, always or
	// never (#5693). On a verify-gated implement stage it is the served spec
	// field executor.verify.scoped_prepass (#6000, resolveScopedPrepass), else
	// the deprecated FISHHAWK_GATE_SCOPED_PREPASS host fallback
	// (gateScopedPrepassEnvVar), else auto; no --verify-* flag overrides it.
	// The zero value "" behaves as auto (skip the #3315 scoped pre-pass until a
	// fix agent re-invoke has run), so a config{} literal gets the production
	// default. An unknown host value fails startup as a config error; an
	// unknown served value refuses the stage after the prompt fetch.
	// Read only by runVerifyFixLoop.
	scopedPrepass scopedPrepassMode

	// pinnedBaseSHA is set at runtime (not a flag) by run() before the agent
	// is invoked (#3973): the base the implement stage starts from — the
	// standalone #3454 advance tip, a decomposition child's wave-base tip, or
	// its own pre-existing slice branch tip. Both git_diff emitters
	// (resolveStageDiffBase) merge-base against it with no fetch, and
	// openPRAndShipArtifact hands it to CommitAndPush as PinnedBaseSHA so the
	// commit is cut from it instead of a re-fetched, possibly moved, base tip.
	// Empty on every unpinned path: fix-up passes, every advance/wave-base
	// skip or degrade, and the #4079 held-commit resume short-circuit — those
	// keep today's commit-time fetch and diff re-anchor unchanged.
	pinnedBaseSHA string

	// planSeedSHA is set at runtime (not a flag) by run() just before the agent
	// is invoked on a plan-producing stage (#4436): the commit the plan agent's
	// working tree sat at (capturePlanSeed). uploadPlan ships it in
	// upload.PlanSeedHeader so the plan review exports its tree there. Empty on
	// every other stage and when HEAD could not be resolved.
	planSeedSHA string

	// scopeFiles is set at runtime (not a flag) from the fetched
	// prompt's scope_files on implement stages (#581). When non-empty
	// it bounds the implement commit + policy diff to exactly these
	// declared paths; empty falls back to `git add -A`.
	scopeFiles []upload.ScopeFile

	// approvedAmendments is set at runtime (not a flag) by
	// refreshScopeAmendments (#961): EVERY approved scope-amendment row the
	// fold fetch read on its most recent pass, including rows whose paths
	// were already present in scopeFiles (a retry_stage after a late
	// approval). The verify-fix prompt and the unused-grant check (#3390)
	// read it to name the authorizing amendment id and the operator's
	// decision_reason per path; scopeFiles alone cannot tell a planned path
	// from a granted one. runVerifyFixLoop receives *config (#3434), and its
	// mid-loop re-fold (refoldScopeAmendmentsMidLoop) RE-POPULATES this
	// field after each successful fix re-invocation, so an approval that
	// landed during iteration N is named in iteration N+1's fix prompt and
	// seen by the post-loop unused-grant check. nil when the fold did not
	// run or fetched nothing.
	approvedAmendments []upload.ScopeAmendment

	// agentSelfRetry, maxRetriesSnapshot, and retryAttempt are set at
	// runtime from the fetched prompt response (ADR-023). Not CLI flags.
	// agentSelfRetry gates the retry loop; the other two compute the
	// remaining budget (maxRetriesSnapshot - retryAttempt).
	agentSelfRetry     bool
	maxRetriesSnapshot int
	retryAttempt       int

	// commitAuthorName / commitAuthorEmail are set at runtime (not flags)
	// from the fetched prompt's commit_author_name/commit_author_email
	// (#722). When non-empty they override the gitops bot identity so
	// App-backed commits attribute to the App's bot account; empty falls
	// back to gitops.DefaultAuthorName/DefaultAuthorEmail.
	commitAuthorName  string
	commitAuthorEmail string

	// fixup / fixupBranch are set at runtime (not flags) from the fetched
	// prompt's fixup/fixup_branch (sub-plan C / #762). When fixup is true
	// the implement stage commits onto the EXISTING PR branch fixupBranch
	// via gitops RebaseFromRemote and UPDATES the open PR instead of
	// opening a new one (willOpenPR=false semantics). Both zero on a
	// normal implement stage.
	fixup       bool
	fixupBranch string

	// fixupPolicyIncrement is set at runtime (not a flag) from the fetched
	// prompt's fixup_policy_increment (#4391): true ONLY on a decomposed
	// PARENT's fix-up, whose consolidated head already carries every child's
	// fan-in commit. run() then records fixupIncrementBaseSHA below.
	fixupPolicyIncrement bool

	// planRevision is set at runtime (not a flag) from the fetched prompt's
	// plan_revision (#4867): true ONLY on a plan dispatch of a run that holds a
	// durable plan_revised constraint. run() then fast-forwards the reused
	// lineage worktree to the declared base before capturing the plan seed
	// (planRevisionBaseAdvanceEligible). Always false on the --prompt-file path.
	planRevision bool

	// fixupIncrementBaseSHA is set at runtime (not a flag) by run()'s fix-up
	// block when fixupPolicyIncrement is true (#4391): the consolidated tip
	// checkoutFixupBase fetched (verified against fixup_expected_head_sha when
	// advertised). resolvePolicyBaseRef returns it as the git_diff base_ref
	// label and resolveStageDiffBase merge-bases against it with NO fetch, so
	// both git_diff emitters measure only the fix-up's own increment — the
	// parent analogue of #765. Empty everywhere else.
	fixupIncrementBaseSHA string

	// fixupCheckoutTipSHA is set at runtime (not a flag) by run()'s fix-up block
	// (#4786): the tip checkoutFixupBase fetched, the pass's TRUE start point.
	// It is the primary lineage anchor stranded-work probe 1 attributes a
	// net-new stash entry by (stashLineageAnchors). Empty off the fix-up path
	// and on any path where this process did not run the checkout.
	fixupCheckoutTipSHA string
}

// parseFlags reads args and populates a config. Returns a usage
// error if any required flag is missing or unparseable.
func parseFlags(args []string, w io.Writer) (config, error) {
	fs := flag.NewFlagSet("fishhawk-runner", flag.ContinueOnError)
	fs.SetOutput(w)
	fs.Usage = func() {
		_, _ = fmt.Fprintln(w, "Usage: fishhawk-runner [flags]")
		_, _ = fmt.Fprintln(w, "")
		_, _ = fmt.Fprintln(w, "Required flags:")
		fs.PrintDefaults()
	}

	cfg := config{}
	fs.StringVar(&cfg.runID, "run-id", "", "workflow run identifier (UUID)")
	fs.StringVar(&cfg.backendURL, "backend-url", "", "Fishhawk backend URL")
	fs.StringVar(&cfg.workflow, "workflow", "", "workflow ID matching .fishhawk/workflows.yaml")
	fs.StringVar(&cfg.stage, "stage", "", "stage ID within the workflow")

	fs.StringVar(&cfg.agent, "agent", "claude-code",
		"coding-agent provider to invoke (claude-code|codex|antigravity); defaults to claude-code")
	fs.StringVar(&cfg.promptFile, "prompt-file", "",
		"path to a UTF-8 file containing the prompt; when empty the runner exits 0 without invoking the agent")
	fs.StringVar(&cfg.workingDir, "working-dir", "",
		"agent CWD; defaults to the runner's CWD")
	fs.IntVar(&cfg.maxTokens, "max-tokens", 0,
		"hard cap on agent tokens (input + output); 0 means no cap")
	fs.DurationVar(&cfg.timeout, "timeout", 0,
		"wall-clock cap on agent invocation; 0 means use server-resolved timeout from --fetch-prompt; falls back to 15m if the server also returns 0")
	fs.StringVar(&cfg.bundleOut, "bundle-out", "",
		"path to write the gzipped trace bundle (ADR-007); when empty, events go to stdout as JSONL")
	fs.StringVar(&cfg.planOut, "plan-out", "",
		"path the agent writes its plan artifact to; when set, the runner validates it against standard_v1 after a successful agent invocation. The legacy fixed path /tmp/fishhawk-plan.json is resolved to the run/stage-keyed /tmp/fishhawk-plan-<run_id>-<stage_id>.json when --run-id and --stage-id are set (#4067)")
	fs.StringVar(&cfg.constraintsFile, "constraints-file", "",
		"path to a JSON file describing the stage's constraints (forbidden_paths, allowed_paths, max_files_changed, required_outcomes); requires --check-base-ref to be useful")
	fs.StringVar(&cfg.checkBaseRef, "check-base-ref", "",
		"git ref to diff against for constraint evaluation (e.g. origin/main); when set together with --constraints-file the runner enforces post-hoc")
	fs.BoolVar(&cfg.uploadTrace, "upload-trace", false,
		"after the agent succeeds, issue a signing key from --backend-url and POST the bundle to /v0/runs/{run_id}/trace")
	fs.StringVar(&cfg.stageID, "stage-id", "",
		"stage UUID for trace upload (distinct from --stage which is the workflow-spec stage name); required with --upload-trace")
	fs.BoolVar(&cfg.fetchPrompt, "fetch-prompt", false,
		"fetch the constructed prompt from --backend-url's /v0/stages/{stage-id}/prompt before invoking the agent; --prompt-file wins when both are set, useful for local replay")
	fs.StringVar(&cfg.githubRepo, "github-repo", "",
		"GitHub repo as owner/name for the implement-stage push + PR open path; falls back to GITHUB_REPOSITORY env when empty (E22.8 / #406)")
	fs.StringVar(&cfg.baseBranch, "base-branch", "",
		"base branch for the implement-stage PR; falls back to GITHUB_REF_NAME env then to 'main' when both empty")
	fs.BoolVar(&cfg.noPR, "no-pr", false,
		"skip the implement-stage git push + PR open; the working tree stays dirty for the operator to commit themselves. Default posture for local-runner dev loops")
	fs.StringVar(&cfg.forge, "forge", forgeGitHub,
		"change-request forge for the implement-stage push + open path (github|gitlab); github (default) opens a pull request, gitlab opens a merge request (ADR-058 / E45.5)")
	fs.StringVar(&cfg.gitlabBaseURL, "gitlab-base-url", "",
		"GitLab instance root (e.g. https://gitlab.com or a self-managed https://gitlab.example.com); required when --forge=gitlab (no gitlab.com default)")
	fs.StringVar(&cfg.verifyCmd, "verify-cmd", "",
		"shell command run as the in-band test gate after the agent exits cleanly (executed via sh -c); empty means skip. Corresponds to executor.verify.command in the workflow spec.")
	fs.DurationVar(&cfg.verifyTimeout, "verify-timeout", 0,
		"wall-clock cap on the verify command; 0 means fall back to 10m inside runVerifyGate")
	fs.IntVar(&cfg.verifyMaxIterations, "verify-max-iterations", 0,
		"verify-fix loop budget; 0 (default) preserves the single-shot demote-on-failure gate. Corresponds to executor.verify.max_iterations in the workflow spec.")
	fs.BoolVar(&cfg.parallelIsolate, "parallel-isolate", false,
		"key the per-run worktree on this run's own id instead of the shared lineage root; set by the MCP fishhawk_run_children driver for concurrent decomposed children so each provisions an isolated checkout. Off (default) preserves the shared lineage-root worktree for serial drive (E24.4 / #1144)")

	if err := fs.Parse(args); err != nil {
		return cfg, err
	}

	if cfg.runID == "" {
		return cfg, fmt.Errorf("missing required --run-id")
	}
	if cfg.backendURL == "" {
		return cfg, fmt.Errorf("missing required --backend-url")
	}
	if cfg.workflow == "" {
		return cfg, fmt.Errorf("missing required --workflow")
	}
	if cfg.stage == "" {
		return cfg, fmt.Errorf("missing required --stage")
	}
	switch cfg.forge {
	case forgeGitHub:
	case forgeGitLab:
		if cfg.gitlabBaseURL == "" {
			return cfg, fmt.Errorf("--forge=gitlab requires --gitlab-base-url (no gitlab.com default)")
		}
	default:
		return cfg, fmt.Errorf("invalid --forge %q: must be %q or %q", cfg.forge, forgeGitHub, forgeGitLab)
	}
	return cfg, nil
}

// runnerVersion returns the build version pulled from
// internal/version. Wrapped as a var so tests can override it to
// simulate version mismatches without rebuilding the binary.
var runnerVersion = func() string { return version.Version }

// runnerGitSHA returns the build commit SHA pulled from
// internal/version. Wrapped as a var so tests can override it
// without rebuilding the binary, mirroring runnerVersion.
var runnerGitSHA = func() string { return version.GitSHA }
