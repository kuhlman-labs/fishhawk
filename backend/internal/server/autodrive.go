package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/approval"
	"github.com/kuhlman-labs/fishhawk/backend/internal/artifact"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/concern"
	"github.com/kuhlman-labs/fishhawk/backend/internal/crewmessage"
	"github.com/kuhlman-labs/fishhawk/backend/internal/delegation"
	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
	"github.com/kuhlman-labs/fishhawk/backend/internal/mergequeue"
	"github.com/kuhlman-labs/fishhawk/backend/internal/operatorrole"
	"github.com/kuhlman-labs/fishhawk/backend/internal/plan"
	"github.com/kuhlman-labs/fishhawk/backend/internal/planreview"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/spec"
)

// CategoryCampaignGatePaged is the audit-log category the campaign
// auto-driver writes when it REFUSES a gate because a must_page_human
// condition is active (E25.6 / ADR-047). The actor takes NO action and
// emits this run-chained hand-off entry so the E25.7 pause/page consumer
// can route the gate to a human. It is a documented issue-comment /
// hand-off surface (docs/issue-comment-surfaces.md) — the actor's only
// output on a must_page_human gate.
const CategoryCampaignGatePaged = "campaign_gate_paged"

// requirementConcernCategory is the open-concern category the auto-driver
// reads as a requirement_arbitration must_page_human signal: a
// reviewer-flagged requirement-level disagreement is a human judgment,
// not an agent-routable fix-up, so the actor refuses to auto-route it and
// pages. v0 grounding for the requirement_arbitration page event, whose
// richer detection lands with E25.7's pause/page state machine.
const requirementConcernCategory = "requirement"

// GitHubMerger is the merge seam the campaign auto-driver dispatches a
// delegated may_merge gate through (E25.6 / ADR-047). The concrete — a
// GitHub App-installation merge client — is constructed and bound in
// serve.go (E25.6 slice 3); the actor receives it as a parameter so a
// nil merger fails the merge gate CLOSED to observe-only rather than
// requiring the merger on the Server struct. MergePullRequest merges the
// run's pull request on GitHub; the existing webhook /
// resolveReviewStageOnMerge path then settles the review stage.
//
// expectedHeadSHA (#4641, ADR-112 residual H3) is the head the merge-candidate
// gate admitted, which the ADR-112 fold judged and the D1 claim records. A
// non-empty value PINS the merge: on GitHub it is a readiness check, then ONE
// synchronous REST merge carrying `sha`, and NEVER an auto-merge (#4676), so a
// push landing after the gate is refused by the forge rather than merged
// unapproved, and nothing stays armed across a later push. A pull request
// GitHub does not report merge-ready is refused with a
// *forge.NotMergeReadyError before any PUT.
// A head mismatch surfaces as forge.ErrMergeConflict (with a
// *githubclient.HeadMismatchError naming its basis); the classifier releases
// the claim. An EMPTY value means no head was evaluated (an ungated D7 admit,
// a merged-PR admit) and keeps the unpinned ladder.
type GitHubMerger interface {
	MergePullRequest(ctx context.Context, runRow *run.Run, expectedHeadSHA string) error
}

// AutoDriveOutcome reports what AutoDriveRunGate did at a run gate so the
// campaign driver (E25.6 slice 3) can record the campaign-level marker.
// A non-observe-only outcome is exactly one of three kinds: Acted (a
// delegated gate action was dispatched), Paged (a must_page_human
// condition was refused), or DecisionRequired (a well-defined but
// non-auto-routable gate state the driver must STOP on and hand to the
// operator). Observe-only is all four booleans false.
type AutoDriveOutcome struct {
	// Acted is true when the actor dispatched a delegated gate action;
	// Action then names the delegation verb taken (delegation.Action*).
	Acted  bool
	Action string
	// Paged is true when the actor refused a must_page_human condition;
	// PageEvent names the page event and a campaign_gate_paged entry was
	// emitted. No gate action was taken.
	Paged     bool
	PageEvent string
	// DecisionRequired is true when the actor could not auto-act on a
	// well-defined, EXPECTED gate state and must hand the gate to the
	// operator — distinct from observe-only (which means keep polling): the
	// driver must STOP, not spin. DecisionState names the state (e.g.
	// fixup_budget_exhausted / fixup_ceiling_reached; the #2381 delegated-approval
	// states operatorrole.DecisionStateHumanQuorumRequired and
	// DecisionStateDelegatedApprovalNoProgress; the #5477 route_fixup state
	// DecisionStateServerCheckAwaitingHuman; the #5390 route_fixup state
	// DecisionStateFixupNoChangesUnaddressed; the #5265 may_approve state
	// DecisionStateArchitecturalDecisionAwaitingCaptain; the #5392/#5684
	// may_approve states DecisionStateExclusivityRefused /
	// DecisionStateExclusivityUnverifiable / DecisionStatePlanViolatesScopeCap /
	// DecisionStatePlanViolatesBudget) and Action names the
	// delegated verb whose arm surfaced it. Set with Acted=false and
	// Paged=false. Introduced by the E48.41 / #2091 fix so an exhausted
	// fix-up budget on the delegated route_fixup arm parks the operator with
	// real next moves instead of bubbling to an HTTP 500; extended by #2381 so the
	// may_approve arm parks the operator when a delegated approve could never
	// advance a human-quorum gate (human_quorum_required) or made no progress as a
	// duplicate (delegated_approval_no_progress) instead of wedging the run.
	DecisionRequired bool
	DecisionState    string
	// ConcernIDs names the open concern ids behind the decision. It is set
	// only with DecisionRequired by the #5390 no-change guard
	// (DecisionStateFixupNoChangesUnaddressed): the ids the last no-change
	// fix-up pass routed, which the delegated arm declined to re-route.
	ConcernIDs []string
	// Reported is true when a workflow-v2 `mode: report` class surfaced a
	// PROPOSAL at a live gate (ADR-066 / #2222): a run_auto_driven act:report
	// attribution row was appended, Action names the delegation verb the
	// class governs, and NOTHING else happened — no gate action was
	// dispatched, no campaign_gate_paged was emitted, and the run did not
	// park. Acted / Paged / DecisionRequired all stay false precisely so the
	// driver KEEPS POLLING: a report is something an operator may act on, not
	// a hand-off that stops the loop.
	Reported bool
	// Note is a short human-readable summary for the driver log /
	// observe-only audit. Always set.
	Note string
	// MergeNotReady is the structured delegated not-merge-ready outcome
	// (#4676, Z4), set ONLY on a pinned not-merge-ready or conflict
	// observe-only outcome; nil on every other outcome. The campaign driver
	// does not read it.
	MergeNotReady *AutoDriveMergeNotReady
}

func observeOnly(note string) AutoDriveOutcome { return AutoDriveOutcome{Note: note} }

// AutoDriveRunGate re-evaluates the run's operator_agent delegation
// in-process (read-only, the same delegation.Evaluator path
// buildDelegationPayload uses) and, for a delegated knob whose condition
// is met AND whose real gate state independently confirms it
// (double-gating), dispatches the gate action under id via the extracted
// slice-1 service method — moving ADR-040's autonomous operator-agent
// cadence into the product (E25.6 / ADR-047).
//
// Fail-CLOSED to observe-only on EVERY uncertainty (binding approval
// condition 3): missing repositories, an unparseable / blockless spec, an
// evaluation error, a knob whose condition is unmet, a knob whose real
// gate state does not match, an unrecognised / unmapped condition, or an
// unconfigured merge seam. In each case the actor returns an observe-only
// outcome (no error) and changes nothing, with one exception: the may_merge
// arm's in-lock blocking-concern hold (delegatedBlockingConcernHold, #5045)
// may carry leg (d)'s idempotent child-slice reconcile write (concern copies
// plus one concern_rolled_up row) on its observe-only outcome.
//
// A must_page_human condition (reviewer_reject, requirement_arbitration)
// is REFUSED before any knob is considered: the actor emits the
// campaign_gate_paged hand-off and takes no action. A genuine dispatch
// failure (the action was attempted and the service method errored) is
// returned as a non-nil error alongside the no-action outcome so the
// driver can log it; it is NOT swallowed as observe-only.
//
// campaignOverride carries the campaign-level operator_agent block bytes
// (E25.12 / #1451) the campaign driver threads from the campaign row.
// When non-empty it resolves as the effective delegation contract
// WHOLESALE (campaign > gate > workflow); empty/nil leaves each run on
// its own workflow contract, byte-identical to today. Malformed override
// bytes fail CLOSED to observe-only (the override cannot be trusted, so
// the actor takes no action) — handled in evaluateRunDelegation.
func (s *Server) AutoDriveRunGate(ctx context.Context, runRow *run.Run, id Identity, merger GitHubMerger, campaignOverride []byte) (AutoDriveOutcome, error) {
	res, wf, ok := s.evaluateRunDelegation(ctx, runRow, campaignOverride)
	if !ok || res == nil {
		return observeOnly("delegation not evaluable (fail-closed); observe-only"), nil
	}

	// Independently re-derive the gate state the double-gating checks
	// against (the actor never trusts the evaluator's read alone). A read
	// failure fails closed: we cannot confirm the gate, so observe-only.
	stages, err := s.cfg.RunRepo.ListStagesForRun(ctx, runRow.ID)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "auto-drive: list stages failed; observe-only",
			slog.String("run_id", runRow.ID.String()), slog.String("error", err.Error()))
		return observeOnly("list stages failed (fail-closed); observe-only"), nil
	}
	open, err := s.cfg.ConcernRepo.ListOpenByRun(ctx, runRow.ID)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "auto-drive: list open concerns failed; observe-only",
			slog.String("run_id", runRow.ID.String()), slog.String("error", err.Error()))
		return observeOnly("list open concerns failed (fail-closed); observe-only"), nil
	}

	// must_page_human REFUSAL wins over every delegated knob (the events
	// always page regardless of the may_* knobs). Checked first so a
	// gating reviewer reject / requirement arbitration never slips into an
	// auto-action.
	if pe := s.activePageEvent(ctx, runRow, &wf, res, open); pe != "" {
		s.emitCampaignGatePaged(ctx, runRow, id, pe)
		return AutoDriveOutcome{Paged: true, PageEvent: pe, Note: "must_page_human: " + pe}, nil
	}

	// `mode: report` SURFACES a proposal without acting (ADR-066 / #2222).
	// Checked after the page refusal (a paging condition still wins — an
	// event that must page the human is not a proposal) and before the
	// delegated dispatch, so the operator sees the proposal on the same pass
	// the gate became reachable. A report never suppresses an auto action for
	// longer than one poll cycle: the row is emitted at most once per gate
	// occurrence, so the next pass falls through to the dispatch below.
	if out, reported := s.reportMatrixProposals(ctx, runRow, id, res, stages, open); reported {
		return out, nil
	}

	// Dispatch the first met + state-matched delegated knob. The knobs are
	// mutually exclusive by condition at a single gate (clean approve vs
	// open-concern fix-up vs failed-stage retry vs post-gate merge), so the
	// fixed order only decides ties that cannot co-occur; the first
	// dispatch returns.

	// may_approve(clean_dual_approval) -> approve the gated review stage.
	if d, found := res.Decision(delegation.ActionApprove); found && d.Met {
		if gated := gatedReviewStage(stages); gated != nil {
			// FIX 1 (#2381): pre-check whether a delegated approve could EVER
			// advance THIS gate before submitting one. A human-quorum gate never
			// counts a delegated vote (#1709), and a firing / unevaluable escalation
			// or an unreadable approvals block all fail closed — decline and hand the
			// gate to the operator rather than recording a delegated vote that can
			// only wedge it (occupying the sole eligible approver's slot so the
			// operator's later real approve collides as a #986 duplicate). No approval
			// is submitted, so no approval row, no approval_submitted audit, and no
			// run_auto_driven row for the declined pass.
			if advance, reason := s.delegatedApproveWouldAdvance(ctx, gated); !advance {
				return AutoDriveOutcome{
					DecisionRequired: true,
					DecisionState:    operatorrole.DecisionStateHumanQuorumRequired,
					Action:           delegation.ActionApprove,
					Note:             reason,
				}, nil
			}
			// Name the plan before the holds below read it. A hold that hands the
			// gate to the operator still wins over an unbound plan.
			planArtifactID, bound := s.autoDrivePlanBinding(ctx, runRow, gated, campaignOverride)
			// First-officer hold (ADR-089 D4, E85.6 / #4148): the SAME
			// predicate the approval endpoint refuses on. A hold is a
			// decision for the captain; a read error is observe-only
			// (fail-closed). No approval is submitted either way.
			if out, held := s.firstOfficerAutoDriveHold(ctx, runRow.ID, gated, delegation.ActionApprove); held {
				return out, nil
			}
			// #5265: a plan declaring a new_architectural_decision is a design
			// ruling for the captain, not a clean-dual-approval auto-approve.
			// An unreadable plan artifact fails closed to the same decline.
			if out, held := s.architecturalDecisionAutoDriveHold(ctx, gated); held {
				return out, nil
			}
			// #5392: a plan carrying BOTH a decomposition and a split_proposal
			// is refused on every approval channel, this one included, and an
			// unverifiable plan fails closed to the same hand-off. No approval
			// is submitted either way.
			if out, held := s.planExclusivityAutoDriveHold(ctx, gated); held {
				return out, nil
			}
			// #5684: enforce the plan scope-cap and runtime-budget gates on
			// delegated auto-approve too (sharing evaluatePlanScopeCap and
			// evaluatePlanBudget with the HTTP and issue-comment channels).
			// Delegated auto-approve never self-grants --override-scope-cap or
			// --override-budget; no approval or audit row is written on decline.
			if out, held := s.planCapAndBudgetAutoDriveHold(ctx, gated); held {
				return out, nil
			}
			if !bound {
				return observeOnly("the newest plan is not cleared by its own reviews yet (fail-closed); observe-only"), nil
			}
			result, aerr := s.approveStageAs(ctx, id, approveActionParams{
				Stage:          gated,
				Decision:       approval.DecisionApprove,
				DelegatedRule:  string(d.Condition),
				PlanArtifactID: planArtifactID,
			})
			var changed *approval.PlanChangedError
			var moved *approval.StageMovedError
			if errors.As(aerr, &changed) || errors.As(aerr, &moved) {
				return observeOnly("the gate moved while it was evaluated; observe-only"), nil
			}
			if aerr != nil {
				return AutoDriveOutcome{Action: delegation.ActionApprove, Note: "approve dispatch failed"}, aerr
			}
			// FIX 2 server leg (#2381): a delegated approve that came back a
			// DUPLICATE (Submit did not insert) made no progress — report
			// decision_required rather than a no-op acted:true, so handleAutoDrive
			// appends no attribution row for the no-op and the driver parks the
			// operator instead of looping the gate.
			if result.Duplicate != nil {
				return AutoDriveOutcome{
					DecisionRequired: true,
					DecisionState:    operatorrole.DecisionStateDelegatedApprovalNoProgress,
					Action:           delegation.ActionApprove,
					Note:             "a delegated approval was already recorded for this gate; no progress",
				}, nil
			}
			return AutoDriveOutcome{Acted: true, Action: delegation.ActionApprove, Note: "auto-approved " + string(gated.Type) + " gate"}, nil
		}
		s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo, "auto-drive: may_approve met but no review stage awaiting approval; observe-only",
			slog.String("run_id", runRow.ID.String()))
	}

	// may_route_fixup(convergent_concerns) -> route open concerns back.
	if d, found := res.Decision(delegation.ActionRouteFixup); found && d.Met {
		dispatched, ferr := s.autoFixup(ctx, id, runRow, stages, open, string(d.Condition))
		if ferr != nil {
			// An exhausted fix-up budget / hard ceiling is a well-defined,
			// EXPECTED gate state, not a dispatch failure (#2091): the direct
			// fishwawk_fixup_stage path reports it cleanly as a 422, so the
			// delegated arm must NOT bubble the sentinel to the 500 mapper.
			// Return a decision_required outcome (nil error) so the driver parks
			// the operator with real next moves (force an extra pass, waive /
			// defer the concerns, or cancel). A NON-sentinel ferr is a genuine
			// dispatch failure and still propagates as the raw error (a 500).
			if errors.Is(ferr, run.ErrFixupBudgetExhausted) {
				return AutoDriveOutcome{
					DecisionRequired: true,
					DecisionState:    "fixup_budget_exhausted",
					Action:           delegation.ActionRouteFixup,
					Note:             ferr.Error(),
				}, nil
			}
			if errors.Is(ferr, run.ErrFixupCeilingReached) {
				return AutoDriveOutcome{
					DecisionRequired: true,
					DecisionState:    "fixup_ceiling_reached",
					Action:           delegation.ActionRouteFixup,
					Note:             ferr.Error(),
				}, nil
			}
			// The open concerns cannot all be listed in the fix-up prompt's
			// concern block (#4284 C5): fixupStageAs refused BEFORE the
			// transition, so nothing was spent. Same well-defined gate state as
			// the #2091 arms above — the operator splits the concerns across
			// passes, or waives / defers some — not a dispatch failure.
			var overflow *fixupConcernsOverflowError
			if errors.As(ferr, &overflow) {
				return AutoDriveOutcome{
					DecisionRequired: true,
					DecisionState:    "fixup_concerns_overflow",
					Action:           delegation.ActionRouteFixup,
					Note:             ferr.Error(),
				}, nil
			}
			// The last fix-up pass routed exactly this open set and produced
			// no commit (#5390): re-routing it unchanged would repeat the
			// silent no-op, so the delegated arm makes ZERO automatic
			// re-routes and hands the decision to the operator.
			var repeat *fixupNoChangeRepeatError
			if errors.As(ferr, &repeat) {
				return AutoDriveOutcome{
					DecisionRequired: true,
					DecisionState:    operatorrole.DecisionStateFixupNoChangesUnaddressed,
					Action:           delegation.ActionRouteFixup,
					ConcernIDs:       repeat.ConcernIDs,
					Note:             fixupNoChangeRepeatNote(repeat),
				}, nil
			}
			return AutoDriveOutcome{Action: delegation.ActionRouteFixup, Note: "fixup dispatch failed"}, ferr
		}
		if dispatched {
			return AutoDriveOutcome{Acted: true, Action: delegation.ActionRouteFixup, Note: "auto-routed implement fix-up"}, nil
		}
		s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo, "auto-drive: may_route_fixup met but no fixup-eligible implement state; observe-only",
			slog.String("run_id", runRow.ID.String()))
	}
	// route_fixup unmet ONLY because every open concern is a server-check
	// finding (#5477): a human-only decision (ADR-084 rule 5 / ADR-143), so the
	// pass hands the gate to the human rather than polling observe-only.
	if d, found := res.Decision(delegation.ActionRouteFixup); found && !d.Met && d.AwaitingHuman {
		if out, held := s.serverCheckAwaitingHumanHold(ctx, runRow, stages, open); held {
			return out, nil
		}
	}

	// may_retry(infra_flake) -> retry the failed stage.
	if d, found := res.Decision(delegation.ActionRetry); found && d.Met {
		if failed := retryableFailedStage(stages); failed != nil {
			if _, rerr := s.retryStageAs(ctx, id, retryActionParams{
				StageID:       failed.ID,
				DelegatedRule: string(d.Condition),
			}); heldByStageOrder(rerr) {
				s.logAutoDriveWaits(ctx, runRow.ID, rerr)
				return AutoDriveOutcome{Action: delegation.ActionRetry, Note: "retry waits: " + rerr.Error()}, nil
			} else if rerr != nil {
				return AutoDriveOutcome{Action: delegation.ActionRetry, Note: "retry dispatch failed"}, rerr
			}
			return AutoDriveOutcome{Acted: true, Action: delegation.ActionRetry, Note: "auto-retried failed stage"}, nil
		}
		s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo, "auto-drive: may_retry met but no retryable failed stage; observe-only",
			slog.String("run_id", runRow.ID.String()))
	}

	// may_merge(gates_resolved_ci_green) -> merge the PR via the seam.
	if d, found := res.Decision(delegation.ActionMerge); found && d.Met {
		// mergeGateReady's structural double-gate (PR open + no stage still
		// parked at an approval gate) is evaluator-independent and stays in the
		// delegated arm — it is the check the operator merge endpoint does NOT
		// share (a human merge deliberately does not block on a review stage
		// still awaiting approval; resolveReviewStageOnMerge settles it ON the
		// merge). The acceptance-gate + nil-merger + dispatch tail is the
		// extracted helper (E48.7 / #1954), run under the run's merge-intent lock
		// after the queue-ownership check (ADR-093 slice 2, delegatedMergeUnderLock),
		// and, inside that lock, after leg (d)'s blocking-concern hold
		// (delegatedBlockingConcernHold, #5045): the evaluator's
		// gates_resolved_ci_green read the run's own ledger before the lock
		// and never ran the child-slice reconcile.
		// The merge overlap guard (#4119) is evaluated BEFORE that tail —
		// handleMergeRun inline, this arm via mergeOverlapAutoDriveHold (#4582).
		if !mergeGateReady(runRow, stages) {
			s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo, "auto-drive: may_merge met but real merge state not ready; observe-only",
				slog.String("run_id", runRow.ID.String()))
		} else if note, held := s.reviewCoverageObserveNote(ctx, runRow); held {
			// #4219: the SAME review-coverage predicate the operator merge
			// endpoint refuses on, translated to observe-only. The delegated arm
			// never re-runs a review itself; a read error fails closed.
			s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo, "auto-drive: may_merge met but review coverage is incomplete; observe-only",
				slog.String("run_id", runRow.ID.String()))
			return observeOnly(note), nil
		} else if out, held := s.firstOfficerAutoDriveHold(ctx, runRow.ID, nil, delegation.ActionMerge); held {
			// ADR-089 D4 (E85.6 / #4148): the SAME first-officer hold the
			// operator merge endpoint refuses on; the merger is never called.
			s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo, "auto-drive: may_merge met but a first-officer finding holds the merge",
				slog.String("run_id", runRow.ID.String()), slog.Bool("decision_required", out.DecisionRequired))
			return out, nil
		} else if out, held := s.mergeOverlapAutoDriveHold(ctx, runRow, id); held {
			// E83.61 / #4119 via #4582: the SAME merge overlap guard the
			// operator merge endpoint refuses on, BEFORE the merge-candidate
			// gate (handleMergeRun's guard-before-gate order). A 409 parks
			// decision_required with the code as the state; a 502 read failure
			// is observe-only. No delegated override; the merger is never called.
			return out, nil
		} else if gate := s.mergeCandidateGate(ctx, runRow); !gate.admits() {
			// ADR-090 D1/D2/D7 (E83.33 / #4018): the SAME merge-candidate gate the
			// operator merge endpoint consults, translated to observe-only. A
			// behind PR names fishhawk_rebase_run_branch and is NEVER auto-rebased;
			// an unverified / failed candidate and a check read error fail closed.
			s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo, "auto-drive: may_merge met but the merge-candidate gate refused; observe-only",
				slog.String("run_id", runRow.ID.String()),
				slog.String("code", gate.Code),
				slog.Bool("check_read_error", gate.Cause != nil))
			return observeOnly(mergeCandidateObserveNote(gate)), nil
		} else {
			// ADR-093 slice 2 (E87.5 / #4296): the dispatch tail runs under the
			// run's merge-intent lock, after the queue-ownership check.
			return s.delegatedMergeUnderLock(ctx, runRow, stages, merger, gate)
		}
	}

	// may_waive(solo_low) and any other delegated-but-unmapped knob are a
	// conservative no-op: auto-waive is out of this child's done-means
	// (follow-up tracks it), so the actor never auto-resolves a concern.
	if d, found := res.Decision(delegation.ActionWaive); found && d.Met {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo, "auto-drive: may_waive met but auto-waive is not implemented; observe-only (follow-up)",
			slog.String("run_id", runRow.ID.String()))
		return observeOnly("may_waive met but unmapped (auto-waive deferred); observe-only"), nil
	}

	return observeOnly("no delegated knob met and state-matched; observe-only"), nil
}

