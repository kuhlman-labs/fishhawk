package server

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/scopeamendment"
)

// CategoryScopeAmendmentRequested is the audit-log category for the
// entry the request handler writes when an implement agent files a
// mid-stage scope amendment request (E22.X / #961). Payload carries
// {amendment_id, paths, reason, remaining_budget}. Internal audit
// kind — NOT an issue-comment surface.
const CategoryScopeAmendmentRequested = "scope_amendment_requested"

// CategoryScopeAmendmentDecided is the audit-log category for the
// entry the decision handler writes when an operator approves or
// denies a scope amendment request. Payload carries {amendment_id,
// decision, reason, decided_by}. Internal audit kind — NOT an
// issue-comment surface.
const CategoryScopeAmendmentDecided = "scope_amendment_decided"

// maxScopeAmendmentsPerStage bounds the number of amendment requests a
// single implement stage may file, counted server-side on rows (not
// audit entries) so a denied request still consumes budget — the cap
// bounds operator interruptions, not approvals. Mirrors the fix-up
// budget posture (defaultMaxFixupPasses).
const maxScopeAmendmentsPerStage = 2

// AmendmentPollWindowSeconds is the server-side mirror of the mid-stage
// scope-amendment poll window — the length of time the implement agent keeps
// polling a filed amendment before it gives up (an EXPIRY; the request stays
// `pending`, an expiry is NOT a denial). It is surfaced OBSERVABILITY-ONLY on a
// freshly-filed amendment's request response (amendment_poll_window_seconds)
// beside the stage's remaining agent wall clock (stage_deadline_seconds_remaining),
// so an operator can see whether a race against the deadline is already lost
// (#2540). It is NOT a refusal threshold: the server never tells the agent to
// skip its wait, because the remaining-budget estimate is uncertain in the
// pessimistic direction (started_at precedes the real agent clock, and an
// operator retry can leave a cumulative started_at), so a computed "too short"
// remainder can be a false positive — and refusing a WINNABLE amendment is
// strictly worse than the race it would guard against (#2540 approval
// condition 1). The value is displayed, not acted on.
//
// It is EXPORTED for ONE reason: the cross-package drift guard condition #2540
// requires. The same figure lives on FOUR surfaces that must not silently
// desynchronize, because the observability comparison is only meaningful while
// the copies agree:
//
//   - this constant (900s — the window the server surfaces),
//   - backend/internal/prompt/prompt.go's writeScopeAmendments (the "~15
//     minutes" text the agent actually follows),
//   - backend/internal/mcpserver/amendment_window.go's amendmentPollWindowMinutes
//     (15 — the operator-facing tool-doc figure),
//   - backend/internal/mcpserver/README.md (operator prose).
//
// The next correction to the figure is that known edit set. Package boundaries
// prevent a single shared constant (mcpserver deliberately does not import this
// package — it would drag pgx into fishhawk-mcp), so the sync is pinned instead
// by a cross-package equality test: mcpserver/stage_wait_test.go asserts
// AmendmentPollWindowSeconds == amendmentPollWindowMinutes*60, so a change to
// either side reddens rather than silently desyncing the surfaced window.
const AmendmentPollWindowSeconds = 900

// maxScopeAmendmentWaitSeconds caps the opt-in server-side long-poll on
// GET /v0/runs/{run_id}/scope-amendments (?wait=<seconds>, #1035). A
// single ?wait holds the connection at most this long before returning
// the still-pending list; the agent re-issues to extend toward its own
// total budget. Deliberately modest and forward-safe: the fishhawkd
// http.Server sets only ReadHeaderTimeout (no WriteTimeout), so a held
// wait well under any future WriteTimeout stays correct.
const maxScopeAmendmentWaitSeconds = 30

// scopeAmendmentPollInterval is how often the ?wait long-poll re-lists
// to detect a decision. A package var (not const) so tests can shorten
// it; production keeps the modest default.
var scopeAmendmentPollInterval = 500 * time.Millisecond

// scopeAmendmentRequest is the JSON body of POST
// /v0/runs/{run_id}/scope-amendments.
type scopeAmendmentRequest struct {
	Paths  []scopeamendment.PathEntry `json:"paths"`
	Reason string                     `json:"reason"`
}

// scopeAmendmentDecisionRequest is the JSON body of POST
// /v0/runs/{run_id}/scope-amendments/{amendment_id}/decision.
type scopeAmendmentDecisionRequest struct {
	Decision string `json:"decision"` // approve | deny
	Reason   string `json:"reason"`
}

