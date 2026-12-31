package run

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// ErrFixupNotApplicable is returned by FixupStage when the stage's
// type or current state does not support a fix-up re-open. Handlers
// map this to a 422 Unprocessable Entity so the caller learns *why*
// the fix-up was refused (wrong stage type, or the stage is not parked
// at the review gate) rather than a generic failure.
var ErrFixupNotApplicable = errors.New("fixup not applicable")

// ErrFixupBudgetExhausted is returned by FixupStage when the stage has
// already consumed its bounded fix-up passes. The bound is operator-
// configured (default 1) and never an unbounded auto-loop; once it is
// hit, the operator may grant ONE bounded override pass
// (FixupOptions.ForceAdditionalPass) up to the hard ceiling, or a fresh
// run (or an operator hand-edit) is the next step. Handlers map this to a
// 422 Unprocessable Entity.
var ErrFixupBudgetExhausted = errors.New("fixup budget exhausted")

// ErrFixupCeilingReached is returned by FixupStage when the stage has
// consumed the absolute hard ceiling of fix-up passes
// (FixupOptions.HardCeiling). It is the hard stop the operator override
// (ForceAdditionalPass) can never push past — distinct from
// ErrFixupBudgetExhausted, which only signals the NORMAL budget is spent
// (one more pass is still available via the override). Once the ceiling
// is reached the only paths forward are merge-with-follow-up or a fresh
// run. Handlers map this to a 422 Unprocessable Entity, placed BEFORE the
// budget-exhausted arm so the distinct error is not masked.
var ErrFixupCeilingReached = errors.New("fixup ceiling reached")

// FixupOptions modulates FixupStage's bounded-pass decision. The
// caller supplies the prior-pass count and the configured maximum;
// FixupStage owns the comparison so the refuse-at-bound rule has a
// single home.
type FixupOptions struct {
	// PriorPassCount is how many fix-up passes the stage has already
	// consumed. The handler derives this by counting the stage's prior
	// stage_fixup_triggered audit entries (the durable record — there
	// is no dedicated column), so the bound holds across restarts.
	PriorPassCount int

	// MaxPasses is the configured NORMAL upper bound on fix-up passes for
	// the stage (default 1). FixupStage refuses with ErrFixupBudgetExhausted
	// when PriorPassCount >= MaxPasses and the operator has not set
	// ForceAdditionalPass.
	MaxPasses int

	// ForceAdditionalPass is the bounded operator override (#860): when
	// true, FixupStage admits ONE pass beyond MaxPasses, still capped by
	// HardCeiling. It models the operator deliberately granting an extra
	// fix-up pass to resolve a concern surfaced by a re-review rather than
	// hand-editing the PR branch. The admitted pass is marked
	// FixupDecision.Forced so the handler can audit it.
	ForceAdditionalPass bool

	// HardCeiling is the absolute cap on total fix-up passes per stage,
	// supplied by the caller (mirroring how MaxPasses is injected). It
	// ALWAYS wins — even with ForceAdditionalPass set: when
	// PriorPassCount-credit >= HardCeiling FixupStage refuses with
	// ErrFixupCeilingReached before touching any stage (credit is
	// CeilingRefundedPasses, below). A zero/unset HardCeiling means no
	// override headroom (the ceiling check fires at PriorPassCount >= 0),
	// so callers that want the override MUST set it.
	HardCeiling int

	// CeilingRefundedPasses credits the HARD CEILING comparison for prior
	// passes that delivered NOTHING (#3335), exactly as the handler already
	// widens MaxPasses by the refund count for the NORMAL budget. Default 0
	// keeps every caller that does not set it BYTE-IDENTICAL to today's
	// behaviour. FixupStage clamps it into [0, PriorPassCount] and subtracts
	// the clamped `credit` in the ceiling comparison
	// (PriorPassCount-credit >= HardCeiling), so two harness loop-detector
	// kills that pushed nothing no longer exhaust the whole remediation
	// budget. The caller (server) bounds the value it passes here by its own
	// maxCeilingRefundCredits so the runaway-cost guard survives — the
	// absolute cap is HardCeiling + that bound.
	//
	// The two clamp bounds are SEPARATE controls with separate observable
	// effects. The LOWER bound (a negative value raised to 0) prevents a
	// caller MANUFACTURING a refusal by driving the effective count UP. The
	// UPPER bound (a value above PriorPassCount lowered to PriorPassCount)
	// cannot change the admit/refuse verdict — the effective count is already
	// <= 0 there and 0 >= HardCeiling is false for any positive ceiling — but
	// it DOES bound the reported RemainingCeilingSlots. Do not mistake the
	// upper clamp for an admit-path guard.
	CeilingRefundedPasses int

	// AcceptanceStageID, when non-nil, puts FixupStage in acceptance-driven
	// mode (E31.8 / #1536): the fix-up was triggered by a failed acceptance
	// verdict rather than an implement-review concern. Nil preserves the
	// classic implement-review fix-up behavior byte-for-byte. When set:
	//
	//   - the implement-stage gate is unchanged (succeeded or
	//     awaiting_approval);
	//   - the run's review stage is located TOLERANTLY rather than requiring
	//     an open awaiting_approval gate (findOpenReviewStage): at acceptance
	//     time review has normally already succeeded, so awaiting_approval OR
	//     succeeded re-parks to pending, an already-pending review is left
	//     alone, and a run with no review stage proceeds without one (the
	//     acceptance re-open below still forces re-validation);
	//   - the triggering acceptance stage (this id) is re-opened succeeded →
	//     pending so the sequential orchestrator walk re-runs acceptance
	//     against a fresh preview after the code change re-reviews.
	AcceptanceStageID *uuid.UUID

	// AcceptanceBlockerTail, when non-empty, REPLACES the remedy tail of the
	// acceptance-blocker refusal (the review gate has not opened because a
	// non-terminal acceptance stage runs ahead of it, #3116) — the clause
	// AcceptanceBlockerAdvisory appends after "let it settle" / "Wait for
	// acceptance to settle". Empty selects fixupAcceptanceBlockerTail, so
	// every caller that does not set it gets a BYTE-IDENTICAL refusal. A
	// caller that is not routing a fix-up (the rebase verb's conflict arm,
	// #4304) sets it so the refusal names ITS remedy rather than "route the
	// fix-up". Only the acceptance-blocker branches read it: every other
	// refusal keeps its wording.
	AcceptanceBlockerTail string

	// TolerateUndispatchedAcceptance, when true, lets the push_and_open_pr
	// re-open proceed past a NEVER-DISPATCHED acceptance stage (state
	// `pending`) ahead of a pending review (#4785). It is set ONLY by the
	// merge-candidate verify pass (server.beginMergeCandidateVerifyPass): a
	// decomposed parent's acceptance is held `pending` until the consolidated
	// head's fan-in verify settles, and that verify pass must re-open the
	// parent implement stage meanwhile. It tolerates ONLY `pending`:
	// awaiting_host_dispatch, dispatched and running keep the #3116 refusal.
	// No review is re-parked (the review is still pending; acceptance runs
	// after the re-opened implement settles). The zero value keeps every other
	// caller BYTE-IDENTICAL.
	TolerateUndispatchedAcceptance bool

	// AdmitFirstFanIn is a caller's proof of a decomposed parent before
	// its first consolidated review (#5920). Only fenced fan-in verification
	// and the bounded operator repair may supply it. Recheck the exact park
	// on every admission, without falling back to another gate if it moved.
	AdmitFirstFanIn bool

	// AdmitInfraParkedAcceptance, when true, admits a push_and_open_pr fix-up
	// over an acceptance stage PARKED failed with failure_category C (#4356)
	// while the run's review stage is still exactly `pending` (#5249): the
	// category-C failure the change itself causes (a preview that will not
	// boot) is cured only by a fix-up, and without this arm the fix-up refused
	// with the (b) "review gate has not opened yet" refusal — a deadlock with
	// no operator exit. The admission returns the parked acceptance stage, and
	// FixupStage re-parks it failed → pending (RetryStage, which clears the
	// failure metadata) BEFORE re-opening implement LAST; the review stage is
	// left pending. It is set ONLY by the operator fix-up HTTP route
	// (server.handleFixupStage). The opt-in is ROUTE-keyed, not
	// identity-keyed: every caller that route admits gets the arm. The zero
	// value keeps every other caller BYTE-IDENTICAL.
	AdmitInfraParkedAcceptance bool
}

