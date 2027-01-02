package server

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/artifact"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/concern"
	"github.com/kuhlman-labs/fishhawk/backend/internal/plan"
	"github.com/kuhlman-labs/fishhawk/backend/internal/planreview"
	"github.com/kuhlman-labs/fishhawk/backend/internal/prompt"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/signing"
	"github.com/kuhlman-labs/fishhawk/backend/internal/spec"
	"github.com/kuhlman-labs/fishhawk/backend/internal/stagepin"
)

// PlanReviewer invokes a review agent synchronously with the given
// prompt text and returns the structured verdict and the model identifier
// used. The model is compared to plan.GeneratedBy.Model for the
// self-review guard (ADR-027). Nil PlanReviewer disables agent-driven
// plan review regardless of the stage's reviewers spec config.
type PlanReviewer interface {
	Review(ctx context.Context, promptText string) (verdict *planreview.ReviewVerdict, model string, err error)
}

// ReviewerSet resolves the deployment's configured review adapters (#955).
// Default returns the precedence-selected adapter the bare `agent: N`
// count form invokes — nil when no reviewer backend is configured at all.
// For returns the adapter for one spec-declared heterogeneous reviewer
// (reviewers.agents[i]), constructed with the given model override (empty
// model falls back to the provider's deployment-configured default) and the
// spec-declared reasoningEffort (#1493 / #3896 — for codex, empty falls back
// to the deployment default FISHHAWKD_CODEX_REASONING_EFFORT; the claudecode
// reviewer takes the spec value only, as `--effort <e>`, with no env
// fall-through; ignored by the anthropic API adapter); it errors when the
// provider is not configured in this deployment.
type ReviewerSet interface {
	Default() PlanReviewer
	For(provider, model string, reasoningEffort ...string) (PlanReviewer, error)
}

// defaultPlanReviewer returns the precedence-selected default adapter, or
// nil when no reviewer set is wired or the set has no configured backend.
// It is the ReviewerSet-era equivalent of the old `cfg.PlanReviewer == nil`
// guard: nil means no reviewer backend exists and the *_review_skipped
// degradation path applies.
func (s *Server) defaultPlanReviewer() PlanReviewer {
	if s.cfg.PlanReviewers == nil {
		return nil
	}
	return s.cfg.PlanReviewers.Default()
}

// reviewerInvocation is one resolved review-agent invocation in a plan- or
// implement-review loop. The count form repeats the default adapter with
// empty provider/specModel; the agents form carries the declared provider
// and model. resolveErr is non-nil when the declared provider could not be
// resolved to a configured adapter (advisory mode, or a config change
// between the dispatch pre-check and execution) — the loop treats that as
// a failed invocation: emit *_review_failed, continue, hasRejection
// untouched.
//
// reasoningEffort records the spec-declared per-reviewer reasoning effort
// (#1493, symmetry with specModel) passed through to For for the codex
// adapter; empty for the count form (no provider) and for non-codex
// reviewers, which ignore it.
type reviewerInvocation struct {
	reviewer        PlanReviewer
	provider        string
	specModel       string
	reasoningEffort string
	resolveErr      error

	// agentVersion is the spec-declared per-reviewer agent_version
	// compatibility range (#1743, symmetry with specModel/reasoningEffort):
	// the semver comparator range the workflow was validated against for this
	// reviewer's CLI. Empty for the count form (no per-reviewer field) and for
	// reviewers that declare none. reviewerAgentVersionMismatch probes a codex
	// reviewer's actual CLI version against it before dispatch and fails loudly
	// on an out-of-range CLI.
	agentVersion string

	// optional is the spec-declared per-reviewer degradation policy (#1495).
	// When resolveErr is non-nil (the provider is unavailable on this
	// deployment — a capability gap, NOT a reviewer error), the loop emits a
	// capability-framed *_review_skipped audit instead of *_review_failed and
	// uses optional to pick the surface: true → quiet graceful skip, false
	// (default, including the bare count form which has no per-reviewer flag)
	// → loud ERROR log + skipped audit. It never blocks the gate either way —
	// EXCEPT that optional never exempts an ESCALATION-attached persona under
	// gating authority (#3913): an escalation may only raise, so a flag on the
	// persona declaration cannot downgrade the escalation's requirement
	// (escalationPersonaGateBlock).
	optional bool

	// persona is non-nil when this invocation is a reviewer PERSONA (ADR-084 /
	// E55.8 / #3753) rather than a standard reviewer: it carries the persona's
	// OWN prompt and review tree (promptFor) or the remit-degrade detail that
	// keeps it from running. nil for every standard reviewer, whose behaviour
	// is unchanged (reviewer_persona.go).
	persona *personaInvocation
}

// resolveReviewerInvocations maps a stage's ReviewersConfig to its
// per-invocation reviewer list (#955). The heterogeneous agents form
// resolves each declared {provider, model} via the ReviewerSet; the bare
// count form repeats the precedence-selected default adapter Agent times
// (today's behavior). Callers guard on defaultPlanReviewer() != nil first,
// so cfg.PlanReviewers is non-nil here.
//
// It is the no-override wrapper over resolveReviewerInvocationsWithReviewModel:
// the plan-review path (which precedes the plan-approval gate, so no operator
// review_model is resolved yet — #1416 condition 3) calls it directly.
func (s *Server) resolveReviewerInvocations(reviewersCfg *spec.ReviewersConfig) []reviewerInvocation {
	return s.resolveReviewerInvocationsWithReviewModel(reviewersCfg, "")
}

// resolveReviewerInvocationsWithReviewModel is resolveReviewerInvocations with
// the operator's gate-resolved review_model threaded in (#1416). The
// implement-review call sites pass gateResolvedReviewModel; when non-empty it
// REPLACES each heterogeneous reviewer's spec model in the PlanReviewers.For
// lookup, so every reviewer runs under the operator's chosen model, while the
// recorded specModel keeps the spec-declared value for the self-review guard. An
// empty override leaves every invocation byte-identical to today. The bare count
// form has no provider to pair a model with, so the override does not apply to
// it — it stays on the precedence-selected default adapter regardless.
func (s *Server) resolveReviewerInvocationsWithReviewModel(reviewersCfg *spec.ReviewersConfig, reviewModelOverride string) []reviewerInvocation {
	if len(reviewersCfg.Agents) > 0 {
		invocations := make([]reviewerInvocation, 0, len(reviewersCfg.Agents))
		for _, a := range reviewersCfg.Agents {
			model := a.Model
			if reviewModelOverride != "" {
				model = reviewModelOverride
			}
			// Reasoning effort is provider-agnostic at the seam — only the
			// codex adapter consumes it; non-codex For branches accept and
			// ignore it (#1493). The spec value is the highest rung; the env
			// default fallback is applied deployment-side in planReviewerSet.For.
			reviewer, err := s.cfg.PlanReviewers.For(a.Provider, model, a.ReasoningEffort)
			invocations = append(invocations, reviewerInvocation{
				reviewer:        reviewer,
				provider:        a.Provider,
				specModel:       a.Model,
				reasoningEffort: a.ReasoningEffort,
				agentVersion:    a.AgentVersion,
				resolveErr:      err,
				optional:        a.Optional,
			})
		}
		return invocations
	}
	def := s.cfg.PlanReviewers.Default()
	invocations := make([]reviewerInvocation, reviewersCfg.Agent)
	for i := range invocations {
		invocations[i] = reviewerInvocation{reviewer: def}
	}
	return invocations
}

// maxPlanBundleBytes caps the request body for plan upload. Plans
// are document-shaped JSON (steps, files, scope, etc.); even verbose
// ones rarely top a few KB. 256KB leaves an order-of-magnitude
// headroom and rejects pathological payloads early.
const maxPlanBundleBytes = 256 * 1024

// maxPlanSchemaRetries bounds the in-run schema-retry budget (#646).
// On the first post-coercion validation failure the plan stage is
// re-opened and re-dispatched with the validation error fed back; a
// second failure exhausts the budget and fails-B as before. The budget
// is tracked by counting plan_schema_retry audit entries for the run.
const maxPlanSchemaRetries = 1

// categoryPlanSchemaRetry is the audit-log category for the chained
// entry trySchemaRetry writes when it re-opens a plan stage after a
// transient schema-validation failure (#646). The entry is both the
// budget counter (counted atomically in reopenPlanStageUnderBudget, #2518)
// and the feedback source (loadPriorSchemaValidationError reads the
// newest validation_error back into the next plan prompt). The payload-key
// contract (validation_error) is exercised end-to-end by the
// cross-boundary seam test.
const categoryPlanSchemaRetry = "plan_schema_retry"

// maxSchemaValidationErrorBytes caps the validation_error stored in a
// plan_schema_retry audit entry, mirroring buildPlan's maxFeedbackBytes
// so the recorded error never outgrows the prompt-injection cap.
const maxSchemaValidationErrorBytes = 4000

// maxPlanScopeRetries bounds the in-run scope-retry budget (#2516),
// mirroring maxPlanSchemaRetries. On the first UNDECLARED scope narrowing
// the plan stage is REFUSED — re-opened and re-dispatched once with the
// enumerated carry-forward set fed back — and a second narrowing exhausts
// the budget, degrading to EXACTLY the prior behaviour (the plan proceeds
// to review carrying the regression evidence, and the revise handler
// refunds the operator's pass). A refusal must never become a new way to
// lose a plan, so exhaustion parks rather than failing the run terminally.
// The budget is tracked by counting plan_scope_retry audit entries.
const maxPlanScopeRetries = 1

// categoryPlanScopeRetry is the audit-log category for the chained entry
// tryScopeRetry writes when it refuses a plan whose revision UNDECLAREDLY
// narrowed the revision base's scope (#2516). Like plan_schema_retry, the
// entry is BOTH the budget counter (counted atomically in
// reopenPlanStageUnderBudget, #2518) and the feedback source: loadScopeCarryForward reads the newest entry's
// required_scope_files back into the re-dispatched plan prompt as the
// enumerated carry-forward set, and its undeclared_removals as the refusal
// notice. The payload-key contract is exercised end-to-end by the
// cross-boundary seam test.
const categoryPlanScopeRetry = "plan_scope_retry"

