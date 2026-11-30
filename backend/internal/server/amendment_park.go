package server

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/scopeamendment"
)

// Amendment-pending park (#5412). An implement stage whose agent phase ended
// with a mid-stage scope amendment still pending is PARKED in
// awaiting_scope_decision instead of failing. The runner reports it through
// POST /v0/runs/{run_id}/pull-request {outcome:"amendment_park"} after its
// flagged trace upload held the stage running. Deciding every pending amendment
// through fishhawk_decide_scope_amendment resumes the stage in place: it moves
// to pending, Advance re-enters ordinary admission (a local run re-queues for a
// local-implement slot), and the re-dispatched agent re-runs from base with the
// approved paths folded. The parked tree stays on its checkpoint ref and is NOT
// restored.
const (
	// CategoryStageAmendmentParked is written once per amendment park, in the
	// same transaction as the running -> awaiting_scope_decision move.
	// INTERNAL, run-bound-readable (ADR-106 interim intent).
	CategoryStageAmendmentParked = "stage_amendment_parked"
	// CategoryStageAmendmentParkResumed is written once per resume, in the same
	// transaction as the awaiting_scope_decision -> pending move. It is NOT
	// scope_completeness_exempted, so it never authorizes a held-commit PR-open.
	// INTERNAL, run-bound-readable (ADR-106 interim intent).
	CategoryStageAmendmentParkResumed = "stage_amendment_park_resumed"

	// outcomeAmendmentPark is the /pull-request outcome. It MIRRORS the runner's
	// upload amendment-park report.
	outcomeAmendmentPark = "amendment_park"

	// Refusal codes. errCodeAmendmentParkNotPending is the ONE code the runner
	// maps to its typed sentinel (upload.ErrAmendmentParkNotPending).
	errCodeAmendmentParkNotPending       = "amendment_park_not_pending"
	errCodeAmendmentParkIneligible       = "amendment_park_ineligible"
	errCodeAmendmentParkLost             = "amendment_park_lost"
	errCodeAmendmentParkRequiresDecision = "amendment_park_requires_amendment_decision"
	errCodeAmendmentParked               = "amendment_parked"
	errCodeAmendmentParkTraceHeld        = "amendment_park_trace_held"

	amendmentParkReason = "the agent phase ended with a mid-stage scope amendment still pending; the stage is parked, not failed"
	amendmentParkResume = "deciding every pending amendment (approve or deny) with fishhawk_decide_scope_amendment resumes the stage in place: " +
		"the agent re-runs from base with approved paths folded, then the committed gate and verify-fix reinvoke run"

	// amendParkRecheckSubject is the decided_by of a resume the post-CAS
	// re-check performs (the amendments were decided by their own operators;
	// their rows carry those subjects).
	amendParkRecheckSubject = "fishhawk:amendment_park_recheck"
)

// checkpointSHAPattern is a full 40-hex git object id (approval condition 6).
var checkpointSHAPattern = regexp.MustCompile(`^[0-9a-f]{40}$`)

// amendParkCheckpointLeaf matches the counter the runner appends to the
// amendment-park checkpoint leaf.
var amendParkCheckpointLeaf = regexp.MustCompile(`^[0-9]{1,9}$`)

// amendParkAdvance is the Advance seam the resume calls best-effort after a
// winning resume commit. It is a package variable so a test can count calls; no
// server test wires the real orchestrator.
var amendParkAdvance = func(ctx context.Context, s *Server, runID uuid.UUID) error {
	if s.cfg.Orchestrator == nil {
		return nil
	}
	_, err := s.cfg.Orchestrator.Advance(ctx, runID)
	return err
}

// pullRequestAmendmentParkResponse is the 200 body of an amendment_park report.
// Resumed is true when the stage is no longer parked by the time the handler
// answers (the post-CAS re-check resumed it, or a redelivery found it resumed).
type pullRequestAmendmentParkResponse struct {
	StageID   uuid.UUID `json:"stage_id"`
	Outcome   string    `json:"outcome"`
	Resumed   bool      `json:"resumed"`
	Duplicate bool      `json:"duplicate,omitempty"`
}

