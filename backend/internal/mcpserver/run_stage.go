package mcpserver

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/kuhlman-labs/fishhawk/backend/internal/prompt"
	"github.com/kuhlman-labs/fishhawk/redaction"
)

// runStageCommand is the subprocess fishhawk_run_stage spawns.
// Exposed as a var so tests can substitute a recording fake without
// actually running the runner binary. Production wires exec.Command.
var runStageCommand = exec.Command

// runStageLookPath looks up the fishhawk-runner binary on PATH.
// Test seam mirroring the CLI's runnerBinaryLookPath.
var runStageLookPath = exec.LookPath

// runStageExecutable returns the path to the running binary (os.Executable).
// Test seam: allows tests to inject a fake executable path for the
// sibling-binary resolution rung without needing a real binary on disk.
var runStageExecutable = os.Executable

// runStageGitRemoteOriginURL returns `origin`'s URL for the working
// dir. Mirrors the CLI's gitRemoteOriginURL — test seam.
var runStageGitRemoteOriginURL = func(dir string) (string, error) {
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

// runStageGracePeriod is the time SIGTERM is given to land before
// the handler escalates to SIGKILL. Exposed as a var so tests can
// shorten it.
var runStageGracePeriod = 30 * time.Second

// runStageAuditWindow is the limit run_stage's single best-effort audit fetch
// requests (E31.15 / #1562). It is DELIBERATELY auditLimitMax — the same
// ceiling clampAuditLimit admits for fishhawk_get_run_status — so the acceptance
// signals run_stage derives from that window see exactly what the authoritative
// fishhawk_get_run_status classification sees, and a future narrowing is a
// visible edit here rather than a silent regression to the defensive
// acceptance_settled_outcome_unknown arm.
const runStageAuditWindow = auditLimitMax

// DiffSummary reports the diff stats for the commit the runner made.
// Present only when the runner emitted a git_diff event; nil otherwise
// (e.g. plan stages, or runners that exited without committing). The
// insertion/deletion totals are read from the git_diff event payload
// (#1137), not recomputed here — per-run worktree isolation moves the
// run's commit off this process's checkout HEAD.
type DiffSummary struct {
	FilesChanged int `json:"files_changed"`
	Insertions   int `json:"insertions"`
	Deletions    int `json:"deletions"`
}

// AuditPointer identifies the most-recent audit entry for the run.
// Populated after the runner exits via GET /v0/audit?run_id=<id>&limit=1;
// nil on any fetch failure.
type AuditPointer struct {
	LatestSequence int64  `json:"latest_sequence"`
	EntryHash      string `json:"entry_hash"`
	URL            string `json:"url"`
}

// RunStageInput is the fishhawk_run_stage tool's input schema
// (ADR-024 / #433, impl #434). Mirrors `fishhawk runner start`'s
// flags so an agent driving the local-runner loop end-to-end via
// MCP composes the same arguments the CLI would.
type RunStageInput struct {
	RunID         string `json:"run_id" jsonschema:"Fishhawk run UUID minted by fishhawk_start_run"`
	StageID       string `json:"stage_id,omitempty" jsonschema:"stage UUID inside the run; optional — when omitted it is auto-resolved from (run_id, stage type). Pass explicitly only to disambiguate, or for back-compat; when supplied it must match the resolved stage of the requested type"`
	Workflow      string `json:"workflow" jsonschema:"workflow ID matching the run's workflow"`
	Stage         string `json:"stage" jsonschema:"stage type: plan | implement | review | acceptance. The acceptance stage (E31.9) validates the merged change against a running preview/target instance; prefer fishhawk_dispatch_stage for it (it runs long, non-blocking) and it takes neither --plan-out nor --check-base-ref"`
	WorkingDir    string `json:"working_dir,omitempty" jsonschema:"checkout the agent runs in. OPTIONAL when the run carries a start_run binding (E66.42 / #2482): omit it to INHERIT the bound checkout. An explicit value is an override and must match the binding after path cleaning — a conflicting value is refused. Over the HTTP MCP transport (fishhawkd's /mcp route, or fishhawk-mcp --transport http) an omitted-and-unbound or relative value is refused — the server's cwd is the daemon's own checkout. On the stdio transport an omitted-and-unbound value defaults to the client-spawned process's own directory (resolved to an absolute path) Over the HTTP MCP transport the path must resolve inside an operator-configured allowed checkout root (fishhawkd --mcp-allowed-roots / FISHHAWKD_MCP_ALLOWED_ROOTS, fishhawk-mcp --allowed-roots / FISHHAWK_MCP_ALLOWED_ROOTS); a path outside every root — or any path at all when no root is configured — is refused path_outside_allowed_roots. The INHERITED binding is confined identically, so a bound checkout stays usable exactly when it is itself inside a root."`
	GitHubRepo    string `json:"github_repo,omitempty" jsonschema:"repo slug (owner/name, or the GitLab path_with_namespace); defaults to the run row's repo for a gitlab run, else auto-detected from working_dir's origin remote when empty"`
	BaseBranch    string `json:"base_branch,omitempty" jsonschema:"base branch for the stage; when omitted, the run's forge default_branch (GET /v0/runs/{run_id}); an omitted base_branch on a run whose default branch is unresolved is REFUSED naming default_branch_unresolved_reason (a gitlab run always reports forge_unsupported, so pass it). It applies even when push_and_open_pr is false — the runner passes --base-branch (and --check-base-ref for every implement stage) unconditionally and provisions the run worktree from it. On a DEPENDENT decomposition child the host-dispatch marker's base_branch (the parent's consolidated branch, #2363) wins over this value and over the default branch, and the marker refuses wave_not_integrated until the predecessor slices are merged"`
	PushAndOpenPR *bool  `json:"push_and_open_pr,omitempty" jsonschema:"when true, the implement stage pushes and opens a PR. Defaults to TRUE for the MCP-driven local loop (ADR-031 Phase 1) so every run carries a pull_request_url for the review gate + merge reconciler. A bare omitted value resolves to true. On a STANDALONE implement stage false is supported and unchanged (the E22.8/#406 commit-yourself flow): the agent's work is left in the working tree for the operator to commit, and the stage settles on its trace upload. On a DECOMPOSITION CHILD or a FIX-UP pass false is REFUSED (#2691), because those stages settle on a push this flag suppresses — use fishhawk_run_children for a decomposition child, and re-dispatch without push_and_open_pr=false for a fix-up"`
	RunnerBinary  string `json:"runner_binary,omitempty" jsonschema:"path to fishhawk-runner; on stdio resolved in order: this input, FISHHAWK_RUNNER_BIN env, fishhawk-runner sibling to this binary (os.Executable dir), then PATH. Over the HTTP MCP transport a supplied value is refused runner_binary_not_allowed_over_http and the daemon resolves only from its own FISHHAWK_RUNNER_BIN, sibling, then PATH"`
	Verbose       bool   `json:"verbose,omitempty" jsonschema:"when true, return the full runner event list including every stage_progress heartbeat; default false returns a compact result that omits routine heartbeats"`
}

// RunStageOutput is the structured result of one stage run. The
// runner's JSONL events accumulate on Events; the final stage state
// (fetched after the runner exits) lives on StageState; ExitCode is
// the runner's process exit code so callers can branch on failure
// categories (the runner uses distinct codes per category).
//
// Warnings collects best-effort surfaces: non-JSON runner stderr
// lines, failed post-run stage fetch, missing github_repo, etc.
// None of these fail the tool itself — the runner's exit is the
// canonical outcome.
//
// DiffSummary, AuditPointer, and RunURL are best-effort enrichment
// fields; they are omitted (nil / empty) when unavailable and never
// fail the tool.
//
// Outcome, Turns, TokensUsed, ElapsedSeconds, and LastEventKind are
// the compact-summary scalars distilled from the runner's event
// stream (#647): Outcome and TokensUsed come from the terminal
// `runner_completed` event, the remaining counters from the last
// stage_progress heartbeat. They let the driving agent read the
// stage's headline result without re-deriving it from Events. All are
// omitempty so they reflect as plain JSON scalars (avoiding the
// array-reflection trap, #371). By default the routine stage_progress
// heartbeats are dropped from Events (their signal survives in these
// scalars); pass verbose:true on the input to restore the full list.
type RunStageOutput struct {
	// NextActions is the server-suggested next-action block (#1024),
	// computed after the post-stage fetches (run row + drive view, stage
	// list, review statuses, hint) so a terminal run_stage call hands the
	// operator the legal next move directly. Same classifier as
	// fishhawk_get_run_status. Best-effort: omitted when the post-run run
	// fetch failed. Display-only, never gates the stage.
	NextActions *NextActions `json:"next_actions,omitempty" jsonschema:"server-suggested next actions (#1024): the classified run lifecycle state plus the legal next moves after this stage ran — each entry names the tool to call (with key params), its precondition, what it consumes (none, fixup_budget, retry_budget, approval_slot, new_run), and a one-line reason. Omitted when the post-run fetches failed. Display-only — never gates the stage"`

	ExitCode     int           `json:"exit_code"`
	StageState   string        `json:"stage_state,omitempty" jsonschema:"observed stage state after the runner exits, which can still be unsettled; empty when the fetch failed"`
	Events       []RunnerEvent `json:"events" jsonschema:"runner-emitted JSONL events in arrival order; compact by default (routine stage_progress heartbeats omitted), full list when verbose:true was set on the input"`
	Warnings     []string      `json:"warnings,omitempty"`
	DiffSummary  *DiffSummary  `json:"diff_summary,omitempty" jsonschema:"present when the runner emitted a git_diff event and git show --numstat HEAD succeeded; nil for plan stages"`
	AuditPointer *AuditPointer `json:"audit_pointer,omitempty" jsonschema:"most-recent audit entry for this run with its entry hash; nil on any fetch failure"`
	RunURL       string        `json:"run_url,omitempty" jsonschema:"direct link to the run-detail view"`

	// ResolvedWorkingDir echoes the absolute checkout the runner was spawned
	// against, after transport-conditional working_dir resolution (#2479), so a
	// wrong checkout is visible in the tool result rather than discovered from a
	// contaminated diff. Omitted on the pre-spawn acceptance short-circuit /
	// needs-target returns (no runner was spawned).
	ResolvedWorkingDir string `json:"resolved_working_dir,omitempty" jsonschema:"the absolute checkout directory the runner was spawned against, after transport-conditional working_dir resolution (#2479)"`

	// StageWaitStatus records the stage-execution wait contract on the durable
	// (run_id, stage_id) handle (#879/#880, ADR-037), derived from the same
	// post-run stage fetch that populates StageState — no extra round-trip. On
	// a normal synchronous return the stage is already terminal, so the field
	// records the terminal outcome (succeeded/failed/cancelled) and omits
	// poll_interval_seconds; the non-terminal + poll-interval path is meaningful
	// via fishhawk_get_run_status (and the future native-async mode). Omitted
	// when the post-run stage fetch failed.
	StageWaitStatus *StageWaitStatus `json:"stage_wait_status,omitempty" jsonschema:"stage-execution wait status on the durable (run_id, stage_id) handle: status is one of pending, running, succeeded, failed, cancelled, superseded (superseded is TERMINAL: a merge made the stage unreachable, #3083). On a synchronous return the stage is normally already terminal (interval omitted); poll fishhawk_get_run_status on the advertised poll_interval_seconds to await a non-terminal stage. Omitted when the post-run stage fetch failed"`

	Outcome        string `json:"outcome,omitempty" jsonschema:"runner outcome (ok | failed | short_circuited | needs_target | awaiting_concurrency_slot) from the runner_completed event, or a pre-spawn server/verb resolution: short_circuited when the acceptance-admission endpoint settled the stage with no runner, needs_target when the verb-side acceptance target probe refused to spawn, awaiting_concurrency_slot for a local concurrency queue or waiter handoff (NON-terminal, no direct launch. Follow next_step fishhawk_await_stage); empty when the runner never reported one"`
	Turns          int    `json:"turns,omitempty" jsonschema:"agent turn count from the last stage_progress heartbeat"`
	TokensUsed     int    `json:"tokens_used,omitempty" jsonschema:"tokens consumed; from runner_completed when present, else the last heartbeat's running total"`
	ElapsedSeconds int    `json:"elapsed_seconds,omitempty" jsonschema:"wall-clock seconds from the last stage_progress heartbeat"`
	LastEventKind  string `json:"last_event_kind,omitempty" jsonschema:"the agent's last event kind from the last stage_progress heartbeat"`

	FixupNoChanges bool `json:"fixup_no_changes,omitempty" jsonschema:"true when this fix-up pass produced NO commit (the runner reported implement_fixup_no_changes): the PR branch tip is unchanged and the stage returned to its review gate. The pass is refunded against the normal fix-up budget AND credited against the hard ceiling (capped at 3 credits, absolute bound 6 triggered passes, #3335), so a corrected fixup can be re-triggered without force_additional_pass. A no-commit pass means the route did not work: do not repeat the same route unchanged: re-route one sharper concern, start a fresh run, or finish on the run branch and fishhawk_vouch_commit"`

	// NeedsTarget is the pre-spawn acceptance refusal (E48.6 / #1953): set only
	// when Outcome=="needs_target", i.e. the acceptance-admission endpoint
	// reported the plan needs live validation against a declared target and the
	// verb-side probe found that target unreachable or stale. The stage stays
	// parked at awaiting_host_dispatch (NO runner spawned, NO host-dispatch
	// marker) so re-dispatch is clean once the operator brings up the target at
	// the named head SHA. Omitted on every spawn path.
	NeedsTarget *AcceptanceNeedsTarget `json:"needs_target,omitempty" jsonschema:"present only when outcome==needs_target: the acceptance target is unreachable or stale, so no runner was spawned. Names the target_host and expected_head_sha to provision (remediation), then re-dispatch. The stage remains awaiting_host_dispatch"`

	// ConcurrencySlot and NextStep are set only on a QUEUED dispatch (#3969):
	// the host-dispatch marker answered 409 concurrency_slot_queued, so the
	// call returned early with Outcome awaiting_concurrency_slot, holding
	// nothing, and this session's slot waiter spawns the runner DETACHED on
	// admission. The live-waiter arm (transitioned:false while this process's
	// waiter held the stage) returns the same shape with only waiter
	// already_waiting set. Omitted on every other return.
	ConcurrencySlot *StageConcurrency `json:"concurrency_slot,omitempty" jsonschema:"present only when outcome==awaiting_concurrency_slot: for a queued dispatch the stage waits behind this host's slot holders (status awaiting_concurrency_slot, group, limit, position, holders) and NO runner was spawned by this call. waiter is started (this session's slot waiter spawns the runner DETACHED on admission) or already_waiting (one already is, and ITS spawn inputs govern: this call's are dropped). When the marker answered transitioned:false while this session's waiter held the stage, only waiter already_waiting is set: that waiter may own the spawn, but it may also have exited without admission (cap expiry, a terminal refusal, or another session dispatched the stage), so check fishhawk_get_run_status and ownership after it exits. Re-invoke only at a fresh eligible local park without competing work"`
	NextStep        *SuggestedAction  `json:"next_step,omitempty" jsonschema:"present only when outcome==awaiting_concurrency_slot: the fishhawk_await_stage call, params pre-filled, that holds through the queue and releases when the stage settles. This call returns no events for the queued stage: read them from the audit log or the signed trace"`

	// Budget is the workflow's current periodic-budget status (#693 /
	// ADR-030), fetched best-effort after the stage runs. Omitted when
	// the workflow declares no budget or the fetch failed (a fetch error
	// appends to Warnings) — DISPLAY-ONLY, never gates the stage.
	Budget *BudgetStatus `json:"budget,omitempty" jsonschema:"workflow periodic-budget status for the current calendar period (spend vs limit, tier ok|warn|over); omitted when no budget is configured. Display-only — never blocks the stage"`

	// ReviewActionHint is a display-only next-action pointer (#777),
	// populated only after an IMPLEMENT stage when its review landed with
	// unresolved approve_with_concerns concerns. Its concern count is
	// the OPEN (store-derived) implement-stage count agreeing with the gate
	// view by construction (#3043), not a per-round audit sum — so it no longer
	// mis-fires once every concern is waived/deferred/addressed. Omitted on plan
	// and review stages (no implement review exists there) and when there is
	// nothing to act on — never gates the stage. Plan stages and start_run
	// are intentionally excluded.
	ReviewActionHint *ReviewActionHint `json:"review_action_hint,omitempty" jsonschema:"display-only next-action pointer after an implement stage whose review returned unresolved approve_with_concerns concerns. Check fishhawk_get_gate_view before acting. The concern count is the OPEN store-derived implement-stage count (agreeing with fishhawk_get_gate_view), with an audit-derived fallback marked by a source of audit_fallback_store_unavailable or audit_fallback_legacy_peer. Omitted for non-implement stages and when there is nothing to act on. Never gates the stage"`
}

// RunnerEvent wraps an unstructured runner event. Each event is the
// parsed JSON object the runner emitted on one stdout line. Typed
// as `any` (not json.RawMessage) for the same reason Artifact.Content
// and AuditEntry.Payload are: the SDK's schema reflection treats
// json.RawMessage as `type: array`, which rejects the runner's
// object-shaped events at wire time.
type RunnerEvent struct {
	Payload any `json:"payload"`
}

// registerRunStage wires the fishhawk_run_stage tool (ADR-024 /
// #433, impl #434).
//
// Spawns the operator's fishhawk-runner binary as a child process,
// composes argv from the input (mirroring `fishhawk runner start`),
// parses each JSONL line on stdout as one runner event, and either
// (a) emits a `notifications/progress` update per event when the
// client provided a progress token, or (b) accumulates events in
// memory for the final tool result. The audit log carries the
// durable record either way.
//
// Cancellation: on tool-call context cancellation, the handler
// sends SIGTERM to the runner subprocess, waits up to
// runStageGracePeriod, then escalates to SIGKILL. The runner
// having a SIGTERM handler is a prerequisite for graceful cleanup
// (#435); without it, cancellation is kill-only with the SLA
// ticker reaping the stuck stage.
//
// Resolution failure modes:
//   - fishhawk-runner not on PATH (and no override): tool error with
//     a clean remediation.
//   - GitHub repo auto-detect failed without push_and_open_pr: tool
//     error.
//   - Subprocess spawn failure (rare; permission, missing binary
//     after lookup): tool error.
//
// Auth: write tool. The MCP server's FISHHAWK_API_TOKEN is forwarded
// to the runner subprocess via env (same shape as the CLI).
func registerRunStage(srv *mcp.Server, resolver *runResolver) {
	mcp.AddTool(srv, &mcp.Tool{
		Name: "fishhawk_run_stage",
		Description: strings.TrimSpace(`
Drive one stage of a run to completion. Use this after fishhawk_start_run
to execute each stage in turn — it spawns the fishhawk-runner binary on
the operator's host.

Start only from an eligible pending or awaiting_host_dispatch stage. An
unreadable stage list, missing target or already dispatched attempt blocks
launch. The host-dispatch marker must confirm transitioned=true. On false
or error, check fishhawk_get_run_status, routing, slot, original host and
hosted jobs. Wait with fishhawk_await_stage while activity is possible.
A Start error leaves the admission unreported. An exit code describes
the process only. Check the observed stage and escalate uncertain ownership.

Wait contract (ADR-037 #879/#880): (run_id, stage_id) is the DURABLE handle
for a stage's execution. The blessed, AUTHORITATIVE way to await stage
completion is to poll fishhawk_get_run_status and re-call it on the
poll_interval_seconds (30s) it advertises on
plan_stage_wait_status / implement_stage_wait_status while the status is
non-terminal. This synchronous-with-progress call is the NEGOTIATED FALLBACK
for clients that prefer to block (or for short stages): it waits for process exit
and returns the observed outcome, also surfacing stage_wait_status
on the handle. A future native MCP Tasks mode — which would let this call
return a handle immediately and poll to terminal — is NOT available today:
Tasks now lives in the experimental io.modelcontextprotocol/tasks extension
(SEP-2663) outside the core spec, and the pinned go-sdk has no Tasks support
(go-sdk#626).

Mirrors the CLI's "fishhawk runner start" verb. Pair with
fishhawk_start_run + fishhawk_approve_plan for the full
agent-driven local-runner loop:

  1. fishhawk_start_run --working-dir ... --issue ... --runner-kind local
  2. fishhawk_run_stage --stage plan ...
  3. fishhawk_approve_plan ...
  4. fishhawk_run_stage --stage implement ...

This is the blocking default for plan/review stages. When you drive the
IMPLEMENT stage, prefer fishhawk_dispatch_stage instead (#1247): the implement
stage can file a mid-stage scope amendment, and dispatch returns the durable
handle immediately so the single session stays free to decide it in-band —
whereas this blocking call holds the session. Reach for run_stage on an
implement stage only as the compact one-shot when a mid-stage amendment is
impossible.

The real trade-off, stated plainly: a client that BACKGROUNDS long tool calls
gets clean async semantics from the blocking verbs (this one /
fishhawk_run_children) for free and needs no polling. dispatch_stage's actual
advantage is its in-band mid-stage scope-amendment channel, not the
non-blocking part — a backgrounding client already covers that better — so
such a client should not reach for dispatch_stage just to wait. When you do
dispatch, call fishhawk_await_stage on the returned handle: one terminal wait,
no poll loop.

Runner output streams as MCP progress notifications only when a
progressToken is present on the call. progressToken is MCP request
metadata supplied by your MCP client, not a tool input — you cannot
set it from a tool call, so whether live streaming is available is a
property of your client, not a knob you can reach. The durable signal
is unaffected either way: every runner event is returned post-hoc in
the result's events list (set verbose:true for the full list) and in
the audit log and signed trace bundle regardless.

The final tool result is COMPACT by default: the routine
stage_progress heartbeats are dropped from the events list (their
signal is preserved in the scalar summary fields below), while
stage_state, the outcome/timing/token summary, the terminal
runner_completed event, git_diff, runner_cancelled, and every other
non-heartbeat event are retained in arrival order. Set verbose:true
to restore the full event list including every heartbeat. This
roughly halves the driver's per-stage context cost without losing
any durable signal — the audit log and signed trace bundle are
unchanged.

During execution the runner emits periodic stage_progress
heartbeats (~every 15s) carrying the turn count, elapsed time,
tokens-so-far, and last event kind, so the driver can distinguish a
progressing stage from a stalled one (the counters keep ticking on
elapsed even when turns/tokens stall). When a progressToken is present
these arrive live as progress notifications for the operator/client
watching the run — but progressToken is client-supplied MCP request
metadata a tool-calling caller cannot set, so treat live arrival as a
client-dependent bonus, not a knob you can reach. This is NOT a live mid-call early-cancel signal
for the synchronously-blocked driving agent — the agent sees the
heartbeats only after the call returns (and as groundwork for a
future async run_stage).

Summary fields (scalars distilled from the event stream, omitted
when zero/empty):

  - outcome         — terminal runner outcome (ok | failed) from the
                      runner_completed event.
  - turns           — agent turn count from the last heartbeat.
  - tokens_used     — tokens consumed; from runner_completed when
                      present, else the last heartbeat's running total.
  - elapsed_seconds — wall-clock seconds from the last heartbeat.
  - last_event_kind — the agent's last event kind from the last
                      heartbeat.

Output fields (three additional best-effort fields, omitted when
unavailable):

  - diff_summary    — present when the runner emitted a git_diff
                      event and 'git show --numstat HEAD' succeeded;
                      reports files_changed, insertions, deletions.
                      nil for plan stages and failed implement stages
                      that did not commit.
  - audit_pointer   — the most-recent audit entry for this run:
                      latest_sequence, entry_hash, and a URL to the
                      per-run audit API endpoint. nil when the
                      best-effort fetch fails.
  - run_url         — direct link to the run-detail view in the SPA.
  - stage_wait_status — the stage-execution wait status on the durable
                      (run_id, stage_id) handle: status is one of
                      pending/running/succeeded/failed/cancelled. On a
                      synchronous return the stage is normally already
                      terminal (poll_interval_seconds omitted); poll
                      fishhawk_get_run_status to await a non-terminal stage.
  - next_actions    — server-suggested next actions (#1024): the
                      classified run lifecycle state plus the legal next
                      moves after this stage ran, each naming the tool to
                      call, its precondition, what it consumes (none /
                      fixup_budget / retry_budget / approval_slot /
                      new_run), and a one-line reason. Same classifier as
                      fishhawk_get_run_status; display-only, never gates.

Queued dispatch (#3969 / ADR-094): when this host's local concurrency slot
is full, the host-dispatch marker QUEUES the stage instead of admitting it.
This call then returns EARLY, holding nothing and spawning nothing: outcome
awaiting_concurrency_slot (NON-terminal), concurrency_slot (position, holders,
waiter) and next_step fishhawk_await_stage. This session's slot waiter
re-polls the marker and spawns the runner DETACHED on admission, so call
next_step to wait for the stage to settle; this call returns no events for
it, so read the event stream from the audit log or the signed trace. It
covers plan, implement, acceptance and review stages alike. An acceptance
stage's pre-marker gates (admission short-circuit, target probe) ran at queue
time and are not re-run at admission, matching fishhawk_dispatch_stage. When
this MCP process already had a waiter for the stage (waiter already_waiting),
that FIRST waiter's spawn inputs (its push_and_open_pr, its spawn path) govern
and this call's are dropped. A call whose marker answers transitioned:false
while this process's waiter held the stage spawns nothing either and returns
the same awaiting_concurrency_slot shape with waiter already_waiting: that
waiter may own the spawn, but it may also have exited without admission (cap
expiry, a terminal refusal, or another session dispatched the stage). After it
exits check fishhawk_get_run_status, routing, slot and ownership. Re-invoke
only at a fresh eligible local park without competing work.

Cancellation: cancelling the tool call sends SIGTERM (then SIGKILL
after a 30s grace) to the runner. Graceful cleanup requires the
runner-side SIGTERM handler (#435) — until it lands, cancellation
is kill-only and the stage relies on the SLA ticker to reap.

Requires the fishhawk-runner binary to resolve on the MCP server's
host; this tool is local-only by design (ADR-024 Q5).
`),
	}, resolver.runStage)
}

// runStage is the tool handler.
//
// Composition order:
//  1. validate the obvious inputs (run_id, stage_id, workflow, stage).
//  2. resolve the runner binary (input > FISHHAWK_RUNNER_BIN env > os.Executable sibling dir > PATH > error).
//  3. resolve GitHub repo (input > working-dir origin remote;
//     soft-failure when push_and_open_pr is false).
//  4. compose argv mirroring `fishhawk runner start`.
//  5. spawn the runner; pipe stdout through a JSONL parser that
//     forwards each event as a progress notification (when a
//     progress token was given) and accumulates them all.
//  6. on context cancellation, SIGTERM + grace + SIGKILL the child.
//  7. wait for exit; fetch the post-run stage state for the result.
func (r *runResolver) runStage(ctx context.Context, req *mcp.CallToolRequest, in RunStageInput) (*mcp.CallToolResult, RunStageOutput, error) {
	// Open this invocation's live-waiter window first (#3969): a slot waiter
	// in this process that holds the stage at any point from here to the
	// host-dispatch marker's answer owns its spawn (liveWaiterOwnsSpawn below).
	waiterMark := slotWaiters.mark()
	// (1) Input validation. stage_id is optional: when omitted it is
	// resolved tool-side from (run_id, stage type) below.
	if in.RunID == "" || in.Workflow == "" || in.Stage == "" {
		return nil, RunStageOutput{}, errors.New("run_id, workflow, and stage are all required")
	}
	runUUID, err := uuid.Parse(in.RunID)
	if err != nil {
		return nil, RunStageOutput{}, fmt.Errorf("run_id %q is not a valid UUID: %w", in.RunID, err)
	}

	// Confinement of the SUPPLIED working_dir (E66.63 / #3589), placed here —
	// ahead of EVERY backend read — so a refusal dials nothing at all. The
	// resolveWorkingDir chokepoint confines it again (and is what confines the
	// E66.42 INHERITED binding, which is only knowable after the run read), so
	// this early guard and the chokepoint are independent controls: deleting
	// either leaves the other's counterfactual red.
	if cerr := r.confinePath("working_dir", in.WorkingDir); cerr != nil {
		return nil, RunStageOutput{}, cerr
	}
	// runner_binary is refused over HTTP (E66.64 / #4476), here — ahead of
	// every backend read — so the refusal dials nothing; resolveRunnerBinary
	// refuses it again as the chokepoint.
	if rerr := r.refuseHTTPRunnerBinary(in.RunnerBinary); rerr != nil {
		return nil, RunStageOutput{}, rerr
	}

	// Resolve the push_and_open_pr default. A bare bool can't tell an
	// omitted JSON key from an explicit false, so the field is *bool:
	// nil (omitted) -> true for the MCP-driven local loop (ADR-031
	// Phase 1) so every run carries a pull_request_url; an explicit
	// false is honored (the commit-yourself flow).
	pushAndOpenPR := in.PushAndOpenPR == nil || *in.PushAndOpenPR
	// Only parse stage_id when explicitly supplied — preserve the
	// "not a valid UUID" error for a non-empty bad value.
	if in.StageID != "" {
		if _, perr := uuid.Parse(in.StageID); perr != nil {
			return nil, RunStageOutput{}, fmt.Errorf("stage_id %q is not a valid UUID: %w", in.StageID, perr)
		}
	}

	// Pre-dispatch runner_kind mismatch guardrail (#1355). fishhawk_run_stage
	// spawns a LOCAL runner, so reject a synchronous host dispatch against a
	// run already LOCKED to runner_kind=github_actions BEFORE the runner
	// spawns. Engages only on the locked state (un-resolved runs auto-resolve
	// to local on first dispatch); fails OPEN on a GetRun error.
	guardWarnings, guardErr := r.guardHostDispatch(ctx, runUUID)
	if guardErr != nil {
		return nil, RunStageOutput{}, guardErr
	}

	// Forge target (E45.46 / #3463): the ONE single-run read every spawn
	// producer routes through. FAIL CLOSED before any state-committing step —
	// a gitlab run spawned as github would push to api.github.com — so an
	// unreadable run, an unknown forge, or a gitlab run with no instance root
	// refuses here with no host-dispatch marker and no spawn.
	forgeTarget, err := r.resolveRunForgeTarget(ctx, runUUID)
	if err != nil {
		return nil, RunStageOutput{}, err
	}

	// Resolve the stage id from (run_id, stage type), honouring an
	// explicit stage_id when supplied (back-compat) and erroring when
	// it disagrees. This replaces the hand-copied-UUID error class
	// (#602) and folds in #583's belongs-to-run validation.
	resolvedStage, err := r.resolveStage(ctx, runUUID, in.Stage, in.StageID)
	if err != nil {
		return nil, RunStageOutput{}, err
	}
	resolvedStageID := resolvedStage.ID
	stageUUID, err := uuid.Parse(resolvedStageID)
	if err != nil {
		return nil, RunStageOutput{}, fmt.Errorf("resolved stage_id %q is not a valid UUID: %w", resolvedStageID, err)
	}

	// Recheck the target and siblings before any admission or attribution.
	siblingWarnings, siblingErr := r.guardSiblingStageInFlight(ctx, runUUID, resolvedStageID)
	if siblingErr != nil {
		return nil, RunStageOutput{}, siblingErr
	}
	guardWarnings = append(guardWarnings, siblingWarnings...)

	// push_and_open_pr=false decomposition-child guard (#2691), the parity
	// mirror of the dispatch_stage call site — this verb exposes the identical
	// flag and reaches the identical runner path. Placed before every
	// state-committing step (the host-dispatch marker and the spawn) so a
	// refusal commits no state and spawns nothing. Fails OPEN on a GetRun error.
	noPRWarnings, noPRErr := r.guardNoPRImplement(ctx, runUUID, in.Stage, pushAndOpenPR)
	if noPRErr != nil {
		return nil, RunStageOutput{}, noPRErr
	}
	guardWarnings = append(guardWarnings, noPRWarnings...)

	// Runner self-host bootstrap advisory (#3086), the parity mirror of the
	// dispatch_stage call site. Advisory-only — it returns no error and cannot
	// block — so its warning merges straight into guardWarnings and this blocking
	// verb surfaces it in RunStageOutput.Warnings. COST: up to (2 plan-resolution
	// reads + 1 GetRun) per visited run, capped at retryPlanChainDepth, and ZERO
	// reads on a plan-stage dispatch.
	guardWarnings = append(guardWarnings, r.guardRunnerSelfHost(ctx, runUUID, in.Stage)...)

	// (1z) Resolve working_dir transport-conditionally BEFORE the runner-binary
	// resolution, the acceptance short-circuit admission call, the host-dispatch
	// marker and the spawn (#2479). An omitted/relative working_dir over HTTP
	// fails here with a clean error and commits no state. Run-aware (E66.42 /
	// #2482): an omitted parameter inherits the run's start_run binding; a
	// conflicting explicit value is refused; a run-read failure fails closed
	// over HTTP.
	workingDir, err := r.resolveWorkingDirForRun(ctx, runUUID, in.WorkingDir)
	if err != nil {
		return nil, RunStageOutput{}, err
	}
	in.WorkingDir = workingDir

	// (2) Resolve the runner binary.
	// Resolution order: input (stdio only) > FISHHAWK_RUNNER_BIN env > os.Executable sibling dir > PATH > error.
	binary, err := r.resolveRunnerBinary(in.RunnerBinary)
	if err != nil {
		return nil, RunStageOutput{}, err
	}

	// (3) Resolve the GitHub repo. push_and_open_pr=false means the
	// runner won't push, so a missing repo is acceptable — collect
	// as a warning rather than failing. Seeded with any guard fail-open
	// warning from the runner_kind guardrail above.
	warnings := guardWarnings

	// (3a) Acceptance-dispatch admission (#1928): for an acceptance run_stage,
	// short-circuit an all-skip-with-basis / empty-criteria / out-of-scope plan
	// BEFORE spawning a runner that would fail category-C
	// acceptance_target_unreachable. Fail OPEN (admission-call error -> warning +
	// spawn as today); a short_circuited:false result is the normal no-op with no
	// warning. On a hit, compose the output from the settled stage and return
	// without spawning.
	if in.Stage == "acceptance" {
		admission, warn, admitErr := r.maybeShortCircuitAcceptance(ctx, runUUID, stageUUID)
		if admitErr != nil {
			return nil, RunStageOutput{}, admitErr
		}
		if warn != "" {
			warnings = append(warnings, warn)
		}
		if admission != nil && admission.ShortCircuited {
			stageState := ""
			var stageWaitStatus *StageWaitStatus
			if fetchErr := func() error {
				fetchCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				stages, ferr := r.api.ListRunStages(fetchCtx, runUUID)
				if ferr != nil {
					return ferr
				}
				for _, s := range stages {
					if s.ID == stageUUID.String() {
						stageState = s.State
					}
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
					fmt.Sprintf("post-short-circuit stage fetch failed: %v", fetchErr))
			}
			warnings = append(warnings, acceptanceShortCircuitWarning(admission, false))
			return nil, RunStageOutput{
				StageState:      stageState,
				Warnings:        warnings,
				RunURL:          r.api.baseURL + "/runs/" + runUUID.String(),
				StageWaitStatus: stageWaitStatus,
				Outcome:         "short_circuited",
			}, nil
		}

		// (3b) Acceptance target-identity gate (#1953): a needs_target admission
		// (live validation required + declared egress hosts) means the runner
		// would validate against a live target — so probe that target FROM THIS
		// HOST (the runner's network position) BEFORE spawning. Unreachable/stale
		// refuses to spawn here, ahead of the host-dispatch marker and any spawn
		// evidence, so the stage stays awaiting_host_dispatch/pending for a clean
		// re-dispatch. An UNRESOLVED expected head refuses here too (#3091,
		// acceptance_expected_head_unresolved) rather than proceeding unverified.
		// Verified / unverifiable / no-hosts / preview-cmd-set all proceed
		// (checkAcceptanceTarget returns nil), preserving runner parity and the
		// #1928 fail-open contract for the branches that remain fail-open.
		// #4659 / #3796: the dispatched stage's declared provisioner (or the
		// legacy variable) resolves the provisioning. autoPreview is false:
		// fishhawk_run_stage carries no auto_preview flag, so an undeclared
		// stage is probed rather than refused preview_unconfigured.
		if refusal, gwarn := r.checkAcceptanceTarget(ctx, admission, acceptanceTargetOpts{
			workingDir:   workingDir,
			provisioning: resolveAcceptanceProvisioning(r.getenv, resolvedStage.AcceptanceProvisioner),
		}); refusal != nil {
			stageState := ""
			var stageWaitStatus *StageWaitStatus
			if fetchErr := func() error {
				fetchCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				stages, ferr := r.api.ListRunStages(fetchCtx, runUUID)
				if ferr != nil {
					return ferr
				}
				for _, s := range stages {
					if s.ID == stageUUID.String() {
						stageState = s.State
					}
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
					fmt.Sprintf("post-needs-target stage fetch failed: %v", fetchErr))
			}
			warnings = append(warnings, fmt.Sprintf(
				"acceptance target %q not ready for the merge candidate (%s); NOT spawning a runner that would fail category-C acceptance_target_unreachable. %s",
				refusal.TargetHost, refusal.Detail, refusal.Remediation))
			return nil, RunStageOutput{
				StageState:      stageState,
				Warnings:        warnings,
				RunURL:          r.api.baseURL + "/runs/" + runUUID.String(),
				StageWaitStatus: stageWaitStatus,
				Outcome:         "needs_target",
				NeedsTarget:     refusal,
			}, nil
		} else if gwarn != "" {
			warnings = append(warnings, gwarn)
		}
	}

	// A gitlab run defaults an omitted github_repo to the run row's own
	// project path BEFORE the origin auto-detect (E45.46 / #3463): the
	// detector is github.com-only (runStageParseGitHubRemote), so it would
	// refuse a GitLab origin and the row already carries the authoritative
	// path_with_namespace.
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
			return nil, RunStageOutput{}, fmt.Errorf(
				"github_repo not set and could not detect from origin (push_and_open_pr requires a repo): %w", derr)
		default:
			warnings = append(warnings,
				fmt.Sprintf("github_repo not set and origin auto-detect failed (%v); proceeding without push.", derr))
		}
	}

	// (4) Build the runner argv via the shared composer so this path and
	// the detached fishhawk_dispatch_stage verb (#1232) cannot drift. An
	// unsupported executor agent refuses here (#5095), after the acceptance
	// short-circuit and needs-target paths and before the host-dispatch marker,
	// so the refusal commits no state and spawns nothing.
	baseBranch, err := forgeTarget.resolveSpawnBaseBranch(runUUID, in.BaseBranch)
	if err != nil {
		return nil, RunStageOutput{}, err
	}
	argv, err := r.composeStageRunnerArgv(in, resolvedStage, repo, baseBranch, pushAndOpenPR, forgeTarget)
	if err != nil {
		return nil, RunStageOutput{}, err
	}

	env := append(os.Environ(), "FISHHAWK_API_TOKEN="+r.api.token)

	// A previous attempt can win after our stage read. Only a fresh
	// transition authorizes a launch here.
	//
	// A 409 concurrency_slot_queued (#3969 / ADR-094 D1) is NOT a failure: the
	// stage was queued for this host's local concurrency slot and left at
	// awaiting_host_dispatch. Spawn nothing blocking; hand the dispatch to this
	// process's slot waiter, which spawns the runner DETACHED on admission, and
	// return at once. The marker site is shared, so this covers plan,
	// implement, acceptance and review stages alike.
	hdRes, hderr := r.api.HostDispatchStage(ctx, runUUID, stageUUID)
	if q, queued := asConcurrencySlotQueued(hderr); queued {
		// A queued 409 can carry the marker's capacity_warning (ADR-094 A5).
		warnings = appendCapacityWarning(warnings, q.CapacityWarning, r.api.capacityWarningHost())
		return r.queueRunStageForSlot(in, resolvedStage, runUUID, stageUUID, repo, baseBranch, pushAndOpenPR, forgeTarget, q, warnings)
	}
	if hderr != nil {
		return nil, RunStageOutput{}, fmt.Errorf(
			"host-dispatch marker for run %s stage %s failed, NOT spawning: %w. %s", runUUID, resolvedStageID, hderr, hostDispatchInspection)
	}
	if hdRes != nil {
		warnings = appendCapacityWarning(warnings, hdRes.CapacityWarning, r.api.capacityWarningHost())
	}
	if liveWaiterOwnsSpawn(hdRes, stageUUID, waiterMark) {
		warnings = append(warnings, liveWaiterHeldNote("fishhawk_run_stage"))
		return r.runStageQueuedOutput(in, runUUID, stageUUID, &StageConcurrency{Waiter: slotWaiterAlreadyWaiting}, warnings)
	}
	if !freshHostAdmission(hdRes) {
		return nil, RunStageOutput{}, fmt.Errorf("host-dispatch marker for run %s stage %s did not confirm transitioned=true. %s", runUUID, resolvedStageID, hostDispatchInspection)
	}
	// A DEPENDENT decomposition child spawns against the marker's base_branch
	// (the parent's consolidated branch, #2363 / #5299), not the input or the
	// run's default branch; an empty value keeps the composed base.
	var markerWarning string
	argv, markerWarning = markerSpawnArgv(argv, hdRes)
	if markerWarning != "" {
		warnings = append(warnings, markerWarning)
	}

	env = withStageExecution(env, hdRes)

	// (5)+(6)+(7) Spawn the runner in its own process group, parse its
	// JSONL stream, watch ctx for cancellation (SIGTERM→grace→SIGKILL the
	// group), and wait for exit — the whole spawn-to-exit core, extracted
	// into spawnRunnerStage so fishhawk_run_children shares the identical
	// process-group SIGKILL contract. The parser goroutine's warnings are
	// returned and merged after this call's pre-existing repo-detect
	// warnings, preserving the original ordering.
	var progToken any
	if req != nil && req.Params != nil {
		progToken = req.Params.GetProgressToken()
	}
	events, spawnWarnings, exitCode, spawnErr := spawnRunnerStage(ctx, binary, argv, env, req, progToken)
	warnings = append(warnings, spawnWarnings...)
	if spawnErr != nil {
		return nil, RunStageOutput{}, fmt.Errorf("run %s stage %s runner failed: %w. %s", runUUID, stageUUID, spawnErr, hostDispatchInspection)
	}

	// Fetch the post-run stage state. Best-effort: a backend hiccup
	// here doesn't fail the tool — the audit log has the canonical
	// transition record.
	stageState := ""
	var postStages []Stage
	if fetchErr := func() error {
		fetchCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		stages, ferr := r.api.ListRunStages(fetchCtx, runUUID)
		if ferr != nil {
			return ferr
		}
		postStages = stages
		for _, s := range stages {
			if s.ID == stageUUID.String() {
				stageState = s.State
				return nil
			}
		}
		return fmt.Errorf("stage %s not found in run %s stage list", stageUUID, runUUID)
	}(); fetchErr != nil {
		warnings = append(warnings,
			fmt.Sprintf("post-run stage fetch failed: %v", fetchErr))
	}

	// A runner the backend refused before it started leaves the stage dispatched.
	// The detached paths report every failed exit; this one reports only that one,
	// for the admission it was started from. An unread state is reported too: the
	// backend compares the state and the attempt.
	if (stageState == "dispatched" || stageState == "") && exitCode != 0 && promptRefusedForAttempt(events) {
		repCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		res, rerr := r.api.ReportStageFailureFrom(repCtx, runUUID, stageUUID, "dispatched", hdRes.execution(), "C",
			"runner_start_refused", "the backend refused the runner's prompt request: "+stageAttemptRequiredCode, exitCode)
		cancel()
		if rerr != nil {
			warnings = append(warnings, fmt.Sprintf("reporting the refused runner start failed: %v", rerr))
		} else {
			stageState = res.StageState
			warnings = append(warnings, "the backend refused the runner's start because it does not name its attempt; the stage was reported failed. Update fishhawk-runner, then use fishhawk_retry_stage")
		}
	}

	if stageState == "dispatched" || stageState == "running" {
		warnings = append(warnings, fmt.Sprintf("After runner exit %d, run %s stage %s was still %s. %s", exitCode, runUUID, stageUUID, stageState, hostDispatchInspection))
	}

	// Stage-execution wait status (#879/#880, ADR-037) on the durable
	// (run_id, stage_id) handle, derived from the post-run stage fetch above —
	// no extra round-trip. On a normal synchronous return the stage is already
	// terminal, so the interval is omitted and the field records the terminal
	// outcome; nil when the fetch failed (stageState empty). The run state is
	// not fetched here (process exit alone does not establish settlement), so the
	// ADR-036 backstop is a no-op — pass "" for runState.
	var stageWaitStatus *StageWaitStatus
	if stageState != "" {
		// nil startedAt + 0 predicted minutes (E48.62 / #2489): a synchronous
		// run_stage return implies a SETTLED stage, so the derivation is not
		// consulted at all — a terminal status omits the interval. Byte-identical
		// to pre-#2489 by construction; the non-terminal fallthrough (a stage
		// that somehow reads non-terminal here) lands on the floor.
		stageWaitStatus = classifyStageWaitStatus(in.Stage, stageState, "", nil, 0, time.Now().UTC())
	}

	// Populate DiffSummary: gate on the git_diff runner event being
	// present so plan stages (which never emit git_diff) always yield
	// nil, and failed implement stages that didn't commit also yield nil.
	// Diff stats are read straight from the git_diff event payload
	// (#1137). They previously came from shelling `git show --numstat HEAD`
	// in working_dir, but per-run worktree isolation relocates the run's
	// commit off the operator checkout's HEAD, so that shell-out would
	// report a stale/empty diff. The runner now carries the numstat totals
	// on the git_diff event (insertions/deletions), keeping this server
	// worktree-unaware.
	var diffSummary *DiffSummary
	if gitDiffPayload := findGitDiffPayload(events); gitDiffPayload != nil {
		filesChanged := 0
		if cf, ok := gitDiffPayload["changed_files"].([]any); ok {
			filesChanged = len(cf)
		}
		diffSummary = &DiffSummary{
			FilesChanged: filesChanged,
			Insertions:   jsonInt(gitDiffPayload["insertions"]),
			Deletions:    jsonInt(gitDiffPayload["deletions"]),
		}
	}

	// Populate AuditPointer AND the recent-audit window: ONE best-effort
	// fetch, 5-second timeout, mirroring the stageState fetch pattern above.
	// Nil pointer / empty window on any failure — no warning per the
	// acceptance criteria.
	//
	// The window is read at runStageAuditWindow rather than the 1 the pointer
	// alone needs (E31.15 / #1562) so the next_actions composition below can
	// derive the acceptance signals from it. entries[0] still feeds the
	// pointer: /v0/audit returns rows time-DESCENDING (see the
	// ListRecentRunAudit doc comment), so the newest entry is index 0 at any
	// limit. AuditPointer.URL keeps its ?limit=1 suffix — it is the
	// operator-facing "read the newest entry" pointer, not a mirror of this
	// internal window size.
	var auditPointer *AuditPointer
	var recentAudit []AuditEntry
	func() {
		fetchCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		entries, aerr := r.api.ListRecentRunAudit(fetchCtx, runUUID, runStageAuditWindow)
		if aerr != nil || len(entries) == 0 {
			return
		}
		recentAudit = entries
		auditPointer = &AuditPointer{
			LatestSequence: entries[0].Sequence,
			EntryHash:      entries[0].EntryHash,
			URL:            r.api.baseURL + "/v0/runs/" + runUUID.String() + "/audit?limit=1",
		}
	}()

	// RunURL is the SPA run-detail link — pure string concatenation,
	// no failure mode.
	runURL := r.api.baseURL + "/runs/" + runUUID.String()

	// Distill the scalar summary and the compact (heartbeat-free) event
	// list. Default to compact; verbose:true restores the full list.
	summary, filtered := summarizeRunStageEvents(events)
	resultEvents := events
	if !in.Verbose {
		resultEvents = filtered
	}

	// Best-effort periodic-budget status (#693), fetched after the stage
	// runs so it reflects this stage's spend. A fetch error appends a
	// warning and leaves the field nil — never fails the stage.
	budgetStatus, budgetWarn := r.fetchBudgetStatus(ctx, runUUID)
	if budgetWarn != "" {
		warnings = append(warnings, budgetWarn)
	}

	// Post-run run row + drive view (#1023/#1024), fetched once
	// best-effort: it feeds the hint's terminal suppression (#968), the
	// drive fold, and the next_actions classifier. Same GET
	// /v0/runs/{run_id} the old per-hint GetRun hit. Nil on a fetch
	// error — never fails the stage.
	var runView *runDriveView
	if v, verr := r.fetchRunDriveView(ctx, runUUID); verr == nil {
		runView = v
	} else {
		warnings = append(warnings, fmt.Sprintf("post-run run fetch failed (next_actions omitted): %v", verr))
	}

	// Review statuses (best-effort): the implement status feeds both the
	// #777 hint and the next_actions classifier; the plan status feeds the
	// classifier's plan-gate arms. A fetch error appends a warning and
	// leaves the field nil — never fails the stage.
	implementReviewStatus, irsErr := r.reviewStatusFor(ctx, runUUID, "implement")
	if irsErr != nil {
		implementReviewStatus = nil
		warnings = append(warnings, fmt.Sprintf("implement review status unavailable: %v", irsErr))
	}
	planReviewStatus, prsErr := r.reviewStatusFor(ctx, runUUID, "plan")
	if prsErr != nil {
		planReviewStatus = nil
		warnings = append(warnings, fmt.Sprintf("plan review status unavailable: %v", prsErr))
	}

	// Best-effort review-action hint (#777), only for implement stages —
	// plan and review stages have no implement review to act on.
	// start_run is excluded by construction.
	var reviewActionHint *ReviewActionHint
	if in.Stage == "implement" && irsErr == nil {
		runState := ""
		// storeConcerns is the run row's store-derived open-concern block — the
		// authoritative count source (#3043). When the post-run run fetch failed
		// (runView == nil) it stays nil and the hint takes the documented audit
		// fallback.
		var storeConcerns *RunConcerns
		if runView != nil {
			runState = runView.State
			storeConcerns = runView.Concerns
		}
		var hintErr error
		reviewActionHint, hintErr = r.reviewActionHintFor(ctx, runUUID, stageUUID, runState, implementReviewStatus, storeConcerns, postStages)
		if hintErr != nil {
			warnings = append(warnings, fmt.Sprintf("review-action hint unavailable: %v", hintErr))
		}
	}

	// Server-suggested next actions (#1024): the same classifier
	// fishhawk_get_run_status uses, computed from the post-stage fetches
	// above so a terminal run_stage call hands the operator the legal
	// next move directly. Omitted when the run fetch failed.
	var nextActions *NextActions
	if runView != nil {
		// Acceptance signals (E31.15 / #1562): derived from the recentAudit
		// window fetched above with the SAME helpers fishhawk_get_run_status
		// uses (never re-implemented — the mirrored-vocabulary trap, #875), so a
		// blocking acceptance run_stage classifies the same arm the authoritative
		// surface would instead of always falling to the defensive
		// acceptance_settled_outcome_unknown arm.
		//
		// Named locals rather than inline calls are deliberate: acceptanceSkipped-
		// OutOfScope and acceptanceArbitrated are ADJACENT positional bools at the
		// call site, so a transposition is invisible to the compiler and only a
		// human reader (or the transposition counterfactual in run_stage_test.go)
		// can catch it.
		//
		// FAIL-OPEN, unchanged from before this derivation existed: all four
		// helpers range over the slice and return their zero value on a nil or
		// empty one, so an audit fetch error or a window that has aged the
		// entries out leaves false/false/""/"" — which lands the DEFENSIVE
		// acceptance_settled_outcome_unknown arm (fail toward read, never toward
		// merge) — EXCEPT inside the in-flight window below.
		//
		// E72.56 / #4072: acceptanceVerdictSignal is the SAME wrapper
		// getRunStatus uses — a fresh acceptance settle (ended_at within
		// acceptanceVerdictInFlightWindow) with no verdict visible yet, including
		// on an empty or un-fetched window, classifies acceptance_verdict_pending
		// (wait, never retry or merge) rather than the retry-offering
		// outcome-unknown arm, because the runner ships the verdict AFTER the
		// trace upload settles the stage. Past the window it degrades to the
		// outcome-unknown arm exactly as before.
		acceptanceVerdict := acceptanceVerdictSignal(recentAudit, postStages, time.Now().UTC())
		acceptanceTriageDisposition := latestAcceptanceTriageDisposition(recentAudit)
		acceptanceSkippedOutOfScope := acceptanceSkippedOutOfScopeIn(recentAudit)
		acceptanceArbitrated := acceptanceArbitratedIn(recentAudit)
		// mergeObserved stays the literal false BY CHOICE, not for want of a
		// window: a run_stage call returns at stage exit, before its PR is merged
		// (the PR is not even open yet at implement-stage exit), so there is no
		// merge for this surface to observe (#1370).
		//
		// The release LOOP signals stay the zero value BY CHOICE too: a run_stage
		// call executes plan/implement/acceptance, never the delegating "release"
		// workflow's operator loop (E33.5 / #1590), so the release arm is inert
		// here — and releaseSignalsFor costs extra cost-gated round-trips that
		// getRunStatus owns. The ONE exception is RollbackOffer (E35.3 / #1600):
		// a blocking acceptance run_stage on a post-deploy release run CAN settle
		// on a rollback_offered triage, and the offer is derived off the
		// recentAudit window already fetched (no round-trip), with the same
		// helper getRunStatus uses — so this surface names the same stored
		// rollback_handle the status surface does.
		nextActions = nextActionsFor(&runView.Run, postStages, planReviewStatus, implementReviewStatus, reviewActionHint, runView.driveStatus(), false, acceptanceSkippedOutOfScope, acceptanceArbitrated, acceptanceVerdict, acceptanceTriageDisposition, releaseSignals{RollbackOffer: acceptanceRollbackOfferIn(recentAudit)})
		// #4080: the same decomposed-parent acceptance hold getRunStatus
		// applies, folded IMMEDIATELY after nextActionsFor and BEFORE the
		// acceptance redispatch/preview folds, so the two snapshot surfaces
		// cannot diverge on whether acceptance is offered on a partial
		// consolidated tree. Zero reads unless an acceptance dispatch is
		// offered on a top-level run; fails open on a read error (the server's
		// 409 acceptance_integration_incomplete is the authority).
		r.gateAcceptanceOnIntegration(ctx, runUUID, &runView.Run, postStages, nextActions)
		// E64.63 (#3222): the same display-only acceptance-blocker fold
		// getRunStatus applies, off the SAME postStages + recentAudit slices,
		// so the post-stage snapshot and the status snapshot cannot diverge on
		// what is blocking a merge. Fail-open like every other derivation here:
		// an un-fetched recent slice degrades the wording from re-opened to
		// generic, never to silence.
		foldAcceptanceRedispatchAdvisory(&runView.Run, postStages, recentAudit, nextActions)
		// E64.62 (#3202): the same display-only conflict-resolution fold
		// getRunStatus applies, off the SAME recentAudit slice, so the
		// post-stage snapshot and the status snapshot cannot disagree about
		// whether a bounded conflict-resolution pass is pending or its
		// ceiling-of-one budget is spent. Fail-open like every other derivation
		// here: an un-fetched recent slice degrades to silence.
		foldConflictResolutionAdvisory(&runView.Run, recentAudit, nextActions)
		// #5215: the binding-assertion recovery and fan-in verify-pass folds,
		// in the same order getRunStatus applies them, off the SAME postStages
		// + recentAudit slices. Display-only and fail-open to silence.
		foldBindingAssertionRecoveryAdvisory(&runView.Run, postStages, recentAudit, nextActions)
		foldFanInVerifyPassAdvisory(&runView.Run, postStages, recentAudit, nextActions)
		// E68.43 (#3321): the same display-only acceptance-preview fold
		// getRunStatus applies, off the SAME recentAudit slice, so the
		// post-stage snapshot and the status snapshot cannot diverge on whether
		// the acceptance dispatch's preview precondition was named. The
		// provisioning resolves from the acceptance stage row's declared
		// provisioner exactly as getRunStatus resolves it.
		foldAcceptancePreviewAdvisory(&runView.Run, resolveAcceptanceProvisioning(r.getenv, acceptanceProvisionerOf(postStages)), latestReportedHeadSHA(recentAudit), nextActions)
		runView.finishNextActions(nextActions)
	}

	out := RunStageOutput{
		ExitCode:           exitCode,
		StageState:         stageState,
		Events:             resultEvents,
		Warnings:           warnings,
		DiffSummary:        diffSummary,
		AuditPointer:       auditPointer,
		RunURL:             runURL,
		ResolvedWorkingDir: workingDir,
		StageWaitStatus:    stageWaitStatus,
		Outcome:            summary.Outcome,
		Turns:              summary.Turns,
		TokensUsed:         summary.TokensUsed,
		ElapsedSeconds:     summary.ElapsedSeconds,
		LastEventKind:      summary.LastEventKind,
		FixupNoChanges:     summary.FixupNoChanges,
		Budget:             budgetStatus,
		ReviewActionHint:   reviewHintForDisplay(reviewActionHint),
		NextActions:        nextActions,
	}

	// Return-cancellation signal: if the parent ctx was the reason
	// for exit, surface a clear tool error rather than a 0 / silent
	// success.
	if ctx.Err() != nil {
		return nil, out, fmt.Errorf("fishhawk_run_stage cancelled: %w", ctx.Err())
	}

	return fixupDisplay(out, nextActions != nil && nextActions.FixupWarning != "")
}

