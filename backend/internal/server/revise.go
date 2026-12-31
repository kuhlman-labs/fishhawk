package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/concern"
	"github.com/kuhlman-labs/fishhawk/backend/internal/drive"
	"github.com/kuhlman-labs/fishhawk/backend/internal/prompt"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// CategoryPlanRevised is the audit-log category for the entry the
// revise handler writes when a plan stage is re-opened to re-plan in
// place against a binding operator design constraint (E22.X / #1099).
// The payload carries the rendered operator constraint (so the plan
// prompt renderer delivers it as a binding "Revision constraint"
// section on the re-dispatch) plus the bounded-pass receipt fields.
// This entry IS the durable record of the revise bound: the handler
// counts prior entries of this category for the stage to enforce the
// configured max-passes ceiling — there is no dedicated column, exactly
// as fixup counts stage_fixup_triggered.
const CategoryPlanRevised = "plan_revised"

// defaultMaxRevisePasses bounds the number of revise passes a single
// plan stage may consume. Default 1 — a revise is a bounded,
// operator-gated single pass, never an unbounded auto-loop. Mirrors
// defaultMaxFixupPasses.
const defaultMaxRevisePasses = 1

// defaultReviseCeiling is the absolute hard cap on total revise passes a
// single plan stage may consume, INCLUDING any operator-forced override
// pass. The normal budget is defaultMaxRevisePasses (1); once spent, an
// operator may grant ONE additional pass via force_additional_pass, but
// never past this ceiling. At the ceiling the handler refuses with the
// distinct revise_ceiling_reached error (a hard stop: reject → fresh-run
// replan), not revise_budget_exhausted. Mirrors defaultFixupCeiling.
const defaultReviseCeiling = 3

// reviseRequest is the JSON body of POST /v0/stages/{stage_id}/revise.
// Constraint is the operator's binding design constraint the planner
// must revise the prior plan to satisfy — REQUIRED. ForceAdditionalPass
// is the bounded operator override: when true it grants ONE revise pass
// beyond the normal budget (defaultMaxRevisePasses), hard-capped at
// defaultReviseCeiling total passes per stage.
type reviseRequest struct {
	Constraint          string `json:"constraint"`
	ForceAdditionalPass bool   `json:"force_additional_pass"`
}

// validateReviseConstraint enforces the binding revision-constraint byte cap
// (#2871), mirroring approvals.go validateApprovalComment.
//
// The constraint is BINDING — it is injected verbatim into the re-dispatched
// plan prompt as the "Revision constraint (MANDATORY — wins on conflict)"
// section — so an over-cap constraint is REFUSED here rather than silently cut.
// The historical behavior sliced it to 4000 bytes and returned 200, and because
// the plan_revised audit payload carried the ALREADY-TRUNCATED text the
// hash-chained record corroborated the shortened version: unlike #2583 on
// approve_plan, the loss was undetectable after the fact.
//
// The cap is measured in BYTES (len) on the TRIMMED constraint — the value
// actually persisted and rendered — matching prompt.CapTextWithRetrieval's
// byte-based cut, not characters. Returns (true, "", nil) when admissible.
func validateReviseConstraint(constraint string) (ok bool, message string, details map[string]any) {
	if len(constraint) <= prompt.MaxRevisionConstraintBytes {
		return true, "", nil
	}
	msg := fmt.Sprintf(
		"revise constraint is %d bytes; the maximum is %d (it is injected verbatim into the re-dispatched plan prompt as a binding revision constraint and must not be silently truncated as a binding instruction). Split the constraint across multiple revise passes, tighten it, or reject the plan to a fresh-run replan for a wholesale redirection",
		len(constraint), prompt.MaxRevisionConstraintBytes)
	return false, msg, map[string]any{
		"field":          "constraint",
		"bytes":          len(constraint),
		"max_bytes":      prompt.MaxRevisionConstraintBytes,
		"overflow_bytes": len(constraint) - prompt.MaxRevisionConstraintBytes,
	}
}