// validateAmendmentParkCheckpoint checks the optional checkpoint fields against
// the URL's run and stage ids (approval condition 6). An empty pair is the
// runner's fail-open pin; a half-present or malformed pair is refused.
func validateAmendmentParkCheckpoint(runID, stageID uuid.UUID, ref, sha string) error {
	if ref == "" && sha == "" {
		return nil
	}
	if !checkpointSHAPattern.MatchString(sha) {
		return fmt.Errorf("checkpoint_sha must be a 40-hex object id, got %q", sha)
	}
	prefix := "refs/fishhawk/checkpoints/" + runID.String() + "/" + stageID.String() + "-amendment-park-"
	if len(ref) <= len(prefix) || ref[:len(prefix)] != prefix || !amendParkCheckpointLeaf.MatchString(ref[len(prefix):]) {
		return fmt.Errorf("checkpoint_ref must be exactly %s<n> for this run and stage, got %q", prefix, ref)
	}
	return nil
}

// parkAmendmentPendingStage handles the amendment_park /pull-request outcome.
// Order: checkpoint shape (400), implement stage (409), an existing park in the
// stage's current episode (200, nothing changes: approval condition 2; see
// amendmentParkEpisode), eligibility (409: decomposition child, fix-up pass;
// 500 when the fix-up ledger is unreadable), the server-derived pending set
// (409 when empty), the park CAS, then the post-CAS re-check that resumes at
// once when nothing is still pending. It never answers 2xx for a park that did
// not land.
func (s *Server) parkAmendmentPendingStage(w http.ResponseWriter, r *http.Request, runID uuid.UUID,
	stage *run.Stage, pr *pullRequestBody, authMethod string, actorKind audit.ActorKind, actorSubject *string) {
	ctx := r.Context()
	stageID := stage.ID

	if err := validateAmendmentParkCheckpoint(runID, stageID, pr.CheckpointRef, pr.CheckpointSHA); err != nil {
		s.writeError(w, r, http.StatusBadRequest, "pull_request_invalid",
			"amendment_park checkpoint fields are malformed", map[string]any{"error": err.Error()})
		return
	}
	if stage.Type != run.StageTypeImplement {
		s.writeError(w, r, http.StatusConflict, errCodeAmendmentParkIneligible,
			"an amendment park applies only to an implement stage",
			map[string]any{"reason": "not_implement_stage", "stage_type": string(stage.Type)})
		return
	}
	if s.cfg.ScopeAmendmentRepo == nil {
		s.writeError(w, r, http.StatusServiceUnavailable, "amendment_park_unconfigured",
			"an amendment park requires the scope-amendment repository", nil)
		return
	}

	// Approval condition 2: a redelivered report for a park that already landed
	// (still parked, partially decided, or already resumed, including after the
	// resume's Advance re-dispatched the stage) answers 200 and changes nothing.
	// Checked BEFORE the not-pending 409, which a resumed park would otherwise
	// draw.
	parked, err := s.amendmentParkEpisode(ctx, runID, stage, pr.PendingAmendmentIDs)
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"read amendment park entries failed", map[string]any{"error": err.Error()})
		return
	}
	if parked {
		s.writeJSON(w, r, http.StatusOK, pullRequestAmendmentParkResponse{
			StageID: stageID, Outcome: outcomeAmendmentPark,
			Resumed: stage.State != run.StageStateAwaitingScopeDecision, Duplicate: true,
		})
		return
	}

	// Eligibility (constraint E): a decomposition child and a fix-up pass keep
	// today's path. The fix-up predicate is the prompt serve's own:
	// resolveFixupConcerns returns the newest stage-bound stage_fixup_triggered
	// entry carrying concerns, with no consumption filter. It reads an
	// unreadable ledger as "no fix-up" (WARN and nil), so the ledger is read
	// here first with its error surfaced: a read failure answers 500 and parks
	// nothing, never admitting a fix-up pass on a flapping read.
	runRow, err := s.cfg.RunRepo.GetRun(ctx, runID)
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"load run failed", map[string]any{"error": err.Error()})
		return
	}
	if runRow.DecomposedFrom != nil {
		s.writeError(w, r, http.StatusConflict, errCodeAmendmentParkIneligible,
			"a decomposition child does not park for a pending scope amendment; it keeps the withheld-reinvoke path",
			map[string]any{"reason": "decomposition_child"})
		return
	}
	if _, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, CategoryStageFixupTriggered); err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"read fix-up trigger entries failed; the stage was not parked", map[string]any{"error": err.Error()})
		return
	}
	if len(s.resolveFixupConcerns(ctx, runID, stageID)) > 0 {
		s.writeError(w, r, http.StatusConflict, errCodeAmendmentParkIneligible,
			"a fix-up pass does not park for a pending scope amendment; it keeps the withheld-reinvoke path",
			map[string]any{"reason": "fixup_pass"})
		return
	}

	// Server truth (constraint C): the parked set is the stage's pending rows as
	// the database reads them; the runner's list is recorded only as reported.
	pending, err := s.pendingAmendmentsForStage(ctx, runID, stageID)
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"list scope amendments failed", map[string]any{"error": err.Error()})
		return
	}
	if len(pending) == 0 {
		s.writeError(w, r, http.StatusConflict, errCodeAmendmentParkNotPending,
			"no scope amendment of this stage is still pending; the stage was not parked",
			map[string]any{"reported_amendment_ids": pr.PendingAmendmentIDs})
		return
	}

	ids := make([]string, 0, len(pending))
	amendments := make([]map[string]any, 0, len(pending))
	for _, a := range pending {
		ids = append(ids, a.ID.String())
		amendments = append(amendments, map[string]any{"id": a.ID.String(), "paths": a.Paths})
	}
	park := run.ScopeCompletenessPark{
		PendingAmendmentIDs: ids,
		CheckpointRef:       pr.CheckpointRef,
		CheckpointSHA:       pr.CheckpointSHA,
	}
	payload, _ := json.Marshal(map[string]any{
		"run_id":                 runID.String(),
		"stage_id":               stageID.String(),
		"attempt":                run.StageAttemptToken(stage.DispatchedAt),
		"pending_amendment_ids":  ids,
		"reported_amendment_ids": pr.PendingAmendmentIDs,
		"amendments":             amendments,
		"checkpoint_ref":         pr.CheckpointRef,
		"checkpoint_sha":         pr.CheckpointSHA,
		"reason":                 amendmentParkReason,
		"resume":                 amendmentParkResume,
		"auth_method":            authMethod,
	})

	// The park CAS is hard-required: a two-step fallback could leave a park row
	// without its pending ids, which reads as an exemptible held-commit park.
	parker, ok := s.cfg.RunRepo.(scopeCompletenessParker)
	if !ok {
		s.writeError(w, r, http.StatusServiceUnavailable, "amendment_park_unconfigured",
			"the run repository cannot park a stage atomically with its audit entry", nil)
		return
	}
	_, won, err := parker.ParkScopeCompletenessAndAppend(ctx, stageID, park, audit.ChainAppendParams{
		RunID:        runID,
		StageID:      &stageID,
		Timestamp:    time.Now().UTC(),
		Category:     CategoryStageAmendmentParked,
		ActorKind:    &actorKind,
		ActorSubject: actorSubject,
		Payload:      payload,
	})
	if err != nil {
		// Constraint D: the transaction rolled back, the stage is still running.
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"the amendment park could not be committed; the stage is still running",
			map[string]any{"error": err.Error()})
		return
	}
	if !won {
		cur, gerr := s.cfg.RunRepo.GetStage(ctx, stageID)
		if gerr == nil && cur.State == run.StageStateAwaitingScopeDecision &&
			cur.ScopeCompletenessPark.IsAmendmentPark() && sameIDSet(cur.ScopeCompletenessPark.PendingAmendmentIDs, ids) {
			s.writeJSON(w, r, http.StatusOK, pullRequestAmendmentParkResponse{
				StageID: stageID, Outcome: outcomeAmendmentPark, Duplicate: true,
			})
			return
		}
		state := ""
		if gerr == nil {
			state = string(cur.State)
		}
		s.writeError(w, r, http.StatusConflict, errCodeAmendmentParkLost,
			"the stage left running before the amendment park landed; it was not parked",
			map[string]any{"stage_state": state})
		return
	}

	// Post-CAS re-check (constraint C): a decision that committed between the
	// pre-CAS read and the CAS saw a running stage, so the decide hook did not
	// resume it. Resume here when nothing is still pending.
	resumed := false
	if still, lerr := s.pendingAmendmentsForStage(ctx, runID, stageID); lerr != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "amendment park: post-park re-check failed; the park stands",
			slog.String("run_id", runID.String()), slog.String("stage_id", stageID.String()),
			slog.String("error", lerr.Error()))
	} else if len(still) == 0 {
		if cur, gerr := s.cfg.RunRepo.GetStage(ctx, stageID); gerr != nil {
			s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "amendment park: reload for post-park resume failed; the park stands",
				slog.String("run_id", runID.String()), slog.String("stage_id", stageID.String()),
				slog.String("error", gerr.Error()))
		} else if won, rerr := s.resumeAmendmentPark(ctx, runID, cur, audit.ActorKind("system"), amendParkRecheckSubject); rerr != nil {
			s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "amendment park: post-park resume failed; the park stands",
				slog.String("run_id", runID.String()), slog.String("stage_id", stageID.String()),
				slog.String("error", rerr.Error()))
		} else {
			resumed = won
		}
	}
	s.writeJSON(w, r, http.StatusOK, pullRequestAmendmentParkResponse{
		StageID: stageID, Outcome: outcomeAmendmentPark, Resumed: resumed,
	})
}