// reviewCoverageObserveNote reports whether the delegated may_merge arm must
// hold on the decomposed-parent review-coverage predicate (#4219), with the
// observe-only note naming the operator's next step. A coverage read error
// holds too (fail-closed): the delegated arm never merges on an unread hole.
func (s *Server) reviewCoverageObserveNote(ctx context.Context, runRow *run.Run) (string, bool) {
	ref, err := s.reviewCoverageRefusal(ctx, runRow)
	if err != nil {
		return "review coverage could not be read (fail-closed); observe-only", true
	}
	if ref == nil {
		return "", false
	}
	next, _ := ref.Details["next_step"].(string)
	return "review coverage incomplete: a decomposed slice is not covered by a successful agent review; the operator's next step is " + next + " — the delegated arm never re-runs a review; observe-only", true
}

// firstOfficerAutoDriveHold applies the first-officer hold (ADR-089 D4,
// E85.6 / #4148) to a delegated approve (stage = the gated plan or implement
// stage, held on concerns of that kind) or merge (stage nil, any kind). An
// open first_officer concern returns decision_required
// first_officer_finding_open: only the captain can disposition it. A read
// error returns observe-only (fail-closed), mirroring
// reviewCoverageObserveNote. held=false means the arm may proceed.
func (s *Server) firstOfficerAutoDriveHold(ctx context.Context, runID uuid.UUID, stage *run.Stage, action string) (AutoDriveOutcome, bool) {
	kind := ""
	if stage != nil {
		kind = concern.StageKindImplement
		if stage.Type == run.StageTypePlan {
			kind = concern.StageKindPlan
		}
	}
	hold, err := s.firstOfficerHoldRefusal(ctx, runID, kind)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "auto-drive: first-officer concerns unreadable; observe-only",
			slog.String("run_id", runID.String()), slog.String("error", err.Error()))
		return observeOnly("first-officer findings could not be read (fail-closed); observe-only"), true
	}
	if hold == nil {
		return AutoDriveOutcome{}, false
	}
	return AutoDriveOutcome{
		DecisionRequired: true,
		DecisionState:    codeFirstOfficerFindingOpen,
		Action:           action,
		Note:             hold.Message + "; " + firstOfficerHoldNextStep,
	}, true
}

// architecturalDecisionAutoDriveHold declines a delegated approve of a PLAN
// gate whose newest standard_v1 plan artifact declares a
// new_architectural_decision (#5265): whether the direction needs an ADR is a
// ruling for the captain, not something clean_dual_approval settles. It
// returns decision_required architectural_decision_awaiting_captain (action
// approve) and nothing is submitted or appended here; the campaign driver's
// trackDecision records the campaign_gate_decision_required marker.
//
// It is a thin mapper over architecturalDecisionHoldFor, the one predicate
// shared with the REST delegated-approval guard
// refuseDelegatedArchitecturalDecision (#5507), so the auto-drive arm and
// POST /v0/stages/{id}/approvals with delegated:true cannot disagree on which
// plan gates belong to the captain.
//
// Fail-closed: a list error or an undecodable newest plan artifact
// (architecturalHoldUnreadable) returns the same decline, because the plan
// cannot be shown to declare no new decision (the posture of
// delegatedApproveWouldAdvance's unreadable modes).
//
// held=false (the arm proceeds) on architecturalHoldNone: see
// architecturalDecisionHoldFor for the cases.
//
// The Note never echoes the planner-authored decision_summary or rationale:
// it reaches the operator agent through fishhawk_drive_run, where planner
// text is an injection surface. The captain reads the declaration on the plan
// gate's plan_warnings advisory.
func (s *Server) architecturalDecisionAutoDriveHold(ctx context.Context, stage *run.Stage) (AutoDriveOutcome, bool) {
	hold, err := s.architecturalDecisionHoldFor(ctx, stage)
	switch hold {
	case architecturalHoldUnreadable:
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "auto-drive: gated plan artifact unreadable; declining delegated approve",
			slog.String("run_id", stage.RunID.String()), slog.String("stage_id", stage.ID.String()),
			slog.String("error", err.Error()))
		return AutoDriveOutcome{
			DecisionRequired: true,
			DecisionState:    operatorrole.DecisionStateArchitecturalDecisionAwaitingCaptain,
			Action:           delegation.ActionApprove,
			Note: "the gated plan artifact could not be read, so it cannot be shown to declare no new " +
				"architectural decision (fail-closed); the plan gate goes to the captain and no delegated approval was submitted",
		}, true
	case architecturalHoldDeclared:
		return AutoDriveOutcome{
			DecisionRequired: true,
			DecisionState:    operatorrole.DecisionStateArchitecturalDecisionAwaitingCaptain,
			Action:           delegation.ActionApprove,
			Note: "the plan declares a new architectural decision; the captain decides whether the direction needs an ADR " +
				"(named on the plan gate's plan_warnings advisory); no delegated approval was submitted",
		}, true
	default:
		return AutoDriveOutcome{}, false
	}
}

// planExclusivityAutoDriveHold declines a delegated approve of a PLAN gate that
// the #5392 exclusivity classifier (planDecompositionSplitExclusivity, shared
// with the HTTP approve route, the issue-comment channel and the split-filing
// resume verb) refuses. A plan carrying both a decomposition and a
// split_proposal returns decision_required
// operatorrole.DecisionStateExclusivityRefused; a plan the classifier cannot
// verify (no artifact store, a list error, an undecodable plan, no plan
// artifact on an agent-executed stage) returns decision_required
// operatorrole.DecisionStateExclusivityUnverifiable. Action is approve in both
// cases.
//
// It submits nothing and appends nothing: no approval row, no
// approval_submitted, and no plan_decomposition_with_split_proposal row, so a
// polling driver does not append a duplicate on each pass. It WARN-logs the
// run, stage and state on every refusal (#5392 QQ8), because the HTTP
// auto-drive route (handleAutoDrive) appends no run_auto_driven attribution
// row for a non-acting outcome and the campaign driver's decision row is the
// only other record. held=false (the arm proceeds) when the classifier passes,
// including for a non-plan gate.
//
// The Note never echoes plan content: it reaches the operator agent through
// fishhawk_drive_run, where planner text is an injection surface.
func (s *Server) planExclusivityAutoDriveHold(ctx context.Context, stage *run.Stage) (AutoDriveOutcome, bool) {
	v := s.planDecompositionSplitExclusivity(ctx, stage)
	if !v.refused {
		return AutoDriveOutcome{}, false
	}
	state := operatorrole.DecisionStateExclusivityUnverifiable
	note := "the decomposition / split_proposal exclusivity check (#5392) could not verify the gated plan (" + v.reason +
		", fail-closed); no delegated approval was submitted. Ship or repair the plan artifact, then decide the gate"
	if v.carriesBoth() {
		state = operatorrole.DecisionStateExclusivityRefused
		note = "the gated plan carries both a decomposition and a split_proposal, which are mutually exclusive (#5392); " +
			"there is no override and no delegated approval was submitted. Reject the plan and re-plan with exactly one of the two"
	}
	attrs := []slog.Attr{
		slog.String("run_id", stage.RunID.String()),
		slog.String("stage_id", stage.ID.String()),
		slog.String("decision_state", state),
		slog.String("reason", v.reason),
	}
	if v.err != nil {
		attrs = append(attrs, slog.String("error", v.err.Error()))
	}
	s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "auto-drive: plan exclusivity check refused the delegated approve", attrs...)
	return AutoDriveOutcome{
		DecisionRequired: true,
		DecisionState:    state,
		Action:           delegation.ActionApprove,
		Note:             note,
	}, true
}