// reviseBudgetExhaustedMessage is the 409 revise_budget_exhausted message
// (#5211 R12): the run package's sentinel text stays the prefix, so a reader
// matching on it is unaffected, and the remedy names the two levers the gate
// still admits. Approving with binding conditions is named first because a
// refinement does not need another planner pass; force_additional_pass buys
// ONE more pass, never past defaultReviseCeiling.
func reviseBudgetExhaustedMessage(err error) string {
	return fmt.Sprintf(
		"%s. Remedy: approve the plan with binding conditions in the approval reason when the remaining change is a refinement, "+
			"or set force_additional_pass for ONE more revise pass (hard ceiling: %d passes per plan stage, forced passes included)",
		err.Error(), defaultReviseCeiling)
}

// reviseCeilingReachedMessage is the 409 revise_ceiling_reached message
// (#5211 R5). The ceiling is a hard stop the override cannot pass, so the
// remedy names only the levers left at the plan gate: approve with binding
// conditions, or reject and replan in a fresh run.
func reviseCeilingReachedMessage(err error) string {
	return err.Error() + ". force_additional_pass cannot pass this ceiling. Remedy: approve the plan with binding conditions " +
		"in the approval reason when the remaining change is a refinement, or reject the plan and start a fresh run to replan"
}

// handleRevisePlan implements POST /v0/stages/{stage_id}/revise.
//
// The plan-gate revise verdict (E22.X / #1099) is the third plan-gate
// option alongside approve/reject. A `revise` re-plans IN PLACE in the
// same run: it re-opens the parked plan stage from awaiting_approval back
// to pending, re-dispatches the plan stage once with the operator's
// binding design constraint injected (the #558 binding-conditions
// channel, via a DEDICATED "Revision constraint" prompt section) and the
// prior plan carried as the revision base, then re-enters the normal
// review → approve gate. It is the plan-stage analogue of
// handleFixupStage (a bounded, operator-gated re-open of a HEALTHY gate)
// and a generalization of handleAnswerClarification's re-open-and-inject
// machinery.
//
// write:approvals is the correct scope: this is the #558 binding-
// conditions / gate-answer family — the operator answering a parked gate.
//
// Failure modes:
//   - non-plan stage, or a plan stage not at awaiting_approval → 409
//     revise_not_applicable
//   - revise budget already spent (no override)                 → 409
//     revise_budget_exhausted (message names the remedy: approve with
//     binding conditions, or force_additional_pass)
//   - hard ceiling reached (override cannot push past)           → 409
//     revise_ceiling_reached (message names the remedy: approve with
//     binding conditions, or reject and replan in a fresh run)
//   - empty constraint                                           → 400
//     validation_failed
//   - constraint over prompt.MaxRevisionConstraintBytes           → 400
//     validation_failed (#2871: the constraint is BINDING, so it is refused
//     rather than silently truncated; details carries bytes / max_bytes /
//     overflow_bytes). The check precedes every stateful step, so the refused
//     call consumes NO revise pass and writes NO plan_revised entry.
//
// Distinct from POST /v0/stages/{stage_id}/retry: retry re-opens a FAILED
// stage; revise re-opens a HEALTHY plan gate and is bounded
// (defaultMaxRevisePasses) by counting prior plan_revised audit entries.
func (s *Server) handleRevisePlan(w http.ResponseWriter, r *http.Request) {
	if !s.requireWriteScope(w, r, "write:approvals") {
		return
	}
	if s.cfg.RunRepo == nil || s.cfg.AuditRepo == nil {
		s.writeError(w, r, http.StatusServiceUnavailable, "revise_unconfigured",
			"revise endpoint requires run and audit repositories", nil)
		return
	}

	stageID, err := uuid.Parse(r.PathValue("stage_id"))
	if err != nil {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"stage_id must be a valid UUID",
			map[string]any{"field": "stage_id", "got": r.PathValue("stage_id")})
		return
	}

	var reqBody reviseRequest
	if r.Body != nil {
		if decErr := json.NewDecoder(r.Body).Decode(&reqBody); decErr != nil && !errors.Is(decErr, io.EOF) {
			s.writeError(w, r, http.StatusBadRequest, "validation_failed",
				"request body must be valid JSON {constraint, force_additional_pass}",
				map[string]any{"error": decErr.Error()})
			return
		}
	}
	constraint := strings.TrimSpace(reqBody.Constraint)
	if constraint == "" {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"constraint must be a non-empty binding design constraint for the planner to revise the plan against",
			map[string]any{"field": "constraint"})
		return
	}
	// Over-cap refusal (#2871). Placed BEFORE every stateful step — the
	// GetStage read, the subject-binding guard, the pass counting, and above
	// all RevisePlanStage with its plan_revised audit append — so a refused
	// call consumes NO revise pass, appends NO audit entry, and leaves the
	// plan stage parked at awaiting_approval.
	if ok, msg, details := validateReviseConstraint(constraint); !ok {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed", msg, details)
		return
	}

	// Pre-fetch the stage for the subject-binding guard and the audit
	// lookups below.
	stage, err := s.cfg.RunRepo.GetStage(r.Context(), stageID)
	if err != nil {
		if errors.Is(err, run.ErrNotFound) {
			s.writeError(w, r, http.StatusNotFound, "stage_not_found",
				"no stage with that id", nil)
			return
		}
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"get stage failed", map[string]any{"error": err.Error()})
		return
	}

	// Subject-binding guard: an MCP run-bound token may only revise stages
	// within its own run. Subject format is "mcp:run:<uuid>". Mirrors the
	// fixup handler.
	if strings.HasPrefix(IdentityFrom(r.Context()).Subject, "mcp:run:") {
		runIDStr := strings.TrimPrefix(IdentityFrom(r.Context()).Subject, "mcp:run:")
		subjectRunID, parseErr := uuid.Parse(runIDStr)
		if parseErr != nil {
			s.writeError(w, r, http.StatusUnauthorized, "authentication_required",
				"mcp token subject is malformed", nil)
			return
		}
		if subjectRunID != stage.RunID {
			s.writeError(w, r, http.StatusForbidden, "cross_run_revise",
				"mcp token may only revise stages within its own run",
				map[string]any{
					"token_run_id": subjectRunID.String(),
					"stage_run_id": stage.RunID.String(),
				})
			return
		}
	}

	// Measure the prior plan against the revision-base cap (#3442) BEFORE
	// every stateful step, through the SAME loader the re-dispatched prompt
	// renders from (loadRevisionBasePlan: json.MarshalIndent of the typed
	// plan) and the SAME renderer (prompt.AssessRevisionBase), so the
	// figures returned here, stamped on the plan_revised payload and printed
	// in the prompt's digest header are one measurement. Read-only and
	// best-effort: a missing or unreadable artifact yields nil and the revise
	// proceeds with the key absent, byte-identical to the pre-#3442 body.
	assessment := s.assessRevisionBase(r.Context(), stage)

	// Count prior revise passes for this stage to enforce the bound — the
	// durable record is the plan_revised audit entry (no dedicated column),
	// exactly as fixup counts stage_fixup_triggered.
	priorPasses, err := s.countRevisePasses(r.Context(), stage.RunID, stageID)
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"count prior revise passes failed", map[string]any{"error": err.Error()})
		return
	}

	// Discount the NORMAL revise budget by the number of prior passes that
	// dropped previously-scoped files (#1257): a regressing revise pass
	// refunds the budget so the operator gets a free recovery pass, while
	// PriorPassCount keeps the hard ceiling counting all passes (bounded).
	regressedPasses, err := s.countRegressedRevisePasses(r.Context(), stage.RunID, stageID)
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"count regressed revise passes failed", map[string]any{"error": err.Error()})
		return
	}
	budgetPasses := priorPasses - regressedPasses
	if budgetPasses < 0 {
		budgetPasses = 0
	}

	// Record the plan_revised audit entry (carrying the binding constraint
	// the plan prompt renderer reads back) after the gate + budget decision, in
	// the transaction that re-opens the stage (Entry). A repository without
	// run.PlanReviser records it BEFORE the re-opening, via OnAdmit.
	// This is the #1099 fix-up ordering: the prompt path loads the constraint
	// EXCLUSIVELY from this entry, so were the transition to land first and
	// the append to fail best-effort, the orchestrator would re-dispatch a
	// constraint-less plan. A failed append aborts the revise with the plan
	// stage left at its approval gate (errReviseAuditAppendFailed → 500).
	dec, err := run.RevisePlanStage(r.Context(), s.cfg.RunRepo, stageID, run.ReviseOptions{
		PriorPassCount:      priorPasses,
		BudgetPassCount:     budgetPasses,
		MaxPasses:           defaultMaxRevisePasses,
		ForceAdditionalPass: reqBody.ForceAdditionalPass,
		HardCeiling:         defaultReviseCeiling,
		Read:                stage,
		OnAdmit: func(d *run.ReviseDecision) error {
			return s.writeReviseAudit(r, d, constraint, priorPasses, assessment)
		},
		Entry: func(d *run.ReviseDecision) audit.ChainAppendParams {
			return reviseAuditEntry(r, d, constraint, priorPasses, assessment)
		},
	})
	if err != nil {
		switch {
		case errors.Is(err, run.ErrNotFound):
			s.writeError(w, r, http.StatusNotFound, "stage_not_found",
				"no stage with that id", nil)
			return
		case errors.Is(err, run.ErrReviseCeilingReached):
			// Placed BEFORE the budget-exhausted arm so the distinct
			// hard-stop error is not masked (the override cannot push past
			// this).
			s.writeError(w, r, http.StatusConflict, "revise_ceiling_reached",
				reviseCeilingReachedMessage(err), map[string]any{"ceiling": defaultReviseCeiling, "used": priorPasses})
			return
		case errors.Is(err, run.ErrReviseBudgetExhausted):
			s.writeError(w, r, http.StatusConflict, "revise_budget_exhausted",
				reviseBudgetExhaustedMessage(err), map[string]any{"max_passes": defaultMaxRevisePasses, "used": priorPasses})
			return
		case errors.Is(err, run.ErrReviseNotApplicable):
			// The stage may have left its gate since the read above.
			var moved run.StageStateChangedError
			if errors.As(err, &moved) {
				stage.State = moved.Actual
			} else if cur, gerr := s.cfg.RunRepo.GetStage(r.Context(), stageID); gerr == nil {
				stage = cur
			}
			s.writeError(w, r, http.StatusConflict, "revise_not_applicable",
				err.Error(),
				map[string]any{"stage_type": string(stage.Type), "stage_state": string(stage.State)})
			return
		case errors.Is(err, errReviseAuditAppendFailed), errors.Is(err, run.ErrReviseNotRecorded):
			// The audit append failed, so the stage was NEVER
			// re-opened — the gate is intact and the operator can retry. Fail
			// loud rather than re-dispatch a constraint-less plan (#1099).
			s.writeError(w, r, http.StatusInternalServerError, "internal_error",
				"append plan_revised audit entry failed; revise aborted with the plan stage left at its approval gate",
				map[string]any{"error": err.Error()})
			return
		}
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"revise failed", map[string]any{"error": err.Error()})
		return
	}

	// The revise genuinely re-opened the plan stage in place (same
	// stage_id). Supersede the discarded revision's OPEN plan-review
	// concerns BEFORE the re-plan mints fresh ones, so the operator no
	// longer hand-waives dead concerns from a discarded revision at the
	// merge gate (#2065). Best-effort — never fails the revise.
	s.supersedeReplanConcerns(r.Context(), dec.Stage, priorPasses)

	// The revise re-open lands the stage in pending; hand off to the
	// orchestrator to walk pending → dispatched and fire workflow_dispatch.
	// Orchestrator failures are logged but don't fail the request: the
	// audit row recorded the intent and the stage is in pending, so an
	// operator can re-fire Advance manually (a local-runner run re-runs via
	// the operator's next fishhawk_run_stage plan).
	if dec.Stage.State == run.StageStatePending && s.cfg.Orchestrator != nil {
		if _, err := s.cfg.Orchestrator.Advance(r.Context(), dec.Stage.RunID); err != nil {
			s.cfg.Logger.LogAttrs(r.Context(), slog.LevelError,
				"orchestrator advance failed for revise",
				slog.String("run_id", dec.Stage.RunID.String()),
				slog.String("stage_id", dec.Stage.ID.String()),
				slog.String("error", err.Error()))
		}
		if updated, err := s.cfg.RunRepo.GetStage(r.Context(), dec.Stage.ID); err == nil {
			dec.Stage = updated
		}
		// Drive (#1256): the revise re-open is the revise_replan transition
		// point — the orchestrator handoff above IS the auto-advance
		// (workflow_dispatch for runner_kind github_actions), so stamp the
		// run_auto_advanced entry that surfaces the required next action on
		// the authoritative REST run resource; runner_kind local parks with a
		// host-side run_plan_stage next action instead (ADR-024: the runner
		// is host-spawned, the backend has no execution channel to it).
		// Mirrors recordDrivePlanApproved on the approve path; placed after
		// the Advance attempt so the entry documents an advance actually
		// attempted, and the re-open-to-pending guard ensures it fires only
		// when the revise genuinely re-opened the stage.
		s.recordDriveReviseReplan(r.Context(), dec.Stage)
	}

	// Sticky status comment (E20.4 / #330): a revise flips the plan stage
	// back to pending / dispatched; the status comment should reflect that.
	s.notifyStatusUpdate(r.Context(), dec.Stage.RunID, "plan_revised")

	s.writeJSON(w, r, http.StatusOK, toReviseResponse(dec.Stage, assessment))
}

