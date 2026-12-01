package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// DispatchStageInput is the fishhawk_dispatch_stage tool's input schema
// (#1232). It is the run_stage-shaped subset needed to SPAWN a stage: it
// carries EVERY argv-affecting field fishhawk_run_stage composes into the
// runner argv — run_id, stage_id, workflow, stage, working_dir, github_repo,
// base_branch, push_and_open_pr, runner_binary — so composeRunnerArgv produces
// byte-identical argv for both verbs (including the plan-only --plan-out and
// the implement-only --check-base-ref, which are derived from `stage` +
// `base_branch`). Only `verbose` is omitted: it shapes the post-run event list
// a detached call never returns.
type DispatchStageInput struct {
	RunID         string `json:"run_id" jsonschema:"Fishhawk run UUID minted by fishhawk_start_run"`
	StageID       string `json:"stage_id,omitempty" jsonschema:"stage UUID inside the run; optional — when omitted it is auto-resolved from (run_id, stage type), same as fishhawk_run_stage"`
	Workflow      string `json:"workflow" jsonschema:"workflow ID matching the run's workflow"`
	Stage         string `json:"stage" jsonschema:"stage type: plan | implement | review | acceptance. dispatch is the DEFAULT verb for a local acceptance stage (E31.9) — it validates against a running preview/target instance and runs long, so non-blocking dispatch keeps the session free; no new argv (composeRunnerArgv passes --stage through, and acceptance takes neither --plan-out nor --check-base-ref)"`
	WorkingDir    string `json:"working_dir,omitempty" jsonschema:"checkout the agent runs in. OPTIONAL when the run carries a start_run binding (E66.42 / #2482): omit it to INHERIT the bound checkout. An explicit value is an override and must match the binding after path cleaning — a conflicting value is refused. Over the HTTP MCP transport (fishhawkd's /mcp route, or fishhawk-mcp --transport http) an omitted-and-unbound or relative value is refused — the server's cwd is the daemon's own checkout. On the stdio transport an omitted-and-unbound value defaults to the client-spawned process's own directory (resolved to an absolute path) Over the HTTP MCP transport the path must resolve inside an operator-configured allowed checkout root (fishhawkd --mcp-allowed-roots / FISHHAWKD_MCP_ALLOWED_ROOTS, fishhawk-mcp --allowed-roots / FISHHAWK_MCP_ALLOWED_ROOTS); a path outside every root — or any path at all when no root is configured — is refused path_outside_allowed_roots. The INHERITED binding is confined identically, so a bound checkout stays usable exactly when it is itself inside a root."`
	GitHubRepo    string `json:"github_repo,omitempty" jsonschema:"repo slug (owner/name, or the GitLab path_with_namespace); defaults to the run row's repo for a gitlab run, else auto-detected from working_dir's origin remote when empty"`
	BaseBranch    string `json:"base_branch,omitempty" jsonschema:"base branch for the stage; when omitted, the run's forge default_branch (GET /v0/runs/{run_id}); an omitted base_branch on a run whose default branch is unresolved is REFUSED naming default_branch_unresolved_reason (a gitlab run always reports forge_unsupported, so pass it). It applies even when push_and_open_pr is false — the runner passes --base-branch (and --check-base-ref for every implement stage) unconditionally and provisions the run worktree from it. On a DEPENDENT decomposition child the host-dispatch marker's base_branch (the parent's consolidated branch, #2363) wins over this value and over the default branch, and the marker refuses wave_not_integrated until the predecessor slices are merged"`
	PushAndOpenPR *bool  `json:"push_and_open_pr,omitempty" jsonschema:"when true, the implement stage pushes and opens a PR. Defaults to TRUE for the MCP-driven local loop (ADR-031 Phase 1), same as fishhawk_run_stage. A bare omitted value resolves to true. On a STANDALONE implement stage false is supported and unchanged (the E22.8/#406 commit-yourself flow): the agent's work is left in the working tree for the operator to commit, and the stage settles on its trace upload. On a DECOMPOSITION CHILD or a FIX-UP pass false is REFUSED (#2691), because those stages settle on a push this flag suppresses — use fishhawk_run_children for a decomposition child, and re-dispatch without push_and_open_pr=false for a fix-up"`
	RunnerBinary  string `json:"runner_binary,omitempty" jsonschema:"path to fishhawk-runner; on stdio resolved in order: this input, FISHHAWK_RUNNER_BIN env, fishhawk-runner sibling to this binary, then PATH. Over the HTTP MCP transport a supplied value is refused runner_binary_not_allowed_over_http and the daemon resolves only from its own FISHHAWK_RUNNER_BIN, sibling, then PATH"`
	AutoPreview   bool   `json:"auto_preview,omitempty" jsonschema:"ACCEPTANCE STAGE ONLY (inert on every other stage): stand the acceptance preview target up as part of this dispatch instead of provisioning it by hand first. It sets FISHHAWK_ACCEPTANCE_PREVIEW_CMD=\"scripts/dev preview\" AND FISHHAWK_ACCEPTANCE_PREVIEW_TEARDOWN_CMD=\"scripts/dev preview-down\" on the SPAWNED RUNNER, so the runner performs the bring-up through its existing provision -> readiness -> identity -> teardown pipeline (docs/acceptance-preview.md) and tears the preview down on every exit path, and this verb still returns the durable handle immediately. An operator-set value of EITHER variable in this process ALWAYS wins and is passed through unchanged; the teardown default is injected only when the provision default is (an operator provision hook keeps ownership of its own teardown). Defaults to false, which resolves the preview command from the environment exactly as before"`
}