// scopeAmendmentResponse is the wire shape of one amendment, shared by
// the request, list, and decision handlers (and consumed verbatim by
// the runner's mid-stage refresh — the cross-boundary fixture).
type scopeAmendmentResponse struct {
	ID             uuid.UUID                  `json:"id"`
	RunID          uuid.UUID                  `json:"run_id"`
	StageID        uuid.UUID                  `json:"stage_id"`
	Paths          []scopeamendment.PathEntry `json:"paths"`
	Reason         string                     `json:"reason"`
	Status         string                     `json:"status"` // pending | approved | denied | lapsed (#4127)
	DecisionReason *string                    `json:"decision_reason,omitempty"`
	DecidedBy      *string                    `json:"decided_by,omitempty"`
	RequestedAt    time.Time                  `json:"requested_at"`
	DecidedAt      *time.Time                 `json:"decided_at,omitempty"`
	// Scope-cap headroom (#983), warn-only: what the run's effective
	// scope file count would be with this amendment's paths folded in,
	// against the implement stage's resolved max_files_changed. Absent
	// when the headroom computation failed open or no cap is configured.
	// Populated on request/decision responses and, in the list, on
	// PENDING items only — decided rows carry their decision-time
	// numbers in the audit log, and recomputing them post-hoc would be
	// misleading.
	EffectiveScopeFilesAfterApproval *int `json:"effective_scope_files_after_approval,omitempty"`
	MaxFilesChanged                  *int `json:"max_files_changed,omitempty"`
	// Deadline observability (#2540), OBSERVABILITY-ONLY. On a REQUEST response
	// (and only when the deadline derivation did NOT fail open):
	// StageDeadlineSecondsRemaining is the executing implement stage's REMAINING
	// agent wall clock and AmendmentPollWindowSeconds is the agent's poll window
	// (AmendmentPollWindowSeconds constant), so an operator can see whether a race
	// against the deadline is already lost. There is DELIBERATELY no refusal
	// signal: the remainder can be understated (started_at precedes the real agent
	// clock; an operator retry can leave a cumulative started_at), so a "too short"
	// remainder can be a false positive, and refusing a winnable amendment is the
	// regression #2540 approval condition 1 forbids — the numbers are displayed,
	// never acted on. Both are omitted when the derivation failed open (see
	// amendmentDeadlineRemaining) so the wire shape is then byte-identical to
	// pre-#2540. Absent on list/decision responses.
	StageDeadlineSecondsRemaining *int `json:"stage_deadline_seconds_remaining,omitempty"`
	AmendmentPollWindowSeconds    *int `json:"amendment_poll_window_seconds,omitempty"`
}

// amendmentDeadline is the resolved, non-fail-open deadline derivation for a
// freshly-filed amendment: the executing implement stage's remaining agent
// wall clock and the agent's poll window, surfaced OBSERVABILITY-ONLY so an
// operator can see how tight the race is. Nil whenever amendmentDeadlineRemaining
// failed open at that observation. The filing row and a response after a
// watch check can differ. Deliberately carries no "undecidable" verdict:
// the remainder can be understated, so a refusal computed from it could kill a
// winnable amendment (#2540 approval condition 1).
type amendmentDeadline struct {
	remaining int
	window    int
}

// amendmentDeadlineRemaining derives the executing implement stage's REMAINING
// agent wall clock: the spec-resolved agent_timeout_seconds budget minus the
// CURRENT ATTEMPT's elapsed time. Elapsed is measured from the per-attempt
// dispatch clock (dispatchedAt) when present, else from the cumulative
// startedAt — the same anchor mcpserver.stageAttemptStart uses for the
// stage-wait deadline (#3335), written inline because server does not import
// mcpserver. dispatched_at is stamped on every transition INTO 'dispatched'
// (migration 0072's trigger), and every route into running passes through
// dispatched, so a fix-up re-dispatch or a retry re-stamps it and the
// remainder reflects the per-attempt budget the runner granted rather than a
// cumulative clock (#5226 gap 3).
//
// It gates ONLY the OBSERVABILITY numbers on the filing row and response
// (stage_deadline_seconds_remaining + amendment_poll_window_seconds): it
// returns ok=true with the remainder when that remainder is meaningfully
// derivable, and otherwise FAILS OPEN (ok=false), which the caller treats as
// "surface no deadline numbers, behave exactly as pre-#2540". It NEVER drives a
// refusal — the remainder is uncertain in the pessimistic direction, so a
// computed "too short" could kill a WINNABLE amendment, the regression #2540
// approval condition 1 forbids. It fails open in four named uncertainty cases:
//
//	(a) budgetSeconds <= 0  — the spec budget is unresolvable (absent /
//	    unparseable workflow_spec, or the stage is not matched in the spec);
//	    resolveAgentTimeout already returns 0 there.
//	(b) dispatchedAt == nil && startedAt == nil — the stage has neither
//	    dispatched nor started, so there is no clock to measure elapsed
//	    against.
//	(d) dispatchedAt == nil && selfRetryCount > 0 — the legacy started_at
//	    fallback on a re-spawned stage. stages.started_at is written under
//	    COALESCE(started_at, $3) and never overwritten, so a self-retried row
//	    with no dispatch clock (pre-0072) has a CUMULATIVE elapsed and an
//	    UNDERSTATED remainder (the same caveat documented on stageElapsed in
//	    backend/internal/mcpserver/stage_wait.go). When dispatchedAt is set,
//	    (d) does not apply: the retry routed failed -> pending -> dispatched,
//	    which re-stamped dispatched_at for the current attempt.
//	(c) remaining <= 0      — elapsed already meets/exceeds the whole budget. A
//	    LIVE agent posting this request proves the deadline has NOT literally
//	    passed, so a non-positive remainder evidences a bad derivation (the
//	    anchor clock precedes the agent's real clock start), not a passed
//	    deadline — refusing on it would be a false positive.
//
// A STALE dispatched_at is not detected. Migration 0072 stamps dispatched_at
// and never clears it, so a stage that reaches running WITHOUT re-entering
// dispatched (the retained awaiting_scope_decision -> running edge in
// backend/internal/run/transition.go), or a self-retried stage resolved while
// still pending, keeps the PREVIOUS attempt's non-nil dispatched_at. The
// anchor is then that stale clock and (d) does not fire, because the
// started_at fallback is never taken. The result is an understated remainder,
// or a rule (c) omission, never a refusal.
//
// Because the remainder is only ever DISPLAYED, never used to refuse, these
// cases cost nothing when they misfire: the worst outcome is that a slightly
// understated (but still ok=true) remainder is shown, or that the numbers are
// omitted entirely on a fail-open. There is deliberately no attempt to detect
// the operator-retry-without-SelfRetryCount case on the legacy fallback (which
// leaves a cumulative started_at indistinguishable from a first run) — a
// refusal built on it could kill a winnable amendment, the regression #2540
// approval condition 1 forbids, so no refusal is built at all. Pure and
// table-testable; the handler supplies the clock.
func amendmentDeadlineRemaining(budgetSeconds int, dispatchedAt, startedAt *time.Time, selfRetryCount int, now time.Time) (remaining int, ok bool) {
	if budgetSeconds <= 0 { // (a)
		return 0, false
	}
	anchor := dispatchedAt
	if anchor == nil {
		anchor = startedAt
	}
	if anchor == nil { // (b)
		return 0, false
	}
	if dispatchedAt == nil && selfRetryCount > 0 { // (d)
		return 0, false
	}
	remaining = budgetSeconds - int(now.Sub(*anchor).Seconds())
	if remaining <= 0 { // (c)
		return 0, false
	}
	return remaining, true
}