// reviseResponse is the revise endpoint's 200 body (#3442): the re-opened
// Stage with an OPTIONAL `revision_base` field carrying the server's
// measurement of the prior plan against prompt.MaxRevisionBasePlanBytes. All
// the Stage fields appear at the top level exactly as before; `revision_base`
// is present only when the prior plan artifact was loadable, so a revise with
// no loadable base serves a byte-identical Stage response. Mirrors
// fixupResponse.
type reviseResponse struct {
	stageResponse
	RevisionBase *prompt.RevisionBaseAssessment `json:"revision_base,omitempty"`
}

// toReviseResponse builds the revise 200 body from the re-opened stage and
// the (possibly nil) revision-base assessment.
func toReviseResponse(s *run.Stage, assessment *prompt.RevisionBaseAssessment) reviseResponse {
	return reviseResponse{stageResponse: toStageResponse(s), RevisionBase: assessment}
}

// assessRevisionBase measures the run's prior plan — the revision base the
// re-dispatched plan prompt will render — against the revision-base cap
// (#3442). nil when no plan artifact is loadable (loadRevisionBasePlan is
// best-effort), so the measurement never aborts a revise. An elided base is
// WARN-logged with wording selected BY MODE: the planner receives a
// step-complete digest only in the digest modes; in cut mode (a base that
// did not decode as a plan carrying approach steps) it receives a byte-cut
// prefix, and the log says so rather than claiming a digest.
func (s *Server) assessRevisionBase(ctx context.Context, stage *run.Stage) *prompt.RevisionBaseAssessment {
	base := s.loadRevisionBasePlan(ctx, stage.RunID)
	if base == nil {
		return nil
	}
	a := prompt.AssessRevisionBase(*base)
	attrs := []slog.Attr{
		slog.String("run_id", stage.RunID.String()),
		slog.String("stage_id", stage.ID.String()),
		slog.Int("original_bytes", a.OriginalBytes),
		slog.Int("cap_bytes", a.CapBytes),
		slog.String("mode", a.Mode),
		slog.Int("rendered_bytes", a.RenderedBytes),
		slog.Int("elided_bytes", a.ElidedBytes),
	}
	if !a.Elided {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo,
			"revise: prior plan fits under the revision-base cap; the re-plan prompt carries the whole plan", attrs...)
		return &a
	}
	s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "revise: "+prompt.RevisionBaseElisionSummary(&a), attrs...)
	return &a
}