// AcceptanceReparkedFromFailedC is the acceptance_reparked_from value the
// stage_fixup_triggered entry records when a fix-up re-parked an acceptance
// stage parked failed/category C (#5249, FixupDecision.ReparkedAcceptance).
const AcceptanceReparkedFromFailedC = "failed_c"

// fixupAcceptanceBlockerTail is the default remedy tail of the
// acceptance-blocker refusal, used when FixupOptions.AcceptanceBlockerTail is
// empty.
const fixupAcceptanceBlockerTail = ", then route the fix-up — the fix-up budget is not consumed by waiting"

// FixupDecision summarizes what FixupStage did, for the audit trail
// and the handler's response.
type FixupDecision struct {
	// PriorState is the implement stage state before the re-open:
	// awaiting_approval on the commit-yourself flow, or succeeded on the
	// push_and_open_pr flow (#780). Captured pre-transition so the audit
	// entry records what was re-opened.
	PriorState StageState

	// Stage is the post-re-open implement stage row, in pending. On a
	// PreviewFixupStage decision it is the PRE-transition row, valid for its
	// ids only (#4815).
	Stage *Stage

	// ReparkedReview is the run's review stage after it was re-parked
	// awaiting_approval → pending on the push_and_open_pr flow, so the
	// re-dispatched implement stage flows back into a fresh review.
	// Nil on the commit-yourself (awaiting_approval) flow, where the
	// implement stage is its own gate and there is no separate review
	// stage to re-park.
	ReparkedReview *Stage

	// RemainingBudget is MaxPasses minus the pass count *after* this
	// re-open (never negative). The handler surfaces it in the audit
	// receipt and the MCP tool reports it as the remaining budget. It
	// reflects the NORMAL budget only, so a forced override pass (which
	// runs past MaxPasses) reports 0 here.
	RemainingBudget int

	// Forced is true when this pass was admitted ONLY because the operator
	// set ForceAdditionalPass — i.e. the normal budget was already spent
	// (PriorPassCount >= MaxPasses) but the hard ceiling had headroom. The
	// handler records it on the audit entry so the forced override is
	// durably attributable.
	Forced bool

	// ReopenedAcceptance is the acceptance stage re-opened succeeded →
	// pending in acceptance-driven mode (FixupOptions.AcceptanceStageID),
	// so the re-dispatched implement → review → acceptance chain re-runs
	// acceptance against a fresh preview. Nil on the classic
	// implement-review fix-up path.
	ReopenedAcceptance *Stage

	// RemainingCeilingSlots is how many hard-ceiling slots survive THIS
	// admission (#3335): HardCeiling - (PriorPassCount - credit + 1),
	// floored at 0, where credit is the clamped CeilingRefundedPasses. The
	// handler surfaces it on the audit receipt and both 422 refusals so an
	// operator sizing the next pass learns the ceiling headroom BEFORE
	// spending it. Because credit is bounded by the caller's
	// maxCeilingRefundCredits, this is the honest slots-left figure against
	// the absolute cap.
	RemainingCeilingSlots int

	// ReparkedAcceptance is the acceptance stage re-parked failed → pending
	// because the fix-up was admitted over a category-C acceptance park
	// (FixupOptions.AdmitInfraParkedAcceptance, #5249). Nil on every other
	// path. On a PreviewFixupStage decision it is the PRE-transition row.
	ReparkedAcceptance *Stage

	// ReparkedAcceptanceFailureReason is the parked acceptance stage's
	// failure_reason captured BEFORE the re-park cleared it (#5249), so the
	// trigger entry can record it and a delivered-nothing recovery can put the
	// park back (RestoreReparkedAcceptance). Nil when no acceptance was
	// re-parked or the parked stage carried no reason.
	ReparkedAcceptanceFailureReason *string
}

