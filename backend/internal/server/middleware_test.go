package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/kuhlman-labs/fishhawk/backend/internal/account"
	"github.com/kuhlman-labs/fishhawk/backend/internal/apitoken"
	"github.com/kuhlman-labs/fishhawk/backend/internal/auth"
	"github.com/kuhlman-labs/fishhawk/backend/internal/identity"
	"github.com/kuhlman-labs/fishhawk/backend/internal/mcptoken"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

func TestRequestID_GeneratesWhenAbsent(t *testing.T) {
	var captured string
	h := requestID(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		captured = RequestIDFrom(r.Context())
	}))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))

	if captured == "" {
		t.Fatal("expected a generated request ID on the context")
	}
	if got := rec.Header().Get("X-Request-ID"); got != captured {
		t.Errorf("X-Request-ID header = %q, want %q", got, captured)
	}
}

func TestRequestID_HonorsClientID(t *testing.T) {
	const supplied = "trace-1234"
	var captured string
	h := requestID(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		captured = RequestIDFrom(r.Context())
	}))
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("X-Request-ID", supplied)
	h.ServeHTTP(httptest.NewRecorder(), req)

	if captured != supplied {
		t.Errorf("captured = %q, want %q", captured, supplied)
	}
}

func TestRequestID_RejectsOversizedClientID(t *testing.T) {
	huge := strings.Repeat("a", requestIDMaxLen+1)
	var captured string
	h := requestID(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		captured = RequestIDFrom(r.Context())
	}))
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("X-Request-ID", huge)
	h.ServeHTTP(httptest.NewRecorder(), req)

	if captured == huge {
		t.Error("oversized client ID should have been replaced with a generated one")
	}
	if captured == "" {
		t.Error("expected a generated request ID after rejection")
	}
}

func TestRecovery_CatchesPanicAndLogs(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	h := recovery(logger)(http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {
		panic("boom")
	}))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))

	if rec.Code != http.StatusInternalServerError {
		t.Errorf("status = %d, want 500", rec.Code)
	}
	logs := buf.String()
	if !strings.Contains(logs, `"msg":"panic"`) {
		t.Errorf("log missing panic event:\n%s", logs)
	}
	if !strings.Contains(logs, "boom") {
		t.Errorf("log missing recovered value:\n%s", logs)
	}
}

func TestBearerAuth_NoHeader_Anonymous(t *testing.T) {
	s := newServer(t, newFakeRepo())
	var captured Identity
	h := s.bearerAuth(nil, nil, nil)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		captured = IdentityFrom(r.Context())
	}))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))

	if !captured.IsAnonymous() {
		t.Errorf("identity = %+v, want anonymous", captured)
	}
}

// stubAPITokenAuth is a minimal apitokenAuthenticator that returns a
// fixed (token, err) pair. Used to drive the dberr classification seam
// without a real repository.
type stubAPITokenAuth struct {
	tok *apitoken.Token
	err error
}

func (s stubAPITokenAuth) Authenticate(context.Context, string) (*apitoken.Token, error) {
	return s.tok, s.err
}

// TestBearerAuth_DBUnavailable_Returns503 is the cross-seam case
// (#764): the apitoken authenticator fails because the database is
// unreachable (an error wrapping *pgconn.ConnectError). The middleware
// must classify it via dberr and short-circuit with 503
// service_unavailable rather than masking the outage as a fall-through
// 401. Drives dberr → middleware → error envelope end-to-end (cf. #618).
func TestBearerAuth_DBUnavailable_Returns503(t *testing.T) {
	s := newServer(t, newFakeRepo())
	dbDown := fmt.Errorf("apitoken: lookup: %w", &pgconn.ConnectError{})
	auth := stubAPITokenAuth{err: dbDown}

	var handlerRan bool
	h := s.bearerAuth(auth, nil, nil)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		handlerRan = true
	}))

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Authorization", "Bearer fhk_deadbeef")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "service_unavailable") {
		t.Errorf("body missing service_unavailable code:\n%s", rec.Body.String())
	}
	if handlerRan {
		t.Error("handler should not run on a 503 short-circuit")
	}
}

// stubSessionAuth implements sessionAuthenticator with a fixed return
// so the cookie path's dberr classification seam can be driven without a
// real session repository.
type stubSessionAuth struct {
	user *auth.User
	sess *auth.Session
	err  error
}

func (s stubSessionAuth) Authenticate(context.Context, string) (*auth.User, *auth.Session, error) {
	return s.user, s.sess, s.err
}

// TestBearerAuth_SessionDBUnavailable_Returns503 mirrors the apitoken
// 503 seam for the cookie path (#764): the session authenticator fails
// because the database is unreachable, so the middleware must
// short-circuit with 503 rather than fall through to anonymous. Without
// this test the cookie path's dberr guard could be dropped in a refactor
// with nothing to catch it.
func TestBearerAuth_SessionDBUnavailable_Returns503(t *testing.T) {
	s := newServer(t, newFakeRepo())
	dbDown := fmt.Errorf("auth: lookup: %w", &pgconn.ConnectError{})
	sessions := stubSessionAuth{err: dbDown}

	var handlerRan bool
	h := s.bearerAuth(nil, nil, sessions)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		handlerRan = true
	}))

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: "fhs_deadbeef"})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "service_unavailable") {
		t.Errorf("body missing service_unavailable code:\n%s", rec.Body.String())
	}
	if handlerRan {
		t.Error("handler should not run on a 503 short-circuit")
	}
}

// TestBearerAuth_CookiePathStampsAccountID pins the E44.3 identity
// stamping: the cookie path copies the session row's account binding
// onto Identity.AccountID (and leaves it empty for unbound sessions,
// which /v0/auth/me then refuses).
func TestBearerAuth_CookiePathStampsAccountID(t *testing.T) {
	s := newServer(t, newFakeRepo())
	const boundAccount = "11111111-2222-3333-4444-555555555555"
	sessions := stubSessionAuth{
		user: &auth.User{ID: "u-1", GitHubLogin: "octocat"},
		sess: &auth.Session{ID: "s-1", UserID: "u-1", AccountID: boundAccount},
	}

	var captured Identity
	h := s.bearerAuth(nil, nil, sessions)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		captured = IdentityFrom(r.Context())
	}))
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: "fhs_deadbeef"})
	h.ServeHTTP(httptest.NewRecorder(), req)

	if captured.AccountID != boundAccount {
		t.Errorf("Identity.AccountID = %q, want %q", captured.AccountID, boundAccount)
	}
}

// TestBearerAuth_MCPTokenDBUnavailable_Returns503 mirrors the apitoken
// 503 seam for the MCP-token (fhm_) path (#764): the MCP authenticator
// fails because the database is unreachable. Guards the third dberr
// short-circuit in bearerAuth against a silent refactor regression.
func TestBearerAuth_MCPTokenDBUnavailable_Returns503(t *testing.T) {
	s := newServer(t, newFakeRepo())
	dbDown := fmt.Errorf("mcptoken: lookup: %w", &pgconn.ConnectError{})
	mcpAuth := &stubMCPAuthenticator{err: dbDown}

	var handlerRan bool
	h := s.bearerAuth(nil, mcpAuth, nil)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		handlerRan = true
	}))

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Authorization", "Bearer fhm_deadbeef")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "service_unavailable") {
		t.Errorf("body missing service_unavailable code:\n%s", rec.Body.String())
	}
	if handlerRan {
		t.Error("handler should not run on a 503 short-circuit")
	}
}

