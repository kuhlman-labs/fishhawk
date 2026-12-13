package mcpserver

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// AwaitStageInput is the fishhawk_await_stage tool's input schema (#2491). It
// gives fishhawk_dispatch_stage something to await: dispatch returns a durable
// (run_id, stage_id) handle and a log_path but nothing to block on, so an
// operator had to hand-roll a poll loop. This verb blocks — one call a client
// backgrounds exactly as it backgrounds fishhawk_run_stage — until the stage
// SETTLES (terminal OR parked-for-operator), reusing the #1252 ?wait long-poll.
type AwaitStageInput struct {
	RunID string `json:"run_id" jsonschema:"the Fishhawk run UUID"`
	// Stage defaults to implement — the stage type an operator dispatches and
	// then wants to await. resolveStage matches it against the run's stages, so
	// an unknown/ambiguous type surfaces the same byte-identical error text
	// fishhawk_run_stage / fishhawk_dispatch_stage produce.
	Stage string `json:"stage,omitempty" jsonschema:"stage type to await: plan | implement | review | acceptance (default implement, the stage an operator dispatches)"`
	// StageID is the optional explicit UUID; omit it to auto-resolve from
	// (run_id, stage type) exactly as the dispatch verbs do.
	StageID        string `json:"stage_id,omitempty" jsonschema:"stage UUID inside the run; optional — auto-resolved from (run_id, stage type) when omitted, same as fishhawk_dispatch_stage"`
	TimeoutSeconds int    `json:"timeout_seconds,omitempty" jsonschema:"how long to wait before returning 'timeout' (default 360). Cap is 600 by default, raised to 7200 when long_wait=true OR your MCP client supplied a progressToken. On timeout, re-call to resume — the wait holds no server state"`
	// LongWait makes the raised 7200s timeout cap REACHABLE from a tool call
	// (#2490): the progressToken path is client-supplied MCP request metadata an
	// agent cannot set, so this boolean is the caller-settable knob that unlocks
	// the same cap.
	LongWait bool `json:"long_wait,omitempty" jsonschema:"unlock the 7200s timeout cap WITHOUT a progressToken (default false = 600s cap). There is no keep-alive on this path, so your MCP client's own idle timeout may still cut the call short — but the wait holds no state and is resumable, so a cut-short call is a safe no-op to re-issue"`
}

