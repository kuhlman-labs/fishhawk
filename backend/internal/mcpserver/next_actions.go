package mcpserver

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/kuhlman-labs/fishhawk/backend/internal/failuresig"
	runpkg "github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// next_actions (#1024) generalizes the review_action_hint pattern
// (#777/#860/#964) across the whole run lifecycle: for every non-terminal
// run state, fishhawk_get_run_status and fishhawk_run_stage surface at
// least one LEGAL next action as a structured entry — the tool to call
// (with key params), its precondition, what it consumes, and a one-line
// reason. The classifier is a pure function over data the tools already
// fetch (run row, stage rows, review statuses, the computed
// review_action_hint, workflow-derived review routing, and the drive read
// view) — classification performs no extra backend requests. DISPLAY-ONLY, never gates a run: like the
// periodic-budget block and the hint it generalizes, it is advisory.
//
// Structural invariant (the "done means" condition): nextActionsFor NEVER
// returns an empty actions list for a non-terminal run. Any state the
// table does not match falls through to the labeled "unclassified"
// fallback (re-poll + file a product issue naming the state), and a final
// guard enforces the invariant even if a future arm regresses — the
// invariant is structural, not fixture-dependent.

// Consumes values for SuggestedAction: what taking the action spends.
const (
	consumesNone         = "none"
	consumesFixupBudget  = "fixup_budget"
	consumesRetryBudget  = "retry_budget"
	consumesApprovalSlot = "approval_slot"
	consumesNewRun       = "new_run"
)

// flakeTraceEvents are the known infra-flake trace-event names a
// category-A failure detail may cite (best-effort string inspection —
// no backend contract). When one appears in the implement stage's
// failure reason, the retry_stage action's reason names it so the
// operator knows a retry is the cheapest next step.
//
// SOURCED FROM the failure-signature registry (#1703), not declared here: the
// registry is the ONE place the backend module declares these literals, so the
// signature hint and the surrounding action can never disagree about what a
// failure is. A local re-declaration would drift silently — the hint stops
// matching while the action still fires, which reads as "no signature
// matched". TestFailureSignatureAnchorsMatchNextActionsPhrases pins it.
var flakeTraceEvents = []string{failuresig.AnchorVerifyInfraFlake}

// SuggestedAction is one legal next move for the run's current state.
// Action is a tool name (fishhawk_resume_run, fishhawk_merge_run) or a
// named ritual step (approve_pr, post_merge) when the move happens outside
// the MCP surface. The merge itself is the fishhawk_merge_run tool (E48.7 /
// #1954), which replaced the bare merge_pr + post_merge ritual steps; product
// filing is likewise the fishhawk_report_product_issue tool (E32.11 / #1737),
// which replaced the bare file_product_issue ritual step.
type SuggestedAction struct {
	Action       string            `json:"action" jsonschema:"the tool to call (e.g. fishhawk_resume_run, fishhawk_merge_run, fishhawk_fixup_stage, fishhawk_report_product_issue) or a named ritual step outside the MCP surface (approve_pr, post_merge, merge_and_file_follow_up)"`
	Params       map[string]string `json:"params,omitempty" jsonschema:"key parameters for the action (run_id, stage_id, parent_run_id, the concern_ids source, ...); values naming a field path (e.g. run.concerns.items[].id) tell you where to read the real value"`
	Precondition string            `json:"precondition" jsonschema:"one-line statement of when this action is legal"`
	Consumes     string            `json:"consumes" jsonschema:"what taking the action spends: one of none, fixup_budget, retry_budget, approval_slot, new_run"`
	Reason       string            `json:"reason" jsonschema:"one-line why-this-now"`
}

// fixupRoute mirrors one observed trigger from the single-run and gate reads.
// An ID-less pass has an explicit empty list. Missing IDs mean membership is
// unknown, so omitempty would lose information here.
type fixupRoute struct {
	StageID         string   `json:"stage_id,omitempty"`
	StageType       string   `json:"stage_type,omitempty"`
	StageState      string   `json:"stage_state,omitempty"`
	Phase           string   `json:"phase"`
	TriggerSequence int64    `json:"trigger_sequence,omitempty"`
	ActorKind       string   `json:"actor_kind,omitempty"`
	ActorSubject    string   `json:"actor_subject,omitempty"`
	Delegated       string   `json:"delegated,omitempty"`
	ConcernIDs      []string `json:"concern_ids,omitzero" jsonschema:"original routed concern IDs in trigger order. Empty for an ID-less pass, absent for unknown membership"`
}

// NextActions is the classified run lifecycle state plus its legal next
// moves. Actions is nil ONLY on a terminal SUCCESS-shaped state (the block
// still names the state); every non-terminal state carries at least one
// action. A terminal FAILED/CANCELLED run is no longer actionless: it carries
// the operator-gated fishhawk_report_product_issue filing suggestion (E32.11 /
// #1737).
type NextActions struct {
	FixupWarning string            `json:"fixup_warning,omitempty" jsonschema:"point-in-time warning about unsettled or uncertain implement fix-ups. Check fishhawk_get_gate_view for current routes before acting"`
	FixupRoutes  []fixupRoute      `json:"fixup_routes,omitempty" jsonschema:"observed implement fix-up routes in trigger order. When elided, reread fishhawk_get_gate_view for current evidence"`
	State        string            `json:"state" jsonschema:"the classified run lifecycle state, e.g. plan_gate_parked, plan_awaiting_input, implement_failed_category_b, succeeded_pr_open, terminal states by run state name, or unclassified when no table arm matched"`
	Actions      []SuggestedAction `json:"actions,omitempty" jsonschema:"the legal next moves, ordered (first is the suggested default). Nil only on a terminal SUCCESS-shaped run state; every non-terminal state carries at least one entry, and a terminal failed/cancelled run carries the operator-gated fishhawk_report_product_issue filing suggestion. Display-only — never gates the run"`
	// Signature is the failure-signature registry's match on the run's failed
	// stage (#1703): what the failure MEANS plus the recommended recovery
	// sequence. ADDITIVE and DISPLAY-ONLY — it never gates a run and never
	// alters Actions. Absent when no stage failed or when no catalog entry
	// matched (the fail-open contract), in which case every other field is
	// byte-identical to what it would be without the registry.
	Signature *failuresig.Hint `json:"signature,omitempty" jsonschema:"a display-only recovery hint for the run's failed stage: the matched failure-signature id, what the failure means, and the recommended recovery steps. Advisory — it never gates the run and never changes the actions list. Omitted when nothing matched. Catalog: docs/architecture/failure-signatures.md"`
}

// foldFixupAdvisory decorates the final display after classification. The
// server can report incomplete evidence even without an identifiable route.
func foldFixupAdvisory(na *NextActions, warning string, routes []fixupRoute) {
	if na == nil {
		return
	}
	na.FixupWarning = boundedFixupWarning(warning, routes)
	na.FixupRoutes = routes
}

// nextActionsFor classifies the run's lifecycle state and returns the
// legal next actions (#1024). Pure function over already-fetched data;
// every input except run and stages may be nil. For drive-enabled runs
// with a distilled NextAction, that action is folded in FIRST so drive
// and next_actions never point different ways — except on the
// review_coverage_incomplete and ci_cancelled arms, which translate the
// stamped verb into their own lead action instead of prepending it.
func nextActionsFor(run *Run, stages []Stage, planReviewStatus, implementReviewStatus *ReviewStatus, hint *ReviewActionHint, drive *DriveStatus, mergeObserved, acceptanceSkippedOutOfScope, acceptanceArbitrated bool, acceptanceVerdict, acceptanceTriageDisposition string, release releaseSignals) *NextActions {
	if run == nil {
		return nil
	}
	// ci_failed (#1045) is decided ahead of the general table: it is a
	// drive-derived presentation status (a red required check on the open
	// PR), not a stage state the table arms key on. Open concerns route to
	// fix-up; zero open concerns is structurally unroutable and names the
	// operator commit+vouch remediation arm (#1044).
	if drive != nil && drive.DerivedStatus == "ci_failed" {
		na := ciFailedNextActions(run, stages, hint)
		if drive.NextAction != nil {
			na.Actions = append([]SuggestedAction{driveAction(run, drive.NextAction)}, na.Actions...)
		}
		foldReviewHeadMismatchAdvisory(run, na)
		foldLiveValidationAdvisory(run, na)
		foldRejectWithoutConcernAdvisory(implementReviewStatus, na)
		foldProductIssueSuggestion(run, stages, na)
		foldMergeCandidateStaleness(run, na)
		foldMergeQueueYield(run, na)
		foldMergeQueueOrphanedClaim(run, na)
		foldMergeCandidateRerunAlternative(run, na)
		foldFanInVerifyUnavailableAdvisory(run, na)
		foldWaiveProposalAdvisory(run, na)
		foldWorkingDirParams(run, na)
		foldFailureSignature(run, stages, na)
		return na
	}

	// ci_cancelled (#4706) is the drive-derived, detection-only park for a
	// required PR check concluded cancelled/stale AT the run's current recorded
	// head (a cancellation at a superseded head never parks). Decided ahead of
	// the table like ci_failed, with the same folds in the same order, but the
	// drive NextAction is NOT prepended: its raw retrigger_ci verb is not an
	// MCP tool, so ciCancelledNextActions names fishhawk_retrigger_ci itself.
	// The arm NEVER offers a merge verb — the table's review arms would.
	if drive != nil && drive.DerivedStatus == stateCICancelled {
		na := ciCancelledNextActions(run, drive.NextAction)
		foldReviewHeadMismatchAdvisory(run, na)
		foldLiveValidationAdvisory(run, na)
		foldRejectWithoutConcernAdvisory(implementReviewStatus, na)
		foldProductIssueSuggestion(run, stages, na)
		foldMergeCandidateStaleness(run, na)
		foldMergeQueueYield(run, na)
		foldMergeQueueOrphanedClaim(run, na)
		foldMergeCandidateRerunAlternative(run, na)
		foldFanInVerifyUnavailableAdvisory(run, na)
		foldWaiveProposalAdvisory(run, na)
		foldWorkingDirParams(run, na)
		foldFailureSignature(run, stages, na)
		return na
	}

	// review_coverage_incomplete (#4219) is likewise a drive-derived
	// presentation status decided ahead of the table: a decomposed parent
	// whose review evidence settled with a slice no SUCCESSFUL agent review
	// covers. The table's review arms would otherwise offer the merge; this
	// arm NEVER does — the merge endpoint refuses the same state.
	if drive != nil && drive.DerivedStatus == stateReviewCoverageIncomplete {
		na := reviewCoverageIncompleteNextActions(run, drive.NextAction)
		foldReviewHeadMismatchAdvisory(run, na)
		foldLiveValidationAdvisory(run, na)
		foldRejectWithoutConcernAdvisory(implementReviewStatus, na)
		foldProductIssueSuggestion(run, stages, na)
		foldMergeCandidateStaleness(run, na)
		foldMergeQueueYield(run, na)
		foldMergeQueueOrphanedClaim(run, na)
		foldMergeCandidateRerunAlternative(run, na)
		foldFanInVerifyUnavailableAdvisory(run, na)
		foldWaiveProposalAdvisory(run, na)
		foldWorkingDirParams(run, na)
		foldFailureSignature(run, stages, na)
		return na
	}

	na := classifyNextActions(run, stages, planReviewStatus, implementReviewStatus, hint, mergeObserved, acceptanceSkippedOutOfScope, acceptanceArbitrated, acceptanceVerdict, acceptanceTriageDisposition, release)

	// #4801: a stale checks-green merge_pr stamp must not outrank the
	// acceptance move on the acceptance-unsettled concerns arm — the merge is
	// held there. Every other drive action still folds first.
	if drive != nil && drive.NextAction != nil && (na.State != stateConcernsOpenAcceptanceUnsettled || drive.NextAction.Action != driveNextActionMergePR) {
		na.Actions = append([]SuggestedAction{driveAction(run, drive.NextAction)}, na.Actions...)
	}

	// Final structural guard: a non-terminal run must never read an empty
	// actions list, even if a future table arm regresses to one. Run this
	// BEFORE the live-validation fold so the guard measures the classifier's own
	// actions — an advisory note must never mask an otherwise-empty arm that owes
	// the operator the unclassified fallback.
	if !runStateIsTerminal(run.State) && len(na.Actions) == 0 {
		fallback := unclassifiedNextActions(run, stages)
		fallback.State = na.State
		na = fallback
	}
	foldReviewHeadMismatchAdvisory(run, na)
	foldLiveValidationAdvisory(run, na)
	foldRejectWithoutConcernAdvisory(implementReviewStatus, na)
	foldProductIssueSuggestion(run, stages, na)
	foldMergeCandidateStaleness(run, na)
	foldMergeQueueYield(run, na)
	foldMergeQueueOrphanedClaim(run, na)
	foldMergeCandidateRerunAlternative(run, na)
	foldFanInVerifyUnavailableAdvisory(run, na)
	foldWaiveProposalAdvisory(run, na)
	foldWorkingDirParams(run, na)
	foldFailureSignature(run, stages, na)
	return na
}

// foldMergeCandidateStaleness names fishhawk_rebase_run_branch when the run
// read carries a STALE merge_candidate_staleness block (E85.4 / #4147, the
// Captain's 2026-10-15 ruling, option b: detect and surface): the base branch
// advanced past the open decomposed parent's consolidated PR head, so
// fishhawk_merge_run would refuse merge_base_behind (ADR-090 D1). The rebase
// verb merges the base into the branch and authorizes the ADR-090 verify-only
// pass; Fishhawk never advances the branch itself, so this is the operator's
// move.
//
// Placement: when the block offers the merge (naOffersMerge), the action is
// INSERTED immediately before the first fishhawk_merge_run, because the merge
// would refuse until the rebase lands; otherwise it is APPENDED. A no-op (na
// unchanged) with a nil na or run, on a terminal run, without the block, with
// any state other than stale (fresh and undetermined add nothing — an
// undetermined read is no evidence the base moved), or when the actions
// already carry a plain fishhawk_rebase_run_branch (one without
// rerun_failed_verify, which is a different move).
func foldMergeCandidateStaleness(run *Run, na *NextActions) {
	if na == nil || run == nil || runStateIsTerminal(run.State) {
		return
	}
	st := run.MergeCandidateStaleness
	if st == nil || st.State != "stale" {
		return
	}
	for _, a := range na.Actions {
		if a.Action == "fishhawk_rebase_run_branch" && a.Params["rerun_failed_verify"] != "true" {
			return
		}
	}
	behind := "an unknown number of"
	if st.BehindBy != nil {
		behind = strconv.Itoa(*st.BehindBy)
		if st.BehindByLowerBound {
			behind += "+"
		}
	}
	action := SuggestedAction{
		Action:       "fishhawk_rebase_run_branch",
		Params:       map[string]string{"run_id": run.ID, "confirm": "true"},
		Precondition: "the pull request head " + st.HeadSHA + " is behind " + st.BaseRef + " at " + st.BaseSHA + " by " + behind + " commit(s), as observed at read time",
		Consumes:     consumesNone,
		Reason: "the base branch advanced past the consolidated head, so fishhawk_merge_run would refuse merge_base_behind (ADR-090 D1); " +
			"this merges " + st.BaseRef + " into the run branch and authorizes the ADR-090 verify-only merge-candidate pass for the new head. " +
			"Fishhawk does not advance the branch itself",
	}
	if naOffersMerge(na) {
		for i, a := range na.Actions {
			if a.Action == "fishhawk_merge_run" {
				na.Actions = append(na.Actions[:i], append([]SuggestedAction{action}, na.Actions[i:]...)...)
				return
			}
		}
	}
	na.Actions = append(na.Actions, action)
}

// mergeQueueYieldReasons is the CLOSED yield_reason vocabulary the backend
// emits (backend/internal/server/merge_queue_yield.go). foldMergeQueueYield
// names a reason in its prose only when it is in this set; anything else
// renders as "an unrecognised reason", so no wire text outside the vocabulary
// reaches next_actions. The three merge_* reasons are the docs/adr/112 A3
// merge-gate yields (#4780). The set is pinned against the server's
// vocabulary and the OpenAPI MergeQueueYieldReason enum by
// TestMergeQueueYieldVocabulary_AgreesAcrossServerMCPAndOpenAPI.
var mergeQueueYieldReasons = map[string]bool{
	"forge_approval_vetoed":                         true,
	"forge_approval_review_required":                true,
	"forge_approval_dismissed":                      true,
	"forge_approval_absent":                         true,
	"forge_approval_undetermined":                   true,
	"forge_approval_reviews_truncated":              true,
	"forge_approval_provider_unsupported":           true,
	"forge_approval_identity_provider_unconfigured": true,
	"operator_publication_held":                     true,
	"forge_review_required":                         true,
	"merge_checks_red":                              true,
	"merge_checks_pending":                          true,
	"merge_review_pending":                          true,
}

// mergeQueueYieldIsMergeGate reports whether a CLOSED-vocabulary reason is a
// docs/adr/112 A3 merge-gate yield (A3.1/A3.2, R3 row 1): it clears only when
// every merge-gate leg passes at the anchored head (A3.4), never on a forge
// approval alone.
func mergeQueueYieldIsMergeGate(reason string) bool {
	switch reason {
	case "merge_checks_red", "merge_checks_pending", "merge_review_pending":
		return true
	}
	return false
}

// foldMergeQueueYield names the operator's remedy when the run's merge-queue
// entry YIELDED its place (ADR-112 R3/R5, docs/adr/112 A3): the queue skips a
// yielded entry until a re-probe finds the clear predicate holding (A3.4: the
// forge-approval fold qualifies AND every merge-gate leg passes at the
// anchored head) and clears the marker, so the remedy is what makes the
// blocking leg pass. The action is keyed on the closed next_step vocabulary:
// approve_pr → the approve_pr ritual step; dismiss_review → the
// dismiss_review step (dismiss the blocking CHANGES_REQUESTED review on the
// forge); retrigger_ci → fishhawk_retrigger_ci (merge_checks_red: a required
// check failed or was cancelled at the anchored head; re-run it); retry_after
// → fishhawk_merge_run (a re-invoke on the queued entry re-probes at once, no
// backoff; for merge_checks_pending / merge_review_pending the prose names
// the leg the re-probe waits on); configure_identity_provider → that named
// operator step. none (nothing at the forge clears it) and any unknown step
// add NOTHING; the run payload's merge_candidate_queue.note still states it.
//
// ci_cancelled (#4706): on that state ONLY, retry_after's remedy is
// fishhawk_get_merge_queue instead of a synthesized fishhawk_merge_run — the
// merge is withheld while a required check is cancelled at the current
// recorded head, so the arm must never offer it. Every other next_step, and
// retry_after on every other state, is unchanged.
//
// Untrusted text (approval condition C8): every string is built ONLY from the
// closed next_step / yield_reason vocabulary. yield_detail (forge-derived,
// untrusted) is NEVER interpolated, nor is any other wire string; an
// unrecognised yield_reason renders generically.
//
// Placement: INSERTED immediately before the first fishhawk_merge_run when
// the actions offer one (a plain merge re-invoke only re-probes, so the
// remedy comes first), else APPENDED. retry_after's remedy IS a
// fishhawk_merge_run, so with one already offered its reason and
// precondition are REWRITTEN in place (never a second fishhawk_merge_run),
// else it is appended. Idempotent: an identical action already present is
// left alone. A no-op with a nil na or run, on a terminal run, or without a
// yielded merge_candidate_queue block.
func foldMergeQueueYield(run *Run, na *NextActions) {
	if na == nil || run == nil || runStateIsTerminal(run.State) {
		return
	}
	q := run.MergeCandidateQueue
	if q == nil || q.YieldedAt == nil || q.YieldReason == "" {
		return
	}
	reason := "an unrecognised reason"
	if mergeQueueYieldReasons[q.YieldReason] {
		reason = q.YieldReason
	}
	const yielded = "the run's merge-queue entry YIELDED its place (ADR-112 R3: "
	rejoin := "; admission skips it until a re-probe finds a qualifying forge approval at the anchored head and clears the marker, and it then rejoins the line FIFO at its original enqueue time"
	if mergeQueueYieldIsMergeGate(reason) {
		// docs/adr/112 A3.4: a merge-gate yield never clears on an approval
		// alone.
		rejoin = "; admission skips it until a re-probe finds every merge-gate leg passing at the anchored head (docs/adr/112 A3.4) and clears the marker, and it then rejoins the line FIFO at its original enqueue time"
	}
	precondition := "the run's merge_candidate_queue reads yielded with next_step " + q.NextStep + " (yield_reason " + reason + ")"
	var action SuggestedAction
	switch q.NextStep {
	case "approve_pr":
		action = SuggestedAction{
			Action: "approve_pr",
			Params: prParams(run),
			Reason: yielded + reason + ")" + rejoin + ". Approve the pull request at its current head (gh pr review --approve) under a write-or-higher identity the review gate admits; the approval webhook at the anchored head, a fishhawk_merge_run re-invoke or the periodic re-probe then clears the yield",
		}
	case "dismiss_review":
		action = SuggestedAction{
			Action: "dismiss_review",
			Params: prParams(run),
			Reason: yielded + reason + ")" + rejoin + ". A write-level CHANGES_REQUESTED review vetoes the merge: dismiss it on the forge (or have its author approve), make sure a qualifying approval stands, then re-invoke fishhawk_merge_run to re-probe at once",
		}
	case "retrigger_ci":
		action = SuggestedAction{
			Action: "fishhawk_retrigger_ci",
			Params: map[string]string{"run_id": run.ID},
			Reason: yielded + reason + ")" + rejoin + ". A required check failed or was cancelled at the anchored head: re-run it with fishhawk_retrigger_ci; the check_run trigger, the periodic re-probe or a fishhawk_merge_run re-invoke then clears the yield once every required check passes",
		}
	case "retry_after":
		if na.State == stateCICancelled {
			params := map[string]string{"repo": q.Repo}
			if q.BaseRef != "" {
				params["base_ref"] = q.BaseRef
			}
			action = SuggestedAction{
				Action: "fishhawk_get_merge_queue",
				Params: params,
				Reason: yielded + reason + ")" + rejoin + ciCancelledYieldWithheldTail,
			}
			break
		}
		why := yielded + reason + ")" + rejoin + ". The forge-approval read was undetermined or truncated; re-invoking fishhawk_merge_run on the queued entry re-probes now instead of waiting for the periodic re-probe's backoff"
		switch reason {
		case "merge_checks_pending":
			why = yielded + reason + ")" + rejoin + ". Required checks are pending, unreported or unreadable at the anchored head: let them finish; the check_run trigger or the periodic re-probe clears the yield once every required check passes, and re-invoking fishhawk_merge_run on the queued entry re-probes now"
		case "merge_review_pending":
			why = yielded + reason + ")" + rejoin + ". The implement-review round at the anchored head is still settling: the periodic re-probe clears the yield once its verdicts land and every merge-gate leg passes, and re-invoking fishhawk_merge_run on the queued entry re-probes now"
		}
		for i, a := range na.Actions {
			if a.Action == "fishhawk_merge_run" {
				na.Actions[i].Reason, na.Actions[i].Precondition = why, precondition
				return
			}
		}
		action = mergeRunAction(run)
		action.Reason = why
	case "configure_identity_provider":
		action = SuggestedAction{
			Action: "configure_identity_provider",
			Params: map[string]string{"run_id": run.ID},
			Reason: yielded + reason + ")" + rejoin + ". The review gate's member_of needs a github identity provider and none is configured, so no approval can qualify: configure it (an operator deployment step outside the MCP surface), then re-invoke fishhawk_merge_run",
		}
	default:
		return
	}
	action.Precondition = precondition
	action.Consumes = consumesNone
	for _, a := range na.Actions {
		if a.Action == action.Action && a.Reason == action.Reason {
			return
		}
	}
	for i, a := range na.Actions {
		if a.Action == "fishhawk_merge_run" {
			na.Actions = append(na.Actions[:i], append([]SuggestedAction{action}, na.Actions[i:]...)...)
			return
		}
	}
	na.Actions = append(na.Actions, action)
}

// foldMergeQueueOrphanedClaim names the move for a crash-left QUEUE dispatch
// claim on the run's LIVE merge-queue entry (ADR-109 A1, #4711), keyed on
// run.merge_candidate_queue.dispatch_claim_orphan:
//
//   - orphaned_by_restart (dispatch_failed; the unreadable-PR resume arm):
//     operator_rearm, an operator step outside the MCP surface — confirm on
//     the forge the pull request did not merge, then DELETE the run's
//     dispatch_failed claim. No fishhawk_merge_run re-invoke is needed (the
//     queue's next pump re-decides), so it is INSERTED before the first
//     fishhawk_merge_run, else APPENDED.
//   - orphaned (still dispatched past the crash-left window): APPENDS
//     fishhawk_get_merge_queue. On a MERGING entry (phase merging) the next
//     restart resume releases the claim when the pull request reads open and
//     unmerged, before the forge-approval fold (ADR-109 A2, #4862), and the
//     reason says so. On any other phase (an orphan left before A2) the
//     release is CONDITIONAL on the fold: merge-on-pass step 8, the backstop,
//     releases the claim only in a decision whose fold approved, and a
//     claimed entry never yields (ADR-109), so with the approval-wait anchor
//     set the reason says the pull request still needs a qualifying approval
//     and the claim holds the head until then; without it the reason states
//     both outcomes. It never says there is nothing to do.
//
// Every string is built from constants and the run's own id, repo and base
// ref. Idempotent (an identical action already present is left alone). A
// no-op with a nil na or run, on a terminal run, without the block, or with
// any other label.
func foldMergeQueueOrphanedClaim(run *Run, na *NextActions) {
	if na == nil || run == nil || runStateIsTerminal(run.State) {
		return
	}
	q := run.MergeCandidateQueue
	if q == nil {
		return
	}
	var action SuggestedAction
	switch q.DispatchClaimOrphan {
	case "orphaned_by_restart":
		action = SuggestedAction{
			Action:       "operator_rearm",
			Params:       map[string]string{"run_id": run.ID},
			Precondition: "the run's merge_candidate_queue reads dispatch_claim_orphan orphaned_by_restart",
			Reason: "the run's queue merge-dispatch claim was orphaned by a restart and is dispatch_failed (orphaned_by_restart), so it holds the line (ADR-109). " +
				"Confirm on the forge that the pull request did not merge, then DELETE the run's dispatch_failed claim per backend/internal/mergequeue/README.md § \"Merge-dispatch ledger\" (an operator step outside the MCP surface). " +
				"No fishhawk_merge_run re-invoke is needed: the queue's next pump re-decides the merge",
		}
	case "orphaned":
		why := "the run's queue merge-dispatch claim is orphaned (crash-left past the 150s window, ADR-109 A1): the next merge-on-pass decision whose forge-approval fold approves releases it and merges through the ordinary path. " +
			"If the pull request still needs a qualifying forge approval, the claim holds the head until that approval arrives (a claimed entry never yields); read the line to watch it"
		switch {
		case q.Phase == "merging":
			why = "the run's queue merge-dispatch claim is orphaned (crash-left past the 150s window, ADR-109 A2) on a merging entry: the next restart resume releases it when the pull request reads open and unmerged, before the forge-approval fold; " +
				"ordinary merge-on-pass then waits for approval, yields or merges through the ordinary path. Read the line to watch it"
		case q.ApprovalWaitStartedAt != nil:
			why = "the run's queue merge-dispatch claim is orphaned (crash-left past the 150s window, ADR-109 A1) and the pull request still needs a qualifying forge approval at its current head: " +
				"the claim holds the head until that approval arrives (a claimed entry never yields). Approve the pull request under a write-or-higher identity the review gate admits; the next merge-on-pass decision then releases the claim and merges through the ordinary path"
		}
		params := map[string]string{"repo": q.Repo}
		if q.BaseRef != "" {
			params["base_ref"] = q.BaseRef
		}
		action = SuggestedAction{
			Action:       "fishhawk_get_merge_queue",
			Params:       params,
			Precondition: "the run's merge_candidate_queue reads dispatch_claim_orphan orphaned",
			Reason:       why,
		}
	default:
		return
	}
	action.Consumes = consumesNone
	for _, a := range na.Actions {
		if a.Action == action.Action && a.Reason == action.Reason {
			return
		}
	}
	if action.Action == "operator_rearm" {
		for i, a := range na.Actions {
			if a.Action == "fishhawk_merge_run" {
				na.Actions = append(na.Actions[:i], append([]SuggestedAction{action}, na.Actions[i:]...)...)
				return
			}
		}
	}
	na.Actions = append(na.Actions, action)
}

// foldMergeCandidateRerunAlternative APPENDS fishhawk_rebase_run_branch
// rerun_failed_verify:true as an ALTERNATIVE — never the default, never
// prepended — when the run read carries the advisory merge_candidate_rerun
// block (E86.54 / #4391) and the run is non-terminal. The backend builds that
// block from a structural preview. POST rechecks the live tip and admission.
// Whether the failure was infrastructure is the operator's judgement,
// which is why it is an alternative and carries a reason
// placeholder. De-duplicated: an action already carrying rerun_failed_verify
// is left alone. A no-op (na unchanged) without the block, on a terminal run,
// or with a nil na.
func foldMergeCandidateRerunAlternative(run *Run, na *NextActions) {
	if na == nil || run == nil || run.MergeCandidateRerun == nil || runStateIsTerminal(run.State) {
		return
	}
	for _, a := range na.Actions {
		if a.Action == "fishhawk_rebase_run_branch" && a.Params["rerun_failed_verify"] == "true" {
			return
		}
	}
	rr := run.MergeCandidateRerun
	reason := "the newest merge-candidate verdict for " + rr.HeadSHA + " FAILED (sequence " + strconv.FormatInt(rr.FailedSequence, 10) +
		"); when that failure was infrastructure, not the change, this voids it and starts a verify-only pass instead of spending a fix-up"
	if rr.QueuedFixupSequence > 0 {
		reason = "the newest merge-candidate verdict for " + rr.HeadSHA + " FAILED (sequence " + strconv.FormatInt(rr.FailedSequence, 10) +
			") and its ADR-090 D6 fix-up (sequence " + strconv.FormatInt(rr.QueuedFixupSequence, 10) + ", stage " + rr.QueuedFixupStageID +
			") is queued, never dispatched; when that failure was infrastructure, not the change, this supersedes the fix-up IN PLACE with a verify-only pass and refunds its fix-up pass (the stage keeps its place)"
	}
	na.Actions = append(na.Actions, SuggestedAction{
		Action: "fishhawk_rebase_run_branch",
		Params: map[string]string{
			"run_id":              run.ID,
			"confirm":             "true",
			"rerun_failed_verify": "true",
			"reason":              "<why the failure was infrastructure, not the change>",
		},
		Precondition: "the merge-candidate verdict for " + rr.HeadSHA + " failed and the operator judges the failure infrastructure, not the change",
		Consumes:     consumesNone,
		Reason:       reason,
	})
}

// failureSignatureFor adapts the run's failed stage into failuresig.Evidence
// and returns the registry's match, or nil (#1703).
//
// The diagnosis stage is the FIRST stage in state "failed" — a run's stages
// are ordered by sequence, so the earliest failure is the one that explains
// the run. Nil-safe throughout: a nil run, an empty stage slice, or a run with
// no failed stage all return nil, which is also the fail-open answer.
func failureSignatureFor(run *Run, stages []Stage) *failuresig.Hint {
	if run == nil {
		return nil
	}
	failed := firstFailedStage(stages)
	if failed == nil {
		return nil
	}
	ev := failuresig.Evidence{
		StageType:    failed.Type,
		StageState:   failed.State,
		RetryAttempt: run.RetryAttempt,
		RunnerKind:   run.RunnerKind,
		// The orchestrator's minted-child shape: a parent_run_id plus an
		// implement stage but NO plan or review stage of its own — the same
		// in-band signal the category-B decomposition-child arm reads.
		IsDecompositionChild: run.ParentRunID != nil && stageByType(stages, "plan") == nil && stageByType(stages, "review") == nil,
	}
	if failed.FailureCategory != nil {
		ev.FailureCategory = *failed.FailureCategory
	}
	if failed.FailureReason != nil {
		ev.FailureReason = *failed.FailureReason
	}
	// ProgressReported distinguishes "the heartbeat reported zero activity"
	// from "no heartbeat arrived": an absent Progress block leaves the counters
	// at zero, which must never be read as observed inactivity.
	if p := failed.Progress; p != nil {
		ev.ProgressReported = true
		ev.TurnsThisAttempt = p.TurnsThisAttempt
		ev.TokensThisAttempt = p.TokensThisAttempt
	}
	return failuresig.Match(ev)
}

// --- product-directed discovery filing (E32.11 / #1737) --------------------

// productIssueFilingPrecondition is the ONE precondition every emitted
// fishhawk_report_product_issue suggestion carries. Filing stays
// OPERATOR-GATED: nothing in the classifier files anything, the suggestion is
// display-only, and the wording is deliberately conditional so the surface
// never reads as a default recommendation on any failure (a category-B failure
// in particular is more often an agent scope error than product friction).
const productIssueFilingPrecondition = "OPERATOR JUDGEMENT, never automatic: file only when this failure looks like Fishhawk product friction — the loop, the runner, or the tooling behaving wrongly — rather than a defect in the task itself (a category-B scope error is usually the latter, not product friction)"

// productIssueAction returns the pre-populated filing suggestion (#1737).
//
// runID is the run whose product-facts bundle the report carries: a real run id
// when the classifier can resolve one, or a field-path pointer (the
// run.concerns.items[].id idiom already used for concern_ids) when it cannot —
// fishhawk_report_product_issue REQUIRES a run, so an arm with no resolvable id
// either points at where to read it or emits nothing at all.
//
// Params carry only parameters the real tool accepts (ReportProductIssueInput:
// run_id / kind / description / include_free_text) — inventing a param would
// hand the agent an argument the tool would refuse.
//
// why is the one-line evidence anchor: what failed, and in which shape.
func productIssueAction(runID, why string) SuggestedAction {
	return SuggestedAction{
		Action:       "fishhawk_report_product_issue",
		Params:       map[string]string{"run_id": runID, "kind": "bug"},
		Precondition: productIssueFilingPrecondition,
		Consumes:     consumesNone,
		Reason:       why + " — fishhawk_report_product_issue auto-collects this run's redacted product-facts bundle (stage states, failure surface, failure detail class, audit sequence range), so no evidence has to be hand-assembled; it is deduped on that bundle's fingerprint, so a recurrence lands as an occurrence comment rather than a duplicate issue",
	}
}