// handleShipPlan implements POST /v0/runs/{run_id}/plan.
//
// Auth: same Ed25519 signing-key flow as /v0/runs/{run_id}/trace.
// The runner produced the signature over sha256(body) using the
// per-run private key issued by /v0/runs/{run_id}/signing-key.
//
// On success: validates the body against the standard_v1 schema,
// dedups against any existing plan with the same content_hash for
// the same stage (idempotent re-upload), creates an artifacts row,
// and appends a `plan_generated` audit entry. Returns 201 with the
// artifact's id + content_hash.
//
// Failure modes are explicit so the runner can map them to the
// right category:
//   - schema invalid     → 400 (category B / constraint)
//   - signature failures → 401 (matches trace upload)
//   - oversized          → 413
//   - storage failures   → 500 (category C — runner retries)
func (s *Server) handleShipPlan(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	if s.cfg.SigningRepo == nil || s.cfg.ArtifactRepo == nil ||
		s.cfg.AuditRepo == nil || s.cfg.RunRepo == nil {
		s.writeError(w, r, http.StatusServiceUnavailable, "plan_upload_unconfigured",
			"plan upload requires signing, artifact, audit, and run repositories", nil)
		return
	}

	runID, err := uuid.Parse(r.PathValue("run_id"))
	if err != nil {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"run_id must be a valid UUID",
			map[string]any{"field": "run_id", "got": r.PathValue("run_id")})
		return
	}

	stageID, err := uuid.Parse(r.URL.Query().Get("stage_id"))
	if err != nil {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"stage_id query parameter must be a valid UUID",
			map[string]any{"field": "stage_id", "got": r.URL.Query().Get("stage_id")})
		return
	}

	// Confirm the stage exists and belongs to the run before doing
	// signature math. A mismatched stage_id is a 404, not a forged
	// signature.
	stage, err := s.cfg.RunRepo.GetStage(r.Context(), stageID)
	if err != nil {
		s.writeError(w, r, http.StatusNotFound, "stage_not_found",
			"stage does not exist",
			map[string]any{"stage_id": stageID.String()})
		return
	}
	if stage.RunID != runID {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"stage does not belong to the supplied run",
			map[string]any{"stage_id": stageID.String(), "run_id": runID.String()})
		return
	}

	sigHeader := r.Header.Get("X-Fishhawk-Signature")
	if sigHeader == "" {
		s.writeError(w, r, http.StatusUnauthorized, "signature_missing",
			"X-Fishhawk-Signature header is required", nil)
		return
	}
	signature, err := hex.DecodeString(sigHeader)
	if err != nil {
		s.writeError(w, r, http.StatusUnauthorized, "signature_invalid",
			"X-Fishhawk-Signature is not valid hex",
			map[string]any{"error": err.Error()})
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, maxPlanBundleBytes+1))
	if err != nil {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"could not read request body", map[string]any{"error": err.Error()})
		return
	}
	if len(body) > maxPlanBundleBytes {
		s.writeError(w, r, http.StatusRequestEntityTooLarge, "body_too_large",
			"plan body exceeds size cap",
			map[string]any{"limit_bytes": maxPlanBundleBytes})
		return
	}

	message := signing.ComputeMessage(body)
	if err := s.cfg.SigningRepo.Verify(r.Context(), runID, message, signature); err != nil {
		switch {
		case errors.Is(err, signing.ErrNotFound):
			s.writeError(w, r, http.StatusNotFound, "signing_key_not_found",
				"no signing key issued for this run", map[string]any{"run_id": runID.String()})
		case errors.Is(err, signing.ErrExpired):
			s.writeError(w, r, http.StatusUnauthorized, "signing_key_expired",
				"signing key TTL has passed", map[string]any{"run_id": runID.String()})
		case errors.Is(err, signing.ErrSignatureInvalid):
			s.writeError(w, r, http.StatusUnauthorized, "signature_invalid",
				"signature does not match the run's stored public key", nil)
		default:
			s.writeError(w, r, http.StatusInternalServerError, "internal_error",
				"signature verification failed", map[string]any{"error": err.Error()})
		}
		return
	}

	// From here on every write applies to the attempt this upload belongs to
	// (plan_execution.go). Ahead of the terminal guard: an earlier attempt's
	// upload is refused as such, whatever state the stage is in.
	pinned, r, ok := s.pinPlanUpload(w, r, runID, stage, body)
	if !ok {
		return
	}
	defer pinned.finish()
	w = pinned

	// Terminal-stage guard (#5601): once the plan stage is terminal
	// (succeeded, failed, cancelled, superseded) it no longer accepts a new
	// artifact. Preserve the byte-identical idempotent retry branch (200
	// idempotent:true) when an artifact with the same content hash already
	// exists for this stage; refuse every other upload with 409 stage_terminal
	// before validation, coercion, ticket guard, or any side effect.
	if stage.State.IsTerminal() {
		s.answerTerminalPlanUpload(w, r, stage, storedPlanHash(stage, body), string(stage.State))
		return
	}

	// Discriminate the plan-stage artifact by its top-level "kind" BEFORE
	// schema validation (#1057). A clarification_request is the additive
	// standard_v1 sibling the planner emits when an issue is not yet
	// plannable; it is ingested, persisted, and parks the stage at
	// awaiting_input rather than validated as a plan. A detection error
	// (empty / non-JSON body) falls through to the plan path below, where
	// plan.Validate reproduces the same ParseError and the existing fail-B
	// handling owns the response — so the discriminator never swallows a
	// malformed upload.
	// A grooming_report (#2235, ADR-065 §3) is the SECOND additive sibling,
	// routed by the same discriminator: a `plan`-typed PROPOSE stage running a
	// backlog-grooming workflow emits proposals over a backlog slice instead of
	// a plan. It is persisted as an artifact + a grooming_report_recorded audit
	// entry rather than validated as a plan.
	// An upkeep_report (#3921) is the THIRD sibling, bound at ingest to the
	// stage's `produces: upkeep_report` declaration (handleUpkeepReport), and a
	// comms_report (#4015) the FOURTH, bound to `produces: comms_report` and
	// to the stage's comms_scan_gathered row (handleCommsReport).
	kind, derr := plan.DetectArtifactKind(body)
	if derr != nil {
		kind = plan.ArtifactKindPlan // the plan path owns the ParseError
	}
	// Ticket guard (#4067): refuse any kind whose ticket_reference names a
	// different issue than the run's issue:N trigger, before kind routing
	// and before anything is stored. Only on a parseable body — an
	// unparseable one keeps flowing to the plan path, which owns the
	// ParseError. Fails OPEN with no issue trigger, an unparseable
	// reference, or a run load error (plan_ticket_guard.go).
	if derr == nil && s.guardPlanTicketReference(w, r, runID, stageID, kind, body) {
		return
	}
	// Plan-path guard (#3921): a stage declaring produces: upkeep_report may
	// ship only the kinds on upkeepStageAllowedKinds; every other kind is
	// refused here, before anything is stored. Fails OPEN when the RunRepo,
	// run row or cached spec cannot resolve a workflow. body and derr reach
	// the refusal so it keeps the parse error (#3922).
	if s.guardUpkeepStageProposal(w, r, runID, stageID, stage, kind, body, derr) {
		return
	}
	// The comms twin (#4015): a stage declaring produces: comms_report may
	// ship only the kinds on commsStageAllowedKinds. A comms_report on an
	// upkeep stage is refused by the guard above; an upkeep_report on a comms
	// stage by this one.
	if s.guardCommsStageProposal(w, r, runID, stageID, stage, kind, body, derr) {
		return
	}
	if derr == nil {
		switch kind {
		case plan.ArtifactKindClarificationRequest:
			s.handleClarificationRequest(w, r, runID, stageID, stage, body)
			return
		case plan.ArtifactKindGroomingReport:
			s.handleGroomingReport(w, r, runID, stageID, stage, body)
			return
		case plan.ArtifactKindUpkeepReport:
			s.handleUpkeepReport(w, r, runID, stageID, stage, body)
			return
		case plan.ArtifactKindCommsReport:
			s.handleCommsReport(w, r, runID, stageID, stage, body)
			return
		}
	}

	// Validate payload against standard_v1. For the known string-elision
	// class of schema violations, attempt coercion before returning 400.
	// For all other errors, category-B maps the failure so the runner
	// doesn't retry — the agent's output is bad and re-shipping won't help.
	if err := plan.Validate(body); err != nil {
		coercionOK := false
		reportErr := err // updated to post-coercion error on partial coercion
		var schemaErr *plan.SchemaError
		if errors.As(err, &schemaErr) {
			coercedBytes, coercions, coerceErr := plan.TryCoerce(body, coercionTime(stage))
			if coerceErr == nil && len(coercions) > 0 {
				// Coercion produced a valid plan. Record it before
				// artifact storage so a spike in plan_coerced entries
				// is visible as a prompt-quality signal.
				coercionPayload, _ := json.Marshal(map[string]any{
					"run_id":    runID.String(),
					"stage_id":  stageID.String(),
					"coercions": coercions,
				})
				systemKind := audit.ActorKind("system")
				if _, aerr := s.cfg.AuditRepo.AppendChained(r.Context(), forCurrentAttempt(r.Context(), audit.ChainAppendParams{
					RunID:     runID,
					StageID:   &stageID,
					Timestamp: time.Now().UTC(),
					Category:  "plan_coerced",
					ActorKind: &systemKind,
					Payload:   coercionPayload,
				})); aerr != nil {
					s.writeError(w, r, http.StatusInternalServerError, "internal_error",
						"append coercion audit entry failed", map[string]any{"error": aerr.Error()})
					return
				}
				body = coercedBytes
				coercionOK = true
			} else if coerceErr != nil && len(coercions) > 0 {
				// Partial coercion: some fields were fixed but the plan is
				// still invalid. Report the post-coercion error so the 400
				// names the remaining violation rather than a field that
				// coercion already fixed.
				reportErr = coerceErr
			}
		}
		if !coercionOK {
			// Coercion could not help (non-string type or re-validation
			// still fails): refuse through the shared plan_invalid tail.
			s.refusePlanInvalid(w, r, runID, stageID, reportErr)
			return
		}
	}

	// Ship-path acceptance_surface guard (E72.6 / #3381). The E72.1 rule
	// "acceptance_surface: none is mutually exclusive with a drivable
	// criterion" lives in plan.checkAcceptanceSurfaceNone, which only
	// semanticCheck → plan.Parse reaches — and this handler validates SCHEMA
	// only (plan.Validate, above), while omitAcceptanceStageForSurfaceNone
	// keys SOLELY on DeclaresNoAcceptanceSurface. So without this call a plan
	// declaring none beside a drivable criterion was stored, reached the
	// gate, and approval deleted the run's acceptance stage — the plan
	// dropping the stage that would have verified its own criterion.
	//
	// Unconditional: not gated on plan reviewers or a reviewer backend
	// (runPlanReviews reaches plan.Parse only with agent reviewers AND a
	// backend, and records plan_review_failed, never a 4xx). Deliberately
	// NOT a wholesale switch to plan.Parse: the over-cap gate below decodes
	// with json.Unmarshal so the semanticCheck over_cap ⇒ split_proposal
	// coupling cannot pre-empt the count-derived reject, and that reasoning
	// stands — this and the #5392 decomposition / split_proposal exclusivity
	// guard below are the only semantic rules enforced directly here.
	//
	// Placement: after Validate/coercion (so the post-coercion body is
	// checked) and BEFORE contentHash/GetByHash/ArtifactRepo.Create and every
	// precheck, which is what guarantees a refused plan leaves NO artifact,
	// NO plan_acceptance_precheck entry and NO acceptance_stage_omitted
	// marker, with the acceptance stage row retained. Because it precedes
	// the GetByHash lookup, a byte-identical re-upload of an artifact stored
	// BEFORE this guard existed is refused rather than served from the
	// content-hash cache — the correct outcome for a plan that would delete
	// its own acceptance stage. The refusal shares the #646 schema-retry
	// budget (one bounded re-dispatch with the guard message fed back as the
	// validation_error, then fail-B); both branches' 400 bodies carry the
	// guard message in details.error, which names the offending criterion
	// id. A decode failure on schema-valid bytes is an internal
	// inconsistency and is treated FAIL-CLOSED (refusal), unlike the
	// over-cap gate's documented fail-open.
	if err := plan.CheckAcceptanceSurface(body); err != nil {
		s.refusePlanInvalid(w, r, runID, stageID, err)
		return
	}

	// Ship-path decomposition / split_proposal exclusivity guard (#5392 PP1).
	// A plan carrying BOTH is refused 422 plan_decomposition_with_split_proposal
	// here, so it is never stored. The rule also lives in plan.Parse
	// (semanticCheck), but a parse-only rule never blocked a GATELESS stage:
	// dispatchPlanReviews records plan_review_failed and returns unblocked, and
	// advancePlanStageTerminal settles a RequiresApproval=false stage to
	// succeeded and fires Orchestrator.Advance, so the parent implement
	// dispatched whole (fanoutIfDecomposed skips a split_proposal plan's
	// fan-out). So the guard is UNCONDITIONAL: it does not depend on
	// RequiresApproval, reviewer config or a reviewer backend.
	//
	// Placement mirrors the acceptance_surface guard above: after
	// Validate/coercion and BEFORE contentHash/GetByHash/ArtifactRepo.Create, so
	// a refused plan leaves no artifact, no plan_generated row and no sweep
	// rows, and a byte-identical re-upload of a pre-rule artifact is refused
	// rather than served from the hash cache. This Create is the sole
	// serving-path KindPlan writer (the dev-only fixture seeder is the one
	// exclusion), pinned by TestPlanArtifactCreate_SoleWriterIsGuarded, which is
	// what makes the orchestrator's #5222 fan-out guard a backstop for plans
	// stored before this rule only.
	if err := plan.CheckDecompositionSplitExclusive(body); err != nil {
		s.refusePlanDecompositionSplit(w, r, runID, stageID, body, err)
		return
	}

	contentHash := sha256Hex(body)

	// Idempotency: if this attempt already stored a plan with this content
	// hash, return it without inserting a duplicate row. An earlier attempt's
	// identical plan does not count: it may never have been reviewed, so the new
	// attempt stores its own and has it reviewed. Re-uploads from a retried
	// runner job are common enough that the expected-success case shouldn't fail
	// with a unique-constraint 500.
	attempt := stage.Attempt()
	answerExisting := func(existing *artifact.Artifact) {
		// A byte-identical retry must not read a lost gating round as "no
		// rejection" (ADR-140 (#5047) D8): 503 while this process is closing, 409
		// on the next one. Nothing here re-runs the round.
		if stage.State == run.StageStateRunning && s.planRoundLost(r.Context(), runID, stageID, existing.ID) {
			s.writeReviewRoundInterrupted(w, r, runID, stageID, "plan")
			return
		}
		// Plan-ready comment-back retry hook (#245). The notify
		// path may have run from the trace handler before this
		// plan artifact existed, in which case it skipped silently;
		// fire here too so the comment lands. Audit-log dedup keeps
		// the second call a no-op when the first succeeded.
		s.notifyPlanReadyIfReady(r, runID, stage)
		s.writeJSON(w, r, http.StatusOK, planResponse{
			ID:            existing.ID,
			StageID:       existing.StageID,
			ContentHash:   existing.ContentHash,
			SchemaVersion: deref(existing.SchemaVersion),
			Idempotent:    true,
		})
	}
	if existing, err := s.planOfAttempt(r.Context(), stageID, attempt, contentHash); err == nil {
		answerExisting(existing)
		return
	} else if !errors.Is(err, artifact.ErrNotFound) {
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"check existing plan failed", map[string]any{"error": err.Error()})
		return
	}

	// Plan-gate scope-regression base capture (#1257): a revise pass
	// regenerates the WHOLE plan, so a narrowly-scoped revision constraint
	// can silently drop files the immediately-prior plan scoped. Capture
	// that prior plan as the revision base BEFORE ArtifactRepo.Create —
	// loadApprovedPlanForRun picks the newest plan artifact, which Create is
	// about to become (an after-Create capture would diff the new plan
	// against itself and report no regression). Only a revise ship has a
	// base: guard on a prior plan_revised audit entry (the same durable
	// revise-pass record countRevisePasses enforces the bound against). A
	// non-revise ship leaves regressionBase nil → the gate skips and writes
	// nothing. Best-effort: a count/load error leaves base nil (fail-open).
	var regressionBase *plan.Plan
	if priorRevises, _ := s.countRevisePasses(r.Context(), runID, stageID); priorRevises > 0 {
		regressionBase, _ = s.loadApprovedPlanForRun(r.Context(), runID)
	}

	schemaVersion := "standard_v1"
	created, err := s.cfg.ArtifactRepo.Create(r.Context(), artifact.CreateParams{
		StageID:       stageID,
		Kind:          artifact.KindPlan,
		SchemaVersion: &schemaVersion,
		Content:       json.RawMessage(body),
		ContentHash:   contentHash,

		RefuseStageStates: terminalStageStates,
		Execution:         &attempt,
	})
	var duplicate *artifact.DuplicateError
	if errors.As(err, &duplicate) {
		answerExisting(duplicate.Existing)
		return
	}
	var settled *artifact.StageSettledError
	if errors.As(err, &settled) {
		s.answerTerminalPlanUpload(w, r, stage, contentHash, settled.State)
		return
	}
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"create plan artifact failed", map[string]any{"error": err.Error()})
		return
	}
	// Bind clearance to this upload before a retry or stage settlement can
	// replace the stage. Use the same post-coercion bytes passed to Create.
	submittedStage := *stage
	// From here on every review row names this plan.
	r = r.WithContext(withReviewedPlan(r.Context(), created.ID.String()))

	// The entry is written for a plan that was stored in time, even if the stage
	// is reopened in between: the plan stays on record as the earlier attempt's.
	//
	// Audit. The chained-append holds a row-lock on runs so two
	// concurrent uploads can't fork the chain. Failure here leaves
	// us with an artifact row and no audit entry, which is the
	// auditability inverse of what we want — surface 500 so the
	// runner retries (idempotent at the artifact layer via GetByHash).
	generated := map[string]any{
		"run_id":         runID.String(),
		"stage_id":       stageID.String(),
		"artifact_id":    created.ID.String(),
		"content_hash":   contentHash,
		"schema_version": schemaVersion,
		"size_bytes":     len(body),
	}
	// Plan-review seed (#4436): the commit the plan agent's tree sat at, from
	// the runner's planSeedHeader, lands on this SAME chained row so
	// runPlanReviews can export the review tree there. Recorded only on a
	// first upload whose body verified: the idempotent re-upload returned
	// above and never rewrites it. A malformed value records
	// seed_sha_malformed and never fails the upload.
	recordPlanSeedHeader(generated, r.Header.Get(planSeedHeader))
	auditPayload, _ := json.Marshal(generated)
	systemKind := audit.ActorKind("system")
	if _, err := s.cfg.AuditRepo.AppendChained(r.Context(), audit.ChainAppendParams{
		RunID:     runID,
		StageID:   &stageID,
		Timestamp: time.Now().UTC(),
		Category:  "plan_generated",
		ActorKind: &systemKind,
		Payload:   auditPayload,
	}); err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"append audit entry failed", map[string]any{"error": err.Error()})
		return
	}

	// Plan-gate scope pre-check (#658): evaluate the plan's scope.files
	// against the implement stage's path constraints (forbidden_paths /
	// allowed_paths / max_files_changed) and record an advisory
	// plan_scope_precheck audit entry. Run it before runPlanReviews so the
	// precheck entry precedes any plan_reviewed entries in the audit
	// sequence, and on the request context (cheap, synchronous, no external
	// calls). Advisory + fail-open: never blocks or unwinds the upload.
	// The returned result (nil on fail-open) is threaded into the
	// plan-review prompt's gate-evidence section below (#963).
	precheck := s.runScopePrecheck(r.Context(), runID, stageID, body)

	// Plan-gate surface sweep (#763): evaluate the plan's scope.files
	// against the static surface registry and record an advisory
	// plan_surface_sweep audit entry flagging sibling surfaces a plan
	// must move in lockstep with (an @-mention render peer, or the
	// mandated issue-comment-surfaces doc). Run it alongside the scope
	// pre-check, before runPlanReviews. Advisory + fail-open: never
	// blocks or unwinds the upload. Like the pre-check, the returned
	// result feeds the plan-review prompt's gate-evidence section (#963).
	sweep := s.runSurfaceSweep(r.Context(), runID, stageID, body)

	// Plan-gate test sweep (#942): consult the repository tree via the
	// Contents API for EXISTING *_test.go files adjacent to the plan's
	// scoped .go files — a stem-sibling test the plan omitted, or existing
	// tests in a package where the plan creates a new test file — and
	// record an advisory plan_test_sweep audit entry. Generalizes the
	// surface sweep's static registry to the tests-left-out-of-scope class
	// the runner would otherwise scope_drift-exclude. Advisory + fail-open
	// (including when no GitHub client or installation is wired): never
	// blocks or unwinds the upload. The returned result feeds the
	// plan-review prompt's gate-evidence section like the gates above.
	testSweep := s.watchClearanceTestSweep(r.Context(), start, runID, stageID, body)

	// Plan-gate warnings advisory (#1684): run plan.Warnings() against the
	// uploaded plan — notably the multi-slice decomposition with every
	// sub_plan omitting depends_on (the shape that wedged #1551's first
	// attempt), plus the pre-existing sub-plan runtime-sum and
	// expensive-gate-vs-budget advisories — and record a plan_warnings
	// audit entry ONLY when it fires. Advisory + fail-open like the
	// sibling gates above; the result is not yet threaded into the
	// plan-review prompt's gate-evidence section (out of scope for this
	// slice) — the operator-facing surface is fishhawk_get_plan's
	// plan_warnings field.
	_ = s.runPlanWarnings(r.Context(), runID, stageID, body)

	// Plan-gate cross-run scope overlap (E83.60 / #4118): record a
	// plan_scope_overlap row ONLY when this plan's effective scope shares
	// files with another non-terminal run in the repo. Advisory + fail-open;
	// runs before runPlanReviews so the row precedes plan_reviewed.
	_ = s.recordPlanScopeOverlap(r.Context(), runID, stageID)

	// Plan-gate reachability sweep (#2056, E50.4): decode the advisory
	// symbol-reachability sweep result the runner shipped in the
	// reachabilityHeader header (the runner holds the checked-out Go source; the
	// server has no checkout, so the sweep runs runner-side and crosses here) and
	// record a fail-open plan_reachability_sweep audit entry. Absent header (a
	// plan with no split_proposal, or an older runner) records nothing. Advisory
	// + fail-open like the sibling gates above; never blocks or transitions the
	// plan stage. The operator surface is fishhawk_get_plan's reachability field.
	_ = s.runPlanReachability(r.Context(), runID, stageID, r.Header.Get(reachabilityHeader))

	// Plan-gate scope-regression sweep (#1257): on a revise pass, diff the
	// new plan's scoped paths (top-level scope.files UNION every
	// decomposition sub-plan's scope.files) against the revision-base plan
	// captured above and record an advisory plan_scope_regression audit
	// entry flagging files the revision DROPPED. A 'keep everything else'
	// revision constraint can silently narrow scope (the observed bug
	// class); surfacing the drop lets the operator catch it before
	// approving, and the revise handler refunds the normal revise budget for
	// a regressing pass. Advisory + fail-open; nil on a non-revise ship (no
	// base). Like the gates above, the returned result feeds the plan-review
	// prompt's gate-evidence section.
	regression := s.runScopeRegression(r.Context(), runID, stageID, regressionBase, body)

	// Plan-gate acceptance pre-check (#1533, ADR-049 decision #4): when the
	// run's workflow configures an acceptance stage, evaluate the plan's
	// verification.acceptance_criteria (blocking coverage, source_ref /
	// rationale presence, id integrity) and record an advisory
	// plan_acceptance_precheck audit entry. Stage-conditional: a workflow
	// with no acceptance stage yields no entry and no block. Run it
	// alongside the sibling gates, before runPlanReviews, so the entry
	// precedes any plan_reviewed entries. Advisory + fail-open: never blocks
	// or unwinds the upload. The returned result (nil on fail-open) feeds
	// the plan-review prompt's gate-evidence section like the gates above.
	acceptance := s.runAcceptancePrecheck(r.Context(), runID, stageID, body)

	// Plan-gate undeclared-narrowing REFUSAL (#2516). The sweep above is
	// advisory: it records the drop, but the narrowed plan still walks to the
	// gate, spending a reviewer pass and an operator revise pass on a plan
	// whose only remedy is another revise that can drop again. Refuse it
	// instead — tryScopeRetry re-opens and re-dispatches the plan stage ONCE
	// with the enumerated carry-forward set, so ZERO reviewer passes and ZERO
	// revise passes are spent. Regressed now keys on the UNDECLARED removals,
	// so a narrowing the plan DECLARED in scope_removals never reaches here.
	//
	// Setting gatingRejected reuses the existing advancement suppression, so
	// the refused stage never walks to awaiting_approval and no plan-ready
	// ping fires; the artifact is already stored and audited, so the operator
	// can inspect the refused plan via fishhawk_get_plan (matching the
	// over-cap reject's documented behaviour). UNLIKE the over-cap reject
	// below, this is NOT terminal: on false (budget spent, or any
	// precondition/transition failure) it falls through UNCHANGED to today's
	// behaviour — the plan proceeds to review with the regression evidence
	// and revise.go's refund gives the operator their pass back.
	gatingRejected := false
	if regression != nil && regression.Regressed {
		gatingRejected = s.tryScopeRetry(r, runID, stageID, regression, regressionBase)
	}

	// Decode the plan ONCE for the three server-authoritative gates below (the
	// generated-surface refusal, the over-cap reject, the applies_to gate).
	// json.Unmarshal, NOT plan.Parse: the body already passed plan.Validate
	// (schema) above, and Parse additionally runs semanticCheck couplings that
	// would pre-empt some of these gates (see the over-cap note below). A
	// decode failure on schema-valid bytes is an internal inconsistency: the
	// advisory gates fail OPEN (skip), the applies_to gate fails CLOSED (nil
	// plan) — each documented at its call site.
	var parsedForCap plan.Plan
	capDecoded := json.Unmarshal(body, &parsedForCap) == nil

	// Plan-gate generated-surface REFUSAL (#3437). The plan_test_sweep advisory
	// above records a canonical source scoped without its generated derivative
	// (a byte-exact site Reference region, an embedded schema/preset mirror),
	// but the plan still walks to the gate, and BOTH plan reviewers reject/flag
	// it every time (#3437) — the deterministic dual-reject class the surface
	// sweep's own refusal (#2516 sibling) exists to close. Refuse it instead:
	// evaluateGeneratedSurfaceGate re-derives the miss from the SAME rule table,
	// INDEPENDENTLY of runTestSweep (which fails open with no GitHub client / no
	// installation / failed listings), and tryGeneratedSurfaceRetry re-opens and
	// re-dispatches the plan stage ONCE with the missing derivatives fed back —
	// ZERO reviewer passes and ZERO operator add_scope_files grants spent. The
	// exemption escape hatch (a surface_sweep_exemptions entry naming the
	// generator as pattern and the derivative as sibling) is subtracted inside
	// the evaluator for an edit that provably leaves the derivative byte-identical.
	//
	// Fail-open legs, all falling through UNCHANGED to today's advisory review:
	// undecodable body (capDecoded false), nil Orchestrator/AuditRepo, budget
	// exhausted. Skipped when the scope refusal already re-opened the stage
	// (#2516): a stage is failed once. On false it falls through to the over-cap
	// reject below on the same decoded struct.
	if capDecoded && !gatingRejected && !planUploadOvertaken(r.Context(), stageID) {
		if gs := evaluateGeneratedSurfaceGate(&parsedForCap); len(gs) > 0 {
			gatingRejected = s.tryGeneratedSurfaceRetry(r, runID, stageID, gs)
		}
	}

	// The stage may have failed while the checks above ran: a person rejected the
	// plan at the gate, or a host reported the runner as gone. The upload ends
	// here, before a review starts. advancePlanStageTerminal decides the same for
	// a failure that comes later.
	if !gatingRejected && s.refuseUploadToFailedStage(w, r, stage) {
		return
	}

	// Plan-gate over-cap split rejection (E50.3 / #2055): the
	// SERVER-AUTHORITATIVE, count-derived HARD reject — the E50 keystone. When
	// scope.files exceeds the resolved implement-stage max_files_changed cap BY
	// COUNT and the plan carries no split_proposal, reject it here
	// (plan_review_failed + category-B via the same run.FailStage +
	// advanceAfterFailure terminal path the plan-invalid/decomposition reject
	// uses) REGARDLESS of the over_cap hint. overCapSplitRejection is
	// count-derived (it never reads over_cap) and fails OPEN on an unresolved
	// cap exactly like the sibling advisory. Setting gatingRejected reuses the
	// existing advancement-suppression below, so the rejected stage never walks
	// to awaiting_approval and no plan-ready ping fires; the plan artifact is
	// already stored and audited, so the operator can inspect the rejected plan
	// (and the count-derived plan_warnings advisory) via fishhawk_get_plan.
	//
	// The plan is decoded with json.Unmarshal, NOT plan.Parse, on purpose: the
	// body already passed plan.Validate (schema) above, and Parse additionally
	// runs the semanticCheck over_cap ⇒ split_proposal coupling — which would
	// REJECT an over_cap:true monolith before this gate could see it, letting the
	// over_cap:true cell of the flag-independence matrix escape the authoritative
	// count reject. Decoding without semanticCheck keeps this gate flag- AND
	// parse-independent: it fires on the server-derived count alone for over_cap
	// {omitted, false, true} alike. The semanticCheck coupling remains an
	// ADDITIONAL in-artifact defensive layer (surfaced via runPlanReviews'
	// plan.Parse path), NOT this authoritative gate. A json.Unmarshal failure on
	// schema-valid bytes is an internal inconsistency: skip the gate (fail open).
	//
	// Skipped when the scope refusal above already re-opened the stage (#2516):
	// a stage is failed once, and layering the terminal category-B reject onto
	// a stage already re-opened to pending would destroy the recoverable
	// refusal. The refused plan is re-dispatched; its successor is evaluated
	// against this gate when it ships. parsedForCap / capDecoded are the single
	// decode hoisted above the generated-surface gate.
	if capDecoded && !gatingRejected && !planUploadOvertaken(r.Context(), stageID) {
		if reason := s.overCapSplitRejection(r.Context(), runID, &parsedForCap); reason != "" {
			s.emitPreRoundReviewFailed(r.Context(), runID, stageID, "plan_review_failed", planreview.AuthorityGating, "", reason, false)
			cat := run.FailureB
			if _, ferr := run.FailStage(r.Context(), s.cfg.RunRepo, stageID, cat, "plan_review_failed: "+reason); ferr != nil {
				s.cfg.Logger.LogAttrs(r.Context(), slog.LevelWarn,
					"plan upload: transition to failed-B after over-cap split reject failed",
					slog.String("run_id", runID.String()),
					slog.String("stage_id", stageID.String()),
					slog.String("error", ferr.Error()))
			}
			s.advanceAfterFailure(r, runID, stageID)
			gatingRejected = true
		}
	}

	// applies_to `paths` plan gate (E53.3 / #2226, ADR-066 fork 4 as
	// refined by the operator's 2026-07-30 ruling §1) — PHASE TWO of the
	// fail-closed routing control whose phase one runs at run admission
	// (applies_to.go::checkAppliesTo). `paths` has no producer at
	// start_run, so it is evaluated here against the plan's scope.files
	// UNION every sub-plan and split-phase scope: scope.files is BINDING,
	// so a run cleared here is CONFINED to the declaration rather than
	// merely claimed to be, and the union is what stops a decomposition
	// slice escaping it.
	//
	// Routed through the IDENTICAL terminal path as the over-cap reject
	// above — plan_review_failed + FailureB + advanceAfterFailure — so it
	// reuses the existing category and adds none. Skipped when the
	// over-cap reject already failed the stage: a stage is failed once,
	// and a second emitReviewFailed would report a rejection the operator
	// cannot act on until the first is resolved.
	//
	// Unlike the over-cap reject and the four advisory sweeps above, this
	// gate fails CLOSED once a declaration is in hand (an unevaluable
	// predicate or an unconfirmable override refuses); see the posture
	// note on appliesToPlanGateRejection.
	//
	// IT SITS OUTSIDE THE DECODE GUARD ABOVE, AND THAT PLACEMENT IS PART OF
	// THE CONTROL. A json.Unmarshal failure is a documented fail-OPEN for the
	// ADVISORY over-cap gate; nesting this call inside it would silently give
	// a FAIL-CLOSED governance control a fail-open leg that is not among its
	// own enumerated ones (nil RunRepo, run not found, nil/unparseable spec
	// snapshot, workflow absent from the spec). An undecodable body
	// demonstrates NO scope, so the gate is handed a nil plan: zero paths,
	// which it refuses under a `paths` declaration for exactly the reason it
	// refuses an empty scope.files, and which still clears a workflow
	// declaring no `paths` criterion. The PARTIALLY decoded struct is
	// deliberately not reused — a half-populated scope would let a truncated
	// body attest a confinement it never demonstrated.
	if !gatingRejected && !planUploadOvertaken(r.Context(), stageID) {
		gatePlan := &parsedForCap
		if !capDecoded {
			gatePlan = nil
		}
		if reason := s.appliesToPlanGateRejection(r.Context(), runID, gatePlan); reason != "" {
			s.emitPreRoundReviewFailed(r.Context(), runID, stageID, "plan_review_failed", planreview.AuthorityGating, "", reason, false)
			cat := run.FailureB
			if _, ferr := run.FailStage(r.Context(), s.cfg.RunRepo, stageID, cat, "plan_review_failed: "+reason); ferr != nil {
				s.cfg.Logger.LogAttrs(r.Context(), slog.LevelWarn,
					"plan upload: transition to failed-B after applies_to plan-gate reject failed",
					slog.String("run_id", runID.String()),
					slog.String("stage_id", stageID.String()),
					slog.String("error", ferr.Error()))
			}
			s.advanceAfterFailure(r, runID, stageID)
			gatingRejected = true
		}
	}

	// A retry can reopen its own stage. Otherwise compare the attempt without
	// marking the pin superseded: this advisory read must not turn a 201 into
	// a 409. A reopen right after the read is still possible.
	checkClearance := func() {
		ctx := r.Context()
		if planUploadOvertaken(ctx, stageID) {
			return
		}
		if !gatingRejected {
			pinned, _ := stagepin.Execution(ctx, stageID)
			current, err := s.cfg.RunRepo.GetStage(ctx, stageID)
			if err != nil {
				s.cfg.Logger.WarnContext(ctx, "watch clearance: could not read plan stage",
					"run_id", runID, "stage_id", stageID)
			} else if current.Attempt() != pinned {
				return
			}
		}
		s.watchClearancePlan(ctx, start, runID, &submittedStage, created, body)
	}

	// Plan review: invoke configured review agents after the artifact
	// is stored and audited, before advancing the stage. The gate
	// results computed above ride along so the review prompt carries
	// the machine-verified evidence (#963). Returns true when authority
	// is gating and at least one verdict is reject; in that case the
	// stage has been transitioned to failed-B and stage advancement is
	// blocked. Skipped when the over-cap split reject above already failed
	// the stage — the reviewers have nothing to add to a server-rejected plan.
	if !gatingRejected && !planUploadOvertaken(r.Context(), stageID) {
		planOutcome := s.dispatchPlanReviews(r.Context(), runID, stageID, body, precheck, sweep, testSweep, regression, acceptance)
		// A gating round shutdown stopped decides nothing: no advance, no
		// plan-ready comment and no fabricated verdict.
		if planOutcome.interrupted {
			checkClearance()
			s.writeReviewRoundInterrupted(w, r, runID, stageID, "plan")
			return
		}
		gatingRejected = planOutcome.blocked()
	}

	// Plan-stage terminal advancement (#603). With a valid plan artifact
	// now stored, this handler is the authoritative driver of the plan
	// stage's terminal transition: the trace handler leaves plan stages in
	// running until a plan exists. Advance running → awaiting_approval (or
	// → succeeded + orchestrator Advance for a gateless plan stage).
	// Suppressed on gating-reject: runPlanReviews has already failed the
	// stage, so advancing it would be a no-op-or-fault either way.
	//
	// notifyPlanReadyIfReady must run AFTER the advance — its guard
	// requires the stage to be terminal/awaiting_approval. The
	// just-landed artifact is now visible to the notifier even when the
	// runner's trace-then-plan order beat the trace-handler hook to
	// running. Best-effort + dedup'd via the audit log; safe alongside
	// the trace-handler hook.
	if !gatingRejected && !planUploadOvertaken(r.Context(), stageID) {
		settled, ok := s.advancePlanStageTerminal(w, r, runID, stage)
		if !ok {
			return
		}
		stage = settled
		s.notifyPlanReadyIfReady(r, runID, stage)
	}

	checkClearance()
	s.writeJSON(w, r, http.StatusCreated, planResponse{
		ID:            created.ID,
		StageID:       created.StageID,
		ContentHash:   created.ContentHash,
		SchemaVersion: deref(created.SchemaVersion),
		Idempotent:    false,
	})
}

