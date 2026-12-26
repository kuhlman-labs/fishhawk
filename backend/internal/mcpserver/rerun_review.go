package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// fishhawk_rerun_review (#4219) is the operator-reachable wrapper over
// POST /v0/runs/{run_id}/reviews/rerun: it re-runs a run's latest
// implement-review round when that round SETTLED WITH ZERO VERDICTS (every
// reviewer failed or was skipped). It is the recovery for the decomposed-parent
// review-coverage hold (review_coverage_incomplete): a round with no verdict
// covers no slice, and before this verb nothing could dispatch a second review
// of the SAME head. On a decomposed parent whose consolidated dispatch never
// started a round at all (the forge compare failed or was not wired), it starts
// the parent's FIRST consolidated round instead (#4282; rerun_of_sequence 0).
// When the run's newest conflict-resolution push has no review round (#4795),
// it starts a full-diff conflict_resolution round on that merge head instead
// (the conflict-head arm; round_origin conflict_resolution).
// Every refusal, the audit row and the dedup bypass live server-side
// (backend/internal/server/review_rerun.go); this tool validates the run id,
// passes the result through and names the follow-up wait.

// RerunReviewInput is the fishhawk_rerun_review input schema.
type RerunReviewInput struct {
	RunID string `json:"run_id" jsonschema:"the Fishhawk run UUID whose latest implement-review round settled with no verdict (for a decomposed parent, the PARENT run named by review_coverage_incomplete)"`
}

// RerunReviewResult mirrors the 200 body of POST /v0/runs/{run_id}/reviews/rerun
// (backend/internal/server/review_rerun.go::rerunReviewResponse). Every json
// tag MUST byte-match or the field silently decodes to its zero value (the
// #371 trap).
type RerunReviewResult struct {
	RunID            string `json:"run_id"`
	Stage            string `json:"stage" jsonschema:"the review-bearing stage the re-run targets: implement"`
	StageID          string `json:"stage_id" jsonschema:"the implement stage the re-run round reviews"`
	RerunOfSequence  int64  `json:"rerun_of_sequence" jsonschema:"the audit sequence of the verdict-less implement_review_started round that was re-run; 0 when this call started a decomposed parent's FIRST consolidated round (no earlier round existed)"`
	NewRoundSequence int64  `json:"new_round_sequence" jsonschema:"the audit sequence of the NEW implement_review_started round this call dispatched (its rerun_of names rerun_of_sequence; a first consolidated round carries no rerun_of)"`
	ConfiguredAgents int    `json:"configured_agents" jsonschema:"how many agent reviewers the re-run round was dispatched with"`
	// RoundOrigin, HeadSHA and RoundAlreadyStarted are set by the
	// conflict-head arm (#4795) only.
	RoundOrigin         string `json:"round_origin,omitempty" jsonschema:"conflict_resolution when the conflict-head arm started (or joined) a full-diff round on the merge head; absent otherwise"`
	HeadSHA             string `json:"head_sha,omitempty" jsonschema:"the merge head the conflict-head arm's round reviews"`
	RoundAlreadyStarted bool   `json:"round_already_started,omitempty" jsonschema:"true when the automatic conflict-resolution dispatch started the round first and this call joined it"`
}

// RerunReviewOutput is the tool response.
type RerunReviewOutput struct {
	Result     RerunReviewResult `json:"result"`
	Message    string            `json:"message" jsonschema:"what was re-run and what to do next"`
	NextAction *SuggestedAction  `json:"next_action,omitempty" jsonschema:"the follow-up wait: fishhawk_await_review on the implement stage, whose verdict clears a review_coverage_incomplete hold"`
}

