package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/concern"
	"github.com/kuhlman-labs/fishhawk/backend/internal/decisionindex"
	"github.com/kuhlman-labs/fishhawk/backend/internal/delegation"
)

// CategoryConcernWaived is the audit-log category for the entry the
// waive handler writes when an operator waives a review concern (E22.X /
// #984). The entry is appended BEFORE the state transition and is the
// durable record of the waive intent: the payload carries the concern's
// stable ID, its prior state, and the REQUIRED operator reason, so a
// waived concern's "why" survives in the chain even if the derived
// concern store is rebuilt. Append failure fails the request — a waive
// mutation can never exist without this record.
const CategoryConcernWaived = "concern_waived"

// CategoryConcernWaiveFailed is the corrective audit-log category the
// waive handler appends (warn-only) when the state transition fails
// AFTER the concern_waived intent entry was durably recorded — e.g. a
// concurrent transition raced the waive. It names the actual state the
// concern was found in, keeping the chain truthful in every
// interleaving: an intent entry without a mutation is always followed by
// this corrective entry.
const CategoryConcernWaiveFailed = "concern_waive_failed"

// waiveConcernRequest is the JSON body of
// POST /v0/concerns/{concern_id}/waive. Reason is REQUIRED: the waive is
// an operator judgment ("this concern does not block") and the rationale
// is recorded on the concern_waived audit entry and as the concern's
// state_reason — a reviewer seeing the waived concern in a later
// re-review prompt reads exactly this text.
type waiveConcernRequest struct {
	Reason string `json:"reason"`
	// Delegated opts the waive into the ADR-040 delegated-action path
	// (#1026): checkDelegation re-evaluates the operator_agent may_waive
	// condition (solo_low) server-side at action time — 403
	// delegation_not_configured / delegation_condition_unmet on refusal,
	// `delegated: "<rule>"` on the concern_waived payload when met.
	// Absent → behavior byte-identical to today.
	Delegated bool `json:"delegated"`
	// Judgement is the human judgement the waive records (ADR-117 D1 phase 2,
	// E94.7 / #4840): one of concern.HumanJudgements. REQUIRED unless Reason
	// opens with a recognised prefix (false_positive:, accepted_tradeoff:,
	// preference:), which then supplies it; an explicit judgement that
	// contradicts the prefix is refused (concernJudgementFromRequest).
	Judgement string `json:"judgement"`
	// TradeoffCost is the stated cost of a tradeoff judgement: required with
	// judgement tradeoff and refused with any other.
	TradeoffCost string `json:"tradeoff_cost"`
}

// waiveFixupObservation is sampled before mutation and only returned on
// success. The observation never participates in a proposal guard or intent.
type waiveFixupObservation struct {
	FixupWarning string     `json:"fixup_warning,omitempty"`
	FixupRefs    []fixupRef `json:"fixup_refs,omitempty"`
}

func (a fixupAdvisory) waiveObservation() waiveFixupObservation {
	return waiveFixupObservation{FixupWarning: a.warning(), FixupRefs: a.refs()}
}

// waiveConcernResponse carries the updated row and any pre-waive warning.
type waiveConcernResponse struct {
	waiveFixupObservation
	ID          uuid.UUID `json:"id"`
	RunID       uuid.UUID `json:"run_id"`
	StageID     uuid.UUID `json:"stage_id"`
	StageKind   string    `json:"stage_kind"`
	Severity    string    `json:"severity"`
	Category    string    `json:"category"`
	Note        string    `json:"note"`
	State       string    `json:"state"`
	StateReason string    `json:"state_reason"`
}