// TestBearerAuth_BadToken_HealthyDB_FallsThrough is the invariant the
// 503 change must NOT break: when the DB is healthy and the token is
// simply wrong (apitoken.ErrNotFound), the middleware falls through to
// the anonymous identity — the per-handler 401 is preserved, not a 503.
func TestBearerAuth_BadToken_HealthyDB_FallsThrough(t *testing.T) {
	s := newServer(t, newFakeRepo())
	auth := stubAPITokenAuth{err: apitoken.ErrNotFound}

	var captured Identity
	h := s.bearerAuth(auth, nil, nil)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		captured = IdentityFrom(r.Context())
	}))

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Authorization", "Bearer fhk_deadbeef")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (handler ran with anonymous identity)", rec.Code)
	}
	if !captured.IsAnonymous() {
		t.Errorf("identity = %+v, want anonymous fall-through on a bad token", captured)
	}
}

// TestBearerAuth_StaticToken_ThreadsAuthMethod is the static-token
// regression (#1708): a valid static api_token (auth_method='static')
// authenticates, reaches the handler with a non-anonymous identity, and
// carries its auth_method onto the Identity so the approval audit can
// record the credential kind.
func TestBearerAuth_StaticToken_ThreadsAuthMethod(t *testing.T) {
	s := newServer(t, newFakeRepo())
	tok := &apitoken.Token{Subject: "github:42", Scopes: []string{"runs:read"}, AuthMethod: "static"}
	auth := stubAPITokenAuth{tok: tok}

	var captured Identity
	h := s.bearerAuth(auth, nil, nil)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		captured = IdentityFrom(r.Context())
	}))
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Authorization", "Bearer fhk_static_token_xxxx")
	h.ServeHTTP(httptest.NewRecorder(), req)

	if captured.IsAnonymous() {
		t.Fatalf("expected non-anonymous identity, got %+v", captured)
	}
	if captured.Subject != "github:42" {
		t.Errorf("Subject = %q, want github:42", captured.Subject)
	}
	if captured.AuthMethod != "static" {
		t.Errorf("AuthMethod = %q, want static", captured.AuthMethod)
	}
}

// TestBearerAuth_APIToken_StampsAccountID pins the E44.5 identity stamping on
// the api_token bearer path: the resolved token's AccountID is threaded onto
// Identity.AccountID so the account-ownership middleware can bound the request.
func TestBearerAuth_APIToken_StampsAccountID(t *testing.T) {
	s := newServer(t, newFakeRepo())
	const acct = "22222222-3333-4444-5555-666666666666"
	tok := &apitoken.Token{Subject: "github:42", Scopes: []string{"read:runs"}, AccountID: acct}
	auth := stubAPITokenAuth{tok: tok}

	var captured Identity
	h := s.bearerAuth(auth, nil, nil)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		captured = IdentityFrom(r.Context())
	}))
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Authorization", "Bearer fhk_token_with_account")
	h.ServeHTTP(httptest.NewRecorder(), req)

	if captured.AccountID != acct {
		t.Errorf("Identity.AccountID = %q, want %q", captured.AccountID, acct)
	}
}

// TestBearerAuth_MCPToken_StampsAccountIDFromRun pins the E44.5 identity
// stamping on the mcp:run path: the token's AccountID is loaded from its OWN
// run via GetRunAccountID — now a REQUIRED run.Repository method (E44.11 /
// #2074), called unconditionally — so an mcp:run token is bounded to its run's
// tenant account exactly as a bearer token bound to that account.
func TestBearerAuth_MCPToken_StampsAccountIDFromRun(t *testing.T) {
	fr := newFakeRepo()
	runID := uuid.New()
	const acct = "33333333-4444-5555-6666-777777777777"
	fr.runs[runID] = &run.Run{ID: runID, AccountID: acct}
	s := newServer(t, fr)

	mcpAuth := &stubMCPAuthenticator{token: &mcptoken.Token{
		ID:        uuid.New(),
		RunID:     runID,
		ExpiresAt: time.Now().UTC().Add(time.Hour),
		Scopes:    []string{"mcp:read"},
	}}

	var captured Identity
	h := s.bearerAuth(nil, mcpAuth, nil)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		captured = IdentityFrom(r.Context())
	}))
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Authorization", "Bearer "+mcptoken.TokenPrefix+"matchingplaintext")
	h.ServeHTTP(httptest.NewRecorder(), req)

	if captured.AccountID != acct {
		t.Errorf("mcp Identity.AccountID = %q, want %q (loaded from its run)", captured.AccountID, acct)
	}
}

// Compile-time assertion that run.Repository's method set includes
// GetRunAccountID (E44.11 / #2074). This is the done-means of the promotion
// from an OPTIONAL type-asserted capability to a required method: a future
// refactor pulling GetRunAccountID back off Repository must break the BUILD
// here rather than silently restore the `!ok` degrade that let a wiring gap
// produce an accountless — and therefore globally-visible — mcp:run identity.
var _ run.AccountGetter = run.Repository(nil)

// TestBearerAuth_MCPToken_NilRunRepo_Returns503 pins the guard that replaced
// the deleted type-assertion prelude for an UNCONFIGURED run repo. A nil repo
// used to be absorbed by the `!ok` branch and fall through to a RESOLVED but
// accountless mcp identity — the globally-visible identity #2074 describes. It
// now fails CLOSED with 503 exactly like a lookup error.
func TestBearerAuth_MCPToken_NilRunRepo_Returns503(t *testing.T) {
	s := New(Config{})
	mcpAuth := &stubMCPAuthenticator{token: &mcptoken.Token{
		ID:        uuid.New(),
		RunID:     uuid.New(),
		ExpiresAt: time.Now().UTC().Add(time.Hour),
		Scopes:    []string{"mcp:read"},
	}}

	var handlerRan bool
	h := s.bearerAuth(nil, mcpAuth, nil)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		handlerRan = true
	}))
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Authorization", "Bearer "+mcptoken.TokenPrefix+"matchingplaintext")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 (fail closed on an unconfigured run repo)", rec.Code)
	}
	if handlerRan {
		t.Error("handler should not run when the account cannot be resolved")
	}
}

// TestBearerAuth_MCPToken_UntenantedRun_AllowedWithEmptyAccount pins the
// untenanted HAPPY PATH of the now-unconditional mcp:run account lookup: a run
// with a NULL account_id resolves as ("", nil), which is NOT an error — the
// identity carries an empty AccountID and the request is ALLOWED through to the
// handler. Distinguishing this from the fail-closed error branches is the point:
// promoting AccountGetter to a required method must not turn untenanted runs
// into 503s.
func TestBearerAuth_MCPToken_UntenantedRun_AllowedWithEmptyAccount(t *testing.T) {
	fr := newFakeRepo()
	runID := uuid.New()
	fr.runs[runID] = &run.Run{ID: runID} // AccountID "" → untenanted NULL row
	s := newServer(t, fr)

	mcpAuth := &stubMCPAuthenticator{token: &mcptoken.Token{
		ID:        uuid.New(),
		RunID:     runID,
		ExpiresAt: time.Now().UTC().Add(time.Hour),
		Scopes:    []string{"mcp:read"},
	}}

	var captured Identity
	var handlerRan bool
	h := s.bearerAuth(nil, mcpAuth, nil)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		handlerRan = true
		captured = IdentityFrom(r.Context())
	}))
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Authorization", "Bearer "+mcptoken.TokenPrefix+"matchingplaintext")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if !handlerRan {
		t.Fatalf("handler did not run for an untenanted run (status = %d, body=%s)", rec.Code, rec.Body.String())
	}
	if captured.AccountID != "" {
		t.Errorf("mcp Identity.AccountID = %q, want \"\" (untenanted run)", captured.AccountID)
	}
	if captured.Subject != "mcp:run:"+runID.String() {
		t.Errorf("mcp Identity.Subject = %q, want mcp:run:%s", captured.Subject, runID)
	}
}