// RerunReview re-runs the run's latest verdict-less implement-review round via
// POST /v0/runs/{run_id}/reviews/rerun (#4219), or starts a decomposed parent's
// FIRST consolidated round when it has none (#4282; the 200 then carries
// rerun_of_sequence 0). It lives here rather than in client.go, like
// resolve_concerns.go's method. 4xx/5xx surface as *apiError:
//   - 400 validation_failed (bad UUID)
//   - 401 authentication_required
//   - 403 run_token_forbidden, operator_agent_forbidden, insufficient_scope or
//     account_forbidden
//   - 404 run_not_found
//   - 409 no_review_round (no round, no unreviewed conflict-resolution head,
//     and not a decomposed parent),
//     review_round_in_flight, review_round_has_verdict or
//     review_rerun_ineligible (details.reason; the first-round path adds
//     reviewer_unwired, no_agent_reviewers, gating_authority,
//     consolidated_review_not_due, implement_stage_terminal,
//     advanced_past_review and forge_compare_unavailable; the conflict-head
//     arm adds superseded_by_fixup, conflict_head_moved and
//     conflict_base_unresolved, with details.conflict_resolution_sequence and
//     details.head_sha)
//   - 500 review_rerun_check_failed / review_rerun_audit_failed (nothing re-run)
//   - 502 review_rerun_not_started (recorded, but no round started;
//     details.reason — on the first-round path compare_failed,
//     fanin_verify_held with details.merge_candidate_state, or
//     round_not_started)
//   - 503 review_rerun_unconfigured
func (c *apiClient) RerunReview(ctx context.Context, runID uuid.UUID) (*RerunReviewResult, error) {
	var res RerunReviewResult
	if err := c.do(ctx, http.MethodPost, "/v0/runs/"+runID.String()+"/reviews/rerun", nil, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

// registerRerunReview wires the fishhawk_rerun_review tool (#4219).
//
// Auth: operator write tool. The endpoint requires write:runs and refuses a
// run-bound agent token and a delegated operator-agent token, so it cannot be
// called from inside a run or delegated.
func registerRerunReview(srv *mcp.Server, resolver *runResolver) {
	mcp.AddTool(srv, &mcp.Tool{
		Name: "fishhawk_rerun_review",
		Description: strings.TrimSpace(`
Use this when a run's latest implement-review round SETTLED WITH NO VERDICT —
every configured reviewer failed or was skipped (provider outage, quota) — and
you need a real agent review of the same head. The signature is
review_coverage_incomplete on a decomposed parent (fishhawk_merge_run status,
next_actions state, or a fishhawk_get_gate_view merge_readiness blocker whose
details.next_step is fishhawk_rerun_review): a round with no verdict covers no
slice, so the merge stays refused until a round records one.

It re-runs the run's LATEST implement-review round against the round's
recorded source (its head and base), appends a review_round_rerun_requested
audit row before dispatching, and starts a new round whose
implement_review_started carries rerun_of = the re-run round's sequence.
Advisory reviewers then run detached: await them with fishhawk_await_review
(stage=implement). A successful verdict clears the review-coverage hold.

FIRST ROUND. A decomposed parent whose consolidated dispatch never started a
round at all (the forge compare failed, or no forge was wired when the
orchestrator fired it) can retry through Advance. Once the consolidated PR
is open, this verb
starts the parent's FIRST consolidated implement-review round instead: it
records review_round_rerun_requested (rerun_of_sequence 0, first_round true)
and runs the same consolidated round the orchestrator runs (permission-drift
check, forge compare over the default ref and the consolidated branch, the
ADR-090 D5 fan-in verify hold, then the reviewers). The result then carries
rerun_of_sequence 0 and the new round's sequence; await it the same way. A
concurrent orchestrator dispatch of the same head dedups, so at most one round
starts. Its own refusals (review_rerun_ineligible, details.reason):
reviewer_unwired (restore the backend and retry or cancel the run),
no_agent_reviewers (a valid declaration with zero agents), gating_authority
(on a passed first-round head use plain confirmed fishhawk_rebase_run_branch
to request Advance), consolidated_review_not_due (the consolidated PR
is not open yet — await it), implement_stage_terminal, advanced_past_review,
forge_compare_unavailable.

CONFLICT-RESOLVED HEAD (#4795). A conflict-resolution pass pushes a merge
head that the automatic dispatch normally reviews in full; when it did not
(the dispatch failed, or skipped a docs-only resolution) this verb starts that
review. It fires when the run's newest conflict_resolution_pushed row has no
implement-review round at its merge head AND no implement round at any head
started after it — even when the pre-merge round carries verdicts, and even
with no prior round at all. It does not fire on a decomposed parent (that
takes the first-round path). It records review_round_rerun_requested
(rerun_of_sequence 0, round_origin conflict_resolution, head_sha,
conflict_resolution_sequence) and starts a full-diff round over the forge
compare base_ref...merge-head, with the resolution summary as an extra prompt
section. The result carries round_origin conflict_resolution and head_sha;
round_already_started true means the automatic dispatch won a race and this
call joined its round. Its refusals (review_rerun_ineligible, details.reason
plus details.conflict_resolution_sequence and head_sha): reviewer_unwired,
no_agent_reviewers, gating_authority, superseded_by_fixup (a fix-up was
triggered after the push), conflict_head_moved (a later recorded head, such as
a performed rebase, a reset or a fix-up push, differs from the merge head — the
PR no longer carries that head),
implement_stage_terminal, advanced_past_review, conflict_base_unresolved (the
conflict trigger's base branch is unreadable) and forge_compare_unavailable.
For conflict_base_unresolved and superseded_by_fixup, route
fishhawk_fixup_stage on the implement stage: its pushed head is reviewed.

ELIGIBILITY (each refusal is decided before anything is written):
  - the run has an implement-review round, or is a decomposed parent that
    takes the first-round path above (no_review_round otherwise)
  - every configured reviewer of that round has settled and no re-run or
    boot re-dispatch of it is pending (review_round_in_flight otherwise —
    await it; a round orphaned by a fishhawkd restart is closed with
    fishhawk_reconcile_reviews first)
  - the round recorded ZERO verdicts (review_round_has_verdict otherwise)
  - the round is advisory, a reviewer backend is wired, its source is
    known and still current (not superseded by a fix-up, the implement stage
    not terminal, the run not advanced past review) and its inputs are
    readable (trace bundle, forge compare) — review_rerun_ineligible
    otherwise; details.reason names which
A HUMAN operator only: the backend refuses a run-bound agent token
(run_token_forbidden) and a delegated operator-agent token
(operator_agent_forbidden).

A re-run against a provider that is still unavailable (e.g. quota exhausted)
fails again with another verdict-less round, which can itself be re-run.

Input:
  - run_id (required) — the run UUID (for a decomposed parent, the PARENT).

Response: {result{run_id, stage, stage_id, rerun_of_sequence,
new_round_sequence, configured_agents, round_origin?, head_sha?,
round_already_started?}, message, next_action}.

Tool errors (the backend refusal verbatim, plus a remedy hint):
  - invalid UUID (caught before the HTTP hop)
  - run_not_found (404)
  - run_token_forbidden / operator_agent_forbidden / insufficient_scope (403)
  - no_review_round / review_round_in_flight / review_round_has_verdict /
    review_rerun_ineligible (409)
  - review_rerun_not_started (502 — the request was recorded but no round
    started; details.reason names the failure. On the first-round path:
    compare_failed, round_not_started or fanin_verify_held. For the last,
    details.merge_candidate_state determines the next step. Even though
    no round started, the request may have written a verify trigger.)
    in_flight — ` + fanInFlightHint + `
    failed — ` + fanInFailedHint + `
    unverified — ` + fanInUnverifiedHint + `
    passed — ` + fanInPassedHint + `
    unreadable — ` + fanInReadHint + `
  - review_rerun_check_failed (500, for example an invalid pinned workflow
    or a failed state read). Restore readable inputs and retry.
`),
	}, resolver.rerunReview)
}

// rerunReview is the tool handler.
func (r *runResolver) rerunReview(ctx context.Context, _ *mcp.CallToolRequest, in RerunReviewInput) (*mcp.CallToolResult, RerunReviewOutput, error) {
	runUUID, err := uuid.Parse(in.RunID)
	if err != nil {
		return nil, RerunReviewOutput{}, fmt.Errorf("run_id %q is not a valid UUID: %w", in.RunID, err)
	}
	res, err := r.api.RerunReview(ctx, runUUID)
	if err != nil {
		var ae *apiError
		if errors.As(err, &ae) {
			hint := rerunReviewRefusalHint(ae.Code)
			if ae.Code == "review_rerun_not_started" && ae.Details["reason"] == "fanin_verify_held" {
				state, _ := ae.Details["merge_candidate_state"].(string)
				hint = "request recorded but no round started. " + fanInReviewHint(state)
			}
			if _, arm := ae.Details["conflict_resolution_sequence"]; arm {
				if reason, _ := ae.Details["reason"].(string); rerunConflictArmHint(reason) != "" {
					hint = rerunConflictArmHint(reason)
				}
			}
			if hint != "" {
				return nil, RerunReviewOutput{}, fmt.Errorf("rerun review: %w — %s", err, hint)
			}
		}
		return nil, RerunReviewOutput{}, fmt.Errorf("rerun review: %w", err)
	}
	if res.RunID == "" {
		res.RunID = runUUID.String()
	}
	// rerun_of_sequence 0 is the first-round path (#4282): no earlier round
	// existed, so the message must not claim a "round 0" was re-run.
	started := "re-ran implement-review round " + strconv.FormatInt(res.RerunOfSequence, 10) + " as round "
	precondition := "the re-run implement-review round was dispatched"
	switch {
	case res.RoundOrigin == "conflict_resolution" && res.RoundAlreadyStarted:
		started = "joined the conflict-resolution round already started on head " + res.HeadSHA + " (round "
		precondition = "the conflict-resolution implement-review round was dispatched"
	case res.RoundOrigin == "conflict_resolution":
		started = "started a full-diff conflict-resolution implement-review round on merge head " + res.HeadSHA + " (round "
		precondition = "the conflict-resolution implement-review round was dispatched"
	case res.RerunOfSequence == 0:
		started = "started the decomposed parent's FIRST consolidated implement-review round (no earlier round was dispatched) as round "
		precondition = "the parent's first consolidated implement-review round was dispatched"
	}
	roundRef := strconv.FormatInt(res.NewRoundSequence, 10)
	if res.RoundOrigin == "conflict_resolution" {
		roundRef += ")"
	}
	return nil, RerunReviewOutput{
		Result: *res,
		Message: started + roundRef + " with " + strconv.Itoa(res.ConfiguredAgents) +
			" configured reviewer(s). Await its verdict with fishhawk_await_review (stage=implement); a recorded verdict clears a review_coverage_incomplete hold, a round whose reviewers fail again can be re-run again.",
		NextAction: &SuggestedAction{
			Action:       "fishhawk_await_review",
			Params:       map[string]string{"run_id": res.RunID, "stage": "implement"},
			Precondition: precondition,
			Consumes:     consumesNone,
			Reason:       "await the round's verdict; a successful agent review clears the review-coverage hold",
		},
	}, nil
}

// Keep the registered tool and the state-specific refusal in sync.
const (
	fanInFlightHint     = "this call may have started the verify pass. Dispatch it if pending locally and await its report before checking for a review"
	fanInFailedHint     = "use fishhawk_rebase_run_branch with confirm:true, rerun_failed_verify:true and a reason only if the operator attributes the failure to infrastructure. For a real fan_in failure with repair budget use a non-agent operator credential for nondelegated fishhawk_fixup_stage with stage_id and operator_concern"
	fanInUnverifiedHint = "clear the blocker and use plain confirmed fishhawk_rebase_run_branch or retry fishhawk_rerun_review"
	fanInPassedHint     = "await Advance, use plain confirmed fishhawk_rebase_run_branch or retry fishhawk_rerun_review"
	fanInReadHint       = "inspect the server log and retry the read before acting"
)

func fanInReviewHint(state string) string {
	switch state {
	case "failed":
		return fanInFailedHint
	case "in_flight":
		return fanInFlightHint
	case "unverified":
		return fanInUnverifiedHint
	case "passed", "not_required":
		return fanInPassedHint
	default:
		return fanInReadHint
	}
}

// rerunReviewRefusalHint names the verb that resolves each re-run refusal, so
// the tool error tells the operator what to do instead of only what failed.
// Empty for a code with no specific remedy (the error is passed through
// verbatim). Pure so a table test pins it.
func rerunReviewRefusalHint(code string) string {
	switch code {
	case "no_review_round":
		return "no implement review was ever dispatched for this run and it is not a decomposed parent (only a parent's first consolidated round can be started here); there is nothing to re-run"
	case "review_round_in_flight":
		return "await the round with fishhawk_await_review (stage=implement); a round orphaned by a fishhawkd restart is closed with fishhawk_reconcile_reviews before it can be re-run"
	case "review_round_has_verdict":
		return "the round already recorded a reviewer verdict, so it needs no re-run; read it with fishhawk_get_gate_view"
	case "review_rerun_ineligible":
		return "details.reason names why this round cannot be re-run; a superseded or advanced round is reviewed by its successor, not re-run; on a decomposed parent with no round, use plain confirmed fishhawk_rebase_run_branch for gating_authority on a passed head, or await the consolidated PR for consolidated_review_not_due"
	case "review_rerun_not_started":
		return "the request was recorded (review_round_rerun_requested) but no round started; fix the cause named in details.reason and call fishhawk_rerun_review again"
	case "review_rerun_check_failed":
		return "check the pinned workflow and restore readable review state before retrying"
	}
	return ""
}

// rerunConflictArmHint is the remedy for a conflict-head arm refusal (#4795),
// keyed by details.reason; it replaces the generic review_rerun_ineligible
// hint when the refusal carries details.conflict_resolution_sequence. Empty
// for a reason with no arm-specific remedy. Pure so a table test pins it.
func rerunConflictArmHint(reason string) string {
	switch reason {
	case "conflict_base_unresolved":
		return "the conflict-resolution trigger's base branch could not be read, so the full base...merge-head compare has no base; route fishhawk_fixup_stage on the implement stage: its pushed head is reviewed"
	case "superseded_by_fixup":
		return "a fix-up was triggered after the conflict-resolution push, so its head supersedes the merge head; await the fix-up, or route fishhawk_fixup_stage on the implement stage: its pushed head is reviewed"
	case "conflict_head_moved":
		return "the run branch moved after the conflict-resolution push (a later recorded head such as a rebase, reset, fix-up push, vouched commit or acceptance-scenario push), so the PR no longer carries that merge head; the new head's own review applies — read it with fishhawk_get_gate_view"
	}
	return ""
}
