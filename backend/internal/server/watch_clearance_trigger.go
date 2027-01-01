package server

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/artifact"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/scopeamendment"
	"github.com/kuhlman-labs/fishhawk/backend/internal/watchseat"
)

// watchClearancePlan takes the original stage and the body handed to the
// successful Create. Stage advancement may already have replaced the stage.
func (s *Server) watchClearancePlan(ctx context.Context, start time.Time, runID uuid.UUID, stage *run.Stage, created *artifact.Artifact, body []byte) {
	if stage.Type != run.StageTypePlan || created.Kind != artifact.KindPlan {
		return
	}
	s.watchClearanceTrigger(ctx, start, runID, created.StageID, watchClearanceTriggerPlanSubmitted, "",
		func(_ context.Context, subject *run.Run) (map[string]struct{}, string) {
			return clearanceSubmittedScope(subject.ID, stage, created, body)
		})
}

func (s *Server) watchClearanceAmendment(ctx context.Context, start time.Time, a *scopeamendment.Amendment) bool {
	return s.watchClearanceTrigger(ctx, start, a.RunID, a.StageID, watchClearanceTriggerAmendmentPending, a.ID.String(),
		func(ctx context.Context, subject *run.Run) (map[string]struct{}, string) {
			return s.clearanceEffectiveScope(ctx, subject, a)
		})
}

// Run synchronously after the ordinary work for a stored event. The only
// signal to the handler is whether a check ran, for the response clock.
// Losing authority after scanning suppresses both effects, even on timeout.
func (s *Server) watchClearanceTrigger(parent context.Context, start time.Time, runID, stageID uuid.UUID, trigger, amendmentID string,
	resolve func(context.Context, *run.Run) (map[string]struct{}, string),
) bool {
	w := watchClearanceWindowFor(start, time.Now())
	var pairs watchClearancePairs
	var lineage watchClearanceLineage
	ran, closed := false, false
	check := s.watchClearanceRead(parent, w, runID, func(ctx context.Context, subject *run.Run, seat watchseat.Seat) watchClearanceDecision {
		paths, evidence := resolve(ctx, subject)
		if paths == nil && evidence == "" {
			closed = true
			return watchClearanceDecision{}
		}
		ran = true
		if evidence != "" || watchClearanceExpired(ctx) {
			return watchClearanceAdvisory(watchClearanceDecision{Outcome: watchClearanceOutcomeUnknown, Evidence: []string{evidence}})
		}
		pairs = s.watchClearancePairs(ctx, subject, paths)
		if watchClearanceExpired(ctx) {
			// watchClearanceRead supplies check_timeout after confirmation.
			return watchClearanceDecision{}
		}
		d := watchClearanceAdvisory(s.watchClearanceDecide(ctx, seat, subject, pairs))
		if d.Outcome != watchClearanceOutcomeUnknown {
			lineage = s.watchClearancePrepareLineage(ctx, subject)
		}
		return d
	})
	if closed || check == nil {
		return ran
	}
	answer, sequence := s.watchClearanceRecord(parent, w, check, lineage, pairs, stageID, trigger, amendmentID)
	if answer != nil {
		if sequence == 0 {
			s.cfg.Logger.WarnContext(parent, "watch clearance answer", "failure", "record_failed", "run_id", runID)
		}
		s.watchClearanceDeliver(parent, w, check.seat, *answer, sequence)
	}
	// Includes a timed-out initial probe confirmed inside the reserve.
	return true
}
