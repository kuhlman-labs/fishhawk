package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/kuhlman-labs/fishhawk/backend/internal/account"
	"github.com/kuhlman-labs/fishhawk/backend/internal/apitoken"
	"github.com/kuhlman-labs/fishhawk/backend/internal/auth"
	"github.com/kuhlman-labs/fishhawk/backend/internal/dberr"
	"github.com/kuhlman-labs/fishhawk/backend/internal/firstofficer"
	"github.com/kuhlman-labs/fishhawk/backend/internal/hostdispatcher"
	"github.com/kuhlman-labs/fishhawk/backend/internal/identity"
	"github.com/kuhlman-labs/fishhawk/backend/internal/mcptoken"
	"github.com/kuhlman-labs/fishhawk/backend/internal/oauthas"
	"github.com/kuhlman-labs/fishhawk/backend/internal/oauthstore"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/watchseat"
)

// apitokenAuthenticator is the slice of apitoken.Repository
// bearerAuth uses. Defining the interface here lets tests inject
// a stub directly without pulling in the whole repository.
type apitokenAuthenticator interface {
	Authenticate(ctx context.Context, plaintext string) (*apitoken.Token, error)
}

// mcptokenAuthenticator is the runner-side counterpart to
// apitokenAuthenticator (E19.8 / #348). The middleware routes by
// prefix — `fhm_` to this; `fhk_` to apitokenAuthenticator —
// so the two interfaces never conflict on a single token string.
type mcptokenAuthenticator interface {
	Authenticate(ctx context.Context, plaintext string) (*mcptoken.Token, error)
}

// sessionAuthenticator is the slice of auth.Repository the
// resolver uses for browser cookie-backed sessions. Same test-seam
// convention as apitokenAuthenticator.
type sessionAuthenticator interface {
	Authenticate(ctx context.Context, plaintext string) (*auth.User, *auth.Session, error)
}

// ctxKey is unexported so callers must use the accessors below to
// pull values out of a request context.
type ctxKey int

const (
	ctxKeyRequestID ctxKey = iota
	ctxKeyIdentity
)

// Identity is the authenticated principal for a request. Subject
// is the only field every code path can rely on. The other fields
// vary by auth source:
//
//   - Bearer-token (CLI) flow: TokenID + Scopes are set; UserID +
//     SessionID stay empty.
//   - Cookie session (browser, E4.2) flow: UserID + SessionID
//     are set; Subject is "<provider>:<login>"; TokenID + Scopes
//     stay empty.
//
// Subject "anonymous" means no auth credential was presented (or
// the presented one didn't validate). Handlers that require an
// authenticated user check for that value and return 401.
type Identity struct {
	Subject   string
	TokenID   string
	Scopes    []string
	UserID    string
	SessionID string

	// AccountID is the workspace account resolved from the session,
	// token or run. It is empty for untenanted credentials, including
	// device login, and sessions whose account binding is gone.
	AccountID string

	// Pin the cookie's partition with its sign-in observation. Bearer
	// bindings (including ratification credentials) never populate these.
	cookieAccount   *uuid.UUID
	cookieForgeUser identity.ForgeUser

	// AuthMethod records how a bearer api_token was authenticated at
	// issue time: "static" for operator-minted tokens, "oauth" for tokens
	// minted through the OAuth device flow (E39.3 / #1708). Populated only
	// on the api_token bearer path from the authenticated token's
	// auth_method; empty for cookie-session and MCP-token identities. The
	// approval audit records it (approvals.go) so a decision's provenance
	// includes which credential kind acted.
	AuthMethod string

	// Together with Subject these are the API token's forge binding at
	// authentication time. Keep the numeric forge ID separate from the
	// session's local UserID. Ordinary sign-in tokens can carry it too. The
	// snapshot alone grants no authority.
	forgeProvider string
	forgeHost     string
	forgeUserID   int64

	// sessionForgeUserID is the numeric forge account ID of a browser
	// session's user, recorded at sign-in. It is kept apart from the token
	// binding above and grants nothing alone: repo_rule.go compares it with
	// the holder the forge reports.
	sessionForgeUserID int64

	// OAuthAudience is the RFC 8707 resource identifier an AS-issued (`fho_`)
	// access token was minted for. Set ONLY on the AS-issued bearer path in
	// bearerAuth, and ONLY after the token's audience validated against THIS
	// deployment's resource — so a non-empty value is proof the caller holds an
	// audience-validated OAuth identity. handleMCP's lifted (off-loopback)
	// authenticated-mode gate reads it: a bare fhk_/fhm_ token leaves it empty
	// and is refused off-host, keeping ADR-033's no-bare-bearer-off-host
	// invariant intact while the loopback refusal is lifted for OAuth.
	OAuthAudience string
}