// productFeedbackPositivelyUnavailable reports whether the deployment
// POSITIVELY has no feedback provider registered, so
// fishhawk_report_product_issue would refuse with 501 provider_unimplemented
// AFTER assembling the report (#3628).
//
// It FAILS OPEN — returns false — on a nil run and on a nil Capabilities
// block. A nil block is UNDECIDABLE, not "unavailable": an older backend omits
// it, and so does the list endpoint (the backend populates capabilities on the
// single-run read only), so reading nil as unavailable would silently strip the
// filing suggestion from every mixed-version deployment. Only a PRESENT block
// carrying an EMPTY provider list is the positive fact.
func productFeedbackPositivelyUnavailable(run *Run) bool {
	if run == nil || run.Capabilities == nil {
		return false
	}
	return len(run.Capabilities.ProductFeedbackProviders) == 0
}

// productIssueManualFilingPrecondition is the operator gate on the SUBSTITUTE
// manual-filing step. It keeps productIssueFilingPrecondition's judgement call
// and adds why the tool is not offered.
const productIssueManualFilingPrecondition = productIssueFilingPrecondition + " — and note this deployment registered NO feedback provider, so fishhawk_report_product_issue would refuse with 501 provider_unimplemented after assembling the report"

// productIssueActionFor is the ONE chokepoint every RUN-level filing
// suggestion routes through (#3628). Normally it returns the pre-populated
// fishhawk_report_product_issue call; when the deployment positively has no
// feedback provider it SUBSTITUTES a file_product_issue_manually ritual step
// naming the gap.
//
// SUBSTITUTE, never omit: on the classified failed / cancelled states the
// filing suggestion is the ONLY action, so a bare omission would hand a
// terminal failed run an empty actions list — a regression of the surface's
// own structural invariant, which guards non-terminal runs only.
//
// The two CAMPAIGN emission sites (foldCampaignProductIssueSuggestion,
// campaignUnclassifiedNextActions) deliberately do NOT route through here: the
// campaign surface holds CampaignItem rows carrying only a run id and never
// fetches a run row, so the capability is not reachable there without a
// per-item round trip — and next_actions' stated contract is that it costs no
// extra round-trip and never fails the snapshot. That half needs its own issue.
func productIssueActionFor(run *Run, why string) SuggestedAction {
	if !productFeedbackPositivelyUnavailable(run) {
		return productIssueAction(run.ID, why)
	}
	return SuggestedAction{
		Action:       "file_product_issue_manually",
		Precondition: productIssueManualFilingPrecondition,
		Consumes:     consumesNone,
		Reason:       why + " — but this deployment has NO feedback provider registered (run.capabilities.product_feedback_providers is empty), so fishhawk_report_product_issue would collect the bundle and then refuse with 501 provider_unimplemented. File the report by hand against the upstream Fishhawk tracker, or wire a feedback provider (configure FISHHAWKD_GITHUB_APP_ID and FISHHAWKD_GITHUB_APP_PRIVATE_KEY_FILE so the github_projects feedback provider registers at startup) and re-read this run",
	}
}

// productIssueFilingStates is the CLOSED set of classified next-actions states
// on which the filing suggestion is offered (#1737): the category-B/C/D
// implement-failure arms, the terminal failed/cancelled arm that today carries
// zero actions, the PR-close-cancelled arm (cancelled_pr_closed, #4082), and
// the two drive-derived ci_failed arms.
//
// Deliberately EXCLUDED: every healthy state (the anti-noise contract —
// TestNextActions_NoFilingSuggestionOnHealthyRun), and
// implement_failed_category_a, where the failure is an agent/harness fault that
// routes to retry and whose recovery the failure-signature registry (#1703)
// already names — a filing nudge there would be pure noise.
var productIssueFilingStates = map[string]struct{}{
	"implement_failed_category_b":                     {},
	"implement_failed_category_b_decomposition_child": {},
	"implement_failed_category_b_decomposed_parent":   {},
	"slices_integration_conflict":                     {},
	"implement_failed":                                {},
	"ci_failed_routable":                              {},
	"ci_failed_unroutable":                            {},
	"failed":                                          {},
	"cancelled":                                       {},
	"cancelled_pr_closed":                             {},
}

// productIssueFilingState reports whether the classified state is a
// failure shape that warrants offering the filing suggestion. THIS IS THE
// CONTROL that keeps the suggestion off healthy runs: delete it (append
// unconditionally) and TestNextActions_NoFilingSuggestionOnHealthyRun goes red.
func productIssueFilingState(state string) bool {
	_, ok := productIssueFilingStates[state]
	return ok
}

// firstFailedStage returns the FIRST stage in state "failed" (stages are
// ordered by sequence, so the earliest failure is the one that explains the
// run), or nil when none failed.
func firstFailedStage(stages []Stage) *Stage {
	for i := range stages {
		if stages[i].State == "failed" {
			return &stages[i]
		}
	}
	return nil
}

// productIssueFilingWhy renders the evidence anchor for the filing suggestion:
// the failing stage type and its failure category when a failed stage is in
// hand, else the classified state alone (a cancelled run has no failed stage).
func productIssueFilingWhy(stages []Stage, state string) string {
	failed := firstFailedStage(stages)
	if failed == nil {
		return fmt.Sprintf("the run is %s (%s)", state, state)
	}
	// Named failureCat, NOT "category": backend/internal/audit's completeness
	// scanner treats any category-named identifier bound to a lowercase string
	// literal as an AUDIT-category emission and demands a registry entry. This
	// is a stage FAILURE category (A/B/C/D, or unclassified when unset).
	failureCat := "unclassified"
	if failed.FailureCategory != nil && *failed.FailureCategory != "" {
		failureCat = *failed.FailureCategory
	}
	return fmt.Sprintf("the %s stage failed category %s and the run classified %s", failed.Type, failureCat, state)
}

// foldProductIssueSuggestion appends the operator-gated filing suggestion as
// the LAST action when the classified state is one of the failure shapes above
// (#1737). Appended last, after the drive fold, the structural guard and the
// live-validation advisory, so the RECOVERY move always leads and filing is
// never presented as the default next step. na is mutated in place; a nil na
// (only the nil-run early return upstream) is a no-op.
func foldProductIssueSuggestion(run *Run, stages []Stage, na *NextActions) {
	if na == nil || !productIssueFilingState(na.State) {
		return
	}
	na.Actions = append(na.Actions, productIssueActionFor(run, productIssueFilingWhy(stages, na.State)))
}

// foldFailureSignature attaches the failure-signature hint to na (#1703).
//
// It ONLY sets na.Signature. It never appends to, reorders, or rewrites
// na.Actions — which is what makes both "an unmatched failure behaves exactly
// as today" and "a matched failure keeps today's actions" trivially true and
// directly testable. The block is an advisory surface; a hint that changed the
// operator's legal next moves would be a bug.
//
// Folded AFTER the structural empty-actions guard so that guard keeps measuring
// the classifier's OWN actions, exactly as the live-validation fold requires.
// na is mutated in place; a nil na (only the nil-run early return upstream) is
// a no-op.
func foldFailureSignature(run *Run, stages []Stage, na *NextActions) {
	if na == nil {
		return
	}
	na.Signature = failureSignatureFor(run, stages)
}

// workingDirInheritingActions is the closed set of next-action verbs that take
// a working_dir parameter and inherit the run's start_run binding (E66.42 /
// #2482). foldWorkingDirParams stamps the binding onto exactly these.
var workingDirInheritingActions = map[string]struct{}{
	"fishhawk_run_stage":      {},
	"fishhawk_dispatch_stage": {},
	"fishhawk_run_children":   {},
	"fishhawk_drive_run":      {},
}

// foldWorkingDirParams stamps the run's bound working_dir (E66.42 / #2482) onto
// the params of every emitted action whose verb is one of the four
// runner-spawning verbs, so a driving loop propagates the binding without
// re-deriving it. A no-op when the run carries no binding — an unbound run keeps
// today's params rather than advertising an empty-string path the agent would
// pass verbatim (which would then be refused as non-absolute over HTTP). na is
// mutated in place; a nil na (only the nil-run early return upstream) is a
// no-op. One fold at the end of nextActionsFor beats editing ~15 call sites and
// cannot miss a future one.
func foldWorkingDirParams(run *Run, na *NextActions) {
	if na == nil || run.WorkingDir == "" {
		return
	}
	for i := range na.Actions {
		if _, ok := workingDirInheritingActions[na.Actions[i].Action]; !ok {
			continue
		}
		if na.Actions[i].Params == nil {
			na.Actions[i].Params = map[string]string{}
		}
		na.Actions[i].Params["working_dir"] = run.WorkingDir
	}
}

// liveValidationGuidance renders the operator live-validation guidance string
// (#2045, E48.35) from a decoded Run.LiveValidation block, or "" when the run
// carries no pending live-validation walk. Three variants, keyed off the
// backend's filing_failed / filing_incomplete bits (binding condition A(1)):
//
//   - rolling walk (filing_failed=false, non-empty walk_ref AND checklist_anchor,
//     #3323): "rolling walk: #X, section run-<id>"
//   - healthy walk (filing_failed=false, a non-empty walk_ref, no anchor): "walk: #X"
//   - filing failure (filing_failed=true, filing_incomplete=false): the
//     file-manually variant "walk filing failed — file manually"
//   - stranded intent marker (filing_failed=true, filing_incomplete=true — the
//     crash window): "walk filing incomplete — file manually"
//
// The "walk: #X" branch is gated on a NON-EMPTY walk_ref so a malformed
// linked marker (walk_ref empty yet filing_failed=false, which the backend never
// writes) degrades to the file-manually wording rather than rendering a
// nonsensical empty-ref "walk: " string (condition A(1): never a malformed
// empty-ref string, never a healthy "walk: #X" for an un-filed walk).
func liveValidationGuidance(lv *RunLiveValidation) string {
	if lv == nil || lv.PendingCriteriaCount <= 0 {
		return ""
	}
	n := lv.PendingCriteriaCount
	switch {
	case !lv.FilingFailed && lv.WalkRef != "" && lv.ChecklistAnchor != "":
		// Rolling per-epic walk (#3323): name both the walk and this run's section.
		return fmt.Sprintf("%d criteria pending operator live-validation (rolling walk: %s, section %s)", n, lv.WalkRef, lv.ChecklistAnchor)
	case !lv.FilingFailed && lv.WalkRef != "":
		return fmt.Sprintf("%d criteria pending operator live-validation (walk: %s)", n, lv.WalkRef)
	case lv.FilingIncomplete:
		return fmt.Sprintf("%d criteria pending operator live-validation (walk filing incomplete — file manually)", n)
	default:
		return fmt.Sprintf("%d criteria pending operator live-validation (walk filing failed — file manually)", n)
	}
}

// foldLiveValidationAdvisory appends a DISPLAY-ONLY operator-live-validation
// advisory to na when the run carries a pending live-validation walk (#2045).
// It is folded in for EVERY run state — including a merged/terminal run — so an
// un-filed or failed walk is never silently dropped once the PR ships; the walk
// tracks a live check the operator still owes. Appended LAST (after the drive
// fold and the structural guard) so it never reorders the primary next move and
// never suppresses the unclassified fallback. A no-pending-walk run appends
// nothing, leaving every existing surface byte-identical. na is mutated in
// place; a nil na (only ever a nil-run early return upstream) is a no-op.
func foldLiveValidationAdvisory(run *Run, na *NextActions) {
	if na == nil {
		return
	}
	guidance := liveValidationGuidance(run.LiveValidation)
	if guidance == "" {
		return
	}
	params := map[string]string{"run_id": run.ID}
	if ref := run.LiveValidation.WalkRef; ref != "" {
		params["walk_ref"] = ref
	}
	if anchor := run.LiveValidation.ChecklistAnchor; anchor != "" {
		params["checklist_anchor"] = anchor
	}
	na.Actions = append(na.Actions, SuggestedAction{
		Action:       "operator_live_validation",
		Params:       params,
		Precondition: "the approved plan carries requires_live_validation acceptance criteria — a live forge/deploy/external target the default-deny sandbox cannot reach, so the acceptance stage cannot validate them",
		Consumes:     consumesNone,
		Reason:       guidance + " — perform the live check yourself; when the walk was not durably filed (file manually) open the tracking work item by hand so the pending validation is not shipped silently unvalidated",
	})
}

// foldRejectWithoutConcernAdvisory appends a DISPLAY-ONLY advisory when a
// decoded implement review carries the #3319 reject_without_concern flag: the
// reviewer rejected the pass without naming a single concern, so there is
// nothing for the operator to route through fishhawk_fixup_stage and the
// assertion — if there is one — lives in free_form. Modelled on
// foldLiveValidationAdvisory: nil-safe, consumes nothing, and appended LAST so
// it never reorders the primary next move or suppresses the unclassified
// fallback. A run with no such review appends nothing, leaving every existing
// surface byte-identical. na is mutated in place.
func foldRejectWithoutConcernAdvisory(implementReviewStatus *ReviewStatus, na *NextActions) {
	if na == nil || implementReviewStatus == nil {
		return
	}
	flagged := 0
	var models []string
	for _, r := range implementReviewStatus.Reviews {
		if !r.RejectWithoutConcern {
			continue
		}
		flagged++
		if r.ReviewerModel != "" {
			models = append(models, r.ReviewerModel)
		}
	}
	if flagged == 0 {
		return
	}
	// The advisory is about the VERDICT, not about who returned it, so a
	// flagged review with an empty model string still fires — under a generic
	// label rather than a blank one.
	who := "the implement reviewer"
	if len(models) > 0 {
		who = strings.Join(models, ", ")
	}
	na.Actions = append(na.Actions, SuggestedAction{
		Action:       "review_reject_without_concern",
		Params:       map[string]string{"reviewer_model": who},
		Precondition: "an implement review returned `reject` while naming no concern — no concerns[] entry and no concern_resolutions note",
		Consumes:     consumesNone,
		Reason:       who + " rejected the pass without naming a concern, so there is nothing to route through fishhawk_fixup_stage — read the review's free_form for what it actually asserted; when it asserts a fact about the tree, check that claim with a " + specialistJobKindPlanCrosscheck + " job via fishhawk_request_specialist_job rather than reading the tree inline (ADR-097 D1), then decide whether it is a finding worth routing",
	})
}

// foldReviewHeadMismatchAdvisory PREPENDS a DISPLAY-ONLY stale-review advisory
// when the run carries an un-superseded review_head_mismatch (#3655): the open
// implement-review round judged a tree the PR does not carry, so its verdicts
// describe a stale tree and must not license a merge. PREPENDED (unlike the
// appended live-validation / reject-without-concern advisories) because the
// re-review is what the operator must do FIRST; it only inserts — every
// existing action, including the merge ritual, stays present and in its
// original relative order, so a mismatch can never wedge a run. It consumes
// nothing itself (the fix-up it recommends is the operator's call). Folded
// AFTER the structural guard so it never masks an otherwise-empty arm. A run
// with no mismatch — or an older backend that omits the field — prepends
// nothing, leaving every existing surface byte-identical. na is mutated in
// place; a nil na is a no-op.
func foldReviewHeadMismatchAdvisory(run *Run, na *NextActions) {
	if na == nil || run == nil || run.ReviewHeadMismatch == nil {
		return
	}
	m := run.ReviewHeadMismatch
	params := map[string]string{
		"run_id":            run.ID,
		"reviewed_tree_sha": m.ReviewedTreeSHA,
		"pushed_tree_sha":   m.PushedTreeSHA,
	}
	if m.StageID != "" {
		params["stage_id"] = m.StageID
	}
	if m.ReviewedHeadSHA != "" {
		params["reviewed_head_sha"] = m.ReviewedHeadSHA
	}
	if m.PushedHeadSHA != "" {
		params["pushed_head_sha"] = m.PushedHeadSHA
	}
	advisory := SuggestedAction{
		Action:       "review_head_mismatch",
		Params:       params,
		Precondition: "the open implement-review round judged a tree the PR does not carry (reviewed_tree_sha != pushed_tree_sha), e.g. a base-rebase re-invoke shipped a new tree after the round was dispatched",
		Consumes:     consumesNone,
		Reason: fmt.Sprintf("the open review verdicts describe tree %s (head %s) but the PR carries tree %s (head %s) — no reviewer saw the pushed tree; force a fresh review round (fishhawk_fixup_stage) before merging",
			m.ReviewedTreeSHA, orUnknown(m.ReviewedHeadSHA), m.PushedTreeSHA, orUnknown(m.PushedHeadSHA)),
	}
	na.Actions = append([]SuggestedAction{advisory}, na.Actions...)
}

// foldFanInVerifyUnavailableAdvisory APPENDS a DISPLAY-ONLY advisory when the run
// carries a fan_in_verify_unavailable block (#4792): a decomposed parent's
// acceptance stage was released with NO consolidated fan-in verify consulted.
// It is a signal, never a hold: the advisory consumes nothing, only INSERTS at
// the end (every existing action, the merge ritual included, stays present and
// in its original relative order), and it states that the ADR-090 merge gate
// still applies to the unverified head. hook_not_wired is the expected CLI/dev
// posture, so its text says no remediation is needed on its own; the other
// reasons point at the forge/repo configuration. A TERMINAL run adds nothing:
// the block stays on the run as history. An absent block, including an older
// backend that omits the field, appends nothing and leaves every surface
// byte-identical. na is mutated in place; a nil run or na is a no-op.
func foldFanInVerifyUnavailableAdvisory(run *Run, na *NextActions) {
	if na == nil || run == nil || run.FanInVerifyUnavailable == nil || runStateIsTerminal(run.State) {
		return
	}
	b := run.FanInVerifyUnavailable
	params := map[string]string{
		"run_id": run.ID,
		"reason": b.Reason,
	}
	if b.AcceptanceStageID != "" {
		params["stage_id"] = b.AcceptanceStageID
	}
	if b.Detail != "" {
		params["detail"] = b.Detail
	}
	remedy := "check the forge/repository configuration named by the reason; the merge gate (ADR-090) still blocks an unverified consolidated head, so nothing merges on this release alone"
	if b.Reason == "hook_not_wired" {
		remedy = "hook_not_wired is the expected CLI/dev posture (no server-side fan-in verify hook is wired), so this signal alone needs no remediation; the merge gate (ADR-090) still applies to the consolidated head"
	}
	na.Actions = append(na.Actions, SuggestedAction{
		Action:       "fan_in_verify_unavailable",
		Params:       params,
		Precondition: "a decomposed parent's acceptance stage was released with no consolidated fan-in verify consulted",
		Consumes:     consumesNone,
		Reason:       fmt.Sprintf("acceptance was released on an unverified consolidated head (%s%s): %s", b.Reason, detailSuffix(b.Detail), remedy),
	})
}

// actionConfirmWaiveProposal is the display-only next_actions entry for a
// pending agent waive proposal (E80.28 / #5229, ADR-143 A1). It names a human
// ritual step outside the MCP surface, like approve_pr: there is NO MCP or CLI
// confirm.
const actionConfirmWaiveProposal = "confirm_waive_proposal"

// foldWaiveProposalAdvisory APPENDS one DISPLAY-ONLY confirm_waive_proposal
// action per pending agent waive proposal on the run read (E80.28 / #5229,
// ADR-143 A1). A proposal clears nothing, and confirming it is a Web UI
// session-only D2 verb, so the entry consumes nothing, offers no MCP verb, and
// only INSERTS at the end: every existing action keeps its place and order.
// The params name the run, concern, stage and proposal_sequence the human's
// confirm or reject names. A TERMINAL run adds nothing. An absent block —
// including an older backend that omits the field, or a backend read failure
// — appends nothing and leaves every surface byte-identical. na is mutated in
// place; a nil run or na is a no-op.
func foldWaiveProposalAdvisory(run *Run, na *NextActions) {
	if na == nil || run == nil || len(run.WaiveProposals) == 0 || runStateIsTerminal(run.State) {
		return
	}
	for _, p := range run.WaiveProposals {
		params := map[string]string{
			"run_id":            run.ID,
			"concern_id":        p.ConcernID,
			"proposal_sequence": strconv.FormatInt(p.ProposalSequence, 10),
		}
		if p.StageID != "" {
			params["stage_id"] = p.StageID
		}
		na.Actions = append(na.Actions, SuggestedAction{
			Action:       actionConfirmWaiveProposal,
			Params:       params,
			Precondition: "an agent waive proposal is pending on an open server_check concern at the current recorded run head",
			Consumes:     consumesNone,
			Reason: fmt.Sprintf("%s proposed waiving server-check concern %s (judgement %s, proposal_sequence %d); it clears nothing until a human signed in to the Fishhawk Web UI confirms or rejects it from the attention queue's decision panel. There is no MCP or CLI confirm; the concern stays open and still holds the merge gate",
				orUnknown(p.ProposedBy), p.ConcernID, orUnknown(p.Judgement), p.ProposalSequence),
		})
	}
}

// detailSuffix renders ": <detail>" for a non-empty detail, else nothing.
func detailSuffix(detail string) string {
	if detail == "" {
		return ""
	}
	return ": " + detail
}

// orUnknown renders an empty SHA coordinate as "unknown" rather than a blank.
func orUnknown(sha string) string {
	if sha == "" {
		return "unknown"
	}
	return sha
}

// classifyNextActions is the state table. Each arm returns a labeled
// state with >= 1 action; only terminal arms return nil actions.
func classifyNextActions(run *Run, stages []Stage, planReviewStatus, implementReviewStatus *ReviewStatus, hint *ReviewActionHint, mergeObserved, acceptanceSkippedOutOfScope, acceptanceArbitrated bool, acceptanceVerdict, acceptanceTriageDisposition string, release releaseSignals) *NextActions {
	plan := stageByType(stages, "plan")
	impl := stageByType(stages, "implement")
	review := stageByType(stages, "review")
	acceptance := stageByType(stages, "acceptance")
	implReviewPending := implementReviewStatus != nil && implementReviewStatus.Status == "pending"

	// E35.3 / #1600: a failed post-deploy acceptance verdict whose triage
	// recorded rollback_offered. Checked BEFORE the succeeded-run block because
	// a failed verdict leaves the acceptance stage succeeded, so a release run
	// is typically already `succeeded` when triage offers the rollback — and the
	// run-scoped rollback endpoint checks only the deploy stage's state, so the
	// rollback stays callable. Without this arm a succeeded release run would
	// read as plain {State: succeeded} and a running one would never reach the
	// acceptance arm (a release run has no implement stage). NEVER the merge
	// ritual. An operator arbitration bound to the verdict discharges the offer
	// (the keep-the-deploy alternative), so an arbitrated run skips the arm, and
	// so does a CANCELLED run: the operator ended it, so a stale offer is not
	// re-surfaced (it reads the bare terminal state). A failed run keeps the arm
	// — its deploy is still live.
	if acceptanceVerdict == acceptanceVerdictFailed &&
		acceptanceTriageDisposition == acceptanceDispositionRollbackOffered && !acceptanceArbitrated &&
		run.State != "cancelled" {
		return acceptanceRollbackOfferedNextActions(run, release.RollbackOffer, acceptance)
	}

	// Run already succeeded: the wedge arm, then the merge ritual.
	if run.State == "succeeded" {
		if implReviewPending {
			// A succeeded DECOMPOSITION CHILD (#1082): the run reports
			// succeeded while its slice implement-review round is in flight or
			// orphaned. implReviewPending means a *_review_started row exists,
			// so the child does have a review round; what it lacks is a plan or
			// review STAGE. The child pushes to the shared parent branch and
			// never merges individually: a late verdict imports into the parent's
			// concern ledger, fan-in does not wait on it, and the boot sweep
			// re-dispatches or closes a round a restart orphaned. This is NOT the
			// #968 wedge (which is a top-level run that must merge), so the
			// merge_and_file_follow_up framing is wrong here. Detect the
			// orchestrator's minted-child shape — the SAME predicate
			// implementFailedNextActions uses for a category-B child: a
			// parent_run_id plus an implement stage but NO plan or review stage
			// of its own (a CI-retry child carries a review stage and is excluded
			// by the review == nil clause). Point the operator at the parent run
			// instead of a non-existent per-child PR.
			if run.ParentRunID != nil && plan == nil && review == nil {
				return &NextActions{
					State: "awaiting_parent_consolidation",
					Actions: []SuggestedAction{{
						Action:       "fishhawk_get_run_status",
						Params:       map[string]string{"run_id": *run.ParentRunID},
						Precondition: "this is a succeeded decomposition child (it carries a parent_run_id and has only an implement stage — no plan or review stage of its own) whose slice implement-review round is in flight or orphaned; the parent gates the consolidated diff (#1061)",
						Consumes:     consumesNone,
						Reason:       "the slice pushed to the shared parent branch and succeeded; a late verdict imports into the parent's concern ledger, fan-in does not wait on the round and the boot sweep re-dispatches or closes a round a restart orphaned, so there is no per-child PR to merge and no #968 wedge to recover — poll the parent run for the consolidation state",
					}},
				}
			}
			// #968-class wedge: the run reported succeeded while the
			// implement review gate is still pending (e.g. a forced fix-up
			// pass completed the run early). Documented recovery arm.
			return &NextActions{
				State: "succeeded_review_wedged",
				Actions: []SuggestedAction{{
					Action:       "merge_and_file_follow_up",
					Params:       prParams(run),
					Precondition: "the run is succeeded but the implement review gate is still pending (#968-class wedge) — no further stage execution will resolve it",
					Consumes:     consumesNone,
					Reason:       "documented recovery: review the diff yourself, approve the PR with an operator verdict, merge, and file a follow-up issue for the unreviewed concerns",
				}},
			}
		}
		if run.PullRequestURL != nil && *run.PullRequestURL != "" {
			// Lifecycle owns its post-merge tail (#1370): when a
			// post_merge_observed audit entry is present the backend has
			// observed the PR merge resolve, so the approve_pr/fishhawk_merge_run
			// ritual is already complete. Surface succeeded_merged with only
			// the operator post_merge dev-host step (rebuild/reload stays an
			// operator/deploy concern, ADR-038) — dropping the now-done
			// approve_pr/fishhawk_merge_run steps.
			if mergeObserved {
				return &NextActions{State: "succeeded_merged", Actions: []SuggestedAction{postMergeStep(run)}}
			}
			// E38.3 (#1657): the acceptance stage was auto-terminated because the
			// approved plan declared verification.out_of_scope with no
			// acceptance_criteria — the run stays MERGE-ELIGIBLE (the same
			// merge-ritual actions), only the state label changes so the operator
			// knows why no acceptance verdict was recorded. Graceful degradation:
			// when the skip entry has aged out of the recent-audit window the flag
			// is false and the arm falls back to plain succeeded_pr_open, itself
			// merge-eligible.
			if acceptanceSkippedOutOfScope {
				return &NextActions{State: "succeeded_acceptance_skipped_out_of_scope", Actions: mergeRitualActions(run,
					"the run succeeded with its PR open; the acceptance stage was auto-terminated because the approved plan declared verification.out_of_scope with no acceptance_criteria (E38.3 / #1657) — still merge-eligible")}
			}
			// #2347: the acceptance stage short-circuited to a not_validated
			// verdict — it verified ZERO criteria. Merge-eligible like the arm
			// above (same merge ritual), but the state label and reason say what
			// actually happened so a terminal-run read does not report a pass that
			// never occurred. Same degradation: a verdict aged out of the
			// recent-audit window leaves the flag empty and falls back to plain
			// succeeded_pr_open, itself merge-eligible.
			if acceptanceVerdict == acceptanceVerdictNotValidated {
				return &NextActions{State: "succeeded_acceptance_not_validated", Actions: mergeRitualActions(run,
					"the run succeeded with its PR open; the acceptance stage verified ZERO acceptance criteria — either it short-circuited pre-spawn with no runner and no preview (#2347), or the validator RAN and skipped every criterion / itemized none (#3397) — merge-eligible, but NOT a validated pass: acknowledge in your merge verdict that acceptance validated nothing")}
			}
			// #2512: the terminal-run twin of the acceptance_undecidable arm. The
			// stage RAN and reported at least one criterion it could not DECIDE,
			// with nothing failing. Merge-eligible on the same merge ritual, and
			// the state label + reason are what keep a terminal-run read from
			// reporting a validated pass over an unevaluated criterion. Same
			// degradation: a verdict aged out of the recent-audit window leaves the
			// flag empty and falls back to plain succeeded_pr_open.
			if acceptanceVerdict == acceptanceVerdictUndecidable {
				return &NextActions{State: "succeeded_acceptance_undecidable", Actions: mergeRitualActions(run,
					"the run succeeded with its PR open; the acceptance stage could not DECIDE one or more acceptance criteria (#2512) — no criterion failed, so this is not a triage, and the run is merge-eligible with no arbitration. But it is NOT a validated pass: acknowledge in your merge verdict which criteria went undecided. "+acceptanceUndecidableCausesClause)}
			}
			// E72.12 / #3458: the terminal-run twin of the
			// acceptance_verdict_unshipped arm. The run reported succeeded with
			// its PR open, but the newest acceptance signal is a LIVE
			// acceptance_verdict_unshipped marker — nothing verified this head,
			// the server gate refuses the merge 409 acceptance_gate_not_passed,
			// and the recovery is fishhawk_retry_stage. NEVER the merge ritual:
			// falling to succeeded_pr_open here would offer approve_pr /
			// fishhawk_merge_run on a run the server cannot merge. Checked
			// beside the not_validated / undecidable twins and BEFORE the
			// succeeded_pr_open fallthrough. Same degradation as its siblings:
			// a marker aged out of the recent-audit window leaves the flag empty
			// and falls to succeeded_pr_open.
			if acceptanceVerdict == acceptanceVerdictUnshipped {
				return succeededAcceptanceVerdictUnshippedActions(run, acceptance)
			}
			// E72.56 / #4072: the terminal-run twin of the
			// acceptance_verdict_pending arm. The acceptance stage settled
			// succeeded inside the in-flight window and its verdict has not
			// landed yet (the runner ships it AFTER the trace upload settles the
			// stage). NEVER the merge ritual — nothing has verified this head yet
			// — and never fishhawk_retry_stage: wait for the verdict. Checked
			// beside the unshipped twin and BEFORE the succeeded_pr_open
			// fallthrough. acceptanceVerdictSignal already returns "" when the
			// out-of-scope skip marker is in the window, so this cannot shadow the
			// skip arm above.
			if acceptanceVerdict == acceptanceVerdictPending {
				return acceptanceVerdictPendingActions("succeeded_acceptance_verdict_pending", run, acceptance)
			}
			return &NextActions{State: "succeeded_pr_open", Actions: mergeRitualActions(run, "the run succeeded with its PR open")}
		}
		return &NextActions{State: run.State}
	}

	// Implement-failure recovery arms apply whether the run row is failed
	// (the usual case — a failed stage fails the run) or still running.
	if impl != nil && impl.State == "failed" {
		return implementFailedNextActions(run, plan, stageByType(stages, "review"), impl)
	}

	// #4356: a non-terminal run with a FAILED acceptance stage is the server's
	// category-C acceptance park — the run stays running and the stage stays
	// retry-eligible. Checked BEFORE the cancelled/terminal arms and before the
	// implement settled path, so an open-concern hint arm cannot mask the retry.
	// A TERMINAL failed run keeps the bare {State: failed} arm below.
	if acceptance != nil && acceptance.State == "failed" && !runStateIsTerminal(run.State) {
		return acceptanceStageFailedNextActions(run, acceptance, stages)
	}

	// A run cancelled by its PR closing without merge (#4082). Checked AHEAD
	// of the generic terminal arm, which would read it as a bare cancelled.
	if run.State == "cancelled" && review != nil && review.State == "cancelled" &&
		run.PullRequestURL != nil && *run.PullRequestURL != "" {
		return cancelledPRClosedNextActions(run)
	}

	if runStateIsTerminal(run.State) {
		// failed/cancelled with no recovery arm (e.g. the plan stage
		// failed, or the run was cancelled): nothing legal to do on THIS
		// run — the block still names the state.
		return &NextActions{State: run.State}
	}

	// Plan stage arms.
	if plan != nil && !stageStateIsTerminal(plan.State) {
		return planStageNextActions(run, plan, planReviewStatus)
	}

	// Implement stage arms (the plan gate is behind us, or no plan stage
	// exists — the resume_run recovery-child shape).
	if impl != nil && (plan == nil || plan.State == "succeeded") {
		if a := implementStageNextActions(run, impl, review, acceptance, implementReviewStatus, hint, acceptanceSkippedOutOfScope, acceptanceArbitrated, acceptanceVerdict, acceptanceTriageDisposition); a != nil {
			return a
		}
	}

	// Review-first routes use workflow-derived admission metadata, never the
	// absence of a PR URL as permission to submit an operator approval.
	if a := humanReviewGateNextActions(run, stages); a != nil {
		return a
	}

	// Release-workflow loop arm (E33.5 / #1590, ADR-051). A delegating
	// WorkflowID == "release" run drives the operator through
	// prepare -> preview -> cut -> (human-led tag push) -> publish, tracked via
	// the release_notes-artifact / release_cut / release_published signals plus
	// the deploy stage state (all computed in getRunStatus). Placed BEFORE the
	// generic deploy arm so a release run gets release-verb next-actions (the
	// operator loop) rather than the plain deploy-approval gate; a non-release
	// delegating run (release.IsRelease false) skips this and reaches the deploy
	// arm unchanged. Display-only — like every other arm it never gates the run.
	if release.IsRelease {
		if a := releaseStageNextActions(run, release, stageByType(stages, "deploy")); a != nil {
			return a
		}
	}

	// Deploy stage arms (E23.13 / #1429). A standalone delegating release run
	// has a single deploy stage and no plan/implement of its own, so it falls
	// through every arm above; without this it would read as unclassified.
	// Placed AFTER the implement arm and BEFORE the no-stages / unclassified
	// fallback.
	if deploy := stageByType(stages, "deploy"); deploy != nil && !stageStateIsTerminal(deploy.State) {
		return deployStageNextActions(run, deploy)
	}

	// A run with no stage rows yet (just created; stages not materialized).
	if len(stages) == 0 {
		return &NextActions{
			State: "stages_pending",
			// The bare FLOOR, not the derived cadence (E48.62 / #2489): no
			// stage row exists yet, so there is no started_at to derive
			// elapsed from and nothing has begun consuming the prediction.
			// Polling tightly is correct — the caller is waiting for the
			// stages to materialize, which is a sub-second event.
			Actions: []SuggestedAction{pollAction(run,
				suggestedStageWaitPollIntervalSeconds,
				"the run has no stage rows yet — re-poll until the stages materialize")},
		}
	}

	return unclassifiedNextActions(run, stages)
}

