package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/kuhlman-labs/fishhawk/backend/internal/operatorrole"
)

// driveSpawnFunc is the injectable spawn seam for fishhawk_drive_run. It
// matches spawnRunnerStageDetached exactly; production uses that function,
// tests inject a recording spawner.
type driveSpawnFunc func(binary string, argv, env []string, runID, stageID string, report detachedFailureReporter, probe detachedStageStateProbe) (string, error)

// runnerLivenessVerdict is the three-valued result of the host runner-liveness
// probe fishhawk_drive_run runs on a stale 'dispatched' stage (#1955). The MCP
// server runs on the same host that spawned every local runner (ADR-024), so
// the driver can decide whether the runner is genuinely dead before choosing
// between an auto-recovery re-dispatch and a manual hand-back.
type runnerLivenessVerdict int

const (
	// runnerUnknown is the fail-SAFE default: pgrep is absent from PATH, exited
	// with a syntax/fatal code, timed out, or failed to exec — the driver cannot
	// confirm the runner dead, so it degrades to today's manual verify-first
	// dispatched_stale stop. It is the zero value so any un-probed path is safe.
	runnerUnknown runnerLivenessVerdict = iota
	// runnerDead: pgrep exited 1 (no process carries the stale stage's id), so the
	// spawned runner genuinely died — the driver auto-recovers by re-dispatching.
	runnerDead
	// runnerLive: pgrep exited 0 (a process carrying the stage id exists) yet the
	// stage never flipped 'running' — anomalous; the driver stops dispatched_stale
	// and NEVER spawns a second runner into the same lineage lock.
	runnerLive
)

// driveLivenessProbeTimeout bounds the pgrep exec so a wedged process table
// read can never hang the drive loop.
const driveLivenessProbeTimeout = 5 * time.Second

// stageIDArgFlag is the single source of truth for the runner-spawn flag token
// that carries the stage id. BOTH runner-spawn argv producers — composeRunnerArgv
// (run_stage.go) and the inline child argv (run_children.go) — emit it, and the
// host runner-liveness probe derives its pgrep pattern from it via
// stageIDPgrepPattern. Threading all three through this one constant makes a
// rename a COMPILE break at every site rather than a silent drift between the
// spawn argv and the probe pattern (#1970).
const stageIDArgFlag = "--stage-id"

// stageIDPgrepPattern derives the host runner-liveness probe pattern from
// stageIDArgFlag: the leading '--' is trimmed (so BSD/procps flag parsing never
// eats the pattern as an option) and a single-space separator is preserved,
// yielding "stage-id <uuid>". pgrep -f matches against the full argument list
// joined by single spaces, so this matches the rendered `--stage-id <uuid>`
// two-token pair every spawn site emits — binding the probe to the spawn argv
// SHAPE by construction. A future switch to the `=`-joined single-token
// `--stage-id=<uuid>` form would no longer match; the binding test in
// drive_run_test.go turns RED on that drift, because a live runner classified
// DEAD is the one direction the probe must never silently take (a false-DEAD
// auto-recovers by spawning a SECOND runner into the same lineage lock).
func stageIDPgrepPattern(stageID string) string {
	return strings.TrimPrefix(stageIDArgFlag, "--") + " " + stageID
}

// probeRunnerLiveness execs `pgrep -f` scoped to the stale stage's id to decide
// whether a runner process for it is still alive on this host (#1955). The
// pattern is DERIVED from stageIDArgFlag via stageIDPgrepPattern (#1970), so the
// probe and the runner spawn argv stay in lockstep by construction: it is
// "stage-id <uuid>" — no leading '-', so BSD/procps flag parsing never eats it
// as an option — which matches the runner argv's `--stage-id <uuid>` token pair
// (pgrep -f matches against the full argument list) regardless of the runner
// binary's path or name. Stage ids are UUIDs (hex + dashes), so the pattern is
// ERE-safe, and pgrep never reports itself as a match. Classification is
// delegated to the pure classifyPgrepResult so the exit-code contract is
// unit-testable without a live process.
func probeRunnerLiveness(ctx context.Context, stageID string) runnerLivenessVerdict {
	pctx, cancel := context.WithTimeout(ctx, driveLivenessProbeTimeout)
	defer cancel()
	err := exec.CommandContext(pctx, "pgrep", "-f", stageIDPgrepPattern(stageID)).Run()
	return classifyPgrepResult(err)
}

// classifyPgrepResult maps a pgrep exec error to a liveness verdict. It is the
// pure unit-test seam for the pgrep exit-code contract (procps-ng / BSD pgrep(1)
// EXIT STATUS: 0 = one or more matched, 1 = none matched, 2 = syntax error,
// 3 = fatal error):
//   - nil                       -> runnerLive   (exit 0: a process carries the id)
//   - *exec.ExitError, code 1   -> runnerDead   (no process matched)
//   - any other exit code (2/3/…), pgrep-not-on-PATH (exec.ErrNotFound), a
//     context timeout, or any other error -> runnerUnknown (degrade to the
//     manual verify-first stop)
func classifyPgrepResult(err error) runnerLivenessVerdict {
	if err == nil {
		return runnerLive
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
		return runnerDead
	}
	return runnerUnknown
}

const (
	// defaultDrivePollInterval is the in-flight poll cadence.
	defaultDrivePollInterval = 30 * time.Second
	// defaultDriveMaxMinutes / maxDriveMaxMinutes bound the wall-clock budget.
	defaultDriveMaxMinutes = 60
	maxDriveMaxMinutes     = 240
	// driveSourceTag tags every record-act the verb performs.
	driveSourceTag = "fishhawk_drive_run"
	// driveStallThreshold is the number of consecutive observe-only,
	// no-state-change, no-parked-gate iterations after which the verb returns
	// stalled rather than spinning.
	driveStallThreshold = 3
	// driveNoProgressThreshold bounds a repeated DELEGATED gate act that leaves
	// the run/stage signature unchanged (#2381): after this many consecutive
	// identical acts the driver STOPS decision_required:delegated_act_no_progress
	// rather than re-acting to max_minutes (a no-op act bounded at 2 rows, not
	// ~160). The FIRST act is always allowed, so a legitimate route_fixup/retry
	// that re-shapes the stage topology — and thus the signature — resets the
	// counter and keeps driving; the queued-merge path never reaches a second
	// identical act (mergeQueued short-circuits the gate call).
	driveNoProgressThreshold = 2
	// defaultDriveDispatchedStaleAfter is the runner-liveness threshold: a stage
	// this invocation did not spawn that has sat in 'dispatched' longer than this
	// (with no runner observed) is treated as genuinely runner-less rather than
	// in-flight. The backend flips dispatched->running on the runner's signed
	// prompt fetch (#1924), which lands within seconds of spawn for BOTH runner
	// kinds — so a stage still reading 'dispatched' past this threshold means the
	// runner never reached its prompt fetch (it died at or just after spawn) or a
	// mixed-version backend without the flip is in play; 10 minutes of headroom
	// cannot misclassify a live runner that has fetched its prompt. Overridable
	// via the runResolver.driveDispatchedStaleAfter seam (tests inject a tiny
	// value).
	defaultDriveDispatchedStaleAfter = 10 * time.Minute
)

// stopped_reason values (some are composed with a suffix at return).
const (
	stoppedMerged        = "merged"
	stoppedTimeout       = "timeout"
	stoppedStalled       = "stalled"
	stoppedStageFailed   = "stage_failed"
	stoppedUnrecordedAct = "unrecorded_act"
	stoppedCancelled     = "cancelled"
	stoppedRunFailed     = "run_failed"
	stoppedGateError     = "gate_error"
	// stoppedAmendmentCheckFailed is the fail-CLOSED stop when the scope-
	// amendment audit read errors: a pending amendment is always a human
	// decision, so an unreadable amendment state must halt the driver rather
	// than fall through to a stage dispatch.
	stoppedAmendmentCheckFailed = "amendment_check_failed"
	// stoppedDispatchCheckFailed is the fail-CLOSED stop when the prior-
	// dispatch-row audit read errors: an unreadable run_auto_driven state can
	// never be silently downgraded to "no prior dispatch", which on a resume of
	// a still-'dispatched' stage would let the loop record + host-spawn a SECOND
	// runner while the first is in flight. Halt rather than risk concurrent
	// repository command execution.
	stoppedDispatchCheckFailed = "dispatch_check_failed"
	// stoppedDispatchedStale is the stop when a stage this invocation did not
	// spawn has sat in 'dispatched' past the runner-liveness threshold AND the
	// driver's own host liveness probe (pgrep -f on the stage id, #1955) could
	// NOT confirm the runner dead — either a process matching the stage id is
	// LIVE yet never flipped 'running' (anomalous) or the probe was UNPROBEABLE
	// (pgrep absent / errored / timed out). A DEAD probe does NOT stop here — the
	// driver auto-recovers by re-dispatching. Post-#1912 'dispatched' means a
	// spawn attempt EXISTS, so this is never a parked-for-host-dispatch handoff
	// (that is 'awaiting_host_dispatch', which the loop auto-dispatches). The
	// driver hands the manual verify-first re-dispatch to the operator via
	// next_actions only on the ambiguous probe results.
	stoppedDispatchedStale = "dispatched_stale"
	// stoppedHostDispatchFailed is the fail-CLOSED stop when the host-dispatch
	// spawn-marker call (POST .../host-dispatch) errors between record-act and
	// spawn (#1912): the marker is the core 'dispatched' signal on the
	// code-execution path, so an unmarked spawn would recreate the ambiguity #1912
	// removes. NO runner is spawned — the operator re-invokes once the transient
	// clears. A 409 concurrency_slot_queued is NOT this stop: it is
	// stoppedAwaitingConcurrencySlot.
	stoppedHostDispatchFailed = "host_dispatch_failed"
	// stoppedAwaitingConcurrencySlot is the stop when the host-dispatch marker
	// QUEUES the dispatchable stage for this host's local concurrency slot (409
	// concurrency_slot_queued, ADR-087 / ADR-094 D1, #3969). It is not a
	// failure: NO runner is spawned by the drive, the stage stays
	// awaiting_host_dispatch, and this session's slot waiter spawns it through
	// the drive's own spawn closure exactly once on admission (or, when a
	// waiter already held the stage, through that waiter's own inputs). It is
	// also the stop when the marker answers transitioned:false while this
	// process's waiter held the stage in the iteration: that waiter may own the
	// spawn (or may have exited without admission; re-invoke if no runner
	// appears). next_actions (driveSlotQueuedActions) lead with
	// fishhawk_await_stage on the queued stage, then fishhawk_drive_run to
	// resume once it settles.
	stoppedAwaitingConcurrencySlot = "awaiting_concurrency_slot"
	// stoppedForgeUnresolved is the fail-CLOSED stop when the pre-loop forge
	// target read (resolveRunForgeTarget, E45.46 / #3463) refuses: the run row
	// was unreadable, carried an unknown forge, or is a gitlab run with no
	// forge_base_url. NO runner is spawned — a gitlab run spawned as github
	// would push to api.github.com — and the warning names the remedy.
	stoppedForgeUnresolved = "forge_unresolved"
	// stoppedBaseBranchUnresolved is the fail-CLOSED pre-loop stop for an
	// omitted base_branch on a run whose default branch is unresolved
	// (resolveSpawnBaseBranch, #4758): the single-run read carried a
	// default_branch_unresolved_reason (or neither field, not_reported). NO
	// act, host-dispatch marker or spawn — the drive never guesses a base —
	// and the warning names the reason and the remedy (pass base_branch). It
	// is checked after the working_dir, runner-binary and forge-target reads,
	// so those failures take precedence over it.
	stoppedBaseBranchUnresolved = "base_branch_unresolved"
	// stoppedContextCancelled is the stop when the drive context is cancelled
	// (distinct from the run-state-derived 'cancelled', which reports a run the
	// backend moved to the cancelled terminal state).
	stoppedContextCancelled = "context_cancelled"
	// driveDelegatedActNoProgress is the decision_required state the no-progress
	// guard stops on (#2381): a repeated delegated gate act left the run/stage
	// signature unchanged. It has its own driveDecisionActions arm, so the drive
	// verb's "every decision_required:* names an operator judgment" contract holds.
	driveDelegatedActNoProgress = "delegated_act_no_progress"
	// driveMergeNotReadyState is the decision_required state a NON-resumable
	// delegated merge_not_ready stops on (#4676, Z4): the head-pinned merge
	// was refused before any merge request because GitHub does not report
	// the pull request merge-ready at the verified head, and waiting will not
	// clear it (behind, draft, review_required, changes_requested, a
	// conflict). It has its own driveDecisionActions arm.
	driveMergeNotReadyState = "merge_not_ready"
	// stoppedAcceptanceNeedsTarget is the resumable stop when the acceptance
	// target-identity gate (#1953) refuses to spawn: the admission endpoint
	// reported the plan needs live validation against a declared target and the
	// verb-side probe found that target unreachable or stale. No record-act and no
	// spawn — the stage stays awaiting_host_dispatch, so the drive is resumable
	// with the same run_id once the operator provisions the target at the named
	// head SHA.
	stoppedAcceptanceNeedsTarget = "acceptance_needs_target"
	// stoppedAcceptanceStageFailed is the stop for a run the server PARKED on a
	// category-C acceptance failure (#4356): the run stays running with a
	// failed acceptance stage below a still-open review stage, which the
	// in-flight walk would otherwise poll to the deadline. Nothing is recorded
	// or spawned; next_actions lead with fishhawk_retry_stage for the stage.
	stoppedAcceptanceStageFailed = "acceptance_stage_failed"
	// stoppedImplementStageFailed is the stop for a non-terminal run whose
	// implement stage FAILED — the server's category-C implement park (#4426):
	// the run stays running with a failed implement stage below a pending
	// acceptance/review, which the loop would otherwise walk past (dispatching
	// downstream) or poll to the deadline. Nothing is recorded or spawned;
	// next_actions are implementFailedNextActions, leading with
	// fishhawk_retry_stage for the stage.
	stoppedImplementStageFailed = "implement_stage_failed"
	// stoppedExecutorAgentUnsupported is the fail-CLOSED stop when the
	// dispatchable stage's row declares an executor agent outside the closed
	// provider set (stageRunnerAgent, #5095). NO act, host-dispatch marker or
	// spawn, and the warning carries the refusal naming the run, stage and value.
	stoppedExecutorAgentUnsupported = "executor_agent_unsupported"
	// "paged:<event>" and "decision_required:<state>" are composed inline.
)

// derivedAcceptancePending is the backend's derived_status value (mirroring
// drive.RuleAcceptancePending per the thin local-copy rule — the backend rule's
// doc comment declares this literal MUST byte-match the MCP surface) stamped
// when review evidence is terminal and required PR checks are green while the
// human review stage row still sits awaiting_approval (drive.RuleAcceptancePending,
// backend/internal/server/server.go). At that state the authoritative next act
// is a mechanical acceptance dispatch, NOT an operator judgment — so the driver
// treats a review stage parked at awaiting_approval as non-blocking for both the
// earliest-non-terminal walk and the acceptance precondition, and never composes
// a decision_required:review_gate_parked stop. It MUST equal the next_actions
// acceptance_pending state string (next_actions.go acceptanceStageNextActions);
// the agreement table test pins that equality so producer and consumer cannot
// drift across the HTTP boundary (#1961).
const derivedAcceptancePending = "acceptance_pending"