// maybeShortCircuitAcceptance calls the pre-spawn acceptance-admission endpoint
// (#1928) for an acceptance stage before a host dispatch records spawn evidence
// or spawns a runner. On a 2xx it returns (res, "", nil) — a short_circuited:false
// result (a non-admissible stage state: already settled, mixed criteria, an
// unconfigured orchestrator) is the NORMAL no-op path and carries NO warning, so
// the caller records+spawns exactly as today; only admission.ShortCircuited == true
// means the caller skips the spawn.
//
// On an admission-call error the outcome depends on the failure class:
//
//   - A 4xx is the backend REJECTING the admission request itself — 401
//     authentication_required, 403 insufficient_scope / cross_run_admission, 422
//     (a non-acceptance stage), and a BODY-DECODED 404 whose error envelope
//     decoded to Code=="stage_not_found" (the registered handler positively
//     evaluated the request and said no such stage). Failing OPEN past one would
//     let the runner spawn (a repository command execution) AFTER the run-subject
//     authorization boundary said no, defeating it. The reconciliation binding
//     condition's fail-open signal is a TRANSPORT error (network / 5xx) ONLY, so
//     these 4xx return a non-nil error and the caller HALTS, spawning nothing.
//   - A ROUTE-ABSENT bare 404 — StatusCode 404 with an EMPTY decoded Code, i.e. a
//     body that never decoded into the OpenAPI error envelope — is transport-class
//     fail-open, NOT a rejection (#1937). An older fishhawkd that predates the
//     admission endpoint (#1928) answers the unregistered route from its stdlib
//     http.ServeMux, whose default http.NotFound writes the plain-text "404 page
//     not found" with no JSON envelope, so doWithStatusUsing leaves apiError.Code
//     empty; the registered handler ALWAYS writes the envelope via writeError, so a
//     genuine stage_not_found 404 decodes to a non-empty Code. That envelope-code
//     discriminator lets a version-skew wedge (the new fishhawk-mcp against an old
//     fishhawkd) fall through to the fail-open path with a skew warning instead of
//     halting every acceptance dispatch, while a positively-evaluated
//     stage_not_found 404 still fails closed. It joins the network / 5xx path
//     below (including its stage-state re-check).
//   - A network / 5xx transport error fails OPEN per the binding condition,
//     returning the fail-open warning — but ONLY after re-checking that the target
//     stage is still host-dispatchable: a mid-walk 500 can leave the acceptance
//     stage in an intermediate non-dispatchable state ('running'), which the
//     pre-admission sibling guard (already run) cannot re-observe. A positively
//     observed non-dispatchable state returns a non-nil error (halt); an
//     unreadable state degrades to the fail-open spawn.
//
// The post-error stage reread below (acceptanceStageState) is an EARLY-HALT
// OPTIMIZATION, not the safety mechanism (#1936, resolving the #1935 deferral).
// The authoritative fence is SERVER-SIDE: the host-dispatch marker CAS is
// serialized against the admission short-circuit walk by a per-stage lock, and
// 'dispatched' is non-admissible to the walk, so even if this client's reread
// observes a stale pending/dispatched state during an in-flight admission it can
// no longer double-drive — the subsequent host-dispatch marker call (which every
// host-spawn verb issues fail-closed before spawning) blocks on that lock and
// then fails closed on the settled stage, spawning nothing. The reread only
// SHRINKS the window in which the client bothers to attempt a spawn at all; it is
// no longer load-bearing for correctness.
func (r *runResolver) maybeShortCircuitAcceptance(ctx context.Context, runID, stageID uuid.UUID) (*AcceptanceAdmissionResult, string, error) {
	res, err := r.api.AcceptanceDispatchAdmission(ctx, stageID)
	if err == nil {
		return res, "", nil
	}
	// 4xx → fail CLOSED: an authorization/validation rejection is not a fail-open
	// condition (#1928 authz concern). apiClient.do returns *apiError with the
	// status for every non-2xx; a network failure is a non-apiError wrapped error
	// (treated as a transport error below).
	//
	// Carve-out (#1937): a ROUTE-ABSENT bare 404 (StatusCode 404 with an EMPTY
	// decoded Code — a body that never decoded into the OpenAPI error envelope) is
	// an older fishhawkd's stdlib-mux plain-text route-absent 404, not a rejection.
	// It falls THROUGH to the transport fail-open path below (with its own skew
	// warning) rather than halting every acceptance dispatch on a version-skew wedge.
	// A body-decoded 404 (Code=="stage_not_found") and every other 4xx keep failing
	// closed here.
	var ae *apiError
	bareRoute404 := errors.As(err, &ae) && ae.StatusCode == http.StatusNotFound && ae.Code == ""
	if errors.As(err, &ae) && ae.StatusCode >= 400 && ae.StatusCode < 500 && !bareRoute404 {
		return nil, "", fmt.Errorf(
			"acceptance-admission rejected the dispatch: %w; not spawning (an authorization/validation rejection is not a fail-open condition)", err)
	}
	// A bare route-absent 404 gets its own fail-open warning naming probable version
	// skew (an older fishhawkd without the admission endpoint) so an operator can
	// tell it apart from a network blip. It shares the transport path's stage-state
	// re-check below and then returns this warning instead of the generic one.
	skewWarn := ""
	if bareRoute404 {
		skewWarn = fmt.Sprintf(
			"acceptance-admission endpoint not found (bare 404 with no error envelope): the backend may predate the admission endpoint (version skew); proceeding to spawn as usual (fail-open). (%v)", err)
	}
	// Network / 5xx → fail OPEN, but first re-check the target stage. A mid-walk
	// 500 (TryShortCircuitAcceptance failing between the sequential transitions its
	// short-circuit performs) can leave the acceptance stage at 'running'; nothing
	// else re-checks the state the failed walk left behind before this fail-open
	// spawn (#1928 untested-error-path concern). A positively observed
	// non-dispatchable state halts; a fetch error can't PROVE a wedge, so it
	// degrades to the fail-open spawn — the re-check only ever ADDS a halt on an
	// observed bad state, never a new hard gate on a secondary read blip.
	if state, ok := r.acceptanceStageState(ctx, runID, stageID); ok && state != "pending" && state != "dispatched" {
		return nil, "", fmt.Errorf(
			"acceptance-admission failed (%v) and left stage %s in state %q (no longer pending/dispatched); not spawning to avoid double-driving a partially-settled acceptance stage", err, stageID, state)
	}
	if skewWarn != "" {
		return nil, skewWarn, nil
	}
	return nil, fmt.Sprintf(
		"acceptance-admission pre-check failed (%v); proceeding to spawn as usual (fail-open).", err), nil
}