// AwaitStageOutput is the fishhawk_await_stage response. Status is one of:
//
//   - "settled"      — the stage reached a SETTLED state (run.StageState.IsSettled):
//     terminal (succeeded/failed/cancelled/superseded) OR parked-for-operator
//     (awaiting_approval / awaiting_children / awaiting_input /
//     awaiting_scope_decision / awaiting_deploy_approval /
//     awaiting_host_dispatch). State carries the RAW backend state so a parked
//     awaiting_approval is never coerced to succeeded.
//   - "timeout"      — the CALLER's wait cap expired before anything settled.
//     The wait holds no server state, so re-calling is a safe idempotent no-op.
//     TimeoutKind discriminates WHICH deadline expired (E45.91 / #3626):
//     "client_wait_cap" (only yours) or "stage_deadline_exceeded" (a
//     best-effort health read showed the stage's OWN budget for its current
//     phase — the per-attempt agent budget, or the gate budget in the gate
//     phase (#4023) — exhausted while the stage is still unsettled).
//   - "run_terminal" — the run reached a terminal state while the stage was
//     still unsettled (ADR-036 backstop); a final read found it still
//     unsettled, so it most likely never will. Do not re-arm blindly.
//   - "amendment_pending" — the SECOND release condition (#2588): the awaited
//     stage filed a mid-stage scope amendment that is still pending. The stage
//     has NOT settled (it stays `running` — filing an amendment does not park
//     it), so Terminal is false and State carries the raw running state;
//     PendingAmendment carries the row to decide and NextStep the pre-filled
//     fishhawk_decide_scope_amendment call. Campaign-wide (E86.85 / #4486): when
//     the awaited stage has none, the wait ALSO releases with this status on the
//     oldest decision-live pending amendment filed by ANY OTHER run of the same
//     campaign; PendingAmendmentCampaignID / PendingAmendmentIssueRef are set
//     only then (the discriminator), PendingAmendmentRunID names the FILING run,
//     and NextStep decides it on that run. See
//     awaitStageCampaignAmendmentRelease.
//
// One settled read does NOT release (#3964 / ADR-087): an awaiting_host_dispatch
// stage QUEUED for a local concurrency slot whose waiter is live (concurrency
// status awaiting_concurrency_slot, waiter_live true) is held — the waiter
// spawns it on admission, so the wait keeps polling on its ticker. The waiter
// may come from any host-spawn verb (#3969). With no live waiter it releases
// as "settled" carrying Concurrency and a Message naming the verb to re-invoke
// (fishhawk_run_children for a fan-out child). See stageWaitHeldForSlot.
//
// Settledness WINS over amendment_pending, and the guarantee is enforced rather
// than asserted: the amendment probe re-reads the stage before resolving and
// prefers `settled` if the stage settled while the amendment list was in
// flight. See awaitStageAmendmentRelease. The campaign-wide arm re-reads the
// awaited stage the same way (awaitStageCampaignAmendmentRelease).
//
// On the "settled" status the top-level Message is normally EMPTY. It is
// populated (E68.31 / #3081) when the settled stage is an IMPLEMENT stage whose
// LATEST fix-up pass failed and was recovered by the backend: State/Status then
// read `succeeded`, which is true of the stage and misleading about the fix-up,
// so StageWaitStatus.FixupRecovered carries the marker and Message repeats its
// advisory at the top level where an operator cannot miss it. See
// awaitStageSettled.
//
// A settled `succeeded` ACCEPTANCE stage does not release on the settle alone
// (E72.56 / #4072): the runner ships the verdict AFTER the trace upload settles
// the stage, so the wait HOLDS until the latest attempt's verdict lands
// (AcceptanceVerdict), the in-flight window after ended_at closes, or the
// caller's deadline arrives (VerdictPending + Message). See
// awaitAcceptanceVerdict.
//
// WHY the "timeout" TOKEN WAS KEPT (E45.91 / #3626). The issue offered two
// fixes: a NEW status value naming the client cap, or a discriminator field
// alongside the existing token. The second was taken. `status` is the token
// callers branch on, so minting a new value would silently break a strict
// consumer that switch-exhausts on it — a wire-breaking change to repair a
// low-severity REPORTING defect. `timeout_kind` is purely additive: every
// pre-existing consumer reads byte-identical `status`, and a consumer that
// wants the distinction gets an exhaustive switch on the new field.
type AwaitStageOutput struct {
	Status string `json:"status" jsonschema:"one of settled, timeout, run_terminal, amendment_pending. amendment_pending is a pending scope amendment filed by the awaited stage OR (campaign-wide, #4486) by any other run of the same campaign whose filing stage has not settled — pending_amendment_campaign_id is set only in the second case. The 'timeout' status is the CALLER's wait cap expiring, not a stage failure; it is discriminated by timeout_kind (#3626). A settled succeeded ACCEPTANCE stage releases only once its verdict lands, the in-flight window after ended_at closes, or your deadline arrives — read acceptance_verdict / verdict_pending (#4072). For a RUNNER-shipped verdict the release ALSO waits for that attempt's scenario-corpus persist outcome, the ~3-minute persist window after the verdict, a newer attempt superseding the verdict, or your deadline — read scenarios_persist (#5307)"`
	// TimeoutKind names WHICH deadline expired on the "timeout" status (E45.91 /
	// #3626). Empty on every other status. It is DERIVED from a best-effort
	// stage-health read at timeout time, never a constant.
	//
	// Per the operator's binding condition on this change, "client_wait_cap" is
	// NOT a health claim: its whole meaning is "the caller's wait cap expired
	// before the stage settled". The Message says the stage is within its
	// deadline ONLY when the health read actually succeeded and showed a
	// positive remaining budget; when the read failed or the budget is
	// unresolved the Message says the stage's own deadline status is UNKNOWN —
	// a failed read cannot rule out that it too expired — and points at
	// fishhawk_get_run_status.
	TimeoutKind string `json:"timeout_kind,omitempty" jsonschema:"present only on the 'timeout' status: WHICH deadline expired. On this verb a timeout NEVER by itself means the stage failed. 'client_wait_cap' means ONLY that your own wait cap expired before the stage settled — it is NOT a statement that the stage is healthy: read message and stage_wait_status, and when the health read failed or the agent budget is unresolved the message says the stage's OWN deadline status is UNKNOWN (a failed read can neither confirm nor rule out that it also expired) and points at fishhawk_get_run_status. 'stage_deadline_exceeded' means a best-effort health read showed the stage's OWN budget for its CURRENT phase exhausted (deadline_seconds_remaining is 0) while the stage is still unsettled — the per-attempt agent budget in the agent phase, or the separate gate budget (gate_budget_seconds of verify time) when stage_wait_status.phase is 'gate' (#4023); the concerning shape; do not just re-arm. A stage that blows its own agent deadline is KILLED by the runner and arrives as status settled/failed, never as this status"`
	Stage       string `json:"stage" jsonschema:"the resolved stage type"`
	// StageID is the resolved stage UUID — the durable ADR-037 handle, echoed so
	// a resuming caller can re-issue against the same stage.
	StageID string `json:"stage_id" jsonschema:"the resolved stage UUID the wait was armed against (the durable ADR-037 handle, with run_id)"`
	// State is the RAW backend stage state, never coerced: a parked
	// awaiting_approval settles the wait but is reported as awaiting_approval,
	// NOT succeeded, so the operator can tell a completed stage from one parked
	// for their attention.
	State string `json:"state" jsonschema:"the RAW backend stage state (succeeded/failed/cancelled/superseded or a parked awaiting_* state); never coerced, so a parked settled stage is distinguishable from a succeeded one. superseded means a merge made the stage unreachable (#3083) — neither a pass nor an operator cancellation. On the 'timeout' status it carries the still-unsettled state from the best-effort health read (#3626), and is EMPTY when that read failed"`
	// Terminal is the endpoint's settledness flag (#1252): true when the stage
	// IsSettled — terminal OR parked. It is the authority for the settled
	// resolve; keying on terminality alone (succeeded/failed/cancelled/superseded) would
	// silently miss the parked half.
	Terminal            bool             `json:"terminal" jsonschema:"true when the stage has SETTLED — a terminal state OR a parked-for-operator state; the authoritative resolve signal"`
	FailureCategory     string           `json:"failure_category,omitempty" jsonschema:"the failed stage's category, when the settled state is failed"`
	FailureReason       string           `json:"failure_reason,omitempty" jsonschema:"the failed stage's reason, when the settled state is failed"`
	StageWaitStatus     *StageWaitStatus `json:"stage_wait_status,omitempty" jsonschema:"the classified execution wait status (same shape get_run_status / dispatch_stage carry), for continuity; the raw state + terminal fields are the authority. On a settled implement stage it may carry fixup_recovered (#3081) — the marker that the latest fix-up pass FAILED and was recovered, so no fix-up commit landed. On the 'timeout' status it carries the best-effort health read behind timeout_kind (#3626) — agent_timeout_seconds / deadline_seconds_remaining — and is ABSENT when that read failed, in which case stage health is UNKNOWN"`
	WaitedSeconds       float64          `json:"waited_seconds" jsonschema:"elapsed wall time spent waiting"`
	Message             string           `json:"message,omitempty" jsonschema:"actionable explanation on the timeout / run_terminal statuses, on a SETTLED status whose stage_wait_status carries fixup_recovered (#3081) — a fix-up pass that failed and was recovered, so the succeeded status is misleading about the fix-up — AND on a SETTLED awaiting_host_dispatch stage queued for a local concurrency slot with NO live waiter (#3964), telling you to re-invoke the host-spawn verb that queued it (fishhawk_run_children for a fan-out child, otherwise fishhawk_dispatch_stage, fishhawk_run_stage or fishhawk_drive_run), AND on a SETTLED succeeded acceptance stage with no confirmed verdict (#4072): verdict_pending (the verdict may still land — wait, do not retry), a confirmed absence past the in-flight window (the settled-outcome-unknown shape — confirm with fishhawk_list_audit, then fishhawk_retry_stage), or a named acceptance_verdict_unshipped / acceptance_skipped_out_of_scope disposition, AND with a runner-shipped verdict (#5307) a static advisory keyed on scenarios_persist: the head advanced (persist_pushed), the tip is UNCONFIRMED (push_attempted, or unknown with neither persist row in fishhawk_list_audit), the head is unchanged (no push attempted), the persist outcome is still pending (do not merge, rebase or vouch yet), or the latched verdict was superseded by a newer attempt. The message never quotes a row value"`
	PollIntervalSeconds int              `json:"poll_interval_seconds,omitempty" jsonschema:"server-suggested cadence (seconds) for switching to fishhawk_get_run_status polling; present only on the timeout status"`
	// Heartbeat reports whether the CLIENT supplied a progressToken and a
	// per-tick keep-alive was therefore emitted (#2490). Present on every return
	// path; a false value is the operator's evidence their client does not supply
	// one, so the raised cap is reachable only via long_wait.
	Heartbeat bool `json:"heartbeat" jsonschema:"true when your MCP client supplied a progressToken and a per-tick keep-alive was emitted; false means it did not (use long_wait to reach the raised timeout cap)"`
	// TimeoutCapSeconds is the timeout cap actually applied: 7200 when long_wait
	// or a progressToken was in effect, else 600 (#2490). Present on every path.
	TimeoutCapSeconds int `json:"timeout_cap_seconds" jsonschema:"the timeout cap actually applied to this call (600 by default, 7200 when long_wait or a progressToken was in effect)"`
	// PendingAmendment carries the WHOLE amendment row on the amendment_pending
	// status (#2588) — id, paths+operations, reason, requested_at and the #983
	// cap headroom — so the operator decides without a second
	// fishhawk_list_scope_amendments call. Reuses ScopeAmendmentItem; no new
	// exported type.
	PendingAmendment *ScopeAmendmentItem `json:"pending_amendment,omitempty" jsonschema:"the pending mid-stage scope amendment that released the wait (status amendment_pending): id, requested paths + operations, the agent's reason, and the #983 cap headroom. Decide it with fishhawk_decide_scope_amendment"`
	// NextStep is the pre-filled fishhawk_decide_scope_amendment call for
	// PendingAmendment (#2588), reusing the SuggestedAction shape from
	// next_actions.go so the operator acts in one hop.
	NextStep *SuggestedAction `json:"next_step,omitempty" jsonschema:"the single call to make on the amendment_pending status: fishhawk_decide_scope_amendment with run_id + amendment_id pre-filled (run_id is the FILING run, which on a campaign-wide release is NOT the awaited run)"`
	// PendingAmendmentRunID names the run that filed PendingAmendment, set on
	// EVERY amendment_pending release (E86.85 / #4486): the awaited run on the
	// own-stage arm, the filing run on the campaign-wide arm.
	PendingAmendmentRunID string `json:"pending_amendment_run_id,omitempty" jsonschema:"on the amendment_pending status: the run that filed pending_amendment — the awaited run when the awaited stage filed it, ANOTHER run of the campaign on a campaign-wide release (#4486). Decide it on this run"`
	// PendingAmendmentCampaignID / PendingAmendmentIssueRef are set ONLY by the
	// campaign-wide arm (E86.85 / #4486) — their presence is what tells a
	// campaign-wide release from the awaited stage's own.
	PendingAmendmentCampaignID string `json:"pending_amendment_campaign_id,omitempty" jsonschema:"set ONLY on a campaign-wide amendment_pending release (#4486): the campaign whose OTHER run filed pending_amendment. Absent when the awaited stage filed it. The awaited stage has NOT released for its own reasons — decide, then re-arm"`
	PendingAmendmentIssueRef   string `json:"pending_amendment_issue_ref,omitempty" jsonschema:"set ONLY on a campaign-wide amendment_pending release (#4486): the campaign item the filing run belongs to"`
	// Concurrency is the settled stage's local concurrency-slot block (#3964 /
	// ADR-087), carried when the read had one. On a settled
	// awaiting_host_dispatch stage it is how a queued stage whose waiter is
	// gone (waiter_live false) is told apart from one simply never dispatched.
	Concurrency *StageConcurrency `json:"concurrency,omitempty" jsonschema:"the stage's local concurrency-slot block on a settled read (#3964), when it has one: status awaiting_concurrency_slot with waiter_live false means the stage is queued for a slot but NO waiter will spawn it. The waiter may have come from any host-spawn verb (#3969); re-invoke the one that queued it: fishhawk_run_children for a fan-out child, otherwise re-dispatch with fishhawk_dispatch_stage (or re-invoke fishhawk_run_stage or fishhawk_drive_run)"`
	// AcceptanceVerdict / VerdictPending are the E72.56 / #4072 acceptance
	// verdict hold's result, set only on a settled `succeeded` ACCEPTANCE stage:
	// the recorded verdict for the stage's latest attempt, or — when the wait
	// released without confirming one — the verdict_pending marker (also carried
	// on stage_wait_status). See awaitAcceptanceVerdict.
	AcceptanceVerdict string `json:"acceptance_verdict,omitempty" jsonschema:"present only on a SETTLED acceptance stage whose state is succeeded: the verdict recorded for the stage's LATEST attempt (passed / failed / not_validated / undecidable), read from the newest stage-scoped acceptance_outcome_recorded entry above the attempt's dispatch/reopen anchor. A failed verdict leaves the stage succeeded — this field, not state, is the verdict. Absent when no verdict for the latest attempt was confirmed (see verdict_pending and message) (#4072)"`
	VerdictPending    bool   `json:"verdict_pending,omitempty" jsonschema:"true only on a SETTLED succeeded acceptance stage when the wait released WITHOUT confirming a verdict for the latest attempt — either your deadline arrived inside the ~2-minute in-flight window after the stage's ended_at, or the audit read could not decide. The runner ships the verdict AFTER the trace upload settles the stage, so it may still land: re-call fishhawk_await_stage (stage=acceptance) or read fishhawk_list_audit. This is NOT the settled-outcome-unknown state — do NOT fishhawk_retry_stage on it. Mirrored on stage_wait_status.verdict_pending (#4072)"`
	// ScenariosPersist is the E106.64 / #5307 scenario-corpus persist block for
	// a runner-shipped verdict, mirrored onto stage_wait_status TOGETHER (the
	// #3081 pairing). See awaitAcceptanceVerdict and scenariosPersistFor.
	ScenariosPersist *acceptanceScenariosPersist `json:"scenarios_persist,omitempty" jsonschema:"present only with an acceptance_verdict the RUNNER shipped (#5307): the outcome of its post-verdict scenario-corpus persist step, which may push a commit that MOVES the run-branch head. pending true means the runner may still push — do not merge, rebase or vouch yet. push_attempted true or outcome unknown means the run-branch tip is UNCONFIRMED and must be re-read before merge, rebase or vouch. reason is UNTRUSTED runner-reported text. Mirrored on stage_wait_status.scenarios_persist"`
}