// driveReviewGateParkedState is the driveParkedGateState label for a review-type
// stage parked at awaiting_approval. Under a derived acceptance_pending signal
// this state is not an operator decision (#1961), so the observe-only gate
// branch falls through to poll/stall rather than composing decision_required.
const driveReviewGateParkedState = "review_gate_parked"

// driveActionMerge is the delegation verb the gate endpoint returns for a
// queued merge; mirrors backend delegation.ActionMerge (not imported per the
// thin local-copy rule).
const driveActionMerge = "merge"

// driveRunnerKindLocal is the only runner_kind fishhawk_drive_run will act on.
// The verb records + host-spawns a LOCAL runner for every dispatchable stage
// (local-only by design, ADR-024), so a non-local run must be rejected BEFORE
// any record/spawn reaches composeRunnerArgv — the run's persisted runner_kind
// is materialized non-empty by the backend (empty → github_actions), so a
// strict positive "== local" check is fail-closed against every other value.
const driveRunnerKindLocal = "local"

// DriveRunInput is the fishhawk_drive_run tool's input (#1700).
type DriveRunInput struct {
	RunID        string `json:"run_id" jsonschema:"Fishhawk run UUID; the local runner_kind:local run to drive between human gates"`
	WorkingDir   string `json:"working_dir,omitempty" jsonschema:"checkout the runner runs in. OPTIONAL when the run carries a start_run binding (E66.42 / #2482): omit it to INHERIT the bound checkout. An explicit value is an override and must match the binding after path cleaning — a conflicting value is refused. Over the HTTP MCP transport (fishhawkd's /mcp route, or fishhawk-mcp --transport http) an omitted-and-unbound or relative value is refused — the server's cwd is the daemon's own checkout. On the stdio transport an omitted-and-unbound value defaults to the client-spawned process's own directory (resolved to an absolute path) Over the HTTP MCP transport the path must resolve inside an operator-configured allowed checkout root (fishhawkd --mcp-allowed-roots / FISHHAWKD_MCP_ALLOWED_ROOTS, fishhawk-mcp --allowed-roots / FISHHAWK_MCP_ALLOWED_ROOTS); a path outside every root — or any path at all when no root is configured — is refused path_outside_allowed_roots. The INHERITED binding is confined identically, so a bound checkout stays usable exactly when it is itself inside a root."`
	GitHubRepo   string `json:"github_repo,omitempty" jsonschema:"repo slug (owner/name, or the GitLab path_with_namespace); defaults to the run row's repo for a gitlab run, else auto-detected from working_dir's origin remote when empty"`
	BaseBranch   string `json:"base_branch,omitempty" jsonschema:"base branch for the implement-stage PR; when omitted, the run's forge default_branch (GET /v0/runs/{run_id}) is used, and the call is refused (stopped_reason base_branch_unresolved, naming default_branch_unresolved_reason) when it is unresolved (a gitlab run always reports forge_unsupported, so pass it) On a DEPENDENT decomposition child the host-dispatch marker's base_branch (the parent's consolidated branch, #2363) wins over this value and over the default branch, and the marker refuses wave_not_integrated until the predecessor slices are merged"`
	RunnerBinary string `json:"runner_binary,omitempty" jsonschema:"path to fishhawk-runner; on stdio resolved in order: this input, FISHHAWK_RUNNER_BIN env, sibling to this binary, then PATH. Over the HTTP MCP transport a supplied value is refused runner_binary_not_allowed_over_http and the daemon resolves only from its own FISHHAWK_RUNNER_BIN, sibling, then PATH"`
	MaxMinutes   int    `json:"max_minutes,omitempty" jsonschema:"wall-clock budget in minutes for this drive; clamped to [1,240], default 60. Every return is resumable by re-invoking with the same run_id"`
}

// DriveStep is one act the driver took, labeled mechanical (a stage
// dispatch) vs delegated (a gate action taken under an ADR-040 rule).
type DriveStep struct {
	Kind      string `json:"kind" jsonschema:"dispatch (a mechanical stage spawn) or gate (a delegated gate action)"`
	Stage     string `json:"stage,omitempty" jsonschema:"the dispatched stage name (plan|implement|acceptance|fixup_redispatch) for a dispatch step"`
	Action    string `json:"action,omitempty" jsonschema:"the delegation verb for a gate step (approve|route_fixup|retry|merge)"`
	Delegated bool   `json:"delegated" jsonschema:"true for a delegated gate action, false for a mechanical dispatch"`
	Note      string `json:"note,omitempty"`
}

// DriveRunOutput is the drive verb's terminal report. Every outcome is
// resumable by re-invoking with the same run_id.
type DriveRunOutput struct {
	RunID              string       `json:"run_id"`
	ResolvedWorkingDir string       `json:"resolved_working_dir,omitempty" jsonschema:"the absolute checkout directory the driver spawned runners against, after transport-conditional working_dir resolution (#2479)"`
	StoppedReason      string       `json:"stopped_reason" jsonschema:"why the drive stopped: merged | paged:<event> | decision_required:<state> | timeout | stalled | stage_failed | unrecorded_act | host_dispatch_failed | awaiting_concurrency_slot | forge_unresolved | base_branch_unresolved | run_failed | cancelled | gate_error | amendment_check_failed | dispatch_check_failed | dispatched_stale | acceptance_needs_target | acceptance_stage_failed | implement_stage_failed | executor_agent_unsupported | context_cancelled"`
	RunState           string       `json:"run_state"`
	StepsTaken         []DriveStep  `json:"steps_taken,omitempty" jsonschema:"the ordered acts the driver performed; each dispatch and gate act also landed a run_auto_driven audit row"`
	PageEvent          string       `json:"page_event,omitempty" jsonschema:"the must_page_human event, set only on a paged stop"`
	NextActions        *NextActions `json:"next_actions,omitempty" jsonschema:"the legal next operator moves, set on a decision_required / paged / stalled stop. fishhawk_get_run_status carries the full lifecycle block"`
	// Captain is the hand-off's addressee (E76.3 / #3766, ADR-083 rule 4):
	// on a decision_required / paged stop the driver makes ONE best-effort
	// gate-view read and copies its captain block here verbatim — the note
	// ("approved by X; captain is Y") is the backend's, never recomputed.
	// Omitted on every other stop, when the backend returns no block, or when
	// the read fails (a warning then names the failure; the stop is unchanged).
	Captain *gateViewCaptain `json:"captain,omitempty" jsonschema:"on a decision_required / paged stop: the repository's current captain and the non-captain approval note, copied from the gate view. Omitted when unavailable"`
	// Precedent is the open gate's bounded precedent block (E75.4 / #3732,
	// ADR-082 decision (c)), copied verbatim from the SAME best-effort gate-view
	// read that supplies Captain — no second HTTP call. DISPLAY-ONLY: it is
	// attached AFTER the loop has stopped, so nothing the driver decided read
	// it (never a gate input). Omitted on every non-hand-off stop, when no
	// human gate is open or no precedent is indexed, or when the read fails.
	Precedent *gatePrecedent `json:"precedent,omitempty" jsonschema:"on a decision_required / paged stop: how this kind of gate was decided before — up to 3 cited prior decisions with explained scores, the aggregate summary and a full_query pointer (fishhawk_precedent). Display-only: never a gate input, never an agent input. Omitted when unavailable"`
	Warnings  []string       `json:"warnings,omitempty"`
}

// registerDriveRun wires the fishhawk_drive_run tool (#1700).
func registerDriveRun(srv *mcp.Server, resolver *runResolver) {
	mcp.AddTool(srv, &mcp.Tool{
		Name: "fishhawk_drive_run",
		Description: strings.TrimSpace(`
Use this when you want the operator host to execute EVERY mechanical step
between human gates on a runner_kind:local run under ADR-040 delegation, and
stop at the first genuine decision — the local sibling of the GHA campaign
auto-driver (#1700).

It is a bounded, resumable loop: it dispatches only the EARLIEST non-terminal
stage once its gate preconditions hold (plan always, implement after plan
succeeds, acceptance after implement succeeds and every review stage settles OR
the run's derived_status reads acceptance_pending — the backend's settled-
evidence signal that review evidence is terminal and required checks are green
while only the human review row still sits awaiting_approval, so a parked human
review row no longer strands a mechanical acceptance dispatch), so a
fresh run whose stages are all created pending never dispatches implement or
acceptance while the plan runner still holds the lineage lock. The loop never
re-dispatches a stage that already settled, so a succeeded acceptance stage is
not re-run by re-invoking the drive: to re-validate, re-open acceptance through
the verb its next_actions name (for example the acceptance_stale next_step),
then re-invoke the drive. A
decision_required stop always corresponds to a next_actions entry that names an
operator judgment (a plan gate without may_approve, a split verdict / open
concerns / undelegated merge, a pending scope amendment) — never a state whose
authoritative next act is a bare dispatch or a poll. For that
dispatchable stage it FIRST records the dispatch (POST
/v0/runs/{id}/auto-drive/acts) and only on a successful record host-spawns the
runner (record-before-dispatch makes an unaudited mechanical act impossible by
construction); it polls stages/reviews
to settle; and at every gate it calls POST /v0/runs/{id}/auto-drive, continuing
on a delegated act (approve/route_fixup/retry/merge) and returning immediately
on a page, on an observe-only outcome at a decision state (a plan gate without
may_approve, a split verdict), or on a pending scope amendment (no delegation
knob covers amendments, so every one is a decision).

A clean run under fully delegated knobs goes start_run -> merged with no
operator tool calls in between, and its audit trail carries a delegated-context
run_auto_driven row for EVERY driver dispatch and gate act. Every return is
resumable — re-invoke with the same run_id. stopped_reason names why it
stopped; next_actions names the legal moves at a decision. merge is
queued-not-landed, so merged is reported only after the webhook-settled
terminal run state.

The driver emits a keep-alive heartbeat — an MCP notifications/progress update
once per poll iteration (run state + earliest non-terminal stage + steps taken +
elapsed seconds) — only when a progressToken is present on the call.
progressToken is MCP request metadata
supplied by your MCP client, not a tool input a tool-calling caller can set,
so whether the heartbeat is emitted depends
on your client. When it is not, the drive is still fully resumable — re-invoke
with the same run_id — which is the mechanism that makes a >30-min drive safe
without the heartbeat. At a parked approval gate the driver waits for the stage's
advisory agent reviews to settle before calling the gate, so a delegated
approve fires only on settled reviews. A parked implement stage
(awaiting_host_dispatch) after a delegated plan approval is AUTO-DISPATCHED by
the loop — record-act, host-dispatch marker, then one spawn — with no manual
handoff (#1912). A stage left 'dispatched' (a spawn attempt exists) with no
runner ever observed past the liveness threshold triggers the driver's OWN host
liveness probe (pgrep -f scoped to the stage's --stage-id argv, #1955): a
NEGATIVE probe (no runner process) is auto-recovered in place — the driver
re-dispatches through its record + host-dispatch marker + spawn path with no
operator action. A LIVE-but-unregistered process stops dispatched_stale for
INSPECTION with NO re-dispatch (a second runner into the same lineage lock is
the failure this prevents); only an UNPROBEABLE result (pgrep absent / errored /
timed out) hands the manual verify-first re-dispatch to the operator.
A fresh manual fishhawk_dispatch_stage marks a new spawn so a re-invoked drive
reads it as live and polls to convergence rather than re-reporting stale.

A dispatch the host-dispatch marker QUEUES for this host's local concurrency
slot (409 concurrency_slot_queued, ADR-087; #3969) is not a failure, for a
plan, implement or acceptance stage alike: the drive spawns nothing, hands the
stage to this session's slot waiter, and stops awaiting_concurrency_slot. The
waiter keeps the queue row live and, once the stage is admitted, spawns its
runner DETACHED exactly once through the drive's own spawn path, with the
runner binary, argv and token resolved at admission. When this MCP process
already had a waiter for the stage (waiter already_waiting), that FIRST
waiter's spawn inputs govern and the drive's are dropped. A drive re-invoked
while the stage is queued spawns nothing: if the marker answers transitioned:false
while this process's waiter held the stage, the drive stops
awaiting_concurrency_slot again: that waiter may own the spawn, but it may also
have exited without admission (cap expiry, a terminal refusal, or another
session dispatched the stage), so re-invoke after it exits if no runner appears. next_actions lead with
fishhawk_await_stage on the queued stage, then fishhawk_drive_run to resume once
it settles. Any other marker failure still stops host_dispatch_failed with no
spawn.

A refused or errored tool call mid-drive (this verb's own error, or a 409 from a
verb you call between drives) is a STATE signal, not a stop condition: re-read
fishhawk_get_run_status and act on its next_actions before ending the turn
(#5214).

Requires the fishhawk-runner binary to resolve on the MCP server's host, like
fishhawk_run_stage / fishhawk_dispatch_stage (local-only by design, ADR-024).
Reach for fishhawk_dispatch_stage instead to drive a single stage by hand.
`),
	}, resolver.driveRun)
}

// driveRun is the tool handler: the bounded, resumable drive loop.
func (r *runResolver) driveRun(ctx context.Context, req *mcp.CallToolRequest, in DriveRunInput) (*mcp.CallToolResult, DriveRunOutput, error) {
	res, out, err := r.driveRunLoop(ctx, req, in)
	if err == nil {
		r.driveAttachGateBlocks(ctx, &out)
	}
	return res, out, err
}

// driveHandoffStop reports whether a stop hands the run to a human: a
// decision_required:<state> or paged:<event> stop.
func driveHandoffStop(reason string) bool {
	return strings.HasPrefix(reason, "decision_required:") || strings.HasPrefix(reason, "paged:")
}

// driveAttachGateBlocks enriches a hand-off stop with the gate view's captain
// block (E76.3 / #3766, ADR-083 rule 4) and precedent block (E75.4 / #3732,
// ADR-082 decision (c)) so the hand-off names who is being handed to and how
// this kind of gate was decided before. ONE best-effort read serves both: a
// hand-off stop is terminal and must never fail on an enrichment, so a read
// error appends a warning and leaves the stop otherwise unchanged (both blocks
// nil). Every other stop makes no read.
func (r *runResolver) driveAttachGateBlocks(ctx context.Context, out *DriveRunOutput) {
	if !driveHandoffStop(out.StoppedReason) {
		return
	}
	runUUID, err := uuid.Parse(out.RunID)
	if err != nil {
		return
	}
	gv, err := r.api.GetGateView(ctx, runUUID, "")
	if err != nil {
		out.Warnings = append(out.Warnings, "gate-view read for the captain hand-off failed; captain and precedent omitted: "+err.Error())
		return
	}
	out.Captain = gv.Captain
	out.Precedent = gv.Precedent
}

