package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// fishhawk_hold_dispatch (E110.50 / #5486) is the operator wrapper over POST
// /v0/runs/{run_id}/dispatch-hold: it sets or clears a per-run DISPATCH HOLD.
// The backend records the hold on the run's own audit chain as an EPISODE
// (run_dispatch_hold_set / run_dispatch_hold_cleared; a clear releases the
// episode it observed, #4762) and enforces it at the host-dispatch marker for the run and for every run below
// it in its decomposed_from / parent_run_id ancestry (at most 8 hops), so it
// binds every spawner: the host dispatcher, a queued slot waiter re-POSTing
// the marker, run_children, drive_run, run_stage and a hand
// fishhawk_dispatch_stage. Every refusal and the audit row live server-side
// (backend/internal/server/run_dispatch_hold.go); this tool validates the
// input before any HTTP, passes the result through and names the follow-up.
//
// A set may carry until_merged (#4762): run ids or PR numbers in the held
// run's repository. The backend resolves them at set time and clears the hold
// itself once every target merged; the list is validated here first and sent
// only through SetRunDispatchHoldUntilMerged, so a plain set keeps its exact
// {action, reason} body.
//
// Watch-set holds (E116.5 / #5714, ADR-151 D2(a)) add an expiry for any hold
// (expires_in_minutes), renew, evidence_paths, the episode_sequence
// compare-and-swap, the clear authority on a watch-protected episode and the
// supersede rule. Every new field is validated here first with the backend's
// bounds (re-checked server-side) and sent through PostRunDispatchHold, whose
// body omits every unset member, so a plain set or clear keeps its exact
// {action, reason} body.
//
// The hold reason is operator free text. It rides only the reason data
// fields; no next_step or message embeds it.

// The hold verb's actions and its reason bound (the backend's
// promoteReasonMax, re-checked server-side).
const (
	holdDispatchActionSet   = "set"
	holdDispatchActionClear = "clear"
	holdDispatchActionRenew = "renew"
	holdDispatchReasonMax   = 1000
	// holdDispatchUntilMergedMax is the backend's untilMergedMaxTargets,
	// re-checked server-side.
	holdDispatchUntilMergedMax = 10
	// The backend's expiry and evidence bounds (holdExpiresMinMinutes,
	// holdExpiresMaxMinutes, holdEvidenceMaxPaths, holdEvidencePathMaxBytes;
	// approver-accepted plan choices, #5714 Q5), re-checked server-side.
	holdDispatchExpiresMin       = 1
	holdDispatchExpiresMax       = 1440
	holdDispatchEvidenceMaxPaths = 20
	holdDispatchEvidencePathMax  = 512
)

// HoldDispatchInput is the fishhawk_hold_dispatch input schema.
type HoldDispatchInput struct {
	RunID  string `json:"run_id" jsonschema:"the UUID of the run to hold or release. A hold on a decomposed parent also parks every child run's later waves"`
	Action string `json:"action,omitempty" jsonschema:"set (default) parks every new host dispatch of the run and its decomposition descendants; clear releases the run's own hold; renew replaces an active hold's expiry with now plus expires_in_minutes"`
	Reason string `json:"reason" jsonschema:"required: why the run's dispatches are held or released. Recorded on the audit row; at most 1000 bytes after trimming"`
	// UntilMerged is the optional release condition of a set (#4762). nil
	// (absent) is a plain manual-clear hold; a non-nil empty list is refused,
	// never treated as absent.
	UntilMerged []string `json:"until_merged,omitempty" jsonschema:"optional, action set only: 1 to 10 run UUIDs or PR numbers ('#123' or '123') in the held run's repository. The hold releases itself once every named target merged. An empty list is refused; omit the field for a plain hold"`
	// ExpiresInMinutes is the optional expiry of a set and the REQUIRED new
	// expiry of a renew (#5714). nil is absent.
	ExpiresInMinutes *int `json:"expires_in_minutes,omitempty" jsonschema:"optional on set, required on renew, refused on clear: 1 to 1440. The hold lapses (stops binding, with no further write) that many minutes from now; a renew REPLACES the current expiry with now plus this and is refused when that would end the hold sooner"`
	// EvidencePaths is the optional evidence of a set (#5714). nil is
	// absent; a non-nil empty list is refused, never treated as absent.
	EvidencePaths []string `json:"evidence_paths,omitempty" jsonschema:"optional, action set only: 1 to 20 repo-relative paths (each at most 512 bytes; no leading '/', backslash, control byte or '..' segment) citing why the run is held. A watch set needs these or until_merged"`
	// EpisodeSequence is the compare-and-swap of a clear or renew (#5714).
	// nil is absent.
	EpisodeSequence *int64 `json:"episode_sequence,omitempty" jsonschema:"optional on clear and renew (required for the watch), refused on set: the dispatch_hold.audit_sequence of the hold episode you mean. When a different episode is current the act records nothing (changed false) and dispatch_hold names the current one"`
}