// DispatchStageOutput is the non-blocking dispatch handle (#1232). Unlike
// RunStageOutput it carries NO events/diff/next_actions — the call returns
// before the stage runs, so the operator polls fishhawk_get_run_status on the
// (run_id, stage_id) handle to terminal. StageWaitStatus is the freshly
// classified (expected non-terminal) wait status with poll_interval_seconds;
// LogPath points at the detached runner's redirected stdout/stderr (a local
// diagnostic only — the durable record is the backend + signed trace).
type DispatchStageOutput struct {
	RunID              string           `json:"run_id" jsonschema:"the run UUID the stage was dispatched on (the durable ADR-037 handle, with stage_id)"`
	StageID            string           `json:"stage_id" jsonschema:"the resolved stage UUID the runner was spawned against (the durable ADR-037 handle, with run_id)"`
	ResolvedWorkingDir string           `json:"resolved_working_dir,omitempty" jsonschema:"the absolute checkout directory the runner was spawned against, after transport-conditional working_dir resolution (#2479). Echoed so a wrong checkout is visible in the tool result rather than discovered from a contaminated diff"`
	StageWaitStatus    *StageWaitStatus `json:"stage_wait_status,omitempty" jsonschema:"the freshly-dispatched stage's execution wait status (normally pending/running, carrying poll_interval_seconds); poll fishhawk_get_run_status on that cadence to terminal — the cadence there is derived from the approved plan's predicted runtime and the stage's elapsed time, so it widens as the run progresses rather than staying flat. Omitted (with a warning) when the post-dispatch stage fetch failed"`
	RunURL             string           `json:"run_url,omitempty" jsonschema:"direct link to the run-detail view"`
	LogPath            string           `json:"log_path,omitempty" jsonschema:"path to the detached runner's redirected stdout/stderr log on the MCP host (a diagnostic only; the durable record is the backend state + the signed trace bundle)"`

	// NextStep points at the terminal wait to make on the handle this dispatch
	// just returned (#2491): fishhawk_await_stage with (run_id, stage_id, stage)
	// pre-filled. Populated on every successful dispatch so the handle comes with
	// the call to make on it. Left nil on the NeedsTarget pre-spawn refusal — no
	// runner was spawned, so there is nothing to await.
	NextStep *SuggestedAction `json:"next_step,omitempty" jsonschema:"the single terminal wait to call on the returned (run_id, stage_id) handle: fishhawk_await_stage, params pre-filled. Absent on the needs_target pre-spawn refusal (no runner was spawned)"`

	// ConcurrencySlot is the local concurrency-slot state (#3964 / ADR-087):
	// on a QUEUED dispatch, status awaiting_concurrency_slot with position,
	// holders and waiter (started | already_waiting) — no runner was spawned;
	// on a grouped admission, the group/limit/queued_before block. Every
	// host-dispatched agent stage now holds the host capacity group (#4241),
	// so it is absent only when the server runs no concurrency store.
	ConcurrencySlot *StageConcurrency `json:"concurrency_slot,omitempty" jsonschema:"local concurrency-slot state. status awaiting_concurrency_slot means the dispatch was QUEUED behind this host's slot holders and NO runner was spawned: this session's slot waiter (waiter started | already_waiting) spawns it on admission, so call next_step fishhawk_await_stage. On an immediate grouped admission it carries group, limit and queued_before (the stage-type group when the set has one, else host:<host>:capacity). Absent only when the server runs no concurrency store"`

	Warnings []string `json:"warnings,omitempty"`

	// NeedsTarget is the pre-spawn acceptance refusal (E48.6 / #1953): set only
	// when the acceptance-admission endpoint reported the plan needs live
	// validation against a declared target and the verb-side probe found that
	// target unreachable or stale. No spawn evidence was recorded and no runner
	// was spawned — the stage stays awaiting_host_dispatch for a clean
	// re-dispatch once the operator brings up the target at the named head SHA.
	NeedsTarget *AcceptanceNeedsTarget `json:"needs_target,omitempty" jsonschema:"present when the acceptance target is unreachable or stale, so no runner was dispatched. Names the target_host and expected_head_sha to provision (remediation), then re-dispatch. The stage remains awaiting_host_dispatch"`
}

// dispatchStageSourceTag is the run_auto_driven source that distinguishes a
// manual fishhawk_dispatch_stage spawn-evidence row from the driver's own
// (driveSourceTag). Caller identity lives ONLY in source — the action value is
// the shared canonical autoDriveDispatchActionName for both callers (#1905).
const dispatchStageSourceTag = "fishhawk_dispatch_stage"

// dispatchSpawnDetached is fishhawk_dispatch_stage's detached-spawn seam (#2630).
// Production points at the real spawnRunnerStageDetached; a test overrides it
// (serially, with cleanup — the mcpserver tests run without t.Parallel, the same
// posture runStageCommand/runStageLookPath use) to observe the arguments this verb
// threads into the spawn without launching a runner. It is READ synchronously
// inside dispatchStage before the call returns, so — unlike the reaper's
// reapProbeBackoff — no goroutine reads it after the verb returns, and a serial
// test override cannot race a leaked reaper. The concurrency-slot waiter
// (#3964) receives it as a captured value (slotWaiterSpec.spawn), never by
// reading this var from its goroutine; fishhawk_run_stage's queued arm
// (#3969) captures it the same way, because its blocking spawn cannot outlive
// the call. Kept SEPARATE from the drive loop's
// r.driveSpawn field so a manual dispatch stays distinguishable from a drive-loop
// spawn in the shared-fake recovery tests.
var dispatchSpawnDetached = spawnRunnerStageDetached

// autoDriveRecordableStage reports whether a manual-dispatch stage type is in
// the /auto-drive/acts endpoint's closed dispatch-stage set (plan|implement|
// acceptance). A review dispatch is NOT recordable — the endpoint would 400 an
// unknown stage, and the driver never host-dispatches review stages anyway.
func autoDriveRecordableStage(stage string) bool {
	switch stage {
	case "plan", "implement", "acceptance":
		return true
	default:
		return false
	}
}