// TestBearerAuth_MCPToken_AccountLookupError_FallsThrough covers the
// non-unavailable error branch of the mcp:run AccountID-population path: when
// GetRunAccountID returns an ordinary (not DB-unavailable) error, the lookup
// must FAIL CLOSED with 503 rather than fall through to a resolved accountless
// identity. An accountless-but-resolved mcp identity would gain
// accountless-operator GLOBAL visibility on the unwrapped collection/export
// endpoints (accountVisiblePage's `if acct == "" { return page }`
// short-circuit) — a run-scoped token promoted to the global operator tier. A
// token that cannot resolve its own run's account must never reach a handler.
func TestBearerAuth_MCPToken_AccountLookupError_FallsThrough(t *testing.T) {
	fr := newFakeRepo()
	runID := uuid.New()
	fr.runs[runID] = &run.Run{ID: runID, AccountID: "44444444-5555-6666-7777-888888888888"}
	// A plain error is NOT dberr.IsUnavailable, but GetRunAccountID's failure
	// must still fail closed with 503, not fall through to a global-visibility
	// accountless identity.
	fr.getErr = fmt.Errorf("account lookup failed")
	s := newServer(t, fr)

	mcpAuth := &stubMCPAuthenticator{token: &mcptoken.Token{
		ID:        uuid.New(),
		RunID:     runID,
		ExpiresAt: time.Now().UTC().Add(time.Hour),
		Scopes:    []string{"mcp:read"},
	}}

	var handlerRan bool
	h := s.bearerAuth(nil, mcpAuth, nil)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		handlerRan = true
	}))
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Authorization", "Bearer "+mcptoken.TokenPrefix+"matchingplaintext")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 (fail closed on an account lookup error)", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "service_unavailable") {
		t.Errorf("body missing service_unavailable code:\n%s", rec.Body.String())
	}
	if handlerRan {
		t.Error("handler should not run when the run-scoped token cannot resolve its account")
	}
}

// TestBearerAuth_MCPToken_AccountLookupDBUnavailable_Returns503 covers the
// DB-unavailable branch of the mcp:run AccountID-population path: when
// GetRunAccountID fails because the database is unreachable, the middleware
// short-circuits with 503 rather than masking the outage as an untenanted
// (empty-account) identity that would then be denied on its own tenanted run.
func TestBearerAuth_MCPToken_AccountLookupDBUnavailable_Returns503(t *testing.T) {
	fr := newFakeRepo()
	runID := uuid.New()
	fr.runs[runID] = &run.Run{ID: runID, AccountID: "44444444-5555-6666-7777-888888888888"}
	fr.getErr = fmt.Errorf("run: account lookup: %w", &pgconn.ConnectError{})
	s := newServer(t, fr)

	mcpAuth := &stubMCPAuthenticator{token: &mcptoken.Token{
		ID:        uuid.New(),
		RunID:     runID,
		ExpiresAt: time.Now().UTC().Add(time.Hour),
		Scopes:    []string{"mcp:read"},
	}}

	var handlerRan bool
	h := s.bearerAuth(nil, mcpAuth, nil)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		handlerRan = true
	}))
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Authorization", "Bearer "+mcptoken.TokenPrefix+"matchingplaintext")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "service_unavailable") {
		t.Errorf("body missing service_unavailable code:\n%s", rec.Body.String())
	}
	if handlerRan {
		t.Error("handler should not run on a 503 short-circuit")
	}
}

func TestLogging_EmitsStructuredEvent(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, nil))

	// Wrap with requestID first so the log line carries one.
	h := requestID(logging(logger)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTeapot)
		_, _ = io.WriteString(w, "short and stout")
	})))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/foo", nil))

	out := buf.String()
	for _, want := range []string{
		`"msg":"request"`,
		`"method":"GET"`,
		`"path":"/foo"`,
		`"status":418`,
		`"request_id":`,
		`"duration_ms":`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("log missing %s:\n%s", want, out)
		}
	}
}

// --- Repo-scoped visibility in the account middleware (#2071) ---

// runAccessRequest builds a run-scoped request carrying id, as the
// requireRunAccount wrapper sees it after routing.
func runAccessRequest(runID uuid.UUID, id Identity) *http.Request {
	req := httptest.NewRequest(http.MethodGet, "/v0/runs/"+runID.String(), nil)
	req.SetPathValue("run_id", runID.String())
	return withIdentity(req, id)
}

// visibilityRunServer wires a run repo holding one run on repo, plus a mirror
// and a role, so the tiered middleware can be driven end to end.
func visibilityRunServer(t *testing.T, repo string, vis RepoVisibility, role string) (*Server, *run.Run) {
	t.Helper()
	fr := newFakeRepo()
	rn := &run.Run{ID: uuid.New(), Repo: repo, WorkflowID: "feature_change",
		State: run.StatePending, CreatedAt: time.Now().UTC()}
	fr.runs[rn.ID] = rn
	srv := New(Config{Addr: "127.0.0.1:0", RunRepo: fr,
		AccountRoles: fakeAccountRoles{role: role}, RepoVisibility: vis})
	return srv, rn
}

// TestEnforceAccount_RepoVisibility drives the CENTRAL point-read check every
// run/stage/concern-scoped wrapper inherits: a non-visible repo 403s
// repo_forbidden, a visible one passes, a store fault 503s, and the admin
// bypass (mode f) clears a repo the member could not see.
func TestEnforceAccount_RepoVisibility(t *testing.T) {
	cases := []struct {
		name       string
		vis        *fakeRepoVisibility
		role       string
		wantStatus int
		wantCode   string
		wantNext   bool
	}{
		{name: "visible repo reaches the handler",
			vis:  newFakeRepoVisibility(map[string]bool{"acme/app": true}),
			role: account.RoleMember, wantStatus: http.StatusOK, wantNext: true},
		{name: "non-visible repo 403 repo_forbidden",
			vis: newFakeRepoVisibility(map[string]bool{}), role: account.RoleMember,
			wantStatus: http.StatusForbidden, wantCode: "repo_forbidden"},
		{name: "mode h: mirror store fault 503",
			vis:        &fakeRepoVisibility{visible: map[string]bool{}, err: fmt.Errorf("db down")},
			role:       account.RoleMember,
			wantStatus: http.StatusServiceUnavailable, wantCode: "service_unavailable"},
		{name: "mode f: admin bypasses an invisible repo",
			vis: newFakeRepoVisibility(map[string]bool{}), role: account.RoleAdmin,
			wantStatus: http.StatusOK, wantNext: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, rn := visibilityRunServer(t, "acme/app", tc.vis, tc.role)
			reached := false
			h := srv.requireRunAccount(readAccess, func(w http.ResponseWriter, _ *http.Request) {
				reached = true
				w.WriteHeader(http.StatusOK)
			})
			rec := httptest.NewRecorder()
			h(rec, runAccessRequest(rn.ID, memberIdentity()))
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d; body %s", rec.Code, tc.wantStatus, rec.Body.String())
			}
			if reached != tc.wantNext {
				t.Fatalf("handler reached = %v, want %v", reached, tc.wantNext)
			}
			if tc.wantCode != "" {
				assertErrorCode(t, rec, tc.wantCode)
			}
		})
	}
}

