package server

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/apitoken"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/captain"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/watchseat"
)

// Officer-of-the-watch seat lifecycle (ADR-151 D1/D2, E116.2 / #5711):
// POST /v0/watch-seats (attach), GET /v0/watch-seats (read) and
// POST /v0/watch-seats/retire, plus the captain-event hook handleCaptainVerb
// calls. The identity and fence are watch_seat_identity.go. Long-form
// contract: backend/internal/server/docs/crew.md § Watch seat (E116.2).

const (
	auditWatchSeatAttached = "watch_seat_attached"

	// watchSeatMaxBodyBytes bounds an attach or retire body.
	watchSeatMaxBodyBytes = 4 << 10
	// watchRetireReasonMax bounds the human retire reason.
	watchRetireReasonMax = 1000
)

type watchSeatAttachRequest struct {
	Repository string `json:"repository"`
	// Grant is required (an empty array is a read-only seat), so a missing
	// field is told apart from an empty one.
	Grant                 *[]string `json:"grant"`
	SpendCapUSD           *float64  `json:"spend_cap_usd"`
	DelayThresholdMinutes *int      `json:"delay_threshold_minutes"`
}

type watchSeatRetireRequest struct {
	Repository string `json:"repository"`
	Reason     string `json:"reason"`
}

// watchSeatView renders a seat. It never carries the token's plaintext.
type watchSeatView struct {
	SeatID                string     `json:"seat_id"`
	SeatSubject           string     `json:"seat_subject"`
	Repository            string     `json:"repository"`
	Generation            int        `json:"generation"`
	Grant                 []string   `json:"grant"`
	SpendCapUSD           *float64   `json:"spend_cap_usd"`
	DelayThresholdMinutes *int       `json:"delay_threshold_minutes"`
	TokenID               string     `json:"token_id"`
	AttachedBy            string     `json:"attached_by"`
	CaptainSubject        string     `json:"captain_subject"`
	CaptainSequence       int64      `json:"captain_sequence"`
	Unproven              bool       `json:"unproven"`
	ProofBasis            string     `json:"proof_basis"`
	AttachedAt            time.Time  `json:"attached_at"`
	RetiredAt             *time.Time `json:"retired_at,omitempty"`
	RetiredReason         string     `json:"retired_reason,omitempty"`
	RetiredBy             string     `json:"retired_by,omitempty"`
}

func renderWatchSeat(s watchseat.Seat) watchSeatView {
	grant := s.Grants
	if grant == nil {
		grant = []string{}
	}
	return watchSeatView{
		SeatID: s.ID, SeatSubject: s.Subject(), Repository: s.Repository, Generation: s.Generation,
		Grant: grant, SpendCapUSD: s.SpendCapUSD, DelayThresholdMinutes: s.DelayThresholdMinutes,
		TokenID: s.TokenID, AttachedBy: s.AttachedBy, CaptainSubject: s.CaptainSubject,
		CaptainSequence: s.CaptainSequence, Unproven: s.Unproven, ProofBasis: s.ProofBasis,
		AttachedAt: s.AttachedAt, RetiredAt: s.RetiredAt, RetiredReason: s.RetiredReason, RetiredBy: s.RetiredBy,
	}
}

type watchSeatAttachResponse struct {
	// Token is the watch bearer, returned ONCE.
	Token string        `json:"token"`
	Seat  watchSeatView `json:"seat"`
}

type watchSeatGetResponse struct {
	Repository string         `json:"repository"`
	Attached   bool           `json:"attached"`
	Seat       *watchSeatView `json:"seat,omitempty"`
}

type watchSeatRetireResponse struct {
	Seat           watchSeatView `json:"seat"`
	AlreadyRetired bool          `json:"already_retired"`
	TokenRevoked   bool          `json:"token_revoked"`
}