// acceptanceStageState re-reads the target stage's current state via a bounded
// stage-list fetch, returning (state, true) when the stage is found and
// ("", false) on a fetch error or an absent stage. It backs maybeShortCircuit-
// Acceptance's fail-open re-check (#1928): a mid-walk admission 500 can leave the
// stage in a non-dispatchable intermediate state, and this is how the fail-open
// path observes that before spawning.
//
// This is an EARLY-HALT optimization, NOT the double-drive safety mechanism
// (#1936): the authoritative fence is server-side (the host-dispatch marker CAS
// serialized against the admission walk by a per-stage lock, plus 'dispatched'
// being non-admissible to the walk). Even a stale reread here can no longer
// double-drive, because the subsequent fail-closed marker call blocks on that
// lock and then 409s on the settled stage. See maybeShortCircuitAcceptance.
func (r *runResolver) acceptanceStageState(ctx context.Context, runID, stageID uuid.UUID) (string, bool) {
	fetchCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	stages, err := r.api.ListRunStages(fetchCtx, runID)
	if err != nil {
		return "", false
	}
	for _, s := range stages {
		if s.ID == stageID.String() {
			return s.State, true
		}
	}
	return "", false
}

// shortCircuitLabel renders a human label for a fired admission short-circuit:
// the basis when present (the two verdict-recording predicates), else the kind
// (the out-of-scope skip records a marker, not a basis).
func shortCircuitLabel(res *AcceptanceAdmissionResult) string {
	if res.Basis != "" {
		return res.Basis
	}
	return res.Kind
}