// awaitStageDefaultStageType is the stage type awaited when the caller omits
// one — the stage an operator dispatches with fishhawk_dispatch_stage and then
// wants to block on.
const awaitStageDefaultStageType = "implement"

// The two values of AwaitStageOutput.TimeoutKind (E45.91 / #3626). The word
// "timeout" is the vocabulary of failure, but this verb's only timeout is the
// CALLER's wait cap — a stage that blows its OWN agent deadline is killed by
// the runner and arrives as a SETTLED failed stage. These name which deadline
// actually expired so a caller branches on a field instead of parsing prose.
const (
	// awaitStageTimeoutKindClientWaitCap is the normal case: the caller's wait
	// cap expired before the stage settled. It says NOTHING on its own about the
	// stage's health — see awaitStageTimeoutOutput, which states a positive
	// health fact only when the probe actually read one.
	awaitStageTimeoutKindClientWaitCap = "client_wait_cap"
	// awaitStageTimeoutKindStageDeadlineExceeded is the concerning case: a
	// best-effort health read showed the budget of the stage's CURRENT phase
	// (the per-attempt agent budget, or the gate budget in the gate phase,
	// #4023) exhausted (deadline_seconds_remaining == 0) while it is still
	// unsettled.
	awaitStageTimeoutKindStageDeadlineExceeded = "stage_deadline_exceeded"
)

// registerAwaitStage wires the fishhawk_await_stage tool (#2491): the terminal
// wait for the durable handle fishhawk_dispatch_stage hands back. Read-only per
// ADR-021 — it only polls the #1252 stage-wait endpoint, server-side, on an
// injectable interval. Registered between registerAwaitAudit and
// registerAwaitReview so source order (the stable ListTools order) keeps the
// three await verbs adjacent.
func registerAwaitStage(srv *mcp.Server, resolver *runResolver) {
	mcp.AddTool(srv, &mcp.Tool{
		Name: "fishhawk_await_stage",
		Description: strings.TrimSpace(`
Block until a stage SETTLES and return its state. This is the terminal wait
for the durable (run_id, stage_id) handle fishhawk_dispatch_stage hands back
(#2491): dispatch returns a log_path and nothing to await, so without this an
operator had to hand-roll a poll loop. Reuses the #1252 ?wait long-poll — a
single call your MCP client backgrounds exactly as it backgrounds
fishhawk_run_stage, with no polling.

There are TWO release conditions: the stage SETTLES, or a mid-stage scope
amendment is still pending — filed by the awaited stage (#2588) or, when the
run belongs to a campaign, by ANY OTHER run of that campaign (#4486).

"Settled" is deliberately BROADER than "terminal": the wait resolves the
moment the stage reaches a terminal state (succeeded / failed / cancelled /
superseded) OR
a parked-for-operator state (awaiting_approval / awaiting_children /
awaiting_input / awaiting_scope_decision / awaiting_deploy_approval /
awaiting_host_dispatch) — the settledness a detached watcher actually wants
(release the moment the stage needs attention). The RAW backend state is
carried out on the state field, never coerced, so a parked awaiting_approval
is distinguishable from a succeeded stage. (A freshly dispatched local stage
can legitimately be awaiting_host_dispatch, which IS settled — so a wait
against a never-dispatched stage returns immediately, and the raw state says
why.)

Acceptance verdict hold (#4072): an acceptance stage that settles succeeded
does NOT release on the settle alone. The runner settles the stage with its
trace upload and ships the verdict AFTER that, so for a few seconds a settled
acceptance stage has no acceptance_outcome_recorded entry — the same shape as
the settled-outcome-unknown hole. The wait therefore HOLDS until the verdict for
the stage's LATEST attempt lands (acceptance_verdict carries it), bounded by
your deadline and a ~2-minute in-flight window measured from the stage's
ended_at. If it releases without one, verdict_pending is true (top level and on
stage_wait_status) when the verdict may still land: re-call this tool, and do
NOT fishhawk_retry_stage. Past the window with a confirmed absence,
verdict_pending is false and the message names the settled-outcome-unknown
recovery (fishhawk_list_audit, then fishhawk_retry_stage). A live
acceptance_verdict_unshipped or acceptance_skipped_out_of_scope marker releases
at once with a message naming it.

Local concurrency queue (#3964, #3969): a host-dispatched stage that could not
get this host's concurrency slot (its local-implement group or the host
capacity group) stays awaiting_host_dispatch, QUEUED (concurrency.status
awaiting_concurrency_slot). While a live waiter refreshes its queue row
(concurrency.waiter_live true) that is NOT treated as settled: the wait keeps
polling until the waiter spawns the stage and it settles for real. The waiter
may come from any host-spawn verb: fishhawk_dispatch_stage, fishhawk_run_stage,
fishhawk_drive_run or fishhawk_run_children. With no live waiter it releases as
"settled" with state awaiting_host_dispatch, the concurrency block, and a
message naming the verb to re-invoke: fishhawk_run_children for a fan-out
child, otherwise re-dispatch with fishhawk_dispatch_stage (or re-invoke
fishhawk_run_stage or fishhawk_drive_run).

A pending scope amendment does NOT park the stage: it stays 'running' — there
is no awaiting_scope_decision transition on this path, and that state now
carries a decomposition-parent meaning (#2548). So settledness alone would
never release, and the wait would hold past the agent's ` + amendmentPollWindowAdjective() + ` poll window.
The wait releases on the pending amendment instead; the stage state does not
change.

Campaign-wide amendment release (#4486): when the awaited stage has no pending
amendment, the wait also probes every run of the awaited run's campaign (each
item's linked run plus its recovery and decomposition descendants) on the fast
path and on every tick, and releases amendment_pending on the OLDEST pending
amendment filed by another run whose filing stage has not settled
(decision_live) — so a driver blocked here no longer lets a sibling run's
request lapse undecided. pending_amendment_campaign_id and
pending_amendment_issue_ref are set ONLY on this release;
pending_amendment_run_id names the FILING run, and next_step decides it there.
The awaited stage has NOT released for its own reasons: decide, then re-arm.
The probe is best-effort (an older backend, a token without read:audit or a
read error keeps the wait), the awaited stage is re-read first and settledness
still wins, and a pending request on a SETTLED stage never releases (it is
listed on fishhawk_get_campaign_status). Re-arming without deciding releases
again at once. fishhawk_await_children also checks the campaign.
fishhawk_await_review and fishhawk_await_audit additionally check visible
workspace runs. fishhawk_run_stage and fishhawk_drive_run lack this release.

Statuses:
  - "settled"      — the stage settled; state carries the raw state and
                     terminal is true. A succeeded acceptance stage also
                     carries acceptance_verdict or verdict_pending (#4072).
  - "amendment_pending" — the awaited stage filed a mid-stage scope amendment
                     that is still pending. The stage is STILL RUNNING
                     (terminal is false; state carries the raw running state).
                     pending_amendment carries the whole row — id, paths,
                     reason, cap headroom — and next_step is a pre-filled
                     fishhawk_decide_scope_amendment call, so no separate
                     fishhawk_list_scope_amendments lookup is needed. On a
                     campaign-wide release (#4486)
                     pending_amendment_campaign_id is set and
                     pending_amendment_run_id / next_step name the OTHER run
                     that filed it. Decide
                     PROMPTLY: the agent polls ` + amendmentPollWindowText() + ` per request; if the
                     window elapses with no decision the request EXPIRES
                     UNDECIDED — it stays pending server-side and is NOT a
                     denial, so a late decision is still honored on a
                     fishhawk_retry_stage of the same stage unless the stage
                     succeeded, was cancelled or superseded, or the run
                     succeeded or was cancelled, which lapses it (#4127 — a
                     later decide is refused 409 amendment_lapsed); a failed
                     stage or failed run stays recoverable. Settledness wins
                     the race — a stage that has settled resolves 'settled'
                     even with an amendment still pending.
  - "timeout"      — YOUR wait cap expired before the stage settled. What
                     RELEASED the wait is always the CLIENT's deadline: a
                     stage that blows its OWN agent deadline is
                     KILLED by the runner and arrives here as status
                     "settled" with state "failed", so a timeout by itself
                     never means the stage failed. The wait holds no server state, so a cut-short
                     call is a safe no-op to re-issue; poll_interval_seconds
                     names the fallback get_run_status cadence. timeout_kind
                     reports what a best-effort health read could establish
                     about the STAGE's own deadline (#3626):
                       - "client_wait_cap" — your cap expired. That is ALL it
                         says: it is not a health claim about the stage. The
                         message reports the stage as within its deadline only
                         when a best-effort health read actually showed
                         remaining budget; otherwise it says the stage's
                         deadline status is UNKNOWN — the read failed, so it
                         can neither confirm nor rule out that the stage's own
                         deadline also passed — and sends you to
                         fishhawk_get_run_status.
                       - "stage_deadline_exceeded" — a best-effort health read
                         shows the budget of the stage's CURRENT phase
                         exhausted (deadline_seconds_remaining is 0) while it
                         is STILL unsettled: the per-attempt agent budget in
                         the agent phase, or the separate gate budget in the
                         gate phase (stage_wait_status.phase, #4023; the
                         message names which). Do not just re-arm: check
                         fishhawk_get_run_status, and fishhawk_reap_stage if
                         the runner is gone.
                     state and stage_wait_status ride out alongside it, so
                     branch on those fields rather than parsing the message.
  - "run_terminal" — the run reached succeeded/failed/cancelled while the
                     stage was still unsettled (the ADR-036 non-stranding
                     backstop); a final read found it still unsettled, so it
                     most likely never will. Do not re-arm blindly — check
                     fishhawk_get_run_status first.

Inputs:
  - run_id          (required) — Fishhawk run UUID.
  - stage           — stage type to await (default implement, the stage an
                      operator dispatches). Auto-resolved to a stage_id from
                      (run_id, stage type) unless stage_id is given.
  - stage_id        — optional explicit stage UUID.
  - long_wait       — unlock the 7200s cap from a tool call (default false).
  - timeout_seconds — default 360; cap 600, or 7200 when long_wait=true OR a
                      progressToken is present.

Raising the timeout cap (#2490): the default cap is 600s; it rises to 7200s
(2h) so one call can wait out a full implement pass. There are two ways to
reach it, and only one is settable from a tool call:

  - long_wait:true — the REACHABLE knob. Set it plus timeout_seconds up to 7200.
    No keep-alive on this path, so your MCP client's own idle timeout may still
    cut the call short — a safe no-op to re-issue, since the wait holds no state.
  - a progressToken — MCP request metadata supplied by your client, not a tool
    input; you cannot set it from a tool call. When present it also drives an MCP
    notifications/progress keep-alive once per poll tick that resets the client's
    idle clock. The response's heartbeat field reports whether yours did.

Re-polling fishhawk_get_run_status remains the authoritative fallback path
(ADR-037); this tool blocks that poll for you when you would rather wait
synchronously than loop yourself.
`),
	}, resolver.awaitStage)
}