// scopeAmendmentListResponse is the GET list envelope.
type scopeAmendmentListResponse struct {
	Items []scopeAmendmentResponse `json:"items"`
}

func amendmentToResponse(a *scopeamendment.Amendment) scopeAmendmentResponse {
	return scopeAmendmentResponse{
		ID:             a.ID,
		RunID:          a.RunID,
		StageID:        a.StageID,
		Paths:          a.Paths,
		Reason:         a.Reason,
		Status:         string(a.Status),
		DecisionReason: a.DecisionReason,
		DecidedBy:      a.DecidedBy,
		RequestedAt:    a.RequestedAt,
		DecidedAt:      a.DecidedAt,
	}
}

// amendmentHeadroom computes the #983 warn-only headroom pair for one
// amendment: the effective scope file count with the amendment's paths
// folded in (as effectiveScopeHeadroom's extraPaths — already-approved
// amendments dedupe against themselves) and the implement stage's
// resolved max_files_changed. Returns (nil, nil) on fail-open or when
// no cap is configured, so callers attach nothing (omitempty) rather
// than a misleading zero.
func (s *Server) amendmentHeadroom(ctx context.Context, a *scopeamendment.Amendment) (effective, maxFiles *int) {
	paths := make([]string, 0, len(a.Paths))
	for _, p := range a.Paths {
		paths = append(paths, p.Path)
	}
	count, capValue, ok := s.effectiveScopeHeadroom(ctx, a.RunID, paths)
	if !ok || capValue <= 0 {
		return nil, nil
	}
	return &count, &capValue
}

// runBoundTokenRunID extracts the run UUID from a run-bound MCP token
// identity ("mcp:run:<uuid>" subject, set by bearerAuth). Returns
// (uuid.Nil, false) for any other identity.
func runBoundTokenRunID(id Identity) (uuid.UUID, bool) {
	if !strings.HasPrefix(id.Subject, "mcp:run:") {
		return uuid.Nil, false
	}
	runID, err := uuid.Parse(strings.TrimPrefix(id.Subject, "mcp:run:"))
	if err != nil {
		return uuid.Nil, false
	}
	return runID, true
}

