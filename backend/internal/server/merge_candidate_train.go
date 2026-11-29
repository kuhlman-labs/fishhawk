package server

// Merge-train candidate verify pass: the wire half (ADR-150 D3, #5647).
//
// The trigger domain (the train_candidate cause, the candidate_id and
// diff_base_sha anchors, the no-re-trigger rule and the runner_train_capability
// row key) lives in merge_candidate_verify.go. This file holds the two
// controls the prompt and report endpoints apply to a train pass: the refusal
// of a train pass to a runner lacking the train capability, and the anchor
// check that keeps a verdict from binding to a candidate or diff base the
// runner was not served.

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// mergeCandidateTrainCapabilityAbsentDetail is the human half of the train
// capability refusal: what happened and the remedy.
const mergeCandidateTrainCapabilityAbsentDetail = "the requesting runner does not advertise both the " +
	capabilityMergeCandidateVerify + " and " + capabilityMergeCandidateTrainVerify +
	" capabilities, so it was refused the train candidate pass; the candidate is not re-triggered and " +
	"ADR-150 D1 clamps the merge train to depth 1. Rebuild bin/fishhawk-runner or bump the runner action pin"

// Train anchor refusal reasons (ADR-150 D3, #5647). A report that breaks the
// anchor binding is recorded not_executed under one of these, so no verdict
// binds.
const (
	mergeCandidateReasonTrainAnchorMissing  = "train_anchor_missing"
	mergeCandidateReasonTrainAnchorMismatch = "train_anchor_mismatch"
)

// refuseTrainCandidatePassToIncapableRunner settles a live TRAIN candidate pass
// a runner without the train capability fetched (ADR-150 D3, #5647). It
// mirrors refuseMergeCandidatePassToIncapableRunner and is RECORD-FIRST:
// merge_candidate_verified{not_executed, capability_absent: ...,
// runner_train_capability: absent}, then FailStage C, then the restore to the
// pre-pass gate. The typed row key is what beginMergeCandidateVerifyPass reads
// to refuse a re-start of the candidate (CapabilityAbsent), so a refused
// candidate is never re-triggered.
//
// It reports whether the pass was settled; every arm leaves the caller
// answering 409 capability_absent, with the same per-step logging and the
// Advance fallback on a failed restore as the depth-1 refusal.
func (s *Server) refuseTrainCandidatePassToIncapableRunner(ctx context.Context, runID, stageID uuid.UUID) bool {
	reason := mergeCandidateReasonCapabilityAbsent + ": " + mergeCandidateTrainCapabilityAbsentDetail
	step, err := s.settleMergeCandidatePassNotExecutedWith(ctx, runID, stageID, 0, reason,
		mergeCandidateOutputEvidence{TrainCapability: mergeCandidateTrainCapabilityAbsent}, func() error {
			_, ferr := run.FailStage(ctx, s.cfg.RunRepo, stageID, run.FailureC, reason)
			return ferr
		})
	attrs := []slog.Attr{
		slog.String("run_id", runID.String()),
		slog.String("stage_id", stageID.String()),
	}
	if err != nil {
		attrs = append(attrs, slog.String("error", err.Error()))
	}
	switch step {
	case mergeCandidateSettled:
		s.notifyStatusUpdate(ctx, runID, "merge_candidate_train_verify_runner_refused")
		return true
	case mergeCandidateSettleNoLiveTrigger:
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"merge-candidate train verify: incapable runner refused, but no live trigger remained to settle", attrs...)
	case mergeCandidateSettleRecordFailed:
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"merge-candidate train verify: incapable runner refused; not_executed row not persisted — stage left as it was, trigger still live for the reap path", attrs...)
	case mergeCandidateSettleBeforeRestoreFailed:
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"merge-candidate train verify: incapable runner refused; trigger consumed but failing the stage failed — stage left re-opened", attrs...)
	case mergeCandidateSettleRestoreFailed:
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"merge-candidate train verify: incapable runner refused; restore failed after the stage was failed — leaving failure path in force", attrs...)
		if s.cfg.Orchestrator != nil {
			if _, aerr := s.cfg.Orchestrator.Advance(ctx, runID); aerr != nil {
				s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
					"merge-candidate train verify: orchestrator advance after a failed restore failed",
					slog.String("run_id", runID.String()),
					slog.String("error", aerr.Error()))
			}
		}
	}
	return false
}

// mergeCandidateTrainAnchorRefusal checks a report's train anchors against the
// live trigger (ADR-150 D3, #5647) and returns a not_executed reason, or ""
// when the report may bind:
//
//   - a train trigger and a report missing either anchor: train_anchor_missing;
//   - a train trigger and a report naming a different candidate or diff base:
//     train_anchor_mismatch;
//   - a depth-1 trigger and a report naming any anchor: train_anchor_mismatch.
//
// Both the expected and the reported values are named in the reason.
func mergeCandidateTrainAnchorRefusal(trigger *mergeCandidateVerifyTrigger, reportedCandidateID, reportedDiffBaseSHA string) string {
	if trigger == nil {
		return ""
	}
	if !trigger.isTrain() {
		if reportedCandidateID == "" && reportedDiffBaseSHA == "" {
			return ""
		}
		return fmt.Sprintf("%s: the report names train anchors (candidate_id %q, diff_base_sha %q) but the live pass is a depth-1 %s pass that carries none; no verdict is bound",
			mergeCandidateReasonTrainAnchorMismatch, reportedCandidateID, reportedDiffBaseSHA, trigger.Cause)
	}
	if reportedCandidateID == "" || reportedDiffBaseSHA == "" {
		return fmt.Sprintf("%s: the train pass report must name both anchors, got candidate_id %q and diff_base_sha %q, expected %q and %q; no verdict is bound",
			mergeCandidateReasonTrainAnchorMissing, reportedCandidateID, reportedDiffBaseSHA, trigger.CandidateID, trigger.DiffBaseSHA)
	}
	if reportedCandidateID != trigger.CandidateID || reportedDiffBaseSHA != trigger.DiffBaseSHA {
		return fmt.Sprintf("%s: the report names candidate_id %q and diff_base_sha %q, but the live train pass expected %q and %q; no verdict is bound",
			mergeCandidateReasonTrainAnchorMismatch, reportedCandidateID, reportedDiffBaseSHA, trigger.CandidateID, trigger.DiffBaseSHA)
	}
	return ""
}