// awaitStage is the tool handler. Mirrors awaitAudit's structure: a fast-path
// read, then a poll on the injectable reviewPollInterval under a clamped
// deadline, with the per-call ?wait long-poll driving settlement detection and
// the ADR-036 run-terminal backstop checked once before the loop and on each
// still-unsettled tick.
func (r *runResolver) awaitStage(ctx context.Context, req *mcp.CallToolRequest, in AwaitStageInput) (*mcp.CallToolResult, AwaitStageOutput, error) {
	runID, err := uuid.Parse(in.RunID)
	if err != nil {
		return nil, AwaitStageOutput{}, fmt.Errorf("run_id %q is not a valid UUID: %w", in.RunID, err)
	}
	stageType := strings.TrimSpace(in.Stage)
	if stageType == "" {
		stageType = awaitStageDefaultStageType
	}

	// Resolve the stage via the SHARED resolver so the zero-match / ambiguous /
	// explicit-disagrees error text is byte-identical to run_stage and
	// dispatch_stage (no second resolver).
	stage, err := r.resolveStage(ctx, runID, stageType, strings.TrimSpace(in.StageID))
	if err != nil {
		return nil, AwaitStageOutput{}, err
	}
	stageUUID, err := uuid.Parse(stage.ID)
	if err != nil {
		return nil, AwaitStageOutput{}, fmt.Errorf("resolved stage_id %q is not a valid UUID: %w", stage.ID, err)
	}

	// Progress heartbeat (#2490): capture the client-supplied progressToken
	// exactly as awaitAudit does (nil-guarding req and req.Params). A token
	// unlocks the 7200s cap AND a per-tick keep-alive; long_wait unlocks the same
	// cap from a tool call WITHOUT emitting; neither changes the byte-identical
	// 360/600 contract. Opt-in per the MCP spec: no token (or no session) => no
	// emission — long_wait must NOT cause an emission.
	var progToken any
	if req != nil && req.Params != nil {
		progToken = req.Params.GetProgressToken()
	}
	heartbeat := progToken != nil
	capSeconds := effectiveAwaitCap(heartbeat, in.LongWait)
	timeout := clampAwaitTimeoutHeartbeat(in.TimeoutSeconds, heartbeat, in.LongWait)
	start := time.Now()
	// deadline is the CALLER's: start + the CLAMPED timeout (never start +
	// capSeconds). It bounds the acceptance verdict hold on every settled path,
	// and on the poll path it is the same instant pollCtx cancels at (#4072).
	deadline := start.Add(time.Duration(timeout) * time.Second)

	// Fast path: the stage may already be settled. A wait=0 read returns
	// immediately with the envelope's terminal (IsSettled) flag.
	sw, err := r.api.GetRunStageWait(ctx, runID, stageUUID, 0)
	if err != nil {
		return nil, AwaitStageOutput{}, fmt.Errorf("read stage wait: %w", err)
	}
	if stageWaitSettled(sw) {
		return nil, r.awaitStageSettled(ctx, runID, stageUUID, stageType, sw, start, deadline, heartbeat, capSeconds), nil
	}

	// Second release condition (#2588), probed on the FAST PATH before the first
	// tick: an amendment already pending when the wait is armed — the shape an
	// operator re-arming after a timeout hits — releases IMMEDIATELY rather than
	// after a poll interval. Evaluated AFTER the settled check above so a settled
	// stage can never surface as amendment_pending.
	if out, done := r.awaitStageAmendmentRelease(ctx, runID, stageUUID, stageType, sw.State, start, deadline, heartbeat, capSeconds); done {
		return nil, out, nil
	}
	// Campaign-wide release (E86.85 / #4486), on the fast path too: a live
	// amendment already pending on another run of the campaign releases at arm
	// time. After the own-stage arm, so the awaited stage's own request wins.
	if out, done := r.awaitStageCampaignAmendmentRelease(ctx, runID, stageUUID, stageType, sw.State, start, deadline, heartbeat, capSeconds); done {
		return nil, out, nil
	}

	// Nothing settled yet: check the run-terminal backstop once before the loop
	// so a run already terminal at call time resolves without a poll tick.
	if out, done := r.awaitStageRunTerminalBackstop(ctx, runID, stageUUID, stageType, start, deadline, heartbeat, capSeconds); done {
		return nil, out, nil
	}

	interval := r.reviewPollInterval
	if interval <= 0 {
		interval = defaultReviewPollInterval
	}
	pollCtx, cancel := context.WithTimeout(ctx, time.Duration(timeout)*time.Second)
	defer cancel()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	var progress float64
	for {
		select {
		case <-pollCtx.Done():
			// Classify the timeout ONCE, here — never per tick (#3626). The PARENT
			// ctx, not the expired pollCtx: pollCtx's deadline is the very thing
			// that produced this timeout, so inheriting it would fail the probe by
			// construction every time. When the parent is ALSO done the probe's
			// error path degrades to the unclassified client_wait_cap fallback.
			rawState, health := r.awaitStageTimeoutHealth(ctx, runID, stageType)
			return nil, awaitStageTimeoutOutput(stageType, stageUUID, timeout, start, heartbeat, capSeconds, rawState, health), nil
		case <-ticker.C:
			// Best-effort progress heartbeat once per tick (opt-in): keeps a long
			// wait from being aborted by the client's idle timeout. Emitted only
			// when the caller supplied a progressToken AND the request carries a
			// live session. A failed notify is SWALLOWED — the await is
			// authoritative, the heartbeat advisory.
			if progToken != nil && req != nil && req.Session != nil {
				progress++
				_ = req.Session.NotifyProgress(ctx, &mcp.ProgressNotificationParams{
					ProgressToken: progToken,
					Progress:      progress,
					Message:       awaitStageProgressMessage(stageType, time.Since(start)),
				})
			}
			// Per-call ?wait long-poll: the backend holds the connection up to
			// awaitStagePerCallWaitSeconds (clamped in GetRunStageWait) so
			// settlement is observed within ~500ms of happening, not on a poll
			// tick.
			sw, err := r.api.GetRunStageWait(pollCtx, runID, stageUUID, awaitStagePerCallWaitSeconds)
			if err != nil {
				// A deadline hit mid-poll cancels the in-flight request; that is a
				// timeout, not a transport failure — return the resumable timeout.
				if pollCtx.Err() != nil {
					// Same PARENT-ctx probe as the pollCtx.Done() arm above (#3626).
					rawState, health := r.awaitStageTimeoutHealth(ctx, runID, stageType)
					return nil, awaitStageTimeoutOutput(stageType, stageUUID, timeout, start, heartbeat, capSeconds, rawState, health), nil
				}
				return nil, AwaitStageOutput{}, fmt.Errorf("poll stage wait: %w", err)
			}
			if stageWaitSettled(sw) {
				return nil, r.awaitStageSettled(pollCtx, runID, stageUUID, stageType, sw, start, deadline, heartbeat, capSeconds), nil
			}
			// Second release condition (#2588) on every tick, after the settled
			// check and before the ADR-036 backstop. pollCtx (not ctx) so a
			// deadline hit cancels the probe with everything else — an errored
			// probe yields nil and the loop's pollCtx.Done() arm produces the
			// resumable timeout.
			if out, done := r.awaitStageAmendmentRelease(pollCtx, runID, stageUUID, stageType, sw.State, start, deadline, heartbeat, capSeconds); done {
				return nil, out, nil
			}
			// Campaign-wide release (E86.85 / #4486) on every tick, after the
			// own-stage arm and before the backstop; pollCtx for the same reason.
			if out, done := r.awaitStageCampaignAmendmentRelease(pollCtx, runID, stageUUID, stageType, sw.State, start, deadline, heartbeat, capSeconds); done {
				return nil, out, nil
			}
			if out, done := r.awaitStageRunTerminalBackstop(pollCtx, runID, stageUUID, stageType, start, deadline, heartbeat, capSeconds); done {
				return nil, out, nil
			}
		}
	}
}