// IsAnonymous reports whether i represents an unauthenticated
// caller. Equivalent to i.Subject == "" || i.Subject == "anonymous"
// — wrapping the check so every handler agrees on the convention.
func (i Identity) IsAnonymous() bool {
	return i.Subject == "" || i.Subject == "anonymous"
}

// RequestIDFrom returns the request ID set by the requestID middleware,
// or "" if the middleware did not run (e.g., direct handler tests).
func RequestIDFrom(ctx context.Context) string {
	v, _ := ctx.Value(ctxKeyRequestID).(string)
	return v
}

// IdentityFrom returns the Identity set by the auth middleware. The
// zero value is returned if no auth middleware ran.
func IdentityFrom(ctx context.Context) Identity {
	v, _ := ctx.Value(ctxKeyIdentity).(Identity)
	return v
}

var errRatificationLookup = errors.New("ratification credential lookup unavailable")

// RatificationCredential reports whether the presenting device credential
// still belongs to current. Callers must supply a fresh, independent forge
// observation at each decision, never request fields or a stored identity.
// A missing or mismatched credential returns false. An unavailable lookup
// returns false and an error. This check alone does not authorize approval.
func (s *Server) RatificationCredential(ctx context.Context, current identity.ForgeUser) (bool, error) {
	if ctx == nil {
		return false, nil
	}
	id := IdentityFrom(ctx)
	soleScope := []string{apitoken.RatificationScope}
	if id.AccountID != "" || approvalCredentialKind(id) != identity.CredentialDeviceFlow || !slices.Equal(id.Scopes, soleScope) {
		return false, nil
	}
	tokenID, err := uuid.Parse(id.TokenID)
	if err != nil || tokenID == uuid.Nil {
		return false, nil
	}
	if s.cfg.APITokenRepo == nil {
		return false, errRatificationLookup
	}
	// GetByID includes revoked rows. Never substitute another active token
	// for the same subject, or trust a row returned alongside an error.
	row, err := s.cfg.APITokenRepo.GetByID(ctx, tokenID)
	if errors.Is(err, apitoken.ErrNotFound) {
		return false, nil
	}
	if err != nil || row == nil {
		return false, errRatificationLookup
	}
	if row.ID != tokenID || row.IsRevoked() || row.AuthMethod != identity.CredentialDeviceFlow ||
		!slices.Equal(row.Scopes, soleScope) || row.AccountID != "" {
		return false, nil
	}
	request := identity.ForgeUser{
		Provider: id.forgeProvider, Subject: id.Subject, Host: id.forgeHost, UserID: id.forgeUserID,
	}
	stored := identity.ForgeUser{
		Provider: row.Provider, Subject: row.Subject, Host: row.ForgeHost, UserID: row.ForgeUserID,
	}
	return request == stored && request.Matches(current), nil
}

// requireWriteScope checks that the caller is authenticated and holds
// scope. Returns true when the caller may proceed. Returns false and
// writes a 401 (anonymous caller) or 403 (authenticated but missing
// scope) response when the check fails. Cookie-session callers
// (TokenID == "") bypass scope enforcement — they authenticate via
// GitHub OAuth and carry no explicit scope list. Despite the name the
// check is scope-agnostic: the read:audit-export export gate
// (E9.5 / #1608) enforces through it too.
func (s *Server) requireWriteScope(w http.ResponseWriter, r *http.Request, scope string) bool {
	id := IdentityFrom(r.Context())
	if id.IsAnonymous() {
		s.writeError(w, r, 401, "authentication_required",
			"an authenticated token is required", nil)
		return false
	}
	if id.TokenID != "" && !hasScope(id, scope) {
		s.writeError(w, r, 403, "insufficient_scope",
			"token is missing required scope: "+scope,
			map[string]any{"required_scope": scope})
		return false
	}
	return true
}

const requestIDMaxLen = 64

