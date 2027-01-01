package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/kuhlman-labs/fishhawk/backend/internal/apitoken"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/firstofficer"
	"github.com/kuhlman-labs/fishhawk/backend/internal/identity"
)

// tokenLoginProviderEntry is one advertised federated identity provider in
// the GET /v0/tokens/login discovery response (E66.4 / #2392). ClientID is
// the NON-Confidential DEVICE application's client_id — the id the CLI
// actually drives an RFC 8628 device flow with, not the confidential
// browser-leg id. BaseURL is the instance root the CLI appends
// /oauth/authorize_device and /oauth/token to; it is omitted for github,
// whose device endpoints the CLI knows, and REQUIRED for gitlab, which can
// be SaaS or any self-managed host (binding condition BC2).
type tokenLoginProviderEntry struct {
	Provider string `json:"provider"`
	ClientID string `json:"client_id"`
	BaseURL  string `json:"base_url,omitempty"`
}

// tokenLoginDiscoveryResponse is the 200 body for GET /v0/tokens/login.
//
// Providers is the forge-agnostic surface: one entry per configured
// federated provider, in a deterministic github-then-gitlab order. The
// top-level Provider/ClientID are RETAINED and mirror the FIRST entry so a
// CLI predating the array keeps working byte-compatibly against a
// GitHub-only deployment.
type tokenLoginDiscoveryResponse struct {
	Provider  string                    `json:"provider"`
	ClientID  string                    `json:"client_id"`
	Providers []tokenLoginProviderEntry `json:"providers"`
}

// tokenLoginRequest carries the device access token and optional scopes.
// Only a singleton adr:ratify opts into immutable forge identity verification.
// Ordinary logins default to the operator scopes, excluding adr:ratify.
//
// Provider selects which configured federated provider verifies the token
// (E66.4 / #2392). It must name a CONFIGURED provider; an unknown or
// unconfigured name is refused 400 rather than silently minting against
// another forge. When omitted it defaults to the SOLE configured provider
// if exactly one is configured — so a GitLab-only deployment is drivable by
// an old CLI or a plain POST rather than locked out (binding condition BC4)
// — and to github otherwise, preserving the pre-#2392 implicit behavior on
// a multi-forge deployment.
type tokenLoginRequest struct {
	AccessToken string   `json:"access_token"`
	Scopes      []string `json:"scopes"`
	Provider    string   `json:"provider"`
}

// handleTokenLoginDiscovery implements GET /v0/tokens/login. It returns
// the configured OAuth client_id so the CLI (`fishhawk token login`) can
// drive the GitHub device flow (E39.3 / #1708). 503 tokens_unconfigured
// when no OAuth client_id is wired — the same config gate that selects
// the deny-by-default NoOp IdentityProvider, so a backend without OAuth
// can neither advertise a client_id nor mint an OAuth token.
func (s *Server) handleTokenLoginDiscovery(w http.ResponseWriter, r *http.Request) {
	names := s.configuredIdentityProviderNames()
	if len(names) == 0 {
		s.writeError(w, r, http.StatusServiceUnavailable, "tokens_unconfigured",
			"OAuth token login requires a configured identity provider and its device client_id (FISHHAWKD_OAUTH_CLIENT_ID, or FISHHAWKD_GITLAB_BASE_URL + FISHHAWKD_GITLAB_DEVICE_CLIENT_ID)", nil)
		return
	}
	entries := make([]tokenLoginProviderEntry, 0, len(names))
	for _, name := range names {
		entries = append(entries, tokenLoginProviderEntry{
			Provider: name,
			ClientID: s.cfg.IdentityDeviceClientIDs[name],
			BaseURL:  s.cfg.IdentityBaseURLs[name],
		})
	}
	s.writeJSON(w, r, http.StatusOK, tokenLoginDiscoveryResponse{
		// Legacy top-level fields mirror the first entry (see the type doc).
		Provider:  entries[0].Provider,
		ClientID:  entries[0].ClientID,
		Providers: entries,
	})
}

