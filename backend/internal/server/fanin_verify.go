package server

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
	"github.com/kuhlman-labs/fishhawk/backend/internal/orchestrator"
	"github.com/kuhlman-labs/fishhawk/backend/internal/planreview"
	"github.com/kuhlman-labs/fishhawk/backend/internal/prompt"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/spec"
)

// ADR-090 D5 (E83.33 / #4018): a decomposed parent's consolidated implement
// review is HELD until the consolidated fan-in head carries a `passed`
// merge-candidate verify, and that result is the authoritative parent-level
// verify evidence the review reads.
//
//   - holdConsolidatedReviewForFanInVerify is consulted by
//     DispatchConsolidatedReview once the compare has resolved the consolidated
//     head. It triggers the verify-only pass (system actor) when the head is
//     unverified and holds the round until a verdict lands. The pass ALWAYS
//     starts with cause fan_in (#4812, ADR-092 D1: fan_in precedes approval),
//     whatever the head classifies as, and fanInHoldOnStart reads the start
//     answer explicitly: only a triggered in_flight answer is a start.
//   - fanInVerifyGateRun turns the head's recorded `passed` row into the
//     GateVerifyRun runImplementReviewsForTree injects on a consolidated round.
//
//   - FanInVerifySettled (#4785) is the orchestrator's read-only
//     FanInVerifyGate: in a workflow that orders acceptance BEFORE review
//     (feature_change), Advance holds the parent's never-dispatched acceptance
//     stage `pending` while it answers unsettled, and fires
//     DispatchConsolidatedReview (whose hold below starts the pass).
//
// RELEASE needs no code here. The pass re-opened the parent implement stage and
// re-parked its review stage; the merge_candidate_verified report arm
// (succeedMergeCandidateVerifiedStage) settles the implement stage to the
// trigger's recorded PriorState and calls Orchestrator.Advance explicitly
// (approval condition C1 on #4018), which re-walks the review stage and
// re-enters DispatchConsolidatedReview; the #1063 existing-children guard keeps
// the re-opened parent implement from re-minting children. With acceptance
// ahead of review (#4785) the pass re-parks no review (it is still pending) and
// that same Advance reaches the pending acceptance stage instead: it finds the
// head settled through FanInVerifySettled, dispatches acceptance and re-fires
// DispatchConsolidatedReview, whose hold now releases the consolidated round.
// During first-round recovery (#5920) the order changes. FanInRecovery
// keeps acceptance held until the first review start, unless no reviewers
// are declared and the live head is settled successfully.

// A vouch or older runner receipt cannot discharge the first review's
// verify requirement on a different tip. A verify trigger is not a repair.
func (first *firstFanInRound) needsRepairVerify(head, command string) bool {
	return first != nil && command != "" && first.repair && first.pushed != head
}

// Call only for a proven never-started parent. Reuse the recovery snapshot
// when available. Fenced starts read the repair history under admission.
func (s *Server) firstFanInVerifyState(ctx context.Context, r *run.Run, implID uuid.UUID, head, command string, rows []*audit.Entry) (mergeCandidateState, error) {
	state, err := s.mergeCandidateVerifyStateForCommand(ctx, r, head, command)
	if err != nil || state.State != mergeCandidateStateNotRequired || command == "" {
		return state, err
	}
	if rows == nil {
		rows, err = s.cfg.AuditRepo.ListForRun(ctx, r.ID)
		if err != nil {
			return mergeCandidateState{}, err
		}
	}
	var first firstFanInRound
	// A standalone runner receipt is not evidence of a repair trigger.
	if err := first.readPasses(rows, implID); err != nil && first.repair {
		return mergeCandidateState{}, err
	}
	if first.needsRepairVerify(head, command) {
		return s.mergeCandidateVerdictState(ctx, r.ID, head, mergeCandidateCauseFanIn)
	}
	return state, nil
}