// supersedeReplanConcerns transitions every OPEN plan-review concern of
// the just-re-opened plan stage to the CLOSED superseded state (#2065).
// Closed, not terminal: E45.83 / #3618 gave superseded one outgoing edge
// (superseded -> addressed_pending) so an operator fix-up can recover a
// retry-discarded IMPLEMENT concern. That edge cannot reach the rows swept
// here — resolveConcernsByID refuses a PLAN-stage id on its stage kind before
// it ever looks at the state — and State.IsOpen() is unchanged, so these rows
// leave every open-concern surface exactly as before.
// A revise re-plans IN PLACE — the re-opened stage keeps its stage_id, so
// the concern store (keyed by run_id + stage_id + stage_kind +
// origin_review_sequence, no revision column) cannot otherwise distinguish
// the discarded revision's concerns from the new ones. Superseding the
// open ones here — AFTER the awaiting_approval → pending transition has
// committed but BEFORE the re-dispatched review's persistReviewConcerns
// mints fresh raised rows — drops them out of every open-concern surface
// (the gate view, ListOpenByRun, the merge gate's len(open)==0 check) so
// the operator no longer hand-waives dead concerns from a discarded
// revision.
//
// It is best-effort / warn-only, matching the concern package's posture
// around lifecycle writes: a nil store no-ops, a ListByRun read error logs
// and returns, and a per-concern ApplyResolution failure (an
// InvalidTransitionError or a concurrent-state-change error) is logged and
// skipped. The revise's HTTP success is never gated on the supersession.
func (s *Server) supersedeReplanConcerns(ctx context.Context, stage *run.Stage, priorPasses int) {
	if s.cfg.ConcernRepo == nil {
		return
	}
	rows, err := s.cfg.ConcernRepo.ListByRun(ctx, stage.RunID)
	if err != nil {
		s.cfg.Logger.Warn("supersede replan concerns: list concerns failed",
			"run_id", stage.RunID,
			"stage_id", stage.ID,
			"error", err.Error(),
		)
		return
	}
	reason := fmt.Sprintf(
		"superseded by plan revise (pass %d): prior-revision plan-review concern discarded on in-place re-plan",
		priorPasses+1)
	for _, c := range rows {
		if c.StageID != stage.ID || c.StageKind != concern.StageKindPlan || !c.State.IsOpen() {
			continue
		}
		if _, err := s.cfg.ConcernRepo.ApplyResolution(ctx, c.ID, concern.StateSuperseded, reason); err != nil {
			s.cfg.Logger.Warn("supersede replan concern failed",
				"run_id", stage.RunID,
				"stage_id", stage.ID,
				"concern_id", c.ID,
				"error", err.Error(),
			)
		}
	}
}