// FixupStage re-opens an implement stage parked at (or held open by) the
// review gate so the agent can make a bounded, operator-gated fix-up pass
// against advisory implement-review concerns (E22.X / #762, #780).
//
// Preconditions, all refused with ErrFixupNotApplicable:
//
//   - the stage must be an implement stage; fix-up routes concerns back
//     to the implement agent, so plan/review stages are not eligible.
//   - the run must not be terminal (#968): a completed run has no live
//     gate to flow the fix-up back into, so re-opening its stages would
//     strand them at pending forever.
//   - the implement stage must be re-openable, in one of two shapes:
//   - awaiting_approval — the commit-yourself flow: the implement
//     stage is its own review gate. Re-opened awaiting_approval →
//     pending; no separate review stage to re-park.
//   - succeeded — the push_and_open_pr flow (#780): the implement
//     stage committed and opened the PR, and the human gate is a
//     SEPARATE review stage. Normally applicable while that review stage
//     is still parked at awaiting_approval (the PR is open, not
//     merged); refused once the review stage has merged/succeeded or
//     when the run has no review stage at all. With
//     FixupOptions.AdmitInfraParkedAcceptance (#5249) it is ALSO
//     applicable while the review stage is exactly `pending` and the
//     run's acceptance stage is parked failed with category C: the
//     acceptance stage is re-parked failed → pending and the review stage
//     is left pending. TolerateUndispatchedAcceptance (#4785) tolerates
//     pending acceptance. AdmitFirstFanIn (#5920) instead checks the
//     ordered park, including awaiting_host_dispatch, and moves only implement.
//   - an implement stage in pending or awaiting_host_dispatch is refused
//     with a CONDITIONAL remedy (#5212): if a pass is queued, dispatch it
//     and route the fix-up once it settles at the review gate; otherwise
//     the stage has not run yet. The refusal does not claim which case holds.
//
// The bound decision (checked before any stage is touched — fix-up is
// never an unbounded auto-loop) is, in order:
//
//   - PriorPassCount-credit >= HardCeiling -> ErrFixupCeilingReached,
//     where credit is CeilingRefundedPasses clamped into
//     [0, PriorPassCount] (#3335). The hard stop ALWAYS wins, even when
//     ForceAdditionalPass is set; the credit only stops a delivered-nothing
//     refund from consuming a ceiling slot, and the caller bounds it so the
//     absolute cap survives.
//   - else PriorPassCount >= MaxPasses && !ForceAdditionalPass ->
//     ErrFixupBudgetExhausted. The normal budget is spent and no override
//     was requested (the unchanged default behaviour).
//   - otherwise admit, marking the decision Forced when the override
//     carried it past the normal budget (PriorPassCount >= MaxPasses).
//
// Every refusal above (and the acceptance-mode acceptance-stage type check)
// is decided by admitFixup, a read-only ADMISSION phase that FixupApplicable
// shares (#4304), so a refused call moves no stage and the pre-flight cannot
// drift from this verb.
//
// On success the implement stage moves to pending via the existing
// TransitionStage repo verb (the fix-up edge is admitted by
// ValidStageFixupTransition); on the push_and_open_pr flow the review
// stage is also re-parked awaiting_approval → pending so the
// re-dispatched implement stage flows back into a fresh review. The
// caller then hands off to the orchestrator, which walks pending →
// dispatched and fires workflow_dispatch — exactly the retry handoff.
// The orchestrator handoff lives in the handler, not here: run depends
// on nothing external, so inverting that would create a cycle.
//
// The Postgres repository moves all these stages in one transaction
// (fixupReopener): no reader sees review or acceptance pending beside an
// implement stage that still reads succeeded, and a refusal moves none of them.
//
// Partial-failure safety (#780) for a repository without that capability: on
// the push_and_open_pr flow the review re-park is performed FIRST, so the
// implement succeeded → pending re-open is the LAST mutation. A re-park failure returns before the
// implement stage is touched, leaving it succeeded (never orphaned in
// pending without its review gate re-parked, which would let a later
// dispatch re-run implement without the fix-up concerns). The #5249
// acceptance re-park follows the same rule: it runs BEFORE the implement
// re-open, and if the implement re-open then fails the acceptance stage is
// put back to failed/category C with its original failure_reason
// (RestoreReparkedAcceptance, best-effort) so the park — and its operator
// exits — survive the refused pass, as a fresh #4356 park episode (terminal
// when the original park was the last one in budget; see
// RestoreReparkedAcceptance).
//
// The recorded approve_with_concerns verdict and the concern-index
// validation are the handler's responsibility (they require the audit
// log, which run does not depend on); FixupStage owns only the
// state-machine and bound decisions.
func FixupStage(ctx context.Context, repo Repository, stageID uuid.UUID, opts FixupOptions) (*FixupDecision, error) {
	adm, err := admitFixup(ctx, repo, stageID, opts)
	if err != nil {
		return nil, err
	}

	if r, ok := repo.(fixupReopener); ok {
		moved, err := r.reopenForFixup(ctx, adm)
		if err != nil {
			return nil, fmt.Errorf("FixupStage: re-open for the fix-up: %w", err)
		}
		return adm.decision(opts, moved.implement, moved.review, moved.acceptance, moved.reparked), nil
	}

	// Without that capability (in-memory fakes) the stages move one by one.
	// Partial-failure ordering (#780 + E31.8): re-park the review stage
	// FIRST, re-open the acceptance stage SECOND, and re-open the implement
	// stage LAST, so a mid-sequence failure never strands a pending implement
	// stage without its downstream gates re-armed. On the commit-yourself
	// flow reviewToRepark is nil and the re-park is skipped; outside
	// acceptance mode the acceptance re-open is skipped.
	reviewToRepark := adm.reviewToRepark
	if reviewToRepark != nil {
		reparked, err := repo.TransitionStage(ctx, reviewToRepark.ID, StageStatePending, nil)
		if err != nil {
			return nil, fmt.Errorf("FixupStage: re-park review %s → pending: %w", reviewToRepark.State, err)
		}
		reviewToRepark = reparked
	}

	var reopenedAcceptance *Stage
	if acc := adm.acceptance; acc != nil {
		// Re-open the settled acceptance stage (succeeded → pending, admitted
		// by stageFixupTransitions) so the orchestrator re-runs acceptance
		// against a fresh preview. A non-succeeded acceptance stage needs no
		// re-open — leave it as-is. Its type was already checked by the
		// admission, BEFORE the review re-park above (#4304).
		if acc.State == StageStateSucceeded {
			ra, err := repo.TransitionStage(ctx, acc.ID, StageStatePending, nil)
			if err != nil {
				return nil, fmt.Errorf("FixupStage: re-open acceptance succeeded → pending: %w", err)
			}
			reopenedAcceptance = ra
		} else {
			reopenedAcceptance = acc
		}
	}

	// #5249: re-park an acceptance stage parked failed/category C back to
	// pending BEFORE the implement re-open, so implement stays the LAST
	// mutation. RetryStage is the stageRetryTransitions failed → pending edge
	// (it clears failure_category/failure_reason/ended_at); a failure returns
	// before implement is touched.
	var reparkedAcceptance *Stage
	if parked := adm.parkedAcceptance; parked != nil {
		ra, err := repo.RetryStage(ctx, parked.ID, StageStatePending)
		if err != nil {
			return nil, fmt.Errorf("FixupStage: re-park acceptance failed (category C) → pending: %w", err)
		}
		reparkedAcceptance = ra
	}

	updated, err := repo.TransitionStage(ctx, stageID, StageStatePending, nil)
	if err != nil {
		if reparkedAcceptance != nil {
			// The pass never opened: put the acceptance park back (best-effort)
			// so the run keeps a category-C park and its operator exits (a fresh
			// park episode; terminal at the #4356 budget boundary). A
			// restore failure leaves acceptance pending at the old head (the
			// #5043 residual class) and is joined onto the returned error.
			if _, rerr := RestoreReparkedAcceptance(ctx, repo, reparkedAcceptance.ID, adm.parkedAcceptance.FailureReason); rerr != nil {
				err = errors.Join(err, rerr)
			}
		}
		return nil, fmt.Errorf("FixupStage: %s → pending: %w", adm.priorState, err)
	}

	return adm.decision(opts, updated, reviewToRepark, reopenedAcceptance, reparkedAcceptance), nil
}