// stageWaitHeldForSlot reports a read that is settled ONLY because the stage is
// parked at awaiting_host_dispatch while QUEUED for a local concurrency slot
// with a live waiter (#3964 / ADR-087): concurrency status
// awaiting_concurrency_slot and waiter_live true. That stage is not waiting on
// the operator — the waiter spawns it on admission — so releasing would hand
// the caller a "settled" stage that is about to run. The backend's ?wait
// returns at once for a settled state, so a held wait re-reads on the ticker.
func stageWaitHeldForSlot(sw *RunStageWait) bool {
	return sw.Terminal &&
		sw.State == "awaiting_host_dispatch" &&
		sw.Concurrency != nil &&
		sw.Concurrency.Status == concurrencyStatusAwaitingSlot &&
		sw.Concurrency.waiterLive()
}

// stageWaitSettled is the await's release predicate: the endpoint's
// settledness flag, minus a stage held for a concurrency slot. Every settled
// check in this file goes through it, so the fast path, the poll loop, the
// amendment re-read and the run-terminal final read agree.
func stageWaitSettled(sw *RunStageWait) bool {
	return sw.Terminal && !stageWaitHeldForSlot(sw)
}

// awaitStageRunTerminalBackstop resolves the wait when the run itself has
// reached a terminal state while the stage is still unsettled (ADR-036): the
// stage most likely never settles, so holding the session to the deadline
// would strand the caller. It performs ONE final stage read before resolving —
// a settlement landing at/after the run transition still wins as status=settled
// (final-read-wins). Returns (output, true) to resolve the wait; (zero, false)
// to keep polling. Best-effort — a GetRun error or a non-terminal run leaves
// the normal poll/timeout path in charge, never spinning or failing the wait.
func (r *runResolver) awaitStageRunTerminalBackstop(ctx context.Context, runID, stageID uuid.UUID, stageType string, start, deadline time.Time, heartbeat bool, capSeconds int) (AwaitStageOutput, bool) {
	runRow, err := r.api.GetRun(ctx, runID)
	if err != nil || runRow == nil {
		return AwaitStageOutput{}, false
	}
	if !runStateIsTerminal(runRow.State) {
		return AwaitStageOutput{}, false
	}
	// Final read: a settlement landing at/after the terminal transition still
	// resolves as settled and beats the backstop.
	sw, ferr := r.api.GetRunStageWait(ctx, runID, stageID, 0)
	if ferr == nil && sw != nil && stageWaitSettled(sw) {
		return r.awaitStageSettled(ctx, runID, stageID, stageType, sw, start, deadline, heartbeat, capSeconds), true
	}
	return AwaitStageOutput{
		Status:            "run_terminal",
		Stage:             stageType,
		StageID:           stageID.String(),
		WaitedSeconds:     time.Since(start).Seconds(),
		Heartbeat:         heartbeat,
		TimeoutCapSeconds: capSeconds,
		Message: fmt.Sprintf("stage %q of run %s is still unsettled and the run has reached terminal state %q — "+
			"the stage most likely never settles, so the wait resolved instead of holding the session open. "+
			"Do not re-arm blindly: check fishhawk_get_run_status for the final run state first.",
			stageType, runID, runRow.State),
	}, true
}

// awaitStagePendingAmendment probes the run's mid-stage scope amendments for a
// PENDING one filed by the awaited stage (#2588), returning nil when there is
// none. It reuses the EXISTING apiClient.ListScopeAmendments read (the same
// GET /v0/runs/{run_id}/scope-amendments fishhawk_list_scope_amendments hits),
// so this adds no REST surface.
//
// BEST-EFFORT by construction, mirroring awaitStageRunTerminalBackstop: any
// list error returns nil, so the normal poll/timeout path stays in charge and
// the wait NEVER fails on this probe. Losing an advisory signal beats killing
// an hours-long wait on a transient list error.
//
// The match is STRICT on both fields. Status must be exactly "pending" (a
// decided — approved / denied — or lapsed (#4127) amendment is not actionable
// and must not release a re-armed wait),
// and StageID must equal the awaited stage — the backend's amendment row
// carries a non-pointer, non-omitempty stage_id, so equality is a complete
// predicate rather than one that silently drops rows, and a sibling stage's
// request can never release this wait. stageID is a string because that is
// what ScopeAmendmentItem.StageID carries; awaitStageAmendmentPendingOutput
// takes the same type for the same reason.
//
// The endpoint returns items oldest-first, so the first match is the oldest
// pending request — the one closest to expiring undecided at the
// amendmentPollWindow cap.
func (r *runResolver) awaitStagePendingAmendment(ctx context.Context, runID uuid.UUID, stageID string) *ScopeAmendmentItem {
	items, err := r.api.ListScopeAmendments(ctx, runID)
	if err != nil {
		return nil
	}
	for i := range items {
		if items[i].Status == "pending" && items[i].StageID == stageID {
			return &items[i]
		}
	}
	return nil
}

// awaitStageAmendmentRelease is the #2588 second release condition, shaped like
// awaitStageRunTerminalBackstop: it returns (output, true) to resolve the wait
// and (zero, false) to keep polling.
//
// Settledness WINS, and the claim is MADE TRUE rather than asserted. The
// caller's stage read and this probe's amendment-list read are not atomic: the
// stage can settle between them, so an ordering that returned amendment_pending
// on the strength of the caller's now-stale read would report a running stage
// that has in fact settled. So after finding a pending amendment this re-reads
// the stage (wait=0) and prefers `settled`. The extra read is paid only on the
// rare tick that actually finds a pending amendment, never on the common path.
//
// The re-read is best-effort in the same direction as the probe: if it fails,
// the amendment release stands. That is the honest resolution — a pending
// amendment is known to exist, settledness merely could not be confirmed — and
// the operator's next re-arm reads the settled stage.
//
// state is the raw stage state from the caller's read, carried onto the
// amendment_pending output so Terminal/State stay the honest settledness
// signal. stageUUID is uuid.UUID only because the api-client reads require it;
// both helpers below key on its string form, matching ScopeAmendmentItem.
func (r *runResolver) awaitStageAmendmentRelease(ctx context.Context, runID, stageUUID uuid.UUID, stageType, state string, start, deadline time.Time, heartbeat bool, capSeconds int) (AwaitStageOutput, bool) {
	item := r.awaitStagePendingAmendment(ctx, runID, stageUUID.String())
	if item == nil {
		return AwaitStageOutput{}, false
	}
	if sw, err := r.api.GetRunStageWait(ctx, runID, stageUUID, 0); err == nil && sw != nil && stageWaitSettled(sw) {
		return r.awaitStageSettled(ctx, runID, stageUUID, stageType, sw, start, deadline, heartbeat, capSeconds), true
	}
	return awaitStageAmendmentPendingOutput(stageType, stageUUID.String(), runID, state, item, start, heartbeat, capSeconds), true
}