// holdConsolidatedReviewForFanInVerify reports whether the consolidated review
// for headSHA must be held (ADR-090 D5). runRow is a decomposed parent (the
// caller has already established it has children); base and branch are the
// consolidated compare's base ref and branch.
//
// Answers, by the head's merge-candidate state:
//
//   - not_required (no declared verify command, D4, or a head the runner
//     already gated) and passed: release, except a different or missing
//     repair push requires verification of the live tip before first review.
//   - failed: hold, and start nothing. The merge gate names fishhawk_fixup_stage
//     and the report arm already applied D6; a fix-up's new head is runner-gated.
//   - in_flight: hold; the live pass's report releases it.
//   - unverified: start the pass under the system actor with cause fan_in and
//     hold (#4812). The cause is FORCED: a consolidated head carrying a base
//     merge classifies base_advance (or conflict_resolution), a serialized
//     cause the ADR-092 queue would route into serializeMergeCandidateVerifyPass,
//     which answers not_queued (and starts nothing) for a parent whose
//     consolidated review has not run. The start answer is read by
//     fanInHoldOnStart: not_required or passed (the chain moved between the two
//     reads) releases; a triggered in_flight is the only answer logged as a
//     started pass; every other answer holds with a log naming it.
//
// FAIL-CLOSED: a state read error, a refused start, or an unknown state holds
// with a WARN. Dispatching the gating review on a head whose verify state is
// unknown is exactly the gap D5 closes; the merge gate fails closed on the same
// read, so the hold is never the only signal.
func (s *Server) holdConsolidatedReviewForFanInVerify(ctx context.Context, runRow *run.Run, base, branch, headSHA string) bool {
	logAttrs := []slog.Attr{
		slog.String("run_id", runRow.ID.String()),
		slog.String("head_sha", headSHA),
	}
	command, err := s.fanInVerifyCommand(ctx, runRow)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "consolidated review: cannot determine verify declaration, holding review",
			append(logAttrs, slog.String("error", err.Error()))...)
		return true
	}
	first, _ := ctx.Value(firstFanInRoundKey{}).(*firstFanInRound)
	needsPass := first.needsRepairVerify(headSHA, command)
	state, err := s.mergeCandidateVerifyStateForCommand(ctx, runRow, headSHA, command)
	if err == nil && needsPass && state.State == mergeCandidateStateNotRequired {
		state, err = s.mergeCandidateVerdictState(ctx, runRow.ID, headSHA, mergeCandidateCauseFanIn)
	}
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"consolidated review: merge-candidate verify state unreadable — holding the review (ADR-090 D5, fail-closed)",
			append(logAttrs, slog.String("error", err.Error()))...)
		return true
	}
	switch state.State {
	case mergeCandidateStateNotRequired, mergeCandidateStatePassed:
		return false
	case mergeCandidateStateFailed:
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"consolidated review: merge-candidate verify FAILED for the fan-in head — holding the review; route a fix-up with fishhawk_fixup_stage",
			append(logAttrs, slog.String("cause", state.Cause))...)
		return true
	case mergeCandidateStateInFlight:
		s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo,
			"consolidated review: merge-candidate verify pass in flight for the fan-in head — holding the review until it reports",
			append(logAttrs, slog.String("stage_id", state.StageID.String()))...)
		return true
	case mergeCandidateStateUnverified:
		// #4812, ADR-092 D1 (fan_in precedes approval): the hold gates the
		// consolidated review that precedes approval, so its pass is never a
		// queue-serialized cause, even when the head classifies base_advance (an
		// operator-vouched or server-advanced base merge) or conflict_resolution.
		// The merge gate still reads a verdict for exactly the merge-time head,
		// and a later base advance at merge goes through the queue as today.
		cause := mergeCandidateCauseFanIn
		logAttrs = append(logAttrs, slog.String("head_cause", state.Cause))
		start, refusal := s.startMergeCandidateVerifyPass(ctx, runRow.ID, mergeCandidateVerifyParams{
			Branch:  branch,
			BaseRef: base,
			HeadSHA: headSHA,
			Cause:   cause,
		}, mergeCandidateSystemActor())
		if needsPass && start != nil && start.State == mergeCandidateStateNotRequired {
			return true
		}
		return s.fanInHoldOnStart(ctx, logAttrs, cause, start, refusal)
	default:
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"consolidated review: unknown merge-candidate verify state — holding the review",
			append(logAttrs, slog.String("state", state.State))...)
		return true
	}
}