// watchSeatsConfigured writes 503 watch_seats_unconfigured when a
// collaborator the lifecycle needs is not wired. The audit repo is required:
// an unrecorded seat must not exist.
func (s *Server) watchSeatsConfigured(w http.ResponseWriter, r *http.Request) bool {
	var missing []string
	if s.cfg.WatchSeatRepo == nil {
		missing = append(missing, "watch_seat_repo")
	}
	if s.cfg.APITokenRepo == nil {
		missing = append(missing, "api_token_repo")
	}
	if s.cfg.AuditRepo == nil {
		missing = append(missing, "audit_repo")
	}
	if s.watchCaptainRead == nil {
		missing = append(missing, "captain_store")
	}
	if len(missing) == 0 {
		return true
	}
	// The missing collaborators ride the MESSAGE: 5xx details are redacted.
	s.writeError(w, r, http.StatusServiceUnavailable, "watch_seats_unconfigured",
		"the watch seat surface is not wired on this deployment; missing: "+strings.Join(missing, ", "), nil)
	return false
}

// decodeWatchBody decodes a bounded, closed JSON body into v.
func (s *Server) decodeWatchBody(w http.ResponseWriter, r *http.Request, v any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, watchSeatMaxBodyBytes)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"request body is not valid JSON, is too large, or contains unknown fields",
			map[string]any{"error": err.Error()})
		return false
	}
	return true
}

func (s *Server) validWatchRepository(w http.ResponseWriter, r *http.Request, repo string) bool {
	if err := watchseat.ValidateRepository(repo); err != nil {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"repository must be <owner>/<name> (segments of A-Z a-z 0-9 . _ -, at most 255 characters)",
			map[string]any{"field": "repository"})
		return false
	}
	return true
}

// watchMemberWrite applies memberWrite-equivalent cookie role-bounding to a
// non-run route: a session with no account is 403 account_unresolved, and
// any member role passes. A bearer is bounded by its own account.
func (s *Server) watchMemberWrite(w http.ResponseWriter, r *http.Request) bool {
	return s.enforceAccount(w, r, memberWrite, &run.Run{})
}

