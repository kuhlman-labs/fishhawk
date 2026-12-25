package server

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"unicode/utf8"

	"github.com/kuhlman-labs/fishhawk/backend/internal/captainrequest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/identity"
)

// This file holds the captain-request terminal routes (ADR-159 D3, D4;
// #5934): answer, withdraw and dismiss, the agent refusal on answer and
// dismiss, the strict reply-body parser and the server-side derivations of
// the credential kind, the not-sitting-captain flag and the confirmation
// mark. Nothing a caller sends sets any of the three.

// captainRequestConfirmationHeader carries the client-asserted confirmation
// mark (ADR-159 D3). It confers nothing.
const captainRequestConfirmationHeader = "X-Fishhawk-Confirmation"

// The two honoured confirmation values: web_ui only on a session credential,
// cli_terminal_prompt only on a non-session token.
const (
	captainRequestConfirmWebUI = "web_ui"
	captainRequestConfirmCLI   = "cli_terminal_prompt"
)

// refuseAgentCaptainRequestReply refuses every agent identity the identity
// guard let through (operator agents, K5) on answer and dismiss, with 403
// captain_request_requires_human and one captain_request_refused row. It runs
// after refuseCaptainRequestIdentity and before enforceAccount, the scope,
// the path parse and the body read. It is the ONLY captain-request function
// that calls isAgentSubject, registered under ADR-143 D2 exclusion (v)
// (human_only_actions.go): ADR-159 D3 states the credential kind and channel.
func (s *Server) refuseAgentCaptainRequestReply(w http.ResponseWriter, r *http.Request, id Identity, verb string) bool {
	if !isAgentSubject(id.Subject) {
		return false
	}
	s.appendCaptainRequestRefused(r, id, refusedActorAgentToken, codeCaptainRequestRequiresHuman, verb)
	s.writeError(w, r, http.StatusForbidden, codeCaptainRequestRequiresHuman,
		"answering or dismissing a captain request requires a human identity",
		map[string]any{"refused_actor": refusedActorAgentToken})
	return true
}

// parseCaptainRequestReply decodes a reply body strictly: valid UTF-8, ONE
// JSON object with nothing trailing, member names compared EXACTLY against
// allowed, every value a non-empty string. A duplicate, a case variant, an
// unknown member, a null or an empty value is a *captainrequest.FieldError
// (422 captain_request_invalid) that names no undeclared member.
func parseCaptainRequestReply(raw []byte, allowed ...string) (map[string]string, error) {
	malformed := &captainrequest.FieldError{Field: "body", Rule: captainrequest.RuleMalformed}
	if !utf8.Valid(raw) {
		return nil, malformed
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil, malformed
	}
	out := map[string]string{}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, malformed
		}
		name, _ := tok.(string)
		declared := false
		for _, a := range allowed {
			if name == a {
				declared = true
				break
			}
		}
		if !declared {
			return nil, &captainrequest.FieldError{Field: "body", Rule: captainrequest.RuleUnknown}
		}
		if _, dup := out[name]; dup {
			return nil, &captainrequest.FieldError{Field: name, Rule: captainrequest.RuleDuplicateMember, Cause: captainrequest.ErrDuplicateMember}
		}
		var v *string
		if err := dec.Decode(&v); err != nil {
			return nil, &captainrequest.FieldError{Field: name, Rule: captainrequest.RuleMalformed}
		}
		if v == nil || *v == "" {
			return nil, &captainrequest.FieldError{Field: name, Rule: captainrequest.RuleEmpty}
		}
		out[name] = *v
	}
	if tok, err := dec.Token(); err != nil || tok != json.Delim('}') {
		return nil, malformed
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, malformed
	}
	return out, nil
}

// deriveCaptainRequestConfirmation derives the confirmation mark from the
// header and the SERVER-derived credential kind: absent is unconfirmed;
// web_ui is honoured only on a session, cli_terminal_prompt only on a
// non-session token; any other value, or a credential mismatch, is invalid
// (ok false: 400, nothing appended).
func deriveCaptainRequestConfirmation(credentialKind, header string) (confirmed, ok bool) {
	switch header {
	case "":
		return false, true
	case captainRequestConfirmWebUI:
		return credentialKind == identity.CredentialSession, credentialKind == identity.CredentialSession
	case captainRequestConfirmCLI:
		return credentialKind != identity.CredentialSession, credentialKind != identity.CredentialSession
	}
	return false, false
}

// captainRequestDerivations are the server-derived answer and dismissal
// fields.
type captainRequestDerivations struct {
	actor             captainrequest.Actor
	confirmed         bool
	notSittingCaptain bool
}

// deriveCaptainRequestReply derives the actor (subject, kind, credential
// kind), the confirmation mark and the not-sitting-captain flag. A sitting
// captain read that cannot be made (no store, a read fault) is 503
// captain_unavailable, nothing appended.
func (s *Server) deriveCaptainRequestReply(w http.ResponseWriter, r *http.Request, id Identity, repo string) (captainRequestDerivations, bool) {
	cred := approvalCredentialKind(id)
	confirmed, ok := deriveCaptainRequestConfirmation(cred, r.Header.Get(captainRequestConfirmationHeader))
	if !ok {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"X-Fishhawk-Confirmation must be web_ui on a session or cli_terminal_prompt on a token",
			map[string]any{"field": captainRequestConfirmationHeader})
		return captainRequestDerivations{}, false
	}
	if s.cfg.CaptainStore == nil {
		s.writeError(w, r, http.StatusServiceUnavailable, codeCaptainUnavailable,
			"the captain record is unavailable; retry shortly", nil)
		return captainRequestDerivations{}, false
	}
	snap, err := s.cfg.CaptainStore.Read(r.Context(), identityAccountID(r.Context()), repo)
	if err != nil {
		s.writeError(w, r, http.StatusServiceUnavailable, codeCaptainUnavailable,
			"the captain record is unavailable; retry shortly", nil)
		return captainRequestDerivations{}, false
	}
	notSitting := snap == nil || snap.State.Current == nil || snap.State.Current.Subject != id.Subject
	return captainRequestDerivations{
		actor:             captainrequest.Actor{Subject: id.Subject, Kind: actorKindForSubject(id.Subject), CredentialKind: cred},
		confirmed:         confirmed,
		notSittingCaptain: notSitting,
	}, true
}