// handleWaiveConcern implements POST /v0/concerns/{concern_id}/waive
// (E22.X / #984): the operator verb that transitions any OPEN concern
// (raised, addressed_pending, reopened) to the terminal waived state
// with a required, audited reason. A waived concern stops appearing in
// the run-status open-concerns block and is rendered in later re-review
// prompts as context that must NOT be re-litigated.
//
// Auth mirrors the fix-up handler exactly: the same write:stages /
// write:fixups scope pair, and the same mcp:run:<uuid> subject-binding
// guard (a run-bound token may waive only its own run's concerns). The
// concern is resolved AFTER the scope check so an unscoped token cannot
// probe concern IDs.
//
// Ordering invariant (the audited-waiver contract): the concern_waived
// audit entry is appended FIRST and append failure fails the request
// (500 audit_append_failed, no mutation) — only then does the state
// transition run. If the transition fails after the append (a concurrent
// transition raced it), a corrective concern_waive_failed entry is
// appended (warn-only) naming the actual state, and the request returns
// 422. A mutation can therefore never exist without a durable audit
// record, in every interleaving.
func (s *Server) handleWaiveConcern(w http.ResponseWriter, r *http.Request) {
	id := IdentityFrom(r.Context())
	if id.IsAnonymous() {
		s.writeError(w, r, http.StatusUnauthorized, "authentication_required",
			"an authenticated token is required", nil)
		return
	}
	if id.TokenID != "" && !hasScope(id, "write:stages") && !hasScope(id, "write:fixups") {
		s.writeError(w, r, http.StatusForbidden, "insufficient_scope",
			"token is missing required scope: write:stages or write:fixups",
			map[string]any{"required_scope": "write:stages or write:fixups"})
		return
	}

	if s.cfg.ConcernRepo == nil || s.cfg.AuditRepo == nil {
		s.writeError(w, r, http.StatusServiceUnavailable, "concern_store_unconfigured",
			"waive endpoint requires concern + audit repositories", nil)
		return
	}

	concernID, err := uuid.Parse(r.PathValue("concern_id"))
	if err != nil {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"concern_id must be a valid UUID",
			map[string]any{"field": "concern_id", "got": r.PathValue("concern_id")})
		return
	}

	var reqBody waiveConcernRequest
	if r.Body != nil {
		if decErr := json.NewDecoder(r.Body).Decode(&reqBody); decErr != nil {
			s.writeError(w, r, http.StatusBadRequest, "validation_failed",
				"request body must be valid JSON {reason}",
				map[string]any{"error": decErr.Error()})
			return
		}
	}
	if strings.TrimSpace(reqBody.Reason) == "" {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"reason is required: the waive rationale is recorded on the concern_waived audit entry and shown to later re-reviews",
			map[string]any{"field": "reason"})
		return
	}
	judgement, tradeoffCost, ok := s.concernJudgementFromRequest(w, r, reqBody.Judgement, reqBody.TradeoffCost, reqBody.Reason)
	if !ok {
		return
	}

	rows, err := s.cfg.ConcernRepo.GetByIDs(r.Context(), []uuid.UUID{concernID})
	if err != nil {
		if errors.Is(err, concern.ErrNotFound) {
			s.writeError(w, r, http.StatusNotFound, "concern_not_found",
				"no concern with that id", nil)
			return
		}
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"get concern failed", map[string]any{"error": err.Error()})
		return
	}
	row := rows[0]

	// Subject-binding guard: an MCP run-bound token may only waive
	// concerns within its own run. Mirrors the fix-up handler.
	if strings.HasPrefix(id.Subject, "mcp:run:") {
		runIDStr := strings.TrimPrefix(id.Subject, "mcp:run:")
		subjectRunID, parseErr := uuid.Parse(runIDStr)
		if parseErr != nil {
			s.writeError(w, r, http.StatusUnauthorized, "authentication_required",
				"mcp token subject is malformed", nil)
			return
		}
		if subjectRunID != row.RunID {
			s.writeError(w, r, http.StatusForbidden, "cross_run_waive",
				"mcp token may only waive concerns within its own run",
				map[string]any{
					"token_run_id":   subjectRunID.String(),
					"concern_run_id": row.RunID.String(),
				})
			return
		}
	}

	// Human-only clearing (E80.3 / #3760, ADR-143 D1 / #5228): a server_check
	// concern refuses an agent token or a delegated request with 403
	// concern_requires_human, and any other request not on a `session`
	// credential with 403 concern_requires_session, BEFORE delegation is
	// evaluated or the intent entry is appended.
	if s.refuseNonHumanServerCheckClear(w, r, row, id.Subject, reqBody.Delegated, clearVerbWaive) {
		return
	}

	// Delegated-action enforcement (ADR-040 / #1026): a delegated:true
	// waive must hold the may_waive condition (solo_low) against CURRENT
	// run state, re-evaluated server-side before the intent entry is
	// appended.
	var delegatedRule string
	if reqBody.Delegated {
		rule, ok := s.checkDelegation(w, r, row.RunID, delegation.ActionWaive)
		if !ok {
			return
		}
		delegatedRule = rule
	}

	// Durable-record-first: append the concern_waived intent entry BEFORE
	// the state mutation. Append failure is request failure — no
	// mutation may occur without the audit record. The ordering itself lives
	// in applyConcernWaive, SHARED with the bulk verb so the two paths cannot
	// drift (E64.77 / #3318).
	subject := id.Subject
	if subject == "" {
		subject = "anonymous"
	}
	// Delegation shadow stamp (E82.1 / #3778): captured on the PRE-decision
	// state (the concern still open), recorded only after the waive landed.
	shadow := s.captureDelegationShadow(r.Context(), row.RunID, delegation.ActionWaive, subject, reqBody.Delegated)
	advisory := s.sampleFixupAdvisory(r.Context(), row.RunID).forConcerns(row)
	updated, err := s.applyConcernWaive(r.Context(), row, reqBody.Reason, subject,
		actorKindForSubject(subject), delegatedRule, false, false, judgement, tradeoffCost)
	if err != nil {
		var appendErr concernWaiveAuditAppendError
		if errors.As(err, &appendErr) {
			s.writeError(w, r, http.StatusInternalServerError, "audit_append_failed",
				"appending the concern_waived audit entry failed; the waive was NOT applied",
				map[string]any{"error": appendErr.Unwrap().Error()})
			return
		}
		var bad concern.InvalidTransitionError
		if errors.As(err, &bad) {
			s.writeError(w, r, http.StatusUnprocessableEntity, "concern_waive_conflict",
				err.Error(),
				map[string]any{"from": string(bad.From), "to": string(bad.To)})
			return
		}
		if errors.Is(err, concern.ErrNotFound) {
			s.writeError(w, r, http.StatusNotFound, "concern_not_found",
				"no concern with that id", nil)
			return
		}
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"waive concern failed", map[string]any{"error": err.Error()})
		return
	}

	stageID := row.StageID
	s.recordDelegationShadow(r.Context(), shadow, &stageID, "waive", CategoryConcernWaived, []uuid.UUID{updated.ID})
	s.writeJSON(w, r, http.StatusOK, waiveConcernResponse{
		waiveFixupObservation: advisory.waiveObservation(),

		ID:          updated.ID,
		RunID:       updated.RunID,
		StageID:     updated.StageID,
		StageKind:   updated.StageKind,
		Severity:    updated.Severity,
		Category:    updated.Category,
		Note:        updated.Note,
		State:       string(updated.State),
		StateReason: updated.StateReason,
	})
}

