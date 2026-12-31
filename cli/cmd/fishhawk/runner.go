package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/cli/internal/ghcomment"
	"github.com/kuhlman-labs/fishhawk/cli/internal/httpclient"
)

// runRunner dispatches to `fishhawk runner <subcommand>`. v0 ships
// exactly one verb: `runner start`. The package is structured for
// future siblings (e.g. `runner stop`, `runner doctor`) without a
// flag reshuffle.
func runRunner(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		_, _ = fmt.Fprintln(stderr, `fishhawk runner: subcommand required (start)`)
		return exitUsage
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "start":
		return runRunnerStart(rest, stdout, stderr)
	default:
		_, _ = fmt.Fprintf(stderr, "fishhawk runner: unknown subcommand %q\n", sub)
		return exitUsage
	}
}

// Forge ids the CLI recognises (E45.46 / #3463). They are the
// fishhawk-runner's `--forge` values and the backend's Run.forge
// values verbatim.
const (
	forgeGitHub = "github"
	forgeGitLab = "gitlab"
)

// runnerStartCommand is the subprocess fishhawk runner start spawns.
// Exposed as a var so tests can substitute a recording fake without
// actually running the runner binary. Production wires `exec.Command`.
var runnerStartCommand = exec.Command

// runnerBinaryResolver looks up the runner binary path. Falls back
// in order: --runner-binary flag > FISHHAWK_RUNNER_BIN env > PATH
// lookup of `fishhawk-runner`. Returns an error with a clean message
// when none resolves. Test seam via `var runnerBinaryLookPath`.
var runnerBinaryLookPath = exec.LookPath

// runnerNewClient is a test seam for runRunnerStart. Production
// wires to newClient; tests swap to point at an httptest.Server.
var runnerNewClient = newClient