// fanInHoldOnStart reads the answer of the D5 hold's pass start and reports
// whether the consolidated review must be held (#4812). Only an in_flight answer
// that THIS start triggered is logged as a started pass; every other answer is
// named by its state, so a start that enqueued or started nothing can never
// read as a live pass:
//
//   - a refusal or a nil answer: hold, WARN;
//   - not_required or passed: release (the chain moved between the two reads);
//   - in_flight, triggered: hold, INFO "pass started";
//   - in_flight, untriggered: hold, INFO (a live pass already runs for the head);
//   - failed: hold, WARN naming the fix-up;
//   - not_queued, held, or an unknown state: hold, WARN naming start_state.
func (s *Server) fanInHoldOnStart(ctx context.Context, logAttrs []slog.Attr, cause string,
	start *mergeCandidateVerifyStart, refusal *mergeCandidateVerifyRefusal) bool {
	if refusal != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"consolidated review: merge-candidate verify pass could not be started — holding the review",
			append(logAttrs, slog.String("refusal", refusal.Reason))...)
		return true
	}
	if start == nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"consolidated review: merge-candidate verify start returned no answer — holding the review",
			append(logAttrs, slog.String("cause", cause))...)
		return true
	}
	if start.State == mergeCandidateStateNotRequired || start.State == mergeCandidateStatePassed {
		return false
	}
	if start.State == mergeCandidateStateInFlight && start.Triggered {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo,
			"consolidated review: merge-candidate verify pass started for the fan-in head — holding the review; dispatch the parent implement stage",
			append(logAttrs,
				slog.String("cause", cause),
				slog.String("stage_id", start.StageID.String()),
				slog.Bool("triggered", true))...)
		return true
	}
	attrs := append(logAttrs, slog.String("cause", cause), slog.String("start_state", start.State))
	switch start.State {
	case mergeCandidateStateInFlight:
		s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo,
			"consolidated review: merge-candidate verify pass already in flight for the fan-in head — holding the review until it reports",
			append(attrs, slog.String("stage_id", start.StageID.String()))...)
	case mergeCandidateStateFailed:
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"consolidated review: merge-candidate verify FAILED for the fan-in head — holding the review; route a fix-up with fishhawk_fixup_stage",
			attrs...)
	case mergeCandidateStateNotQueued:
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"consolidated review: the merge-candidate verify start answered not_queued: nothing was enqueued or started — holding the review",
			attrs...)
	case mergeCandidateStateHeld:
		liveRunID := ""
		if start.LiveRunID != nil {
			liveRunID = start.LiveRunID.String()
		}
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"consolidated review: the merge-candidate verify start answered held behind the base's live pass: nothing was started — holding the review",
			append(attrs, slog.Int("position", start.Position), slog.String("live_run_id", liveRunID))...)
	default:
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"consolidated review: unknown merge-candidate verify start answer — holding the review",
			attrs...)
	}
	return true
}

var _ orchestrator.FanInVerifyGate = (*Server)(nil)
var _ orchestrator.FanInRecoveryGate = (*Server)(nil)

// Only the static operation crosses the HTTP boundary. The wrapped store or
// forge error stays in the correlated server log.
type fanInReadError struct {
	op  string
	err error
}

func (e *fanInReadError) Error() string {
	if e.err == nil {
		return e.op
	}
	return e.op + ": " + e.err.Error()
}

func (e *fanInReadError) Unwrap() error { return e.err }

// firstFanInSpec distinguishes D4 from a broken declaration.
func firstFanInSpec(r *run.Run) (spec.Stage, error) {
	parsed, err := spec.ParseBytes(r.WorkflowSpec)
	if err != nil {
		return spec.Stage{}, &fanInReadError{"invalid workflow spec", err}
	}
	wf, ok := parsed.Workflows[r.WorkflowID]
	if !ok {
		return spec.Stage{}, &fanInReadError{"missing workflow", nil}
	}
	// Match resolveVerifyConfig: prefer the stage ID, then fall back to type.
	for _, st := range wf.Stages {
		if st.ID == string(run.StageTypeImplement) {
			return st, nil
		}
	}
	for _, st := range wf.Stages {
		if st.Type == spec.StageTypeImplement {
			return st, nil
		}
	}
	return spec.Stage{}, &fanInReadError{"missing implement declaration", nil}
}

// Preserve the legacy D4 answer on unusable snapshots outside the
// never-started parent path. A valid declaration needs no extra reads.
func (s *Server) fanInVerifyCommand(ctx context.Context, r *run.Run) (string, error) {
	decl, err := firstFanInSpec(r)
	if err == nil {
		return fanInCommand(decl), nil
	}
	if first, _ := ctx.Value(firstFanInRoundKey{}).(*firstFanInRound); first != nil {
		return "", err
	}
	if s.cfg.RunRepo == nil || r.DecomposedFrom != nil || r.PullRequestURL == nil {
		return "", nil
	}
	stages, readErr := s.cfg.RunRepo.ListStagesForRun(ctx, r.ID)
	if readErr != nil {
		return "", readErr
	}
	first, readErr := orchestrator.FirstConsolidatedReviewPending(ctx, s.cfg.RunRepo, s.cfg.AuditRepo, r, stages)
	if !first {
		return "", readErr
	}
	return "", err
}