// clarificationSchemaVersion is the schema_version recorded for an ingested
// clarification_request sibling (#1057). It mirrors the canonical
// docs/spec/clarification-request-v1.schema.json filename stem.
const clarificationSchemaVersion = "clarification-request-v1"

// handleClarificationRequest ingests a clarification_request artifact — the
// additive standard_v1 sibling (#1057) — shipped to POST
// /v0/runs/{run_id}/plan. The planner emits it instead of a plan when an
// issue is not yet plannable: a non-derivable fact is missing, or an operator
// policy decision is required. The handler validates the sibling, persists it,
// and parks the plan stage at awaiting_input — a D-category judgment, NOT a
// failure. Operator answers later flow back through the #558 binding-conditions
// channel and re-open the parked stage in the SAME run (slices 4/5).
//
// Persistence is the audit log, not the artifacts table: clarification_request
// is not a closed artifacts.kind, so the full document rides in a
// clarification_requested entry's payload, where the ping renderer (slice 5)
// and the resume prompt (slice 4) read it back.
//
// Failure modes mirror handleShipPlan so the runner maps them to the right
// category:
//   - sibling invalid (bad shape / duplicate question id) → 400, stage fail-B
//   - audit / transition storage failure                  → 500 (runner retries)
//
// stage is the pre-fetched stage row (handleShipPlan confirmed it belongs to
// the run); body is the verified, size-capped request body.
func (s *Server) handleClarificationRequest(w http.ResponseWriter, r *http.Request, runID, stageID uuid.UUID, stage *run.Stage, body []byte) {
	// Validate the sibling against clarification-request-v1 plus the
	// unique-question-id semantic the schema cannot express. An invalid park
	// is the agent's bad output: fail category-B (re-shipping the same bytes
	// won't help) and walk the run to terminal, exactly as the plan-invalid
	// path does.
	if err := plan.ValidateClarificationRequest(body); err != nil {
		cat := run.FailureB
		reason := "clarification_request_invalid: " + err.Error()
		if _, ferr := run.FailStage(r.Context(), s.cfg.RunRepo, stageID, cat, reason); ferr != nil {
			s.cfg.Logger.LogAttrs(r.Context(), slog.LevelWarn,
				"clarification upload: transition to failed-B after validation error failed",
				slog.String("run_id", runID.String()),
				slog.String("stage_id", stageID.String()),
				slog.String("error", ferr.Error()))
		}
		s.advanceAfterFailure(r, runID, stageID)
		s.writeError(w, r, http.StatusBadRequest, "clarification_request_invalid",
			"clarification_request does not validate against clarification-request-v1",
			map[string]any{"error": err.Error()})
		return
	}

	contentHash := sha256Hex(body)

	// Idempotency: a runner retry after a successful park re-POSTs the same
	// sibling. The stage is already awaiting_input, so acknowledge without a
	// duplicate audit entry or a second transition.
	if stage.State == run.StageStateAwaitingInput {
		s.writeJSON(w, r, http.StatusOK, planResponse{
			StageID:       stageID,
			ContentHash:   contentHash,
			SchemaVersion: clarificationSchemaVersion,
			Idempotent:    true,
		})
		return
	}

	// Persist. The full document rides in a clarification_requested audit
	// entry's payload — queryable by the ping renderer (slice 5) and by the
	// resume prompt (slice 4) that injects the operator's answers. The chained
	// append holds the runs row-lock so concurrent uploads can't fork the hash
	// chain; a failure here surfaces 500 so the runner retries (idempotent via
	// the awaiting_input short-circuit above once the park lands).
	auditPayload, _ := json.Marshal(map[string]any{
		"run_id":                runID.String(),
		"stage_id":              stageID.String(),
		"content_hash":          contentHash,
		"schema_version":        clarificationSchemaVersion,
		"size_bytes":            len(body),
		"clarification_request": json.RawMessage(body),
	})
	systemKind := audit.ActorKind("system")
	entry := audit.ChainAppendParams{
		RunID:     runID,
		StageID:   &stageID,
		Timestamp: time.Now().UTC(),
		Category:  "clarification_requested",
		ActorKind: &systemKind,
		Payload:   auditPayload,
	}

	// Park: running → awaiting_input. A parked judgment (D-category), not a
	// failure — the stage waits for operator answers and then re-opens in the
	// SAME run. On the postgres repository the questions and the park are one
	// transaction, so questions of an overtaken attempt are never recorded next to
	// the current ones. A failure is a 500 so the runner retries; the
	// awaiting_input short-circuit above keeps that retry idempotent.
	if repo, ok := s.cfg.RunRepo.(run.PinnedStageReopener); ok {
		if _, err := repo.ParkAwaitingInputAndAppend(r.Context(), stageID, entry); err != nil {
			s.writeError(w, r, http.StatusInternalServerError, "internal_error",
				"park stage at awaiting_input failed", map[string]any{"error": err.Error()})
			return
		}
	} else {
		if _, err := s.cfg.AuditRepo.AppendChained(r.Context(), entry); err != nil {
			s.writeError(w, r, http.StatusInternalServerError, "internal_error",
				"append clarification audit entry failed", map[string]any{"error": err.Error()})
			return
		}
		if _, err := s.cfg.RunRepo.TransitionStage(r.Context(), stageID, run.StageStateAwaitingInput, nil); err != nil {
			s.writeError(w, r, http.StatusInternalServerError, "internal_error",
				"park stage at awaiting_input failed", map[string]any{"error": err.Error()})
			return
		}
	}

	// Sticky status comment (E20.4 / #330): the plan stage just parked.
	s.notifyStatusUpdate(r.Context(), runID, "plan_handler")

	s.writeJSON(w, r, http.StatusCreated, planResponse{
		StageID:       stageID,
		ContentHash:   contentHash,
		SchemaVersion: clarificationSchemaVersion,
		Idempotent:    false,
	})
}

