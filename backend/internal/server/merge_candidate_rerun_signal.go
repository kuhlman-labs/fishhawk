package server

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/orchestrator"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// runMergeCandidateRerunPayload is the run read's ADVISORY merge_candidate_rerun
// block (E86.54 / #4391): the run's newest merge-candidate verdict is FAILED
// and nothing has re-opened or rewritten the head since, so the operator may
// judge the failure infrastructure and call fishhawk_rebase_run_branch with
// rerun_failed_verify:true. The MCP mirror
// (backend/internal/mcpserver/client.go runMergeCandidateRerun) decodes it; the
// json tags MUST byte-match or a field silently decodes to its zero value.
type runMergeCandidateRerunPayload struct {
	// HeadSHA is the head the failed verdict judged.
	HeadSHA string `json:"head_sha"`
	// Cause is the failed pass's cause: base_advance, conflict_resolution or
	// fan_in.
	Cause string `json:"cause"`
	// FailedSequence is the failed merge_candidate_verified row's chain
	// sequence; a re-run voids exactly that row.
	FailedSequence int64 `json:"failed_sequence"`
	// QueuedFixupStageID and QueuedFixupSequence name the queued,
	// never-dispatched ADR-090 D6 fix-up the re-run would supersede in place
	// (and refund). Omitted when the implement stage sits at its review gate.
	QueuedFixupStageID  string `json:"queued_fixup_stage_id,omitempty"`
	QueuedFixupSequence int64  `json:"queued_fixup_sequence,omitempty"`
	// Note is one sentence naming what the re-run would do.
	Note string `json:"note"`
}

// mergeCandidateRerunHeadWritingCategories are the rows that put a NEW head on
// the run branch; one sequenced after the failed verdict means the failed head
// is no longer the one a re-run would judge. A performed branch_rebased is
// filtered separately (an already-up-to-date one writes nothing).
var mergeCandidateRerunHeadWritingCategories = []string{
	CategoryFixupPushed, CategoryConflictResolutionPushed, "child_pushed", CategoryOperatorCommitVouched,
}