// humanReviewGateNextActions handles human review workflows without an
// implement stage. Routing metadata comes from the same server predicate as
// approval admission. Missing/unknown metadata never grants direct approval.
func humanReviewGateNextActions(run *Run, stages []Stage) *NextActions {
	if stageByType(stages, "implement") != nil {
		return nil
	}
	review := stageByType(stages, "review")
	if review == nil || review.Executor.Kind != "human" ||
		(review.State != "pending" && review.State != "dispatched" && review.State != "running" && review.State != "awaiting_approval") {
		return nil
	}
	if review.ReviewGateAdmission == "pull_request_managed" {
		if run.PullRequestURL == nil || *run.PullRequestURL == "" || review.State != "awaiting_approval" {
			return &NextActions{State: "human_review_awaiting_pull_request", Actions: []SuggestedAction{{
				Action: "attach_pull_request", Params: map[string]string{"run_id": run.ID, "stage_id": review.ID},
				Precondition: "publish the operator-authored PR, then attach its validated pull_request artifact; retry an identical upload to heal interrupted initialization",
				Consumes:     consumesNone,
				Reason:       "the workflow declares a PR-managed human review gate; POST the pull_request artifact to /v0/runs/" + run.ID + "/pull-request?stage_id=" + review.ID + " — this initializes review and never approves it",
			}}}
		}
		return &NextActions{State: "human_review_pull_request", Actions: []SuggestedAction{{
			Action: "review_pull_request", Params: map[string]string{"run_id": run.ID, "pr_url": *run.PullRequestURL},
			Precondition: "a human reviews on the forge under the workflow's approver constraints; verified landing, not an in-Fishhawk approval, completes this gate",
			Consumes:     consumesNone, Reason: "review the attached PR; after forge approval and green checks use fishhawk_merge_run to merge it",
		}}}
	}
	if review.ReviewGateAdmission != "admitted" {
		return &NextActions{State: "human_review_gate_unresolved", Actions: []SuggestedAction{pollAction(run,
			suggestedStageWaitPollIntervalSeconds,
			"human review routing is unresolved ("+review.ReviewGateAdmission+"); inspect the cached workflow and server version — missing metadata is not approval permission")}}
	}
	if review.State != "awaiting_approval" {
		return nil
	}
	return &NextActions{
		State: "human_review_gate_parked",
		Actions: []SuggestedAction{
			{
				Action: "approve_review_gate",
				Params: map[string]string{
					"run_id":   run.ID,
					"stage_id": review.ID,
					"attest":   "<what you verified on the forge>",
				},
				Precondition: "the gate declares executor: human with not: [agent], so it needs a HUMAN-held operator credential: there is NO MCP verb for it, and a delegated operator-agent token is refused 403 operator_agent_forbidden BY DESIGN",
				Consumes:     consumesApprovalSlot,
				Reason:       "the run has no implement stage and is parked at its human review gate — approve it from the operator host with `fishhawk approve-review-gate <run-id> --attest \"...\"` (E54.55 / #3051); on a backlog_grooming run the attestation records that a HUMAN checked the FORGE, not the run summary",
			},
			{
				Action:       "fishhawk_list_audit",
				Params:       map[string]string{"run_id": run.ID},
				Precondition: "always legal (read-only)",
				Consumes:     consumesNone,
				Reason:       "read what the server-side apply actually recorded before you attest — the attestation is a claim about the forge, so check the recorded mutations against it first",
			},
		},
	}
}

// planStageNextActions covers the plan stage's non-terminal states:
// not started, running, and parked at the approval gate (split on
// whether the plan review has settled).
func planStageNextActions(run *Run, plan *Stage, planReviewStatus *ReviewStatus) *NextActions {
	switch plan.State {
	case "running":
		return &NextActions{
			State: "plan_running",
			Actions: []SuggestedAction{pollAction(run,
				derivedStageWaitPollInterval(run, plan),
				"the plan stage is executing — re-poll until plan_stage_wait_status goes terminal")},
		}
	case "awaiting_input":
		// The planner parked at awaiting_input with a clarification_request
		// (#1080/#1057): the issue was not yet plannable, so the operator
		// must answer the parked questions before planning resumes.
		// fishhawk_answer_clarification (#1088) records the answers as a
		// dedicated clarification_answered audit entry and re-opens the SAME
		// plan stage — no new run, no duplicate reviews (distinct from
		// fishhawk_resume_run, which mints a child run).
		return &NextActions{
			State: "plan_awaiting_input",
			Actions: []SuggestedAction{{
				Action:       "fishhawk_answer_clarification",
				Params:       map[string]string{"run_id": run.ID},
				Precondition: "the plan stage parked at awaiting_input with a clarification_request; read the parked questions first (fishhawk_get_run_status or fishhawk_list_audit on category clarification_requested)",
				Consumes:     consumesNone,
				Reason:       "answer the planner's parked questions; the answers inject into the resumed plan agent's binding conditions and re-open this plan stage in the SAME run — pass one {id, answer} per parked question",
			}},
		}
	case "awaiting_approval":
		if planReviewStatus != nil && planReviewStatus.Status == "pending" {
			return &NextActions{
				State: "plan_review_pending",
				Actions: []SuggestedAction{
					pollAction(run, suggestedReviewPollIntervalSeconds,
						"the plan review was dispatched but no verdict has landed — read it before approving, do NOT approve yet"),
					{
						Action:       "fishhawk_await_review",
						Params:       map[string]string{"run_id": run.ID, "stage": "plan"},
						Precondition: "optional convenience block over the same poll",
						Consumes:     consumesNone,
						Reason:       "blocks until the plan review reaches a terminal status",
					},
				},
			}
		}
		// R40 (#5211): a settled reject verdict is advisory input the operator
		// arbitrates. The approve and reject reasons name the arbitration; the
		// arm keeps exactly its three actions either way.
		approveArbitration, rejectArbitration := "", ""
		if planReviewRejected(planReviewStatus) {
			approveArbitration = planGateApproveOverRejectReason
			rejectArbitration = planGateRejectOnRejectReason
		}
		return &NextActions{
			State: "plan_gate_parked",
			Actions: []SuggestedAction{
				{
					Action:       "fishhawk_approve_plan",
					Params:       map[string]string{"run_id": run.ID},
					Precondition: "read fishhawk_get_plan and the reviewer verdicts first and pass its plan_artifact_id; scope amendments in the approval reason must name files as dir/name.ext (or use add_scope_files)" + planGateApprovePreconditionRules,
					Consumes:     consumesApprovalSlot,
					Reason:       "the plan is parked at its approval gate" + reviewVerdictSummary(planReviewStatus) + approveArbitration,
				},
				{
					Action:       "fishhawk_revise_plan",
					Params:       map[string]string{"run_id": run.ID, "constraint": "<binding design constraint>"},
					Precondition: "the plan's direction is sound but a design constraint must change before it proceeds; cheaper than a reject → fresh-run replan",
					Consumes:     consumesApprovalSlot,
					Reason:       "re-plans IN PLACE with your binding constraint injected and the prior plan as the revision base; re-enters the review → approve gate (bounded, default one pass)",
				},
				{
					Action:       "fishhawk_reject_plan",
					Params:       map[string]string{"run_id": run.ID},
					Precondition: "the plan takes a wrong fork that approval conditions cannot amend",
					Consumes:     consumesApprovalSlot,
					Reason:       "a detailed rejection reason propagates to a NEW run for the same issue as PriorRejectionFeedback" + rejectArbitration,
				},
			},
		}
	case "dispatched":
		return &NextActions{
			State:   "plan_dispatched",
			Actions: []SuggestedAction{dispatchedStagePoll(run, "plan")},
		}
	default: // pending | awaiting_host_dispatch | awaiting_children
		return &NextActions{State: "plan_pending", Actions: dispatchOrPollActions(run, "plan", plan)}
	}
}

// planGateApprovePreconditionRules extends the plan_gate_parked approve
// precondition with the two checks that are cheap at the gate and expensive
// after it (#5211 R1, R35). R1: only a plan declaring delivery partial keeps
// the triggering issue open, so a plan that silently covers part of the issue
// closes it anyway. R35: an all-skip_expected plan short-circuits acceptance to
// not_validated, so the lever has to be pulled before approval.
const planGateApprovePreconditionRules = "; a plan that does not declare delivery partial closes the triggering issue on merge, so confirm it delivers the whole issue or revise it to declare partial; " +
	"if fishhawk_get_plan's plan_warnings reports every acceptance criterion skip_expected, act now: revise for a drivable criterion, or revise to declare acceptance_surface none when the change has no operator-observable surface, " +
	"because otherwise the acceptance stage short-circuits to not_validated and verifies zero criteria"

// planGateApproveOverRejectReason and planGateRejectOnRejectReason name the
// R40 arbitration (#5211) on the plan_gate_parked approve and reject reasons
// when a settled plan review returned reject. Both end with
// verifyRejectingClaimOnTreeClause (#5216 R11/R16): a split is decided on the
// tree, not on the verdicts' prose.
const (
	planGateApproveOverRejectReason = " — a plan reviewer returned reject, so arbitrate: when the approach is sound and the reviewer found a localized defect, approve over the reject with a surgical condition that fixes that defect; " + verifyRejectingClaimOnTreeClause
	planGateRejectOnRejectReason    = " — a plan reviewer returned reject: reject and replan when the reviewer showed a wrong approach; a localized defect in a sound approach is an approve with a surgical condition instead; " + verifyRejectingClaimOnTreeClause
)

// verifyRejectingClaimOnTreeClause is the ONE shared wording of the #5216
// R11/R16 rule: when reviewers split or a reviewer rejects, the operator checks
// the rejecting claim against the tree instead of weighing two verdicts'
// prose. Used by the plan-gate arbitration reasons above, which are gated on
// planReviewRejected; the merge_and_file_follow_up precondition, reached with
// or without a reject, carries the general verifyOpenConcernsOnTreeClause
// (review_action_hint.go).
const verifyRejectingClaimOnTreeClause = "decide by checking the rejecting reviewer's claim against the tree (run the code, grep the cited symbol), not by weighing the two verdicts' prose"

// planReviewRejected reports whether any settled plan-review verdict is a
// reject. It is read only on the plan_gate_parked arm, which the pending
// branch has already excluded, so every verdict it sees has landed.
func planReviewRejected(rs *ReviewStatus) bool {
	if rs == nil {
		return false
	}
	for _, rev := range rs.Reviews {
		if rev.Verdict == "reject" {
			return true
		}
	}
	return false
}

// implementReviewPendingNextActions is the implement_review_pending arm: the
// implement review round is in flight, so poll (or block on
// fishhawk_await_review) until it settles. fishhawk_drive_run's deadline return
// reuses it for the implement_review_in_flight round hold (#5298).
func implementReviewPendingNextActions(run *Run, st *ReviewStatus) *NextActions {
	return &NextActions{
		State: "implement_review_pending",
		Actions: []SuggestedAction{
			pollAction(run, suggestedReviewPollIntervalSeconds,
				implementReviewMergeHint(st)),
			{
				Action:       "fishhawk_await_review",
				Params:       map[string]string{"run_id": run.ID, "stage": "implement"},
				Precondition: "optional convenience block over the same poll",
				Consumes:     consumesNone,
				Reason:       "blocks until the implement review reaches a terminal status",
			},
		},
	}
}

// implementReviewRoundShape is which recovery the implement_review_not_started
// arm offers (#5298 W2). The server starts a decomposed parent's first
// consolidated round through fishhawk_rerun_review and identifies the parent
// by its children, never by dispatched_at (review_rerun.go
// rerunFirstConsolidatedRound), so only a positive signal picks either shape.
type implementReviewRoundShape int

const (
	// implementReviewShapeUnknown: nothing in the snapshot proves either
	// shape. A fan-in verify pass dispatches a decomposed parent's implement
	// stage (stamping dispatched_at) before its first consolidated round, so a
	// dispatched implement stage alone proves nothing.
	implementReviewShapeUnknown implementReviewRoundShape = iota
	// implementReviewShapeDecomposedParent: the run is a decomposed parent.
	implementReviewShapeDecomposedParent
	// implementReviewShapeNotDecomposed: the run is positively not a
	// decomposed parent, so fishhawk_rerun_review refuses no_review_round.
	implementReviewShapeNotDecomposed
)

// implementReviewShapeOf reads the shape from the run and its implement stage
// alone. A run minted as a fan-out child is not a parent (the server refuses
// its first round no_review_round). A succeeded implement stage with no
// dispatched_at is a decomposed parent's: the stage transition table makes
// succeeded reachable without a 'dispatched' entry only from
// awaiting_children, and dispatched_at is stamped on every entry into
// 'dispatched' and never cleared. Anything else is unknown here; the status
// and drive surfaces resolve it from the run's plan_decomposed record
// (resolveImplementReviewNotStartedShape).
func implementReviewShapeOf(run *Run, impl *Stage) implementReviewRoundShape {
	if run != nil && run.DecomposedFrom != nil && *run.DecomposedFrom != "" {
		return implementReviewShapeNotDecomposed
	}
	if impl != nil && impl.State == "succeeded" && impl.DispatchedAt == nil {
		return implementReviewShapeDecomposedParent
	}
	return implementReviewShapeUnknown
}

// A suggested dispatch can run under a different launcher. Only the
// server's entitlement verdict is known at this point.
func specDispatchAdvice(run *Run, acceptance Stage) string {
	code := ""
	if acceptance.AcceptanceProvisionEntitlement != "enabled" {
		code = specProvisionNotEnabled
	}
	return specProvisionRemedy(code, run.Repo)
}

// implementReviewNotStartedNextActions is the implement_review_not_started arm
// (#5298): the workflow declares implement agent reviewers
// (review_agents_configured > 0) but no round is recorded for the implement
// stage's current head, so the host dispatcher and fishhawk_drive_run hold
// acceptance. It leads with a poll. The recovery verb depends on the shape:
// a decomposed parent's consolidated round is started by fishhawk_rerun_review
// (#4282); on a run that is positively not a decomposed parent that verb
// refuses (no_review_round), because the round was never written at trace
// time (the plan failed to load or the review prompt build failed), so a
// local operator dispatches acceptance by hand; a github_actions run only
// polls (nothing runs from the operator host). An UNKNOWN shape offers
// fishhawk_rerun_review, never an acceptance dispatch: a missed decomposed
// parent must not be steered to acceptance with no consolidated review, and on
// any other run the verb refuses write-free.
func implementReviewNotStartedNextActions(run *Run, shape implementReviewRoundShape, acceptance Stage) *NextActions {
	const hold = "the workflow declares implement agent reviewers but no review round is recorded for the implement stage's current head; acceptance dispatches once the round starts and settles"
	if shape == implementReviewShapeNotDecomposed && run.RunnerKind == "github_actions" {
		return &NextActions{State: "implement_review_not_started", Actions: []SuggestedAction{
			pollAction(run, suggestedReviewPollIntervalSeconds,
				hold+"; runner_kind github_actions auto-dispatches the acceptance stage — nothing to run from the operator host; re-poll"),
		}}
	}
	actions := []SuggestedAction{
		pollAction(run, suggestedReviewPollIntervalSeconds, hold+" — re-poll"),
	}
	switch shape {
	case implementReviewShapeDecomposedParent:
		actions = append(actions, SuggestedAction{
			Action:       "fishhawk_rerun_review",
			Params:       map[string]string{"run_id": run.ID},
			Precondition: "the round never starts: this decomposed parent's consolidated review dispatch did not run (for example, it could not reach the forge). Read the implement review_status with fishhawk_get_run_status first",
			Consumes:     consumesNone,
			Reason:       "starts a decomposed parent's first consolidated implement review round (#4282); acceptance then dispatches once that round settles",
		})
	case implementReviewShapeNotDecomposed:
		dispatch := SuggestedAction{
			Action:       "fishhawk_dispatch_stage",
			Params:       map[string]string{"run_id": run.ID, "stage": "acceptance"},
			Precondition: "the implement review round was never recorded for the implement stage's current head (no implement_review_started row: the plan failed to load or the review prompt build failed at trace time), so no round will start on its own and fishhawk_rerun_review refuses no_review_round. Read the run status first and accept that acceptance then runs with no implement agent review",
			Consumes:     consumesNone,
			Reason:       "dispatches the held acceptance stage by hand; the host dispatcher keeps holding it while the round is missing. Pass auto_preview=true only when the acceptance stage declares a registered target.provisioner or FISHHAWK_ACCEPTANCE_PREVIEW_CMD is set on this host: otherwise auto_preview refuses preview_unconfigured (declare target: {provisioner: none} for an externally managed target), and the host dispatcher refuses an undeclared stage the same way",
		}
		if isSpecProvisionStage(acceptance) {
			remedy := specDispatchAdvice(run, acceptance)
			dispatch.Precondition += ". " + remedy
			dispatch.Reason = "Dispatch the held acceptance stage by hand only after checking the missing implement review. " + remedy
		}
		actions = append(actions, dispatch)
	default:
		actions = append(actions, SuggestedAction{
			Action:       "fishhawk_rerun_review",
			Params:       map[string]string{"run_id": run.ID},
			Precondition: "the round never starts and this snapshot could not tell whether the run is a decomposed parent (its implement stage was dispatched, for example by a fan-in verify pass, and no plan_decomposed read settled it). On a decomposed parent this starts the first consolidated round; on any other run it refuses no_review_round write-free, and fishhawk_get_run_status then names the hand acceptance dispatch",
			Consumes:     consumesNone,
			Reason:       "starts a decomposed parent's first consolidated implement review round (#4282) without risking an acceptance dispatch that skips the consolidated review",
		})
	}
	return &NextActions{State: "implement_review_not_started", Actions: actions}
}

// implementStageNextActions covers the implement stage's post-plan
// states. Returns nil when no arm matches (the caller falls through to
// the unclassified fallback). acceptance is the run's acceptance stage
// (nil when the workflow declares none, E31.9); when present it gates
// the merge, so the settled path branches to the acceptance arm before
// the merge ritual. acceptanceVerdict / acceptanceTriageDisposition are
// the signals extracted from the acceptance_outcome_recorded /
// acceptance_triage_decided audit payloads. acceptanceSkippedOutOfScope is the
// recent-audit-window flag threaded down so the acceptance arm can recognize an
// E38.3 / #1877 out-of-scope skip as a merge-eligible disposition.
// review is the run's review stage (nil when the workflow declares none); it is
// read ONLY by the #3116 fix-up-gate check below, which decides whether
// recommending fishhawk_fixup_stage would point at a verb the endpoint refuses.
func implementStageNextActions(run *Run, impl, review, acceptance *Stage, implementReviewStatus *ReviewStatus, hint *ReviewActionHint, acceptanceSkippedOutOfScope, acceptanceArbitrated bool, acceptanceVerdict, acceptanceTriageDisposition string) *NextActions {
	switch impl.State {
	case "pending", "awaiting_host_dispatch":
		// pending and awaiting_host_dispatch (#1912) both await a host spawn — the
		// operator host may dispatch an eligible park. Poll dispatched attempts.
		return &NextActions{State: "implement_pending", Actions: dispatchOrPollActions(run, "implement", impl)}
	case "dispatched":
		return &NextActions{
			State:   "implement_dispatched",
			Actions: []SuggestedAction{dispatchedStagePoll(run, "implement")},
		}
	case "awaiting_children":
		// A DECOMPOSED PARENT parked at awaiting_children (#1147): the legal
		// next move is to fan out the still-pending children, and the
		// children_status block on this same snapshot carries each child's
		// live state + the fan-in/integration phase. Dedicated arm so the
		// operator is pointed at fishhawk_run_children + children_status
		// instead of the generic dispatch-or-poll for a single stage.
		return &NextActions{State: "implement_awaiting_children", Actions: awaitingChildrenActions(run)}
	case "running":
		return &NextActions{
			State: "implement_running",
			Actions: []SuggestedAction{pollAction(run,
				derivedStageWaitPollInterval(run, impl),
				"the implement stage is executing — re-poll until implement_stage_wait_status goes terminal")},
		}
	case "awaiting_scope_decision":
		// #1231, generalized by #2501: the implement stage's ONLY committed-tree
		// gate failure was a shortfall of EITHER class — the #1151
		// missing-declared-scope-file check or the #1171 binding-assertion
		// check — and verify otherwise passed, so the runner pushed the
		// gate-verified commit to the run branch (no PR) and PARKED here instead
		// of failing category-B. The legal next move is the in-band operator
		// decision: exempt (return the stage to dispatch so the held commit's PR
		// opens with NO agent re-run) or fail (fall through to category-B). The
		// shortfall (missing_paths / unsatisfied_assertions) + held SHA are on
		// the scope_completeness_parked audit entry.
		return &NextActions{
			State: "implement_awaiting_scope_decision",
			Actions: []SuggestedAction{{
				Action:       "fishhawk_decide_scope_completeness",
				Params:       map[string]string{"run_id": run.ID, "decision": "exempt|amend|fail"},
				Precondition: "the implement stage parked at awaiting_scope_decision (its SOLE committed-tree gate shortfall was the #1151 missing-declared-scope-file check, an #1171 unsatisfied binding assertion, OR a #2548 build-required scope drift on a decomposition child; the gate-verified commit is already on the run branch). Read the shortfall (missing_paths / unsatisfied_assertions / build_required_paths) + held SHA from the scope_completeness_parked audit entry first",
				Consumes:     consumesNone,
				Reason:       "decide in-band: exempt accepts the already-committed tree and returns the stage to dispatch, so the held commit's PR opens with NO agent re-run (on a local run, dispatch the stage to spawn the runner); amend widens this stage's scope with the paths you name and resumes it so the agent re-runs — the ONLY non-fail resolution for a build_required_paths park, whose exempt is refused because its held tree is red by construction; fail falls through to today's category-B fail-and-restore",
			}},
		}
	case "awaiting_approval", "succeeded":
		if implementReviewStatus != nil && implementReviewStatus.Status == "pending" {
			return implementReviewPendingNextActions(run, implementReviewStatus)
		}
		// #5298: the workflow declares implement agent reviewers but no round is
		// recorded for the implement stage's current head, so the host dispatcher
		// and fishhawk_drive_run hold acceptance (implement_review_not_started).
		// Name that hold rather than offering an acceptance dispatch they refuse.
		if implementReviewStatus != nil && implementReviewStatus.Status == "none" && implementReviewExpected(impl) && acceptance != nil && (acceptance.State == "pending" || acceptance.State == "awaiting_host_dispatch") {
			return implementReviewNotStartedNextActions(run, implementReviewShapeOf(run, impl), *acceptance)
		}
		if hint != nil {
			// #3116: recommending fishhawk_fixup_stage is only legal while the
			// fix-up gate is actually open. In a workflow that orders acceptance
			// BEFORE review (feature_change), a succeeded implement stage sits with
			// its review stage still `pending`, and run.findOpenReviewStage refuses
			// the fix-up with 422 fixup_not_applicable. The classifier used to
			// recommend it anyway — a surface naming a verb the endpoint refuses.
			// Both arms keep fishhawk_defer_concern (legal now, spends no fix-up
			// budget) and the hint keeps reporting remaining_fixup_budget, so the
			// operator sees the route-back survives the wait.
			if !fixupGateOpen(impl, review) {
				if acceptance != nil && !stageStateIsTerminal(acceptance.State) {
					return &NextActions{State: "implement_concerns_open_acceptance_pending", Actions: hint.gateClosedActions(run, acceptance)}
				}
				return &NextActions{State: "implement_concerns_open_gate_closed", Actions: hint.gateClosedActions(run, nil)}
			}
			// #4801: the gate is OPEN (implement succeeded, review parked) but a
			// fix-up push re-opened (or nothing ran) the acceptance stage, so the
			// merge cannot fire until it settles. Lead with the acceptance move
			// and drop merge_and_file_follow_up — a merge offer here names a verb
			// the endpoint refuses (#3116 class). The commit-yourself flow
			// (implement awaiting_approval is its own gate, acceptance not yet
			// reached) keeps today's arm.
			if impl.State == "succeeded" && acceptanceHoldsMerge(acceptance) {
				return &NextActions{State: stateConcernsOpenAcceptanceUnsettled, Actions: hint.acceptanceUnsettledActions(run, impl.ID, acceptance)}
			}
			// Open concerns: embed the hint's options as actions. The
			// entries derive FROM the computed ReviewActionHint value
			// (review_action_hint.go), so the two surfaces agree by
			// construction.
			return &NextActions{State: "implement_concerns_open", Actions: hint.suggestedActions(run, impl.ID)}
		}
		// Review settled with nothing to route back — UNLESS a retry DISCARDED
		// the prior attempt's concerns rather than anything answering them
		// (E45.83 / #3618). That discard is a supersede, so open_implement is 0
		// and every open-concern surface is empty, yet the defects the discarded
		// concerns named may well survive on the tree this gate is about to
		// merge. Lead with the recovery instead of the merge ritual.
		if n := supersededImplementCount(run); n > 0 {
			return &NextActions{
				State:   "implement_gate_settled_after_supersede",
				Actions: supersededSettledActions(run, impl, acceptance, n, acceptanceSkippedOutOfScope, acceptanceArbitrated, acceptanceVerdict, acceptanceTriageDisposition),
			}
		}
		// When the workflow declares an acceptance stage (E31.9 / ADR-049), it
		// gates the merge — branch to the acceptance arm BEFORE the merge ritual.
		if acceptance != nil {
			return acceptanceStageNextActions(run, acceptance, acceptanceSkippedOutOfScope, acceptanceArbitrated, acceptanceVerdict, acceptanceTriageDisposition)
		}
		// No acceptance stage: the PR is the next surface — approve and merge.
		return &NextActions{State: "implement_gate_settled", Actions: mergeRitualActions(run, "the implement review is settled with no open concerns")}
	default:
		return nil
	}
}

// stateConcernsOpenAcceptanceUnsettled is the #4801 concerns-open arm: the
// fix-up gate is open but the acceptance stage is non-terminal, so the merge is
// held. stateConcernsOpenAcceptanceReopened is its relabel when a stage-scoped
// acceptance_reopened audit entry says a fix-up push is why
// (foldAcceptanceRedispatchAdvisory).
const stateConcernsOpenAcceptanceUnsettled = "implement_concerns_open_acceptance_unsettled"

const stateConcernsOpenAcceptanceReopened = "implement_concerns_open_acceptance_reopened"

// acceptanceHoldsMerge reports whether the acceptance stage still holds the
// merge: it exists and has not settled on this head (#4801).
func acceptanceHoldsMerge(acceptance *Stage) bool {
	return acceptance != nil && !stageStateIsTerminal(acceptance.State)
}

// supersededImplementCount reads the run-status concerns block's
// retry-discarded implement-stage count (E45.83 / #3618). It returns 0 for both
// degraded shapes, deliberately: an ABSENT concerns block (the store was
// unavailable) and a NIL SupersededImplement (a backend peer predating the
// field) are both "unknown", and the fail-safe answer to unknown is today's
// classification — the merge ritual is still offered either way, so fabricating
// a demotion from a missing number would be a claim the peer never made.
func supersededImplementCount(run *Run) int {
	if run == nil || run.Concerns == nil || run.Concerns.SupersededImplement == nil {
		return 0
	}
	n := *run.Concerns.SupersededImplement
	if n < 0 {
		// Defensive: a negative count is not a fact any backend emits. Treat it
		// as unknown rather than as a discard.
		return 0
	}
	return n
}

// supersededSettledActions builds the implement_gate_settled_after_supersede
// action list (E45.83 / #3618): the RECOVERY actions first — read the
// discarded concerns out of the gate view's settled[] ledger, check whether
// each defect survives with a plan_crosscheck specialist job (ADR-097 D1,
// #4301), then route them back — followed by whatever the ordinary settled arm would have produced,
// appended UNCHANGED. Nothing is removed: the acceptance gate is not skipped,
// and where the ordinary arm offers the merge ritual it is still offered, with a
// reason that names the discard instead of claiming the review settled.
func supersededSettledActions(run *Run, impl, acceptance *Stage, discarded int,
	acceptanceSkippedOutOfScope, acceptanceArbitrated bool,
	acceptanceVerdict, acceptanceTriageDisposition string) []SuggestedAction {
	implStageID := ""
	if impl != nil {
		implStageID = impl.ID
	}
	actions := []SuggestedAction{
		{
			Action:       "fishhawk_get_gate_view",
			Params:       map[string]string{"run_id": run.ID, "stage_kind": "implement"},
			Precondition: "none — read-only",
			Consumes:     consumesNone,
			Reason:       fmt.Sprintf("%d implement-review concern(s) from a PRIOR attempt were DISCARDED by a retry (state superseded), so no open concern remains — but nothing ANSWERED them. The settled[] ledger carries each one's id, reviewer_model, severity, category and note; read it before deciding whether the defects survive on this tree", discarded),
		},
		supersededCrosscheckAction(run, discarded),
		{
			Action:       "fishhawk_fixup_stage",
			Params:       map[string]string{"stage_id": implStageID, "concern_ids": "<superseded ids from gate_view settled[]>"},
			Precondition: "the implement stage is parked at its review gate (or succeeded with the PR open); stay on a clean default branch — the runner owns the run branch in its lineage worktree",
			Consumes:     consumesFixupBudget,
			Reason:       fmt.Sprintf("route any of the %d discarded concern(s) back against the NEW tree: a SUPERSEDED implement-stage id is accepted by concern_ids and re-opens with its reviewer, round and severity intact, then is tracked to closure like any routed concern. Skip this only once the plan_crosscheck job's evidence shows each defect absent from the retried tree", discarded),
		},
	}
	if acceptance != nil {
		// The acceptance gate is NOT skipped — the ordinary arm's actions ride
		// along unchanged behind the recovery actions.
		if acc := acceptanceStageNextActions(run, acceptance, acceptanceSkippedOutOfScope, acceptanceArbitrated, acceptanceVerdict, acceptanceTriageDisposition); acc != nil {
			return append(actions, acc.Actions...)
		}
		return actions
	}
	return append(actions, mergeRitualActions(run,
		fmt.Sprintf("the implement review has no open concerns, but %d were DISCARDED by a retry rather than addressed — merge only if you have read their notes in the gate view's settled[] ledger and the plan_crosscheck job's evidence shows each defect absent from this tree", discarded))...)
}

// supersededCrosscheckAction is the delegation step of the
// implement_gate_settled_after_supersede arm (ADR-097 D1, #4301): between
// reading the discarded concerns and routing them back, the operator checks
// whether each defect survives on the retried tree — and that check is
// evidence work, so it goes to a plan_crosscheck specialist job rather than an
// inline read of the tree. The job is read-only: it runs in a scratch clone in
// the local-verify group and writes only its job row and audit entries, so it
// consumes nothing. subject.head_sha is a field-path pointer (this package's
// documented convention for a value the Run mirror does not carry), not a
// resolved SHA: the mirror has no PR-head field and adding a wire field is out
// of scope.
func supersededCrosscheckAction(run *Run, discarded int) SuggestedAction {
	return SuggestedAction{
		Action: "fishhawk_request_specialist_job",
		Params: map[string]string{
			"kind":             specialistJobKindPlanCrosscheck,
			"subject.run_id":   run.ID,
			"subject.head_sha": "the PR head commit — gate_view merge_candidate_verdict.head_sha when recorded",
			"inputs":           "questions[]: one probe (path_exists / file_contains / go_test) per discarded concern from gate_view settled[]",
			"working_dir":      "<absolute checkout path>",
		},
		Precondition: "none — read-only evidence: the job runs in a scratch clone in the local-verify group and writes only its job row and audit entries",
		Consumes:     consumesNone,
		Reason:       fmt.Sprintf("check whether each of the %d DISCARDED concern(s) still holds on the retried tree: the job's typed verdict (pass / fail / inconclusive), not an inline read of the tree, decides whether each defect survives (ADR-097 D1). Read the result with fishhawk_get_specialist_job before routing anything back", discarded),
	}
}

// deployStageNextActions covers a delegating deploy stage's non-terminal
// states (E23.13 / #1429 / ADR-038). A deploy stage's gate is PRE-execution
// (its effect IS the side effect), so the operator judgment point is the
// approval at awaiting_deploy_approval; once approved, the backend triggers the
// external pipeline and the deployreconciler polls it to terminal
// (awaiting_deployment). The defensive pending/dispatched/running arms cover
// the brief windows the backend itself parks/advances the stage through — there
// is nothing for the operator to do but re-poll.
func deployStageNextActions(run *Run, deploy *Stage) *NextActions {
	switch deploy.State {
	case "awaiting_deploy_approval":
		// The pre-execution approval gate (the operator judgment point). The
		// deploy gate is approved via fishhawk_approve_deploy (E23.15 / #1432),
		// which resolves the type=deploy stage and composes the required
		// --environment=<env> (and optional --override-freeze) into the
		// approval comment the backend deploy pre-flight parses. The older
		// fishhawk_approve_plan hint failed here: it resolves a type=plan stage
		// first and errors on a plan-less release run before reaching the
		// approval endpoint. fishhawk_reject_deploy is the reject counterpart.
		return &NextActions{
			State: "deploy_gate_parked",
			Actions: []SuggestedAction{
				{
					Action:       "fishhawk_approve_deploy",
					Params:       map[string]string{"run_id": run.ID, "environment": "<one of the deploy stage's allowed_environments>"},
					Precondition: "the deploy stage is parked at its pre-execution approval gate (awaiting_deploy_approval); requires an operator token with write:deploy (ADR-038/#1390) and a required environment that is one of the deploy stage's allowed_environments (composed into the approval comment as --environment=<env>); pass override_freeze=true when the stage declares change_freeze. Confirm the corresponding change merged and the pre-flight deploy constraints (allowed_environments, change_freeze, required_upstream) hold before approving",
					Consumes:     consumesApprovalSlot,
					Reason:       "approve the deploy INTENT (ADR-038: a deploy stage's effect is the side effect, so the gate is pre-execution) — approval triggers the external pipeline; a production deploy pages the human regardless of runner kind",
				},
				{
					Action:       "fishhawk_reject_deploy",
					Params:       map[string]string{"run_id": run.ID},
					Precondition: "the deploy stage is parked at its pre-execution approval gate (awaiting_deploy_approval) and the deploy should NOT proceed; reject routes through advanceStage so it needs neither write:deploy nor an environment",
					Consumes:     consumesApprovalSlot,
					Reason:       "reject the deploy INTENT, failing the deploy gate without triggering the external pipeline",
				},
			},
		}
	case "awaiting_deployment":
		// Approved and triggered: the backend deployreconciler is polling the
		// external pipeline to terminal. Nothing for the operator to do but
		// re-poll.
		return &NextActions{
			State: "deploy_in_flight",
			Actions: []SuggestedAction{pollAction(run,
				derivedStageWaitPollInterval(run, deploy),
				"the deploy intent was approved and the external pipeline is running — the backend deployreconciler is polling it to terminal; re-poll until the deploy stage settles")},
		}
	case "dispatched", "running":
		// Defensive: brief windows the backend advances the stage through after
		// approval, before the reconciler picks it up. Poll.
		return &NextActions{
			State: "deploy_in_flight",
			Actions: []SuggestedAction{pollAction(run,
				derivedStageWaitPollInterval(run, deploy),
				"the deploy stage is advancing through the backend toward the external pipeline — re-poll until it settles")},
		}
	default: // pending
		// Defensive: a deploy-first run is parked at the gate at creation
		// (#1429), so a pending deploy stage is a transient pre-park window
		// (or a creation-time Advance that has not landed). Poll — the backend
		// parks it at the gate.
		return &NextActions{
			State: "deploy_initializing",
			Actions: []SuggestedAction{pollAction(run,
				derivedStageWaitPollInterval(run, deploy),
				"the deploy stage has not yet parked at its pre-execution approval gate — re-poll until it reaches awaiting_deploy_approval (the backend parks it at creation)")},
		}
	}
}