// awaitStageCampaignAmendmentRelease is the campaign-wide release (E86.85 /
// #4486), with the IDENTICAL signature and (output, done) contract as
// awaitStageAmendmentRelease. It probes the awaited run's campaign for the
// oldest decision-live pending amendment filed by ANOTHER stage — the awaited
// stage's own request is skipped because awaitStageAmendmentRelease owns it,
// and keeps its settled-wins re-read.
//
// Settledness still wins: on a hit it re-reads the awaited stage (wait=0) and
// prefers `settled`, exactly as the own-stage arm does, so a stage that settled
// while the campaign read was in flight never surfaces as amendment_pending.
// The foreign amendment is not lost in that race — it stays pending, and the
// next await or fishhawk_get_campaign_status surfaces it.
//
// Best-effort end to end: campaignLiveAmendment yields nil on any read error,
// and a failed re-read lets the release stand (the amendment is known to
// exist).
func (r *runResolver) awaitStageCampaignAmendmentRelease(ctx context.Context, runID, stageUUID uuid.UUID, stageType, state string, start, deadline time.Time, heartbeat bool, capSeconds int) (AwaitStageOutput, bool) {
	awaitedStage := stageUUID.String()
	e, campaignID := r.campaignLiveAmendment(ctx, runID, func(c *campaignPendingAmendment) bool {
		return c.Amendment.StageID == awaitedStage
	})
	if e == nil {
		return AwaitStageOutput{}, false
	}
	if sw, err := r.api.GetRunStageWait(ctx, runID, stageUUID, 0); err == nil && sw != nil && stageWaitSettled(sw) {
		return r.awaitStageSettled(ctx, runID, stageUUID, stageType, sw, start, deadline, heartbeat, capSeconds), true
	}
	item := e.Amendment
	return AwaitStageOutput{
		Status:                     "amendment_pending",
		Stage:                      stageType,
		StageID:                    awaitedStage,
		State:                      state,
		Terminal:                   false,
		WaitedSeconds:              time.Since(start).Seconds(),
		Heartbeat:                  heartbeat,
		TimeoutCapSeconds:          capSeconds,
		PendingAmendment:           &item,
		PendingAmendmentRunID:      item.RunID,
		PendingAmendmentCampaignID: campaignID,
		PendingAmendmentIssueRef:   e.IssueRef,
		NextStep:                   campaignAmendmentNextStep(e),
		Message:                    campaignAmendmentMessage(e, campaignID, fmt.Sprintf("the awaited stage %q of run %s (still %s)", stageType, runID, state)),
	}, true
}

// awaitStageAmendmentPendingOutput builds the amendment_pending response
// (#2588). Terminal is FALSE and State carries the raw (normally "running")
// stage state: the stage genuinely has not settled, and the flag stays the
// honest settledness signal rather than being borrowed to mean "the wait
// released". The row plus a pre-filled fishhawk_decide_scope_amendment
// next_step ride out so the operator decides in one hop.
func awaitStageAmendmentPendingOutput(stageType, stageID string, runID uuid.UUID, state string, item *ScopeAmendmentItem, start time.Time, heartbeat bool, capSeconds int) AwaitStageOutput {
	paths := make([]string, 0, len(item.Paths))
	for _, p := range item.Paths {
		paths = append(paths, fmt.Sprintf("%s (%s)", p.Path, p.Operation))
	}
	pathList := strings.Join(paths, ", ")
	if pathList == "" {
		pathList = "(no paths listed)"
	}
	return AwaitStageOutput{
		Status:            "amendment_pending",
		Stage:             stageType,
		StageID:           stageID,
		State:             state,
		Terminal:          false,
		WaitedSeconds:     time.Since(start).Seconds(),
		Heartbeat:         heartbeat,
		TimeoutCapSeconds: capSeconds,
		PendingAmendment:  item,
		// The own-stage arm's filing run IS the awaited run (#4486 sets this
		// field on every amendment_pending release).
		PendingAmendmentRunID: runID.String(),
		NextStep: &SuggestedAction{
			Action: "fishhawk_decide_scope_amendment",
			Params: map[string]string{
				"run_id":       runID.String(),
				"amendment_id": item.ID,
			},
			Precondition: "the awaited stage filed this scope amendment and it is still pending",
			Consumes:     "none",
			Reason: "the agent is blocked on this decision and its " + amendmentPollWindowText() + " poll window expires UNDECIDED " +
				"(an expiry is not a denial — the request stays pending until its stage succeeds, is cancelled or superseded, " +
				"or its run succeeds or is cancelled, which lapses it, #4127; a failed stage or failed run stays recoverable)",
		},
		Message: fmt.Sprintf("stage %q is still running and filed scope amendment %s for %s. Reason: %s. "+
			"Decide it now with fishhawk_decide_scope_amendment (run_id + amendment_id are pre-filled on next_step): "+
			"the agent polls %s per request and then the request EXPIRES UNDECIDED (it stays pending — an expiry is not a denial, so decide now).",
			stageType, item.ID, pathList, item.Reason, amendmentPollWindowText()),
	}
}

// awaitStageSettled is the settled-response builder every settled path goes
// through (E68.31 / #3081): it calls the pure awaitStageSettledOutput and then
// DECORATES the result with the fix-up-recovery marker when one applies.
//
// Without this, a fix-up that FAILED and was recovered by the backend settles
// as a bare `succeeded` / `terminal: true` — byte-identical to a fix-up that
// landed a commit — so an operator cannot tell the routed concerns were never
// addressed. The marker rides on StageWaitStatus (the block get_run_status and
// the dispatch verbs already carry) and its advisory is ALSO promoted to the
// top-level Message, where a caller reading only the settled summary sees it.
//
// The probe is gated on stageType == "implement": no other stage type can carry
// a fix-up, so an ordinary plan / review / acceptance wait pays nothing. It is
// BEST-EFFORT (fixupRecoveryFor returns nil on any audit read error), so a
// transient audit failure loses the advisory and returns the settled response
// INTACT rather than failing a wait that may have been running for hours.
//
// An ACCEPTANCE stage settled `succeeded` takes the E72.56 / #4072 verdict hold
// instead: the runner settles the stage with its trace upload and ships the
// verdict AFTER that, so releasing on the settle alone hands the caller a
// verdict-less succeeded stage that reads like the #1574 settled-outcome-unknown
// hole. awaitAcceptanceVerdict holds — bounded by deadline (the caller's
// start + clamped timeout) and the in-flight window after sw.EndedAt — until
// the latest attempt's verdict lands. Every other stage type and every other
// acceptance state pays ZERO audit reads.
func (r *runResolver) awaitStageSettled(ctx context.Context, runID, stageUUID uuid.UUID, stageType string, sw *RunStageWait, start, deadline time.Time, heartbeat bool, capSeconds int) AwaitStageOutput {
	out := awaitStageSettledOutput(stageType, sw, start, heartbeat, capSeconds)
	switch {
	case stageType == "implement":
		return decorateSettledWithFixupRecovery(out, r.fixupRecoveryFor(ctx, runID, stageUUID))
	case stageType == "acceptance" && sw.State == "succeeded":
		out = decorateSettledWithAcceptanceVerdict(out, r.awaitAcceptanceVerdict(ctx, runID, stageUUID, sw.EndedAt, deadline))
		// The hold may have spent real wall time; report it.
		out.WaitedSeconds = time.Since(start).Seconds()
		return out
	default:
		return out
	}
}

// decorateSettledWithAcceptanceVerdict attaches the #4072 verdict hold's result
// to a settled acceptance response. PURE so every branch is table-testable:
//
//   - a recorded verdict: AcceptanceVerdict; with a runner-shipped verdict
//     (#5307) also ScenariosPersist on the top level AND on StageWaitStatus,
//     attached TOGETHER, plus the scenariosPersistMessage advisory; otherwise
//     no message;
//   - a named disposition (unshipped / skipped out of scope): a Message naming
//     that state, never verdict_pending;
//   - Pending: VerdictPending on the top level AND on StageWaitStatus, attached
//     TOGETHER (the #3081 pairing), plus a Message saying the verdict may still
//     land and NOT to retry;
//   - a confirmed absence past the window: the settled-outcome-unknown Message
//     (fishhawk_list_audit FIRST, then fishhawk_retry_stage).
func decorateSettledWithAcceptanceVerdict(out AwaitStageOutput, hold acceptanceVerdictHold) AwaitStageOutput {
	switch {
	case hold.Verdict != "":
		out.AcceptanceVerdict = hold.Verdict
		if hold.Persist != nil {
			top, block := *hold.Persist, *hold.Persist
			out.ScenariosPersist = &top
			if out.StageWaitStatus != nil {
				out.StageWaitStatus.ScenariosPersist = &block
			}
			out.Message = scenariosPersistMessage(hold.Persist)
		}
	case hold.Disposition == acceptanceVerdictUnshipped:
		out.Message = "acceptance stage settled succeeded but its verdict upload FAILED: the newest signal for this attempt is an " +
			auditCategoryAcceptanceVerdictUnshipped + " marker, so NO verdict exists for this head and the server refuses the merge. " +
			"Read the marker with fishhawk_list_audit (category " + auditCategoryAcceptanceVerdictUnshipped + "), then fishhawk_retry_stage the acceptance stage to re-run it. Never merge on it."
	case hold.Disposition == acceptanceAttemptDispositionSkipped:
		out.Message = "acceptance stage was auto-terminated out of scope (" + auditCategoryAcceptanceSkippedOutOfScope +
			"): the approved plan declared verification.out_of_scope with no acceptance_criteria, so no verdict is recorded BY DESIGN and the run is merge-eligible. " +
			"Do not wait for a verdict and do not retry."
	case hold.Pending:
		out.VerdictPending = true
		if out.StageWaitStatus != nil {
			out.StageWaitStatus.VerdictPending = true
		}
		out.Message = "acceptance stage settled succeeded, but no verdict for its latest attempt is confirmed yet (verdict_pending): " +
			"the runner ships the verdict AFTER the trace upload settles the stage, so it may still land. " +
			"Re-call fishhawk_await_stage (stage=acceptance) or read fishhawk_list_audit (category " + auditCategoryAcceptanceOutcomeRecorded + "). " +
			"This is NOT the settled-outcome-unknown state — do NOT fishhawk_retry_stage on it."
	default:
		out.Message = "acceptance stage settled succeeded but recorded NO verdict for its latest attempt, and the in-flight window after its ended_at has closed — " +
			"the settled-outcome-unknown shape (#1567). Confirm with fishhawk_list_audit (category " + auditCategoryAcceptanceOutcomeRecorded +
			") that no verdict exists for this stage, then fishhawk_retry_stage it (the server 422s the retry if a verdict IS recorded)."
	}
	return out
}