// requestID puts a per-request ID into the context and the
// X-Request-ID response header. A client-supplied X-Request-ID is
// honored if it's a non-empty string within length bounds; otherwise
// we generate 24 hex chars from crypto/rand.
func requestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.Header.Get("X-Request-ID")
		if id == "" || len(id) > requestIDMaxLen {
			id = newRequestID()
		}
		w.Header().Set("X-Request-ID", id)
		ctx := context.WithValue(r.Context(), ctxKeyRequestID, id)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func newRequestID() string {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		// crypto/rand.Read on Linux/macOS does not fail in practice; if
		// it does, return a constant rather than panic. Logging
		// middleware will surface the duplicate IDs, and the request
		// still completes.
		return "rngfail"
	}
	return hex.EncodeToString(b[:])
}

// statusRecorder captures the response status for the logging
// middleware. It assumes WriteHeader is called before any Write; if
// Write is called first, the recorded status stays at 200, which is
// what net/http would also report.
type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (s *statusRecorder) WriteHeader(code int) {
	s.status = code
	s.ResponseWriter.WriteHeader(code)
}

// Unwrap exposes the wrapped ResponseWriter to http.ResponseController,
// which reaches a wrapped writer ONLY through this convention. Without
// it, Flush/SetWriteDeadline/etc. return http.ErrNotSupported for every
// response that passes through the logging middleware — including the
// SSE stream the /mcp streamable-HTTP transport writes (#2390), whose
// bytes would then buffer until the handler returned.
//
// The go-sdk ignores the Flush error, so this is a streaming-LATENCY
// fix, not a correctness one: the response is identical either way, it
// just arrives all at once. Strictly additive, and it unblocks any
// future streaming endpoint on the same terms.
func (s *statusRecorder) Unwrap() http.ResponseWriter {
	return s.ResponseWriter
}

// logging emits one structured log line per request after the handler
// returns. Fields: method, path, status, duration_ms, request_id.
func logging(logger *slog.Logger) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start := time.Now()
			rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
			next.ServeHTTP(rec, r)
			logger.LogAttrs(r.Context(), slog.LevelInfo, "request",
				slog.String("method", r.Method),
				slog.String("path", r.URL.Path),
				slog.Int("status", rec.status),
				slog.Int64("duration_ms", time.Since(start).Milliseconds()),
				slog.String("request_id", RequestIDFrom(r.Context())),
			)
		})
	}
}

// recovery turns panics into 500 responses and an error log line.
// A panic that has already produced any response bytes can't be
// converted to a clean 500; the response will be whatever was already
// written, plus a connection close.
func recovery(logger *slog.Logger) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer func() {
				rec := recover()
				if rec == nil {
					return
				}
				logger.LogAttrs(r.Context(), slog.LevelError, "panic",
					slog.Any("recovered", rec),
					slog.String("request_id", RequestIDFrom(r.Context())),
					slog.String("method", r.Method),
					slog.String("path", r.URL.Path),
				)
				http.Error(w, "internal server error", http.StatusInternalServerError)
			}()
			next.ServeHTTP(w, r)
		})
	}
}