// The closed set of token-login verification refusal classes (#4627). A
// refused VerifyAccessToken is reported to the server log as the provider
// plus exactly one of these — NEVER the error text, which can carry up to
// 256 bytes of a forge response body, and a forge body can echo the
// submitted access token. The HTTP response never names the class at all:
// every refusal is the same generic 401 token_verification_failed.
const (
	// tokenLoginReasonIntrospectionRefused: the forge's introspection
	// endpoint answered a non-success status (identity.ErrIntrospectionRefused).
	tokenLoginReasonIntrospectionRefused = "introspection_refused"
	// tokenLoginReasonIssuerMismatch: introspection named an issuing client
	// other than the configured device client, or none
	// (identity.ErrTokenClientMismatch).
	tokenLoginReasonIssuerMismatch = "issuer_mismatch"
	// tokenLoginReasonIntrospectionFailed: the introspection exchange itself
	// failed — transport, refused redirect, unreadable reply
	// (identity.ErrIntrospectionFailed).
	tokenLoginReasonIntrospectionFailed = "introspection_failed"
	// tokenLoginReasonRateLimited: the forge signalled rate limiting on either
	// request (identity.ErrRateLimited).
	tokenLoginReasonRateLimited = "rate_limited"
	// tokenLoginReasonSubjectResolutionFailed: the binding check passed (or
	// the provider has none) but resolving the subject failed — every
	// refusal not matched above.
	tokenLoginReasonSubjectResolutionFailed = "subject_resolution_failed"
	tokenLoginReasonIdentityMismatch        = "identity_mismatch"
)

// tokenLoginRefusalReason maps a VerifyAccessToken error onto the closed
// reason set by sentinel identity alone (errors.Is), never by its text.
func tokenLoginRefusalReason(err error) string {
	switch {
	case errors.Is(err, identity.ErrRateLimited):
		return tokenLoginReasonRateLimited
	case errors.Is(err, identity.ErrTokenClientMismatch):
		return tokenLoginReasonIssuerMismatch
	case errors.Is(err, identity.ErrIntrospectionRefused):
		return tokenLoginReasonIntrospectionRefused
	case errors.Is(err, identity.ErrIntrospectionFailed):
		return tokenLoginReasonIntrospectionFailed
	default:
		return tokenLoginReasonSubjectResolutionFailed
	}
}

// tokenLoginCredentialEnv names, per provider, the configuration that
// supplies the credential VerifyAccessToken's client-binding check needs —
// the 503 message for identity.ErrClientCredentialUnconfigured.
var tokenLoginCredentialEnv = map[string]string{
	identity.ProviderGitHub: "FISHHAWKD_OAUTH_CLIENT_SECRET (with FISHHAWKD_OAUTH_CLIENT_ID)",
	identity.ProviderGitLab: "FISHHAWKD_GITLAB_DEVICE_CLIENT_ID",
}

// tokenLoginCredentialUnconfiguredMessage renders the 503 message for a
// provider whose client-binding credential is missing.
func tokenLoginCredentialUnconfiguredMessage(provider string) string {
	if env, ok := tokenLoginCredentialEnv[provider]; ok {
		return "OAuth token login cannot bind the access token to the deployment's device OAuth client: set " + env
	}
	return "OAuth token login cannot bind the access token to the deployment's device OAuth client: configure the provider's device OAuth client credential"
}

