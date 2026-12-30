package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/captainrequest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/firstofficer"
	"github.com/kuhlman-labs/fishhawk/backend/internal/hostdispatcher"
	"github.com/kuhlman-labs/fishhawk/backend/internal/identity"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/watchseat"
)

// This file is the captain-request REST layer (ADR-159 D2, D3, D5, D6;
// #5934): the shared guards, the fixed 404, the error mapping, the D6
// response choke point, and the raise, list and read handlers. The answer,
// withdraw and dismiss handlers are in captain_request_answer.go. The
// captainrequest.Desk performs no authorization: every eligibility decision
// is made here, in the request that commits.
//
// ONE guard ladder on every mutation route (approval condition D5):
//
//	refuseCaptainRequestIdentity -> refuseAgentCaptainRequestReply (answer,
//	dismiss) -> enforceAccount(memberWrite, &run.Run{}) -> requireWriteScope
//	-> captainRequestTarget ({id} routes) -> bounded body read.

// CategoryCaptainRequestRefused is the global-chain row both refusal guards
// append (audit.KnownCategories). It is NOT a captainrequest.AllCategories
// member, so the Desk fold, rebuild and the audit-feed containment never read
// it. Its payload carries no caller-controlled value.
const CategoryCaptainRequestRefused = "captain_request_refused"

// Captain-request error codes this layer adds to captainrequest.Code's.
const (
	codeCaptainRequestIdentityRefused = "captain_request_identity_refused"
	codeCaptainRequestRequiresHuman   = "captain_request_requires_human"
	codeCaptainRequestsUnconfigured   = "captain_requests_unconfigured"
	codeCaptainRequestBodyTooLarge    = "captain_request_body_too_large"
	codeCaptainUnavailable            = "captain_unavailable"
)

// The refused_actor values a captain_request_refused row carries.
// refusedActorRunToken ("run_token") is crewmessage.go's and
// refusedActorAgentToken ("agent_token") concern_human_only.go's.
const (
	refusedActorFirstOfficerSeat = "first_officer_seat"
	refusedActorWatchSeat        = "watch_seat"
	refusedActorHostDispatcher   = "host_dispatcher"
)

// The fixed verb labels a refusal row records.
const (
	captainRequestVerbRaise    = "raise"
	captainRequestVerbList     = "list"
	captainRequestVerbRead     = "read"
	captainRequestVerbAnswer   = "answer"
	captainRequestVerbWithdraw = "withdraw"
	captainRequestVerbDismiss  = "dismiss"
)

// Body bounds (approval condition D4). Each is applied with
// http.MaxBytesReader BEFORE utf8.Valid and any JSON decode; an oversized
// body answers 413 captain_request_body_too_large and appends nothing.
const (
	// captainRequestRaiseBodyMax bounds a raise body. The D1 field bounds sum
	// well under it (README.md § Defaults).
	captainRequestRaiseBodyMax = 64 << 10
	// captainRequestReplyBodyMax bounds an answer, withdraw or dismiss body:
	// three short members under Limits.ReasonMax runes each.
	captainRequestReplyBodyMax = 8 << 10
)

// captainRequestNotFoundMessage is the ONE 404 message. An unknown ID, a
// malformed ID, a qualifier naming another repository, another account's
// request and an invisible repository all answer this byte-identical body,
// which echoes nothing from the request.
const captainRequestNotFoundMessage = "captain request not found"

// writeCaptainRequestNotFound writes the fixed 404.
func (s *Server) writeCaptainRequestNotFound(w http.ResponseWriter, r *http.Request) {
	s.writeError(w, r, http.StatusNotFound, captainrequest.CodeNotFound, captainRequestNotFoundMessage, nil)
}

// captainRequestConfigured answers 503 when no Desk is wired.
func (s *Server) captainRequestConfigured(w http.ResponseWriter, r *http.Request) bool {
	if s.cfg.CaptainRequestDesk == nil {
		s.writeError(w, r, http.StatusServiceUnavailable, codeCaptainRequestsUnconfigured,
			"captain requests are not configured on this server", nil)
		return false
	}
	return true
}