// handleRequestScopeAmendment implements POST
// /v0/runs/{run_id}/scope-amendments.
//
// Auth: a run-bound fhm_ token carrying write:scope-amendments, ONLY.
// The path run_id must equal the token's run (cross-run → 403), and
// the run's active-or-next stage (currently dispatched/running, or —
// the local-runner first-stage gap, #1030 — the first non-terminal
// stage) must be an implement stage — amendments exist so the
// implement agent can widen its effective scope.files mid-stage,
// nothing else.
func (s *Server) handleRequestScopeAmendment(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	if s.cfg.ScopeAmendmentRepo == nil || s.cfg.RunRepo == nil || s.cfg.AuditRepo == nil {
		s.writeError(w, r, http.StatusServiceUnavailable, "scope_amendment_unconfigured",
			"scope-amendment endpoint requires scope-amendment, run, and audit repositories", nil)
		return
	}

	id := IdentityFrom(r.Context())
	if id.IsAnonymous() {
		s.writeError(w, r, http.StatusUnauthorized, "authentication_required",
			"an authenticated token is required", nil)
		return
	}
	tokenRunID, runBound := runBoundTokenRunID(id)
	if !runBound {
		s.writeError(w, r, http.StatusForbidden, "agent_token_required",
			"scope amendment requests are filed by the implement agent's run-bound token; operators decide, not request",
			nil)
		return
	}
	if !hasScope(id, "write:scope-amendments") {
		s.writeError(w, r, http.StatusForbidden, "insufficient_scope",
			"token is missing required scope: write:scope-amendments",
			map[string]any{"required_scope": "write:scope-amendments"})
		return
	}

	runID, err := uuid.Parse(r.PathValue("run_id"))
	if err != nil {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"run_id must be a valid UUID",
			map[string]any{"field": "run_id", "got": r.PathValue("run_id")})
		return
	}
	if tokenRunID != runID {
		s.writeError(w, r, http.StatusForbidden, "cross_run_scope_amendment",
			"mcp token may only request scope amendments for its own run",
			map[string]any{
				"token_run_id": tokenRunID.String(),
				"path_run_id":  runID.String(),
			})
		return
	}

	var reqBody scopeAmendmentRequest
	if err := json.NewDecoder(r.Body).Decode(&reqBody); err != nil {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"request body must be valid JSON {paths, reason}",
			map[string]any{"error": err.Error()})
		return
	}
	paths, err := scopeamendment.ValidatePaths(reqBody.Paths)
	if err != nil {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			err.Error(), map[string]any{"field": "paths"})
		return
	}
	if strings.TrimSpace(reqBody.Reason) == "" {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"reason is required: state why each path must be folded into the scope",
			map[string]any{"field": "reason"})
		return
	}

	// Resolve the run's currently-executing implement stage; the
	// amendment hangs off it (budget count + audit entries).
	stage, err := s.resolveExecutingImplementStage(r, runID)
	if err != nil {
		if errors.Is(err, run.ErrNotFound) {
			s.writeError(w, r, http.StatusNotFound, "run_not_found",
				"no run with that id", nil)
			return
		}
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"resolve executing stage failed", map[string]any{"error": err.Error()})
		return
	}
	if stage == nil {
		s.writeError(w, r, http.StatusConflict, "stage_not_implement",
			"scope amendments may only be requested while an implement stage is executing",
			nil)
		return
	}

	// Server-side per-stage cap, counted on rows so denied requests
	// still consume budget.
	used, err := s.cfg.ScopeAmendmentRepo.CountByStage(r.Context(), stage.ID)
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"count scope amendments failed", map[string]any{"error": err.Error()})
		return
	}
	if used >= maxScopeAmendmentsPerStage {
		s.writeError(w, r, http.StatusUnprocessableEntity, "amendment_budget_exhausted",
			"this stage has exhausted its scope-amendment budget; adapt within the approved scope or fail loud",
			map[string]any{"max": maxScopeAmendmentsPerStage, "used": used})
		return
	}

	// Slice-ownership guard (#4679): a decomposition child may not widen its
	// scope onto a path another slice declares unless that slice is a
	// transitive depends_on ancestor. Checked BEFORE Create, so a refusal
	// creates no row, spends no budget and fires no page-class ping. A read
	// error FAILS OPEN here (recorded as slice_ownership.checked=false): the
	// decide route re-checks fail-closed, so an unchecked path cannot be
	// approved.
	var sliceOwnership any
	ownership, oerr := s.amendmentSliceOwnership(r.Context(), runID, paths)
	if oerr != nil {
		s.cfg.Logger.LogAttrs(r.Context(), slog.LevelWarn,
			"scope amendment: slice-ownership check failed; admitting the request (the decide route re-checks fail-closed)",
			slog.String("run_id", runID.String()),
			slog.String("error", oerr.Error()))
		sliceOwnership = sliceOwnershipFailOpen(oerr)
	} else if ownership != nil {
		sliceOwnership = ownership
	}
	if ownership.refused() { // #4679 request-time refusal
		s.writeScopeAmendmentRefusedAudit(r, runID, stage.ID, audit.ActorAgent, id.Subject, map[string]any{
			"phase":           "request",
			"paths":           paths,
			"reason":          strings.TrimSpace(reqBody.Reason),
			"slice_ownership": ownership,
		})
		s.writeError(w, r, http.StatusConflict, errCodeAmendmentPathOwnedBySibling,
			sliceOwnershipRefusalMessage(ownership, "request"), sliceOwnershipRefusalDetails(ownership))
		return
	}

	amendment, err := s.cfg.ScopeAmendmentRepo.Create(r.Context(), scopeamendment.CreateParams{
		RunID:   runID,
		StageID: stage.ID,
		Paths:   paths,
		Reason:  strings.TrimSpace(reqBody.Reason),
	})
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"create scope amendment failed", map[string]any{"error": err.Error()})
		return
	}

	effective, maxFiles := s.amendmentHeadroom(r.Context(), amendment)

	// Derive the executing implement stage's remaining agent wall clock for the
	// #2540 OBSERVABILITY numbers (stage_deadline_seconds_remaining +
	// amendment_poll_window_seconds), so an operator can see how tight the race
	// against the deadline is. The budget is the spec-resolved
	// agent_timeout_seconds the runner enforces; a run-fetch failure degrades to
	// budget 0, i.e. FAIL OPEN (resolveAgentTimeout is already fail-open on an
	// absent/unparseable spec), so the numbers are simply omitted when the
	// remainder is not meaningfully derivable. The remainder NEVER refuses the
	// amendment — it is displayed, not acted on (#2540 approval condition 1).
	budgetSeconds := 0
	if runRow, gerr := s.cfg.RunRepo.GetRun(r.Context(), runID); gerr == nil {
		budgetSeconds = s.resolveAgentTimeout(r.Context(), runRow, run.StageTypeImplement)
	}
	deadlineAt := func(now time.Time) *amendmentDeadline {
		remaining, ok := amendmentDeadlineRemaining(budgetSeconds, stage.DispatchedAt, stage.StartedAt, stage.SelfRetryCount, now)
		if !ok {
			return nil
		}
		return &amendmentDeadline{remaining: remaining, window: AmendmentPollWindowSeconds}
	}
	deadline := deadlineAt(time.Now().UTC())

	s.writeScopeAmendmentRequestedAudit(r, amendment, id.Subject,
		maxScopeAmendmentsPerStage-used-1, effective, maxFiles, deadline, sliceOwnership)

	// Fire the page-class ping immediately (#1786): a scope-amendment request
	// is a must_page_human event that always parks for an operator decision
	// and is otherwise silent on anchor edits, so pinging within the request
	// window (rather than at the next transition) gets the operator looking
	// sooner. Deduped on the source Sequence, so it never double-posts.
	s.notifyPageClass(r.Context(), runID, "scope_amendment")

	// Preserve the filing snapshot when there was no watch check. Otherwise
	// report the time left on this same attempt after recording and delivery.
	if s.watchClearanceAmendment(r.Context(), start, amendment) {
		deadline = deadlineAt(time.Now().UTC())
	}

	resp := amendmentToResponse(amendment)
	resp.EffectiveScopeFilesAfterApproval = effective
	resp.MaxFilesChanged = maxFiles
	if deadline != nil {
		remaining, window := deadline.remaining, deadline.window
		resp.StageDeadlineSecondsRemaining = &remaining
		resp.AmendmentPollWindowSeconds = &window
	}
	s.writeJSON(w, r, http.StatusCreated, resp)
}