// handleTokenLoginMint implements POST /v0/tokens/login. The posted device
// token is the credential. Both paths bind it to the deployment's OAuth
// client (#4627) and require operator repository permission. The resulting
// tokens are accountless (#4506). Dedicated credentials additionally bind
// the verified owner to the independently observed permission holder.
func (s *Server) handleTokenLoginMint(w http.ResponseWriter, r *http.Request) {
	if s.cfg.APITokenRepo == nil {
		s.writeError(w, r, http.StatusServiceUnavailable, "tokens_unconfigured",
			"token endpoint requires APITokenRepo to be configured", nil)
		return
	}
	issuer, ok := s.cfg.APITokenRepo.(apitoken.OAuthIssuer)
	if !ok {
		s.writeError(w, r, http.StatusServiceUnavailable, "tokens_unconfigured",
			"configured APITokenRepo does not support OAuth token minting", nil)
		return
	}
	if s.cfg.OperatorRepo == "" {
		s.writeError(w, r, http.StatusServiceUnavailable, "tokens_unconfigured",
			"OAuth token login requires an operator repo to be configured (FISHHAWKD_OPERATOR_REPO)", nil)
		return
	}

	var req tokenLoginRequest
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil || dec.Decode(new(any)) != io.EOF {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"request body is not valid JSON or contains unknown fields", nil)
		return
	}
	if req.AccessToken == "" {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"access_token is required", map[string]any{"field": "access_token"})
		return
	}
	// Provider selection (E66.4 / #2392). Zero configured providers is a
	// config gate, not a client error: it is the same fail-closed 503 the
	// NoOp provider produced before this endpoint became forge-agnostic.
	configured := s.configuredIdentityProviderNames()
	if len(configured) == 0 {
		s.writeError(w, r, http.StatusServiceUnavailable, "tokens_unconfigured",
			"OAuth token login requires an identity provider to be configured", nil)
		return
	}
	provider := req.Provider
	if provider == "" {
		// BC4: an omitted provider defaults to the SOLE configured entry when
		// exactly one is configured, so a GitLab-only deployment is drivable
		// by an old CLI or a plain POST instead of being locked out by a
		// hardcoded github default. With more than one configured, github
		// remains the default — the pre-#2392 implicit behavior.
		provider = identity.ProviderGitHub
		if len(configured) == 1 {
			provider = configured[0]
		}
	}
	idp, ok := s.identityProviderFor(provider)
	if !ok {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"unsupported provider", map[string]any{
				"field": "provider", "got": req.Provider, "configured": configured})
		return
	}

	ceiling := ordinaryTokenScopes(s.cfg.OperatorDefaultScopes)
	scopes := req.Scopes
	ratify := len(scopes) == 1 && scopes[0] == apitoken.RatificationScope
	if len(scopes) == 0 {
		scopes = ceiling
	} else if !ratify || len(ceiling) == 0 {
		if excess := scopesExceeding(scopes, ceiling); len(excess) > 0 {
			s.writeError(w, r, http.StatusForbidden, "scope_not_allowed",
				"requested scope is outside the operator default set",
				map[string]any{"scope": excess[0]})
			return
		}
	}

	var (
		device    identity.DeviceIdentityProvider
		dedicated apitoken.RatificationIssuer
		owner     identity.ForgeUser
		subject   string
		err       error
	)
	if ratify {
		device, _ = idp.(identity.DeviceIdentityProvider)
		dedicated, _ = issuer.(apitoken.RatificationIssuer)
		if device == nil || dedicated == nil {
			s.writeError(w, r, http.StatusServiceUnavailable, "tokens_unconfigured",
				"configure a provider and token repository supporting forge-bound device credentials", nil)
			return
		}
		owner, err = device.VerifyDeviceIdentity(r.Context(), req.AccessToken)
		subject = owner.Subject
		if err == nil && owner.Provider != provider {
			s.tokenVerificationRefused(w, r, provider, tokenLoginReasonIdentityMismatch)
			return
		}
		if err == nil && !owner.Valid() {
			err = identity.ErrInvalidForgeUser
		}
	} else {
		owner, subject, err = verifyOrdinaryLogin(r.Context(), idp, req.AccessToken)
		if err == nil && identity.ProviderOf(subject) != provider {
			err = identity.ErrInvalidForgeUser
		}
	}
	if err != nil {
		s.tokenVerificationFailure(w, r, provider, err)
		return
	}

	var perm identity.Permission
	if ratify {
		var holder identity.ForgeUser
		holder, perm, err = device.PermissionIdentity(r.Context(), s.cfg.OperatorRepo, subject)
		if err == nil && !owner.Matches(holder) {
			s.tokenVerificationRefused(w, r, provider, tokenLoginReasonIdentityMismatch)
			return
		}
	} else {
		perm, err = idp.PermissionLevel(r.Context(), s.cfg.OperatorRepo, subject)
	}
	if err != nil {
		if errors.Is(err, identity.ErrInvalidForgeUser) || isTokenConfigError(err) {
			s.tokenVerificationFailure(w, r, provider, err)
			return
		}
		s.tokenLoginError(w, r, provider, "permission check failed", permissionFailureReason(err))
		return
	}
	if !perm.AtLeast(s.cfg.OperatorMinPermission) {
		s.writeError(w, r, http.StatusForbidden, "insufficient_permission",
			"subject does not hold the minimum repository permission required to mint a token",
			map[string]any{
				"subject":             subject,
				"repo":                s.cfg.OperatorRepo,
				"permission":          string(perm),
				"required_permission": string(s.cfg.OperatorMinPermission),
			})
		return
	}

	if !s.requireLoginRole(w, r, subject, owner, ratify) {
		return
	}

	var tok *apitoken.Token
	if ratify {
		tok, err = dedicated.IssueRatificationOAuth(r.Context(), owner)
	} else if identified, ok := issuer.(apitoken.IdentifiedIssuer); ok && owner.Valid() && !slices.Contains(scopes, apitoken.RatificationScope) {
		tok, err = identified.IssueIdentifiedOAuth(r.Context(), owner, scopes)
	} else {
		tok, err = issuer.IssueOAuth(r.Context(), subject, scopes, provider)
	}
	if err != nil {
		s.tokenLoginError(w, r, provider, "issue token failed", "issuance_failed", tokenDatabaseAttrs(err)...)
		return
	}

	// The actor is the verified subject itself — an OAuth login mints a
	// token for the human who just authenticated.
	s.logTokenEvent(r, "api_token_issued", tok, Identity{Subject: subject})

	s.writeJSON(w, r, http.StatusCreated, apiTokenCreatedResponse{
		apiTokenResponse: toTokenResponse(tok),
		Token:            tok.PlainText,
	})
}