// bearerAuth resolves either a session cookie (browser flow,
// E4.2) or an Authorization: Bearer <fhk_...> token (CLI flow,
// E4.5) to an Identity. Tries the cookie first — if a browser is
// somehow carrying both, the cookie wins because it's bound to
// the user's GitHub identity rather than a long-lived secret.
// Absent / invalid credentials fall through to the anonymous
// identity; the middleware does NOT 401 on its own. Per-handler
// logic decides whether anonymous is acceptable.
//
// The one exception is a database-UNAVAILABLE condition (#764): if
// the authenticator for the credential actually presented fails
// because the database is unreachable (dberr.IsUnavailable), the
// middleware short-circuits with 503 service_unavailable instead of
// falling through to anonymous. Falling through would mask an outage
// as a per-handler 401 — telling the caller their credential is bad
// when in fact the lookup never ran. An ordinary bad-credential
// error (no matching row) is NOT unavailable, so it still falls
// through and the per-handler 401 is preserved when the DB is healthy.
//
// It is a Server method (not a free function) so it can reach
// s.writeError to emit the standard error envelope on the 503 path.
//
// Either repo may be nil — the bootstrap path can run without
// either backend, in which case the corresponding credential
// never resolves.
func (s *Server) bearerAuth(tokens apitokenAuthenticator, mcpTokens mcptokenAuthenticator, sessions sessionAuthenticator) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			id := Identity{Subject: "anonymous"}
			// fromTokenStore records that the api-token branch (fhk_) resolved
			// id: the ONLY branch allowed to carry a host-dispatcher subject
			// (ADR-104 Q4, E88.2 / #4526). See the post-resolution guard below.
			fromTokenStore := false
			var watch *watchseat.Seat // the live watch seat (ADR-151 D1, watch_seat_identity.go)

			// Cookie session first. Tied to a real forge user, so
			// handlers that index on Subject get a stable
			// "<provider>:<login>" value.
			if sessions != nil {
				if c, err := r.Cookie(auth.SessionCookieName); err == nil && c.Value != "" {
					user, sess, err := sessions.Authenticate(r.Context(), c.Value)
					if dberr.IsUnavailable(err) {
						s.writeDBUnavailable(w, r)
						return
					}
					if err == nil {
						id = Identity{
							Subject:   sessionSubject(user),
							UserID:    user.ID,
							SessionID: sess.ID,
							AccountID: sess.AccountID,

							sessionForgeUserID: user.GitHubUserID,
						}
						if acct, err := uuid.Parse(sess.AccountID); err == nil && acct != uuid.Nil {
							id.cookieAccount = &acct
							id.cookieForgeUser = sess.VerifiedForgeUser(user)
						}
					}
				}
			}

			// Bearer token, only if no session resolved. Routes by
			// prefix: `fhm_` to the MCP authenticator, `fhk_` (or
			// anything else) to the apitoken authenticator. The
			// prefix check is cheap (string compare, no allocation)
			// so the routing decision doesn't cost a DB round-trip.
			if id.IsAnonymous() {
				if tok, ok := tokenFromHeader(r); ok {
					switch {
					case mcpTokens != nil && mcptoken.HasPrefix(tok):
						rec, err := mcpTokens.Authenticate(r.Context(), tok)
						if dberr.IsUnavailable(err) {
							s.writeDBUnavailable(w, r)
							return
						}
						if err == nil {
							id = Identity{
								// Subject encodes the run scope so
								// handlers that audit auth or
								// enforce per-run access can read
								// it directly. Format mirrors the
								// existing "github:<login>" /
								// "service:<name>" convention.
								Subject: "mcp:run:" + rec.RunID.String(),
								TokenID: rec.ID.String(),
								Scopes:  append([]string(nil), rec.Scopes...),
							}
							// Populate AccountID from the token's own run
							// (ADR-057 / E44.5): an mcp:run token acts within
							// its run's tenant account, so the ownership
							// middleware bounds it exactly as a bearer token
							// bound to that account. The lookup is
							// UNCONDITIONAL: run.AccountGetter is a REQUIRED
							// run.Repository method (E44.11 / #2074), so no
							// wiring gap can produce an accountless mcp identity
							// — the branch that used to skip resolution when a
							// repo didn't implement the capability is gone by
							// construction. The
							// untenanted-run happy path is GetRunAccountID
							// returning "" with NO error → empty AccountID
							// (allowed). Any lookup ERROR fails CLOSED with 503:
							// a run-scoped token that cannot resolve its own
							// run's account must never fall through to a
							// resolved accountless identity, which
							// accountVisiblePage/handleListRuns would promote to
							// the global operator view (a run-scoped token
							// escalated to global read). A DB-unavailable error
							// is the same 503; an ordinary error mirrors it via
							// writeDBUnavailable rather than proceeding.
							if s.cfg.RunRepo == nil {
								// An UNCONFIGURED run repo cannot resolve the
								// account either, and the deleted type
								// assertion used to absorb it into the
								// accountless-identity fall-through. Same
								// fail-CLOSED posture as a lookup error.
								s.writeDBUnavailable(w, r)
								return
							}
							acct, aerr := s.cfg.RunRepo.GetRunAccountID(r.Context(), rec.RunID)
							if aerr != nil {
								s.writeDBUnavailable(w, r)
								return
							}
							id.AccountID = acct
						}
					case s.cfg.OAuthStore != nil && s.oauthAS.mode == oauthASEnabled && strings.HasPrefix(tok, oauthstore.AccessTokenPrefix):
						// AS-issued (`fho_`) access token. Entered ONLY when an
						// OAuth AS is actually enabled — with no AS there is no
						// resource to validate an audience against, so an fho_
						// token is never accepted (fail closed) and never even
						// dials the store.
						rec, err := s.cfg.OAuthStore.AuthenticateAccessToken(r.Context(), tok)
						if dberr.IsUnavailable(err) {
							// Mirror the #764 posture of the two sibling
							// branches: an outage is a 503, never a masked
							// per-handler 401.
							s.writeDBUnavailable(w, r)
							return
						}
						if err == nil && oauthas.ResourceMatches(rec.Audience, s.oauthAS.resource.String()) {
							// RFC 8707 audience validation. A foreign-audience
							// token leaves the ANONYMOUS identity on EVERY route
							// — validation lives HERE rather than only in
							// handleMCP because the /mcp tool client dials this
							// same REST API back with the caller's raw token
							// (mcproute.go newMCPHandler), so a handler-only
							// check would let every REST route accept a token
							// minted for another resource. AuthMethod is
							// deliberately left unset (its OpenAPI enum is
							// [static, oauth] and widening it is out of scope).
							id = Identity{
								Subject:       rec.Subject,
								TokenID:       rec.ID.String(),
								Scopes:        append([]string(nil), rec.Scopes...),
								AccountID:     rec.AccountID,
								OAuthAudience: rec.Audience,
							}
						}
						// Any other error (unknown/revoked/expired/malformed) or
						// a non-matching audience falls through to anonymous.
					case tokens != nil:
						rec, err := tokens.Authenticate(r.Context(), tok)
						if dberr.IsUnavailable(err) {
							s.writeDBUnavailable(w, r)
							return
						}
						if err == nil {
							id = Identity{
								Subject:       rec.Subject,
								TokenID:       rec.ID.String(),
								Scopes:        append([]string(nil), rec.Scopes...),
								AuthMethod:    rec.AuthMethod,
								forgeProvider: rec.Provider,
								forgeHost:     rec.ForgeHost,
								forgeUserID:   rec.ForgeUserID,
								// The token's own tenant account (ADR-057 /
								// E44.5): the ownership middleware bounds a
								// bearer request to it. Empty for untenanted /
								// operator tokens (NULL account_id).
								AccountID: rec.AccountID,
							}
							// A first-officer seat token (ADR-089 D2, E85.6 /
							// #4148) is clamped to the seat scope profile,
							// retired when its anchor is terminal, and bound to
							// its anchor's account. Every arm fails closed.
							if firstofficer.IsSeatSubject(rec.Subject) {
								seat, ok := s.resolveFirstOfficerSeat(w, r, id)
								if !ok {
									return
								}
								id = seat
							}
							if watchseat.IsSubject(rec.Subject) {
								var ok bool
								if id, watch, ok = s.resolveWatchSeat(w, r, id); !ok {
									return
								}
							}
							// A host-dispatcher token (ADR-104 Q4, E88.2 /
							// #4526) must carry a valid host-dispatcher/<host>
							// subject and is ALWAYS clamped to the dispatcher
							// profile, so a hand-minted dispatcher token holding
							// write:approvals still cannot approve.
							if hostdispatcher.IsSubject(rec.Subject) {
								if verr := hostdispatcher.ValidateSubject(rec.Subject); verr != nil {
									s.writeError(w, r, http.StatusUnauthorized, "invalid_token_subject",
										"host-dispatcher token subject is malformed; re-issue it with `fishhawkd token issue --subject host-dispatcher/<host>`",
										map[string]any{"error": verr.Error()})
									return
								}
								id.Scopes = hostdispatcher.ClampScopes(id.Scopes)
							}
							fromTokenStore = true
						}
					}
				}
			}

			// Post-resolution guard (ADR-104 Q4, E88.2 / #4526): the
			// host-dispatcher profile is granted ONLY through the api-token
			// store branch above, where the clamp runs. Any other branch that
			// produced a host-dispatcher subject — an AS-issued fho_ token, a
			// session, a run-bound fhm_ token — resets to anonymous. The fhm_
			// subject is the fixed mcp:run:<id> and a session subject is
			// <provider>:<login>, so today only the OAuth branch can reach this;
			// the guard is branch-agnostic so a future branch cannot either.
			if hostdispatcher.IsSubject(id.Subject) && !fromTokenStore {
				id = Identity{Subject: "anonymous"}
			}
			// Route allowlist (ADR-104 Q4 residual closed by the FO fix-up
			// ruling on #4526): a host-dispatcher subject may call ONLY the
			// routes the dispatcher uses (hostdispatcher.Routes()). Every
			// other route — run-minting (POST /v0/runs, recover), gate
			// decisions (scope amendments, crew escalations, scope
			// completeness), cancel, concurrency promote — is refused here,
			// before the handler and before any repository-configured check,
			// so write:runs / write:stages never reach beyond the list.
			if hostdispatcher.IsSubject(id.Subject) && !hostdispatcher.RouteAllowed(r.Method, r.URL.EscapedPath()) {
				s.writeError(w, r, http.StatusForbidden, "host_dispatcher_route_forbidden",
					"a host-dispatcher subject may call only the routes the host dispatcher uses; use an operator token for this route",
					map[string]any{"method": r.Method, "path": r.URL.Path})
				return
			}

			var watchOK bool
			if id, watchOK = s.fenceWatchSeat(w, r, id, watch); !watchOK {
				return
			}

			ctx := withWatchSeat(context.WithValue(r.Context(), ctxKeyIdentity, id), watch)
			ctx = account.WithCookieEvidence(ctx, id.cookieEvidence)
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