// registerDispatchStage wires the fishhawk_dispatch_stage tool (#1232).
func registerDispatchStage(srv *mcp.Server, resolver *runResolver) {
	mcp.AddTool(srv, &mcp.Tool{
		Name: "fishhawk_dispatch_stage",
		Description: strings.TrimSpace(`
Dispatch one stage of a run NON-BLOCKING. Use this instead of
fishhawk_run_stage when you need a SINGLE MCP session to both await a stage
and decide a mid-stage scope amendment in-band — it is the SDK-independent
non-blocking half of the ADR-037 (#879/#880) poll-to-terminal contract
(#1232), the durable answer to the #1189 amendment-timeout that superseded
the interim "fishhawk run auto-decide" second channel (#1233/#1234), since
removed (#1554).

It spawns the fishhawk-runner binary on the operator's host DETACHED (its own
process group; output redirected to a per-run log file; a reaper goroutine
collects the exit) and returns the durable (run_id, stage_id) handle plus a
non-terminal stage_wait_status IMMEDIATELY instead of blocking to terminal.

Workflow after dispatch:

  1. fishhawk_dispatch_stage --stage implement ...   (returns the handle now)
  2. fishhawk_await_stage --stage implement ...      (one wait on the handle —
     returned as next_step, pre-filled with run_id + stage_id). It releases on
     EITHER release condition: the stage settles, or the agent files a
     mid-stage scope amendment (#2588). Hand-polling fishhawk_get_run_status on
     the advertised poll_interval_seconds is the documented fallback, not the
     primary path.
  3. on an "amendment_pending" release, call fishhawk_decide_scope_amendment —
     the amendment row and a pre-filled next_step ride out on that response, so
     no companion fishhawk_list_scope_amendments poll is needed. Decide before
     the runner's ` + amendmentPollWindowAdjective() + ` amendment window elapses, and no failed-stage retry
     is needed. Then re-arm fishhawk_await_stage for the settlement.

This is the DEFAULT verb for a local IMPLEMENT stage (#1247): the implement
stage is the one stage type that can file a mid-stage scope amendment, and a
blocking fishhawk_run_stage holds the session so the amendment cannot be
decided in-band. When you drive an implement stage, reach for dispatch first.
fishhawk_run_stage is the synchronous-with-progress opt-in — the right verb for
plan/review stages, or the compact one-shot for an implement stage when a
mid-stage amendment is impossible — and it blocks to terminal returning the
full events list, diff_summary, and next_actions in one call.

The real trade-off, stated plainly: dispatch's advantage is that in-band
mid-stage scope-amendment channel, NOT the non-blocking part. A client that
BACKGROUNDS long tool calls already gets clean async semantics from the
blocking verbs (fishhawk_run_stage / fishhawk_run_children) for free — so such
a client should not reach for dispatch just to wait. When you do dispatch,
fishhawk_await_stage is the single wait to call on the handle; it needs no poll
loop, and since #2588 it OBSERVES that amendment channel — it releases with
status "amendment_pending" carrying the amendment row, so the channel this verb
exists to enable no longer requires hand-polling to see.

For a local ACCEPTANCE stage, auto_preview=true collapses the
provision-then-re-dispatch dance into ONE call (E68.43 / #3321): it sets
FISHHAWK_ACCEPTANCE_PREVIEW_CMD and its teardown counterpart
FISHHAWK_ACCEPTANCE_PREVIEW_TEARDOWN_CMD on the spawned runner (#3394), which
brings the target up itself through its existing provision/readiness/identity
pipeline and tears it down afterwards, so a dispatch against a stale or absent
preview returns a spawned handle instead of a needs_target park. An
operator-set value of either variable wins over the built-in default, the
teardown default is injected only alongside the provision default, and the
flag is inert on every non-acceptance stage. When
a dispatch DOES park at needs_target, the refusal now names the exact bring-up
command to run.

Local concurrency slots (#3964 / ADR-087, host capacity ADR-094 D4 / #4241):
every host-dispatched plan, implement, acceptance and verify pass holds one
slot of host:<host>:capacity, and so do agent
review stages and any other agent-executed host-dispatched stage. Beside
ADR-094 D6 (#4242): D6's account:<provider>/<account>:review group admits
fishhawkd's own review rounds, which run as fishhawkd goroutines and hold no
host capacity slot; specialist jobs admit through local-verify:<host> and hold
no host capacity slot either. The server governs the capacity (ADR-094 A5):
this process's FISHHAWK_HOST_CAPACITY is sent but ignored for admission; the
host dispatcher's fresh heartbeat declaration governs, else fishhawkd's
--default-host-capacity, else 3. A differing sent value only earns a
capacity_warning, which every host-spawn verb surfaces in its warnings. An
implement also holds local-implement:<host> (limit 1;
a workflow-v2 stage "concurrency" block raises it with {limit: N}, and a
dispatcher-declared host_implement_limit caps it, never raising it), and a
merge-candidate VERIFY-ONLY pass (ADR-090/ADR-092 D3: a live
stage_merge_candidate_verify_triggered row, no agent) holds local-verify:<host>
(its governing limit, ADR-094 A6: the dispatcher's declared host_group_limits
verify entry, else fishhawkd's --default-host-group-limit, else 1), never
behind a queued full implement on that group; fix-ups and
conflict-resolution re-opens stay in local-implement. A declared concurrency
block ADDS groups to these defaults. On capacity an earlier queued stage
reserves a slot only while it is capacity-bound (every other group of its
set would admit it now) and is never a FIFO barrier there, so capacity
blocks only when holders plus earlier capacity-bound reservations reach the
limit, and a plan, acceptance or verify pass queues only then. A stage
queued only on another group reserves no capacity slot (ADR-094 A4).
Example: at capacity 3 with implement limit 2, two holding implements and
any number of queued implements leave one capacity slot for a plan,
acceptance or verify pass.
Acceptance also serializes on its shared preview slot. When a group is full,
the dispatch is QUEUED, not refused: NO runner is spawned, the stage
stays awaiting_host_dispatch, and the result carries concurrency_slot (status
awaiting_concurrency_slot, position, holders, waiter). This session's slot
waiter then re-polls every 5s and spawns the runner when a slot frees (for up
to 3 hours); the queue is FIFO per stage-type group across every session on
the host. Call the
returned next_step fishhawk_await_stage — it holds through the queue while the
waiter is live. The waiter lives in this MCP process: if the process exits (a
shim hot-swap or /mcp), the queue row goes stale after 60s and the stage must
be re-dispatched. Every host-spawn verb queues the same way (#3969):
fishhawk_run_stage returns outcome awaiting_concurrency_slot,
fishhawk_drive_run stops awaiting_concurrency_slot, and fishhawk_run_children
marks the child queued; in each case this session's slot waiter spawns the
runner on admission. For plan and acceptance stages a queue happens only when
holders plus earlier capacity-bound reservations reach the limit. An invalid FISHHAWK_HOST_CAPACITY fails every
dispatch closed before the marker (no spawn); fishhawk_doctor's host_capacity
rung names it.

Decomposition children (#5299): prefer fishhawk_run_children, the parent's
fan-out verb, for a decomposition child. If you dispatch one here, a DEPENDENT
child (a non-empty depends_on) spawns against the host-dispatch marker's
base_branch, the parent's consolidated branch, when the server names one, or
is refused: the marker answers wave_not_integrated until the predecessor
slices are merged, and NO runner is spawned. The marker's base wins over the
base_branch input and over the run's default branch.

Requires the fishhawk-runner binary to resolve on the MCP server's host,
exactly like fishhawk_run_stage (this tool is local-only by design, ADR-024 Q5).
A future native MCP Tasks mode would layer onto this same handle, but it is
unavailable today — the io.modelcontextprotocol/tasks extension (SEP-2663)
is experimental and unimplemented in the pinned go-sdk (go-sdk#626).
`),
	}, resolver.dispatchStage)
}