func fanInCommand(decl spec.Stage) string {
	if decl.Executor.Verify == nil {
		return ""
	}
	return decl.Executor.Verify.Command
}

// firstFanInCompare pins a capped listing to the real ref. A review also
// needs the patch from that immutable object, even if the branch moves again.
// Preserve file truncation on the returned patch.
func firstFanInCompare(ctx context.Context, c patchComparer, scope forge.CredentialScope, repo forge.RepoRef, base, branch string) (*forge.ComparePatchResult, error) {
	cmp, err := c.ComparePatch(ctx, scope, repo, base, branch)
	if err != nil {
		return nil, &fanInReadError{"compare consolidated branch", err}
	}
	if cmp == nil {
		return nil, &fanInReadError{"nil comparison", nil}
	}
	if !cmp.CommitsTruncated {
		if cmp.HeadSHA == "" {
			return nil, &fanInReadError{"empty consolidated head", nil}
		}
		return cmp, nil
	}
	probe, ok := c.(branchExistenceProber)
	if !ok {
		return nil, &fanInReadError{"branch ref lookup unsupported", nil}
	}
	tip, found, err := probe.GetBranchSHA(ctx, scope, repo, branch)
	if err != nil {
		return nil, &fanInReadError{"read branch ref", err}
	}
	if !found {
		return nil, &fanInReadError{"branch ref missing", nil}
	}
	if tip == "" {
		return nil, &fanInReadError{"empty branch ref", nil}
	}
	pinned, err := c.ComparePatch(ctx, scope, repo, base, tip)
	if err != nil || pinned == nil || (!pinned.CommitsTruncated && pinned.HeadSHA != tip) {
		return nil, &fanInReadError{"compare pinned consolidated head", err}
	}
	result := *pinned
	result.HeadSHA = tip
	return &result, nil
}

func (s *Server) firstFanInTip(ctx context.Context, r *run.Run) (base, head, unavailable string, err error) {
	c, scope, repo, unavailable := s.forgeCompareFor(r)
	if unavailable != "" {
		return "", "", unavailable, nil
	}
	base, err = s.resolveRunDefaultBranch(ctx, r)
	if err != nil || base == "" {
		return "", "", "", &fanInReadError{"resolve default branch", err}
	}
	cmp, err := firstFanInCompare(ctx, c, scope, repo, base, orchestrator.ConsolidatedBranch(r.ID))
	if err != nil {
		return "", "", "", err
	}
	return base, cmp.HeadSHA, "", nil
}

