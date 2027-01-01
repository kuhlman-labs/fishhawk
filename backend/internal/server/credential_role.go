package server

import (
	"errors"
	"net/http"

	"github.com/kuhlman-labs/fishhawk/backend/internal/account"
	"github.com/kuhlman-labs/fishhawk/backend/internal/identity"
	"github.com/kuhlman-labs/fishhawk/backend/internal/oauthas"
	"github.com/kuhlman-labs/fishhawk/backend/internal/oauthstore"
)

// Creating a credential requires the admin role. A credential carries scopes
// but no role, so the role is read at creation. TestCredentialCreators lists
// every place that creates one, with its rule.

const credentialRoleMessage = "creating a credential requires the admin role in this workspace; ask a workspace admin. " +
	"If there is none, the person who runs the server can list the members with `fishhawkd member list` and " +
	"invite an admin with `fishhawkd member invite --role admin`. Sign in again afterwards"

const roleUnavailableMessage = "could not resolve workspace account role; retry shortly"

// The login texts don't say which entry stands in the way, or why.
const (
	loginRoleMessage = "this login can't create a token on this server; ask a workspace admin to check your access. " +
		"The person who runs the server can issue a token with `fishhawkd token issue`"
	ratifyLoginRoleMessage = "this login can't create an adr:ratify credential on this server; ask a workspace admin, " +
		"or the person who runs the server, to check and correct your access (`fishhawkd member list`). Log in again afterwards"
)

// requireCredentialRole admits a browser session only with the admin role,
// read now and not taken from sign-in. Other callers pass: a bearer stays
// bounded by its own scopes, and anonymous callers are refused by the handler.
func (s *Server) requireCredentialRole(w http.ResponseWriter, r *http.Request) bool {
	status, code, message := s.credentialRoleRefusal(r)
	if status != 0 {
		s.writeError(w, r, status, code, message, nil)
	}
	return status == 0
}

// requireSeatRole is requireCredentialRole for a first-officer seat. The
// sitting captain needs no role: their authority is the seat. If the captain
// record can't be read, somebody without the role may be that captain, so the
// answer is to retry.
func (s *Server) requireSeatRole(w http.ResponseWriter, r *http.Request, basis string) bool {
	if basis == captainBasisCaptain {
		return true
	}
	status, code, message := s.credentialRoleRefusal(r)
	if code == "insufficient_role" && basis == captainBasisUnavailable && s.cfg.CaptainStore != nil {
		status, code, message = http.StatusServiceUnavailable, "service_unavailable", "could not read the captain record; retry shortly"
	}
	if status != 0 {
		s.writeError(w, r, status, code, message, nil)
	}
	return status == 0
}

// credentialRoleRefusal returns status 0 if the caller passes.
func (s *Server) credentialRoleRefusal(r *http.Request) (status int, code, message string) {
	id := IdentityFrom(r.Context())
	if id.SessionID == "" || id.TokenID != "" {
		return 0, "", ""
	}
	if id.AccountID == "" {
		return http.StatusForbidden, "account_unresolved", "session is not bound to a workspace account; sign in again"
	}
	if s.cfg.AccountRoles == nil {
		return http.StatusServiceUnavailable, "service_unavailable", roleUnavailableMessage
	}
	role, err := s.cfg.AccountRoles.MemberRole(r.Context(), id.AccountID, providerFromSubject(id.Subject), id.Subject)
	if err != nil {
		return http.StatusServiceUnavailable, "service_unavailable", roleUnavailableMessage
	}
	if role != account.RoleAdmin {
		return http.StatusForbidden, "insufficient_role", credentialRoleMessage
	}
	return 0, "", ""
}

// requireLoginRole is the device login's rule, in addition to the forge
// permission on the operator repository. owner is zero when the forge could
// not verify the numeric account.
func (s *Server) requireLoginRole(w http.ResponseWriter, r *http.Request, subject string, owner identity.ForgeUser, ratify bool) bool {
	if s.cfg.AccountRoles == nil {
		s.writeRoleUnavailable(w, r)
		return false
	}
	ok, err := s.cfg.AccountRoles.LoginMayCreateToken(r.Context(), subject, owner)
	if err != nil {
		s.writeRoleUnavailable(w, r)
		return false
	}
	if !ok {
		message := loginRoleMessage
		if ratify {
			message = ratifyLoginRoleMessage
		}
		s.writeError(w, r, http.StatusForbidden, "insufficient_role", message, nil)
	}
	return ok
}

func (s *Server) writeRoleUnavailable(w http.ResponseWriter, r *http.Request) {
	s.writeError(w, r, http.StatusServiceUnavailable, "service_unavailable", roleUnavailableMessage, nil)
}

var (
	errConsentNotAdmin     = errors.New("oauth: the consenting user's admin grant changed")
	errConsentUnverifiable = errors.New("oauth: the consenting user's role could not be read")
)

// consentStillAdmin repeats the role check at the token endpoint, where no
// session exists. It runs before the store opens its transaction, and the
// store applies the answer through its verify callback. So a replayed
// credential still triggers the lineage sweep, and a refusal or an outage
// consumes nothing. A consent the store does not know is left to the store.
func (s *Server) consentStillAdmin(r *http.Request, consent *oauthstore.AuthorizationCode, lookupErr error) error {
	switch {
	case errors.Is(lookupErr, oauthstore.ErrNotFound), errors.Is(lookupErr, oauthstore.ErrMalformedCredential):
		return errConsentNotAdmin
	case lookupErr != nil || s.cfg.AccountRoles == nil:
		return errConsentUnverifiable
	}
	ok, err := s.cfg.AccountRoles.AdminSince(r.Context(), consent.AccountID, consent.Provider, consent.Subject, consent.IssuedAt)
	if err != nil {
		return errConsentUnverifiable
	}
	if !ok {
		return errConsentNotAdmin
	}
	return nil
}

// consentOutage reports whether a failed exchange or refresh is an outage and
// not an answer about the credential: the role could not be read, and the
// store gave no verdict of its own.
func consentOutage(consentErr, err error) bool {
	if !errors.Is(consentErr, errConsentUnverifiable) {
		return false
	}
	var refusal *oauthas.Error
	if errors.As(err, &refusal) {
		return false
	}
	for _, verdict := range []error{oauthstore.ErrNotFound, oauthstore.ErrMalformedCredential, oauthstore.ErrCodeConsumed,
		oauthstore.ErrExpired, oauthstore.ErrRevoked, oauthstore.ErrRefreshReused} {
		if errors.Is(err, verdict) {
			return false
		}
	}
	return err != nil
}

func (s *Server) writeConsentUnverifiable(w http.ResponseWriter, r *http.Request) {
	s.writeOAuthError(w, r, http.StatusServiceUnavailable, oauthas.ErrCodeTemporarilyUnavailable,
		"could not read the consenting user's role; retry shortly")
}