// TestEnforceAccount_RepoVisibility_WriteTiersNotGated pins the fix-up
// scoping: the check lives INSIDE the readAccess branch, so a write tier is
// NOT decided by the non-authoritative TTL'd read mirror. A cached deny —
// including one a forge fault produced — must not block a caller whose current
// live forge permission authorizes the action, and must not reject an approval
// before E39's live decision-point PermissionLevel check runs. #2071 scopes
// this mirror to read visibility; write and approval eligibility are unchanged.
func TestEnforceAccount_RepoVisibility_WriteTiersNotGated(t *testing.T) {
	for _, tier := range []struct {
		name string
		tier accountTier
	}{{"memberWrite", memberWrite}, {"adminWrite", adminWrite}} {
		t.Run(tier.name, func(t *testing.T) {
			role := account.RoleMember
			if tier.tier == adminWrite {
				// adminWrite still requires the admin role — that gate is
				// untouched here; this test isolates the repo-mirror question.
				role = account.RoleAdmin
			}
			vis := newFakeRepoVisibility(map[string]bool{}) // nothing visible
			srv, rn := visibilityRunServer(t, "acme/app", vis, role)
			reached := false
			h := srv.requireRunAccount(tier.tier, func(w http.ResponseWriter, _ *http.Request) {
				reached = true
				w.WriteHeader(http.StatusOK)
			})
			rec := httptest.NewRecorder()
			h(rec, runAccessRequest(rn.ID, memberIdentity()))
			if rec.Code != http.StatusOK || !reached {
				t.Fatalf("status = %d reached = %v, want 200 / true; body %s",
					rec.Code, reached, rec.Body.String())
			}
			if vis.callCount() != 0 {
				t.Errorf("write tier consulted the read mirror %d times, want 0", vis.callCount())
			}
		})
	}
}

// TestEnforceAccount_RepoVisibility_BearerUnfiltered is failure mode (i): a
// bearer identity is bounded by ownership alone and never repo-filtered.
func TestEnforceAccount_RepoVisibility_BearerUnfiltered(t *testing.T) {
	vis := newFakeRepoVisibility(map[string]bool{})
	srv, rn := visibilityRunServer(t, "acme/app", vis, account.RoleMember)
	reached := false
	h := srv.requireRunAccount(readAccess, func(w http.ResponseWriter, _ *http.Request) {
		reached = true
		w.WriteHeader(http.StatusOK)
	})
	rec := httptest.NewRecorder()
	h(rec, runAccessRequest(rn.ID, Identity{Subject: "svc:ci", TokenID: "tok-1"}))
	if rec.Code != http.StatusOK || !reached {
		t.Fatalf("status = %d reached = %v, want 200 / true; body %s",
			rec.Code, reached, rec.Body.String())
	}
	if vis.callCount() != 0 {
		t.Errorf("mirror consulted %d times for a bearer identity, want 0", vis.callCount())
	}
}

// TestEnforceAccount_NoMirror_Unchanged is failure mode (g): with no mirror
// wired the middleware behaves exactly as it did pre-#2071.
func TestEnforceAccount_NoMirror_Unchanged(t *testing.T) {
	srv, rn := visibilityRunServer(t, "acme/app", nil, account.RoleMember)
	reached := false
	h := srv.requireRunAccount(readAccess, func(w http.ResponseWriter, _ *http.Request) {
		reached = true
		w.WriteHeader(http.StatusOK)
	})
	rec := httptest.NewRecorder()
	h(rec, runAccessRequest(rn.ID, memberIdentity()))
	if rec.Code != http.StatusOK || !reached {
		t.Fatalf("status = %d reached = %v, want 200 / true", rec.Code, reached)
	}
}

// TestStatusRecorder_UnwrapEnablesFlush pins the streaming seam (#2390).
//
// http.ResponseController reaches a wrapped ResponseWriter ONLY through the
// `Unwrap() http.ResponseWriter` convention. Without statusRecorder.Unwrap,
// Flush returns http.ErrNotSupported for every response that passes through
// the logging middleware — including the SSE stream the /mcp streamable-HTTP
// transport writes, whose bytes would then buffer until the handler returned.
//
// The test drives a REAL listener rather than httptest.NewRecorder: the
// recorder does not implement Flush at all, so it could not distinguish a
// working Unwrap from a missing one.
func TestStatusRecorder_UnwrapEnablesFlush(t *testing.T) {
	if got := (&statusRecorder{ResponseWriter: httptest.NewRecorder()}).Unwrap(); got == nil {
		t.Fatal("Unwrap returned nil")
	}

	var flushErr error
	var flushed bool
	inner := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "event: ping\ndata: 1\n\n")
		flushErr = http.NewResponseController(w).Flush()
		flushed = true
	})

	// The full production chain, in buildHandler's order.
	s := New(Config{Addr: "127.0.0.1:0"})
	var h http.Handler = inner
	h = s.csrf(h)
	h = s.bearerAuth(nil, nil, nil)(h)
	h = logging(slog.New(slog.NewTextHandler(io.Discard, nil)))(h)
	h = requestID(h)
	h = recovery(slog.Default())(h)

	ts := httptest.NewServer(h)
	defer ts.Close()
	resp, err := http.Get(ts.URL + "/stream")
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer resp.Body.Close()
	if _, err := io.ReadAll(resp.Body); err != nil {
		t.Fatalf("read body: %v", err)
	}
	if !flushed {
		t.Fatal("handler did not run")
	}
	if flushErr != nil {
		t.Fatalf("Flush through the full middleware chain failed: %v — statusRecorder is not unwrappable, "+
			"so every /mcp SSE response would buffer until the handler returned", flushErr)
	}
}

// --- AS-issued (fho_) access-token bearer branch (ADR-076 slice 3, #2391) ---

// newOAuthEnabledServerForBearer builds an AS-enabled server (issuer
// https://as.example, resource https://as.example/mcp) over store, so the fho_
// branch in bearerAuth is live.
func newOAuthEnabledServerForBearer(store *fakeOAuthStore) *Server {
	return New(Config{
		Addr:             "127.0.0.1:0",
		OAuthASIssuer:    testIssuer,
		OAuthStore:       store,
		OAuthCIMDFetcher: newCIMDFetcher(newCIMD()),
	})
}

// driveBearerToken runs one request bearing tok through bearerAuth and returns
// the resolved Identity, the response status and body.
func driveBearerToken(s *Server, tokens apitokenAuthenticator, mcpTokens mcptokenAuthenticator, tok string) (Identity, int, string) {
	var captured Identity
	h := s.bearerAuth(tokens, mcpTokens, nil)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		captured = IdentityFrom(r.Context())
	}))
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return captured, rec.Code, rec.Body.String()
}

const testFhoToken = "fho_bearertokenbearertokenbearertoken01"

