package server

import (
	"context"

	"github.com/google/uuid"
)

// MergeEvidenceRetirer is the captain-request evaluator's merge-evidence hook
// (ADR-159 D4 run_merged; #5935). *captainrequest.Evaluator satisfies it; the
// server depends on this one-method interface, not on the evaluator, so tests
// substitute a recording fake. The implementation is best-effort and bounded:
// it detaches from the caller's cancellation, runs under its own deadline and
// never returns an error, so a merge-evidence append is never harmed by it.
type MergeEvidenceRetirer interface {
	OnMergeEvidence(ctx context.Context, runID uuid.UUID)
}

// notifyMergeEvidence tells the configured retirer that runID gained a
// merge-evidence entry (pr_merged, post_merge_observed or
// merge_observation_recorded: audit.MergeEvidenceCategories). Call it only
// AFTER the append succeeded. A nil Config.CaptainRequestRetirer is a no-op.
func (s *Server) notifyMergeEvidence(ctx context.Context, runID uuid.UUID) {
	if s.cfg.CaptainRequestRetirer == nil {
		return
	}
	s.cfg.CaptainRequestRetirer.OnMergeEvidence(ctx, runID)
}