// acceptanceShortCircuitWarning renders the operator-facing warning shared by
// all three host-dispatch verbs (fishhawk_dispatch_stage / fishhawk_run_stage /
// fishhawk_drive_run) for a fired acceptance-admission short-circuit. It derives
// the wording from what the orchestrator actually recorded rather than
// hardcoding an outcome (#2458): a basis-bearing hit (res.Basis != "" — the two
// verdict-recording predicates, empty-criteria and all-skip-with-basis) names
// the recorded verdict via the package-mirrored acceptanceVerdictNotValidated
// constant (#2347) and states that zero criteria were verified; the out-of-scope
// hit (res.Basis == "") records an auditCategoryAcceptanceSkippedOutOfScope
// MARKER and no verdict at all, so it names the marker instead of a verdict —
// rendering not_validated there would swap one inaccuracy for another. Neither
// branch contains the word "passed": no short-circuit path ever records a passed
// verdict. noSpawnEvidence appends the dispatch verb's "no spawn evidence
// recorded" clause (run_stage/drive_run never record spawn evidence in the first
// place, so they pass false).
func acceptanceShortCircuitWarning(res *AcceptanceAdmissionResult, noSpawnEvidence bool) string {
	var msg string
	if res.Basis != "" {
		msg = fmt.Sprintf(
			"acceptance stage short-circuited server-side to a %s verdict (%s) with no runner spawn and no preview — ZERO acceptance criteria were verified; the run is merge-eligible but this is NOT a validated pass: acknowledge that in your merge verdict (#2347)",
			acceptanceVerdictNotValidated, shortCircuitLabel(res))
	} else {
		msg = fmt.Sprintf(
			"acceptance stage short-circuited server-side (%s) with no runner spawn and no preview — the approved plan declared verification.out_of_scope with zero acceptance_criteria, so an %s marker was recorded and NO verdict; ZERO acceptance criteria were verified",
			shortCircuitLabel(res), auditCategoryAcceptanceSkippedOutOfScope)
	}
	if noSpawnEvidence {
		msg += "; no spawn evidence recorded"
	}
	return msg + "."
}