// planCapAndBudgetAutoDriveHold enforces the shared plan scope-cap and
// runtime-budget gates (#5684) on the auto-drive may_approve arm. Delegated
// approvals never pass --override-scope-cap or --override-budget and write no
// approval or audit row on decline (so polling passes stay idempotent); each
// decline WARN-logs run_id, stage_id, and decision_state and hands the gate
// back to the operator with a static note (never echoing plan content).
func (s *Server) planCapAndBudgetAutoDriveHold(ctx context.Context, stage *run.Stage) (AutoDriveOutcome, bool) {
	if v := s.evaluatePlanScopeCap(ctx, stage, "", nil, nil, false); v.refused {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "auto-drive: plan scope-cap gate refused the delegated approve",
			slog.String("run_id", stage.RunID.String()),
			slog.String("stage_id", stage.ID.String()),
			slog.String("decision_state", operatorrole.DecisionStatePlanViolatesScopeCap),
			slog.String("code", v.code),
		)
		return AutoDriveOutcome{
			DecisionRequired: true,
			DecisionState:    operatorrole.DecisionStatePlanViolatesScopeCap,
			Action:           delegation.ActionApprove,
			Note:             "the gated plan exceeds the implement stage's max_files_changed cap; delegated approval does not grant --override-scope-cap. Re-scope, trim via remove_scope_files, or approve explicitly on the HTTP/MCP route with --override-scope-cap when physical file count fits",
		}, true
	}
	if v := s.evaluatePlanBudget(ctx, stage, "", false); v.refused {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "auto-drive: plan budget gate refused the delegated approve",
			slog.String("run_id", stage.RunID.String()),
			slog.String("stage_id", stage.ID.String()),
			slog.String("decision_state", operatorrole.DecisionStatePlanViolatesBudget),
			slog.String("code", v.code),
		)
		return AutoDriveOutcome{
			DecisionRequired: true,
			DecisionState:    operatorrole.DecisionStatePlanViolatesBudget,
			Action:           delegation.ActionApprove,
			Note:             "the gated plan's runtime estimate exceeds the resolved implement-stage budget without a decomposition; delegated approval does not grant --override-budget. Re-plan with decomposition.sub_plans or approve explicitly on the HTTP/MCP route with --override-budget",
		}, true
	}
	return AutoDriveOutcome{}, false
}

// architecturalHold classifies a gated stage for the delegated-approval
// architectural-decision hold (#5265 / #5507).
type architecturalHold int

const (
	// architecturalHoldNone: the stage is not held (a delegated approve may
	// proceed past this check).
	architecturalHoldNone architecturalHold = iota
	// architecturalHoldDeclared: the newest standard_v1 plan artifact declares
	// a well-formed new_architectural_decision (plan.NewArchitecturalDecision
	// Declared()).
	architecturalHoldDeclared
	// architecturalHoldUnreadable: the plan artifacts could not be listed or
	// the newest one does not decode, so the plan cannot be shown to declare
	// no new decision; callers fail closed.
	architecturalHoldUnreadable
)

// architecturalDecisionHoldFor is the ONE predicate behind both the #5265
// auto-drive may_approve hold (architecturalDecisionAutoDriveHold) and the
// #5507 REST delegated-approval guard (refuseDelegatedArchitecturalDecision).
//
// It returns architecturalHoldNone when stage is nil, when it is not a plan
// stage (an implement gate's plan already passed its own plan gate), when the
// artifact store is unwired (nothing to read, the firstOfficerHoldRefusal
// nil-ConcernRepo convention; production always wires it in
// backend/cmd/fishhawkd/serve.go), when the stage carries no standard_v1 plan
// artifact (a PROPOSE stage's report has no declaration field), or when the
// newest plan's declaration is absent or not Declared() (the one shared
// definition the plan-gate advisory also uses). A list or decode error
// returns architecturalHoldUnreadable with the error, for the caller to log;
// a well-formed declaration returns architecturalHoldDeclared.
func (s *Server) architecturalDecisionHoldFor(ctx context.Context, stage *run.Stage) (architecturalHold, error) {
	if stage == nil || stage.Type != run.StageTypePlan || s.cfg.ArtifactRepo == nil {
		return architecturalHoldNone, nil
	}
	p, err := s.gatedPlanArtifact(ctx, stage.ID)
	if err != nil {
		return architecturalHoldUnreadable, err
	}
	if p == nil || !p.NewArchitecturalDecision.Declared() {
		return architecturalHoldNone, nil
	}
	return architecturalHoldDeclared, nil
}

// gatedPlanArtifact returns the newest standard_v1 plan-kind artifact on the
// stage (the stagePlanForOverlap / attentionPlanSummary pick rule), or
// (nil, nil) when the stage carries none. Unlike stagePlanForOverlap it
// surfaces a list or decode error, so the caller can fail closed.
func (s *Server) gatedPlanArtifact(ctx context.Context, stageID uuid.UUID) (*plan.Plan, error) {
	arts, err := s.cfg.ArtifactRepo.ListForStage(ctx, stageID)
	if err != nil {
		return nil, fmt.Errorf("list gated plan artifacts: %w", err)
	}
	var picked *artifact.Artifact
	for _, a := range arts {
		if a.Kind != artifact.KindPlan || a.SchemaVersion == nil || *a.SchemaVersion != "standard_v1" {
			continue
		}
		if picked == nil || a.CreatedAt.After(picked.CreatedAt) {
			picked = a
		}
	}
	if picked == nil {
		return nil, nil
	}
	var p plan.Plan
	if err := json.Unmarshal(picked.Content, &p); err != nil {
		return nil, fmt.Errorf("decode gated plan artifact: %w", err)
	}
	return &p, nil
}

// autoDrivePlanBinding names the plan a delegated approve applies to. It reads
// the newest plan first, then requires that plan's review round to be over, then
// evaluates the delegation again. A verdict on an earlier plan therefore cannot
// approve a later one, and a plan stored after the first read is refused by
// Submit. ok is false when anything is open or unreadable. A gate without a plan
// is unbound, as in bindPlanDecision.
func (s *Server) autoDrivePlanBinding(ctx context.Context, runRow *run.Run, gated *run.Stage, campaignOverride []byte) (id *uuid.UUID, ok bool) {
	if gated.Type != run.StageTypePlan || s.cfg.ArtifactRepo == nil {
		return nil, true
	}
	plans, err := s.stagePlans(ctx, gated.ID)
	if err != nil {
		return nil, false
	}
	if len(plans) == 0 {
		return nil, true
	}
	if !s.planReviewSettled(ctx, gated).delegable() {
		return nil, false
	}
	res, _, evaluated := s.evaluateRunDelegation(ctx, runRow, campaignOverride)
	if !evaluated || res == nil {
		return nil, false
	}
	d, found := res.Decision(delegation.ActionApprove)
	if !found || !d.Met {
		return nil, false
	}
	return &plans[0].ID, true
}

// mergeOverlapAutoDriveHold applies the merge overlap guard (E83.61 / #4119)
// to the delegated may_merge arm (#4582): the SAME mergeOverlapGuard
// handleMergeRun refuses on, evaluated at the same point relative to the
// merge-candidate gate. A 409 refusal (overlapping_implement_in_flight /
// overlap_undetermined) returns decision_required with the code as
// DecisionState; a 502 overlap_check_failed read failure returns observe-only
// (fail-closed), the delegated arm's rule for every read error. There is NO
// delegated override: this path has no allow_overlap input and never records
// merge_overlap_overridden. Every refusal appends a
// delegated_merge_overlap_refused row (approval condition C5, counts only,
// deduped per decision); a failed append is logged and the refusal stands.
// The note and log carry the same detail level as the operator 409 for id:
// other runs are named only when overlapDetailsVisible(id). held=false means
// the arm may proceed.
func (s *Server) mergeOverlapAutoDriveHold(ctx context.Context, runRow *run.Run, id Identity) (AutoDriveOutcome, bool) {
	o := s.mergeOverlapGuard(ctx, runRow)
	if !o.refused() {
		return AutoDriveOutcome{}, false
	}
	attrs := []slog.Attr{
		slog.String("run_id", runRow.ID.String()),
		slog.String("code", o.Code),
		slog.String("reason", o.Reason),
		slog.Int("blocking_count", len(o.Blockers)),
		slog.Int("undetermined_count", len(o.Undetermined)),
	}
	if o.Cause != nil {
		attrs = append(attrs, slog.String("error", o.Cause.Error()))
	}
	s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo, "auto-drive: may_merge met but the merge overlap guard refused", attrs...)
	subject := id.Subject
	if subject == "" {
		subject = "anonymous"
	}
	if err := s.recordDelegatedMergeOverlapRefusal(ctx, runRow, subject, o); err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "auto-drive: delegated_merge_overlap_refused could not be recorded; the refusal stands",
			slog.String("run_id", runRow.ID.String()), slog.String("code", o.Code), slog.String("error", err.Error()))
	}
	if o.Code == mergeCodeOverlapCheckFailed {
		return observeOnly("merge overlap guard could not read its inputs (overlap_check_failed: " + o.Reason + ", fail-closed); observe-only"), true
	}
	shown := o
	if !overlapDetailsVisible(id) {
		shown = o.withheld()
	}
	return AutoDriveOutcome{
		DecisionRequired: true,
		DecisionState:    o.Code,
		Action:           delegation.ActionMerge,
		Note:             "merge overlap guard refused the delegated merge (" + o.Code + "): " + shown.Message + " The delegated arm never overrides it: allow_overlap is operator-only (fishhawk_merge_run).",
	}, true
}

// mergeCandidateObserveNote renders a refused merge-candidate gate as the
// delegated arm's observe-only note, naming the operator's next step. The
// delegated arm acts on none of them: it never rebases, never triggers a pass
// and never routes a fix-up from here.
func mergeCandidateObserveNote(gate mergeCandidateGateResult) string {
	switch gate.Code {
	case mergeCodeBaseBehind:
		return "merge base behind: the PR head does not contain the base tip (ADR-090 D1); advance it with fishhawk_rebase_run_branch — the delegated arm never auto-rebases; observe-only"
	case mergeCodeCandidateUnverified:
		return "merge candidate unverified: the live head has no passing merge-candidate verify (ADR-090 D2); trigger or await the pass (fishhawk_rebase_run_branch / fishhawk_await_stage) (fail-closed); observe-only"
	case mergeCodeCandidateVerifyFailed:
		return "merge candidate verify failed: the declared verify command is red on the combined tree (ADR-090 D6); route a fix-up with fishhawk_fixup_stage (fail-closed); observe-only"
	}
	return "merge-candidate check could not read the forge or audit state (ADR-090 D7, fail-closed); observe-only"
}

// autoDriveMergeLockAcquireTimeout bounds how long the delegated may_merge arm
// waits to take the run's merge-intent lock (the same bound as the inline
// merge_run's, approval condition (g)); a wait past it is observe-only. A var
// so a test can shorten it.
var autoDriveMergeLockAcquireTimeout = 30 * time.Second

// Delegated may_merge observe-only notes for the ADR-093 slice 2 (E87.5 /
// #4296) merge-queue and dispatch-ledger holds. The merger is never called on
// any of them.
const (
	autoDriveNoteQueueOwnsMerge    = "the merge queue owns this run's merge (ADR-093 D3): its entry carries the operator's merge intent and the queue merges it pinned to the verified head on its green pass; the delegated arm never dispatches it; observe-only"
	autoDriveNoteQueueUnreadable   = "merge-queue ownership could not be read (fail-closed); observe-only"
	autoDriveNoteLockUnavailable   = "the run's merge-intent lock could not be taken (fail-closed); observe-only"
	autoDriveNoteAlreadyClaimed    = "a merge dispatch is already claimed for this run on the merge-dispatch ledger (ADR-093 D1), so the forge was not called; a dispatch_failed claim needs reconciliation (the PR reads merged) or the operator re-arm (backend/internal/mergequeue/README.md § \"Merge-dispatch ledger\"); observe-only"
	autoDriveNoteDispatchUnclaimed = "the run's merge dispatch could not be claimed on the merge-dispatch ledger (ADR-093 D1, fail-closed); observe-only"
	// ADR-112 (#4619): the forge-approval fold did not qualify at the gate's
	// verified head (or its snapshot was unreadable), or its evidence row
	// could not be recorded; nothing was claimed and the merger was not called.
	autoDriveNoteApprovalNotQualified    = "no qualifying forge approval covers the verified head (ADR-112 fold, fail-closed); observe-only"
	autoDriveNoteAuthorizationUnrecorded = "the forge approval qualified but merge_queue_authorized could not be recorded (ADR-112 R4, fail-closed); observe-only"
	// #4641 (ADR-112 residual H3): the forge refused the merge pinned to the
	// gate's admitted head because the PR head moved after it; the claim was
	// released and the next tick re-gates at the new head.
	autoDriveNoteHeadMoved = "the forge refused the merge pinned to the head the merge-candidate gate admitted because the pull request head moved after it (#4641); the merge-dispatch claim was released and the next auto-drive tick re-gates at the new head; observe-only"
	// #4683: the other three head-moved states, chosen by the SETTLE outcome
	// (autoDriveHeadMovedNote). Each opens with the same lead clause as
	// autoDriveNoteHeadMoved, which is the RELEASED note. The two
	// dispatch_failed notes name the operator re-arm, as the inline 409 does.
	autoDriveNoteHeadMovedBasisHeld     = "the forge refused the merge pinned to the head the merge-candidate gate admitted because the pull request head moved after it (#4641); the refusal_basis does not prove the forge applied nothing, so the merge-dispatch claim was NOT released and is dispatch_failed: every later tick is observe-only (already claimed) until reconciliation (the pull request reads merged) or the operator re-arm (backend/internal/mergequeue/README.md § \"Merge-dispatch ledger\"); inspect the pull request; observe-only"
	autoDriveNoteHeadMovedReleaseFailed = "the forge refused the merge pinned to the head the merge-candidate gate admitted because the pull request head moved after it (#4641); the merge-dispatch claim release did not land, so the claim is dispatch_failed: every later tick is observe-only (already claimed) until reconciliation (the pull request reads merged) or the operator re-arm (backend/internal/mergequeue/README.md § \"Merge-dispatch ledger\"); observe-only"
	autoDriveNoteHeadMovedUnclaimed     = "the forge refused the merge pinned to the head the merge-candidate gate admitted because the pull request head moved after it (#4641); no merge-dispatch claim was held (no merge-dispatch ledger is wired), so the next auto-drive tick re-gates at the new head; observe-only"
	// #4617: the merge dispatch errored but the pull request reads merged on
	// the re-observe before the settle; any merge-dispatch claim stays
	// dispatched and no dispatch_failed row is written.
	autoDriveNoteMergeLandedOnReobserve = "the merge dispatch errored but the pull request reads merged on the re-observe (#4617); any merge-dispatch claim stays dispatched; the webhook settles the run"
)

