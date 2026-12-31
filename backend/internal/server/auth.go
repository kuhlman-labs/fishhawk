package server

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/account"
	"github.com/kuhlman-labs/fishhawk/backend/internal/auth"
)

// userResponse mirrors the OpenAPI `User` schema. Surfaces only
// what the SPA / CLI needs. AccountID is the workspace account the
// session's membership gate resolved (E44.3); null for bearer-token
// identities.
type userResponse struct {
	ID          string  `json:"id"`
	GitHubLogin string  `json:"github_login"`
	Name        string  `json:"name"`
	Email       *string `json:"email"`
	AccountID   *string `json:"account_id"`
}

// forgeOAuth is the provider-agnostic slice of a forge OAuth client the
// shared login + callback helpers consume. *auth.GitHubOAuth and
// *auth.GitLabOAuth both satisfy it (their FetchSessionProfile returns the same
// shared *auth.GitHubProfile shape).
type forgeOAuth interface {
	AuthorizeURL(state string) string
	ExchangeForSession(ctx context.Context, code string) (auth.OAuthExchange, error)
	FetchSessionProfile(ctx context.Context, exchange auth.OAuthExchange) (*auth.GitHubProfile, error)
}

// handleGitHubLogin implements GET /v0/auth/github/login.
func (s *Server) handleGitHubLogin(w http.ResponseWriter, r *http.Request) {
	if s.cfg.GitHubOAuth == nil {
		s.writeError(w, r, http.StatusServiceUnavailable, "oauth_unconfigured",
			"GitHub OAuth not configured", nil)
		return
	}
	s.handleForgeLogin(w, r, s.cfg.GitHubOAuth, "/v0/auth/github/")
}

// handleGitLabLogin implements GET /v0/auth/gitlab/login (E44.22 / #2109),
// mirroring handleGitHubLogin against the GitLab OAuth client.
func (s *Server) handleGitLabLogin(w http.ResponseWriter, r *http.Request) {
	if s.cfg.GitLabOAuth == nil {
		s.writeError(w, r, http.StatusServiceUnavailable, "oauth_unconfigured",
			"GitLab OAuth not configured", nil)
		return
	}
	s.handleForgeLogin(w, r, s.cfg.GitLabOAuth, "/v0/auth/gitlab/")
}

// handleForgeLogin is the provider-parameterized login handler. Mints a
// state value, stores it in a short-lived browser cookie scoped to the
// provider's callback path, and redirects to the forge's authorize URL.
//
// Optionally accepts ?next=<relative-path>. When a valid relative path is
// supplied, it's stored in fishhawk_oauth_next so the callback can route
// the user back to the page they originally asked for (E7.2.1 #153).
// Anything that fails the open-redirect validation is dropped silently —
// the configured default applies instead.
func (s *Server) handleForgeLogin(w http.ResponseWriter, r *http.Request, oauth forgeOAuth, cookiePath string) {
	state, err := auth.GenerateState()
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"could not generate OAuth state", map[string]any{"error": err.Error()})
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     auth.StateCookieName,
		Value:    state,
		Path:     cookiePath,
		HttpOnly: true,
		Secure:   true,
		SameSite: http.SameSiteLaxMode,
		Expires:  time.Now().Add(auth.StateCookieTTL),
		MaxAge:   int(auth.StateCookieTTL.Seconds()),
	})

	if next := r.URL.Query().Get("next"); next != "" && isSafeRelativeRedirect(next) {
		http.SetCookie(w, &http.Cookie{
			Name:     auth.NextCookieName,
			Value:    next,
			Path:     cookiePath,
			HttpOnly: true,
			Secure:   true,
			SameSite: http.SameSiteLaxMode,
			Expires:  time.Now().Add(auth.StateCookieTTL),
			MaxAge:   int(auth.StateCookieTTL.Seconds()),
		})
	}

	http.Redirect(w, r, oauth.AuthorizeURL(state), http.StatusFound)
}

// handleGitHubCallback implements GET /v0/auth/github/callback.
func (s *Server) handleGitHubCallback(w http.ResponseWriter, r *http.Request) {
	if s.cfg.GitHubOAuth == nil || s.cfg.AuthRepo == nil {
		s.writeError(w, r, http.StatusServiceUnavailable, "oauth_unconfigured",
			"GitHub OAuth not configured", nil)
		return
	}
	s.handleForgeCallback(w, r, "github", s.cfg.GitHubOAuth, "/v0/auth/github/")
}