// firstFanInHistory folds the chain in sequence order. Failure alone is
// #4785's normal first park. A retry, a repair or a move off that head
// invalidates the park. Neither a successful report nor restoration of
// implement ends recovery. Acceptance settlement ends this history forever.
func firstFanInHistory(rows []*audit.Entry, impl, acc *run.Stage, branch string) (recovering bool, failedHead string) {
	var trigger mergeCandidateVerifyTrigger
	var seq int64
	var retry bool
	for _, e := range rows {
		onImpl := e.StageID != nil && *e.StageID == impl.ID
		switch e.Category {
		case "implement_review_started":
			return false, ""
		case CategoryAcceptanceOutcomeRecorded, CategoryAcceptanceSkippedOutOfScope:
			if e.StageID == nil || *e.StageID == acc.ID {
				return false, ""
			}
		case CategoryBranchRebased:
			var move struct {
				Branch          string `json:"branch"`
				AlreadyUpToDate bool   `json:"already_up_to_date"`
				NewHead         string `json:"new_head_sha"`
				Merge           string `json:"merge_commit_sha"`
			}
			if json.Unmarshal(e.Payload, &move) == nil && !move.AlreadyUpToDate &&
				(move.Branch == "" || move.Branch == branch) && (move.NewHead != "" || move.Merge != "") {
				retry = true
			}
		case CategoryOperatorCommitVouched:
			var vouch struct {
				Head string `json:"vouched_sha"`
			}
			if json.Unmarshal(e.Payload, &vouch) == nil && vouch.Head != "" {
				retry = true
			}
		case categoryReviewRoundRerunRequested:
			var req reviewRoundRerunRequestedPayload
			if onImpl && json.Unmarshal(e.Payload, &req) == nil && req.FirstRound {
				retry = true
			}
		case CategoryStageMergeCandidateVerifyTriggered:
			if !onImpl {
				continue
			}
			var tr mergeCandidateVerifyTrigger
			if json.Unmarshal(e.Payload, &tr) != nil || !tr.populated() || tr.Cause != mergeCandidateCauseFanIn ||
				tr.Branch != branch || tr.PriorState != string(run.StageStateSucceeded) || tr.ReparkedReviewStageID != "" || tr.SupersedesFixupTriggerSequence != 0 {
				recovering, failedHead, retry, trigger = false, "", false, mergeCandidateVerifyTrigger{}
				continue
			}
			recovering = recovering || retry || failedHead != ""
			trigger, seq, failedHead = tr, e.Sequence, ""
		case CategoryMergeCandidateVerified:
			if !onImpl {
				continue
			}
			var v mergeCandidateVerifiedPayload
			if json.Unmarshal(e.Payload, &v) != nil || v.Cause != mergeCandidateCauseFanIn || v.CandidateID != "" || v.DiffBaseSHA != "" ||
				v.HeadSHA == "" || v.HeadSHA != trigger.ExpectedHeadSHA || (seq != 0 && v.TriggerSequence != 0 && v.TriggerSequence != seq) {
				continue
			}
			switch v.Result {
			case mergeCandidateResultFailed:
				failedHead = v.HeadSHA
			case mergeCandidateResultNotExecuted:
				recovering, failedHead = true, ""
			case mergeCandidateResultPassed:
				failedHead = ""
			}
		case CategoryStageFixupTriggered:
			if !onImpl {
				continue
			}
			var fix struct {
				fixupTriggerAnchors
				Reparked string `json:"reparked_acceptance_stage_id"`
				Reopened string `json:"reopened_acceptance_stage_id"`
			}
			recovering = (recovering || failedHead != "") && json.Unmarshal(e.Payload, &fix) == nil && fix.Delegated == "" &&
				fix.PriorState == string(run.StageStateSucceeded) && fix.ReparkedReviewStageID == "" && fix.Reparked == "" && fix.Reopened == ""
			failedHead, trigger = "", mergeCandidateVerifyTrigger{}
		case CategoryStageFixupSuperseded:
			if onImpl {
				recovering, failedHead, retry, trigger = false, "", false, mergeCandidateVerifyTrigger{}
			}
		}
	}
	return recovering || (retry && trigger.ExpectedHeadSHA != ""), failedHead
}