// delegatedMergeUnderLock runs the delegated may_merge dispatch tail under the
// run's merge-intent lock (ADR-093 slice 2, E87.5 / #4296), the SAME lock
// merge-on-pass and the inline merge_run tail take, so the three dispatch
// paths take turns. Its FIRST step is the queue-ownership check (approval
// condition D2): while the run has an active queue entry carrying merge
// intent, live or held, in any phase, the queue owns the merge and the arm is
// observe-only with the merger never called; an ownership read error is
// observe-only too (fail closed). The acquire wait is bounded
// (autoDriveMergeLockAcquireTimeout); a lock that was never taken is
// observe-only with nothing claimed or dispatched. A lapse after fn ran is a
// WARN only: fn's outcome stands. fn starts no detached work.
func (s *Server) delegatedMergeUnderLock(ctx context.Context, runRow *run.Run, stages []*run.Stage, merger GitHubMerger, gate mergeCandidateGateResult) (AutoDriveOutcome, error) {
	acquireCtx, started, stop := boundMergeLockAcquire(ctx, autoDriveMergeLockAcquireTimeout)
	defer stop()
	var (
		out  AutoDriveOutcome
		oerr error
		ran  bool
	)
	lockErr := s.withRunMergeLock(acquireCtx, runRow.ID, func(lctx context.Context) error {
		if !started() {
			return errMergeLockAcquireTimedOut
		}
		ran = true
		out, oerr = s.delegatedMergeLocked(lctx, runRow, stages, merger, gate)
		return nil
	})
	if lockErr != nil {
		if !ran {
			s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "auto-drive: may_merge met but the merge-intent lock could not be taken; observe-only",
				slog.String("run_id", runRow.ID.String()), slog.String("error", lockErr.Error()))
			return observeOnly(autoDriveNoteLockUnavailable), nil
		}
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "auto-drive: merge-intent lock lapsed after the delegated merge ran; its outcome stands",
			slog.String("run_id", runRow.ID.String()), slog.String("error", lockErr.Error()))
	}
	return out, oerr
}

// autoDriveHeadMovedNote picks the delegated head-moved observe-only note from
// the claim's SETTLE outcome (#4683), in the same branch order as
// writeMergeHeadMoved's claim switch: released -> autoDriveNoteHeadMoved; a
// dispatch_failed claim whose classification is itself uncertain (the
// refusal_basis does not prove nothing applied) -> BasisHeld; any other
// dispatch_failed claim (a releasable refusal whose release did not land) ->
// ReleaseFailed; no claim (settled empty) -> Unclaimed.
func autoDriveHeadMovedNote(settled mergeDispatchLedgerOutcome, merr error) string {
	switch {
	case settled == mergeDispatchRelease:
		return autoDriveNoteHeadMoved
	case settled == mergeDispatchUncertain && classifyMergeDispatchOutcome(merr) == mergeDispatchUncertain:
		return autoDriveNoteHeadMovedBasisHeld
	case settled == mergeDispatchUncertain:
		return autoDriveNoteHeadMovedReleaseFailed
	}
	return autoDriveNoteHeadMovedUnclaimed
}

// delegatedBlockingConcernHold is the delegated may_merge arm's leg (d)
// (#5045), run INSIDE the merge-intent lock after the queue-ownership check
// and before the dispatch tail. The evaluator's gates_resolved_ci_green read
// the run's own ledger before the lock and never ran the child-slice
// reconcile, so an uncopied succeeded-child HIGH, or a HIGH raised between
// that read and the lock, would otherwise reach the merger. It evaluates
// openBlockingConcernIDs (the predicate's leg (d), reconcile included): an
// open HIGH or first_officer concern is observe-only naming the ids, and a
// reconcile or ledger-read failure is observe-only too (fail closed); the
// merger is never called on either. It answers observe-only, not
// decision_required: the reconcile has put any copy on the run's ledger, so
// the next tick's evaluator sees the open concern and the existing knobs
// (fix-up routing, or nothing met) take over. An unwired concern repository
// skips the leg with one WARN (no ledger exists to read).
func (s *Server) delegatedBlockingConcernHold(ctx context.Context, runRow *run.Run) (AutoDriveOutcome, bool) {
	if s.cfg.ConcernRepo == nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "auto-drive: no concern repository is wired; the blocking-concern hold is skipped",
			slog.String("run_id", runRow.ID.String()))
		return AutoDriveOutcome{}, false
	}
	ids, blockErr := s.openBlockingConcernIDs(ctx, runRow)
	if blockErr != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "auto-drive: may_merge met but blocking concerns are unreadable or unreconciled; observe-only",
			slog.String("run_id", runRow.ID.String()), slog.String("error", blockErr.Error()))
		return observeOnly("blocking concerns could not be read or reconciled (fail-closed); observe-only"), true
	}
	if len(ids) == 0 {
		return AutoDriveOutcome{}, false
	}
	s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo, "auto-drive: may_merge met but an open blocking concern holds the merge; observe-only",
		slog.String("run_id", runRow.ID.String()), slog.String("concern_ids", strings.Join(ids, ",")))
	return observeOnly("blocking concern open (high severity or first_officer provenance): " + strings.Join(ids, ", ") +
		"; " + blockingConcernHoldNextStep + "; observe-only"), true
}

// delegatedMergeLocked is delegatedMergeUnderLock's fn: the ownership check,
// then the shared acceptance-gated dispatch tail, translated to the delegated
// arm's outcome. ctx is the lock fn's context.
func (s *Server) delegatedMergeLocked(ctx context.Context, runRow *run.Run, stages []*run.Stage, merger GitHubMerger, gate mergeCandidateGateResult) (AutoDriveOutcome, error) {
	owned, oerr := s.mergeQueueOwnsMerge(ctx, runRow.ID)
	if oerr != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "auto-drive: may_merge met but merge-queue ownership is unreadable; observe-only",
			slog.String("run_id", runRow.ID.String()), slog.String("error", oerr.Error()))
		return observeOnly(autoDriveNoteQueueUnreadable), nil
	}
	if owned { // ADR-093 D2: the queue owns the merge; the merger is never called
		s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo, "auto-drive: may_merge met but the merge queue owns this run's merge; observe-only",
			slog.String("run_id", runRow.ID.String()))
		return observeOnly(autoDriveNoteQueueOwnsMerge), nil
	}
	// #5045: leg (d), the blocking-concern hold, after the ownership check
	// and BEFORE the dispatch tail, inside this lock.
	if out, held := s.delegatedBlockingConcernHold(ctx, runRow); held {
		return out, nil
	}
	// #4397: the gate's admitted live head rides into the pre-merge
	// republish so the required check lands where the merge will.
	outcome, gateState, settled, derr := s.dispatchAcceptanceGatedMergeSettled(ctx, runRow, stages, merger, gate.HeadSHA)
	switch outcome {
	case mergeDispatchAcceptanceNotReady:
		s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo, "auto-drive: may_merge met but acceptance gate not passed; observe-only",
			slog.String("run_id", runRow.ID.String()),
			slog.String("acceptance_gate_state", gateState),
			slog.Bool("acceptance_read_error", derr != nil))
		return observeOnly("acceptance gate not passed (fail-closed); observe-only"), nil
	case mergeDispatchNoMerger:
		s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo, "auto-drive: may_merge met but no merge client configured; observe-only",
			slog.String("run_id", runRow.ID.String()))
		return observeOnly("merge seam unconfigured (fail-closed); observe-only"), nil
	case mergeDispatchAlreadyClaimed:
		s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo, "auto-drive: may_merge met but a merge dispatch is already claimed for this run; the forge was not called",
			slog.String("run_id", runRow.ID.String()))
		return observeOnly(autoDriveNoteAlreadyClaimed), nil
	case mergeDispatchUnclaimed:
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "auto-drive: may_merge met but the merge dispatch could not be claimed; observe-only",
			slog.String("run_id", runRow.ID.String()), slog.String("error", derr.Error()))
		return observeOnly(autoDriveNoteDispatchUnclaimed), nil
	case mergeDispatchApprovalNotQualified:
		return observeOnly(autoDriveNoteApprovalNotQualified), nil
	case mergeDispatchRepositoryAllStop:
		// ADR-151 D5 (#5710): refused before the fold and the claim; the
		// next tick re-reads the stop, so the drive loop resumes by itself
		// after the last binding release.
		if derr != nil {
			s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "auto-drive: may_merge met but the repository all stop is unreadable; refusing (fail closed), observe-only",
				slog.String("run_id", runRow.ID.String()), slog.String("repo", runRow.Repo), slog.String("error", derr.Error()))
			return observeOnly(autoDriveNoteRepositoryAllStopUnavailable), nil
		}
		s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo, "auto-drive: may_merge met but a repository all stop is engaged; observe-only",
			slog.String("run_id", runRow.ID.String()), slog.String("repo", runRow.Repo))
		return observeOnly(autoDriveNoteRepositoryAllStop), nil
	case mergeDispatchAuthorizationUnrecorded:
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "auto-drive: may_merge met but merge_queue_authorized could not be recorded; observe-only",
			slog.String("run_id", runRow.ID.String()), slog.String("error", derr.Error()))
		return observeOnly(autoDriveNoteAuthorizationUnrecorded), nil
	case mergeDispatchHeadMoved:
		// derr is the forge's head-mismatch refusal, carried for this log and
		// for the note's basis-versus-release split. claim_outcome is the
		// SETTLE outcome (the ledger state the claim was left in, #4749),
		// never a re-derived classification: a released claim lets the next
		// tick re-gate at the new head, a dispatch_failed one keeps every
		// later tick observe-only (already claimed) until reconciliation or
		// the operator re-arm. The returned note follows that same settle
		// outcome (#4683, autoDriveHeadMovedNote).
		basis := mergeHeadMovedBasis(derr)
		claimOutcome := string(settled)
		if claimOutcome == "" {
			claimOutcome = "not_claimed"
		}
		s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo,
			"auto-drive: the forge refused the head-pinned merge because the pull request head moved; observe-only (a released claim re-gates at the new head next tick; a dispatch_failed claim holds until reconciliation or the operator re-arm)",
			slog.String("run_id", runRow.ID.String()), slog.String("head_sha", gate.HeadSHA),
			slog.String("pinned_to", mergeHeadMovedSubject(gate.HeadSHA, forgeApprovalFolded(runRow))),
			slog.String("refusal_basis", basis), slog.Bool("forge_guarantees_nothing_applied", mergeHeadMovedNothingApplied(basis)),
			slog.String("claim_outcome", claimOutcome),
			slog.String("error", derr.Error()))
		return observeOnly(autoDriveHeadMovedNote(settled, derr)), nil
	case mergeDispatchNotMergeReadyPreClaim, mergeDispatchNotMergeReady:
		// #4676: observe-only, nil error; the note and the structured
		// merge_not_ready object follow the claim outcome.
		claimOutcome := autoDriveClaimOutcomePreClaim
		if outcome == mergeDispatchNotMergeReady {
			claimOutcome = autoDriveNotMergeReadyClaimOutcome(settled)
		}
		s.logNotMergeReady(ctx, runRow, gate.HeadSHA, derr, claimOutcome)
		nmr, resumable, blockedBy, _ := notMergeReadyOf(derr)
		state := ""
		conflicting := false
		if nmr != nil {
			state, conflicting = nmr.MergeableState, nmr.Conflicting
		}
		out := observeOnly(autoDriveMergeNotReadyNote(claimOutcome, state, blockedBy, conflicting, resumable))
		out.MergeNotReady = &AutoDriveMergeNotReady{MergeableState: state, Resumable: resumable && !conflicting,
			Conflicting: conflicting, BlockedBy: blockedBy, ClaimOutcome: claimOutcome}
		return out, nil
	case mergeDispatchLandedOnReobserve:
		// #4617: the dispatch errored but the merge landed; acted, no error.
		return AutoDriveOutcome{Acted: true, Action: delegation.ActionMerge, Note: autoDriveNoteMergeLandedOnReobserve}, nil
	case mergeDispatchMethodUnsupported:
		// E93.2 / #4658: refused BEFORE the fold and the claim; derr is the
		// *MergeMethodRefusalError, rendered from its closed-set fields only.
		var ref *MergeMethodRefusalError
		errors.As(derr, &ref)
		s.logMergeMethodRefusal(ctx, runRow, ref,
			"auto-drive: may_merge met but the run's merge method is refused before the claim; observe-only")
		return observeOnly("merge_method_refused (" + ref.Reason + "): " + ref.FieldDetail() +
			"; nothing was claimed and the merger was not called; observe-only"), nil
	}
	if derr != nil {
		// E93.2 / #4658: a dispatch refusal ForgeMerger attributed to the
		// run's merge method names it, built from the refusal's fields only;
		// the log line carries the method attributes and no error text.
		var ref *MergeMethodRefusalError
		if errors.As(derr, &ref) {
			s.logMergeMethodRefusal(ctx, runRow, ref,
				"auto-drive: the forge refused the delegated merge for the run's merge method")
			return AutoDriveOutcome{Action: delegation.ActionMerge, Note: "merge_method_refused: " + ref.FieldDetail()}, derr
		}
		return AutoDriveOutcome{Action: delegation.ActionMerge, Note: "merge dispatch failed"}, derr
	}
	// may_merge DISPATCHES the merge (a head-pinned GitHub dispatch is one
	// synchronous REST merge at the verified head, #4676; an unpinned one
	// enables/queues GitHub auto-merge); it does NOT prove the PR has
	// landed. The settle (pr_merged + run completion) is deliberately left to the existing pull_request-closed webhook /
	// resolveReviewStageOnMerge path that fires when GitHub actually
	// merges — the actor must not record a merge GitHub may still
	// block (failing checks) or defer (queued). Recording pr_merged
	// here would complete the run before the merge is real.
	return AutoDriveOutcome{Acted: true, Action: delegation.ActionMerge, Note: "merge dispatched; webhook settles on merge"}, nil
}

// mergeDispatchOutcome classifies what dispatchAcceptanceGatedMerge decided at
// the shared merge-dispatch tail (E48.7 / #1954) so the delegated may_merge
// arm of AutoDriveRunGate translates it to an observe-only note or an acted
// outcome.
type mergeDispatchOutcome int