// verifyOrdinaryLogin returns the token owner's subject, and the numeric
// account with its host when the provider can verify one. An ordinary sign-in
// does not need the number: a forge root or an answer the stricter read refuses
// falls back to the login alone, and that token stores no number. Both reads
// check first that the deployment's own client issued the token.
func verifyOrdinaryLogin(ctx context.Context, idp identity.IdentityProvider, token string) (identity.ForgeUser, string, error) {
	if device, ok := idp.(identity.DeviceIdentityProvider); ok {
		owner, err := device.VerifyDeviceIdentity(ctx, token)
		// The login-only read trims the name, and a subject must not depend on
		// which read produced it.
		_, login, _ := strings.Cut(owner.Subject, ":")
		if err == nil && owner.Valid() && login == strings.TrimSpace(login) {
			return owner, owner.Subject, nil
		}
		_, endpoint := errors.AsType[*identity.EndpointError](err)
		if err != nil && !endpoint && !errors.Is(err, identity.ErrInvalidForgeUser) {
			return identity.ForgeUser{}, "", err
		}
	}
	subject, err := idp.VerifyAccessToken(ctx, token)
	return identity.ForgeUser{}, subject, err
}

// PostgreSQL messages and Detail can contain the failing row.
func tokenDatabaseAttrs(err error) []slog.Attr {
	if pg, ok := errors.AsType[*pgconn.PgError](err); ok && pg.Code != "" {
		return []slog.Attr{slog.String("sqlstate", pg.Code), slog.String("constraint", pg.ConstraintName)}
	}
	return []slog.Attr{slog.String("database", "database_unavailable")}
}

func isTokenConfigError(err error) bool {
	_, endpoint := errors.AsType[*identity.EndpointError](err)
	return endpoint || errors.Is(err, identity.ErrNotConfigured) || errors.Is(err, identity.ErrClientCredentialUnconfigured)
}

func (s *Server) tokenVerificationFailure(w http.ResponseWriter, r *http.Request, provider string, err error) {
	if isTokenConfigError(err) {
		message := "OAuth token login requires an identity provider to be configured"
		if errors.Is(err, identity.ErrClientCredentialUnconfigured) {
			message = tokenLoginCredentialUnconfiguredMessage(provider)
		} else if _, ok := errors.AsType[*identity.EndpointError](err); ok {
			message = "configure a supported HTTPS forge root with matching API and OAuth authorities"
		}
		s.writeError(w, r, http.StatusServiceUnavailable, "tokens_unconfigured", message, map[string]any{"provider": provider})
		return
	}
	s.tokenVerificationRefused(w, r, provider, tokenLoginRefusalReason(err))
}