// recordDriveReviseReplan stamps the drive engine's revise_replan rule
// (#1256) after a plan-gate revise re-opens the plan stage. No-ops for
// non-drive runs, when no engine is wired, or on a run read failure
// (best-effort: the revise already landed; a missing stamp degrades
// attribution, never the run). For runner_kind github_actions the entry
// records the advance the orchestrator's workflow_dispatch fired; for
// runner_kind local it records the park (Parked=true) with the
// run_plan_stage next action that surfaces on the REST run resource and
// MCP get_run_status. The entry is keyed to the re-opened plan stage.
func (s *Server) recordDriveReviseReplan(ctx context.Context, stage *run.Stage) {
	if s.drive == nil || s.cfg.RunRepo == nil {
		return
	}
	runRow, err := s.cfg.RunRepo.GetRun(ctx, stage.RunID)
	if err != nil || !runRow.Drive {
		return
	}
	out := drive.EvaluateReviseReplan(runRow.RunnerKind)
	adv := drive.Advance{
		Rule: drive.RuleReviseReplan,
		From: "plan:revised",
	}
	if out.Advance {
		adv.To = "plan:dispatched"
		adv.Event = "plan gate revised; orchestrator re-dispatched the plan stage via workflow_dispatch"
	} else {
		adv.To = "plan:ready"
		adv.Event = "plan gate revised; runner_kind local parks for a host-side re-dispatch"
		adv.Parked = true
		adv.NextAction = out.NextAction
	}
	s.drive.Record(ctx, stage.RunID, &stage.ID, adv)
}