// queueRunStageForSlot is fishhawk_run_stage's queued arm (#3969 / ADR-094
// D1): the marker answered 409 concurrency_slot_queued, so NO runner is
// spawned and the blocking spawnRunnerStage is never reached. It starts this
// process's slot waiter (or finds the one already running) and returns early
// with outcome awaiting_concurrency_slot, the queue block and a
// fishhawk_await_stage next step.
//
// The waiter spawns DETACHED through dispatchSpawnDetached, captured here
// synchronously: the blocking spawnRunnerStage is bound to this call's
// context and progress token, neither of which outlives the return. prepare
// runs AT ADMISSION (ADR-087): it re-resolves the runner binary, re-composes
// the argv and rebuilds the env with the token current at that moment, so a
// binary or token change while queued is picked up. prepare also takes the
// ADMITTING response's base_branch through markerSpawnArgv (#5299), so a
// dependent decomposition child queued here spawns against the parent's
// consolidated branch the server named at admission. The acceptance pre-marker
// gates ran at queue time and are not re-run, matching fishhawk_dispatch_stage.
func (r *runResolver) queueRunStageForSlot(in RunStageInput, resolvedStage Stage, runUUID, stageUUID uuid.UUID, repo, baseBranch string, pushAndOpenPR bool, forgeTarget runForgeTarget, q *concurrencySlotQueuedError, warnings []string) (*mcp.CallToolResult, RunStageOutput, error) {
	stageID := stageUUID.String()
	prepare := func(admit *HostDispatchResult) (slotSpawnInputs, error) {
		binary, err := r.resolveRunnerBinary(in.RunnerBinary)
		if err != nil {
			return slotSpawnInputs{}, err
		}
		argv, err := r.composeStageRunnerArgv(in, resolvedStage, repo, baseBranch, pushAndOpenPR, forgeTarget)
		if err != nil {
			return slotSpawnInputs{}, err
		}
		// The waiter has no output channel, so the override warning is dropped;
		// the runner log's child_base_established line is the trace.
		argv, _ = markerSpawnArgv(argv, admit)
		return slotSpawnInputs{binary: binary, argv: argv, env: append(os.Environ(), "FISHHAWK_API_TOKEN="+r.api.token)}, nil
	}
	report := func(admit *HostDispatchResult) detachedFailureReporter {
		return r.api.failureReporter(runUUID, stageUUID, admit)
	}
	spec := newQueuedSlotSpec(runUUID, stageUUID, q, r.api, prepare, dispatchSpawnDetached, report, r.stageStateProbe(runUUID, stageID))
	slot, queuedWarning := startQueuedSlotWaiter(q, spec, "fishhawk_run_stage")
	warnings = append(warnings, queuedWarning)
	return r.runStageQueuedOutput(in, runUUID, stageUUID, slot, warnings)
}

// promptRefusedForAttempt reports whether the runner ended because the backend
// did not know which attempt it belongs to: an older runner, or this process
// gave it no number.
func promptRefusedForAttempt(events []RunnerEvent) bool {
	for _, ev := range events {
		p, _ := ev.Payload.(map[string]any)
		detail, _ := p["detail"].(string)
		if p["event"] == "runner_failed" && p["reason"] == "fetch_prompt" && strings.Contains(detail, stageAttemptRequiredCode) {
			return true
		}
	}
	return false
}

// runStageQueuedOutput is the awaiting_concurrency_slot return shared by the
// queued arm and the live-waiter arm (#3969): one best-effort stage read for
// the stage's state and wait status, slot as concurrency_slot, and the
// fishhawk_await_stage next step.
func (r *runResolver) runStageQueuedOutput(in RunStageInput, runUUID, stageUUID uuid.UUID, slot *StageConcurrency, warnings []string) (*mcp.CallToolResult, RunStageOutput, error) {
	stageID := stageUUID.String()
	// One best-effort stage fetch for the queued stage's state and wait status.
	stageState := ""
	var stageWaitStatus *StageWaitStatus
	if fetchErr := func() error {
		fetchCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		stages, ferr := r.api.ListRunStages(fetchCtx, runUUID)
		if ferr != nil {
			return ferr
		}
		for _, s := range stages {
			if s.ID == stageID {
				stageState = s.State
			}
		}
		// The run row is not in hand here, so the predicted-runtime input is 0
		// (the elapsed-based branch, as postDispatchStageWaitStatus).
		stageWaitStatus = stageWaitStatusFor(stages, in.Stage, "", 0, time.Now().UTC())
		if stageWaitStatus == nil {
			return fmt.Errorf("stage %s not found in run %s stage list", stageID, runUUID)
		}
		return nil
	}(); fetchErr != nil {
		warnings = append(warnings,
			fmt.Sprintf("post-queue stage fetch failed (stage_wait_status omitted): %v", fetchErr))
	}
	return nil, RunStageOutput{
		StageState:         stageState,
		Events:             []RunnerEvent{},
		Warnings:           warnings,
		RunURL:             r.api.baseURL + "/runs/" + runUUID.String(),
		ResolvedWorkingDir: in.WorkingDir,
		StageWaitStatus:    stageWaitStatus,
		Outcome:            concurrencyStatusAwaitingSlot,
		ConcurrencySlot:    slot,
		NextStep:           queuedAwaitStageNextStep(runUUID.String(), stageID, in.Stage),
	}, nil
}

// resolveRunnerBinary resolves the fishhawk-runner binary path shared by every
// runner-spawning tool. Resolution order on stdio: explicit input >
// FISHHAWK_RUNNER_BIN env > os.Executable sibling dir > PATH > a clean
// remediation error. Over the HTTP transport a supplied input is REFUSED
// runner_binary_not_allowed_over_http (E66.64 / #4476) and the daemon resolves
// from its own env / sibling / PATH only. That refusal is the chokepoint behind
// each handler's early refuseHTTPRunnerBinary guard, so a future spawning tool
// that forgets the guard still cannot spawn a caller-chosen binary. The
// runStageExecutable / runStageLookPath test seams keep the sibling/PATH rungs
// injectable.
func (r *runResolver) resolveRunnerBinary(input string) (string, error) {
	if err := r.refuseHTTPRunnerBinary(input); err != nil {
		return "", err
	}
	binary := input
	if binary == "" {
		if env := r.getenv("FISHHAWK_RUNNER_BIN"); env != "" {
			binary = env
		}
	}
	if binary == "" {
		if exe, exeErr := runStageExecutable(); exeErr == nil {
			sibling := filepath.Join(filepath.Dir(exe), "fishhawk-runner")
			if _, statErr := os.Stat(sibling); statErr == nil {
				binary = sibling
			}
		}
	}
	if binary == "" {
		resolved, lerr := runStageLookPath("fishhawk-runner")
		if lerr != nil {
			if r.httpTransport {
				// Over HTTP the caller cannot supply runner_binary, so the remedy
				// names only the serving daemon's own configuration.
				return "", errors.New(
					"fishhawk-runner not on PATH; the serving daemon could not resolve its runner — " +
						"the operator sets FISHHAWK_RUNNER_BIN in the serving daemon's environment, or co-locates fishhawk-runner beside the serving binary")
			}
			return "", errors.New(
				"fishhawk-runner not on PATH; this tool requires local MCP execution — " +
					"pass runner_binary, set FISHHAWK_RUNNER_BIN, or co-locate fishhawk-runner with fishhawk-mcp")
		}
		binary = resolved
	}
	return binary, nil
}

// runForgeTarget is a run's resolved forge target (E45.46 / #3463): the forge
// id, the GitLab instance root (gitlab only), and the run row's repo slug (the
// gitlab default for an omitted github_repo). DefaultBranch and
// DefaultBranchUnresolvedReason (#4758) are copied from the SAME single-run
// read: the run's forge default branch, or the reason it could not be
// resolved; resolveSpawnBaseBranch derives an omitted base_branch from them.
type runForgeTarget struct {
	Forge                         string
	GitLabBaseURL                 string
	Repo                          string
	DefaultBranch                 string
	DefaultBranchUnresolvedReason string
}

// argv renders the target's runner flags: `--forge gitlab --gitlab-base-url
// <url>` for a gitlab target, nothing for github. Both composeRunnerArgv and
// the inline child argv in run_children.go append it so the two producers
// cannot drift.
func (t runForgeTarget) argv() []string {
	if t.Forge != startRunForgeGitLab {
		return nil
	}
	return []string{"--forge", startRunForgeGitLab, "--gitlab-base-url", t.GitLabBaseURL}
}

// baseBranchNotReported is the refusal reason when the single-run read carried
// NEITHER default_branch NOR default_branch_unresolved_reason (a pre-#4660
// fishhawkd). MCP-local; outside defaultbranch's closed set.
const baseBranchNotReported = "not_reported"

// resolveSpawnBaseBranch is the ONE base-branch derivation for every
// runner-spawn producer (#4758): an explicit base_branch wins; otherwise the
// run's forge default_branch from the SAME single-run read; otherwise a
// refusal naming the reason. It never guesses a branch.
func (t runForgeTarget) resolveSpawnBaseBranch(runID uuid.UUID, explicit string) (string, error) {
	if explicit != "" {
		return explicit, nil
	}
	if t.DefaultBranch != "" {
		return t.DefaultBranch, nil
	}
	reason := t.DefaultBranchUnresolvedReason
	if reason == "" {
		reason = baseBranchNotReported
	}
	return "", fmt.Errorf("base_branch_unresolved: run %s has no resolvable default branch (default_branch_unresolved_reason: %s) and base_branch was omitted; NOT spawning. Pass base_branch explicitly, or fix the cause the reason names", runID, reason)
}