// gitRemoteOriginURL returns the configured `origin` remote URL for
// the working directory (or the absolute path it resolves to). Test
// seam — production wires `git remote get-url origin`.
var gitRemoteOriginURL = func(dir string) (string, error) {
	cmd := exec.Command("git", "remote", "get-url", "origin")
	if dir != "" {
		cmd.Dir = dir
	}
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// planArtifactPath mirrors the backend's prompt.PlanArtifactPath: the
// run/stage-keyed path a plan-typed stage writes its artifact to and the
// runner reads via --plan-out (#4067). The format string is hardcoded in all
// three independent modules (backend prompt, runner planout.go, this CLI) by
// design — the same coordination as prDescriptionPath (#1777); a one-sided
// edit is caught by TestPlanArtifactPath_KeyedFormat here plus the backend
// and runner tests, which each pin the byte-identical literal for the same
// fixed ids.
func planArtifactPath(runID, stageID string) string {
	return fmt.Sprintf("/tmp/fishhawk-plan-%s-%s.json", runID, stageID)
}

// runRunnerStart implements `fishhawk runner start --run-id … --stage-id …`.
//
// The verb is intentionally thin: it gathers the operator's config
// (backend URL, token, working dir, repo, forge), composes the
// fishhawk-runner subprocess argv, spawns it, pipes its stdout and
// stderr through, and exits with the runner's exit code. Test seams
// (`runnerStartCommand`, `runnerBinaryLookPath`, `gitRemoteOriginURL`,
// `runnerNewClient`) let unit tests assert on the constructed argv
// without spawning a real subprocess.
//
// Per ADR-022's addendum (#388): local-runner runs carry
// runner_kind=local at the backend; the operator-side write tools
// minted the run with that tag via `fishhawk run start
// --runner-kind local` upstream. This verb just invokes the
// runner against an already-minted run.
//
// Forge target (E45.46 / #3463). A run row carries its forge, and a
// gitlab run must be spawned with `--forge gitlab --gitlab-base-url
// <url>` or the runner targets api.github.com for the push + MR open.
// So whenever ANY of --forge, --github-repo, or (for a gitlab target)
// --gitlab-base-url is omitted, the verb reads the run row FIRST via
// the single-run GET /v0/runs/{id} — the only route the backend
// serves forge_base_url on — and resolves each omitted value from it.
// The read is FAIL-CLOSED, symmetric with the MCP spawn producers:
// with --forge omitted an unreadable row REFUSES to spawn rather than
// defaulting to github with a warning, because a gitlab run spawned as
// github is the silent wrong-forge class this exists to close.
// Explicit flags always win over the row.
//
// Stage provider (#5095). The verb always reads the run's stage list before the
// spawn and passes the stage row's executor as --agent, resolved by
// resolveStageRunnerAgent, so it runs a stage under the same provider the local
// MCP spawn verbs do. The read is fail-closed: nothing spawns if the stage's
// provider cannot be established or is outside the closed set. The direct
// override is `fishhawk-runner --agent`, which this verb does not expose.
func runRunnerStart(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("fishhawk runner start", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cf := bindCommonFlags(fs)
	runID := fs.String("run-id", "", "Fishhawk run UUID (required)")
	stageID := fs.String("stage-id", "", "stage UUID inside the run (required)")
	workflow := fs.String("workflow", "", "workflow ID matching the run's workflow (required)")
	stage := fs.String("stage", "", "stage type (plan|implement|review) matching the workflow spec (required)")
	workingDir := fs.String("working-dir", ".", "checkout directory the agent runs in")
	githubRepo := fs.String("github-repo", "",
		"repo slug (owner/name, or the GitLab path_with_namespace); defaults to the run row's repo for a gitlab run, else auto-detected from `git remote get-url origin`")
	forgeFlag := fs.String("forge", "",
		"github | gitlab; omitted derives from the run row")
	gitlabBaseURL := fs.String("gitlab-base-url", "",
		"GitLab instance root; omitted derives from the run row's forge_base_url")
	baseBranch := fs.String("base-branch", "main",
		"base branch for the implement-stage PR (no effect when --no-pr is set)")
	noPR := fs.Bool("no-pr", false,
		"skip implement-stage push + PR open; operator commits the changes themselves (legacy local-mode behavior)")
	runnerBinary := fs.String("runner-binary", envOr("FISHHAWK_RUNNER_BIN", ""),
		"path to the fishhawk-runner binary; defaults to PATH lookup of `fishhawk-runner`")
	if err := fs.Parse(args); err != nil {
		return exitUsage
	}
	if *runID == "" || *stageID == "" || *workflow == "" || *stage == "" {
		_, _ = fmt.Fprintln(stderr, "fishhawk runner start: --run-id, --stage-id, --workflow, and --stage are required")
		fs.Usage()
		return exitUsage
	}
	switch *forgeFlag {
	case "", forgeGitHub, forgeGitLab:
	default:
		_, _ = fmt.Fprintf(stderr, "fishhawk runner start: --forge %q is not one of github, gitlab\n", *forgeFlag)
		return exitUsage
	}

	// Resolve the runner binary path. --runner-binary > FISHHAWK_RUNNER_BIN > PATH.
	binary := *runnerBinary
	if binary == "" {
		resolved, err := runnerBinaryLookPath("fishhawk-runner")
		if err != nil {
			_, _ = fmt.Fprintln(stderr, "fishhawk runner start: fishhawk-runner not found on PATH; pass --runner-binary or set FISHHAWK_RUNNER_BIN")
			return exitFailure
		}
		binary = resolved
	}

	// Pre-spawn run-row read (E45.46 / #3463). Needed whenever a
	// forge-dependent value is omitted: the forge itself, the repo
	// (the row's path_with_namespace is the only sane default for a
	// gitlab run — origin auto-detect is github.com-only), or the
	// gitlab base URL. Runs BEFORE the origin auto-detect and BEFORE
	// the argv build; all forge flags explicit → no run-row read, as
	// before. The stage read below happens either way.
	forge := *forgeFlag
	baseURL := *gitlabBaseURL
	repo := *githubRepo
	needRow := forge == "" || repo == "" || (forge == forgeGitLab && baseURL == "")
	var row *httpclient.Run
	if needRow {
		parsedRunID, perr := uuid.Parse(*runID)
		var readErr error
		if perr != nil {
			readErr = fmt.Errorf("--run-id %q is not a UUID: %w", *runID, perr)
		} else {
			rowCtx, rowCancel := context.WithTimeout(context.Background(), *cf.timeout)
			row, readErr = runnerNewClient(cf).GetRun(rowCtx, parsedRunID)
			rowCancel()
		}
		if readErr != nil {
			row = nil
			switch forge {
			case "":
				// Fail closed: never a github default with a warning.
				_, _ = fmt.Fprintf(stderr,
					"fishhawk runner start: could not read run %s to resolve its forge (%v); not spawning (a gitlab run spawned as github would target api.github.com). Pass --forge explicitly, or fix backend reachability (--backend-url / FISHHAWK_BACKEND_URL)\n",
					*runID, readErr)
				return exitFailure
			case forgeGitLab:
				// The forge is known but a gitlab spawn still needs
				// what the row would have supplied; name each
				// missing flag.
				var missing []string
				if baseURL == "" {
					missing = append(missing, "--gitlab-base-url")
				}
				if repo == "" {
					missing = append(missing, "--github-repo")
				}
				_, _ = fmt.Fprintf(stderr,
					"fishhawk runner start: could not read run %s (%v) and --forge gitlab needs %s; not spawning. Pass the flag(s) explicitly, or fix backend reachability (--backend-url / FISHHAWK_BACKEND_URL)\n",
					*runID, readErr, strings.Join(missing, " and "))
				return exitFailure
			default:
				// --forge github explicit with only --github-repo
				// omitted: the forge is known and the run-row repo
				// default is a convenience the github path never
				// had, so fall through to today's origin auto-detect.
			}
		}
	}
	if forge == "" && row != nil {
		switch row.Forge {
		case "", forgeGitHub:
			forge = forgeGitHub
		case forgeGitLab:
			forge = forgeGitLab
		default:
			// Fail closed: never fall through to a github argv for a
			// forge this CLI doesn't know (E45.59 / #3505), mirroring
			// resolveRunForgeTarget's unknown-forge arm in
			// backend/internal/mcpserver/run_stage.go.
			_, _ = fmt.Fprintf(stderr,
				"fishhawk runner start: run %s carries unknown forge %q; not spawning (this fishhawk CLI knows github and gitlab — rebuild it against the backend that minted the run, or pass --forge explicitly)\n",
				*runID, row.Forge)
			return exitFailure
		}
	}
	if forge == "" {
		forge = forgeGitHub
	}
	if forge == forgeGitLab {
		if baseURL == "" && row != nil {
			baseURL = row.ForgeBaseURL
		}
		if baseURL == "" {
			// Refuse BEFORE any spawn: the runner with --forge gitlab
			// and no base URL would refuse too, but naming both
			// remedies here saves the round trip.
			_, _ = fmt.Fprintf(stderr,
				"fishhawk runner start: run %s is a gitlab run but no GitLab base URL is known; not spawning. Pass --gitlab-base-url, or set FISHHAWKD_GITLAB_BASE_URL on fishhawkd / re-register the installation with --forge-base-url so the run row carries forge_base_url\n",
				*runID)
			return exitFailure
		}
		if repo == "" && row != nil {
			// The run row's project path is the only sane default
			// on gitlab: detectGitHubRepo parses github.com URLs
			// only and is skipped.
			repo = row.Repo
		}
	}

	// Resolve the GitHub repo. Flag wins; otherwise auto-detect
	// from `git remote get-url origin`. Auto-detect failure is a
	// soft failure — the runner can still proceed when --no-pr is
	// set (no push, no PR, no repo lookup needed). For PR-shaped
	// runs without --github-repo and no detectable origin, the
	// runner will surface its own error.
	if repo == "" && forge != forgeGitLab {
		detected, err := detectGitHubRepo(*workingDir)
		switch {
		case err == nil:
			repo = detected
		case *noPR || *stage != "implement":
			// No PR will be opened: either the operator set
			// --no-pr, or this isn't an implement stage. Repo
			// isn't required; skip silently.
		default:
			_, _ = fmt.Fprintf(stderr, "fishhawk runner start: --github-repo not set and could not detect from origin: %v\n", err)
			return exitFailure
		}
	}

	// Resolve the stage's provider from its row (#5095). Runs after the forge
	// and repo refusals and before the argv build, so a refusal here spawns
	// nothing.
	agent, err := resolveStageRunnerAgent(cf, *runID, *stageID)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "fishhawk runner start: %v\n", err)
		return exitFailure
	}

	// Build the runner argv. Mirrors the GHA action.yml's inputs
	// closely; the only differences are the local-mode flags
	// landed in E22.8 / #406.
	argv := []string{
		"--run-id", *runID,
		"--backend-url", *cf.backendURL,
		"--workflow", *workflow,
		"--stage", *stage,
		"--stage-id", *stageID,
		"--working-dir", *workingDir,
		"--fetch-prompt",
		"--upload-trace",
	}
	// For plan stages, the agent's prompt instructs it to write
	// the plan to the run/stage-keyed /tmp/fishhawk-plan-<run>-<stage>.json
	// (backend's prompt.PlanArtifactPath, #4067). The runner only
	// validates and uploads when --plan-out is set; without it the
	// agent writes the file but the stage never transitions to
	// awaiting_approval. Passing the keyed path directly keeps two
	// concurrent local plan stages off one shared file (the GHA
	// action.yml still passes the legacy fixed path, which the
	// runner itself rewrites to the same keyed path).
	if *stage == "plan" {
		argv = append(argv, "--plan-out", planArtifactPath(*runID, *stageID))
	}
	if repo != "" {
		argv = append(argv, "--github-repo", repo)
	}
	// A gitlab target rides on the runner's own --forge /
	// --gitlab-base-url flags (ADR-058 / E45.5); github emits
	// nothing new so the github argv is byte-identical to before.
	if forge == forgeGitLab {
		argv = append(argv, "--forge", forgeGitLab, "--gitlab-base-url", baseURL)
	}
	if *baseBranch != "" {
		argv = append(argv, "--base-branch", *baseBranch)
	}
	// Only implement stages produce a diff to enforce. Passing
	// --check-base-ref makes the runner emit the git_diff event the
	// backend needs to re-evaluate policy (policy_evaluated) and run
	// implement-review (#561/#585). Plan/review stages omit it. Mirrors
	// backend/cmd/fishhawk-mcp/run_stage.go — keep in sync.
	if *stage == "implement" {
		argv = append(argv, "--check-base-ref", *baseBranch)
	}
	if *noPR {
		argv = append(argv, "--no-pr")
	}
	// An empty agent (a non-agent executor or an empty ref) emits no flag, so
	// the runner keeps its default and the argv is byte-identical to before.
	if agent != "" {
		argv = append(argv, "--agent", agent)
	}

	cmd := runnerStartCommand(binary, argv...)
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	// FISHHAWK_API_TOKEN is the runner's name for the bearer
	// token; the operator's --token flag carries the same value
	// here. Pass via env (matches how Claude Code's MCP
	// registration passes the token) so the argv stays clean of
	// secrets.
	//
	// A person starts this runner for whatever attempt of the stage is current,
	// also one an earlier runner already failed in. An inherited value would name
	// another one; the last entry of a name wins.
	env := append(os.Environ(),
		"FISHHAWK_API_TOKEN="+*cf.token,
		"FISHHAWK_STAGE_EXECUTION=manual",
	)
	cmd.Env = env

	ctx, cancel := context.WithTimeout(context.Background(), *cf.timeout)
	defer cancel()
	_ = ctx // The runner manages its own timeouts via --timeout; ctx
	// is here so a future enhancement (operator Ctrl-C → propagate
	// to the runner) has a hook.

	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			// Runner ran but failed. Pass through its exit code so
			// shell scripts can branch on it (the runner uses
			// distinct codes per failure category).
			return exitErr.ExitCode()
		}
		_, _ = fmt.Fprintf(stderr, "fishhawk runner start: spawn failed: %v\n", err)
		return exitFailure
	}

	// #428: after the runner exits cleanly, post or edit the sticky
	// status comment for local-runner issue-triggered runs. Both the
	// auto-PR path and the plain stage-complete path call
	// PostOrEditStatusComment — edit-in-place makes dual calls
	// idempotent. Best-effort; failures don't affect the verb's exit code.
	parsedRunID, perr := uuid.Parse(*runID)
	var parsedStageID uuid.UUID
	var stageParseErr error
	if perr == nil {
		parsedStageID, stageParseErr = uuid.Parse(*stageID)
	}
	// The sticky status comment is posted via `gh` against
	// github.com, so a gitlab run skips both comment blocks (the
	// auto-PR path is github-only too — the runner opened the MR).
	if forge == forgeGitLab {
		return exitOK
	}
	if perr == nil && stageParseErr == nil && *stage == "implement" && !*noPR {
		clientCtx, clientCancel := context.WithTimeout(context.Background(), *cf.timeout)
		defer clientCancel()
		client := runnerNewClient(cf)
		// Fetch the run to resolve DecomposedFrom for shared-branch routing.
		// Best-effort: if the fetch fails, fall back to standalone branch naming.
		var decomposedFrom *uuid.UUID
		runRow, fetchErr := client.GetRun(clientCtx, parsedRunID)
		if fetchErr == nil {
			decomposedFrom = runRow.DecomposedFrom
		}
		// E116.48 / #6201: a run whose decomposition parent is outside this
		// token's visibility IS a child, but the server omitted the parent id,
		// so the shared parent branch cannot be derived. Falling through to
		// standalone branch naming would push the child's work to a branch no
		// fan-in reads, so the auto-PR is skipped with the remedy on stderr (no
		// ancestor id is known, so none is printed). The exit status is
		// unchanged and the status comment below still posts.
		// Fail closed on EITHER answer (D108 R5): a pre-spawn read (row) that
		// already said decomposed_from_redacted keeps the skip even when this
		// post-spawn refresh fails or answers differently.
		skipAutoPR := (row != nil && row.DecomposedFromRedacted) || (fetchErr == nil && runRow.DecomposedFromRedacted)
		var autoErr error
		if skipAutoPR {
			_, _ = fmt.Fprintln(stderr, runnerAutoPRSkippedRedactedParent)
		} else {
			_, autoErr = autoOpenPR(clientCtx, client, autoOpenPRArgs{
				WorkingDir:     *workingDir,
				RunID:          parsedRunID,
				StageID:        parsedStageID,
				GitHubRepo:     repo,
				BaseBranch:     *baseBranch,
				DecomposedFrom: decomposedFrom,
			})
		}
		if autoErr != nil {
			_, _ = fmt.Fprintf(stderr, "fishhawk runner start: auto-PR warning: %v\n", autoErr)
		} else if !skipAutoPR {
			if r := fetchRunForComment(clientCtx, client, parsedRunID); r != nil && r.RunnerKind == "local" && r.IssueContext != nil {
				if err := postOrEditStatusComment(*cf.backendURL, client.Token, r.ID.String(), r.Repo, r.IssueContext.Number); err != nil && !errors.Is(err, ghcomment.ErrGhNotInstalled) {
					_, _ = fmt.Fprintf(stderr, "fishhawk runner start: comment on issue #%d: %v\n", r.IssueContext.Number, err)
				}
			}
		}
	}
	if perr == nil {
		clientCtx, clientCancel := context.WithTimeout(context.Background(), *cf.timeout)
		defer clientCancel()
		client := runnerNewClient(cf)
		if r := fetchRunForComment(clientCtx, client, parsedRunID); r != nil && r.RunnerKind == "local" && r.IssueContext != nil {
			if err := postOrEditStatusComment(*cf.backendURL, client.Token, r.ID.String(), r.Repo, r.IssueContext.Number); err != nil && !errors.Is(err, ghcomment.ErrGhNotInstalled) {
				_, _ = fmt.Fprintf(stderr, "fishhawk runner start: comment on issue #%d: %v\n", r.IssueContext.Number, err)
			}
		}
	}
	return exitOK
}