// consumeRetryBudget performs the in-run plan-retry budget check-and-consume
// ATOMICALLY across the schema-retry and scope-retry paths (#2518). It counts
// the run's existing entries of category and, when below maxEntries, appends a
// fresh chained entry whose payload is built by stamp(attempt) — returning
// granted=true with the 1-based attempt on success, and granted=false (with
// attempt 0) on exhaustion OR any failure.
//
// The read-modify-write is atomic when s.cfg.AuditRepo carries the
// audit.RetryBudgetAppender capability (production postgresRepo, pinned by a
// compile-time assertion): the count runs UNDER a row lock in the same
// transaction as the append, so two ships racing on the same (run, category)
// can no longer both read a below-budget count and both consume the budget.
//
// When the capability is ABSENT (in-memory fakes only), it degrades to a
// non-atomic count-then-append behind a LOUD warning — preserving the old
// window rather than flipping any unrelated test's behaviour. That fallback
// FAILS CLOSED on a budget read error (declines the retry) for the SAME reason
// the atomic path does: an unreadable budget is an unbounded one, and a
// persistent read failure must never grant a retry on every corrective ship.
//
// Semantics are UNIFORM across both paths and both legs: granted=false for ANY
// reason — budget exhausted, atomic check-and-consume failed, or fallback read
// failed — declines the retry and hands control back to the caller's existing
// fall-through. What that fall-through does is the caller's contract: the
// scope path parks with the regression evidence (unchanged); the schema path
// takes the pre-existing fail-B. Callers guard a nil AuditRepo BEFORE calling.
func (s *Server) consumeRetryBudget(ctx context.Context, runID, stageID uuid.UUID, category string, maxEntries int, stamp func(attempt int) (json.RawMessage, error)) (granted bool, attempt int) {
	captured := 0
	wrapped := func(a int) (json.RawMessage, error) {
		captured = a
		return stamp(a)
	}
	systemKind := audit.ActorKind("system")

	if appender, ok := s.cfg.AuditRepo.(audit.RetryBudgetAppender); ok {
		_, err := appender.AppendChainedUnderBudget(ctx, audit.ChainAppendParams{
			RunID:     runID,
			StageID:   &stageID,
			Timestamp: time.Now().UTC(),
			Category:  category,
			ActorKind: &systemKind,
			// Payload is built by the stamp closure inside the primitive.
		}, maxEntries, wrapped)
		if errors.Is(err, audit.ErrRetryBudgetExhausted) {
			s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo, "plan upload: retry budget exhausted",
				slog.String("run_id", runID.String()),
				slog.String("stage_id", stageID.String()),
				slog.String("category", category))
			return false, 0
		}
		if err != nil {
			// Decline on ANY non-exhaustion error (an unreadable/unwritable
			// budget is an unbounded one). Fail closed rather than grant blind.
			s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "plan upload: atomic retry-budget consume failed; declining",
				slog.String("run_id", runID.String()),
				slog.String("stage_id", stageID.String()),
				slog.String("category", category),
				slog.String("error", err.Error()))
			return false, 0
		}
		return true, captured
	}

	// Non-atomic fallback: in-memory fakes only — production wires the postgres
	// repo (pinned by the compile-time RetryBudgetAppender assertion). Loud so
	// a real deployment reaching this is conspicuous.
	s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
		"plan upload: audit repo lacks the atomic retry-budget capability; using the non-atomic count-then-append fallback",
		slog.String("run_id", runID.String()),
		slog.String("category", category))
	entries, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, category)
	if err != nil {
		// Fail closed: an unreadable budget is an unbounded one — declining a
		// legitimate retry is strictly cheaper than granting one on every ship.
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "plan upload: fallback retry-budget read failed; declining",
			slog.String("run_id", runID.String()),
			slog.String("category", category),
			slog.String("error", err.Error()))
		return false, 0
	}
	if len(entries) >= maxEntries {
		return false, 0
	}
	payload, serr := wrapped(len(entries) + 1)
	if serr != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "plan upload: fallback retry-budget stamp failed; declining",
			slog.String("run_id", runID.String()),
			slog.String("category", category),
			slog.String("error", serr.Error()))
		return false, 0
	}
	if _, aerr := s.cfg.AuditRepo.AppendChained(ctx, audit.ChainAppendParams{
		RunID:     runID,
		StageID:   &stageID,
		Timestamp: time.Now().UTC(),
		Category:  category,
		ActorKind: &systemKind,
		Payload:   payload,
	}); aerr != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "plan upload: fallback retry-budget append failed; declining",
			slog.String("run_id", runID.String()),
			slog.String("category", category),
			slog.String("error", aerr.Error()))
		return false, 0
	}
	return true, captured
}

// refusePlanInvalid is the shared plan_invalid refusal tail of handleShipPlan:
// the schema-failure path (post-coercion) and the ship-path acceptance_surface
// guard (E72.6 / #3381) both route here so the two refusals cannot diverge in
// audit, stage state, run advancement, or response shape. reportErr is the
// validation error fed back to the agent and echoed as details.error.
//
// Transient-retry backstop (#646): before failing-B, attempt a bounded in-run
// re-dispatch of the plan stage with the validation error fed back. A
// transient generation slip recovers on the re-attempt; a
// deterministic/structural violation fails the same validation twice and
// exhausts the budget, falling through to the fail-B path below.
func (s *Server) refusePlanInvalid(w http.ResponseWriter, r *http.Request, runID, stageID uuid.UUID, reportErr error) {
	if s.trySchemaRetry(r, runID, stageID, reportErr) {
		// The 400 lets the now-finished runner exit cleanly (exactly
		// as the fail-B path does). retry_scheduled signals to the
		// local operator/driver that a re-attempt was set up rather
		// than a terminal failure — the re-opened plan stage is
		// re-driven automatically on the github_actions path and by a
		// fresh fishhawk_run_stage --stage plan on the local path.
		s.writeError(w, r, http.StatusBadRequest, "plan_invalid",
			"plan does not validate against standard_v1; a bounded in-run retry was scheduled",
			map[string]any{"error": reportErr.Error(), "retry_scheduled": true})
		return
	}

	// The schema-retry budget is exhausted or unavailable. Fail the stage
	// as category-B and walk the run to terminal failed (#527 / #603). The
	// trace handler now leaves a plan stage in running (it no longer
	// advances plan stages without a plan artifact), so FailStage walks
	// running → failed; under a future plan-first reordering it walks from
	// whatever non-terminal state the stage is in. advanceAfterFailure then
	// drives the orchestrator so the run doesn't strand with a failed stage
	// but a pending/running run. Best-effort: a transition / advance error
	// logs but doesn't change the upload response.
	cat := run.FailureB
	reason := "plan_invalid: " + reportErr.Error()
	if _, ferr := run.FailStage(r.Context(), s.cfg.RunRepo, stageID, cat, reason); ferr != nil {
		s.cfg.Logger.LogAttrs(r.Context(), slog.LevelWarn,
			"plan upload: transition to failed-B after validation error failed",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("error", ferr.Error()))
	}
	s.advanceAfterFailure(r, runID, stageID)
	s.writeError(w, r, http.StatusBadRequest, "plan_invalid",
		"plan does not validate against standard_v1",
		map[string]any{"error": reportErr.Error()})
}

// refusePlanDecompositionSplit is handleShipPlan's refusal tail for a plan
// carrying BOTH a decomposition and a split_proposal (#5392 PP1(a)). guardErr
// is plan.CheckDecompositionSplitExclusive's error.
//
// A guardErr that is NOT a *plan.SemanticError is the guard's decode failure,
// which cannot happen on schema-valid bytes; it FAILS CLOSED through
// refusePlanInvalid (400 plan_invalid), exactly like the acceptance_surface
// guard.
//
// For the carries-both SemanticError, in order:
//  1. trySchemaRetry FIRST (#5392 QQ2): the refusal shares the #646 bounded
//     schema-retry budget, so a planner that produced the pairing gets one
//     in-run re-plan with the exclusivity message fed back as the
//     plan_schema_retry validation_error (read back by
//     loadPriorSchemaValidationError).
//  2. Append a chained plan_decomposition_with_split_proposal row {stage_id,
//     sub_plan_count, split_phase_count, channel: plan_upload,
//     retry_scheduled}, retry_scheduled carrying step 1's ACTUAL outcome. An
//     append failure is WARN-logged and the refusal still stands.
//  3. On a granted retry, 422 with retry_scheduled: true. Otherwise fail the
//     stage category-B, advance the run, and 422 without retry_scheduled.
func (s *Server) refusePlanDecompositionSplit(w http.ResponseWriter, r *http.Request, runID, stageID uuid.UUID, body []byte, guardErr error) {
	var semErr *plan.SemanticError
	if !errors.As(guardErr, &semErr) {
		s.refusePlanInvalid(w, r, runID, stageID, guardErr)
		return
	}

	// Best-effort counts for the audit row and the response details. The
	// guard decoded these same bytes successfully, so this decode does too.
	var counts struct {
		Decomposition *struct {
			SubPlans []json.RawMessage `json:"sub_plans"`
		} `json:"decomposition"`
		SplitProposal *struct {
			Phases []json.RawMessage `json:"phases"`
		} `json:"split_proposal"`
	}
	_ = json.Unmarshal(body, &counts)
	subPlans, phases := 0, 0
	if counts.Decomposition != nil {
		subPlans = len(counts.Decomposition.SubPlans)
	}
	if counts.SplitProposal != nil {
		phases = len(counts.SplitProposal.Phases)
	}

	retryScheduled := s.trySchemaRetry(r, runID, stageID, guardErr)
	if planUploadOvertaken(r.Context(), stageID) {
		return
	}

	rowPayload, _ := json.Marshal(map[string]any{
		"stage_id":          stageID.String(),
		"sub_plan_count":    subPlans,
		"split_phase_count": phases,
		"channel":           "plan_upload",
		"retry_scheduled":   retryScheduled,
	})
	systemKind := audit.ActorKind("system")
	entry := audit.ChainAppendParams{
		RunID:     runID,
		StageID:   &stageID,
		Timestamp: time.Now().UTC(),
		Category:  planDecompositionWithSplitProposalCode,
		ActorKind: &systemKind,
		Payload:   rowPayload,
	}
	// A scheduled retry has opened the next attempt itself.
	if !retryScheduled {
		entry = forCurrentAttempt(r.Context(), entry)
	}
	if _, aerr := s.cfg.AuditRepo.AppendChained(r.Context(), entry); aerr != nil {
		s.cfg.Logger.LogAttrs(r.Context(), slog.LevelWarn,
			"plan upload: append plan_decomposition_with_split_proposal entry failed; refusal stands",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("error", aerr.Error()))
	}

	const msg = "plan carries both a decomposition and a split_proposal, which are mutually exclusive (#5392); " +
		"re-plan with exactly one of the two"
	details := map[string]any{
		"stage_id":          stageID.String(),
		"sub_plan_count":    subPlans,
		"split_phase_count": phases,
		"error":             guardErr.Error(),
	}
	if retryScheduled {
		details["retry_scheduled"] = true
		s.writeError(w, r, http.StatusUnprocessableEntity, planDecompositionWithSplitProposalCode,
			msg+"; a bounded in-run re-plan was scheduled", details)
		return
	}

	// Budget exhausted or unavailable: the terminal fail-B path, the same
	// shape refusePlanInvalid takes. Best-effort: a transition error logs but
	// does not change the response.
	if _, ferr := run.FailStage(r.Context(), s.cfg.RunRepo, stageID, run.FailureB,
		planDecompositionWithSplitProposalCode+": "+guardErr.Error()); ferr != nil {
		s.cfg.Logger.LogAttrs(r.Context(), slog.LevelWarn,
			"plan upload: transition to failed-B after decomposition/split_proposal refusal failed",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("error", ferr.Error()))
	}
	s.advanceAfterFailure(r, runID, stageID)
	s.writeError(w, r, http.StatusUnprocessableEntity, planDecompositionWithSplitProposalCode, msg, details)
}

// trySchemaRetry attempts a bounded in-run re-dispatch of a plan stage
// whose uploaded plan failed standard_v1 validation after coercion
// (#646). It returns true when the re-dispatch was set up (caller
// responds 400 with retry_scheduled) and false when the caller should
// fall through to the terminal fail-B path.
//
// Preconditions (any false → return false → fail-B):
//   - Orchestrator and AuditRepo are wired (needed to re-dispatch and to
//     record/count the budget).
//   - countSchemaRetries < maxPlanSchemaRetries (budget remaining).
//
// On a granted retry, in order (reopenPlanStageUnderBudget; steps 1 and 2 are
// one transaction on the postgres repository):
//  1. Append a chained plan_schema_retry audit entry carrying the
//     validation_error (capped), attempt, stage_id, and run_id. This
//     entry is BOTH the budget counter and the feedback source the next
//     plan prompt reads back via loadPriorSchemaValidationError.
//  2. Re-open the stage: FailStage(FailureA) walks it
//     running/dispatched → failed (transient category A, never B), then
//     RunRepo.RetryStage(StageStatePending) walks failed → pending and
//     clears the transient failure metadata — so the FailureA never
//     leaks into the run's terminal state or the upload response.
//  3. Orchestrator.Advance re-dispatches. The plan stage is sequence 0,
//     so Advance picks it up (github_actions fires workflow_dispatch;
//     local skips dispatch but still walks pending → dispatched, leaving
//     the stage re-drivable by a fresh fishhawk_run_stage --stage plan,
//     whose prompt then carries Trigger.PriorSchemaValidationError).
func (s *Server) trySchemaRetry(r *http.Request, runID, stageID uuid.UUID, reportErr error) bool {
	if s.cfg.Orchestrator == nil || s.cfg.AuditRepo == nil {
		return false
	}

	validationErr := reportErr.Error()
	if len(validationErr) > maxSchemaValidationErrorBytes {
		validationErr = validationErr[:maxSchemaValidationErrorBytes] + "...[truncated]"
	}
	// The budget entry is BOTH the counter and the feedback source
	// (loadPriorSchemaValidationError reads validation_error back). The stamp
	// closure builds it with the atomic-consume's truthful attempt number.
	stamp := func(attempt int) (json.RawMessage, error) {
		return json.Marshal(map[string]any{
			"run_id":           runID.String(),
			"stage_id":         stageID.String(),
			"attempt":          attempt,
			"validation_error": validationErr,
		})
	}
	granted, attempt := s.reopenPlanStageUnderBudget(r.Context(), runID, stageID, categoryPlanSchemaRetry, maxPlanSchemaRetries,
		"plan_invalid_transient_retry: "+reportErr.Error(), stamp)
	if !granted {
		// Budget exhausted, or the retry could not be completed. Without a bounded
		// and steerable budget entry the retry is neither — fall through to the
		// terminal fail-B path rather than re-dispatching blind (#2517).
		return false
	}

	s.cfg.Logger.LogAttrs(r.Context(), slog.LevelInfo,
		"plan upload: scheduled in-run schema retry",
		slog.String("run_id", runID.String()),
		slog.String("stage_id", stageID.String()),
		slog.Int("attempt", attempt))
	return true
}

// tryScopeRetry REFUSES a revise pass whose new plan UNDECLAREDLY narrows the
// revision base's scope, attempting a bounded in-run re-dispatch of the plan
// stage (#2516). It is modelled on trySchemaRetry (above) and shares its
// audit-first ordering. It returns true when the refusal took effect (the
// caller suppresses stage advancement, so the narrowed plan never reaches
// awaiting_approval and spends ZERO reviewer passes) and false when the
// caller should fall through to today's behaviour: admit the plan to review
// carrying the regression evidence, with the revise handler refunding the
// operator's pass. Budget exhaustion therefore degrades to the prior
// park-with-evidence, NEVER to a terminal fail — a refusal must not become a
// new way to lose a plan.
//
// Preconditions (any false → return false → fall through):
//   - Orchestrator and AuditRepo are wired (needed to re-dispatch and to
//     record/count the budget).
//   - reopenPlanStageUnderBudget GRANTS the refusal (below-budget count →
//     committed entry and reopened stage). It declines — and this call returns false — on exhaustion OR any
//     failure (an unreadable/unwritable budget is an unbounded one, so it fails
//     CLOSED rather than granting a refusal on every corrective ship).
//
// The check-and-consume is ATOMIC under the production repo (#2518): the count
// runs UNDER a row lock in the same transaction as the append (see
// consumeRetryBudget / audit.AppendChainedUnderBudgetTx), so two ships racing
// on the same (run, category) can no longer both read a below-budget count and
// both record a refusal — the one-shot budget is strictly one-shot. This
// supersedes the earlier audit-first over-consume argument and the unique-index
// note: there is no over-consumption window to bound, and no index over the
// append-only chain (which cannot be de-duplicated without breaking it).
//
// On a granted refusal, in order (reopenPlanStageUnderBudget; steps 1 and 2 are
// one transaction on the postgres repository):
//  1. The chained plan_scope_retry entry carrying run_id, stage_id, attempt,
//     undeclared_removals, and required_scope_files — the base-scoped union MINUS the declared removals,
//     i.e. the exact enumerated set the corrected plan must cover. This entry
//     is BOTH the budget counter and the feedback source loadScopeCarryForward
//     reads back into the re-dispatched plan prompt.
//  2. Re-open the stage: FailStage(FailureA) walks it running/dispatched →
//     failed (transient category A, never B), then RetryStage(pending) walks
//     failed → pending and clears the transient failure metadata.
//  3. Orchestrator.Advance re-dispatches.
//
// The return contract mirrors trySchemaRetry's:
//   - Budget spent, or a step of the transaction failed → false. Nothing
//     changed, so the caller's fall-through parks the stage at
//     awaiting_approval with the evidence. A repository without
//     run.PinnedStageReopener (in-memory fakes) takes the steps one after the
//     other: there a failed FailStage leaves the entry, and a failed RetryStage
//     leaves the entry and a failed-A stage.
//   - The stage is in another attempt → false. The upload was overtaken and
//     does nothing further (planUploadOvertaken).
//   - Advance failure → LOG AND RETURN TRUE. The stage is already re-opened
//     to pending, so returning false would fall through to normal
//     advancement holding a pending stage — the stranded state. The refusal
//     stands; only the auto-dispatch is missing, which on the local runner
//     is the normal case anyway (ADR-024: the operator re-drives with a
//     fresh fishhawk_run_stage --stage plan).
//
// A racer that finds the stage already re-opened belongs to the attempt before
// and is refused as superseded.
func (s *Server) tryScopeRetry(r *http.Request, runID, stageID uuid.UUID, regression *ScopeRegressionPayload, base *plan.Plan) bool {
	if s.cfg.Orchestrator == nil || s.cfg.AuditRepo == nil {
		return false
	}

	// required_scope_files is derived SERVER-SIDE from the revision base
	// minus the declared removals — never asserted by the planner — so the
	// re-dispatched prompt enumerates exactly what the corrected plan must
	// carry forward.
	declared := make(map[string]bool, len(regression.DeclaredRemovals))
	for _, p := range regression.DeclaredRemovals {
		declared[p] = true
	}
	required := []string{}
	for _, p := range scopedPaths(base) {
		if declared[p] {
			continue
		}
		required = append(required, p)
	}

	// The budget entry is BOTH the counter and the feedback source
	// (loadScopeCarryForward reads required_scope_files / undeclared_removals
	// back). The stamp closure builds it with the atomic-consume's truthful
	// attempt number; consumeRetryBudget commits it only when the budget is not
	// yet spent, atomically under the production repo.
	stamp := func(attempt int) (json.RawMessage, error) {
		return json.Marshal(map[string]any{
			"run_id":               runID.String(),
			"stage_id":             stageID.String(),
			"attempt":              attempt,
			"undeclared_removals":  regression.UndeclaredRemovals,
			"required_scope_files": required,
		})
	}
	// Re-open: running/dispatched → failed (transient A) → pending. The
	// recorded reason names the dropped paths and is CAPPED at
	// maxSchemaValidationErrorBytes, exactly as the sibling schema-retry path
	// caps its validation_error: nothing bounds how many paths a revise can
	// drop, and a stage failure reason is surfaced back to agents and
	// operators, so it must never outgrow the prompt-injection cap.
	reason := "plan_scope_regression_retry: undeclared scope narrowing dropped " +
		strings.Join(regression.UndeclaredRemovals, ", ")
	if len(reason) > maxSchemaValidationErrorBytes {
		reason = reason[:maxSchemaValidationErrorBytes] + "...[truncated]"
	}
	granted, attempt := s.reopenPlanStageUnderBudget(r.Context(), runID, stageID, categoryPlanScopeRetry, maxPlanScopeRetries, reason, stamp)
	if !granted {
		// Budget exhausted, or the retry could not be completed: fall through to
		// the prior park-with-evidence (the revise handler refunds the pass). A
		// refusal must never become a new way to lose a plan.
		return false
	}

	s.cfg.Logger.LogAttrs(r.Context(), slog.LevelInfo,
		"plan upload: refused undeclared scope narrowing, scheduled in-run scope retry",
		slog.String("run_id", runID.String()),
		slog.String("stage_id", stageID.String()),
		slog.Int("attempt", attempt),
		slog.Int("undeclared_removals", len(regression.UndeclaredRemovals)),
		slog.Int("required_scope_files", len(required)))
	return true
}