// concernJudgementFromRequest validates a human concern verb's judgement input
// (ADR-117 D1 phase 2, E94.7 / #4840) through concern.ResolveHumanJudgement,
// the ONE validator the store's HumanDisposition.Validate shares its rules
// with. prefixSource is the waive reason for waive and bulk waive (the FO D1
// reason-prefix rules) and "" for resolve and defer. On a refusal it writes
// 400 validation_failed with the rule's message and details {field, rule,
// allowed}, plus reason_prefix on judgement_conflicts_reason_prefix, and
// returns ok=false. Every verb calls it after its own body checks and BEFORE
// any concern read, delegation check, audit append or work-item filing, so a
// refused judgement leaves no intent row and no orphan issue.
//
// FIRST it refuses a tradeoff_cost over maxOperatorConcernBytes (E94.8 /
// #4841): 400 validation_failed, rule tradeoff_cost_too_long, details {field,
// rule, bytes, max}. The cost is persisted verbatim on the row and in the
// verb's audit payload, so it is refused rather than truncated; exactly
// maxOperatorConcernBytes is accepted. This one helper serves every human
// concern verb, so the cap cannot drift between them.
func (s *Server) concernJudgementFromRequest(w http.ResponseWriter, r *http.Request, judgement, tradeoffCost, prefixSource string) (concern.Judgement, string, bool) {
	if len(tradeoffCost) > maxOperatorConcernBytes {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			fmt.Sprintf("tradeoff_cost is %d bytes; the maximum is %d (it is not truncated)", len(tradeoffCost), maxOperatorConcernBytes),
			map[string]any{"field": "tradeoff_cost", "rule": concern.JudgementRuleTradeoffCostTooLong, "bytes": len(tradeoffCost), "max": maxOperatorConcernBytes})
		return "", "", false
	}
	j, err := concern.ResolveHumanJudgement(judgement, tradeoffCost, prefixSource)
	if err == nil {
		return j, tradeoffCost, true
	}
	je := concern.JudgementError{Field: "judgement", Message: err.Error()}
	errors.As(err, &je)
	details := map[string]any{"field": je.Field, "rule": je.Rule, "allowed": concern.HumanJudgements()}
	if je.Prefix != "" {
		details["reason_prefix"] = je.Prefix
	}
	s.writeError(w, r, http.StatusBadRequest, "validation_failed", je.Message, details)
	return "", "", false
}