func (s *Server) tokenVerificationRefused(w http.ResponseWriter, r *http.Request, provider, reason string) {
	logger := s.cfg.Logger
	if reason == tokenLoginReasonIdentityMismatch {
		logger = logger.With("repo", s.cfg.OperatorRepo)
	}
	logger.LogAttrs(r.Context(), slog.LevelWarn, "token-login verification refused",
		slog.String("provider", provider), slog.String("reason", reason))
	s.writeError(w, r, http.StatusUnauthorized, "token_verification_failed",
		"the presented access token could not be verified", nil)
}

// Use typed failures only. Even writeError logs the original details (#1753).
func permissionFailureReason(err error) string {
	status, ok := errors.AsType[*identity.ForgeStatusError](err)
	switch {
	case errors.Is(err, identity.ErrRateLimited):
		return tokenLoginReasonRateLimited
	case ok && status.StatusCode >= 300 && status.StatusCode <= 599:
		return "forge_refused_" + strconv.Itoa(status.StatusCode)
	case errors.Is(err, identity.ErrTransport):
		return "transport_failure"
	case errors.Is(err, identity.ErrCredentialAccessor):
		return "credential_accessor_failure"
	case errors.Is(err, identity.ErrInvalidPermissionResponse):
		return "invalid_permission_response"
	default:
		return "permission_check_failed"
	}
}

func (s *Server) tokenLoginError(w http.ResponseWriter, r *http.Request, provider, message, reason string, extra ...slog.Attr) {
	attrs := []slog.Attr{
		slog.String("provider", provider), slog.String("repo", s.cfg.OperatorRepo),
		slog.String("reason", reason), slog.String("error_ref", RequestIDFrom(r.Context())),
	}
	s.cfg.Logger.LogAttrs(r.Context(), slog.LevelError, "token-login "+message, append(attrs, extra...)...)
	s.writeError(w, r, http.StatusInternalServerError, "internal_error", message, map[string]any{"reason": reason})
}

// Never grant the reserved scope by default or by delegation. Preserve the
// order and backing arrays of the configured scopes and authenticated identity.
func ordinaryTokenScopes(scopes []string) []string {
	out := make([]string, 0, len(scopes))
	for _, scope := range scopes {
		if scope != apitoken.RatificationScope {
			out = append(out, scope)
		}
	}
	return out
}

// isRunBoundSubject reports whether subject is a run-bound agent subject.
// bearerAuth stamps "mcp:run:<run_id>" on every fhm_ identity. It
// deliberately matches on the PREFIX rather than reusing
// scope_amendment.go's runBoundTokenRunID, which requires a parseable
// UUID: a malformed suffix (e.g. an fhk_ row self-minted under the old
// unbounded POST /v0/tokens with subject "mcp:run:garbage") must still be
// refused.
func isRunBoundSubject(subject string) bool {
	return strings.HasPrefix(subject, "mcp:run:")
}

// scopesExceeding returns EVERY requested scope absent from ceiling,
// de-duplicated and in request order, or nil when all are present. It is
// deny-by-default: an empty or nil ceiling admits no explicit scope.
func scopesExceeding(requested, ceiling []string) []string {
	held := make(map[string]bool, len(ceiling))
	for _, sc := range ceiling {
		held[sc] = true
	}
	var excess []string
	seen := make(map[string]bool, len(requested))
	for _, sc := range requested {
		if held[sc] || seen[sc] {
			continue
		}
		seen[sc] = true
		excess = append(excess, sc)
	}
	return excess
}