// notifyPlanReadyIfReady wraps the trace handler's notifyPlanReady
// with a "stage is terminal" guard for the plan-upload path (#245).
// The trace handler is reached only after a stage transitions
// terminally, so the trace-side hook can fire unconditionally; the
// plan-upload handler can be reached BEFORE the trace upload (a
// future runner reordering) and shouldn't comment until the stage
// is actually settled.
func (s *Server) notifyPlanReadyIfReady(r *http.Request, runID uuid.UUID, stage *run.Stage) {
	if stage.Type != run.StageTypePlan {
		return
	}
	if !stage.State.IsTerminal() && stage.State != run.StageStateAwaitingApproval {
		return
	}
	s.notifyPlanReady(r.Context(), runID, stage)
}

// advancePlanStageTerminal is THE shared terminal settle for every plan-stage
// artifact sibling that settles to the approval gate — today the plan artifact
// (#603) and the grooming_report (#2837) — driving the plan stage's terminal
// transition once its artifact has landed. The trace handler leaves plan
// stages in running until an artifact exists, so this owns the running →
// awaiting_approval (gated) or running → succeeded (gateless) transition.
//
// It is deliberately named for the plan STAGE's settle, not the plan ARTIFACT:
// a new sibling whose ingest settles to the gate MUST reuse this rather than
// hand-roll a copy. #2837 exists because handleGroomingReport never called it
// and its stage sat in running forever, reproducing exactly the class #2833
// hit when the clarification_request sibling was special-cased by name — the
// clarification_request sibling is the deliberate EXCEPTION, settling instead
// at awaiting_input, owned by handleClarificationRequest.
//
// Idempotent: the state machine treats same-state re-application as a
// no-op (ValidStageTransition returns true when from == to), so a future
// runner reordering where the trace handler already advanced the stage
// (plan-first ordering), or a grooming retry that re-settles an
// already-settled stage, does not double-fault. On the gateless path it fires
// the orchestrator's Advance so the next stage is picked up, mirroring
// advanceStageAfterTrace.
//
// Best-effort: transition / advance / notify errors are WARN-logged and
// never unwind the upload response. Returns the post-transition stage
// (or the pre-transition stage on error) so the caller can pass the
// settled state to notifyPlanReadyIfReady.
//
// The one exception is a stage that failed while the upload was processed: it
// stays failed, the refusal is written to w and ok is false. The caller returns
// without a further answer. See settleStage.
func (s *Server) advancePlanStageTerminal(w http.ResponseWriter, r *http.Request, runID uuid.UUID, stage *run.Stage) (settled *run.Stage, ok bool) {
	terminal := run.StageStateAwaitingApproval
	if !stage.RequiresApproval {
		terminal = run.StageStateSucceeded
	}
	updated, err := s.settleStage(r.Context(), stage.ID, terminal)
	if errors.Is(err, errStageFailed) {
		s.writeUploadToFailedStage(w, r, stage)
		return stage, false
	}
	if err != nil {
		s.cfg.Logger.LogAttrs(r.Context(), slog.LevelWarn,
			"plan upload: transition to terminal failed",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stage.ID.String()),
			slog.String("target", string(terminal)),
			slog.String("error", err.Error()))
		return stage, true
	}

	// Sticky status comment (E20.4 / #330): the plan stage just settled.
	s.notifyStatusUpdate(r.Context(), runID, "plan_handler")

	// Gateless plan stages get no approval submission to drive the next
	// dispatch — fire the orchestrator ourselves so the next stage gets
	// picked up. Best-effort: a failure here logs but doesn't unwind.
	if terminal == run.StageStateSucceeded && s.cfg.Orchestrator != nil {
		if _, err := s.cfg.Orchestrator.Advance(r.Context(), runID); err != nil {
			s.cfg.Logger.LogAttrs(r.Context(), slog.LevelWarn,
				"plan upload: orchestrator advance after gateless plan stage failed",
				slog.String("run_id", runID.String()),
				slog.String("stage_id", stage.ID.String()),
				slog.String("error", err.Error()))
		}
	}
	return updated, true
}

// planResponse is the JSON returned to the runner on plan upload.
// The runner doesn't need the full content back (it just sent it),
// so the response is the minimal acknowledgement.
type planResponse struct {
	ID            uuid.UUID `json:"id"`
	StageID       uuid.UUID `json:"stage_id"`
	ContentHash   string    `json:"content_hash"`
	SchemaVersion string    `json:"schema_version"`
	// Idempotent is true when the upload matched an existing plan
	// for this stage and no new row was inserted.
	Idempotent bool `json:"idempotent"`
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// runPlanReviews resolves the plan stage's review config and dispatches
// the review agents. It does the request-scoped reads (GetRun,
// resolveStageReviewers, plan.Parse, the declared-document and
// review-convention resolution of resolveReviewDocuments, prompt.Build) on the
// caller's context, then branches on authority:
//
//   - gating (reviewers.agent>0 && human==0): runs the review loop
//     SYNCHRONOUSLY. When any verdict is reject it transitions the stage
//     to failed-B and returns true, so the trace handler's
//     dispatched→awaiting_approval advancement is blocked by the
//     terminal state machine. The failed-B edge must land before stage
//     advancement, which is why gating review can't be detached.
//
//   - advisory (reviewers.agent>0 && human>0): dispatches the review
//     loop on a DETACHED context (context.WithoutCancel) in a goroutine
//     tracked by s.bgReviews, and returns false immediately so the
//     upload handler writes its 201 without waiting on the reviewer.
//     The detachment is the #584 fix: the review runs to its own
//     FISHHAWKD_PLAN_REVIEW_TIMEOUT budget instead of dying when the
//     runner's upload client disconnects and cancels r.Context().
//
// Returns true WITHOUT running a reviewer when the documents declared for the
// plan stage cannot be resolved or attributed under gating authority (#2797):
// the stage is failed category-B with a plan_review_document_injection_failed
// reason and a plan_review_failed entry names the cause. Under advisory
// authority the same failure records plan_review_failed and returns false. A
// REQUIRED review convention (E55.3 / #2244) missing at the run's admission
// commit is one such failure: its plan_review_failed reason reads
// "document_injection_failed: review_convention_missing: ...".
//
// Review conventions the plan stage selects for this change (matched against
// the run's admission change plus planGateScopePaths(plan)) render into the
// prompt's supplemental conventions section, and every verdict is clamped to
// their severity caps at ingest (runPlanReviewLoopWithConventions) BEFORE the
// payload, the gating decision or the concern store read it.
//
// Under gating authority it ALSO fails the stage category-B and returns true
// when a persona a FIRED escalation attached cannot run (#3913,
// escalationPersonaGateBlock): the reason reads
// "plan_review_rejected: escalation_persona_unavailable: ..." naming each
// blocked persona, and takes precedence over a reject verdict
// (planReviewGatingFailureReason). Every reviewer still runs first, so the
// round settles at configured_agents.
//
// Returns false (no gating rejection) when:
//   - no reviewer backend is configured (nil ReviewerSet or Default() nil)
//   - RunRepo is nil
//   - the run's workflow spec carries no plan stage with reviewers.agent>0
//   - authority is advisory (review runs detached, never blocks)
//   - all review agents approve (or approve_with_concerns) and no
//     escalation-attached persona was blocked
//
// All per-invocation errors are WARN-logged and skipped so a transient
// reviewer failure doesn't fail the upload response — the plan artifact
// is already durably stored. A round shutdown stopped is not such an error:
// the wrapper reports it as not blocked, while dispatchPlanReviews reports it
// as interrupted for the upload handler that owns the stage edge.
//
// precheck, sweep, testSweep, regression, and acceptance are the plan-gate
// results handleShipPlan's synchronous checks computed (nil when a gate
// failed open or did not run); they are threaded into the plan-review
// prompt's gate-evidence section (#963, #1257, #1533) and never alter
// dispatch, authority, or verdict handling.
func (s *Server) runPlanReviews(ctx context.Context, runID, stageID uuid.UUID, planBody []byte, precheck *ScopePrecheckPayload, sweep *SurfaceSweepPayload, testSweep *TestSweepPayload, regression *ScopeRegressionPayload, acceptance *AcceptancePrecheckPayload) bool {
	return s.dispatchPlanReviews(ctx, runID, stageID, planBody, precheck, sweep, testSweep, regression, acceptance).blocked()
}

// dispatchPlanReviews is runPlanReviews' body, returning the typed outcome the
// caller that owns the stage edge reads (ADR-140 (#5047) D8). A gating round
// shutdown stopped returns interrupted, with no stage transition and no block
// reason, even when an earlier reviewer in the round had already rejected.
func (s *Server) dispatchPlanReviews(ctx context.Context, runID, stageID uuid.UUID, planBody []byte, precheck *ScopePrecheckPayload, sweep *SurfaceSweepPayload, testSweep *TestSweepPayload, regression *ScopeRegressionPayload, acceptance *AcceptancePrecheckPayload) reviewDispatchOutcome {
	// RunRepo is required to resolve the workflow spec; without it we
	// can't tell whether agent review was even requested.
	if s.cfg.RunRepo == nil {
		return reviewDispatchOutcome{}
	}

	runRow, err := s.cfg.RunRepo.GetRun(ctx, runID)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "plan review: get run failed",
			slog.String("run_id", runID.String()),
			slog.String("error", err.Error()),
		)
		if !errors.Is(err, run.ErrNotFound) {
			s.emitPreRoundReviewFailed(ctx, runID, stageID, "plan_review_failed", planreview.AuthorityAdvisory, "", "get run failed: "+err.Error(), false)
		}
		return reviewDispatchOutcome{}
	}

	reviewersCfg := s.resolveStageReviewers(ctx, runRow, spec.StageTypePlan)
	if reviewersCfg == nil || reviewersCfg.AgentCount() == 0 {
		return reviewDispatchOutcome{}
	}

	authority := planreview.ResolveAuthority(*reviewersCfg)

	// No reviewer backend wired but the spec requested agent review
	// (#574 / ADR-027). Emit a plan_review_skipped audit entry so the
	// degradation is auditable rather than silent, then continue: the
	// stage advances to awaiting_approval via the trace path (in
	// advisory mode the human gate remains authoritative). The
	// gating-mode hard block lives at the run-create endpoint
	// (handleCreateRun); the dispatcher-driven path is not guarded
	// there, so the entry is emitted for both authorities here.
	if s.defaultPlanReviewer() == nil {
		if s.cfg.AuditRepo != nil {
			payload, _ := json.Marshal(planreview.ReviewSkippedPayload{
				Reason:           planreview.ReasonReviewerNotConfigured,
				ConfiguredAgents: reviewersCfg.AgentCount(),
				Authority:        authority,
			})
			systemKind := audit.ActorKind("system")
			if _, aerr := s.cfg.AuditRepo.AppendChained(ctx, audit.ChainAppendParams{
				RunID:     runID,
				StageID:   &stageID,
				Timestamp: time.Now().UTC(),
				Category:  "plan_review_skipped",
				ActorKind: &systemKind,
				Payload:   stampReviewedPlan(ctx, "plan_review_skipped", payload),
			}); aerr != nil {
				s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "plan review: append plan_review_skipped audit entry failed",
					slog.String("run_id", runID.String()),
					slog.String("error", aerr.Error()),
				)
			}
		}
		return reviewDispatchOutcome{}
	}

	// Parse plan for the self-review guard (GeneratedBy.Model) and for the
	// plan_review prompt builder. handleShipPlan validated SCHEMA only
	// (plan.Validate) — with ONE exception, the acceptance_surface guard it
	// additionally enforces via plan.CheckAcceptanceSurface (E72.6 / #3381);
	// plan.Parse additionally runs the full semanticCheck, so a schema-valid
	// plan can still fail here — most commonly a decomposition that scopes
	// one file into two slices (checkCrossSliceSharedFiles, #1472).
	// Without surfacing, the stage parks at awaiting_approval, no audit entry
	// is emitted, and reviewStatusFor resolves to 'none' — a silently-hung
	// review. Emit a terminal plan_review_failed entry carrying the validator
	// message (mirroring the plan_review_skipped emission above) so
	// reviewStatusFor maps it to 'failed' and decodeFailedReviews surfaces the
	// re-slice instruction to the operator without log-diving.
	parsedPlan, err := plan.Parse(planBody)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "plan review: parse plan failed",
			slog.String("run_id", runID.String()),
			slog.String("error", err.Error()),
		)
		if s.cfg.AuditRepo != nil {
			payload, _ := json.Marshal(planreview.ReviewFailedPayload{
				Reason:    err.Error(),
				Authority: authority,
				NoRound:   true,
			})
			systemKind := audit.ActorKind("system")
			if _, aerr := s.cfg.AuditRepo.AppendChained(ctx, audit.ChainAppendParams{
				RunID:     runID,
				StageID:   &stageID,
				Timestamp: time.Now().UTC(),
				Category:  "plan_review_failed",
				ActorKind: &systemKind,
				Payload:   stampReviewedPlan(ctx, "plan_review_failed", payload),
			}); aerr != nil {
				s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "plan review: append plan_review_failed audit entry failed",
					slog.String("run_id", runID.String()),
					slog.String("error", aerr.Error()),
				)
			}
		}
		return reviewDispatchOutcome{}
	}

	// Build the plan_review prompt using the same trigger-context
	// machinery as the agent prompt handler. The gate evidence carries
	// the resolved budget the approval gate will enforce (#994) so the
	// reviewer cites the same number checkPlanBudget compares against.
	gateEv := planGateEvidence(precheck, sweep, testSweep, regression, acceptance)
	if bc := s.planBudgetEvidence(ctx, runRow, parsedPlan); bc != nil {
		if gateEv == nil {
			gateEv = &prompt.PlanGateEvidence{}
		}
		gateEv.BudgetCheck = bc
	}
	trig := prompt.Trigger{
		Repo:             runRow.Repo,
		ApprovedPlan:     parsedPlan,
		PlanGateEvidence: gateEv,
	}
	if runRow.TriggerRef != nil {
		if n, ok := parseIssueRef(*runRow.TriggerRef); ok {
			trig.IssueNumber = n
		}
	}
	// Plan-stage refresh (#5219): the review maps the same refreshed snapshot
	// the planner's signed prompt fetch rendered — the live issue for a
	// credentialed run, else the cached snapshot. It is exact when the issue
	// did not change between the two fetches and the review's own fetch
	// succeeded; a difference (a mid-window edit, or a review-side fallback to
	// the cache) is RECORDED as an issue_context_refreshed row with surface
	// plan_review and its refreshed flag, not prevented.
	// Exact parity would need a stored per-stage snapshot (deferred;
	// runs.issue_context stays immutable). Comments map in fillIssueContext
	// branch 1's shape (#622).
	reviewRun := runRow
	if trig.IssueNumber > 0 {
		reviewRun = s.planReviewIssueContext(ctx, runRow, stageID, trig.IssueNumber)
	}
	if reviewRun.IssueContext != nil {
		trig.IssueTitle = reviewRun.IssueContext.Title
		trig.IssueBody = reviewRun.IssueContext.Body
		for _, c := range reviewRun.IssueContext.Comments {
			trig.IssueComments = append(trig.IssueComments, prompt.IssueComment{
				Author:    c.Author,
				Body:      c.Body,
				CreatedAt: c.CreatedAt,
			})
		}
	}

	// Resolve the per-invocation reviewer list (#955) BEFORE building the prompt
	// so the grounding decision (#2486) can key on whether every reviewer in the
	// loop implements the grounding capability. The plan review runs BEFORE the
	// plan-approval gate, so the operator's review_model override is not yet
	// resolved and does not apply here (#1416 condition 3) — the no-override
	// wrapper keeps the plan review byte-identical to today.
	invocations := s.resolveReviewerInvocations(reviewersCfg)

	// Review grounding (#2486): when the whole loop is grounding-capable, export
	// the PLAN SEED (#4436) — the commit the plan agent's working tree sat at,
	// recorded on the stage's newest plan_generated row — as a read-only tree
	// and name that commit in the prompt. It is never the shared checkout's
	// HEAD, which can sit behind the planner's lineage worktree after any
	// unpulled merge. With no resolvable seed, seed.SHA is empty and the export
	// fails closed to the no_ref degrade (no tree, diff-only); the reason rides
	// ctx to plan_review_started.seed_unresolved. groundReview returns an empty
	// treeDir + no-op cleanup on every degrade (kill switch, a reviewer that
	// cannot ground, no working dir, no seed, export failure) and stamps the
	// degrade reason on trig (#4066), so the prompt then renders the matching
	// diff-only clause and the loop runs ungrounded. cleanup ownership is
	// decided at dispatch below (C6): the synchronous gating path defers it in
	// this scope; the detached advisory path hands it into the goroutine so the
	// export survives the detached reviewers' lifetime.
	seed := s.resolvePlanReviewSeed(ctx, runID, stageID)
	ctx = withPlanReviewSeed(ctx, seed)
	treeDir, treeCleanup := s.groundReview(ctx, runRow, seed.SHA, invocations, &trig)

	// Deferred crew delivery (E77.7 / #3741): the OPEN findings/notices
	// addressed to the reviewer, resolved ONCE per round (every reviewer reads
	// the same prompt) under the plan stage's id, so each reviewer and each
	// later round of this stage re-renders them while a later distinct stage
	// does not. Recorded only after the build succeeds.
	crewDeliveries := s.resolveDeliverableCrewMessages(ctx, runID, stageID, run.StageTypeReview)
	trig.CrewMessages = crewDeliveries.Messages

	// Repository documents declared for the PLAN stage under review (#2797),
	// plus the review conventions it selects for this change (E55.3 / #2244):
	// resolved, attributed and rendered through the same seam the /prompt
	// endpoint uses. Convention selection matches the run's admission change
	// (trigger + issue labels) with the plan's scope paths — the SAME admission
	// change the implement-review site uses, so a label- or trigger-only
	// applies_to selects at both. FAILS CLOSED — when the declared set cannot be
	// resolved or attributed, or a REQUIRED convention is missing at the
	// admission commit, no reviewer runs on a document-less prompt: the failure
	// is recorded as plan_review_failed (reason document_injection_failed: …)
	// and, under gating authority, the stage fails category-B because no human
	// gate stands behind the agent verdict. No plan_review_started is emitted.
	docs, err := s.resolveReviewDocuments(ctx, runRow, stageID, spec.StageTypePlan, planGateScopePaths(parsedPlan))
	if err != nil {
		treeCleanup()
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "plan review: document injection failed — no reviewer dispatched",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("error", err.Error()),
		)
		s.emitPreRoundReviewFailed(ctx, runID, stageID, "plan_review_failed", authority, "", reviewDocumentInjectionFailedReason(err), false)
		if authority != planreview.AuthorityGating {
			return reviewDispatchOutcome{}
		}
		cat := run.FailureB
		reason := "plan_review_document_injection_failed: the declared repository documents could not be resolved or attributed for the gating plan review (see the plan_review_failed audit entry)"
		// Detached like the gating-reject transition below: the failed-B edge
		// must land even if the upload client has gone away.
		if _, terr := s.cfg.RunRepo.TransitionStage(context.WithoutCancel(ctx), stageID,
			run.StageStateFailed, &run.StageCompletion{
				FailureCategory: &cat,
				FailureReason:   &reason,
			}); terr != nil {
			s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
				"plan review: transition to failed-B after document injection failure failed",
				slog.String("run_id", runID.String()),
				slog.String("stage_id", stageID.String()),
				slog.String("error", terr.Error()),
			)
		}
		return reviewDispatchOutcome{blockReason: reason}
	}
	injected := docs.Injected
	trig.InjectedDocuments = injected
	trig.ReviewConventions = docs.Conventions
	round := docs.Round

	promptText, err := prompt.Build("plan_review", trig)
	if err != nil {
		treeCleanup()
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "plan review: build prompt failed",
			slog.String("run_id", runID.String()),
			slog.String("error", err.Error()),
		)
		s.emitPreRoundReviewFailed(ctx, runID, stageID, "plan_review_failed", authority, "", "build prompt failed: "+err.Error(), false)
		return reviewDispatchOutcome{}
	}

	// Reviewer personas (ADR-084 / E55.8 / #3753): the personas the reviewed
	// plan stage attaches run as EXTRA invocations of this loop, each on its OWN
	// prompt built from a value copy of trig with its remit appended to a cloned
	// document slice — AFTER the standard prompt above was built, so it is
	// byte-identical to a persona-less round. Grounding was decided over the
	// standard invocations alone, so a persona's capability can never change
	// the standard prompt. A persona whose remit cannot be resolved or
	// attributed is marked degraded here and records persona_remit_unavailable
	// in the loop instead of running.
	//
	// Escalation-attached personas (E55.9 / #3754) join the reviewed stage's
	// static set: the workflow's escalations are matched against the scope
	// union of the plan UNDER REVIEW (no approved plan exists yet), so a plan
	// naming a sensitive path pulls in that path's persona at plan review. An
	// attachment set that cannot be resolved records a counted
	// persona_attachment_unresolvable skip rather than silently running none.
	personaInvs := s.resolveReviewPersonaInvocations(ctx, runRow, stageID, "plan_review", reviewPaths{
		plan:   planGateScopePaths(parsedPlan),
		source: escalationPathSourcePlanScope,
	})
	s.buildPersonaPrompts(ctx, runRow, stageID, "plan_review", trig, injected, treeDir, personaInvs)
	invocations = append(invocations, personaInvs...)

	// Pending-signal (#600): now that a reviewer will actually run
	// (agent>0 AND PlanReviewer wired), emit a plan_review_started audit
	// entry. This is the only MCP-readable proxy that distinguishes a
	// configured-and-running review ('pending') from no review configured
	// ('none'). It is emitted synchronously here, before the dispatch loop
	// below appends the terminal plan_reviewed entries, so started always
	// has a lower audit sequence than reviewed under both gating
	// (synchronous) and advisory (detached) authority. Best-effort:
	// WARN-log and continue on append failure so dispatch is never blocked.
	//
	// configured_agents counts every persona invocation too (#3753): each one
	// produces exactly one terminal entry (verdict, failed or skipped), so the
	// round settles at this count.
	s.emitReviewStarted(ctx, runID, stageID, "plan_review_started", authority, reviewersCfg.AgentCount()+len(personaInvs), personaNames(personaInvs), "", "", "", nil)
	// The stage was reopened before the round started: no reviewer runs on a plan
	// nobody decides on. Any other failure to write the entry does not stop the
	// round.
	if planUploadOvertaken(ctx, stageID) {
		treeCleanup()
		return reviewDispatchOutcome{}
	}
	s.recordCrewMessagesDelivered(ctx, runID, stageID, run.StageTypeReview, "plan_review", crewDeliveries.Sequences)

	// invocations were resolved above (before the prompt build) so the grounding
	// decision could key on the loop's capability set.

	// Detach the reviewer context from the request lifecycle (#584).
	// context.WithoutCancel keeps the parent's values but is NOT
	// cancelled when the parent is — so the review survives the runner's
	// upload client disconnecting (which cancels r.Context()) and the
	// handler returning. The reviewer adapter's own
	// context.WithTimeout(reviewCtx, cfg.Timeout) then becomes the
	// effective per-invocation bound (FISHHAWKD_PLAN_REVIEW_TIMEOUT).
	authorModel := parsedPlan.GeneratedBy.Model
	reviewCtx := context.WithoutCancel(ctx)

	// Per-stage review-budget floor (#1494): the spec's reviewers.review_timeout
	// OVERRIDES the FISHHAWKD_PLAN_REVIEW_TIMEOUT deployment default (carried as
	// s.cfg.ReviewBudget.Floor). Only the Floor rung is overridden; PerKB and Cap
	// stay deployment-level.
	stageBudget := s.cfg.ReviewBudget
	stageBudget.Floor = spec.ResolveReviewTimeout(reviewersCfg, s.cfg.ReviewBudget.Floor)

	// Advisory: dispatch detached so the upload returns promptly. The
	// goroutine closes over only already-resolved values (built prompt,
	// IDs, authority, author model) — never r or request-scoped state.
	//
	// Cleanup ownership (#2486, C6): the DETACHED goroutine owns treeCleanup —
	// deferred INSIDE the goroutine, not in this dispatch scope. A defer here
	// would remove the export as soon as runPlanReviews returns (immediately, on
	// the advisory path) while the detached reviewers still hold it as their
	// working directory. Deferring in the goroutine keeps the export alive for the
	// whole detached review and removes it exactly when the loop returns.
	if authority != planreview.AuthorityGating {
		s.bgReviews.Add(1)
		go func() {
			defer s.bgReviews.Done()
			defer treeCleanup()
			// The outcome is discarded: an advisory round has no stage edge, and
			// one shutdown stopped writes no terminal row, so the next boot owns it.
			// Verdicts and costs stay recordable after the stage is reopened.
			_ = s.runPlanReviewLoopOutcome(stagepin.Without(reviewCtx), runID, stageID, invocations, authority, promptText, authorModel, stageBudget, treeDir, round)
		}()
		return reviewDispatchOutcome{}
	}

	// Gating: run synchronously so the failed-B transition lands before
	// the trace handler advances the stage. Cleanup is owned by THIS scope
	// (deferred) because the loop runs to completion before runPlanReviews
	// returns, so the export is live for every reviewer and removed right after.
	defer treeCleanup()
	gatingLoop := s.runPlanReviewLoopOutcome(reviewCtx, runID, stageID, invocations, authority, promptText, authorModel, stageBudget, treeDir, round)
	// A round shutdown stopped decides nothing, ahead of any reject or persona
	// block it had already gathered (ADR-140 (#5047) D8).
	if gatingLoop.interrupted {
		return reviewDispatchOutcome{interrupted: true}
	}
	// An escalation-attached persona that could not run blocks the gating
	// round (#3913), decided HERE rather than in the loop so rejected keeps
	// its verdict-only meaning.
	if reason := planReviewGatingFailureReason(gatingLoop.rejected, escalationPersonaGateBlock(personaInvs)); reason != "" {
		cat := run.FailureB
		if _, terr := s.cfg.RunRepo.TransitionStage(reviewCtx, stageID,
			run.StageStateFailed, &run.StageCompletion{
				FailureCategory: &cat,
				FailureReason:   &reason,
			}); terr != nil {
			s.cfg.Logger.LogAttrs(reviewCtx, slog.LevelWarn,
				"plan review: transition to failed-B after gating reject or escalation-persona block failed",
				slog.String("run_id", runID.String()),
				slog.String("stage_id", stageID.String()),
				slog.String("error", terr.Error()),
			)
		}
		return reviewDispatchOutcome{blockReason: reason}
	}
	return reviewDispatchOutcome{}
}