// TestBearerAuth_OAuthTokenMatchingAudienceAccepted is the fho_ happy path: a
// token whose audience matches THIS deployment's resource resolves to a bearer
// identity carrying the OAuthAudience marker.
func TestBearerAuth_OAuthTokenMatchingAudienceAccepted(t *testing.T) {
	store := newFakeOAuthStore()
	store.seedAccessToken(testFhoToken, "github:octocat", testResource, "", []string{"read:runs"})
	s := newOAuthEnabledServerForBearer(store)

	id, status, body := driveBearerToken(s, nil, nil, testFhoToken)
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200 (fall-through handler):\n%s", status, body)
	}
	if id.IsAnonymous() {
		t.Fatalf("identity = %+v, want a resolved fho_ identity", id)
	}
	if id.Subject != "github:octocat" || id.OAuthAudience != testResource {
		t.Errorf("identity = %+v, want subject github:octocat + OAuthAudience %q", id, testResource)
	}
	if id.TokenID == "" {
		t.Error("TokenID is empty; a resolved bearer identity must carry one")
	}
}

// TestBearerAuth_OAuthTokenForeignAudienceIsAnonymous is the CONDITION /
// counterfactual pin for the audience guard. The token is minted BY
// CONSTRUCTION with audience https://other.example/mcp while the server's
// resource is https://as.example/mcp — two real, same-shaped, same-scheme
// resource identifiers that are definitionally non-matching without the control
// being consulted in setup. Deleting the ResourceMatches guard reddens this.
func TestBearerAuth_OAuthTokenForeignAudienceIsAnonymous(t *testing.T) {
	store := newFakeOAuthStore()
	store.seedAccessToken(testFhoToken, "github:octocat", "https://other.example/mcp", "", []string{"read:runs"})
	s := newOAuthEnabledServerForBearer(store)

	id, status, body := driveBearerToken(s, nil, nil, testFhoToken)
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", status, body)
	}
	if !id.IsAnonymous() {
		t.Errorf("identity = %+v, want anonymous (foreign audience must not authenticate)", id)
	}
}

// TestBearerAuth_OAuthTokenRefusedWhenASDisabled pins the AS-enabled
// precondition with a NEVER-DIALED seam: with the AS disabled the fho_ branch
// must not even be entered, so the store's AuthenticateAccessToken is never
// called. Deleting the precondition makes the branch dial the store (calls > 0),
// which is what this asserts against — a plain anonymous assertion would stay
// green because the empty resource is a redundant backstop.
func TestBearerAuth_OAuthTokenRefusedWhenASDisabled(t *testing.T) {
	store := newFakeOAuthStore()
	store.seedAccessToken(testFhoToken, "github:octocat", testResource, "", []string{"read:runs"})
	s := New(Config{Addr: "127.0.0.1:0", OAuthStore: store}) // store wired, but NO issuer → AS disabled

	id, status, _ := driveBearerToken(s, nil, nil, testFhoToken)
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200", status)
	}
	if !id.IsAnonymous() {
		t.Errorf("identity = %+v, want anonymous (fho_ never accepted without an AS)", id)
	}
	if store.authAccessCalls != 0 {
		t.Errorf("AuthenticateAccessToken called %d times, want 0 — the fho_ branch dialled the store with the AS disabled", store.authAccessCalls)
	}
}

// TestBearerAuth_UnknownOAuthTokenIsAnonymous: an unseeded fho_ token
// (ErrNotFound) falls through to anonymous.
func TestBearerAuth_UnknownOAuthTokenIsAnonymous(t *testing.T) {
	s := newOAuthEnabledServerForBearer(newFakeOAuthStore())
	id, status, _ := driveBearerToken(s, nil, nil, testFhoToken)
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200", status)
	}
	if !id.IsAnonymous() {
		t.Errorf("identity = %+v, want anonymous for an unknown fho_ token", id)
	}
}

// TestBearerAuth_OAuthTokenDBUnavailableIs503 mirrors the #764 posture of the
// sibling branches: a DB-unavailable classified error is a 503, never a
// fall-through to anonymous.
func TestBearerAuth_OAuthTokenDBUnavailableIs503(t *testing.T) {
	store := newFakeOAuthStore()
	store.authAccessErr = fmt.Errorf("oauthstore: lookup access token: %w", &pgconn.ConnectError{})
	s := newOAuthEnabledServerForBearer(store)

	id, status, body := driveBearerToken(s, nil, nil, testFhoToken)
	if status != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503:\n%s", status, body)
	}
	if !strings.Contains(body, "service_unavailable") {
		t.Errorf("body = %s, want service_unavailable", body)
	}
	if !id.IsAnonymous() {
		t.Errorf("identity = %+v, want the handler not to have run (503 short-circuit)", id)
	}
}

// TestBearerAuth_PrefixRoutingPreservedWithOAuthEnabled proves the fho_ case
// does not cannibalize the apitoken default: with the AS enabled, an fhk_ token
// still resolves through the apitoken authenticator (OAuthAudience empty), and
// the OAuth store is never dialed for it.
func TestBearerAuth_PrefixRoutingPreservedWithOAuthEnabled(t *testing.T) {
	store := newFakeOAuthStore()
	s := newOAuthEnabledServerForBearer(store)
	apiRepo := newFakeTokenRepo()
	tok, err := apiRepo.Issue(context.Background(), "svc:api", []string{"read:runs"})
	if err != nil {
		t.Fatalf("issue apitoken: %v", err)
	}

	id, status, body := driveBearerToken(s, apiRepo, nil, tok.PlainText)
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", status, body)
	}
	if id.Subject != "svc:api" {
		t.Errorf("subject = %q, want svc:api (fhk_ still routed to apitoken)", id.Subject)
	}
	if id.OAuthAudience != "" {
		t.Errorf("OAuthAudience = %q, want empty for an fhk_ identity", id.OAuthAudience)
	}
	if store.authAccessCalls != 0 {
		t.Errorf("OAuth store dialled %d times for an fhk_ token, want 0", store.authAccessCalls)
	}
}

// TestBearerAuth_CookieSession_SubjectCarriesUserProvider pins the E66.4 /
// #2392 correctness fix (approach step 12, constraint 12(a)): the
// cookie-session subject was hardcoded "github:" + login regardless of
// user.Provider, so a GitLab browser sign-in (live since E44.22 / #2109)
// minted a github:-prefixed subject the GitLab identity provider could never
// resolve.
//
// The EMPTY-Provider case is the done-means test for the legacy fallback: a
// row predating the provider column reads as "" and must keep its exact
// current subject, which is what makes a GitHub-only deployment
// byte-identical across this change. It fails on a no-op touch of the
// subject construction where a presence-only assertion would pass.
func TestBearerAuth_CookieSession_SubjectCarriesUserProvider(t *testing.T) {
	for _, tc := range []struct {
		name        string
		provider    string
		wantSubject string
	}{
		{"gitlab user", "gitlab", "gitlab:alice"},
		{"github user", "github", "github:alice"},
		{"legacy row with no provider", "", "github:alice"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newServer(t, newFakeRepo())
			sessions := stubSessionAuth{
				user: &auth.User{ID: "u-1", Provider: tc.provider, GitHubLogin: "alice"},
				sess: &auth.Session{ID: "s-1", UserID: "u-1"},
			}
			var captured Identity
			h := s.bearerAuth(nil, nil, sessions)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				captured = IdentityFrom(r.Context())
			}))
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: "fhs_deadbeef"})
			h.ServeHTTP(httptest.NewRecorder(), req)

			if captured.Subject != tc.wantSubject {
				t.Fatalf("Identity.Subject = %q, want %q", captured.Subject, tc.wantSubject)
			}
			// The provider the keyed downstream consumers (repoacl's cache key,
			// account.Store.MemberRole) receive is derived from this subject by
			// providerFromSubject, so pin that derivation too — it is the
			// assertion that goes red if any consumer regressed to a hard-coded
			// "github:" strip.
			wantProvider := tc.provider
			if wantProvider == "" {
				wantProvider = "github"
			}
			if got := providerFromSubject(captured.Subject); got != wantProvider {
				t.Errorf("providerFromSubject(%q) = %q, want %q", captured.Subject, got, wantProvider)
			}
		})
	}
}