// handleGitLabCallback implements GET /v0/auth/gitlab/callback (E44.22 /
// #2109). Mirrors handleGitHubCallback but threads provider="gitlab"
// through the membership resolver, the SignIn identity write, and the
// repo-acl mirror purge, so a GitLab sign-in reaches the group-granularity
// auto-join lister shipped seam-first by #1832.
func (s *Server) handleGitLabCallback(w http.ResponseWriter, r *http.Request) {
	if s.cfg.GitLabOAuth == nil || s.cfg.AuthRepo == nil {
		s.writeError(w, r, http.StatusServiceUnavailable, "oauth_unconfigured",
			"GitLab OAuth not configured", nil)
		return
	}
	s.handleForgeCallback(w, r, "gitlab", s.cfg.GitLabOAuth, "/v0/auth/gitlab/")
}

// handleForgeCallback is the provider-parameterized OAuth callback.
// Verifies state, exchanges the code, fetches the forge profile, runs the
// workspace-membership gate under `provider`, and verifies the committed
// session and grant before purging the mirror or issuing cookies. The
// caller has already checked the provider's OAuth client and AuthRepo are
// wired.
func (s *Server) handleForgeCallback(w http.ResponseWriter, r *http.Request, provider string, oauth forgeOAuth, cookiePath string) {
	stateParam := r.URL.Query().Get("state")
	stateCookie, err := r.Cookie(auth.StateCookieName)
	if err != nil || stateParam == "" || stateCookie.Value != stateParam {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"OAuth state did not validate", nil)
		return
	}
	// Single-use: clear the state cookie.
	http.SetCookie(w, &http.Cookie{
		Name:     auth.StateCookieName,
		Value:    "",
		Path:     cookiePath,
		HttpOnly: true,
		Secure:   true,
		MaxAge:   -1,
	})

	// E7.2.1: read the post-login redirect target the SPA stashed
	// at /login time. Re-validate (defense in depth) and clear; if
	// missing or invalid, the configured default applies.
	var nextRedirect string
	if c, err := r.Cookie(auth.NextCookieName); err == nil && c.Value != "" {
		if isSafeRelativeRedirect(c.Value) {
			nextRedirect = c.Value
		}
		http.SetCookie(w, &http.Cookie{
			Name:     auth.NextCookieName,
			Value:    "",
			Path:     cookiePath,
			HttpOnly: true,
			Secure:   true,
			MaxAge:   -1,
		})
	}

	code := r.URL.Query().Get("code")
	if code == "" {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"missing code parameter", nil)
		return
	}

	exchange, err := oauth.ExchangeForSession(r.Context(), code)
	if err != nil {
		s.writeError(w, r, http.StatusBadRequest, "oauth_exchange_failed",
			"forge rejected the authorization code",
			map[string]any{"error": err.Error(), "provider": provider})
		return
	}
	profile, err := oauth.FetchSessionProfile(r.Context(), exchange)
	if err != nil {
		s.writeError(w, r, http.StatusBadGateway, "oauth_profile_fetch_failed",
			"could not fetch forge profile",
			map[string]any{"error": err.Error(), "provider": provider})
		return
	}

	// Workspace-membership gate (E44.3 / ADR-057 Amendment A2): the
	// profile fetch succeeding is NOT admission. Resolve which
	// account(s) admit this user — invited account_members rows
	// DB-only, auto-join via the live membership bootstrap — BEFORE any
	// session exists. Fail closed on every branch: no resolver and no
	// match both deny with no session cookie.
	if s.cfg.AuthMembership == nil {
		s.cfg.Logger.Warn("oauth sign-in denied: no membership resolver configured",
			"provider", provider, "login", profile.Login)
		http.Redirect(w, r, s.accessDeniedRedirect(accessDeniedNoResolver), http.StatusFound)
		return
	}
	// Resolution can mint an automatic grant. Check both capabilities first,
	// including when a wrapper exposes only the older interface.
	resolver, canResolve := s.cfg.AuthMembership.(auth.AdmissionResolver)
	repo, canIssue := s.cfg.AuthRepo.(auth.AdmissionRepository)
	if !canResolve || !canIssue {
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"workspace admission unavailable", nil)
		return
	}
	admissions, err := resolver.ResolveAdmissions(r.Context(), provider, exchange.AccessToken(), *profile)
	if err != nil {
		s.writeError(w, r, http.StatusBadGateway, "membership_resolution_failed",
			"could not resolve workspace membership; sign-in denied",
			map[string]any{"error": err.Error(), "provider": provider})
		return
	}
	denyAdmission := func() {
		// Name the CONFIGURED single-tenant profile beside the authenticated
		// login so the two first-boot foot-guns docs/deploy/self-hosted.md warns
		// about are diagnosable from this one server-side line (#2468): a
		// byte-exact account-key vs login comparison with NO normalization (a
		// casing mismatch denies here), and a personal-namespace install left on
		// the default `enterprise` granularity. We report the RESOLVED profile
		// (.Resolved() fills the internal defaults) so an operator who left
		// granularity empty sees `enterprise`, the value admission actually uses,
		// not the empty flag. Emit the profile fields ONLY when the profile is
		// Enabled() — the same predicate the bootstrap consults — with a single
		// "unconfigured" marker (no empty placeholders) otherwise. DISCLOSURE
		// BOUNDARY: this is a server-side operator log; the browser-facing
		// /access-denied redirect, its reason code, and the rendered page are
		// deliberately unchanged, so a denied caller in the browser learns
		// nothing new.
		logArgs := []any{"provider", provider, "login", profile.Login}
		if s.cfg.SingleTenantProfile.Enabled() {
			p := s.cfg.SingleTenantProfile.Resolved()
			logArgs = append(logArgs,
				"configured_provider", p.Provider,
				"configured_account_key", p.AccountKey,
				"configured_granularity", p.Granularity,
				"ref", "#2468")
		} else {
			logArgs = append(logArgs, "single_tenant_profile", "unconfigured")
		}
		s.cfg.Logger.Info("oauth sign-in denied: no admitting account", logArgs...)
		http.Redirect(w, r, s.accessDeniedRedirect(accessDeniedNoAccount), http.StatusFound)
	}
	if len(admissions) == 0 {
		denyAdmission()
		return
	}
	// Deterministic-first: the resolver returns a sorted set; a
	// multi-account picker is out of scope for v0.
	selected := admissions[0]
	if selected.AccountID == uuid.Nil || selected.GrantID == uuid.Nil {
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"incomplete workspace admission", nil)
		return
	}
	issuer, err := repo.ForAdmission(selected)
	if err != nil || issuer == nil {
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"could not prepare sign-in", map[string]any{internalCauseKey: err})
		return
	}
	user, sess, err := issuer.SignIn(r.Context(), provider, *profile, selected.AccountID)
	if errors.Is(err, account.ErrGrantConflict) {
		denyAdmission()
		return
	}
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"sign-in failed", map[string]any{"error": err.Error()})
		return
	}
	stored, ok := issuer.StoredAdmission()
	if !ok || !matchesAdmission(selected, stored, user, sess) {
		// Revoke the issued session, never an ID from a rejected receipt.
		if sess != nil {
			id, revokeErr := uuid.Parse(sess.ID)
			if revokeErr == nil {
				revokeErr = s.cfg.AuthRepo.Revoke(r.Context(), id)
			}
			if revokeErr != nil {
				s.cfg.Logger.Error("failed to revoke session after rejected admission receipt", "error", revokeErr)
			}
		}
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"could not verify stored sign-in", nil)
		return
	}

	// Login-time mirror purge (ADR-057 Amendment A2, E44.10 / #2071). Drop
	// every mirrored repo permission for this subject so the first read after
	// sign-in re-resolves from the forge. Signing in is the one moment we know
	// the user is present and expects their current access to apply, so it is
	// the cheapest place to collapse the staleness window to zero.
	//
	// NON-FATAL, deliberately. Note precisely what a failed purge does and
	// does not cost: the previously cached entries — INCLUDING GRANTS —
	// survive until their TTL expires. It is NOT true that a failed purge
	// merely leaves the mirror needing a re-resolve. What IS true is that the
	// exposure is exactly the baseline this design already accepts everywhere
	// else: any permission revoked on the forge mid-TTL stays visible until
	// the entry expires. So the failure is BOUNDED BY repoacl.DefaultTTL, not
	// unbounded, and it is the same bound that applies to a user who simply
	// does not sign in again. Failing sign-in closed on a transient DB blip
	// would be the worse trade — it converts a bounded, already-accepted
	// staleness window into a total outage of the login path.
	if s.cfg.RepoVisibility != nil {
		if err := s.cfg.RepoVisibility.InvalidateSubject(r.Context(), provider, profile.Login); err != nil {
			s.cfg.Logger.Warn("repo-acl mirror purge failed at sign-in; cached repo permissions for this subject survive until their TTL expires (bounded staleness, sign-in continues)",
				"provider", provider,
				"login", profile.Login,
				"error", err.Error(),
				"ref", "#2071")
		}
	}

	// HttpOnly + Secure + SameSite=Lax per ADR-005. Path "/" so
	// every backend route sees it.
	http.SetCookie(w, &http.Cookie{
		Name:     auth.SessionCookieName,
		Value:    sess.PlainText,
		Path:     "/",
		HttpOnly: true,
		Secure:   true,
		SameSite: http.SameSiteLaxMode,
		Expires:  sess.AbsoluteExpiresAt,
		MaxAge:   int(time.Until(sess.AbsoluteExpiresAt).Seconds()),
	})

	// Mint a CSRF token alongside the session cookie. The SPA reads
	// __Host-csrf via document.cookie and mirrors it back as the
	// X-CSRF-Token header on state-changing requests; the csrf
	// middleware enforces the double-submit comparison. (E4.6 #152)
	csrfTok, err := generateCSRFToken()
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"could not mint CSRF token", map[string]any{"error": err.Error()})
		return
	}
	setCSRFCookie(w, csrfTok)

	redirect := s.cfg.AuthRedirectAfterLogin
	if redirect == "" {
		redirect = "/"
	}
	if !isSafeRelativeRedirect(redirect) {
		// Defense in depth: refuse open-redirect targets even if
		// configured. The redirect target is operator-set; we
		// validate to keep config typos from becoming a vector.
		redirect = "/"
	}
	// Per-request next overrides the operator-configured default.
	// Already validated above; nextRedirect is empty when the
	// validation rejected it.
	if nextRedirect != "" {
		redirect = nextRedirect
	}

	s.cfg.Logger.Info("oauth sign-in",
		"provider", provider,
		"user_id", user.ID,
		"login", user.GitHubLogin,
		"session_id", sess.ID,
		"account_id", selected.AccountID.String(),
	)
	http.Redirect(w, r, redirect, http.StatusFound)
}