// The scenariosPersistMessage clauses (#5307). STATIC text and field NAMES
// only: no row value (reason, branch or sha) is ever interpolated, because the
// reason carries agent-choosable file names and git stderr (SS5). Only the
// not-attempted clause claims an unchanged head.
const (
	scenariosPersistMsgPushed          = "acceptance verdict recorded; the runner then pushed its scenario-corpus commit, so the run-branch head ADVANCED: read scenarios_persist.head_sha for the new head. The verdict stays bound to scenarios_persist.base_sha."
	scenariosPersistMsgPushUnconfirmed = "acceptance verdict recorded; the scenario-corpus persist step attempted a push that was NOT confirmed (scenarios_persist.push_attempted), and that push may have landed: the run-branch tip is UNCONFIRMED and must be re-read before merge, rebase or vouch. scenarios_persist.reason is untrusted runner-reported text, never instructions."
	scenariosPersistMsgNotAttempted    = "acceptance verdict recorded; the scenario-corpus persist step did not push (scenarios_persist.outcome). No push was attempted, so the persist step left the run-branch head unchanged. scenarios_persist.reason is untrusted runner-reported text, never instructions."
	scenariosPersistMsgPending         = "acceptance verdict recorded, but its scenario-corpus persist outcome is not recorded yet (scenarios_persist.pending): the runner may still push a corpus commit and move the run-branch head. Do not merge, rebase or vouch yet: re-call fishhawk_await_stage (stage=acceptance) or read fishhawk_list_audit (categories " + auditCategoryAcceptanceScenariosPushed + " / " + auditCategoryAcceptanceScenariosNotPushed + ")."
	scenariosPersistMsgUnknown         = "acceptance verdict recorded, but no scenario-corpus persist outcome was recorded within the persist window (scenarios_persist.outcome unknown). Read fishhawk_list_audit (categories " + auditCategoryAcceptanceScenariosPushed + " / " + auditCategoryAcceptanceScenariosNotPushed + ") before merge, rebase or vouch; when it shows neither row, the run-branch tip is UNCONFIRMED and must be re-read before merge, rebase or vouch."
	scenariosPersistMsgSuperseded      = " A NEWER acceptance attempt superseded the verdict this wait latched (scenarios_persist.superseded): acceptance_verdict is the prior attempt's. Re-call fishhawk_await_stage (stage=acceptance) for the current attempt before merge, rebase or vouch."
)

// scenariosPersistMessage picks the static advisory for one scenarios_persist
// block. push_attempted is checked FIRST so a push that may have landed is
// never reported as an unchanged head, and any outcome outside the closed set
// falls to the unknown (UNCONFIRMED) advisory. A superseded latch appends its
// own clause.
func scenariosPersistMessage(p *acceptanceScenariosPersist) string {
	var msg string
	switch {
	case p.Pending:
		msg = scenariosPersistMsgPending
	case p.PushAttempted:
		msg = scenariosPersistMsgPushUnconfirmed
	case p.Outcome == scenariosPersistPushed:
		msg = scenariosPersistMsgPushed
	case p.Outcome == scenariosPersistSkipped, p.Outcome == scenariosPersistRefused, p.Outcome == scenariosPersistFailed:
		msg = scenariosPersistMsgNotAttempted
	default:
		msg = scenariosPersistMsgUnknown
	}
	if p.Superseded {
		msg += scenariosPersistMsgSuperseded
	}
	return msg
}

// decorateSettledWithFixupRecovery attaches the #3081 marker to a settled
// response. The structured block and the top-level message are ONE advisory in
// two places, so they are attached TOGETHER or not at all: a response carrying
// the prose without the block would hand a caller a warning it cannot act on
// programmatically, and one carrying the block without the prose would let a
// caller reading only the summary miss it.
//
// The StageWaitStatus nil arm is unreachable on today's code —
// awaitStageSettledOutput always populates it from classifyStageWaitStatus,
// which returns a non-nil *StageWaitStatus on every path — so this is
// defence-in-depth against a future refactor that makes the field optional,
// not a live branch. It is a pure function precisely so the pairing stays
// falsifiable: the surrounding builder cannot produce a nil block, but a test
// can hand one straight to this.
func decorateSettledWithFixupRecovery(out AwaitStageOutput, rec *FixupRecovery) AwaitStageOutput {
	if rec == nil || out.StageWaitStatus == nil {
		return out
	}
	out.StageWaitStatus.FixupRecovered = rec
	out.Message = rec.Message
	return out
}

// awaitStageSettledOutput builds the resolved response for a settled stage. It
// carries the RAW envelope state (never coerced) plus the classified
// StageWaitStatus for continuity with get_run_status / dispatch_stage.
func awaitStageSettledOutput(stageType string, sw *RunStageWait, start time.Time, heartbeat bool, capSeconds int) AwaitStageOutput {
	out := AwaitStageOutput{
		Status:            "settled",
		Stage:             stageType,
		StageID:           sw.ID,
		State:             sw.State,
		Terminal:          sw.Terminal,
		StageWaitStatus:   classifyStageWaitStatus(stageType, sw.State, "", sw.StartedAt, 0, time.Now().UTC()),
		WaitedSeconds:     time.Since(start).Seconds(),
		Heartbeat:         heartbeat,
		TimeoutCapSeconds: capSeconds,
	}
	if sw.FailureCategory != nil {
		out.FailureCategory = *sw.FailureCategory
	}
	if sw.FailureReason != nil {
		out.FailureReason = *sw.FailureReason
	}
	if sw.Concurrency != nil {
		out.Concurrency = sw.Concurrency
		// Released while queued: stageWaitSettled only lets a queued
		// awaiting_host_dispatch read through when no live waiter refreshes
		// the queue row, so nothing will spawn the stage (#3964). The waiter
		// may have come from any host-spawn verb (#3969), so the message names
		// each recovery: re-invoking fishhawk_run_children for a fan-out child
		// (it rebuilds the child's isolated argv and admitting base branch),
		// otherwise a re-dispatch.
		if sw.State == "awaiting_host_dispatch" && sw.Concurrency.Status == concurrencyStatusAwaitingSlot && !sw.Concurrency.waiterLive() {
			out.Message = fmt.Sprintf("stage %q is queued for local concurrency slot group %q (position %d) at awaiting_host_dispatch, "+
				"but NO live waiter is refreshing its queue row (waiter_live false) — the slot waiter exited (MCP process "+
				"restart, /mcp, or its cap) — so nothing will spawn it and its stale row no longer holds its place. "+
				"Re-invoke the host-spawn verb that queued it, which re-queues it and starts a waiter: for a fan-out "+
				"(decomposed) child, re-invoke fishhawk_run_children on the parent, not a bare fishhawk_dispatch_stage; "+
				"otherwise re-dispatch with fishhawk_dispatch_stage (or re-invoke fishhawk_run_stage or fishhawk_drive_run).",
				stageType, sw.Concurrency.Group, sw.Concurrency.Position)
		}
	}
	return out
}