// writeDBUnavailable emits the 503 service_unavailable envelope used
// when an auth lookup fails because the database is unreachable
// (#764). Centralized so the three credential paths in bearerAuth
// stay identical.
func (s *Server) writeDBUnavailable(w http.ResponseWriter, r *http.Request) {
	s.writeError(w, r, http.StatusServiceUnavailable, "service_unavailable",
		"database unavailable; retry shortly", nil)
}

// --- Account-ownership authorization (ADR-057 / E44.5, #1829) ---

// cookieEvidence is bound to the final identity after credential selection
// and seat fences. A replacement principal cannot inherit a browser grant.
func (id Identity) cookieEvidence(ctx context.Context) account.CookieEvidence {
	current := IdentityFrom(ctx)
	if id.cookieAccount == nil || current.cookieAccount != id.cookieAccount ||
		current.TokenID != "" || current.SessionID != id.SessionID || current.UserID != id.UserID ||
		current.Subject != id.Subject || current.AccountID != id.AccountID || current.cookieForgeUser != id.cookieForgeUser {
		return account.CookieEvidence{}
	}
	session, sessionErr := uuid.Parse(id.SessionID)
	user, userErr := uuid.Parse(id.UserID)
	if sessionErr != nil || userErr != nil || session == uuid.Nil || user == uuid.Nil {
		return account.CookieEvidence{}
	}
	return account.CookieEvidence{SessionID: session, UserID: user, AccountID: *id.cookieAccount, ForgeUser: id.cookieForgeUser}
}