// The receipt must describe this exact sign-in, including the associations
// on the returned session. A pair of matching zero IDs proves nothing.
func matchesAdmission(selected auth.Admission, stored auth.StoredAdmission, user *auth.User, sess *auth.Session) bool {
	return user != nil && sess != nil && strings.TrimSpace(sess.PlainText) != "" &&
		stored.SessionID != uuid.Nil && stored.SessionID.String() == sess.ID &&
		stored.UserID != uuid.Nil && stored.UserID.String() == user.ID && sess.UserID == user.ID &&
		stored.AccountID == selected.AccountID && sess.AccountID == selected.AccountID.String() &&
		stored.GrantID == selected.GrantID
}

// handleGetMe implements GET /v0/auth/me. Returns the authenticated
// user (via the session resolved by the auth middleware) or 401.
func (s *Server) handleGetMe(w http.ResponseWriter, r *http.Request) {
	if s.cfg.AuthRepo == nil {
		s.writeError(w, r, http.StatusServiceUnavailable, "auth_unconfigured",
			"auth endpoint requires AuthRepo to be configured", nil)
		return
	}
	id := IdentityFrom(r.Context())
	if id.IsAnonymous() || id.UserID == "" {
		s.writeError(w, r, http.StatusUnauthorized, "auth_required",
			"sign in to call this endpoint", nil)
		return
	}
	uid, err := uuid.Parse(id.UserID)
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"identity carried an invalid user id",
			map[string]any{"got": id.UserID})
		return
	}
	user, err := s.cfg.AuthRepo.GetUser(r.Context(), uid)
	if err != nil {
		s.writeError(w, r, http.StatusUnauthorized, "auth_required",
			"user not found", nil)
		return
	}
	// A session identity must carry a resolvable account (E44.3).
	// Defense in depth: an account deleted after sign-in nulls
	// sessions.account_id (ON DELETE SET NULL), and pre-gate sessions
	// never had one — both deny rather than render another tenant's
	// data. Bearer-token identities (no SessionID) pass with a null
	// account_id; their enforcement is E44.5.
	if id.SessionID != "" && id.AccountID == "" {
		s.writeError(w, r, http.StatusForbidden, "account_unresolved",
			"session is not bound to a workspace account; sign in again", nil)
		return
	}
	s.writeJSON(w, r, http.StatusOK, toUserResponse(user, id.AccountID))
}