// pendingAmendmentsForStage returns the stage's amendments still pending, oldest
// first, as the database reads them.
func (s *Server) pendingAmendmentsForStage(ctx context.Context, runID, stageID uuid.UUID) ([]*scopeamendment.Amendment, error) {
	all, err := s.cfg.ScopeAmendmentRepo.ListByRun(ctx, runID)
	if err != nil {
		return nil, err
	}
	var out []*scopeamendment.Amendment
	for _, a := range all {
		if a.StageID == stageID && a.Status == scopeamendment.StatusPending {
			out = append(out, a)
		}
	}
	return out, nil
}

// amendmentParkEpisode reports whether the stage's CURRENT episode carries an
// amendment park, so a redelivered park report answers 200 duplicate, a failed
// report is refused and a redelivered flagged trace moves nothing. It holds
// when any of these does:
//
//   - (a) a stage_amendment_parked entry was recorded on the stage's current
//     attempt (run.StageAttemptToken of dispatched_at, stored on the entry):
//     still parked, partially decided, or resumed before any re-dispatch;
//   - (b) the stage was resumed (a stage_amendment_park_resumed entry exists
//     for it) and sits in a pre-running state (pending, awaiting_host_dispatch,
//     dispatched). The resume's Advance re-dispatches the stage and the
//     migration 0072 trigger re-stamps dispatched_at, so (a) alone misses the
//     parked attempt from then on; no new attempt has reached running yet,
//     because the prompt fetch is what flips dispatched -> running;
//   - (c) reportedIDs (a park report's pending_amendment_ids) name an amendment
//     a resume already settled. Amendment ids are unique and a decided row never
//     returns to pending, so a NEW attempt's report never names one: only a
//     redelivery of the parked attempt's report can, whatever state the resumed
//     stage has reached since (a running new attempt included).
func (s *Server) amendmentParkEpisode(ctx context.Context, runID uuid.UUID, stage *run.Stage, reportedIDs []string) (bool, error) {
	parks, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, CategoryStageAmendmentParked)
	if err != nil {
		return false, err
	}
	attempt := run.StageAttemptToken(stage.DispatchedAt)
	for _, e := range parks {
		if e.StageID == nil || *e.StageID != stage.ID {
			continue
		}
		var p struct {
			Attempt string `json:"attempt"`
		}
		if json.Unmarshal(e.Payload, &p) == nil && p.Attempt == attempt {
			return true, nil
		}
	}
	resumes, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, CategoryStageAmendmentParkResumed)
	if err != nil {
		return false, err
	}
	preRunning := stage.State == run.StageStatePending || stage.State == run.StageStateAwaitingHostDispatch ||
		stage.State == run.StageStateDispatched
	for _, e := range resumes {
		if e.StageID == nil || *e.StageID != stage.ID {
			continue
		}
		if preRunning {
			return true, nil
		}
		var p struct {
			AmendmentIDs []string `json:"amendment_ids"`
		}
		if json.Unmarshal(e.Payload, &p) != nil {
			continue
		}
		for _, id := range reportedIDs {
			if slices.Contains(p.AmendmentIDs, id) {
				return true, nil
			}
		}
	}
	return false, nil
}