// refuseCaptainRequestIdentity is the FIRST check on every captain-request
// route, before scope, path parse, body read or any Desk read (ADR-159 D2,
// D3). It refuses the run-bound, first-officer-seat, watch-seat and
// host-dispatcher identities with 403 captain_request_identity_refused and
// one captain_request_refused row. It does NOT refuse an operator agent:
// operator agents may raise, list, read and withdraw (K5), and are refused on
// answer and dismiss by refuseAgentCaptainRequestReply.
func (s *Server) refuseCaptainRequestIdentity(w http.ResponseWriter, r *http.Request, id Identity, verb string) bool {
	actor := captainRequestRefusedActor(id.Subject)
	if actor == "" {
		return false
	}
	s.appendCaptainRequestRefused(r, id, actor, codeCaptainRequestIdentityRefused, verb)
	s.writeError(w, r, http.StatusForbidden, codeCaptainRequestIdentityRefused,
		"this identity may not use the captain-request routes",
		map[string]any{"refused_actor": actor})
	return true
}

// Attention omits the supplemental read for these subjects without refusing
// the parked queue or appending a refusal.
func captainRequestRefusedActor(subject string) string {
	switch {
	case isRunBoundSubject(subject):
		return refusedActorRunToken
	case firstofficer.IsSeatSubject(subject):
		return refusedActorFirstOfficerSeat
	case watchseat.IsSubject(subject):
		return refusedActorWatchSeat
	case hostdispatcher.IsSubject(subject):
		return refusedActorHostDispatcher
	default:
		return ""
	}
}

// appendCaptainRequestRefused appends one captain_request_refused row to the
// caller account's global chain. The actor kind is HARD-CODED agent, the way
// appendCrewEscalationDecisionRefused records it (approval condition D2):
// actorKindForSubject would classify mcp:run:* as user. The payload is the
// refused actor class, the code, the method and the fixed verb label; no
// caller-controlled value. Best-effort: an append failure is logged and the
// refusal still answers 403.
func (s *Server) appendCaptainRequestRefused(r *http.Request, id Identity, refusedActor, code, verb string) {
	if s.cfg.AuditRepo == nil {
		return
	}
	payload, _ := json.Marshal(captainRequestRefusedPayload(refusedActor, code, r.Method, verb))
	ctx := context.WithoutCancel(r.Context())
	actor := audit.ActorAgent
	subject := id.Subject
	if _, err := s.cfg.AuditRepo.AppendGlobalChained(ctx, audit.GlobalChainAppendParams{
		Timestamp: time.Now().UTC(), Category: CategoryCaptainRequestRefused,
		ActorKind: &actor, ActorSubject: &subject, Payload: payload,
		AccountID: identityAccountID(ctx),
	}); err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "captain request refusal: audit append failed",
			slog.String("refused_actor", refusedActor), slog.String("code", code), slog.String("error", err.Error()))
	}
}

// captainRequestRefusedPayload is the refusal row's payload: four fixed-set
// values, none caller-controlled.
func captainRequestRefusedPayload(refusedActor, code, method, verb string) map[string]any {
	return map[string]any{
		"refused_actor": refusedActor,
		"code":          code,
		"method":        method,
		"verb":          verb,
	}
}

// captainRequestMutationGuards runs the shared rungs after the identity
// guard(s) on raise, answer, withdraw and dismiss: enforceAccount at
// memberWrite (K4: an accountless or de-tenanted session is 403
// account_unresolved with nothing appended), then the scope, then the Desk.
func (s *Server) captainRequestMutationGuards(w http.ResponseWriter, r *http.Request, scope string) bool {
	if !s.enforceAccount(w, r, memberWrite, &run.Run{}) {
		return false
	}
	if !s.requireWriteScope(w, r, scope) {
		return false
	}
	return s.captainRequestConfigured(w, r)
}