// markerSpawnArgv applies the host-dispatch marker's base_branch to a composed
// runner argv (#5299). The server is the authority on a DEPENDENT
// decomposition child's base (#2363): for a child whose depends_on is
// non-empty the marker admits with the parent's consolidated branch, or
// refuses wave_not_integrated / dependency_not_satisfied before any spawn.
// fishhawk_run_children already honours it; this is the same rule for the
// single-run host-spawn verbs (fishhawk_dispatch_stage, fishhawk_run_stage,
// fishhawk_drive_run), on both their immediate arm and the slot waiter's
// admitting response.
//
// A nil response or an empty base_branch means "keep the base you composed":
// a run that is not a dependent child (or whose parent plan did not resolve,
// or a pre-#2363 backend) gets its argv back unchanged. Otherwise the result
// is a COPY of argv with the value after --base-branch and, on an implement
// argv, after --check-base-ref set to the marker's branch; the input is never
// mutated. The second return is an operator warning when the composed
// --base-branch differed, and "" when it already matched.
func markerSpawnArgv(argv []string, hdr *HostDispatchResult) ([]string, string) {
	if hdr == nil || hdr.BaseBranch == "" {
		return argv, ""
	}
	composed := ""
	for i := 0; i+1 < len(argv); i++ {
		if argv[i] == "--base-branch" {
			composed = argv[i+1]
			break
		}
	}
	if composed == hdr.BaseBranch {
		return argv, ""
	}
	out := make([]string, len(argv))
	copy(out, argv)
	for i := 0; i+1 < len(out); i++ {
		if out[i] == "--base-branch" || out[i] == "--check-base-ref" {
			out[i+1] = hdr.BaseBranch
			i++
		}
	}
	return out, fmt.Sprintf(
		"base branch overridden by the host-dispatch marker: this run is a DEPENDENT decomposition child, and the server named its parent's consolidated branch %q as the base (#2363, #5299), so the runner spawns against %q instead of the composed base %q. fishhawk_run_children is the fan-out verb for decomposition children.",
		hdr.BaseBranch, hdr.BaseBranch, composed)
}

// resolveRunForgeTarget is the ONLY forge-target derivation for every
// runner-spawn producer — run_stage, dispatch_stage, drive_run and
// run_children all call it and nothing else derives a forge (E45.46 / #3463).
// It performs exactly ONE single-run `GET /v0/runs/{id}` via r.api.GetRun —
// NEVER a list-shaped read (`GET /v0/runs`, fetchRunDriveView's list
// siblings, or the parent's plan_decomposed payload) — because the backend
// populates forge_base_url ONLY on the single-run route (handleGetRun), and a
// list read would make a correctly configured gitlab run hit the empty-base-URL
// refusal below spuriously. drive_run calls it once per invocation BEFORE its
// loop rather than reading view.Run inside the loop, even though that view is
// the same route: one derivation path, one helper. The same read now also
// carries the run's base branch (#4758): default_branch and
// default_branch_unresolved_reason are copied onto the target on both forge
// arms, with no extra round-trip, for resolveSpawnBaseBranch.
//
// Rules, each fail-closed (a gitlab run spawned as github would push to
// api.github.com, so no guess is safe):
//
//   - a read error is a REFUSAL — no github default, no warning-and-proceed;
//   - Forge == "" (an older backend that omits the field) → github, the only
//     mixed-version degrade, because a pre-#3463 backend can only have minted
//     github runs on this path;
//   - Forge == gitlab with an empty ForgeBaseURL → REFUSAL naming BOTH remedies
//     (set FISHHAWKD_GITLAB_BASE_URL on fishhawkd, or re-register the
//     installation with --forge-base-url);
//   - any other Forge → REFUSAL naming the value.
func (r *runResolver) resolveRunForgeTarget(ctx context.Context, runUUID uuid.UUID) (runForgeTarget, error) {
	got, err := r.api.GetRun(ctx, runUUID)
	if err != nil {
		return runForgeTarget{}, fmt.Errorf(
			"could not read run %s to resolve its forge; not spawning (a gitlab run spawned as github would target api.github.com): %w", runUUID, err)
	}
	switch got.Forge {
	case "", startRunForgeGitHub:
		return runForgeTarget{
			Forge: startRunForgeGitHub, Repo: got.Repo,
			DefaultBranch: got.DefaultBranch, DefaultBranchUnresolvedReason: got.DefaultBranchUnresolvedReason,
		}, nil
	case startRunForgeGitLab:
		if got.ForgeBaseURL == "" {
			return runForgeTarget{}, fmt.Errorf(
				"run %s is a gitlab run but carries no forge_base_url; not spawning (the runner needs the GitLab instance root to push and open the merge request). Set FISHHAWKD_GITLAB_BASE_URL on fishhawkd, or re-register the installation with `fishhawkd installation register --provider gitlab ... --forge-base-url <instance root>`", runUUID)
		}
		return runForgeTarget{
			Forge: startRunForgeGitLab, GitLabBaseURL: got.ForgeBaseURL, Repo: got.Repo,
			DefaultBranch: got.DefaultBranch, DefaultBranchUnresolvedReason: got.DefaultBranchUnresolvedReason,
		}, nil
	default:
		return runForgeTarget{}, fmt.Errorf(
			"run %s carries unknown forge %q; not spawning (this fishhawk-mcp knows github and gitlab — rebuild it against the backend that minted the run)", runUUID, got.Forge)
	}
}

// composeRunnerArgv builds the fishhawk-runner argv shared by the synchronous
// fishhawk_run_stage handler and the detached fishhawk_dispatch_stage verb
// (#1232). Extracting it makes the two paths compose BYTE-IDENTICAL argv: the
// dispatch verb assembles a RunStageInput from its own input and calls this so
// the only difference between the two surfaces is blocking-vs-detached spawn,
// never the runner arguments. Mirrors cli/cmd/fishhawk/runner.go::runRunnerStart
// — keep in sync.
//
// baseBranch and repo are passed already-resolved (the caller derives
// baseBranch via runForgeTarget.resolveSpawnBaseBranch, #4758, and resolves
// repo from input/origin); pushAndOpenPR is
// the caller's resolved *bool default. workingDir is NOT defaulted here: both
// callers resolve it transport-conditionally via resolveWorkingDir (#2479) and
// set in.WorkingDir to the resulting ABSOLUTE path before calling this, so the
// composer uses in.WorkingDir verbatim and never falls back to ".".
//
// target is the run's forge target from resolveRunForgeTarget (E45.46 /
// #3463): a gitlab target appends `--forge gitlab --gitlab-base-url <url>`
// right after `--github-repo` (the runner reuses --github-repo as the GitLab
// project slug); a github target appends NOTHING, so the github argv is
// byte-identical to its pre-#3463 shape.
func (r *runResolver) composeRunnerArgv(in RunStageInput, resolvedStageID, repo, baseBranch string, pushAndOpenPR bool, target runForgeTarget) []string {
	argv := []string{
		"--run-id", in.RunID,
		"--backend-url", r.api.baseURL,
		"--workflow", in.Workflow,
		"--stage", in.Stage,
		stageIDArgFlag, resolvedStageID,
		"--working-dir", in.WorkingDir,
		"--fetch-prompt",
		"--upload-trace",
	}
	if in.Stage == "plan" {
		// Run/stage-keyed plan handoff (#4067): the SAME prompt.PlanArtifactPath
		// the backend renders into the plan-stage prompt, so the spawned
		// --plan-out and the path the agent is told to write cannot drift. The
		// legacy fixed path survives only for an (unreachable today) empty stage
		// id; the runner itself rewrites a legacy --plan-out to the keyed path.
		planOut := prompt.LegacyPlanArtifactPath
		if resolvedStageID != "" {
			planOut = prompt.PlanArtifactPath(in.RunID, resolvedStageID)
		}
		argv = append(argv, "--plan-out", planOut)
	}
	if repo != "" {
		argv = append(argv, "--github-repo", repo)
	}
	argv = append(argv, target.argv()...)
	argv = append(argv, "--base-branch", baseBranch)
	// Only implement stages produce a diff to enforce. Passing
	// --check-base-ref makes the runner run computeAndEmitDiff, which
	// emits the git_diff event the backend needs to re-evaluate policy
	// (policy_evaluated) and run implement-review (#561/#585). Plan and
	// review stages legitimately produce no diff, so they omit it.
	// Mirrors the runner's own gate (computeAndEmitDiff runs iff
	// cfg.checkBaseRef != "").
	if in.Stage == "implement" {
		argv = append(argv, "--check-base-ref", baseBranch)
	}
	if !pushAndOpenPR {
		argv = append(argv, "--no-pr")
	}
	return argv
}

// The closed set of coding-agent providers a local host spawn may name. The
// values mirror fishhawk-runner's selectInvoker (runner/cmd/fishhawk-runner/
// agentselect.go) and `fishhawk runner start`'s hand mirror (cli/cmd/fishhawk/
// runner.go): the backend, runner and CLI modules share no dependency, so adding
// a provider means updating all three, and a missed mirror refuses loudly here
// rather than picking the wrong provider.
const (
	runnerAgentClaudeCode  = "claude-code"
	runnerAgentCodex       = "codex"
	runnerAgentAntigravity = "antigravity"
	// runnerAgentClaudeCodeAlias is the id adapterForImplementAgent already
	// treats as the Claude adapter, so it spawns as claude-code and the
	// allow-list key and the spawned adapter agree.
	runnerAgentClaudeCodeAlias = "claudecode"
	// stageExecutorKindAgent is the StageExecutor.Kind of an agent-run stage.
	stageExecutorKindAgent = "agent"
)

// stageRunnerAgent derives a stage's `--agent` value from its row's executor,
// which CreateStagesFromSpec snapshots from the reuse-resolved cached workflow
// (#5095). A non-agent kind or an empty ref returns "": no flag, so the runner
// keeps its default. An empty ref on an agent stage is the legacy default-spawn
// residual, a row that never declared a provider. claude-code, codex, and
// antigravity return themselves and the claudecode alias returns claude-code.
// Anything else is an unsupported_executor_agent refusal, because the runner
// would otherwise fail the stage only after a marker and a spawn had already
// been committed.
//
// The refusal's remedy deliberately does not ask anyone to edit the run's stored
// workflow, which is immutable: correct the source for future runs, or use the
// direct runner override this verb leaves untouched.
func stageRunnerAgent(runID, stageID string, ex StageExecutor) (string, error) {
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
			"unsupported_executor_agent: run %s stage %s declares executor agent %q; supported providers are %s, %s, and %s; NOT spawning. Correct executor.agent in the workflow source and start a new run (a run keeps the workflow it was admitted with), or invoke fishhawk-runner directly with --agent to run this stage under a supported provider",
			runID, stageID, ref, runnerAgentClaudeCode, runnerAgentCodex, runnerAgentAntigravity)
	}
}

// runnerAgentArgv renders a resolved agent as runner flags: `--agent <agent>`,
// or nothing for the empty value (the runner default). Shaped like
// runForgeTarget.argv so composeStageRunnerArgv and the inline child argv in
// run_children.go render it identically.
func runnerAgentArgv(agent string) []string {
	if agent == "" {
		return nil
	}
	return []string{"--agent", agent}
}

// composeStageRunnerArgv is composeRunnerArgv plus the stage's executor agent:
// it refuses an unsupported agent or appends `--agent`, so one call cannot return
// argv without the check. composeRunnerArgv itself stays unchanged.
func (r *runResolver) composeStageRunnerArgv(in RunStageInput, stage Stage, repo, baseBranch string, pushAndOpenPR bool, target runForgeTarget) ([]string, error) {
	agent, err := stageRunnerAgent(in.RunID, stage.ID, stage.Executor)
	if err != nil {
		return nil, err
	}
	return append(r.composeRunnerArgv(in, stage.ID, repo, baseBranch, pushAndOpenPR, target), runnerAgentArgv(agent)...), nil
}

// spawnRunnerStageDetached spawns fishhawk-runner DETACHED for the non-blocking
// fishhawk_dispatch_stage verb (#1232): it starts the subprocess and returns
// immediately rather than blocking to terminal like spawnRunnerStage. The
// runner is meant to outlive the tool call so a single MCP session can poll the
// (run_id, stage_id) handle to terminal AND decide a mid-stage scope amendment
// in-band between polls (ADR-037 poll-to-terminal half; the #1189 timeout).
//
// Three properties are load-bearing and differ deliberately from
// spawnRunnerStage:
//
//   - Own process group (runStageSetProcessGroup / Setpgid): a SIGINT/SIGTERM
//     delivered to the MCP server's foreground process group is NOT forwarded
//     to the detached runner. There is NO SIGTERM→grace→SIGKILL watcher —
//     detachment is the point; the runner is reaped by its own SLA ticker or
//     the operator.
//   - Output → a per-invocation LOG FILE under os.TempDir(), never a pipe. An
//     os.Pipe whose reader is never drained fills its fixed kernel buffer and
//     blocks the writer once full (the #446 reason spawnRunnerStage reads its
//     pipe to EOF in a goroutine); the detached path has no such reader, so it
//     must redirect to a file. The runner ships its trace via --upload-trace
//     and its state to the backend, so the local log is a diagnostic only.
//   - A detached reaper goroutine collects the child's exit so it never becomes
//     a zombie while the tool returns (os/exec Cmd.Wait releases the Cmd's
//     resources). On a NON-ZERO exit that carries an *exec.ExitError — the
//     runner died before reporting a terminal stage state — the reaper parses
//     the runner's failure reason from logPath and reports it to the backend
//     via `report` so the stage transitions to failed/category-C with an audit
//     entry instead of sitting 'dispatched' forever (#1747). That report is
//     retried with bounded backoff before falling back to the stderr diagnostic
//     and dispatch watchdog, so a transient failure of the POST itself does not
//     re-open the stuck-'dispatched' window (#1763). A zero exit is a no-op: the
//     runner reported its own outcome via trace/backend.
//
// report is the backend reporter the reaper calls on a non-zero exit; nil
// disables reporting (the runner's dispatch watchdog remains the backstop).
// probe reads this stage's state so the reaper can convert a zero-exit STRAND
// (the runner exited 0 having settled nothing, #2630) into a category-C failure
// retry_stage can recover; nil keeps the pre-#2630 zero-exit no-op.
//
// Returns the log path (always set when spawn succeeded) and any spawn error.
func spawnRunnerStageDetached(binary string, argv, env []string, runID, stageID string, report detachedFailureReporter, probe detachedStageStateProbe) (string, error) {
	cmd := runStageCommand(binary, argv...)
	cmd.Env = env

	// Own process group so a signal to the MCP server's group is not
	// forwarded to the detached runner (see the doc comment).
	runStageSetProcessGroup(cmd)

	logPath := filepath.Join(os.TempDir(),
		fmt.Sprintf("fishhawk-runner-%s-%s-%d.log", runID, stageID, time.Now().UnixNano()))
	// 0o600 (owner-only): the runner's raw stdout/stderr can carry repo content
	// and is NOT redacted on this stream (only the trace-bundle variant is), so a
	// world-readable file under a shared /tmp would let other local users read an
	// unredacted diagnostic. No token is written (FISHHAWK_API_TOKEN rides in env).
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return "", fmt.Errorf("open detached runner log %s: %w", logPath, err)
	}
	cmd.Stdout = logFile
	cmd.Stderr = logFile

	// Start THROUGH the detached-runner registry (#2545): the tombstone check,
	// the fork and the registration all happen under one hold of the registry
	// mutex, so a cancel can never race past a started-but-unregistered child.
	// A cancel that already landed refuses the spawn outright —
	// errRunCancelledBeforeSpawn, returned verbatim so dispatch_stage /
	// drive_run surface it instead of orphaning a runner for a dead run.
	h, err := detachedRunners.startAndRegister(cmd, runID, stageID)
	if err != nil {
		_ = logFile.Close()
		// No child was forked, so nothing will ever write to this file and the
		// refusal returns an empty logPath, so nothing will ever read it either.
		// Leaving it would litter TempDir with one zero-length orphan per
		// refused re-dispatch of a cancelled run — unbounded over time. Remove
		// it best-effort: a failure here is not worth failing the refusal over,
		// which already carries the actionable reason.
		_ = os.Remove(logPath)
		return "", err
	}
	// The child inherited its own fd for the log at fork; the parent's
	// handle can close so the long-lived MCP server doesn't leak an fd
	// per dispatch.
	_ = logFile.Close()

	// Detached reaper: collect the exit so the child never zombies while
	// the tool call returns. No ctx watch — the runner outlives the call. On a
	// non-zero exit that predates a terminal stage report, parse the runner's
	// failure and report it so the stage doesn't stay stuck 'dispatched' (#1747).
	// Deregistering is DEFERRED so it also runs on the reaper's early returns.
	go func() {
		defer detachedRunners.deregister(h)
		reapDetachedRunner(cmd, logPath, runID, stageID, report, probe)
	}()

	return logPath, nil
}

