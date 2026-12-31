package server

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/artifact"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/stagepin"
	"github.com/kuhlman-labs/fishhawk/backend/internal/tracestore"
)

// stageExecutionHeader carries the attempt a runner works for (run.Stage's
// Execution). Byte-identical to the runner's upload.StageExecutionHeader.
//
// On the plan upload it is the number from the prompt response. On the prompt
// request it is the number of the admission the host started the runner from,
// or one of the two words below. It is not covered by the upload signature: it
// protects a new attempt from a runner that comes back late, not from a holder
// of the run's key.
const stageExecutionHeader = "X-Fishhawk-Stage-Execution"

const (
	// stageExecutionManual: a person started the runner, for whatever attempt
	// is current when it asks.
	stageExecutionManual = "manual"
	// stageExecutionUnknown: a host that names no admission started it.
	stageExecutionUnknown = "unknown"
)

// CategoryPlanUploadRefused and CategoryTraceUploadRefused record an upload that
// was refused because of the attempt it belongs to. See audit.KnownCategories for
// the payload.
const (
	CategoryPlanUploadRefused  = "plan_upload_refused"
	CategoryTraceUploadRefused = "trace_upload_refused"
)

const (
	stageAttemptRequiredCode   = "stage_attempt_required"
	stageAttemptSupersededCode = "stage_attempt_superseded"

	planUploadSupersededMessage = "this upload belongs to an earlier attempt of the stage and was not accepted"
	planUploadRequiredMessage   = "this runner does not say which attempt of the stage it belongs to, and the stage has been attempted before; update the runner"
	promptSupersededMessage     = "this runner was started for an earlier attempt of the stage"
	promptRequiredMessage       = "nothing says which attempt of the stage this runner was started for, and the stage has been attempted before; update the runner, the fishhawk CLI and the host tools (restart the MCP server and the host dispatcher), or start it with `fishhawk runner start` (with `FISHHAWK_STAGE_EXECUTION=manual` when you start fishhawk-runner itself)"
	reapRequiredMessage         = "this report does not say which attempt of the plan stage it is about, and the stage has been attempted before; update the host tools (restart the MCP server and the host dispatcher). To clear a stage whose runner is gone, use fishhawk_reap_stage"
)

// parseStageExecution reads an attempt number.
func parseStageExecution(v string) (int, bool) {
	n, err := strconv.Atoi(v)
	return n, err == nil && n >= 1 && strconv.Itoa(n) == v
}

// pinPlanUpload ties everything the plan upload r writes to one attempt of the
// stage. It returns the writer and request to go on with, or ok=false after
// answering a refusal. The caller defers the writer's finish.
//
// An upload that names no attempt is accepted only while the stage is in its
// first one, where there is nothing to mistake it for.
func (s *Server) pinPlanUpload(w http.ResponseWriter, r *http.Request, runID uuid.UUID, stage *run.Stage, body []byte) (*attemptWriter, *http.Request, bool) {
	return s.pinUpload(w, r, stage, true, uploadRefusal{runID: runID, category: CategoryPlanUploadRefused, body: body})
}

// pinTraceUpload is pinPlanUpload for a trace. The trace of a stage that is no
// plan stage may name no attempt, as in pinPromptFetch.
func (s *Server) pinTraceUpload(w http.ResponseWriter, r *http.Request, runID uuid.UUID, stage *run.Stage, variant tracestore.Variant, body []byte) (*attemptWriter, *http.Request, bool) {
	return s.pinUpload(w, r, stage, stage.Type == run.StageTypePlan,
		uploadRefusal{runID: runID, category: CategoryTraceUploadRefused, variant: variant, body: body})
}

func (s *Server) pinUpload(w http.ResponseWriter, r *http.Request, stage *run.Stage, required bool, refusal uploadRefusal) (*attemptWriter, *http.Request, bool) {
	current := stage.Attempt()
	refusal.stageID, refusal.current = stage.ID, current
	refuse := func(code, message string) {
		s.recordRefusedTraceCost(r.Context(), refusal.runID, stage.ID, refusal.variant, refusal.body)
		s.refuseUpload(w, r, refusal, code, message)
	}
	attempt := current
	if sent := r.Header.Get(stageExecutionHeader); sent != "" {
		n, ok := parseStageExecution(sent)
		if !ok {
			s.writeError(w, r, http.StatusBadRequest, "validation_failed",
				stageExecutionHeader+" must be an attempt number", map[string]any{"field": stageExecutionHeader})
			return nil, nil, false
		}
		attempt, refusal.sent = n, &n
	} else if required && current > 1 {
		refuse(stageAttemptRequiredCode, planUploadRequiredMessage)
		return nil, nil, false
	}
	if attempt != current {
		refuse(stageAttemptSupersededCode, planUploadSupersededMessage)
		return nil, nil, false
	}
	r = r.WithContext(stagepin.With(r.Context(), stage.ID, attempt))
	return &attemptWriter{ResponseWriter: w, s: s, r: r, refusal: refusal}, r, true
}