// dispatchStage is the tool handler. It reuses fishhawk_run_stage's input
// validation, stage-id resolution, runner-binary resolution, repo detection,
// and argv composition, but spawns the runner DETACHED and returns the durable
// handle immediately (#1232).
func (r *runResolver) dispatchStage(ctx context.Context, _ *mcp.CallToolRequest, in DispatchStageInput) (*mcp.CallToolResult, DispatchStageOutput, error) {
	// (1) Input validation, mirroring runStage.
	if in.RunID == "" || in.Workflow == "" || in.Stage == "" {
		return nil, DispatchStageOutput{}, errors.New("run_id, workflow, and stage are all required")
	}
	runUUID, err := uuid.Parse(in.RunID)
	if err != nil {
		return nil, DispatchStageOutput{}, fmt.Errorf("run_id %q is not a valid UUID: %w", in.RunID, err)
	}

	// Confinement of the SUPPLIED working_dir (E66.63 / #3589), placed here —
	// ahead of EVERY backend read — so a refusal dials nothing at all. The
	// resolveWorkingDir chokepoint confines it again (and is what confines the
	// E66.42 INHERITED binding, which is only knowable after the run read), so
	// this early guard and the chokepoint are independent controls: deleting
	// either leaves the other's counterfactual red.
	if cerr := r.confinePath("working_dir", in.WorkingDir); cerr != nil {
		return nil, DispatchStageOutput{}, cerr
	}
	// runner_binary is refused over HTTP (E66.64 / #4476), here — ahead of
	// every backend read and the host-dispatch marker — so the refusal commits
	// nothing; resolveRunnerBinary refuses it again as the chokepoint.
	if rerr := r.refuseHTTPRunnerBinary(in.RunnerBinary); rerr != nil {
		return nil, DispatchStageOutput{}, rerr
	}
	pushAndOpenPR := in.PushAndOpenPR == nil || *in.PushAndOpenPR
	if in.StageID != "" {
		if _, perr := uuid.Parse(in.StageID); perr != nil {
			return nil, DispatchStageOutput{}, fmt.Errorf("stage_id %q is not a valid UUID: %w", in.StageID, perr)
		}
	}

	// (1z) Resolve working_dir transport-conditionally BEFORE any guard, record,
	// marker write or spawn (#2479). Ordering is load-bearing: the refusal must
	// commit no state, so an omitted/relative working_dir over HTTP fails with a
	// clean error and the stage stays parked, never a marker flipped forward with
	// no runner behind it. Run-aware (E66.42 / #2482): an omitted parameter
	// inherits the run's start_run binding; a conflicting explicit value is
	// refused; a run-read failure fails closed over HTTP.
	workingDir, err := r.resolveWorkingDirForRun(ctx, runUUID, in.WorkingDir)
	if err != nil {
		return nil, DispatchStageOutput{}, err
	}

	// (1a) Pre-dispatch runner_kind mismatch guardrail (#1355). A host
	// dispatch always spawns a LOCAL runner, so reject one against a run
	// already LOCKED to runner_kind=github_actions BEFORE the runner spawns.
	// Engages only on the locked state (un-resolved runs auto-resolve to
	// local on first dispatch); fails OPEN on a GetRun error.
	guardWarnings, guardErr := r.guardHostDispatch(ctx, runUUID)
	if guardErr != nil {
		return nil, DispatchStageOutput{}, guardErr
	}

	// (1b) Forge target (E45.46 / #3463), the parity mirror of the run_stage
	// call site: the ONE single-run read every spawn producer routes through,
	// FAIL CLOSED before RecordAutoDriveAct, the host-dispatch marker and the
	// spawn, so a refusal commits no state and spawns nothing.
	forgeTarget, err := r.resolveRunForgeTarget(ctx, runUUID)
	if err != nil {
		return nil, DispatchStageOutput{}, err
	}

	// (2) Resolve the stage id from (run_id, stage type) — the same
	// belongs-to-run-validating resolver fishhawk_run_stage uses.
	resolvedStage, err := r.resolveStage(ctx, runUUID, in.Stage, in.StageID)
	if err != nil {
		return nil, DispatchStageOutput{}, err
	}
	resolvedStageID := resolvedStage.ID

	// (2a) Sibling-in-flight admission guard (#1872). Refuse a host dispatch
	// while another stage of the run is dispatched/running (or the target
	// itself is running), so a second local runner cannot rotate the signing
	// key out from under an in-flight sibling. Allows the target's own
	// 'dispatched' park state (retry/fixup re-dispatch); fails OPEN on a
	// stage-list read error. Any fail-open warning merges into warnings below.
	siblingWarnings, siblingErr := r.guardSiblingStageInFlight(ctx, runUUID, resolvedStageID)
	if siblingErr != nil {
		return nil, DispatchStageOutput{}, siblingErr
	}

	// (2b) push_and_open_pr=false decomposition-child guard (#2691). A child's
	// implement stage settles on its shared-branch push, which this flag
	// suppresses, so the stage would strand in `running`. The ORDERING is
	// load-bearing: this sits before RecordAutoDriveAct, before
	// HostDispatchStage and before dispatchSpawnDetached, so a refusal commits
	// NO state and spawns NOTHING and the stage stays parked for a clean
	// re-dispatch. Fails OPEN on a GetRun error (the runner-side pre-agent
	// refusal is the backstop). Its warnings merge into warnings below.
	noPRWarnings, noPRErr := r.guardNoPRImplement(ctx, runUUID, in.Stage, pushAndOpenPR)
	if noPRErr != nil {
		return nil, DispatchStageOutput{}, noPRErr
	}

	// (2c) Runner self-host bootstrap advisory (#3086). When the run's declared
	// plan scope changes fishhawk-runner itself, warn that the dispatched stage
	// runs bin/fishhawk-runner built from main (still carrying the defect the run
	// fixes) and point at the documented rebuild escape in runner/README.md. It is
	// placed with the other pre-spawn guards purely so the advisory rides the same
	// warnings accumulator below — it can NEVER block (no error return), so it
	// needs no error branch. COST: up to (2 plan-resolution reads + 1 GetRun) per
	// visited run, capped at retryPlanChainDepth, and ZERO reads on a plan-stage
	// dispatch.
	selfHostWarnings := r.guardRunnerSelfHost(ctx, runUUID, in.Stage)

	// Seeded with any guard fail-open warning from step (1a) and (2a).
	warnings := append(append(append(guardWarnings, siblingWarnings...), noPRWarnings...), selfHostWarnings...)

	// Steps (3)-(5a') build the spawn inputs in ONE closure (#3964): it runs
	// once here, before the marker, so bad inputs still fail fast, and the
	// concurrency-slot waiter runs it AGAIN at admission, so a queued stage
	// spawns with the runner binary, argv and env (current token) of that
	// moment rather than of queue time.
	prepareSpawn := func() (dispatchSpawnPlan, error) {
		var plan dispatchSpawnPlan
		// (3) Resolve the runner binary (input (stdio only) > env > sibling > PATH > error).
		binary, err := r.resolveRunnerBinary(in.RunnerBinary)
		if err != nil {
			return plan, err
		}
		plan.binary = binary

		// (4) Resolve the GitHub repo with the same soft-fail rule run_stage uses:
		// push_and_open_pr=false makes a missing repo a warning, not an error.
		// A gitlab run defaults an omitted github_repo to the run row's project
		// path BEFORE the github.com-only origin auto-detect (E45.46 / #3463).
		repo := in.GitHubRepo
		if repo == "" && forgeTarget.Forge == startRunForgeGitLab {
			repo = forgeTarget.Repo
		}
		if repo == "" {
			detected, derr := runStageDetectGitHubRepo(workingDir)
			switch {
			case derr == nil:
				repo = detected
			case pushAndOpenPR:
				return plan, fmt.Errorf(
					"github_repo not set and could not detect from origin (push_and_open_pr requires a repo): %w", derr)
			default:
				plan.warnings = append(plan.warnings,
					fmt.Sprintf("github_repo not set and origin auto-detect failed (%v); proceeding without push.", derr))
			}
		}

		// (5) Compose the runner argv via the shared composer so the dispatched
		// argv is byte-identical to fishhawk_run_stage's for the same input. An
		// unsupported executor agent refuses here (#5095): this closure's first
		// run precedes acceptance admission, the record-act and the marker, so the
		// refusal commits no state and spawns nothing.
		baseBranch, err := forgeTarget.resolveSpawnBaseBranch(runUUID, in.BaseBranch)
		if err != nil {
			return plan, err
		}
		runStageIn := RunStageInput{
			RunID:         in.RunID,
			StageID:       in.StageID,
			Workflow:      in.Workflow,
			Stage:         in.Stage,
			WorkingDir:    workingDir,
			GitHubRepo:    in.GitHubRepo,
			BaseBranch:    in.BaseBranch,
			PushAndOpenPR: in.PushAndOpenPR,
			RunnerBinary:  in.RunnerBinary,
		}
		plan.argv, err = r.composeStageRunnerArgv(runStageIn, resolvedStage, repo, baseBranch, pushAndOpenPR, forgeTarget)
		if err != nil {
			return plan, err
		}
		plan.env = append(os.Environ(), "FISHHAWK_API_TOKEN="+r.api.token)

		// (5a') auto_preview (E68.43 / #3321). ONE resolution feeds BOTH the gate's
		// proceed decision (5b' below) and the spawn-env injection here, so the gate
		// can never proceed on a command the runner was never handed. The
		// acceptance-stage conjunct confines the flag: it is inert on every other
		// stage type. An operator-set FISHHAWK_ACCEPTANCE_PREVIEW_CMD resolves with
		// source "env" and is ALREADY in os.Environ() above, so nothing is appended
		// and the operator's value is passed through unchanged.
		//
		// The TEARDOWN counterpart rides the same resolution (#3394): the built-in
		// `scripts/dev preview-down` is injected ONLY when the provision resolved to
		// the built-in default (provisionSource "auto_preview"), never keyed on the
		// raw flag — an operator provision hook keeps ownership of its own teardown,
		// because the default teardown only knows how to take down what the default
		// provision stood up. An operator-set teardown resolves with source "env",
		// is already in os.Environ(), and passes through unchanged. Without this
		// pairing the runner emitted acceptance_preview_teardown_missing and leaked
		// the preview fishhawkd on the target port (observed on #3328).
		//
		// LOCAL-ONLY BY CONSTRUCTION — recorded here so the next reader need not
		// re-derive it (#3321 operator constraint item 2). This verb's ONLY spawn is
		// dispatchSpawnDetached (below), whose production value is
		// spawnRunnerStageDetached, which opens `cmd := runStageCommand(binary,
		// argv...)` / `cmd.Env = env` (run_stage.go) — an os/exec of the runner
		// binary on the MCP server's OWN host. There is no remote-dispatch branch
		// anywhere in this verb; its tool description says so ("this tool is
		// local-only by design, ADR-024 Q5"), and guardHostDispatch already REFUSED,
		// before any spawn, a run locked to a KNOWN non-host-dispatched kind
		// (KindHostDispatched returns (false, true) for github_actions and
		// gitlab_ci). So a runner_kind conjunct here would be redundant: "local" is a
		// property of the SPAWN PATH, not of the run's runner_kind field. RESIDUAL,
		// stated rather than glossed: guardHostDispatch deliberately ALLOWS an
		// un-resolved run (so #1346's first-dispatch auto-resolve can fire) and an
		// unknown locked kind — but in BOTH cases the spawn is still the local exec
		// above, so the injected command still reaches a local runner running from
		// workingDir. TestDispatchStage_AutoPreviewCannotReachNonLocalRunnerKind is
		// the regression alarm if a remote-dispatch branch is ever added here.
		previewCmd, previewSource := resolveAcceptancePreviewCmd(r.getenv, in.AutoPreview && in.Stage == "acceptance")
		plan.previewCmd, plan.previewSource = previewCmd, previewSource
		if previewSource == "auto_preview" {
			plan.env = append(plan.env, acceptancePreviewCmdEnv+"="+previewCmd)
			teardownCmd, teardownSource := resolveAcceptancePreviewTeardownCmd(r.getenv, previewSource)
			teardownNote := fmt.Sprintf("%s was not set in this process, so the built-in default applies", acceptancePreviewCmdEnv)
			switch teardownSource {
			case "auto_preview":
				plan.env = append(plan.env, acceptancePreviewTeardownCmdEnv+"="+teardownCmd)
				teardownNote += fmt.Sprintf("; %s was not set either, so its built-in counterpart is injected alongside", acceptancePreviewTeardownCmdEnv)
			case "env":
				teardownNote += fmt.Sprintf("; the operator-set %s is passed through unchanged", acceptancePreviewTeardownCmdEnv)
			}
			plan.warnings = append(plan.warnings, fmt.Sprintf(
				"auto_preview: the spawned runner will run %q in %s to provision the acceptance target before validating, and %q to tear it down afterwards on every exit path (%s).",
				previewCmd, workingDir, teardownCmd, teardownNote))
		}
		return plan, nil
	}
	spawnPlan, err := prepareSpawn()
	if err != nil {
		return nil, DispatchStageOutput{}, err
	}
	warnings = append(warnings, spawnPlan.warnings...)
	previewCmd, previewSource := spawnPlan.previewCmd, spawnPlan.previewSource

	// (6) Spawn DETACHED — start and return; the runner outlives this call. The
	// reporter closure binds the backend client + durable handle so the detached
	// reaper can report a spawn-phase non-zero exit (a runner that died before
	// registering a terminal stage state) to the backend, transitioning the stage
	// to failed/category-C instead of leaving it stuck 'dispatched' (#1747).
	stageUUID, err := uuid.Parse(resolvedStageID)
	if err != nil {
		return nil, DispatchStageOutput{}, fmt.Errorf("resolved stage_id %q is not a valid UUID: %w", resolvedStageID, err)
	}

	// (5b) Acceptance-dispatch admission (#1928). For an acceptance stage, ask
	// the backend to evaluate the approved plan's short-circuit predicates
	// BEFORE recording spawn evidence or spawning a runner: an
	// all-skip-with-basis / empty-criteria plan settles the stage server-side to
	// a not_validated verdict (#2347), and an out-of-scope plan settles it to an
	// acceptance_skipped_out_of_scope marker with no verdict at all — either way
	// with no preview, so spawning a runner would only fail category-C
	// acceptance_target_unreachable — the #1928 parity gap.
	// Fail OPEN on a TRANSPORT error (network / 5xx): append a warning and proceed
	// to record+spawn as today; a short_circuited:false result is the normal no-op
	// and adds NO warning (the reconciliation binding condition). A 4xx admission
	// REJECTION (401/403 cross_run_admission / 404 / 422) is NOT a fail-open
	// condition — it halts with a tool error so a runner never spawns after the
	// backend rejected the request on authorization grounds (#1928).
	if in.Stage == "acceptance" {
		admission, warn, admitErr := r.maybeShortCircuitAcceptance(ctx, runUUID, stageUUID)
		if admitErr != nil {
			return nil, DispatchStageOutput{}, admitErr
		}
		if warn != "" {
			warnings = append(warnings, warn)
		}
		if admission != nil && admission.ShortCircuited {
			// The stage settled server-side; record NO spawn evidence and spawn
			// NO runner. Compose the output from the freshly-settled (terminal)
			// stage — a fetch failure omits the wait status with a warning.
			var stageWaitStatus *StageWaitStatus
			if fetchErr := func() error {
				fetchCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				stages, ferr := r.api.ListRunStages(fetchCtx, runUUID)
				if ferr != nil {
					return ferr
				}
				// The run row is not in hand at this spawn-path call site, so the
				// predicted-runtime input is 0 and the derivation takes its
				// elapsed-based branch (E48.62 / #2489). Deliberate, not an
				// omission: a freshly dispatched stage has ~0 elapsed, so this
				// resolves to the floor exactly as it did pre-#2489, and the
				// operator's NEXT get_run_status poll — which does hold the run
				// row — carries the derived value. An extra GetRun round-trip
				// here would buy nothing that poll does not already deliver.
				stageWaitStatus = stageWaitStatusFor(stages, in.Stage, "", 0, time.Now().UTC())
				if stageWaitStatus == nil {
					return fmt.Errorf("stage %s not found in run %s stage list", resolvedStageID, runUUID)
				}
				return nil
			}(); fetchErr != nil {
				warnings = append(warnings,
					fmt.Sprintf("post-short-circuit stage fetch failed (stage_wait_status omitted): %v", fetchErr))
			}
			warnings = append(warnings, acceptanceShortCircuitWarning(admission, true))
			return nil, DispatchStageOutput{
				RunID:           runUUID.String(),
				StageID:         resolvedStageID,
				StageWaitStatus: stageWaitStatus,
				RunURL:          r.api.baseURL + "/runs/" + runUUID.String(),
				Warnings:        warnings,
			}, nil
		}

		// (5b') Acceptance target-identity gate (#1953): a needs_target admission
		// means the runner would validate against a live target — probe it FROM
		// THIS HOST BEFORE recording any spawn evidence. Unreachable/stale refuses
		// here, ahead of the (5a) record-act AND the (5c) host-dispatch marker, so
		// nothing is recorded and the stage stays awaiting_host_dispatch/pending
		// for a clean re-dispatch. An UNRESOLVED expected head refuses here too
		// (#3091, acceptance_expected_head_unresolved) — it used to fall through
		// with a warning, which let the stage record a verdict bound to no tree.
		// Every proceed outcome (verified / unverifiable / no hosts /
		// preview-cmd-set) returns nil and falls through.
		if refusal, gwarn := r.checkAcceptanceTarget(ctx, admission, acceptanceTargetOpts{
			workingDir: workingDir, previewCmd: previewCmd, previewSource: previewSource,
		}); refusal != nil {
			var stageWaitStatus *StageWaitStatus
			if fetchErr := func() error {
				fetchCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				stages, ferr := r.api.ListRunStages(fetchCtx, runUUID)
				if ferr != nil {
					return ferr
				}
				// The run row is not in hand at this spawn-path call site, so the
				// predicted-runtime input is 0 and the derivation takes its
				// elapsed-based branch (E48.62 / #2489). Deliberate, not an
				// omission: a freshly dispatched stage has ~0 elapsed, so this
				// resolves to the floor exactly as it did pre-#2489, and the
				// operator's NEXT get_run_status poll — which does hold the run
				// row — carries the derived value. An extra GetRun round-trip
				// here would buy nothing that poll does not already deliver.
				stageWaitStatus = stageWaitStatusFor(stages, in.Stage, "", 0, time.Now().UTC())
				return nil
			}(); fetchErr != nil {
				warnings = append(warnings,
					fmt.Sprintf("post-needs-target stage fetch failed (stage_wait_status omitted): %v", fetchErr))
			}
			warnings = append(warnings, fmt.Sprintf(
				"acceptance target %q not ready for the merge candidate (%s); NOT recording spawn evidence or spawning a runner that would fail category-C acceptance_target_unreachable. %s",
				refusal.TargetHost, refusal.Detail, refusal.Remediation))
			return nil, DispatchStageOutput{
				RunID:           runUUID.String(),
				StageID:         resolvedStageID,
				StageWaitStatus: stageWaitStatus,
				RunURL:          r.api.baseURL + "/runs/" + runUUID.String(),
				Warnings:        warnings,
				NeedsTarget:     refusal,
			}, nil
		} else if gwarn != "" {
			warnings = append(warnings, gwarn)
		}
	}

	report := func(ctx context.Context, category, reason, detail string, exitCode int) error {
		_, rerr := r.api.ReportStageFailure(ctx, runUUID, stageUUID, category, reason, detail, exitCode)
		return rerr
	}

	// (5a) Record this manual host-spawn as run_auto_driven ATTRIBUTION under the
	// SAME canonical action value the driver uses (autoDriveDispatchActionName,
	// 'dispatch_stage'), distinguished only by Source (#1905). Post-#1912 this row
	// is ATTRIBUTION ONLY — no longer the staleness evidence: the host-dispatch
	// marker below stamps the 'dispatched' spawn signal (with a fresh updated_at),
	// which is what a later fishhawk_drive_run resume anchors staleness on.
	// BEST-EFFORT: on error (including insufficient_scope on a token lacking
	// write:approvals) append a warning naming the degraded attribution and
	// proceed — the record is provenance, not an authorization gate, so making it
	// mandatory would regress the core manual recovery verb. Only stage types the
	// endpoint's closed set accepts (plan|implement|acceptance) are recorded; a
	// review dispatch records nothing (the endpoint would 400 an unknown stage,
	// and the driver never host-dispatches review stages anyway).
	if autoDriveRecordableStage(in.Stage) {
		if _, rerr := r.api.RecordAutoDriveAct(ctx, runUUID, RecordAutoDriveAct{
			Action: autoDriveDispatchActionName,
			Stage:  in.Stage,
			Source: dispatchStageSourceTag,
			Note:   "manual host dispatch",
		}); rerr != nil {
			warnings = append(warnings, fmt.Sprintf(
				"could not record manual-dispatch attribution (%v); the run_auto_driven provenance row is missing. Proceeding — this row is attribution, not the staleness evidence (the host-dispatch marker stamps that) and not an authorization gate.",
				rerr))
		}
	}

	// (5c) Mark the host spawn BEFORE spawning (#1912): the endpoint CAS-flips
	// {pending, awaiting_host_dispatch} → dispatched so post-#1912 'dispatched'
	// unambiguously means a spawn attempt exists. FAIL CLOSED — a transport error
	// or 4xx means NO spawn (an unmarked spawn would recreate the ambiguity #1912
	// removes). transitioned:false (already 'dispatched') proceeds: the manual
	// dead-runner re-dispatch.
	//
	// A 409 concurrency_slot_queued (#3964 / ADR-087) is NOT a failure here:
	// the stage was queued for this host's local concurrency slot and left at
	// awaiting_host_dispatch. Spawn nothing; hand the dispatch to this
	// process's slot waiter, which spawns on admission.
	hdRes, hderr := r.api.HostDispatchStage(ctx, runUUID, stageUUID)
	probe := r.stageStateProbe(runUUID, resolvedStageID)
	if q, queued := asConcurrencySlotQueued(hderr); queued {
		// A queued 409 can carry the marker's capacity_warning (ADR-094 A5).
		warnings = appendCapacityWarning(warnings, q.CapacityWarning, r.api.capacityWarningHost())
		// prepare composes the spawn at admission and then takes the ADMITTING
		// response's base_branch (#5299): a DEPENDENT decomposition child
		// spawns against the parent's consolidated branch the server names,
		// exactly as on an immediate admission; an empty value keeps the
		// composed base. The waiter has no output channel, so the override
		// warning is dropped (the runner log is the trace). A prepareSpawn
		// error is returned unchanged.
		return r.queueDispatchForSlot(in, runUUID, stageUUID, workingDir, q, warnings,
			newQueuedSlotSpec(runUUID, stageUUID, q, r.api, func(admit *HostDispatchResult) (slotSpawnInputs, error) {
				p, perr := prepareSpawn()
				if perr != nil {
					return p.slotSpawnInputs, perr
				}
				p.argv, _ = markerSpawnArgv(p.argv, admit)
				return p.slotSpawnInputs, nil
			}, dispatchSpawnDetached, report, probe))
	}
	if hderr != nil {
		return nil, DispatchStageOutput{}, fmt.Errorf(
			"host-dispatch marker for stage %s failed; NOT spawning (fail-closed): %w", resolvedStageID, hderr)
	}
	if hdRes != nil {
		warnings = appendCapacityWarning(warnings, hdRes.CapacityWarning, r.api.capacityWarningHost())
	}
	// A GROUPED admission carries the concurrency block; the stage now holds
	// a slot, so a spawn failure below must release it.
	var admittedSlot *StageConcurrency
	if hdRes != nil && hdRes.Transitioned {
		admittedSlot = hdRes.Concurrency
	}

	// dispatchSpawnDetached is the detached-spawn seam (default: the real
	// spawnRunnerStageDetached). It exists so a test can observe the
	// (binary, argv, probe) THIS call site threads WITHOUT launching a real
	// runner + reaper goroutine — the wiring pin for the #2630 non-nil probe
	// (TestDispatchStage_ThreadsNonNilProbeToSpawn). A full detached-spawn
	// end-to-end could assert the same property only by racing the package-global
	// reap settle-window against a leaked reaper goroutine (CI run 31660448999).
	// It is deliberately NOT the drive loop's r.driveSpawn seam: this verb's manual
	// dispatch must stay distinct from a drive-loop spawn for the shared-fake
	// recovery tests (TestDriveRun_StaleRecoveryConvergence_EndToEnd).
	//
	// A DEPENDENT decomposition child spawns against the marker's base_branch
	// (the parent's consolidated branch, #2363 / #5299), not the input or the
	// run's default branch; an empty value keeps the composed base.
	var markerWarning string
	spawnPlan.argv, markerWarning = markerSpawnArgv(spawnPlan.argv, hdRes)
	if markerWarning != "" {
		warnings = append(warnings, markerWarning)
	}
	logPath, err := dispatchSpawnDetached(spawnPlan.binary, spawnPlan.argv, spawnPlan.env, runUUID.String(), resolvedStageID, report, probe)
	if err != nil {
		if admittedSlot == nil {
			return nil, DispatchStageOutput{}, err
		}
		// An immediate GROUPED admission whose spawn failed (#3964): release
		// the slot through the reap-failure path so the stage leaves
		// dispatched and the next queued stage is admitted at once. With a
		// slot store wired every host-dispatched agent stage is grouped (a
		// plan, acceptance or review holds at least host:<host>:capacity,
		// #4241), so the ungrouped path above happens only when the server
		// runs no concurrency store.
		relCtx := context.WithoutCancel(ctx)
		if rerr := releaseSlotAfterSpawnFailure(relCtx, r.api, runUUID, stageUUID, "fishhawk_dispatch_stage", err); rerr != nil {
			return nil, DispatchStageOutput{}, fmt.Errorf(
				"%w; the stage had been admitted to concurrency group %q and releasing its slot failed (re-dispatch, or reap it with fishhawk_reap_stage): %v",
				err, admittedSlot.Group, rerr)
		}
		return nil, DispatchStageOutput{}, fmt.Errorf(
			"%w; the stage had been admitted to concurrency group %q, so it was failed category C (retryable) and its slot released",
			err, admittedSlot.Group)
	}

	// (7) One best-effort post-dispatch stage fetch to classify the
	// freshly-dispatched stage into a (normally non-terminal) StageWaitStatus.
	// A fetch failure is a warning, never a tool error — the handle is already
	// durable and pollable.
	stageWaitStatus, fetchErr := r.postDispatchStageWaitStatus(runUUID, in.Stage, resolvedStageID)
	if fetchErr != nil {
		warnings = append(warnings,
			fmt.Sprintf("post-dispatch stage fetch failed (stage_wait_status omitted): %v", fetchErr))
	}

	return nil, DispatchStageOutput{
		RunID:              runUUID.String(),
		StageID:            resolvedStageID,
		ResolvedWorkingDir: workingDir,
		StageWaitStatus:    stageWaitStatus,
		RunURL:             r.api.baseURL + "/runs/" + runUUID.String(),
		LogPath:            logPath,
		ConcurrencySlot:    admittedSlot,
		NextStep:           awaitStageNextStep(runUUID.String(), resolvedStageID, in.Stage),
		Warnings:           warnings,
	}, nil
}