// detachedFailureReporter reports a spawn-phase non-zero runner exit to the
// backend (#1747). spawnRunnerStageDetached's reaper calls it after cmd.Wait
// returns an *exec.ExitError with the parsed reason/detail, the child's exit
// code, and a category the caller fixes to "C" (the retryable infrastructure
// class). The reaper retries this call with bounded backoff (reapReportBackoff)
// before falling back to the stderr diagnostic + dispatch watchdog (#1763). nil
// disables reporting.
type detachedFailureReporter func(ctx context.Context, category, reason, detail string, exitCode int) error

// detachedStageStateProbe reads THIS stage's current state from the backend so
// the reaper can tell a healthy zero exit (the runner settled the stage) from a
// zero-exit STRAND (the runner exited 0 having settled nothing, #2630). It
// returns the stage state as its wire string (matching Stage.State) and any read
// error. A nil probe keeps the reaper's pre-#2630 zero-exit no-op.
type detachedStageStateProbe func(ctx context.Context) (state string, err error)

// reapStrandAllowList is the POSITIVE set of stage states the zero-exit reaper
// treats as a strand (#2630). It is DELIBERATELY an allow-list, not
// !stageStateIsTerminal(state): awaiting_scope_decision (a scope-completeness
// park), awaiting_input (a clarification park), awaiting_children (a decomposed
// parent), awaiting_approval (a gate), and awaiting_host_dispatch (a child
// awaiting host dispatch) are all NON-terminal states a runner LEGITIMATELY
// exits 0 into, and reaping any of them would destroy a live park — the exact
// class reap_failure.go already refuses server-side for awaiting_children. Only
// 'dispatched' and 'running' mean the runner exited without settling the stage.
// A future state a runner exits 0 into is ignored by this allow-list (fail open,
// no report) rather than reaped — the safe direction. Keys are the canonical
// run.StageState wire strings (backend/internal/run/run.go); this package models
// Stage.State as a plain string, so they are compared as literals.
var reapStrandAllowList = map[string]bool{
	"dispatched": true,
	"running":    true,
}

// stageStateProbe builds the production detachedStageStateProbe wired at the two
// detached spawn call sites (dispatch_stage.go, drive_run.go), off the same r.api
// the report closure captures. It reads the (run, stage) pair's current state via
// ListRunStages, matching the stage by id. Any list error propagates so the
// reaper fails OPEN (an unreadable state is not proof of a strand), and a stage
// missing from the list — a genuine anomaly — is surfaced as an error for the
// same fail-open reason rather than silently treated as settled. A bounded
// per-probe timeout keeps a hung backend from wedging the detached reaper.
func (r *runResolver) stageStateProbe(runUUID uuid.UUID, stageID string) detachedStageStateProbe {
	return func(ctx context.Context) (string, error) {
		probeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		stages, err := r.api.ListRunStages(probeCtx, runUUID)
		if err != nil {
			return "", err
		}
		for _, st := range stages {
			if st.ID == stageID {
				return st.State, nil
			}
		}
		return "", fmt.Errorf("stage %s not found in run %s stage list", stageID, runUUID)
	}
}

// reapProbeBackoff is the zero-exit settle window (#2630): the between-probe
// sleep schedule the reaper uses to absorb the exit race. A healthy runner exits
// within milliseconds of the backend committing its terminal transition, so an
// immediate single probe could observe a still-'running' stage whose transition
// has not yet been read back and false-strand it. The reaper re-probes on this
// schedule and reports ONLY when the state is STILL in the allow-list at the end.
// Like reapReportBackoff it is a package var so tests inject a fast (zero-
// duration) schedule; the reaper tests run serially (no t.Parallel), so the
// override is race-free.
var reapProbeBackoff = []time.Duration{500 * time.Millisecond, 1 * time.Second, 2 * time.Second}

// reapReportBackoff is the between-attempt sleep schedule for the reaper's
// reap-failure POST (#1763). Its length is the number of RETRIES after the first
// attempt, so total attempts = len(reapReportBackoff)+1 (default: 4). It exists
// both as a bounded rollout knob — kept small so a truly-down backend cannot pin
// the per-dispatch detached goroutine for long (~1s+3s+8s ≈ 12s worst case) —
// and as a test seam: retry tests override it to zero durations so the loop runs
// without real sleeps. Overriding it is race-free because the reaper tests run
// serially (no t.Parallel).
var reapReportBackoff = []time.Duration{1 * time.Second, 3 * time.Second, 8 * time.Second}

// reapDetachedRunner waits for the detached child and, on a non-zero exit that
// carries an *exec.ExitError, reports the failure to the backend (#1747). The
// reaper ALWAYS reports category "C" for a process-level non-zero exit — the
// retryable infrastructure class the issue targets — regardless of any category
// on the parsed runner_failed line (only the acceptance sites emit one). The
// report itself is retried with bounded backoff (reapReportBackoff, a fresh 30s
// context per attempt) before falling back to the stderr diagnostic + dispatch
// watchdog, so a transient failure of the POST does not re-open the
// stuck-'dispatched' window (#1763). A zero exit, a non-ExitError wait failure
// (no exit code to report), or a nil report is a no-op: the runner reported its
// own outcome, or the dispatch watchdog is the backstop.
//
// On a ZERO exit the reaper no longer trusts the clean exit outright (#2630): a
// runner can exit 0 having settled NOTHING — the #2630 runner re-entered its
// completed PR-open short-circuit, opened no PR, shipped nothing, and left its
// implement stage 'running' forever with no verb short of cancel_run. probe reads
// the stage state and, ONLY when it is STILL in the positive allow-list
// {dispatched, running} after a bounded settle window, the reaper reports a
// category-C strand so the stage lands 'failed' and retry_stage can recover it.
// Fail OPEN on every uncertainty (nil probe, any probe error, a state outside the
// allow-list) — the dispatch watchdog stays the backstop, and the allow-list, not
// !stageStateIsTerminal, is what protects the park/gate states a runner
// legitimately exits 0 into.
func reapDetachedRunner(cmd *exec.Cmd, logPath, runID, stageID string, report detachedFailureReporter, probe detachedStageStateProbe) {
	waitErr := cmd.Wait()
	if waitErr == nil {
		reapZeroExitStrand(runID, stageID, report, probe)
		return
	}
	var exitErr *exec.ExitError
	if !errors.As(waitErr, &exitErr) {
		return
	}
	if report == nil {
		return
	}
	exitCode := exitErr.ExitCode()
	reason, detail := parseDetachedRunnerFailure(logPath)
	if reason == "" {
		// The runner emitted no runner_failed line (it died before any structured
		// report). Synthesize a generic reason so the audit entry still pins what
		// happened.
		reason = fmt.Sprintf("runner exited %d before reporting a terminal state", exitCode)
	}
	reportDetachedFailureWithRetry(runID, stageID, reason, detail, exitCode, report)
}

// reapZeroExitStrand converts a zero-exit STRAND into a category-C failure
// (#2630). It probes the stage state across a bounded settle window
// (reapProbeBackoff) to absorb the exit race — a healthy runner exits within
// milliseconds of the backend committing its terminal transition, so the first
// probe can observe a still-'running' stage whose transition has not yet been
// read back — and reports ONLY when the state is STILL in the reapStrandAllowList
// {dispatched, running} at the END of the window. Fail OPEN on a nil probe, a nil
// report, any probe error, or a state that leaves the allow-list at any point:
// report nothing and leave the dispatch watchdog as the backstop.
func reapZeroExitStrand(runID, stageID string, report detachedFailureReporter, probe detachedStageStateProbe) {
	if probe == nil || report == nil {
		return
	}
	var state string
	for attempt := 0; ; attempt++ {
		st, err := probe(context.Background())
		if err != nil {
			// Fail open: an unreadable state is not proof of a strand.
			return
		}
		state = st
		if !reapStrandAllowList[state] {
			// The stage settled — a terminal state, or a legitimate park/gate the
			// runner exited 0 into. No strand.
			return
		}
		if attempt >= len(reapProbeBackoff) {
			break
		}
		time.Sleep(reapProbeBackoff[attempt])
	}
	// Confirmed strand: the state is STILL {dispatched, running} after the settle
	// window. Report category C (exit code 0, no runner_failed detail) so the stage
	// lands 'failed' and retry_stage becomes available.
	reason := fmt.Sprintf("runner exited 0 without settling the stage (state=%s)", state)
	reportDetachedFailureWithRetry(runID, stageID, reason, "", 0, report)
}

// reportDetachedFailureWithRetry runs the bounded-backoff reap-failure POST loop
// shared by the non-zero-exit path (#1763) and the zero-exit strand check
// (#2630). category is always "C" — the retryable infrastructure class. It
// retries so a transient failure of the POST itself (backend down, network blip,
// 5xx) does not drop the report and leave the stage stuck; the report is
// idempotent on the backend (reap_failure.go's already-terminal branch treats a
// re-report of an already-failed stage as a no-op), so retrying after an
// unobserved response is safe. Each attempt gets a FRESH 30s context; between
// attempts we sleep reapReportBackoff[i]. On exhaustion it surfaces to stderr —
// a detached goroutine has no request logger — and the dispatch watchdog remains
// the eventual backstop.
func reportDetachedFailureWithRetry(runID, stageID, reason, detail string, exitCode int, report detachedFailureReporter) {
	var reportErr error
	for attempt := 0; attempt <= len(reapReportBackoff); attempt++ {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		reportErr = report(ctx, "C", reason, detail, exitCode)
		cancel()
		if reportErr == nil {
			return
		}
		if isStageAttemptRefused(reportErr) {
			fmt.Fprintf(os.Stderr,
				"fishhawk-mcp: detached runner failure report refused (run=%s stage=%s): %v\n", runID, stageID, reportErr)
			return
		}
		if attempt < len(reapReportBackoff) {
			time.Sleep(reapReportBackoff[attempt])
		}
	}
	fmt.Fprintf(os.Stderr,
		"fishhawk-mcp: reap detached runner failure report failed after %d attempts (run=%s stage=%s): %v\n",
		len(reapReportBackoff)+1, runID, stageID, reportErr)
}

// parseDetachedRunnerFailure reads the detached runner's redirected log at
// logPath and returns the reason/detail from the LAST runner_failed JSONL line
// the runner emitted (`{"event":"runner_failed","reason":...,"detail":...}`).
// The runner has fully exited and flushed its redirected stdout/stderr by the
// time cmd.Wait returns, so this read is race-free. Returns ("", "") when the
// log is unreadable or carries no runner_failed line, so the caller synthesizes
// a generic reason.
func parseDetachedRunnerFailure(logPath string) (reason, detail string) {
	f, err := os.Open(logPath)
	if err != nil {
		return "", ""
	}
	defer func() { _ = f.Close() }()
	scanner := bufio.NewScanner(f)
	// Runner JSONL lines can be large (trace events with embedded payloads);
	// bump from the default 64KiB to 1MiB, matching runStageParseEvents.
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var ev struct {
			Event  string `json:"event"`
			Reason string `json:"reason"`
			Detail string `json:"detail"`
		}
		if json.Unmarshal([]byte(line), &ev) != nil {
			continue
		}
		if ev.Event == "runner_failed" {
			// Last runner_failed line wins — the runner's final structured word.
			reason, detail = ev.Reason, ev.Detail
		}
	}
	return reason, detail
}

// spawnRunnerStage is the single source of truth for the process-group
// spawn/parse/kill contract that both fishhawk_run_stage and
// fishhawk_run_children share. It builds the subprocess via runStageCommand
// (the test seam), runs it in its OWN process group, parses each stderr JSONL
// line into a RunnerEvent, watches ctx for cancellation (SIGTERM → grace →
// SIGKILL the whole group), and waits for exit — returning the accumulated
// events, the parser's warnings, the process exit code, and a non-nil error
// ONLY for a non-ExitError wait failure (a spawn failure or a non-zero exit is
// returned as data: exitCode carries it, err is nil).
//
// The process-group + parseDone-before-Wait ordering is load-bearing and
// unchanged from the original inline runStage body (#446): the runner spawns
// descendants (the agent, its tool processes) that inherit our stdout fd, so
// signalling -pgid is the only way to close the pipe and let the bufio scanner
// reach EOF. Calling cmd.Wait() only after the parser drains avoids the
// scanner-vs-Wait race. The grace period is snapshotted at entry so a test's
// t.Cleanup restoring runStageGracePeriod can't race the watcher goroutine.
func spawnRunnerStage(ctx context.Context, binary string, argv []string, env []string, req *mcp.CallToolRequest, progToken any) ([]RunnerEvent, []string, int, error) {
	cmd := runStageCommand(binary, argv...)
	cmd.Env = env

	// Own process group so signals reach the whole tree, not just the direct
	// child (#446) — see the doc comment.
	runStageSetProcessGroup(cmd)

	// Wire stderr to a JSONL parser via TeeReader so events reach the
	// accumulator while the raw stream is also forwarded to the operator's
	// terminal. Stdout carries no structured events when --upload-trace is set
	// (the runner writes all JSONL to stderr / logSink), so forward it directly.
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		return nil, nil, 0, fmt.Errorf("attach stderr: %w", err)
	}
	cmd.Stdout = os.Stdout

	if err := cmd.Start(); err != nil {
		return nil, nil, 0, fmt.Errorf("spawn fishhawk-runner: %w", err)
	}

	// Concurrently: parse stderr into events; watch ctx for cancellation and
	// signal the child. parseDone closes when the parser goroutine drains the
	// pipe to EOF — guaranteeing cmd.Wait is called after the pipe is fully
	// read (#446).
	var (
		events    []RunnerEvent
		warnings  []string
		eventsMu  sync.Mutex
		parseDone = make(chan struct{})
	)
	go func() {
		defer close(parseDone)
		runStageParseEvents(ctx, io.TeeReader(stderrPipe, os.Stderr), &events, &eventsMu, &warnings, req, progToken)
	}()

	grace := runStageGracePeriod
	go func() {
		select {
		case <-parseDone:
			// Normal exit — subprocess closed stderr, scanner drained.
		case <-ctx.Done():
			runStageSignalGroup(cmd, syscall.SIGTERM)
			select {
			case <-parseDone:
				// Subprocess exited within grace; scanner done.
			case <-time.After(grace):
				runStageSignalGroup(cmd, syscall.SIGKILL)
				<-parseDone
			}
		}
	}()

	<-parseDone
	waitErr := cmd.Wait()

	switch {
	case waitErr == nil:
		return events, warnings, 0, nil
	case errors.As(waitErr, new(*exec.ExitError)):
		var exitErr *exec.ExitError
		_ = errors.As(waitErr, &exitErr)
		return events, warnings, exitErr.ExitCode(), nil
	default:
		return events, warnings, 0, fmt.Errorf("runner subprocess: %w", waitErr)
	}
}