// AccountRoles resolves a cookie-session caller's role within its tenant
// account. Satisfied by *account.Store (accountdb-backed) in production and a
// fake in tests. Both consumers pass the authenticated request context.
type AccountRoles interface {
	MemberRole(ctx context.Context, accountID, provider, subject string) (string, error)
	// ApproveAsAdmin reads the role in the transaction in which fn writes.
	ApproveAsAdmin(ctx context.Context, accountID, provider, subject string, fn func(pgx.Tx, account.GrantRevision) error) (bool, error)
	// LoginMayCreateToken and StillAdmin decide where no cookie session
	// exists: at device login and at the OAuth token endpoint.
	LoginMayCreateToken(ctx context.Context, subject string, holder identity.ForgeUser) (bool, error)
	StillAdmin(ctx context.Context, tx pgx.Tx, accountID, provider, subject string, grant account.GrantRevision) (bool, error)
}

// accountTier classifies a run-scoped route for centralized account
// enforcement. Every tier carries the OWNERSHIP check (a tenanted run may be
// touched only by its own account); the two write tiers additionally carry
// cookie ROLE-BOUNDING. adminWrite is the destructive/admin surface (an admin
// role is required); memberWrite is the operator-decision surface (member or
// admin); readAccess carries ownership only, so a resolved cookie reading an
// untenanted run stays allowed.
type accountTier int

const (
	readAccess accountTier = iota
	memberWrite
	adminWrite
)

// providerFromSubject extracts the forge discriminator from an identity
// subject: "github:<login>" → "github", "gitlab:<user>" → "gitlab". A subject
// with no ":" is returned verbatim.
func providerFromSubject(subject string) string {
	if i := strings.IndexByte(subject, ':'); i >= 0 {
		return subject[:i]
	}
	return subject
}