// Return the configured row even for a wrong key. The caller must both
// look up the presenting UUID and verify the UUID it gets back.
type ratificationLookup struct {
	apitoken.Repository
	row  *apitoken.Token
	err  error
	keys []uuid.UUID
}

func (r *ratificationLookup) GetByID(_ context.Context, id uuid.UUID) (*apitoken.Token, error) {
	r.keys = append(r.keys, id)
	return r.row, r.err
}

func ratificationTestUser() identity.ForgeUser {
	return identity.ForgeUser{
		Provider: "github", Subject: "github:Alice_emu", Host: "forge.example:8443", UserID: 9007199254740993,
	}
}

func ratificationTestRow(user identity.ForgeUser) apitoken.Token {
	return apitoken.Token{
		ID: uuid.New(), AuthMethod: "oauth", Scopes: []string{"adr:ratify"},
		Subject: user.Subject, Provider: user.Provider, ForgeHost: user.Host, ForgeUserID: user.UserID,
	}
}

func checkRatification(t *testing.T, s *Server, ctx context.Context, current identity.ForgeUser, want bool, wantErr error) {
	t.Helper()
	ok, err := s.RatificationCredential(ctx, current)
	if ok != want || !errors.Is(err, wantErr) {
		t.Errorf("RatificationCredential = (%t, %v), want (%t, %v)", ok, err, want, wantErr)
	}
}

func TestBearerAuth_RatificationSnapshot(t *testing.T) {
	user := ratificationTestUser()
	row := ratificationTestRow(user)
	lookup := &ratificationLookup{row: &row}
	s := &Server{cfg: Config{APITokenRepo: lookup}}
	const bearer = "fhk_synthetic_device_token"

	t.Run("device", func(t *testing.T) {
		authenticated := ratificationTestRow(user)
		authenticated.ID = row.ID
		id, status, _ := driveBearerToken(s, stubAPITokenAuth{tok: &authenticated}, nil, bearer)
		// Changing the authenticator's result must not change the snapshot.
		authenticated.Scopes[0] = "read:runs"
		authenticated = apitoken.Token{}
		if status != http.StatusOK || id.TokenID != row.ID.String() || id.AuthMethod != "oauth" ||
			id.UserID != "" || id.SessionID != "" || id.AccountID != "" || !slices.Equal(id.Scopes, row.Scopes) ||
			id.Subject != user.Subject || id.forgeProvider != user.Provider || id.forgeHost != user.Host || id.forgeUserID != user.UserID {
			t.Error("device bearer lost its authenticated identity or forge binding")
		}
		checkRatification(t, s, context.WithValue(t.Context(), ctxKeyIdentity, id), user, true, nil)
	})

	refuse := func(t *testing.T, id Identity, kind string) {
		t.Helper()
		if approvalCredentialKind(id) != kind {
			t.Fatalf("credential kind = %q, want %q", approvalCredentialKind(id), kind)
		}
		lookup.keys = nil
		checkRatification(t, s, context.WithValue(t.Context(), ctxKeyIdentity, id), user, false, nil)
		if len(lookup.keys) != 0 {
			t.Error("non-device credential reached the token lookup")
		}
	}
	t.Run("cookie_wins", func(t *testing.T) {
		sessions := stubSessionAuth{
			user: &auth.User{ID: "local-user", Provider: "gitlab", GitHubUserID: 77, GitHubLogin: "alice"},
			sess: &auth.Session{ID: "browser", AccountID: uuid.NewString()},
		}
		var id Identity
		h := s.bearerAuth(stubAPITokenAuth{tok: &row}, nil, sessions)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			id = IdentityFrom(r.Context())
		}))
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set("Authorization", "Bearer "+bearer)
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: "synthetic-session"})
		h.ServeHTTP(httptest.NewRecorder(), req)
		if id.Subject != "gitlab:alice" || id.UserID != "local-user" || id.SessionID != "browser" ||
			id.AccountID != sessions.sess.AccountID || id.TokenID != "" || id.forgeProvider != "" || id.forgeHost != "" || id.forgeUserID != 0 ||
			id.sessionForgeUserID != 77 {
			t.Error("cookie identity was lost or inherited bearer evidence")
		}
		refuse(t, id, identity.CredentialSession)
	})
	for name, method := range map[string]string{"static": "static", "unrecorded": ""} {
		t.Run(name, func(t *testing.T) {
			token := row
			token.AuthMethod = method
			id, _, _ := driveBearerToken(s, stubAPITokenAuth{tok: &token}, nil, bearer)
			refuse(t, id, name)
		})
	}
	t.Run("fhm", func(t *testing.T) {
		runs := newFakeRepo()
		runID := uuid.New()
		runs.runs[runID] = &run.Run{ID: runID}
		mcp := &stubMCPAuthenticator{token: &mcptoken.Token{ID: row.ID, RunID: runID, Scopes: row.Scopes}}
		id, _, _ := driveBearerToken(newServer(t, runs), nil, mcp, "fhm_synthetic_run_token")
		refuse(t, id, identity.CredentialMCPRun)
	})
	t.Run("fho", func(t *testing.T) {
		store := newFakeOAuthStore()
		store.seedAccessToken(testFhoToken, user.Subject, testResource, "", row.Scopes)
		id, _, _ := driveBearerToken(newOAuthEnabledServerForBearer(store), nil, nil, testFhoToken)
		refuse(t, id, identity.CredentialOAuthAS)
	})
}

