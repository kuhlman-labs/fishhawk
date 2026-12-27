package server

import (
	"context"
	"fmt"
	"slices"

	"github.com/kuhlman-labs/fishhawk/backend/internal/mergequeue"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/spec"
)

// Whether a parked implement/review gate with no open concern waits on a
// PERSON (#6518). A stage sits in awaiting_approval from the moment its work
// is delivered, so the state alone also covers "the agent reviewers are still
// reading" and "a fix-up is queued". Every leg below reuses the derivation the
// merge gate, the gate view or the drive observer already applies.
//
// Required CI checks are deliberately NOT a leg: a person can review while
// they run.

// The two places a review_gate item is answered (attentionContext.AnsweredOn).
const (
	attentionAnsweredOnGitHub   = "github"
	attentionAnsweredOnFishhawk = "fishhawk"
)

// reviewGateAnsweredOn says where the gate takes its answer, by the predicate
// handleSubmitApproval admits a stage with: it refuses exactly the review
// stages reviewGateAdmissionForRun does not admit, whose approval is the
// forge's (ADR-018), and takes every implement gate.
func reviewGateAnsweredOn(gate *run.Stage, ru *run.Run) string {
	if gate.Type == run.StageTypeReview && reviewGateAdmissionForRun(gate, ru) != reviewGateAdmitOK {
		return attentionAnsweredOnGitHub
	}
	return attentionAnsweredOnFishhawk
}

// attentionGateNext is who has the next move at a parked review gate.
type attentionGateNext int

const (
	attentionNextUndetermined attentionGateNext = iota
	attentionNextPerson
	attentionNextSystem
)

// collectReviewGate lists the gate when a person is next, says nothing when an
// agent or the system is, and degrades when that cannot be told.
func (s *Server) collectReviewGate(ctx context.Context, ru *run.Run, gate *run.Stage, stages []*run.Stage, acceptance, title string, col *attentionCollector) {
	next, why := s.reviewGateNext(ctx, ru, gate, stages, acceptance)
	switch next {
	case attentionNextPerson:
		it := attentionStageItem(attentionKindReviewGate, ru, gate, title)
		it.Context.StageKind = string(gate.Type)
		it.Context.AnsweredOn = reviewGateAnsweredOn(gate, ru)
		if ru.PullRequestURL != nil {
			it.Context.PullRequestURL = *ru.PullRequestURL
		}
		col.add(it)
	case attentionNextUndetermined:
		col.degrade(attentionDegradedReviewGateUndetermined, ru.ID.String(), "", why)
	}
}