// captainRequestReplyBody reads and strictly parses a bounded reply body.
func (s *Server) captainRequestReplyBody(w http.ResponseWriter, r *http.Request, allowed ...string) (map[string]string, bool) {
	raw, ok := s.readCaptainRequestBody(w, r, captainRequestReplyBodyMax)
	if !ok {
		return nil, false
	}
	body, err := parseCaptainRequestReply(raw, allowed...)
	if err != nil {
		s.writeCaptainRequestError(w, r, err)
		return nil, false
	}
	return body, true
}

// handleAnswerCaptainRequest is POST /v0/captain-requests/{id}/answer
// (ADR-159 D3): a human with write:approvals who sees the repository.
func (s *Server) handleAnswerCaptainRequest(w http.ResponseWriter, r *http.Request) {
	id := IdentityFrom(r.Context())
	if s.refuseCaptainRequestIdentity(w, r, id, captainRequestVerbAnswer) ||
		s.refuseAgentCaptainRequestReply(w, r, id, captainRequestVerbAnswer) {
		return
	}
	if !s.captainRequestMutationGuards(w, r, "write:approvals") {
		return
	}
	repo, reqID, ok := s.captainRequestTarget(w, r)
	if !ok {
		return
	}
	body, ok := s.captainRequestReplyBody(w, r, "choice", "text", "reason")
	if !ok {
		return
	}
	d, ok := s.deriveCaptainRequestReply(w, r, id, repo)
	if !ok {
		return
	}
	req, err := s.cfg.CaptainRequestDesk.Answer(r.Context(), captainrequest.AnswerParams{
		Account: identityAccountID(r.Context()), Repository: repo, ID: reqID, Actor: d.actor,
		Input:             captainrequest.AnswerInput{Choice: body["choice"], Text: body["text"], Reason: body["reason"]},
		NotSittingCaptain: d.notSittingCaptain, Confirmed: d.confirmed,
	})
	if err != nil {
		s.writeCaptainRequestError(w, r, err)
		return
	}
	s.writeCaptainRequest(w, r, http.StatusOK, req, captainRequestEcho{Expanded: true})
}

// handleDismissCaptainRequest is POST /v0/captain-requests/{id}/dismiss
// (ADR-159 D4): a human with write:approvals who sees the repository.
func (s *Server) handleDismissCaptainRequest(w http.ResponseWriter, r *http.Request) {
	id := IdentityFrom(r.Context())
	if s.refuseCaptainRequestIdentity(w, r, id, captainRequestVerbDismiss) ||
		s.refuseAgentCaptainRequestReply(w, r, id, captainRequestVerbDismiss) {
		return
	}
	if !s.captainRequestMutationGuards(w, r, "write:approvals") {
		return
	}
	repo, reqID, ok := s.captainRequestTarget(w, r)
	if !ok {
		return
	}
	body, ok := s.captainRequestReplyBody(w, r, "reason", "note")
	if !ok {
		return
	}
	d, ok := s.deriveCaptainRequestReply(w, r, id, repo)
	if !ok {
		return
	}
	req, err := s.cfg.CaptainRequestDesk.Dismiss(r.Context(), captainrequest.CloseParams{
		Account: identityAccountID(r.Context()), Repository: repo, ID: reqID, Actor: d.actor,
		Reason: captainrequest.CloseReason(body["reason"]), Note: body["note"],
		NotSittingCaptain: d.notSittingCaptain, Confirmed: d.confirmed,
	})
	if err != nil {
		s.writeCaptainRequestError(w, r, err)
		return
	}
	s.writeCaptainRequest(w, r, http.StatusOK, req, captainRequestEcho{Expanded: true})
}

// handleWithdrawCaptainRequest is POST /v0/captain-requests/{id}/withdraw
// (ADR-159 D4): the raising subject, under its CURRENT raise eligibility
// (write:stages and visibility of this request). The Desk refuses another
// subject (403 captain_request_not_raiser).
func (s *Server) handleWithdrawCaptainRequest(w http.ResponseWriter, r *http.Request) {
	id := IdentityFrom(r.Context())
	if s.refuseCaptainRequestIdentity(w, r, id, captainRequestVerbWithdraw) {
		return
	}
	if !s.captainRequestMutationGuards(w, r, "write:stages") {
		return
	}
	repo, reqID, ok := s.captainRequestTarget(w, r)
	if !ok {
		return
	}
	body, ok := s.captainRequestReplyBody(w, r, "reason", "note")
	if !ok {
		return
	}
	req, err := s.cfg.CaptainRequestDesk.Withdraw(r.Context(), captainrequest.CloseParams{
		Account: identityAccountID(r.Context()), Repository: repo, ID: reqID,
		Actor: captainrequest.Actor{
			Subject: id.Subject, Kind: actorKindForSubject(id.Subject), CredentialKind: approvalCredentialKind(id),
		},
		Reason: captainrequest.CloseReason(body["reason"]), Note: body["note"],
	})
	if err != nil {
		s.writeCaptainRequestError(w, r, err)
		return
	}
	s.writeCaptainRequest(w, r, http.StatusOK, req, captainRequestEcho{Expanded: true})
}