// handleListScopeAmendments implements GET
// /v0/runs/{run_id}/scope-amendments.
//
// Auth: EITHER the run-bound fhm_ token with mcp:read — the implement
// agent's poll loop and the runner's pre-commit refresh both reuse the
// token the runner fetched at stage start (single agent-side auth
// path) — with the same path-run_id == token-run binding as the POST
// (cross-run → 403); OR an operator bearer/session (not run-bound).
func (s *Server) handleListScopeAmendments(w http.ResponseWriter, r *http.Request) {
	if s.cfg.ScopeAmendmentRepo == nil {
		s.writeError(w, r, http.StatusServiceUnavailable, "scope_amendment_unconfigured",
			"scope-amendment endpoint requires a scope-amendment repository", nil)
		return
	}

	id := IdentityFrom(r.Context())
	if id.IsAnonymous() {
		s.writeError(w, r, http.StatusUnauthorized, "authentication_required",
			"an authenticated token is required", nil)
		return
	}

	runID, err := uuid.Parse(r.PathValue("run_id"))
	if err != nil {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"run_id must be a valid UUID",
			map[string]any{"field": "run_id", "got": r.PathValue("run_id")})
		return
	}

	if tokenRunID, runBound := runBoundTokenRunID(id); runBound {
		if !hasScope(id, "mcp:read") {
			s.writeError(w, r, http.StatusForbidden, "insufficient_scope",
				"token is missing required scope: mcp:read",
				map[string]any{"required_scope": "mcp:read"})
			return
		}
		if tokenRunID != runID {
			s.writeError(w, r, http.StatusForbidden, "cross_run_scope_amendment",
				"mcp token may only read scope amendments for its own run",
				map[string]any{
					"token_run_id": tokenRunID.String(),
					"path_run_id":  runID.String(),
				})
			return
		}
	}

	items, pending, err := s.buildScopeAmendmentItems(r.Context(), runID)
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"list scope amendments failed", map[string]any{"error": err.Error()})
		return
	}

	// Opt-in, bounded server-side long-poll (#1035): ?wait=<seconds>
	// holds the connection until a snapshotted-pending amendment is
	// decided or the wait cap elapses, so a mid-stage decision is
	// reachable while fishhawk_run_stage blocks the driving session.
	// wait<=0/absent → unchanged single-list behavior (back-compat); a
	// wait with nothing currently pending returns immediately.
	if wait := parseScopeAmendmentWaitSeconds(r); wait > 0 && len(pending) > 0 {
		items = s.awaitScopeAmendmentDecision(r, runID, pending, wait, items)
	}

	// Lineage projection (#6201 C5): ONE runLineageViewer per request
	// projects every item's reason and decision_reason
	// (projectAmendmentText).
	viewer := s.newRunLineageViewer(r.Context())
	for i := range items {
		items[i].Reason, items[i].DecisionReason = projectAmendmentText(viewer, runID, items[i].Reason, items[i].DecisionReason)
	}

	s.writeJSON(w, r, http.StatusOK, scopeAmendmentListResponse{Items: items})
}

// parseScopeAmendmentWaitSeconds reads and clamps the optional ?wait
// query param to [0, maxScopeAmendmentWaitSeconds]. A missing,
// non-integer, or non-positive value reads as 0 (no wait) so the param
// is purely additive — no new error code, unchanged non-wait envelope.
func parseScopeAmendmentWaitSeconds(r *http.Request) int {
	raw := strings.TrimSpace(r.URL.Query().Get("wait"))
	if raw == "" {
		return 0
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return 0
	}
	if n > maxScopeAmendmentWaitSeconds {
		return maxScopeAmendmentWaitSeconds
	}
	return n
}

// buildScopeAmendmentItems lists the run's amendments, maps each row to
// its wire shape (attaching #983 headroom on PENDING items only), and
// returns the items plus the set of currently-pending amendment IDs —
// the snapshot the ?wait long-poll watches for a decision.
func (s *Server) buildScopeAmendmentItems(ctx context.Context, runID uuid.UUID) ([]scopeAmendmentResponse, map[uuid.UUID]bool, error) {
	rows, err := s.cfg.ScopeAmendmentRepo.ListByRun(ctx, runID)
	if err != nil {
		return nil, nil, err
	}
	items := make([]scopeAmendmentResponse, 0, len(rows))
	pending := make(map[uuid.UUID]bool)
	for _, a := range rows {
		item := amendmentToResponse(a)
		// Headroom (#983) for PENDING items only: the operator deciding
		// from the list sees what approving would do; decided rows carry
		// their decision-time numbers in the audit log.
		if a.Status == scopeamendment.StatusPending {
			item.EffectiveScopeFilesAfterApproval, item.MaxFilesChanged =
				s.amendmentHeadroom(ctx, a)
			pending[a.ID] = true
		}
		items = append(items, item)
	}
	return items, pending, nil
}

// awaitScopeAmendmentDecision is the ?wait poll loop: it re-lists on
// scopeAmendmentPollInterval and returns the moment any amendment that
// was pending at snapshot time has left pending (the honored-decision
// path), or when the wait cap elapses (returning the still-pending list
// so the agent re-issues), or when the request context is canceled
// (client disconnect). A new amendment filed mid-wait does not reset
// the wait — only the snapshotted set is watched. On a transient list
// error it returns the last good items (best-effort; the non-wait GET
// surfaces list errors as 500, the wait does not regress to one).
func (s *Server) awaitScopeAmendmentDecision(r *http.Request, runID uuid.UUID, snapshotPending map[uuid.UUID]bool, waitSeconds int, current []scopeAmendmentResponse) []scopeAmendmentResponse {
	deadline := time.After(time.Duration(waitSeconds) * time.Second)
	ticker := time.NewTicker(scopeAmendmentPollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-r.Context().Done():
			return current
		case <-deadline:
			return current
		case <-ticker.C:
			items, pending, err := s.buildScopeAmendmentItems(r.Context(), runID)
			if err != nil {
				return current
			}
			current = items
			for id := range snapshotPending {
				if !pending[id] {
					return current
				}
			}
		}
	}
}