// writeConcernWaiveFailedAudit appends the corrective concern_waive_failed
// entry after a transition failure that followed a durably-recorded
// concern_waived intent entry. Best-effort/warn-only: the 4xx/5xx response
// already tells the operator the waive did not land; this entry exists so
// the audit chain never shows an intent without its outcome.
//
// intent is the concern_waived intent entry it corrects. Its sequence is
// stamped as the additive intent_sequence key on EVERY corrective row (E80.28
// / #5229, V2), direct and bulk waives included: the waive-proposal fold reads
// it to keep a proposal live when its confirm's disposition failed. A nil
// intent (no entry returned) omits the key, and the fold falls back to the
// nearest preceding intent for the concern.
func (s *Server) writeConcernWaiveFailedAudit(ctx context.Context, row *concern.Concern, cause error, intent *audit.Entry) {
	actual := string(row.State)
	var bad concern.InvalidTransitionError
	if errors.As(cause, &bad) {
		actual = string(bad.From)
	}
	fields := map[string]any{
		"concern_id":     row.ID.String(),
		"intended_state": string(concern.StateWaived),
		"actual_state":   actual,
		"error":          cause.Error(),
	}
	if intent != nil {
		fields[waiveFailedKeyIntentSequence] = intent.Sequence
	}
	payload, _ := json.Marshal(fields)
	systemKind := audit.ActorSystem
	if _, aerr := s.cfg.AuditRepo.AppendChained(ctx, audit.ChainAppendParams{
		RunID:     row.RunID,
		StageID:   &row.StageID,
		Timestamp: time.Now().UTC(),
		Category:  CategoryConcernWaiveFailed,
		ActorKind: &systemKind,
		Payload:   payload,
	}); aerr != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"waive: append corrective concern_waive_failed entry failed",
			slog.String("run_id", row.RunID.String()),
			slog.String("concern_id", row.ID.String()),
			slog.String("error", aerr.Error()))
	}
}