// releaseSignals bundles the release-workflow loop signals (E33.5 / #1590,
// ADR-051) the next_actions classifier reads for a WorkflowID == "release" run.
// getRunStatus derives them from data it already fetches — the run's
// WorkflowID (IsRelease), the deploy stage state, the release_cut /
// release_published audit entries in the recent-audit slice, and a
// release_notes-artifact presence probe — and threads them in as an additive
// value param. The zero value (IsRelease false) leaves every non-release run
// byte-identical, so the arm is inert for the whole existing surface. Like the
// rest of next_actions it is DISPLAY-ONLY: it never gates the release.
type releaseSignals struct {
	// IsRelease gates the release arm — true only for the delegating "release"
	// workflow.
	IsRelease bool
	// NotesPrepared is true once a release_notes artifact has been persisted
	// (the prepare verb ran). The persist endpoint creates an ARTIFACT and
	// emits no audit entry, so this is probed from the run's stage artifacts,
	// not the audit trail.
	NotesPrepared bool
	// Cut is true once a release_cut audit entry exists — the operator's
	// version decision is recorded (POST /v0/releases/cut). Records the
	// decision ONLY; it pushes no git tag.
	Cut bool
	// Published is true once a release_published audit entry exists — the notes
	// are live on the GitHub Release (POST /v0/releases/publish).
	Published bool
	// DeployState is the release run's deploy stage state ("" when absent). It
	// distinguishes pipeline_running (the pushed-tag pipeline is in flight)
	// from awaiting_publish (the pipeline has settled).
	DeployState string
	// RollbackOffer is the E35.3 / #1600 post-deploy rollback offer correlated
	// with the newest failed acceptance verdict (acceptanceRollbackOfferIn), or
	// nil when there is none. Unlike the fields above it is computed for EVERY
	// run — at BOTH nextActionsFor call sites (getRunStatus and run_stage) — off
	// the recent-audit slice already fetched, so it costs no round-trip and is
	// not gated on IsRelease. Additive: nil changes nothing; it is read only by
	// the acceptance_triage_rollback_offered / _initiated arm.
	RollbackOffer *acceptanceRollbackOffer
}

// releaseStageNextActions is the release-workflow loop arm (E33.5 / #1590,
// ADR-051), modeled on deployStageNextActions. It maps the five release-loop
// states to the correct operator verb:
//
//	notes_ready       -> prepare the notes  (fishhawk_release_notes, mode=prepare)
//	awaiting_cut      -> preview then cut    (fishhawk_release_notes preview; `fishhawk release cut`)
//	pipeline_running  -> poll                (the human pushed the tag; the pipeline runs)
//	awaiting_publish  -> publish             (`fishhawk release publish`)
//	published         -> poll                (the loop is complete)
//
// The version cut and the publish are CLI verbs (sibling slice) over the
// /v0/releases/cut and /v0/releases/publish endpoints, so they surface as
// named ritual steps (like approve_pr/merge_pr) rather than MCP tools — the
// only new MCP tool is fishhawk_release_notes (the prepare/preview pair). The
// tag push between cut and the pipeline stays a HUMAN git action per the
// delegating posture, called out in the awaiting_cut reason. States are checked
// most-advanced-first so the freshest signal wins. Every arm carries >= 1
// action, so the arm never returns an empty list.
func releaseStageNextActions(run *Run, sig releaseSignals, deploy *Stage) *NextActions {
	switch {
	case sig.Published:
		// The notes are live on the GitHub Release (a release_published audit
		// entry exists). The release loop is complete; the run winds down.
		return &NextActions{
			State: "published",
			Actions: []SuggestedAction{pollAction(run,
				derivedStageWaitPollInterval(run, deploy),
				"the release notes are published to the GitHub Release (a release_published audit entry exists) — the release loop is complete; re-poll until the run resolves")},
		}
	case sig.Cut && deployInFlight(sig.DeployState):
		// The version is cut and the human pushed the release tag; the external
		// release pipeline (the deploy stage) is in flight. Nothing for the
		// operator to do but re-poll until it settles.
		return &NextActions{
			State: "pipeline_running",
			Actions: []SuggestedAction{pollAction(run,
				derivedStageWaitPollInterval(run, deploy),
				"the version is cut and the release tag was pushed (a human git action); the external release pipeline is running (deploy stage in flight) — re-poll until it settles, then publish the notes")},
		}
	case sig.Cut:
		// Cut and the pipeline (if any) has settled — publish the prepared notes
		// to the GitHub Release.
		return &NextActions{
			State: "awaiting_publish",
			Actions: []SuggestedAction{{
				Action:       "release_publish",
				Params:       map[string]string{"run_id": run.ID},
				Precondition: "the version is cut (a release_cut audit entry exists) and — when a release pipeline gates it — the pipeline has settled; the GitHub Release for the pushed tag exists",
				Consumes:     consumesNone,
				Reason:       "publish the prepared notes with `fishhawk release publish` (POST /v0/releases/publish): it sets the GitHub Release body to the rendered markdown and records a release_published audit entry",
			}},
		}
	case sig.NotesPrepared:
		// Notes are persisted but no cut is recorded — preview them (and the
		// advisory semver bump hint) then record the version decision.
		return &NextActions{
			State: "awaiting_cut",
			Actions: []SuggestedAction{
				{
					Action:       "fishhawk_release_notes",
					Params:       map[string]string{"mode": "preview", "repo": run.Repo},
					Precondition: "a release_notes artifact is prepared but no release_cut decision is recorded; preview the rendered notes and the advisory semver bump hint before cutting",
					Consumes:     consumesNone,
					Reason:       "preview the prepared notes (read-only) to review the changelog and the suggested semver bump before recording the version decision",
				},
				{
					Action:       "release_cut",
					Params:       map[string]string{"run_id": run.ID},
					Precondition: "you have reviewed the previewed notes and chosen the release version",
					Consumes:     consumesNone,
					Reason:       "record the version decision with `fishhawk release cut` (POST /v0/releases/cut) — it writes a release_cut audit entry ONLY and pushes NO git tag. After cut, push the release tag yourself (a human git action) to trigger the external release pipeline",
				},
			},
		}
	default:
		// No notes persisted yet — the release run is ready for the operator to
		// prepare (render + persist) the notes.
		return &NextActions{
			State: "notes_ready",
			Actions: []SuggestedAction{{
				Action:       "fishhawk_release_notes",
				Params:       map[string]string{"mode": "prepare", "repo": run.Repo},
				Precondition: "the release run has no persisted release_notes artifact yet; choose the from/to ref range and the stage_id that keys the artifact",
				Consumes:     consumesNone,
				Reason:       "prepare the release notes: fishhawk_release_notes (mode=prepare) renders the merged-run evidence in the ref range — carrying the advisory semver bump hint — and persists a release_notes artifact the cut and publish verbs consume. Use mode=preview first for a read-only render",
			}},
		}
	}
}

// deployInFlight reports whether a deploy stage state is present and not yet
// terminal — the release arm reads it to split pipeline_running (the pushed-tag
// pipeline is running) from awaiting_publish (no pipeline, or it settled). An
// empty state (no deploy stage) is treated as not-in-flight so a release run
// without a deploy stage falls straight to awaiting_publish after the cut.
func deployInFlight(state string) bool {
	return state != "" && !stageStateIsTerminal(state)
}

// awaitingChildrenActions is the decomposed-parent fan-out arm (#1147): drive
// the still-pending children with fishhawk_run_children, then re-poll — the
// children_status block on the same get_run_status snapshot carries each
// child's live state and the fan-in/integration phase.
func awaitingChildrenActions(run *Run) []SuggestedAction {
	return []SuggestedAction{
		{
			Action:       "fishhawk_run_children",
			Params:       map[string]string{"run_id": run.ID, "workflow": run.WorkflowID},
			Precondition: "the decomposed plan is approved and the parent implement stage is awaiting_children; the children are discovered from the parent's plan_decomposed audit entry",
			Consumes:     consumesNone,
			Reason:       "fan out ALL still-pending decomposed children concurrently (idempotent: in-flight and terminal children are left untouched); a child failure is data, not an error",
		},
		// The bare FLOOR, not the derived cadence (E48.62 / #2489): this arm
		// holds no stage of its own (the parent's implement stage is parked,
		// and the interesting progress is on the CHILD runs, each carrying
		// its own prediction and its own elapsed). Deriving from the parked
		// parent would advertise a cadence for the wrong thing.
		pollAction(run, suggestedStageWaitPollIntervalSeconds,
			"the parent is awaiting_children — re-poll and read the children_status block for each child's live state and the fan-in/integration phase (running_children, ready_to_integrate, integrated, or integration_conflict)"),
	}
}

// reviveRunAction is the fishhawk_revive_run suggestion (#1915) offered on the
// failed-run recovery arms alongside fishhawk_retry_stage. Revive re-parks
// EVERY retryable failed stage WITHOUT dispatching (no orchestrator handoff),
// so it is the safe move when a sibling stage's failure flipped the run
// terminal while a healthy stage's review is still settling — distinct from
// fishhawk_retry_stage, which re-opens ONE stage and performs the orchestrator
// handoff. That handoff auto-dispatches only for runner_kind github_actions /
// gitlab_ci; on runner_kind local it parks the stage at awaiting_host_dispatch
// for a host-side dispatch (E45.89 / #3624). Like retry, each re-park consumes
// that stage's per-stage retry budget.
func reviveRunAction(run *Run) SuggestedAction {
	return SuggestedAction{
		Action:       "fishhawk_revive_run",
		Params:       map[string]string{"run_id": run.ID},
		Precondition: "the run flipped terminal-failed and every failed stage is retryable (category A/C, or a retryable D); revive refuses (422 revive_not_applicable) if any failed stage is non-retryable (category-B / D-rejected)",
		Consumes:     consumesRetryBudget,
		Reason:       "re-park ALL retryable failed stages in one operator verb WITHOUT dispatching — the safe batch recovery when a sibling stage's failure flipped the run terminal while a healthy stage's review is still settling. Distinct from fishhawk_retry_stage (which re-opens ONE stage and performs the orchestrator handoff — auto-dispatching for runner_kind github_actions/gitlab_ci, but parking at awaiting_host_dispatch on runner_kind local): revive never performs that handoff at all, so you dispatch each re-parked stage at its proper gate turn via the existing verbs",
	}
}

// implementFailedNextActions branches on the failed implement stage's
// failure category: B routes to the no-replan recovery run (or, for a
// decomposition child, an IN-PLACE re-drive; for a decomposed parent whose
// fan-in gave up, a RESTART — fishhawk_resume_run refuses it with
// resume_unsupported_decomposed, E72.62 / #4081 — and for one whose fan-in hit
// a slice integration conflict, a RESTART too, #4343), A to an in-place retry
// (citing a known flake trace event when the failure detail carries one),
// everything else to retry-or-cancel. The category-A and default (retryable)
// arms also offer fishhawk_revive_run (#1915) — the batch no-dispatch re-park —
// except on a category-C failure whose run is still NON-terminal: that is the
// server's implement infrastructure park (#4426), revive is inapplicable to a
// running run, and the retry's precondition names the park and its budget.
//
// Every arm is computed by implementFailedArmNextActions; this wrapper then
// APPENDS one inspect_checkpoint_ref action when the failure reason names a
// checkpoint ref the runner pinned for THIS run's and stage's failed attempt
// (#5215 rule 1). A reason that yields no accepted ref leaves every arm
// byte-identical to its pre-#5215 output.
func implementFailedNextActions(run *Run, plan, review, impl *Stage) *NextActions {
	na := implementFailedArmNextActions(run, plan, review, impl)
	if ref := checkpointRefIn(impl.FailureReason, run.ID, impl.ID); ref != "" {
		na.Actions = append(na.Actions, SuggestedAction{
			Action:       "inspect_checkpoint_ref",
			Params:       map[string]string{"run_id": run.ID, "stage_id": impl.ID, "ref": ref},
			Precondition: inspectCheckpointRefPrecondition,
			Consumes:     consumesNone,
			Reason:       inspectCheckpointRefReason,
		})
	}
	return na
}

// implementFailedArmNextActions is the per-category arm logic
// implementFailedNextActions wraps.
func implementFailedArmNextActions(run *Run, plan, review, impl *Stage) *NextActions {
	category := ""
	if impl.FailureCategory != nil {
		category = *impl.FailureCategory
	}
	switch category {
	case "B":
		// Slice integration conflict (ADR-041 / #1142): the PARENT's
		// implement (awaiting_children) stage failed category-B because a
		// slice branch could not merge onto the consolidated branch during
		// fan-in. Recognized by the stable failure-reason PREFIX (human
		// display only). Placed BEFORE the generic category-B parent arms so
		// it wins for the parent run.
		//
		// The arm names a RESTART, not fishhawk_resume_run on the conflicting
		// child (#4343): the conflicting child is always one whose implement
		// SUCCEEDED (integrateSlices merges only succeeded slices), and the
		// backend refuses to re-drive a succeeded child (recovery_not_eligible),
		// so the old resume pointer was a dead end for every slice conflict. A
		// slice-vs-main conflict no longer reaches this state at all: the base
		// tip folds in after the slices, so it surfaces as a base-fold
		// conflict the merge-time rebase verb resolves.
		if impl.FailureReason != nil && strings.HasPrefix(*impl.FailureReason, sliceIntegrationConflictReasonPrefix) {
			return &NextActions{
				State: "slices_integration_conflict",
				Actions: []SuggestedAction{{
					Action:       "fishhawk_start_run",
					Params:       map[string]string{"repo": run.Repo, "workflow_id": run.WorkflowID},
					Precondition: "the DECOMPOSED parent's implement (awaiting_children) stage failed category-B with a slice integration conflict; the conflicting child SUCCEEDED, so fishhawk_resume_run refuses it (recovery_not_eligible) and a flat recovery run cannot re-fan-out",
					Consumes:     consumesNewRun,
					Reason:       "slice integration conflict during fan-in failed the parent implement stage category B: restart so a new plan stage re-decomposes — if this run belongs to a campaign, restart the item with fishhawk_start_campaign_item_run instead. First read fishhawk_get_gate_view's fan_in_conflict block (or the newest slice_integration_conflict audit payload): it names the conflicting slice, child and conflicting_base_paths, and base_attribution says whether the base delta shares those paths (paths_overlap) or the conflict is between slices (no_base_overlap). A slice-vs-main fold conflict no longer reaches this state. At the new plan gate re-state the prior approval conditions (they are not carried automatically) and keep the conflicting paths in one slice",
				}},
			}
		}
		// Decomposed-parent fan-in give-up (E72.62 / #4081): the PARENT's
		// implement (awaiting_children) stage failed category-B because the
		// sweeper's bounded IntegrateSlices retry gave up (#1243). Its plan
		// stage SUCCEEDED, so without this arm the generic arm below would
		// steer straight into fishhawk_resume_run on the parent — which the
		// backend refuses (resume_unsupported_decomposed): a flat recovery
		// run cannot re-fan-out. Recognized by the stable reason PREFIX the
		// sweeper renders from the same failuresig anchor. Placed AFTER the
		// slice-integration-conflict arm and BEFORE the decomposition-child
		// and generic arms.
		if impl.FailureReason != nil && strings.HasPrefix(*impl.FailureReason, sliceIntegrationGiveUpReasonPrefix) {
			return &NextActions{
				State: "implement_failed_category_b_decomposed_parent",
				Actions: []SuggestedAction{{
					Action:       "fishhawk_start_run",
					Params:       map[string]string{"repo": run.Repo, "workflow_id": run.WorkflowID},
					Precondition: "this is a DECOMPOSED parent whose implement (awaiting_children) stage failed category-B because the fan-in's bounded slice-integration retry gave up; fishhawk_resume_run refuses it (resume_unsupported_decomposed) because a flat, plan-stage-less recovery run cannot re-fan-out",
					Consumes:     consumesNewRun,
					Reason:       "decomposed-parent fan-in give-up: restart so a new plan stage re-decomposes and its approval fans the slices out again — if this run belongs to a campaign, restart the item with fishhawk_start_campaign_item_run instead; either way re-state the prior plan approval's conditions at the new plan gate (they are not carried automatically)",
				}},
			}
		}
		// A failed DECOMPOSITION CHILD recovers IN PLACE (#1081): point
		// fishhawk_resume_run at THIS child's own id and the backend
		// re-drives the SAME run on the shared parent branch — not a new
		// run — so the parked parent fan-out can still consolidate. The
		// MCP Run row does not mirror the backend's decomposed_from field,
		// so the in-band signal is the orchestrator's minted-child shape:
		// a parent_run_id plus an implement stage but NO plan or review
		// stage of its own (each decomposed child carries a single
		// implement stage; the parent owns plan + review). This matches the
		// recover handler's DecomposedFrom gate for every minted child while
		// excluding a CI-retry child, which carries a review stage and is
		// served by the "resume at the parent" arm below.
		if run.ParentRunID != nil && plan == nil && review == nil {
			return &NextActions{
				State: "implement_failed_category_b_decomposition_child",
				Actions: []SuggestedAction{{
					Action:       "fishhawk_resume_run",
					Params:       map[string]string{"parent_run_id": run.ID},
					Precondition: "this run is a failed decomposition child (it carries a parent_run_id and has only an implement stage — no plan or review stage of its own) whose implement stage failed category-B; point resume at THIS child's own id, NOT the parent",
					Consumes:     consumesNone,
					Reason:       "category-B decomposition-child failure: fishhawk_resume_run pointed at the child re-opens the SAME run in place on the shared parent branch (folding add_scope_files), so the parked parent fan-out can still consolidate — pointing resume at the parent would replan from scratch and discard the succeeded sibling slices",
				}},
			}
		}
		if plan != nil && plan.State == "succeeded" {
			reason := "category-B (scope/constraint) failure: mint a recovery run re-executing the approved plan without replanning; name missing paths via add_scope_files"
			// #5215 rule 11: the compound missing-scope-plus-assertion abort is
			// the ONE assertion failure that reaches a category-B reason as text
			// (a sole assertion shortfall parks and is read from its structured
			// audit row instead). The reason is constant and echoes nothing.
			if impl.FailureReason != nil && strings.Contains(*impl.FailureReason, assertionCompoundFragment) {
				reason = "a compound committed-tree gate failure (missing declared scope files AND an unsatisfied binding assertion) failed this stage category B. " +
					bindingAssertionResumeTail + "; name the missing paths via add_scope_files"
			}
			return &NextActions{
				State: "implement_failed_category_b",
				Actions: []SuggestedAction{{
					Action:       "fishhawk_resume_run",
					Params:       map[string]string{"parent_run_id": run.ID},
					Precondition: "the plan stage succeeded and the implement stage failed category-B; clean the working tree (git status) before dispatching the recovery run's implement stage",
					Consumes:     consumesNewRun,
					Reason:       reason,
				}},
			}
		}
		return &NextActions{
			State: "implement_failed_category_b",
			Actions: []SuggestedAction{{
				Action:       "fishhawk_start_run",
				Params:       map[string]string{"repo": run.Repo, "workflow_id": run.WorkflowID},
				Precondition: "this run has no succeeded plan stage of its own, so fishhawk_resume_run is not eligible against it (point resume at the original parent instead when one exists)",
				Consumes:     consumesNewRun,
				Reason:       "category-B failure without a resumable plan on this run — replan from scratch",
			}},
		}
	case "A":
		reason := "category-A (agent) failure — fishhawk_retry_stage retries it in place; read the trace first for transient harness errors"
		// External-API incident is checked FIRST: a terminal 5xx (e.g. 529
		// overloaded) is an upstream platform incident, not a task failure,
		// so the operator should back off and check status.claude.com rather
		// than immediately burning a retry slot re-hitting the same incident.
		if status, ok := citedExternalAPIStatus(impl); ok {
			reason = fmt.Sprintf("category-A failure from a terminal external API error %d (e.g. 529 overloaded) — likely an upstream incident, not a task failure; back off before fishhawk_retry_stage and check status.claude.com", status)
		} else if citedQuotaUnavailable(impl) {
			// Model-quota exhaustion (a usage / rate cap, #2085): a retry
			// against an unreset cap fails identically, so tell the operator to
			// wait for the cap to reset rather than burn retry budget. Checked
			// after the external-API 5xx arm and before the flake arm.
			reason = "category-A failure: the agent could not obtain model quota (likely a usage/rate cap) — this is not a transient crash and will fail identically until the limit resets; wait for the cap to reset before fishhawk_retry_stage rather than burning retry budget against the wall"
		} else if flake := citedFlakeEvent(impl); flake != "" {
			reason = fmt.Sprintf("category-A failure whose detail cites %s — an absorbed infra flake recurred; a retry is the cheapest next step", flake)
		}
		return &NextActions{
			State: "implement_failed_category_a",
			Actions: []SuggestedAction{
				{
					Action:       "fishhawk_retry_stage",
					Params:       map[string]string{"stage_id": impl.ID},
					Precondition: "the implement stage failed category-A",
					Consumes:     consumesRetryBudget,
					Reason:       reason,
				},
				reviveRunAction(run),
			},
		}
	default:
		cancel := SuggestedAction{
			Action:       "fishhawk_cancel_run",
			Params:       map[string]string{"run_id": run.ID},
			Precondition: "the failure is not retryable",
			Consumes:     consumesNone,
			Reason:       "cancel this run, then start a fresh one with fishhawk_start_run (consumes a new run)",
		}
		// #4426 / #4816: a category-C implement failure on a NON-terminal run is
		// the server's infrastructure park (a first-execution failure, or an
		// operator-reaped live merge-candidate verify-only pass whose retry
		// replays the pass) — the run stays running and the stage
		// stays retry-eligible, so fishhawk_revive_run (which needs a
		// terminal-failed run) is not offered and the retry names the park. A
		// terminal run, a category-D failure, and the A and B arms keep the
		// wording below.
		implementParked := category == "C" && !runStateIsTerminal(run.State)
		if implementParked {
			return &NextActions{
				State: "implement_failed",
				Actions: []SuggestedAction{
					{
						Action:       "fishhawk_retry_stage",
						Params:       map[string]string{"stage_id": impl.ID},
						Precondition: fmt.Sprintf("the implement stage FAILED category C while the run stays non-terminal: the server parks a first-execution category-C implement failure (#4426) or an operator-reaped live merge-candidate verify-only pass whose retry replays the pass (#4816) instead of failing the run, up to %d parks per stage", runpkg.InfraFailureParkRetryBudget),
						Consumes:     consumesRetryBudget,
						Reason:       "retry the parked implement stage in place after reading the failure reason: on runner_kind local the retry parks it at awaiting_host_dispatch, and a decomposition child is then re-spawned by fishhawk_run_children (a parent's fishhawk_await_children releases children_dispatchable for it); past the park budget the next category-C failure fails the run",
					},
					cancel,
				},
			}
		}
		return &NextActions{
			State: "implement_failed",
			Actions: []SuggestedAction{
				{
					Action:       "fishhawk_retry_stage",
					Params:       map[string]string{"stage_id": impl.ID},
					Precondition: fmt.Sprintf("the implement stage failed category %q (retry serves categories A/C/D; B routes to fishhawk_resume_run)", category),
					Consumes:     consumesRetryBudget,
					Reason:       "retry the failed stage in place after reading the failure reason",
				},
				reviveRunAction(run),
				cancel,
			},
		}
	}
}

// ciFailedNextActions covers the drive-derived ci_failed state (#1045):
// a required PR check concluded red on the open PR while the review
// evidence is settled. Routing splits on open-concern presence (the
// same ReviewActionHint signal implementStageNextActions reads, so the
// two surfaces agree by construction):
//
//   - hint != nil (open concerns): ci_failed_routable — route the
//     concerns back with fishhawk_fixup_stage first (a red check is
//     usually the same defect the concerns name), plus a checks re-run
//     for a suspected flake.
//   - hint == nil (no open concerns): ci_failed_unroutable — there is no
//     agent-routable concern, so the fix is the operator's: commit it on
//     the run branch then fishhawk_vouch_commit (#1044), a checks re-run
//     for a flake, or page a human for an unclassifiable failure.
func ciFailedNextActions(run *Run, stages []Stage, hint *ReviewActionHint) *NextActions {
	rerun := SuggestedAction{
		Action:       "rerun_ci_checks",
		Params:       prParams(run),
		Precondition: "the red check is a suspected flake (infra, not a real defect)",
		Consumes:     consumesNone,
		Reason:       "re-run the failed required checks on the PR; a genuine flake goes green on the retry without spending a fix-up pass",
	}
	if hint != nil {
		// Open concerns: the red check is most likely the defect the
		// concerns name — route them back with fishhawk_fixup_stage first,
		// then offer the flake re-run. The merge-with-follow-up ladder that
		// hint.suggestedActions otherwise leads with is deliberately NOT
		// reused here: a red required check is not mergeable.
		fixupParams := map[string]string{"concern_ids": "run.concerns.items[].id"}
		if impl := stageByType(stages, "implement"); impl != nil {
			fixupParams["stage_id"] = impl.ID
		}
		return &NextActions{
			State: "ci_failed_routable",
			Actions: []SuggestedAction{
				{
					Action:       "fishhawk_fixup_stage",
					Params:       fixupParams,
					Precondition: "open implement-review concerns exist and a required PR check is red; stay on a clean default branch — the runner owns the run branch in its lineage worktree",
					Consumes:     consumesFixupBudget,
					Reason:       fmt.Sprintf("%d open concern(s) with a red required check — route them back so the fix-up addresses the defect and re-greens the checks", hint.Concerns),
				},
				rerun,
			},
		}
	}
	return &NextActions{
		State: "ci_failed_unroutable",
		Actions: []SuggestedAction{
			{
				Action:       "commit_and_vouch",
				Params:       prParams(run),
				Precondition: "the review is settled with no open concerns, so there is nothing to route back; the fix is yours to make",
				Consumes:     consumesNone,
				Reason:       "commit the fix on the run branch, then fishhawk_vouch_commit so the operator-authored commit clears the run's sole-writer lineage gate (#1044)",
			},
			rerun,
			{
				Action:       "page_human",
				Params:       map[string]string{"run_id": run.ID},
				Precondition: "the failure is neither a flake nor operator-remediable",
				Consumes:     consumesNone,
				Reason:       "the red required check is unclassifiable or non-remediable here — escalate to a human for a judgment call",
			},
		},
	}
}

// stateCICancelled is the next_actions.state (and the drive derived_status and
// drive rule) for a required PR check concluded cancelled/stale at the run's
// current recorded head (#4706). driveNextActionRetriggerCI is the verb the
// server stamps on that park. Both are thin local copies, not imports, per the
// thin local-copy rule; TestCICancelledLiterals pins them against
// drive.RuleCICancelled and drive.NextActionRetriggerCI.
const (
	stateCICancelled           = "ci_cancelled"
	driveNextActionRetriggerCI = "retrigger_ci"
)

// ciCancelledDefaultReason is the lead action's reason when the drive stamp
// carries no Detail.
const ciCancelledDefaultReason = "a required PR check concluded cancelled or stale at the run's current recorded head and no newer push will re-run it; re-run it with fishhawk_retrigger_ci"

// ciCancelledYieldWithheldTail closes the ci_cancelled retry_after remedy
// (foldMergeQueueYield). Fixed text: it never names the merge verb, because
// the arm must not offer one.
const ciCancelledYieldWithheldTail = ". The merge is withheld while a required check is cancelled at the current recorded head (ci_cancelled): re-run it with fishhawk_retrigger_ci, then read the base's line with fishhawk_get_merge_queue to watch the entry rejoin once a re-probe clears the yield"

// ciCancelledNextActions is the drive-derived ci_cancelled arm (#4706): a
// required PR check concluded cancelled/stale at the run's current recorded
// head (the audit-ledger head, not a forge read), so the merge is withheld
// until it re-runs green. It leads with fishhawk_retrigger_ci — which re-runs
// every completed, non-successful workflow run at the current head, cancelled
// ones included — and offers page_human for a cancellation that keeps
// recurring. It NEVER offers a merge verb and is not a product-issue filing
// state. The drive Detail (bounded and neutralized at its server source) is the
// lead action's reason; da == nil or an empty Detail uses a fixed default.
func ciCancelledNextActions(run *Run, da *RunNextAction) *NextActions {
	reason := ciCancelledDefaultReason
	if da != nil && da.Detail != "" {
		reason = da.Detail
	}
	return &NextActions{
		State: stateCICancelled,
		Actions: []SuggestedAction{
			{
				Action:       "fishhawk_retrigger_ci",
				Params:       map[string]string{"run_id": run.ID},
				Precondition: "a required PR check concluded cancelled or stale at the run's current recorded head (drive derived_status ci_cancelled); a green re-run re-asserts awaiting_merge, and a newer recorded head lifts the park (ci_recovered)",
				Consumes:     consumesNone,
				Reason:       reason,
			},
			{
				Action:       "page_human",
				Params:       map[string]string{"run_id": run.ID},
				Precondition: "the re-run cannot clear the cancellation (it keeps recurring at the current head)",
				Consumes:     consumesNone,
				Reason:       "a required check keeps concluding cancelled or stale at the current head — escalate to a human for a judgment call",
			},
		},
	}
}

// dispatchOrPollActions returns the next move for a stage that exists
// but has not started: on runner_kind local the OPERATOR HOST dispatches
// stages; on github_actions the backend auto-dispatches and the legal
// move is to re-poll. For a local IMPLEMENT stage the DEFAULT is the
// non-blocking fishhawk_dispatch_stage (with fishhawk_run_stage retained
// as an explicit opt-in): the implement stage is the one stage type that
// can file a mid-stage scope amendment (#1189), and a blocking run_stage
// holds the MCP session so the amendment cannot be decided in-band. A
// non-blocking dispatch that never sees an amendment polls to terminal
// identically (ADR-037), so defaulting implement to dispatch has no
// downside (#1247). The plan stage (no amendments) keeps the single
// run_stage action unchanged.
// stage is the pending stage the actions are for; it supplies the started_at
// the poll cadence is derived from (E48.62 / #2489). Pass nil when no stage row
// is in hand — the derivation then yields the floor, which is the honest answer
// for something that has not started.
//
// On an auto_dispatch run whose stage the host dispatcher has QUEUED for a
// local concurrency slot with a live waiter (hostDispatcherOwnsStage, #5267),
// the move is a poll, not a dispatch: the dispatcher re-POSTs the stage every
// tick and spawns it on admission, so a second dispatch from the operator host
// would double-drive it. The stage state names (plan_pending,
// implement_pending, acceptance_pending) are unchanged; only the actions are.
func dispatchOrPollActions(run *Run, stageType string, stage *Stage) []SuggestedAction {
	if run.RunnerKind == "github_actions" {
		return []SuggestedAction{pollAction(run,
			derivedStageWaitPollInterval(run, stage),
			fmt.Sprintf("runner_kind github_actions auto-dispatches the %s stage — nothing to run from the operator host; re-poll until it starts", stageType))}
	}
	if hostDispatcherOwnsStage(run, stage) {
		c := stage.Concurrency
		return []SuggestedAction{pollAction(run,
			derivedStageWaitPollInterval(run, stage),
			fmt.Sprintf("the host dispatcher owns this dispatch: the run is auto_dispatch and its %s stage is queued for a local concurrency slot (group %s, queue position %d) with a live waiter that spawns it on admission — do not dispatch it from the operator host (a second dispatch would double-drive the stage); re-poll until it starts", stageType, c.Group, c.Position))}
	}
	if stageType == "implement" {
		return []SuggestedAction{
			{
				Action:       "fishhawk_dispatch_stage",
				Params:       map[string]string{"run_id": run.ID, "stage": "implement"},
				Precondition: "the plan gate is approved and the working tree on the operator host is clean (git status first); the implement stage can file a mid-stage scope amendment that a blocking fishhawk_run_stage cannot decide in-band (#1189), so dispatch is the default",
				Consumes:     consumesNone,
				Reason:       "dispatch returns the durable (run_id, stage_id) handle immediately so the SINGLE MCP session stays free to fishhawk_decide_scope_amendment between polls; poll fishhawk_get_run_status to terminal (a dispatch that never sees an amendment behaves identically to blocking, ADR-037)",
			},
			{
				Action:       "fishhawk_run_stage",
				Params:       map[string]string{"run_id": run.ID, "stage": "implement"},
				Precondition: "the plan gate is approved and the working tree is clean; explicit opt-in to BLOCK to terminal — the compact one-shot for when a mid-stage amendment is impossible",
				Consumes:     consumesNone,
				Reason:       "blocks to terminal and returns the full events list, diff_summary, and next_actions in one call — choose this only when no in-band amendment decision is needed",
			},
		}
	}
	if stageType == "acceptance" {
		// The acceptance stage (E31.9) also defaults to the non-blocking
		// fishhawk_dispatch_stage: it validates the change against a running
		// preview/target instance and runs long, so the operator wants the
		// session free while it executes. fishhawk_run_stage stays the blocking
		// opt-in. The acceptance stage files no scope amendments, but the
		// long-run + free-session rationale is the same one that makes dispatch
		// the implement default (#1247).
		actions := []SuggestedAction{
			{
				Action:       "fishhawk_dispatch_stage",
				Params:       map[string]string{"run_id": run.ID, "stage": "acceptance"},
				Precondition: "the implement review is settled and the customer-provisioned preview/target instance the acceptance stage validates against is up; the working tree on the operator host is clean (git status first). Acceptance runs long against the running instance, so dispatch (non-blocking) is the default",
				Consumes:     consumesNone,
				Reason:       "dispatch returns the durable (run_id, stage_id) handle immediately and polls to terminal; the validator drives the preview and ships a verdict — a FAILED verdict leaves the stage succeeded and routes through deterministic server-side triage (ADR-049 decision #2), so read the acceptance_outcome_recorded entry rather than inferring from stage state",
			},
			{
				Action:       "fishhawk_run_stage",
				Params:       map[string]string{"run_id": run.ID, "stage": "acceptance"},
				Precondition: "the preview/target instance is up and the working tree is clean; explicit opt-in to BLOCK the session to terminal",
				Consumes:     consumesNone,
				Reason:       "blocks to terminal and returns the full events list in one call — choose this only when you do not need the session free while acceptance runs",
			},
		}
		if stage != nil && isSpecProvisionStage(*stage) {
			remedy := specDispatchAdvice(run, *stage)
			actions[0].Precondition = "The implement review is settled and the checkout is clean. " + remedy
			actions[1].Precondition = "Choose this to block until acceptance settles. " + actions[0].Precondition
		}
		return actions
	}
	reason := fmt.Sprintf("the %s stage is waiting for the operator host to dispatch it (runner_kind local)", stageType)
	precondition := "the run's runner_kind is local and the stage has not started"
	return []SuggestedAction{{
		Action:       "fishhawk_run_stage",
		Params:       map[string]string{"run_id": run.ID, "stage": stageType},
		Precondition: precondition,
		Consumes:     consumesNone,
		Reason:       reason,
	}}
}