// FanInRecovery is read-only. The orchestrator proves a live parent with
// actual children and supplies its fresh admission snapshot under the
// acceptance lock. Never acquire the implement lock or dispatch from here.
func (s *Server) FanInRecovery(ctx context.Context, r *run.Run, stages []*run.Stage) (orchestrator.FanInRecoveryAnswer, error) {
	var inactive orchestrator.FanInRecoveryAnswer
	impl, acc := run.FirstFanInStages(stages)
	if impl == nil || s.cfg.AuditRepo == nil {
		return inactive, nil
	}
	rows, err := s.cfg.AuditRepo.ListForRun(ctx, r.ID)
	if err != nil {
		return inactive, &fanInReadError{"read recovery audit", err}
	}
	recovering, failed := firstFanInHistory(rows, impl, acc, orchestrator.ConsolidatedBranch(r.ID))
	if !recovering && failed == "" {
		return inactive, nil
	}
	// A manual reopen starts a different acceptance episode, even if
	// the first episode never recorded a verdict (#3176).
	_, reopened, err := s.latestAcceptanceEpisodeRestartSeq(ctx, r.ID, acc.ID)
	if err != nil {
		return inactive, &fanInReadError{"read acceptance restart", err}
	}
	if reopened {
		return inactive, nil
	}
	answer := orchestrator.FanInRecoveryAnswer{Applicable: true}
	if s.cfg.RunRepo == nil {
		answer.UnavailableReason = orchestrator.FanInVerifyUnavailableNoRunRepo
		return answer, nil
	}
	if recovering && impl.State != run.StageStateSucceeded {
		answer.Held = true
		if impl.State == run.StageStatePending || impl.State == run.StageStateAwaitingHostDispatch {
			answer.Remedy = "dispatch the parent implement stage with fishhawk_dispatch_stage and await its report"
		} else {
			answer.Remedy = "await the parent implement report"
		}
		return answer, nil
	}
	base, head, reason, err := s.firstFanInTip(ctx, r)
	if err != nil {
		return inactive, err
	}
	if reason != "" {
		answer.UnavailableReason = orchestrator.FanInVerifyUnavailableForgeNotWired
		answer.UnavailableDetail = reason
		return answer, nil
	}
	if !recovering && head == failed {
		return inactive, nil
	}
	decl, err := firstFanInSpec(r)
	if err != nil {
		return inactive, err
	}
	state, err := s.firstFanInVerifyState(ctx, r, impl.ID, head, fanInCommand(decl), rows)
	if err != nil {
		return inactive, &fanInReadError{"read merge-candidate verdict state", err}
	}
	answer.Base, answer.HeadSHA, answer.Held = base, head, true
	var reviewers spec.ReviewersConfig
	if cfg := s.resolveStageReviewers(ctx, r, spec.StageTypeImplement); cfg != nil {
		reviewers = *cfg
	}
	remedy := "use plain confirmed POST rebase-branch (fishhawk_rebase_run_branch with confirm:true)"
	if planreview.ResolveAuthority(reviewers) == planreview.AuthorityAdvisory && s.defaultPlanReviewer() != nil {
		remedy += " or reviews/rerun (fishhawk_rerun_review)"
	}
	switch state.State {
	case mergeCandidateStateInFlight:
		answer.Remedy = "await the in-flight verify pass report"
	case mergeCandidateStateFailed:
		answer.Remedy = "for infrastructure failure use fishhawk_rebase_run_branch with confirm:true, rerun_failed_verify:true and a reason. For a real failure use a non-agent operator credential for a bounded, nondelegated fishhawk_fixup_stage with operator_concern"
	case mergeCandidateStateUnverified:
		answer.RequestReview = true
		answer.Remedy = "unverified consolidated head, " + remedy
	case mergeCandidateStatePassed, mergeCandidateStateNotRequired:
		if reviewers.AgentCount() == 0 {
			answer.Held = false
		} else if s.defaultPlanReviewer() == nil {
			answer.Remedy = "restore the reviewer backend and then retry plain confirmed rebase-branch, or cancel the run"
		} else {
			answer.RequestReview = true
			answer.Remedy = "verify settled but the first review has not started, " + remedy + " or await the next Advance"
		}
	default:
		return inactive, &fanInReadError{"unknown merge-candidate state", nil}
	}
	return answer, nil
}