// dispatchSpawnPlan is prepareSpawn's result: the spawn inputs plus the
// warnings and acceptance-preview resolution the dispatch call reports.
type dispatchSpawnPlan struct {
	slotSpawnInputs
	warnings                  []string
	previewCmd, previewSource string
}

// queueDispatchForSlot is the queued arm of fishhawk_dispatch_stage (#3964 /
// ADR-087): the marker answered 409 concurrency_slot_queued, so NO runner is
// spawned. It starts this process's slot waiter for the stage (or reports the
// one already running) and returns the handle with the queue state and a
// fishhawk_await_stage next step: await holds through the queue while the
// waiter keeps the queue row live.
func (r *runResolver) queueDispatchForSlot(in DispatchStageInput, runUUID, stageUUID uuid.UUID, workingDir string, q *concurrencySlotQueuedError, warnings []string, spec slotWaiterSpec) (*mcp.CallToolResult, DispatchStageOutput, error) {
	slot, queuedWarning := startQueuedSlotWaiter(q, spec, "fishhawk_dispatch_stage")
	warnings = append(warnings, queuedWarning)
	stageWaitStatus, fetchErr := r.postDispatchStageWaitStatus(runUUID, in.Stage, stageUUID.String())
	if fetchErr != nil {
		warnings = append(warnings,
			fmt.Sprintf("post-queue stage fetch failed (stage_wait_status omitted): %v", fetchErr))
	}
	return nil, DispatchStageOutput{
		RunID:              runUUID.String(),
		StageID:            stageUUID.String(),
		ResolvedWorkingDir: workingDir,
		StageWaitStatus:    stageWaitStatus,
		RunURL:             r.api.baseURL + "/runs/" + runUUID.String(),
		ConcurrencySlot:    slot,
		NextStep:           queuedAwaitStageNextStep(runUUID.String(), stageUUID.String(), in.Stage),
		Warnings:           warnings,
	}, nil
}