// countRevisePasses returns the number of prior plan_revised audit
// entries recorded for the stage — the durable revise-pass counter the
// bound is enforced against. Mirrors countFixupPasses.
func (s *Server) countRevisePasses(ctx context.Context, runID, stageID uuid.UUID) (int, error) {
	entries, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, CategoryPlanRevised)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, e := range entries {
		if e.StageID != nil && *e.StageID == stageID {
			n++
		}
	}
	return n, nil
}

// countRegressedRevisePasses returns the number of prior plan_scope_regression
// audit entries for the stage whose Regressed flag is true — the count of
// revise passes that DROPPED previously-scoped files (#1257). The revise
// handler subtracts this from the prior-pass count to discount the NORMAL
// budget (a regressing pass refunds the budget), while the hard ceiling
// keeps counting all passes via PriorPassCount. Mirrors countRevisePasses'
// stage-filtered shape; a malformed payload is skipped (not counted).
func (s *Server) countRegressedRevisePasses(ctx context.Context, runID, stageID uuid.UUID) (int, error) {
	entries, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, categoryPlanScopeRegression)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, e := range entries {
		if e.StageID == nil || *e.StageID != stageID {
			continue
		}
		var p ScopeRegressionPayload
		if err := json.Unmarshal(e.Payload, &p); err != nil {
			continue
		}
		if p.Regressed {
			n++
		}
	}
	return n, nil
}