// FanInVerifySettled reports whether a decomposed parent's consolidated head
// has a SETTLED merge-candidate verify (#4785) — the orchestrator's read-only
// FanInVerifyGate, consulted before it dispatches the parent's acceptance stage
// in a workflow that orders acceptance ahead of review. It starts nothing:
// DispatchConsolidatedReview's D5 hold owns the start.
//
// The head is resolved with the SAME forgeCompareFor + ComparePatch(base,
// branch) runConsolidatedReviewRound uses, so this read and the D5 hold bind to
// the identical head. Answers:
//
//   - a child run or a run with no decomposed children: settled (true) with NO
//     reason — no verify is owed there;
//   - a nil RunRepo or a forge that is not wired: settled (true), because
//     DispatchConsolidatedReview skips those too and holding would wedge
//     acceptance with nothing to release it. Unlike the two arms above, these
//     are FAIL-OPEN releases, so the answer carries an UnavailableReason
//     (no_run_repo, forge_not_wired with forgeCompareFor's own text as the
//     detail, #4792) for the orchestrator to log and record. The reason and
//     detail are closed vocabulary or server-built text: never a wrapped
//     upstream error and never the installation-ref tail;
//   - passed, not_required and FAILED: initially settled (#4785). D5 and
//     the merge gate still block a failed head. An applicable FanInRecovery
//     decision takes precedence here, including for a second failure.
//   - unverified (which covers a not_executed verdict) and in_flight, or any
//     unknown state: not settled (false);
//   - a run, children, compare or state read error: the error (the caller
//     keeps acceptance pending and the next Advance retries).
//
// HeadSHA (#4846) is the compared consolidated head on every compare-derived
// answer (settled or not), and empty on every arm that compared nothing (no run
// repository, a child, no children, a forge that is not wired).
func (s *Server) FanInVerifySettled(ctx context.Context, runID uuid.UUID, base, branch string) (orchestrator.FanInVerifyAnswer, error) {
	if s.cfg.RunRepo == nil {
		return orchestrator.FanInVerifyAnswer{Settled: true, UnavailableReason: orchestrator.FanInVerifyUnavailableNoRunRepo}, nil
	}
	runRow, err := s.cfg.RunRepo.GetRun(ctx, runID)
	if err != nil {
		return orchestrator.FanInVerifyAnswer{}, fmt.Errorf("fan-in verify: get run: %w", err)
	}
	if runRow.DecomposedFrom != nil {
		return orchestrator.FanInVerifyAnswer{Settled: true}, nil
	}
	children, err := s.cfg.RunRepo.ListRuns(ctx, run.ListRunsFilter{DecomposedFrom: &runID, Limit: 1})
	if err != nil {
		return orchestrator.FanInVerifyAnswer{}, fmt.Errorf("fan-in verify: list children: %w", err)
	}
	if len(children) == 0 {
		return orchestrator.FanInVerifyAnswer{Settled: true}, nil
	}
	comparer, scope, repo, reason := s.forgeCompareFor(runRow)
	if reason != "" {
		return orchestrator.FanInVerifyAnswer{Settled: true, UnavailableReason: orchestrator.FanInVerifyUnavailableForgeNotWired, UnavailableDetail: reason}, nil
	}
	cmp, err := comparer.ComparePatch(ctx, scope, repo, base, branch)
	if err != nil {
		return orchestrator.FanInVerifyAnswer{}, fmt.Errorf("fan-in verify: compare patch: %w", err)
	}
	if cmp == nil {
		return orchestrator.FanInVerifyAnswer{}, &fanInReadError{"nil comparison", nil}
	}
	// LOG-ONLY divergence (#4874). The D5 hold and every parent gate bind the
	// LIVE head; acceptance reads the ledger head (acceptanceHeadAsOf). They
	// agree on every clean Fishhawk-recorded advance and on a server-VERIFIED
	// vouch of the live head (#4856's walk arm, which the acceptance walk now
	// reads), so neither WARNs. An unrecorded, unclean or unverified-vouch
	// head can still diverge: that is WARN-logged here and changes no answer,
	// and no audit row records it.
	ledgerHead, ledgerErr := s.acceptanceHeadAsOf(ctx, runID, 0, false)
	if ledgerErr != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"fan-in verify: acceptance ledger head unreadable; the live-head answer stands",
			slog.String("run_id", runID.String()),
			slog.String("live_head_sha", cmp.HeadSHA),
			slog.String("error", ledgerErr.Error()))
	} else if ledgerHead != "" && cmp.HeadSHA != "" && ledgerHead != cmp.HeadSHA {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"fan-in verify: the live consolidated head differs from the acceptance ledger head; the live-head answer stands",
			slog.String("run_id", runID.String()),
			slog.String("live_head_sha", cmp.HeadSHA),
			slog.String("ledger_head_sha", ledgerHead))
	}
	command, err := s.fanInVerifyCommand(ctx, runRow)
	if err != nil {
		return orchestrator.FanInVerifyAnswer{}, err
	}
	state, err := s.mergeCandidateVerifyStateForCommand(ctx, runRow, cmp.HeadSHA, command)
	if err != nil {
		return orchestrator.FanInVerifyAnswer{}, fmt.Errorf("fan-in verify: merge-candidate verify state: %w", err)
	}
	// Every compare-derived answer carries the head it judged (#4846), so the
	// orchestrator binds the hold and the short-circuit verdict to the same
	// consolidated head the D5 hold reads.
	switch state.State {
	case mergeCandidateStateNotRequired, mergeCandidateStatePassed, mergeCandidateStateFailed:
		return orchestrator.FanInVerifyAnswer{Settled: true, HeadSHA: cmp.HeadSHA}, nil
	default:
		return orchestrator.FanInVerifyAnswer{HeadSHA: cmp.HeadSHA}, nil
	}
}

// runFanInVerifyUnavailablePayload is the run-status block distilled from the
// newest fan_in_verify_unavailable audit row (#4792): a decomposed parent's
// acceptance stage was RELEASED with no consolidated fan-in verify consulted.
// Reason is one of the orchestrator.FanInVerifyUnavailable* constants and
// Detail its bounded, server-built text (base-resolution detail is
// defaultbranch.ReasonOf's closed vocabulary; forge lookup detail is
// forgeCompareFor's constant text, which omits wrapped upstream errors and
// installation-ref tails; parse-repo detail carries only the run's own repo).
// Note is server-built advisory text; it is display-only and never a gate input.
type runFanInVerifyUnavailablePayload struct {
	Reason            string `json:"reason"`
	Detail            string `json:"detail,omitempty"`
	AcceptanceStageID string `json:"acceptance_stage_id"`
	Note              string `json:"note"`
}