// refuseFailedReportOnAmendmentPark refuses a failed /pull-request report for an
// implement stage that is no longer running because an amendment park in its
// current episode moved it (approval condition 2; see amendmentParkEpisode):
// parked, or resumed, before or after the resume's re-dispatch. It writes the
// response and reports true when it refused; every other stage falls through
// unchanged. An unreadable park ledger FAILS CLOSED: 500, nothing failed, so
// the runner retries the report rather than failing a stage the ledger may
// show resumed.
func (s *Server) refuseFailedReportOnAmendmentPark(w http.ResponseWriter, r *http.Request, runID uuid.UUID, stage *run.Stage) bool {
	if stage.Type != run.StageTypeImplement || stage.State == run.StageStateRunning {
		return false
	}
	parked := stage.State == run.StageStateAwaitingScopeDecision && stage.ScopeCompletenessPark.IsAmendmentPark()
	if !parked {
		var err error
		if parked, err = s.amendmentParkEpisode(r.Context(), runID, stage, nil); err != nil {
			s.writeError(w, r, http.StatusInternalServerError, "internal_error",
				"read amendment park entries failed; the failed report was not applied",
				map[string]any{"error": err.Error()})
			return true
		}
	}
	if !parked {
		return false
	}
	s.writeError(w, r, http.StatusConflict, errCodeAmendmentParked,
		"the stage was parked for a pending scope amendment and has left running; a failed report cannot fail it. "+
			"Decide its amendments with fishhawk_decide_scope_amendment, or use fishhawk_decide_scope_completeness decision=fail",
		map[string]any{"stage_state": string(stage.State)})
	return true
}