// HoldDispatchOutput is the tool response: the backend's 200 body plus the
// follow-up.
type HoldDispatchOutput struct {
	RunID                   string           `json:"run_id" jsonschema:"the run the verb acted on"`
	Action                  string           `json:"action" jsonschema:"set, clear or renew"`
	Changed                 bool             `json:"changed" jsonschema:"true when a row was recorded; false on a no-op (set while already held, clear while this run carries no hold of its own, or a clear or renew whose episode_sequence names an episode that is no longer current)"`
	DispatchHold            *RunDispatchHold `json:"dispatch_hold,omitempty" jsonschema:"the run's EFFECTIVE hold after the act (its own, or an ancestor's with inherited true); omitted when the run is no longer held"`
	DispatchHoldUnavailable bool             `json:"dispatch_hold_unavailable,omitempty" jsonschema:"true when the act was recorded but the effective hold after it could not be read; re-read it with fishhawk_get_run_status"`
	AuditSequence           int64            `json:"audit_sequence,omitempty" jsonschema:"the sequence of the recorded run_dispatch_hold_set / run_dispatch_hold_cleared / run_dispatch_hold_renewed row; absent on a no-op"`
	NoticeSequence          int64            `json:"notice_sequence,omitempty" jsonschema:"the crew sequence of the mandatory operator notice the act owed (a watch-protected hold's acts), sent inline"`
	NoticeUnavailable       bool             `json:"notice_unavailable,omitempty" jsonschema:"true when the act owed a mandatory notice that could not be sent now; the act stands and the backend's sweep retries the notice"`
	NextStep                string           `json:"next_step" jsonschema:"what happens next and what to do"`

	// untilMergedGiven records that the call carried until_merged, so the
	// pure next_step can say when the condition was NOT applied. Not on the
	// wire.
	untilMergedGiven bool
}