// fixupReopener moves every stage of an admitted fix-up in one transaction.
type fixupReopener interface {
	reopenForFixup(ctx context.Context, adm *fixupAdmission) (fixupReopened, error)
}

// fixupReopened holds the rows after the move, nil where the admission named none.
type fixupReopened struct {
	implement, review, acceptance, reparked *Stage
}

var _ fixupReopener = (*postgresRepo)(nil)

func (r *postgresRepo) reopenForFixup(ctx context.Context, adm *fixupAdmission) (fixupReopened, error) {
	var out fixupReopened
	err := pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		if err := lockRunStageOrder(ctx, tx, adm.stage.RunID); err != nil {
			return err
		}
		toPending := func(s *Stage) (*Stage, error) {
			moved, err := transitionStageTx(ctx, tx, s.ID, StageStatePending, nil, nil, "")
			if err != nil {
				return nil, fmt.Errorf("%s %s → pending: %w", s.Type, s.State, err)
			}
			return moved, nil
		}
		var err error
		if adm.reviewToRepark != nil {
			if out.review, err = toPending(adm.reviewToRepark); err != nil {
				return err
			}
		}
		if out.acceptance = adm.acceptance; out.acceptance != nil && out.acceptance.State == StageStateSucceeded {
			if out.acceptance, err = toPending(out.acceptance); err != nil {
				return err
			}
		}
		if parked := adm.parkedAcceptance; parked != nil {
			if out.reparked, err = retryStageTx(ctx, tx, parked.ID, StageStatePending); err != nil {
				return fmt.Errorf("acceptance failed (category C) → pending: %w", err)
			}
		}
		out.implement, err = toPending(adm.stage)
		return err
	})
	if err != nil {
		return fixupReopened{}, err
	}
	return out, nil
}

// RestoreReparkedAcceptance puts an acceptance stage a #5249 fix-up re-parked
// (failed/category C → pending) back to failed with category C and the
// original failure_reason, when the fix-up pass delivered nothing or never
// opened. It uses the base pending → failed edge; no transition is added. It
// refuses with ErrFixupRecoveryNotApplicable — moving nothing — unless the
// stage is an acceptance stage still `pending` (a dispatched or settled
// acceptance has moved on and is left alone). Best-effort for its callers:
// FixupStage when the implement re-open fails, and the server's fix-up
// failure recovery after RestoreFixupStage.
//
// The `pending` precondition is enforced ATOMICALLY when the repo carries the
// StageCASTransitioner capability (production postgresRepo): the write is a
// pending → failed compare-and-swap, so a dispatch that lands between the read
// and the write is refused with StageStateChangedError and the dispatched
// stage is left alone. A repo without the capability (in-memory fakes) falls
// back to the read-then-TransitionStage walk RestoreFixupStage uses.
//
// The restored park is a NEW #4356 park episode, not the original one: the
// re-park's RetryStage bumped self_retry_count and this write stamps a fresh
// ended_at, so ReadInfraParkHistory counts the original stage_infra_parked row
// as a PRIOR park. The next orchestrator Advance therefore either parks again
// (spending one more park of InfraFailureParkRetryBudget) or, when the
// original park was the last one in budget, fails the run terminally
// (InfraParkBudgetExhausted) — the same arithmetic a re-dispatched acceptance
// re-failing on the unchanged head produces.
func RestoreReparkedAcceptance(ctx context.Context, repo Repository, acceptanceStageID uuid.UUID, failureReason *string) (*Stage, error) {
	acc, err := repo.GetStage(ctx, acceptanceStageID)
	if err != nil {
		return nil, fmt.Errorf("RestoreReparkedAcceptance: get stage: %w", err)
	}
	if acc.Type != StageTypeAcceptance || acc.State != StageStatePending {
		return nil, fmt.Errorf("%w: stage %s is a %q stage in state %q (only a pending acceptance stage can be put back to its category-C park)",
			ErrFixupRecoveryNotApplicable, acc.ID, acc.Type, acc.State)
	}
	cat := FailureC
	completion := &StageCompletion{FailureCategory: &cat, FailureReason: failureReason}
	var restored *Stage
	if cas, ok := repo.(StageCASTransitioner); ok {
		restored, err = cas.TransitionStageFrom(ctx, acceptanceStageID, StageStatePending, StageStateFailed, completion)
	} else {
		restored, err = repo.TransitionStage(ctx, acceptanceStageID, StageStateFailed, completion)
	}
	if err != nil {
		return nil, fmt.Errorf("RestoreReparkedAcceptance: pending → failed: %w", err)
	}
	return restored, nil
}

// PreviewFixupStage returns the FixupDecision FixupStage would return for the
// same call, WITHOUT performing it (#4815). It runs the same admitFixup, so a
// refusal carries the same sentinel (ErrFixupNotApplicable,
// ErrFixupCeilingReached, ErrFixupBudgetExhausted) and the byte-identical
// message FixupStage returns, and it never calls TransitionStage.
//
// The receipt fields (PriorState, RemainingBudget, RemainingCeilingSlots,
// Forced) equal the ones the following FixupStage reports against the same
// repository state, because both derive them through fixupAdmission.decision.
// Stage, ReparkedReview, ReopenedAcceptance and ReparkedAcceptance are the
// PRE-transition rows:
// they are valid for their ids (and Stage.RunID) only, never for their state.
//
// The intended caller must record a durable trigger BEFORE the re-open
// (server.triggerThenReopenFixup): it builds the stage_fixup_triggered payload
// from the preview, appends it, and only then calls FixupStage, so a failed
// append refuses the fix-up with every stage untouched. Like FixupApplicable
// the answer can go stale between this call and FixupStage; FixupStage's own
// admission re-decides it.
func PreviewFixupStage(ctx context.Context, repo Repository, stageID uuid.UUID, opts FixupOptions) (*FixupDecision, error) {
	adm, err := admitFixup(ctx, repo, stageID, opts)
	if err != nil {
		return nil, err
	}
	return adm.decision(opts, adm.stage, adm.reviewToRepark, adm.acceptance, adm.parkedAcceptance), nil
}