// handleAttachWatchSeat serves POST /v0/watch-seats. Only the sitting
// captain's own human write:approvals BEARER attaches (the interim path,
// recorded unproven); a cookie session is refused until ADR-148 Direction
// (e). The bearer's partition must be the repository's captain partition
// (409 captain_partition_mismatch otherwise; 503
// captain_partition_unavailable when it cannot be resolved; #6207). This is
// the ADR-143 D2 watch_seat_attach site.
func (s *Server) handleAttachWatchSeat(w http.ResponseWriter, r *http.Request) {
	if !s.requireWriteScope(w, r, scopeCaptainWrite) {
		return
	}
	if !s.watchSeatsConfigured(w, r) {
		return
	}
	var req watchSeatAttachRequest
	if !s.decodeWatchBody(w, r, &req) {
		return
	}
	if !s.validWatchRepository(w, r, req.Repository) {
		return
	}
	if req.Grant == nil {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"grant is required: an array of grant names, empty for a read-only seat", map[string]any{"field": "grant"})
		return
	}
	grants := append([]string{}, (*req.Grant)...)
	if err := watchseat.ValidateGrant(grants); err != nil {
		var ge *watchseat.GrantError
		if errors.As(err, &ge) && errors.Is(err, watchseat.ErrGrantDependencyUnmet) {
			s.writeError(w, r, http.StatusBadRequest, "watch_grant_dependency_unmet", err.Error(),
				map[string]any{"grant": ge.Grant, "requires": ge.Requires})
			return
		}
		s.writeError(w, r, http.StatusBadRequest, "validation_failed", err.Error(), map[string]any{"field": "grant"})
		return
	}
	delay := req.DelayThresholdMinutes
	if delay == nil && watchseat.Holds(grants, watchseat.GrantHoldDispatch) {
		d := watchseat.DefaultDelayThresholdMinutes
		delay = &d
	}
	if err := watchseat.ValidateParameters(grants, req.SpendCapUSD, delay); err != nil {
		details := map[string]any{"error": err.Error()}
		var pe *watchseat.ParameterError
		if errors.As(err, &pe) {
			details["field"], details["grant"] = pe.Parameter, pe.Grant
		}
		s.writeError(w, r, http.StatusBadRequest, "validation_failed", err.Error(), details)
		return
	}
	ctx := r.Context()
	id := IdentityFrom(ctx)
	if isAgentSubject(id.Subject) {
		// Refused before any read, so an agent learns nothing about the
		// repository's captain or seat.
		s.writeError(w, r, http.StatusForbidden, "watch_attach_requires_human",
			"only the sitting captain, a human, attaches a watch seat; an agent identity is refused", nil)
		return
	}
	if !s.watchMemberWrite(w, r) {
		return
	}
	if id.TokenID == "" {
		s.writeError(w, r, http.StatusForbidden, "watch_attach_session_not_enabled",
			"a watch seat is attached with the captain's own write:approvals api token; Web UI session attach is not enabled until ADR-148 Direction (e)", nil)
		return
	}
	// The captain record lives in the REPOSITORY's partition (#6207 / Captain
	// ruling D89). Refused before any read or write: a resolution failure
	// never authorizes (503, condition C2), and an attacher whose partition
	// is not the repository's is refused 409 captain_partition_mismatch (C6 /
	// D2), so no seat lands in a partition the repository's captain record
	// and runs are not in.
	part, perr := s.captainRepoPartition(ctx, req.Repository)
	if perr != nil {
		s.writeCaptainPartitionUnavailable(w, r, req.Repository, perr)
		return
	}
	if !captainCallerPartitionSame(id.AccountID, part.AccountID) {
		s.writeCaptainPartitionMismatch(w, r, "watch_seat_attach", req.Repository, id.AccountID, part)
		return
	}
	acct := parseAccountUUID(id.AccountID)
	rec, ok := s.watchAttachCaptain(w, r, id, req.Repository)
	if !ok {
		return
	}
	if !s.watchAttachNoLiveSeat(w, r, id.AccountID, req.Repository) {
		return
	}

	subject, _ := watchseat.SubjectFor(req.Repository)
	var tok *apitoken.Token
	var err error
	if id.AccountID != "" {
		tok, err = s.cfg.APITokenRepo.IssueForAccount(ctx, subject, watchseat.Scopes(), id.AccountID)
	} else {
		tok, err = s.cfg.APITokenRepo.Issue(ctx, subject, watchseat.Scopes())
	}
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "internal_error", "issue the watch token failed",
			map[string]any{internalCauseKey: err.Error()})
		return
	}
	seat, err := s.cfg.WatchSeatRepo.Attach(ctx, watchseat.AttachParams{
		AccountID: id.AccountID, Repository: req.Repository, Grants: grants,
		SpendCapUSD: req.SpendCapUSD, DelayThresholdMinutes: delay, TokenID: tok.ID.String(),
		AttachedBy: id.Subject, CaptainSubject: rec.Subject, CaptainSequence: rec.AssignedSequence,
		Unproven: true, ProofBasis: watchseat.ProofBasisInterimCaptainCredential,
	})
	if errors.Is(err, watchseat.ErrSeatExists) {
		revoked := s.revokeWatchToken(ctx, subject, tok.ID)
		s.writeError(w, r, http.StatusConflict, "watch_seat_exists",
			"a concurrent attach won this repository's watch seat; "+watchRevokeClause(revoked, tok.ID),
			map[string]any{"repository": req.Repository, "token_revoked": revoked})
		return
	}
	if err != nil {
		revoked := s.revokeWatchToken(ctx, subject, tok.ID)
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"record the watch seat failed; "+watchRevokeClause(revoked, tok.ID),
			map[string]any{internalCauseKey: err.Error()})
		return
	}
	// The captain may have changed between the first read and the insert:
	// re-read it, and withdraw a seat attached under a captain who no longer
	// sits (the hook for that change may already have run and missed it).
	rec2, err := s.watchCaptainRead(ctx, acct, req.Repository)
	if err != nil {
		s.withdrawWatchAttach(w, r, seat, http.StatusServiceUnavailable, "watch_attach_captain_unverifiable",
			"the captain record could not be re-read after the attach", err)
		return
	}
	if !watchCaptainCurrent(seat, rec2) {
		s.withdrawWatchAttach(w, r, seat, http.StatusConflict, "watch_attach_captain_changed",
			"the captain changed while the seat was being attached", nil)
		return
	}
	payload, _ := json.Marshal(map[string]any{
		"seat_id": seat.ID, "generation": seat.Generation, "repository": seat.Repository,
		"seat_subject": subject, "token_id": seat.TokenID, "grant": renderWatchSeat(seat).Grant,
		"spend_cap_usd": seat.SpendCapUSD, "delay_threshold_minutes": seat.DelayThresholdMinutes,
		"attached_by": seat.AttachedBy, "captain_subject": seat.CaptainSubject,
		"captain_sequence": seat.CaptainSequence, "unproven": seat.Unproven, "proof_basis": seat.ProofBasis,
	})
	actor := actorKindForSubject(id.Subject)
	if _, err := s.cfg.AuditRepo.AppendGlobalChained(ctx, audit.GlobalChainAppendParams{
		Timestamp: time.Now().UTC(), Category: auditWatchSeatAttached,
		ActorKind: &actor, ActorSubject: &id.Subject, Payload: payload, AccountID: acct,
	}); err != nil {
		// An unrecorded seat must not exist.
		s.withdrawWatchAttach(w, r, seat, http.StatusInternalServerError, "internal_error",
			"record the watch seat attach failed", err)
		return
	}
	s.writeJSON(w, r, http.StatusCreated, watchSeatAttachResponse{Token: tok.PlainText, Seat: renderWatchSeat(seat)})
}