// errReviseAuditAppendFailed wraps an AppendChained failure from
// writeReviseAudit so handleRevisePlan can distinguish the
// must-not-proceed audit outage (the #1099 ordering hazard) from the
// other RevisePlanStage error classes and surface a precise 500. It is
// returned through ReviseOptions.OnAdmit, the path of a repository without
// run.PlanReviser (see run.ErrReviseNotRecorded for the other), BEFORE the
// transition, so the revise aborts with the plan stage still parked at
// its approval gate.
var errReviseAuditAppendFailed = errors.New("append plan_revised audit entry failed")

// writeReviseAudit appends a plan_revised entry capturing the rendered
// operator constraint (so the plan prompt renderer delivers it as a
// binding "Revision constraint" section on the re-dispatch), the
// bounded-pass receipt fields, and whether the pass was operator-forced.
// The `conditions` key carries the constraint blob the plan-stage prompt
// builder reads back (loadRevisionConstraint), mirroring how
// clarification_answered carries the resumed plan's answers. Since #2871 that
// blob is the operator's constraint VERBATIM — the whitespace-trimmed
// submission byte-for-byte, never truncated here. An over-cap constraint is
// gate-refused upstream (validateReviseConstraint) before this hook can run, so
// the durable hash-chained record can no longer corroborate a shortened
// version of a binding instruction.
//
// It is wired as RevisePlanStage's OnAdmit hook, for a repository without
// run.PlanReviser, so it runs BEFORE the
// awaiting_approval → pending transition: the plan prompt path loads the
// constraint EXCLUSIVELY from this entry, so an append failure MUST abort
// the revise rather than let the orchestrator re-dispatch a constraint-less
// plan (#1099). On failure it logs and returns errReviseAuditAppendFailed,
// which RevisePlanStage propagates to leave the stage at its gate.
//
// When assessment is non-nil the payload ALSO carries it under
// `revision_base` (#3442) — the durable, hash-chained record that the
// re-plan prompt's revision base was (or was not) elided, and by how much. A
// nil assessment (no loadable plan artifact) leaves the key absent, so
// existing payload readers and fixtures are unchanged.
//
// It is the path of repositories without run.PlanReviser. Postgres appends the
// same entry in the transaction that re-opens the stage.
func (s *Server) writeReviseAudit(r *http.Request, dec *run.ReviseDecision, constraint string, priorPasses int, assessment *prompt.RevisionBaseAssessment) error {
	if _, err := s.cfg.AuditRepo.AppendChained(r.Context(), reviseAuditEntry(r, dec, constraint, priorPasses, assessment)); err != nil {
		s.cfg.Logger.Error("audit append failed for revise",
			"run_id", dec.Stage.RunID,
			"stage_id", dec.Stage.ID,
			"error", err.Error(),
		)
		return fmt.Errorf("%w: %v", errReviseAuditAppendFailed, err)
	}
	return nil
}

// reviseAuditEntry builds the plan_revised entry.
func reviseAuditEntry(r *http.Request, dec *run.ReviseDecision, constraint string, priorPasses int, assessment *prompt.RevisionBaseAssessment) audit.ChainAppendParams {
	id := IdentityFrom(r.Context())
	subject := id.Subject
	if subject == "" {
		subject = "anonymous"
	}
	actorKind := actorKindForSubject(subject)

	passOrdinal := priorPasses + 1
	fields := map[string]any{
		"stage_id":         dec.Stage.ID.String(),
		"prior_state":      string(dec.PriorState),
		"conditions":       constraint,
		"pass_ordinal":     passOrdinal,
		"max_passes":       defaultMaxRevisePasses,
		"hard_ceiling":     defaultReviseCeiling,
		"remaining_budget": dec.RemainingBudget,
		"forced":           dec.Forced,
		"actor":            subject,
	}
	if assessment != nil {
		fields["revision_base"] = assessment
	}
	payload, _ := json.Marshal(fields)

	return audit.ChainAppendParams{
		RunID:        dec.Stage.RunID,
		StageID:      &dec.Stage.ID,
		Timestamp:    time.Now().UTC(),
		Category:     CategoryPlanRevised,
		ActorKind:    &actorKind,
		ActorSubject: &subject,
		Payload:      payload,
	}
}