// runnerAutoPRSkippedRedactedParent is the stderr line `runner start` prints
// when the implement auto-PR is skipped because the run's decomposition parent
// is outside the token's visibility (decomposed_from_redacted, E116.48 /
// #6201). It names no run id: the parent id is exactly what was withheld.
const runnerAutoPRSkippedRedactedParent = "fishhawk runner start: auto-PR skipped: the run's decomposition parent is outside this token's visibility, so the shared branch cannot be derived; open the PR with a token that can read the parent"

// The executor values resolveStageRunnerAgent maps. This is a hand mirror of
// stageRunnerAgent in backend/internal/mcpserver/run_stage.go and the runner's
// selectInvoker, because the CLI, backend and runner modules share no code. A
// provider added to the runner but missed here refuses loudly rather than
// choosing the wrong provider.
const (
	runnerAgentClaudeCode      = "claude-code"
	runnerAgentCodex           = "codex"
	runnerAgentAntigravity     = "antigravity"
	runnerAgentClaudeCodeAlias = "claudecode"
	stageExecutorKindAgent     = "agent"
)

// resolveStageRunnerAgent reads the run's stage list through runnerNewClient and
// returns the --agent value for stageID, or "" for no flag. Every failure is a
// refusal naming the run, the stage and a remedy: a stage whose provider cannot
// be established must not silently run under the runner default.
func resolveStageRunnerAgent(cf commonFlags, runID, stageID string) (string, error) {
	parsedRunID, err := uuid.Parse(runID)
	if err != nil {
		return "", fmt.Errorf(
			"--run-id %q is not a UUID, so the provider of stage %s cannot be read: %v; not spawning. Pass the run's UUID, or invoke fishhawk-runner directly with --agent",
			runID, stageID, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), *cf.timeout)
	defer cancel()
	stages, err := runnerNewClient(cf).ListRunStages(ctx, parsedRunID)
	if err != nil {
		return "", fmt.Errorf(
			"could not read the stages of run %s to resolve the provider of stage %s (%v); not spawning. Fix backend reachability (--backend-url / FISHHAWK_BACKEND_URL), or invoke fishhawk-runner directly with --agent",
			runID, stageID, err)
	}
	// Compare by parsed identity: uuid.Parse accepts uppercase, compact, braced
	// and urn:uuid spellings of one ID, and the runner receives the spelling the
	// caller passed. A --stage-id that does not parse matches no row, so it takes
	// the not-in-run refusal below; its zero value must not match a nil-UUID row.
	if parsedStageID, parseErr := uuid.Parse(stageID); parseErr == nil {
		for _, stage := range stages.Items {
			if stage.ID == parsedStageID {
				return stageRunnerAgent(runID, stageID, stage.Executor)
			}
		}
	}
	return "", fmt.Errorf(
		"stage %s is not in run %s, so its provider cannot be read; not spawning. Pass the --stage-id of a stage in this run, or invoke fishhawk-runner directly with --agent",
		stageID, runID)
}