// FixupApplicable reports whether FixupStage would ADMIT the same call,
// without performing it (#4304).
//
//  1. It is side-effect-free: it only READS the repository and never calls
//     TransitionStage, so a refused or admitted answer moves no stage.
//  2. It returns nil exactly when FixupStage would admit the same call
//     against the same repository state, because both run the same
//     admitFixup. The answer can still go stale: a concurrent state change
//     between this call and FixupStage, a repository READ failure inside
//     FixupStage's own admission, or a write error in FixupStage's mutation
//     phase can each make the later FixupStage refuse or fail.
//  3. A refusal carries the same sentinel (ErrFixupNotApplicable,
//     ErrFixupCeilingReached, ErrFixupBudgetExhausted) and the byte-identical
//     message FixupStage returns. Any other error is a wrapped repository
//     read failure: applicability is then UNKNOWN, not refused.
//  4. The intended caller is one that must spend a durable budget BEFORE the
//     re-open — the rebase verb's conflict-resolution arm, which appends its
//     ceiling-of-one trigger ahead of FixupStage and so pre-flights the
//     re-open with this to refuse a deterministic precondition without
//     spending the slot.
func FixupApplicable(ctx context.Context, repo Repository, stageID uuid.UUID, opts FixupOptions) error {
	_, err := admitFixup(ctx, repo, stageID, opts)
	return err
}

// fixupAdmission is everything admitFixup decided, carried into FixupStage's
// mutation phase so the mutation re-derives nothing.
type fixupAdmission struct {
	// stage is the implement stage being re-opened.
	stage *Stage
	// priorState is the implement stage state before the re-open.
	priorState StageState
	// reviewToRepark is the review stage to re-park to pending, or nil.
	reviewToRepark *Stage
	// acceptance is the acceptance stage in acceptance mode (type already
	// checked), or nil outside it.
	acceptance *Stage
	// parkedAcceptance is the acceptance stage parked failed/category C that
	// branch (e) admitted over (#5249), re-parked to pending by FixupStage;
	// nil on every other path.
	parkedAcceptance *Stage
	// credit is CeilingRefundedPasses clamped into [0, PriorPassCount].
	credit int
	// forced reports the admission ran past MaxPasses on the override.
	forced bool
}

// decision builds the FixupDecision for an admitted call from the stage rows
// it is handed: the post-transition rows on FixupStage, the pre-transition
// rows on PreviewFixupStage (#4815). The receipt fields depend only on opts
// and the admission, so the two callers report identical receipts.
func (adm *fixupAdmission) decision(opts FixupOptions, stage, review, acceptance, reparkedAcceptance *Stage) *FixupDecision {
	remaining := opts.MaxPasses - (opts.PriorPassCount + 1)
	if remaining < 0 {
		remaining = 0
	}

	// Ceiling slots surviving this admission (#3335), measured against the
	// credited effective count: HardCeiling - (effective + 1), floored at 0.
	remainingCeiling := opts.HardCeiling - (opts.PriorPassCount - adm.credit + 1)
	if remainingCeiling < 0 {
		remainingCeiling = 0
	}

	dec := &FixupDecision{
		PriorState:            adm.priorState,
		Stage:                 stage,
		ReparkedReview:        review,
		ReopenedAcceptance:    acceptance,
		RemainingBudget:       remaining,
		RemainingCeilingSlots: remainingCeiling,
		Forced:                adm.forced,
		ReparkedAcceptance:    reparkedAcceptance,
	}
	if adm.parkedAcceptance != nil {
		dec.ReparkedAcceptanceFailureReason = adm.parkedAcceptance.FailureReason
	}
	return dec
}

// FirstFanInStages identifies the ordered first-round layout (#5920).
// Sequence, not slice order, determines precedence. Implement may be working
// during recovery. Starting a pass additionally requires it to have succeeded.
// Neither the layout nor a dispatch timestamp proves parentage or round history.
func FirstFanInStages(stages []*Stage) (implement, acceptance *Stage) {
	var review *Stage
	for _, s := range stages {
		switch s.Type {
		case StageTypeImplement:
			if implement != nil {
				return nil, nil
			}
			implement = s
		case StageTypeAcceptance:
			if acceptance != nil {
				return nil, nil
			}
			acceptance = s
		case StageTypeReview:
			if review != nil {
				return nil, nil
			}
			review = s
		}
	}
	if implement == nil || acceptance == nil || review == nil ||
		implement.RunID != acceptance.RunID || implement.RunID != review.RunID ||
		implement.ExecutorKind != ExecutorAgent || acceptance.ExecutorKind != ExecutorAgent || review.ExecutorKind != ExecutorHuman ||
		implement.Sequence >= acceptance.Sequence || acceptance.Sequence >= review.Sequence ||
		!AcceptanceIsDispatchable(acceptance.State) || review.State != StageStatePending {
		return nil, nil
	}
	return implement, acceptance
}