// refuseReportOnHeldAmendmentParkTrace binds a held trace to the amendment_park
// report. When the stage's NEWEST trace_uploaded entry records
// amendment_park_pending (the trace handler held that upload at running with no
// policy re-evaluation and no implement review), every /pull-request outcome
// other than amendment_park and failed is refused 409 while the implement stage
// is still running on it, so no success edge can carry an unevaluated,
// unreviewed tree past running. A resumed attempt re-runs the agent and uploads
// its own (unflagged) trace before any other report, which lifts the binding.
// An unreadable ledger fails closed (500). It writes the response and reports
// true when it refused.
func (s *Server) refuseReportOnHeldAmendmentParkTrace(w http.ResponseWriter, r *http.Request, runID uuid.UUID, stage *run.Stage, outcome string) bool {
	if stage.Type != run.StageTypeImplement || stage.State != run.StageStateRunning || s.cfg.AuditRepo == nil {
		return false
	}
	entries, err := s.cfg.AuditRepo.ListForRunByCategory(r.Context(), runID, "trace_uploaded")
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"read trace_uploaded entries failed; the report was not applied", map[string]any{"error": err.Error()})
		return true
	}
	held := false
	for i := len(entries) - 1; i >= 0; i-- {
		e := entries[i]
		if e.StageID == nil || *e.StageID != stage.ID {
			continue
		}
		var p struct {
			AmendmentParkPending bool `json:"amendment_park_pending"`
		}
		held = json.Unmarshal(e.Payload, &p) == nil && p.AmendmentParkPending
		break
	}
	if !held {
		return false
	}
	s.writeError(w, r, http.StatusConflict, errCodeAmendmentParkTraceHeld,
		"the stage's latest trace was held for an amendment park (no policy re-evaluation, no implement review); "+
			"only an amendment_park or failed report is accepted while it is running on that trace",
		map[string]any{"outcome": outcome, "stage_state": string(stage.State)})
	return true
}