// handleDecideScopeAmendment implements POST
// /v0/runs/{run_id}/scope-amendments/{amendment_id}/decision.
//
// Auth: operator bearer/session ONLY, requiring write:stages for token
// callers. Run-bound tokens are rejected outright (403 self_decision):
// the requesting agent's token holds write:scope-amendments and must
// never decide its own request. Implement-stage tokens are never
// issued write:stages (server/mcptoken.go), so the run-bound rejection
// is defense in depth.
func (s *Server) handleDecideScopeAmendment(w http.ResponseWriter, r *http.Request) {
	if s.cfg.ScopeAmendmentRepo == nil || s.cfg.AuditRepo == nil {
		s.writeError(w, r, http.StatusServiceUnavailable, "scope_amendment_unconfigured",
			"scope-amendment decision endpoint requires scope-amendment and audit repositories", nil)
		return
	}

	id := IdentityFrom(r.Context())
	if id.IsAnonymous() {
		s.writeError(w, r, http.StatusUnauthorized, "authentication_required",
			"an authenticated token is required", nil)
		return
	}
	if _, runBound := runBoundTokenRunID(id); runBound {
		s.writeError(w, r, http.StatusForbidden, "self_decision",
			"a run-bound agent token may not decide a scope amendment; the decision is an operator action",
			nil)
		return
	}
	if id.TokenID != "" && !hasScope(id, "write:stages") {
		s.writeError(w, r, http.StatusForbidden, "insufficient_scope",
			"token is missing required scope: write:stages",
			map[string]any{"required_scope": "write:stages"})
		return
	}

	runID, err := uuid.Parse(r.PathValue("run_id"))
	if err != nil {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"run_id must be a valid UUID",
			map[string]any{"field": "run_id", "got": r.PathValue("run_id")})
		return
	}
	amendmentID, err := uuid.Parse(r.PathValue("amendment_id"))
	if err != nil {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"amendment_id must be a valid UUID",
			map[string]any{"field": "amendment_id", "got": r.PathValue("amendment_id")})
		return
	}

	var reqBody scopeAmendmentDecisionRequest
	if err := json.NewDecoder(r.Body).Decode(&reqBody); err != nil {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"request body must be valid JSON {decision, reason}",
			map[string]any{"error": err.Error()})
		return
	}
	var status scopeamendment.Status
	switch reqBody.Decision {
	case "approve":
		status = scopeamendment.StatusApproved
	case "deny":
		status = scopeamendment.StatusDenied
	default:
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"decision must be \"approve\" or \"deny\"",
			map[string]any{"field": "decision", "got": reqBody.Decision})
		return
	}

	existing, err := s.cfg.ScopeAmendmentRepo.GetByID(r.Context(), amendmentID)
	if err != nil {
		if errors.Is(err, scopeamendment.ErrNotFound) {
			s.writeError(w, r, http.StatusNotFound, "amendment_not_found",
				"no scope amendment with that id", nil)
			return
		}
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"get scope amendment failed", map[string]any{"error": err.Error()})
		return
	}
	if existing.RunID != runID {
		// Path/row mismatch reads as not-found: the amendment does
		// not exist under this run.
		s.writeError(w, r, http.StatusNotFound, "amendment_not_found",
			"no scope amendment with that id for this run", nil)
		return
	}

	// Slice-ownership guard at APPROVE time (#4679), fail-CLOSED: an approve
	// of a pending amendment naming a path a non-ancestor sibling slice owns
	// is refused (the row stays pending), and there is no override — the
	// operator denies it. Deny is never checked; a non-pending row skips the
	// check so amendment_already_decided / amendment_lapsed keep their
	// precedence. A nil RunRepo skips it: that is an unconfigured deployment
	// only — fishhawkd's serve.go wires RunRepo and ScopeAmendmentRepo in the
	// same Postgres block, and the request route 503s without a RunRepo, so
	// such a deployment can file no pending amendment. A nil ArtifactRepo is
	// NOT a skip: for a decomposition child amendmentSliceOwnership returns an
	// error (the parent's plan is unreadable), so the approve answers 500
	// slice_ownership_check_failed.
	var sliceOwnership *sliceOwnershipCheck
	if status == scopeamendment.StatusApproved && existing.Status == scopeamendment.StatusPending && s.cfg.RunRepo != nil {
		ownership, oerr := s.amendmentSliceOwnership(r.Context(), existing.RunID, existing.Paths)
		if oerr != nil {
			s.writeError(w, r, http.StatusInternalServerError, errCodeSliceOwnershipCheckFailed,
				"the slice-ownership check could not read the run or its parent's approved plan; the amendment is still pending — retry the decision",
				map[string]any{"error": oerr.Error(), "retryable": true})
			return
		}
		if ownership.refused() { // #4679 decide-time refusal
			s.writeScopeAmendmentRefusedAudit(r, existing.RunID, existing.StageID, audit.ActorUser, id.Subject, map[string]any{
				"phase":           "decide",
				"amendment_id":    existing.ID.String(),
				"paths":           existing.Paths,
				"slice_ownership": ownership,
			})
			s.writeError(w, r, http.StatusConflict, errCodeAmendmentPathOwnedBySibling,
				sliceOwnershipRefusalMessage(ownership, "decide"), sliceOwnershipRefusalDetails(ownership))
			return
		}
		sliceOwnership = ownership
	}

	decided, err := s.cfg.ScopeAmendmentRepo.Decide(r.Context(), scopeamendment.DecideParams{
		ID:        amendmentID,
		Status:    status,
		Reason:    reqBody.Reason,
		DecidedBy: id.Subject,
	})
	if err != nil {
		switch {
		case errors.Is(err, scopeamendment.ErrLapsed):
			// #4127: the request lapsed undecided (its stage succeeded, was
			// cancelled or superseded, or its run succeeded or was cancelled).
			// Never approvable; no scope_amendment_decided entry is written.
			// The pre-read row can predate the lapse (an observer committing
			// between the read and the decide), so the details come from a
			// fresh read.
			if cur, gerr := s.cfg.ScopeAmendmentRepo.GetByID(r.Context(), amendmentID); gerr == nil {
				existing = cur
			}
			s.writeError(w, r, http.StatusConflict, "amendment_lapsed",
				"this scope amendment lapsed undecided (its stage succeeded, was cancelled or superseded, or its run succeeded "+
					"or was cancelled); "+
					"a lapsed request can never be approved or denied — recover with fishhawk_resume_run add_scope_files naming its paths "+
					"(category B) or fishhawk_retry_stage (category C), on which the agent may re-request",
				map[string]any{
					"status":          string(scopeamendment.StatusLapsed),
					"decision_reason": lapsedDecisionReason(s.newRunLineageViewer(r.Context()), runID, existing),
					"stage_id":        existing.StageID.String(),
				})
			return
		case errors.Is(err, scopeamendment.ErrAlreadyDecided):
			// #5412: a re-POST retries an amendment-park resume that failed after
			// the row was decided. Idempotent through the resume CAS; it never
			// changes this refusal.
			s.resumeAmendmentParkIfSettled(r.Context(), existing.RunID, existing.StageID, id.Subject)
			s.writeError(w, r, http.StatusConflict, "amendment_already_decided",
				"this scope amendment has already been decided",
				map[string]any{"status": string(existing.Status)})
			return
		case errors.Is(err, scopeamendment.ErrNotFound):
			s.writeError(w, r, http.StatusNotFound, "amendment_not_found",
				"no scope amendment with that id", nil)
			return
		}
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"decide scope amendment failed", map[string]any{"error": err.Error()})
		return
	}

	effective, maxFiles := s.amendmentHeadroom(r.Context(), decided)
	s.writeScopeAmendmentDecidedAudit(r, decided, reqBody.Decision, effective, maxFiles, sliceOwnership)

	// #5412: deciding the last pending amendment of an amendment-pending park
	// resumes the stage in place (approve and deny alike). A no-op for every
	// other stage; a failure logs and never changes the decision response.
	s.resumeAmendmentParkIfSettled(r.Context(), decided.RunID, decided.StageID, id.Subject)

	resp := amendmentToResponse(decided)
	resp.Reason, resp.DecisionReason = projectAmendmentText(s.newRunLineageViewer(r.Context()), runID, resp.Reason, resp.DecisionReason)
	resp.EffectiveScopeFilesAfterApproval = effective
	resp.MaxFilesChanged = maxFiles
	s.writeJSON(w, r, http.StatusOK, resp)
}