// admitFixup is FixupStage's ADMISSION phase: every refusal FixupStage can
// reach before its first mutation, performed with reads only and NO
// TransitionStage call (#4304). FixupStage and FixupApplicable both call it,
// so the pre-flight and the real re-open cannot drift.
//
// Order: the stage type; the terminal-run guard; the implement-state switch
// (locating the review stage to re-park, with the #3116 acceptance-blocker
// classification outside acceptance mode); the ceiling-credit clamp; the
// ceiling and budget bounds; and, in acceptance mode, the acceptance-stage
// type check. That last check used to run AFTER the review re-park, so a
// wrong-type acceptance id re-parked the review to pending on a refused call;
// it now refuses before any stage moves.
func admitFixup(ctx context.Context, repo Repository, stageID uuid.UUID, opts FixupOptions) (*fixupAdmission, error) {
	stage, err := repo.GetStage(ctx, stageID)
	if err != nil {
		return nil, fmt.Errorf("FixupStage: get stage: %w", err)
	}

	if stage.Type != StageTypeImplement {
		return nil, fmt.Errorf("%w: stage is type %q (only implement stages can be fixed up)",
			ErrFixupNotApplicable, stage.Type)
	}

	// #968 defense-in-depth: never re-open stages inside a completed run.
	// A terminal run has no live gate to flow the fix-up back into, so a
	// re-open would strand the re-parked stages at pending forever (every
	// later Advance no-ops on the terminal run state).
	r, err := repo.GetRun(ctx, stage.RunID)
	if err != nil {
		return nil, fmt.Errorf("FixupStage: get run: %w", err)
	}
	if r.State.IsTerminal() {
		return nil, fmt.Errorf("%w: run %s is already terminal (%s); a completed run's stages cannot be re-opened",
			ErrFixupNotApplicable, r.ID, r.State)
	}

	acceptanceMode := opts.AcceptanceStageID != nil

	// Decide applicability and, on the push_and_open_pr flow, locate the
	// review stage that must be re-parked alongside the implement re-open.
	var reviewToRepark, parkedAcceptance *Stage
	switch {
	case opts.AdmitFirstFanIn && !acceptanceMode:
		stages, err := repo.ListStagesForRun(ctx, stage.RunID)
		if err != nil {
			return nil, fmt.Errorf("FixupStage: list stages for first fan-in: %w", err)
		}
		impl, _ := FirstFanInStages(stages)
		if impl == nil || impl.ID != stageID || impl.State != StageStateSucceeded || stage.State != StageStateSucceeded {
			return nil, fmt.Errorf("%w: first fan-in requires succeeded implement, pending or host-parked acceptance and pending human review in order", ErrFixupNotApplicable)
		}
		// Only implement moves. There are no downstream restoration IDs.
	case stage.State == StageStateAwaitingApproval:
		// Commit-yourself flow: the implement stage is its own gate.
	case stage.State == StageStateSucceeded:
		if acceptanceMode {
			// Acceptance-driven mode (E31.8): at acceptance time the review
			// stage has normally already succeeded, so locate it tolerantly
			// (awaiting_approval OR succeeded re-parks to pending; an
			// already-pending review or a run with no review stage yields
			// nil — proceed without a re-park, the acceptance re-open
			// still forces re-validation).
			review, err := findReviewStageForAcceptanceReopen(ctx, repo, stage.RunID)
			if err != nil {
				return nil, err
			}
			reviewToRepark = review
		} else {
			// push_and_open_pr flow: applicable only while the run's review
			// stage is still open at its gate.
			tail := opts.AcceptanceBlockerTail
			if tail == "" {
				tail = fixupAcceptanceBlockerTail
			}
			review, parked, err := findOpenReviewStage(ctx, repo, stage.RunID, stage.ID, tail, opts.TolerateUndispatchedAcceptance, opts.AdmitInfraParkedAcceptance)
			if err != nil {
				return nil, err
			}
			reviewToRepark = review
			parkedAcceptance = parked
		}
	case stage.State == StageStatePending || stage.State == StageStateAwaitingHostDispatch:
		// E106.27 / #5212 (R10): a pending implement stage is EITHER one that
		// holds a queued pass (a decomposed parent's fan-in or merge-candidate
		// verify pass, an earlier fix-up, a retry) OR one that has not run
		// yet. No field this admission holds tells the two apart — a fan-in
		// pass reaches pending without ever entering running, and a re-open
		// resets ended_at — so the refusal is CONDITIONAL and never asserts
		// which case holds.
		return nil, fmt.Errorf("%w: %s", ErrFixupNotApplicable, pendingImplementFixupRefusal(stage.State))
	default:
		return nil, fmt.Errorf("%w: stage is in state %q (only an implement stage awaiting approval, or one that succeeded with its review gate still open, can be fixed up)",
			ErrFixupNotApplicable, stage.State)
	}

	// Clamp the ceiling refund credit into [0, PriorPassCount] (#3335). The
	// LOWER bound stops a negative value manufacturing a refusal by driving
	// the effective count UP; the UPPER bound keeps the credit from crediting
	// more passes than were actually triggered (and bounds the reported
	// RemainingCeilingSlots). See the FixupOptions.CeilingRefundedPasses doc
	// for why the two bounds are distinct controls.
	credit := opts.CeilingRefundedPasses
	if credit < 0 {
		credit = 0
	}
	if credit > opts.PriorPassCount {
		credit = opts.PriorPassCount
	}

	// The hard ceiling ALWAYS wins, even when the operator forced an
	// additional pass — it is the absolute stop the override cannot push
	// past (#860). The refund credit (#3335) only prevents a
	// delivered-nothing pass from consuming a ceiling slot; the caller
	// bounds it so the absolute cap (HardCeiling + maxCeilingRefundCredits)
	// survives.
	if opts.PriorPassCount-credit >= opts.HardCeiling {
		return nil, fmt.Errorf("%w: %d of %d fix-up passes already used (hard ceiling; %d delivered-nothing refund credit)",
			ErrFixupCeilingReached, opts.PriorPassCount, opts.HardCeiling, credit)
	}
	// The normal budget is spent and no override was requested — unchanged
	// default behaviour.
	if opts.PriorPassCount >= opts.MaxPasses && !opts.ForceAdditionalPass {
		return nil, fmt.Errorf("%w: %d of %d fix-up passes already used",
			ErrFixupBudgetExhausted, opts.PriorPassCount, opts.MaxPasses)
	}

	// Every other order of stages: the repository refuses the re-open as well, but
	// here nothing has been recorded or spent yet.
	if stage.State.IsTerminal() {
		stages, err := repo.ListStagesForRun(ctx, stage.RunID)
		if err != nil {
			return nil, fmt.Errorf("FixupStage: list stages for run: %w", err)
		}
		if err := RefuseReopenBeforeWork(stages, stage); err != nil {
			return nil, err
		}
	}

	adm := &fixupAdmission{
		stage:            stage,
		priorState:       stage.State,
		reviewToRepark:   reviewToRepark,
		parkedAcceptance: parkedAcceptance,
		credit:           credit,
		// Admitted. The pass is forced only when the override carried it
		// past the normal budget (the ceiling check above already
		// guaranteed headroom).
		forced: opts.PriorPassCount >= opts.MaxPasses,
	}

	if acceptanceMode {
		acc, err := repo.GetStage(ctx, *opts.AcceptanceStageID)
		if err != nil {
			return nil, fmt.Errorf("FixupStage: get acceptance stage: %w", err)
		}
		if acc.Type != StageTypeAcceptance {
			return nil, fmt.Errorf("%w: acceptance stage %s is type %q, not acceptance",
				ErrFixupNotApplicable, acc.ID, acc.Type)
		}
		adm.acceptance = acc
	}
	return adm, nil
}

// pendingImplementFixupRefusal renders the conditional fixup_not_applicable
// reason for an implement stage in pending or awaiting_host_dispatch
// (E106.27 / #5212). It names both possibilities and the remedy for each,
// and deliberately does not claim which one holds: the admission has no
// stage field that discriminates a queued pass from a stage that has not run.
func pendingImplementFixupRefusal(state StageState) string {
	return fmt.Sprintf("implement stage is in state %q. If a pass is queued on this stage "+
		"(a decomposed parent's fan-in or merge-candidate verify pass, an earlier fix-up, or a retry), "+
		"dispatch it with fishhawk_dispatch_stage (stage implement), let it settle at the review gate, "+
		"then route the fix-up; waiting consumes no fix-up budget. Otherwise the stage has not run yet, "+
		"and a fix-up applies only after implement has run and its review gate is open", state)
}

// ErrFixupRecoveryNotApplicable is returned by RestoreFixupStage when
// the implement stage is not currently `failed` — there is nothing to
// recover. The caller treats this as a benign no-op (the normal failure
// path stays in force) rather than an error condition, so it can keep
// idempotency: a redelivered failure report that already recovered the
// stage observes a non-failed stage and recovers nothing a second time.
var ErrFixupRecoveryNotApplicable = errors.New("fixup recovery not applicable")