// driveRunLoop is the drive loop proper; driveRun wraps it with the hand-off
// captain + precedent enrichment.
func (r *runResolver) driveRunLoop(ctx context.Context, req *mcp.CallToolRequest, in DriveRunInput) (*mcp.CallToolResult, DriveRunOutput, error) {
	if in.RunID == "" {
		return nil, DriveRunOutput{}, errors.New("run_id is required")
	}
	runUUID, err := uuid.Parse(in.RunID)
	if err != nil {
		return nil, DriveRunOutput{}, fmt.Errorf("run_id %q is not a valid UUID: %w", in.RunID, err)
	}

	// Confinement of the SUPPLIED working_dir (E66.63 / #3589), placed here —
	// ahead of EVERY backend read — so a refusal dials nothing at all. The
	// resolveWorkingDir chokepoint confines it again (and is what confines the
	// E66.42 INHERITED binding, which is only knowable after the run read), so
	// this early guard and the chokepoint are independent controls: deleting
	// either leaves the other's counterfactual red.
	if cerr := r.confinePath("working_dir", in.WorkingDir); cerr != nil {
		return nil, DriveRunOutput{}, cerr
	}
	// runner_binary is refused over HTTP (E66.64 / #4476), here — ahead of
	// every backend read and the loop's first act — so the refusal commits
	// nothing. It also covers an injected driveSpawn seam, which skips the
	// resolveRunnerBinary chokepoint below.
	if rerr := r.refuseHTTPRunnerBinary(in.RunnerBinary); rerr != nil {
		return nil, DriveRunOutput{}, rerr
	}

	// Resolve working_dir transport-conditionally BEFORE the spawn-seam/binary
	// resolution and before the drive loop takes its first act (#2479). An
	// omitted/relative working_dir over HTTP fails here with a clean error, so no
	// act is recorded and no runner is spawned on a refused call. Fold the
	// resolved ABSOLUTE dir back onto `in` so every downstream consumer — the
	// composeRunnerArgv dispatch literal, the best-effort repo detection, and the
	// driveDecisionActions next_actions params — carries it. Run-aware (E66.42 /
	// #2482): an omitted parameter inherits the run's start_run binding (the
	// INHERITED value is what folds back onto `in` and reaches driveDecisionActions);
	// a conflicting explicit value is refused; a run-read failure fails closed over HTTP.
	workingDir, err := r.resolveWorkingDirForRun(ctx, runUUID, in.WorkingDir)
	if err != nil {
		return nil, DriveRunOutput{}, err
	}
	in.WorkingDir = workingDir

	// Resolve the spawn seam + binary once. When a spawn seam is injected
	// (tests) the real binary resolution is skipped so the loop runs without a
	// runner on PATH; the production nil-seam path resolves the binary exactly
	// as fishhawk_dispatch_stage does.
	spawn := r.driveSpawn
	binary := in.RunnerBinary
	if spawn == nil {
		spawn = spawnRunnerStageDetached
		binary, err = r.resolveRunnerBinary(in.RunnerBinary)
		if err != nil {
			return nil, DriveRunOutput{}, err
		}
	}

	// Forge target (E45.46 / #3463), resolved ONCE per drive invocation before
	// the loop's first spawn — forge is immutable on a run row, and the loop's
	// per-iteration fetchRunDriveView (the same single-run route) is
	// deliberately NOT used for this: one derivation path, one helper. A
	// refusal here is surfaced as a stopped_reason + warning with NO spawn (the
	// drive contract for a pre-spawn refusal), never a github default.
	var warnings []string
	if ctx.Err() != nil {
		// A context already cancelled before the first read keeps its distinct
		// context_cancelled stop (the loop's own check would otherwise be
		// pre-empted by the helper's read failing on the dead context).
		return nil, DriveRunOutput{
			RunID: runUUID.String(), ResolvedWorkingDir: workingDir,
			StoppedReason: stoppedContextCancelled,
			Warnings:      []string{"context cancelled: " + ctx.Err().Error()},
		}, nil
	}
	forgeTarget, ferr := r.resolveRunForgeTarget(ctx, runUUID)
	if ferr != nil {
		return nil, DriveRunOutput{
			RunID: runUUID.String(), ResolvedWorkingDir: workingDir,
			StoppedReason: stoppedForgeUnresolved,
			Warnings:      []string{ferr.Error()},
		}, nil
	}
	baseBranch, berr := forgeTarget.resolveSpawnBaseBranch(runUUID, in.BaseBranch)
	if berr != nil {
		return nil, DriveRunOutput{
			RunID: runUUID.String(), ResolvedWorkingDir: workingDir,
			StoppedReason: stoppedBaseBranchUnresolved,
			Warnings:      []string{berr.Error()},
		}, nil
	}

	// Resolve the repo once (best-effort): implement dispatch needs it, but a
	// missing repo is a warning here — the per-stage spawn surfaces a real
	// failure rather than blocking the whole drive. A gitlab run defaults an
	// omitted github_repo to the run row's project path and skips the
	// github.com-only origin auto-detect entirely (E45.46 / #3463).
	repo := in.GitHubRepo
	if repo == "" && forgeTarget.Forge == startRunForgeGitLab {
		repo = forgeTarget.Repo
	}
	if repo == "" {
		if detected, derr := runStageDetectGitHubRepo(workingDir); derr == nil {
			repo = detected
		} else {
			warnings = append(warnings,
				fmt.Sprintf("github_repo not set and origin auto-detect failed (%v); implement dispatch may fail to open a PR.", derr))
		}
	}

	maxMinutes := in.MaxMinutes
	if maxMinutes <= 0 {
		maxMinutes = defaultDriveMaxMinutes
	}
	if maxMinutes > maxDriveMaxMinutes {
		maxMinutes = maxDriveMaxMinutes
	}
	wall := time.Duration(maxMinutes) * time.Minute
	if r.driveMaxWallclock > 0 {
		wall = r.driveMaxWallclock
	}
	start := time.Now()
	deadline := start.Add(wall)

	pollInterval := r.drivePollInterval
	if pollInterval <= 0 {
		pollInterval = defaultDrivePollInterval
	}

	// Progress heartbeat (defect 2, #1905): a >30-min drive would otherwise be
	// aborted by the client's idle timeout. Capture the client-supplied
	// progressToken exactly as run_stage.go:443-447 / run_children.go:240-242
	// do, and emit a best-effort NotifyProgress once per poll iteration. MCP
	// progress is opt-in per spec: no token (or no session) -> no emission.
	var progToken any
	if req != nil && req.Params != nil {
		progToken = req.Params.GetProgressToken()
	}
	var progress float64

	out := DriveRunOutput{RunID: runUUID.String(), ResolvedWorkingDir: workingDir, Warnings: warnings}

	spawned := map[string]bool{}        // stage IDs spawned this invocation (idempotency guard)
	dispatchedCount := map[string]int{} // stage ID -> dispatch count (fixup_redispatch discriminator)
	stall := 0
	var lastSig string
	mergeQueued := false // a delegated merge was queued; poll for the webhook-settle, don't re-act
	// No-progress guard state (#2381): the most recent delegated gate act's run/
	// stage signature + action, so a second consecutive identical act with an
	// unchanged signature can be bounded rather than looped to max_minutes.
	noProgressActs := 0
	haveActed := false
	var lastActedSig, lastActedAction string

	// mergeNotReadySkipGate (#4676, Z4, CC10): after a RESUMABLE delegated
	// merge_not_ready the next gate call is skipped for one poll tick, so the
	// gate (with its forge reads and forced republish) is called on alternate
	// ticks while every tick keeps the pollInterval heartbeat and
	// amendment-window checks.
	mergeNotReadySkipGate := false

	// QUEUED-MERGE MEMORY across invocations: a prior run_auto_driven act:gate
	// merge row means a merge was already queued on an earlier invocation, so a
	// resume during merge latency must poll for the webhook-settle instead of
	// re-calling the gate (no duplicate gate:merge act, no merge re-dispatch).
	// FAIL-OPEN on a read error, unlike the dispatch-path fail-closed: this check
	// opens NO code-execution surface — the worst case of a false negative is the
	// pre-existing duplicate gate:merge attribution row, so fail-closed halting
	// would trade a benign duplicate for a wedge.
	if queued, merr := r.driveHasPriorGateMergeRow(ctx, runUUID); merr != nil {
		out.Warnings = append(out.Warnings,
			"prior gate:merge poll failed; continuing (fail-open, merge memory not seeded): "+merr.Error())
	} else if queued {
		mergeQueued = true
	}

	// The implement review round hold the loop's LATEST step-(c) pass observed
	// (#5298 W1), so a deadline reached while acceptance is held names the
	// reason. Cleared on every step-(c) pass before it is re-evaluated, so a
	// hold that another actor released (acceptance dispatched elsewhere, or
	// implement re-opened) never names a stale hold at the deadline.
	var lastRoundHold string
	var lastRoundHoldStatus *ReviewStatus
	var lastRoundHoldRun *Run
	var lastRoundHoldStages []Stage

	for {
		if time.Now().After(deadline) {
			out.StoppedReason = stoppedTimeout
			if lastRoundHold != "" {
				out.Warnings = append(out.Warnings, fmt.Sprintf(
					"max_minutes elapsed while the acceptance stage was held by the implement review round (%s); acceptance dispatches once the round settles", lastRoundHold))
				out.NextActions = roundHoldNextActions(lastRoundHoldRun, lastRoundHoldStages, lastRoundHold, lastRoundHoldStatus)
				r.resolveImplementReviewNotStartedShape(ctx, runUUID, lastRoundHoldRun, lastRoundHoldStages, out.NextActions)
			}
			return nil, out, nil
		}
		if ctx.Err() != nil {
			out.StoppedReason = stoppedContextCancelled
			out.Warnings = append(out.Warnings, "context cancelled: "+ctx.Err().Error())
			return nil, out, nil
		}

		// Read the run via fetchRunDriveView (the SAME GET /v0/runs/{id}, richer
		// decode carrying derived_status): the drive taxonomy keys the acceptance
		// unblock on the backend's authoritative derived_status rather than
		// re-classifying from raw stage rows (#1961). The embedded Run keeps every
		// State/RunnerKind/WorkflowID/PullRequestURL usage working.
		view, gerr := r.fetchRunDriveView(ctx, runUUID)
		if gerr != nil {
			return nil, out, fmt.Errorf("drive: get run: %w", gerr)
		}
		runRow := &view.Run
		// The backend stamps derived_status acceptance_pending precisely when
		// review evidence is terminal and required checks are green while the human
		// review row still sits awaiting_approval — the settled-evidence signal that
		// unblocks a mechanical acceptance dispatch. Absent (non-drive run, or any
		// other derived value) behavior stays byte-identical.
		acceptancePendingDerived := view.DerivedStatus == derivedAcceptancePending
		// Local-only guard (authz): the drive loop records + host-spawns a LOCAL
		// runner for every dispatchable stage, so a run whose runner_kind is not
		// 'local' must be rejected BEFORE anything reaches the record-act /
		// composeRunnerArgv / spawn seam — no non-local run may expand the host
		// code-execution surface. This is a permanent misuse (a github_actions run
		// never becomes local), so it fails loud as an error rather than a
		// resumable stopped_reason. Checked every iteration but returns on the
		// first, so a runner_kind that somehow flips mid-drive is also caught.
		if runRow.RunnerKind != driveRunnerKindLocal {
			kind := runRow.RunnerKind
			if kind == "" {
				kind = "github_actions" // backend default when unset
			}
			return nil, DriveRunOutput{}, fmt.Errorf(
				"run %s is runner_kind=%s, but fishhawk_drive_run is local-only (ADR-024): it records and host-spawns a LOCAL runner for every stage. To drive a run from the operator host, start a NEW run with runner_kind=local; a github_actions run executes through the Actions workflow channel",
				runUUID, kind)
		}
		out.RunState = runRow.State
		if runStateIsTerminal(runRow.State) {
			switch runRow.State {
			case "succeeded":
				out.StoppedReason = stoppedMerged
			case "failed":
				out.StoppedReason = stoppedRunFailed
			case "cancelled":
				out.StoppedReason = stoppedCancelled
			}
			return nil, out, nil
		}

		// A delegated merge was dispatched on a prior iteration. On a
		// head-pinned GitHub run it was one synchronous REST merge at the
		// verified head (#4676), which the pull_request webhook settles; an
		// unpinned dispatch is settled by GitHub auto-merge via the same
		// webhook. Poll the run state ONLY — never re-call the gate: the D1
		// claim answers already-claimed and a re-call appends a duplicate
		// run_auto_driven act:gate merge row every interval — until the run
		// settles terminal (handled at the top of the loop) or the deadline
		// elapses.
		if mergeQueued {
			driveSleep(ctx, pollInterval)
			continue
		}

		// Open this iteration's live-waiter window BEFORE the stage read
		// (#3969): a slot waiter in this process that is live at any point
		// from here to the host-dispatch marker's answer owns that stage's
		// spawn (liveWaiterOwnsSpawn at the marker site below).
		waiterMark := slotWaiters.mark()
		stages, serr := r.api.ListRunStages(ctx, runUUID)
		if serr != nil {
			return nil, out, fmt.Errorf("drive: list stages: %w", serr)
		}

		// Progress heartbeat once per loop iteration (best-effort, opt-in): a
		// healthy long drive keeps the client's idle timeout from aborting it.
		// Emitted only when the caller supplied a progressToken AND the request
		// carries a live session (the go-sdk emission seam, mirroring
		// run_stage.go:1117). A failed notify is swallowed — the drive is
		// authoritative, the heartbeat advisory.
		if progToken != nil && req != nil && req.Session != nil {
			progress++
			_ = req.Session.NotifyProgress(ctx, &mcp.ProgressNotificationParams{
				ProgressToken: progToken,
				Progress:      progress,
				Message:       driveProgressMessage(runRow, stages, len(out.StepsTaken), time.Since(start)),
			})
		}

		// (b) A pending scope amendment is ALWAYS a decision — no delegation
		// knob covers amendments, and its window times out in minutes.
		if pending, aerr := r.driveScopeAmendmentPending(ctx, runUUID); aerr != nil {
			// FAIL-CLOSED: we cannot confirm no amendment is parked, and a
			// pending amendment is a human decision. STOP rather than fall
			// through to (c) dispatch — an unreadable amendment state must never
			// open the code-execution path (concern: audit-read failure was
			// downgraded to a warning and the loop continued into record+spawn).
			out.StoppedReason = stoppedAmendmentCheckFailed
			out.Warnings = append(out.Warnings, "scope-amendment poll failed; stopping fail-closed: "+aerr.Error())
			out.NextActions = driveDecisionActions("scope_amendment_requested", runUUID, in.WorkingDir)
			return nil, out, nil
		} else if pending {
			out.StoppedReason = "decision_required:scope_amendment_requested"
			out.NextActions = driveDecisionActions("scope_amendment_requested", runUUID, in.WorkingDir)
			return nil, out, nil
		}

		// A failed acceptance stage on a non-terminal run is the server's
		// category-C acceptance park (#4356): stop with the retry decision
		// rather than polling the still-open review stage until the deadline.
		// Nothing is recorded or spawned on this path.
		if acc := stageByType(stages, "acceptance"); acc != nil && acc.State == "failed" {
			out.StoppedReason = stoppedAcceptanceStageFailed
			out.NextActions = acceptanceStageFailedNextActions(runRow, acc, stages)
			return nil, out, nil
		}

		// A failed implement stage on a non-terminal run is the server's
		// category-C implement park (#4426): stop with the retry decision rather
		// than walking on to the pending acceptance/review stages below it (the
		// server never dispatches past a failed stage, and host-dispatch refuses
		// it 409 earlier_stage_failed). Nothing is recorded or spawned.
		if impl := stageByType(stages, "implement"); impl != nil && impl.State == "failed" {
			out.StoppedReason = stoppedImplementStageFailed
			out.NextActions = implementFailedNextActions(runRow, stageByType(stages, "plan"), stageByType(stages, "review"), impl)
			return nil, out, nil
		}

		// (c) Dispatch the first host-dispatchable stage — record BEFORE spawn.
		lastRoundHold, lastRoundHoldStatus, lastRoundHoldRun, lastRoundHoldStages = "", nil, nil, nil
		disp := driveDispatchableStage(stages, spawned, acceptancePendingDerived)
		// The implement review ROUND hold (#5298): a spawnable acceptance waits
		// for the implement round to settle, whether it is in flight or expected
		// but not yet recorded. Both codes POLL (stall reset, no gate call), so a
		// decomposed parent whose consolidated round has not started polls to the
		// deadline, which then names the hold. A read error stops fail-closed: an
		// unreadable round must never open the acceptance spawn.
		if disp != nil && disp.Type == "acceptance" && hostDispatchSpawnable(*disp) {
			accHold, accSt, accErr := r.acceptanceRoundHoldStatus(ctx, runUUID, stages)
			if accErr != nil {
				out.StoppedReason = stoppedDispatchCheckFailed
				out.Warnings = append(out.Warnings,
					"implement review-status read for the acceptance round hold failed; stopping fail-closed: "+accErr.Error())
				out.NextActions = driveDecisionActions("stalled", runUUID, in.WorkingDir)
				return nil, out, nil
			}
			lastRoundHold, lastRoundHoldStatus, lastRoundHoldRun, lastRoundHoldStages = accHold, accSt, runRow, stages
			if accHold != "" {
				stall = 0
				driveSleep(ctx, pollInterval)
				continue
			}
		}
		if disp != nil {
			stall = 0
			recordName := driveDispatchName(*disp, dispatchedCount)
			// A prior run_auto_driven dispatch row for this stage name is a
			// crash-resume / re-open signal (drives the retry note below).
			// FAIL-CLOSED on a read error: an unreadable audit state must NEVER be
			// silently downgraded to "no prior row". On a resume that observes a
			// still-'dispatched' stage, downgrading would let the loop record +
			// host-spawn a SECOND runner while the first is in flight (concurrent
			// repository command execution). Halt instead.
			priorRow, newestDispatchSeq, herr := r.driveHasPriorDispatchRow(ctx, runUUID, recordName)
			if herr != nil {
				out.StoppedReason = stoppedDispatchCheckFailed
				out.Warnings = append(out.Warnings,
					fmt.Sprintf("prior-dispatch-row poll for %s failed; stopping fail-closed: %v", recordName, herr))
				out.NextActions = driveDecisionActions("stalled", runUUID, in.WorkingDir)
				return nil, out, nil
			}
			// Cross-invocation in-flight guard (#1912): post-#1912 a 'dispatched'
			// stage THIS invocation did not spawn (dispatchedCount==0) has a runner
			// in flight — the host-dispatch spawn marker CAS-flipped it 'dispatched'
			// from a PRIOR driver invocation OR a manual fishhawk_dispatch_stage. A
			// fresh invocation's per-run `spawned` map cannot see it, and
			// driveDispatchableStage returns it. Treat it as in-flight and POLL;
			// never host-spawn a SECOND runner for the same stage. Only past the
			// liveness threshold with no running flip do we probe host liveness
			// (#1955): a DEAD probe auto-recovers by falling through to the
			// record+spawn path below; a LIVE or UNPROBEABLE result stops
			// dispatched_stale and NEVER spawns. A 'pending'/'awaiting_host_dispatch'
			// stage never reaches here (its state is not 'dispatched'); it is recorded
			// + host-spawned below, which is the auto-dispatch of a parked implement
			// (#1912).
			staleRedispatch := false
			if disp.State == "dispatched" && dispatchedCount[disp.ID] == 0 {
				staleAfter := r.driveDispatchedStaleAfter
				if staleAfter <= 0 {
					staleAfter = defaultDriveDispatchedStaleAfter
				}
				// Anchor staleness on the newest spawn timestamp: max(UpdatedAt,
				// StartedAt). Post-#1912 the awaiting_host_dispatch → dispatched spawn
				// flip stamps UpdatedAt, so UpdatedAt IS the spawn signal — the #1905
				// dispatch-row timestamp max-in is removed (the marker, not a separate
				// audit row, is now the timestamp of record). StartedAt (set on the
				// running flip) can only be newer. A zero-value anchor (no timestamped
				// evidence) degrades to polling — fail toward polling, never toward a
				// stale stop or a spawn.
				anchor := disp.UpdatedAt
				if disp.StartedAt != nil && disp.StartedAt.After(anchor) {
					anchor = *disp.StartedAt
				}
				if !anchor.IsZero() && time.Since(anchor) > staleAfter {
					age := time.Since(anchor).Round(time.Second)
					// Past the threshold: probe host runner liveness ourselves rather
					// than unconditionally handing the pgrep to the operator (#1955). The
					// MCP server runs on the host that spawned the runner (ADR-024) and the
					// runner argv carries `--stage-id <uuid>`, so the probe is precise.
					probe := r.driveProbeRunnerLiveness
					if probe == nil {
						probe = probeRunnerLiveness
					}
					switch probe(ctx, disp.ID) {
					case runnerDead:
						// Negative probe: no process carries this stage id, so the spawned
						// runner genuinely died. AUTO-RECOVER — do NOT stop; warn and fall
						// through to the record-act → host-dispatch marker → spawn sequence
						// below, carrying a stale-re-dispatch note. dispatchedCount stays 0
						// here so the fixup-attribution computation below still runs; the
						// spawn then marks spawned[disp.ID]/dispatchedCount so this guard
						// cannot re-trip this invocation and driveAnyInFlight polls the fresh
						// runner.
						out.Warnings = append(out.Warnings, fmt.Sprintf(
							"stage %s (%s) sat in 'dispatched' for %s, past the %s runner-liveness threshold; a host liveness probe (pgrep -f on the stage id) found NO matching runner process, so the spawn died at or just after launch — auto-re-dispatching (stale re-dispatch: liveness probe found no runner process).",
							disp.Type, disp.ID, age, staleAfter))
						staleRedispatch = true
						// fall through (NOT continue/return) to record + spawn below.
					case runnerLive:
						// A process carrying this stage id IS alive yet never flipped
						// 'running' — anomalous (a live process stuck past the prompt-fetch
						// window). STOP and NEVER spawn: a second runner into the same lineage
						// lock stays impossible by construction.
						out.StoppedReason = stoppedDispatchedStale
						out.Warnings = append(out.Warnings, fmt.Sprintf(
							"stage %s (%s) has sat in 'dispatched' for %s, past the %s runner-liveness threshold, yet a host process matching this stage id IS live (pgrep -f on the stage id) and never fetched its prompt to flip it to 'running' — anomalous. Inspect the dispatch's log_path; do NOT re-dispatch while that process lives, because a second runner into the same lineage lock is the failure this driver exists to prevent.",
							disp.Type, disp.ID, age, staleAfter))
						// A LIVE process is confirmed present, so the manual verify-and-
						// re-dispatch instruction MUST NOT survive here (it belongs only to
						// the UNKNOWN/unprobeable branch): re-dispatching would spawn the very
						// second runner this driver exists to prevent. Hand back an
						// inspect-only next action instead.
						out.NextActions = driveDecisionActions("dispatched_stale_live", runUUID, in.WorkingDir)
						return nil, out, nil
					default: // runnerUnknown
						// pgrep absent / exit ≥2 / timeout / other exec error: we cannot
						// confirm the runner dead, so DEGRADE to today's manual verify-first
						// stop verbatim — never auto-spawn on an ambiguous probe.
						out.StoppedReason = stoppedDispatchedStale
						out.Warnings = append(out.Warnings, fmt.Sprintf(
							"stage %s (%s) has sat in 'dispatched' for %s (newest spawn timestamp), past the %s runner-liveness threshold, and no prompt fetch flipped it to 'running' — the spawned runner never reached its prompt fetch (it died at or just after spawn). Before re-dispatching, FIRST verify no runner process is live on this host — check `pgrep -f fishhawk-runner` and the dispatch's log_path — because a second runner into the same lineage lock is the failure this driver exists to prevent. Only if none is live, re-dispatch by hand with fishhawk_dispatch_stage, then re-invoke fishhawk_drive_run.",
							disp.Type, disp.ID, age, staleAfter))
						out.NextActions = driveDecisionActions("dispatched_stale", runUUID, in.WorkingDir)
						return nil, out, nil
					}
				} else {
					// Anchor fresh (or the zero-value degrade): poll and re-evaluate the
					// threshold next iteration. Deliberately NOT a one-shot spawned[] mark —
					// leaving the stage dispatchable lets this guard re-trip once the
					// threshold passes mid-invocation.
					driveSleep(ctx, pollInterval)
					continue
				}
			}
			note := ""
			if priorRow {
				// A run_auto_driven dispatch row already exists for this stage
				// name and the stage is still dispatchable (pending) — a
				// crash-resume. Re-record honestly with a retry note.
				note = "retry"
			}
			// Cross-invocation fixup_redispatch attribution: a fresh invocation
			// (dispatchedCount==0) re-dispatching a still-'pending' implement stage
			// that a prior invocation already dispatched, where a
			// stage_fixup_triggered row is NEWER than that newest implement dispatch
			// row, is a fix-up re-open from a prior invocation. Attribute the record
			// as fixup_redispatch rather than a generic implement retry.
			// recordName=="implement" excludes the intra-invocation path
			// (dispatchedCount>0), which driveDispatchName already names
			// fixup_redispatch.
			if disp.Type == "implement" && recordName == "implement" && dispatchedCount[disp.ID] == 0 && priorRow {
				fixupSeq, ferr := r.driveNewestFixupTriggeredSeq(ctx, runUUID)
				if ferr != nil {
					// FAIL-CLOSED on the code-execution path, exactly as the prior-
					// dispatch-row read: never downgrade an unreadable audit state,
					// which precedes a record + host-spawn.
					out.StoppedReason = stoppedDispatchCheckFailed
					out.Warnings = append(out.Warnings,
						fmt.Sprintf("fixup-attribution poll failed; stopping fail-closed: %v", ferr))
					out.NextActions = driveDecisionActions("stalled", runUUID, in.WorkingDir)
					return nil, out, nil
				}
				if fixupSeq > newestDispatchSeq {
					recordName = "fixup_redispatch"
					note = ""
				}
			}
			if staleRedispatch {
				// A dead-runner auto-recovery (#1955): mark the record-act note so the
				// audit trail distinguishes this stale re-dispatch (after a negative
				// liveness probe) from a plain dispatch or a crash-resume retry. Applied
				// after the fixup-attribution block so recordName's fixup_redispatch vs
				// implement classification is preserved while the note names the recovery.
				note = staleRedispatchNote
			}
			// Acceptance-dispatch admission (#1928): before recording + spawning
			// an acceptance dispatch, ask the backend to short-circuit an
			// all-skip-with-basis / empty-criteria plan (a not_validated verdict,
			// #2347) or an out-of-scope plan (an acceptance_skipped_out_of_scope
			// marker, no verdict). On a hit the stage settles server-side with no
			// preview — record NO act, spawn nothing, and let the next poll observe
			// the terminal stage. Fail OPEN on a TRANSPORT error (network / 5xx):
			// append a warning and fall through to today's record+spawn path (which
			// opens no NEW
			// code-execution surface); a short_circuited:false result is the normal
			// no-op with no warning. A 4xx admission REJECTION (403
			// cross_run_admission etc.) is NOT fail-open — it halts the drive so a
			// runner never spawns after the backend rejected the request on
			// authorization grounds.
			if disp.Type == "acceptance" {
				accStageUUID, perr := uuid.Parse(disp.ID)
				if perr != nil {
					return nil, out, fmt.Errorf("drive: resolved stage_id %q not a UUID: %w", disp.ID, perr)
				}
				admission, warn, admitErr := r.maybeShortCircuitAcceptance(ctx, runUUID, accStageUUID)
				if admitErr != nil {
					return nil, out, admitErr
				}
				if warn != "" {
					out.Warnings = append(out.Warnings, warn)
				}
				if admission != nil && admission.ShortCircuited {
					out.StepsTaken = append(out.StepsTaken, DriveStep{
						Kind: "dispatch", Stage: "acceptance", Delegated: false,
						Note: acceptanceShortCircuitWarning(admission, false) + " No runner spawned, no act recorded.",
					})
					spawned[disp.ID] = true
					driveSleep(ctx, pollInterval)
					continue
				}
				// Acceptance target-identity gate (#1953): a needs_target admission
				// means the runner would validate against a live target — probe it
				// FROM THIS HOST BEFORE recording an act or spawning. Unreachable/
				// stale STOPS the drive resumably (acceptance_needs_target) without
				// record-act or spawn, so the stage stays awaiting_host_dispatch and a
				// re-invocation with the same run_id dispatches cleanly once the
				// operator provisions the target. An UNRESOLVED expected head stops
				// the drive the same way (#3091,
				// acceptance_expected_head_unresolved) instead of proceeding
				// unverified. Verified/unverifiable/no-hosts/preview-cmd-set all
				// proceed (nil refusal).
				// #4659 / #3796: the stage's declared provisioner (or the legacy
				// variable) resolves the provisioning; autoPreview is false
				// because the drive loop carries no auto_preview flag, so an
				// undeclared stage is probed rather than refused.
				if refusal, gwarn := r.checkAcceptanceTarget(ctx, admission, acceptanceTargetOpts{
					workingDir:   in.WorkingDir,
					provisioning: resolveAcceptanceProvisioning(r.getenv, disp.AcceptanceProvisioner),
				}); refusal != nil {
					out.StepsTaken = append(out.StepsTaken, DriveStep{
						Kind: "dispatch", Stage: "acceptance", Delegated: false,
						Note: fmt.Sprintf(
							"acceptance target %q not ready for head %s (%s); NOT spawning — %s",
							refusal.TargetHost, refusal.ExpectedHeadSHA, refusal.Detail, refusal.Remediation),
					})
					out.StoppedReason = stoppedAcceptanceNeedsTarget
					out.NextActions = driveDecisionActions(stoppedAcceptanceNeedsTarget, runUUID, in.WorkingDir)
					return nil, out, nil
				} else if gwarn != "" {
					out.Warnings = append(out.Warnings, gwarn)
				}
			}

			// Compose the argv BEFORE the record-act (#5095): it reads no state the
			// act or marker changes, and composing here is what makes an unsupported
			// executor agent refuse with no act, marker or spawn.
			argv, aerr := r.composeStageRunnerArgv(RunStageInput{
				RunID:      in.RunID,
				Workflow:   runRow.WorkflowID,
				Stage:      disp.Type,
				WorkingDir: in.WorkingDir,
				GitHubRepo: repo,
				BaseBranch: baseBranch,
			}, *disp, repo, baseBranch, true, forgeTarget)
			if aerr != nil {
				out.StoppedReason = stoppedExecutorAgentUnsupported
				out.Warnings = append(out.Warnings, aerr.Error())
				out.NextActions = driveDecisionActions(stoppedExecutorAgentUnsupported, runUUID, in.WorkingDir)
				return nil, out, nil
			}

			if _, rerr := r.api.RecordAutoDriveAct(ctx, runUUID, RecordAutoDriveAct{
				Action: autoDriveDispatchActionName,
				Stage:  recordName,
				Source: driveSourceTag,
				Note:   note,
			}); rerr != nil {
				// FAIL by construction: the record failed, so we do NOT spawn.
				out.StoppedReason = stoppedUnrecordedAct
				out.Warnings = append(out.Warnings,
					fmt.Sprintf("record-act for %s failed; NOT dispatching: %v", recordName, rerr))
				return nil, out, nil
			}

			stageUUID, perr := uuid.Parse(disp.ID)
			if perr != nil {
				return nil, out, fmt.Errorf("drive: resolved stage_id %q not a UUID: %w", disp.ID, perr)
			}
			// Mark the host spawn BEFORE spawning (#1912), between record-act and
			// spawn: the endpoint CAS-flips {pending, awaiting_host_dispatch} →
			// dispatched so post-#1912 'dispatched' unambiguously means a spawn
			// attempt exists — the signal the in-flight/stale guard above anchors on.
			// FAIL CLOSED — a transport error or 4xx means NO spawn (an unmarked
			// spawn would recreate the ambiguity #1912 removes). transitioned:false
			// (already 'dispatched') proceeds — unless this process's slot waiter
			// held the stage in this iteration (below); the guard above already
			// handled the unspawned-this-invocation dispatched case, so reaching
			// here means a pending/awaiting_host_dispatch stage the marker flips
			// forward.
			//
			// A 409 concurrency_slot_queued (#3969 / ADR-094 D1) is NOT a marker
			// failure: the stage was queued for this host's local concurrency
			// slot and left at awaiting_host_dispatch. This one site serves plan,
			// implement and acceptance dispatches alike. Spawn nothing; hand the
			// stage to this session's slot waiter and stop
			// awaiting_concurrency_slot.
			//
			// transitioned:false while a slot waiter in this process held the
			// stage since this iteration's stage read is NOT the dead-runner
			// re-dispatch: the waiter may have been admitted inside that window
			// and own the spawn, so spawning here could be a SECOND runner
			// (#3969). Stop awaiting_concurrency_slot instead; an admitted
			// waiter's own spawn inputs govern, and a waiter that exited without
			// admission leaves the re-invoke as the recovery (liveWaiterHeldNote).
			hdRes, hderr := r.api.HostDispatchStage(ctx, runUUID, stageUUID)
			report := func(ctx context.Context, category, reason, detail string, exitCode int) error {
				_, e := r.api.ReportStageFailure(ctx, runUUID, stageUUID, category, reason, detail, exitCode)
				return e
			}
			probe := r.stageStateProbe(runUUID, disp.ID)
			if q, queued := asConcurrencySlotQueued(hderr); queued {
				prepare := r.driveQueuedPrepare(RunStageInput{
					RunID:      in.RunID,
					Workflow:   runRow.WorkflowID,
					Stage:      disp.Type,
					WorkingDir: in.WorkingDir,
					GitHubRepo: repo,
					BaseBranch: baseBranch,
				}, *disp, repo, baseBranch, forgeTarget, in.RunnerBinary)
				spec := newQueuedSlotSpec(runUUID, stageUUID, q, r.api, prepare, detachedSpawnFunc(spawn), report, probe)
				slot, queuedWarning := startQueuedSlotWaiter(q, spec, "fishhawk_drive_run")
				out.StepsTaken = append(out.StepsTaken, DriveStep{
					Kind: "dispatch", Stage: recordName, Delegated: false,
					Note: fmt.Sprintf(
						"queued for the local concurrency slot (group %q, limit %d, position %d; waiter %s); NO runner spawned by the drive — the slot waiter spawns it on admission",
						slot.Group, slot.Limit, slot.Position, slot.Waiter),
				})
				out.StoppedReason = stoppedAwaitingConcurrencySlot
				out.Warnings = append(out.Warnings, queuedWarning)
				if q.CapacityWarning != nil {
					out.Warnings = append(out.Warnings, fmt.Sprintf("%s: %s", recordName, q.CapacityWarning.note(r.api.capacityWarningHost())))
				}
				out.NextActions = driveSlotQueuedActions(runUUID, disp.ID, disp.Type, in.WorkingDir)
				return nil, out, nil
			}
			if hderr != nil {
				out.StoppedReason = stoppedHostDispatchFailed
				out.Warnings = append(out.Warnings, fmt.Sprintf(
					"host-dispatch marker for %s failed; NOT spawning (fail-closed): %v", recordName, hderr))
				return nil, out, nil
			}
			if hdRes != nil && hdRes.CapacityWarning != nil {
				out.Warnings = append(out.Warnings, fmt.Sprintf("%s: %s", recordName, hdRes.CapacityWarning.note(r.api.capacityWarningHost())))
			}
			if liveWaiterOwnsSpawn(hdRes, stageUUID, waiterMark) {
				out.StepsTaken = append(out.StepsTaken, DriveStep{
					Kind: "dispatch", Stage: recordName, Delegated: false,
					Note: "the host-dispatch marker answered transitioned:false while this session's slot waiter held the stage; NO runner spawned by the drive — the waiter may own the spawn; if no runner appears, re-invoke after it exits",
				})
				out.StoppedReason = stoppedAwaitingConcurrencySlot
				out.Warnings = append(out.Warnings, fmt.Sprintf("%s: %s", recordName, liveWaiterHeldNote("fishhawk_drive_run")))
				out.NextActions = driveSlotQueuedActions(runUUID, disp.ID, disp.Type, in.WorkingDir)
				return nil, out, nil
			}
			// A DEPENDENT decomposition child spawns against the marker's
			// base_branch (the parent's consolidated branch, #2363 / #5299),
			// not the input or the run's default branch; an empty value keeps
			// the composed base.
			var markerWarning string
			argv, markerWarning = markerSpawnArgv(argv, hdRes)
			if markerWarning != "" {
				out.Warnings = append(out.Warnings, markerWarning)
			}
			env := append(os.Environ(), "FISHHAWK_API_TOKEN="+r.api.token)
			if _, spwErr := spawn(binary, argv, env, runUUID.String(), disp.ID, report, probe); spwErr != nil {
				out.StoppedReason = stoppedStageFailed
				out.Warnings = append(out.Warnings,
					fmt.Sprintf("spawn of %s stage failed: %v", disp.Type, spwErr))
				return nil, out, nil
			}
			spawned[disp.ID] = true
			dispatchedCount[disp.ID]++
			stepNote := "mechanical stage dispatch"
			if staleRedispatch {
				stepNote = "stale re-dispatch after a negative liveness probe (auto-recovery)"
			}
			out.StepsTaken = append(out.StepsTaken, DriveStep{
				Kind: "dispatch", Stage: recordName, Delegated: false,
				Note: stepNote,
			})
			driveSleep(ctx, pollInterval)
			continue
		}

		// (d) A stage or review is still in flight — poll.
		if driveAnyInFlight(stages, spawned) {
			stall = 0
			driveSleep(ctx, pollInterval)
			continue
		}

		// (e-pre) Review-settlement wait at a parked approval gate (defect 1,
		// #1905). A feature_change run creates its human 'review' stage row
		// 'pending' at run creation, so once the plan stage parks
		// awaiting_approval the loop must not spin gate-calls while the advisory
		// agent reviews are still landing: the delegated may_approve can only fire
		// on settled reviews. When a parked approval gate's advisory round is still
		// 'pending' (the #1127 count-based primitive), poll instead of gate-calling.
		if parkedType := driveParkedApprovalStageType(stages); parkedType != "" {
			if reviewStage := driveReviewStageForParkedType(parkedType); reviewStage != "" {
				st, rerr := r.reviewStatusFor(ctx, runUUID, reviewStage)
				switch {
				case rerr != nil:
					// FAIL TOWARD THE OPERATOR: an unreadable review state at a
					// parked gate appends a warning and falls through to the
					// gate/decision return (which hands the operator a decision).
					// Unlike the dispatch-path fail-closed, this path opens no
					// code-execution surface, so failing toward a decision — not a
					// wedge — is correct.
					out.Warnings = append(out.Warnings, fmt.Sprintf(
						"review-status poll for the parked %s gate failed; falling through to the gate decision: %v",
						parkedType, rerr))
				case st != nil && st.Status == "pending":
					// Reviews still landing: wait for settlement rather than a noisy
					// observe-only gate call every interval.
					stall = 0
					driveSleep(ctx, pollInterval)
					continue
				}
			}
		}

		// (e-nmr) #4676 (CC10): the previous gate call answered a RESUMABLE
		// merge_not_ready, so skip this tick's gate call and poll at the
		// shared cadence: the gate is called on alternate ticks.
		if mergeNotReadySkipGate {
			mergeNotReadySkipGate = false
			stall = 0
			driveSleep(ctx, pollInterval)
			continue
		}

		// (e) Parked at a gate — call the auto-drive endpoint.
		gate, err := r.api.AutoDriveRunGate(ctx, runUUID)
		if err != nil {
			// FAIL-LOUD: the endpoint surfaces a supplementary-append or
			// dispatch failure as an error; stop acting and surface it.
			out.StoppedReason = stoppedGateError
			out.Warnings = append(out.Warnings, "auto-drive gate error: "+err.Error())
			return nil, out, nil
		}
		switch {
		case gate.Paged:
			out.StepsTaken = append(out.StepsTaken, DriveStep{
				Kind: "gate", Action: "page", Note: gate.PageEvent,
			})
			out.StoppedReason = "paged:" + gate.PageEvent
			out.PageEvent = gate.PageEvent
			out.NextActions = driveDecisionActions("paged", runUUID, in.WorkingDir)
			return nil, out, nil
		case gate.Acted:
			stall = 0
			// No-progress guard (#2381): a second consecutive delegated gate act
			// with the SAME action AND an unchanged run/stage signature made no
			// progress (a repeated no-op act, the ~160-row livelock). The FIRST act
			// is always allowed; a legitimate route_fixup/retry re-shapes the stage
			// topology — changing the signature — so it resets the counter and keeps
			// driving. The signature is read from THIS iteration's stages (pre-act),
			// so comparing consecutive acted-gate signatures detects whether the
			// PREVIOUS act changed anything.
			actedSig := driveSignature(runRow, stages)
			if haveActed && actedSig == lastActedSig && gate.Action == lastActedAction {
				noProgressActs++
			} else {
				noProgressActs = 1
			}
			haveActed = true
			lastActedSig = actedSig
			lastActedAction = gate.Action
			// A gate action re-shapes the stage topology (a re-opened stage on
			// retry/route_fixup); clear the per-invocation spawn guard so a
			// re-opened stage is re-dispatched rather than treated as in-flight.
			spawned = map[string]bool{}
			out.StepsTaken = append(out.StepsTaken, DriveStep{
				Kind: "gate", Action: gate.Action, Delegated: true, Note: gate.Note,
			})
			// A merge was dispatched but has not landed: remember it so
			// subsequent iterations poll for the webhook-settle instead of
			// re-calling the gate (which would duplicate the gate:merge
			// attribution row every interval; the D1 claim already refuses a
			// second dispatch).
			if gate.Action == driveActionMerge {
				mergeQueued = true
			}
			// At the threshold, STOP rather than re-act to max_minutes — bounding a
			// repeated no-op delegated act at driveNoProgressThreshold rows.
			if noProgressActs >= driveNoProgressThreshold {
				out.StoppedReason = "decision_required:" + driveDelegatedActNoProgress
				out.NextActions = driveDecisionActions(driveDelegatedActNoProgress, runUUID, in.WorkingDir)
				return nil, out, nil
			}
			driveSleep(ctx, pollInterval)
			continue
		case gate.DecisionRequired:
			// A well-defined but non-auto-routable gate state (#2091): an
			// exhausted fix-up budget / ceiling on the delegated route_fixup arm.
			// This is NOT observe-only (keep polling) and NOT a fail-loud gate
			// error — the driver STOPS and hands the operator the real next moves
			// (force an extra fix-up pass, waive / defer the concerns, or cancel).
			// The #5390 no-change state carries the routed concern ids on the
			// outcome, so its arm is built here with gate.ConcernIDs rather than
			// through driveDecisionActions' placeholder form.
			out.StoppedReason = "decision_required:" + gate.DecisionState
			if gate.DecisionState == operatorrole.DecisionStateFixupNoChangesUnaddressed {
				params := map[string]string{"run_id": runUUID.String()}
				if in.WorkingDir != "" {
					params["working_dir"] = in.WorkingDir
				}
				out.NextActions = &NextActions{State: gate.DecisionState, Actions: driveFixupNoChangeActions(params, gate.ConcernIDs)}
				return nil, out, nil
			}
			out.NextActions = driveDecisionActions(gate.DecisionState, runUUID, in.WorkingDir)
			return nil, out, nil
		default:
			// #4676 (Z4): a delegated head-pinned merge refused as not
			// merge-ready. Checked BEFORE the parked-gate and stall logic. A
			// resumable state keeps polling within max_minutes and never
			// stalls; a non-resumable one (a conflict included) stops with the
			// note, which names mergeable_state and the remedy.
			if nr := gate.MergeNotReady; nr != nil {
				if nr.Resumable && !nr.Conflicting {
					stall = 0
					if n := len(out.StepsTaken); n == 0 || out.StepsTaken[n-1].Kind != "gate" ||
						out.StepsTaken[n-1].Action != "observe" || out.StepsTaken[n-1].Note != gate.Note {
						out.StepsTaken = append(out.StepsTaken, DriveStep{Kind: "gate", Action: "observe", Note: gate.Note})
					}
					mergeNotReadySkipGate = true
					driveSleep(ctx, pollInterval)
					continue
				}
				out.StepsTaken = append(out.StepsTaken, DriveStep{Kind: "gate", Action: "observe", Note: gate.Note})
				out.Warnings = append(out.Warnings, "delegated merge not merge-ready (waiting will not clear it): "+gate.Note)
				out.StoppedReason = "decision_required:" + driveMergeNotReadyState
				out.NextActions = driveMergeNotReadyActions(nr, gate.Note, runUUID)
				return nil, out, nil
			}
			// Observe-only. If a real gate is parked (a stage awaiting
			// approval the driver could not auto-act), it is a decision — EXCEPT a
			// review stage parked at awaiting_approval under a derived
			// acceptance_pending signal (#1961), whose authoritative next act is a
			// mechanical acceptance dispatch, not an operator judgment. There, fall
			// through to the signature/stall logic (poll; driveStallThreshold still
			// bounds it) instead of composing the mislabeled
			// decision_required:review_gate_parked. Belt-and-suspenders: after the
			// dispatch branch consumed acceptance above, this branch is normally not
			// reached at that state. Every other decision_required composition is
			// untouched, so decision_required:* fires only where next_actions
			// genuinely names an operator judgment.
			if state := driveParkedGateState(stages); state != "" &&
				(!acceptancePendingDerived || state != driveReviewGateParkedState) {
				out.StoppedReason = "decision_required:" + state
				out.NextActions = driveDecisionActions(state, runUUID, in.WorkingDir)
				return nil, out, nil
			}
			// No gate, nothing dispatchable/in-flight, run not terminal — guard
			// against spinning.
			sig := driveSignature(runRow, stages)
			if sig == lastSig {
				stall++
			} else {
				stall = 0
				lastSig = sig
			}
			if stall >= driveStallThreshold {
				out.StoppedReason = stoppedStalled
				out.NextActions = driveDecisionActions("stalled", runUUID, in.WorkingDir)
				return nil, out, nil
			}
			driveSleep(ctx, pollInterval)
		}
	}
}