// enforceAccount applies the ownership + (write-tier) cookie role-bounding
// checks for an already-resolved run. Returns true when the request may
// proceed; on denial it writes the error envelope and returns false.
//
// (a) OWNERSHIP (all tiers): a tenanted run (AccountID != "") whose account
// disagrees with the caller's Identity.AccountID → 403 account_forbidden. An
// untenanted run (AccountID == "") is allowed — the NULL-allow window #1830
// closes once every row is populated.
//
// (a2) REPO VISIBILITY (readAccess ONLY, #2071): with a mirror wired, a
// filtered caller (cookie session, non-admin) READING a run whose repo they
// hold no forge `read` on → 403 repo_forbidden. A filter that cannot function
// → 503. With no mirror wired the check is inert. Write tiers are deliberately
// NOT gated on this non-authoritative read mirror.
//
// (b) COOKIE ROLE-BOUNDING (write tiers only, resolved OAuth cookie only —
// SessionID != "" && TokenID == ""): an empty AccountID on a write is 403
// account_unresolved (a pre-gate / de-tenanted session must not write).
// adminWrite requires a positive admin decision even if AccountRoles is
// unwired. memberWrite admits any account-bound session. Bearer and MCP
// identities carry a TokenID and remain bounded by ownership alone here.
func (s *Server) enforceAccount(w http.ResponseWriter, r *http.Request, tier accountTier, runRow *run.Run) bool {
	id := IdentityFrom(r.Context())

	// (a) Ownership.
	if runRow.AccountID != "" && id.AccountID != runRow.AccountID {
		s.writeError(w, r, http.StatusForbidden, "account_forbidden",
			"this run belongs to a different workspace account", nil)
		return false
	}

	// (a2) REPO VISIBILITY (ADR-057 Amendment A2 / #2071). Applied here, once,
	// so every READ wrapper — requireRunAccount, requireStageAccount,
	// requireConcernAccount at readAccess — inherits it and the run / stage /
	// artifact / per-run-audit / concern point reads are covered CENTRALLY
	// rather than handler by handler.
	//
	// It is scoped to readAccess ON PURPOSE (fix-up, #2071). The mirror is a
	// NON-AUTHORITATIVE, TTL'd cache of a forge read permission, and #2071
	// scopes it to read VISIBILITY only. Applying it to memberWrite /
	// adminWrite would let a cached deny — including one a forge fault
	// produced — block a caller whose CURRENT live forge permission authorizes
	// the action, and would reject an approval before E39's live
	// decision-point PermissionLevel check ever runs. Write and approval
	// eligibility stay exactly where they were: ownership, the cookie
	// role-bounding below, and the live checks the write paths already make.
	//
	// Failure classes stay separated: a forge fault makes the repo not visible
	// (403 repo_forbidden, same as a genuine deny, logged at WARN by the
	// mirror); a store / role-resolution fault is a 503.
	if tier == readAccess {
		filter, ferr := s.repoFilterFor(r.Context())
		if ferr != nil {
			s.writeRepoFilterUnavailable(w, r)
			return false
		}
		if filter != nil && !s.repoVisibleOr403(w, r, filter, runRow.Repo) {
			return false
		}
		// (b) Cookie role-bounding does not apply to reads.
		return true
	}

	// (b) Cookie role-bounding, write tiers only.
	if id.SessionID == "" || id.TokenID != "" {
		// Not a resolved OAuth cookie (bearer / mcp / anonymous): ownership
		// alone governs.
		return true
	}
	if id.AccountID == "" {
		s.writeError(w, r, http.StatusForbidden, "account_unresolved",
			"session is not bound to a workspace account; sign in again", nil)
		return false
	}
	var role string
	if s.cfg.AccountRoles != nil {
		var err error
		role, err = s.cfg.AccountRoles.MemberRole(r.Context(), id.AccountID,
			providerFromSubject(id.Subject), id.Subject)
		if err != nil {
			s.writeError(w, r, http.StatusServiceUnavailable, "service_unavailable",
				"could not resolve workspace account role; retry shortly", nil)
			return false
		}
	}
	if tier == adminWrite && role != account.RoleAdmin {
		s.writeError(w, r, http.StatusForbidden, "insufficient_role",
			"this action requires the admin role in the workspace account", nil)
		return false
	}
	return true
}

// requireRunAccount wraps a run-scoped handler ({run_id} in the path) with the
// tiered account enforcement. It resolves the run WITH its account and enforces
// before calling next. When the run can't be resolved (no repo, bad UUID, not
// found, load error) it FALLS THROUGH to next unchanged, so the handler
// produces its own 503/400/404 — the wrapper never alters a request's
// non-authz error surface.
func (s *Server) requireRunAccount(tier accountTier, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		runRow, ok := s.resolveRunForAuthz(r, r.PathValue("run_id"))
		if ok && !s.enforceAccount(w, r, tier, runRow) {
			return
		}
		next(w, r)
	}
}