const (
	// mergeDispatchAcceptanceNotReady: the acceptance gate is pending / failed
	// (triage) / settled-outcome-unknown, or an acceptance-audit read error —
	// all fail-closed, do NOT merge (ADR-049 decision #6).
	mergeDispatchAcceptanceNotReady mergeDispatchOutcome = iota
	// mergeDispatchNoMerger: the merge seam is unconfigured — fail-closed.
	mergeDispatchNoMerger
	// mergeDispatchMerged: the merge was dispatched through the seam. The
	// returned error, when non-nil, is the seam's own dispatch failure.
	mergeDispatchMerged
	// mergeDispatchAlreadyClaimed: the run already holds a merge-dispatch
	// claim (ADR-093 approval condition D1), so the forge was never called.
	mergeDispatchAlreadyClaimed
	// mergeDispatchUnclaimed: the claim itself failed (the returned error),
	// so the forge was never called — fail-closed.
	mergeDispatchUnclaimed
	// mergeDispatchApprovalNotQualified: the ADR-112 forge-approval fold did
	// not answer approved at the gate head (a moved head, an empty gate head,
	// a snapshot read error, GitLab provider_unsupported and an unparseable
	// spec included): no row, no claim, the merger is never called.
	mergeDispatchApprovalNotQualified
	// mergeDispatchAuthorizationUnrecorded: the fold approved but the
	// merge_queue_authorized append failed (the returned error): no claim.
	mergeDispatchAuthorizationUnrecorded
	// mergeDispatchHeadMoved (#4641): the dispatch was PINNED to a non-empty
	// liveHead and the forge refused it for a head mismatch
	// (forge.ErrMergeConflict). The claim was settled and the returned settle
	// outcome, which the caller's note follows (autoDriveHeadMovedNote), names
	// the ledger state (released, dispatch_failed, or empty when unclaimed).
	// The returned error is that refusal: the caller is observe-only, never
	// "merge dispatch failed".
	mergeDispatchHeadMoved
	// mergeDispatchMethodUnsupported (E93.2 / #4658): staticMergeMethodRefusal
	// refused the run's merge method (its forge family cannot apply it per
	// merge request, or its admission spec does not parse) AFTER the
	// acceptance and nil-merger checks and BEFORE the forge-approval fold, the
	// republish and the claim: no row, no claim, the merger is never called.
	// The returned error is the *MergeMethodRefusalError.
	mergeDispatchMethodUnsupported
	// mergeDispatchLandedOnReobserve (#4617): the merge dispatch errored, but
	// the observe-before-settle (delegatedMergeLanded) reads the pull request
	// merged. Any claim stays dispatched (the merge landed), no
	// merge_dispatch_settled row is written and the returned error is nil:
	// the caller reports acted, never "merge dispatch failed".
	mergeDispatchLandedOnReobserve
	// mergeDispatchNotMergeReadyPreClaim (#4676): the pinned readiness
	// pre-read refused (not merge-ready, or a conflict) BEFORE the claim:
	// nothing was merged, armed or claimed. The returned error is the
	// refusal; the caller is observe-only.
	mergeDispatchNotMergeReadyPreClaim
	// mergeDispatchNotMergeReady (#4676): the claimed pinned dispatch's leaf
	// refused as not merge-ready (forge.ErrPullRequestNotMergeReady) and the
	// claim was settled; the note follows the settle outcome.
	mergeDispatchNotMergeReady
	// mergeDispatchRepositoryAllStop (ADR-151 D5, #5710): a repository all
	// stop binds the run's repository, or the stop read failed (the returned
	// error; fail closed). Refused AFTER the acceptance, nil-merger and
	// merge-method checks and BEFORE the forge-approval fold (so no
	// merge_queue_authorized row), pinnedMergeReadiness, the republish and
	// ClaimMergeDispatch: nothing is recorded, claimed or merged.
	mergeDispatchRepositoryAllStop
)

// Delegated may_merge notes for a repository all stop. Neither names the
// stop's reason or owner: the note reaches run-bound readers.
const (
	autoDriveNoteRepositoryAllStop = "repository_all_stop: a repository all stop is engaged on this run's repository (ADR-151 D5); " +
		"nothing was claimed and the merger was not called; observe-only until every binding stop is released (fishhawk_all_stop)"
	autoDriveNoteRepositoryAllStopUnavailable = "repository_all_stop_unavailable: the repository all stop record could not be read, " +
		"so the merge is refused (fail closed); nothing was claimed and the merger was not called; observe-only"
)

// logMergeMethodRefusal logs a merge-method refusal with its closed-set fields
// only — never the refusal's Cause or any error text (E93.2 / #4658).
func (s *Server) logMergeMethodRefusal(ctx context.Context, runRow *run.Run, ref *MergeMethodRefusalError, msg string) {
	s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo, msg,
		slog.String("run_id", runRow.ID.String()),
		slog.String("merge_method", ref.Method),
		slog.String("merge_method_source", ref.Source),
		slog.String("reason", ref.Reason),
		slog.Any("allowed_merge_methods", ref.Allowed))
}

// dispatchAcceptanceGatedMerge is the shared merge-dispatch tail extracted from
// AutoDriveRunGate's may_merge arm (E48.7 / #1954): it confirms the acceptance
// gate admits a merge (ADR-049 decision #6 — passed / not-declared /
// skipped-out-of-scope / not-validated / arbitrated / undecidable proceed;
// pending / un-arbitrated failed / outcome-unknown and a read
// error are all fail-closed), fails closed on a nil merger BEFORE any dispatch,
// and otherwise dispatches the merge through the seam.
//
// Returns the classified outcome, the acceptance gate state (for logging /
// error detail), and — only on mergeDispatchMerged and mergeDispatchHeadMoved
// — the seam's dispatch error; on mergeDispatchMethodUnsupported the error is
// the pre-claim *MergeMethodRefusalError (E93.2 / #4658: the run's forge
// family cannot apply its declared merge method, or its admission spec does
// not parse — refused before the fold, the republish and the claim).
// On mergeDispatchAcceptanceNotReady the returned error is the acceptance-audit
// read error (nil when the gate is simply not-passed rather than unreadable),
// so the caller can distinguish an evidence hole from a read failure.
//
// Its one caller is the delegated may_merge arm, which runs it under the run's
// merge-intent lock (delegatedMergeUnderLock). handleMergeRun carries its own
// inline tail (merge_run.go) and merge-on-pass its own pinned merge
// (merge_queue_merge.go).
//
// It does NOT run the merge overlap guard (E83.61 / #4119): the delegated
// may_merge arm evaluates it BEFORE this tail via mergeOverlapAutoDriveHold
// (#4582).
//
// Approval condition D1 (ADR-093 slice 2, E87.5 / #4296): after the
// republish and BEFORE the forge, it claims the run's ONE merge dispatch on
// the merge-dispatch ledger (path delegated). An existing claim (the queue's,
// the inline merge_run's or an earlier delegated dispatch, dispatched or
// dispatch_failed) is mergeDispatchAlreadyClaimed and a claim error is
// mergeDispatchUnclaimed: the merger is never called on either. A dispatch
// that fails after the claim is classified once (classifyMergeDispatchOutcome):
// a refusal the forge guarantees applied nothing releases the claim (a typed
// refusal; for a head mismatch only the precheck and rest_sha bases, never
// graphql_reread or an empty or unrecognised basis, #4749), anything else
// moves it to dispatch_failed, which only reconciliation or the operator
// re-arm clears.
// Without a wired queue there is no
// ledger and no queue dispatcher to race, so the dispatch proceeds unclaimed.
//
// Observe-before-settle (#4617): on EVERY dispatch error except our own
// checks_pending refusal (forge.ErrPullRequestUnstableStatus, which dispatched
// nothing — the same carve-out as the inline tail's `if !checksPending`), and
// BEFORE the claim is settled, delegatedMergeLanded re-observes whether the
// merge landed. It runs whether or not a D1 claim exists, mirroring the inline
// tail's unconditional re-observe: a pull request that reads merged is a fact
// either way, and the read is paid only on an error path. A landed merge is
// mergeDispatchLandedOnReobserve (acted, nil error): any claim stays
// dispatched and no dispatch_failed row is written; without a wired ledger
// (s.mergeDispatchLedger() == nil) a landed merge still reports acted rather
// than "merge dispatch failed". It is checked before the head-moved mapping,
// so a merge that landed is never reported as head-moved.
//
// Per-call timeouts (#4617, approval condition (f)): the dispatch runs under
// mergeTailMergeCallTimeout (dispatchMergeBounded), the landed read under
// mergeTailForgeReadTimeout and the pre-dispatch republish under
// mergeTailRepublishTimeout. A hung dispatch fails the merge
// ("merge dispatch failed", a claim dispatch_failed); a hung read or republish
// proceeds.
//
// liveHead is the head mergeCandidateGate admitted (mergeCandidateGateResult.
// HeadSHA, E86.57 / #4397): the pre-dispatch republish publishes AT it, the
// claim records it, and (#4641, ADR-112 residual H3) the forge dispatch is
// PINNED to it, so the head the fold judged is the only head that can merge. A
// pinned dispatch the forge refuses for a head mismatch is
// mergeDispatchHeadMoved. Empty (an ungated D7 admit, a merged PR) keeps the
// findHeadSHA resolution, claims at mergeDispatchClaimHeadUnresolved (the
// claim is run-scoped) and dispatches unpinned.
func (s *Server) dispatchAcceptanceGatedMerge(ctx context.Context, runRow *run.Run, stages []*run.Stage, merger GitHubMerger, liveHead string) (mergeDispatchOutcome, string, error) {
	outcome, gateState, _, err := s.dispatchAcceptanceGatedMergeSettled(ctx, runRow, stages, merger, liveHead)
	return outcome, gateState, err
}

// dispatchAcceptanceGatedMergeSettled is dispatchAcceptanceGatedMerge also
// returning settleMergeDispatchClaim's outcome for a claimed dispatch that
// failed ("" when no claim was settled), so the delegated arm reports the
// claim state the ledger was LEFT in (#4749) rather than re-deriving it.
func (s *Server) dispatchAcceptanceGatedMergeSettled(ctx context.Context, runRow *run.Run, stages []*run.Stage, merger GitHubMerger, liveHead string) (mergeDispatchOutcome, string, mergeDispatchLedgerOutcome, error) {
	gateState, gerr := s.acceptanceGateState(ctx, runRow, stages)
	// The admitted set is the SHARED acceptanceGateAdmitsMerge predicate (E66.37
	// / #2474), so the delegated merge and the operator merge endpoint cannot
	// drift. #1877: an out-of-scope skip is a legitimate terminal disposition
	// equivalent to a recorded outcome. #2347: so is a not_validated verdict —
	// the short-circuit settled the stage having verified zero criteria, which is
	// honest-but-mergeable, not a block. #2474: so is an ARBITRATED failed
	// verdict — this widens what a DELEGATED may_merge can land, deliberately:
	// the arbitration itself is operator-only and run-bound-token-forbidden, so
	// the operator decision remains the gating act. #2512: so is an UNDECIDABLE
	// verdict — the stage ran and reported at least one row it could not decide
	// with nothing failing, which is honest-but-mergeable exactly like #2347's
	// not_validated and, unlike an arbitrated failure, needs no operator act to
	// clear. A read error (gerr != nil) admits nothing — fail-closed.
	acceptanceMergeOK := gerr == nil && acceptanceGateAdmitsMerge(gateState)
	if !acceptanceMergeOK {
		return mergeDispatchAcceptanceNotReady, gateState, "", gerr
	}
	if merger == nil {
		return mergeDispatchNoMerger, gateState, "", nil
	}
	// E93.2 / #4658: the pre-claim merge-method refusal, AFTER the acceptance
	// and nil-merger checks and BEFORE the forge-approval fold (so no
	// merge_queue_authorized row), the republish and the claim.
	if ref := staticMergeMethodRefusal(runRow); ref != nil {
		return mergeDispatchMethodUnsupported, gateState, "", ref
	}
	// ADR-151 D5 (#5710): a repository all stop refuses the delegated merge
	// BEFORE the forge-approval fold (no merge_queue_authorized row),
	// pinnedMergeReadiness, the republish and ClaimMergeDispatch. A read
	// failure refuses too (fail closed), carrying the read error.
	if stops, aerr := s.repositoryAllStop(ctx, runRow.AccountID, runRow.Repo); aerr != nil || len(stops) > 0 {
		return mergeDispatchRepositoryAllStop, gateState, "", aerr
	}
	// ADR-112 (#4619): the ONE forge-approval fold at the gate's verified
	// head, AFTER the acceptance and nil-merger checks and BEFORE the
	// republish and the claim. An empty liveHead folds undetermined
	// (head_unknown, H1). A gate-less run makes no fold read.
	if outcome, aerr := s.delegatedForgeApproval(ctx, runRow, liveHead); outcome != mergeDispatchMerged {
		return outcome, gateState, "", aerr
	}
	// E64.42 / #3159: recompute and republish fishhawk_audit_complete
	// immediately BEFORE the dispatch, the same control handleMergeRun
	// (merge_run.go) carries on the operator path. A fix-up push publishes
	// `in_progress` against the new head and nothing is guaranteed to
	// recompute between that synchronize and this merge; now that the check is
	// REQUIRED, GitHub refuses to queue the merge while it is in_progress.
	//
	// Placement: AFTER acceptanceGateAdmitsMerge and AFTER the nil-merger
	// fail-closed return, so neither refusal path pays for a publish, and a
	// genuinely mid-flight run is refused by the acceptance gate before a
	// recompute could report pending. Best-effort: never unwinds the dispatch.
	// The returned Result is the operator-merge endpoint's affordance (it names
	// the blocking stage in its 409 body); this delegated arm has no 409 to
	// enrich, so it discards it.
	//
	// E86.57 / #4397, #4440: the publish targets liveHead, the head the merge
	// will land, because findHeadSHA cannot resolve a conflict-resolution,
	// base-advance or operator-vouched head (mirror of handleMergeRun).
	//
	// #4676: the pinned readiness pre-read runs FIRST (pinnedMergeReadiness),
	// after the fold and BEFORE this republish and the claim, with the same
	// Z2 existing-claim probe: an existing claim falls through to the claim
	// below, whose !claimed branch answers mergeDispatchAlreadyClaimed. A
	// non-resumable refusal skips the republish; a resumable one republishes
	// first. A NotMergeReadyError refusal is mergeDispatchNotMergeReadyPreClaim
	// with nothing claimed; an unstable refusal keeps today's error (CC5),
	// only no claim is taken.
	ledger := s.mergeDispatchLedger()
	var claimReader mergeDispatchClaimReader
	if ledger != nil {
		claimReader = ledger
	}
	ready := s.pinnedMergeReadiness(ctx, runRow, liveHead, claimReader)
	if ready.Refusal == nil || ready.Resumable {
		_, _ = s.republishAuditCheckBeforeMergeAtHead(ctx, runRow.ID, liveHead)
	}
	if ready.Refusal != nil {
		if errors.Is(ready.Refusal, forge.ErrPullRequestNotMergeReady) {
			return mergeDispatchNotMergeReadyPreClaim, gateState, "", ready.Refusal
		}
		return mergeDispatchMerged, gateState, "", ready.Refusal
	}
	claimed := false
	var claim mergequeue.DispatchClaim
	if ledger != nil {
		claimHead := liveHead
		if claimHead == "" {
			claimHead = mergeDispatchClaimHeadUnresolved
		}
		var cerr error
		claim, claimed, cerr = ledger.ClaimMergeDispatch(ctx, runRow.ID, mergequeue.DispatchPathDelegated, claimHead)
		if cerr != nil {
			return mergeDispatchUnclaimed, gateState, "", cerr
		}
		if !claimed { // ADR-093 D1: a merge dispatch is already claimed; never call the forge
			if claim.State == mergequeue.DispatchFailed {
				s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
					"auto-drive: the run's merge dispatch is dispatch_failed; observe-only until reconciliation or the operator re-arm",
					slog.String("run_id", runRow.ID.String()), slog.String("claim_path", claim.Path),
					slog.String("failure_cause", claim.FailureCause))
			}
			return mergeDispatchAlreadyClaimed, gateState, "", nil
		}
	}
	merr := dispatchMergeBounded(ctx, merger, runRow, liveHead)
	// #4617 observe-before-settle: every dispatch error but our own
	// checks_pending refusal re-observes BEFORE the settle, claim or no claim.
	if merr != nil && !errors.Is(merr, forge.ErrPullRequestUnstableStatus) && s.delegatedMergeLanded(ctx, runRow) {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo,
			"auto-drive: the delegated merge dispatch errored but the pull request reads merged; any merge-dispatch claim stays dispatched",
			slog.String("run_id", runRow.ID.String()), slog.Bool("claimed", claimed), slog.String("error", merr.Error()))
		return mergeDispatchLandedOnReobserve, gateState, "", nil
	}
	var settled mergeDispatchLedgerOutcome
	if merr != nil && claimed {
		// Ruling R1: release when the forge applied nothing, else
		// dispatch_failed; recorded on a non-cancellable bounded context.
		settled = s.settleMergeDispatchClaim(ctx, ledger, claim, merr)
	}
	if liveHead != "" && errors.Is(merr, forge.ErrMergeConflict) {
		return mergeDispatchHeadMoved, gateState, settled, merr
	}
	// #4676: the pinned leaf refused before any PUT because GitHub does not
	// report the PR merge-ready (a conflict included); the claim was
	// settled (released, or dispatch_failed when the release did not land).
	// After the head-moved mapping; it never matches a merge-method refusal.
	// An unstable NotMergeReadyError keeps today's error (CC5).
	if errors.Is(merr, forge.ErrPullRequestNotMergeReady) && !isNotMergeReadyUnstable(merr) {
		return mergeDispatchNotMergeReady, gateState, settled, merr
	}
	return mergeDispatchMerged, gateState, settled, merr
}