// reviewGateNext decides who is next. The cheap legs run first; the reason is
// set only for attentionNextUndetermined.
func (s *Server) reviewGateNext(ctx context.Context, ru *run.Run, gate *run.Stage, stages []*run.Stage, acceptance string) (attentionGateNext, string) {
	// (1) The delivered work is being redone: a fix-up, a merge-candidate
	// verification and a conflict resolution all re-open the implement stage
	// ahead of the gate. A FAILED one waits on a retry, which is driving work.
	for _, st := range stages {
		if st.Type == run.StageTypeImplement && st.Sequence < gate.Sequence &&
			(!st.State.IsTerminal() || st.State == run.StageStateFailed) {
			return attentionNextSystem, ""
		}
	}

	// (2) Acceptance comes before a pull-request gate, so while it does not
	// admit the merge the next move is its own: running it, retrying it, or
	// the disposition, which has its own item. An in-Fishhawk human gate and
	// an implement gate do not wait on it.
	if reviewGateAnsweredOn(gate, ru) == attentionAnsweredOnGitHub {
		if !acceptanceGateAdmitsMerge(acceptance) {
			return attentionNextSystem, ""
		}
		stale, err := s.acceptanceStaleRefusal(ctx, ru, stages)
		if err != nil {
			return attentionNextUndetermined, "acceptance freshness: " + err.Error()
		}
		if stale != nil {
			return attentionNextSystem, ""
		}
	}

	// (3) Agent reviewers.
	if s.cfg.AuditRepo == nil {
		return attentionNextUndetermined, "audit store unconfigured"
	}
	if ru.WorkflowSpec != nil {
		// resolveStageReviewers reads an unparseable spec as "no reviewers".
		if _, err := spec.ParseBytes(ru.WorkflowSpec); err != nil {
			return attentionNextUndetermined, "workflow spec: " + err.Error()
		}
	}
	// With no reviewer backend wired nothing will ever review: the round is
	// skipped, the human gate stands alone (reviewCoverageRefusal's rule).
	var round implementRoundState
	if s.defaultPlanReviewer() != nil {
		round = s.implementReviewRound(ctx, ru)
		switch {
		case !round.ok:
			return attentionNextUndetermined, "the latest implement-review round could not be read"
		case round.configured > 0 && !round.started:
			return attentionNextUndetermined, fmt.Sprintf("%d implement reviewer(s) are configured but no review round is recorded", round.configured)
		case round.outstanding():
			return attentionNextSystem, ""
		}
	}

	// (4) A fix-up queued or running, by the gate view's own route fold.
	fixups := s.resolveFixupAdvisory(ctx, ru, nil, nil)
	if slices.ContainsFunc(fixups.Routes, fixupRoute.live) {
		return attentionNextSystem, ""
	}
	if fixups.incomplete || len(fixups.Routes) > 0 {
		return attentionNextUndetermined, "a routed fix-up's outcome is missing or could not be read"
	}

	// (5) A delivered fix-up whose re-review has not started: the settled
	// round is about the code before it.
	if round.configured > 0 {
		due, err := s.fixupReReviewDue(ctx, ru, stages, round.startedSequence)
		if err != nil {
			return attentionNextUndetermined, "fix-up re-review: " + err.Error()
		}
		if due {
			return attentionNextUndetermined, "a fix-up was pushed and no re-review of it is recorded"
		}
	}

	// (6) Every slice of a decomposed run reviewed.
	refusal, err := s.reviewCoverageRefusal(ctx, ru)
	if err != nil {
		return attentionNextUndetermined, "review coverage: " + err.Error()
	}
	if refusal != nil {
		if reviewCoverageInFlight(refusal) {
			return attentionNextSystem, ""
		}
		return attentionNextUndetermined, "a slice has no agent review and none is running; nothing starts one by itself"
	}

	// (7) The merge queue has the run, unless it is waiting for a person.
	entry, err := s.mergeCandidateQueueForRun(ctx, ru.ID)
	if err != nil {
		return attentionNextUndetermined, "merge queue: " + err.Error()
	}
	if entry != nil && !mergeQueueEntryNeedsPerson(entry.Entry) {
		return attentionNextSystem, ""
	}
	return attentionNextPerson, ""
}

// reviewCoverageInFlight reports whether every slice a coverage refusal names
// has its own review running, so the hold can clear by itself. Leg (3) already
// found the parent's round settled. One slice whose round never started or
// ended without a verdict holds the merge until somebody starts a review.
func reviewCoverageInFlight(refusal *mergeReadinessRefusal) bool {
	uncovered, ok := refusal.Details["uncovered_slices"].([]map[string]any)
	return ok && len(uncovered) > 0 && !slices.ContainsFunc(uncovered, func(slice map[string]any) bool {
		return slice["reason"] != reviewCoverageReasonInFlight
	})
}

// fixupReReviewDue reports whether a pushed fix-up is newer than the latest
// review round. The round is compared with the fix-up's TRIGGER, as the
// re-review dispatcher does (maybeBackstopFixupReReview): an older runner's
// round can start before its push is reported.
func (s *Server) fixupReReviewDue(ctx context.Context, ru *run.Run, stages []*run.Stage, roundSequence int64) (bool, error) {
	pushed, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, ru.ID, CategoryFixupPushed)
	if err != nil || len(pushed) == 0 {
		return false, err
	}
	triggers, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, ru.ID, CategoryStageFixupTriggered)
	if err != nil {
		return false, err
	}
	for _, st := range stages {
		trigger, ok := newestFixupTriggeredSequence(triggers, st.ID)
		if !ok || trigger < roundSequence {
			continue
		}
		for _, e := range pushed {
			if e.StageID != nil && *e.StageID == st.ID && e.Sequence > trigger {
				return true, nil
			}
		}
	}
	return false, nil
}

// mergeQueueEntryNeedsPerson reports whether an active queue entry is stopped
// on something only a person can supply: a forge approval it is waiting or has
// yielded for, a yield nothing automatic clears, or, with no recorded merge
// intent, the decision to merge a candidate that passed.
func mergeQueueEntryNeedsPerson(e mergequeue.Entry) bool {
	if e.Yielded() {
		switch mergeQueueYieldNextStep(e.YieldReason) {
		case forgeApprovalNextRetryAfter, mergeQueueYieldNextRetriggerCI:
			return false
		}
		return true
	}
	return e.ApprovalWaitOpen || (e.MergeIntentAt == nil && e.Phase == mergequeue.PhasePassed)
}