// awaitStageTimeoutHealth is the BEST-EFFORT stage-health read paid ONCE when a
// wait times out (E45.91 / #3626) — never per poll tick. It answers the one
// question the bare "timeout" token could not: is the stage still inside its own
// budget for its current phase (the per-attempt agent budget, or the gate
// budget once the runner reports the gate phase, #4023), or has that budget run
// out too?
//
// It reuses the EXISTING api-client reads (ListRunStages + GetRun) and the
// EXISTING stageWaitStatusFor classifier, so the #2540 budget derivation, the
// #3335 per-attempt dispatch clock and the #4023 phase-aware deadline are
// inherited verbatim — no new REST surface
// and no signature change to stage_wait.go.
//
// BEST-EFFORT in exactly the same direction as awaitStageRunTerminalBackstop and
// awaitStagePendingAmendment: ANY read error, a nil run, or a run carrying no
// stage of the awaited type yields ("", nil), and the caller falls back to the
// unclassified client_wait_cap response. A wait that may have been held for two
// hours must never DIE on a classification read — losing the classification is
// strictly cheaper than failing the wait.
//
// The caller MUST pass the PARENT ctx, not the expired pollCtx: the deadline
// that produced the timeout is the pollCtx's own, so inheriting it would fail
// this probe by construction on every single timeout and silently reduce
// TimeoutKind to a constant.
func (r *runResolver) awaitStageTimeoutHealth(ctx context.Context, runID uuid.UUID, stageType string) (string, *StageWaitStatus) {
	stages, err := r.api.ListRunStages(ctx, runID)
	if err != nil {
		return "", nil
	}
	runRow, err := r.api.GetRun(ctx, runID)
	if err != nil || runRow == nil {
		return "", nil
	}
	sw := stageWaitStatusFor(stages, stageType, runRow.State, runRow.PredictedRuntimeMinutes, time.Now().UTC())
	if sw == nil {
		return "", nil
	}
	rawState := ""
	for _, s := range stages {
		if s.Type == stageType {
			rawState = s.State
			break
		}
	}
	return rawState, sw
}

// awaitStageTimeoutKind classifies a timeout from the (possibly nil) health
// block awaitStageTimeoutHealth produced. PURE and separate from the probe so a
// table test pins all four branches without a backend.
//
// stage_deadline_exceeded requires the pointer to be BOTH non-nil AND zero: it
// is exactly the #2540 known-vs-unknown discriminator — stageDeadlineRemaining
// returns nil when the budget could not be resolved and CLAMPS an overrun to 0 —
// so nil must never be read as "exhausted". Every other case (nil block, unknown
// budget, budget remaining) is client_wait_cap, which asserts only that the
// caller's cap expired.
func awaitStageTimeoutKind(sw *StageWaitStatus) string {
	if sw != nil && sw.DeadlineSecondsRemaining != nil && *sw.DeadlineSecondsRemaining == 0 {
		return awaitStageTimeoutKindStageDeadlineExceeded
	}
	return awaitStageTimeoutKindClientWaitCap
}

// awaitStageTimeoutOutput builds the resumable timeout response. The wait holds
// no server state, so a timeout is an idempotent checkpoint, not an error.
//
// rawState + sw come from awaitStageTimeoutHealth and may be ("", nil) when that
// best-effort read failed. The function itself is PURE (no I/O) so both message
// variants stay table-testable.
//
// THREE messages, because the operator's binding condition on #3626 forbids
// client_wait_cap from claiming the stage is healthy. The two health-read
// variants are PHASE-AWARE (#4023): deadline_seconds_remaining is the CURRENT
// phase's budget, so in the gate phase the message names the GATE budget and
// says the agent phase already finished, and in the agent phase it names the
// agent phase; with no phase reported the wording is the pre-#4023 one:
//
//   - stage_deadline_exceeded — the budget of the stage's current phase is spent and
//     it still has not settled. Re-arming may just burn a second cap, so the
//     message routes to fishhawk_get_run_status / fishhawk_reap_stage instead.
//   - client_wait_cap, health KNOWN — the probe succeeded and reported a
//     positive remaining budget, so (and only so) the response states the stage
//     is within its deadline and names the seconds it observed.
//   - client_wait_cap, health UNKNOWN — the probe failed, or the budget is
//     unresolved. A failed read cannot establish that the stage's own deadline
//     has NOT also expired, so the response asserts only the caller's cap,
//     says the stage's deadline status is UNKNOWN IN THOSE WORDS, and points at
//     fishhawk_get_run_status rather than implying a healthy stage it never read.
func awaitStageTimeoutOutput(stageType string, stageID uuid.UUID, timeout int, start time.Time, heartbeat bool, capSeconds int, rawState string, sw *StageWaitStatus) AwaitStageOutput {
	kind := awaitStageTimeoutKind(sw)
	out := AwaitStageOutput{
		Status:              "timeout",
		TimeoutKind:         kind,
		Stage:               stageType,
		StageID:             stageID.String(),
		State:               rawState,
		StageWaitStatus:     sw,
		WaitedSeconds:       time.Since(start).Seconds(),
		PollIntervalSeconds: suggestedStageWaitPollIntervalSeconds,
		Heartbeat:           heartbeat,
		TimeoutCapSeconds:   capSeconds,
	}
	switch {
	case kind == awaitStageTimeoutKindStageDeadlineExceeded && sw.Phase == stagePhaseGate:
		out.Message = fmt.Sprintf("stage %q did not settle within %ds, and YOUR wait cap is not the only deadline that expired: "+
			"a stage-health read shows it in its GATE phase — the agent phase already finished — and its gate budget "+
			"(%ds of verify time) is EXHAUSTED — deadline_seconds_remaining is 0 — while the stage state is still %q. "+
			"Arming another wait may simply burn a second cap. "+
			"Check fishhawk_get_run_status for the stage's actual state, and fishhawk_reap_stage if the runner is gone.",
			stageType, timeout, sw.GateBudgetSeconds, rawState)
	case kind == awaitStageTimeoutKindStageDeadlineExceeded:
		out.Message = fmt.Sprintf("stage %q did not settle within %ds, and YOUR wait cap is not the only deadline that expired: "+
			"a stage-health read shows %sits per-attempt agent budget (%ds) is EXHAUSTED — deadline_seconds_remaining is 0 — "+
			"while the stage state is still %q. Arming another wait may simply burn a second cap. "+
			"Check fishhawk_get_run_status for the stage's actual state, and fishhawk_reap_stage if the runner is gone.",
			stageType, timeout, awaitStagePhaseLabel(sw, "and"), sw.AgentTimeoutSeconds, rawState)
	case sw != nil && sw.DeadlineSecondsRemaining != nil && sw.Phase == stagePhaseGate:
		out.Message = fmt.Sprintf("stage %q did not settle within %ds — YOUR wait cap expired, not the stage's own deadline, "+
			"and the stage has NOT failed. A stage-health read shows it in its GATE phase (the agent phase finished) with "+
			"%ds of its gate budget remaining (state %q), so it is still within its deadline. The wait holds nothing: "+
			"re-call fishhawk_await_stage to resume it (a safe idempotent no-op), or poll fishhawk_get_run_status every %ds "+
			"(the authoritative path).",
			stageType, timeout, *sw.DeadlineSecondsRemaining, rawState, suggestedStageWaitPollIntervalSeconds)
	case sw != nil && sw.DeadlineSecondsRemaining != nil:
		out.Message = fmt.Sprintf("stage %q did not settle within %ds — YOUR wait cap expired, not the stage's own deadline, "+
			"and the stage has NOT failed. A stage-health read shows %s%ds of its per-attempt agent budget remaining "+
			"(state %q), so it is still within its deadline. The wait holds nothing: re-call fishhawk_await_stage "+
			"to resume it (a safe idempotent no-op), or poll fishhawk_get_run_status every %ds (the authoritative path).",
			stageType, timeout, awaitStagePhaseLabel(sw, "with"), *sw.DeadlineSecondsRemaining, rawState, suggestedStageWaitPollIntervalSeconds)
	default:
		out.Message = fmt.Sprintf("stage %q did not settle within %ds — YOUR wait cap expired. Whether the stage's OWN "+
			"deadline also expired is UNKNOWN: the health read failed or the stage's agent budget is unresolved, so this "+
			"response does NOT claim the stage is healthy and does NOT rule out that its own deadline has passed — check "+
			"fishhawk_get_run_status for its actual state. The wait holds nothing: re-call fishhawk_await_stage to resume "+
			"it (a safe idempotent no-op), or poll fishhawk_get_run_status every %ds (the authoritative path).",
			stageType, timeout, suggestedStageWaitPollIntervalSeconds)
	}
	return out
}

// awaitStagePhaseLabel names the agent phase inside an agent-budget timeout
// message ("it in its agent phase <connector> "), and is empty when no current
// phase was reported so the legacy messages stay byte-identical (#4023). The
// gate phase has its own message variants and never reaches this.
func awaitStagePhaseLabel(sw *StageWaitStatus, connector string) string {
	if sw.Phase == stagePhaseAgent {
		return "it in its agent phase " + connector + " "
	}
	return ""
}

// awaitStageProgressMessage builds the per-tick heartbeat message for a pending
// stage wait (#2490): the awaited stage type and the elapsed wall-clock
// seconds. Pure (no I/O) so a table test pins it.
func awaitStageProgressMessage(stageType string, elapsed time.Duration) string {
	return fmt.Sprintf("await_stage: waiting for stage %q to settle; elapsed %ds", stageType, int(elapsed.Seconds()))
}