// registerHoldDispatch wires the fishhawk_hold_dispatch tool (E110.50 /
// #5486), beside the queue controls.
//
// Auth: operator write tool. The endpoint requires write:runs and refuses a
// run-bound agent token; a delegated operator-agent token is admitted, since
// a hold only stops or resumes host dispatch and grants no gate act. Since
// #5714 an agent is refused the clear (and an expiring or until_merged
// supersede) of a WATCH-PROTECTED episode: that needs the clear authority.
func registerHoldDispatch(srv *mcp.Server, resolver *runResolver) {
	mcp.AddTool(srv, &mcp.Tool{
		Name: "fishhawk_hold_dispatch",
		Description: strings.TrimSpace(`
Use this when a run's NEXT dispatch must wait for the operator — typically a
decomposition wave that must not spawn until you have reviewed or merged its
predecessor, or a queued stage that should leave its concurrency queue. The
signature is a run whose next stage (or next child wave) is parked at
awaiting_host_dispatch and would be spawned by the host dispatcher on its
next tick.

What the hold binds: the backend enforces it at the host-dispatch marker, so
it binds EVERY spawner — the host dispatcher, a queued concurrency-slot waiter
re-posting the marker, fishhawk_run_children, fishhawk_drive_run,
fishhawk_run_stage and a hand fishhawk_dispatch_stage. It covers the run and
every decomposition descendant (a hold on a decomposed parent parks each
child's later waves). It never stops an in-flight stage: a running or
dispatched stage continues. The marker answers 409 run_dispatch_held; the host
dispatcher refuses run_dispatch_held before any reservation, act, marker or
spawn. This verb is the explicit operator override: there is no per-dispatch
bypass, so a held run dispatches again only after action clear.

ELIGIBILITY (each refusal is decided before anything is written):
  - an operator action: the backend requires write:runs and refuses a
    run-bound agent token (run_token_forbidden)
  - action set on a terminal run is refused (run_terminal); clear is always
    allowed
  - a set while already held, or a clear while the run carries no hold of its
    own, is a no-op (changed false) that records nothing; EXCEPT a non-watch
    set over a watch-protected episode, which supersedes it (SUPERSEDE below)
  - clear releases only the run's OWN hold: when the run still inherits an
    ancestor's hold, dispatch_hold names that ancestor (held_run_id); clear it
    there. When that ancestor is outside your visibility, dispatch_hold is
    exactly {held: true, inherited: true}: the ancestor is not named and only
    a caller who can see it can clear it
  - a clear releases the hold EPISODE it observed: when a newer hold landed in
    between, the clear records nothing (changed false) and dispatch_hold names
    the newer hold (its audit_sequence)

RELEASE CONDITION until_merged (optional, set only): name 1 to 10 targets,
run UUIDs or PR numbers ('#123' or '123') in the held run's repository. The
backend resolves them at set time (a PR resolves to the newest run carrying
it) and records them on the hold; once EVERY target has merge evidence it
clears the hold itself (reason until_merged_satisfied, actor
system:dispatch-hold). An already-merged target counts as satisfied.
dispatch_hold.until_merged shows each target's state (pending, merged,
unsatisfiable, unknown). A target that can no longer merge (its run cancelled
or failed, or its PR closed without merge) leaves the hold SET: it is listed in
until_merged_unsatisfiable and pages the operator once
(dispatch_hold_until_merged_unsatisfiable); clear the hold by hand or revive
the target. A set on an already-held run does NOT apply until_merged; clear
and re-set to change the release condition. Target refusals (422
until_merged_target_invalid, nothing recorded; details.targets names each ref
with its reason and remedy):
  - not_found — no such run in this run's account and repository
  - no_run_for_pr_in_repository — no Fishhawk run carries that PR (name the
    run id instead)
  - lineage — the run itself, an ancestor, a descendant or a sibling slice
    (the hold would never release)
  - decomposition_child — name the parent run, whose consolidated PR merges
  - cannot_merge — the target is already unsatisfiable
  - already_merged — EVERY target already merged (nothing to wait for)

EXPIRY (optional on set; any setter): expires_in_minutes 1 to 1440. At
dispatch_hold.expires_at the hold LAPSES: it stops binding with no further
write, and the backend then records a system release (reason expired). RENEW
(action renew, expires_in_minutes required) REPLACES the active hold's expiry
with now plus N. It is refused when the hold has no expiry or no active hold
exists (dispatch_hold_not_renewable), after the expiry (dispatch_hold_expired),
when it would end the hold sooner than its current expiry
(dispatch_hold_renew_shortens), or when the reason repeats the set reason or an
earlier renewal's (dispatch_hold_reason_not_fresh).

EPISODE CAS: episode_sequence (clear and renew; refused on set) names the hold
episode you mean (dispatch_hold.audit_sequence). When another episode is
current, nothing is recorded (changed false) and dispatch_hold names it.

WATCH-SET HOLDS (the Officer of the Watch seat, ADR-151 D2(a)):
  - a watch set needs a release condition (expires_in_minutes or
    until_merged) and evidence (until_merged or evidence_paths); it is refused
    on a run whose lineage reaches a hotfix campaign item (re-checked on
    renew) or cannot be resolved
  - one watch hold time budget per delay key (the NEAREST campaign item's
    campaign, or the lineage root of a run outside every campaign): each
    multiple of the seat's delay threshold the summed hold time crosses
    escalates to the captain once
  - one new episode per human clear: after a human clears a watch-protected
    episode the watch may set the run ONCE more, with a reason that differs
    from the cleared episode's set and renewal reasons
    (watch_hold_reason_not_fresh); a further watch set is refused until the
    next human clear (watch_hold_reset_limit)
  - the watch clears or renews ONLY its own seat generation's episodes, and
    must pass episode_sequence
  - an inherited watch hold never parks a run whose own lineage resolves to a
    hotfix item; the walk continues to the next ancestor's hold
  - every act on a watch-protected episode, and every release or supersede of
    one, owes the operator a crew notice (notice_sequence; notice_unavailable
    when it could not be sent now: the act stands and the backend retries)

WHO MAY CLEAR A WATCH-PROTECTED EPISODE (a watch set, or a supersede of one):
  - the watch seat generation that set it
  - the forge-verified sitting captain
  - a human meeting EVERY declared leg of one approval gate of the held run
    (members, min_permission, member_of, approvers and not, including
    not:author)
  - a captain-tier human (the repository's rule on its default branch). When
    that rule declares no members, min_permission or member_of and carries no
    legacy approvers gate, the captain tier is trivially met, so ANY human
    passing the credential gate may clear: an accepted trade-off
  - every human leg needs a write:approvals token or a browser session; a
    write:runs-only token is refused (dispatch_hold_clear_forbidden,
    details.required_scope write:approvals)
  - NEVER an agent: an operator-agent clear is refused
    dispatch_hold_clear_forbidden and records one deduplicated
    run_dispatch_hold_clear_refused row. A non-watch renew of a
    watch-protected episode needs the same authority
    (dispatch_hold_renew_forbidden)

SUPERSEDE: a non-watch set on a run whose active episode is watch-protected
does not no-op: it records a NEW episode that supersedes it and releases the
watch episode (reason superseded); the run stays held throughout. The new
episode INHERITS the clear protection. Without the clear authority it may carry
NO expires_in_minutes and NO until_merged (dispatch_hold_supersede_forbidden;
supersede without them, or clear as an authorized human). So a supersede by an
operator agent creates an INDEFINITE, clear-protected operator hold that the
agent itself can neither clear nor shorten: only an authorized human clear
ends it.

Input:
  - run_id (required) — the run UUID.
  - action (optional) — set (default), clear or renew.
  - reason (required) — why; recorded on the audit row (at most 1000 bytes).
  - until_merged (optional, set only) — the release condition above.
  - expires_in_minutes (set: optional; renew: required) — 1 to 1440.
  - evidence_paths (optional, set only) — 1 to 20 repo-relative paths.
  - episode_sequence (optional on clear and renew) — the episode CAS.

Response: {run_id, action, changed, dispatch_hold, dispatch_hold_unavailable,
audit_sequence, notice_sequence, notice_unavailable, next_step}.
dispatch_hold is the run's EFFECTIVE hold after the act (setter, expires_at
and evidence_paths included). After a clear, an expiry or an until_merged
release that leaves no hold, the host dispatcher spawns the parked stage on
its next tick.

Tool errors (the backend refusal verbatim, plus a remedy hint):
  - invalid UUID, unknown action, a blank or over-long reason, an
    until_merged that is empty, over 10 entries, holds a malformed ref or
    rides on clear or renew, an expires_in_minutes outside 1..1440 or on
    clear (or missing on renew), an evidence_paths that is empty, over 20
    entries, holds a malformed path or rides on clear or renew, or an
    episode_sequence on set or below 1 (caught before the HTTP hop)
  - run_not_found (404)
  - run_token_forbidden / insufficient_scope (403)
  - dispatch_hold_clear_forbidden / dispatch_hold_renew_forbidden /
    dispatch_hold_supersede_forbidden / watch_hold_not_owned (403)
  - watch_seat_retired (401)
  - run_terminal, dispatch_hold_not_renewable, dispatch_hold_expired,
    dispatch_hold_reason_not_fresh, dispatch_hold_renew_shortens,
    watch_hold_hotfix_item, watch_hold_lineage_unresolved,
    watch_hold_reset_limit, watch_hold_reason_not_fresh (409)
  - until_merged_target_invalid, watch_hold_release_condition_required,
    watch_hold_evidence_required (422 — nothing recorded)
  - dispatch_hold_failed (500 — nothing recorded)
  - dispatch_hold_unavailable, dispatch_hold_clear_unevaluable,
    watch_hold_lineage_unavailable, watch_seat_unverifiable (503 — nothing
    recorded)
`),
	}, resolver.holdDispatch)
}