// watchAttachCaptain reads the repository's sitting captain and requires the
// caller to be it: unreadable is 503, vacant 403 watch_attach_requires_captain
// and another subject 403 watch_attach_not_captain.
func (s *Server) watchAttachCaptain(w http.ResponseWriter, r *http.Request, id Identity, repo string) (*captain.Record, bool) {
	rec, err := s.watchCaptainRead(r.Context(), parseAccountUUID(id.AccountID), repo)
	switch {
	case err != nil:
		s.writeError(w, r, http.StatusServiceUnavailable, "watch_attach_captain_unverifiable",
			"the repository's captain record could not be read; retry shortly", map[string]any{internalCauseKey: err.Error()})
		return nil, false
	case rec == nil:
		s.writeError(w, r, http.StatusForbidden, "watch_attach_requires_captain",
			"the repository has no sitting captain; only the sitting captain attaches a watch seat", nil)
		return nil, false
	case rec.Subject != id.Subject:
		s.writeError(w, r, http.StatusForbidden, "watch_attach_not_captain",
			"only the repository's sitting captain attaches a watch seat", nil)
		return nil, false
	}
	return rec, true
}

// watchAttachNoLiveSeat refuses 409 watch_seat_exists over a current live
// seat. A live seat attached under a captain who no longer sits is retired
// (captain_changed) first, and the attach proceeds.
func (s *Server) watchAttachNoLiveSeat(w http.ResponseWriter, r *http.Request, accountID, repo string) bool {
	seat, live, ok := s.watchLiveSeat(w, r, accountID, repo)
	if !ok {
		return false
	}
	if live {
		s.writeError(w, r, http.StatusConflict, "watch_seat_exists",
			"this repository already has a live watch seat; retire it first (POST /v0/watch-seats/retire)",
			map[string]any{"repository": repo, "seat_id": seat.ID, "generation": seat.Generation})
		return false
	}
	return true
}

// watchLiveSeat returns the repository's current live seat. It applies the
// same staleness check as the identity: a live seat whose captain no longer
// sits is retired (captain_changed) and reported as not live. A read failure
// writes 503 and returns ok false.
func (s *Server) watchLiveSeat(w http.ResponseWriter, r *http.Request, accountID, repo string) (watchseat.Seat, bool, bool) {
	ctx := r.Context()
	seat, err := s.cfg.WatchSeatRepo.GetLive(ctx, accountID, repo)
	if errors.Is(err, watchseat.ErrNotFound) {
		return watchseat.Seat{}, false, true
	}
	if err != nil {
		s.writeError(w, r, http.StatusServiceUnavailable, "watch_seat_unverifiable",
			"the watch seat could not be read; retry shortly", map[string]any{internalCauseKey: err.Error()})
		return watchseat.Seat{}, false, false
	}
	rec, err := s.watchCaptainRead(ctx, parseAccountUUID(accountID), repo)
	if err != nil {
		s.writeError(w, r, http.StatusServiceUnavailable, "watch_seat_unverifiable",
			"the repository's captain record could not be read, so the watch seat cannot be verified; retry shortly",
			map[string]any{internalCauseKey: err.Error()})
		return watchseat.Seat{}, false, false
	}
	if !watchCaptainCurrent(seat, rec) {
		out := s.retireWatchSeat(context.WithoutCancel(ctx), seat, watchseat.ReasonCaptainChanged, "system", "", nil)
		if out.RetireErr != nil {
			s.writeError(w, r, http.StatusServiceUnavailable, "watch_seat_unverifiable",
				"a stale watch seat could not be retired; retry shortly", map[string]any{internalCauseKey: out.RetireErr.Error()})
			return watchseat.Seat{}, false, false
		}
		return out.Seat, false, true
	}
	return seat, true, true
}