// apiTokenResponse mirrors the OpenAPI `ApiToken` schema. The
// plaintext is sent ONCE on POST (via apiTokenCreatedResponse) and
// never appears in any List/Get response.
type apiTokenResponse struct {
	ID         string     `json:"id"`
	Scopes     []string   `json:"scopes"`
	LastUsedAt *time.Time `json:"last_used_at"`
	CreatedAt  time.Time  `json:"created_at"`
	RevokedAt  *time.Time `json:"revoked_at"`
	// AuthMethod / Provider surface how the token was authenticated at
	// issue time (E39.3 / #1708): "static" for operator-minted tokens,
	// "oauth" + a provider (e.g. "github") for device-flow tokens. Both
	// omitempty so a legacy row predating the columns (empty) projects
	// byte-identically to before, and a static token omits Provider.
	AuthMethod string `json:"auth_method,omitempty"`
	Provider   string `json:"provider,omitempty"`
	// Subject is the provider-qualified identity the token is bound to
	// (e.g. "github:octocat"), the verified subject stamped at issue time.
	// Surfacing it on the mint 201 lets `fishhawk token login` / `token
	// list` show the operator which identity they authenticated as (#1755).
	// omitempty preserves byte-identical projection for a legacy row whose
	// subject is empty.
	Subject string `json:"subject,omitempty"`
}

// apiTokenCreatedResponse is the 201 body for POST /v0/tokens. The
// `token` field is the plaintext bearer string the caller stores;
// it's not retrievable later.
type apiTokenCreatedResponse struct {
	apiTokenResponse
	Token string `json:"token"`
}

func toTokenResponse(t *apitoken.Token) apiTokenResponse {
	return apiTokenResponse{
		ID:         t.ID.String(),
		Scopes:     t.Scopes,
		LastUsedAt: t.LastUsedAt,
		CreatedAt:  t.CreatedAt,
		RevokedAt:  t.RevokedAt,
		AuthMethod: t.AuthMethod,
		Provider:   t.Provider,
		Subject:    t.Subject,
	}
}