// FixupRecovery summarizes what RestoreFixupStage did, for the audit
// trail and the handler's status update.
type FixupRecovery struct {
	// Stage is the post-recovery implement stage row, restored to its
	// captured prior state (succeeded or awaiting_approval) with the
	// stale failure metadata cleared.
	Stage *Stage

	// PriorFailureCategory / PriorFailureReason capture the failed
	// implement stage's failure metadata BEFORE recovery cleared it, so
	// the caller's audit entry can record what the fix-up re-dispatch
	// failed with. Nil when the failed stage carried no metadata.
	PriorFailureCategory *FailureCategory
	PriorFailureReason   *string

	// RestoredReview is the review stage after it was re-parked
	// pending → awaiting_approval, restoring the human gate. Nil on the
	// commit-yourself flow (no separate review stage was re-parked).
	RestoredReview *Stage
}

// RestoreFixupStage restores a run to its pre-fix-up review-gate state
// after a fix-up re-dispatch FAILS (E22.X / #788). A fix-up re-opens an
// implement stage from a HEALTHY gate (PR open, mergeable); if the
// re-dispatched implement run fails, the implement stage lands terminal
// `failed` and the review gate is gone. Because a fix-up is a
// best-effort optional pass, that failure must NOT destroy the intact
// original work — this verb un-fails the implement stage back to its
// captured prior state and re-parks the review stage the fix-up
// re-parked.
//
//   - priorState is the implement stage's state before the fix-up
//     re-opened it: succeeded (push_and_open_pr flow) or
//     awaiting_approval (commit-yourself flow). It is read from the
//     durable stage_fixup_triggered audit entry by the caller; only
//     those two values are accepted.
//   - reviewStageID is the re-parked review stage (recorded as
//     reparked_review_stage_id on the same audit entry) on the
//     push_and_open_pr flow, or nil on the commit-yourself flow.
//
// It no-ops with ErrFixupRecoveryNotApplicable when the implement stage
// is not currently `failed` — nothing to recover; the caller keeps the
// normal failure path.
//
// Partial-failure ordering (mirrors FixupStage): the review re-park
// runs FIRST and the implement restore LAST, so a review re-park
// failure returns before the implement stage is un-failed. That leaves
// the implement stage `failed` (the honest casualty state) rather than
// restoring it to a healthy state while the review gate stays gone.
//
// The audit emission and the orchestrator-skip decision live in the
// caller (server) — run depends on neither audit nor orchestrator.
func RestoreFixupStage(ctx context.Context, repo Repository, implementStageID uuid.UUID, priorState StageState, reviewStageID *uuid.UUID) (*FixupRecovery, error) {
	if priorState != StageStateSucceeded && priorState != StageStateAwaitingApproval {
		return nil, fmt.Errorf("RestoreFixupStage: prior_state %q is not a restorable implement gate state (want succeeded or awaiting_approval)", priorState)
	}

	stage, err := repo.GetStage(ctx, implementStageID)
	if err != nil {
		return nil, fmt.Errorf("RestoreFixupStage: get stage: %w", err)
	}
	if stage.State != StageStateFailed {
		// Not a failed fix-up re-dispatch — nothing to recover. Typed
		// signal so the caller distinguishes a no-op from a real error.
		return nil, fmt.Errorf("%w: implement stage is in state %q (only a failed stage can be recovered)",
			ErrFixupRecoveryNotApplicable, stage.State)
	}

	// Capture the failure metadata before recovery clears it, so the
	// caller's audit entry can record what the fix-up re-dispatch failed
	// with.
	rec := &FixupRecovery{
		PriorFailureCategory: stage.FailureCategory,
		PriorFailureReason:   stage.FailureReason,
	}

	// Re-park the review stage FIRST (partial-failure ordering): a
	// re-park failure returns before the implement stage is un-failed,
	// leaving the honest failed casualty rather than a healthy implement
	// stage with no review gate.
	if reviewStageID != nil {
		restoredReview, err := repo.TransitionStage(ctx, *reviewStageID, StageStateAwaitingApproval, nil)
		if err != nil {
			return nil, fmt.Errorf("RestoreFixupStage: re-park review → awaiting_approval: %w", err)
		}
		rec.RestoredReview = restoredReview
	}

	// Restore the implement stage to its prior gate state LAST. Passing
	// nil completion clears the stale failure_category/failure_reason
	// (UpdateStageState sets them directly, not COALESCE) and re-stamps
	// ended_at for the terminal succeeded target.
	restored, err := repo.TransitionStage(ctx, implementStageID, priorState, nil)
	if err != nil {
		return nil, fmt.Errorf("RestoreFixupStage: restore implement failed → %s: %w", priorState, err)
	}
	rec.Stage = restored

	return rec, nil
}