// handleLogout implements POST /v0/auth/logout. Revokes the
// caller's session and clears the cookie. Idempotent: a logout
// without a session returns 401, which clients may quietly accept.
func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if s.cfg.AuthRepo == nil {
		s.writeError(w, r, http.StatusServiceUnavailable, "auth_unconfigured",
			"auth endpoint requires AuthRepo to be configured", nil)
		return
	}
	id := IdentityFrom(r.Context())
	if id.IsAnonymous() || id.SessionID == "" {
		s.writeError(w, r, http.StatusUnauthorized, "auth_required",
			"no active session", nil)
		return
	}
	sid, err := uuid.Parse(id.SessionID)
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"identity carried an invalid session id", nil)
		return
	}
	if err := s.cfg.AuthRepo.Revoke(r.Context(), sid); err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"revoke session failed", map[string]any{"error": err.Error()})
		return
	}
	// Clear both cookies so the browser stops sending them. The CSRF
	// cookie is cleared even though logout itself was authorized
	// against the session-bound CSRF (E4.6 #152) — once revoke
	// succeeds, neither cookie is meaningful.
	http.SetCookie(w, &http.Cookie{
		Name:     auth.SessionCookieName,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		Secure:   true,
		MaxAge:   -1,
	})
	clearCSRFCookie(w)
	w.WriteHeader(http.StatusNoContent)
}