// lapsedDecisionReason is the decision_reason the amendment_lapsed refusal
// reports, projected through viewer (projectAmendmentText); "" when the row
// carries none.
func lapsedDecisionReason(viewer *runLineageViewer, runID uuid.UUID, a *scopeamendment.Amendment) string {
	_, dr := projectAmendmentText(viewer, runID, "", a.DecisionReason)
	if dr == nil {
		return ""
	}
	return *dr
}

// projectAmendmentText projects an amendment's free text through the
// request's lineage viewer (#6201 C5, D115 H2): a recovery-folded reason
// embeds the PARENT run's id (recover.go "... recovery of run <id>",
// "inherited ... from parent run <id>"), and an agent or operator can type
// one. Every UUID in reason and decisionReason the viewer does not admit
// renders as "[redacted run]"; runID (the amendment's own run) is kept and
// never looked up; an unreadable run redacts (fail closed). GET
// scope-amendments, the decision's 200 echo and its 409 amendment_lapsed
// details all project through it, so a caller reads one rule everywhere.
func projectAmendmentText(viewer *runLineageViewer, runID uuid.UUID, reason string, decisionReason *string) (string, *string) {
	reason = viewer.projectText(reason, runID)
	if decisionReason != nil {
		dr := viewer.projectText(*decisionReason, runID)
		decisionReason = &dr
	}
	return reason, decisionReason
}

// resolveExecutingImplementStage returns the run's active-or-next
// stage (first dispatched/running, else first non-terminal — the
// local-runner first-stage gap, #1030) when it is implement-typed;
// nil otherwise. A plan-first run resolves its plan stage and still
// 409s stage_not_implement, while a decomposition child's pending
// implement stage is accepted. run.ErrNotFound when the run itself
// doesn't exist.
func (s *Server) resolveExecutingImplementStage(r *http.Request, runID uuid.UUID) (*run.Stage, error) {
	if _, err := s.cfg.RunRepo.GetRun(r.Context(), runID); err != nil {
		return nil, err
	}
	stages, err := s.cfg.RunRepo.ListStagesForRun(r.Context(), runID)
	if err != nil {
		return nil, err
	}
	st := activeOrNextStage(stages)
	if st == nil || st.Type != run.StageTypeImplement {
		return nil, nil
	}
	return st, nil
}