// mergeCandidateRerunSignalFor builds the run read's merge_candidate_rerun
// block, or (nil, nil) when no re-run is advertisable. AUDIT-FIRST with NO forge
// call (the run read is hot), so it is ADVISORY: the verb re-reads the live PR
// head and is the authority. In order it answers nil when:
//
//   - the run is terminal, or no audit/run repository is wired;
//   - the run's newest DEPTH-1 merge_candidate_verified row is not failed (a
//     passed, not_executed or operator-void row); train rows (candidate_id
//     set, ADR-150 D3) are excluded before the newest is chosen (#5648 S4);
//   - a depth-1 stage_merge_candidate_verify_triggered row (a train trigger
//     is skipped, R9), or a head-writing row
//     (fixup_pushed, conflict_resolution_pushed, child_pushed,
//     operator_commit_vouched, a PERFORMED branch_rebased), follows it;
//   - the run has no implement stage.
//
// Use the same structural preview as a flagged retry, including the
// first-round proof. For queued D6 share the slot and occupied-base checks.
// Live PR and forge-backed queue eligibility belong only to POST. A read
// failure degrades to omission by the caller.
func (s *Server) mergeCandidateRerunSignalFor(ctx context.Context, runRow *run.Run) (*runMergeCandidateRerunPayload, error) {
	if runRow == nil || s.cfg.AuditRepo == nil || s.cfg.RunRepo == nil || runRow.State.IsTerminal() {
		return nil, nil
	}
	all, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runRow.ID, CategoryMergeCandidateVerified)
	if err != nil {
		return nil, err
	}
	// S4 (ADR-150 D3, #5648): train rows are filtered out BEFORE the newest
	// verdict is selected, so the signal is computed from the newest DEPTH-1
	// verdict only; a newer train row neither hides the run head's red nor
	// advertises a candidate commit.
	verdicts := make([]*audit.Entry, 0, len(all))
	for _, e := range all {
		var p mergeCandidateVerifiedPayload
		if json.Unmarshal(e.Payload, &p) == nil && mergeCandidateTrainRow(p) {
			continue
		}
		verdicts = append(verdicts, e)
	}
	failed := newestEntry(verdicts)
	if failed == nil {
		return nil, nil
	}
	var verdict mergeCandidateVerifiedPayload
	if json.Unmarshal(failed.Payload, &verdict) != nil || verdict.Result != mergeCandidateResultFailed || verdict.HeadSHA == "" {
		return nil, nil
	}
	triggers, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runRow.ID, CategoryStageMergeCandidateVerifyTriggered)
	if err != nil {
		return nil, err
	}
	var consumed *mergeCandidateVerifyTrigger
	for _, e := range triggers {
		if e.Sequence > failed.Sequence {
			// R9: a later TRAIN trigger is a candidate pass, not a re-run of
			// the run head, so it never withdraws the depth-1 signal.
			var t mergeCandidateVerifyTrigger
			if json.Unmarshal(e.Payload, &t) == nil && t.isTrain() {
				continue
			}
			return nil, nil
		}
		if e.Sequence == verdict.TriggerSequence {
			var t mergeCandidateVerifyTrigger
			if json.Unmarshal(e.Payload, &t) == nil {
				consumed = &t
			}
		}
	}
	if moved, err := s.mergeCandidateHeadWrittenAfter(ctx, runRow, failed.Sequence); err != nil || moved {
		return nil, err
	}
	stages, err := s.cfg.RunRepo.ListStagesForRun(ctx, runRow.ID)
	if err != nil {
		return nil, err
	}
	impl := consolidatedImplementStage(stages)
	if impl == nil || parsePRNumberFromURL(runRow.PullRequestURL) <= 0 || failed.StageID == nil || *failed.StageID != impl.ID || !validMergeCandidateCause(verdict.Cause) ||
		verdict.Cause == mergeCandidateCauseTrainCandidate || verdict.DiffBaseSHA != "" {
		return nil, nil
	}
	decl, err := firstFanInSpec(runRow)
	if err != nil {
		return nil, err
	}
	if fanInCommand(decl) == "" {
		return nil, nil
	}
	out := &runMergeCandidateRerunPayload{HeadSHA: verdict.HeadSHA, Cause: verdict.Cause, FailedSequence: failed.Sequence}
	switch impl.State {
	case run.StageStateSucceeded, run.StageStateAwaitingApproval:
		acc, err := s.firstRebaseAcceptance(ctx, runRow, stages)
		if err != nil {
			return nil, err
		}
		if acc != nil && verdict.TriggerSequence > 0 && (!consumed.populated() || consumed.Branch != orchestrator.ConsolidatedBranch(runRow.ID) || consumed.ExpectedHeadSHA != verdict.HeadSHA) {
			return nil, nil
		}
		if _, _, err := s.previewMergeCandidateVerify(ctx, impl.ID, acc != nil, false); err != nil {
			if errors.Is(err, run.ErrFixupNotApplicable) {
				return nil, nil
			}
			return nil, err
		}
		out.Note = "The newest merge-candidate verdict for " + verdict.HeadSHA + " FAILED. If the failure was infrastructure, fishhawk_rebase_run_branch rerun_failed_verify:true (with a reason) requests a verify-only pass. The verb checks the live PR and admission before voiding the failure."
		return out, nil
	case run.StageStatePending, run.StageStateAwaitingHostDispatch:
	default:
		return nil, nil
	}
	if consumed == nil || consumed.BaseRef == "" || consumed.Branch == "" {
		// Without the consumed trigger the occupied-base check has no
		// recorded branch and base to use.
		return nil, nil
	}
	p := mergeCandidateVerifyParams{Branch: consumed.Branch, BaseRef: consumed.BaseRef, HeadSHA: verdict.HeadSHA, Cause: verdict.Cause}
	q, refusal, err := s.queuedMergeCandidateFixupPreview(ctx, runRow, impl, p, rebaseOperatorActor(ctx))
	if err != nil || refusal != "" || q == nil {
		return nil, err
	}
	out.QueuedFixupStageID = impl.ID.String()
	out.QueuedFixupSequence = q.Trigger.Sequence
	out.Note = "the newest merge-candidate verdict for " + verdict.HeadSHA + " FAILED and its ADR-090 D6 fix-up is queued, never dispatched; if the failure was infrastructure, not the change, fishhawk_rebase_run_branch rerun_failed_verify:true (with a reason) supersedes that fix-up IN PLACE with a verify-only pass and refunds its fix-up pass (the stage keeps its place). Advisory: the verb re-checks eligibility under admission and can refuse before the marker or void."
	return out, nil
}

// mergeCandidateHeadWrittenAfter reports whether a head-writing row is
// sequenced after seq: one of mergeCandidateRerunHeadWritingCategories, or a
// branch_rebased row that performed a merge.
func (s *Server) mergeCandidateHeadWrittenAfter(ctx context.Context, runRow *run.Run, seq int64) (bool, error) {
	for _, c := range mergeCandidateRerunHeadWritingCategories {
		rows, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runRow.ID, c)
		if err != nil {
			return false, err
		}
		for _, e := range rows {
			if e.Sequence > seq {
				return true, nil
			}
		}
	}
	rebased, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runRow.ID, CategoryBranchRebased)
	if err != nil {
		return false, err
	}
	for _, e := range rebased {
		if e.Sequence <= seq {
			continue
		}
		var p struct {
			AlreadyUpToDate bool `json:"already_up_to_date"`
		}
		if json.Unmarshal(e.Payload, &p) != nil || !p.AlreadyUpToDate {
			return true, nil
		}
	}
	return false, nil
}

// newestEntry returns the highest-sequence entry, or nil.
func newestEntry(entries []*audit.Entry) *audit.Entry {
	var newest *audit.Entry
	for _, e := range entries {
		if newest == nil || e.Sequence > newest.Sequence {
			newest = e
		}
	}
	return newest
}