// revokeWatchToken revokes exactly one watch token and reports whether the
// revoke persisted.
func (s *Server) revokeWatchToken(ctx context.Context, subject string, id uuid.UUID) bool {
	if _, err := s.cfg.APITokenRepo.Revoke(context.WithoutCancel(ctx), id, subject); err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelError, "watch attach: revoke failed",
			slog.String("token_id", id.String()), slog.String("error", err.Error()))
		return false
	}
	return true
}

func watchRevokeClause(revoked bool, id uuid.UUID) string {
	if revoked {
		return "this request's token was revoked"
	}
	return "revoking this request's token " + id.String() + " also failed, so it may still be active: " + watchRevokeRemedy(id)
}

// watchRevokeRemedy names the one path that revokes a watch token after an
// in-server revoke failed. DELETE /v0/tokens/{id} cannot: it revokes only the
// caller's own subject, and the watch token itself is fenced off it.
func watchRevokeRemedy(id uuid.UUID) string {
	return "an operator revokes it by its reviewed id (backend/internal/apitoken/README.md): " +
		"UPDATE api_tokens SET revoked_at = now() WHERE id = '" + id.String() + "' AND revoked_at IS NULL;"
}

// withdrawWatchAttach is an attach's fail-closed exit after the seat row
// exists: it retires the row (attach_withdrawn), revokes exactly its token,
// and refuses with a message stating whether the withdrawal and the revoke
// each persisted (details seat_withdrawn, token_revoked). A failed withdrawal
// leaves the row live, so the message names the retire route that clears it.
func (s *Server) withdrawWatchAttach(w http.ResponseWriter, r *http.Request, seat watchseat.Seat, status int, code, what string, cause error) {
	out := s.retireWatchSeat(context.WithoutCancel(r.Context()), seat, watchseat.ReasonAttachWithdrawn,
		IdentityFrom(r.Context()).Subject, what, nil)
	tid, _ := uuid.Parse(seat.TokenID)
	withdrawn := out.RetireErr == nil
	msg := what + "; the seat was withdrawn and " + watchRevokeClause(out.TokenRevoked, tid)
	if !withdrawn {
		msg = what + "; withdrawing the seat also failed, so seat " + seat.ID +
			" may still be live: retire it (POST /v0/watch-seats/retire), and " + watchRevokeClause(out.TokenRevoked, tid)
	}
	details := map[string]any{"repository": seat.Repository, "seat_id": seat.ID,
		"seat_withdrawn": withdrawn, "token_revoked": out.TokenRevoked}
	if cause != nil {
		details[internalCauseKey] = cause.Error()
	}
	s.writeError(w, r, status, code, msg, details)
}

// handleGetWatchSeat serves GET /v0/watch-seats?repository=: the live seat
// (never its token) or attached false. A stale seat is retired first. A
// run-bound agent token is refused before any read: the seat record names
// the grant and the token id, which the run-bound audit feed withholds.
func (s *Server) handleGetWatchSeat(w http.ResponseWriter, r *http.Request) {
	if !s.requireWriteScope(w, r, "read:runs") {
		return
	}
	if isRunBoundSubject(IdentityFrom(r.Context()).Subject) {
		s.writeError(w, r, http.StatusForbidden, "run_token_forbidden",
			"a run-bound agent token may not read the watch seat record; it names the seat's grant and token id", nil)
		return
	}
	if !s.watchSeatsConfigured(w, r) {
		return
	}
	repo := r.URL.Query().Get("repository")
	if !s.validWatchRepository(w, r, repo) {
		return
	}
	if !s.enforceRepoVisibility(w, r, repo) {
		return
	}
	seat, live, ok := s.watchLiveSeat(w, r, IdentityFrom(r.Context()).AccountID, repo)
	if !ok {
		return
	}
	out := watchSeatGetResponse{Repository: repo, Attached: live}
	if live {
		v := renderWatchSeat(seat)
		out.Seat = &v
	}
	s.writeJSON(w, r, http.StatusOK, out)
}