// hostDispatcherOwnsStage reports whether the ADR-104 host dispatcher owns the
// dispatch of a not-yet-started stage (#5267): the run carries the
// auto_dispatch mark, the stage is still pending or awaiting_host_dispatch,
// and its concurrency block says it is QUEUED for a local slot with a waiter
// that refreshed the queue row within the queue TTL. Every other shape reads
// false, so the dispatch actions surface: an unmarked run, a nil stage or
// concurrency block, a holding slot, a stale or absent waiter_live (no waiter
// will spawn the stage, so the operator must), and a stage at any later status.
func hostDispatcherOwnsStage(run *Run, stage *Stage) bool {
	if run == nil || !run.AutoDispatch || stage == nil || stage.Concurrency == nil {
		return false
	}
	if stage.State != "pending" && stage.State != "awaiting_host_dispatch" {
		return false
	}
	return stage.Concurrency.Status == concurrencyStatusAwaitingSlot && stage.Concurrency.waiterLive()
}

// acceptanceStageNextActions is the acceptance-stage arm of the classifier
// (E31.9 / ADR-049). Reached from implementStageNextActions' settled path when
// the workflow declares an acceptance stage — it gates the merge. A failed
// acceptance VERDICT leaves the STAGE 'succeeded' (backend run/acceptance.go),
// so the arm reads the acceptance_outcome_recorded verdict + the
// acceptance_triage_decided disposition (passed as acceptanceVerdict /
// acceptanceTriageDisposition), NEVER the stage state, to decide the move.
//
// skippedOutOfScope is the recent-audit-window flag (E38.3 / #1877): a succeeded
// verdict-less acceptance stage that carries the out-of-scope skip marker is a
// legitimate merge-eligible disposition, so it returns the merge ritual instead
// of the futile retry-reopen read arm. A recorded verdict (passed/failed) always
// wins over the flag; a marker aged out of the window (flag false) degrades to
// the read-first outcome-unknown arm (fail toward read, never toward merge).
//
// The verdict switch has four arms, and the two non-pass, non-fail ones stay
// mutually exclusive BY CONSTRUCTION rather than by convention: one severity
// ladder decides between them, so not_validated (#2347 pre-spawn, or #3397 an
// observed all-skip / no-rows verdict) and undecidable (#2512, ≥1 undecidable
// row) can never collide. Both are merge-eligible and neither is a pass.
//
// arbitrated is the E66.37 / #2474 flag: an operator recorded an
// acceptance_triage_arbitrated discharge BOUND by outcome_sequence to the newest
// recorded verdict, so the server gate reads acceptance_arbitrated and the merge
// verb will succeed. It is checked on the FAILED arm before the paged branch,
// because an arbitrated failure is merge-eligible while an un-arbitrated one is
// still the human-arbitration park.
func acceptanceStageNextActions(run *Run, acceptance *Stage, skippedOutOfScope, arbitrated bool, verdict, disposition string) *NextActions {
	// A non-terminal acceptance stage dispatches (local) or polls
	// (github_actions), mirroring the plan/implement pending arms. A
	// running stage is validating against the preview — poll.
	if !stageStateIsTerminal(acceptance.State) {
		if acceptance.State == "running" {
			return &NextActions{
				State: "acceptance_running",
				Actions: []SuggestedAction{pollAction(run,
					derivedStageWaitPollInterval(run, acceptance),
					"the acceptance stage is validating the change against the running preview — re-poll until acceptance_stage_wait_status goes terminal, then read the acceptance_outcome_recorded verdict")},
			}
		}
		if acceptance.State == "dispatched" {
			return &NextActions{
				State:   "acceptance_dispatched",
				Actions: []SuggestedAction{dispatchedStagePoll(run, "acceptance")},
			}
		}
		// pending | awaiting_host_dispatch (#1912): the operator host dispatches.
		return &NextActions{State: "acceptance_pending", Actions: withAcceptanceAllSkipExpectation(dispatchOrPollActions(run, "acceptance", acceptance))}
	}

	// #4356: a FAILED acceptance stage shipped no verdict for its current
	// episode, so it is checked at the TOP of the terminal section, before any
	// recorded-verdict arm: an older recorded verdict — even a passed one — must
	// never route a failed stage to the merge ritual. Mirrors the server gate.
	if acceptance.State == "failed" {
		// No stage list here: this terminal-section arm never offers the
		// #5249 fix-up (classifyNextActions serves the non-terminal park).
		return acceptanceStageFailedNextActions(run, acceptance, nil)
	}

	// E38.3 / #1877: a succeeded verdict-less acceptance stage that carries the
	// out-of-scope skip marker was auto-terminated because the approved plan
	// declared verification.out_of_scope with zero acceptance_criteria — a
	// legitimate terminal disposition equivalent to a recorded outcome, so the
	// run is MERGE-ELIGIBLE. Return the merge ritual (not the futile
	// retry-reopen arm; the server also 422s a direct retry for the skip). This
	// is checked BEFORE the outcome-unknown defensive arm so the skip disposition
	// routes to merge. Graceful degradation: when the marker has aged out of the
	// recent-audit window the flag is false and the arm falls through to the
	// read-first outcome-unknown arm below (fail toward read, never toward merge).
	if acceptance.State == "succeeded" && verdict == "" && skippedOutOfScope {
		return &NextActions{State: "acceptance_skipped_out_of_scope", Actions: mergeRitualActions(run,
			"the acceptance stage was auto-terminated because the approved plan declared verification.out_of_scope with no acceptance_criteria (E38.3 / #1877) — no verdict was recorded by design, and the run is merge-eligible")}
	}

	// E72.11 / #3447: the newest acceptance signal in the window is an
	// acceptance_verdict_unshipped marker — the stage settled succeeded (trace
	// upload landed) but the runner's verdict ship failed, so NO verdict exists
	// for this episode. A NAMED state with the recovery verb, checked BEFORE
	// the generic outcome-unknown arm; NEVER the merge ritual.
	if verdict == acceptanceVerdictUnshipped {
		return acceptanceVerdictUnshippedActions(run, acceptance)
	}

	// E72.56 / #4072: the stage settled succeeded inside the in-flight window
	// and no verdict is visible yet — the runner ships the verdict AFTER the
	// trace upload settles the stage, so this is the verdict IN FLIGHT, not the
	// #1567 settled-outcome-unknown hole. A NAMED wait state, checked BEFORE the
	// outcome-unknown fallthrough so the sentinel never reaches an arm that
	// offers fishhawk_retry_stage; NEVER the merge ritual.
	if verdict == acceptanceVerdictPending && acceptance.State == "succeeded" {
		return acceptanceVerdictPendingActions("acceptance_verdict_pending", run, acceptance)
	}

	// A terminal acceptance stage that never recorded a verdict in the recent
	// window (verdict==""; the default audit_limit is 5, so the entry can age
	// out), or a stage that failed/cancelled its own execution, falls to the
	// defensive read arm — deliberately NEVER the merge ritual (fail toward
	// read, not toward merge).
	if acceptance.State != "succeeded" || verdict == "" {
		return acceptanceOutcomeUnknownActions(run, acceptance)
	}

	switch verdict {
	case acceptanceVerdictPassed:
		// ADR-049 decision #6: the merge is gated on the acceptance_passed
		// evidence condition. The stage passed — the PR is the next surface.
		return &NextActions{State: "acceptance_passed", Actions: mergeRitualActions(run,
			"the acceptance stage passed (ADR-049 decision #6: the merge is gated on the acceptance_passed evidence condition)")}
	case acceptanceVerdictNotValidated:
		// #2347 / #3397: the stage verified ZERO criteria. Two origins reach this
		// verdict — the pre-spawn short-circuit (every criterion skip_expected
		// with a basis, or the plan declared none; no runner, no preview), OR the
		// validator RAN and shipped a verdict whose every non-retired row was
		// skipped / no rows at all. Either way nothing was verified. The run is
		// MERGE-ELIGIBLE (a change with no observable must not be stranded), so
		// this returns the merge ritual — but the state string and this reason are
		// what stop the outcome reading as a certification it is not.
		//
		// The acknowledgement ask is DELIBERATELY a prompt, not a gate: enforcing
		// it would mean text-matching operator prose to decide whether a merge may
		// proceed, and stranding a run over verdict wording is a worse failure
		// than the dishonest word this change removes. The reason text below is
		// therefore the only mechanism carrying that ask — next_actions_test.go
		// pins its two load-bearing claims (zero criteria verified; say so in the
		// merge verdict) so a refactor cannot silently drop them.
		return &NextActions{State: "acceptance_not_validated", Actions: mergeRitualActions(run,
			"the acceptance stage verified ZERO acceptance criteria — either it was short-circuited pre-spawn with no runner and no preview because every criterion was skip-expected with a basis or the plan declared none (#2347), or the validator RAN and skipped every criterion / itemized none (#3397). The run is merge-eligible, but this is NOT a validated pass: acknowledge in your merge verdict that acceptance validated nothing")}
	case acceptanceVerdictUndecidable:
		// #2512: the acceptance stage RAN — a runner spawned, the preview came up,
		// the agent drove it — and reported per-criterion rows of which at least
		// one it could not DECIDE, with no row failing. The backend's precedence
		// ladder derives this verdict from the rows; a producer cannot ship it.
		//
		// This is the OTHER half of the partition from not_validated above, and
		// the two stay mutually exclusive by construction: one severity ladder
		// decides between them (not_validated ranks below undecidable), so a run
		// with ≥1 undecidable row is undecidable even if the rest were skipped. It is
		// also deliberately not the failed arm: an undecidable row is not a
		// defect, so there is nothing to fix up, retry, or arbitrate — which is
		// exactly the #2474 wedge-surface reduction #2512 delivers. Before it, a
		// validator that could not decide a criterion had to ship `failed`, page a
		// human, and wait for an arbitration.
		//
		// The acknowledgement ask is a PROMPT, not a gate, for the same reason it
		// is on the not_validated arm: text-matching operator prose to decide
		// whether a merge may proceed would strand runs over wording. This reason
		// text is the only mechanism carrying the ask, so next_actions_test.go
		// pins its load-bearing claims.
		return &NextActions{State: "acceptance_undecidable", Actions: mergeRitualActions(run,
			"the acceptance stage RAN but could not DECIDE one or more acceptance criteria (#2512) — read the undecidable_reason on each row in the acceptance artifact. No criterion FAILED, so this is not a triage and there is nothing to arbitrate; the run is merge-eligible. But it is NOT a validated pass: acknowledge in your merge verdict which criteria went undecided and why you are merging anyway. "+acceptanceUndecidableCausesClause)}
	case acceptanceVerdictFailed:
		// E66.37 / #2474: an operator arbitration bound to THIS verdict discharges
		// the paged triage, so the server gate reads acceptance_arbitrated and the
		// merge verb admits the run. Checked BEFORE the paged branch — otherwise a
		// discharged run would keep being offered the arbitration it already has.
		// The correlation rule (payload outcome_sequence EQUALITY against the
		// newest verdict, in acceptanceArbitratedIn) is the SAME rule the server
		// gate applies, so this surface can never offer a merge the server 409s.
		if arbitrated {
			return &NextActions{State: "acceptance_arbitrated", Actions: mergeRitualActions(run,
				"the acceptance verdict FAILED and its triage paged, but an operator recorded an acceptance_triage_arbitrated discharge bound to that verdict (E66.37 / #2474) — the merge gate admits the run. This is NOT a validated pass: say in your merge verdict that you are merging on an arbitrated acceptance failure")}
		}
		if isAcceptancePagedDisposition(disposition) {
			return &NextActions{State: "acceptance_triage_paged", Actions: acceptanceTriagePagedActions(run)}
		}
		if disposition == "" {
			// #2512: a recorded `failed` verdict carrying NO triage disposition.
			// The severity-monotone ladder made this state REACHABLE BY DESIGN: a
			// body the agent shipped as `passed` that carries a `failed` criterion
			// row records `failed` and gates the merge at acceptanceGateTriage, but
			// handleShipAcceptance deliberately keys triage on the agent's OWN
			// failed claim (`acc.Verdict == failed && downgradedVerdict == ""`), so
			// no classifier runs and no acceptance_triage_decided entry is written
			// — there is no failure_mode for the deterministic classifier to read.
			// The server-side comment names operator arbitration as the intended
			// route, so this arm must surface it: routing here to the rerouting
			// POLL below would tell the operator to wait for a re-opened stage that
			// will never appear, leaving the merge gate undischargeable.
			//
			// It also subsumes the pre-existing TRANSIENT reading of an empty
			// disposition (triage decided but its audit entry has not landed in, or
			// has aged out of, the recent window): the arm leads with the
			// acceptance_triage_decided audit read, which answers both cases, and
			// keeps a poll as the last action for the genuinely-transient one.
			return &NextActions{State: "acceptance_triage_no_disposition",
				Actions: acceptanceTriageNoDispositionActions(run, acceptance)}
		}
		// fixup_dispatched / retry_dispatched: the deterministic server-side
		// triage (E31.8) re-opens the implement stage (class 1) or the acceptance
		// stage (class 2), so on the NEXT snapshot the existing implement_pending
		// / acceptance_pending stage-state arms serve the move — nothing to
		// duplicate here. Poll until the re-opened stage surfaces.
		return &NextActions{
			State: "acceptance_triage_rerouting",
			Actions: []SuggestedAction{pollAction(run,
				derivedStageWaitPollInterval(run, acceptance),
				"the acceptance verdict failed and deterministic server-side triage auto-routed it (fixup_dispatched re-opens implement; retry_dispatched re-opens acceptance) — re-poll; the re-opened stage's dispatch arm serves the next move. On the local runner an auto-routed re-open never spawns the runner, so fishhawk_dispatch_stage the re-opened implement (after fixup_dispatched) or acceptance (after retry_dispatched) stage")},
		}
	default:
		return acceptanceOutcomeUnknownActions(run, acceptance)
	}
}

// acceptanceStageFailedNextActions is the arm for an acceptance stage that
// FAILED its own execution on a non-terminal run (#4356): the server parks a
// category-C acceptance failure instead of failing the run, so the recovery is
// a retry of the acceptance stage, with cancel as the abandon option. The state
// is byte-equal to drive.RuleAcceptanceOutcomeUnknown and to the server gate
// state a failed acceptance stage reads, so the surfaces cannot diverge. NOT a
// product-issue filing state: a parked infra failure is a recovery path.
//
// stages is the run's stage list, used ONLY to decide the #5249 fix-up action
// (acceptanceParkFixupAction). Shared by fishhawk_get_run_status
// (classifyNextActions passes its stages) and fishhawk_drive_run's
// acceptance_stage_failed stop (drive_run passes its stages); a nil list
// offers no fix-up. Order: retry, fix-up (when offered), cancel.
func acceptanceStageFailedNextActions(run *Run, acceptance *Stage, stages []Stage) *NextActions {
	category, reason := "", ""
	if acceptance.FailureCategory != nil {
		category = *acceptance.FailureCategory
	}
	if acceptance.FailureReason != nil {
		reason = *acceptance.FailureReason
	}
	fixup := acceptanceParkFixupAction(acceptance, stages)
	retryPrecondition := fmt.Sprintf("the acceptance stage FAILED its own execution (failure_category %q, failure_reason %q) while the run stays non-terminal: the server parks a category-C acceptance failure instead of failing the run, up to %d parks per stage (#4356)",
		category, reason, runpkg.InfraFailureParkRetryBudget)
	if fixup != nil {
		retryPrecondition += ". Retry only when the failure is transient infrastructure; when the change itself breaks the preview a retry re-fails on the same head — route fishhawk_fixup_stage (the next action) instead (#5249)"
	}
	actions := []SuggestedAction{{
		Action:       "fishhawk_retry_stage",
		Params:       map[string]string{"stage_id": acceptance.ID},
		Precondition: retryPrecondition,
		Consumes:     consumesRetryBudget,
		Reason:       "the retry re-opens the acceptance stage failed -> pending; on the local runner follow with fishhawk_dispatch_stage for the acceptance stage. The run keeps its merge-candidate line entry while parked",
	}}
	if fixup != nil {
		actions = append(actions, *fixup)
	}
	actions = append(actions, SuggestedAction{
		Action:       "fishhawk_cancel_run",
		Params:       map[string]string{"run_id": run.ID},
		Precondition: "you choose to abandon the run instead of retrying the acceptance stage",
		Consumes:     consumesNone,
		Reason:       "cancel this run (releases its merge-candidate line entry), then start a fresh one with fishhawk_start_run (consumes a new run)",
	})
	return &NextActions{State: "acceptance_settled_outcome_unknown", Actions: actions}
}

// acceptanceParkFixupAction returns the fishhawk_fixup_stage action for a
// category-C acceptance park the change itself caused (#5249), or nil. It is
// non-nil ONLY when the acceptance stage is failed with failure_category C,
// the implement stage succeeded, and the review stage is exactly `pending`.
//
// KEEP-IN-SYNC: this mirrors branch (e) of run.findOpenReviewStage — the
// predicate the OPERATOR HTTP fix-up route (server.handleFixupStage, the only
// caller that sets run.FixupOptions.AdmitInfraParkedAcceptance) admits; no
// other fix-up caller admits this shape. The same exemption is mirrored by
// fixupGateOpen in review_action_hint.go, so the review_action_hint NOTE never
// says the fix-up refuses where this action offers it. The cross-check is
// TestE2E_Fixup_InfraParkedAcceptanceAdmitsFixup (backend/internal/integration/mcp):
// it asserts this action, the review_action_hint message, and the server's
// admit/refuse verdict agree on the C park and on a category-A park.
func acceptanceParkFixupAction(acceptance *Stage, stages []Stage) *SuggestedAction {
	if !acceptanceInfraParkFixupShape(acceptance, stages) {
		return nil
	}
	impl := stageByType(stages, "implement")
	return &SuggestedAction{
		Action: "fishhawk_fixup_stage",
		Params: map[string]string{
			"stage_id":         impl.ID,
			"operator_concern": "<what the change must fix so the acceptance preview boots>",
		},
		Precondition: "the acceptance stage is parked failed with failure_category C and the review stage is still pending — the shape where the change itself breaks the preview, so a retry re-fails on the same head. Operator route only: the fix-up re-parks acceptance failed -> pending and re-opens implement (#5249)",
		Consumes:     consumesFixupBudget,
		Reason:       "route the fix-up to the implement stage: it re-dispatches implement with your operator_concern, and the re-parked acceptance then re-runs against the fixed head before the review gate opens. On the local runner follow with fishhawk_dispatch_stage for the implement stage",
	}
}

// acceptanceInfraParkFixupShape reports the #5249 shape: acceptance failed
// with failure_category C, implement succeeded, review exactly pending. A nil
// stages list never matches. Shared by acceptanceParkFixupAction and
// fixupGateOpen so the two mirrors of run.findOpenReviewStage branch (e)
// cannot drift.
func acceptanceInfraParkFixupShape(acceptance *Stage, stages []Stage) bool {
	if acceptance == nil || acceptance.State != "failed" || acceptance.FailureCategory == nil ||
		*acceptance.FailureCategory != string(runpkg.FailureC) {
		return false
	}
	impl := stageByType(stages, "implement")
	review := stageByType(stages, "review")
	return impl != nil && impl.State == "succeeded" && review != nil && review.State == "pending"
}

// acceptanceOutcomeUnknownActions is the defensive read arm for a settled
// acceptance stage whose verdict is not visible in the recent-audit window (it
// aged out, or the payload was malformed). It points at the full audit trail
// and, load-bearing, NEVER offers the merge ritual — an unknown acceptance
// outcome must fail toward read, not toward merge (E31.9). It also offers the
// fishhawk_retry_stage recovery verb keyed to the acceptance stage id (#1567):
// when the audit confirms NO acceptance_outcome_recorded entry exists for the
// stage, the reopen lands it in pending so the acceptance_pending arm's
// fishhawk_dispatch_stage serves the actual re-run.
func acceptanceOutcomeUnknownActions(run *Run, acceptance *Stage) *NextActions {
	return &NextActions{
		State: "acceptance_settled_outcome_unknown",
		Actions: []SuggestedAction{
			{
				Action:       "fishhawk_list_audit",
				Params:       map[string]string{"run_id": run.ID, "category": "acceptance_outcome_recorded"},
				Precondition: "the acceptance stage settled but no acceptance_outcome_recorded verdict is visible in the recent-audit window (the default audit_limit is 5 — the entry can age out)",
				Consumes:     consumesNone,
				Reason:       "read the acceptance verdict + triage disposition from the full audit trail before acting — deliberately NOT the merge ritual (fail toward read, not toward merge)",
			},
			{
				Action:       "fishhawk_retry_stage",
				Params:       map[string]string{"stage_id": acceptance.ID},
				Precondition: "ONLY after fishhawk_list_audit confirms NO acceptance_outcome_recorded entry exists for this acceptance stage (the stage settled succeeded but shipped no verdict — the run-f7a4b71b hole). The arm also fires when the verdict merely aged out of the recent-audit window; the server re-checks and 422s retry_not_applicable if a verdict IS recorded",
				Consumes:     consumesNone,
				Reason:       "re-open the settled-outcome-unknown acceptance stage for a re-run (operator token only): the reopen lands the stage in pending, so on the local runner the acceptance_pending arm's fishhawk_dispatch_stage then spawns the actual re-run",
			},
			pollAction(run, derivedStageWaitPollInterval(run, acceptance),
				"re-poll fishhawk_get_run_status with a larger audit_limit to surface the acceptance_outcome_recorded / acceptance_triage_decided entries"),
		},
	}
}

// acceptanceVerdictPendingActions is the wait arm for a `succeeded`
// acceptance stage whose verdict is still IN FLIGHT (E72.56 / #4072): it
// settled inside acceptanceVerdictInFlightWindow and no verdict is visible
// yet. Shared by the running-run arm (acceptance_verdict_pending) and its
// terminal-run twin (succeeded_acceptance_verdict_pending), so the two cannot
// drift. It offers fishhawk_await_stage — which HOLDS a settled acceptance
// release until the verdict lands — and then a poll. Load-bearing: it offers
// NO fishhawk_retry_stage (a retry would re-run a stage whose verdict is about
// to land) and NO merge-ritual action (nothing has verified this head yet).
//
// When the acceptance stage is absent from the snapshot (defensive: the
// sentinel is derived FROM the acceptance stage, so this is unreachable today)
// it degrades to the poll alone — still never retry, never merge.
func acceptanceVerdictPendingActions(state string, run *Run, acceptance *Stage) *NextActions {
	poll := pollAction(run, derivedStageWaitPollInterval(run, acceptance),
		"re-poll fishhawk_get_run_status; the acceptance_outcome_recorded verdict normally lands within seconds of the settle, and the verdict arm then serves the next move")
	if acceptance == nil {
		return &NextActions{State: state, Actions: []SuggestedAction{poll}}
	}
	precondition := "the acceptance stage settled succeeded less than " + acceptanceVerdictInFlightWindow.String() +
		" ago and no acceptance_outcome_recorded verdict is visible yet — the runner ships the verdict AFTER the trace upload settles the stage, so it is IN FLIGHT"
	return &NextActions{
		State: state,
		Actions: []SuggestedAction{
			{
				Action:       "fishhawk_await_stage",
				Params:       map[string]string{"run_id": run.ID, "stage_id": acceptance.ID, "stage": "acceptance"},
				Precondition: precondition,
				Consumes:     consumesNone,
				Reason:       "blocks until the acceptance verdict for the stage's latest attempt lands (acceptance_verdict), the in-flight window closes, or your deadline arrives — this is NOT the settled-outcome-unknown state, so do NOT fishhawk_retry_stage and do not merge yet",
			},
			poll,
		},
	}
}

// acceptanceVerdictUnshippedActions is the read-then-retry arm for a
// `succeeded` acceptance stage carrying a live acceptance_verdict_unshipped
// marker (E72.11 / #3447): the runner's verdict ship failed (a 413
// body_too_large) after the trace upload had already settled the stage. The
// state string byte-matches drive.RuleAcceptanceVerdictUnshipped and the
// server gate's acceptance_verdict_unshipped (which refuses the merge 409).
// Load-bearing: it NEVER offers the merge ritual — nothing verified this head.
// The recovery is fishhawk_retry_stage: the re-open + re-dispatch append a
// fresh anchor above the marker and retire it by construction.
func acceptanceVerdictUnshippedActions(run *Run, acceptance *Stage) *NextActions {
	return acceptanceVerdictUnshippedActionsFor("acceptance_verdict_unshipped", run, acceptance)
}

// succeededAcceptanceVerdictUnshippedActions is the TERMINAL-RUN twin of
// acceptanceVerdictUnshippedActions (E72.12 / #3458): the run reported
// succeeded with its PR open while the acceptance verdict never shipped. Same
// read-then-retry actions, never the merge ritual — the server gate refuses
// the merge 409 on the same marker, and fishhawk_retry_stage re-opens the
// stage. When the acceptance stage is absent from the snapshot (defensive: the
// sentinel implies a marker implies a stage) it degrades to the list_audit read
// alone — still never mergeRitualActions.
func succeededAcceptanceVerdictUnshippedActions(run *Run, acceptance *Stage) *NextActions {
	if acceptance == nil {
		return &NextActions{
			State:   "succeeded_acceptance_verdict_unshipped",
			Actions: []SuggestedAction{acceptanceVerdictUnshippedReadAction(run)},
		}
	}
	return acceptanceVerdictUnshippedActionsFor("succeeded_acceptance_verdict_unshipped", run, acceptance)
}

// acceptanceVerdictUnshippedReadAction is the leading fishhawk_list_audit read
// on the acceptance_verdict_unshipped marker, shared by the running-run arm
// and its terminal-run twin.
func acceptanceVerdictUnshippedReadAction(run *Run) SuggestedAction {
	return SuggestedAction{
		Action:       "fishhawk_list_audit",
		Params:       map[string]string{"run_id": run.ID, "category": auditCategoryAcceptanceVerdictUnshipped},
		Precondition: "the acceptance stage settled succeeded but its verdict upload FAILED (the reap-failure report recorded an acceptance_verdict_unshipped marker newer than any acceptance_outcome_recorded entry) — the full verdict is on the trace bundle's acceptance_evidence event, not on the audit chain",
		Consumes:     consumesNone,
		Reason:       "read the runner's failure line (reason / detail / exit_code) from the marker before re-running — deliberately NOT the merge ritual (nothing verified this head: the run may report succeeded, but the acceptance verdict never shipped and the server gate refuses the merge 409 acceptance_gate_not_passed; fishhawk_retry_stage re-opens the stage)",
	}
}

// acceptanceVerdictUnshippedActionsFor builds the read → retry → poll block
// under the given state label, so the running-run arm and its terminal-run
// twin cannot drift in their actions.
func acceptanceVerdictUnshippedActionsFor(state string, run *Run, acceptance *Stage) *NextActions {
	return &NextActions{
		State: state,
		Actions: []SuggestedAction{
			acceptanceVerdictUnshippedReadAction(run),
			{
				Action:       "fishhawk_retry_stage",
				Params:       map[string]string{"stage_id": acceptance.ID},
				Precondition: "after reading the marker: the stage settled succeeded with NO acceptance_outcome_recorded verdict for this episode, so the reopen is admitted (the server re-checks and 422s retry_not_applicable if a verdict IS recorded)",
				Consumes:     consumesNone,
				Reason:       "re-open the acceptance stage for a re-run (operator token only): the reopen + re-dispatch append a fresh dispatch anchor above the marker, retiring it; on the local runner the acceptance_pending arm's fishhawk_dispatch_stage then spawns the actual re-run",
			},
			pollAction(run, derivedStageWaitPollInterval(run, acceptance),
				"re-poll fishhawk_get_run_status after the retry; the re-opened stage's dispatch arm serves the next move"),
		},
	}
}

// acceptanceTriagePagedActions is the human-arbitration arm for a failed
// acceptance verdict whose deterministic triage disposition landed on the
// human (paged / rerun_budget_exhausted / *_unavailable_paged / unsettled_paged
// / externally_unvalidatable_paged — ADR-049 decision #2, #1671). It leads with
// reading the evidence, then the operator arbitrates: a manual fix-up pass,
// accept-and-ship, or cancel.
func acceptanceTriagePagedActions(run *Run) []SuggestedAction {
	return []SuggestedAction{
		{
			Action:       "fishhawk_list_audit",
			Params:       map[string]string{"run_id": run.ID, "category": "acceptance_triage_decided"},
			Precondition: "a failed acceptance verdict landed on a paged triage disposition (paged / rerun_budget_exhausted / *_unavailable_paged / unsettled_paged / externally_unvalidatable_paged) — the human arbitrates. Read the acceptance_outcome_recorded criteria results and the acceptance_triage_decided class + reason first",
			Consumes:     consumesNone,
			Reason:       "the deterministic triage classified the failure as page-the-human (class 3/4, an exhausted re-run budget, or an unavailable fix-up/retry route); read the evidence before arbitrating",
		},
		{
			Action:       "fishhawk_fixup_stage",
			Params:       map[string]string{"run_id": run.ID, "concern_ids": "run.concerns.items[].id"},
			Precondition: "you judge the failure is a real, fixable code defect worth a manual fix-up pass (stay on a clean default branch — the runner owns the run branch in its lineage worktree)",
			Consumes:     consumesFixupBudget,
			Reason:       "route the acceptance failure back to the implement agent as a manual fix-up pass — consumes the shared fix-up budget the auto-triage also draws on",
		},
		{
			Action:       "fishhawk_arbitrate_acceptance",
			Params:       map[string]string{"run_id": run.ID, "reason": "<why the change is acceptable despite the failed acceptance verdict>"},
			Precondition: "you judge the change is acceptable despite the failed verdict (a bad/ambiguous criterion, or a criterion no sandbox-reachable target can validate) — the PAGED triage is discharged by this audited operator declaration, not by leaving the loop and hand-merging. A verdict carrying genuinely FAILED criteria additionally needs acknowledge_failed_criteria:true",
			Consumes:     consumesNone,
			Reason:       "record the arbitration that discharges this paged acceptance triage (E66.37 / #2474): it writes an acceptance_triage_arbitrated audit entry bound to this verdict's sequence and flips the merge gate to acceptance_arbitrated, so fishhawk_merge_run then works and your merge verdict stays on the chain. Do this FIRST — the merge verb 409s acceptance_gate_not_passed until it lands",
		},
		{
			Action:       "merge_and_file_follow_up",
			Params:       prParams(run),
			Precondition: "ONLY after fishhawk_arbitrate_acceptance has recorded the discharge for this verdict — until then fishhawk_merge_run refuses with 409 acceptance_gate_not_passed. Use when you judge the failure is a bad/ambiguous acceptance criterion (class 3) or otherwise works-as-planned",
			Consumes:     consumesNone,
			Reason:       "accept the change despite the failed acceptance verdict (e.g. a class-3 bad criterion): approve + merge the PR through the ordinary merge verb and file a follow-up issue for the disputed criterion",
		},
		{
			Action:       "fishhawk_cancel_run",
			Params:       map[string]string{"run_id": run.ID},
			Precondition: "the change should not ship and no fix-up is warranted",
			Consumes:     consumesNone,
			Reason:       "cancel the run — the acceptance failure is neither fixable in-loop nor acceptable",
		},
	}
}

// acceptanceRollbackOfferedNextActions is the E35.3 / #1600 post-deploy
// rollback arm. A failed post-deploy verdict (class 1 or 4) on a release-shaped
// run recorded the paged rollback_offered disposition: triage NEVER fires the
// rollback, so the operator either rolls the deploy back or arbitrates to keep
// it. Two states, both carrying the drive.RuleAcceptanceTriage prefix:
//
//   - acceptance_triage_rollback_offered: read the triage evidence, then the
//     operator-gated deploy_rollback verb (`fishhawk deploy rollback <run-id>` /
//     POST /v0/runs/{run_id}/deployment/rollback) carrying the stored
//     rollback_handle, then fishhawk_arbitrate_acceptance as the
//     keep-the-deploy alternative.
//   - acceptance_triage_rollback_initiated: a deployment_rollback_initiated
//     entry is newer than the triage entry, so the offer was taken — read the
//     rollback's settle entry and poll. No deploy_rollback action: the arm
//     never suggests a second rollback.
//
// offer is nil only when a caller did not thread the offer (it is computed off
// the same recent slice as the disposition, so the two normally agree); the
// arm then still names the rollback verb and points at the audit for the
// handle. NEVER the merge ritual — a release run has no PR, and a failed
// verdict is not merge-eligible until arbitrated.
func acceptanceRollbackOfferedNextActions(run *Run, offer *acceptanceRollbackOffer, acceptance *Stage) *NextActions {
	if offer != nil && offer.Initiated {
		return &NextActions{
			State: "acceptance_triage_rollback_initiated",
			Actions: []SuggestedAction{
				{
					Action:       "fishhawk_list_audit",
					Params:       map[string]string{"run_id": run.ID, "category": auditCategoryDeploymentRollbackCompleted},
					Precondition: "the failed post-deploy acceptance verdict's rollback offer was taken: a deployment_rollback_initiated entry is newer than the rollback_offered triage entry, so the deploy pipeline was re-dispatched in rollback mode",
					Consumes:     consumesNone,
					Reason:       "read whether the rollback run has settled (deployment_rollback_completed carries its outcome) — do NOT roll back again; a second rollback would re-dispatch the pipeline a second time",
				},
				pollAction(run, derivedStageWaitPollInterval(run, acceptance),
					"re-poll fishhawk_get_run_status until the rollback settles; if it fails, read deployment_rollback_completed and decide by hand"),
			},
		}
	}
	rollbackParams := map[string]string{"run_id": run.ID}
	handleNote := "the stored rollback_handle (read it from the acceptance_triage_decided rollback_offer payload) is re-sent to the pipeline as the fishhawk_rollback_handle workflow_dispatch input (github_actions) or variables.FISHHAWK_ROLLBACK_HANDLE (webhook) when the deploy recorded one"
	if offer != nil {
		if offer.RollbackHandle != "" {
			// The handle is pipeline-supplied free text: it rides ONLY in the
			// structured params, never in the Reason prose an operator agent
			// reads as instructions.
			rollbackParams["rollback_handle"] = offer.RollbackHandle
			handleNote = "the endpoint re-reads the stored rollback_handle (shown in params.rollback_handle) and re-sends it to the pipeline as the fishhawk_rollback_handle workflow_dispatch input (github_actions) or variables.FISHHAWK_ROLLBACK_HANDLE (webhook)"
		} else {
			handleNote = "the deploy recorded no rollback_handle (or it could not be read at triage), so the pipeline is re-dispatched in rollback mode without one — the endpoint re-reads it and refuses 500 with no dispatch if that read fails"
		}
		if offer.DeploymentArtifactID != "" {
			rollbackParams["deployment_artifact_id"] = offer.DeploymentArtifactID
		}
		if offer.DeployStageID != "" {
			rollbackParams["deploy_stage_id"] = offer.DeployStageID
		}
	}
	return &NextActions{
		State: "acceptance_triage_rollback_offered",
		Actions: []SuggestedAction{
			{
				Action:       "fishhawk_list_audit",
				Params:       map[string]string{"run_id": run.ID, "category": auditCategoryAcceptanceTriageDecided},
				Precondition: "a failed post-deploy acceptance verdict (class 1 or 4) recorded the rollback_offered disposition (E35.3 / #1600) — triage paged the human and did NOT fire a rollback. Read the acceptance_outcome_recorded criteria results and the acceptance_triage_decided class + reason + rollback_offer first",
				Consumes:     consumesNone,
				Reason:       "decide on the evidence whether the deployed change must be reverted or is acceptable as deployed",
			},
			{
				Action:       "deploy_rollback",
				Params:       rollbackParams,
				Precondition: "you judge the deployed change must be reverted. Operator-gated: nothing fires it but you",
				Consumes:     consumesNone,
				Reason:       "roll the deploy back with `fishhawk deploy rollback " + run.ID + "` (POST /v0/runs/{run_id}/deployment/rollback): it re-dispatches the run's deploy pipeline in rollback mode and records deployment_rollback_initiated; " + handleNote,
			},
			{
				Action:       "fishhawk_arbitrate_acceptance",
				Params:       map[string]string{"run_id": run.ID, "reason": "<why the deployed change is acceptable despite the failed post-deploy verdict>"},
				Precondition: "you judge the deploy should STAY (a bad/ambiguous criterion, or a failure that does not warrant a revert). A verdict carrying genuinely FAILED criteria additionally needs acknowledge_failed_criteria:true",
				Consumes:     consumesNone,
				Reason:       "keep the deploy: record the arbitration that discharges this paged triage (E66.37 / #2474) — it writes an acceptance_triage_arbitrated entry bound to this verdict and the rollback offer is no longer suggested",
			},
		},
	}
}