// attemptWriter answers for an upload that was overtaken after it was accepted.
// Many branches of the upload only log a stage change that did not happen and
// then answer as if it had. Whatever they answer, the writer replaces it with
// the refusal once a write was refused because the stage is in another attempt.
type attemptWriter struct {
	http.ResponseWriter
	s       *Server
	r       *http.Request
	refusal uploadRefusal

	wrote   bool
	discard bool
}

func (w *attemptWriter) WriteHeader(status int) {
	if w.wrote {
		if !w.discard {
			w.ResponseWriter.WriteHeader(status)
		}
		return
	}
	w.wrote = true
	if by := stagepin.Superseded(w.r.Context(), w.refusal.stageID); by != nil {
		w.discard = true
		w.refusal.current = by.Actual
		w.s.refuseUpload(w.ResponseWriter, w.r, w.refusal, stageAttemptSupersededCode, planUploadSupersededMessage)
		return
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *attemptWriter) Write(b []byte) (int, error) {
	if !w.wrote {
		w.WriteHeader(http.StatusOK)
	}
	if w.discard {
		return len(b), nil
	}
	return w.ResponseWriter.Write(b)
}

// finish answers for a branch that returned without an answer because the upload
// was overtaken.
func (w *attemptWriter) finish() {
	if !w.wrote && planUploadOvertaken(w.r.Context(), w.refusal.stageID) {
		w.WriteHeader(http.StatusConflict)
	}
}

// Unwrap lets http.ResponseController reach the underlying writer.
func (w *attemptWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// pinPromptFetch ties the stage moves of a prompt request to the attempt the
// runner was started for. It answers a refusal and returns ok=false when that
// attempt is over, or when a plan runner cannot say which one it is and the stage
// is past its first: such a runner could be a late one, and would take over the
// attempt or fail it with its own report.
func (s *Server) pinPromptFetch(w http.ResponseWriter, r *http.Request, stage *run.Stage) (*http.Request, bool) {
	current := stage.Attempt()
	switch sent := r.Header.Get(stageExecutionHeader); sent {
	case stageExecutionManual:
	case "", stageExecutionUnknown:
		if stage.Type == run.StageTypePlan && current > 1 {
			s.refusePrompt(w, r, stage, stageAttemptRequiredCode, promptRequiredMessage)
			return nil, false
		}
	default:
		n, ok := parseStageExecution(sent)
		if !ok {
			s.writeError(w, r, http.StatusBadRequest, "validation_failed",
				stageExecutionHeader+" must be an attempt number, manual or unknown", map[string]any{"field": stageExecutionHeader})
			return nil, false
		}
		if n != current {
			s.refusePrompt(w, r, stage, stageAttemptSupersededCode, promptSupersededMessage)
			return nil, false
		}
	}
	return r.WithContext(stagepin.With(r.Context(), stage.ID, current)), true
}

func (s *Server) refusePrompt(w http.ResponseWriter, r *http.Request, stage *run.Stage, code, message string) {
	s.writeError(w, r, http.StatusConflict, code, message, map[string]any{"stage_id": stage.ID.String()})
}

// refuseOvertakenPrompt answers a prompt request whose write was refused because
// the stage was reopened meanwhile, and reports whether it did.
func (s *Server) refuseOvertakenPrompt(w http.ResponseWriter, r *http.Request, stage *run.Stage) bool {
	if stagepin.Superseded(r.Context(), stage.ID) == nil {
		return false
	}
	s.refusePrompt(w, r, stage, stageAttemptSupersededCode, promptSupersededMessage)
	return true
}

type uploadRefusal struct {
	runID, stageID uuid.UUID
	category       string
	variant        tracestore.Variant // of a trace
	sent           *int               // nil when the upload named none
	current        int
	body           []byte
}

// refuseUpload answers 409 and leaves an entry of u.category for the operator.
// The entry identifies the upload by hash and size and never carries its text. An
// entry that cannot be written does not undo the refusal.
func (s *Server) refuseUpload(w http.ResponseWriter, r *http.Request, u uploadRefusal, code, message string) {
	fields := map[string]any{
		"stage_id":        u.stageID.String(),
		"reason":          code,
		"current_attempt": u.current,
	}
	details := map[string]any{"stage_id": u.stageID.String(), "current_attempt": u.current}
	if u.sent != nil {
		fields["sent_attempt"], details["sent_attempt"] = *u.sent, *u.sent
	}
	fields["content_hash"], fields["size_bytes"] = sha256Hex(u.body), len(u.body)
	if u.variant != "" {
		fields["variant"] = string(u.variant)
	}
	payload, _ := json.Marshal(fields)
	systemKind := audit.ActorKind("system")
	if _, err := s.cfg.AuditRepo.AppendChained(context.WithoutCancel(r.Context()), audit.ChainAppendParams{
		RunID: u.runID, StageID: &u.stageID, Timestamp: time.Now().UTC(),
		Category: u.category, ActorKind: &systemKind, Payload: payload,
	}); err != nil {
		s.cfg.Logger.LogAttrs(r.Context(), slog.LevelWarn, "append "+u.category+" entry failed; refusal stands",
			slog.String("run_id", u.runID.String()), slog.String("stage_id", u.stageID.String()), slog.String("error", err.Error()))
	}
	s.writeError(w, r, http.StatusConflict, code, message, details)
}

// planUploadOvertaken reports whether a write of this upload was refused because
// the stage is in another attempt. The upload then does nothing further.
func planUploadOvertaken(ctx context.Context, stageID uuid.UUID) bool {
	return stagepin.Superseded(ctx, stageID) != nil
}

// stageReopened is planUploadOvertaken with a fresh read, for a step that writes
// nothing to the stage itself: an answer, or advancing the run. The step is not
// under the stage lock, so it can still be overtaken right after the read.
func (s *Server) stageReopened(ctx context.Context, stageID uuid.UUID) bool {
	if _, pinned := stagepin.Execution(ctx, stageID); !pinned {
		return false
	}
	if stage, err := s.cfg.RunRepo.GetStage(ctx, stageID); err == nil {
		_ = stagepin.Check(ctx, stageID, stage.Attempt()) // recorded in the pin
	}
	return planUploadOvertaken(ctx, stageID)
}

// errStageFailed: the stage of an upload failed while the upload was processed.
var errStageFailed = errors.New("the stage has failed")

// settleStage moves the stage to the state that ends an accepted plan or trace
// upload, but never from failed. The state machine has that edge for the recovery
// of a fix-up (run.RestoreFixupStage), so a plain transition would undo a
// person's rejection or a reported failure, and without an approval gate start the
// next stage. The state is read first and compared again under the stage lock.
func (s *Server) settleStage(ctx context.Context, stageID uuid.UUID, to run.StageState) (*run.Stage, error) {
	for {
		current, err := s.cfg.RunRepo.GetStage(ctx, stageID)
		if err != nil {
			return nil, err
		}
		if err := stagepin.Check(ctx, stageID, current.Attempt()); err != nil {
			return nil, err
		}
		if current.State == run.StageStateFailed {
			return nil, errStageFailed
		}
		cas, ok := s.cfg.RunRepo.(run.StageCASTransitioner)
		if !ok {
			return s.cfg.RunRepo.TransitionStage(ctx, stageID, to, nil)
		}
		updated, err := cas.TransitionStageFrom(ctx, stageID, current.State, to, nil)
		// Another writer moved the stage in between: decide again on what it is now.
		if changed := (run.StageStateChangedError{}); errors.As(err, &changed) && ctx.Err() == nil {
			continue
		}
		return updated, err
	}
}

// refuseUploadToFailedStage answers a plan upload whose stage has failed
// meanwhile and reports whether it did. A failed read refuses nothing:
// settleStage decides again at the end of the upload.
func (s *Server) refuseUploadToFailedStage(w http.ResponseWriter, r *http.Request, stage *run.Stage) bool {
	current, err := s.cfg.RunRepo.GetStage(r.Context(), stage.ID)
	if err != nil {
		s.cfg.Logger.LogAttrs(r.Context(), slog.LevelWarn, "plan upload: read stage before the reviews failed",
			slog.String("stage_id", stage.ID.String()), slog.String("error", err.Error()))
		return false
	}
	// A later attempt is not this upload's stage: every step after this one looks
	// at planUploadOvertaken.
	if stagepin.Check(r.Context(), stage.ID, current.Attempt()) != nil || current.State != run.StageStateFailed {
		return false
	}
	s.writeUploadToFailedStage(w, r, stage)
	return true
}

func (s *Server) writeUploadToFailedStage(w http.ResponseWriter, r *http.Request, stage *run.Stage) {
	s.writeError(w, r, http.StatusConflict, "stage_terminal",
		"the plan stage failed while this upload was processed; the document is stored, but the stage stays failed. After a rejection start a new run, otherwise retry the stage if its failure allows it",
		map[string]any{"stage_id": stage.ID.String(), "state": string(run.StageStateFailed)})
}

// forCurrentAttempt makes an append of a plan upload refuse once the stage is in
// another attempt. Outside an upload it changes nothing.
func forCurrentAttempt(ctx context.Context, p audit.ChainAppendParams) audit.ChainAppendParams {
	if p.StageID != nil {
		_, p.CurrentAttemptOnly = stagepin.Execution(ctx, *p.StageID)
	}
	return p
}

// planOfAttempt returns the plan with this content that the given attempt
// stored, or artifact.ErrNotFound. The same bytes from an earlier attempt are
// another plan: that one may never have been reviewed.
func (s *Server) planOfAttempt(ctx context.Context, stageID uuid.UUID, attempt int, contentHash string) (*artifact.Artifact, error) {
	plans, err := s.stagePlans(ctx, stageID)
	if err != nil {
		return nil, err
	}
	for i := len(plans) - 1; i >= 0; i-- {
		if p := plans[i]; p.ContentHash == contentHash && p.Execution != nil && *p.Execution == attempt {
			return p, nil
		}
	}
	return nil, artifact.ErrNotFound
}

// reopenPlanStageUnderBudget is the common body of the three automatic retries
// of a plan upload: it spends one entry of the category's budget, reopens the
// stage and advances the run. granted=false leaves the caller to go on as if no
// retry were left; a caller that was overtaken instead finds
// planUploadOvertaken true.
//
// On the postgres repository the entry and the reopening are one transaction, so
// an overtaken or failed retry spends nothing. Repositories without that
// capability (in-memory fakes) take the steps one after the other, and also
// reopen a stage that has failed already.
func (s *Server) reopenPlanStageUnderBudget(ctx context.Context, runID, stageID uuid.UUID, category string, maxEntries int, reason string, stamp func(attempt int) (json.RawMessage, error)) (granted bool, attempt int) {
	warn := func(msg string, err error) {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "plan upload: "+msg,
			slog.String("run_id", runID.String()), slog.String("stage_id", stageID.String()),
			slog.String("category", category), slog.String("error", err.Error()))
	}
	repo, atomic := s.cfg.RunRepo.(run.PinnedStageReopener)
	if _, pinned := stagepin.Execution(ctx, stageID); atomic && pinned {
		systemKind := audit.ActorKind("system")
		_, err := repo.ReopenStageUnderBudget(ctx, stageID, run.FailureA, reason, audit.ChainAppendParams{
			RunID: runID, StageID: &stageID, Timestamp: time.Now().UTC(), Category: category, ActorKind: &systemKind,
		}, maxEntries, func(a int) (json.RawMessage, error) {
			attempt = a
			return stamp(a)
		})
		if errors.Is(err, audit.ErrRetryBudgetExhausted) {
			s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo, "plan upload: retry budget exhausted",
				slog.String("run_id", runID.String()), slog.String("stage_id", stageID.String()), slog.String("category", category))
			return false, 0
		}
		if err != nil {
			warn("automatic retry rolled back", err)
			return false, 0
		}
	} else {
		if granted, attempt = s.consumeRetryBudget(ctx, runID, stageID, category, maxEntries, stamp); !granted {
			return false, 0
		}
		if _, err := run.FailStage(ctx, s.cfg.RunRepo, stageID, run.FailureA, reason); err != nil {
			warn("transition to failed-A for the automatic retry failed", err)
			return false, 0
		}
		if _, err := s.cfg.RunRepo.RetryStage(ctx, stageID, run.StageStatePending); err != nil {
			warn("re-open stage to pending for the automatic retry failed", err)
			return false, 0
		}
	}
	// The stage is in its next attempt now, so the upload's pin no longer applies.
	// A failed advance is logged and the retry stands: the stage is reopened and an
	// operator, or a fresh fishhawk_run_stage, can start it.
	if _, err := s.cfg.Orchestrator.Advance(stagepin.Without(ctx), runID); err != nil {
		warn("orchestrator advance after the automatic retry failed", err)
	}
	return true, attempt
}
