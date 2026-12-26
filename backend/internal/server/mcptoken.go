package server

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/mcptoken"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/signing"
	"github.com/kuhlman-labs/fishhawk/backend/internal/spec"
)

// CategoryMCPTokenIssued is the audit-log category for the new
// per-run MCP bearer token (E19.8 / #348). Payload carries
// {token_id, expires_at, ttl_seconds} so a post-hoc reviewer can
// see when the token was minted and when it lapses — never the
// plaintext.
const CategoryMCPTokenIssued = "mcp_token_issued"

// maxMCPTokenRequestBytes caps the request body so a giant payload
// can't OOM the verifier. The body is signed, so even an empty
// body is fine — the signature over `sha256(empty)` is still
// distinct per-run.
const maxMCPTokenRequestBytes = 4096

// mcpTokenResponse is the wire shape returned by POST /v0/runs/
// {id}/mcp-token. token is the plaintext bearer string — the
// caller stores it and feeds it to the agent's environment as
// FISHHAWK_API_TOKEN. The plaintext is shown exactly once; reads
// of the token row never return it.
type mcpTokenResponse struct {
	Token     string    `json:"token"`
	TokenID   uuid.UUID `json:"token_id"`
	RunID     uuid.UUID `json:"run_id"`
	ExpiresAt time.Time `json:"expires_at"`
}

// CROSS-MODULE WIRE CONTRACT with runner/internal/upload/upload.go.
type mcpTokenBindingRequest struct {
	StageID      string `json:"stage_id"`
	StageAttempt string `json:"stage_attempt"`
	BaseSHA      string `json:"base_sha"`
}

// decodeMCPTokenBinding consumes the signed bytes. A legacy object can
// contain unrelated fields. Once a reporting key appears the object is
// closed. Remove each decoded key as it is used so even an escaped repeat
// becomes an extra field. Missing and null strings stay empty and fail
// UUID parsing or Binding.Valid.
func decodeMCPTokenBinding(body []byte) (*mcptoken.Binding, bool) {
	if len(body) == 0 {
		return nil, true
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	if start, _ := dec.Token(); start != json.Delim('{') {
		return nil, false
	}
	var wire mcpTokenBindingRequest
	remaining := map[string]*string{
		"stage_id":      &wire.StageID,
		"stage_attempt": &wire.StageAttempt,
		"base_sha":      &wire.BaseSHA,
	}
	extra := false
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			return nil, false
		}
		name, _ := key.(string) // object keys are always strings
		var dst any
		if field, ok := remaining[name]; ok {
			dst = field
			delete(remaining, name)
		} else {
			extra = true
			dst = new(json.RawMessage)
		}
		if dec.Decode(dst) != nil {
			return nil, false
		}
	}
	if _, err := dec.Token(); err != nil {
		return nil, false
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, false
	}
	if len(remaining) == 3 {
		return nil, true
	}
	if extra || len(wire.StageID) != 36 {
		return nil, false
	}
	id, err := uuid.Parse(wire.StageID)
	if err != nil {
		return nil, false
	}
	binding := &mcptoken.Binding{StageID: id, StageAttempt: wire.StageAttempt, BaseSHA: strings.ToLower(wire.BaseSHA)}
	return binding, binding.Valid()
}