// fanInVerifyUnavailableForRun distills the newest fan_in_verify_unavailable
// audit row for the run into the run-status block (#4792), mirroring
// reviewHeadMismatchForRun's best-effort posture: nil AuditRepo -> nil, list
// error -> WARN + nil, no row -> nil, undecodable newest row -> WARN + nil. The
// newest row wins (ListForRunByCategory is sequence-ascending). It never fails
// the read.
func (s *Server) fanInVerifyUnavailableForRun(ctx context.Context, runID uuid.UUID) *runFanInVerifyUnavailablePayload {
	if s.cfg.AuditRepo == nil {
		return nil
	}
	entries, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, orchestrator.CategoryFanInVerifyUnavailable)
	if err != nil {
		s.cfg.Logger.Warn("run status: list fan_in_verify_unavailable failed; omitting fan_in_verify_unavailable block",
			"run_id", runID.String(), "error", err.Error())
		return nil
	}
	if len(entries) == 0 {
		return nil
	}
	newest := entries[len(entries)-1]
	var p orchestrator.FanInVerifyUnavailablePayload
	if uerr := json.Unmarshal(newest.Payload, &p); uerr != nil {
		s.cfg.Logger.Warn("run status: decode fan_in_verify_unavailable payload failed; omitting fan_in_verify_unavailable block",
			"run_id", runID.String(), "error", uerr.Error())
		return nil
	}
	return &runFanInVerifyUnavailablePayload{
		Reason:            p.Reason,
		Detail:            p.Detail,
		AcceptanceStageID: p.AcceptanceStageID,
		Note: "Acceptance was released on an unverified consolidated head (" + p.Reason +
			"): no consolidated fan-in verify was consulted. The ADR-090 merge gate still applies to the consolidated head.",
	}
}

// fanInVerifyGateRun returns the authoritative parent-level verify evidence for
// a consolidated review round of headSHA: the recorded `passed`
// merge-candidate verify bound to EXACTLY that head (D2), as one GateVerifyRun
// plus a matching summary. It answers nil, nil for every other round — a round
// whose context carries no consolidated origin (every ordinary run, and a
// parent's fix-up re-review, which carries its own bundle evidence), a head
// with no passed verdict — so those prompts stay byte-identical.
//
// The origin key is the #4077 round source, which DispatchConsolidatedReview
// stamps and the boot re-dispatch of an orphaned consolidated round restores,
// so a re-dispatched round reads the same evidence. The output tail is the
// runner-redacted, server-bounded tail of the recorded row; it is UNTRUSTED,
// and the gate-evidence renderer frames every verify tail inside the #3192
// verify-output envelope. A chain read error is WARN-logged and contributes
// nothing: the hold already decided this round may run, so the degrade is the
// pre-ADR-090 evidence (the per-slice rollup and its named
// decomposed_parent_no_parent_level_verify absence), never a blocked review.
func (s *Server) fanInVerifyGateRun(ctx context.Context, runID uuid.UUID, headSHA string) (*prompt.GateVerifyRun, *prompt.GateVerifySummary) {
	src, ok := reviewRoundSourceFrom(ctx)
	if !ok || src.Origin != reviewRoundOriginConsolidated || headSHA == "" || s.cfg.AuditRepo == nil {
		return nil, nil
	}
	verdict, err := s.newestMergeCandidateVerdict(ctx, runID, headSHA)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"consolidated review: merge-candidate verdict unreadable — no parent-level verify evidence for this round",
			slog.String("run_id", runID.String()),
			slog.String("head_sha", headSHA),
			slog.String("error", err.Error()))
		return nil, nil
	}
	if verdict == nil || verdict.Result != mergeCandidateResultPassed {
		return nil, nil
	}
	return &prompt.GateVerifyRun{
		Command:    verdict.VerifyCommand,
		ExitCode:   0,
		HeadSHA:    headSHA,
		Outcome:    mergeCandidateResultPassed,
		OutputTail: verdict.OutputTail,
	}, &prompt.GateVerifySummary{
		Outcome:       mergeCandidateResultPassed,
		Iterations:    1,
		MaxIterations: 1,
	}
}