// handleRetireWatchSeat serves POST /v0/watch-seats/retire. Retirement is a
// stop: any human credential the route accepts, a cookie session included
// (ADR-151 D1, ADR-148 D5). Holds and stops are untouched.
func (s *Server) handleRetireWatchSeat(w http.ResponseWriter, r *http.Request) {
	if !s.requireWriteScope(w, r, "write:runs") {
		return
	}
	if !s.watchSeatsConfigured(w, r) {
		return
	}
	var req watchSeatRetireRequest
	if !s.decodeWatchBody(w, r, &req) {
		return
	}
	if !s.validWatchRepository(w, r, req.Repository) {
		return
	}
	reason := strings.TrimSpace(req.Reason)
	if reason == "" || len(reason) > watchRetireReasonMax {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"reason is required (1-1000 characters)", map[string]any{"field": "reason"})
		return
	}
	id := IdentityFrom(r.Context())
	if isAgentSubject(id.Subject) {
		s.writeError(w, r, http.StatusForbidden, "watch_retire_requires_human",
			"a watch seat is retired by a human; an agent identity is refused", nil)
		return
	}
	if !s.watchMemberWrite(w, r) {
		return
	}
	seat, err := s.cfg.WatchSeatRepo.GetLive(r.Context(), id.AccountID, req.Repository)
	if errors.Is(err, watchseat.ErrNotFound) {
		s.writeError(w, r, http.StatusNotFound, "watch_seat_not_attached",
			"this repository has no live watch seat", map[string]any{"repository": req.Repository})
		return
	}
	if err != nil {
		s.writeError(w, r, http.StatusServiceUnavailable, "watch_seat_unverifiable",
			"the watch seat could not be read; retry shortly", map[string]any{internalCauseKey: err.Error()})
		return
	}
	out := s.retireWatchSeat(context.WithoutCancel(r.Context()), seat, watchseat.ReasonRetiredByHuman, id.Subject, reason, nil)
	if out.RetireErr != nil {
		tid, _ := uuid.Parse(seat.TokenID)
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"retire the watch seat failed; "+strings.Replace(watchRevokeClause(out.TokenRevoked, tid), "this request's token", "the seat's token", 1),
			map[string]any{internalCauseKey: out.RetireErr.Error(), "token_revoked": out.TokenRevoked})
		return
	}
	s.writeJSON(w, r, http.StatusOK, watchSeatRetireResponse{
		Seat: renderWatchSeat(out.Seat), AlreadyRetired: out.AlreadyRetired, TokenRevoked: out.TokenRevoked,
	})
}

// retireWatchSeatOnCaptainChange is the eager captain hook: after a
// captain_assigned, captain_claimed or captain_relinquished entry at
// eventSequence, it retires the repository's live seat ONLY when the seat was
// attached under an earlier captain record (captain_sequence below the
// event), revokes exactly that seat's token and appends watch_seat_retired.
// It runs on a context detached from request cancellation and is
// best-effort: a failure is logged, never alters the captain response, and
// the lazy per-request check retires the seat on its next request.
func (s *Server) retireWatchSeatOnCaptainChange(ctx context.Context, accountID, repo, category string, eventSequence int64) {
	switch category {
	case captain.CategoryAssigned, captain.CategoryClaimed, captain.CategoryRelinquished:
	default:
		return
	}
	if s.cfg.WatchSeatRepo == nil || s.cfg.APITokenRepo == nil {
		return
	}
	ctx = context.WithoutCancel(ctx)
	seat, err := s.cfg.WatchSeatRepo.RetireLive(ctx, accountID, repo, eventSequence,
		watchseat.RetireParams{Reason: category, By: "system"})
	switch {
	case err == nil:
		s.completeWatchSeatRetirement(ctx, watchRetireOutcome{Seat: seat, Retired: true}, "system",
			map[string]any{"captain_event_sequence": eventSequence})
	case errors.Is(err, watchseat.ErrNotFound), errors.Is(err, watchseat.ErrSeatNewerThanEvent):
	default:
		s.cfg.Logger.LogAttrs(ctx, slog.LevelError, "watch seat captain hook: retire failed; the lazy check backstops it",
			slog.String("repo", repo), slog.String("category", category), slog.String("error", err.Error()))
	}
}