// findOpenReviewStage returns the run's review stage when it is still
// parked at awaiting_approval — the push_and_open_pr precondition for
// re-opening a succeeded implement stage (#780). It refuses with
// ErrFixupNotApplicable when the run has no review stage, or its review
// stage has already merged/succeeded (the gate is closed; a fix-up
// commit onto a merged PR is not meaningful). v0 workflows define a
// single review stage (MVP_SPEC §4.1); the first one awaiting approval
// is selected.
//
// The refusal names the REMEDY, not only the unmet precondition (#3116).
// In a workflow that orders acceptance BEFORE review (feature_change), an
// implement stage can succeed while the review stage is still `pending`
// because the acceptance stage has not settled — a legal, common state in
// which the generic "the review gate is not open" sentence tells the
// operator nothing they can act on. So the blocker is CLASSIFIED into four
// branches, and the acceptance branch splits again by whether the operator
// can still dispatch acceptance or must simply wait for the in-flight one:
// naming a remedy the operator cannot take is the very defect #3116 exists
// to stop, and it would be reproduced here by a single acceptance sentence.
//
// acceptanceBlockerTail is the remedy clause appended to the acceptance
// branch's sentence: fixupAcceptanceBlockerTail for a fix-up, or the caller's
// FixupOptions.AcceptanceBlockerTail (#4304). The other branches ignore it.
//
// tolerateUndispatchedAcceptance (FixupOptions.TolerateUndispatchedAcceptance,
// #4785) turns ONLY a `pending` acceptance blocker into a no-re-park admit
// (nil, nil, nil); every other acceptance state keeps the refusal.
//
// admitInfraParkedAcceptance (FixupOptions.AdmitInfraParkedAcceptance, #5249)
// adds branch (e): an acceptance stage parked failed/category C ahead of an
// exactly-`pending` review admits with no review re-park, returning the
// parked acceptance as the second result for FixupStage to re-park. Every
// other shape keeps its refusal and wording. The MCP next_actions mirror
// (mcpserver acceptanceParkFixupAction) and the review_action_hint gate
// exemption KEEP-IN-SYNC with this branch.
func findOpenReviewStage(ctx context.Context, repo Repository, runID, implementStageID uuid.UUID, acceptanceBlockerTail string, tolerateUndispatchedAcceptance, admitInfraParkedAcceptance bool) (*Stage, *Stage, error) {
	stages, err := repo.ListStagesForRun(ctx, runID)
	if err != nil {
		return nil, nil, fmt.Errorf("FixupStage: list stages for run: %w", err)
	}
	var review *Stage
	for _, s := range stages {
		if s.Type == StageTypeReview {
			if s.State == StageStateAwaitingApproval {
				return s, nil, nil
			}
			if review == nil {
				review = s
			}
		}
	}

	// (d) No review stage at all — nothing to re-park, and no gate that will
	// ever open.
	if review == nil {
		return nil, nil, fmt.Errorf("%w: implement stage succeeded but the run has no review stage at all, so there is no review gate a fix-up could re-park; address the concerns in a fresh run",
			ErrFixupNotApplicable)
	}

	// (c) The review stage already resolved (succeeded/failed/cancelled/
	// superseded): the gate is closed for good — a fix-up commit onto an
	// already-reviewed (possibly merged) PR is not meaningful.
	if review.State.IsTerminal() {
		return nil, nil, fmt.Errorf("%w: implement stage succeeded but the run's review stage is already resolved (state %q), so the review gate is closed; address the remaining concerns in a fresh run",
			ErrFixupNotApplicable, review.State)
	}

	// The review gate has NOT opened yet. Classify what is holding it closed.
	if acc := blockingAcceptanceStage(stages); acc != nil {
		if tolerateUndispatchedAcceptance && acc.State == StageStatePending {
			// #4785: the merge-candidate verify pass re-opens implement while a
			// decomposed parent's never-dispatched acceptance is held. No
			// review to re-park: it is still pending, and acceptance runs
			// after the re-opened implement settles.
			return nil, nil, nil
		}
		// One already at work also answers LaterStageAtWorkError, which adds the
		// remedy for a runner that is gone and tells an automatic caller to wait.
		if atWork(acc.State) {
			return nil, nil, fmt.Errorf("%w: implement stage succeeded but the review gate has not opened yet: %w. %s", ErrFixupNotApplicable,
				LaterStageAtWorkError{ImplementStageID: implementStageID, StageID: acc.ID, StageType: acc.Type, StageState: acc.State},
				AcceptanceBlockerAdvisory("", acc.State, false, acceptanceBlockerTail))
		}
		// (a) A not-yet-terminal acceptance stage runs ahead of review, so the
		// review gate cannot open until it settles. Split the guidance by what
		// the operator can actually DO about it.
		//
		// E64.63 / #3222: the split itself, and both sentences, now come from
		// the shared AcceptanceBlockerAdvisory renderer — the same wording the
		// audit-complete check, fishhawk_merge_run and next_actions emit. The
		// dispatchable/in-flight distinction is unchanged; only the phrasing is
		// now single-sourced (it names the fishhawk_dispatch_stage verb
		// explicitly and renders the state unquoted).
		return nil, nil, fmt.Errorf("%w: implement stage succeeded but the review gate has not opened yet: %s",
			ErrFixupNotApplicable,
			AcceptanceBlockerAdvisory("", acc.State, false, acceptanceBlockerTail))
	}

	// (e) #5249: the acceptance stage is PARKED failed/category C (#4356) and
	// the review stage is still exactly pending. The C failure is typically
	// caused by the change itself (the preview will not boot), so only a
	// fix-up cures it; the operator route opts in and the fix-up re-parks the
	// acceptance stage. Without the opt-in this falls through to (b).
	if parked := infraParkedAcceptanceStage(stages); parked != nil && admitInfraParkedAcceptance && review.State == StageStatePending {
		return nil, parked, nil
	}

	// (b) The review stage is not open and no acceptance stage is holding it:
	// some other preceding stage has yet to settle. Poll rather than act.
	return nil, nil, fmt.Errorf("%w: implement stage succeeded but the review gate has not opened yet (review stage state %q); it opens when the preceding stages settle — re-poll the run and route the fix-up once the review stage reaches %q",
		ErrFixupNotApplicable, review.State, StageStateAwaitingApproval)
}

// blockingAcceptanceStage returns the run's acceptance stage when it exists
// and has NOT reached a terminal state — the stage whose settling the review
// gate is waiting on in a workflow that orders acceptance before review
// (#3116). Returns nil when the run declares no acceptance stage or its
// acceptance stage is already terminal, in which case acceptance is not what
// is holding the review gate closed.
func blockingAcceptanceStage(stages []*Stage) *Stage {
	for _, s := range stages {
		if s.Type == StageTypeAcceptance && !s.State.IsTerminal() {
			return s
		}
	}
	return nil
}

// infraParkedAcceptanceStage returns the run's acceptance stage when it is
// parked failed with failure_category C (#4356) — the shape branch (e) of
// findOpenReviewStage admits a fix-up over (#5249). Nil otherwise (no
// acceptance stage, a non-failed one, or a failure of any other category).
func infraParkedAcceptanceStage(stages []*Stage) *Stage {
	for _, s := range stages {
		if s.Type == StageTypeAcceptance && s.State == StageStateFailed && s.FailureCategory != nil && *s.FailureCategory == FailureC {
			return s
		}
	}
	return nil
}

// findReviewStageForAcceptanceReopen locates the run's review stage for an
// acceptance-driven fix-up re-open (E31.8 / #1536). Unlike
// findOpenReviewStage — which REFUSES with ErrFixupNotApplicable unless the
// review gate is still open at awaiting_approval — at acceptance time the
// review stage has normally already succeeded (acceptance runs AFTER review
// in the canonical plan → implement → review → acceptance order). So this is
// tolerant: it returns the first review stage that is awaiting_approval OR
// succeeded (either re-parks to pending), and returns nil — proceed with NO
// re-park — when the review stage is already pending (or in any other state)
// or when the run has no review stage at all. Never an error: the acceptance
// re-open forces re-validation regardless of the review stage's shape.
func findReviewStageForAcceptanceReopen(ctx context.Context, repo Repository, runID uuid.UUID) (*Stage, error) {
	stages, err := repo.ListStagesForRun(ctx, runID)
	if err != nil {
		return nil, fmt.Errorf("FixupStage: list stages for run: %w", err)
	}
	for _, s := range stages {
		if s.Type != StageTypeReview {
			continue
		}
		switch s.State {
		case StageStateAwaitingApproval, StageStateSucceeded:
			return s, nil
		default:
			// Already pending, or otherwise not re-parkable — no re-park needed.
			return nil, nil
		}
	}
	return nil, nil
}