// concernWaiveAuditAppendError distinguishes the audit-APPEND failure from a
// transition failure in applyConcernWaive's single error return. The two map to
// different operator-facing outcomes — 500 audit_append_failed with NO mutation
// and no corrective entry, versus a 422/404/500 that DID durably record intent
// and therefore also appended the corrective concern_waive_failed entry — so
// collapsing them into one opaque error would make the bulk path unable to
// report the same per-item error_code vocabulary the single path uses.
type concernWaiveAuditAppendError struct{ err error }

func (e concernWaiveAuditAppendError) Error() string { return e.err.Error() }
func (e concernWaiveAuditAppendError) Unwrap() error { return e.err }

// applyConcernWaive is the SHARED durable-record-first waive body behind both
// POST /v0/concerns/{concern_id}/waive and the bulk
// POST /v0/runs/{run_id}/concerns/waive (E64.77 / #3318). Extracting it is what
// makes the ordering invariant impossible to drift between the two verbs:
//
//  1. append the concern_waived intent entry FIRST. On failure return
//     concernWaiveAuditAppendError with NO mutation and NO corrective entry —
//     there is no intent on the chain to correct;
//  2. ApplyHumanDisposition to the terminal waived state. On failure append the
//     corrective concern_waive_failed entry (warn-only) naming the actual state,
//     then return the transition error unwrapped so the caller can map
//     InvalidTransitionError -> 422 and ErrNotFound -> 404.
//
// bulk stamps an ADDITIVE bulk_waive:true marker on the payload so an operator
// reading the chain can tell a batched waive from a single one. The single path
// passes bulk=false. A non-empty row.Provenance is likewise stamped as an
// additive provenance key (E80.3 / #3760); a reviewer concern's provenance is
// empty and adds nothing.
//
// judgement and tradeoffCost are the validated human judgement (E94.7 /
// #4840): the payload carries `judgement`, plus `tradeoff_cost` ONLY when it
// is non-empty, and the transition records them through ApplyHumanDisposition
// with OutcomeWaived, the actor kind and the delegated flag. judgementBulk is
// DISTINCT from bulk (FO ruling D2): bulk is the VERB fact (the bulk_waive
// marker), judgementBulk the COUNT fact (one judgement covered more than one
// concern), so a bulk verb called with one id stamps bulk_waive:true and
// records judgement_bulk false.
func (s *Server) applyConcernWaive(ctx context.Context, row *concern.Concern, reason, subject string, actorKind audit.ActorKind, delegatedRule string, bulk, judgementBulk bool, judgement concern.Judgement, tradeoffCost string) (*concern.Concern, error) {
	return s.applyConcernWaiveLinked(ctx, row, reason, subject, actorKind, delegatedRule, bulk, judgementBulk, judgement, tradeoffCost, nil, nil)
}