// autoDriveDispatchActionName is the record-act action the drive verb sends;
// it mirrors the backend's autoDriveDispatchAction ("dispatch_stage").
const autoDriveDispatchActionName = "dispatch_stage"

// staleRedispatchNote is the RecordAutoDriveAct note the driver stamps on a
// dead-runner auto-recovery (#1955): a 'dispatched' stage the driver did not
// spawn, past the liveness threshold, whose host liveness probe found no runner
// process, re-dispatched by falling through to the record+spawn path.
const staleRedispatchNote = "stale re-dispatch: liveness probe found no runner process"

// driveSleep waits for d or until ctx is cancelled.
func driveSleep(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}

// driveDispatchableStage returns the EARLIEST non-terminal stage when — and
// only when — it is a plan/implement/acceptance stage this invocation has not
// already spawned, with its gate preconditions satisfied, whose state is one the
// caller acts on: {pending, awaiting_host_dispatch} (host-SPAWNABLE — the loop
// records + host-spawns it, #1912) OR 'dispatched' (in-flight — the caller's
// dispatched-guard polls it or, past the liveness threshold, hands back a manual
// re-dispatch; it is NEVER spawned). It returns nil when nothing here is
// actionable: the earliest non-terminal stage is a review stage (server-driven,
// polled by driveAnyInFlight) or a plan/implement/acceptance stage parked in
// awaiting_approval/running/blocked (the gate branch / poll own those).
//
// awaiting_host_dispatch (#1912) is the NEW host-spawnable park: a runner_kind-
// locked-local agent stage the backend parked for a host spawn (e.g. a parked
// implement after a delegated plan approval). Returning it here is what lets the
// loop AUTO-DISPATCH it with no manual handoff — the issue's primary done-means.
// 'dispatched' is returned only so the caller's in-flight/stale guard can route
// it; it is never carried through to a spawn.
//
// Gating on the EARLIEST non-terminal stage is the load-bearing fix (run
// fdcc17cd): a fresh run creates every stage 'pending', and the prior lowest-
// sequence-dispatchable rule dispatched implement and acceptance the moment plan
// was spawned — both then died category-C on the lineage lock the plan runner
// held. Only the earliest non-terminal stage can be host-dispatched, so plan
// runs alone until it settles. The precondition check
// (driveGatePreconditionsMet) is a belt-and-suspenders mirror of the backend
// drive rules for any unexpected sequence layout: implement requires a preceding
// plan stage to have succeeded; acceptance requires the implement stage to have
// succeeded and every review stage sequenced before it, or executing, to be
// terminal. A returned acceptance stage is not yet clear to spawn: the callers
// apply the implement review round hold (acceptanceRoundHold, #5298) first.
//
// acceptancePendingDerived (#1961): when the backend's derived_status reads
// acceptance_pending — review evidence terminal, required checks green, only the
// human review row still awaiting_approval — a review-type stage parked at
// awaiting_approval is settled human-review evidence the backend has already
// cleared for acceptance dispatch. It is SKIPPED in the earliest-non-terminal
// walk so acceptance (the genuine next mechanical act) is chosen instead of
// returning nil (which stranded the mechanical dispatch behind a mislabeled
// review gate). A review stage in pending/dispatched/running still blocks — the
// backend would not have stamped acceptance_pending with review evidence in
// flight.
func driveDispatchableStage(stages []Stage, spawned map[string]bool, acceptancePendingDerived bool) *Stage {
	var earliest *Stage
	for i := range stages {
		st := &stages[i]
		if stageStateIsTerminal(st.State) {
			continue
		}
		if acceptancePendingDerived && st.Type == "review" && st.State == "awaiting_approval" {
			// Settled human-review evidence under the derived signal — non-blocking
			// for the earliest-non-terminal walk so acceptance is selected.
			continue
		}
		if earliest == nil || st.Sequence < earliest.Sequence {
			earliest = st
		}
	}
	if earliest == nil {
		return nil
	}
	switch earliest.Type {
	case "plan", "implement", "acceptance":
	default:
		return nil // earliest non-terminal is a review stage → nothing host-dispatchable
	}
	switch earliest.State {
	case "pending", "awaiting_host_dispatch", "dispatched":
		// spawnable ({pending, awaiting_host_dispatch}) or in-flight ('dispatched',
		// routed to the caller's dispatched-guard) — actionable here.
	default:
		return nil // parked at a gate / running / blocked → not host-dispatchable
	}
	if spawned[earliest.ID] {
		return nil // already spawned this invocation → driveAnyInFlight polls it
	}
	if !driveGatePreconditionsMet(*earliest, stages, acceptancePendingDerived) {
		return nil
	}
	return earliest
}