func TestRatificationCredential_Recheck(t *testing.T) {
	user := ratificationTestUser()
	row := ratificationTestRow(user)
	id := Identity{
		TokenID: row.ID.String(), AuthMethod: "oauth", Scopes: []string{"adr:ratify"},
		Subject: user.Subject, forgeProvider: user.Provider, forgeHost: user.Host, forgeUserID: user.UserID,
	}

	// Keep all other evidence valid, including a successful lookup behind
	// each early refusal. A malformed last byte leaves a nonzero partial UUID.
	for name, change := range map[string]func(*Identity){
		"request_account":        func(i *Identity) { i.AccountID = uuid.NewString() },
		"request_method":         func(i *Identity) { i.AuthMethod = "static" },
		"request_audience":       func(i *Identity) { i.OAuthAudience = testResource },
		"request_no_scope":       func(i *Identity) { i.Scopes = nil },
		"request_wrong_scope":    func(i *Identity) { i.Scopes = []string{"read:runs"} },
		"request_extra_scope":    func(i *Identity) { i.Scopes = []string{"adr:ratify", "read:runs"} },
		"request_repeated_scope": func(i *Identity) { i.Scopes = []string{"adr:ratify", "adr:ratify"} },
		"malformed_uuid":         func(i *Identity) { i.TokenID = "11111111-1111-1111-1111-1111111111xx" },
		"zero_uuid":              func(i *Identity) { i.TokenID = uuid.Nil.String() },
	} {
		t.Run(name, func(t *testing.T) {
			lookup := &ratificationLookup{row: &row}
			s := &Server{cfg: Config{APITokenRepo: lookup}}
			request := id
			change(&request)
			checkRatification(t, s, context.WithValue(t.Context(), ctxKeyIdentity, request), user, false, nil)
			if len(lookup.keys) != 0 {
				t.Error("invalid request reached GetByID")
			}
		})
	}

	ctx := context.WithValue(t.Context(), ctxKeyIdentity, id)
	t.Run("both_tenanted", func(t *testing.T) {
		request, stored := id, row
		request.AccountID = uuid.NewString()
		stored.AccountID = request.AccountID
		s := &Server{cfg: Config{APITokenRepo: &ratificationLookup{row: &stored}}}
		checkRatification(t, s, context.WithValue(t.Context(), ctxKeyIdentity, request), user, false, nil)
	})
	t.Run("absent_context", func(t *testing.T) {
		s := &Server{}
		var absent context.Context
		checkRatification(t, s, absent, user, false, nil)
		checkRatification(t, s, t.Context(), user, false, nil)
	})
	t.Run("nil_repository", func(t *testing.T) {
		checkRatification(t, &Server{}, ctx, user, false, errRatificationLookup)
	})
	recheck := func(t *testing.T, request Identity, stored *apitoken.Token, lookupErr error, current identity.ForgeUser, want bool, wantErr error) {
		t.Helper()
		lookup := &ratificationLookup{row: stored, err: lookupErr}
		s := &Server{cfg: Config{APITokenRepo: lookup}}
		checkRatification(t, s, context.WithValue(t.Context(), ctxKeyIdentity, request), current, want, wantErr)
		if !slices.Equal(lookup.keys, []uuid.UUID{row.ID}) {
			t.Errorf("GetByID keys = %v, want just %s", lookup.keys, row.ID)
		}
	}
	t.Run("match", func(t *testing.T) { recheck(t, id, &row, nil, user, true, nil) })
	t.Run("nil_row", func(t *testing.T) { recheck(t, id, nil, nil, user, false, errRatificationLookup) })
	t.Run("unknown_id", func(t *testing.T) { recheck(t, id, nil, apitoken.ErrNotFound, user, false, nil) })
	t.Run("row_with_error", func(t *testing.T) {
		recheck(t, id, &row, errors.New("lookup failed"), user, false, errRatificationLookup)
	})

	// A changed row and a fresh observation can agree with each other
	// while disagreeing with the bearer that started the request.
	for name, change := range map[string]func(*Identity){
		"request_subject":  func(i *Identity) { i.Subject = "github:alice_emu" },
		"request_provider": func(i *Identity) { i.forgeProvider = "gitlab" },
		"request_host":     func(i *Identity) { i.forgeHost = "other.example:8443" },
		"request_id":       func(i *Identity) { i.forgeUserID-- },
	} {
		t.Run(name, func(t *testing.T) {
			request := id
			change(&request)
			recheck(t, request, &row, nil, user, false, nil)
		})
	}

	for name, change := range map[string]func(*apitoken.Token){
		"row_uuid":           func(r *apitoken.Token) { r.ID = uuid.New() },
		"row_method":         func(r *apitoken.Token) { r.AuthMethod = "static" },
		"row_revoked":        func(r *apitoken.Token) { r.RevokedAt = new(time.Time) },
		"row_no_scope":       func(r *apitoken.Token) { r.Scopes = nil },
		"row_wrong_scope":    func(r *apitoken.Token) { r.Scopes = []string{"read:runs"} },
		"row_extra_scope":    func(r *apitoken.Token) { r.Scopes = []string{"adr:ratify", "read:runs"} },
		"row_repeated_scope": func(r *apitoken.Token) { r.Scopes = []string{"adr:ratify", "adr:ratify"} },
		"row_account":        func(r *apitoken.Token) { r.AccountID = uuid.NewString() },
		"row_subject":        func(r *apitoken.Token) { r.Subject = "github:alice_emu" },
		"row_provider":       func(r *apitoken.Token) { r.Provider = "gitlab" },
		"row_host":           func(r *apitoken.Token) { r.ForgeHost = "other.example:8443" },
		"row_port":           func(r *apitoken.Token) { r.ForgeHost = "forge.example:443" },
		"row_id":             func(r *apitoken.Token) { r.ForgeUserID-- },
	} {
		t.Run(name, func(t *testing.T) {
			stored := row
			change(&stored)
			recheck(t, id, &stored, nil, user, false, nil)
		})
	}

	// The mint-time wrong-host stub is defence in depth. current_wrong_host
	// is the post-issuance evidence for #6355. Only the fresh observation
	// differs, so relying on the request and database alone would accept it.
	for name, change := range map[string]func(*identity.ForgeUser){
		"current_wrong_host":       func(u *identity.ForgeUser) { u.Host = "other.example:8443" },
		"current_wrong_port":       func(u *identity.ForgeUser) { u.Host = "forge.example:443" },
		"current_foreign_provider": func(u *identity.ForgeUser) { u.Provider = "gitlab" },
		"current_subject":          func(u *identity.ForgeUser) { u.Subject = "github:alice_emu" },
		"current_reused_login":     func(u *identity.ForgeUser) { u.UserID-- },
		"current_unavailable":      func(u *identity.ForgeUser) { *u = identity.ForgeUser{} },
	} {
		t.Run(name, func(t *testing.T) {
			current := user
			change(&current)
			recheck(t, id, &row, nil, current, false, nil)
		})
	}
}

// Keep the actual middleware context across a committed database change.
func authenticatedRatificationContext(t *testing.T, s *Server, token *apitoken.Token) context.Context {
	t.Helper()
	var ctx context.Context
	h := s.bearerAuth(s.cfg.APITokenRepo, nil, nil)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		ctx = r.Context()
	}))
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil)
	req.Header.Set("Authorization", "Bearer "+token.PlainText)
	h.ServeHTTP(httptest.NewRecorder(), req)
	if ctx == nil || IdentityFrom(ctx).TokenID != token.ID.String() {
		t.Fatal("bearerAuth did not authenticate the presenting credential")
	}
	return ctx
}

func TestRatificationCredential_Stale(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := apitoken.NewPostgresRepository(pool)
	s := &Server{cfg: Config{APITokenRepo: repo}}
	user := ratificationTestUser()
	issue := func(t *testing.T) *apitoken.Token {
		t.Helper()
		token, err := repo.(apitoken.RatificationIssuer).IssueRatificationOAuth(t.Context(), user)
		if err != nil {
			t.Fatal(err)
		}
		return token
	}
	for _, tc := range []struct {
		name, change     string
		deleted, revoked bool
		userID           int64
	}{
		{name: "revoked_after_auth", change: "UPDATE api_tokens SET revoked_at = now() WHERE id = $1", revoked: true, userID: user.UserID},
		{name: "deleted_after_auth", change: "DELETE FROM api_tokens WHERE id = $1", deleted: true},
		{name: "binding_changed_after_auth", change: "UPDATE api_tokens SET forge_user_id = forge_user_id + 1 WHERE id = $1", userID: user.UserID + 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			first, sibling := issue(t), issue(t)
			ctx := authenticatedRatificationContext(t, s, first)
			checkRatification(t, s, ctx, user, true, nil)
			tag, err := pool.Exec(t.Context(), tc.change, first.ID)
			if err != nil || tag.RowsAffected() != 1 {
				t.Fatalf("change presenting token: %v, %v", tag, err)
			}
			checkRatification(t, s, ctx, user, false, nil)

			row, err := repo.GetByID(t.Context(), first.ID)
			if tc.deleted {
				if !errors.Is(err, apitoken.ErrNotFound) || row != nil {
					t.Errorf("deleted credential still present or lookup failed: %v", err)
				}
			} else if err != nil || row == nil || row.ID != first.ID || row.IsRevoked() != tc.revoked || row.ForgeUserID != tc.userID {
				t.Errorf("committed revocation or binding differs from fixture: %v", err)
			}
			other, err := repo.GetByID(t.Context(), sibling.ID)
			if err != nil || other == nil || other.ID != sibling.ID || other.IsRevoked() || other.ForgeUserID != user.UserID {
				t.Fatalf("active sibling changed: %v", err)
			}
			checkRatification(t, s, authenticatedRatificationContext(t, s, sibling), user, true, nil)
		})
	}
}