// handleIssueMCPToken issues ordinary run scopes and optionally binds
// REST reporting to the current implement dispatch and runner-reported base.
//
// Auth: adminWrite on the issuing run and an independent Ed25519
// signature over the request body. A runner signing for an untenanted
// local run needs no operator credentials.
//
// Audit: a `mcp_token_issued` chain entry records the issuance.
// Payload carries the token id + expiry + TTL — never the
// plaintext. A failure to append the audit row is logged but
// does NOT unwind the issuance; the load-bearing protection is
// the TTL, not the audit row.
func (s *Server) handleIssueMCPToken(w http.ResponseWriter, r *http.Request) {
	if s.cfg.MCPTokenRepo == nil || s.cfg.RunRepo == nil || s.cfg.SigningRepo == nil {
		s.writeError(w, r, http.StatusServiceUnavailable, "mcp_token_unconfigured",
			"mcp-token endpoint requires mcp-token, run, and signing repositories", nil)
		return
	}

	runID, err := uuid.Parse(r.PathValue("run_id"))
	if err != nil {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"run_id must be a valid UUID",
			map[string]any{"field": "run_id", "got": r.PathValue("run_id")})
		return
	}

	// Confirm the run exists before verifying the signature. A 404
	// here is much friendlier than a generic 401 when the runner's
	// pointing at the wrong backend.
	runRow, err := s.cfg.RunRepo.GetRun(r.Context(), runID)
	if err != nil {
		if errors.Is(err, run.ErrNotFound) {
			s.writeError(w, r, http.StatusNotFound, "run_not_found",
				"no run with that id", nil)
			return
		}
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"get run failed", map[string]any{"error": err.Error()})
		return
	}

	if runRow == nil || runRow.ID != runID {
		s.writeError(w, r, http.StatusInternalServerError, "internal_error", "invalid run lookup result", nil)
		return
	}

	// The wrapper can fall through on a lookup error or see a different
	// owner. Authorize the exact row used for scope selection and Issue.
	if !s.enforceAccount(w, r, adminWrite, runRow) {
		return
	}

	body, ok := s.verifyMCPTokenSignature(w, r, runID)
	if !ok {
		return
	}
	binding, valid := decodeMCPTokenBinding(body)
	if !valid {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed", "invalid mcp-token request", nil)
		return
	}

	// All grants use one ordered snapshot. Only ordinary scopes may
	// fall back to a pending local stage or survive a failed lookup.
	stages, err := s.cfg.RunRepo.ListStagesForRun(r.Context(), runRow.ID)
	if err != nil {
		if binding != nil {
			s.writeError(w, r, http.StatusServiceUnavailable, "plan_defect_binding_unavailable",
				"cannot load the current stage", nil)
			return
		}
		s.cfg.Logger.WarnContext(r.Context(), "list stages for mcp token scopes failed", "run_id", runID)
		stages = nil
	}
	active := activeOrNextStage(stages)
	if binding != nil {
		binding = matchPlanDefectAttempt(runRow, active, *binding)
		if binding == nil {
			s.writePlanDefectAttemptMismatch(w, r)
			return
		}
	}
	scopes := []string{"mcp:read"}
	if s.resolveAgentSelfRetry(r, runRow, active) {
		scopes = append(scopes, "write:retries")
	}
	// Implement-stage tokens always carry write:scope-amendments
	// (E22.X / #961) — UNCONDITIONALLY, independent of the
	// agent_self_retry conditional above — so the implement agent
	// can file mid-stage scope amendment requests. The scope only
	// admits requesting: the decision endpoint requires write:stages
	// and rejects run-bound tokens outright.
	stageType := resolveExecutingStageType(active)
	if stageType == run.StageTypeImplement {
		scopes = append(scopes, "write:scope-amendments")
		if binding != nil {
			scopes = append(scopes, "write:plan-defects")
		}
	}
	// write:messages (E77.3 / #3737, ADR-081 rule 3) is a POSITIVE allow-list
	// over the two stage types that consult and flag — plan and review — so a
	// future stage type is denied by default. Implement is excluded by
	// ARCHITECTURE.md §6 invariant #8: an implement stage never ingests
	// untrusted text, so it must never hold a channel that returns some (the
	// crew-message READ routes require this scope too). Deploy and acceptance
	// are excluded because neither consults nor flags. Like the amendment
	// grant, it reads the stage row's type — no spec parse.
	if stageTypeMayMessage(stageType) {
		scopes = append(scopes, scopeWriteMessages)
	}

	tok, err := s.cfg.MCPTokenRepo.Issue(r.Context(), mcptoken.IssueParams{
		RunID:     runRow.ID,
		TTL:       mcptoken.DefaultTTL,
		Scopes:    scopes,
		AccountID: runRow.AccountID,
		Binding:   binding,
	})
	if errors.Is(err, mcptoken.ErrAttemptMismatch) {
		s.writePlanDefectAttemptMismatch(w, r)
		return
	}
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"issue mcp token failed", map[string]any{"error": err.Error()})
		return
	}

	// Audit entry. Best-effort — a failure here logs but doesn't
	// unwind the issuance. The plaintext is NEVER in the payload.
	s.writeMCPTokenIssuedAudit(r, runID, tok, scopes)

	s.writeJSON(w, r, http.StatusCreated, mcpTokenResponse{
		Token:     tok.PlainText,
		TokenID:   tok.ID,
		RunID:     tok.RunID,
		ExpiresAt: tok.ExpiresAt,
	})
}