// handleCreateToken implements POST /v0/tokens. Mints a new token
// for the authenticated user and returns the plaintext exactly once.
//
// AUTH (#4503): these refusals, in order, each before anything is issued
// (so no token row and no api_token_issued audit row results):
//
//   - 401 auth_required for an anonymous caller;
//   - 403 first_officer_cannot_mint_tokens for a first-officer seat;
//   - 403 run_bound_cannot_mint_tokens for a run-bound (mcp:run:) subject;
//   - 403 insufficient_role (or account_unresolved) for a browser session
//     without the admin role, 503 when the role cannot be read
//     (requireCredentialRole);
//   - 403 scope_escalation_refused when any requested scope lies outside
//     the caller's scope CEILING; details.excess_scopes names every excess
//     scope, de-duplicated, in request order.
//
// A bearer is bounded by its resolved Identity.Scopes and a cookie by
// Config.OperatorDefaultScopes. Neither may delegate adr:ratify, even
// when present. An empty scopes list stays legal under any ceiling.
//
// TENANCY (#4506): the minted token inherits the caller's workspace
// account. A tenanted caller (Identity.AccountID set, from a tenanted
// bearer's row or a cookie session's resolved account) mints through
// IssueForAccount, so the new row's account_id is the caller's account
// and the minted bearer resolves to that account's view; a repository
// failure there is a 500 with no row. An untenanted caller (an operator
// token or an accountless session) mints through Issue, an untenanted row,
// exactly as before.
//
// Bootstrap (the very first token for an installation) is issued via the
// `fishhawkd token issue` CLI command, which calls APITokenRepo directly
// without going through this handler; its tokens are untenanted.
func (s *Server) handleCreateToken(w http.ResponseWriter, r *http.Request) {
	if s.cfg.APITokenRepo == nil {
		s.writeError(w, r, http.StatusServiceUnavailable, "tokens_unconfigured",
			"token endpoint requires APITokenRepo to be configured", nil)
		return
	}
	id := IdentityFrom(r.Context())
	if id.IsAnonymous() {
		s.writeError(w, r, http.StatusUnauthorized, "auth_required",
			"creating a token requires an authenticated session or an existing bearer token", nil)
		return
	}
	// A first-officer seat never mints itself a token (E85.6 / #4148). The
	// scope ceiling below would bound a seat-minted token to the seat's own
	// clamped set, but the refusal keeps the seat's token set exactly what
	// its captain attached.
	if firstofficer.IsSeatSubject(id.Subject) {
		s.writeError(w, r, http.StatusForbidden, "first_officer_cannot_mint_tokens",
			"a first-officer seat cannot mint API tokens; its captain attaches the seat credential", nil)
		return
	}
	// A run-bound agent never mints a token (#4503): an in-run fhm_ token
	// reaches this route through bearerAuth, and a minted fhk_ token would
	// outlive the run and escape its run binding. Refused before the
	// ceiling, so even a subset of the agent's own scopes is refused.
	if isRunBoundSubject(id.Subject) {
		s.writeError(w, r, http.StatusForbidden, "run_bound_cannot_mint_tokens",
			"a run-bound agent token cannot mint API tokens", nil)
		return
	}

	if !s.requireCredentialRole(w, r) {
		return
	}

	var req struct {
		Scopes []string `json:"scopes"`
	}
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"request body is not valid JSON or contains unknown fields",
			map[string]any{"error": err.Error()})
		return
	}

	// Scope ceiling (#4503): a bearer is bounded by its own resolved scopes;
	// a cookie session, which carries none, by the operator default set.
	ceiling := id.Scopes
	ceilingKind := "token_scopes"
	if id.TokenID == "" {
		ceiling = s.cfg.OperatorDefaultScopes
		ceilingKind = "operator_default_scopes"
	}
	if excess := scopesExceeding(req.Scopes, ordinaryTokenScopes(ceiling)); len(excess) > 0 {
		s.writeError(w, r, http.StatusForbidden, "scope_escalation_refused",
			"requested scopes exceed the scopes the caller can delegate",
			map[string]any{"excess_scopes": excess, "ceiling": ceilingKind})
		return
	}

	// Tenancy (#4506): a tenanted caller mints a token bound to its own
	// account; an untenanted caller (operator) mints an untenanted one.
	var tok *apitoken.Token
	var err error
	if id.AccountID != "" {
		tok, err = s.cfg.APITokenRepo.IssueForAccount(r.Context(), id.Subject, req.Scopes, id.AccountID)
	} else {
		tok, err = s.cfg.APITokenRepo.Issue(r.Context(), id.Subject, req.Scopes)
	}
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"issue token failed", map[string]any{"error": err.Error()})
		return
	}

	s.logTokenEvent(r, "api_token_issued", tok, id)

	s.writeJSON(w, r, http.StatusCreated, apiTokenCreatedResponse{
		apiTokenResponse: toTokenResponse(tok),
		Token:            tok.PlainText,
	})
}

// handleListTokens implements GET /v0/tokens. Returns the active
// tokens belonging to the authenticated user. Plaintext is never
// included.
func (s *Server) handleListTokens(w http.ResponseWriter, r *http.Request) {
	if s.cfg.APITokenRepo == nil {
		s.writeError(w, r, http.StatusServiceUnavailable, "tokens_unconfigured",
			"token endpoint requires APITokenRepo to be configured", nil)
		return
	}
	id := IdentityFrom(r.Context())
	if id.IsAnonymous() {
		s.writeError(w, r, http.StatusUnauthorized, "auth_required",
			"listing tokens requires an authenticated session or bearer token", nil)
		return
	}

	tokens, err := s.cfg.APITokenRepo.ListForSubject(r.Context(), id.Subject)
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"list tokens failed", map[string]any{"error": err.Error()})
		return
	}
	items := make([]apiTokenResponse, 0, len(tokens))
	for _, t := range tokens {
		items = append(items, toTokenResponse(t))
	}
	s.writeJSON(w, r, http.StatusOK, map[string]any{"items": items})
}