// planReviewGatingRejectReason is the plan stage's category-B failure reason
// for a gating reject verdict.
const planReviewGatingRejectReason = "plan_review_rejected: agent review verdict reject under gating authority"

// planReviewGatingFailureReason returns the category-B failure reason a gating
// plan-review round records, or "" when the round does not fail the stage.
// block is escalationPersonaGateBlock's result (#3913); when non-empty it wins
// over a reject verdict, because a fix-up or replan cannot clear it (the
// reject stays visible in the plan_reviewed entries). A reject alone keeps the
// pre-#3913 literal byte-unchanged.
func planReviewGatingFailureReason(rejected bool, block string) string {
	if block != "" {
		return "plan_review_rejected: " + block
	}
	if rejected {
		return planReviewGatingRejectReason
	}
	return ""
}

// planGateEvidence maps the plan-gate result payloads handleShipPlan's
// synchronous checks return into the prompt-side evidence struct (#963).
// The server owns the mapping so the prompt package stays free of a
// policy/server import — the same pattern the trace handler uses to map
// bundle structs into prompt fields. Returns nil when no gate produced
// usable evidence so the plan-review prompt stays byte-identical
// to the pre-#963 output.
func planGateEvidence(precheck *ScopePrecheckPayload, sweep *SurfaceSweepPayload, testSweep *TestSweepPayload, regression *ScopeRegressionPayload, acceptance *AcceptancePrecheckPayload) *prompt.PlanGateEvidence {
	// Initial and redispatched reviews both render empty findings as
	// "checked and clean". A timed-out sweep can only report positive findings.
	if testSweep != nil && testSweep.Incomplete && len(testSweep.Findings) == 0 {
		testSweep = nil
	}
	if precheck == nil && sweep == nil && testSweep == nil && regression == nil && acceptance == nil {
		return nil
	}
	ev := &prompt.PlanGateEvidence{}
	if precheck != nil {
		pc := &prompt.ScopePrecheckEvidence{
			ImplementStageID: precheck.ImplementStageID,
			ScannedFiles:     precheck.ScannedFiles,
			MaxFilesChanged:  precheck.MaxFilesChanged,
		}
		for _, v := range precheck.Violations {
			pc.Violations = append(pc.Violations, prompt.GateViolation{
				Constraint: v.Constraint,
				Detail:     v.Detail,
				Files:      v.Files,
			})
		}
		ev.ScopePrecheck = pc
	}
	if sweep != nil {
		sw := &prompt.SurfaceSweepEvidence{ScannedFiles: sweep.ScannedFiles}
		for _, f := range sweep.Findings {
			sw.Findings = append(sw.Findings, prompt.SurfaceSweepFindingEvidence{
				Pattern:         f.Pattern,
				TriggerPath:     f.TriggerPath,
				MissingSiblings: f.MissingSiblings,
				SubPlanTitle:    f.SubPlanTitle,
				Category:        f.Category,
				// #3620: dropping either of these silently disarms the
				// UNENFORCEABLE CRITERION render — the renderer branches on
				// ForbiddenPattern and prints ForbiddenPath in the exemption
				// key. Pinned by TestPlanGateEvidence_ForbiddenCriterionSeam.
				ForbiddenPath:    f.ForbiddenPath,
				ForbiddenPattern: f.ForbiddenPattern,
				// #5499: dropping this downgrades every asserted
				// UNENFORCEABLE CRITERION line to the FORBIDDEN PATH NAMED
				// advisory. Pinned by TestPlanGateEvidence_ForbiddenCriterionSeam.
				ForbiddenInScope: f.ForbiddenInScope,
			})
		}
		for _, f := range sweep.CrossSliceFindings {
			cf := prompt.CrossSliceCouplingFindingEvidence{Pattern: f.Pattern}
			for _, c := range f.Slices {
				cf.Slices = append(cf.Slices, prompt.CrossSliceClaimEvidence{
					SliceTitle: c.SliceTitle,
					Files:      c.Files,
				})
			}
			sw.CrossSliceFindings = append(sw.CrossSliceFindings, cf)
		}
		// Map the applied surface_sweep_exemptions so the plan-review prompt
		// renders each as a challengeable justification (#1544) — a drop or
		// mis-map here would let a bogus exemption suppress a finding silently.
		for _, e := range sweep.AppliedExemptions {
			sw.AppliedExemptions = append(sw.AppliedExemptions, prompt.SurfaceSweepExemptionEvidence{
				Pattern:      e.Pattern,
				Sibling:      e.Sibling,
				Reason:       e.Reason,
				SubPlanTitle: e.SubPlanTitle,
			})
		}
		ev.SurfaceSweep = sw
	}
	if testSweep != nil {
		ts := &prompt.TestSweepEvidence{
			ScannedFiles: testSweep.ScannedFiles,
			ListedDirs:   testSweep.ListedDirs,
		}
		for _, f := range testSweep.Findings {
			ts.Findings = append(ts.Findings, prompt.TestSweepFindingEvidence{
				Rule:         f.Rule,
				TriggerPath:  f.TriggerPath,
				MissingTests: f.MissingTests,
				OmittedCount: f.OmittedCount,
				SubPlanTitle: f.SubPlanTitle,
				// #3203: the generator is what makes a generated_surface
				// finding actionable — dropping it here would render a
				// finding naming derived files with no command to run.
				Generator: f.Generator,
			})
		}
		ev.TestSweep = ts
	}
	if regression != nil {
		// #5499: only the UNDECLARED drops reach the HIGH-severity block; a
		// declared drop renders as an ACKNOWLEDGED REMOVAL line.
		ev.ScopeRegression = scopeRegressionEvidence(regression)
	}
	if acceptance != nil {
		ap := &prompt.AcceptancePrecheckEvidence{
			AcceptanceStageID:   acceptance.AcceptanceStageID,
			CriteriaCount:       acceptance.CriteriaCount,
			BlockingCount:       acceptance.BlockingCount,
			OutOfScopeCount:     acceptance.OutOfScopeCount,
			AllSkipShortCircuit: acceptance.AllSkipShortCircuit,
			// E72.1 / #3325: the observable-surface facts ride the same
			// payload → evidence mapping so the plan-review prompt renders the
			// acceptance_surface: none headline and the restates-test count.
			AcceptanceSurfaceNone: acceptance.AcceptanceSurfaceNone,
			RestatesTestCount:     acceptance.RestatesTestCount,
		}
		for _, f := range acceptance.Findings {
			ap.Findings = append(ap.Findings, prompt.AcceptanceFindingEvidence{
				Rule:        f.Rule,
				CriterionID: f.CriterionID,
				Detail:      f.Detail,
			})
		}
		ev.AcceptancePrecheck = ap
	}
	return ev
}