// stageRunnerAgent maps a stage row's executor to a --agent value. A non-agent
// kind or an empty ref returns "": no flag, so the runner keeps its default.
// An empty ref on an agent stage is the legacy default-spawn residual, a row
// that never declared a provider. claude-code, codex, and antigravity return
// themselves and the claudecode alias returns claude-code. Anything else
// refuses. A run keeps the workflow it was admitted with, so the remedy is the
// workflow source for a new run, or the direct runner override for this stage.
func stageRunnerAgent(runID, stageID string, ex httpclient.StageExecutor) (string, error) {
	if ex.Kind != stageExecutorKindAgent {
		return "", nil
	}
	switch ref := strings.TrimSpace(ex.Ref); ref {
	case "":
		return "", nil
	case runnerAgentClaudeCode, runnerAgentCodex, runnerAgentAntigravity:
		return ref, nil
	case runnerAgentClaudeCodeAlias:
		return runnerAgentClaudeCode, nil
	default:
		return "", fmt.Errorf(
			"unsupported_executor_agent: run %s stage %s declares executor agent %q; supported providers are %s, %s, and %s; not spawning. Correct executor.agent in the workflow source and start a new run (a run keeps the workflow it was admitted with), or invoke fishhawk-runner directly with --agent to run this stage under a supported provider",
			runID, stageID, ref, runnerAgentClaudeCode, runnerAgentCodex, runnerAgentAntigravity)
	}
}