// delegatedMergeLanded reports whether the run's pull request reads merged,
// for the delegated observe-before-settle (#4617). SIDE-EFFECT-FREE: it
// appends no merge_observation_recorded row (the queue path's observedMerged
// posture, unlike the inline observe rung). The cheap chain read
// (runPRObservablyMerged, skipped with no audit repository) goes first, where
// a read error is no evidence; then one bounded forge read
// (observeForgeMergeBounded), true only on obsForgeOK (merged with a merge
// commit SHA and merged_at). Every uncertainty is false, so the caller falls
// through to its fail-closed settle.
func (s *Server) delegatedMergeLanded(ctx context.Context, runRow *run.Run) bool {
	if s.cfg.AuditRepo != nil {
		if merged, err := s.runPRObservablyMerged(ctx, runRow.ID); err == nil && merged {
			return true
		}
	}
	_, reason, _ := s.observeForgeMergeBounded(ctx, runRow)
	return reason == obsForgeOK
}

// delegatedForgeApproval runs the delegated arm's ADR-112 fold and evidence
// write. mergeDispatchMerged means proceed (approved, or no gate declared);
// any other outcome is observe-only with nothing recorded.
func (s *Server) delegatedForgeApproval(ctx context.Context, runRow *run.Run, liveHead string) (mergeDispatchOutcome, error) {
	d, ferr := s.forgeApprovalFold(ctx, runRow, liveHead)
	if ferr != nil {
		d = d.undetermined(forgeApprovalReasonSnapshotUnreadable, "the forge review snapshot could not be read", ferr)
	}
	if !d.approved() {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo, "auto-drive: may_merge met but no qualifying forge approval covers the verified head; observe-only",
			slog.String("run_id", runRow.ID.String()), slog.String("fold", d.Result), slog.String("reason", d.Reason),
			slog.String("detail", d.Detail))
		return mergeDispatchApprovalNotQualified, nil
	}
	if !d.Declared {
		return mergeDispatchMerged, nil
	}
	if delegatedPublicationMerge(runRow, d) {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo, "auto-drive: an app-opened human-led pull request admits no delegated merge (ADR-180); observe-only",
			slog.String("run_id", runRow.ID.String()))
		return mergeDispatchApprovalNotQualified, nil
	}
	if _, aerr := s.writeMergeQueueAuthorized(ctx, runRow, d, forgeApprovalAuthorization{Path: mergequeue.DispatchPathDelegated}); aerr != nil {
		return mergeDispatchAuthorizationUnrecorded, aerr
	}
	return mergeDispatchMerged, nil
}

// evaluateRunDelegation resolves the run's effective delegation Result
// in-process via the same Evaluator path buildDelegationPayload uses
// (read-only). Returns ok=false on ANY failure — missing repositories,
// no cached spec, a parse failure, the workflow absent from the spec, a
// malformed campaign override, or an evaluation error — so the caller
// fails closed. A successful call with no effective operator_agent block
// returns (nil, wf, true): the caller treats a nil Result as
// nothing-delegated / observe-only.
//
// campaignOverride is the campaign-level operator_agent block bytes
// (E25.12). Empty/nil falls through to the workflow contract; well-formed
// bytes resolve as the effective block WHOLESALE; malformed bytes fail
// CLOSED (ok=false) so the actor never auto-acts through an unparseable
// override.
func (s *Server) evaluateRunDelegation(ctx context.Context, runRow *run.Run, campaignOverride []byte) (*delegation.Result, spec.Workflow, bool) {
	if s.cfg.RunRepo == nil || s.cfg.ConcernRepo == nil || s.cfg.AuditRepo == nil {
		return nil, spec.Workflow{}, false
	}
	if len(runRow.WorkflowSpec) == 0 {
		return nil, spec.Workflow{}, false
	}
	parsed, err := spec.ParseBytes(runRow.WorkflowSpec)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "auto-drive: parse workflow spec failed; observe-only",
			slog.String("run_id", runRow.ID.String()), slog.String("error", err.Error()))
		return nil, spec.Workflow{}, false
	}
	wf, found := parsed.Workflows[runRow.WorkflowID]
	if !found {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "auto-drive: workflow not in cached spec; observe-only",
			slog.String("run_id", runRow.ID.String()), slog.String("workflow_id", runRow.WorkflowID))
		return nil, spec.Workflow{}, false
	}
	override, ok := parseCampaignOverride(campaignOverride)
	if !ok {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "auto-drive: parse campaign operator_agent override failed; observe-only",
			slog.String("run_id", runRow.ID.String()))
		return nil, wf, false
	}
	// The escalation resolver is REQUIRED at construction (E53.4 / #2227).
	// THIS is the site that would otherwise evaluate UNCLAMPED: the auto-drive
	// gate acts without an operator in the loop, so an unclamped matrix here
	// would auto-approve or auto-merge a change a fired `max_autonomy: low`
	// escalation had restricted — the silent control failure the
	// required-at-construction resolver exists to close. A constructor error
	// reuses this function's existing observe-only degradation.
	ev, err := delegation.NewEvaluator(s.cfg.RunRepo, s.cfg.ConcernRepo, s.cfg.AuditRepo, s.escalationResolver())
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "auto-drive: build delegation evaluator failed; observe-only",
			slog.String("run_id", runRow.ID.String()), slog.String("error", err.Error()))
		return nil, wf, false
	}
	res, err := ev.Evaluate(ctx, runRow, &wf, override)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "auto-drive: delegation evaluate failed; observe-only",
			slog.String("run_id", runRow.ID.String()), slog.String("error", err.Error()))
		return nil, wf, false
	}
	return res, wf, true
}

// parseCampaignOverride decodes the campaign-level operator_agent override
// bytes the campaign driver threads from the campaign row (E25.12 / #1451).
// Empty/nil bytes mean NO override — ok=true with a nil block, so the run
// falls through to its workflow contract (the unchanged-behavior path).
// Well-formed JSON yields the parsed block. Malformed bytes (or an unknown
// field — defensive belt-and-suspenders over the create-time
// DisallowUnknownFields validation) return ok=false so the caller fails
// closed to observe-only rather than auto-acting through an unparseable
// contract.
func parseCampaignOverride(raw []byte) (*spec.OperatorAgent, bool) {
	if len(raw) == 0 {
		return nil, true
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var oa spec.OperatorAgent
	if err := dec.Decode(&oa); err != nil {
		return nil, false
	}
	return &oa, true
}

// PageEventCrewEscalation is the crew-escalation page token (E77.6 / #3740).
//
// It is DELIBERATELY NOT a spec.PageEvent* constant and lives in the SERVER
// package: a crew disagreement the captain has not ruled on pages at EVERY
// autonomy tier, `low` included, and routing it through `page_human_on` would
// make that a CONFIGURATION rather than a structural property — spec's
// expandTier(TierLow) expands to an EMPTY page list, so a tier-sourced token
// would be dropped at exactly the tier the issue names. Because the token is
// not a spec constant it cannot appear in any `page_human_on` /
// `must_page_human` list at all, so the non-delegable page_human_on contract is
// unchanged and no schema or v2autonomy edit is needed.
//
// issuecomment.campaignGatePagedPhrase keys its crew-escalation arm on this
// literal value; TestCrewEscalationPageIsNotSourcedFromTierExpansion binds the
// two sides.
const PageEventCrewEscalation = "crew_escalation"

// activePageEvent returns the page event that is CURRENTLY active at the run's
// gate: the unconditional crew-escalation token (E77.6 / #3740), else one of
// the CONFIGURED res.MustPageHuman events. Only events with an observable v0
// detector are recognised; an event in MustPageHuman with no active state
// returns "". Detection is fail-toward-paging: when in doubt the actor pages
// (refuses to act) rather than auto-acting through a must_page condition.
//
// The crew-escalation check is checked FIRST and OUTSIDE the MustPageHuman loop
// on purpose: it must fire whatever the resolved delegation matrix contains, so
// an `autonomy: low` run — whose expanded page list is EMPTY — still pages. That
// widens this function's contract from "returns a configured must_page_human
// event" to "returns a configured must_page_human event, or the unconditional
// crew-escalation token"; see docs/METHODOLOGY.md.
func (s *Server) activePageEvent(ctx context.Context, runRow *run.Run, wf *spec.Workflow, res *delegation.Result, open []*concern.Concern) string {
	if s.crewEscalationOpen(ctx, runRow) {
		return PageEventCrewEscalation
	}
	for _, pe := range res.MustPageHuman {
		switch pe {
		case spec.PageEventReviewerReject, spec.PageEventGatingReviewerReject:
			if s.gatingImplementRejectPresent(ctx, runRow, wf) {
				return pe
			}
		case spec.PageEventRequirementArbitration:
			if requirementArbitrationOpen(open) {
				return pe
			}
		}
	}
	return ""
}

// crewEscalationOpen reports whether the run carries a crew disagreement the
// captain has not ruled on yet (E77.6 / #3740) — either
//
//   - a crew_message_escalated entry (a thread's reject-and-reply round bound
//     was exhausted) whose thread ROOT holds no terminal disposition of its own —
//     the rejections that exhausted the bound are rounds of the disagreement, not
//     rulings on it, or
//   - a SENT root `escalation` message with no terminal disposition of its own.
//
// Derived from the run's CHAIN, not the derived crew_messages table, for the
// same reason countThreadRejections is: truncating the projection must not clear
// a page. `accepted` and `rejected` are the captain's two rulings and are
// terminal here; `expired` is NOT — an escalation nobody answered still needs a
// human, which is the whole point of the page.
//
// Posture, matching gatingImplementRejectPresent: an audit read error fails
// TOWARD paging (returns true) rather than letting the auto-driver act through
// an unread escalation. An UNCONFIGURED audit repository returns false — with no
// audit repository no crew message can exist at all, so that is structural
// absence, not doubt.
func (s *Server) crewEscalationOpen(ctx context.Context, runRow *run.Run) bool {
	if s.cfg.AuditRepo == nil {
		return false
	}
	warn := func(category string, err error) {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "auto-drive: list crew-message entries failed; fail-toward-paging",
			slog.String("run_id", runRow.ID.String()),
			slog.String("category", category), slog.String("error", err.Error()))
	}
	disposed, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runRow.ID, crewmessage.CategoryDisposed)
	if err != nil {
		warn(crewmessage.CategoryDisposed, err)
		return true
	}
	// ruled is keyed by the ruled message's OWN sent_sequence, never by its
	// thread root: a rejection of a REPLY inside the thread is one round of the
	// disagreement, NOT a ruling on it — keying by thread root would let the very
	// rejections that exhausted the bound mark the escalation resolved. A thread
	// is settled when its ROOT holds a terminal disposition, which is also the
	// message resolveDecidedCrewEscalations folds as the binding ruling, so the
	// page and the binding text agree for every reachable writer: the only
	// terminal-disposition writer of an escalation is the user-actor captain
	// endpoint. A hypothetical NON-user terminal disposition would close the page
	// while binding NOTHING (resolveDecidedCrewEscalations folds only a user-actor
	// disposition) — the run continues UNRULED, with that resolver's WARN log as
	// its only signal. That is deliberate: keeping the page open on an
	// already-terminal row would wedge the auto-driver permanently, since the
	// mailbox refuses a second disposition (ErrAlreadyDisposed) and the captain
	// could never rule.
	ruled := make(map[int64]bool, len(disposed))
	for _, e := range disposed {
		var p struct {
			SentSequence int64  `json:"sent_sequence"`
			Disposition  string `json:"disposition"`
		}
		if json.Unmarshal(e.Payload, &p) != nil {
			continue
		}
		if p.Disposition != string(crewmessage.DispositionAccepted) &&
			p.Disposition != string(crewmessage.DispositionRejected) {
			continue
		}
		ruled[p.SentSequence] = true
	}

	escalated, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runRow.ID, crewmessage.CategoryEscalated)
	if err != nil {
		warn(crewmessage.CategoryEscalated, err)
		return true
	}
	for _, e := range escalated {
		var p struct {
			ThreadRootSequence int64 `json:"thread_root_sequence"`
		}
		if json.Unmarshal(e.Payload, &p) != nil {
			// An undecodable escalation entry is still an escalation: page.
			return true
		}
		if !ruled[p.ThreadRootSequence] {
			return true
		}
	}

	sent, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runRow.ID, crewmessage.CategorySent)
	if err != nil {
		warn(crewmessage.CategorySent, err)
		return true
	}
	for _, e := range sent {
		var p struct {
			Message struct {
				Type crewmessage.MessageType `json:"type"`
			} `json:"message"`
			ThreadRootSequence *int64 `json:"thread_root_sequence"`
		}
		if json.Unmarshal(e.Payload, &p) != nil {
			continue
		}
		if p.ThreadRootSequence == nil && p.Message.Type == crewmessage.TypeEscalation && !ruled[e.Sequence] {
			return true
		}
	}
	return false
}

// gatingImplementRejectPresent reports whether the latest implement
// review round carries a reject verdict UNDER gating authority (agent-only
// review). A reject under advisory authority is arbitrable and does not
// page; a gateless stage has no agent-reviewer authority. Reads the audit
// surface directly — the same implement_review_started / implement_reviewed
// rounds the evaluator's reviewRound reads — so the page decision mirrors
// the evaluator's reviewer_reject classification.
func (s *Server) gatingImplementRejectPresent(ctx context.Context, runRow *run.Run, wf *spec.Workflow) bool {
	st := implementSpecStage(wf)
	if st == nil || st.Reviewers == nil {
		return false
	}
	if planreview.ResolveAuthority(*st.Reviewers) != planreview.AuthorityGating {
		return false
	}
	started, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runRow.ID, "implement_review_started")
	if err != nil {
		// Fail TOWARD paging: we have a gating reviewer and cannot confirm the
		// review round is clean, so the actor pages rather than risk
		// auto-acting through an unread reject (matches activePageEvent's
		// "when in doubt the actor pages" contract).
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "auto-drive: list implement_review_started failed; fail-toward-paging",
			slog.String("run_id", runRow.ID.String()), slog.String("error", err.Error()))
		return true
	}
	var latestStarted int64 = -1
	for _, e := range started {
		if e.Sequence > latestStarted {
			latestStarted = e.Sequence
		}
	}
	reviewed, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runRow.ID, "implement_reviewed")
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "auto-drive: list implement_reviewed failed; fail-toward-paging",
			slog.String("run_id", runRow.ID.String()), slog.String("error", err.Error()))
		return true
	}
	for _, e := range reviewed {
		if e.Sequence <= latestStarted {
			continue
		}
		var p planreview.ImplementReviewedPayload
		if json.Unmarshal(e.Payload, &p) != nil {
			continue
		}
		if p.Verdict == planreview.VerdictReject {
			return true
		}
	}
	return false
}

// requirementArbitrationOpen reports whether any open concern is a
// requirement-level disagreement (category "requirement") — a human
// judgment the actor refuses to auto-route, pages on instead.
func requirementArbitrationOpen(open []*concern.Concern) bool {
	for _, c := range open {
		if strings.EqualFold(c.Category, requirementConcernCategory) {
			return true
		}
	}
	return false
}