func TestRatificationCredential_LegacyUnbound(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := apitoken.NewPostgresRepository(pool)
	s := &Server{cfg: Config{APITokenRepo: repo}}
	user := ratificationTestUser()
	token, err := repo.(apitoken.OAuthIssuer).IssueOAuth(t.Context(), user.Subject, []string{"adr:ratify"}, user.Provider)
	if err != nil {
		t.Fatal(err)
	}
	var unbound bool
	err = pool.QueryRow(t.Context(), `SELECT forge_host IS NULL AND forge_user_id IS NULL
		FROM api_tokens WHERE id = $1 AND revoked_at IS NULL`, token.ID).Scan(&unbound)
	if err != nil || !unbound {
		t.Fatalf("expected an active legacy token with NULL binding: %v", err)
	}
	ctx := authenticatedRatificationContext(t, s, token)
	id := IdentityFrom(ctx)
	if approvalCredentialKind(id) != identity.CredentialDeviceFlow || !slices.Equal(id.Scopes, []string{"adr:ratify"}) ||
		id.Subject != user.Subject || id.forgeProvider != user.Provider || id.forgeHost != "" || id.forgeUserID != 0 {
		t.Fatal("legacy bearer did not retain the unbound OAuth identity")
	}
	checkRatification(t, s, ctx, user, false, nil)
	// Equality alone would accept three identically missing bindings.
	user.Host, user.UserID = "", 0
	checkRatification(t, s, ctx, user, false, nil)
}

// An ordinary sign-in token that stores the same verified account is no
// ratification credential.
func TestRatificationCredential_OrdinaryWithNumber(t *testing.T) {
	repo := apitoken.NewPostgresRepository(pgtest.NewPool(t))
	s := &Server{cfg: Config{APITokenRepo: repo}}
	user := ratificationTestUser()
	token, err := repo.(apitoken.IdentifiedIssuer).IssueIdentifiedOAuth(t.Context(), user, []string{"write:runs"})
	if err != nil {
		t.Fatal(err)
	}
	ctx := authenticatedRatificationContext(t, s, token)
	if id := IdentityFrom(ctx); id.forgeUserID != user.UserID || id.forgeHost != user.Host {
		t.Fatalf("identity = %+v, want the stored account", id)
	}
	checkRatification(t, s, ctx, user, false, nil)
}

func TestCaptainSessionBinding(t *testing.T) {
	f := newCaptainHTTP(t)
	browser := f.login(t, "a")
	other := f.bearer(t, "bob")
	u, session, err := f.srv.cfg.AuthRepo.Authenticate(t.Context(), browser.session)
	if err != nil {
		t.Fatal(err)
	}
	want := identity.ForgeUser{Provider: "github", Subject: "github:alice", Host: f.host, UserID: 71}
	if session.VerifiedForgeUser(u) != want {
		t.Fatal("missing sign-in observation")
	}
	capture := func(t *testing.T, sessions sessionAuthenticator, bearer string) Identity {
		t.Helper()
		var got Identity
		h := f.srv.bearerAuth(f.srv.cfg.APITokenRepo, nil, sessions)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			got = IdentityFrom(r.Context())
		}))
		req := httptest.NewRequest("GET", "/", nil)
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: browser.session})
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != 200 || got.SessionID != session.ID || got.UserID != u.ID || got.TokenID != "" || got.Subject != want.Subject {
			t.Fatalf("cookie authentication = %d %+v", w.Code, got)
		}
		return got
	}
	for _, tc := range []struct {
		name, account, bearer string
		bound                 bool
	}{
		{"bound-cookie", f.account.String(), "", true},
		{"null-account", "", "", false},
		{"invalid-account", "not-a-uuid", "", false},
		{"zero-account", uuid.Nil.String(), "", false},
		{"cookie-vs-bearer", f.account.String(), other.bearer, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := *session
			s.AccountID = tc.account
			got := capture(t, stubSessionAuth{user: u, sess: &s}, tc.bearer)
			if got.AccountID != tc.account {
				t.Errorf("live account = %q", got.AccountID)
			}
			if tc.bound {
				if got.cookieForgeUser != want || got.cookieAccount == nil || *got.cookieAccount != f.account {
					t.Errorf("cookie binding = %+v", got)
				}
			} else if got.cookieForgeUser != (identity.ForgeUser{}) || got.cookieAccount != nil {
				t.Errorf("unbound cookie leaked proof: %+v", got.cookieForgeUser)
			}
		})
	}
	t.Run("real-cookie-vs-bearer", func(t *testing.T) {
		if got := capture(t, f.srv.cfg.AuthRepo, other.bearer); got.cookieForgeUser != want || got.AccountID != f.account.String() {
			t.Errorf("cookie lost precedence: %+v", got)
		}
	})
	for name, row := range map[string]apitoken.Token{
		"static-subject": {ID: uuid.New(), Subject: want.Subject, AccountID: f.account.String(), AuthMethod: "static"},
		"device-token":   {ID: uuid.New(), Subject: want.Subject, Provider: "github", AuthMethod: "oauth"},
		"ratification":   ratificationTestRow(want),
	} {
		t.Run(name, func(t *testing.T) {
			got, status, _ := driveBearerToken(f.srv, stubAPITokenAuth{tok: &row}, nil, "fhk_synthetic")
			if status != 200 || got.TokenID != row.ID.String() || got.Subject != want.Subject || got.forgeUserID != row.ForgeUserID ||
				got.cookieForgeUser != (identity.ForgeUser{}) || got.cookieAccount != nil {
				t.Errorf("bearer identity = %+v", got)
			}
		})
	}
	t.Run("oauth-as", func(t *testing.T) {
		store := newFakeOAuthStore()
		store.seedAccessToken(testFhoToken, want.Subject, testResource, f.account.String(), []string{scopeCaptainWrite})
		got, status, _ := driveBearerToken(newOAuthEnabledServerForBearer(store), nil, nil, testFhoToken)
		if status != 200 || got.Subject != want.Subject || got.OAuthAudience != testResource || got.cookieForgeUser != (identity.ForgeUser{}) || got.cookieAccount != nil {
			t.Errorf("AS identity = %+v", got)
		}
	})
	t.Run("deleted-account", func(t *testing.T) {
		if _, err := f.pool.Exec(t.Context(), "DELETE FROM accounts WHERE id=$1", f.account); err != nil {
			t.Fatal(err)
		}
		got := capture(t, f.srv.cfg.AuthRepo, "")
		if got.AccountID != "" || got.cookieAccount != nil || got.cookieForgeUser != (identity.ForgeUser{}) {
			t.Errorf("deleted account = %+v", got)
		}
	})
}