func toUserResponse(u *auth.User, accountID string) userResponse {
	resp := userResponse{
		ID:          u.ID,
		GitHubLogin: u.GitHubLogin,
		Name:        u.Name,
		Email:       u.Email,
	}
	if accountID != "" {
		resp.AccountID = &accountID
	}
	return resp
}

// accessDeniedRedirect is the safe relative target the callback sends
// membership-denied users to. Falls back to /access-denied on an
// empty or unsafe configured value (same defense-in-depth as the
// post-login redirect).
//
// E44.31 / #2467: the target now carries the denial branch code, so the page
// it resolves to can explain WHICH branch fired instead of rendering an
// unqualified "access denied". The parameter is merged into the resolved
// target's EXISTING query via net/url — never appended with a naive "?" —
// so an operator-configured target that already carries a query string keeps
// it. url.Values.Set (not Add) is deliberate: Add yields duplicate keys and
// Query().Get returns the FIRST, so an operator-set reason would shadow the
// branch code and the page would name the wrong denial — precisely the
// failure this change exists to fix.
//
// The reason code is the ONLY parameter carried. The provider and the
// authenticated login are deliberately NOT attached: /access-denied is a
// separate, unauthenticated request, so neither the backend page nor the SPA
// can verify an identity read off this URL, and neither renders one (see the
// file comment in accessdenied.go). Carrying a login here would put it in
// browser history, proxy logs and Referer headers to no end. The denial is
// logged server-side with both values by the caller.
func (s *Server) accessDeniedRedirect(reason accessDeniedReason) string {
	target := s.cfg.AuthAccessDeniedRedirect
	if target == "" || !isSafeRelativeRedirect(target) {
		target = "/access-denied"
	}
	parsed, err := url.Parse(target)
	if err != nil {
		// isSafeRelativeRedirect already parsed the configured value, and
		// the fallback is a constant, so this is unreachable in practice.
		// Degrade to the bare target rather than dropping the redirect.
		return target
	}
	q := parsed.Query()
	q.Set("reason", string(reason))
	parsed.RawQuery = q.Encode()
	return parsed.String()
}

// isSafeRelativeRedirect rejects URLs that look like open-redirect
// vectors (absolute URL, scheme-relative URL, or Windows-path
// fragments). A bare "/path" or "/" passes.
func isSafeRelativeRedirect(target string) bool {
	if target == "" {
		return false
	}
	if target[0] != '/' {
		return false
	}
	// "//evil.example.com/" or "/\evil.example.com/" can be parsed
	// as an absolute URL by some clients; reject any second char
	// that's a slash or backslash.
	if len(target) > 1 && (target[1] == '/' || target[1] == '\\') {
		return false
	}
	parsed, err := url.Parse(target)
	if err != nil {
		return false
	}
	return parsed.Scheme == "" && parsed.Host == ""
}
