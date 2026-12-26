package orchestrator

import (
	"context"
	"fmt"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/defaultbranch"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// The closed set of reasons a decomposed parent's acceptance is HELD (#4846).
//
//   - fan_in_verify_unsettled: the FanInVerifyGate answered not settled for the
//     consolidated head (unverified or in flight), or recovery still needs
//     its first start. Remedy distinguishes the recovery exits.
//   - consolidated_pr_not_opened: the parent carries no consolidated PR yet and
//     the open would NOT skip gracefully, so the next Advance opens it. Only the
//     read-only predicate (DecomposedParentFanInHold) reports this cause: Advance
//     opens the PR before deciding, so it never sees an openable, unopened PR.
const (
	FanInHoldCauseUnsettled               = "fan_in_verify_unsettled"
	FanInHoldCauseConsolidatedPRNotOpened = "consolidated_pr_not_opened"
)

// FanInHold is the read-only fan-in verify hold answer for a decomposed
// parent's acceptance stage (#4846). Parent false is the zero value: a child
// run, a run with no implement stage, or a run with no decomposed children, so
// no hold applies. Held true means acceptance must not settle or spawn yet;
// HoldCause names why. Held false on a parent is a release: UnavailableReason
// (one of the FanInVerifyUnavailable* constants) is set when the release
// consulted no fan-in verify (a fail-open arm, #4792), and HeadSHA is the
// consolidated head the hook judged (empty on every fail-open arm).
type FanInHold struct {
	Remedy             string // recovery-specific operator action, empty for the initial hold
	Parent             bool
	Held               bool
	HoldCause          string
	HeadSHA            string
	ConsolidatedBranch string
	UnavailableReason  string
	UnavailableDetail  string
}

// fanInDecision is decideFanInAcceptance's answer: the shared arm order Advance
// (consolidateBeforeAcceptance) and the read-only DecomposedParentFanInHold
// both evaluate, so the two callers cannot disagree about an arm (#4846 R2).
// base is the resolved fan-in base when one was read; baseErr carries the
// unresolved default-branch error for the caller's WARN.
type fanInDecision struct {
	isParent          bool
	recovery          bool
	requestReview     bool
	remedy            string
	held              bool
	holdCause         string
	base              string
	headSHA           string
	unavailableReason string
	unavailableDetail string
	baseErr           error
}

// FanInRecoveryGate is an optional, read-only capability of FanInVerify.
// Without it the initial #4785 decision and #4846 host-park exemption stand.
// The supplied rows are the admission snapshot. Do not take an implement
// lock or start work here: Advance acts on RequestReview after unlocking.
type FanInRecoveryGate interface {
	FanInRecovery(ctx context.Context, r *run.Run, stages []*run.Stage) (FanInRecoveryAnswer, error)
}

// FanInRecoveryAnswer supersedes the ordinary decision only when Applicable.
// HeadSHA and Base pin the judged tip and resolved default branch. An unwired
// dependency may release with an unavailable reason instead of a judged SHA.
type FanInRecoveryAnswer struct {
	Applicable        bool
	Held              bool
	Remedy            string
	HeadSHA           string
	Base              string
	UnavailableReason string
	UnavailableDetail string
	RequestReview     bool
}

// A branch name, a trigger or a dispatch timestamp cannot establish parentage.
func hasDecomposedChildren(ctx context.Context, runs run.Repository, id uuid.UUID) (bool, error) {
	children, err := runs.ListRuns(ctx, run.ListRunsFilter{DecomposedFrom: &id, Limit: 1})
	if err != nil {
		return false, fmt.Errorf("list decomposed children: %w", err)
	}
	return len(children) > 0, nil
}

func (o *Orchestrator) decomposedParentForAcceptance(ctx context.Context, r *run.Run, stages []*run.Stage) (bool, error) {
	if r.DecomposedFrom != nil || firstImplementStageID(stages) == uuid.Nil {
		return false, nil
	}
	return hasDecomposedChildren(ctx, o.Runs, r.ID)
}

// FirstConsolidatedReviewPending proves the first-round parent shape for
// callers holding fresh run and stage rows. The implement state and authority
// for a particular operation (verify, repair, review) are separate checks.
func FirstConsolidatedReviewPending(ctx context.Context, runs run.Repository, history audit.Repository, r *run.Run, stages []*run.Stage) (bool, error) {
	if firstFanInCandidate(r, stages) == nil || history == nil || runs == nil {
		return false, nil
	}
	parent, err := hasDecomposedChildren(ctx, runs, r.ID)
	if err != nil || !parent {
		return false, err
	}
	return noConsolidatedReviewStart(ctx, history, r.ID)
}

func firstFanInCandidate(r *run.Run, stages []*run.Stage) *run.Stage {
	if r.DecomposedFrom != nil || r.State.IsTerminal() || r.PullRequestURL == nil || *r.PullRequestURL == "" {
		return nil
	}
	impl, _ := run.FirstFanInStages(stages)
	if impl == nil || impl.RunID != r.ID {
		return nil
	}
	return impl
}

// Any start on this parent ends the exception, even for another head.
// A review_round_rerun_requested receipt alone starts nothing.
func noConsolidatedReviewStart(ctx context.Context, history audit.Repository, id uuid.UUID) (bool, error) {
	starts, err := history.ListForRunByCategory(ctx, id, "implement_review_started")
	if err != nil {
		return false, fmt.Errorf("list implement_review_started: %w", err)
	}
	return len(starts) == 0, nil
}

// recoveryDecision is used only after actual children have been established.
// It runs before the ordinary unresolved-base release, including for a park
// whose original admission was invalidated by reopening implement.
func (o *Orchestrator) recoveryDecision(ctx context.Context, r *run.Run, stages []*run.Stage, reviewGate bool) (fanInDecision, error) {
	hook, ok := o.FanInVerify.(FanInRecoveryGate)
	impl := firstFanInCandidate(r, stages)
	if (!ok && !reviewGate) || o.Audit == nil || impl == nil {
		return fanInDecision{}, nil
	}
	pending, err := noConsolidatedReviewStart(ctx, o.Audit, r.ID)
	if err != nil || !pending {
		return fanInDecision{}, err
	}
	var answer FanInRecoveryAnswer
	if ok {
		answer, err = hook.FanInRecovery(ctx, r, stages)
		if err != nil {
			return fanInDecision{}, fmt.Errorf("fan-in recovery: %w", err)
		}
	}
	// A host park can outlive the initial review dispatch. Retry D5 at
	// the human gate even without recovery evidence. Admission callers
	// retain the ordinary park exemption.
	if !answer.Applicable {
		if reviewGate && impl.State == run.StageStateSucceeded && o.ConsolidatedReview != nil {
			base, err := o.runBaseBranch(ctx, r)
			return fanInDecision{requestReview: err == nil, base: base}, err
		}
		return fanInDecision{}, nil
	}
	d := fanInDecision{recovery: true, held: answer.Held, remedy: answer.Remedy, base: answer.Base,
		headSHA: answer.HeadSHA, unavailableReason: answer.UnavailableReason, unavailableDetail: answer.UnavailableDetail}
	if d.unavailableReason != "" {
		d.headSHA = ""
	}
	if d.held {
		d.holdCause = FanInHoldCauseUnsettled
		d.requestReview = answer.RequestReview && impl.State == run.StageStateSucceeded && o.ConsolidatedReview != nil
		if d.requestReview && d.base == "" {
			d.base, err = o.runBaseBranch(ctx, r)
			if err != nil {
				return fanInDecision{}, fmt.Errorf("fan-in recovery: resolve default branch: %w", err)
			}
		}
	}
	return d, nil
}

// consolidatedPROpenSkips reports whether opening the consolidated PR would
// skip gracefully. It MIRRORS openConsolidatedPRLocked's two graceful-skip
// conditions (a nil GitHub client, a run with no installation id); a change to
// either must change both.
func (o *Orchestrator) consolidatedPROpenSkips(r *run.Run) bool {
	return o.GitHub == nil || r.InstallationID == nil || *r.InstallationID == 0
}

// decideFanInAcceptance evaluates the fan-in verify hold arms for a decomposed
// parent's acceptance stage, in order (#4785, #4792, #4846):
//
// First apply any evidenced first-round recovery (#5920). Otherwise:
//
//  1. FanInVerify or ConsolidatedReview nil: release, hook_not_wired.
//  2. The consolidated PR is openable but not opened: hold,
//     consolidated_pr_not_opened, without consulting the hook.
//  3. No consolidated PR (the open skipped gracefully): release,
//     no_consolidated_pr, without consulting the hook.
//  4. The default branch is unresolved: release, default_branch_unresolved,
//     carrying baseErr.
//  5. The hook errs: the error is returned.
//  6. The hook answers not settled: hold, fan_in_verify_unsettled, with the head.
//  7. The hook answers settled: release with its reason and detail, and with its
//     head only when no reason is set.
//
// It is READ-ONLY: it writes no audit row, opens no PR, fires nothing and
// touches no hold counter. The callers own those effects.
func (o *Orchestrator) decideFanInAcceptance(ctx context.Context, r *run.Run, stages []*run.Stage) (fanInDecision, error) {
	if recovery, err := o.recoveryDecision(ctx, r, stages, false); err != nil || recovery.recovery {
		return recovery, err
	}
	switch {
	case o.FanInVerify == nil || o.ConsolidatedReview == nil:
		return fanInDecision{unavailableReason: FanInVerifyUnavailableHookNotWired, unavailableDetail: o.fanInHookMissing()}, nil
	case (r.PullRequestURL == nil || *r.PullRequestURL == "") && !o.consolidatedPROpenSkips(r):
		return fanInDecision{held: true, holdCause: FanInHoldCauseConsolidatedPRNotOpened}, nil
	case r.PullRequestURL == nil || *r.PullRequestURL == "":
		return fanInDecision{unavailableReason: FanInVerifyUnavailableNoConsolidatedPR, unavailableDetail: o.noConsolidatedPRDetail(r)}, nil
	}
	// The fan-in base is the repository's resolved default branch (#4660),
	// never a literal. An unresolved read applies NO hold: acceptance dispatches
	// as before (the merge gate still blocks on the unverified head).
	base, berr := o.runBaseBranch(ctx, r)
	if berr != nil {
		reason, _ := defaultbranch.ReasonOf(berr)
		return fanInDecision{
			unavailableReason: FanInVerifyUnavailableDefaultBranchUnresolved,
			unavailableDetail: string(reason),
			baseErr:           berr,
		}, nil
	}
	answer, err := o.FanInVerify.FanInVerifySettled(ctx, r.ID, base, consolidatedBranch(r.ID))
	if err != nil {
		return fanInDecision{base: base}, fmt.Errorf("fan-in verify state: %w", err)
	}
	if !answer.Settled {
		return fanInDecision{held: true, requestReview: true, holdCause: FanInHoldCauseUnsettled, base: base, headSHA: answer.HeadSHA}, nil
	}
	d := fanInDecision{base: base, unavailableReason: answer.UnavailableReason, unavailableDetail: answer.UnavailableDetail}
	if answer.UnavailableReason == "" {
		d.headSHA = answer.HeadSHA
	}
	return d, nil
}

// DecomposedParentFanInHold is the exported, READ-ONLY fan-in verify hold
// predicate (#4846) for a top-level decomposed parent's pending acceptance. The
// acceptance-admission walk and the host-dispatch marker consult it so neither
// can settle or spawn a held acceptance stage behind Advance's back. It shares
// decideFanInAcceptance with Advance; the one difference is the PR-less arm:
// Advance opens the consolidated PR before deciding, while this predicate never
// opens it, so an openable but unopened PR holds (consolidated_pr_not_opened)
// and a PR open that would skip gracefully releases (no_consolidated_pr).
//
// A child run, a run with no implement stage, or a run with no decomposed
// children answers the zero value. A children-read or hook error is returned.
// It writes no audit row, opens no PR, fires nothing and touches no hold
// counter; RecordFanInHoldRelease records a fail-open release once the caller
// actually releases.
func (o *Orchestrator) DecomposedParentFanInHold(ctx context.Context, r *run.Run, stages []*run.Stage) (FanInHold, error) {
	return o.acceptanceFanInHold(ctx, r, stages, false)
}

// AcceptanceFanInHold checks the specific dispatch target under admission.
// A pending target uses DecomposedParentFanInHold. A host park retains
// #4846 R1 except for first-round recovery. Never infer the target from a
// different acceptance stage in the workflow.
func (o *Orchestrator) AcceptanceFanInHold(ctx context.Context, r *run.Run, stages []*run.Stage, target *run.Stage) (FanInHold, error) {
	if target.State == run.StageStatePending {
		return o.DecomposedParentFanInHold(ctx, r, stages)
	}
	if _, ok := o.FanInVerify.(FanInRecoveryGate); !ok || firstFanInCandidate(r, stages) == nil {
		return FanInHold{}, nil
	}
	return o.acceptanceFanInHold(ctx, r, stages, true)
}

func (o *Orchestrator) acceptanceFanInHold(ctx context.Context, r *run.Run, stages []*run.Stage, parked bool) (FanInHold, error) {
	isParent, err := o.decomposedParentForAcceptance(ctx, r, stages)
	if err != nil {
		return FanInHold{}, err
	}
	if !isParent {
		return FanInHold{}, nil
	}
	var d fanInDecision
	if parked {
		d, err = o.recoveryDecision(ctx, r, stages, false)
		if err == nil && !d.recovery {
			return FanInHold{}, nil
		}
	} else {
		d, err = o.decideFanInAcceptance(ctx, r, stages)
	}
	if err != nil {
		return FanInHold{}, err
	}
	return FanInHold{
		Parent:             true,
		Remedy:             d.remedy,
		Held:               d.held,
		HoldCause:          d.holdCause,
		HeadSHA:            d.headSHA,
		ConsolidatedBranch: consolidatedBranch(r.ID),
		UnavailableReason:  d.unavailableReason,
		UnavailableDetail:  d.unavailableDetail,
	}, nil
}

// RecordFanInHoldRelease records a fail-open release the caller has made
// (#4846): when h is a decomposed parent's release that consulted no fan-in
// verify (an UnavailableReason is set), it appends the fan_in_verify_unavailable
// row with the same payload, per-(stage, reason) dedupe and WARN as Advance.
// Every other answer (not a parent, held, or a verified release) is a no-op.
// Best-effort: an append failure only WARNs (recordFanInVerifyUnavailable).
func (o *Orchestrator) RecordFanInHoldRelease(ctx context.Context, r *run.Run, acceptance *run.Stage, h FanInHold) {
	if !h.Parent || h.Held || h.UnavailableReason == "" {
		return
	}
	o.recordFanInVerifyUnavailable(ctx, r, acceptance, h.UnavailableReason, h.UnavailableDetail)
}