// writeScopeAmendmentRequestedAudit appends the scope_amendment_requested
// chain entry. Best-effort: a failure logs but doesn't unwind the
// request — the row is the durable record; the audit entry is the
// operator's await anchor (fishhawk_await_audit, #977).
//
// sliceOwnership (#4679) is the decomposition child's slice-ownership record —
// a *sliceOwnershipCheck, or the checked=false fail-open map — carried under
// slice_ownership; nil (a non-child run) leaves the key absent, so a non-child
// payload stays byte-identical.
func (s *Server) writeScopeAmendmentRequestedAudit(r *http.Request, a *scopeamendment.Amendment, subject string, remainingBudget int, effectiveAfterApproval, maxFiles *int, deadline *amendmentDeadline, sliceOwnership any) {
	actorKind := audit.ActorAgent
	payloadMap := map[string]any{
		"amendment_id":     a.ID.String(),
		"paths":            a.Paths,
		"reason":           a.Reason,
		"remaining_budget": remainingBudget,
	}
	if effectiveAfterApproval != nil && maxFiles != nil {
		payloadMap["effective_scope_files_after_approval"] = *effectiveAfterApproval
		payloadMap["max_files_changed"] = *maxFiles
	}
	// Deadline observability (#2540): carried ONLY when the derivation did not
	// fail open, so a fail-open request keeps the pre-#2540 key set
	// {amendment_id, paths, reason, remaining_budget} byte-identical — the
	// fishhawk_await_audit anchor and the page-class ping are unchanged. These are
	// display numbers only; there is no undecidable/refusal key (condition 1).
	if deadline != nil {
		payloadMap["stage_deadline_seconds_remaining"] = deadline.remaining
		payloadMap["amendment_poll_window_seconds"] = deadline.window
	}
	if sliceOwnership != nil {
		payloadMap["slice_ownership"] = sliceOwnership
	}
	payload, _ := json.Marshal(payloadMap)
	stageID := a.StageID
	if _, err := s.cfg.AuditRepo.AppendChained(r.Context(), audit.ChainAppendParams{
		RunID:        a.RunID,
		StageID:      &stageID,
		Timestamp:    time.Now().UTC(),
		Category:     CategoryScopeAmendmentRequested,
		ActorKind:    &actorKind,
		ActorSubject: &subject,
		Payload:      payload,
	}); err != nil {
		s.cfg.Logger.LogAttrs(r.Context(), slog.LevelWarn,
			"scope_amendment_requested audit append failed",
			slog.String("run_id", a.RunID.String()),
			slog.String("amendment_id", a.ID.String()),
			slog.String("error", err.Error()))
	}
}

// writeScopeAmendmentDecidedAudit appends the scope_amendment_decided
// chain entry. Best-effort, same posture as the requested entry. A non-nil
// sliceOwnership (an approved decomposition child's #4679 check) is carried
// under slice_ownership; nil leaves the key absent (byte-identical).
func (s *Server) writeScopeAmendmentDecidedAudit(r *http.Request, a *scopeamendment.Amendment, decision string, effectiveAfterApproval, maxFiles *int, sliceOwnership *sliceOwnershipCheck) {
	actorKind := audit.ActorUser
	subject := ""
	if a.DecidedBy != nil {
		subject = *a.DecidedBy
	}
	payloadMap := map[string]any{
		"amendment_id": a.ID.String(),
		"decision":     decision,
		"reason":       a.DecisionReason,
		"decided_by":   subject,
	}
	if effectiveAfterApproval != nil && maxFiles != nil {
		payloadMap["effective_scope_files_after_approval"] = *effectiveAfterApproval
		payloadMap["max_files_changed"] = *maxFiles
	}
	if sliceOwnership != nil {
		payloadMap["slice_ownership"] = sliceOwnership
	}
	payload, _ := json.Marshal(payloadMap)
	stageID := a.StageID
	if _, err := s.cfg.AuditRepo.AppendChained(r.Context(), audit.ChainAppendParams{
		RunID:        a.RunID,
		StageID:      &stageID,
		Timestamp:    time.Now().UTC(),
		Category:     CategoryScopeAmendmentDecided,
		ActorKind:    &actorKind,
		ActorSubject: &subject,
		Payload:      payload,
	}); err != nil {
		s.cfg.Logger.LogAttrs(r.Context(), slog.LevelWarn,
			"scope_amendment_decided audit append failed",
			slog.String("run_id", a.RunID.String()),
			slog.String("amendment_id", a.ID.String()),
			slog.String("error", err.Error()))
	}
}

// writeScopeAmendmentRefusedAudit appends the scope_amendment_refused chain
// entry (#4679). Best-effort: an append failure WARN-logs and never changes
// the outcome — the caller still answers the 409, no row was created at
// request time and the row stays pending at decide time, so a lost audit row
// can never turn a refusal into a success.
func (s *Server) writeScopeAmendmentRefusedAudit(r *http.Request, runID, stageID uuid.UUID, actorKind audit.ActorKind, subject string, payloadMap map[string]any) {
	payload, _ := json.Marshal(payloadMap)
	if _, err := s.cfg.AuditRepo.AppendChained(r.Context(), audit.ChainAppendParams{
		RunID:        runID,
		StageID:      &stageID,
		Timestamp:    time.Now().UTC(),
		Category:     CategoryScopeAmendmentRefused,
		ActorKind:    &actorKind,
		ActorSubject: &subject,
		Payload:      payload,
	}); err != nil {
		s.cfg.Logger.LogAttrs(r.Context(), slog.LevelWarn,
			"scope_amendment_refused audit append failed",
			slog.String("run_id", runID.String()),
			slog.String("error", err.Error()))
	}
}