// driveGatePreconditionsMet reports whether the gate preconditions for host-
// dispatching st hold, mirroring the backend drive rules: plan is always
// dispatchable; implement requires any existing plan stage to have succeeded;
// acceptance requires the implement stage to have succeeded AND every review
// stage sequenced BEFORE it, or executing, to be terminal. A defensive backstop
// for an unexpected sequence layout — the earliest-non-terminal ordering in
// driveDispatchableStage already prevents the common premature-dispatch case.
//
// A review stage sequenced AFTER acceptance (feature_change orders acceptance
// before the human review, #5298) does not block it unless that review stage is
// executing (dispatched or running). The function stays pure over stage rows:
// the implement review ROUND is not a stage row, so the callers apply the
// shared round hold (runResolver.acceptanceRoundHold) before any spawn.
//
// acceptancePendingDerived (#1961): under the backend's derived acceptance_pending
// signal, acceptance's every-review-terminal requirement additionally accepts a
// review stage parked at awaiting_approval (settled human-review evidence the
// backend cleared for dispatch). A review stage in pending/dispatched/running
// still blocks, so the backend's own precondition — it never stamps
// acceptance_pending with review evidence in flight — is mirrored here.
func driveGatePreconditionsMet(st Stage, stages []Stage, acceptancePendingDerived bool) bool {
	switch st.Type {
	case "implement":
		for i := range stages {
			if stages[i].Type == "plan" && stages[i].State != "succeeded" {
				return false
			}
		}
		return true
	case "acceptance":
		implementSucceeded := false
		for i := range stages {
			s := &stages[i]
			if s.Type == "implement" && s.State == "succeeded" {
				implementSucceeded = true
			}
			if s.Type == "review" && !stageStateIsTerminal(s.State) {
				if s.Sequence > st.Sequence && !driveReviewStageExecuting(s.State) {
					// A later-sequenced review stage that is not executing does not
					// gate acceptance (#5298); the round hold covers the review round.
					continue
				}
				if acceptancePendingDerived && s.State == "awaiting_approval" {
					// Settled human-review evidence under the derived signal — does
					// not block the mechanical acceptance dispatch.
					continue
				}
				return false
			}
		}
		return implementSucceeded
	default: // plan
		return true
	}
}