// acceptanceTriageNoDispositionActions is the arm for a recorded `failed`
// acceptance verdict that carries NO triage disposition (#2512). It reuses the
// paged arbitration menu — which is the intended route per handleShipAcceptance
// — with the leading audit-read action's precondition/reason rewritten to
// describe the no-disposition case honestly, and a poll appended for the
// transient reading (a disposition that simply has not landed in, or has aged
// out of, the recent-audit window). The arbitration action is preserved
// verbatim: it is the operator's only way to discharge acceptanceGateTriage for
// this outcome, and dropping it would strand the merge.
func acceptanceTriageNoDispositionActions(run *Run, acceptance *Stage) []SuggestedAction {
	actions := acceptanceTriagePagedActions(run)
	if len(actions) > 0 && actions[0].Action == "fishhawk_list_audit" {
		actions[0].Precondition = "a failed acceptance verdict is recorded but NO acceptance_triage_decided disposition is visible: either the deterministic triage never ran (the agent shipped `passed` and a criterion row carried `failed`, so the severity ladder recorded `failed` with no failure_mode to classify — #2512), or its entry has not landed in / has aged out of the recent-audit window"
		actions[0].Reason = "read the acceptance_outcome_recorded criteria results and confirm whether ANY acceptance_triage_decided entry exists for this outcome before acting — no disposition means no auto-route is coming, and the merge gate stays at acceptance_triage until an operator arbitration discharges it"
	}
	return append(actions, pollAction(run, derivedStageWaitPollInterval(run, acceptance),
		"re-poll with a larger audit_limit in case a triage disposition was decided and merely aged out of the recent-audit window — if none ever appears, arbitrate"))
}

// cancelledPRClosedNextActions is the cancelled_pr_closed arm (#4082): a
// cancelled run whose review stage is cancelled and which carries a PR URL.
// The PR closing without merge is the only writer that cancels a review stage
// (resolveReviewStageOnMerge; an operator cancel leaves the stages as they
// are), so this shape names a run the PR close cancelled.
//
// On GitHub a reopen of the PR inside the backend's 10-minute revive window,
// at the head the PR closed at, revives the run to its review gate
// (server.handlePullRequestReopened), so the reopen_pr ritual step leads. A
// GitLab run (forge "gitlab") gets ONLY the fresh-run fallback: the GitLab MR
// reopen action is not routed to the revive handler, so offering the reopen
// there would point at a move that cannot work. An empty forge is an older
// backend that predates the field, which only ever served GitHub runs.
//
// The window and the head check are evaluated server-side at reopen time and
// are NOT re-derived here (the close timestamp is not on this read): the step
// states them as its precondition, and the fishhawk_start_run fallback covers
// every case where they no longer hold.
func cancelledPRClosedNextActions(run *Run) *NextActions {
	freshRun := SuggestedAction{
		Action:       "fishhawk_start_run",
		Params:       map[string]string{"repo": run.Repo, "workflow_id": run.WorkflowID},
		Precondition: "the revive window has passed, the PR head changed since the close, the reopen was refused (run_revive_on_reopen_refused names why), or the close was intended",
		Consumes:     consumesNewRun,
		Reason:       "the PR closed without merging and cancelled this run; a fresh run re-plans the change (it threads off this run via parent_run_id)",
	}
	if run.Forge != "" && run.Forge != "github" {
		return &NextActions{State: "cancelled_pr_closed", Actions: []SuggestedAction{freshRun}}
	}
	return &NextActions{
		State: "cancelled_pr_closed",
		Actions: []SuggestedAction{
			{
				Action:       "reopen_pr",
				Params:       prParams(run),
				Precondition: "under 10 minutes since the PR closed (the pr_closed_without_merge audit entry) and the PR head is unchanged since the close",
				Consumes:     consumesNone,
				Reason:       "the PR closed without merging and cancelled this run; reopening it within the window at the same head revives the run to its review gate (run_revived_on_reopen). To re-trigger CI use fishhawk_retrigger_ci — never close and reopen a run's PR for that",
			},
			freshRun,
		},
	}
}

// mergeRitualActions is the ordered operator merge ritual for a run whose
// PR is open and safe to act on (E48.7 / #1954): approve the PR under your
// own GitHub identity (an unchanged gh step), then fishhawk_merge_run — the
// one verb that records the operator merge verdict, dispatches the forge merge
// (queued only on an unpinned dispatch, #4676),
// awaits the terminal run state, and surfaces the post-merge dev-host step.
// This replaces the bare merge_pr + post_merge ritual steps; the post-merge
// walk is folded into fishhawk_merge_run's own surfaced next_action.
func mergeRitualActions(run *Run, why string) []SuggestedAction {
	return []SuggestedAction{
		{
			Action:       "approve_pr",
			Params:       prParams(run),
			Precondition: approvePRPreApprovalChecklist,
			Consumes:     consumesNone,
			Reason:       why + " — use gh pr review --approve under your own GitHub identity before merging. Approve after any vouch or hardening push, never before it. A push moves the head and can dismiss stale approvals",
		},
		mergeRunAction(run),
	}
}

const fixupPreApprovalAdvice = "Reread fishhawk_get_gate_view for fixup_warning and fixup_routes. Queued or running fix-ups can move the head. Wait for any fix-up to settle, refresh and verify the PR head, then recheck the gate before approving or reapproving. "

// approvePRPreApprovalChecklist is the approve_pr action's Precondition: the
// compact pre-approval checklist (E106.28 / #5213, rules 1, 2, 3 and 9). It
// names product mechanisms only (ADR-110). merge_readiness.blockers must be
// empty EXCEPT approval_dismissed, which approving clears; a non-empty
// undetermined[] is informational and never blocks approval, because a healthy
// unblocked PR reports undetermined (its approval check is not the thing
// holding the merge).
const approvePRPreApprovalChecklist = fixupPreApprovalAdvice +
	"Diff reviewed, implement review settled, no open blocking concern. Match PR head to merge_candidate_verdict.head_sha. " +
	"Re-read the PR head after acceptance settles. An acceptance scenario commit moves it. Required checks green there (bound the wait with a timeout, never watch unbounded). " +
	"Declared counterfactuals were observed RED. No control_unpinned concern is open. The acceptance outcome is named in your merge verdict. " +
	"merge_readiness.blockers empty except approval_dismissed (approval clears it). undetermined[] is informational."

// acceptanceAllSkipExpectation is appended to the acceptance dispatch action's
// Reason (E106.28 / #5213, rule 12). It is scoped to the acceptance dispatch
// only: the plan and implement dispatch reasons, and dispatchOrPollActions'
// shared text, stay unchanged.
const acceptanceAllSkipExpectation = "; a plan whose every criterion is skip_expected with a basis settles not_validated with no runner, so bind a preview or target only when a criterion drives a runtime HTTP or MCP surface — a prompt, script, struct or PR-text observable is expected to all-skip"

// withAcceptanceAllSkipExpectation returns actions with the all-skip
// expectation appended to the fishhawk_dispatch_stage action's Reason. It
// copies the slice, so the shared dispatchOrPollActions result is never
// mutated. A github_actions run returns only a poll action, which carries no
// dispatch and so no note.
func withAcceptanceAllSkipExpectation(actions []SuggestedAction) []SuggestedAction {
	out := make([]SuggestedAction, len(actions))
	copy(out, actions)
	for i := range out {
		if out[i].Action == "fishhawk_dispatch_stage" {
			out[i].Reason += acceptanceAllSkipExpectation
		}
	}
	return out
}

// mergeRunAction is the fishhawk_merge_run SuggestedAction (E48.7 / #1954):
// the one verb from verdict to merged+terminal. Reused by mergeRitualActions
// and the drive-folded merge_pr translation (driveAction) so the awaiting-merge
// states name the same verb whether classified or drive-derived. The verdict
// param is a placeholder the operator fills with the merge decision.
func mergeRunAction(run *Run) SuggestedAction {
	return SuggestedAction{
		Action:       "fishhawk_merge_run",
		Params:       map[string]string{"run_id": run.ID, "verdict": "<operator merge verdict>"},
		Precondition: "the PR is approved (gh pr review --approve under your own identity) and the published fishhawk_audit_complete check is green — approve first: a head-pinned merge never queues an auto-merge, so an early call answers checks_pending (not_merge_ready). Fishhawk publishes that check but does not make it required: whether it gates the merge depends on this repository's branch protection, which fishhawk_doctor's merge_gate rung reports. Every call is a real merge attempt: use fishhawk_get_gate_view merge_readiness to check acceptance and review-coverage readiness without recording a verdict",
		Consumes:     consumesNone,
		Reason:       "records your operator merge verdict as a chained audit entry, dispatches the forge merge (the declared merge method, default squash; queued only when unpinned) through drive_run's may_merge seam, awaits the terminal run state, and surfaces the post-merge dev-host step — one verb replacing the merge_pr + post_merge hand ceremony",
	}
}

// postMergeStep is the single source of truth for the operator post-merge
// dev-host SuggestedAction, reused by mergeRitualActions and the
// succeeded_merged arm (#1370). The rebuild/reload of the dev host stays
// an operator/deploy concern (ADR-038 #925) even once the lifecycle owns
// the merge tail, so this step survives in the succeeded_merged state
// after approve_pr/merge_pr drop away.
func postMergeStep(_ *Run) SuggestedAction {
	return SuggestedAction{
		Action:       "post_merge",
		Params:       nil,
		Precondition: "the PR is merged",
		Consumes:     consumesNone,
		Reason:       "scripts/dev post-merge pulls main, prunes the merged branch, and reloads the stack",
	}
}

// mergeObservedIn reports whether the recent-audit slice carries a
// post_merge_observed entry (#1370) — the backend lifecycle signal that
// the run's PR merge resolved. getRunStatus computes this off the `recent`
// slice it already fetches and threads it into nextActionsFor to gate the
// succeeded_merged state.
func mergeObservedIn(recent []AuditEntry) bool {
	for _, e := range recent {
		if e.Category == "post_merge_observed" {
			return true
		}
	}
	return false
}

// acceptanceSkippedOutOfScopeIn reports whether the recent-audit slice carries
// an acceptance_skipped_out_of_scope entry (E38.3 / #1657) — the orchestrator's
// marker that it auto-terminated a degenerate acceptance stage. getRunStatus
// computes this off the same `recent` slice it already fetches (the
// mergeObservedIn idiom) and threads it into nextActionsFor to relabel the
// succeeded_acceptance_skipped_out_of_scope state; a marker aged out of the
// window degrades to plain succeeded_pr_open (still merge-eligible).
func acceptanceSkippedOutOfScopeIn(recent []AuditEntry) bool {
	for _, e := range recent {
		if e.Category == auditCategoryAcceptanceSkippedOutOfScope {
			return true
		}
	}
	return false
}

// acceptanceReopenedIn reports whether the recent-audit slice carries an
// acceptance_reopened entry SCOPED TO stageID (E64.63 / #3222) — the server's
// marker that a fix-up push invalidated that stage's settled acceptance
// verdict (#1682).
//
// The stage id is a PARAMETER, never inferred: a run can carry more than one
// acceptance stage in its history, and matching on the category alone would let
// a stale entry from an earlier stage draw the stronger "a fix-up re-opened
// this" claim about a stage nothing re-opened (#3222 binding condition 1). An
// entry with no stage id is likewise no evidence about THIS stage.
//
// Degrades to false — which renders the GENERIC advisory wording rather than
// nothing — when the entry has aged out of the recent-audit window or the slice
// was never fetched. The stage is still non-terminal and still blocking; we just
// cannot say a fix-up is why.
func acceptanceReopenedIn(recent []AuditEntry, stageID string) bool {
	if stageID == "" {
		return false
	}
	for _, e := range recent {
		if e.Category == categoryAcceptanceReopened && e.StageID != nil && *e.StageID == stageID {
			return true
		}
	}
	return false
}

// naOffersMerge reports whether the classified block still offers the merge
// verb. It is the fold guard below: the acceptance advisory belongs on the
// merge-ritual arms and nowhere else — succeeded_merged (the ritual is done)
// and every non-merge arm must stay byte-identical.
func naOffersMerge(na *NextActions) bool {
	if na == nil {
		return false
	}
	for _, a := range na.Actions {
		if a.Action == "fishhawk_merge_run" {
			return true
		}
	}
	return false
}

// foldAcceptanceRedispatchAdvisory folds the shared acceptance-blocker advisory
// onto the merge-ritual arms of the next_actions block (E64.63 / #3222).
//
// The gap it closes: a run whose acceptance stage was re-opened by a fix-up
// push sits succeeded with its PR open, so the classifier reports
// succeeded_pr_open and offers the merge — while the merge cannot fire, because
// the audit-complete check is pending on that very stage. next_actions said
// nothing about it. Keying on a NON-TERMINAL acceptance stage rather than on
// the audit entry is the operator's ruling: a merge blocked by an acceptance
// stage that was never dispatched is blocked exactly as hard, and the advisory
// is exactly as true; the entry only sharpens the wording.
//
// DISPLAY-ONLY and ADDITIVE, in the foldLiveValidationAdvisory idiom. It
// RETAINS the existing merge actions in both branches — the merge stays legal
// to attempt and the server remains the authority on whether it fires — and
// only relabels the state and adds ONE action:
//
//   - dispatchable (pending / awaiting_host_dispatch): PREPENDS
//     fishhawk_dispatch_stage, because that is the move that actually unblocks
//     the merge.
//   - in flight (dispatched / running / any other awaiting_*): APPENDS a
//     WAIT-shaped poll action instead, and NEVER a dispatch. Naming a remedy
//     the operator cannot take sends them to redo work with false authority —
//     the defect #3224 fixed on the audit-complete surface and #3116 on the
//     fix-up surface (#3222 binding condition 2).
//
// A no-op — leaving na deep-equal to its unfolded value — when na is nil, when
// the block no longer offers the merge (naOffersMerge), or when the run carries
// no NON-TERMINAL acceptance stage (none at all, or every one of them already
// settled). That last guard is what keeps a HEALTHY merge byte-identical.
func foldAcceptanceRedispatchAdvisory(run *Run, stages []Stage, recent []AuditEntry, na *NextActions) {
	if run == nil || na == nil {
		return
	}
	// #4801: the concerns-open acceptance-unsettled arm carries no merge to
	// fold onto, but its lead acceptance action is where the acceptance_reopened
	// evidence belongs. Relabel and sharpen that lead only; the action is
	// selected by NAME plus provenance, never by index, so a drive-folded poll
	// is never rewritten.
	if na.State == stateConcernsOpenAcceptanceUnsettled {
		acc := blockingAcceptanceStage(stages)
		if acc == nil || !acceptanceReopenedIn(recent, acc.ID) {
			return
		}
		state := runpkg.StageState(acc.State)
		na.State = stateConcernsOpenAcceptanceReopened
		if i := acceptanceUnsettledLeadIndex(na.Actions, acc); i >= 0 {
			na.Actions[i].Reason = runpkg.AcceptanceBlockerAdvisory(shortStageID(acc.ID), state, true, mergeAdvisoryTail)
		}
		return
	}
	if !naOffersMerge(na) {
		return
	}
	// Selected by NON-TERMINALITY (blockingAcceptanceStage), not by
	// first-match-on-type: a run can carry more than one acceptance stage row in
	// its history, and stageByType would land on an earlier SUPERSEDED/succeeded
	// one, take the terminal guard and stay silent on a merge the LATER stage is
	// genuinely blocking. The same selector now backs merge_run's advisory and
	// mirrors run.blockingAcceptanceStage.
	acc := blockingAcceptanceStage(stages)
	if acc == nil {
		return
	}
	state := runpkg.StageState(acc.State)
	reopened := acceptanceReopenedIn(recent, acc.ID)
	advisory := runpkg.AcceptanceBlockerAdvisory(shortStageID(acc.ID), state, reopened, mergeAdvisoryTail)

	// The label is keyed on the AUDIT evidence (what happened to the stage),
	// the action shape on the STATE (what the operator can do about it).
	if reopened {
		na.State = "succeeded_acceptance_reopened"
	} else {
		na.State = "succeeded_acceptance_pending"
	}

	if runpkg.AcceptanceIsDispatchable(state) {
		na.Actions = append([]SuggestedAction{{
			Action:       "fishhawk_dispatch_stage",
			Params:       map[string]string{"run_id": run.ID, "stage_id": acc.ID, "stage": "acceptance"},
			Precondition: "the run's acceptance stage has not been dispatched (state pending or awaiting_host_dispatch), so no re-run is in flight",
			Consumes:     consumesNone,
			Reason:       advisory,
		}}, na.Actions...)
		return
	}
	na.Actions = append(na.Actions, SuggestedAction{
		Action:       "fishhawk_await_stage",
		Params:       map[string]string{"run_id": run.ID, "stage_id": acc.ID},
		Precondition: "the acceptance stage is dispatched, running or otherwise awaiting progress. Check its state and ownership before taking action",
		Consumes:     consumesNone,
		Reason:       advisory,
	})
}

// acceptanceArbitratedIn reports whether the recent-audit slice carries an
// acceptance_triage_arbitrated entry that discharges the run's NEWEST acceptance
// verdict (E66.37 / #2474).
//
// BINDING APPROVAL CONDITION 3 — ONE CORRELATION RULE, NOT TWO. This is
// deliberately NOT the ordering idiom latestAcceptanceTriageDisposition uses
// ("an entry at or below the newest verdict belongs to an older attempt"). The
// authoritative server gate (server/acceptance.go acceptanceArbitrationDischarges)
// correlates on payload outcome_sequence EQUALITY against the newest recorded
// outcome's audit sequence, and an ordering rule DISAGREES with it on exactly
// the interleaving the write path permits: an arbitration appended AFTER a newer
// verdict but NAMING an older outcome_sequence is newer by position yet stale by
// binding. Under an ordering rule this surface would offer a merge the server
// then 409s — the self-contradiction #2474 documents as its second-worst
// symptom. So this function applies the SAME equality rule: find the newest
// acceptance_outcome_recorded entry by SEQUENCE, then require an arbitration
// whose payload outcome_sequence EQUALS it.
//
// Returns false when no verdict is present, no arbitration names it, or any
// payload is malformed — the safe direction, since a false negative lands the
// operator in the paged-arbitration arm (which offers the arbitration verb)
// rather than offering a merge the gate refuses.
func acceptanceArbitratedIn(recent []AuditEntry) bool {
	newestOutcome := int64(0)
	haveOutcome := false
	for _, e := range recent {
		if e.Category != auditCategoryAcceptanceOutcomeRecorded {
			continue
		}
		if !haveOutcome || e.Sequence > newestOutcome {
			newestOutcome, haveOutcome = e.Sequence, true
		}
	}
	if !haveOutcome {
		return false
	}
	for _, e := range recent {
		if e.Category != auditCategoryAcceptanceTriageArbitrated {
			continue
		}
		if seq, ok := acceptancePayloadInt64(e.Payload, acceptanceArbitrationOutcomeSequenceField); ok && seq == newestOutcome {
			return true
		}
	}
	return false
}

// acceptancePayloadInt64 reads an integral field from a decoded-JSON audit
// payload. AuditEntry.Payload is `any` (a map[string]any after JSON decode), so
// a JSON number arrives as float64; a json.Number is accepted too in case a
// future decoder is configured for it. Any non-object payload, missing field,
// non-numeric value, or non-integral float yields ok=false — a malformed
// arbitration entry can never discharge a triage.
func acceptancePayloadInt64(payload any, field string) (int64, bool) {
	m, ok := payload.(map[string]any)
	if !ok {
		return 0, false
	}
	switch v := m[field].(type) {
	case float64:
		n := int64(v)
		if float64(n) != v {
			return 0, false
		}
		return n, true
	case json.Number:
		n, err := v.Int64()
		if err != nil {
			return 0, false
		}
		return n, true
	default:
		return 0, false
	}
}

// unclassifiedNextActions is the labeled fallback for any non-terminal
// state the table does not match: re-poll (always legal) plus a pointer
// to file a product issue naming the state so the table gains an arm.
func unclassifiedNextActions(run *Run, stages []Stage) *NextActions {
	shape := make([]string, 0, len(stages))
	for _, s := range stages {
		shape = append(shape, s.Type+"="+s.State)
	}
	desc := fmt.Sprintf("run state %q with stages [%s]", run.State, strings.Join(shape, ", "))
	return &NextActions{
		State: "unclassified",
		Actions: []SuggestedAction{
			// Derived from whichever stage is still live (E48.62 / #2489). The
			// arm has no ONE stage by definition, but an unclassified run is
			// still making progress somewhere, and advertising a flat 30s here
			// while every classified arm widens would be the visible
			// contradiction this parity pass exists to remove. Falls back to
			// the floor when every stage is terminal (firstNonTerminalStage
			// returns nil).
			pollAction(run, derivedStageWaitPollInterval(run, firstNonTerminalStage(stages)),
				desc+" did not match the next-actions state table — re-poll while the run settles"),
			// The ONE filing verb (E32.11 / #1737): the bare
			// file_product_issue ritual step is retired onto the real
			// fishhawk_report_product_issue tool, the same consolidation
			// merge_pr -> fishhawk_merge_run made (E48.7 / #1954).
			productIssueActionFor(run,
				"the next-actions classifier has no arm for "+desc+", so the table itself is the defect — file a Fishhawk issue naming the state so it gains one"),
		},
	}
}

// driveAction converts the drive read view's distilled next step
// (#1023) into a SuggestedAction so it folds in as the FIRST entry on
// drive-enabled runs — drive and next_actions never point different ways.
//
// The server-stamped merge_pr next_action for the drive-derived
// awaiting_merge state is TRANSLATED at the MCP layer to fishhawk_merge_run
// (E48.7 / #1954) so the awaiting-merge surface names the one merge verb —
// without changing the persisted drive-audit vocabulary (the backend still
// records action:merge_pr; the translation lives only here). The drive
// detail and PR URL carry through so the folded-first entry stays anchored
// on the run's PR.
func driveAction(run *Run, da *RunNextAction) SuggestedAction {
	reason := da.Detail
	if reason == "" {
		reason = "the drive engine's most recent auto-advance distilled this as the operator next step"
	}
	params := map[string]string{"run_id": run.ID}
	if da.PRURL != "" {
		params["pr_url"] = da.PRURL
	}
	if da.Action == driveNextActionMergePR {
		params["verdict"] = "<operator merge verdict>"
		return SuggestedAction{
			Action:       "fishhawk_merge_run",
			Params:       params,
			Precondition: "drive-mode (#1023): the backend parked the run at awaiting_merge; read the accompanying reason/detail for any outstanding advisory rejects or unresolved concerns before merging (#2487)",
			Consumes:     consumesNone,
			Reason:       reason,
		}
	}
	return SuggestedAction{
		Action:       da.Action,
		Params:       params,
		Precondition: "drive-mode (#1023): the backend parked the run on this operator step",
		Consumes:     consumesNone,
		Reason:       reason,
	}
}

// stateReviewCoverageIncomplete is the next_actions.state (and the drive
// derived_status, the drive rule and the merge endpoint's 409 code) for the
// decomposed-parent review-coverage hold (#4219). The literal is copied, not
// imported, per the thin local-copy rule; TestReviewCoverageIncompleteLiterals
// pins it against drive.RuleReviewCoverageIncomplete.
const stateReviewCoverageIncomplete = "review_coverage_incomplete"

// driveNextActionRerunReview is the server-stamped drive next_action verb for a
// review_coverage_incomplete hold whose parent round settled with no verdict,
// or whose parent has no round and an open consolidated PR, so the verb starts
// its first consolidated round (#4282)
// (backend/internal/server/review_coverage.go); any other verb on the hold
// means a round is in flight, the consolidated PR is not open yet, or a gating
// parent has no round.
const driveNextActionRerunReview = "rerun_review"

// reviewCoverageIncompleteNextActions is the review_coverage_incomplete arm
// (#4219). It leads with the verb that clears the hold — fishhawk_rerun_review
// when the drive stamp says the parent round settled with no verdict or the
// parent has no round and an open consolidated PR (#4282),
// fishhawk_await_review otherwise — then the gate view, whose merge_readiness
// blocker names the uncovered slice(s). It NEVER offers fishhawk_merge_run.
// The drive Detail (the server's refusal message) is the lead action's reason.
func reviewCoverageIncompleteNextActions(run *Run, da *RunNextAction) *NextActions {
	params := map[string]string{"run_id": run.ID}
	lead := SuggestedAction{
		Action:       "fishhawk_await_review",
		Params:       map[string]string{"run_id": run.ID, "stage": "implement"},
		Precondition: "a decomposed slice is not yet covered by a successful agent review and the parent's implement-review round is in flight or not yet dispatched (the consolidated PR is not open yet, or a gating parent has no round — the hold's message then names fishhawk_fixup_stage)",
		Consumes:     consumesNone,
		Reason:       "await the parent's implement-review round; a round that records a verdict covers every slice and clears the hold",
	}
	if da != nil && da.Action == driveNextActionRerunReview {
		lead = SuggestedAction{
			Action:       "fishhawk_rerun_review",
			Params:       params,
			Precondition: "the parent's latest implement-review round settled with no verdict (every reviewer failed or was skipped), or no round was dispatched on the parent although its consolidated PR is open, and a slice is not covered by its own review",
			Consumes:     consumesNone,
			Reason:       "re-run the failed implement-review round (or start the parent's first consolidated round) so a successful agent review covers every slice, then await it with fishhawk_await_review",
		}
	}
	if da != nil && da.Detail != "" {
		lead.Reason = da.Detail
	}
	return &NextActions{
		State: stateReviewCoverageIncomplete,
		Actions: []SuggestedAction{
			lead,
			{
				Action:       "fishhawk_get_gate_view",
				Params:       params,
				Precondition: "always",
				Consumes:     consumesNone,
				Reason:       "merge_readiness.blockers names the uncovered slice(s) and each slice's latest review round; the merge stays refused until the hold clears",
			},
		},
	}
}

// driveNextActionMergePR is the server-stamped drive next_action verb for the
// awaiting_merge state (backend/internal/server/autodrive.go). The MCP layer
// translates it to fishhawk_merge_run in driveAction; the literal is copied
// (not imported) per the thin local-copy rule (import direction is cli →
// backend, not the reverse).
const driveNextActionMergePR = "merge_pr"

// foldGroomingApplyAdvisory PREPENDS a re-poll advisory while the detached
// on-approval grooming apply is in flight (E54.77 / #3232). The approve request
// returns once the capture window is settled, so an operator reading the
// snapshot right after fishhawk_approve_plan sees a partial ledger; attesting
// the confirm gate on that partial apply is the mistake this fold names. It
// is a FOLD off the already-derived status block (no extra round-trip, no new
// classifyNextActions parameter — the ~118 call sites are untouched).
// Prepended, not appended, so it is the suggested default (actions[0]).
//
// A COMPLETED apply APPENDS one read-only advisory, and only when it left the
// operator something to do (#5216 R1/R20): entries refused
// delegation_tier_not_authorized (applied nothing; relabel by hand) or an
// apply_budget_exhausted tail (resurfaces on the next groom; never re-approve
// this run's plan gate for it). A completed apply with both counts zero, an
// omitted block or a nil next_actions leave the actions byte-identical. The
// fold keys on the block alone, not the run state, so the advisory persists
// on a terminal run: the relabel is still owed after the run ends.
func foldGroomingApplyAdvisory(run *Run, status *GroomingApplyStatus, na *NextActions) {
	if run == nil || na == nil || status == nil {
		return
	}
	if status.State == groomingApplyStateCompleted {
		foldGroomingApplyCompletedAdvisory(run, status, na)
		return
	}
	if status.State != groomingApplyStateInFlight {
		return
	}
	reason := fmt.Sprintf("grooming apply in flight: %d/%d recorded — re-poll until grooming_apply_status.state is completed, or fishhawk_await_audit on grooming_apply_completed; do not attest the confirm gate on a partial apply (an over-budget tail is recorded apply_budget_exhausted and resurfaces on the next grooming run)", status.Recorded, status.CandidateCount)
	advisory := SuggestedAction{
		Action:       "fishhawk_get_run_status",
		Params:       map[string]string{"run_id": run.ID},
		Precondition: "always legal (read-only); the detached grooming apply has a grooming_apply_started row and no grooming_apply_completed row after it yet",
		Consumes:     consumesNone,
		Reason:       reason,
	}
	na.Actions = append([]SuggestedAction{advisory}, na.Actions...)
}

// groomingApplyNoReapproveClause is the shared "do not re-approve" wording of
// the completed-apply advisory (#5216 R20, approval condition W4): it names the
// PLAN re-approval that launches a fresh apply, and says the confirm-gate
// attestation is unaffected.
const groomingApplyNoReapproveClause = "do not re-approve this run's plan gate for them: a plan re-approval launches a fresh apply, which changes neither outcome; attesting the confirm gate (approve_review_gate), where it is still parked, is unaffected and is the legal next step"

// foldGroomingApplyCompletedAdvisory APPENDS the completed-apply advisory when
// the apply refused delegation-tier proposals or ran out of budget. Appended,
// not prepended: the run's own next step (typically approve_review_gate) stays
// the suggested default.
func foldGroomingApplyCompletedAdvisory(run *Run, status *GroomingApplyStatus, na *NextActions) {
	if status.TierNotAuthorized <= 0 && status.BudgetExhausted <= 0 {
		return
	}
	var parts []string
	if status.TierNotAuthorized > 0 {
		ids := strings.Join(status.TierNotAuthorizedEntries, ", ")
		if status.TierNotAuthorized > len(status.TierNotAuthorizedEntries) {
			ids += fmt.Sprintf(" (and %d more; list them from the grooming_mutation_applied rows)", status.TierNotAuthorized-len(status.TierNotAuthorizedEntries))
		}
		parts = append(parts, fmt.Sprintf("%d entr(ies) refused delegation_tier_not_authorized [%s]: the refusal applied nothing in those entries, not even the clerical labels beside the tier, so apply the ones you agree with by hand on the tracker", status.TierNotAuthorized, ids))
	}
	if status.BudgetExhausted > 0 {
		parts = append(parts, fmt.Sprintf("%d entr(ies) recorded apply_budget_exhausted were never evaluated: they resurface on the next grooming run, so approve that run rather than hand-applying them", status.BudgetExhausted))
	}
	reason := "grooming apply completed: " + strings.Join(parts, "; ") + "; " + groomingApplyNoReapproveClause
	na.Actions = append(na.Actions, SuggestedAction{
		Action:       "fishhawk_list_audit",
		Params:       map[string]string{"run_id": run.ID, "category": auditCategoryGroomingMutationApplied},
		Precondition: "always legal (read-only); the grooming apply completed",
		Consumes:     consumesNone,
		Reason:       reason,
	})
}

// dispatchedStagePoll keeps the cadence on the wait status. Only run_id
// belongs in a callable get_run_status request.
func dispatchedStagePoll(run *Run, stage string) SuggestedAction {
	return SuggestedAction{
		Action:       "fishhawk_get_run_status",
		Params:       map[string]string{"run_id": run.ID},
		Precondition: "always legal (read-only)",
		Consumes:     consumesNone,
		Reason:       "The " + stage + " stage is dispatched. This does not prove a runner started. Poll at the " + stage + "_stage_wait_status cadence. " + hostDispatchInspection,
	}
}

// pollAction is the re-poll entry: always legal (read-only), carrying
// the advertised cadence the wait contract suggests for the state.
func pollAction(run *Run, intervalSeconds int, reason string) SuggestedAction {
	return SuggestedAction{
		Action:       "fishhawk_get_run_status",
		Params:       map[string]string{"run_id": run.ID, "poll_interval_seconds": fmt.Sprintf("%d", intervalSeconds)},
		Precondition: "always legal (read-only)",
		Consumes:     consumesNone,
		Reason:       reason,
	}
}

// prParams names the PR an action refers to, when the run carries one.
func prParams(run *Run) map[string]string {
	if run.PullRequestURL == nil || *run.PullRequestURL == "" {
		return nil
	}
	return map[string]string{"pr_url": *run.PullRequestURL}
}

// firstNonTerminalStage returns the first stage that can still make progress,
// or nil when every stage is terminal. Used by the unclassified fallback arm
// (E48.62 / #2489), which has no single stage of its own but should still
// advertise a cadence derived from whatever is actually still running.
func firstNonTerminalStage(stages []Stage) *Stage {
	for i := range stages {
		if !stageStateIsTerminal(stages[i].State) {
			return &stages[i]
		}
	}
	return nil
}

// stageByType returns the first stage of the given type, or nil.
func stageByType(stages []Stage, stageType string) *Stage {
	for i := range stages {
		if stages[i].Type == stageType {
			return &stages[i]
		}
	}
	return nil
}