// requireStageAccount wraps a stage-scoped handler ({stage_id}): stage_id ->
// stage.RunID -> run -> account. Same fall-through-on-unresolvable contract as
// requireRunAccount.
func (s *Server) requireStageAccount(tier accountTier, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		runRow, ok := s.resolveRunForStage(r, r.PathValue("stage_id"))
		if ok && !s.enforceAccount(w, r, tier, runRow) {
			return
		}
		next(w, r)
	}
}

// requireConcernAccount wraps a concern-scoped handler ({concern_id}):
// concern_id -> concern.RunID -> run -> account. Same fall-through contract.
func (s *Server) requireConcernAccount(tier accountTier, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		runRow, ok := s.resolveRunForConcern(r, r.PathValue("concern_id"))
		if ok && !s.enforceAccount(w, r, tier, runRow) {
			return
		}
		next(w, r)
	}
}

// resolveRunForAuthz loads the run named by rawRunID WITH its account. ok=false
// (fall through to the handler) when no run repo is wired, the id is not a
// UUID, or the load fails/404s — the wrapper must not change those surfaces.
func (s *Server) resolveRunForAuthz(r *http.Request, rawRunID string) (*run.Run, bool) {
	if s.cfg.RunRepo == nil {
		return nil, false
	}
	id, err := uuid.Parse(rawRunID)
	if err != nil {
		return nil, false
	}
	rn, err := s.cfg.RunRepo.GetRun(r.Context(), id)
	if err != nil {
		return nil, false
	}
	return rn, true
}

// resolveRunForStage resolves stage_id -> stage.RunID -> run. ok=false on any
// unresolvable step (fall through).
func (s *Server) resolveRunForStage(r *http.Request, rawStageID string) (*run.Run, bool) {
	if s.cfg.RunRepo == nil {
		return nil, false
	}
	sid, err := uuid.Parse(rawStageID)
	if err != nil {
		return nil, false
	}
	st, err := s.cfg.RunRepo.GetStage(r.Context(), sid)
	if err != nil {
		return nil, false
	}
	rn, err := s.cfg.RunRepo.GetRun(r.Context(), st.RunID)
	if err != nil {
		return nil, false
	}
	return rn, true
}

// resolveRunForConcern resolves concern_id -> concern.RunID -> run. ok=false on
// any unresolvable step (no concern/run repo, bad UUID, not found).
func (s *Server) resolveRunForConcern(r *http.Request, rawConcernID string) (*run.Run, bool) {
	if s.cfg.ConcernRepo == nil || s.cfg.RunRepo == nil {
		return nil, false
	}
	cid, err := uuid.Parse(rawConcernID)
	if err != nil {
		return nil, false
	}
	cs, err := s.cfg.ConcernRepo.GetByIDs(r.Context(), []uuid.UUID{cid})
	if err != nil || len(cs) == 0 {
		return nil, false
	}
	rn, err := s.cfg.RunRepo.GetRun(r.Context(), cs[0].RunID)
	if err != nil {
		return nil, false
	}
	return rn, true
}

// tokenFromHeader extracts a Fishhawk bearer token from the
// Authorization header. Returns ("", false) when no Bearer header
// is present or the scheme isn't "Bearer". Token shape (prefix,
// length) is the Authenticate path's job to validate.
func tokenFromHeader(r *http.Request) (string, bool) {
	h := r.Header.Get("Authorization")
	const prefix = "Bearer "
	if !strings.HasPrefix(h, prefix) {
		return "", false
	}
	return h[len(prefix):], true
}

// sessionSubject builds the provider-qualified subject for a cookie
// session (E66.4 / #2392). Before this it was hardcoded "github:" +
// login regardless of user.Provider, so a GitLab browser sign-in (live
// since E44.22 / #2109) minted a github:-prefixed subject that the GitLab
// identity provider could never resolve — the exact hazard
// oauthauthorize.go's APPROVE branch already worked around by reading
// auth.User.Provider rather than parsing the subject.
//
// An EMPTY Provider falls back to github. Rows predating the provider
// column read as "", and those sessions must keep their exact current
// subject: that fallback is what makes a GitHub-only deployment
// byte-identical across this change.
func sessionSubject(user *auth.User) string {
	provider := user.Provider
	if provider == "" {
		provider = identity.ProviderGitHub
	}
	return provider + ":" + user.GitHubLogin
}