// captainRequestTarget resolves an {id} route's target BEFORE any body read:
// the required ?repository= qualifier (400 validation_failed), the ID, and
// the caller's visibility of the repository. A malformed ID and an invisible
// repository both write the fixed 404; the Desk answers the same 404 for an
// unknown ID, a qualifier mismatch and another account's request. A filter
// fault is 503.
func (s *Server) captainRequestTarget(w http.ResponseWriter, r *http.Request) (string, captainrequest.ID, bool) {
	repo := r.URL.Query().Get("repository")
	if repo == "" {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"the repository query parameter is required", map[string]any{"field": "repository"})
		return "", captainrequest.ID{}, false
	}
	id, err := captainrequest.ParseID(r.PathValue("id"))
	if err != nil {
		s.writeCaptainRequestNotFound(w, r)
		return "", captainrequest.ID{}, false
	}
	filter, ok := s.requestRepoFilter(w, r)
	if !ok {
		return "", captainrequest.ID{}, false
	}
	visible, err := filter.allows(r.Context(), repo)
	if err != nil {
		s.writeRepoFilterUnavailable(w, r)
		return "", captainrequest.ID{}, false
	}
	if !visible {
		s.writeCaptainRequestNotFound(w, r)
		return "", captainrequest.ID{}, false
	}
	return repo, id, true
}

// readCaptainRequestBody reads a body bounded by max (approval condition D4).
// An oversized body answers 413; a read fault 400.
func (s *Server) readCaptainRequestBody(w http.ResponseWriter, r *http.Request, max int64) ([]byte, bool) {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, max))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			s.writeError(w, r, http.StatusRequestEntityTooLarge, codeCaptainRequestBodyTooLarge,
				"request body exceeds "+strconv.FormatInt(max, 10)+" bytes", map[string]any{"limit_bytes": max})
			return nil, false
		}
		s.writeError(w, r, http.StatusBadRequest, "invalid_body", "could not read the request body", nil)
		return nil, false
	}
	return raw, true
}

// captainRequestErrorStatus maps a captainrequest wire code to its status.
// CodeDuplicateID is 500 DELIBERATELY: it is a rebuild-only sentinel, so
// reaching a route means the chain is corrupt, an operator matter rather than
// a client error. An unknown code is 500.
func captainRequestErrorStatus(code string) int {
	switch code {
	case captainrequest.CodeInvalid, captainrequest.CodeIDNotSettable,
		captainrequest.CodePredicateMet, captainrequest.CodeReferenceNotFound,
		captainrequest.CodeListTooBroad:
		return http.StatusUnprocessableEntity
	case captainrequest.CodeNotFound:
		return http.StatusNotFound
	case captainrequest.CodeClosed, captainrequest.CodeCapReached, captainrequest.CodeTopicOpen:
		return http.StatusConflict
	case captainrequest.CodeNotRaiser:
		return http.StatusForbidden
	}
	return http.StatusInternalServerError
}

// captainRequestErrorMessages are fixed per code: no error body echoes request
// text or the Desk's internal message.
var captainRequestErrorMessages = map[string]string{
	captainrequest.CodeInvalid:           "the captain request body breaks a field rule",
	captainrequest.CodeIDNotSettable:     "id is server-assigned and may not be set",
	captainrequest.CodePredicateMet:      "a retirement predicate already holds",
	captainrequest.CodeReferenceNotFound: "a referenced run, campaign or request does not exist in this account and repository",
	captainrequest.CodeClosed:            "the captain request is already closed",
	captainrequest.CodeCapReached:        "the open captain-request cap for this subject and repository is reached",
	captainrequest.CodeTopicOpen:         "an open captain request already has this topic; name it in supersedes to replace it",
	captainrequest.CodeNotRaiser:         "only the raising subject may withdraw this captain request",
	captainrequest.CodeListTooBroad:      "the list matches too many captain requests; narrow it with state, kind, repository or raised_by",
}

// writeCaptainRequestError maps a Desk error to its response. A field error
// carries only its field and rule; nothing echoes request text.
func (s *Server) writeCaptainRequestError(w http.ResponseWriter, r *http.Request, err error) {
	code := captainrequest.Code(err)
	status := captainRequestErrorStatus(code)
	switch {
	case code == captainrequest.CodeNotFound:
		s.writeCaptainRequestNotFound(w, r)
		return
	case status == http.StatusInternalServerError:
		s.cfg.Logger.LogAttrs(r.Context(), slog.LevelError, "captain request: desk failure",
			slog.String("code", code), slog.String("error", err.Error()))
		s.writeError(w, r, status, "internal_error", "captain request operation failed", nil)
		return
	}
	var details map[string]any
	var fe *captainrequest.FieldError
	if errors.As(err, &fe) {
		details = map[string]any{"field": fe.Field, "rule": fe.Rule}
	}
	if code == captainrequest.CodeListTooBroad {
		details = map[string]any{"narrow_by": []string{"state", "kind", "repository", "raised_by"}}
	}
	s.writeError(w, r, status, code, captainRequestErrorMessages[code], details)
}