// emitCampaignGatePaged writes the run-chained campaign_gate_paged
// hand-off entry under id (ActorAgent for the operator-agent subject).
// Best-effort: a failed append logs and never blocks the driver — the
// actor still took no gate action, which is the safe outcome.
func (s *Server) emitCampaignGatePaged(ctx context.Context, runRow *run.Run, id Identity, pageEvent string) {
	if s.cfg.AuditRepo == nil {
		return
	}
	subject := id.Subject
	if subject == "" {
		subject = "anonymous"
	}
	kind := actorKindForSubject(subject)
	payload, _ := json.Marshal(map[string]any{
		"page_event": pageEvent,
		"run_id":     runRow.ID.String(),
		"reason":     "campaign auto-driver refused a must_page_human condition; handing the gate off to a human (E25.7)",
	})
	if _, err := s.cfg.AuditRepo.AppendChained(ctx, audit.ChainAppendParams{
		RunID:        runRow.ID,
		Timestamp:    time.Now().UTC(),
		Category:     CategoryCampaignGatePaged,
		ActorKind:    &kind,
		ActorSubject: &subject,
		Payload:      payload,
	}); err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelError, "auto-drive: emit campaign_gate_paged failed",
			slog.String("run_id", runRow.ID.String()),
			slog.String("page_event", pageEvent),
			slog.String("error", err.Error()))
	}
}

// autoFixup routes every open implement-stage REVIEWER concern back to the
// agent under id via fixupStageAs, defaulting the bounded-pass budget exactly
// as the HTTP handler does. Returns dispatched=false (no error) when the
// double-gate fails — no implement stage, an ineligible state, or no open
// concern to route — so the caller falls to observe-only.
//
// Server-check rows (provenance server_check) are skipped (#5477): they are
// human-only under ADR-084 rule 5 / ADR-143, so their ids never reach
// fixupActionParams.ConcernIDs, stage_fixup_triggered.concern_ids or
// MarkAddressedPending. The actor keeps its own check rather than trusting
// the evaluator's partition alone; on a mixed set it routes only the reviewer
// rows. Their ids are still collected (serverCheck) for the #5390 no-change
// guard, which removes them from the last pass's routed set before comparing
// it with the routable set.
//
// Before the budget arithmetic, the #5390 guard (noChangeRepeatOfOpenSet)
// refuses with a *fixupNoChangeRepeatError when the newest fix-up window on
// the stage routed exactly the routable set and its earliest outcome was
// fixup_no_changes; the guard's audit read errors are returned (fail-closed).
func (s *Server) autoFixup(ctx context.Context, id Identity, runRow *run.Run, stages []*run.Stage, open []*concern.Concern, rule string) (bool, error) {
	impl := implementStage(stages)
	if impl == nil || !fixupEligibleState(impl, stages) {
		return false, nil
	}
	// A class-1 acceptance fix-up deferred for the in-flight implement review
	// round (E72.58 / #4075) owns the next pass: its release routes ONE pass
	// carrying the acceptance obligation and these concerns. Routing here
	// would supersede it and leave the acceptance obligation to a human.
	if s.acceptanceFixupDeferralPending(ctx, runRow.ID) {
		return false, nil
	}
	var selected []planreview.Concern
	var ids, serverCheck []uuid.UUID
	for _, c := range open {
		if c.StageKind != concern.StageKindImplement || c.StageID != impl.ID {
			continue
		}
		if c.IsServerCheck() { // human-only: never auto-routed (#5477)
			serverCheck = append(serverCheck, c.ID)
			continue
		}
		selected = append(selected, planreview.Concern{
			Severity:       planreview.ConcernSeverity(c.Severity),
			Category:       c.Category,
			Note:           c.Note,
			SuggestedPatch: c.SuggestedPatch,
		})
		ids = append(ids, c.ID)
	}
	if len(selected) == 0 {
		return false, nil
	}
	// #5390: never re-route, unchanged, a set whose last pass produced no
	// commit. Placed before the budget and ceiling arithmetic so the more
	// specific decision wins over fixup_budget_exhausted / fixup_ceiling_reached.
	repeat, err := s.noChangeRepeatOfOpenSet(ctx, runRow.ID, impl.ID, ids, serverCheck)
	if err != nil {
		return false, err
	}
	if repeat != nil {
		return false, repeat
	}
	priorPasses, err := s.countFixupPasses(ctx, runRow.ID, impl.ID)
	if err != nil {
		return false, err
	}
	// Routed through the SHARED chokepoint (#3085) rather than the old
	// no-change-only counter, which counted ONLY the #967 signal and so already
	// diverged from the HTTP handler by missing the #1957 category-C refund
	// entirely. The crash count is discarded — the auto-drive path has no 422
	// body to carry it. Pinned by TestAutoFixup_InfraRefundAdmitsPass (category
	// C) and TestAutoFixup_CrashRefundAdmitsPass (category A).
	refunded, _, err := s.fixupRefundedPasses(ctx, runRow.ID, impl.ID)
	if err != nil {
		return false, err
	}
	if refunded > priorPasses {
		refunded = priorPasses
	}
	// Credit the hard ceiling for delivered-nothing refunds (#3335), bounded by
	// maxCeilingRefundCredits — the IDENTICAL computation the HTTP handler
	// applies, so the auto-driver's admit decision cannot diverge from the
	// endpoint's (a driver that refuses where the endpoint admits is the #968
	// disagreement class).
	ceilingCredits := refunded
	if ceilingCredits > maxCeilingRefundCredits {
		ceilingCredits = maxCeilingRefundCredits
	}
	// The PR-body-unsatisfiable set (#2782) is unused on the auto-drive path —
	// there is no operator tool result to warn on — so it is discarded; the
	// advisory audit entry is still written inside fixupStageAs.
	if _, _, err := s.fixupStageAs(ctx, id, fixupActionParams{
		StageID: impl.ID,
		Options: run.FixupOptions{
			PriorPassCount:        priorPasses,
			MaxPasses:             defaultMaxFixupPasses + refunded,
			HardCeiling:           defaultFixupCeiling,
			CeilingRefundedPasses: ceilingCredits,
		},
		Selected:       selected,
		ConcernIDs:     ids,
		PriorPasses:    priorPasses,
		RefundedPasses: refunded,
		DelegatedRule:  rule,
	}); err != nil {
		if laterStageAtWork(err) {
			// Wait: the next pass over the run decides again.
			s.logAutoDriveWaits(ctx, runRow.ID, err)
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// serverCheckAwaitingHumanHold answers the route_fixup arm when the evaluator
// flagged Decision.AwaitingHuman (#5477): the settled implement-review round's
// open concerns are all server-check rows, which delegation never routes
// (ADR-084 rule 5 / ADR-143). It re-derives the gate rather than trusting the
// evaluator's read alone, and holds ONLY when every check passes: an implement
// stage exists, it is in a fix-up-eligible state, no class-1 acceptance fix-up
// deferral is pending, and the implement stage has at least one open concern,
// all of them server-check. Then it returns decision_required
// server_check_awaiting_human for route_fixup. Any failed check returns
// held=false and the pass falls through unchanged (observe-only). Nothing is
// appended and no fix-up budget is spent either way; the campaign driver's
// trackDecision records the marker.
func (s *Server) serverCheckAwaitingHumanHold(ctx context.Context, runRow *run.Run, stages []*run.Stage, open []*concern.Concern) (AutoDriveOutcome, bool) {
	impl := implementStage(stages)
	if impl == nil || !fixupEligibleState(impl, stages) {
		return AutoDriveOutcome{}, false
	}
	if s.acceptanceFixupDeferralPending(ctx, runRow.ID) {
		return AutoDriveOutcome{}, false
	}
	var ids []string
	for _, c := range open {
		if c.StageKind != concern.StageKindImplement || c.StageID != impl.ID {
			continue
		}
		if !c.IsServerCheck() {
			return AutoDriveOutcome{}, false
		}
		ids = append(ids, c.ID.String())
	}
	if len(ids) == 0 {
		return AutoDriveOutcome{}, false
	}
	return AutoDriveOutcome{
		DecisionRequired: true,
		DecisionState:    operatorrole.DecisionStateServerCheckAwaitingHuman,
		Action:           delegation.ActionRouteFixup,
		Note: fmt.Sprintf("%d open implement concern(s) [%s] were raised by a server check (provenance server_check) and are human-only (ADR-084 rule 5, ADR-143): a human waives or defers them from the Fishhawk Web UI, or routes them in a non-delegated fix-up; no fix-up was auto-routed",
			len(ids), strings.Join(ids, ", ")),
	}, true
}

// fixupNoChangeRepeatNote is the decision_required note for the #5390
// no-change guard: the count and ids, the fact that nothing was auto-routed,
// and the remedies (E5).
func fixupNoChangeRepeatNote(e *fixupNoChangeRepeatError) string {
	return fmt.Sprintf("the last fix-up pass routed exactly the %d open implement concern(s) [%s] and produced no commit; no fix-up was auto-routed. "+
		"Remedies: re-route ONE sharper concern with fishhawk_fixup_stage and an operator_concern naming the exact change; "+
		"or finish the change on the run branch, fishhawk_vouch_commit it, and THEN close the concerns with fishhawk_resolve_concerns (with evidence), a waive or a defer, because the no-change veto keeps them open; "+
		"or waive or defer them",
		len(e.ConcernIDs), strings.Join(e.ConcernIDs, ", "))
}

// --- mode: report (ADR-066 / #2222) -----------------------------------------

// reportMatrixProposals walks the resolved action matrix for classes at
// `mode: report` and surfaces the FIRST one whose gate is live as a
// run_auto_driven act:"report" attribution row, acting on nothing.
//
// FIRING RULE (the operator's binding ruling on #2222): a report entry fires
// when the gate is LIVE, and additionally requires its condition to be met
// only WHEN A `when` IS DECLARED. A bare `report` entry — which is legal,
// since validation requires `when` for `mode: auto` only — therefore
// surfaces whenever the gate is reachable. That is what report is for:
// naming a proposal the operator may act on. Gating a bare entry behind a
// condition that need not exist would make the mode inert.
//
// IDEMPOTENCY (binding condition 2): the driver keeps polling rather than
// parking, so an unguarded arm would append a row on EVERY poll for as long
// as the gate stayed live — flooding the evidentiary surface operators and
// the verifier read. Emission is therefore keyed on (run, gate occurrence,
// class) and happens AT MOST ONCE per gate occurrence; a subsequent pass
// falls through to the delegated dispatch below.
//
// Every uncertainty skips the class rather than emitting: an extension class
// (no backend-observable gate), a gate that is not live, a declared
// condition that is unmet or not evaluable, an unreadable audit chain (which
// would make the dedupe unanswerable), and an append failure — the last
// logged, never reported as if it had landed.
func (s *Server) reportMatrixProposals(ctx context.Context, runRow *run.Run, id Identity, res *delegation.Result, stages []*run.Stage, open []*concern.Concern) (AutoDriveOutcome, bool) {
	if s.cfg.AuditRepo == nil {
		return AutoDriveOutcome{}, false
	}
	for _, entry := range res.Matrix {
		if entry.Mode != spec.ModeReport {
			continue
		}
		// An EXTENSION class maps to no delegation verb, so no gate state
		// identifies it — it can never be live and never reports. Same
		// fail-closed-by-construction posture the grammar takes at parse time,
		// where `mode: auto` on an extension class is rejected outright.
		action, known := delegation.ActionForClass(entry.Action)
		if !known {
			continue
		}
		occurrence, anchor, live := reportGateOccurrence(action, runRow, stages, open)
		if !live {
			continue
		}
		// Fold a re-occurrence discriminator into the occurrence key so a gate
		// that CLOSED and RE-OPENED (a fresh review round for approve/route_fixup/
		// waive, a subsequent distinct FAILURE of the same stage for retry, a
		// re-becoming-ready merge gate for merge) is a DISTINCT occurrence and
		// re-surfaces the proposal, while a gate that stays continuously live
		// keeps ONE key across polls (at most once per genuine occurrence). This
		// is what keeps a required proposal from being suppressed on a later,
		// materially-changed occurrence of the same gate. The discriminator is
		// dispatched on the ACTION CLASS (reportOccurrenceKey), not on the
		// anchor's type.
		occurrence = s.reportOccurrenceKey(ctx, runRow, action, anchor, occurrence)
		// A declared `when` must be MET. A report entry whose `when` names
		// another class's condition produces no Reports decision at all, so the
		// not-found branch is the same fail-closed skip.
		if entry.Condition != "" {
			d, found := res.Report(action)
			if !found || !d.Met {
				continue
			}
		}
		note := "mode: report — " + action + " proposed at a live gate (no action taken)"
		// Serialize the dedupe-check -> append critical section per run so two
		// concurrent AutoDriveRunGate callers in THIS process (the POST
		// /auto-drive endpoint and the campaign driver) cannot both observe "no
		// row yet" for the same (run, occurrence, class) and both append,
		// duplicating the act:report row (binding condition 2 under concurrency).
		// A cross-PROCESS guarantee needs a DB uniqueness constraint on the row;
		// this closes the realistic single-process race.
		appended, readErr, appendErr := func() (bool, error, error) {
			lock := reportEmitLockFor(runRow.ID)
			lock.Lock()
			defer lock.Unlock()
			emitted, err := s.reportAlreadyEmitted(ctx, runRow, action, occurrence)
			if err != nil {
				return false, err, nil
			}
			if emitted {
				return false, nil, nil
			}
			if err := s.appendRunAutoDrivenReport(ctx, runRow, id, action, entry, occurrence, note); err != nil {
				return false, nil, err
			}
			return true, nil, nil
		}()
		if readErr != nil {
			s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "auto-drive: read run_auto_driven for report dedupe failed; skipping report",
				slog.String("run_id", runRow.ID.String()), slog.String("action", action), slog.String("error", readErr.Error()))
			continue
		}
		if appendErr != nil {
			s.cfg.Logger.LogAttrs(ctx, slog.LevelError, "auto-drive: append run_auto_driven report row failed",
				slog.String("run_id", runRow.ID.String()), slog.String("action", action), slog.String("error", appendErr.Error()))
			continue
		}
		if !appended {
			// Already reported this occurrence — fall through to the next class.
			continue
		}
		return AutoDriveOutcome{Reported: true, Action: action, Note: note}, true
	}
	return AutoDriveOutcome{}, false
}

// reportGateOccurrence answers "is this action's gate live right now, WHICH
// occurrence of it is this, and which STAGE anchors it" — the base identity
// the report row is deduped on. The base occurrence is the gate-bearing stage
// plus its state (or the run, for the run-level merge gate), so one live gate
// reports once while a later gate of the same class reports again. The
// returned anchor stage (nil for the run-level merge gate) lets the caller
// fold a re-open discriminator into the key (reportOccurrenceKey).
//
// Liveness reuses the same evaluator-independent double-gate derivations the
// delegated arms use, so a proposal is only ever surfaced where the
// corresponding action could actually be taken. waive is anchored to the
// stage parked at the approval gate where a waive decision is taken, which
// is also why a run parked at awaiting_input surfaces nothing.
func reportGateOccurrence(action string, runRow *run.Run, stages []*run.Stage, open []*concern.Concern) (string, *run.Stage, bool) {
	switch action {
	case delegation.ActionApprove:
		if gated := gatedReviewStage(stages); gated != nil {
			return stageOccurrence(gated), gated, true
		}
	case delegation.ActionRouteFixup:
		if impl := implementStage(stages); impl != nil && fixupEligibleState(impl, stages) && len(open) > 0 {
			return stageOccurrence(impl), impl, true
		}
	case delegation.ActionWaive:
		if gated := currentApprovalGateStage(stages); gated != nil && len(open) > 0 {
			return stageOccurrence(gated), gated, true
		}
	case delegation.ActionRetry:
		if failed := retryableFailedStage(stages); failed != nil {
			return stageOccurrence(failed), failed, true
		}
	case delegation.ActionMerge:
		if mergeGateReady(runRow, stages) {
			return "run:" + runRow.ID.String() + ":merge_ready", nil, true
		}
	}
	return "", nil, false
}

// stageOccurrence names the BASE identity of a stage-anchored gate: the stage
// plus the state it is parked in. On its own this key treats a gate that
// closes and re-opens into the same state on the same stage (a fix-up round
// trip, or a stage that fails, is retried and fails AGAIN) as the SAME
// occurrence — which would suppress a fresh proposal even after the gate's
// evidence materially changed. That is why reportOccurrenceKey folds a
// per-class re-occurrence discriminator on top of this base: the base holds
// duplicate poll cycles to one row; the discriminator makes a genuine
// re-opening a distinct occurrence.
func stageOccurrence(st *run.Stage) string {
	return "stage:" + st.ID.String() + ":" + string(st.State)
}

// reportOccurrenceKey folds a per-CLASS re-occurrence discriminator into a
// gate's base occurrence key, so every gate class re-surfaces its proposal on
// a genuine re-occurrence while a gate that stays continuously live keeps ONE
// key across polls (a report at most once per genuine occurrence). The
// discriminator is dispatched on the ACTION, not the anchor's type:
//
//   - retry folds the count of the anchored stage's retries (stage_retried +
//     stage_override_retried), the signal that distinguishes one FAILURE of a
//     stage from the next. A failed plan/implement stage previously picked up
//     the review-round fold incidentally, because dispatch keyed on the
//     anchor's TYPE; the retry count is the discriminator that actually tracks
//     a re-occurrence of the failure.
//   - merge folds a ready-transition proxy (the run's approval_submitted
//     count), which advances exactly when a re-closed gate lets the merge gate
//     become ready again (see mergeReadyRoundCount for why this is sound).
//   - every other class (approve / route_fixup / waive) folds the review-round
//     count unchanged.
//
// Every discriminator degrades to the BASE key (via the ok=false arms of its
// counter) on an audit read failure or a zero count, so an unreadable
// discriminator at worst UNDER-emits a re-surfaced proposal — the safe
// direction (silence, never a flood).
func (s *Server) reportOccurrenceKey(ctx context.Context, runRow *run.Run, action string, anchor *run.Stage, base string) string {
	switch action {
	case delegation.ActionRetry:
		if n, ok := s.stageRetryCount(ctx, runRow.ID, anchor); ok {
			return base + ":retry:" + strconv.Itoa(n)
		}
		return base
	case delegation.ActionMerge:
		if n, ok := s.mergeReadyRoundCount(ctx, runRow.ID); ok {
			return base + ":approvals:" + strconv.Itoa(n)
		}
		return base
	default:
		if round, ok := s.reviewRoundCount(ctx, runRow.ID, anchor); ok {
			return base + ":round:" + strconv.Itoa(round)
		}
		return base
	}
}

// stageRetryCount returns how many times the anchored stage has been retried
// (its stage_retried + stage_override_retried audit entries, keyed to the
// stage), and ok=false when the anchor is nil, EITHER read errors, or the
// total is zero. ListForRunByCategory is RUN-scoped, so the count is filtered
// on Entry.StageID — the same stage-keyed filter countFixupPasses uses — so a
// SIBLING stage's retry cannot advance THIS stage's key and emit a second row
// inside one occurrence (the flooding direction). The override-retry category
// counts too: an operator override re-dispatch re-opens the same stage, and
// its next failure is a genuinely-distinct occurrence.
//
// ORDERING (retry.go:492): a stage_retried row is written only AFTER
// run.RetryStage has flipped the stage out of `failed`, so a poll that reads
// count=N also sees a stage that has left `failed` for the Nth time — the
// count and the failed state are coupled by that ordering, and the count
// advances across distinct FAILURES rather than within one continuously-failed
// span. A read failure returning ok=false keeps the BASE key (under-emission).
func (s *Server) stageRetryCount(ctx context.Context, runID uuid.UUID, anchor *run.Stage) (int, bool) {
	if anchor == nil {
		return 0, false
	}
	retried, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, CategoryStageRetried)
	if err != nil {
		return 0, false
	}
	overridden, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, CategoryStageOverrideRetried)
	if err != nil {
		return 0, false
	}
	n := 0
	for _, e := range retried {
		if e.StageID != nil && *e.StageID == anchor.ID {
			n++
		}
	}
	for _, e := range overridden {
		if e.StageID != nil && *e.StageID == anchor.ID {
			n++
		}
	}
	if n == 0 {
		return 0, false
	}
	return n, true
}