// resumeAmendmentPark moves a parked stage to pending through the
// ScopeParkDecider pending verb (CAS on state and attempt) with a
// stage_amendment_park_resumed entry in the same transaction, then calls
// Advance best-effort so the stage re-enters ordinary admission. It reports
// whether this call won the CAS.
func (s *Server) resumeAmendmentPark(ctx context.Context, runID uuid.UUID, stage *run.Stage, actorKind audit.ActorKind, decidedBy string) (bool, error) {
	decider, ok := s.cfg.RunRepo.(run.ScopeParkDecider)
	if !ok {
		return false, fmt.Errorf("run repository cannot resume a park atomically with its audit entry")
	}
	ids := stage.ScopeCompletenessPark.PendingAmendmentIDs
	decisions := make([]map[string]any, 0, len(ids))
	if all, err := s.cfg.ScopeAmendmentRepo.ListByRun(ctx, runID); err == nil {
		for _, a := range all {
			if slices.Contains(ids, a.ID.String()) {
				decisions = append(decisions, map[string]any{"id": a.ID.String(), "status": string(a.Status)})
			}
		}
	}
	stageID := stage.ID
	payload, _ := json.Marshal(map[string]any{
		"run_id":        runID.String(),
		"stage_id":      stageID.String(),
		"amendment_ids": ids,
		"decisions":     decisions,
		"decided_by":    decidedBy,
	})
	_, won, err := decider.ExemptScopeParkAndAppend(ctx, stageID, run.StageAttemptToken(stage.DispatchedAt), audit.ChainAppendParams{
		RunID:        runID,
		StageID:      &stageID,
		Timestamp:    time.Now().UTC(),
		Category:     CategoryStageAmendmentParkResumed,
		ActorKind:    &actorKind,
		ActorSubject: &decidedBy,
		Payload:      payload,
	})
	if err != nil || !won {
		return false, err
	}
	if aerr := amendParkAdvance(ctx, s, runID); aerr != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "amendment park resume: orchestrator advance failed",
			slog.String("run_id", runID.String()), slog.String("stage_id", stageID.String()),
			slog.String("error", aerr.Error()))
	}
	return true, nil
}

// resumeAmendmentParkIfSettled is the decide hook: after an amendment decision
// (or a re-POST that drew amendment_already_decided) it resumes the decided
// row's stage when that stage is an implement stage parked on an amendment park
// and NONE of its amendments is still pending. A partial decision keeps the
// park. Failures log WARN and never change the decision response.
func (s *Server) resumeAmendmentParkIfSettled(ctx context.Context, runID, stageID uuid.UUID, decidedBy string) {
	if s.cfg.RunRepo == nil || s.cfg.ScopeAmendmentRepo == nil {
		return
	}
	stage, err := s.cfg.RunRepo.GetStage(ctx, stageID)
	if err != nil || stage.RunID != runID || stage.Type != run.StageTypeImplement ||
		stage.State != run.StageStateAwaitingScopeDecision || !stage.ScopeCompletenessPark.IsAmendmentPark() {
		return
	}
	pending, err := s.pendingAmendmentsForStage(ctx, runID, stageID)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "amendment park resume: list scope amendments failed; the park stands",
			slog.String("run_id", runID.String()), slog.String("stage_id", stageID.String()),
			slog.String("error", err.Error()))
		return
	}
	if len(pending) > 0 {
		return
	}
	if _, err := s.resumeAmendmentPark(ctx, runID, stage, actorKindForSubject(decidedBy), decidedBy); err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "amendment park resume failed; the park stands (re-POST a decision, or decision=fail)",
			slog.String("run_id", runID.String()), slog.String("stage_id", stageID.String()),
			slog.String("error", err.Error()))
	}
}

// writeAmendmentParkRequiresDecision refuses fishhawk_decide_scope_completeness
// exempt|amend on an amendment park (constraint A): there is no held commit to
// open a PR from, and a widening belongs on the pending amendment. The message
// names the verb and every pending id; decision=fail stays admissible.
func (s *Server) writeAmendmentParkRequiresDecision(w http.ResponseWriter, r *http.Request, park *run.ScopeCompletenessPark) {
	ids := park.PendingAmendmentIDs
	list := ""
	for i, id := range ids {
		if i > 0 {
			list += ", "
		}
		list += id
	}
	s.writeError(w, r, http.StatusConflict, errCodeAmendmentParkRequiresDecision,
		"this stage is parked for pending scope amendment(s) "+list+", not a scope-completeness shortfall: "+
			"decide each with fishhawk_decide_scope_amendment (approve or deny) to resume it, or use decision=fail",
		map[string]any{
			"pending_amendment_ids": ids,
			"admissible_decisions":  []string{"fail"},
			"decide_with":           "fishhawk_decide_scope_amendment",
		})
}

// sameIDSet reports whether a and b hold the same ids, order-insensitive.
func sameIDSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	x, y := slices.Clone(a), slices.Clone(b)
	slices.Sort(x)
	slices.Sort(y)
	return slices.Equal(x, y)
}