// ---- D6 response choke point -------------------------------------------

// captainRequestSeatLabel marks the raiser's seat label as self-declared: no
// authorization decision reads it.
type captainRequestSeatLabel struct {
	Value        string `json:"value"`
	SelfDeclared bool   `json:"self_declared"`
}

// captainRequestResponse is the structured record a SESSION credential
// receives: every record field, the terminal record included.
type captainRequestResponse struct {
	Reference         string                           `json:"reference"`
	Repository        string                           `json:"repository"`
	ID                string                           `json:"id"`
	Kind              captainrequest.Kind              `json:"kind"`
	State             captainrequest.State             `json:"state"`
	Stale             bool                             `json:"stale"`
	RaisedBy          string                           `json:"raised_by"`
	RaisedByActorKind string                           `json:"raised_by_actor_kind"`
	RaisedAt          time.Time                        `json:"raised_at"`
	Question          string                           `json:"question,omitempty"`
	Step              string                           `json:"step,omitempty"`
	Options           []captainrequest.PayloadOption   `json:"options,omitempty"`
	Command           string                           `json:"command,omitempty"`
	Detail            string                           `json:"detail,omitempty"`
	Blocks            []captainrequest.Block           `json:"blocks,omitempty"`
	RetireWhen        []captainrequest.RetirePredicate `json:"retire_when,omitempty"`
	Topic             string                           `json:"topic,omitempty"`
	Supersedes        string                           `json:"supersedes,omitempty"`
	SeatLabel         *captainRequestSeatLabel         `json:"seat_label,omitempty"`
	ClosedAt          *time.Time                       `json:"closed_at,omitempty"`
	ClosedBy          string                           `json:"closed_by,omitempty"`
	ClosedByActorKind string                           `json:"closed_by_actor_kind,omitempty"`
	Answer            *captainrequest.AnsweredPayload  `json:"answer,omitempty"`
	Withdrawal        *captainrequest.WithdrawnPayload `json:"withdrawal,omitempty"`
	Dismissal         *captainrequest.DismissedPayload `json:"dismissal,omitempty"`
	Retirement        *captainrequest.RetiredPayload   `json:"retirement,omitempty"`
	OpenBlocks        *int                             `json:"open_blocks,omitempty"`
	Collapsed         bool                             `json:"collapsed,omitempty"`
}

// captainRequestAgentResponse is what EVERY non-session credential receives
// (ADR-159 D6): the request ONLY as captainrequest.View output, with only
// server-derived members beside it. On an answer or a dismissal the D3 echo
// (credential kind, confirmation mark and flags) rides beside the View
// (approval condition D3): server-derived metadata, not raiser or answer text.
// CROSS-MODULE WIRE CONTRACT: httpclient.CaptainRequestResponse (#5939).
type captainRequestAgentResponse struct {
	Request        captainrequest.AgentView `json:"request"`
	OpenBlocks     *int                     `json:"open_blocks,omitempty"`
	Collapsed      bool                     `json:"collapsed,omitempty"`
	CredentialKind string                   `json:"credential_kind,omitempty"`
	Confirmed      *bool                    `json:"confirmed,omitempty"`
	Flags          *captainrequest.Flags    `json:"flags,omitempty"`
}

// captainRequestEcho is the server-derived context a response carries.
type captainRequestEcho struct {
	Expanded   bool
	Collapsed  bool
	OpenBlocks *int
}

// captainRequestSession reports whether the caller's credential is a session:
// the ONE switch between the structured record and the D6 envelope form.
func captainRequestSession(id Identity) bool {
	return approvalCredentialKind(id) == identity.CredentialSession
}