// resolveStage resolves the stage to spawn the runner against from (run_id,
// stage type). It lists the run's stages (ListRunStages) and matches on
// Stage.Type:
//
//   - explicitStageID != "": back-compat path. The explicit id must be
//     one of the run's stages of stageType; otherwise it errors. This
//     also enforces #583's belongs-to-run invariant on the explicit
//     path — a fat-fingered or wrong-run UUID no longer spawns.
//   - explicitStageID == "": auto-resolve. Requires exactly one stage
//     of stageType. Zero matches errors naming the available stage
//     types; more than one errors (ambiguous) naming the duplicate ids
//     rather than silently picking one.
//
// It returns the FULL matched Stage so callers that need more than the id can
// read it without a second round-trip: the spawn verbs read its executor
// (#5095) and fishhawk_run_children's pending-vs-in-flight partition reads its
// state (#1237). Uses a bounded context mirroring the post-run stage fetch.
func (r *runResolver) resolveStage(ctx context.Context, runUUID uuid.UUID, stageType, explicitStageID string) (Stage, error) {
	fetchCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	stages, err := r.api.ListRunStages(fetchCtx, runUUID)
	if err != nil {
		return Stage{}, fmt.Errorf("resolve stage_id: list stages for run %s: %w", runUUID, err)
	}

	var matches []Stage
	available := make([]string, 0, len(stages))
	for _, s := range stages {
		available = append(available, s.Type)
		if s.Type == stageType {
			matches = append(matches, s)
		}
	}

	if explicitStageID != "" {
		for _, s := range matches {
			if s.ID == explicitStageID {
				return s, nil
			}
		}
		return Stage{}, fmt.Errorf(
			"stage_id %s does not match a %q stage in run %s; available stage types: %v",
			explicitStageID, stageType, runUUID, available)
	}

	switch len(matches) {
	case 1:
		return matches[0], nil
	case 0:
		return Stage{}, fmt.Errorf(
			"stage type %q not found in run %s; available: %v",
			stageType, runUUID, available)
	default:
		ids := make([]string, len(matches))
		for i, s := range matches {
			ids[i] = s.ID
		}
		return Stage{}, fmt.Errorf(
			"stage type %q is ambiguous in run %s (matched %d stages: %s); pass stage_id explicitly",
			stageType, runUUID, len(matches), strings.Join(ids, ", "))
	}
}

// runStageParseEvents reads JSONL lines from r and appends each
// parsed event to events. When progToken is non-nil and req has a
// session, each event also emits as a progress notification (best-
// effort — a failed notify only adds a warning).
//
// Lines that don't parse as JSON land in warnings rather than
// failing the read; the runner is the authority on its output
// format and a CLI-style "Running plan stage..." print shouldn't
// blow up the tool.
func runStageParseEvents(
	ctx context.Context,
	r io.Reader,
	events *[]RunnerEvent,
	mu *sync.Mutex,
	warnings *[]string,
	req *mcp.CallToolRequest,
	progToken any,
) {
	scanner := bufio.NewScanner(r)
	// JSONL lines from the runner can be large (trace events with
	// embedded payloads). Bump from the default 64KiB to 1MiB.
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	var progress float64
	for scanner.Scan() {
		line := strings.TrimRight(scanner.Text(), "\r\n")
		if line == "" {
			continue
		}
		var payload any
		if perr := json.Unmarshal([]byte(line), &payload); perr != nil {
			mu.Lock()
			*warnings = append(*warnings, fmt.Sprintf("non-JSON runner stderr: %q", line))
			mu.Unlock()
			continue
		}
		mu.Lock()
		*events = append(*events, RunnerEvent{Payload: payload})
		mu.Unlock()
		if progToken != nil && req != nil && req.Session != nil {
			progress++
			_ = req.Session.NotifyProgress(ctx, &mcp.ProgressNotificationParams{
				ProgressToken: progToken,
				Progress:      progress,
				Message:       runStageEventMessage(payload),
			})
		}
	}
	if serr := scanner.Err(); serr != nil && !errors.Is(serr, io.EOF) {
		mu.Lock()
		*warnings = append(*warnings, fmt.Sprintf("scan runner stderr: %v", serr))
		mu.Unlock()
	}
}

// runStageEventMessage extracts a short message from a runner event
// for the progress notification's human-readable summary. Looks for
// a top-level `kind` or `type` field (the runner's event shape uses
// `kind`); falls back to the JSON-encoded payload truncated.
//
// A stage_progress heartbeat (#580) is special-cased: its Message
// carries the coarse counters (turns / tokens-so-far / elapsed /
// last event kind) so the driver can tell a progressing stage from a
// stalled one. This Message is the only per-event field the relay
// populates, so it is where the liveness signal must land.
func runStageEventMessage(payload any) string {
	if m, ok := payload.(map[string]any); ok {
		if ev, _ := m["event"].(string); ev == "stage_progress" {
			// JSON numbers decode as float64; format as integers.
			num := func(k string) float64 {
				f, _ := m[k].(float64)
				return f
			}
			last, _ := m["last_event_kind"].(string)
			return fmt.Sprintf("stage_progress turns=%.0f tokens=%.0f elapsed=%.0fs last=%s",
				num("turns"), num("tokens_so_far"), num("elapsed_seconds"), last)
		}
		// A scope_amendment_pending event (#1035) is the in-band signal that
		// the agent filed a mid-stage scope amendment and is now blocking on
		// its ?wait long-poll for a decision. The generic fallback below
		// would relay only the bare event name, losing the actionable
		// amendment_id + paths, so format them explicitly: the operator,
		// watching this blocked fishhawk_run_stage call's progress, can then
		// decide the request from a second session via
		// fishhawk_decide_scope_amendment while the agent waits. The field
		// names {event, amendment_id, paths} are the literal-JSONL seam this
		// relay shares with the runner emitter (cf. #618).
		if ev, _ := m["event"].(string); ev == "scope_amendment_pending" {
			id, _ := m["amendment_id"].(string)
			var paths []string
			if raw, ok := m["paths"].([]any); ok {
				for _, p := range raw {
					pm, ok := p.(map[string]any)
					if !ok {
						continue
					}
					path, _ := pm["path"].(string)
					if path == "" {
						continue
					}
					op, _ := pm["operation"].(string)
					if op != "" {
						paths = append(paths, path+" ("+op+")")
					} else {
						paths = append(paths, path)
					}
				}
			}
			return fmt.Sprintf("scope_amendment_pending id=%s paths=%s",
				id, strings.Join(paths, ", "))
		}
		// A scope_amendment_undecided event (#2601) is the runner's post-invoke
		// signal that an amendment this stage filed was STILL pending when the
		// agent exited: the operator never answered and the agent's ~15-minute
		// wait-poll window expired UNDECIDED. Surfacing it in-band is what lets
		// an operator watching a blocking fishhawk_run_stage learn the request
		// went unanswered instead of inferring it from a generic verify failure.
		// The recovery it names is QUALIFIED by the #4127 lapse rule: the request
		// is decidable unless the stage succeeded, was cancelled or superseded, or
		// the run succeeded or was cancelled (a failed stage or failed run stays
		// recoverable); once one of those lapses the request (a decide is refused
		// 409 amendment_lapsed) the recovery is fishhawk_resume_run
		// add_scope_files (category B) or fishhawk_retry_stage (category C).
		// The recovery verb for the still-decidable request is category-keyed
		// (#5403): fishhawk_retry_stage refuses every category-B stage (422
		// retry_not_applicable), and this line is emitted at agent exit, BEFORE
		// the committed gate classifies the failure, so it cannot branch on the
		// category — it names both routes conditionally. The runner's failure
		// text (undecidedAmendmentRecovery) is the branching source of truth.
		// The field set {event, amendments:[{amendment_id, paths:[{path,
		// operation}]}]} is the literal-JSONL seam this relay shares with the
		// runner emitter (detectUndecidedScopeAmendments, cf. #618) — the two
		// modules have no dependency edge, so the same shape is asserted on both
		// ends. Decoding is defensive throughout: a missing or malformed
		// `amendments` array degrades to the bare event name, never a panic and
		// never a dropped line.
		if ev, _ := m["event"].(string); ev == "scope_amendment_undecided" {
			var rows []string
			if raw, ok := m["amendments"].([]any); ok {
				for _, r := range raw {
					rm, ok := r.(map[string]any)
					if !ok {
						continue
					}
					id, _ := rm["amendment_id"].(string)
					if id == "" {
						continue
					}
					var paths []string
					if rawPaths, ok := rm["paths"].([]any); ok {
						for _, p := range rawPaths {
							pm, ok := p.(map[string]any)
							if !ok {
								continue
							}
							path, _ := pm["path"].(string)
							if path == "" {
								continue
							}
							if op, _ := pm["operation"].(string); op != "" {
								paths = append(paths, path+" ("+op+")")
							} else {
								paths = append(paths, path)
							}
						}
					}
					rows = append(rows, fmt.Sprintf("id=%s paths=%s", id, strings.Join(paths, ", ")))
				}
			}
			if len(rows) == 0 {
				return "scope_amendment_undecided"
			}
			return fmt.Sprintf("scope_amendment_undecided %s — never decided (NOT denied); "+
				"it stays pending — a failed stage or failed run stays recoverable: decide it with "+
				"fishhawk_decide_scope_amendment, then, if the stage fails category C, fishhawk_retry_stage; "+
				"if it fails category B (a red committed tree, the common case), fishhawk_resume_run — a stage "+
				"retry is refused for category B, and an approved amendment is folded automatically on resume. "+
				"A stage that succeeds, is cancelled or "+
				"superseded, or a run that succeeds or is cancelled, lapses it (a later decide is refused 409 "+
				"amendment_lapsed) — recover then with fishhawk_resume_run add_scope_files naming these paths "+
				"(category B) or fishhawk_retry_stage (category C)",
				strings.Join(rows, "; "))
		}
		for _, key := range []string{"kind", "type", "event"} {
			if v, ok := m[key].(string); ok && v != "" {
				return v
			}
		}
	}
	enc, err := json.Marshal(payload)
	if err != nil {
		return ""
	}
	const maxLen = 120
	if len(enc) > maxLen {
		return string(enc[:maxLen]) + "..."
	}
	return string(enc)
}

// runStageDetectGitHubRepo mirrors the CLI's helper. Returns
// (owner/name, nil) when the working-dir origin resolves to a
// github.com URL; otherwise a descriptive error.
func runStageDetectGitHubRepo(workingDir string) (string, error) {
	raw, err := runStageGitRemoteOriginURL(workingDir)
	if err != nil {
		return "", fmt.Errorf("`git remote get-url origin`: %w", err)
	}
	owner, name, err := runStageParseGitHubRemote(raw)
	if err != nil {
		return "", err
	}
	return owner + "/" + name, nil
}

// runStageSummary holds the scalar progress/outcome fields distilled
// from the runner's event stream so the compact tool result carries
// the durable signal without the per-heartbeat noise (#647).
type runStageSummary struct {
	Outcome        string
	Turns          int
	TokensUsed     int
	ElapsedSeconds int
	LastEventKind  string
	// FixupNoChanges is set when the relayed stream carried an
	// implement_fixup_no_changes event (#967): the fix-up pass produced no
	// commit, which summary.Outcome alone ("ok" from runner_completed)
	// would mask as a plain success.
	FixupNoChanges bool
}

// summarizeRunStageEvents walks the runner's events once and returns
// (a) a scalar summary distilled from the stage_progress heartbeats
// and the terminal runner_completed event, and (b) a filtered event
// slice with the routine stage_progress heartbeats removed. Every
// other event — including runner_completed, git_diff, and
// runner_cancelled — is retained in arrival order.
//
// Heartbeats are discriminated by a top-level `event=="stage_progress"`
// field; the last heartbeat's counters win. The terminal
// `event=="runner_completed"` event carries the authoritative
// outcome/tokens_used and overrides the heartbeat-derived TokensUsed
// when present. Reading outcome/tokens from runner_completed — not the
// bundle-only `kind=="invocation_end"` event — is load-bearing: only
// runner_completed is relayed on the JSONL stderr stream this tool
// reads (invocation_end is appended to the signed trace bundle only),
// so keying on invocation_end would leave Outcome permanently empty in
// production.
func summarizeRunStageEvents(events []RunnerEvent) (runStageSummary, []RunnerEvent) {
	var summary runStageSummary
	filtered := make([]RunnerEvent, 0, len(events))
	numInt := func(m map[string]any, k string) int {
		f, _ := m[k].(float64)
		return int(f)
	}
	for _, ev := range events {
		m, ok := ev.Payload.(map[string]any)
		if !ok {
			filtered = append(filtered, ev)
			continue
		}
		evType, _ := m["event"].(string)
		switch evType {
		case "stage_progress":
			// Routine heartbeat: capture counters (last wins) and drop
			// it from the filtered slice.
			summary.Turns = numInt(m, "turns")
			summary.TokensUsed = numInt(m, "tokens_so_far")
			summary.ElapsedSeconds = numInt(m, "elapsed_seconds")
			if last, _ := m["last_event_kind"].(string); last != "" {
				summary.LastEventKind = last
			}
			continue
		case "runner_completed":
			// Terminal runner-level event: authoritative outcome and
			// token total. Overrides the heartbeat-derived TokensUsed.
			if oc, _ := m["outcome"].(string); oc != "" {
				summary.Outcome = oc
			}
			summary.TokensUsed = numInt(m, "tokens_used")
		case "implement_fixup_no_changes":
			// No-change fix-up pass (#967): surfaced as a dedicated flag so
			// the operator sees the no-op in the tool result instead of a
			// plain runner_completed "ok". The event stays in the filtered
			// slice (it is not a routine heartbeat).
			summary.FixupNoChanges = true
		}
		filtered = append(filtered, ev)
	}
	return summary, filtered
}

// findGitDiffPayload scans events for a runner event with
// kind=="git_diff" and returns its payload map, or nil when absent.
func findGitDiffPayload(events []RunnerEvent) map[string]any {
	for _, ev := range events {
		m, ok := ev.Payload.(map[string]any)
		if !ok {
			continue
		}
		if m["kind"] == "git_diff" {
			return m
		}
	}
	return nil
}

// jsonInt coerces a decoded-JSON number to int. JSON numbers decode to
// float64 through encoding/json; an absent field (nil) or a non-numeric
// value yields 0. Used to read the git_diff event's insertion/deletion
// totals from the untyped payload map (#1137).
func jsonInt(v any) int {
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	case json.Number:
		i, _ := n.Int64()
		return int(i)
	default:
		return 0
	}
}

// runStageParseGitHubRemote turns a remote URL into (owner, name).
// Mirrors cli/cmd/fishhawk/runner.go::parseGitHubRemote.
func runStageParseGitHubRemote(raw string) (owner, name string, err error) {
	s := strings.TrimSpace(raw)
	switch {
	case strings.HasPrefix(s, "https://github.com/"):
		s = strings.TrimPrefix(s, "https://github.com/")
	case strings.HasPrefix(s, "git@github.com:"):
		s = strings.TrimPrefix(s, "git@github.com:")
	case strings.HasPrefix(s, "ssh://git@github.com/"):
		s = strings.TrimPrefix(s, "ssh://git@github.com/")
	default:
		return "", "", fmt.Errorf("remote (%s) is not a plain github.com URL (https://github.com/owner/name or git@github.com:owner/name, without a user name or token)", redaction.DescribeGitOrigin(raw))
	}
	s = strings.TrimSuffix(s, "/")
	s = strings.TrimSuffix(s, ".git")
	parts := strings.SplitN(s, "/", 2)
	// The name is shown and passed on, so all of the remote must parse: a
	// "?private_token=…" would otherwise become part of it.
	if _, _, ok := redaction.GitOrigin(raw); !ok || len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", fmt.Errorf("remote (%s) is not owner/name", redaction.DescribeGitOrigin(raw))
	}
	return parts[0], parts[1], nil
}