// driveReviewStageExecuting reports whether a review stage is executing: the
// server has triggered it (dispatched) or it is running. An executing review
// stage still blocks acceptance whatever its sequence (the #1961 pins).
func driveReviewStageExecuting(state string) bool {
	return state == "dispatched" || state == "running"
}

// implementReviewExpected reports whether the server says an implement agent
// review round is expected for impl: its review_agents_configured (the
// workflow-declared agent reviewer count) is present and above zero. A nil
// count (an older server, a run without a workflow spec) reads false, so the
// round hold falls back to the started proxy, where `none` reads settled.
func implementReviewExpected(impl *Stage) bool {
	return impl != nil && impl.ReviewAgentsConfigured != nil && *impl.ReviewAgentsConfigured > 0
}

// implementReviewRoundHold is the shared implement-review ROUND predicate
// (#5298) that the host dispatcher, fishhawk_drive_run, next_actions and the
// campaign overlay all read, so they agree on when acceptance may dispatch.
// st is reviewStatusFor's implement status, whose round identity is the
// implement stage's CURRENT head: the latest unfloored implement_review_started
// anchor plus the #894 fix-up floor and the #3690 retry floor, so a re-opened
// or fixed-up implement stage reads pending until its new round lands.
//
// It returns implement_review_in_flight while the round is pending, and
// implement_review_not_started while the workflow declares implement agent
// reviewers but no round is recorded for that head (the decomposed-parent
// window: fan-in Advance parks acceptance before DispatchConsolidatedReview
// writes implement_review_started). complete, skipped and failed read settled
// (""), and so does `none` when no round is expected.
func implementReviewRoundHold(st *ReviewStatus, stages []Stage) string {
	if st != nil && st.Status == "pending" {
		return hdRefuseImplementReviewInFlight
	}
	if (st == nil || st.Status == "none") && implementReviewExpected(stageByType(stages, "implement")) {
		return hdRefuseImplementReviewNotStarted
	}
	return ""
}

// acceptanceRoundHold reads the run's implement review status and applies
// implementReviewRoundHold. A read error is returned for the caller to fail
// closed on: an unreadable round must never open the acceptance spawn.
func (r *runResolver) acceptanceRoundHold(ctx context.Context, runID uuid.UUID, stages []Stage) (string, error) {
	hold, _, err := r.acceptanceRoundHoldStatus(ctx, runID, stages)
	return hold, err
}

// acceptanceRoundHoldStatus is acceptanceRoundHold that also returns the
// implement review status it read, for a caller that renders next_actions.
func (r *runResolver) acceptanceRoundHoldStatus(ctx context.Context, runID uuid.UUID, stages []Stage) (string, *ReviewStatus, error) {
	st, err := r.reviewStatusFor(ctx, runID, "implement")
	if err != nil {
		return "", nil, err
	}
	return implementReviewRoundHold(st, stages), st, nil
}

// roundHoldNextActions builds the next_actions arm a round-held acceptance
// returns from fishhawk_drive_run (#5298 W1): implement_review_pending for the
// in-flight hold, implement_review_not_started for the expected-but-unrecorded
// one. It reuses the classifier's arms so the drive and the status surfaces
// name the same state and verbs.
func roundHoldNextActions(run *Run, stages []Stage, hold string, st *ReviewStatus) *NextActions {
	impl := stageByType(stages, "implement")
	switch hold {
	case hdRefuseImplementReviewInFlight:
		return implementReviewPendingNextActions(run, st)
	case hdRefuseImplementReviewNotStarted:
		return implementReviewNotStartedNextActions(run, implementReviewShapeOf(run, impl))
	}
	return nil
}

// resolveImplementReviewNotStartedShape settles an UNKNOWN
// implement_review_not_started shape (#5298 W2) from the run's plan_decomposed
// record, the positive decomposition signal: the server's first-round handler
// identifies a parent by its children, never by dispatched_at, and a fan-in
// verify pass dispatches a parent's implement stage before its first
// consolidated round. It rewrites na in place: a plan_decomposed record picks
// the decomposed-parent arm (fishhawk_rerun_review), none picks the
// non-decomposed arm. A read error leaves the unknown arm, which never offers
// an acceptance dispatch. Zero reads unless na is that arm with an unknown
// shape. Wired at fishhawk_get_run_status and the drive deadline return.
func (r *runResolver) resolveImplementReviewNotStartedShape(ctx context.Context, runID uuid.UUID, run *Run, stages []Stage, na *NextActions) {
	if na == nil || na.State != "implement_review_not_started" || run == nil {
		return
	}
	if implementReviewShapeOf(run, stageByType(stages, "implement")) != implementReviewShapeUnknown {
		return
	}
	pd, err := r.api.LatestPlanDecomposed(ctx, runID)
	if err != nil {
		return
	}
	shape := implementReviewShapeNotDecomposed
	if pd != nil {
		shape = implementReviewShapeDecomposedParent
	}
	*na = *implementReviewNotStartedNextActions(run, shape)
}

// driveAnyInFlight reports whether any stage is still executing: a running
// stage, a server-driven review stage that is actually triggered, or a stage
// this invocation already spawned that has not yet advanced.
//
// Reachability (defect 1, #1905): a review-type stage in 'pending' counts as
// in-flight ONLY when it is REACHABLE — every lower-sequence stage terminal. A
// feature_change run creates its human 'review' stage row 'pending' at run
// creation (CreateStagesFromSpec), so an unconditional pending-review-is-in-
// flight rule polls branch (d) forever once the plan gate parks awaiting_
// approval, and the gate/decision branch (e) is never reached — the #1905
// silent hang. A 'dispatched' review stage is always in-flight (the server has
// triggered it), regardless of predecessor state.
func driveAnyInFlight(stages []Stage, spawned map[string]bool) bool {
	for i := range stages {
		st := &stages[i]
		if st.State == "running" {
			return true
		}
		if st.Type == "review" && st.State == "dispatched" {
			return true
		}
		if st.Type == "review" && st.State == "pending" && driveLowerStagesTerminal(stages, st.Sequence) {
			return true
		}
		if spawned[st.ID] && (st.State == "pending" || st.State == "dispatched") {
			return true
		}
	}
	return false
}

// driveLowerStagesTerminal reports whether every stage with a sequence lower
// than seq is terminal — i.e. the stage at seq is reachable (un-triggered
// predecessors would mean it has not started). Used to distinguish a pending
// review stage that is genuinely in flight from one that is merely a row
// created pending at run creation whose predecessor has not yet succeeded.
func driveLowerStagesTerminal(stages []Stage, seq int) bool {
	for i := range stages {
		if stages[i].Sequence < seq && !stageStateIsTerminal(stages[i].State) {
			return false
		}
	}
	return true
}

// driveParkedApprovalStageType returns the type of a stage parked at an
// approval gate (awaiting_approval), else "". The review-settlement wait maps
// it to the advisory review round to poll before calling the gate.
func driveParkedApprovalStageType(stages []Stage) string {
	for i := range stages {
		if stages[i].State == "awaiting_approval" {
			return stages[i].Type
		}
	}
	return ""
}

// driveReviewStageForParkedType maps a parked approval-gate stage type to the
// reviewStatusFor stage whose advisory round gates it: a parked plan stage
// waits on the 'plan' review, a parked review-type stage on the 'implement'
// review. Every other parked type ("" return) skips the review-settlement
// wait and falls straight through to the gate call.
func driveReviewStageForParkedType(parkedType string) string {
	switch parkedType {
	case "plan":
		return "plan"
	case "review":
		return "implement"
	default:
		return ""
	}
}

// driveParkedGateState returns a short state label when a stage is parked at
// an approval gate (awaiting_approval), else "".
func driveParkedGateState(stages []Stage) string {
	for i := range stages {
		if stages[i].State == "awaiting_approval" {
			return stages[i].Type + "_gate_parked"
		}
	}
	return ""
}

// driveDispatchName maps a dispatchable stage to its record-act stage name.
// A re-dispatch of the same implement stage (a delegated route_fixup/retry
// re-open) is recorded as fixup_redispatch.
func driveDispatchName(st Stage, dispatched map[string]int) string {
	if st.Type == "implement" && dispatched[st.ID] > 0 {
		return "fixup_redispatch"
	}
	return st.Type
}

// driveSignature is a cheap change-detector for the stall guard: the run
// state plus each stage's id:state.
func driveSignature(run *Run, stages []Stage) string {
	var b strings.Builder
	b.WriteString(run.State)
	for i := range stages {
		b.WriteByte('|')
		b.WriteString(stages[i].ID)
		b.WriteByte(':')
		b.WriteString(stages[i].State)
	}
	return b.String()
}