// captainRequestBody is the D6 choke point for one request: a session
// credential gets captainRequestResponse, every other credential the View
// form.
func (s *Server) captainRequestBody(id Identity, req *captainrequest.Request, echo captainRequestEcho, now time.Time) any {
	limits := s.cfg.CaptainRequestDesk.Limits()
	if !captainRequestSession(id) {
		out := captainRequestAgentResponse{
			Request:    captainrequest.View(req, echo.Expanded, now, limits),
			OpenBlocks: echo.OpenBlocks,
			Collapsed:  echo.Collapsed,
		}
		switch {
		case req.Answered != nil:
			c, f := req.Answered.Confirmed, req.Answered.Flags
			out.CredentialKind, out.Confirmed, out.Flags = req.Answered.CredentialKind, &c, &f
		case req.Dismissed != nil:
			c, f := req.Dismissed.Confirmed, req.Dismissed.Flags
			out.CredentialKind, out.Confirmed, out.Flags = req.Dismissed.CredentialKind, &c, &f
		}
		return out
	}
	raised := req.Raised
	out := captainRequestResponse{
		Reference: captainrequest.QualifiedRef(req.Repository(), req.ID()), Repository: req.Repository(),
		ID: req.ID().String(), Kind: raised.Kind, State: req.State,
		Stale:    req.Stale(now, limits.StaleAge),
		RaisedBy: req.RaisedBySubject, RaisedByActorKind: req.RaisedByActorKind, RaisedAt: req.RaisedAt,
		Question: raised.Question, Step: raised.Step, Options: raised.Options, Command: raised.Command,
		Detail: raised.Detail, Blocks: raised.Blocks, RetireWhen: raised.RetireWhen, Topic: raised.Topic,
		Supersedes: raised.Supersedes,
		Answer:     req.Answered, Withdrawal: req.Withdrawn, Dismissal: req.Dismissed, Retirement: req.Retired,
		OpenBlocks: echo.OpenBlocks, Collapsed: echo.Collapsed,
	}
	if raised.SeatLabel != "" {
		out.SeatLabel = &captainRequestSeatLabel{Value: raised.SeatLabel, SelfDeclared: true}
	}
	if req.Terminal != nil {
		at := req.Terminal.At
		out.ClosedAt, out.ClosedBy, out.ClosedByActorKind = &at, req.Terminal.ActorSubject, req.Terminal.ActorKind
	}
	return out
}

// writeCaptainRequest writes one request through the D6 choke point.
func (s *Server) writeCaptainRequest(w http.ResponseWriter, r *http.Request, status int, req *captainrequest.Request, echo captainRequestEcho) {
	s.writeJSON(w, r, status, s.captainRequestBody(IdentityFrom(r.Context()), req, echo, time.Now()))
}

const escalationCompletenessNotice = "Escalations with decision_record_id, issue_ref outside owner/name#<n>, or run_id without a resolvable repository are omitted."

// CROSS-MODULE WIRE CONTRACT: httpclient.ListCaptainRequestsResult (#5939).
type captainRequestListResponse struct {
	Items                        []any  `json:"items"`
	NextCursor                   string `json:"next_cursor,omitempty"`
	ClosedEscalationCount        int    `json:"closed_escalation_count"`
	EscalationsTruncated         bool   `json:"escalations_truncated"`
	EscalationCompletenessNotice string `json:"escalation_completeness_notice"`
}

// Keep the response allowlist independent of mailbox and sort fields.
// CROSS-MODULE WIRE CONTRACT: httpclient.EscalationAnchor (#5939).
type escalationAnchor struct {
	RunID      string `json:"run_id,omitempty"`
	Repository string `json:"repository,omitempty"`
	IssueRef   string `json:"issue_ref,omitempty"`
}

// CROSS-MODULE WIRE CONTRACT: httpclient.EscalationReference (#5939).
type escalationReference struct {
	SentSequence int64            `json:"sent_sequence"`
	SenderRole   string           `json:"sender_role"`
	Anchor       escalationAnchor `json:"anchor"`
	AgeSeconds   int64            `json:"age_seconds"`
}

func listedEscalation(e *captainrequest.Escalation, asOf time.Time) escalationReference {
	return escalationReference{
		SentSequence: e.SentSequence, SenderRole: string(e.SenderRole),
		Anchor:     escalationAnchor{RunID: e.Anchor.RunID, Repository: e.Anchor.Repository, IssueRef: e.Anchor.IssueRef},
		AgeSeconds: max(0, int64(asOf.Sub(e.SentAt)/time.Second)),
	}
}