// mergeReadyRoundCount returns the run's approval_submitted count as a proxy
// for how many times the merge gate has become ready, and ok=false on a read
// error or a zero count. This is a SOUND ready-transition proxy: mergeGateReady
// requires that NO stage is parked in awaiting_approval, and an
// approval_submitted row can only be appended against a stage that IS parked
// there (both append sites — approvals.go and issue_approval.go via
// findAwaitingApprovalStage — resolve a stage at the approval gate first). So
// the count cannot advance during a continuously-merge-ready window (the
// flooding guarantee holds) and DOES advance across the un-ready/re-ready cycle
// a re-opened gate produces.
//
// RESIDUAL (known limitation): a merge gate that re-becomes ready WITHOUT an
// intervening approval — a gate re-closed by a retry or a fix-up re-dispatch —
// keeps the same key and UNDER-emits. That is the same safe direction the
// review-round fold takes; closing it would need a new audit category recording
// a stage entering/leaving awaiting_approval, and summing today's signals would
// break the flooding guarantee (mergeGateReady ignores failed stages, so a
// stage_retried row can land while the gate is continuously ready). A read
// failure returning ok=false keeps the BASE key (under-emission).
func (s *Server) mergeReadyRoundCount(ctx context.Context, runID uuid.UUID) (int, bool) {
	entries, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, "approval_submitted")
	if err != nil || len(entries) == 0 {
		return 0, false
	}
	return len(entries), true
}

// reviewRoundCount returns the number of review rounds started for the anchor
// stage (the count of its *_review_started audit entries), and ok=false when
// the anchor is nil, its stage type carries no review surface (only plan and
// implement stages do), no round has started, or the audit read fails. A read
// failure returning ok=false keeps the BASE key, which at worst under-emits a
// re-surfaced proposal — the safe direction (silence, never a flood).
func (s *Server) reviewRoundCount(ctx context.Context, runID uuid.UUID, anchor *run.Stage) (int, bool) {
	if anchor == nil {
		return 0, false
	}
	var startedCat string
	switch anchor.Type {
	case run.StageTypePlan:
		startedCat = "plan_review_started"
	case run.StageTypeImplement:
		startedCat = "implement_review_started"
	default:
		return 0, false
	}
	entries, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, startedCat)
	if err != nil || len(entries) == 0 {
		return 0, false
	}
	return len(entries), true
}

// reportEmitStripes bounds the report-emission lock set. A fixed stripe count
// (rather than a per-run map that grows without bound) keeps the lock memory
// constant regardless of how many runs the process ever drives; two unrelated
// runs colliding on a stripe only briefly serialize their (rare) report
// emission, which is harmless.
const reportEmitStripes = 64

var reportEmitMu [reportEmitStripes]sync.Mutex

// reportEmitLockFor returns the stripe mutex guarding a run's report
// dedupe-check -> append critical section. See reportMatrixProposals for why
// the section is serialized.
func reportEmitLockFor(runID uuid.UUID) *sync.Mutex {
	var h uint32
	for _, b := range runID {
		h = h*31 + uint32(b)
	}
	return &reportEmitMu[h%reportEmitStripes]
}

// currentApprovalGateStage returns the lowest-sequence stage parked at an
// approval gate, of any type — the gate at which a waive decision is taken.
func currentApprovalGateStage(stages []*run.Stage) *run.Stage {
	var gated *run.Stage
	for _, st := range stages {
		if st.State != run.StageStateAwaitingApproval {
			continue
		}
		if gated == nil || st.Sequence < gated.Sequence {
			gated = st
		}
	}
	return gated
}

// --- double-gate state derivations (independent of the evaluator) -----------

// gatedReviewStage returns the lowest-sequence stage parked in
// awaiting_approval whose type carries an agent-reviewer surface (plan or
// implement). nil means no auto-approvable gate is open — the approve
// double-gate fails closed.
func gatedReviewStage(stages []*run.Stage) *run.Stage {
	var gated *run.Stage
	for _, st := range stages {
		if st.State != run.StageStateAwaitingApproval {
			continue
		}
		if st.Type != run.StageTypePlan && st.Type != run.StageTypeImplement {
			continue
		}
		if gated == nil || st.Sequence < gated.Sequence {
			gated = st
		}
	}
	return gated
}

func (s *Server) logAutoDriveWaits(ctx context.Context, runID uuid.UUID, err error) {
	s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo, "auto-drive: waits for another stage of the run; observe-only",
		slog.String("run_id", runID.String()), slog.String("error", err.Error()))
}

// implementStage returns the run's implement stage, or nil.
func implementStage(stages []*run.Stage) *run.Stage {
	for _, st := range stages {
		if st.Type == run.StageTypeImplement {
			return st
		}
	}
	return nil
}

// fixupEligibleState reports whether the implement stage is in a state a
// fix-up can re-open from: awaiting_approval (commit-yourself flow) or
// succeeded while a review stage is still open (push_and_open_pr flow).
// Mirrors run.FixupStage's applicability switch so the actor's double-gate
// matches the domain's contract.
//
// A review stage at `pending` is deliberately NOT eligible (#3116).
// run.findOpenReviewStage admits awaiting_approval ALONE, so the pending half
// was unreachable-as-success: every delegated route_fixup taken through it
// ended in ErrFixupNotApplicable, which handleAutoDrive maps to a 500
// auto_drive_dispatch_failed and fishhawk_drive_run treats as a fail-loud stop
// — in a workflow that orders acceptance before review, the NORMAL window. With
// the clause gone autoFixup returns (false, nil) and the driver stays
// observe-only, dispatching acceptance and routing the fix-up once the gate
// really opens. Do not re-add it: the endpoint refuses that state.
func fixupEligibleState(impl *run.Stage, stages []*run.Stage) bool {
	switch impl.State {
	case run.StageStateAwaitingApproval:
		return true
	case run.StageStateSucceeded:
		for _, st := range stages {
			if st.Type == run.StageTypeReview && st.State == run.StageStateAwaitingApproval {
				return true
			}
		}
		return false
	default:
		return false
	}
}

// retryableFailedStage returns the highest-sequence failed stage whose
// recorded failure is retryable (the A/C re-dispatch path the evaluator's
// infra_flake condition is a subset of). nil means the retry double-gate
// fails closed.
func retryableFailedStage(stages []*run.Stage) *run.Stage {
	var failed *run.Stage
	for _, st := range stages {
		if st.State != run.StageStateFailed || st.FailureCategory == nil {
			continue
		}
		reason := ""
		if st.FailureReason != nil {
			reason = *st.FailureReason
		}
		if !run.RetryableFailure(*st.FailureCategory, reason) {
			continue
		}
		if failed == nil || st.Sequence > failed.Sequence {
			failed = st
		}
	}
	return failed
}

// mergeGateReady is the merge double-gate: the run carries an open PR and
// no stage is still parked at an approval gate. Independent of the
// evaluator's gates_resolved_ci_green read so a stale Decision cannot
// drive a merge of a run still awaiting approval.
func mergeGateReady(runRow *run.Run, stages []*run.Stage) bool {
	if runRow.PullRequestURL == nil || *runRow.PullRequestURL == "" {
		return false
	}
	for _, st := range stages {
		if st.State == run.StageStateAwaitingApproval {
			return false
		}
	}
	return true
}

// implementSpecStage returns the workflow's implement stage definition
// (by type), or nil.
func implementSpecStage(wf *spec.Workflow) *spec.Stage {
	for i := range wf.Stages {
		if wf.Stages[i].Type == spec.StageTypeImplement {
			return &wf.Stages[i]
		}
	}
	return nil
}

// AutoDriveMergeNotReady is the structured delegated not-merge-ready outcome
// (#4676, Z4), set on AutoDriveOutcome.MergeNotReady ONLY for a pinned
// not-merge-ready or conflict observe-only outcome (nil on every other).
// fishhawk_drive_run reads it: a resumable state keeps polling, a
// non-resumable one stops with decision_required:merge_not_ready.
type AutoDriveMergeNotReady struct {
	MergeableState string
	Resumable      bool
	Conflicting    bool
	BlockedBy      string
	// ClaimOutcome is pre_claim, released, dispatch_failed or unclaimed.
	ClaimOutcome string
}

// Delegated not-merge-ready claim outcomes (#4676).
const (
	autoDriveClaimOutcomePreClaim       = "pre_claim"
	autoDriveClaimOutcomeReleased       = "released"
	autoDriveClaimOutcomeDispatchFailed = "dispatch_failed"
	autoDriveClaimOutcomeUnclaimed      = "unclaimed"
)

// autoDriveNotMergeReadyClaimOutcome maps the settle outcome of a claimed
// not-merge-ready leaf refusal: released, dispatch_failed (the release did
// not land), or unclaimed (no ledger wired, settled empty).
func autoDriveNotMergeReadyClaimOutcome(settled mergeDispatchLedgerOutcome) string {
	switch settled {
	case mergeDispatchRelease:
		return autoDriveClaimOutcomeReleased
	case mergeDispatchUncertain:
		return autoDriveClaimOutcomeDispatchFailed
	}
	return autoDriveClaimOutcomeUnclaimed
}

// autoDriveMergeNotReadyNote is the delegated not-merge-ready observe-only
// note (#4676, X6), mirroring autoDriveHeadMovedNote: it names the claim
// outcome and the mergeable_state from the closed set ("unrecognized"
// otherwise). A conflict uses the conflict wording and remedy, never "not
// merge-ready" (Z1); a non-resumable state appends notMergeReadyRemedy.
func autoDriveMergeNotReadyNote(claimOutcome, state, blockedBy string, conflicting, resumable bool) string {
	label := notMergeReadyStateLabel(state)
	var what string
	if conflicting {
		what = "the pull request has a merge conflict at the verified head (mergeable_state " + label + ")"
	} else {
		what = "GitHub does not report the pull request merge-ready at the verified head (mergeable_state " + label
		if blockedBy != "" {
			what += ", blocked_by " + blockedBy
		}
		what += "); the head-pinned merge never queues an auto-merge"
	}
	var claim string
	switch claimOutcome {
	case autoDriveClaimOutcomePreClaim:
		claim = "nothing was merged, armed or claimed; the next tick re-gates"
	case autoDriveClaimOutcomeReleased:
		claim = "the forge refused the dispatch before any merge request, the merge-dispatch claim was released, and the next tick re-gates"
	case autoDriveClaimOutcomeDispatchFailed:
		claim = "the forge refused the dispatch before any merge request but the claim release did not land, so the claim is dispatch_failed and every later tick is observe-only (already claimed) until reconciliation or the operator re-arm (mergequeue README § \"Merge-dispatch ledger\")"
	default:
		claim = "nothing was merged or armed (no merge-dispatch ledger is wired); the next tick re-gates"
	}
	note := what + "; " + claim
	if conflicting || !resumable {
		note += "; remedy: " + notMergeReadyRemedy(state, blockedBy, conflicting)
	}
	return note + "; observe-only"
}