// driveScopeAmendmentPending reports whether the run has an undecided scope
// amendment: more scope_amendment_requested entries than resolved ones, where
// a request is resolved by a scope_amendment_decided entry OR a
// scope_amendment_lapsed entry (#4127). A lapsed request is terminal and can
// never be decided (the decide route refuses it 409 amendment_lapsed), so
// counting it as pending would stop a retried run on an undecidable decision
// forever. A failed read of either resolving category fails CLOSED through the
// caller (amendment_check_failed), never toward dispatch.
func (r *runResolver) driveScopeAmendmentPending(ctx context.Context, runID uuid.UUID) (bool, error) {
	req, _, err := r.api.ListRunAudit(ctx, runID, ListRunAuditFilter{Category: "scope_amendment_requested", Limit: 200})
	if err != nil {
		return false, err
	}
	if len(req) == 0 {
		return false, nil
	}
	dec, _, err := r.api.ListRunAudit(ctx, runID, ListRunAuditFilter{Category: "scope_amendment_decided", Limit: 200})
	if err != nil {
		return false, err
	}
	lapsed, _, err := r.api.ListRunAudit(ctx, runID, ListRunAuditFilter{Category: "scope_amendment_lapsed", Limit: 200})
	if err != nil {
		return false, err
	}
	return len(req) > len(dec)+len(lapsed), nil
}

// driveHasPriorDispatchRow reports whether a run_auto_driven dispatch row for
// the given dispatch stage name already exists — a crash-resume or re-open
// signal so the re-record carries an honest retry note — and returns the highest
// audit sequence among the matching rows (the cross-invocation fixup-attribution
// input). Post-#1912 it is used for ATTRIBUTION ONLY (the retry note + the
// fixup_redispatch discriminator); the staleness anchor no longer reads a
// dispatch-row timestamp — the host-dispatch spawn marker stamps the
// 'dispatched' updated_at that is now the spawn signal. For an implement stage
// the match set includes BOTH 'implement' and 'fixup_redispatch' dispatch rows
// (a fix-up re-dispatch is still an implement dispatch), so the returned sequence
// is the newest implement-family dispatch — the caller compares it against the
// newest stage_fixup_triggered row to attribute a cross-invocation fix-up
// re-open.
//
// The match predicate is deliberately act=='dispatch' + stage family, SOURCE-
// and action-value-agnostic: the endpoint rejects any action other than
// autoDriveDispatchActionName ('dispatch_stage') with a 400 that appends
// nothing (autodrive_http.go), so driver rows (source fishhawk_drive_run) and
// manual fishhawk_dispatch_stage rows are ONE dispatch-evidence vocabulary by
// server-side construction — matching on act+stage is provably complete over
// it.
func (r *runResolver) driveHasPriorDispatchRow(ctx context.Context, runID uuid.UUID, stageName string) (bool, int64, error) {
	rows, _, err := r.api.ListRunAudit(ctx, runID, ListRunAuditFilter{Category: CategoryRunAutoDriven, Limit: 500})
	if err != nil {
		return false, 0, err
	}
	found := false
	var newestSeq int64
	for _, e := range rows {
		fields, ok := e.Payload.(map[string]any)
		if !ok {
			continue
		}
		if fields["act"] != "dispatch" {
			continue
		}
		stage, _ := fields["stage"].(string)
		match := stage == stageName
		if stageName == "implement" && stage == "fixup_redispatch" {
			match = true
		}
		if match {
			found = true
			if e.Sequence > newestSeq {
				newestSeq = e.Sequence
			}
		}
	}
	return found, newestSeq, nil
}

// driveProgressMessage builds the per-iteration heartbeat message: the run
// state, the earliest non-terminal stage type:state, the number of driver
// steps taken so far, and the elapsed wall-clock seconds. Pure (no I/O) so a
// table test pins it (#1905).
func driveProgressMessage(run *Run, stages []Stage, steps int, elapsed time.Duration) string {
	stagePart := "no non-terminal stage"
	var earliest *Stage
	for i := range stages {
		st := &stages[i]
		if stageStateIsTerminal(st.State) {
			continue
		}
		if earliest == nil || st.Sequence < earliest.Sequence {
			earliest = st
		}
	}
	if earliest != nil {
		stagePart = earliest.Type + ":" + earliest.State
	}
	return fmt.Sprintf("drive: run %s; next %s; steps %d; elapsed %ds",
		run.State, stagePart, steps, int(elapsed.Seconds()))
}

// driveNewestFixupTriggeredSeq returns the highest audit sequence among the
// run's stage_fixup_triggered rows (0 when none). A trigger newer than the
// newest implement dispatch row means a pending implement stage a prior
// invocation already dispatched is a fix-up re-open, attributed
// fixup_redispatch on the re-record.
func (r *runResolver) driveNewestFixupTriggeredSeq(ctx context.Context, runID uuid.UUID) (int64, error) {
	rows, _, err := r.api.ListRunAudit(ctx, runID, ListRunAuditFilter{Category: categoryStageFixupTriggered, Limit: 500})
	if err != nil {
		return 0, err
	}
	var newest int64
	for _, e := range rows {
		if e.Sequence > newest {
			newest = e.Sequence
		}
	}
	return newest, nil
}

// driveHasPriorGateMergeRow reports whether a run_auto_driven act:gate
// action:merge row already exists — the cross-invocation signal that a merge was
// queued on an earlier invocation, so a resume seeds mergeQueued and polls for
// the webhook-settle instead of re-calling the gate. The payload shape mirrors
// appendRunAutoDrivenGate (backend/internal/server/autodrive_http.go).
func (r *runResolver) driveHasPriorGateMergeRow(ctx context.Context, runID uuid.UUID) (bool, error) {
	rows, _, err := r.api.ListRunAudit(ctx, runID, ListRunAuditFilter{Category: CategoryRunAutoDriven, Limit: 500})
	if err != nil {
		return false, err
	}
	for _, e := range rows {
		fields, ok := e.Payload.(map[string]any)
		if !ok {
			continue
		}
		if fields["act"] == "gate" && fields["action"] == driveActionMerge {
			return true, nil
		}
	}
	return false, nil
}

// CategoryRunAutoDriven mirrors the backend audit category (#1700). Repeated
// (not imported) per the thin local-copy rule — import direction is cli →
// backend, not the reverse.
const CategoryRunAutoDriven = "run_auto_driven"

// driveQueuedPrepare is the slot waiter's prepare closure for a dispatch the
// marker queued (#3969). It runs AT ADMISSION, never at queue time (ADR-087,
// approval condition Q3): it re-resolves the runner binary from runnerBinary
// (the drive's runner_binary input) through resolveRunnerBinary, re-composes
// the argv exactly as the immediate path does (the same RunStageInput, stage
// row, repo, base branch and forge target, push-and-open-PR on), and rebuilds
// the env with the token CURRENT at that moment. So a binary or token change
// while the stage is queued is picked up. Unlike the loop, it re-resolves the
// binary even under an injected driveSpawn seam: the waiter's spawn is
// deferred, and only an admission-time read is fresh. The admitting response's
// base_branch is applied through markerSpawnArgv (#5299), as on an immediate
// admission: a DEPENDENT decomposition child spawns against the parent's
// consolidated branch the server named, and an empty value keeps the drive's
// base branch (the input or the run's default branch). The waiter has no
// output channel, so the override warning is dropped.
func (r *runResolver) driveQueuedPrepare(argvIn RunStageInput, disp Stage, repo, baseBranch string, forgeTarget runForgeTarget, runnerBinary string) func(*HostDispatchResult) (slotSpawnInputs, error) {
	return func(admit *HostDispatchResult) (slotSpawnInputs, error) {
		binary, err := r.resolveRunnerBinary(runnerBinary)
		if err != nil {
			return slotSpawnInputs{}, err
		}
		argv, err := r.composeStageRunnerArgv(argvIn, disp, repo, baseBranch, true, forgeTarget)
		if err != nil {
			return slotSpawnInputs{}, err
		}
		argv, _ = markerSpawnArgv(argv, admit)
		return slotSpawnInputs{binary: binary, argv: argv, env: append(os.Environ(), "FISHHAWK_API_TOKEN="+r.api.token)}, nil
	}
}

// driveSlotQueuedActions is the next-actions pointer for an
// awaiting_concurrency_slot stop (#3969): first fishhawk_await_stage on the
// queued stage, which holds through the queue while this session's slot
// waiter keeps the queue row live and spawns the runner on admission; then
// fishhawk_drive_run to resume the drive once the stage settles.
func driveSlotQueuedActions(runID uuid.UUID, stageID, stage, workingDir string) *NextActions {
	params := map[string]string{"run_id": runID.String()}
	if workingDir != "" {
		params["working_dir"] = workingDir
	}
	return &NextActions{State: stoppedAwaitingConcurrencySlot, Actions: []SuggestedAction{
		*queuedAwaitStageNextStep(runID.String(), stageID, stage),
		{
			Action:       "fishhawk_drive_run",
			Params:       params,
			Precondition: "the queued stage has settled (fishhawk_await_stage released on a terminal or parked state)",
			Consumes:     consumesNone,
			Reason: "resume the drive from the settled stage. Re-invoking while the stage is still queued records one more dispatch act and spawns nothing: " +
				"the existing slot waiter owns the spawn when the marker re-queues the stage and the waiter reports already_waiting, and a waiter that held the stage " +
				"when the marker answers transitioned:false may own it (or may have exited without admission: re-invoke after it exits if no runner appears); " +
				"either way the drive stops awaiting_concurrency_slot again, with an admitted waiter's spawn inputs governing",
		},
	}}
}

// driveMergeNotReadyActions is the decision_required:merge_not_ready arm
// (#4676, Z4): read the gate view's merge_readiness, apply the remedy the
// note names, then re-invoke the merge. On mergeable_state behind,
// fishhawk_rebase_run_branch comes first. nr and note may be empty (the
// driveDecisionActions fallback).
func driveMergeNotReadyActions(nr *autoDriveMergeNotReady, note string, runID uuid.UUID) *NextActions {
	remedy := "apply the remedy the drive note names"
	if strings.TrimSpace(note) != "" {
		remedy = "apply the remedy the drive note names (" + note + ")"
	}
	pre := "the delegated head-pinned merge was refused before any merge request because GitHub does not report the pull request merge-ready at the verified head, and waiting will not clear it; nothing was merged or armed (#4676)"
	var actions []SuggestedAction
	if nr != nil && nr.MergeableState == "behind" {
		actions = append(actions, SuggestedAction{
			Action:       "fishhawk_rebase_run_branch",
			Params:       map[string]string{"run_id": runID.String()},
			Precondition: "GitHub reports the pull request behind its base (mergeable_state behind)",
			Consumes:     consumesNone,
			Reason:       "bring the run branch up to date, then re-invoke fishhawk_drive_run or fishhawk_merge_run",
		})
	}
	actions = append(actions,
		SuggestedAction{
			Action:       "fishhawk_get_gate_view",
			Params:       map[string]string{"run_id": runID.String()},
			Precondition: pre,
			Consumes:     consumesNone,
			Reason:       "read merge_readiness to see what blocks the pull request at the verified head",
		},
		SuggestedAction{
			Action:       "fishhawk_merge_run",
			Params:       map[string]string{"run_id": runID.String()},
			Precondition: pre,
			Consumes:     consumesNone,
			Reason:       remedy + ", then re-invoke the merge (or fishhawk_drive_run)",
		})
	return &NextActions{State: driveMergeNotReadyState, Actions: actions}
}