func (s *Server) listedRequest(id Identity, l captainrequest.Listed, asOf time.Time) any {
	return s.captainRequestBody(id, l.Request, captainRequestEcho{OpenBlocks: &l.OpenBlocks}, asOf)
}

// writeCaptainRequestList uses the membership instant for both variants.
func (s *Server) writeCaptainRequestList(w http.ResponseWriter, r *http.Request, page captainrequest.ListResult, next string) {
	id := IdentityFrom(r.Context())
	items := make([]any, 0, len(page.Items))
	for _, l := range page.Items {
		if e := l.Escalation; e != nil {
			items = append(items, listedEscalation(e, page.AsOf))
			continue
		}
		items = append(items, s.listedRequest(id, l, page.AsOf))
	}
	s.writeJSON(w, r, http.StatusOK, captainRequestListResponse{
		Items: items, NextCursor: next, ClosedEscalationCount: page.ClosedEscalationCount,
		EscalationsTruncated: page.EscalationsTruncated, EscalationCompletenessNotice: escalationCompletenessNotice,
	})
}

// ---- raise, list, read --------------------------------------------------

// handleRaiseCaptainRequest is POST /v0/captain-requests (ADR-159 D2). The
// raiser needs write:stages and visibility of the repository named in the
// body (403 repo_forbidden). seat_label is read by no authorization decision.
// 201 on a new request; 200 with collapsed true when the raise collapsed into
// an open request (D4).
func (s *Server) handleRaiseCaptainRequest(w http.ResponseWriter, r *http.Request) {
	id := IdentityFrom(r.Context())
	if s.refuseCaptainRequestIdentity(w, r, id, captainRequestVerbRaise) {
		return
	}
	if !s.captainRequestMutationGuards(w, r, "write:stages") {
		return
	}
	raw, ok := s.readCaptainRequestBody(w, r, captainRequestRaiseBodyMax)
	if !ok {
		return
	}
	desk := s.cfg.CaptainRequestDesk
	in, err := desk.Limits().ParseRaise(raw)
	if err != nil {
		s.writeCaptainRequestError(w, r, err)
		return
	}
	filter, ok := s.requestRepoFilter(w, r)
	if !ok {
		return
	}
	if !s.repoVisibleOr403(w, r, filter, in.Repository) {
		return
	}
	res, err := desk.Raise(r.Context(), captainrequest.RaiseParams{
		AccountID: identityAccountID(r.Context()),
		Actor: captainrequest.Actor{
			Subject: id.Subject, Kind: actorKindForSubject(id.Subject), CredentialKind: approvalCredentialKind(id),
		},
		Input: in,
	})
	if err != nil {
		s.writeCaptainRequestError(w, r, err)
		return
	}
	status := http.StatusCreated
	if res.Collapsed {
		status = http.StatusOK
	}
	s.writeCaptainRequest(w, r, status, res.Request, captainRequestEcho{Expanded: true, Collapsed: res.Collapsed})
}

// Record visibility failures at lookup time, before transaction cleanup can
// replace the error. A nil account selects only untenanted rows.
func captainListParams(ctx context.Context, filter *repoFilter, visibilityFault func(error)) captainrequest.ListParams {
	return captainrequest.ListParams{
		Account: identityAccountID(ctx), State: string(captainrequest.StateOpen),
		Visible: func(ctx context.Context, repository string) (bool, error) {
			ok, err := filter.allows(ctx, repository)
			if err != nil {
				visibilityFault(err)
			}
			return ok, err
		},
	}
}