// validateHoldDispatchInput checks the input before any HTTP: the run UUID,
// the action (default set; set, clear or renew), the trimmed reason
// (1..1000 bytes) and every optional member with the backend's rules
// (parseRunDispatchHoldBody): until_merged (set only, 1..10 run UUIDs or PR
// numbers), expires_in_minutes (1..1440; refused on clear, required on
// renew), evidence_paths (set only, 1..20 repo-relative paths) and
// episode_sequence (clear or renew, positive). It returns the parsed run id
// and the body to send.
func validateHoldDispatchInput(in HoldDispatchInput) (uuid.UUID, runDispatchHoldBody, error) {
	runUUID, err := uuid.Parse(in.RunID)
	if err != nil {
		return uuid.Nil, runDispatchHoldBody{}, fmt.Errorf("run_id %q is not a valid UUID: %w", in.RunID, err)
	}
	action := strings.TrimSpace(in.Action)
	if action == "" {
		action = holdDispatchActionSet
	}
	if action != holdDispatchActionSet && action != holdDispatchActionClear && action != holdDispatchActionRenew {
		return uuid.Nil, runDispatchHoldBody{}, fmt.Errorf("action %q is not valid: use set (park the run's new dispatches), clear (release its own hold) or renew (replace its hold's expiry)", in.Action)
	}
	reason := strings.TrimSpace(in.Reason)
	if reason == "" {
		return uuid.Nil, runDispatchHoldBody{}, errors.New("reason is required: say why this run's dispatches are held, released or renewed (it is recorded on the audit row)")
	}
	if len(reason) > holdDispatchReasonMax {
		return uuid.Nil, runDispatchHoldBody{}, fmt.Errorf("reason is %d bytes after trimming; it must be at most %d", len(reason), holdDispatchReasonMax)
	}
	body := runDispatchHoldBody{Action: action, Reason: reason}
	if in.UntilMerged != nil {
		if err := validateHoldDispatchUntilMerged(action, in.UntilMerged); err != nil {
			return uuid.Nil, runDispatchHoldBody{}, err
		}
		body.UntilMerged = in.UntilMerged
	}
	if in.ExpiresInMinutes != nil {
		if action == holdDispatchActionClear {
			return uuid.Nil, runDispatchHoldBody{}, errors.New("expires_in_minutes is a release condition of a set or a renew; a clear takes none (drop expires_in_minutes)")
		}
		if n := *in.ExpiresInMinutes; n < holdDispatchExpiresMin || n > holdDispatchExpiresMax {
			return uuid.Nil, runDispatchHoldBody{}, fmt.Errorf("expires_in_minutes is %d; it must be %d to %d", n, holdDispatchExpiresMin, holdDispatchExpiresMax)
		}
		n := *in.ExpiresInMinutes
		body.ExpiresInMinutes = &n
	} else if action == holdDispatchActionRenew {
		return uuid.Nil, runDispatchHoldBody{}, errors.New("a renew needs expires_in_minutes: the hold's new expiry is now plus that many minutes (1 to 1440)")
	}
	if in.EvidencePaths != nil {
		if err := validateHoldDispatchEvidencePaths(action, in.EvidencePaths); err != nil {
			return uuid.Nil, runDispatchHoldBody{}, err
		}
		body.EvidencePaths = in.EvidencePaths
	}
	if in.EpisodeSequence != nil {
		if action == holdDispatchActionSet {
			return uuid.Nil, runDispatchHoldBody{}, errors.New("episode_sequence names the hold episode a clear or renew acts on; a set takes none (drop episode_sequence)")
		}
		if *in.EpisodeSequence <= 0 {
			return uuid.Nil, runDispatchHoldBody{}, fmt.Errorf("episode_sequence is %d; it must be a positive set sequence (dispatch_hold.audit_sequence)", *in.EpisodeSequence)
		}
		seq := *in.EpisodeSequence
		body.EpisodeSequence = &seq
	}
	return runUUID, body, nil
}