// sliceIntegrationConflictReasonPrefix is the stable prefix the fan-in
// step stamps on the parent implement stage's failure reason (ADR-041 /
// #1142). The next_actions arm keys on it to recognize the conflict
// state; the conflict's slice, child and base paths are read from the
// structured slice_integration_conflict audit payload (or the gate view's
// fan_in_conflict block, #4343), never parsed from this string.
// MUST match orchestrator.sliceIntegrationConflictReasonPrefix
// (backend/internal/orchestrator/orchestrator.go:1855).
//
// SOURCED FROM the failure-signature registry (#1703) rather than declared
// locally, for the same single-source reason as flakeTraceEvents above.
const sliceIntegrationConflictReasonPrefix = failuresig.AnchorSliceIntegrationConflict

// sliceIntegrationGiveUpReasonPrefix is the stable prefix the decomposition
// fan-in sweeper stamps on a decomposed parent's implement stage when its
// bounded-retry IntegrateSlices give-up fires (#1243): "slice integration
// failed after %d attempts: %v". The E72.62 / #4081 next_actions arm keys on
// it to steer that parent to a restart instead of fishhawk_resume_run.
//
// SOURCED FROM failuresig, the one declaration the producer
// (childcompletion's sweeper renders the reason from it) also reads — no
// second copy exists to drift.
const sliceIntegrationGiveUpReasonPrefix = failuresig.AnchorSliceIntegrationGiveUp

// acceptanceUndecidableCausesClause closes both acceptance_undecidable reasons
// (the running-run arm and its succeeded_acceptance_undecidable twin, E72.63 /
// #4095). The acceptance ingest records an undecidable_causes key on the
// acceptance_outcome_recorded payload ONLY when it classified a row, so the
// clause is conditional: it tells the operator what the key means when present,
// and most undecidable runs carry none.
const acceptanceUndecidableCausesClause = "When the " + auditCategoryAcceptanceOutcomeRecorded +
	" entry carries an " + acceptanceUndecidableCausesKey + " key, it names the criteria left undecided for a classified cause: " +
	acceptanceUndecidableCauseSandboxDeniedDB + " means the acceptance sandbox could not reach a database or " +
	"container daemon to run the check that decides the criterion, and the committed-tree verify gate already " +
	"ran those tests against a provisioned database"

// Acceptance audit categories + verdict/disposition vocabulary (E31.9 /
// ADR-049). These strings are the cross-module seam between the backend, which
// WRITES the acceptance_outcome_recorded / acceptance_triage_decided audit
// payloads, and this classifier, which READS them. fishhawk-mcp deliberately
// does NOT import backend/internal/server (the #875 compile trap; same idiom as
// sliceIntegrationConflictReasonPrefix above), so the literals are copied
// verbatim and pinned by the literal-table test. A backend rename that is not
// mirrored here lands the failure in the labeled defensive
// acceptance_settled_outcome_unknown / acceptance_triage_rerouting arms (safe:
// read, never merge), not a wrong action.
//
// MUST match backend/internal/server/acceptance.go: the CategoryAcceptance*
// consts (lines ~42/46/56) and the acceptanceVerdict* / acceptanceDisposition*
// consts (lines ~77-89).
const (
	auditCategoryAcceptanceOutcomeRecorded = "acceptance_outcome_recorded"
	auditCategoryAcceptanceTriageDecided   = "acceptance_triage_decided"
	// auditCategoryAcceptanceSkippedOutOfScope is the marker the orchestrator
	// emits when it auto-terminates a degenerate acceptance stage (E38.3 /
	// #1657). MUST match backend/internal/server.CategoryAcceptanceSkippedOutOfScope.
	auditCategoryAcceptanceSkippedOutOfScope = "acceptance_skipped_out_of_scope"
	// auditCategoryAcceptanceTriageArbitrated is the operator-only discharge of a
	// PAGED acceptance triage (E66.37 / #2474). MUST match
	// backend/internal/server.CategoryAcceptanceTriageArbitrated.
	auditCategoryAcceptanceTriageArbitrated = "acceptance_triage_arbitrated"
	// auditCategoryAcceptanceVerdictUnshipped is the reap-failure handler's
	// marker for a `succeeded` acceptance stage whose verdict ship FAILED after
	// the trace upload settled it (E72.11 / #3447 — the 413 body_too_large
	// strand). MUST match backend/internal/server.CategoryAcceptanceVerdictUnshipped
	// AND drive.RuleAcceptanceVerdictUnshipped AND the next_actions.state string
	// below; the cross-module literal test pins all three.
	auditCategoryAcceptanceVerdictUnshipped = "acceptance_verdict_unshipped"
	// auditCategoryAcceptanceDispatched is the per-episode dispatch anchor the
	// backend writes when an acceptance stage is dispatched. Together with
	// categoryAcceptanceReopened (merge_run.go) it RETIRES an older
	// acceptance_verdict_unshipped marker in latestAcceptanceVerdict's window
	// walk (E72.12 / #3458), mirroring acceptanceVerdictUnshippedLive's
	// `M > A` rule. MUST match backend/internal/server.CategoryAcceptanceDispatched.
	auditCategoryAcceptanceDispatched = "acceptance_dispatched"

	// acceptanceVerdictUnshipped is a CLASSIFIER-LOCAL sentinel, never a wire
	// verdict (E72.11 / #3447): latestAcceptanceVerdict returns it when the
	// newest entry among {acceptance_outcome_recorded, acceptance_verdict_unshipped}
	// in the recent window is the unshipped marker, so the marker rides the
	// existing verdict signal into acceptanceStageNextActions without widening
	// nextActionsFor's signature. It is namespaced so it can never collide with
	// the four real verdicts, and TestNextActions_AcceptanceVerdictUnshipped
	// pins that it reaches ONLY the read/retry arm, never a merge arm.
	acceptanceVerdictUnshipped = "verdict_unshipped"

	// acceptanceVerdictPending is a CLASSIFIER-LOCAL sentinel, never a wire
	// verdict (E72.56 / #4072, the acceptanceVerdictUnshipped precedent):
	// acceptanceVerdictSignal returns it when the acceptance stage settled
	// `succeeded` inside acceptanceVerdictInFlightWindow and no verdict is
	// visible yet — the runner ships the verdict AFTER the trace upload settles
	// the stage. It reaches ONLY the acceptance_verdict_pending arm and its
	// succeeded_acceptance_verdict_pending twin, which offer a wait and a poll —
	// never fishhawk_retry_stage and never the merge ritual.
	acceptanceVerdictPending = "verdict_pending"

	// acceptanceArbitrationOutcomeSequenceField is the arbitration payload field
	// carrying the acceptance_outcome_recorded sequence the discharge BINDS to.
	// It is the write→read seam between the backend endpoint that writes it
	// (server/acceptance_arbitration.go) and acceptanceArbitratedIn, which keys
	// the whole correlation on it.
	acceptanceArbitrationOutcomeSequenceField = "outcome_sequence"

	acceptanceVerdictPassed = "passed"
	acceptanceVerdictFailed = "failed"
	// acceptanceVerdictNotValidated is the SERVER-INTERNAL third verdict (#2347)
	// the orchestrator's pre-spawn short-circuit records for an acceptance stage
	// that verified ZERO criteria — no runner, no preview, no observation. It
	// never arrives over the wire (the ship endpoint still admits passed/failed
	// only), so this classifier only ever sees it on a short-circuited run. MUST
	// match backend/internal/plan.AcceptanceVerdictNotValidated (mirrored, not
	// imported — the #875 compile trap) and is pinned by the literal-table test.
	acceptanceVerdictNotValidated = "not_validated"
	// acceptanceVerdictUndecidable is the SERVER-DERIVED fourth verdict (#2512):
	// the acceptance stage RAN, drove the preview, and reported per-criterion
	// rows of which at least one could not be DECIDED, with no row failing. Like
	// not_validated it never arrives over the wire — the ship endpoint still
	// admits passed/failed only, and the backend's precedence ladder derives this
	// from the rows — so a producer cannot forge it. MUST match
	// backend/internal/plan.AcceptanceVerdictUndecidable (mirrored, not imported
	// — the #875 compile trap) and is pinned by the literal-table test.
	acceptanceVerdictUndecidable = "undecidable"
	// acceptanceUndecidableCausesKey and acceptanceUndecidableCauseSandboxDeniedDB
	// mirror backend/internal/plan.UndecidableCausesKey and
	// plan.UndecidableCauseSandboxDeniedDB (E72.63 / #4095) — mirrored, not
	// imported, the #875 convention. The classifier never reads them: they are
	// named only in the acceptance_undecidable reasons, through
	// acceptanceUndecidableCausesClause. Pinned against the plan constants by
	// TestNextActions_AcceptanceUndecidable_AcknowledgementPrompt.
	acceptanceUndecidableCausesKey            = "undecidable_causes"
	acceptanceUndecidableCauseSandboxDeniedDB = "sandbox_denied_db"

	// Auto-routed dispositions (a state transition fired): NOT paged.
	acceptanceDispositionFixupDispatched = "fixup_dispatched"
	acceptanceDispositionRetryDispatched = "retry_dispatched"

	// Paged-family dispositions (no transition — the human arbitrates).
	acceptanceDispositionPaged            = "paged"
	acceptanceDispositionRerunBudget      = "rerun_budget_exhausted"
	acceptanceDispositionFixupUnavailable = "fixup_unavailable_paged"
	acceptanceDispositionRetryUnavailable = "retry_unavailable_paged"
	acceptanceDispositionUnsettled        = "unsettled_paged"
	// acceptanceDispositionUnvalidatable is the class-5 all-skip
	// externally-unvalidatable terminal page (#1671): the acceptance stage stays
	// succeeded (no re-open), so it is a paged-family disposition the human
	// arbitrates via the acceptance_triage_paged arm. MUST match
	// backend/internal/server.acceptanceDispositionUnvalidatable.
	acceptanceDispositionUnvalidatable = "externally_unvalidatable_paged"
	// acceptanceDispositionRollbackOffered is the E35.3 / #1600 post-deploy
	// disposition: a class-1/4 failed verdict on a release-shaped run (a deploy
	// sequenced before the acceptance stage, no implement stage) is offered an
	// operator-gated rollback of that deploy. Paged-family — triage takes no
	// transition and NEVER fires the rollback; the human rolls back or
	// arbitrates. classifyNextActions serves it from its own
	// acceptance_triage_rollback_offered arm (acceptanceRollbackOfferedNextActions),
	// ahead of the generic paged arm. MUST match
	// backend/internal/server.acceptanceDispositionRollbackOffered (and the
	// literal in backend/internal/issuecomment/ping.go).
	acceptanceDispositionRollbackOffered = "rollback_offered"

	// auditCategoryDeploymentRollbackInitiated is the entry the run-scoped
	// rollback endpoint (POST /v0/runs/{run_id}/deployment/rollback) appends
	// when it re-dispatches the deploy pipeline in rollback mode. A newer one
	// than a rollback_offered triage entry means the offer was taken, so the
	// arm stops suggesting a second rollback (acceptanceRollbackOfferIn).
	// auditCategoryDeploymentRollbackCompleted is the settle entry the
	// reconciler writes when that rollback run resolves. MUST match
	// backend/internal/server.CategoryDeploymentRollbackInitiated /
	// CategoryDeploymentRollbackCompleted.
	auditCategoryDeploymentRollbackInitiated = "deployment_rollback_initiated"
	auditCategoryDeploymentRollbackCompleted = "deployment_rollback_completed"
	// acceptanceRollbackOfferField is the acceptance_triage_decided payload
	// object a rollback_offered disposition carries: {deploy_stage_id,
	// deployment_artifact_id, rollback_handle}. MUST match the json tags on
	// backend/internal/server.acceptanceRollbackOffer.
	acceptanceRollbackOfferField = "rollback_offer"
)

// isAcceptancePagedDisposition reports whether a triage disposition is a
// page-the-human variant (ADR-049 decision #2). The two auto-routed
// dispositions (fixup_dispatched / retry_dispatched) return false — they fired
// a state transition and the re-opened stage's own arm serves the next move.
// The class-5 externally_unvalidatable_paged disposition (#1671) returns true:
// it is terminal (no re-open), so the human arbitrates via the paged arm. The
// E35.3 / #1600 rollback_offered disposition returns true too — it takes no
// transition and pages the human (who rolls back or arbitrates), matching the
// server's acceptanceDispositionPages; classifyNextActions serves it from its
// own acceptance_triage_rollback_offered arm before the generic paged one.
func isAcceptancePagedDisposition(d string) bool {
	switch d {
	case acceptanceDispositionPaged,
		acceptanceDispositionRerunBudget,
		acceptanceDispositionFixupUnavailable,
		acceptanceDispositionRetryUnavailable,
		acceptanceDispositionUnsettled,
		acceptanceDispositionUnvalidatable,
		acceptanceDispositionRollbackOffered:
		return true
	default:
		return false
	}
}

// latestAcceptanceVerdict returns the verdict on the newest
// acceptance_outcome_recorded audit entry in the recent slice (time-descending,
// item 0 newest — the same slice mergeObservedIn scans), or "" when none is
// present or the payload is malformed.
//
// E72.11 / #3447: the walk ALSO stops at a LIVE acceptance_verdict_unshipped
// marker, returning the classifier-local acceptanceVerdictUnshipped sentinel
// when the marker is NEWER than any recorded outcome in the window — the
// reap-failure handler writes the marker only when no outcome exists for the
// current validation episode, so "marker newest" is exactly "verdict never
// shipped". An outcome newer than the marker (the verdict shipped after all,
// or a later episode shipped one) wins as before.
//
// E72.12 / #3458: the marker is ANCHOR-AWARE, mirroring the backend gate's
// acceptanceVerdictUnshippedLive `M > A` rule exactly. Walking newest-first,
// every acceptance_dispatched / acceptance_reopened entry seen ABOVE a marker
// is an episode anchor; a marker is RETIRED when ANY such anchor is either
// unscoped (no stage id — fail toward read) or scoped to the marker's stage
// (the #3222 stage-as-parameter discipline applied inside the window: the
// classifier has no stage-id parameter at this call site, so the set of
// anchor stage ids is collected as the walk proceeds and the marker is tested
// against it, never against only the newest anchor — a newer anchor scoped
// to ANOTHER stage must not shadow an older same-stage one). A retired marker
// is walked past: an older acceptance_outcome_recorded in the window then
// decides (its verdict, as the backend's un-anchored latestAcceptanceOutcome
// does), or the walk ends at "" — the settled-outcome-unknown read arm (fail
// toward read, never toward merge). So dispatch(11)/reopen(10)/marker(9)
// classifies acceptance_settled_outcome_unknown, matching the backend gate.
// Outcomes deliberately stay UN-anchored: the backend's latestAcceptanceOutcome
// does not anchor them either, and anchoring only one side would let the two
// surfaces disagree. An anchor OLDER than the marker (below it in the walk)
// retires nothing — that is the run-8b911565 live shape. A marker aged out of
// the window degrades to "" as before.
func latestAcceptanceVerdict(recent []AuditEntry) string {
	anchorStages := map[string]struct{}{}
	unscopedAnchor := false
	for _, e := range recent {
		switch e.Category {
		case auditCategoryAcceptanceDispatched, categoryAcceptanceReopened:
			if e.StageID == nil {
				unscopedAnchor = true
			} else {
				anchorStages[*e.StageID] = struct{}{}
			}
		case auditCategoryAcceptanceOutcomeRecorded:
			return acceptancePayloadString(e.Payload, "verdict")
		case auditCategoryAcceptanceVerdictUnshipped:
			if unshippedMarkerRetired(e, anchorStages, unscopedAnchor) {
				continue
			}
			return acceptanceVerdictUnshipped
		}
	}
	return ""
}

// unshippedMarkerRetired reports whether an acceptance_verdict_unshipped
// marker is retired by the anchors already seen above it in the newest-first
// walk: an unscoped anchor retires every marker (fail toward read), an unscoped
// marker is retired by any anchor, and a scoped marker is retired only by an
// anchor scoped to the SAME stage.
func unshippedMarkerRetired(marker AuditEntry, anchorStages map[string]struct{}, unscopedAnchor bool) bool {
	if unscopedAnchor {
		return true
	}
	if marker.StageID == nil {
		return len(anchorStages) > 0
	}
	_, same := anchorStages[*marker.StageID]
	return same
}

// latestAcceptanceTriageDisposition returns the triage disposition CORRELATED
// with the newest acceptance_outcome_recorded verdict — NOT merely the newest
// acceptance_triage_decided entry. The backend WRITES the triage decision AFTER
// the outcome it triages, so for a given attempt the triage entry sits ABOVE
// (newer than / a lower index than) its verdict in the time-descending recent
// slice. This function therefore finds the newest verdict entry and returns the
// newest triage disposition that is strictly NEWER than it (index <
// verdictIdx); a triage entry at or below the newest verdict belongs to an
// OLDER acceptance attempt and is deliberately ignored.
//
// This correlation is load-bearing: with multiple acceptance attempts in the
// recent window, a fresh failed verdict whose triage decision has not landed
// yet would otherwise inherit the STALE disposition of an earlier failure —
// surfacing acceptance_triage_paged / acceptance_triage_rerouting off the wrong
// attempt. Refusing the stale entry makes acceptanceStageNextActions fall to
// the poll/read arm (empty disposition on a failed verdict → rerouting) until
// the matching triage entry appears. Returns "" when no verdict is present
// (the classifier is in its defensive read arm anyway), no correlated triage
// exists yet, or the payload is malformed.
func latestAcceptanceTriageDisposition(recent []AuditEntry) string {
	idx := correlatedAcceptanceTriageIndex(recent)
	if idx < 0 {
		return ""
	}
	return acceptancePayloadString(recent[idx].Payload, "disposition")
}

// correlatedAcceptanceTriageIndex is the ONE correlation rule shared by
// latestAcceptanceTriageDisposition and acceptanceRollbackOfferIn: the index
// (in the time-descending recent slice) of the newest acceptance_triage_decided
// entry strictly NEWER than the newest acceptance_outcome_recorded verdict, or
// -1 when there is no verdict or no correlated triage entry yet. Sharing it is
// what keeps the disposition and the rollback offer from ever pairing with two
// different triage entries.
func correlatedAcceptanceTriageIndex(recent []AuditEntry) int {
	verdictIdx := -1
	for i, e := range recent {
		if e.Category == auditCategoryAcceptanceOutcomeRecorded {
			verdictIdx = i
			break
		}
	}
	if verdictIdx < 0 {
		return -1
	}
	for i := 0; i < verdictIdx; i++ {
		if recent[i].Category == auditCategoryAcceptanceTriageDecided {
			return i
		}
	}
	return -1
}

// acceptanceRollbackOffer is the MCP mirror of the rollback_offer object a
// rollback_offered acceptance_triage_decided payload carries (E35.3 / #1600),
// plus Initiated: whether a deployment_rollback_initiated entry is newer than
// that triage entry (the offer was taken). The three string fields mirror the
// json keys of backend/internal/server.acceptanceRollbackOffer (mirrored, not
// imported — the #875 compile trap); each is "" when the server recorded none
// (no forward deployment record, no handle, or a failed handle read).
type acceptanceRollbackOffer struct {
	DeployStageID        string
	DeploymentArtifactID string
	RollbackHandle       string
	Initiated            bool
}

// acceptanceRollbackOfferIn derives the rollback offer correlated with the
// newest acceptance verdict, using the SAME correlation rule as
// latestAcceptanceTriageDisposition (correlatedAcceptanceTriageIndex): the
// triage entry must be strictly newer than the newest
// acceptance_outcome_recorded, so a stale offer from an earlier attempt never
// pairs with a fresh verdict. Returns nil unless that entry's disposition is
// rollback_offered — which also covers a non-object payload (no disposition
// can be read from it). The rollback_offer object is read best-effort: a
// missing or non-object value, or a non-string field, yields "" for the
// affected fields rather than nil, so Initiated is still decided and the arm
// can never suggest a second rollback just because the offer body was
// unreadable. Initiated is true when any deployment_rollback_initiated entry
// sits strictly newer (a lower index) than the triage entry. Pure and
// panic-free over any payload shape.
func acceptanceRollbackOfferIn(recent []AuditEntry) *acceptanceRollbackOffer {
	idx := correlatedAcceptanceTriageIndex(recent)
	if idx < 0 {
		return nil
	}
	triage := recent[idx]
	if acceptancePayloadString(triage.Payload, "disposition") != acceptanceDispositionRollbackOffered {
		return nil
	}
	offer := &acceptanceRollbackOffer{}
	if m, ok := triage.Payload.(map[string]any); ok {
		if body, ok := m[acceptanceRollbackOfferField].(map[string]any); ok {
			offer.DeployStageID, _ = body["deploy_stage_id"].(string)
			offer.DeploymentArtifactID, _ = body["deployment_artifact_id"].(string)
			offer.RollbackHandle, _ = body["rollback_handle"].(string)
		}
	}
	for i := 0; i < idx; i++ {
		if recent[i].Category == auditCategoryDeploymentRollbackInitiated {
			offer.Initiated = true
			break
		}
	}
	return offer
}

// acceptancePayloadString reads a string field from a decoded-JSON audit
// payload. AuditEntry.Payload is `any` (a map[string]any after JSON decode);
// any non-object payload or missing/non-string field yields "" — a malformed
// payload never panics and lands the caller in the defensive arm.
func acceptancePayloadString(payload any, field string) string {
	m, ok := payload.(map[string]any)
	if !ok {
		return ""
	}
	s, _ := m[field].(string)
	return s
}

// externalAPIReasonPhrase is the stable prefix the runner's claudecode
// adapter embeds in a terminal-external-API-error failure reason
// ("terminal external API error <N> (retries exhausted): …"). next_actions
// parses the integer that follows it to name the status code in the retry
// hint. It is a best-effort string contract — no backend Stage-field
// plumbing — mirroring the citedFlakeEvent discipline (see flakeTraceEvents).
// SOURCED FROM the failure-signature registry (#1703), the single backend-side
// declaration of these literals.
const externalAPIReasonPhrase = failuresig.AnchorExternalAPIError

// citedExternalAPIStatus best-effort parses the status code following the
// stable externalAPIReasonPhrase in the stage's failure reason, returning
// (status, true) when a terminal external-API error is cited and (0, false)
// otherwise. Nil-safe and fail-soft: a nil reason, an absent phrase, or a
// non-integer following token all yield (0, false), so a plain category-A
// failure keeps its generic retry hint.
func citedExternalAPIStatus(s *Stage) (int, bool) {
	if s == nil || s.FailureReason == nil {
		return 0, false
	}
	idx := strings.Index(*s.FailureReason, externalAPIReasonPhrase)
	if idx < 0 {
		return 0, false
	}
	rest := (*s.FailureReason)[idx+len(externalAPIReasonPhrase):]
	// Consume the leading run of digits — the status code — stopping at the
	// first non-digit (a space before "(retries exhausted)").
	end := 0
	for end < len(rest) && rest[end] >= '0' && rest[end] <= '9' {
		end++
	}
	if end == 0 {
		return 0, false
	}
	status, err := strconv.Atoi(rest[:end])
	if err != nil {
		return 0, false
	}
	return status, true
}

// quotaUnavailableReasonPhrase is the stable phrase the runner's claudecode
// adapter embeds in a model-quota-exhaustion failure reason ("could not
// obtain model quota (likely a usage/rate cap): …", #2085). next_actions
// substring-matches it to give the operator a quota-aware retry hint (wait
// for the cap to reset rather than burning retry budget). It is a best-effort
// string contract — no backend Stage-field plumbing — mirroring the
// externalAPIReasonPhrase / citedFlakeEvent discipline. The runner and backend
// are separate go.work modules and cannot share the constant, so the runner
// emits this exact prefix and the backend reads it (same #1548 limitation).
// SOURCED FROM the failure-signature registry (#1703), the single backend-side
// declaration of these literals.
const quotaUnavailableReasonPhrase = failuresig.AnchorQuotaUnavailable

// citedQuotaUnavailable reports whether the stage's failure reason cites the
// runner's model-quota-exhaustion phrase. Nil-safe and fail-soft: a nil stage
// or nil reason yields false, so a plain category-A failure keeps its generic
// retry hint.
func citedQuotaUnavailable(s *Stage) bool {
	if s == nil || s.FailureReason == nil {
		return false
	}
	return strings.Contains(*s.FailureReason, quotaUnavailableReasonPhrase)
}

// citedFlakeEvent returns the known flake trace-event name the stage's
// failure reason cites, or "" when none does.
func citedFlakeEvent(s *Stage) string {
	if s.FailureReason == nil {
		return ""
	}
	for _, ev := range flakeTraceEvents {
		if strings.Contains(*s.FailureReason, ev) {
			return ev
		}
	}
	return ""
}

// reviewVerdictSummary renders a short reviewer-verdict suffix for the
// plan-gate approve action, e.g. " — reviews settled: agent approve,
// agent approve_with_concerns(2)". Empty when no verdicts are recorded.
func reviewVerdictSummary(rs *ReviewStatus) string {
	if rs == nil || len(rs.Reviews) == 0 {
		return ""
	}
	parts := make([]string, 0, len(rs.Reviews))
	for _, rev := range rs.Reviews {
		p := rev.ReviewerKind + " " + rev.Verdict
		if n := len(rev.Concerns); n > 0 {
			p += fmt.Sprintf("(%d concern(s))", n)
		}
		parts = append(parts, p)
	}
	return " — reviews settled: " + strings.Join(parts, ", ")
}

// campaignNextActionsFor (E25.8 / #1447) is the campaign arm of the
// next-actions classifier: a pure function mapping a campaign's
// server-computed next_action (computeCampaignNextAction, server/campaigns.go)
// onto a legal MCP operator action. It mirrors EXACTLY the backend's closed
// action set — attention | resume | start_run | attend_human_led | wait |
// complete | closed — so a future backend-added action value lands in the
// labeled campaign_unclassified fallback rather than crashing.
// fishhawk_get_campaign_status embeds the result
// in its output so the operator-agent never reads an unclassified campaign
// state.
//
// Structural invariant (the "never unclassified" done-means): this NEVER
// returns an empty actions list for a non-complete campaign. Only the terminal
// "complete" arm returns nil actions; every other arm — including the
// unknown-action fallback — carries at least one entry, the same structural
// guarantee nextActionsFor upholds for runs.
//
// items is the campaign's item list, used ONLY to resolve the stuck item's run
// id for the operator-gated filing suggestion on the attention/closed arms
// (E32.11 / #1737). Nil/empty is legal and simply yields no filing suggestion.
func campaignNextActionsFor(rollup CampaignRollup, na CampaignNextAction, items []CampaignItem) *NextActions {
	switch na.Action {
	case "attention":
		// A campaign item failed and is GENUINELY STUCK (#1838): its dependencies
		// are unsatisfied or it is human-led, so computeCampaignNextAction left it
		// in the Failed slice rather than diverting it to Restartable (a
		// deps-satisfied, non-human-led failed item surfaces as start_run instead,
		// via fishhawk_start_campaign_item_run). There is no auto-restart forward
		// path here — point at fishhawk_get_run_status on the failed item's run so
		// the operator can resolve it manually. NOTE: a stuck failed item no longer
		// blocks dispatch of still-actionable siblings — start_run/resume outrank
		// this arm, so attention fires only when nothing else is dispatchable.
		attention := &NextActions{
			State: "campaign_attention",
			Actions: []SuggestedAction{{
				Action:       "fishhawk_get_run_status",
				Params:       map[string]string{"issue_ref": na.IssueRef},
				Precondition: "a campaign item failed and cannot be auto-restarted (deps-unsatisfied or human-led — a deps-satisfied failed item is surfaced as start_run instead); resolve the failed run on that item (fishhawk_list_runs / fishhawk_get_run_status) first",
				Consumes:     consumesNone,
				Reason:       "campaign item " + na.IssueRef + " failed and is not auto-restartable — read its run and resolve it manually; still-actionable siblings are surfaced first, so this fires only when no eligible/restartable/paused work remains",
			}},
		}
		foldCampaignProductIssueSuggestion(rollup, na, items, attention)
		return attention
	case "resume":
		// The auto-driver paged a human at a run gate (E25.7) and the campaign
		// (or an item) is paused. Hand it back with fishhawk_resume_campaign
		// once the gate is handled.
		return &NextActions{
			State: "campaign_paused",
			Actions: []SuggestedAction{{
				Action:       "fishhawk_resume_campaign",
				Precondition: "the auto-driver paged a human at a run gate and the campaign (or an item) is paused; handle the gate first",
				Consumes:     consumesNone,
				Reason:       "paused item " + na.IssueRef + " was handed off at a run gate — once you have handled the gate, fishhawk_resume_campaign flips the campaign and every paused item back to running so the driver re-engages",
			}},
		}
	case "start_run":
		// A dispatchable campaign item, surfaced by the server as start_run for
		// BOTH an ELIGIBLE item (deps satisfied, no run yet) and a RESTARTABLE
		// item — a deps-satisfied, non-human-led CANCELLED (#1729) or FAILED
		// (#1838) item the operator can restart. The two need DIFFERENT verbs, so
		// the arm splits on the rollup: a start_run ref outside Eligible and
		// Replanning is restartable, and a restartable item rides the wire slice of
		// its own state (#5267: toCampaignRollupPayload puts a restartable failed
		// item in failed and a restartable cancelled one in cancelled), so an item
		// in rollup.Cancelled OR rollup.Failed is the restart path and one in
		// rollup.Eligible is a fresh start. Checking both slices is also correct
		// against a pre-#5267 server, which folds every restartable item into
		// cancelled.
		//
		// A restartable item MUST use fishhawk_start_campaign_item_run — the ONLY
		// verb that reaches the restart handler (handleStartCampaignItemRun), which
		// resets the item to pending and mints a fresh, re-linked run. The generic
		// fishhawk_start_run never restarts a failed/cancelled item, so the #1838
		// failed-item recovery path depends on the campaign-item verb here. A fresh
		// ELIGIBLE item keeps the established fishhawk_start_run (pinned by
		// campaign_test.go): there is no item to restart, so a plain run on the
		// issue ref advances the campaign.
		//
		// A REPLANNING item (#5379 — its plan was rejected) is in rollup.Replanning
		// and also needs the campaign-item verb: its run is linked and failed, so
		// only the restart handler resets it and mints the replan.
		if slices.Contains(rollup.Replanning, na.IssueRef) {
			return &NextActions{
				State: "campaign_start_run",
				Actions: []SuggestedAction{{
					Action:       "fishhawk_start_campaign_item_run",
					Params:       map[string]string{"issue_ref": na.IssueRef},
					Precondition: "this campaign item is replanning — an approver rejected its plan, and its run_id names the rejected run (rollup replanning); pass the campaign_id and workflow_id fishhawk_start_campaign_item_run requires",
					Consumes:     consumesNewRun,
					Reason:       "replan campaign item " + na.IssueRef + " — fishhawk_start_campaign_item_run resets the replanning item and mints a fresh, re-linked run whose plan prompt carries the rejection reason as prior-rejection feedback; re-scope the issue body first if the rejection asked for it. The generic fishhawk_start_run would neither restart nor link it",
				}},
			}
		}
		if slices.Contains(rollup.Cancelled, na.IssueRef) || slices.Contains(rollup.Failed, na.IssueRef) {
			return &NextActions{
				State: "campaign_start_run",
				Actions: []SuggestedAction{{
					Action:       "fishhawk_start_campaign_item_run",
					Params:       map[string]string{"issue_ref": na.IssueRef},
					Precondition: "this campaign item is a deps-satisfied, non-human-led cancelled/failed item flagged restartable (it rides the wire cancelled or failed slice of its own state); pass the campaign_id and workflow_id fishhawk_start_campaign_item_run requires",
					Consumes:     consumesNewRun,
					Reason:       "restart campaign item " + na.IssueRef + " — fishhawk_start_campaign_item_run resets the deps-satisfied cancelled/failed item and mints a fresh, re-linked run through the restart handler (#1729/#1838) so its dependents no longer stay blocked; the generic fishhawk_start_run would neither restart nor link it",
				}},
			}
		}
		return &NextActions{
			State: "campaign_start_run",
			Actions: []SuggestedAction{{
				Action:       "fishhawk_start_run",
				Params:       map[string]string{"trigger_ref": na.IssueRef},
				Precondition: "this campaign item is eligible — its dependencies are all satisfied and it has no run yet (rollup eligible)",
				Consumes:     consumesNewRun,
				Reason:       "dispatch campaign item " + na.IssueRef + " — start a fresh run on its issue ref to advance the campaign",
			}},
		}
	case "attend_human_led":
		// The only deps-satisfied item(s) remaining are autonomy:low (human-led):
		// the methodology reserves this tier for human leadership, so the operator
		// must pick it up by hand — do NOT mint an agent run. This arm fires only
		// when no autonomous item is eligible (start_run wins otherwise), so
		// surfacing it never stalls DAG-independent autonomous work.
		return &NextActions{
			State: "campaign_attend_human_led",
			Actions: []SuggestedAction{{
				Action:       "fishhawk_get_campaign_status",
				Precondition: "the only deps-satisfied campaign item is autonomy:low (human-led); it is in the rollup's human_led slice, not eligible",
				Consumes:     consumesNone,
				Reason:       "campaign item " + na.IssueRef + " is deps-satisfied but autonomy:low — a human must lead it; do NOT start an agent run. The human_led classification is re-read from the issue's autonomy:* label on every fishhawk_get_campaign_status poll (#2355): to drive this item agent-led instead, relabel the issue (e.g. autonomy:low -> autonomy:medium) and re-poll — it moves into eligible on the next poll. Otherwise handle it out-of-band, then re-poll to advance the campaign",
			}},
		}
	case "wait":
		// Items are running or blocked on a dependency; nothing to dispatch.
		// Re-poll until an item becomes eligible, paused, or failed.
		return &NextActions{
			State: "campaign_wait",
			Actions: []SuggestedAction{{
				Action:       "fishhawk_get_campaign_status",
				Precondition: "always legal (read-only)",
				Consumes:     consumesNone,
				Reason:       "items are running or blocked on a dependency; nothing to dispatch yet — re-poll fishhawk_get_campaign_status until an item becomes eligible, pauses, or fails",
			}},
		}
	case "complete":
		// Every item reached a terminal state: the campaign is done. Terminal —
		// no actions (the block still names the state), mirroring a terminal run.
		return &NextActions{State: "campaign_complete"}
	case "closed":
		// The CAMPAIGN itself went terminal (cancelled/succeeded, or failed with
		// no restartable item) while at least one issue is still unfinished
		// (#2681). No campaign verb applies — a cancelled or succeeded campaign is
		// a verdict, and a failed one with nothing restartable has no forward path
		// inside the campaign — so point the operator at driving the stranded
		// issue STANDALONE. Unlike "complete" this arm carries an action: there IS
		// work left, just not campaign-tracked work.
		params := map[string]string{}
		if na.IssueRef != "" {
			params["trigger_ref"] = na.IssueRef
		}
		reason := "the campaign is closed (terminal) and can start no further item runs"
		if na.IssueRef != "" {
			reason = "campaign item " + na.IssueRef + " is unfinished but the campaign is closed (terminal) and can start no further item runs — drive the issue standalone with fishhawk_start_run; the campaign will NOT track its outcome"
		}
		closed := &NextActions{
			State: "campaign_closed",
			Actions: []SuggestedAction{{
				Action:       "fishhawk_start_run",
				Params:       params,
				Precondition: "the campaign is terminal and can start no further item runs, so fishhawk_start_campaign_item_run would be refused campaign_not_startable; a standalone run on the issue ref is the remaining path",
				Consumes:     consumesNewRun,
				Reason:       reason,
			}},
		}
		foldCampaignProductIssueSuggestion(rollup, na, items, closed)
		return closed
	default:
		return campaignUnclassifiedNextActions(na)
	}
}