// postDispatchStageWaitStatus is the one best-effort stage fetch that
// classifies the dispatched (or queued) stage into a StageWaitStatus.
func (r *runResolver) postDispatchStageWaitStatus(runUUID uuid.UUID, stage, stageID string) (*StageWaitStatus, error) {
	fetchCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	stages, err := r.api.ListRunStages(fetchCtx, runUUID)
	if err != nil {
		return nil, err
	}
	// The run row is not in hand at this spawn-path call site, so the
	// predicted-runtime input is 0 and the derivation takes its
	// elapsed-based branch (E48.62 / #2489). Deliberate, not an
	// omission: a freshly dispatched stage has ~0 elapsed, so this
	// resolves to the floor exactly as it did pre-#2489, and the
	// operator's NEXT get_run_status poll — which does hold the run
	// row — carries the derived value. An extra GetRun round-trip
	// here would buy nothing that poll does not already deliver.
	st := stageWaitStatusFor(stages, stage, "", 0, time.Now().UTC())
	if st == nil {
		return nil, fmt.Errorf("stage %s not found in run %s stage list", stageID, runUUID)
	}
	return st, nil
}

// queuedAwaitStageNextStep is awaitStageNextStep for a QUEUED dispatch: the
// same pre-filled fishhawk_await_stage call, whose precondition names the
// queue and the slot waiter that spawns the runner on admission. Every
// host-spawn verb's queued arm returns it (#3969).
func queuedAwaitStageNextStep(runID, stageID, stage string) *SuggestedAction {
	next := awaitStageNextStep(runID, stageID, stage)
	next.Precondition = "the stage is QUEUED for a local concurrency slot (awaiting_concurrency_slot); this session's slot waiter spawns its runner on admission"
	return next
}

// awaitStageNextStep builds the fishhawk_await_stage pointer a successful
// dispatch returns (#2491): the durable (run_id, stage_id) handle the dispatch
// just minted, pre-filled into the one terminal wait to call on it. Reuses the
// existing SuggestedAction shape from next_actions.go rather than inventing a
// new one, so the resolved (not raw-input) ids are what a client re-issues.
func awaitStageNextStep(runID, stageID, stage string) *SuggestedAction {
	return &SuggestedAction{
		Action: "fishhawk_await_stage",
		Params: map[string]string{
			"run_id":   runID,
			"stage_id": stageID,
			"stage":    stage,
		},
		Precondition: "a runner was dispatched on this (run_id, stage_id) handle",
		Consumes:     "none",
		Reason: "block until the dispatched stage settles OR the agent files a mid-stage scope amendment " +
			"(status amendment_pending, carrying the amendment to decide, #2588) — no hand-polled " +
			"fishhawk_get_run_status loop and no companion fishhawk_list_scope_amendments poll",
	}
}