// validateHoldDispatchEvidencePaths checks a PRESENT evidence_paths list the
// way the backend's parseHoldEvidencePaths does: set only, non-empty (an
// empty list is never treated as absent), at most 20 entries, each a
// repo-relative path of 1..512 bytes with no leading '/', no backslash, no
// control byte and no '..' segment.
func validateHoldDispatchEvidencePaths(action string, paths []string) error {
	if action != holdDispatchActionSet {
		return fmt.Errorf("evidence_paths is evidence of a set; a %s takes none (drop evidence_paths)", action)
	}
	if len(paths) == 0 || len(paths) > holdDispatchEvidenceMaxPaths {
		return fmt.Errorf("evidence_paths names %d paths; it must hold 1 to %d (omit the field for none)", len(paths), holdDispatchEvidenceMaxPaths)
	}
	for i, p := range paths {
		if msg := holdDispatchEvidencePathInvalid(p); msg != "" {
			return fmt.Errorf("evidence_paths[%d] %s", i, msg)
		}
	}
	return nil
}

// holdDispatchEvidencePathInvalid mirrors the backend's
// holdEvidencePathInvalid: why p is not a valid evidence path, or "".
func holdDispatchEvidencePathInvalid(p string) string {
	switch {
	case p == "":
		return "is empty"
	case len(p) > holdDispatchEvidencePathMax:
		return fmt.Sprintf("is %d bytes; at most %d are allowed", len(p), holdDispatchEvidencePathMax)
	case strings.HasPrefix(p, "/"):
		return "must be repo-relative (no leading '/')"
	case strings.Contains(p, `\`):
		return "must not contain a backslash"
	}
	for _, b := range []byte(p) {
		if b < 0x20 || b == 0x7f {
			return "must not contain a control byte"
		}
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == ".." {
			return "must not contain a '..' segment"
		}
	}
	return ""
}

// validateHoldDispatchUntilMerged checks a PRESENT until_merged list the way
// the backend's parseUntilMergedRefs does: set only, non-empty (an empty list
// is never treated as absent), at most 10 entries, each a run UUID or a
// positive PR number ('#123' or '123').
func validateHoldDispatchUntilMerged(action string, refs []string) error {
	if action != holdDispatchActionSet {
		return fmt.Errorf("until_merged is a release condition of a set; a %s takes none (drop until_merged, or use action set)", action)
	}
	if len(refs) == 0 {
		return errors.New("until_merged must not be empty: name at least one run id or PR number, or omit the field for a plain hold")
	}
	if len(refs) > holdDispatchUntilMergedMax {
		return fmt.Errorf("until_merged names %d targets; at most %d are allowed", len(refs), holdDispatchUntilMergedMax)
	}
	for _, ref := range refs {
		if !holdDispatchUntilMergedRefValid(ref) {
			return fmt.Errorf("until_merged entry %q is neither a run id nor a PR number ('#123' or '123')", ref)
		}
	}
	return nil
}

// holdDispatchUntilMergedRefValid mirrors the backend's parseUntilMergedRef.
func holdDispatchUntilMergedRefValid(ref string) bool {
	ref = strings.TrimSpace(ref)
	if _, err := uuid.Parse(ref); err == nil {
		return true
	}
	n, err := strconv.Atoi(strings.TrimPrefix(ref, "#"))
	return err == nil && n > 0
}

// holdDispatch is the tool handler.
func (r *runResolver) holdDispatch(ctx context.Context, _ *mcp.CallToolRequest, in HoldDispatchInput) (*mcp.CallToolResult, HoldDispatchOutput, error) {
	runUUID, body, err := validateHoldDispatchInput(in)
	if err != nil {
		return nil, HoldDispatchOutput{}, err
	}
	res, err := r.api.PostRunDispatchHold(ctx, runUUID, body)
	if err != nil {
		var ae *apiError
		if errors.As(err, &ae) {
			if hint := holdDispatchRefusalHint(ae.Code); hint != "" {
				return nil, HoldDispatchOutput{}, fmt.Errorf("hold dispatch: %w — %s", err, hint)
			}
		}
		return nil, HoldDispatchOutput{}, fmt.Errorf("hold dispatch: %w", err)
	}
	out := HoldDispatchOutput{
		RunID:                   res.RunID,
		Action:                  res.Action,
		Changed:                 res.Changed,
		DispatchHold:            res.DispatchHold,
		DispatchHoldUnavailable: res.DispatchHoldUnavailable,
		AuditSequence:           res.AuditSequence,
		NoticeSequence:          res.NoticeSequence,
		NoticeUnavailable:       res.NoticeUnavailable,
		untilMergedGiven:        in.UntilMerged != nil,
	}
	if out.RunID == "" {
		out.RunID = runUUID.String()
	}
	if out.Action == "" {
		out.Action = body.Action
	}
	out.NextStep = holdDispatchNextStep(out)
	return nil, out, nil
}

// holdDispatchRedactedInheritedClause completes a next_step for the redacted
// hold shape {held, inherited} (E116.46 / #6198): the ancestor is outside
// the caller's visibility and is not named.
const holdDispatchRedactedInheritedClause = "an operator dispatch hold from an ancestor run outside your visibility; the ancestor is not named (dispatch_hold is {held, inherited} only), so this run's new dispatches stay parked. It can be cleared only on that ancestor, by a caller who can see it (fishhawk_hold_dispatch action clear there); do not dispatch past it."

// holdDispatchNextStep names what happens next. It is built from ids, flags
// and sequences only: the operator's reason, the evidence paths and the
// expiry timestamp never enter it. Pure so a table test pins it. A
// notice_unavailable act gets the retry sentence appended.
func holdDispatchNextStep(out HoldDispatchOutput) string {
	next := holdDispatchNextStepBase(out)
	if out.NoticeUnavailable {
		next += " The act owed a mandatory notice that could not be sent now (notice_unavailable); the act stands and the backend's sweep retries the notice, so no action is needed."
	}
	return next
}

// holdDispatchNextStepBase is holdDispatchNextStep without the notice suffix.
func holdDispatchNextStepBase(out HoldDispatchOutput) string {
	if out.DispatchHoldUnavailable {
		done := "Nothing was recorded"
		if out.Changed {
			done = fmt.Sprintf("The %s was recorded (audit sequence %d)", out.Action, out.AuditSequence)
		}
		return fmt.Sprintf("%s, but run %s's effective dispatch hold could not be read afterwards; re-read it with fishhawk_get_run_status (run.dispatch_hold) before relying on it. The dispatch marker and the host dispatcher both refuse while the hold is unreadable.",
			done, out.RunID)
	}
	hold := out.DispatchHold
	if out.Action == holdDispatchActionRenew {
		if out.Changed {
			return fmt.Sprintf("Dispatch hold on run %s renewed (audit sequence %d): dispatch_hold.expires_at is its new expiry, after which the hold lapses on its own. Renew again before then with a fresh reason, or release it early with fishhawk_hold_dispatch action clear.",
				out.RunID, out.AuditSequence)
		}
		if hold.redacted() {
			return fmt.Sprintf("Run %s's hold was not renewed: the run carries no current hold of its own to renew, and it inherits %s Nothing was recorded.",
				out.RunID, holdDispatchRedactedInheritedClause)
		}
		if hold != nil {
			return fmt.Sprintf("Run %s's hold was not renewed: the episode you named is no longer current; dispatch_hold names the current hold (audit sequence %d). Nothing was recorded. Re-read it with fishhawk_get_run_status and renew that episode only if it should be extended.",
				out.RunID, hold.AuditSequence)
		}
		return fmt.Sprintf("Run %s's hold was not renewed and the run is no longer held; nothing was recorded.", out.RunID)
	}
	if out.Action == holdDispatchActionSet {
		if out.Changed && out.untilMergedGiven {
			return fmt.Sprintf("Dispatch hold set on run %s (audit sequence %d) with an until_merged release condition. Every new host dispatch of this run and its decomposition descendants is refused with run_dispatch_held until every named target merges; then the backend clears the hold itself (reason until_merged_satisfied). dispatch_hold.until_merged shows each target's state; a target that can no longer merge keeps the hold set and pages you. Release it early with fishhawk_hold_dispatch action clear.",
				out.RunID, out.AuditSequence)
		}
		if out.Changed && hold != nil && hold.ExpiresAt != nil {
			return fmt.Sprintf("Dispatch hold set on run %s (audit sequence %d) with an expiry. Every new host dispatch of this run and its decomposition descendants is refused with run_dispatch_held until dispatch_hold.expires_at, when the hold lapses on its own; in-flight stages continue. Extend it with fishhawk_hold_dispatch action renew, or release it early with action clear.",
				out.RunID, out.AuditSequence)
		}
		if out.Changed {
			return fmt.Sprintf("Dispatch hold set on run %s (audit sequence %d). Every new host dispatch of this run and its decomposition descendants is refused with run_dispatch_held; in-flight stages continue. Release it with fishhawk_hold_dispatch action clear.",
				out.RunID, out.AuditSequence)
		}
		if out.untilMergedGiven {
			return fmt.Sprintf("Run %s already carries its own dispatch hold; nothing was recorded and the until_merged condition was NOT applied. To change the release condition, clear the hold with fishhawk_hold_dispatch action clear and re-set it with until_merged.", out.RunID)
		}
		return fmt.Sprintf("Run %s already carries its own dispatch hold; nothing was recorded. Release it with fishhawk_hold_dispatch action clear.", out.RunID)
	}
	if hold.redacted() {
		// E116.46 / #6198: the redacted shape {held, inherited} names no
		// held run and no audit sequence, so every clear arm that would name
		// them renders the inherited-hold wording instead.
		prefix := fmt.Sprintf("Run %s carried no dispatch hold of its own; nothing was recorded.", out.RunID)
		if out.Changed {
			prefix = fmt.Sprintf("Run %s's own dispatch hold is cleared (audit sequence %d).", out.RunID, out.AuditSequence)
		}
		return fmt.Sprintf("%s It still inherits %s", prefix, holdDispatchRedactedInheritedClause)
	}
	if hold != nil && hold.Inherited {
		prefix := fmt.Sprintf("Run %s carried no dispatch hold of its own; nothing was recorded.", out.RunID)
		if out.Changed {
			prefix = fmt.Sprintf("Run %s's own dispatch hold is cleared (audit sequence %d).", out.RunID, out.AuditSequence)
		}
		return fmt.Sprintf("%s It still inherits the hold on ancestor run %s (held_run_id), so its dispatches stay parked; clear that hold with fishhawk_hold_dispatch run_id %s action clear.",
			prefix, hold.HeldRunID, hold.HeldRunID)
	}
	if hold != nil && !out.Changed {
		return fmt.Sprintf("Run %s's hold was not cleared: a newer hold (audit sequence %d) landed; your clear did not release it. Nothing was recorded. Re-read it with fishhawk_get_run_status, and clear again only if that newer hold should go.",
			out.RunID, hold.AuditSequence)
	}
	if hold != nil {
		return fmt.Sprintf("Run %s is still held (held_run_id %s); re-read it with fishhawk_get_run_status before clearing again.", out.RunID, hold.HeldRunID)
	}
	if out.Changed {
		return fmt.Sprintf("Dispatch hold cleared on run %s (audit sequence %d). The host dispatcher spawns the run's parked stage on its next tick; no further action is needed.",
			out.RunID, out.AuditSequence)
	}
	return fmt.Sprintf("Run %s carried no dispatch hold; nothing was recorded. Its dispatches are not held.", out.RunID)
}

// holdDispatchRefusalHint names the move that resolves each backend refusal,
// so the tool error says what to do instead of only what failed. Empty for a
// code with no specific remedy (the error passes through verbatim). Pure so a
// table test pins it.
func holdDispatchRefusalHint(code string) string {
	switch code {
	case "run_not_found":
		return "no run has that id; find it with fishhawk_list_runs"
	case "run_terminal":
		return "a terminal run dispatches nothing, so it needs no hold; clear is still allowed"
	case "run_token_forbidden":
		return "a run-bound agent token cannot hold a run's dispatches; set or clear the hold from the operator session"
	case "insufficient_scope":
		return "the token lacks write:runs; use an operator token that carries write:runs"
	case "validation_failed":
		return "action must be set, clear or renew, reason must be non-empty and at most 1000 bytes after trimming, until_merged (set only) must name 1 to 10 run ids or PR numbers, expires_in_minutes must be 1 to 1440 (set or renew; required on renew), evidence_paths (set only) must hold 1 to 20 repo-relative paths, and episode_sequence (clear or renew; required for the watch) must be a positive dispatch_hold.audit_sequence"
	case "until_merged_target_invalid":
		return "nothing was recorded; details.targets names each refused ref with its reason (not_found, no_run_for_pr_in_repository, lineage, decomposition_child, cannot_merge, or already_merged when every target already merged) and remedy; fix or drop those refs and set again"
	case "dispatch_hold_failed":
		return "nothing was recorded; retry the call, and if it keeps failing read the backend log for the error_ref"
	case "dispatch_hold_not_renewable":
		return "nothing was recorded; only an active hold that carries an expiry can be renewed. Set a new hold with expires_in_minutes instead"
	case "dispatch_hold_expired":
		return "nothing was recorded; the hold already lapsed, so it no longer binds. Set a new hold if the run must still wait"
	case "dispatch_hold_reason_not_fresh":
		return "nothing was recorded; a renew needs a reason that differs from the set reason and every earlier renewal's. Say what changed"
	case "dispatch_hold_renew_shortens":
		return "nothing was recorded; a renew never ends the hold sooner than its current dispatch_hold.expires_at. Pass a larger expires_in_minutes, or clear the hold"
	case "dispatch_hold_clear_forbidden":
		return "nothing was released; a watch-protected hold is cleared only by the watch seat generation that set it, the forge-verified sitting captain, a human meeting every leg of one of the run's approval gates, or a captain-tier human, each on a write:approvals token or a browser session (details.required_scope and details.remedy say which), never by an agent. Ask such a human to clear it"
	case "dispatch_hold_renew_forbidden":
		return "nothing was recorded; renewing a watch-protected hold you did not set as the watch needs the same authority as clearing it (a forge-verified sitting captain, a gate-meeting or captain-tier human on write:approvals or a session)"
	case "dispatch_hold_supersede_forbidden":
		return "nothing was recorded and the watch hold still binds; without the clear authority a supersede may carry neither expires_in_minutes nor until_merged. Supersede without them (an indefinite hold only an authorized human clear ends), or have an authorized human clear it"
	case "dispatch_hold_clear_unevaluable":
		return "nothing was recorded; the clear authority could not be evaluated now (a transient identity or forge read failed). Retry shortly"
	case "watch_hold_not_owned":
		return "nothing was recorded; the watch clears or renews only an episode its own seat generation set. Leave other holds to the operator"
	case "watch_hold_release_condition_required":
		return "nothing was recorded; a watch set needs expires_in_minutes or until_merged"
	case "watch_hold_evidence_required":
		return "nothing was recorded; a watch set needs evidence: until_merged targets or evidence_paths"
	case "watch_hold_hotfix_item":
		return "nothing was recorded; the watch never holds a run whose lineage reaches a hotfix campaign item"
	case "watch_hold_lineage_unresolved":
		return "nothing was recorded; the run's campaign lineage could not be resolved (a missing parent, a cycle or a depth past the bound), so the watch cannot bound the delay. Escalate to the captain instead"
	case "watch_hold_lineage_unavailable":
		return "nothing was recorded; the backend has no campaign repository wired, so the watch cannot resolve the run's lineage. Fix the fishhawkd configuration"
	case "watch_hold_reset_limit":
		return "nothing was recorded; after a human clear the watch may set the run only once more until the next human clear. Escalate to the captain instead"
	case "watch_hold_reason_not_fresh":
		return "nothing was recorded; the watch's new episode needs a reason that differs from the human-cleared episode's set and renewal reasons. Say what is new"
	case "watch_seat_retired":
		return "nothing was recorded; the watch seat was retired before the act committed. The captain attaches a new seat"
	case "watch_seat_unverifiable":
		return "nothing was recorded; the watch seat could not be verified now (its record or its delay threshold could not be read). Retry, and if it persists the captain re-attaches the seat"
	case "dispatch_hold_unavailable":
		return "the backend has no run or audit repository wired, or its audit repository lacks the atomic guarded append, so no hold can be recorded; fix the fishhawkd configuration"
	}
	return ""
}