// detectGitHubRepo runs `git remote get-url origin` in workingDir
// and parses the URL into owner/name form. Handles both HTTPS and
// SSH remote shapes. Empty workingDir means the CLI's CWD.
//
// Returns ErrGitRemoteParse when the URL doesn't look like a
// GitHub repo URL — callers branch on this to decide whether to
// fall back (when --no-pr is set, repo isn't strictly required).
func detectGitHubRepo(workingDir string) (string, error) {
	raw, err := gitRemoteOriginURL(workingDir)
	if err != nil {
		return "", fmt.Errorf("`git remote get-url origin`: %w", err)
	}
	owner, name, err := parseGitHubRemote(raw)
	if err != nil {
		return "", err
	}
	return owner + "/" + name, nil
}

// parseGitHubRemote turns a remote URL into (owner, name).
// Recognizes:
//
//	https://github.com/owner/name(.git)
//	https://github.com/owner/name(/)
//	git@github.com:owner/name(.git)
//	ssh://git@github.com/owner/name(.git)
//
// Returns an error for other hosts (non-github.com) so a customer
// with a self-hosted GHES instance gets a clear "this URL isn't
// github.com" failure rather than a malformed owner/name.
func parseGitHubRemote(raw string) (owner, name string, err error) {
	s := strings.TrimSpace(raw)
	switch {
	case strings.HasPrefix(s, "https://github.com/"):
		s = strings.TrimPrefix(s, "https://github.com/")
	case strings.HasPrefix(s, "git@github.com:"):
		s = strings.TrimPrefix(s, "git@github.com:")
	case strings.HasPrefix(s, "ssh://git@github.com/"):
		s = strings.TrimPrefix(s, "ssh://git@github.com/")
	default:
		return "", "", fmt.Errorf("remote (%s) is not a plain github.com URL (https://github.com/owner/name or git@github.com:owner/name, without a user name or token)", describeGitOrigin(raw))
	}
	s = strings.TrimSuffix(s, "/")
	s = strings.TrimSuffix(s, ".git")
	parts := strings.SplitN(s, "/", 2)
	// The name is shown and passed on, so all of the remote must parse: a
	// "?private_token=…" would otherwise become part of it.
	if _, _, ok := gitOrigin(raw); !ok || len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", fmt.Errorf("remote (%s) is not owner/name", describeGitOrigin(raw))
	}
	return parts[0], parts[1], nil
}