// planBudgetEvidence resolves the same implement-stage budget
// checkPlanBudget will enforce at plan approval (#994) — via the shared
// resolvePlanGateBudget — and pairs it with the plan's own prediction
// for the plan-review prompt's Budget check block. Returns nil (block
// omitted) when the spec can't be resolved, the same fail-open posture
// as the gate itself.
func (s *Server) planBudgetEvidence(ctx context.Context, runRow *run.Run, parsedPlan *plan.Plan) *prompt.BudgetCheckEvidence {
	wf, specStage, _, err := resolveSpecStageForRun(runRow, run.StageTypeImplement)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "plan review: resolve spec stage for budget evidence failed",
			slog.String("run_id", runRow.ID.String()),
			slog.String("error", err.Error()),
		)
		return nil
	}
	specBudget := spec.ResolveStageTimeout(wf, specStage, spec.DefaultStageTimeout)
	budget, source := s.resolvePlanGateBudget(ctx, runRow.WorkflowID, specBudget)
	ev := &prompt.BudgetCheckEvidence{
		ResolvedBudgetMinutes: int(budget.Minutes()),
		BudgetSource:          source,
		PredictedMinutes:      parsedPlan.PredictedRuntimeMinutes,
		// Same predicate checkPlanBudget evaluates at the approval gate
		// (#1029): any non-nil decomposition satisfies the over-budget
		// branch, so the rendered verdict must agree by construction.
		Decomposed: parsedPlan.Decomposition != nil,
		// #5392 QQ5: the orchestrator's fanoutIfDecomposed predicate, so an
		// over-budget split plan's verdict line names --override-budget as
		// the only remedy and never suggests adding a decomposition.
		CarriesSplitProposal: parsedPlan.SplitProposal != nil && len(parsedPlan.SplitProposal.Phases) > 0,
	}
	if parsedPlan.Decomposition != nil {
		for _, sp := range parsedPlan.Decomposition.SubPlans {
			ev.SubPlans = append(ev.SubPlans, prompt.BudgetSubPlanEvidence{
				Title:            sp.Title,
				PredictedMinutes: sp.PredictedRuntimeMinutes,
			})
		}
	}
	return ev
}

// emitReviewStarted appends a best-effort *_review_started audit entry at
// review dispatch (#600). Shared by the plan-review and implement-review
// paths. It is called only on the branch where a reviewer will actually
// run (agent>0 AND PlanReviewer wired) — never for the agent==0 ('none')
// or nil-reviewer ('skipped') branches — so a consumer can read the entry
// as proof that a review is pending rather than absent. Mirrors the
// skipped-entry error handling: WARN-log and continue on append failure
// so the dispatch path is never blocked.
//
// It returns the appended entry's audit Sequence and ok=true on a successful
// append (#3593). ok=false — with seq 0 — when AuditRepo is nil or the append
// failed (WARN already logged). The implement-review path threads the returned
// sequence into each verdict's ReviewRoundSequence so the review round is
// RECORDED rather than inferred; the plan_review_started caller discards the
// result unchanged.
//
// personas lists the reviewer personas (#3753) counted in configuredAgents, in
// attachment order; nil when the stage attaches none (payload byte-identical).
//
// The round source and the re-dispatch lineage (#4077), and the operator
// re-run lineage (#4219), are read from ctx (review_round_context.go) rather
// than passed: the implement dispatchers set the source, the boot re-dispatch
// sets the re-dispatch lineage, the re-run verb sets rerun_of, runPlanReviews
// sets the plan seed (#4436, plan rounds only), and an absent value leaves its
// keys omitted.
//
// reviewedHead is the implement round's ADR-117 A1.7 reviewed-head record
// (buildReviewedHead); the plan caller passes nil, so plan_review_started stays
// byte-identical.
func (s *Server) emitReviewStarted(ctx context.Context, runID, stageID uuid.UUID, category string, authority planreview.AuthorityMode, configuredAgents int, personas []string, headSHA, treeSHA, changeID string, reviewedHead *planreview.ReviewedHead) (seq int64, ok bool) {
	if s.cfg.AuditRepo == nil {
		return 0, false
	}
	started := planreview.ReviewStartedPayload{
		ConfiguredAgents: configuredAgents,
		Authority:        authority,
		Personas:         personas,
		// Empty for the plan path (no diff/head_sha; omitempty keeps the
		// payload byte-identical); the implement path passes the bundle's
		// verify_run head_sha as the #797 dedup key.
		HeadSHA: headSHA,
		// The round's reviewed-tree identity (#3655): empty for the plan path;
		// the implement path passes the bundle's authoritative verify_run
		// tree_sha so the success PR ship can detect a stale review round.
		TreeSHA: treeSHA,
		// The round's reviewed-CHANGE identity (#3665) — the change_id the
		// runner stamped on that SAME authoritative verify_run. Empty for the
		// plan path and for a bundle whose authoritative event carries none;
		// the ship-side check treats an empty id as undecidable. This is the
		// value the mismatch comparison uses.
		ChangeID: changeID,
	}
	// The reviewed-head record (ADR-117 A1.7): nil on the plan path, so its
	// key is omitted there.
	started.ReviewedHead = reviewedHead
	// The round source (#4077) is an IMPLEMENT-round fact: only
	// implement_review_started records it, so a plan round stays byte-identical
	// even if a caller's context happened to carry one.
	if category == "implement_review_started" {
		if src, ok := reviewRoundSourceFrom(ctx); ok {
			started.RoundOrigin = src.Origin
			started.RoundBaseSHA = src.BaseSHA
		}
	}
	// The re-dispatch lineage (#4077) is stamped on BOTH plan and implement
	// rounds. Only the server-internal boot re-dispatch sets the marker
	// (withReviewRedispatch), so an ordinary round omits both keys.
	if rd, ok := reviewRedispatchFrom(ctx); ok {
		started.RedispatchOf = rd.Of
		started.RedispatchDepth = rd.Depth
	}
	// The plan seed (#4436) is a PLAN-round fact: the commit the round's review
	// tree targeted, or why none resolved. implement_review_started stays
	// byte-identical.
	if category == "plan_review_started" {
		if ps, ok := planReviewSeedFrom(ctx); ok {
			started.SeedSHA = ps.SHA
			started.SeedUnresolved = ps.Unresolved
		}
	}
	// The operator re-run lineage (#4219) is an IMPLEMENT-round fact: only
	// the re-run verb sets the marker (withReviewRerun), and it re-runs
	// implement rounds only, so every other round omits rerun_of.
	if category == "implement_review_started" {
		if rr, ok := reviewRerunFrom(ctx); ok {
			started.RerunOf = rr.Of
		}
	}
	payload, _ := json.Marshal(started)
	systemKind := audit.ActorKind("system")
	entry, aerr := s.cfg.AuditRepo.AppendChained(ctx, forCurrentAttempt(ctx, audit.ChainAppendParams{
		RunID:     runID,
		StageID:   &stageID,
		Timestamp: time.Now().UTC(),
		Category:  category,
		ActorKind: &systemKind,
		Payload:   stampReviewedPlan(ctx, category, payload),
	}))
	if aerr != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "review: append "+category+" audit entry failed",
			slog.String("run_id", runID.String()),
			slog.String("error", aerr.Error()),
		)
		return 0, false
	}
	if entry == nil {
		return 0, false
	}
	return entry.Sequence, true
}

// emitReviewFailed appends a terminal *_review_failed audit entry when a
// wired reviewer invocation errors or times out (#664). Shared by the
// plan-review (plan.go) and implement-review (trace.go) error branches via
// the passed category ("plan_review_failed" / "implement_review_failed").
// ActorKind=system, WARN-log when the durable write finally fails; the retry
// can hold the caller for the bounded phase-1 schedule while the audit store
// is failing, and never fails the review loop. Observability-only — it records that a reviewer
// failed without altering gating advance/degrade semantics (#574). timeout
// sets the #747 discriminator: true when the reviewer was killed by the
// size-aware per-invocation budget deadline, false for other failures.
//
// Since E72.64 / #4106 the write is durable (appendReviewTerminal): a transient
// audit-store failure is retried, and a write that never lands is replaced by a
// named verdict_write_failed or registered for the detached settle, so the
// round still reaches configured_agents. A failure recorded BEFORE the round's
// *_review_started (no round to settle) uses emitPreRoundReviewFailed instead.
func (s *Server) emitReviewFailed(ctx context.Context, runID, stageID uuid.UUID, category string, authority planreview.AuthorityMode, model, reason string, timeout bool) {
	if s.cfg.AuditRepo == nil {
		return
	}
	if _, aerr := s.appendReviewTerminal(ctx, reviewFailedParams(runID, stageID, category, authority, model, reason, timeout)); aerr != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "review: append "+category+" audit entry failed",
			slog.String("run_id", runID.String()),
			slog.String("error", aerr.Error()),
		)
	}
}

// emitReviewFailedLocked is emitReviewFailed for a caller holding the run's
// reconcileEmitLockFor stripe lock (reconcile synthesis, the boot re-dispatch
// fallback): a single bounded append and probe, then the lost-terminal
// registry, so the lock is never held across a backoff (E72.64 / #4106).
func (s *Server) emitReviewFailedLocked(ctx context.Context, runID, stageID uuid.UUID, category string, authority planreview.AuthorityMode, model, reason string, timeout bool) {
	if s.cfg.AuditRepo == nil {
		return
	}
	if _, aerr := s.appendReviewTerminalSingleWith(ctx, reviewFailedParams(runID, stageID, category, authority, model, reason, timeout), defaultReviewTerminalWriteConfig); aerr != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "review: append "+category+" audit entry failed",
			slog.String("run_id", runID.String()),
			slog.String("error", aerr.Error()),
		)
	}
}

// emitPreRoundReviewFailed records a *_review_failed written BEFORE any
// *_review_started (the plan-gate split / applies_to rejects and the
// document-injection failures): no reviewer round exists for it to settle, so
// it keeps the single best-effort append with a WARN on failure and never
// takes the retry / lost-terminal registry path (E72.64 / #4106) — a
// registered entry would otherwise be attributed to an older round.
func (s *Server) emitPreRoundReviewFailed(ctx context.Context, runID, stageID uuid.UUID, category string, authority planreview.AuthorityMode, model, reason string, timeout bool) {
	if s.cfg.AuditRepo == nil {
		return
	}
	p := reviewFailedParamsWith(runID, stageID, category, planreview.ReviewFailedPayload{
		Reason: reason, ReviewerModel: model, Authority: authority, Timeout: timeout, NoRound: true})
	p.Timestamp = time.Now().UTC()
	p.Payload = stampReviewedPlan(ctx, category, p.Payload)
	if _, aerr := s.cfg.AuditRepo.AppendChained(ctx, forCurrentAttempt(ctx, p)); aerr != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "review: append "+category+" audit entry failed",
			slog.String("run_id", runID.String()),
			slog.String("error", aerr.Error()),
		)
	}
}

// emitInvocationReviewFailed is emitReviewFailed for a reviewer INVOCATION
// failure (the agent_version mismatch and invocation-error branches of the
// plan and implement rounds): the reason gains inv's persona prefix, and a
// persona invocation's payload also names the persona in its structured
// Persona field so a comment surface can render the failed reviewer's role
// (E89.33 / #4669). A standard reviewer's payload is unchanged.
func (s *Server) emitInvocationReviewFailed(ctx context.Context, runID, stageID uuid.UUID, category string, authority planreview.AuthorityMode, model string, inv reviewerInvocation, reason string, timeout bool) {
	if s.cfg.AuditRepo == nil {
		return
	}
	payload := planreview.ReviewFailedPayload{Reason: inv.personaFailureReason(reason), ReviewerModel: model, Authority: authority, Timeout: timeout}
	payload.Persona = inv.personaName()
	if _, aerr := s.appendReviewTerminal(ctx, reviewFailedParamsWith(runID, stageID, category, payload)); aerr != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "review: append "+category+" audit entry failed",
			slog.String("run_id", runID.String()),
			slog.String("error", aerr.Error()),
		)
	}
}

// reviewFailedParams builds a *_review_failed append; the durable writers stamp
// the timestamp themselves.
func reviewFailedParams(runID, stageID uuid.UUID, category string, authority planreview.AuthorityMode, model, reason string, timeout bool) audit.ChainAppendParams {
	return reviewFailedParamsWith(runID, stageID, category, planreview.ReviewFailedPayload{
		Reason:        reason,
		ReviewerModel: model,
		Authority:     authority,
		Timeout:       timeout,
	})
}

// reviewFailedParamsWith builds a *_review_failed append from a complete
// payload.
func reviewFailedParamsWith(runID, stageID uuid.UUID, category string, p planreview.ReviewFailedPayload) audit.ChainAppendParams {
	payload, _ := json.Marshal(p)
	systemKind := audit.ActorKind("system")
	return audit.ChainAppendParams{
		RunID:     runID,
		StageID:   &stageID,
		Category:  category,
		ActorKind: &systemKind,
		Payload:   payload,
	}
}

// emitReviewerUnavailable appends a capability-framed terminal
// *_review_skipped audit entry when a spec-declared reviewer's provider is
// unavailable on this deployment (#1495). It is the runtime degradation point
// for the per-reviewer capability gap: the reviewer never ran because the
// deployment lacks the capability (its FISHHAWKD_ENABLE_* / API-key gate is
// off), NOT because the invocation errored — so this is deliberately distinct
// from emitReviewFailed / *_review_failed. Shared by the plan-review (plan.go)
// and implement-review (trace.go) resolveErr branches via the passed category
// ("plan_review_skipped" / "implement_review_skipped").
//
// The optional flag picks the log surface, honoring the spec's declared
// degradation policy: optional:false (default, the deployment SHOULD have run
// it) logs at ERROR naming the env knob; optional:true logs at INFO as a
// quiet graceful skip. Either way the gate is NOT blocked — *_review_skipped
// counts as a terminal review entry (planreview.Settled), so the N-of-N
// review-settled gate still resolves. ActorKind=system, best-effort,
// WARN-log on append failure, mirroring emitReviewFailed.
//
// persona names the reviewer persona (#3753) whose provider is unavailable,
// stamped on the payload; "" for a standard reviewer (byte-identical).
// escalationAttached (#3913) stamps escalation_attached for a persona a fired
// escalation attached: under gating authority that skip DOES fail the stage,
// at the dispatch site (escalationPersonaGateBlock), whatever optional says.
func (s *Server) emitReviewerUnavailable(ctx context.Context, runID, stageID uuid.UUID, category string, authority planreview.AuthorityMode, provider, persona string, optional, escalationAttached bool, configuredAgents int, resolveErr error) {
	knob := reviewerProviderEnvKnob(provider)
	if optional {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo,
			"review: spec-declared optional reviewer unavailable on this deployment — graceful skip",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("category", category),
			slog.String("provider", provider),
			slog.String("enable_knob", knob),
			slog.String("error", resolveErr.Error()),
		)
	} else {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelError,
			"review: spec-declared reviewer unavailable on this deployment (optional:false) — skipped, enable its capability to run it",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("category", category),
			slog.String("provider", provider),
			slog.String("enable_knob", knob),
			slog.String("error", resolveErr.Error()),
		)
	}
	if s.cfg.AuditRepo == nil {
		return
	}
	payload, _ := json.Marshal(planreview.ReviewSkippedPayload{
		Reason:             planreview.ReasonReviewerUnavailable,
		ConfiguredAgents:   configuredAgents,
		Authority:          authority,
		Provider:           provider,
		Optional:           optional,
		Persona:            persona,
		EscalationAttached: escalationAttached,
	})
	systemKind := audit.ActorKind("system")
	if _, aerr := s.appendReviewTerminal(ctx, audit.ChainAppendParams{
		RunID:     runID,
		StageID:   &stageID,
		Category:  category,
		ActorKind: &systemKind,
		Payload:   payload,
	}); aerr != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "review: append "+category+" audit entry failed",
			slog.String("run_id", runID.String()),
			slog.String("error", aerr.Error()),
		)
	}
}

// versionProber is the optional capability a reviewer adapter implements to
// report its resolved CLI version, consumed by the agent_version compatibility
// guard (#1743). Only the codex reviewer (a `codex` subprocess) implements it;
// the anthropic SDK and claudecode adapters do not, so a type assertion against
// this interface naturally scopes the guard to codex reviewers — an anthropic
// reviewer that declares agent_version is ignored, as intended.
type versionProber interface {
	ProbeVersion(ctx context.Context) string
}

// binaryReporter is the optional capability a reviewer adapter implements to
// report its resolved binary name/path provenance (#1768). Like versionProber
// only the codex reviewer (a `codex` subprocess) implements it — the anthropic
// SDK and claudecode adapters shell out to no binary — so a type assertion
// against this interface naturally scopes the recorded reviewer_binary
// provenance to codex reviewers, leaving it empty for the others.
type binaryReporter interface {
	ReviewerBinaryPath() string
}

// resolveReviewerProvenance resolves a reviewer's CLI version and binary-path
// provenance ONCE per invocation (#1768) by type-asserting the reviewer to the
// optional versionProber / binaryReporter capabilities. Only the codex adapter
// implements them; a non-codex reviewer (anthropic SDK / claudecode) implements
// neither, so both returns are empty and the *_reviewed payload's omitempty
// fields stay absent for those adapters — every pre-#1768 payload byte-identical.
//
// The version is resolved through ProbeVersion, which already degrades to the
// "unknown" sentinel on ANY failure (binary missing, non-zero exit, timeout)
// and never errors — so a probe failure never fails the review. It is resolved
// here, before the agent_version mismatch guard, so the CLI is probed exactly
// once per invocation (the probed version is then passed into
// reviewerAgentVersionMismatch rather than re-probed there).
func (*Server) resolveReviewerProvenance(ctx context.Context, reviewer PlanReviewer) (version, binary string) {
	if prober, ok := reviewer.(versionProber); ok {
		version = prober.ProbeVersion(ctx)
	}
	if reporter, ok := reviewer.(binaryReporter); ok {
		binary = reporter.ReviewerBinaryPath()
	}
	return version, binary
}