// handleRevokeToken implements DELETE /v0/tokens/{token_id}.
// Idempotent: a second revoke on the same token returns 204 with no
// state change. The repository's ownership check produces 403 if
// the caller doesn't own the token.
//
// No scope is required (#4503, deliberate): revocation only removes
// privilege, and the ownership check confines it to the caller's own
// subject. A run-bound subject is deliberately NOT refused here, so it can
// revoke an fhk_ row self-minted under the old unbounded POST /v0/tokens.
func (s *Server) handleRevokeToken(w http.ResponseWriter, r *http.Request) {
	if s.cfg.APITokenRepo == nil {
		s.writeError(w, r, http.StatusServiceUnavailable, "tokens_unconfigured",
			"token endpoint requires APITokenRepo to be configured", nil)
		return
	}
	id := IdentityFrom(r.Context())
	if id.IsAnonymous() {
		s.writeError(w, r, http.StatusUnauthorized, "auth_required",
			"revoking a token requires an authenticated session or bearer token", nil)
		return
	}

	tokenID, err := uuid.Parse(r.PathValue("token_id"))
	if err != nil {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"token_id must be a valid UUID",
			map[string]any{"field": "token_id", "got": r.PathValue("token_id")})
		return
	}

	tok, err := s.cfg.APITokenRepo.Revoke(r.Context(), tokenID, id.Subject)
	if err != nil {
		switch {
		case errors.Is(err, apitoken.ErrNotFound):
			s.writeError(w, r, http.StatusNotFound, "token_not_found",
				"no token with that id", map[string]any{"token_id": tokenID.String()})
		case errors.Is(err, apitoken.ErrForbidden):
			s.writeError(w, r, http.StatusForbidden, "token_forbidden",
				"caller does not own this token", nil)
		default:
			s.writeError(w, r, http.StatusInternalServerError, "internal_error",
				"revoke token failed", map[string]any{"error": err.Error()})
		}
		return
	}

	s.logTokenEvent(r, "api_token_revoked", tok, id)
	w.WriteHeader(http.StatusNoContent)
}

// logTokenEvent emits both a structured slog line and a chained
// audit entry on the global chain (E2.7) for token issuance /
// revocation. Only bound issuance records the forge identity. Neither
// event includes the bearer or hash.
//
// Audit append failures log a warning but don't unwind the token
// state change: by this point the row is already created or
// revoked. A missing audit row is a regression signal, not a
// reason to keep the caller from completing the request.
func (s *Server) logTokenEvent(r *http.Request, event string, tok *apitoken.Token, actor Identity) {
	s.cfg.Logger.LogAttrs(r.Context(), slog.LevelInfo, event,
		slog.String("token_id", tok.ID.String()),
		slog.String("subject", tok.Subject),
		slog.Any("scopes", tok.Scopes),
		slog.String("actor", actor.Subject),
		slog.String("actor_token_id", actor.TokenID),
		slog.String("request_id", RequestIDFrom(r.Context())),
	)
	if s.cfg.AuditRepo == nil {
		return
	}
	fields := map[string]any{
		"token_id":       tok.ID.String(),
		"subject":        tok.Subject,
		"scopes":         tok.Scopes,
		"actor":          actor.Subject,
		"actor_token_id": actor.TokenID,
		"request_id":     RequestIDFrom(r.Context()),
	}
	if event == "api_token_issued" && tok.ForgeHost != "" && tok.ForgeUserID > 0 {
		fields["forge_host"] = tok.ForgeHost
		fields["forge_user_id"] = tok.ForgeUserID
	}
	payload, _ := json.Marshal(fields)
	actorKind := audit.ActorUser
	actorSubject := actor.Subject
	if _, err := s.cfg.AuditRepo.AppendGlobalChained(r.Context(), audit.GlobalChainAppendParams{
		Timestamp:    time.Now().UTC(),
		Category:     event,
		ActorKind:    &actorKind,
		ActorSubject: &actorSubject,
		Payload:      payload,
		AccountID:    identityAccountID(r.Context()),
	}); err != nil {
		attrs := []slog.Attr{
			slog.String("event", event),
			slog.String("token_id", tok.ID.String()),
			slog.String("request_id", RequestIDFrom(r.Context())),
		}
		s.cfg.Logger.LogAttrs(r.Context(), slog.LevelWarn, "audit append failed for token event",
			append(attrs, tokenDatabaseAttrs(err)...)...)
	}
}