// handleListCaptainRequests is GET /v0/captain-requests (ADR-159 D5):
// tenant-scoped to the caller's account (never AnyAccount), visibility
// applied before both list limits, the D5 order, and bounded offset
// pagination. It appends nothing.
func (s *Server) handleListCaptainRequests(w http.ResponseWriter, r *http.Request) {
	id := IdentityFrom(r.Context())
	if s.refuseCaptainRequestIdentity(w, r, id, captainRequestVerbList) {
		return
	}
	if !s.requireWriteScope(w, r, "read:audit") || !s.captainRequestConfigured(w, r) {
		return
	}
	q := r.URL.Query()
	state := q.Get("state")
	if state == "" {
		state = string(captainrequest.StateOpen)
	}
	if state != captainrequest.ListStateClosed && state != captainrequest.ListStateAll && !captainrequest.State(state).Valid() {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"state must be a captain-request state, closed or all", map[string]any{"field": "state"})
		return
	}
	kind := captainrequest.Kind(q.Get("kind"))
	if kind != "" && !kind.Valid() {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"kind must be decision or action", map[string]any{"field": "kind"})
		return
	}
	limit, err := parseLimit(q.Get("limit"), captainrequest.ListPageDefault, captainrequest.ListPageMax)
	if err != nil {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed", err.Error(), map[string]any{"field": "limit"})
		return
	}
	offset, err := decodeOffsetCursor(q.Get("cursor"))
	if err != nil {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed", err.Error(), map[string]any{"field": "cursor"})
		return
	}
	filter, ok := s.requestRepoFilter(w, r)
	if !ok {
		return
	}
	repo := q.Get("repository")
	if repo != "" && !s.repoVisibleOr403(w, r, filter, repo) {
		return
	}
	var visErr error
	params := captainListParams(r.Context(), filter, func(err error) { visErr = err })
	params.Repository, params.Kind, params.RaisedBy, params.State = repo, kind, q.Get("raised_by"), state
	result, err := s.cfg.CaptainRequestDesk.List(r.Context(), params)
	if visErr != nil {
		s.writeRepoFilterUnavailable(w, r)
		return
	}
	if err != nil {
		s.writeCaptainRequestError(w, r, err)
		return
	}
	captainrequest.SortListed(result.Items)
	var next string
	result.Items, next = pageOffset(result.Items, offset, limit)
	s.writeCaptainRequestList(w, r, result, next)
}

// captainRequestPollInterval is the read route's re-poll period while a wait
// is outstanding.
const captainRequestPollInterval = time.Second

// handleGetCaptainRequest is GET /v0/captain-requests/{id}?repository= with
// an optional bounded wait (integer seconds, default 0, clamped to
// Limits.WaitMax). While the request is open and the wait and the request
// context allow, it re-reads the chain every second. It appends nothing.
func (s *Server) handleGetCaptainRequest(w http.ResponseWriter, r *http.Request) {
	id := IdentityFrom(r.Context())
	if s.refuseCaptainRequestIdentity(w, r, id, captainRequestVerbRead) {
		return
	}
	if !s.requireWriteScope(w, r, "read:audit") || !s.captainRequestConfigured(w, r) {
		return
	}
	repo, reqID, ok := s.captainRequestTarget(w, r)
	if !ok {
		return
	}
	desk := s.cfg.CaptainRequestDesk
	wait, ok := s.captainRequestWait(w, r, desk.Limits().WaitMax)
	if !ok {
		return
	}
	ctx := r.Context()
	deadline := time.Now().Add(wait)
	for {
		req, err := desk.Get(ctx, identityAccountID(ctx), repo, reqID)
		if err != nil {
			s.writeCaptainRequestError(w, r, err)
			return
		}
		remaining := time.Until(deadline)
		if !req.Open() || remaining <= 0 {
			s.writeCaptainRequest(w, r, http.StatusOK, req, captainRequestEcho{Expanded: true})
			return
		}
		t := time.NewTimer(min(captainRequestPollInterval, remaining))
		select {
		case <-ctx.Done():
			t.Stop()
			s.writeCaptainRequest(w, r, http.StatusOK, req, captainRequestEcho{Expanded: true})
			return
		case <-t.C:
		}
	}
}

// captainRequestWait parses ?wait=: absent is 0; a non-integer or negative
// value is 400; a value above max is clamped to max.
func (s *Server) captainRequestWait(w http.ResponseWriter, r *http.Request, max time.Duration) (time.Duration, bool) {
	raw := r.URL.Query().Get("wait")
	if raw == "" {
		return 0, true
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"wait must be a non-negative integer number of seconds", map[string]any{"field": "wait"})
		return 0, false
	}
	d := time.Duration(n) * time.Second
	if d > max {
		d = max
	}
	return d, true
}