// verifyMCPTokenSignature reads the X-Fishhawk-Signature header,
// hashes the request body, and verifies via the run's stored
// public key. On any failure it writes the appropriate error
// response. On success only the bytes verified here reach the decoder.
func (s *Server) verifyMCPTokenSignature(w http.ResponseWriter, r *http.Request, runID uuid.UUID) ([]byte, bool) {
	sigHeader := r.Header.Get("X-Fishhawk-Signature")
	if sigHeader == "" {
		s.writeError(w, r, http.StatusUnauthorized, "auth_required",
			"X-Fishhawk-Signature (Ed25519) required", nil)
		return nil, false
	}
	signature, err := hex.DecodeString(sigHeader)
	if err != nil {
		s.writeError(w, r, http.StatusUnauthorized, "signature_invalid",
			"X-Fishhawk-Signature is not valid hex", nil)
		return nil, false
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxMCPTokenRequestBytes+1))
	if err != nil {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"could not read request body", nil)
		return nil, false
	}
	if len(body) > maxMCPTokenRequestBytes {
		s.writeError(w, r, http.StatusRequestEntityTooLarge, "body_too_large",
			"request body exceeds size cap",
			map[string]any{"limit_bytes": maxMCPTokenRequestBytes})
		return nil, false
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
		return nil, false
	}
	return body, true
}

func (s *Server) writeMCPTokenIssuedAudit(r *http.Request, runID uuid.UUID, tok *mcptoken.Token, scopes []string) {
	if s.cfg.AuditRepo == nil {
		return
	}
	systemKind := audit.ActorSystem
	actor := "system"
	payload, _ := json.Marshal(map[string]any{
		"token_id":     tok.ID.String(),
		"expires_at":   tok.ExpiresAt.UTC().Format(time.RFC3339),
		"ttl_seconds":  int(time.Until(tok.ExpiresAt).Seconds()),
		"run_id":       runID.String(),
		"token_prefix": mcptoken.TokenPrefix, // not the plaintext — just identifies the kind
		"scopes":       scopes,
	})
	if _, err := s.cfg.AuditRepo.AppendChained(r.Context(), audit.ChainAppendParams{
		RunID:        runID,
		Timestamp:    time.Now().UTC(),
		Category:     CategoryMCPTokenIssued,
		ActorKind:    &systemKind,
		ActorSubject: &actor,
		Payload:      payload,
	}); err != nil {
		s.cfg.Logger.LogAttrs(r.Context(), slog.LevelWarn,
			"mcp_token_issued audit append failed",
			slog.String("run_id", runID.String()),
			slog.String("token_id", tok.ID.String()))
	}
}

// stageTypeMayMessage is the write:messages mint predicate: plan and review
// ONLY.
func stageTypeMayMessage(st run.StageType) bool {
	return st == run.StageTypePlan || st == run.StageTypeReview
}

// activeOrNextStage resolves the stage a runner-side request is
// acting for: the first dispatched/running stage in the (sequence-
// ordered) slice, or — when none exists — the first NON-TERMINAL
// stage. The fallback covers the local-runner first-stage gap
// (#1030): local-runner stages stay `pending` for their whole
// execution (they only walk pending→dispatched→running at trace-
// upload time), so a run whose FIRST stage is implement (a
// decomposition child) has no dispatched/running stage at token-
// issuance time. Non-terminal — not merely pending — keeps earlier
// gates authoritative: an awaiting_approval plan stage blocks the
// fallback from reaching a later pending implement stage. Returns
// nil when every stage is terminal.
func activeOrNextStage(stages []*run.Stage) *run.Stage {
	for _, st := range stages {
		if st.State == run.StageStateDispatched || st.State == run.StageStateRunning {
			return st
		}
	}
	for _, st := range stages {
		if !st.State.IsTerminal() {
			return st
		}
	}
	return nil
}

// resolveExecutingStageType requires no workflow spec. A parse fault
// must not suppress ordinary implement amendments or plan/review messages.
func resolveExecutingStageType(st *run.Stage) run.StageType {
	if st == nil {
		return ""
	}
	return st.Type
}

// resolveAgentSelfRetry requires an explicit opt-in at the selected sequence.
func (s *Server) resolveAgentSelfRetry(r *http.Request, runRow *run.Run, activeStage *run.Stage) bool {
	if activeStage == nil || len(runRow.WorkflowSpec) == 0 {
		return false
	}
	parsed, parseErr := spec.ParseBytes(runRow.WorkflowSpec)
	if parseErr != nil {
		s.cfg.Logger.LogAttrs(r.Context(), slog.LevelWarn,
			"parse workflow spec for mcp token scopes failed",
			slog.String("run_id", runRow.ID.String()),
			slog.String("error", parseErr.Error()))
		return false
	}
	wf, ok := parsed.Workflows[runRow.WorkflowID]
	if !ok || activeStage.Sequence < 1 || activeStage.Sequence > len(wf.Stages) {
		return false
	}
	return wf.Stages[activeStage.Sequence-1].Executor.AgentSelfRetry
}