// driveDecisionActions builds the drive verb's own next-actions pointer for a
// decision / paged / stalled stop. It is a focused pointer at the decision
// tool; fishhawk_get_run_status carries the full lifecycle next_actions block.
func driveDecisionActions(state string, runID uuid.UUID, workingDir string) *NextActions {
	params := map[string]string{"run_id": runID.String()}
	if workingDir != "" {
		params["working_dir"] = workingDir
	}
	switch {
	case state == driveMergeNotReadyState:
		return driveMergeNotReadyActions(nil, "", runID)
	case state == "scope_amendment_requested":
		return &NextActions{State: state, Actions: []SuggestedAction{{
			Action:       "fishhawk_decide_scope_amendment",
			Params:       params,
			Precondition: "a scope amendment is pending; no delegation knob covers amendments",
			Consumes:     consumesNone,
			Reason:       "decide the amendment before its window elapses, then re-invoke fishhawk_drive_run",
		}}}
	case state == "paged":
		return &NextActions{State: state, Actions: []SuggestedAction{{
			Action:       "fishhawk_get_run_status",
			Params:       params,
			Precondition: "a must_page_human condition halted the driver",
			Consumes:     consumesNone,
			Reason:       "the gate was handed to you; arbitrate, then re-invoke fishhawk_drive_run",
		}}}
	case state == "dispatched_stale_live":
		// The driver's own probe found a LIVE process carrying the stage id, so
		// the manual verify-and-re-dispatch instruction is deliberately WITHHELD
		// here (it survives only on the UNKNOWN/unprobeable branch below): a
		// re-dispatch while that process lives is the second-runner failure this
		// driver exists to prevent. Point the operator at inspection only.
		return &NextActions{State: state, Actions: []SuggestedAction{{
			Action:       "fishhawk_get_run_status",
			Params:       params,
			Precondition: "the stage sat in 'dispatched' beyond the runner-liveness threshold and the driver's own liveness probe found a LIVE host process matching the stage id that never flipped 'running' — anomalous",
			Consumes:     consumesNone,
			Reason:       "inspect the dispatch's log_path; do NOT re-dispatch while that process lives, because a second runner into the same lineage lock is the failure this driver exists to prevent — once the process exits or you terminate it, re-invoke fishhawk_drive_run",
		}}}
	case state == "dispatched_stale":
		return &NextActions{State: state, Actions: []SuggestedAction{{
			Action:       "fishhawk_dispatch_stage",
			Params:       params,
			Precondition: "the stage sat in 'dispatched' beyond the runner-liveness threshold and the driver's own liveness probe could NOT confirm the runner dead (pgrep unavailable / errored / timed out)",
			Consumes:     consumesNone,
			Reason:       "verify by hand that no runner process is live (pgrep -f fishhawk-runner + the dispatch log_path); only if none is, re-dispatch the stage and re-invoke fishhawk_drive_run",
		}}}
	case state == stoppedAcceptanceNeedsTarget:
		return &NextActions{State: state, Actions: []SuggestedAction{{
			Action:       "fishhawk_dispatch_stage",
			Params:       params,
			Precondition: "the acceptance target is unreachable or stale for the merge candidate; no runner was spawned and the stage stays awaiting_host_dispatch",
			Consumes:     consumesNone,
			Reason:       "bring up the acceptance target at the expected head SHA through the acceptance stage's registered target.provisioner (FISHHAWK_ACCEPTANCE_PROVISIONER_<NAME>_CMD on the dispatch host), or redeploy an externally managed target (target: {provisioner: none}), then re-dispatch the acceptance stage and re-invoke fishhawk_drive_run",
		}}}
	case state == stoppedExecutorAgentUnsupported:
		// A run keeps the workflow it was admitted with, so re-driving would refuse
		// identically and no remedy here can touch the stored copy. The recovery is
		// a new run from corrected source, or the direct runner override.
		return &NextActions{State: state, Actions: []SuggestedAction{{
			Action:       "fishhawk_cancel_run",
			Params:       params,
			Precondition: "the dispatchable stage declares an executor agent outside the supported providers (claude-code, codex, antigravity); no act was recorded and no runner was spawned, so the stage stays parked",
			Consumes:     consumesNone,
			Reason:       "correct executor.agent in the workflow source, cancel this run, then start a new one with fishhawk_start_run (consumes a new run); or leave it parked and invoke fishhawk-runner directly with --agent to run this stage under a supported provider",
		}}}
	case state == "fixup_budget_exhausted":
		// The delegated route_fixup gate met but the NORMAL fix-up budget is
		// spent (#2091). The hard ceiling still has headroom, so the operator's
		// real moves are: grant ONE bounded override pass, or resolve the open
		// concern(s) out of band (waive / defer), or cancel. fishhawk_merge_run
		// is deliberately omitted — it only becomes legal once the concerns are
		// waived/deferred, so surfacing it here would name an illegal action.
		forcedFixup := SuggestedAction{
			Action:       "fishhawk_fixup_stage",
			Params:       withParams(params, map[string]string{"concern_ids": "run.concerns.items[].id", "force_additional_pass": "true"}),
			Precondition: "the delegated route_fixup gate met but the NORMAL fix-up budget is spent (fixup_budget_exhausted); the hard ceiling is not reached (base 3 passes; delivered-nothing passes credit the ceiling up to 3, absolute bound 6 triggered passes, #3335). Stay on a clean default branch — the runner owns the run branch in its lineage worktree",
			Consumes:     consumesFixupBudget,
			Reason:       "grant ONE bounded operator override pass (force_additional_pass=true) to route the open concern(s) back to the agent; the forced pass is audited, then re-invoke fishhawk_drive_run",
		}
		return &NextActions{State: state, Actions: append([]SuggestedAction{forcedFixup}, driveFixupConcernActions(params)...)}
	case state == "fixup_ceiling_reached":
		// The absolute hard fix-up ceiling is reached (#2091) — the operator
		// override (force_additional_pass) can NEVER push past it, so the forced
		// fixup_stage action is dropped. Only the out-of-band concern
		// dispositions (waive / defer) and cancel remain.
		return &NextActions{State: state, Actions: driveFixupConcernActions(params)}
	case state == operatorrole.DecisionStateHumanQuorumRequired:
		// A delegated approve could never advance THIS gate (a human-quorum
		// approvals block, or a firing/unevaluable escalation, or an unreadable
		// block) — #2381. The operator must cast a real, COUNTING approval. Point
		// them first at the gate view, then at the approve verb (which consumes
		// their own approval slot — now free, because the delegated vote was
		// recorded under a distinct operator-agent identity, not the operator's).
		return &NextActions{State: state, Actions: []SuggestedAction{
			{
				Action:       "fishhawk_get_gate_view",
				Params:       params,
				Precondition: "the gate declares an approvals block requiring distinct human approvers, which a delegated approval is recorded but never counted against",
				Consumes:     consumesNone,
				Reason:       "read the parked gate and its reviews to see what a human approval must satisfy",
			},
			{
				Action:       "fishhawk_approve_plan",
				Params:       params,
				Precondition: "a human-quorum gate needs a real (non-delegated) operator approval; the delegated vote did not consume your approval slot",
				Consumes:     consumesApprovalSlot,
				Reason:       "cast your own counting approval to reach quorum, then re-invoke fishhawk_drive_run",
			},
		}}
	case state == operatorrole.DecisionStateServerCheckAwaitingHuman:
		// route_fixup found the settled round's open implement concerns are ALL
		// server-check findings (#5477). Clearing or routing one is a human
		// decision (ADR-084 rule 5, ADR-143), so the human-only moves lead: read
		// the concerns, PROPOSE a waive for a human to confirm in the Web UI.
		// The non-delegated fix-up is listed last and only as a human's call;
		// an agent caller must never take it on its own authority.
		return &NextActions{State: state, Actions: []SuggestedAction{
			{
				Action:       "fishhawk_get_gate_view",
				Params:       withParams(params, map[string]string{"stage_kind": "implement"}),
				Precondition: "every open implement concern is a server-check finding (provenance server_check); clearing or routing one is a HUMAN decision, so no fix-up was auto-routed",
				Consumes:     consumesNone,
				Reason:       "read the open server_check concerns and what each check flagged before a human decides",
			},
			{
				Action:       "fishhawk_propose_waive",
				Params:       withParams(params, map[string]string{"concern_id": "gate_view.open[].id", "judgement": concernJudgementPlaceholder}),
				Precondition: "an open server_check concern looks like a false positive or an accepted trade-off; an agent may only PROPOSE a waive (ADR-143), it clears nothing",
				Consumes:     consumesNone,
				Reason:       "record the proposal for a human to confirm from the Fishhawk Web UI attention queue; a human waives or defers there, then re-invoke fishhawk_drive_run",
			},
			{
				Action:       "fishhawk_fixup_stage",
				Params:       withParams(params, map[string]string{"stage_id": "run.stages[kind=implement].id", "concern_ids": "gate_view.open[].id"}),
				Precondition: "only on a human's explicit decision, as a non-delegated route: an agent caller must NOT take this on its own authority; the human-only moves (waive or defer from the Fishhawk Web UI, or fishhawk_propose_waive) come first",
				Consumes:     consumesFixupBudget,
				Reason:       "a HUMAN decision, not an agent's: once a human chooses to route a server-check concern back to the implement agent instead of waiving or deferring it from the Fishhawk Web UI attention queue, route it as a non-delegated fix-up, then re-invoke fishhawk_drive_run",
			},
		}}
	case state == operatorrole.DecisionStateFixupNoChangesUnaddressed:
		// The last fix-up pass routed exactly the routable open set and
		// produced no commit (#5390). The drive loop builds this arm with the
		// outcome's concern ids; a caller without them gets the placeholder
		// form rather than the default get_run_status arm.
		return &NextActions{State: state, Actions: driveFixupNoChangeActions(params, nil)}
	case state == operatorrole.DecisionStateArchitecturalDecisionAwaitingCaptain:
		// The delegated may_approve arm declined because the gated plan declares
		// a new_architectural_decision, or its plan artifact could not be read
		// (#5265). Whether the direction needs an ADR is the captain's ruling, so
		// reading the declaration leads; approving is a human's call only.
		return &NextActions{State: state, Actions: []SuggestedAction{
			{
				Action:       "fishhawk_get_gate_view",
				Params:       withParams(params, map[string]string{"stage_kind": "plan"}),
				Precondition: "the gated plan declares a new architectural decision (or its plan artifact could not be read), so no delegated approval was submitted",
				Consumes:     consumesNone,
				Reason:       "read the plan's new_architectural_decision on the plan gate's plan_warnings advisory before the captain rules",
			},
			{
				Action:       "fishhawk_approve_plan",
				Params:       params,
				Precondition: "only after a HUMAN, the captain, has ruled the direction needs no ADR, or the ADR is recorded: an agent caller must NOT approve on its own authority",
				Consumes:     consumesApprovalSlot,
				Reason:       "record the captain's ruling as the plan approval, then re-invoke fishhawk_drive_run",
			},
			{
				Action:       "fishhawk_reject_plan",
				Params:       params,
				Precondition: "the captain ruled the direction needs an ADR before this plan proceeds",
				Consumes:     consumesApprovalSlot,
				Reason:       "reject with a reason naming the ADR to record first; the reason propagates to a new run for the same issue",
			},
		}}
	case state == operatorrole.DecisionStateDelegatedApprovalNoProgress:
		// A delegated approve came back a duplicate — the delegated vote already
		// stands but never counts toward a human quorum (#2381). The operator's own
		// real approve is the move; their approval slot is free.
		return &NextActions{State: state, Actions: []SuggestedAction{{
			Action:       "fishhawk_approve_plan",
			Params:       params,
			Precondition: "a delegated approval was already recorded for this gate but is never counted toward a human quorum; your own approval slot is free",
			Consumes:     consumesApprovalSlot,
			Reason:       "cast your own counting approval to reach quorum, then re-invoke fishhawk_drive_run",
		}}}
	case state == driveDelegatedActNoProgress:
		// A repeated delegated act left the run/stage signature unchanged (#2381):
		// the driver bounded it rather than looping to max_minutes. Inspect the
		// run, then decide — most often a real operator approval a delegated act
		// cannot supply.
		return &NextActions{State: state, Actions: []SuggestedAction{
			{
				Action:       "fishhawk_get_run_status",
				Params:       params,
				Precondition: "a repeated delegated gate act made no progress; the driver stopped rather than looping",
				Consumes:     consumesNone,
				Reason:       "inspect the run's full next_actions block to see why the act is not advancing",
			},
			{
				Action:       "fishhawk_approve_plan",
				Params:       params,
				Precondition: "the parked gate most likely needs a real operator approval a delegated act cannot supply",
				Consumes:     consumesApprovalSlot,
				Reason:       "if the gate is a human-quorum approval gate, cast your own approval, then re-invoke fishhawk_drive_run",
			},
		}}
	case strings.HasPrefix(state, "plan_"):
		return &NextActions{State: state, Actions: []SuggestedAction{{
			Action:       "fishhawk_approve_plan",
			Params:       params,
			Precondition: "the plan gate is parked and no delegated may_approve applied",
			Consumes:     consumesApprovalSlot,
			Reason:       "read the plan + reviews and approve/revise/reject, then re-invoke fishhawk_drive_run",
		}}}
	default:
		return &NextActions{State: state, Actions: []SuggestedAction{{
			Action:       "fishhawk_get_run_status",
			Params:       params,
			Precondition: "the driver could not auto-act at this state",
			Consumes:     consumesNone,
			Reason:       "inspect the run's full next_actions block and decide",
		}}}
	}
}

// withParams returns a NEW params map: a copy of base with extra folded in
// (extra wins on a key collision). Used by the decision-action arms so an
// action-specific param set (concern_ids, force_additional_pass, ...) never
// mutates the shared base map the sibling actions read.
func withParams(base, extra map[string]string) map[string]string {
	out := make(map[string]string, len(base)+len(extra))
	for k, v := range base {
		out[k] = v
	}
	for k, v := range extra {
		out[k] = v
	}
	return out
}

// driveFixupNoChangeActions is the fixup_no_changes_unaddressed roster
// (#5390): the delegated route_fixup arm declined to re-route, unchanged, a
// concern set whose last fix-up pass produced no commit. concernIDs are the
// ids that pass routed (the outcome's ConcernIDs); with none it falls back to
// the run.concerns.items[].id placeholder. The fix-up action leads but never
// sets force_additional_pass: repeating the failed route is the no-op the
// guard exists to stop. A vouched fix must still be closed by hand, because
// the no-change veto keeps the routed concerns open.
func driveFixupNoChangeActions(params map[string]string, concernIDs []string) []SuggestedAction {
	ids := "run.concerns.items[].id"
	if len(concernIDs) > 0 {
		ids = strings.Join(concernIDs, ",")
	}
	return []SuggestedAction{
		{
			Action:       "fishhawk_fixup_stage",
			Params:       withParams(params, map[string]string{"stage_id": "run.stages[kind=implement].id", "concern_ids": ids, "operator_concern": "<the exact change the agent must make>"}),
			Precondition: "the last fix-up pass routed exactly these open concerns and produced no commit (fixup_no_changes_unaddressed); no fix-up was auto-routed",
			Consumes:     consumesFixupBudget,
			Reason:       "re-route ONE sharper concern with an operator_concern naming the exact change, then re-invoke fishhawk_drive_run",
		},
		{
			Action:       "fishhawk_vouch_commit",
			Params:       withParams(params, map[string]string{"sha": "<full SHA of the commit you pushed on the run branch>", "reason": "<why this commit is the run's fix for the routed concerns>"}),
			Precondition: "you finished the change yourself and pushed it to the run branch",
			Consumes:     consumesNone,
			Reason:       "vouch the commit as run-authored lineage, THEN close the concerns with fishhawk_resolve_concerns (with evidence), a waive or a defer, because the no-change veto keeps them open",
		},
		{
			Action:       "fishhawk_resolve_concerns",
			Params:       withParams(params, map[string]string{"concern_ids": ids, "evidence": "<what you executed or observed that shows each concern is fixed>", "judgement": concernJudgementPlaceholder}),
			Precondition: "a vouched commit on the run branch fixes the routed concerns",
			Consumes:     consumesNone,
			Reason:       "close the fixed concerns with your evidence, then re-invoke fishhawk_drive_run",
		},
		{
			Action:       "fishhawk_waive_concerns",
			Params:       withParams(params, map[string]string{"concern_ids": ids, "reason": "<why these concerns do not block the merge>", "judgement": concernJudgementPlaceholder}),
			Precondition: "the routed concerns are false positives or do not block the merge",
			Consumes:     consumesNone,
			Reason:       "waive them with NO follow-up and NO fix-up budget, then re-invoke fishhawk_drive_run",
		},
		{
			Action:       "fishhawk_defer_concern",
			Params:       withParams(params, map[string]string{"concern_id": "<one of " + ids + ">", "parent_epic": "<epic the follow-up rolls up to>", "judgement": concernJudgementPlaceholder}),
			Precondition: "a routed concern is worth a separate change but should not block the merge",
			Consumes:     consumesNone,
			Reason:       "file a pre-drafted follow-up work item and resolve the concern in one call, then re-invoke fishhawk_drive_run",
		},
		{
			Action:       "fishhawk_cancel_run",
			Params:       params,
			Precondition: "the routed concerns are not resolvable in this run",
			Consumes:     consumesNone,
			Reason:       "cancel this run, then start a fresh one with fishhawk_start_run once the concerns are addressed",
		},
	}
}

// driveFixupConcernActions is the out-of-band concern-disposition roster the
// fixup_budget_exhausted and fixup_ceiling_reached decision stops share (#2091):
// waive the concern (no follow-up), defer it into a pre-drafted follow-up, or
// cancel the run. fishhawk_merge_run is deliberately absent — it only becomes a
// legal move once the open concerns are resolved (waived/deferred), so naming it
// here would surface an action that is not yet actionable at this gate. The
// waive and defer entries carry the `judgement` placeholder (ADR-117 D1, #4840)
// because the backend refuses either verb without one.
func driveFixupConcernActions(params map[string]string) []SuggestedAction {
	return []SuggestedAction{
		{
			Action:       "fishhawk_waive_concern",
			Params:       withParams(params, map[string]string{"concern_id": "run.concerns.items[].id", "judgement": concernJudgementPlaceholder}),
			Precondition: "an open concern is a false positive or does not block the merge",
			Consumes:     consumesNone,
			Reason:       "resolve the concern with NO follow-up and NO fix-up budget; the waive rationale is shown verbatim to later re-reviews, then re-invoke fishhawk_drive_run",
		},
		{
			Action:       "fishhawk_defer_concern",
			Params:       withParams(params, map[string]string{"concern_id": "run.concerns.items[].id", "parent_epic": "<epic the follow-up rolls up to, e.g. #2091>", "judgement": concernJudgementPlaceholder}),
			Precondition: "an open concern is worth a separate change but should not block the merge",
			Consumes:     consumesNone,
			Reason:       "file a pre-drafted follow-up work item and resolve the concern in one call (no fix-up budget spent), then re-invoke fishhawk_drive_run",
		},
		{
			Action:       "fishhawk_cancel_run",
			Params:       params,
			Precondition: "the remaining concerns are not resolvable in this run",
			Consumes:     consumesNone,
			Reason:       "cancel this run, then start a fresh one with fishhawk_start_run once the concerns are addressed",
		},
	}
}