// foldCampaignProductIssueSuggestion appends the operator-gated filing
// suggestion (E32.11 / #1737) as the LAST action on the campaign arms whose
// item is genuinely stuck — attention (a failed/cancelled item with no
// auto-restart path) and closed (the campaign went terminal with the item
// unfinished). The suggestion is pre-populated with the STUCK ITEM'S OWN run
// id, so the bundle the report carries is the wedged run's, not the campaign's.
//
// It emits NOTHING when no item matches na.IssueRef or the matched item carries
// no run id: fishhawk_report_product_issue REQUIRES a run, so an action whose
// run_id param is empty would be unusable — worse than no suggestion at all.
// THAT run-id presence check is the control TestCampaignNextActions_NoFilingWithoutRunID
// guards; delete it and the test goes red on an empty run_id param.
func foldCampaignProductIssueSuggestion(rollup CampaignRollup, na CampaignNextAction, items []CampaignItem, out *NextActions) {
	if out == nil || na.IssueRef == "" {
		return
	}
	var item *CampaignItem
	for i := range items {
		if items[i].IssueRef == na.IssueRef {
			item = &items[i]
			break
		}
	}
	if item == nil || item.RunID == "" {
		return
	}
	out.Actions = append(out.Actions, productIssueAction(item.RunID, fmt.Sprintf(
		"campaign item %s is %s with no forward path inside the campaign, and %d dependent item(s) stay blocked behind it",
		na.IssueRef, item.State, len(rollup.Blocked))))
}

// campaignUnclassifiedNextActions is the labeled fallback for any campaign
// next_action value the arm above does not recognize (a future backend-added
// action): re-poll (always legal) plus a pointer to file a product issue naming
// the action so the classifier gains an arm. It ALWAYS returns a non-empty
// actions list — the campaign analogue of unclassifiedNextActions, upholding
// the "never unclassified" invariant for a non-complete campaign.
func campaignUnclassifiedNextActions(na CampaignNextAction) *NextActions {
	desc := fmt.Sprintf("campaign next_action %q", na.Action)
	return &NextActions{
		State: "campaign_unclassified",
		Actions: []SuggestedAction{
			{
				Action:       "fishhawk_get_campaign_status",
				Precondition: "always legal (read-only)",
				Consumes:     consumesNone,
				Reason:       desc + " did not match the campaign next-actions classifier — re-poll while the campaign settles",
			},
			// Same one-verb consolidation as the run-level fallback
			// (E32.11 / #1737). No run id is resolvable from a bare
			// CampaignNextAction, so run_id carries the FIELD-PATH POINTER
			// telling the caller where to read one — the arm is the
			// classifier's own defect and must keep offering a filing move,
			// so dropping it (the empty-run-id rule the attention/closed arms
			// follow) would regress the surface.
			productIssueAction("campaign.items[].run_id",
				"the campaign classifier has no arm for "+desc+", so the classifier itself is the defect — file a Fishhawk issue naming the action so it gains one"),
		},
	}
}

// --- E64.62 / #3202: conflict-resolution pass advisory ---

const (
	// auditCategoryConflictResolutionTriggered / _Failed / _Pushed MUST match
	// backend/internal/server.CategoryStageConflictResolutionTriggered,
	// CategoryStageConflictResolutionFailed and
	// CategoryConflictResolutionPushed. They are duplicated rather than
	// imported because mcpserver reads them off the WIRE (the audit slice this
	// surface already fetched), not out of the server package.
	auditCategoryConflictResolutionTriggered = "stage_conflict_resolution_triggered"
	auditCategoryConflictResolutionFailed    = "stage_conflict_resolution_failed"
	auditCategoryConflictResolutionPushed    = "conflict_resolution_pushed"
)

// conflictResolutionSignal is what the recent-audit slice says about a run's
// bounded conflict-resolution pass (#3202). Exactly one of Triggered / Failed /
// Succeeded is true when Present.
type conflictResolutionSignal struct {
	Present   bool
	Triggered bool
	Failed    bool
	Succeeded bool
	StageID   string
	Reason    string
}

// conflictResolutionSignalIn reads the newest conflict-resolution entry out of
// the recent-audit slice and classifies it.
//
// Selection is by SEQUENCE, newest wins, across ALL THREE categories together —
// deliberately not "is there a trigger" then "is there a failure", because the
// categories interleave on one stage and their ORDER is the whole signal: a
// SETTLEMENT newer than the trigger means the pass ran and is over — refused
// (stage_conflict_resolution_failed) or succeeded (conflict_resolution_pushed),
// budget spent either way — while a trigger newer than every settlement means a
// pass is live. Reading only the failure category (#3202 round-3) left a
// SUCCEEDED pass classified as permanently pending, sending the operator to
// wait on a stage that had already gone terminal. That is the same consumption
// rule the server's resolveConflictResolutionTrigger applies, so the two cannot
// disagree about whether a pass is outstanding.
//
// FAILS OPEN to a zero signal on every uncertainty — an empty or un-fetched
// slice, an entry aged out of the window, a payload that is not a JSON object.
// A false advisory naming a pass that is not there would send the operator to
// wait on a stage nothing is going to dispatch, which is worse than silence.
func conflictResolutionSignalIn(recent []AuditEntry) conflictResolutionSignal {
	var newest *AuditEntry
	for i := range recent {
		c := recent[i].Category
		if c != auditCategoryConflictResolutionTriggered && c != auditCategoryConflictResolutionFailed &&
			c != auditCategoryConflictResolutionPushed {
			continue
		}
		if newest == nil || recent[i].Sequence > newest.Sequence {
			newest = &recent[i]
		}
	}
	if newest == nil {
		return conflictResolutionSignal{}
	}
	if started, _ := newest.Payload.(map[string]any); started["not_started"] == true {
		return conflictResolutionSignal{} // the pass never ran and its budget was given back
	}
	sig := conflictResolutionSignal{
		Present:   true,
		Triggered: newest.Category == auditCategoryConflictResolutionTriggered,
		Failed:    newest.Category == auditCategoryConflictResolutionFailed,
		Succeeded: newest.Category == auditCategoryConflictResolutionPushed,
		Reason:    acceptancePayloadString(newest.Payload, "reason"),
	}
	if newest.StageID != nil {
		sig.StageID = *newest.StageID
	}
	return sig
}

// foldConflictResolutionAdvisory names a bounded conflict-resolution pass on
// the next_actions block (E64.62 / #3202).
//
// The gap it closes: fishhawk_rebase_run_branch's conflict arm no longer
// refuses — it returns 202 having re-opened the implement stage for a pass, or
// (once the ceiling-of-one is spent) the fail-closed 422. Neither fact is
// visible in the run's stage states: a re-opened implement stage looks like any
// other pending implement stage, and a spent budget looks like nothing at all.
// So an operator reading next_actions after a triggered pass would see a
// generic implement arm with no hint that a rebase is waiting on it, and after
// a REFUSED pass would see no hint that re-invoking the rebase verb will now
// fail closed.
//
// DISPLAY-ONLY and ADDITIVE, in the foldAcceptanceRedispatchAdvisory idiom. It
// never removes an action and never gates anything:
//
//   - a LIVE trigger (the newest conflict-resolution entry is the trigger):
//     APPENDS a wait-shaped fishhawk_await_stage on the re-opened stage and
//     relabels the state conflict_resolution_pass_pending. A wait, not a
//     dispatch: on the local loop the operator dispatches the stage through the
//     ordinary implement arm the block already carries, and naming a second
//     dispatch verb here would invite a double dispatch.
//   - a SUCCEEDED pass (the newest entry is conflict_resolution_pushed):
//     APPENDS a fishhawk_rebase_run_branch action and relabels the state
//     conflict_resolution_pass_succeeded. The pass is SETTLED, not pending —
//     without this arm the advisory kept naming a completed pass as pending and
//     pointed the operator at a wait on a stage that had already gone terminal.
//   - a FAILED pass (the newest entry is the failure): APPENDS a
//     fishhawk_rebase_run_branch action whose reason names the refusal and the
//     resolve-push-vouch fallback, and relabels the state
//     conflict_resolution_pass_failed. The verb is still legal to attempt — the
//     server is the authority — and invoking it is precisely how the operator
//     SEES the budget-spent 422 naming the reason.
//
// A no-op leaving na deep-equal to its unfolded value when na is nil, when run
// is nil, or when the recent slice carries no conflict-resolution entry at all
// — which is what keeps every ordinary run byte-identical.
//
// The relabel goes through relabelConflictResolutionState, which keeps the
// ci_cancelled state FINAL (#4706): the action is still appended, but the
// state is not overwritten, so a conflict signal can never hide the
// cancellation park. Every other state relabels exactly as before.
func foldConflictResolutionAdvisory(run *Run, recent []AuditEntry, na *NextActions) {
	if run == nil || na == nil {
		return
	}
	sig := conflictResolutionSignalIn(recent)
	if !sig.Present {
		return
	}
	if sig.Triggered {
		relabelConflictResolutionState(na, "conflict_resolution_pass_pending")
		reason := "fishhawk_rebase_run_branch found the run branch CONFLICTS with its advanced base and authorized a bounded conflict-resolution pass (ceiling 1) instead of refusing; NOTHING was written to the branch. Await the re-opened implement stage, then re-invoke fishhawk_rebase_run_branch — on success the behind-probe short-circuits and the fishhawk_audit_complete check is re-posted at the resulting head."
		params := map[string]string{"run_id": run.ID}
		if sig.StageID != "" {
			params["stage_id"] = sig.StageID
		}
		na.Actions = append(na.Actions, SuggestedAction{
			Action:       "fishhawk_await_stage",
			Params:       params,
			Precondition: "a conflict-resolution pass is authorized and its implement stage is re-opened, so there is a settle to wait on",
			Consumes:     consumesNone,
			Reason:       reason,
		})
		return
	}
	if sig.Succeeded {
		relabelConflictResolutionState(na, "conflict_resolution_pass_succeeded")
		na.Actions = append(na.Actions, SuggestedAction{
			Action:       "fishhawk_rebase_run_branch",
			Params:       map[string]string{"run_id": run.ID, "confirm": "true"},
			Precondition: "the conflict-resolution pass SETTLED with its merge commit pushed to the PR branch, so the rebase can now complete",
			Consumes:     consumesNone,
			Reason:       "the bounded conflict-resolution pass SUCCEEDED: its single merge commit is committed and pushed to the existing PR branch, the review gate was re-parked so the merge commit is reviewed, and its ceiling-of-one budget is now SPENT. The pass is SETTLED, not pending — re-invoke fishhawk_rebase_run_branch to let the behind-probe short-circuit and re-post the fishhawk_audit_complete check at the resulting head.",
		})
		return
	}
	relabelConflictResolutionState(na, "conflict_resolution_pass_failed")
	reason := "the bounded conflict-resolution pass was REFUSED and the run was restored to its pre-pass review gate; its ceiling-of-one budget is now SPENT, so re-invoking fishhawk_rebase_run_branch on the same conflict fails closed (422 rebase_conflict) naming the refusal and the fallback: resolve in a worktree, push, then fishhawk_vouch_commit."
	if sig.Reason != "" {
		reason = "refusal reason: " + sig.Reason + ". " + reason
	}
	na.Actions = append(na.Actions, SuggestedAction{
		Action:       "fishhawk_rebase_run_branch",
		Params:       map[string]string{"run_id": run.ID, "confirm": "true"},
		Precondition: "the conflict-resolution budget is spent, so this call reports the fail-closed refusal rather than advancing the branch",
		Consumes:     consumesNone,
		Reason:       reason,
	})
}

// relabelConflictResolutionState sets the conflict-resolution state label on
// na unless na is the ci_cancelled arm (#4706), whose state stays FINAL so a
// conflict signal never hides the cancellation park; the fold's action is
// appended either way. Every other state relabels exactly as before.
func relabelConflictResolutionState(na *NextActions, state string) {
	if na.State != stateCICancelled {
		na.State = state
	}
}

// --- #5215: checkpoint-ref, binding-assertion and fan-in verify advisories ---

// checkpointRefNamespace mirrors the runner's checkpointRefPrefix
// (runner/cmd/fishhawk-runner/childpushresume.go). KEEP IN SYNC: the runner
// and this package are separate modules, so
// testdata/wire/implement_failure_reason_clauses.json pins both sides.
const checkpointRefNamespace = "refs/fishhawk/checkpoints/"

// checkpointRefPattern is the whole-token grammar a checkpoint ref must match:
// the namespace, then slash-separated segments of ref-safe characters that each
// start with a letter or digit (so no segment leads with '-' or '.').
var checkpointRefPattern = regexp.MustCompile(`^refs/fishhawk/checkpoints/[A-Za-z0-9][A-Za-z0-9._-]*(/[A-Za-z0-9][A-Za-z0-9._-]*)*$`)

// checkpointRefSuffixPattern is the set of COMPLETE leaf suffixes the runner
// appends to refs/fishhawk/checkpoints/<run>/<stage>: none (the held
// gate-verified pin), -stash, -verify, -timeout-<n> (an agent timeout kill),
// -killed-<n> (a loop, budget or cancellation kill) and -fixup-<12 hex> (a
// stranded fix-up commit). A token cut short by truncation does not match, so
// it is never returned.
var checkpointRefSuffixPattern = regexp.MustCompile(`^(-stash|-verify|-timeout-[1-9][0-9]*|-killed-[1-9][0-9]*|-fixup-[0-9a-f]{12})?$`)

// checkpointTruncatedToken / checkpointTruncatedBytesToken are the inner
// fields of the runner's upload.TruncateReason elision marker
// "\n… [truncated N bytes] …\n". KEEP IN SYNC with runner/internal/upload.
const (
	checkpointElisionToken        = "…"
	checkpointTruncatedToken      = "[truncated"
	checkpointTruncatedBytesToken = "bytes]"
)

// checkpointRefIn returns the checkpoint ref a failure reason names for THIS
// run's and stage's failed attempt, or "" (#5215 rule 1, R5). The reason is
// untrusted display text, so a token is accepted only when it
//
//   - is not adjacent to a TruncateReason elision marker (it may be cut);
//   - after trimming surrounding punctuation, fully matches checkpointRefPattern;
//   - contains no "..", and no segment ends in "." or ".lock";
//   - starts with refs/fishhawk/checkpoints/<runID>/<stageID>; and
//   - ends, after that base, in a complete known suffix shape.
//
// The LAST accepted token wins: the runner appends its pin clause last and
// TruncateReason keeps the tail. A ref for another run or stage is never
// returned.
func checkpointRefIn(reason *string, runID, stageID string) string {
	if reason == nil || *reason == "" || runID == "" || stageID == "" {
		return ""
	}
	base := checkpointRefNamespace + runID + "/" + stageID
	fields := strings.Fields(*reason)
	adjacent := map[int]bool{}
	for i := 0; i+4 < len(fields); i++ {
		if fields[i] == checkpointElisionToken && fields[i+1] == checkpointTruncatedToken &&
			fields[i+3] == checkpointTruncatedBytesToken && fields[i+4] == checkpointElisionToken {
			adjacent[i-1] = true
			adjacent[i+5] = true
		}
	}
	found := ""
	for i, f := range fields {
		if adjacent[i] {
			continue
		}
		tok := strings.TrimRight(strings.TrimLeft(f, "(`'\""), ";,.)`'\"")
		if !checkpointRefPattern.MatchString(tok) {
			continue
		}
		if strings.Contains(tok, "..") || checkpointRefBadSegment(tok) {
			continue
		}
		if !strings.HasPrefix(tok, base) {
			continue
		}
		if !checkpointRefSuffixPattern.MatchString(tok[len(base):]) {
			continue
		}
		found = tok
	}
	return found
}

// checkpointRefBadSegment reports whether any slash-separated segment of ref
// ends in "." or ".lock", which git refuses as a ref name.
func checkpointRefBadSegment(ref string) bool {
	for _, seg := range strings.Split(ref, "/") {
		if strings.HasSuffix(seg, ".") || strings.HasSuffix(seg, ".lock") {
			return true
		}
	}
	return false
}

// inspectCheckpointRefPrecondition / inspectCheckpointRefReason are CONSTANT:
// the ref travels only in params.ref, and no reason text is interpolated.
const (
	inspectCheckpointRefPrecondition = "the failed implement stage's failure reason names a checkpoint ref the runner pinned for this run's and stage's failed attempt (params.ref); it lives in the runner host's local repository, and a hosted CI job does not keep it"
	inspectCheckpointRefReason       = "inspect the pinned commit with git show on params.ref before retrying, resuming or restarting. A pin alone is for inspection, even after verification. A fishhawk_retry_stage retry can resume the work only if the backend recorded a matching resume checkpoint. Without one, an ordinary implement retry runs the agent and gate again from the branch. Apply or cherry-pick uncommitted agent work pinned after a kill, a stash pin or a stranded fix-up commit to recover it"
)

// assertionCompoundFragment is the fragment of the runner's compound
// missing-scope-plus-assertion abort (runner main.go openPRAndShipArtifact).
// KEEP IN SYNC: testdata/wire/implement_failure_reason_clauses.json pins it
// against the real emitter. The sole-assertion sentinel deliberately does not
// contain it.
const assertionCompoundFragment = "unsatisfied binding assertion(s)"

// bindingAssertionResumeTail is the shared reconciling wording for a
// binding-assertion recovery (#5215 rule 11).
const bindingAssertionResumeTail = "fishhawk_resume_run mints a recovery run that inherits the same binding_assertions and re-checks them on its committed tree, so it parks again or fails unless the resume reason reconciles each unsatisfied assertion with the plan and the approval conditions (the reason is injected into the recovery agent's binding conditions). An assertion that cannot be satisfied needs a replan and re-approval with corrected binding_assertions: restart with fishhawk_start_run, or fishhawk_start_campaign_item_run for a campaign item"

// bindingAssertionParkSentence is appended to the decide action's reason on an
// assertion park.
const bindingAssertionParkSentence = "This park is an unsatisfied binding assertion: exempt only when the assertion is wrong for a tree that meets the plan's done-means; amend when satisfying it needs a path outside scope. A fail followed by " + bindingAssertionResumeTail

// bindingAssertionResumeReasonPlaceholder is the params.reason placeholder on
// the resume action of a failed assertion park.
const bindingAssertionResumeReasonPlaceholder = "<reconcile each unsatisfied binding assertion (scope_completeness_failed.unsatisfied_assertions) with the plan and the approval conditions>"

const (
	// auditCategoryScopeCompleteness* MUST match
	// backend/internal/server.CategoryScopeCompletenessParked / _Failed /
	// _Exempted / _Amended (server/scope_completeness.go). Duplicated, not
	// imported: mcpserver reads them off the wire.
	auditCategoryScopeCompletenessParked   = "scope_completeness_parked"
	auditCategoryScopeCompletenessFailed   = "scope_completeness_failed"
	auditCategoryScopeCompletenessExempted = "scope_completeness_exempted"
	auditCategoryScopeCompletenessAmended  = "scope_completeness_amended"
)

// scopeCompletenessSignal is the newest scope-completeness row of the CURRENT
// attempt of one stage.
type scopeCompletenessSignal struct {
	Category      string
	HasAssertions bool
}

// scopeCompletenessSignalIn returns the newest scope_completeness_parked /
// _failed / _exempted / _amended row for stageID (newest by Sequence across all
// four) and whether its unsatisfied_assertions is a non-empty array. Only the
// CURRENT attempt counts: a row at or below the stage's latest re-open
// (stage_retried, stage_override_retried or stage_fixup_triggered) belongs to
// an earlier attempt and is ignored, so it can never relabel a later,
// unrelated failure. Fails open to a zero signal on an empty window, a row with
// no stage id, or an undecodable payload.
func scopeCompletenessSignalIn(recent []AuditEntry, stageID string) scopeCompletenessSignal {
	var newest *AuditEntry
	var reopen int64
	for i := range recent {
		e := &recent[i]
		if e.StageID == nil || *e.StageID != stageID {
			continue
		}
		switch e.Category {
		case categoryStageRetried, categoryStageOverrideRetried, categoryStageFixupTriggered:
			if e.Sequence > reopen {
				reopen = e.Sequence
			}
		case auditCategoryScopeCompletenessParked, auditCategoryScopeCompletenessFailed,
			auditCategoryScopeCompletenessExempted, auditCategoryScopeCompletenessAmended:
			if newest == nil || e.Sequence > newest.Sequence {
				newest = e
			}
		}
	}
	if newest == nil || newest.Sequence <= reopen {
		return scopeCompletenessSignal{}
	}
	var p struct {
		UnsatisfiedAssertions []json.RawMessage `json:"unsatisfied_assertions"`
	}
	if !decodeAuditPayloadInto(newest.Payload, &p) {
		return scopeCompletenessSignal{}
	}
	return scopeCompletenessSignal{Category: newest.Category, HasAssertions: len(p.UnsatisfiedAssertions) > 0}
}

// foldBindingAssertionRecoveryAdvisory names binding-assertion recovery off the
// STRUCTURED scope-completeness rows, never failure text (#5215 rule 11, R1).
// Display-only: it never removes an action or relabels a state.
//
//   - implement_awaiting_scope_decision with a parked row carrying assertions:
//     APPENDS bindingAssertionParkSentence to the decide action's reason.
//   - implement_failed_category_b whose action is fishhawk_resume_run, with a
//     failed row carrying assertions: sets params.reason to a placeholder and
//     replaces that action's reason with the reconciling wording.
//
// Every other state, an aged-out window, or a row from an earlier attempt
// leaves na deep-equal.
func foldBindingAssertionRecoveryAdvisory(run *Run, stages []Stage, recent []AuditEntry, na *NextActions) {
	if run == nil || na == nil {
		return
	}
	impl := newestStageByType(stages, "implement")
	if impl == nil {
		return
	}
	sig := scopeCompletenessSignalIn(recent, impl.ID)
	if !sig.HasAssertions {
		return
	}
	switch {
	case na.State == "implement_awaiting_scope_decision" && sig.Category == auditCategoryScopeCompletenessParked:
		for i := range na.Actions {
			if na.Actions[i].Action == "fishhawk_decide_scope_completeness" {
				na.Actions[i].Reason += ". " + bindingAssertionParkSentence
			}
		}
	case na.State == "implement_failed_category_b" && sig.Category == auditCategoryScopeCompletenessFailed:
		for i := range na.Actions {
			a := &na.Actions[i]
			if a.Action != "fishhawk_resume_run" {
				continue
			}
			params := make(map[string]string, len(a.Params)+1)
			for k, v := range a.Params {
				params[k] = v
			}
			params["reason"] = bindingAssertionResumeReasonPlaceholder
			a.Params = params
			a.Reason = "an unsatisfied binding assertion failed this stage category B at the scope-completeness decision. " + bindingAssertionResumeTail
		}
	}
}

// categoryMergeCandidateVerified mirrors backend
// server.CategoryMergeCandidateVerified (server/merge_candidate_verify.go).
// KEEP IN SYNC: it settles a stage_merge_candidate_verify_triggered pass.
const categoryMergeCandidateVerified = "merge_candidate_verified"

// mergeCandidateCauseFanIn mirrors server mergeCandidateCauseFanIn.
const mergeCandidateCauseFanIn = "fan_in"

// foldFanInVerifyPassAdvisory refines first-round remedies after #5298
// shape replacement on get_run_status, or directly after the other snapshot
// folds on run_stage. It also appends a local wait for active fan-in work
// (#5215). Both paths use only the supplied snapshot.
func foldFanInVerifyPassAdvisory(run *Run, stages []Stage, recent []AuditEntry, na *NextActions) {
	if run == nil || na == nil || runStateIsTerminal(run.State) {
		return
	}
	if na.State == "implement_review_not_started" {
		foldFirstFanInRecovery(run, stages, recent, na)
		return
	}
	if run.RunnerKind == "github_actions" || run.RunnerKind == "gitlab_ci" {
		return
	}
	impl := newestStageByType(stages, "implement")
	if impl == nil || (impl.State != "pending" && impl.State != "awaiting_host_dispatch") {
		return
	}
	var trigger *AuditEntry
	var verified int64
	for i := range recent {
		e := &recent[i]
		if e.StageID == nil || *e.StageID != impl.ID {
			continue
		}
		switch e.Category {
		case categoryStageMergeCandidateVerifyTriggered:
			if trigger == nil || e.Sequence > trigger.Sequence {
				trigger = e
			}
		case categoryMergeCandidateVerified:
			if e.Sequence > verified {
				verified = e.Sequence
			}
		}
	}
	if trigger == nil || verified > trigger.Sequence {
		return
	}
	if acceptancePayloadString(trigger.Payload, "cause") != mergeCandidateCauseFanIn {
		return
	}
	na.Actions = append(na.Actions, SuggestedAction{
		Action:       "fishhawk_await_stage",
		Params:       map[string]string{"run_id": run.ID, "stage_id": impl.ID},
		Precondition: "the decomposed parent's implement stage was re-opened for the fan-in verify-only pass and has not settled",
		Consumes:     consumesNone,
		Reason:       "this is the decomposed parent's fan-in verify-only pass on the consolidated head (the declared verify command, no agent), including a confirmed infrastructure retry. On a local runner nothing dispatches it: dispatch it first with the fishhawk_dispatch_stage action this block already carries (or let fishhawk_drive_run dispatch it), then await it. The consolidated review and acceptance stay held until it settles; a failed pass means the verify command is red on the integrated tree, so read fishhawk_get_gate_view",
	})
}

// The recent window can be in either order. A missing verdict proves
// nothing. Even an explicit not_executed is obsolete after a head write or
// another trigger. A complete window back to decomposition is also needed
// to prove an unused repair pass (review_action_hint is nil before review).
type firstFanInEvidence struct {
	verdict             *AuditEntry
	decomposed, changed int64
	started, repair     bool
}

func firstFanInEvidenceFor(recent []AuditEntry, stageID string) firstFanInEvidence {
	var e firstFanInEvidence
	for i := range recent {
		row := &recent[i]
		switch row.Category {
		case "plan_decomposed":
			e.decomposed = row.Sequence
		case "implement_review_started":
			e.started = true
		case categoryStageFixupTriggered:
			if row.StageID == nil || *row.StageID == stageID {
				e.repair = true
				e.changed = max(e.changed, row.Sequence)
			}
		case acceptancePreviewBranchRebased:
			payload, _ := row.Payload.(map[string]any)
			if payload["already_up_to_date"] != true {
				e.changed = max(e.changed, row.Sequence)
			}
		case acceptancePreviewIntegrationCategory, acceptancePreviewBranchReset, "operator_commit_vouched":
			e.changed = max(e.changed, row.Sequence)
		case categoryStageMergeCandidateVerifyTriggered, categoryMergeCandidateVerified:
			if acceptancePayloadString(row.Payload, "candidate_id") != "" || acceptancePayloadString(row.Payload, "diff_base_sha") != "" || acceptancePayloadString(row.Payload, "cause") == "train_candidate" {
				continue
			}
			if row.Category == categoryStageMergeCandidateVerifyTriggered || row.StageID == nil || *row.StageID != stageID {
				e.changed = max(e.changed, row.Sequence)
			} else if e.verdict == nil || row.Sequence > e.verdict.Sequence {
				e.verdict = row
			}
		default:
			if acceptancePreviewLedgerCategories[row.Category] {
				e.changed = max(e.changed, row.Sequence)
			}
		}
	}
	return e
}

// Recent rows are the newest N for this run. Audit sequences are global,
// so sequence gaps do not indicate missing rows for this run.
func (e firstFanInEvidence) unusedRepair() bool {
	return !e.repair && e.decomposed > 0 && e.decomposed < e.verdict.Sequence
}

func foldFirstFanInRecovery(run *Run, stages []Stage, recent []AuditEntry, na *NextActions) {
	impl := stageByType(stages, "implement")
	if !implementReviewExpected(impl) || impl.State != "succeeded" || run.DecomposedFrom != nil {
		return
	}
	e := firstFanInEvidenceFor(recent, impl.ID)
	st := run.MergeCandidateStaleness
	rr := run.MergeCandidateRerun
	if e.started || (rr != nil && rr.QueuedFixupSequence > 0) {
		return
	}
	if st == nil && e.decomposed == 0 {
		return // ordinary #5298 guidance
	}

	// A missing compare or verdict does not disprove the generic advisory
	// route. Replace it only with a concrete remedy or a known refusal.
	var remedies NextActions
	blocked := run.AllStop != nil || run.AllStopUnavailable || run.PullRequestURL == nil || *run.PullRequestURL == "" ||
		(run.Forge != "" && run.Forge != "github")
	if !blocked && impl.ID != "" && st != nil && st.HeadSHA != "" {
		firstFanInRemedies(run, stages, impl, e, &remedies)
	}
	gating := slices.ContainsFunc(run.ReviewAuthority, func(a RunReviewAuthority) bool {
		return a.StageType == "implement" && a.Authority == "gating"
	})
	failed := e.verdict != nil && e.verdict.Sequence > e.changed && st != nil &&
		acceptancePayloadString(e.verdict.Payload, "head_sha") == st.HeadSHA && acceptancePayloadString(e.verdict.Payload, "result") == "failed"
	// Only conflicting evidence invalidates the server's flagged retry.
	// A missing verdict or an unavailable compare alone proves nothing.
	v := e.verdict
	invalidRetry := rr != nil && (rr.HeadSHA == "" || rr.FailedSequence <= e.changed ||
		(st != nil && st.HeadSHA != "" && rr.HeadSHA != st.HeadSHA) ||
		(v != nil && (v.Sequence != rr.FailedSequence || acceptancePayloadString(v.Payload, "result") != "failed" ||
			acceptancePayloadString(v.Payload, "head_sha") != rr.HeadSHA || acceptancePayloadString(v.Payload, "cause") != rr.Cause)))
	replace := blocked || len(remedies.Actions) > 0
	na.Actions = slices.DeleteFunc(na.Actions, func(a SuggestedAction) bool {
		switch a.Action {
		case "fishhawk_rerun_review":
			return replace || gating || failed
		case "fishhawk_rebase_run_branch":
			return replace || (a.Params["rerun_failed_verify"] == "true" && invalidRetry)
		case "fishhawk_fixup_stage", "fishhawk_dispatch_stage":
			return replace
		}
		return false
	})
	na.Actions = append(na.Actions, remedies.Actions...)
	if rr != nil && rr.Cause == mergeCandidateCauseFanIn && e.decomposed == 0 && !e.repair {
		for i := range na.Actions {
			if na.Actions[i].Params["rerun_failed_verify"] == "true" {
				na.Actions[i].Reason += " To check for an unused repair, re-read fishhawk_get_run_status with a larger audit_limit to include plan_decomposed."
			}
		}
	}
}

func firstFanInRemedies(run *Run, stages []Stage, impl *Stage, e firstFanInEvidence, na *NextActions) {
	st, rr := run.MergeCandidateStaleness, run.MergeCandidateRerun
	var layout []*runpkg.Stage
	for _, stage := range stages {
		if stage.RunID != run.ID {
			return
		}
		layout = append(layout, &runpkg.Stage{
			Sequence: stage.Sequence, Type: runpkg.StageType(stage.Type),
			State: runpkg.StageState(stage.State), ExecutorKind: runpkg.ExecutorKind(stage.Executor.Kind),
		})
	}
	if parent, _ := runpkg.FirstFanInStages(layout); parent == nil {
		return
	}
	if st.State == "stale" {
		foldMergeCandidateStaleness(run, na)
		return
	}
	v := e.verdict
	// The server checks the full chain. A failure older than the window
	// still supports the flagged retry, but cannot prove a repair budget.
	if st.State == "fresh" && v == nil && rr != nil && rr.HeadSHA == st.HeadSHA && rr.FailedSequence > e.changed {
		foldMergeCandidateRerunAlternative(run, na)
		return
	}
	if st.State != "fresh" || v == nil || v.Sequence <= e.changed || acceptancePayloadString(v.Payload, "head_sha") != st.HeadSHA {
		return
	}
	result := acceptancePayloadString(v.Payload, "result")
	cause := acceptancePayloadString(v.Payload, "cause")
	if result == "failed" {
		if rr == nil || rr.HeadSHA != st.HeadSHA || rr.FailedSequence != v.Sequence || rr.Cause != cause || cause == "" {
			return
		}
		foldMergeCandidateRerunAlternative(run, na)
		if cause == mergeCandidateCauseFanIn && e.unusedRepair() {
			na.Actions = append(na.Actions, SuggestedAction{
				Action: "fishhawk_fixup_stage", Params: map[string]string{"stage_id": impl.ID, "operator_concern": "<describe the required change>"},
				Precondition: "A non-agent operator credential is required. Confirm a real fan_in failure at " + st.HeadSHA + " and remaining repair budget. Do not delegate.",
				Consumes:     consumesFixupBudget, Reason: "Route the operator's own repair instruction on the consolidated branch, even with zero review concerns. Never copy verify output as instructions.",
			})
		}
		return
	}
	if rr != nil || (result != "not_executed" && result != "passed") {
		return
	}
	reason := "Request verification of the unverified consolidated head. Await the pass if one starts."
	if result == "passed" {
		reason = "Verification passed. Request the first review via Advance or await the next Advance."
	}
	na.Actions = append(na.Actions, SuggestedAction{
		Action: "fishhawk_rebase_run_branch", Params: map[string]string{"run_id": run.ID, "confirm": "true"},
		Precondition: "The operator confirms the consolidated head " + st.HeadSHA + " still awaits its first round.",
		Consumes:     consumesNone, Reason: reason,
	})
	for _, auth := range run.ReviewAuthority {
		if auth.StageType == "implement" && auth.Authority == "advisory" {
			na.Actions = append(na.Actions, SuggestedAction{
				Action: "fishhawk_rerun_review", Params: map[string]string{"run_id": run.ID},
				Precondition: "A non-agent operator requests the first advisory round with a working reviewer backend.",
				Consumes:     consumesNone, Reason: "Request the consolidated review. A 502 fanin_verify_held with in_flight means await the verify pass. No round started.",
			})
			break
		}
	}
}
