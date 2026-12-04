package server

import (
	"context"
	"encoding/json"
	"log/slog"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/prompt"
)

// resolveMergeCandidateFixupEvidence returns the recorded evidence of the
// FAILED merge-candidate verify pass the stage's live fix-up answers (E86.8 /
// #4250), for the slim fix-up prompt, or nil.
//
// The binding is a WINDOW on the audit chain. The stage's newest
// stage_fixup_triggered entry is the live fix-up (sequence Tn); the one before
// it is Tp (0 when there is none). The verdict this fix-up answers is the
// NEWEST same-stage merge_candidate_verified row with Tp < sequence < Tn — the
// verdict the live fix-up is the FIRST answer to, whether ADR-090 D6 routed it
// or an operator routed it with fishhawk_fixup_stage. Evidence is returned only
// when that verdict is `failed` and recorded failures, a tail or a summary.
//
// Nil for: no fix-up trigger; no verdict in the window; a newest-in-window
// verdict that is not failed; a failed verdict older than the previous fix-up
// (stale — an earlier fix-up already answered it); a verdict with no evidence;
// or any audit read or decode error, WARN-logged. Fail-open like every other
// prompt resolver: the evidence is advisory context, never a gate.
//
// The routed concern stays trusted-only (ADR-090 D6); this evidence reaches the
// agent through its own enveloped prompt section instead (the D6 amendment the
// Captain ruled on 2026-10-11).
//
// TRAIN ROWS (ADR-150 D6, #5648 R4/S10). A merge_candidate_verified row
// carrying a candidate_id is evidence ONLY when that id equals the
// candidate_id on the run's newest merge_candidate_queue_settled row carrying
// one inside the same (previous fix-up, live fix-up) window — the binding the
// train D6 path writes before it routes. Every other train row (another
// candidate of the run, a discarded held red, a stale one) is SKIPPED, so it
// can neither feed nor suppress depth-1 evidence; with no binding in the
// window (the best-effort settled append failed) no train evidence renders
// (fail closed).
func (s *Server) resolveMergeCandidateFixupEvidence(ctx context.Context, runID, stageID uuid.UUID) *prompt.MergeCandidateFailure {
	if s.cfg.AuditRepo == nil {
		return nil
	}
	warn := func(msg string, err error) {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "prompt: merge-candidate fix-up evidence "+msg+" — rendering none",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("error", err.Error()))
	}
	fixups, err := s.stageEntriesStrict(ctx, runID, stageID, CategoryStageFixupTriggered)
	if err != nil {
		warn("fix-up trigger read failed", err)
		return nil
	}
	if len(fixups) == 0 {
		return nil
	}
	live := fixups[len(fixups)-1].Sequence
	var previous int64
	if len(fixups) > 1 {
		previous = fixups[len(fixups)-2].Sequence
	}
	verdicts, err := s.stageEntriesStrict(ctx, runID, stageID, CategoryMergeCandidateVerified)
	if err != nil {
		warn("verdict read failed", err)
		return nil
	}
	bound, boundRead := "", false
	for i := len(verdicts) - 1; i >= 0; i-- {
		v := verdicts[i]
		if v.Sequence >= live {
			continue
		}
		if v.Sequence <= previous {
			return nil
		}
		var p mergeCandidateVerifiedPayload
		if err := json.Unmarshal(v.Payload, &p); err != nil {
			warn("verdict decode failed", err)
			return nil
		}
		if p.CandidateID != "" {
			if !boundRead {
				if bound, err = s.trainFixupCandidateBinding(ctx, runID, previous, live); err != nil {
					warn("train binding read failed", err)
					return nil
				}
				boundRead = true
			}
			if bound == "" || p.CandidateID != bound {
				continue
			}
		}
		if p.Result != mergeCandidateResultFailed {
			return nil
		}
		mf := &prompt.MergeCandidateFailure{
			HeadSHA:       p.HeadSHA,
			Cause:         p.Cause,
			VerifyCommand: p.VerifyCommand,
			Failures:      p.Failures,
			OutputTail:    p.OutputTail,
		}
		if sum := p.FailureSummary; sum != nil {
			mf.FailingPackages = sum.Packages
			mf.FailingTests = sum.Tests
			mf.BuildFailedPackages = sum.BuildFailed
			mf.SummaryLossy = sum.Lossy
		}
		if !mf.HasEvidence() {
			return nil
		}
		return mf
	}
	return nil
}

// mergeCandidateQueueSettledCandidateIDKey is the merge_candidate_queue_settled
// payload key naming the train candidate a D6 train ejection acted on
// (ADR-150 D6, #5648 R4/S10). The train D6 path writes it before it routes
// the fix-up; resolveMergeCandidateFixupEvidence binds train evidence to it.
// The category is INTERNAL and not a watch-feed category.
const mergeCandidateQueueSettledCandidateIDKey = "candidate_id"

// trainFixupCandidateBinding returns the candidate_id on the run's NEWEST
// merge_candidate_queue_settled row carrying one with previous < sequence <
// live, or "" when none does. A read error is returned; an undecodable row
// binds nothing.
func (s *Server) trainFixupCandidateBinding(ctx context.Context, runID uuid.UUID, previous, live int64) (string, error) {
	rows, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, CategoryMergeCandidateQueueSettled)
	if err != nil {
		return "", err
	}
	for i := len(rows) - 1; i >= 0; i-- {
		r := rows[i]
		if r.Sequence >= live || r.Sequence <= previous {
			continue
		}
		var fields map[string]any
		if json.Unmarshal(r.Payload, &fields) != nil {
			continue
		}
		if id, ok := fields[mergeCandidateQueueSettledCandidateIDKey].(string); ok && id != "" {
			return id, nil
		}
	}
	return "", nil
}