// reviewerAgentVersionMismatch reports whether a codex reviewer's already-probed
// CLI version falls OUTSIDE the reviewer's spec-declared agent_version range
// (#1743). It turns the #1741 opaque zero-token failure class (a CLI auto-update
// drifting out of the validated range) into a one-line diagnosis. The CLI is
// probed ONCE per invocation by resolveReviewerProvenance (#1768) and the
// resolved version is passed in as probedVersion — this function no longer
// probes, so the same version stamped on the plan_reviewed payload is the one
// the guard compares.
//
// It returns mismatch=true ONLY in the fail-loud case — the probed version is
// comparable AND out of range — so the caller blocks the review dispatch. Every
// other case leaves mismatch=false (proceed):
//   - no declared range (nothing to enforce);
//   - a reviewer that exposes no version probe (anthropic/claudecode — for a
//     non-probing reviewer resolveReviewerProvenance yields an empty
//     probedVersion, so the empty-version early return scopes the guard to
//     codex reviewers, exactly as the old versionProber type assertion did);
//   - an unprobeable CLI (the #1769 "unknown" sentinel, or a version string
//     with no semver token, which MatchAgentVersionRange reports uncomparable);
//   - a malformed range — it was validated at spec-parse time by
//     ValidAgentVersionRange, so a parse error here is a validator gap, not an
//     operator-facing dispatch fault, and must not block a real review.
//
// The unprobeable case additionally returns degraded=true so the caller can
// emit an observable WARN: a codex reviewer whose CLI version cannot be compared
// silently disables the compatibility guard, so proceeding must not be silent
// (#1743). degraded is mutually exclusive with mismatch — the fail-loud path is
// already loud via mismatch — and the other proceed cases (no range, non-probing
// reviewer, in-range, malformed range) stay quiet.
//
// reason is a human-readable diagnosis naming the provider, probed version, and
// declared range when mismatch OR degraded is true; empty otherwise.
func reviewerAgentVersionMismatch(inv reviewerInvocation, probedVersion string) (mismatch, degraded bool, reason string) {
	if inv.agentVersion == "" {
		return false, false, ""
	}
	// An empty probed version means the reviewer implements no version probe
	// (anthropic/claudecode) — the guard does not apply. Distinct from the
	// "unknown" sentinel, which is a codex CLI that probed but is uncomparable
	// (the degrade case below).
	if probedVersion == "" {
		return false, false, ""
	}
	matched, comparable, err := spec.MatchAgentVersionRange(inv.agentVersion, probedVersion)
	if err != nil {
		return false, false, ""
	}
	if !comparable {
		return false, true, fmt.Sprintf("%s reviewer CLI version %q is not comparable against the declared agent_version range %q — compatibility guard not enforced, proceeding",
			inv.provider, probedVersion, inv.agentVersion)
	}
	if matched {
		return false, false, ""
	}
	return true, false, fmt.Sprintf("%s reviewer CLI version %q is outside the declared agent_version range %q",
		inv.provider, probedVersion, inv.agentVersion)
}

// runPlanReviewLoop runs the per-reviewer plan-review loop shared by the
// synchronous (gating) and detached (advisory) dispatch paths. For each
// resolved invocation it calls its reviewer's Review, logs WARN on
// self-review (reviewer model == authorModel), and appends one
// plan_reviewed audit entry. Returns true when at least one verdict is
// reject. It performs no stage transition — the gating caller owns the
// failed-B transition so the advance-blocking edge stays on the
// synchronous path only.
//
// ctx is the detached review context: per-invocation errors (including a
// reviewer whose provider failed to resolve) are WARN-logged and skipped
// so a transient reviewer failure doesn't strand the loop. A reviewer stopped by
// shutdown is the exception: it ends the loop with no terminal row
// (runPlanReviewLoopOutcome).
//
// It is the no-conventions round of runPlanReviewLoopWithConventions: the zero
// reviewConventionRound still clamps a review-convention-category concern a
// reviewer emits anyway (to low — no convention was rendered to justify it)
// and leaves every standard category untouched.
func (s *Server) runPlanReviewLoop(ctx context.Context, runID, stageID uuid.UUID, invocations []reviewerInvocation, authority planreview.AuthorityMode, promptText, authorModel string, reviewBudget planreview.ReviewBudget, treeDir string) bool {
	return s.runPlanReviewLoopWithConventions(ctx, runID, stageID, invocations, authority, promptText, authorModel, reviewBudget, treeDir, reviewConventionRound{})
}

// runPlanReviewLoopWithConventions is runPlanReviewLoop with the round's
// review-convention state (E55.3 / #2244). Each successful verdict is clamped
// by planreview.ClampConventionSeverities against round.Caps IMMEDIATELY after
// the reviewer returns, then passes applyPersonaConcernControls (E55.10 /
// #3755: marker scrub, a persona's quote verification and severity_cap clamp,
// the reviewer_role stamp) — before the plan_reviewed payload, the gating
// hasRejection decision or persistReviewConcernsAs read it — so a convention's
// severity_cap holds whatever the model emitted: a reject resting only on
// clamped highs is recorded as approve_with_concerns with
// verdict_clamped_from=reject and does not fail a gating stage. The clamp runs
// on a shallow copy, never on the reviewer's own verdict value, and every
// lowered concern is WARN-logged with the run id and its category. Plan review
// has no diff, so round.ModifiedFiles is unused here (no synthesis).
func (s *Server) runPlanReviewLoopWithConventions(ctx context.Context, runID, stageID uuid.UUID, invocations []reviewerInvocation, authority planreview.AuthorityMode, promptText, authorModel string, reviewBudget planreview.ReviewBudget, treeDir string, round reviewConventionRound) bool {
	return s.runPlanReviewLoopOutcome(ctx, runID, stageID, invocations, authority, promptText, authorModel, reviewBudget, treeDir, round).rejected
}

// runPlanReviewLoopOutcome is the loop's body, reporting interruption as well as
// the verdict-only rejected flag (ADR-140 (#5047) D8). A reviewer stopped by
// shutdown returns at once, before the failed-row emit and the post-loop page:
// the round writes no fabricated terminal and the next boot owns it.
func (s *Server) runPlanReviewLoopOutcome(ctx context.Context, runID, stageID uuid.UUID, invocations []reviewerInvocation, authority planreview.AuthorityMode, promptText, authorModel string, reviewBudget planreview.ReviewBudget, treeDir string, round reviewConventionRound) reviewLoopOutcome {
	systemKind := audit.ActorKind("system")
	hasRejection := false
	// pagedRejectAppended tracks whether THIS loop appended a page-class
	// audit entry — a plan_reviewed reject verdict (#1786). It is a strict
	// subset of hasRejection: the agent-version-mismatch fail-loud path also
	// sets hasRejection but emits plan_review_failed, which is NOT a
	// page-class event. Gating the immediate hook on this (not on
	// hasRejection or an unconditional call) keeps a non-page invocation from
	// flushing OLDER unpinged page-class events at an unrelated moment.
	pagedRejectAppended := false
	for i, inv := range invocations {
		// An unresolvable provider is a deployment CAPABILITY gap, not a
		// reviewer error (#1495, reframes #955): the spec-declared provider is
		// unavailable on this deployment. Emit a capability-framed terminal
		// *_review_skipped entry honoring the per-reviewer optional flag (loud
		// for optional:false, quiet for optional:true), continue, hasRejection
		// untouched. *_review_skipped counts as terminal (planreview.Settled),
		// so the review-settled gate still resolves.
		if inv.resolveErr != nil {
			s.emitReviewerUnavailable(ctx, runID, stageID, "plan_review_skipped", authority, inv.provider, inv.personaName(), inv.optional, inv.escalationAttached(), len(invocations), inv.resolveErr)
			continue
		}
		// A reviewer persona whose remit could not be resolved, rendered or
		// attributed never runs on a remit-less prompt (#3753): it records a
		// terminal persona_remit_unavailable skip and the loop continues,
		// hasRejection untouched.
		if inv.persona != nil && inv.persona.promptText == "" {
			s.emitPersonaDegraded(ctx, runID, stageID, "plan_review_skipped", authority, inv, len(invocations))
			continue
		}
		// Each invocation runs on its OWN prompt (a persona's carries its
		// remit), so the size-aware budget is computed per invocation; for a
		// standard reviewer it is the shared prompt's budget, unchanged.
		invPrompt, invTree := inv.promptFor(promptText, treeDir)
		budget := reviewBudget.Budget(len(invPrompt))
		// Resolve the reviewer's CLI version + binary-path provenance ONCE per
		// invocation (#1768). The probed version is reused by the agent-version
		// guard below (so the CLI is probed exactly once, not twice) and both
		// values are stamped onto the plan_reviewed payload. Empty for the
		// non-codex adapters, which implement neither capability.
		reviewerVersion, reviewerBinary := s.resolveReviewerProvenance(ctx, inv.reviewer)
		// Reviewer agent-version compatibility guard (#1743): a codex reviewer
		// that declares an agent_version range is checked against its probed CLI
		// version BEFORE the review is invoked. An out-of-range CLI fails the
		// review dispatch LOUDLY — the #1741 opaque-failure class made
		// one-line-diagnosable — rather than running a reviewer whose drifted CLI
		// may emit an incompatible verdict shape. Set hasRejection so GATING
		// authority blocks stage advancement (a stronger stance than the transient
		// reviewer-error path below, which never blocks — an out-of-range CLI is a
		// deliberate hard fail, the reviewer analog of the executor's pre-spawn
		// category-C exit); the advisory caller ignores the return, leaving the
		// human gate authoritative. Emit a terminal plan_review_failed entry
		// carrying the range+version diagnosis, and skip the reviewer. An
		// unprobeable/"unknown" CLI degrades to proceed (mismatch=false) but is
		// NOT silent: it emits a WARN so an operator can see the compatibility
		// guard was disabled for this reviewer.
		if mismatch, degraded, reason := reviewerAgentVersionMismatch(inv, reviewerVersion); mismatch {
			s.cfg.Logger.LogAttrs(ctx, slog.LevelError,
				"plan review: reviewer CLI version outside declared agent_version range — failing review dispatch",
				slog.String("run_id", runID.String()),
				slog.String("stage_id", stageID.String()),
				slog.Int("reviewer_index", i),
				slog.String("provider", inv.provider),
				slog.String("agent_version_range", inv.agentVersion),
				slog.String("reason", reason),
			)
			s.emitInvocationReviewFailed(ctx, runID, stageID, "plan_review_failed", authority, inv.specModel, inv, reason, false)
			hasRejection = true
			continue
		} else if degraded {
			s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
				"plan review: reviewer CLI version unprobeable — agent_version compatibility guard not enforced, proceeding",
				slog.String("run_id", runID.String()),
				slog.String("stage_id", stageID.String()),
				slog.Int("reviewer_index", i),
				slog.String("provider", inv.provider),
				slog.String("agent_version_range", inv.agentVersion),
				slog.String("reason", reason),
			)
		}
		// Apply the size-aware per-invocation budget (#747) as a context
		// deadline so a large diff gets proportionally more wall-clock. The
		// claudecode adapter honours this incoming deadline instead of capping
		// at its own cfg.Timeout. cancel() is called directly each turn (not a
		// deferred stack) so deadlines don't accumulate across reviewers.
		invocationCtx, cancel := context.WithTimeout(ctx, budget)
		verdict, model, err := s.invokeReview(invocationCtx, inv, invPrompt, invTree)
		timedOut := errors.Is(invocationCtx.Err(), context.DeadlineExceeded)
		cancel()
		if errors.Is(err, errReviewerStoppedForShutdown) {
			s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo, "plan review: reviewer stopped for shutdown; the round is left to the next boot",
				slog.String("run_id", runID.String()),
				slog.String("stage_id", stageID.String()),
				slog.Int("reviewer_index", i),
			)
			return reviewLoopOutcome{rejected: hasRejection, interrupted: true}
		}
		if err != nil {
			s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "plan review: reviewer invocation failed",
				slog.String("run_id", runID.String()),
				slog.String("stage_id", stageID.String()),
				slog.Int("reviewer_index", i),
				slog.Bool("timed_out", timedOut),
				slog.Duration("budget", budget),
				slog.String("error", err.Error()),
			)
			// Emit a terminal plan_review_failed audit entry (#664) so a
			// timed-out / errored reviewer is observable as a definite
			// 'failed' state rather than an ambiguous 'pending'. The timeout
			// discriminator (#747) tells a budget-kill apart from a transport
			// failure. hasRejection is deliberately untouched — gating
			// advance/degrade semantics are unchanged (#574); observability-only.
			s.emitInvocationReviewFailed(ctx, runID, stageID, "plan_review_failed", authority, model, inv, err.Error(), timedOut)
			continue
		}

		// Ingest-time review-convention clamp (E55.3 / #2244). Runs on a
		// shallow copy so the reviewer's own verdict value is never written.
		clamped := *verdict
		verdict = &clamped
		clamp := planreview.ClampConventionSeverities(verdict, round.Caps)
		s.logConventionClamps(ctx, "plan review", runID, stageID, i, clamp)
		// Persona concern ingest (E55.10 / #3755): scrub server-internal
		// markers, verify a persona's quoted passages and clamp to its remit's
		// severity_cap, then stamp every concern's reviewer_role — before the
		// payload, hasRejection and the concern rows read the verdict.
		verdictClampedFrom := mergeVerdictClampedFrom(clamp.VerdictClampedFrom,
			s.applyPersonaConcernControls(ctx, "plan review", runID, stageID, inv, model, verdict))

		// Self-review guard (ADR-027): warn when the review agent's
		// model matches the plan author's model. Warn-only per ADR;
		// the verdict is still recorded.
		if model != "" && model == authorModel {
			s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
				"plan review: self-review detected — reviewer model matches plan author model",
				slog.String("model", model),
				slog.String("run_id", runID.String()),
				slog.String("stage_id", stageID.String()),
			)
		}

		// Append a plan_reviewed audit entry for each invocation.
		payload := planreview.PlanReviewedPayload{
			ReviewerKind:  "agent",
			ReviewerModel: model,
			Authority:     authority,
			Verdict:       verdict.Verdict,
			Concerns:      verdict.Concerns,
			FreeForm:      verdict.FreeForm,
			// Per-invocation token usage on the review surface (#995).
			InputTokens:  verdict.Usage.InputTokens,
			OutputTokens: verdict.Usage.OutputTokens,
			// Resolved reviewer CLI version + binary-path provenance (#1768),
			// probed once above. Empty for non-codex reviewers (omitempty).
			ReviewerVersion: reviewerVersion,
			ReviewerBinary:  reviewerBinary,
			// The reviewer persona (#3753) that produced this verdict; empty
			// for a standard reviewer (omitempty, byte-identical).
			Persona: inv.personaName(),
			// The reviewer's original verdict when the convention clamp
			// (E55.3 / #2244) or a persona ingest control (E55.10 / #3755)
			// downgraded it; empty otherwise (omitempty).
			VerdictClampedFrom: verdictClampedFrom,
		}
		payloadBytes, _ := json.Marshal(payload)
		// Durable terminal write (E72.64 / #4106): retried, then a named
		// verdict_write_failed or the lost-terminal registry.
		entry, aerr := s.appendReviewTerminal(ctx, audit.ChainAppendParams{
			RunID:     runID,
			StageID:   &stageID,
			Category:  "plan_reviewed",
			ActorKind: &systemKind,
			Payload:   payloadBytes,
		})
		if aerr != nil {
			s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "plan review: append audit entry failed",
				slog.String("run_id", runID.String()),
				slog.String("error", aerr.Error()),
			)
		} else if entry != nil {
			// Persist the verdict's concerns with stable IDs (#964) using
			// the sequence the append returned; a failed append (no
			// sequence) skips persistence for this verdict.
			s.persistReviewConcernsAs(ctx, runID, stageID, concern.StageKindPlan, model, inv.reviewerRole(), verdict.FreeForm, entry.Sequence, verdict.Concerns)
		}

		// Capture this reviewer invocation's agent token cost (#681). The
		// usage rode in on the planreview.ReviewVerdict contract; we price
		// and record it here, backend-agnostically.
		s.recordReviewerCost(ctx, runID, stageID, model, verdict.Usage, "plan_review")

		if verdict.Verdict == planreview.VerdictReject {
			hasRejection = true
			pagedRejectAppended = true
		}
	}
	// Fire the page-class ping immediately (#1786) so a plan-review reject
	// pages the operator within the review append flow rather than riding the
	// next transition — but ONLY when this loop actually appended a reject
	// verdict (the page-class event). An all-approve loop, or a fail-loud
	// agent-version-mismatch that emits no page-class entry, must not call the
	// hook: NotifyPageClassForRun evaluates the full audit history, so an
	// unconditional call here would flush an OLDER unpinged page-class event at
	// this unrelated moment. Deduped on the source Sequence, so it never
	// double-posts with notifyStatusUpdate.
	if pagedRejectAppended {
		s.notifyPageClass(ctx, runID, "plan_review")
	}
	return reviewLoopOutcome{rejected: hasRejection}
}

// logConventionClamps WARN-logs every concern the ingest-time review-convention
// clamp lowered (E55.3 / #2244), naming the run, stage, reviewer index,
// category, convention and the severity change, and whether the clamp fired
// because ZERO conventions were rendered for the round. site prefixes the
// message ("plan review" / "implement review").
func (s *Server) logConventionClamps(ctx context.Context, site string, runID, stageID uuid.UUID, reviewerIndex int, res planreview.ClampResult) {
	for _, c := range res.Clamped {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, site+": review-convention concern severity clamped at ingest",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.Int("reviewer_index", reviewerIndex),
			slog.String("category", c.Category),
			slog.String("convention", c.Convention),
			slog.String("from", string(c.From)),
			slog.String("to", string(c.To)),
			slog.Bool("no_conventions_rendered", c.NoConventionsRendered),
		)
	}
	if res.VerdictClampedFrom != "" {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, site+": review verdict downgraded by the review-convention clamp",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.Int("reviewer_index", reviewerIndex),
			slog.String("verdict_clamped_from", string(res.VerdictClampedFrom)),
		)
	}
}

// resolveStageReviewers reads the run's workflow spec and returns the
// ReviewersConfig for the first stage of the given type in the active
// workflow. Returns nil when the spec is absent, unparseable, or the
// workflow has no stage of that type. Shared by the plan-review and
// implement-review paths (ADR-027 impl 1/2 + 2/2).
func (s *Server) resolveStageReviewers(ctx context.Context, runRow *run.Run, stageType spec.StageType) *spec.ReviewersConfig {
	if runRow.WorkflowSpec == nil {
		return nil
	}
	parsed, err := spec.ParseBytes(runRow.WorkflowSpec)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "stage review: parse workflow spec failed",
			slog.String("run_id", runRow.ID.String()),
			slog.String("stage_type", string(stageType)),
			slog.String("error", err.Error()),
		)
		return nil
	}
	wf, ok := parsed.Workflows[runRow.WorkflowID]
	if !ok {
		return nil
	}
	for _, st := range wf.Stages {
		if st.Type == stageType {
			return st.Reviewers
		}
	}
	return nil
}