// applyConcernWaiveLinked is applyConcernWaive's body with two additions for
// the waive-proposal confirm (E80.28 / #5229, ADR-143 A1):
//
//   - link, when non-nil, stamps proposal_sequence, proposed_by,
//     proposed_by_actor_kind and proposal_head_sha on the concern_waived
//     payload, binding the intent to the proposal it confirms. A nil link adds
//     nothing, so a direct or bulk waive's payload is byte-identical.
//   - guard, when non-nil, appends the intent through
//     audit.GuardedChainAppender, so the guard runs under the run-row lock in
//     the append's own transaction (V1). The repository must carry the
//     capability: without it the call returns errGuardedAppendUnavailable and
//     appends NOTHING (no non-atomic fallback). A guard refusal returns the
//     guard's own error unwrapped, with no intent and therefore no corrective
//     entry and no disposition. A nil guard uses AppendChained exactly as
//     before.
//
// reason is recorded as the payload reason and the concern's state_reason, so
// a caller confirming a proposal passes HUMAN text or a server template, never
// the agent's proposal reason (Y1). The durable-record-first order is shared
// with every other waive.
func (s *Server) applyConcernWaiveLinked(ctx context.Context, row *concern.Concern, reason, subject string, actorKind audit.ActorKind, delegatedRule string, bulk, judgementBulk bool, judgement concern.Judgement, tradeoffCost string, link *waiveProposalLink, guard audit.AppendGuard) (*concern.Concern, error) {
	var ga audit.GuardedChainAppender
	if guard != nil {
		var ok bool
		if ga, ok = s.guardedAppender(); !ok {
			return nil, errGuardedAppendUnavailable
		}
	}
	waivedFields := map[string]any{
		"concern_id":  row.ID.String(),
		"prior_state": string(row.State),
		"reason":      reason,
		"stage_kind":  row.StageKind,
		"severity":    row.Severity,
		"category":    row.Category,
		"judgement":   string(judgement),
	}
	if tradeoffCost != "" {
		waivedFields["tradeoff_cost"] = tradeoffCost
	}
	if delegatedRule != "" {
		waivedFields["delegated"] = delegatedRule
	}
	if bulk {
		waivedFields["bulk_waive"] = true
	}
	// provenance (E80.3 / #3760) only when non-empty: a reviewer concern's
	// payload stays byte-identical, while a HUMAN waive of a server_check
	// concern is recognisable on the chain (the historian, E75, reads it).
	if row.Provenance != "" {
		waivedFields["provenance"] = row.Provenance
	}
	if link != nil {
		waivedFields[waiveProposalKeySequence] = link.ProposalSequence
		waivedFields[waiveProposalKeyProposedBy] = link.ProposedBy
		waivedFields[waiveProposalKeyProposedByKind] = link.ProposedByActorKind
		waivedFields[waiveProposalKeyHeadSHA] = link.ProposalHeadSHA
	}
	payload, _ := json.Marshal(waivedFields)
	params := audit.ChainAppendParams{
		RunID:        row.RunID,
		StageID:      &row.StageID,
		Timestamp:    time.Now().UTC(),
		Category:     CategoryConcernWaived,
		ActorKind:    &actorKind,
		ActorSubject: &subject,
		Payload:      payload,
	}
	var waived *audit.Entry
	var aerr error
	if guard == nil {
		waived, aerr = s.cfg.AuditRepo.AppendChained(ctx, params)
	} else {
		// Remember the guard's own refusal so it is told apart from a store
		// failure: a refusal is returned unwrapped for the caller's errors.As.
		var refusal error
		waived, aerr = ga.AppendChainedGuarded(ctx, params, func(ctx context.Context, read audit.ChainReader) error {
			refusal = guard(ctx, read)
			return refusal
		})
		if aerr != nil && refusal != nil && errors.Is(aerr, refusal) {
			return nil, aerr
		}
	}
	if aerr != nil {
		return nil, concernWaiveAuditAppendError{err: aerr}
	}

	updated, err := s.cfg.ConcernRepo.ApplyHumanDisposition(ctx, row.ID, concern.StateWaived, reason, concern.HumanDisposition{
		Outcome:       concern.OutcomeWaived,
		Judgement:     judgement,
		ActorKind:     string(actorKind),
		Delegated:     delegatedRule != "",
		JudgementBulk: judgementBulk,
		TradeoffCost:  tradeoffCost,
	})
	if err != nil {
		// The intent entry is already durable; keep the chain truthful with a
		// corrective entry naming the actual outcome (warn-only).
		s.writeConcernWaiveFailedAudit(ctx, row, err, waived)
		return nil, err
	}
	// Divergence (E75.5 / #3733): the waiver is durable; the hook is
	// best-effort and can neither fail nor alter it. Here in the shared body,
	// so the bulk verb inherits it — and its per-gate de-duplication asks at
	// most once however many concerns a bulk waive resolves.
	s.noteGateDivergence(ctx, gateDivergenceDecision{
		RunID: row.RunID, StageID: row.StageID, Class: decisionindex.ClassConcernWaive,
		Outcome: "waived", StageKind: row.StageKind, ConcernCategory: row.Category,
		Severity: row.Severity, DecisionSequence: entrySequence(waived),
	})
	return updated, nil
}
