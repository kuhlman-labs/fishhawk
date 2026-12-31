package mcpserver

import (
	"context"
	"errors"
	"fmt"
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
	WorkingDir    string `json:"working_dir,omitempty" jsonschema:"checkout the agent runs in. OPTIONAL when the run carries a start_run binding (E66.42 / #2482): omit it to INHERIT the bound checkout. An explicit value is an override and must match the binding after path cleaning — a conflicting value is refused. Over the HTTP MCP transport (fishhawkd's /mcp route, or fishhawk-mcp --transport http) an omitted-and-unbound or relative value is refused — the server's cwd is the daemon's own checkout. On stdio ordinary stages can use the client process's directory. A target.provision launch requires an explicit or inherited checkout matching the run repository. Over the HTTP MCP transport the path must resolve inside an operator-configured allowed checkout root (fishhawkd --mcp-allowed-roots / FISHHAWKD_MCP_ALLOWED_ROOTS, fishhawk-mcp --allowed-roots / FISHHAWK_MCP_ALLOWED_ROOTS); a path outside every root — or any path at all when no root is configured — is refused path_outside_allowed_roots. The INHERITED binding is confined identically, so a bound checkout stays usable exactly when it is itself inside a root."`
	GitHubRepo    string `json:"github_repo,omitempty" jsonschema:"repo slug (owner/name, or the GitLab path_with_namespace); defaults to the run row's repo for a gitlab run or target.provision stage, else auto-detected from working_dir's origin remote when empty"`
	BaseBranch    string `json:"base_branch,omitempty" jsonschema:"base branch for the stage; when omitted, the run's forge default_branch (GET /v0/runs/{run_id}); an omitted base_branch on a run whose default branch is unresolved is REFUSED naming default_branch_unresolved_reason (a gitlab run always reports forge_unsupported, so pass it). It applies even when push_and_open_pr is false — the runner passes --base-branch (and --check-base-ref for every implement stage) unconditionally and provisions the run worktree from it. On a DEPENDENT decomposition child the host-dispatch marker's base_branch (the parent's consolidated branch, #2363) wins over this value and over the default branch, and the marker refuses wave_not_integrated until the predecessor slices are merged"`
	PushAndOpenPR *bool  `json:"push_and_open_pr,omitempty" jsonschema:"when true, the implement stage pushes and opens a PR. Defaults to TRUE for the MCP-driven local loop (ADR-031 Phase 1), same as fishhawk_run_stage. A bare omitted value resolves to true. On a STANDALONE implement stage false is supported and unchanged (the E22.8/#406 commit-yourself flow): the agent's work is left in the working tree for the operator to commit, and the stage settles on its trace upload. On a DECOMPOSITION CHILD or a FIX-UP pass false is REFUSED (#2691), because those stages settle on a push this flag suppresses — use fishhawk_run_children for a decomposition child, and re-dispatch without push_and_open_pr=false for a fix-up"`
	RunnerBinary  string `json:"runner_binary,omitempty" jsonschema:"path to fishhawk-runner; on stdio resolved in order: this input, FISHHAWK_RUNNER_BIN env, fishhawk-runner sibling to this binary, then PATH. Over the HTTP MCP transport a supplied value is refused runner_binary_not_allowed_over_http and the daemon resolves only from its own FISHHAWK_RUNNER_BIN, sibling, then PATH"`
	AutoPreview   bool   `json:"auto_preview,omitempty" jsonschema:"ACCEPTANCE STAGE ONLY (inert on every other stage): dispatch without provisioning the acceptance target by hand first. With either flag value target.provision takes precedence and requires both repository entitlement and launcher supply. Nothing is injected into the spawned runner: when the acceptance stage declares a registered target.provisioner (FISHHAWK_ACCEPTANCE_PROVISIONER_<NAME>_CMD set on this host), or this host sets the legacy FISHHAWK_ACCEPTANCE_PREVIEW_CMD, the runner provisions and tears down the target itself and the dispatch proceeds with or without this flag. With neither, this flag refuses preview_unconfigured instead of probing; declare target.provisioner and register it, or declare target: {provisioner: none} for an externally managed target (which is probed only). Defaults to false, which probes an undeclared stage's target"`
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
	StageID            string           `json:"stage_id" jsonschema:"the resolved stage UUID for this dispatch (the durable ADR-037 handle, with run_id)"`
	ResolvedWorkingDir string           `json:"resolved_working_dir,omitempty" jsonschema:"the absolute checkout directory selected for this dispatch, after transport-conditional working_dir resolution (#2479). Echoed so a wrong checkout is visible in the tool result rather than discovered from a contaminated diff"`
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
	ConcurrencySlot *StageConcurrency `json:"concurrency_slot,omitempty" jsonschema:"local concurrency-slot state. status awaiting_concurrency_slot means the dispatch was QUEUED behind this host's slot holders and NO runner was spawned: this session's slot waiter (waiter started | already_waiting) spawns it on admission if launch checks pass, so call next_step fishhawk_await_stage. On an immediate grouped admission it carries group, limit and queued_before (the stage-type group when the set has one, else host:<host>:capacity). Inspect the stage and slot after an uncertain admission or launch"`

	Warnings []string `json:"warnings,omitempty"`

	// NeedsTarget precedes any dispatch act, marker or spawn.
	NeedsTarget *AcceptanceNeedsTarget `json:"needs_target,omitempty" jsonschema:"acceptance preflight refused dispatch. For target.provision follow the code and remediation to repair launcher supply, repository entitlement, target evidence or checkout before retrying."`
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

Select an eligible pending or awaiting_host_dispatch stage. A failed stage
read, missing target or already dispatched attempt blocks launch. The
host-dispatch marker must confirm transitioned=true. On false or error,
check fishhawk_get_run_status, routing, slot, original host and hosted jobs.
Wait with fishhawk_await_stage while activity is possible. Escalate uncertain
ownership. A grouped Start failure triggers a conditional category C report.
Verify the stage and slot even after submission. An ungrouped Start failure
has no report. After launch the detached reaper handles process exits.

On immediate admission it starts fishhawk-runner on the host DETACHED (its own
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

For a local ACCEPTANCE stage, the server can settle the stage without a
runner. With either auto_preview setting, target.provision takes precedence.
Before launch, enable the run repo in FISHHAWKD_ACCEPTANCE_SPEC_PROVISIONER_REPOS,
set FISHHAWK_RUNNER_SPEC_PROVISIONERS=1 in the launcher, and supply or bind a
matching checkout. The runner provisions and checks identity. A queued launch
rechecks these prerequisites at admission and conditionally reports category C
on failure without repeating acceptance admission.
Otherwise provisioning comes from the stage's declared
target.provisioner, a NAME the dispatch host registers as
FISHHAWK_ACCEPTANCE_PROVISIONER_<NAME>_CMD (and _TEARDOWN_CMD), or from the
legacy FISHHAWK_ACCEPTANCE_PREVIEW_CMD; the spawned runner provisions and tears
down the target itself and nothing is injected (ADR-086 decision 4). A declared
but unregistered provisioner refuses acceptance_provisioner_unregistered.
auto_preview=true refuses preview_unconfigured when neither exists, instead of
probing; target: {provisioner: none} marks an externally managed target, which
is probed only. When a dispatch parks at needs_target, the refusal names the
provisioning source and registry variable, never a command.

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
dispatcher-declared host_implement_limit, else fishhawkd's --default-host-implement-limit, caps it, never raising it), and a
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
limit, and a stage queues on capacity only then. A stage
queued only on another group reserves no capacity slot (ADR-094 A4).
Example: at capacity 3 with implement limit 2, two holding implements and
any number of queued implements leave one capacity slot for a plan,
acceptance or verify pass.
An acceptance stage also holds host:<host>:preview-target and serializes on
that shared preview slot when it declares the host preview-target group, or
by default when it is undeclared, has not opted in and is host-local (ADR-094
A8: its served egress target list is empty or names a host-local entry such
as localhost, a loopback or unspecified address or a container host alias);
an acceptance stage whose target opts into the per-stage environment
(target.stage_environment, ADR-115) cannot declare it, gets its own
runner-allocated port block and does not serialize on the slot, and one whose
targets are all off-host holds no preview-target group. When a group is full, the dispatch is QUEUED, not refused: NO runner is spawned, the stage
stays awaiting_host_dispatch, and the result carries concurrency_slot (status
awaiting_concurrency_slot, position, holders, waiter). This session's slot
waiter then re-polls every 5s and rechecks launch inputs when a slot frees (for up
to 3 hours); the queue is FIFO per stage-type group across every session on
the host. Call the
returned next_step fishhawk_await_stage — it holds through the queue while the
waiter is live. The waiter lives in this MCP process: if the process exits (a
shim hot-swap or /mcp), the queue row can expire after 60s. Check status and
ownership. Dispatch only a fresh eligible local park without competing work. Every host-spawn verb queues the same way (#3969):
fishhawk_run_stage returns outcome awaiting_concurrency_slot,
fishhawk_drive_run stops awaiting_concurrency_slot, and fishhawk_run_children
marks the child queued; in each case this session's slot waiter spawns the
runner on admission if launch checks pass. A plan stage queues only when holders plus earlier
capacity-bound reservations reach the limit; an acceptance stage queues then
too, or when it holds host:<host>:preview-target and another stage holds that
slot. An invalid FISHHAWK_HOST_CAPACITY fails every
dispatch closed before the marker (no spawn); fishhawk_doctor's host_capacity
rung names it.

Decomposition children (#5299): prefer fishhawk_run_children, the parent's
fan-out verb, for a decomposition child. If you dispatch one here, a DEPENDENT
child (a non-empty depends_on) spawns against the host-dispatch marker's
base_branch, the parent's consolidated branch, when the server names one, or
is refused: the marker answers wave_not_integrated until the predecessor
slices are merged, and NO runner is spawned. The marker's base wins over the
base_branch input and over the run's default branch.

Launch requires the fishhawk-runner binary to resolve on the MCP server's host,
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
	d, err := r.resolveDispatchDir(ctx, runUUID, in.WorkingDir)
	if err != nil {
		if stageID, refusal := r.unboundSpecRefusal(ctx, runUUID, in.Stage, in.StageID, d, false); refusal != nil {
			return nil, r.dispatchNeedsTarget(runUUID, stageID, nil, refusal), nil
		}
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

	// Recheck the target and siblings before any admission or attribution.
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

	stageUUID, err := uuid.Parse(resolvedStageID)
	if err != nil {
		return nil, DispatchStageOutput{}, fmt.Errorf("resolved stage_id %q is not a valid UUID: %w", resolvedStageID, err)
	}

	baseBranch, err := forgeTarget.resolveSpawnBaseBranch(runUUID, in.BaseBranch)
	if err != nil {
		return nil, DispatchStageOutput{}, err
	}

	// Keep executor rejection ahead of admission (#5095). Server settlement
	// precedes all local runner prerequisites, including binary lookup.
	var admission *AcceptanceAdmissionResult
	if in.Stage == "acceptance" {
		if _, err := stageRunnerAgent(in.RunID, resolvedStageID, resolvedStage.Executor); err != nil {
			return nil, DispatchStageOutput{}, err
		}
		var warn string
		var admitErr error
		resolvedStage, admission, warn, admitErr = r.admitAcceptance(ctx, runUUID, stageUUID, resolvedStage)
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
			stageWaitStatus, fetchErr := r.postDispatchStageWaitStatus(runUUID, in.Stage, resolvedStageID)
			if fetchErr != nil {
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
	}

	workingDir := d.path
	if !isSpecProvisionStage(resolvedStage) {
		workingDir, err = d.ordinaryPath(r)
		if err != nil {
			return nil, DispatchStageOutput{}, err
		}
	}
	env := r.interactiveRunnerEnv()
	if in.Stage == "acceptance" {
		prov := resolveStageProvisioning(resolvedStage, forgeTarget.Repo, env, r.getenv)
		if prov.LegacyShadowed {
			warnings = append(warnings, fmt.Sprintf(
				"acceptance: the stage's declared target.provisioner %s takes precedence over %s, which is set on this host and ignored for this stage.",
				prov.quotedName(), acceptancePreviewCmdEnv))
		}
		checked, refusal, warning := r.checkAcceptanceDispatch(ctx, admission, acceptanceTargetOpts{
			workingDir: workingDir, dirProvided: d.provided(), provisioning: prov, autoPreview: in.AutoPreview,
		})
		if refusal != nil {
			return nil, r.dispatchNeedsTarget(runUUID, resolvedStageID, warnings, refusal), nil
		}
		workingDir = checked
		if warning != "" {
			warnings = append(warnings, warning)
		}
	}

	// Steps (3)-(5) build the spawn inputs in ONE closure (#3964): it runs
	// once here, before the marker, so bad inputs still fail fast, and the
	// concurrency-slot waiter runs it AGAIN at admission, so a queued stage
	// spawns with the runner binary, argv and env (current token) of that
	// moment rather than of queue time.
	prepareSpawn := func(env []string) (dispatchSpawnPlan, error) {
		var plan dispatchSpawnPlan
		// (3) Resolve the runner binary (input (stdio only) > env > sibling > PATH > error).
		binary, err := r.resolveRunnerBinary(in.RunnerBinary)
		if err != nil {
			return plan, err
		}
		plan.binary = binary

		// (4) Resolve the GitHub repo with the same soft-fail rule run_stage uses:
		// push_and_open_pr=false makes a missing repo a warning, not an error.
		// GitLab and target.provision default to the run repo. A spec
		// launch has already checked that repo against the checkout.
		repo := in.GitHubRepo
		if repo == "" && (forgeTarget.Forge == startRunForgeGitLab || isSpecProvisionStage(resolvedStage)) {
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

		// Compose only with the checked directory. The selection and executor
		// are unchanged by the entitlement refresh.
		runStageIn := RunStageInput{
			RunID:         in.RunID,
			StageID:       resolvedStageID,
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
		plan.env = env
		return plan, nil
	}
	spawnPlan, err := prepareSpawn(env)
	if err != nil {
		return nil, DispatchStageOutput{}, err
	}
	warnings = append(warnings, spawnPlan.warnings...)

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

	// A previous attempt can win after our stage read. Only a fresh
	// transition authorizes a launch here.
	//
	// A 409 concurrency_slot_queued (#3964 / ADR-087) is NOT a failure here:
	// the stage was queued for this host's local concurrency slot and left at
	// awaiting_host_dispatch. Spawn nothing; hand the dispatch to this
	// process's slot waiter, which checks launch inputs again on admission.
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
		facts := queuedTargetFacts(admission)
		return r.queueDispatchForSlot(in, runUUID, stageUUID, workingDir, q, warnings,
			newQueuedSlotSpec(runUUID, stageUUID, q, r.api, func(admit *HostDispatchResult) (slotSpawnInputs, error) {
				env := r.interactiveRunnerEnv()
				if err := r.recheckQueuedSpec(runUUID, resolvedStage, forgeTarget.Repo, workingDir, facts, env); err != nil {
					return slotSpawnInputs{}, err
				}
				p, perr := prepareSpawn(env)
				if perr != nil {
					return p.slotSpawnInputs, perr
				}
				p.argv, _ = markerSpawnArgv(p.argv, admit)
				return p.slotSpawnInputs, nil
			}, dispatchSpawnDetached, report, probe))
	}
	if hderr != nil {
		return nil, DispatchStageOutput{}, fmt.Errorf(
			"host-dispatch marker for run %s stage %s failed, NOT spawning: %w. %s", runUUID, resolvedStageID, hderr, hostDispatchInspection)
	}
	if !freshHostAdmission(hdRes) {
		return nil, DispatchStageOutput{}, fmt.Errorf("host-dispatch marker for run %s stage %s did not confirm transitioned=true. %s", runUUID, resolvedStageID, hostDispatchInspection)
	}
	warnings = appendCapacityWarning(warnings, hdRes.CapacityWarning, r.api.capacityWarningHost())
	admittedSlot := hdRes.Concurrency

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
			return nil, DispatchStageOutput{}, fmt.Errorf("run %s stage %s detached start failed: %w. %s", runUUID, stageUUID, err, hostDispatchInspection)
		}
		// Only this grouped admission warrants a conditional failure report.
		// Submission cannot establish that the stage failed or the slot cleared.
		relCtx := context.WithoutCancel(ctx)
		if rerr := releaseSlotAfterSpawnFailure(relCtx, r.api, runUUID, stageUUID, "fishhawk_dispatch_stage", err); rerr != nil {
			return nil, DispatchStageOutput{}, fmt.Errorf(
				"run %s stage %s group %q detached start failed: %w. Conditional category C report failed: %v. %s", runUUID, stageUUID, admittedSlot.Group, err, rerr, hostDispatchInspection)
		}
		return nil, DispatchStageOutput{}, fmt.Errorf("run %s stage %s group %q detached start failed: %w. Submitted a conditional category C report. %s", runUUID, stageUUID, admittedSlot.Group, err, hostDispatchInspection)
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

func (r *runResolver) dispatchNeedsTarget(runID uuid.UUID, stageID string, warnings []string, refusal *AcceptanceNeedsTarget) DispatchStageOutput {
	out := DispatchStageOutput{
		RunID: runID.String(), StageID: stageID, RunURL: r.api.baseURL + "/runs/" + runID.String(),
		NeedsTarget: refusal,
	}
	if stageID != "" {
		status, err := r.postDispatchStageWaitStatus(runID, "acceptance", stageID)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("post-needs-target stage fetch failed (stage_wait_status omitted): %v", err))
		}
		out.StageWaitStatus = status
	}
	if isSpecProvisionRefusal(refusal.Code) {
		out.Warnings = append(warnings, refusal.Detail+" "+refusal.Remediation)
	} else {
		out.Warnings = append(warnings, fmt.Sprintf(
			"acceptance target %q not ready for the merge candidate (%s); NOT recording spawn evidence or spawning a runner that would fail category-C acceptance_target_unreachable. %s",
			refusal.TargetHost, refusal.Detail, refusal.Remediation))
	}
	return out
}

// dispatchSpawnPlan includes any repository detection warnings.
type dispatchSpawnPlan struct {
	slotSpawnInputs
	warnings []string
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
// queue and the slot waiter that prepares the launch on admission. Every
// host-spawn verb's queued arm returns it (#3969).
func queuedAwaitStageNextStep(runID, stageID, stage string) *SuggestedAction {
	next := awaitStageNextStep(runID, stageID, stage)
	next.Precondition = "the stage is QUEUED for a local concurrency slot (awaiting_concurrency_slot); this session's slot waiter spawns its runner on admission if launch checks pass"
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
