package server

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/account"
	"github.com/kuhlman-labs/fishhawk/backend/internal/auth"
	"github.com/kuhlman-labs/fishhawk/backend/internal/identity"
	"github.com/kuhlman-labs/fishhawk/backend/internal/oauthas"
	"github.com/kuhlman-labs/fishhawk/backend/internal/oauthstore"
)

func testPKCE() (verifier, challenge string) {
	verifier = strings.Repeat("a", 43)
	return verifier, oauthas.DeriveS256Challenge(verifier)
}

// authorizeQuery builds the base valid authorize query, applying overrides. A
// value of "\x00" removes the key entirely.
func authorizeQuery(overrides map[string]string) string {
	_, challenge := testPKCE()
	v := url.Values{}
	v.Set("client_id", "client-x")
	v.Set("redirect_uri", "https://app.example/cb")
	v.Set("response_type", "code")
	v.Set("code_challenge", challenge)
	v.Set("code_challenge_method", "S256")
	v.Set("resource", testResource)
	v.Set("scope", "read:runs")
	v.Set("state", "st-123")
	for k, val := range overrides {
		if val == "\x00" {
			v.Del(k)
			continue
		}
		v.Set(k, val)
	}
	return v.Encode()
}

// seedAuthorizeClient registers the standard store client-x with redirect
// https://app.example/cb, and returns an AS-enabled server plus the CIMD RT.
func newAuthorizeServer(t *testing.T) (*Server, *fakeOAuthStore, *cimdRoundTripper) {
	t.Helper()
	store := newFakeOAuthStore()
	store.seedClient(storeClient("github", "client-x", []string{"https://app.example/cb"}))
	rt := newCIMD()
	srv := newEnabledOAuthServer(store, newCIMDFetcher(rt))
	return srv, store, rt
}

// testSessionPlaintext is the raw fishhawk_session cookie value getAuthorize
// attaches for a signed-in identity: the consent render derives its
// session-bound csrf_token key from that cookie (#2442). The handler reads the
// raw cookie; the middleware, bypassed here, is what validates it.
const testSessionPlaintext = "fhs_test-session-plaintext"

func getAuthorize(srv *Server, query string, id *Identity) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, "/v0/oauth/authorize?"+query, nil)
	if id != nil {
		req = req.WithContext(context.WithValue(req.Context(), ctxKeyIdentity, *id))
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: testSessionPlaintext})
	}
	rr := httptest.NewRecorder()
	srv.handleOAuthAuthorize(rr, req)
	return rr
}

// getAuthorizeFrom drives GET /v0/oauth/authorize from an EXPLICIT source
// address so the distinct-source and per-source-burst tests can key the limiter.
func getAuthorizeFrom(srv *Server, query, remoteAddr string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, "/v0/oauth/authorize?"+query, nil)
	req.RemoteAddr = remoteAddr
	rr := httptest.NewRecorder()
	srv.handleOAuthAuthorize(rr, req)
	return rr
}

// TestOAuthAuthorize_CIMDFetchesStopAtBurst (#10) drives the REAL authorize
// route with a DISTINCT client_id per request (so the fetcher's LRU cannot mask
// the difference — the #2436 cache-vacuity shape) and asserts the load-bearing
// property: outbound fetches STOP at the burst. A limiter that returned 429
// while still dialling would fail here where an error-identity-only assertion
// would pass.
func TestOAuthAuthorize_CIMDFetchesStopAtBurst(t *testing.T) {
	store := newFakeOAuthStore()
	rt := newCIMD()
	srv := newEnabledOAuthServer(store, newCIMDFetcher(rt))
	burst := defaultOAuthCIMDSourceBurst

	for i := 0; i < burst; i++ {
		clientID := "https://client" + itoa16(i) + ".example/cimd"
		rr := getAuthorize(srv, authorizeQuery(map[string]string{"client_id": clientID}), nil)
		if rr.Code == http.StatusTooManyRequests {
			t.Fatalf("request %d within burst was rate limited (body=%s)", i, rr.Body.String())
		}
	}
	if rt.fetches() != burst {
		t.Fatalf("within-burst fetches = %d, want %d (one outbound per store miss)", rt.fetches(), burst)
	}
	before := rt.fetches()

	rr := getAuthorize(srv, authorizeQuery(map[string]string{"client_id": "https://over.example/cimd"}), nil)
	if rr.Code != http.StatusTooManyRequests {
		t.Fatalf("over-burst status = %d, want 429; body=%s", rr.Code, rr.Body.String())
	}
	assertRetryAfterAtLeastOne(t, rr)
	if rr.Header().Get("Location") != "" {
		t.Fatalf("rate-limit refusal must render IN PLACE, not redirect (Location=%q)", rr.Header().Get("Location"))
	}
	if rt.fetches() != before {
		t.Fatalf("a rate-limited authorize still dialled CIMD: fetches %d -> %d", before, rt.fetches())
	}
}

// TestOAuthAuthorize_RateLimitRefusalIsNotRedirected (#12) pins RFC 6749
// §4.1.2.1: the 429 renders in place with a flat §5.2 body and NO Location,
// EVEN with a valid registered redirect_uri present. Deleting the in-place
// property (redirecting the limiter refusal) turns this RED.
func TestOAuthAuthorize_RateLimitRefusalIsNotRedirected(t *testing.T) {
	store := newFakeOAuthStore()
	rt := newCIMD()
	srv := newEnabledOAuthServer(store, newCIMDFetcher(rt))
	// A CIMD document whose registered redirect_uri IS the one the request
	// supplies — so a (wrong) redirected refusal would have a valid target.
	clientID := "https://valid.example/cimd"
	rt.docs[clientID] = cimdDoc(clientID, []string{"https://valid.example/cb"}, nil, nil, "")

	// Warm the source bucket to empty from a DIFFERENT set of client_ids.
	for i := 0; i < defaultOAuthCIMDSourceBurst; i++ {
		getAuthorize(srv, authorizeQuery(map[string]string{"client_id": "https://warm" + itoa16(i) + ".example/cimd"}), nil)
	}
	q := authorizeQuery(map[string]string{"client_id": clientID, "redirect_uri": "https://valid.example/cb"})
	rr := getAuthorize(srv, q, nil)
	if rr.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429; body=%s", rr.Code, rr.Body.String())
	}
	if rr.Header().Get("Location") != "" {
		t.Fatalf("§4.1.2.1: the refusal must not redirect even with a valid redirect_uri (Location=%q)", rr.Header().Get("Location"))
	}
	if !strings.Contains(rr.Body.String(), "temporarily_unavailable") {
		t.Fatalf("body = %q, want the flat §5.2 temporarily_unavailable envelope", rr.Body.String())
	}
}

// TestOAuthRoutes_DistinctSourcesGetIndependentBuckets (#13) proves the handler
// passes the REAL source rather than a constant: source A exhausts its burst,
// but source B's first request is still admitted. A shared-bucket (constant-key)
// implementation refuses B.
func TestOAuthRoutes_DistinctSourcesGetIndependentBuckets(t *testing.T) {
	store := newFakeOAuthStore()
	rt := newCIMD()
	srv := newEnabledOAuthServer(store, newCIMDFetcher(rt))
	burst := defaultOAuthCIMDSourceBurst

	// Exhaust source A's per-source bucket.
	for i := 0; i < burst; i++ {
		getAuthorizeFrom(srv, authorizeQuery(map[string]string{"client_id": "https://a" + itoa16(i) + ".example/cimd"}), "198.51.100.1:1111")
	}
	if rr := getAuthorizeFrom(srv, authorizeQuery(map[string]string{"client_id": "https://a-over.example/cimd"}), "198.51.100.1:1111"); rr.Code != http.StatusTooManyRequests {
		t.Fatalf("source A over-burst status = %d, want 429", rr.Code)
	}
	// Source B, first request: independent bucket, must NOT be rate limited.
	rr := getAuthorizeFrom(srv, authorizeQuery(map[string]string{"client_id": "https://b.example/cimd"}), "198.51.100.2:2222")
	if rr.Code == http.StatusTooManyRequests {
		t.Fatalf("source B was refused — the route is keying a constant, not the real source (body=%s)", rr.Body.String())
	}
}

// TestOAuthAuthorize_StoreOutageRenders503 pins the shared renderer's
// store-outage arm END TO END on the authorize route (concern: the 503 branch of
// writeOAuthClientError was covered only at the resolver's error-CODE level, not
// through a rendered HTTP status). A non-ErrNotFound store error must render 503
// temporarily_unavailable IN PLACE — NOT fall through to the default 400, and NOT
// be mistaken for the limiter's 429 (both carry ErrCodeTemporarilyUnavailable; the
// renderer discriminates on the typed cause). Deleting the
// ErrCodeTemporarilyUnavailable case (letting a store outage keep defaultStatus
// 400) turns this RED.
func TestOAuthAuthorize_StoreOutageRenders503(t *testing.T) {
	store := newFakeOAuthStore()
	store.getErr = context.DeadlineExceeded
	rt := newCIMD()
	srv := newEnabledOAuthServer(store, newCIMDFetcher(rt))

	rr := getAuthorize(srv, authorizeQuery(map[string]string{"client_id": "client-x"}), nil)
	if rr.Code == http.StatusTooManyRequests {
		t.Fatalf("a store outage must not render as the limiter's 429; body=%s", rr.Body.String())
	}
	if rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("store-outage status = %d, want 503 (not the default 400); body=%s", rr.Code, rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), "temporarily_unavailable") {
		t.Fatalf("body = %q, want the flat §5.2 temporarily_unavailable envelope", rr.Body.String())
	}
	if rt.fetches() != 0 {
		t.Fatalf("a store outage must abort before any CIMD fetch: fetches = %d", rt.fetches())
	}
	if loc := rr.Header().Get("Location"); loc != "" {
		t.Fatalf("the in-place store-outage error must not redirect (Location=%q)", loc)
	}
}

// assertRetryAfterAtLeastOne parses Retry-After as an integer of at least 1.
func assertRetryAfterAtLeastOne(t *testing.T, rr *httptest.ResponseRecorder) {
	t.Helper()
	ra := rr.Header().Get("Retry-After")
	if ra == "" {
		t.Fatal("missing Retry-After on a 429")
	}
	n, err := strconv.Atoi(ra)
	if err != nil {
		t.Fatalf("Retry-After = %q, want an integer delta-seconds: %v", ra, err)
	}
	if n < 1 {
		t.Fatalf("Retry-After = %d, want >= 1", n)
	}
}

func redirectQuery(t *testing.T, rr *httptest.ResponseRecorder) url.Values {
	t.Helper()
	if rr.Code != http.StatusFound {
		t.Fatalf("status = %d, want 302; body=%s", rr.Code, rr.Body.String())
	}
	u, err := url.Parse(rr.Header().Get("Location"))
	if err != nil {
		t.Fatalf("parse Location: %v", err)
	}
	return u.Query()
}

func TestAuthorize_UnredirectableErrorsRenderInPlace(t *testing.T) {
	srv, _, _ := newAuthorizeServer(t)
	cases := []struct {
		name  string
		query string
	}{
		{"unresolvable-client", authorizeQuery(map[string]string{"client_id": "not-a-url"})},
		{"redirect-mismatch", authorizeQuery(map[string]string{"redirect_uri": "https://evil.example/cb"})},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rr := getAuthorize(srv, c.query, nil)
			if rr.Code == http.StatusFound {
				t.Fatalf("error was redirected (%q); §4.1.2.1 forbids it", rr.Header().Get("Location"))
			}
			if strings.Contains(rr.Header().Get("Location"), "evil.example") {
				t.Fatal("response redirected to the attacker URI")
			}
		})
	}
}

func TestAuthorize_UnsupportedResponseTypeIsRedirected(t *testing.T) {
	srv, _, _ := newAuthorizeServer(t)
	rr := getAuthorize(srv, authorizeQuery(map[string]string{"response_type": "token"}), nil)
	q := redirectQuery(t, rr)
	if q.Get("error") != "unsupported_response_type" {
		t.Fatalf("error = %q, want unsupported_response_type", q.Get("error"))
	}
}

func TestAuthorize_RedirectedErrorsCarryStateAndIss(t *testing.T) {
	srv, _, _ := newAuthorizeServer(t)
	cases := []struct {
		name      string
		overrides map[string]string
		wantErr   string
	}{
		{"unsupported_response_type", map[string]string{"response_type": "token"}, "unsupported_response_type"},
		{"missing_code_challenge", map[string]string{"code_challenge": "\x00"}, "invalid_request"},
		{"plain_method", map[string]string{"code_challenge_method": "plain"}, "invalid_request"},
		{"absent_method", map[string]string{"code_challenge_method": "\x00"}, "invalid_request"},
		{"malformed_challenge", map[string]string{"code_challenge": "short"}, "invalid_request"},
		{"missing_resource", map[string]string{"resource": "\x00"}, "invalid_target"},
		{"mismatched_resource", map[string]string{"resource": "https://other.example/mcp"}, "invalid_target"},
		{"unsupported_scope", map[string]string{"scope": "bogus:scope"}, "invalid_scope"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rr := getAuthorize(srv, authorizeQuery(c.overrides), nil)
			q := redirectQuery(t, rr)
			if q.Get("error") != c.wantErr {
				t.Errorf("error = %q, want %q", q.Get("error"), c.wantErr)
			}
			if q.Get("state") != "st-123" {
				t.Errorf("state = %q, want st-123 (byte-exact echo)", q.Get("state"))
			}
			if q.Get("iss") != testIssuer {
				t.Errorf("iss = %q, want %q", q.Get("iss"), testIssuer)
			}
		})
	}
}

func TestAuthorize_AnonymousRedirectsToForgeSignInCarryingNext(t *testing.T) {
	store := newFakeOAuthStore()
	store.seedClient(storeClient("github", "client-x", []string{"https://app.example/cb"}))
	_, gh := stubGitHubOAuthServer(t)
	srv := New(Config{
		OAuthASIssuer:    testIssuer,
		OAuthStore:       store,
		OAuthCIMDFetcher: newCIMDFetcher(newCIMD()),
		AccountRoles:     fakeAccountRoles{role: account.RoleAdmin},
		GitHubOAuth:      gh,
	})
	rr := getAuthorize(srv, authorizeQuery(nil), nil) // anonymous
	if rr.Code != http.StatusFound {
		t.Fatalf("status = %d, want 302", rr.Code)
	}
	loc := rr.Header().Get("Location")
	if !strings.HasPrefix(loc, "/v0/auth/github/login?next=") {
		t.Fatalf("Location = %q, want forge sign-in with next", loc)
	}
	if !strings.Contains(loc, url.QueryEscape("/v0/oauth/authorize")) {
		t.Fatalf("next does not carry the authorize path: %q", loc)
	}
}

func TestAuthorize_ValidationPrecedesSignIn(t *testing.T) {
	store := newFakeOAuthStore()
	store.seedClient(storeClient("github", "client-x", []string{"https://app.example/cb"}))
	_, gh := stubGitHubOAuthServer(t)
	srv := New(Config{OAuthASIssuer: testIssuer, OAuthStore: store, OAuthCIMDFetcher: newCIMDFetcher(newCIMD()), GitHubOAuth: gh})
	// Signed out AND a bad scope: must get the RFC error redirect at the
	// client, NOT a sign-in redirect.
	rr := getAuthorize(srv, authorizeQuery(map[string]string{"scope": "bogus:scope"}), nil)
	q := redirectQuery(t, rr)
	if q.Get("error") != "invalid_scope" {
		t.Fatalf("expected invalid_scope error redirect, got %q (Location=%s)", q.Get("error"), rr.Header().Get("Location"))
	}
}

func TestAuthorize_SignInUnconfiguredReturns503(t *testing.T) {
	srv, _, _ := newAuthorizeServer(t) // no GitHubOAuth
	rr := getAuthorize(srv, authorizeQuery(nil), nil)
	if rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", rr.Code)
	}
	if !strings.Contains(rr.Body.String(), "oauth_unconfigured") {
		t.Fatalf("body = %q, want oauth_unconfigured", rr.Body.String())
	}
}

// signedInIdentity seeds a user in repo and returns the matching session
// identity.
func signedInIdentity(repo *fakeAuthRepo, provider string) Identity {
	uid := uuid.New()
	repo.mu.Lock()
	repo.users[uid.String()] = &auth.User{ID: uid.String(), Provider: provider, GitHubLogin: "octocat"}
	repo.mu.Unlock()
	return Identity{
		Subject:   "github:octocat",
		UserID:    uid.String(),
		SessionID: uuid.New().String(),
		AccountID: uuid.New().String(),
	}
}

func TestAuthorize_ConsentPageNamesClientResourceAndScopes(t *testing.T) {
	store := newFakeOAuthStore()
	c := storeClient("github", "client-x", []string{"https://app.example/cb"})
	c.ClientName = "My Cool App"
	store.seedClient(c)
	repo := newFakeAuthRepo()
	srv := New(Config{OAuthASIssuer: testIssuer, OAuthStore: store, OAuthCIMDFetcher: newCIMDFetcher(newCIMD()), AuthRepo: repo, AccountRoles: fakeAccountRoles{role: account.RoleAdmin}})
	id := signedInIdentity(repo, "github")
	rr := getAuthorize(srv, authorizeQuery(nil), &id)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rr.Code, rr.Body.String())
	}
	body := rr.Body.String()
	for _, want := range []string{"My Cool App", testResource, "read:runs"} {
		if !strings.Contains(body, want) {
			t.Errorf("consent page missing %q", want)
		}
	}
}

func TestAuthorize_ConsentPageEscapesClientSuppliedMetadata(t *testing.T) {
	store := newFakeOAuthStore()
	rt := newCIMD()
	clientID := "https://client.example/cimd"
	// A CIMD document whose client_name carries markup.
	doc := `{"client_id":"` + clientID + `","redirect_uris":["https://client.example/cb"],"token_endpoint_auth_method":"none","client_name":"<script>alert(1)</script>"}`
	rt.docs[clientID] = doc
	repo := newFakeAuthRepo()
	srv := New(Config{OAuthASIssuer: testIssuer, OAuthStore: store, OAuthCIMDFetcher: newCIMDFetcher(rt), AuthRepo: repo, AccountRoles: fakeAccountRoles{role: account.RoleAdmin}})
	id := signedInIdentity(repo, "github")
	q := authorizeQuery(map[string]string{"client_id": clientID, "redirect_uri": "https://client.example/cb"})
	rr := getAuthorize(srv, q, &id)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rr.Code, rr.Body.String())
	}
	if strings.Contains(rr.Body.String(), "<script>alert(1)</script>") {
		t.Fatal("client_name rendered unescaped — XSS")
	}
	if !strings.Contains(rr.Body.String(), "&lt;script&gt;") {
		t.Fatal("expected escaped client_name markup")
	}
}

// ---------------------------------------------------------------------------
// Consent POST.
// ---------------------------------------------------------------------------

// postConsent drives the consent POST DIRECTLY on the handler (CSRF middleware
// bypassed — CSRF is exercised in csrf_test.go). id nil means anonymous.
func postConsent(srv *Server, form url.Values, id *Identity) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/v0/oauth/authorize", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if id != nil {
		req = req.WithContext(context.WithValue(req.Context(), ctxKeyIdentity, *id))
	}
	rr := httptest.NewRecorder()
	srv.handleOAuthConsent(rr, req)
	return rr
}

func consentForm(overrides map[string]string) url.Values {
	q := authorizeQuery(overrides)
	v, _ := url.ParseQuery(q)
	v.Set("action", "approve")
	for k, val := range overrides {
		if val == "\x00" {
			v.Del(k)
			continue
		}
		v.Set(k, val)
	}
	return v
}

func newConsentServer(t *testing.T) (*Server, *fakeOAuthStore, *fakeAuthRepo) {
	t.Helper()
	store := newFakeOAuthStore()
	store.seedClient(storeClient("github", "client-x", []string{"https://app.example/cb"}))
	repo := newFakeAuthRepo()
	srv := New(Config{OAuthASIssuer: testIssuer, OAuthStore: store, OAuthCIMDFetcher: newCIMDFetcher(newCIMD()), AuthRepo: repo, AccountRoles: fakeAccountRoles{role: account.RoleAdmin}})
	return srv, store, repo
}

func TestAuthorizeConsent_ApprovalRedirectCarriesCodeStateAndIss(t *testing.T) {
	srv, _, repo := newConsentServer(t)
	id := signedInIdentity(repo, "github")
	rr := postConsent(srv, consentForm(nil), &id)
	q := redirectQuery(t, rr)
	if q.Get("code") == "" {
		t.Fatal("approval redirect carried no code")
	}
	if q.Get("state") != "st-123" {
		t.Errorf("state = %q", q.Get("state"))
	}
	if q.Get("iss") != testIssuer {
		t.Errorf("iss = %q", q.Get("iss"))
	}
}

func TestAuthorizeConsent_DenialRedirectsAccessDeniedWithStateAndIss(t *testing.T) {
	srv, _, repo := newConsentServer(t)
	id := signedInIdentity(repo, "github")
	form := consentForm(nil)
	form.Set("action", "deny")
	rr := postConsent(srv, form, &id)
	q := redirectQuery(t, rr)
	if q.Get("error") != "access_denied" {
		t.Fatalf("error = %q, want access_denied", q.Get("error"))
	}
	if q.Get("state") != "st-123" || q.Get("iss") != testIssuer {
		t.Errorf("state/iss = %q/%q", q.Get("state"), q.Get("iss"))
	}
}

func TestAuthorizeConsent_DenialBeforeClientValidatesDoesNotRedirect(t *testing.T) {
	srv, _, repo := newConsentServer(t)
	id := signedInIdentity(repo, "github")
	form := consentForm(map[string]string{"client_id": "not-a-url"})
	form.Set("action", "deny")
	rr := postConsent(srv, form, &id)
	if rr.Code == http.StatusFound {
		t.Fatalf("a denial before client validates must not redirect (Location=%q)", rr.Header().Get("Location"))
	}
}

func TestAuthorizeConsent_RevalidatesPostedParametersNotTrustingHiddenFields(t *testing.T) {
	srv, store, repo := newConsentServer(t)
	id := signedInIdentity(repo, "github")
	// Tamper the redirect_uri to an unregistered value: must be refused in
	// place, and NO code minted.
	form := consentForm(map[string]string{"redirect_uri": "https://evil.example/cb"})
	rr := postConsent(srv, form, &id)
	if rr.Code == http.StatusFound {
		t.Fatalf("tampered redirect_uri was accepted (Location=%q)", rr.Header().Get("Location"))
	}
	store.mu.Lock()
	n := len(store.codes)
	store.mu.Unlock()
	if n != 0 {
		t.Fatalf("a code was minted for a tampered request: %d codes", n)
	}
}

func TestAuthorizeConsent_AnonymousRefused(t *testing.T) {
	srv, store, _ := newConsentServer(t)
	rr := postConsent(srv, consentForm(nil), nil)
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", rr.Code)
	}
	store.mu.Lock()
	n := len(store.codes)
	store.mu.Unlock()
	if n != 0 {
		t.Fatal("anonymous consent minted a code")
	}
}

func TestAuthorizeConsent_MintedCodeRecordsResourceScopesSubjectProvider(t *testing.T) {
	store := newFakeOAuthStore()
	store.seedClient(storeClient("github", "client-x", []string{"https://app.example/cb"}))
	repo := newFakeAuthRepo()
	srv := New(Config{OAuthASIssuer: testIssuer, OAuthStore: store, OAuthCIMDFetcher: newCIMDFetcher(newCIMD()), AuthRepo: repo, AccountRoles: fakeAccountRoles{role: account.RoleAdmin}})
	// A GitLab user: provider must come from auth.User.Provider, NOT the
	// "github:"-prefixed subject.
	id := signedInIdentity(repo, "gitlab")
	rr := postConsent(srv, consentForm(nil), &id)
	_ = redirectQuery(t, rr)

	store.mu.Lock()
	defer store.mu.Unlock()
	if len(store.codes) != 1 {
		t.Fatalf("expected 1 minted code, got %d", len(store.codes))
	}
	var code *oauthstore.AuthorizationCode
	for _, c := range store.codes {
		code = c
	}
	if code.Resource != testResource {
		t.Errorf("resource = %q, want %q", code.Resource, testResource)
	}
	if !equalStrings(code.Scopes, []string{"read:runs"}) {
		t.Errorf("scopes = %v", code.Scopes)
	}
	if code.Subject != "github:octocat" {
		t.Errorf("subject = %q", code.Subject)
	}
	if code.Provider != "gitlab" {
		t.Errorf("provider = %q, want gitlab (from auth.User.Provider, not the subject prefix)", code.Provider)
	}
	if code.AccountID != id.AccountID {
		t.Errorf("account_id = %q, want %q", code.AccountID, id.AccountID)
	}
}

// TestAuthorizeConsent_EnforcesRegisteredResponseType is the CONDITION 2
// authorize-side check: a client whose registered response_types excludes code
// is refused unauthorized_client.
func TestAuthorizeConsent_EnforcesRegisteredResponseType(t *testing.T) {
	store := newFakeOAuthStore()
	c := storeClient("github", "client-x", []string{"https://app.example/cb"})
	c.ResponseTypes = []string{"id_token"} // does NOT include "code"
	store.seedClient(c)
	srv := newEnabledOAuthServer(store, newCIMDFetcher(newCIMD()))
	rr := getAuthorize(srv, authorizeQuery(nil), nil)
	q := redirectQuery(t, rr)
	if q.Get("error") != "unauthorized_client" {
		t.Fatalf("error = %q, want unauthorized_client", q.Get("error"))
	}
}

// TestAuthorize_ClaudeCodeShapedDocumentAuthorizes pins the CONDITION 2
// portless-landmine fixture: a document with grant_types present but
// response_types absent and scope absent must authorize (absent fields take
// their RFC 7591 defaults).
func TestAuthorize_ClaudeCodeShapedDocumentAuthorizes(t *testing.T) {
	store := newFakeOAuthStore()
	rt := newCIMD()
	clientID := "https://claude.example/cimd"
	rt.docs[clientID] = cimdDoc(clientID, []string{"https://claude.example/cb"},
		[]string{"authorization_code", "refresh_token"}, nil, "") // response_types + scope ABSENT
	repo := newFakeAuthRepo()
	srv := New(Config{OAuthASIssuer: testIssuer, OAuthStore: store, OAuthCIMDFetcher: newCIMDFetcher(rt), AuthRepo: repo, AccountRoles: fakeAccountRoles{role: account.RoleAdmin}})
	id := signedInIdentity(repo, "github")
	q := authorizeQuery(map[string]string{"client_id": clientID, "redirect_uri": "https://claude.example/cb"})
	rr := getAuthorize(srv, q, &id)
	if rr.Code != http.StatusOK {
		t.Fatalf("Claude Code-shaped document must authorize; status=%d body=%s", rr.Code, rr.Body.String())
	}
}

// ---------------------------------------------------------------------------
// Loopback ephemeral-port delivery (#2470).
// ---------------------------------------------------------------------------

// loopbackRedirectURIs is the registration Claude Code publishes: both members
// PORTLESS, per RFC 8252 §7.3 (a native client cannot know its ephemeral port at
// registration time).
var loopbackRedirectURIs = []string{"http://localhost/callback", "http://127.0.0.1/callback"}

// The ephemeral port such a client is actually listening on.
const loopbackRequestedRedirect = "http://127.0.0.1:57121/callback"

// newLoopbackConsentServer seeds client-loop with the portless loopback pair and
// returns a signed-in consent-capable server.
func newLoopbackConsentServer(t *testing.T) (*Server, *fakeOAuthStore, Identity) {
	t.Helper()
	store := newFakeOAuthStore()
	store.seedClient(storeClient("github", "client-loop", loopbackRedirectURIs))
	repo := newFakeAuthRepo()
	srv := New(Config{OAuthASIssuer: testIssuer, OAuthStore: store, OAuthCIMDFetcher: newCIMDFetcher(newCIMD()), AuthRepo: repo, AccountRoles: fakeAccountRoles{role: account.RoleAdmin}})
	return srv, store, signedInIdentity(repo, "github")
}

// loopbackOverrides is the base override set pointing a request at client-loop's
// ephemeral loopback port.
func loopbackOverrides(extra map[string]string) map[string]string {
	o := map[string]string{"client_id": "client-loop", "redirect_uri": loopbackRequestedRedirect}
	for k, v := range extra {
		o[k] = v
	}
	return o
}

// assertRedirectHostPort parses the Location and asserts its authority.
func assertRedirectHostPort(t *testing.T, rr *httptest.ResponseRecorder, want string) url.Values {
	t.Helper()
	if rr.Code != http.StatusFound {
		t.Fatalf("status = %d, want 302; body=%s", rr.Code, rr.Body.String())
	}
	u, err := url.Parse(rr.Header().Get("Location"))
	if err != nil {
		t.Fatalf("parse Location: %v", err)
	}
	if u.Host != want {
		t.Fatalf("Location host:port = %q, want %q — the response must reach the port the client is listening on (Location=%s)",
			u.Host, want, rr.Header().Get("Location"))
	}
	return u.Query()
}

// TestAuthorizeConsent_LoopbackApprovalDeliversToRequestedPort is the #2470
// handler-level regression pin: the approval 302 goes to the REQUESTED ephemeral
// port, not the registered portless URI, and still carries code, state and iss.
//
// COUNTERFACTUAL: with ResolveRedirectURI's port substitution deleted the
// Location host is 127.0.0.1 with no port — the registration is PORTLESS by
// construction, so no setup step consults the control.
func TestAuthorizeConsent_LoopbackApprovalDeliversToRequestedPort(t *testing.T) {
	srv, store, id := newLoopbackConsentServer(t)
	rr := postConsent(srv, consentForm(loopbackOverrides(nil)), &id)
	q := assertRedirectHostPort(t, rr, "127.0.0.1:57121")
	if q.Get("code") == "" {
		t.Fatal("approval redirect carried no code")
	}
	if q.Get("state") != "st-123" {
		t.Errorf("state = %q, want st-123", q.Get("state"))
	}
	if q.Get("iss") != testIssuer {
		t.Errorf("iss = %q, want %q", q.Get("iss"), testIssuer)
	}
	// The code row must be BOUND to the delivery URI, so the token endpoint's
	// byte-exact comparison sees the URI the client actually used. This is
	// COMMITTED STATE — a status/Location assertion cannot see it.
	store.mu.Lock()
	defer store.mu.Unlock()
	if len(store.codes) != 1 {
		t.Fatalf("expected 1 minted code, got %d", len(store.codes))
	}
	for _, c := range store.codes {
		if c.RedirectURI != loopbackRequestedRedirect {
			t.Fatalf("code row redirect_uri = %q, want %q (the delivery URI)", c.RedirectURI, loopbackRequestedRedirect)
		}
	}
}

// TestAuthorize_LoopbackErrorRedirectPreservesRequestedPort covers the ERROR
// branch — the #2466 shape (a scope exceeding the client's registered scope) —
// which is delivered through the SAME responseRedirect value. An error that went
// to the portless registration would be just as undeliverable as the code.
func TestAuthorize_LoopbackErrorRedirectPreservesRequestedPort(t *testing.T) {
	store := newFakeOAuthStore()
	c := storeClient("github", "client-loop", loopbackRedirectURIs)
	c.Scope = "read:runs" // registered narrow; write:runs is outside it
	store.seedClient(c)
	srv := newEnabledOAuthServer(store, newCIMDFetcher(newCIMD()))
	rr := getAuthorize(srv, authorizeQuery(loopbackOverrides(map[string]string{"scope": "write:runs"})), nil)
	q := assertRedirectHostPort(t, rr, "127.0.0.1:57121")
	if q.Get("error") != "invalid_scope" {
		t.Fatalf("error = %q, want invalid_scope", q.Get("error"))
	}
	if q.Get("state") != "st-123" || q.Get("iss") != testIssuer {
		t.Errorf("state/iss = %q/%q", q.Get("state"), q.Get("iss"))
	}
}

// TestAuthorizeConsent_LoopbackDenialPreservesRequestedPort covers the DENY
// branch, the third consumer of responseRedirect.
func TestAuthorizeConsent_LoopbackDenialPreservesRequestedPort(t *testing.T) {
	srv, _, id := newLoopbackConsentServer(t)
	form := consentForm(loopbackOverrides(nil))
	form.Set("action", "deny")
	rr := postConsent(srv, form, &id)
	q := assertRedirectHostPort(t, rr, "127.0.0.1:57121")
	if q.Get("error") != "access_denied" {
		t.Fatalf("error = %q, want access_denied", q.Get("error"))
	}
}

// TestAuthorize_LoopbackUnregisteredRedirectRefusedInPlace is the open-redirect
// pin: port relaxation must not have widened the matcher. An unregistered host
// against the loopback client is refused 400 IN PLACE with NO Location.
//
// COUNTERFACTUAL: deleting the MatchRedirectURI acceptance guard inside
// ResolveRedirectURI's loop makes this resolve to the first registration and
// proceed past the in-place phase — the request is driven SIGNED IN so that
// "proceeded" is observable as a rendered 200 consent page rather than as an
// unrelated sign-in-unconfigured refusal. The evil URI is a well-formed absolute
// URI with no userinfo/query/fragment, so the deletion cannot be absorbed by a
// component rejection.
func TestAuthorize_LoopbackUnregisteredRedirectRefusedInPlace(t *testing.T) {
	srv, _, id := newLoopbackConsentServer(t)
	rr := getAuthorize(srv, authorizeQuery(loopbackOverrides(map[string]string{"redirect_uri": "https://evil.example/cb"})), &id)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 in place; body=%s Location=%q", rr.Code, rr.Body.String(), rr.Header().Get("Location"))
	}
	if loc := rr.Header().Get("Location"); loc != "" {
		t.Fatalf("an unregistered redirect_uri produced a Location (%q); §4.1.2.1 forbids it", loc)
	}
}

// TestAuthorize_EnforcesRegisteredScope is the registration-driven scope
// boundary (the sibling of the response_types/grant_types checks): a client the
// operator registered narrow cannot request a scope outside its set, while an
// ABSENT registered scope imposes no restriction — the documented
// absent-vs-empty distinction. Without enforcement a narrow-registered client
// could obtain any operator scope the user consents to, widening the authority
// baked into the code and every derived token.
func TestAuthorize_EnforcesRegisteredScope(t *testing.T) {
	// Exceeds the registered set -> invalid_scope. This runs in the redirect
	// phase (client + redirect URI already matched), so no identity is needed to
	// observe the refusal. Deleting the enforcement makes this authorize instead.
	t.Run("exceeds registered scope", func(t *testing.T) {
		store := newFakeOAuthStore()
		c := storeClient("github", "client-x", []string{"https://app.example/cb"})
		c.Scope = "read:runs" // registered narrow; write:runs is outside it
		store.seedClient(c)
		srv := newEnabledOAuthServer(store, newCIMDFetcher(newCIMD()))
		rr := getAuthorize(srv, authorizeQuery(map[string]string{"scope": "write:runs"}), nil)
		q := redirectQuery(t, rr)
		if q.Get("error") != "invalid_scope" {
			t.Fatalf("error = %q, want invalid_scope", q.Get("error"))
		}
	})

	// Within the registered set -> authorizes (consent renders).
	t.Run("within registered scope authorizes", func(t *testing.T) {
		store := newFakeOAuthStore()
		c := storeClient("github", "client-x", []string{"https://app.example/cb"})
		c.Scope = "read:runs write:runs" // registered
		store.seedClient(c)
		repo := newFakeAuthRepo()
		srv := New(Config{OAuthASIssuer: testIssuer, OAuthStore: store, OAuthCIMDFetcher: newCIMDFetcher(newCIMD()), AuthRepo: repo, AccountRoles: fakeAccountRoles{role: account.RoleAdmin}})
		id := signedInIdentity(repo, "github")
		rr := getAuthorize(srv, authorizeQuery(map[string]string{"scope": "write:runs"}), &id)
		if rr.Code != http.StatusOK {
			t.Fatalf("within-registration scope must authorize; status=%d body=%s", rr.Code, rr.Body.String())
		}
	})

	// ABSENT registered scope -> NO restriction: the SAME request the narrow
	// client above was refused for now succeeds. This is the counterfactual for
	// the absent-vs-empty distinction — treating an absent scope as an empty set
	// (dropping the len>0 guard) would refuse this and redden the test.
	t.Run("absent registered scope is unrestricted", func(t *testing.T) {
		store := newFakeOAuthStore()
		c := storeClient("github", "client-x", []string{"https://app.example/cb"})
		c.Scope = "" // ABSENT
		store.seedClient(c)
		repo := newFakeAuthRepo()
		srv := New(Config{OAuthASIssuer: testIssuer, OAuthStore: store, OAuthCIMDFetcher: newCIMDFetcher(newCIMD()), AuthRepo: repo, AccountRoles: fakeAccountRoles{role: account.RoleAdmin}})
		id := signedInIdentity(repo, "github")
		rr := getAuthorize(srv, authorizeQuery(map[string]string{"scope": "write:runs"}), &id)
		if rr.Code != http.StatusOK {
			t.Fatalf("absent registered scope must impose no restriction; status=%d body=%s", rr.Code, rr.Body.String())
		}
	})
}

// ---------------------------------------------------------------------------
// Scope defaulting for a request carrying no scope token (#2466).
// ---------------------------------------------------------------------------

// consentScopeListItems returns the scopes the consent page DISPLAYED (its
// <li> entries), in render order.
func consentScopeListItems(t *testing.T, body string) []string {
	t.Helper()
	start := strings.Index(body, "<ul>")
	end := strings.Index(body, "</ul>")
	if start < 0 || end < start {
		t.Fatalf("consent page has no scope list; body=%s", body)
	}
	var out []string
	for _, chunk := range strings.Split(body[start:end], "<li>")[1:] {
		item, _, ok := strings.Cut(chunk, "</li>")
		if !ok {
			t.Fatalf("malformed scope list item %q", chunk)
		}
		out = append(out, item)
	}
	return out
}

// consentHiddenScope returns the value of the consent form's hidden scope field
// — i.e. exactly what a browser submitting that form would POST.
func consentHiddenScope(t *testing.T, body string) string {
	t.Helper()
	const marker = `<input type="hidden" name="scope" value="`
	i := strings.Index(body, marker)
	if i < 0 {
		t.Fatalf("consent page has no hidden scope field; body=%s", body)
	}
	rest := body[i+len(marker):]
	v, _, ok := strings.Cut(rest, `"`)
	if !ok {
		t.Fatalf("unterminated hidden scope field: %q", rest)
	}
	return v
}

// mintedCodeScopes returns the scopes on the single code the fake store minted.
func mintedCodeScopes(t *testing.T, store *fakeOAuthStore) []string {
	t.Helper()
	store.mu.Lock()
	defer store.mu.Unlock()
	if len(store.codes) != 1 {
		t.Fatalf("expected exactly 1 minted code, got %d", len(store.codes))
	}
	for _, c := range store.codes {
		return c.Scopes
	}
	return nil
}

// scopeDefaultServer seeds client-x with the given registered scope string and
// returns a signed-in, consent-capable server.
func scopeDefaultServer(t *testing.T, registeredScope string) (*Server, *fakeOAuthStore, Identity) {
	t.Helper()
	store := newFakeOAuthStore()
	c := storeClient("github", "client-x", []string{"https://app.example/cb"})
	c.Scope = registeredScope
	store.seedClient(c)
	repo := newFakeAuthRepo()
	srv := New(Config{OAuthASIssuer: testIssuer, OAuthStore: store, OAuthCIMDFetcher: newCIMDFetcher(newCIMD()), AuthRepo: repo, AccountRoles: fakeAccountRoles{role: account.RoleAdmin}})
	return srv, store, signedInIdentity(repo, "github")
}

// TestAuthorize_AbsentScopeDefaults is the #2466 behaviour: an authorization
// request carrying NO SCOPE TOKEN is defaulted per RFC 6749 §3.3 instead of
// refused invalid_scope, while every PRESENT value keeps failing exactly as it
// did. Driven through the REAL authorize/consent routes.
func TestAuthorize_AbsentScopeDefaults(t *testing.T) {
	// (a) No registered scope -> the whole advertised vocabulary. The consent
	// page lists what will be granted, so the assertion is on the rendered list.
	//
	// COUNTERFACTUAL: with the defaulting deleted (ResolveRequestedScope calling
	// ParseScope unconditionally) this 302s error=invalid_scope where it wants a
	// 200 consent page.
	t.Run("registered_scope_absent", func(t *testing.T) {
		srv, _, id := scopeDefaultServer(t, "")
		rr := getAuthorize(srv, authorizeQuery(map[string]string{"scope": "\x00"}), &id)
		if rr.Code != http.StatusOK {
			t.Fatalf("a scope-less request must authorize; status=%d body=%s", rr.Code, rr.Body.String())
		}
		if got := consentScopeListItems(t, rr.Body.String()); !equalStrings(got, oauthas.DefaultScopes) {
			t.Fatalf("consent listed %v, want the advertised posture %v", got, oauthas.DefaultScopes)
		}
		// NON-VACUITY (#2477): the scope-less default must not offer write:deploy.
		if strings.Contains(rr.Body.String(), "write:deploy") {
			t.Fatal("the scope-less default offered write:deploy; the advertised posture excludes it")
		}
	})

	// (b) A pinned registration BOUNDS the default exactly as it bounds an
	// explicit request.
	t.Run("registered_scope_pinned", func(t *testing.T) {
		srv, _, id := scopeDefaultServer(t, "read:runs write:runs")
		rr := getAuthorize(srv, authorizeQuery(map[string]string{"scope": "\x00"}), &id)
		if rr.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body=%s", rr.Code, rr.Body.String())
		}
		got := consentScopeListItems(t, rr.Body.String())
		if !equalStrings(got, []string{"read:runs", "write:runs"}) {
			t.Fatalf("consent listed %v, want exactly the pinned pair", got)
		}
		if strings.Contains(rr.Body.String(), "write:deploy") {
			t.Fatal("the default escaped the registration: write:deploy was offered")
		}
	})

	// (c) FAIL CLOSED: a registration naming only scopes outside this server's
	// vocabulary cannot be defaulted to — an empty grant is refused, never minted.
	//
	// COUNTERFACTUAL: deleting the empty-intersection guard (returning the empty
	// filtered set) renders a consent page instead of redirecting invalid_scope.
	t.Run("registration_with_no_supported_scope_refused", func(t *testing.T) {
		srv, _, id := scopeDefaultServer(t, "openid profile")
		rr := getAuthorize(srv, authorizeQuery(map[string]string{"scope": "\x00"}), &id)
		q := redirectQuery(t, rr)
		if q.Get("error") != "invalid_scope" {
			t.Fatalf("error = %q, want invalid_scope", q.Get("error"))
		}
		if q.Get("state") != "st-123" {
			t.Errorf("state = %q, want st-123", q.Get("state"))
		}
		if q.Get("iss") != testIssuer {
			t.Errorf("iss = %q, want %q", q.Get("iss"), testIssuer)
		}
	})

	// (d) The intersection, asserted on COMMITTED STATE: a registration mixing a
	// supported and an unsupported scope grants ONLY the supported member. An
	// error-identity assertion could not see this — a filtered and an unfiltered
	// default both return a byte-identical 302.
	//
	// COUNTERFACTUAL: deleting the IsSupportedScope filter persists `openid` on
	// the code row. `openid` is definitionally not in SupportedScopes, so the bad
	// state is seeded by construction and no fixture step calls the control.
	t.Run("mixed_registration_grants_only_supported", func(t *testing.T) {
		srv, store, id := scopeDefaultServer(t, "openid read:runs")
		rr := postConsent(srv, consentForm(map[string]string{"scope": "\x00"}), &id)
		_ = redirectQuery(t, rr)
		if got := mintedCodeScopes(t, store); !equalStrings(got, []string{"read:runs"}) {
			t.Fatalf("minted code scopes = %v, want exactly [read:runs] — the unsupported registered scope must be dropped, not granted", got)
		}
	})

	// (e) UNCHANGED-BEHAVIOUR control: a PRESENT unknown scope is still refused.
	t.Run("present_unknown_scope_still_refused", func(t *testing.T) {
		srv, _, id := scopeDefaultServer(t, "")
		rr := getAuthorize(srv, authorizeQuery(map[string]string{"scope": "bogus:scope"}), &id)
		q := redirectQuery(t, rr)
		if q.Get("error") != "invalid_scope" {
			t.Fatalf("error = %q, want invalid_scope", q.Get("error"))
		}
	})

	// (f) CONDITION A, ratified: a present-but-EMPTY `scope=` carries zero scope
	// tokens, so it is semantically identical to omission and takes the SAME
	// default. A client that serializes an empty list must not fail where one
	// that omits the key succeeds.
	t.Run("present_but_empty_scope_takes_default", func(t *testing.T) {
		srv, _, id := scopeDefaultServer(t, "")
		query := authorizeQuery(map[string]string{"scope": ""})
		// Non-vacuity: the key really is on the wire, as `scope=`.
		if !strings.Contains(query, "scope=&") && !strings.HasSuffix(query, "scope=") {
			t.Fatalf("query %q does not carry a present-but-empty scope key", query)
		}
		rr := getAuthorize(srv, query, &id)
		if rr.Code != http.StatusOK {
			t.Fatalf("`scope=` must take the default like an absent key; status=%d body=%s", rr.Code, rr.Body.String())
		}
		if got := consentScopeListItems(t, rr.Body.String()); !equalStrings(got, oauthas.DefaultScopes) {
			t.Fatalf("consent listed %v, want the advertised posture %v", got, oauthas.DefaultScopes)
		}
	})

	// (g) CONDITION A's boundary, sitting beside (f): a present WHITESPACE-ONLY
	// value IS distinguishable from omission and MUST keep failing invalid_scope.
	// This is what proves the defaulting did not swallow the present-but-invalid
	// path.
	t.Run("present_whitespace_only_scope_still_refused", func(t *testing.T) {
		srv, _, id := scopeDefaultServer(t, "")
		rr := getAuthorize(srv, authorizeQuery(map[string]string{"scope": "  "}), &id)
		q := redirectQuery(t, rr)
		if q.Get("error") != "invalid_scope" {
			t.Fatalf("error = %q, want invalid_scope — a whitespace-only scope is PRESENT and must not be defaulted", q.Get("error"))
		}
	})
}

// TestAuthorize_WriteDeployIsPreRegistrationOnly is the #2477 request-time
// bound, driven through the REAL authorize and consent routes rather than
// against oauthas.ResolveRequestedScope directly — so a SECOND resolution path
// that bypassed the chokepoint would surface here as a granted consent page
// where the test expects an invalid_scope redirect.
//
// COUNTERFACTUAL (run, observed RED): deleting the isPreRegistrationOnlyScope
// loop from ResolveRequestedScope makes (i) and (iv) fail with
// `error = "", want invalid_scope` — the all-eight request is GRANTED a 200
// consent page where it must be refused.
func TestAuthorize_WriteDeployIsPreRegistrationOnly(t *testing.T) {
	// The verbatim #2471 shape: a client asking for scopes_supported as it was
	// advertised before this change — all eight, write:deploy included.
	allEight := oauthas.ScopeString(oauthas.SupportedScopes)

	// (i) The #2471 request from a client that pins NOTHING is refused, and the
	// assertion is on the ERROR CODE, not merely a non-200.
	t.Run("all_eight_scopes_with_no_registration_refused", func(t *testing.T) {
		srv, store, id := scopeDefaultServer(t, "")
		rr := getAuthorize(srv, authorizeQuery(map[string]string{"scope": allEight}), &id)
		q := redirectQuery(t, rr)
		if q.Get("error") != "invalid_scope" {
			t.Fatalf("error = %q, want invalid_scope — write:deploy must not be reachable from an unpinned request", q.Get("error"))
		}
		// COMMITTED STATE: a refusal that fired and rolled back and one that
		// never fired return a byte-identical redirect, so read the store.
		store.mu.Lock()
		n := len(store.codes)
		store.mu.Unlock()
		if n != 0 {
			t.Fatalf("a refused authorization minted %d code(s); want 0", n)
		}
	})

	// (ii) THE ESCAPE HATCH, end to end: a registration that PINS all eight
	// renders consent listing all eight and the POST mints a code. This is the
	// `fishhawkd oauth client register --scope` (#2438) operator path.
	t.Run("registration_pinning_write_deploy_grants_it", func(t *testing.T) {
		srv, store, id := scopeDefaultServer(t, allEight)
		rr := getAuthorize(srv, authorizeQuery(map[string]string{"scope": allEight}), &id)
		if rr.Code != http.StatusOK {
			t.Fatalf("a pinned client must reach consent; status=%d body=%s", rr.Code, rr.Body.String())
		}
		got := consentScopeListItems(t, rr.Body.String())
		if !equalStrings(got, oauthas.SupportedScopes) {
			t.Fatalf("consent listed %v, want all eight %v", got, oauthas.SupportedScopes)
		}
		hidden := consentHiddenScope(t, rr.Body.String())
		if code := redirectQuery(t, postConsent(srv, consentForm(map[string]string{"scope": hidden}), &id)).Get("code"); code == "" {
			t.Fatal("the pre-registration path did not mint a code")
		}
		if got := mintedCodeScopes(t, store); !containsOAuth(got, "write:deploy") {
			t.Fatalf("minted code scopes = %v, want write:deploy carried through", got)
		}
	})

	// (iii) NARROWNESS: the seven advertised scopes requested EXPLICITLY by name
	// from a client that pins nothing are granted. The bound is write:deploy
	// alone, not a blanket refusal of explicit requests.
	t.Run("explicit_default_scopes_with_no_registration_granted", func(t *testing.T) {
		srv, _, id := scopeDefaultServer(t, "")
		rr := getAuthorize(srv, authorizeQuery(map[string]string{"scope": oauthas.ScopeString(oauthas.DefaultScopes)}), &id)
		if rr.Code != http.StatusOK {
			t.Fatalf("the advertised set must be requestable verbatim; status=%d body=%s", rr.Code, rr.Body.String())
		}
		if got := consentScopeListItems(t, rr.Body.String()); !equalStrings(got, oauthas.DefaultScopes) {
			t.Fatalf("consent listed %v, want %v", got, oauthas.DefaultScopes)
		}
	})

	// (iv) A registration that pins a NARROWER set does not unlock write:deploy.
	t.Run("narrower_registration_does_not_unlock_write_deploy", func(t *testing.T) {
		srv, _, id := scopeDefaultServer(t, "read:runs write:runs")
		rr := getAuthorize(srv, authorizeQuery(map[string]string{"scope": "read:runs write:deploy"}), &id)
		q := redirectQuery(t, rr)
		if q.Get("error") != "invalid_scope" {
			t.Fatalf("error = %q, want invalid_scope", q.Get("error"))
		}
	})

	// (v) REFUSED WHOLE, not stripped: a mixed request naming write:deploy
	// alongside valid scopes must not silently mint the remainder. Asserted on
	// COMMITTED STATE via the consent POST — a stripping implementation returns
	// a 200/code where this wants a refusal.
	t.Run("mixed_request_refused_whole_not_stripped", func(t *testing.T) {
		srv, store, id := scopeDefaultServer(t, "")
		rr := postConsent(srv, consentForm(map[string]string{"scope": "read:runs write:deploy"}), &id)
		q := redirectQuery(t, rr)
		if q.Get("error") != "invalid_scope" {
			t.Fatalf("error = %q, want invalid_scope — the whole request must be refused, not stripped to [read:runs]", q.Get("error"))
		}
		store.mu.Lock()
		n := len(store.codes)
		store.mu.Unlock()
		if n != 0 {
			t.Fatalf("a stripped grant was minted (%d code(s)); the request must be refused whole", n)
		}
	})
}

// TestAuthorize_CIMDClientCannotSelfPinWriteDeploy is the fix-up pass's
// adversarial half of the #2477 bound: the CIMD resolution path is the
// DOCUMENTED, SUPPORTED way a client connects (it is how Claude Code connects),
// and a CIMD document's `scope` member is authored by the client itself and
// never validated. Before this pass, "the client's registration pins it"
// admitted that self-authored value, so a client with NO store row could declare
// write:deploy in its own metadata and satisfy the very gate the scope sits
// behind — the bound held in wording, not as an operator gate.
//
// Both request forms are driven, because the two enforcement sites are distinct:
// the EXPLICIT path refuses whole, the DEFAULTED path drops. Each is driven
// through the REAL authorize/consent routes against a REAL CIMD fetch (no store
// row exists, so resolveOAuthClient falls through), and the refusal is asserted
// on COMMITTED STATE as well as the error code — a control that fires and rolls
// back returns a byte-identical redirect.
//
// The operator arm (iii) is the discrimination control: the SAME registered
// scope string, resolved from a STORE row instead of a CIMD document, still
// grants. So a green here cannot come from write:deploy having become
// unreachable — only from the authority distinction.
func TestAuthorize_CIMDClientCannotSelfPinWriteDeploy(t *testing.T) {
	const selfPinnedClientID = "https://selfpin.example/cimd"
	const selfPinnedRedirect = "https://selfpin.example/cb"
	// The adversarial document: a client declaring the FULL eight-scope
	// vocabulary, write:deploy included, in its own metadata.
	selfPinned := oauthas.ScopeString(oauthas.SupportedScopes)

	// cimdServer stands up an AS with NO store row for selfPinnedClientID, so
	// the resolver must fall through to the CIMD document served here.
	cimdServer := func(t *testing.T) (*Server, *fakeOAuthStore, *cimdRoundTripper, Identity) {
		t.Helper()
		store := newFakeOAuthStore()
		rt := newCIMD()
		rt.docs[selfPinnedClientID] = cimdDoc(selfPinnedClientID, []string{selfPinnedRedirect}, nil, nil, selfPinned)
		repo := newFakeAuthRepo()
		srv := New(Config{OAuthASIssuer: testIssuer, OAuthStore: store, OAuthCIMDFetcher: newCIMDFetcher(rt), AuthRepo: repo, AccountRoles: fakeAccountRoles{role: account.RoleAdmin}})
		return srv, store, rt, signedInIdentity(repo, "github")
	}
	cimdQuery := func(extra map[string]string) map[string]string {
		q := map[string]string{"client_id": selfPinnedClientID, "redirect_uri": selfPinnedRedirect}
		for k, v := range extra {
			q[k] = v
		}
		return q
	}

	// (i) EXPLICIT: the self-pinning client asks for write:deploy by name and is
	// refused, exactly as a client pinning nothing would be.
	t.Run("explicit_self_pinned_write_deploy_refused", func(t *testing.T) {
		srv, store, rt, id := cimdServer(t)
		rr := postConsent(srv, consentForm(cimdQuery(map[string]string{"scope": "read:runs write:deploy"})), &id)
		if got := redirectQuery(t, rr).Get("error"); got != "invalid_scope" {
			t.Fatalf("error = %q, want invalid_scope — a client-authored CIMD scope must not unlock write:deploy", got)
		}
		// NON-VACUITY: the CIMD document really was fetched and really did
		// carry write:deploy, so the refusal is the authority gate and not an
		// unresolvable client.
		if rt.fetches() == 0 {
			t.Fatal("no CIMD fetch happened; the test never exercised the self-pinning resolution path")
		}
		// COMMITTED STATE: a fired-and-rolled-back refusal and a refusal that
		// never fired render identically, so read the store.
		store.mu.Lock()
		n := len(store.codes)
		store.mu.Unlock()
		if n != 0 {
			t.Fatalf("the self-pinned request minted %d code(s); want 0", n)
		}
	})

	// (ii) DEFAULTED: the same client sends NO scope token. The default is its
	// registered set, so an ungated implementation hands it write:deploy without
	// the client ever naming it. It must be dropped — and the rest granted.
	t.Run("scope_less_default_drops_the_self_pinned_write_deploy", func(t *testing.T) {
		srv, _, _, id := cimdServer(t)
		rr := getAuthorize(srv, authorizeQuery(cimdQuery(map[string]string{"scope": "\x00"})), &id)
		if rr.Code != http.StatusOK {
			t.Fatalf("the scope-less CIMD request must reach consent; status=%d body=%s", rr.Code, rr.Body.String())
		}
		shown := consentScopeListItems(t, rr.Body.String())
		if containsOAuth(shown, "write:deploy") {
			t.Fatalf("consent displayed write:deploy from a client-authored pin: %v", shown)
		}
		// NON-VACUITY: dropping write:deploy must not have emptied the grant —
		// the other seven declared scopes are still granted.
		if !equalStrings(shown, oauthas.DefaultScopes) {
			t.Fatalf("consent displayed %v, want the self-declared set minus write:deploy %v", shown, oauthas.DefaultScopes)
		}
	})

	// (iii) DISCRIMINATION: the SAME registered scope string written by an
	// OPERATOR into the store still grants write:deploy on both forms. Without
	// this arm, (i) and (ii) would also pass if the fix had simply made
	// write:deploy unreachable everywhere.
	t.Run("the_same_scope_string_from_an_operator_store_row_still_grants", func(t *testing.T) {
		srv, store, id := scopeDefaultServer(t, selfPinned)
		rr := getAuthorize(srv, authorizeQuery(map[string]string{"scope": "read:runs write:deploy"}), &id)
		if rr.Code != http.StatusOK {
			t.Fatalf("an operator-written pin must still grant write:deploy; status=%d body=%s", rr.Code, rr.Body.String())
		}
		hidden := consentHiddenScope(t, rr.Body.String())
		if code := redirectQuery(t, postConsent(srv, consentForm(map[string]string{"scope": hidden}), &id)).Get("code"); code == "" {
			t.Fatal("the operator pre-registration path did not mint a code")
		}
		if got := mintedCodeScopes(t, store); !containsOAuth(got, "write:deploy") {
			t.Fatalf("minted code scopes = %v, want write:deploy carried through the operator path", got)
		}
	})
}

// TestAuthorizeConsent_GrantMatchesDisplayedScopeWhenRegistrationChanges is the
// #2466 CONDITION B pin: the consent form's hidden scope field carries the
// RESOLVED scope set (the same values rendered to the user), not the raw request
// value, so what the page displayed is what the POST grants — even when the
// client registration MUTATES between the consent GET and the consent POST.
//
// COUNTERFACTUAL: restore `Scope: req.scope` in renderConsent and both
// directions redden. A scope-less GET then produces a scope-less POST that
// re-derives against the registration as it stands at POST time: the BROADENED
// case grants write:runs the user never saw, and the NARROWED case silently
// mints a code instead of refusing.
func TestAuthorizeConsent_GrantMatchesDisplayedScopeWhenRegistrationChanges(t *testing.T) {
	// mutate re-seeds client-x with a new registered scope, standing in for an
	// operator (or a CIMD document) changing the registration mid-flow.
	mutate := func(store *fakeOAuthStore, scope string) {
		c := storeClient("github", "client-x", []string{"https://app.example/cb"})
		c.Scope = scope
		store.seedClient(c)
	}

	// display drives the consent GET with NO scope token and returns what the
	// page showed alongside what the form would submit.
	display := func(t *testing.T, srv *Server, id Identity) (shown []string, hidden string) {
		t.Helper()
		rr := getAuthorize(srv, authorizeQuery(map[string]string{"scope": "\x00"}), &id)
		if rr.Code != http.StatusOK {
			t.Fatalf("consent GET status = %d, want 200; body=%s", rr.Code, rr.Body.String())
		}
		body := rr.Body.String()
		shown = consentScopeListItems(t, body)
		hidden = consentHiddenScope(t, body)
		// The form must submit precisely what it displayed.
		if !equalStrings(shown, strings.Fields(hidden)) {
			t.Fatalf("hidden scope field %q does not match the displayed scopes %v — the form submits something other than what the user saw", hidden, shown)
		}
		return shown, hidden
	}

	// NARROWING: the POST carries scopes the narrowed registration no longer
	// permits, so step 7 refuses invalid_scope — a refusal, not a silent grant.
	t.Run("registration_narrows_between_get_and_post", func(t *testing.T) {
		srv, store, id := scopeDefaultServer(t, "read:runs write:runs")
		shown, hidden := display(t, srv, id)
		if !equalStrings(shown, []string{"read:runs", "write:runs"}) {
			t.Fatalf("consent displayed %v, want the registered pair", shown)
		}

		mutate(store, "read:runs") // NARROWED after the user saw the page

		rr := postConsent(srv, consentForm(map[string]string{"scope": hidden}), &id)
		q := redirectQuery(t, rr)
		if q.Get("error") != "invalid_scope" {
			t.Fatalf("error = %q, want invalid_scope — a POST carrying the displayed scopes must be refused by the narrowed registration, never silently downgraded", q.Get("error"))
		}
		store.mu.Lock()
		n := len(store.codes)
		store.mu.Unlock()
		if n != 0 {
			t.Fatalf("a code was minted despite the refusal: %d codes", n)
		}
	})

	// BROADENING: the POST carries the NARROWER displayed set, and that is what
	// is granted — the user is never given authority they did not see.
	t.Run("registration_broadens_between_get_and_post", func(t *testing.T) {
		srv, store, id := scopeDefaultServer(t, "read:runs")
		shown, hidden := display(t, srv, id)
		if !equalStrings(shown, []string{"read:runs"}) {
			t.Fatalf("consent displayed %v, want [read:runs]", shown)
		}

		mutate(store, "read:runs write:runs") // BROADENED after the user saw the page

		rr := postConsent(srv, consentForm(map[string]string{"scope": hidden}), &id)
		if q := redirectQuery(t, rr); q.Get("code") == "" {
			t.Fatalf("approval minted no code (error=%q)", q.Get("error"))
		}
		got := mintedCodeScopes(t, store)
		if !equalStrings(got, shown) {
			t.Fatalf("granted scopes = %v, want the DISPLAYED set %v — the broadened registration must not widen a grant the user already saw", got, shown)
		}
	})
}

// -------- forge-aware federated sign-in (E66.4 / #2392) --------

// testGitLabOAuth builds a GitLab browser-sign-in client. Only its
// NON-NILNESS is load-bearing for the sign-in-step tests: signInForges reads
// the configured field, it never dials.
func testGitLabOAuth() *auth.GitLabOAuth {
	return auth.NewGitLabOAuth("https://gitlab.example.test", "gl-browser-id", "gl-secret",
		"https://app.example/v0/auth/gitlab/callback", auth.GitLabOAuthURLs{})
}

// newForgeAwareAuthorizeServer builds an AS-enabled server with the named
// browser sign-in legs configured.
func newForgeAwareAuthorizeServer(t *testing.T, github, gitlab bool) *Server {
	t.Helper()
	store := newFakeOAuthStore()
	store.seedClient(storeClient("github", "client-x", []string{"https://app.example/cb"}))
	cfg := Config{
		OAuthASIssuer:    testIssuer,
		OAuthStore:       store,
		OAuthCIMDFetcher: newCIMDFetcher(newCIMD()),
	}
	if github {
		_, gh := stubGitHubOAuthServer(t)
		cfg.GitHubOAuth = gh
	}
	if gitlab {
		cfg.GitLabOAuth = testGitLabOAuth()
	}
	return New(cfg)
}

// Exactly ONE configured forge redirects straight to it. Asserted
// BYTE-IDENTICAL to the pre-#2392 unconditional GitHub redirect, which is
// what makes a GitHub-only deployment unchanged by this feature.
func TestAuthorize_SingleForge_RedirectByteIdentical(t *testing.T) {
	for _, tc := range []struct {
		name           string
		github, gitlab bool
		wantPrefix     string
	}{
		{"github only", true, false, "/v0/auth/github/login?next="},
		{"gitlab only", false, true, "/v0/auth/gitlab/login?next="},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newForgeAwareAuthorizeServer(t, tc.github, tc.gitlab)
			query := authorizeQuery(nil)
			rr := getAuthorize(srv, query, nil)
			if rr.Code != http.StatusFound {
				t.Fatalf("status = %d, want 302:\n%s", rr.Code, rr.Body.String())
			}
			want := tc.wantPrefix + url.QueryEscape("/v0/oauth/authorize?"+query)
			if got := rr.Header().Get("Location"); got != want {
				t.Errorf("Location = %q, want %q", got, want)
			}
		})
	}
}

// ZERO configured forges keeps the pre-#2392 503 oauth_unconfigured.
func TestAuthorize_NoForge_503(t *testing.T) {
	srv := newForgeAwareAuthorizeServer(t, false, false)
	rr := getAuthorize(srv, authorizeQuery(nil), nil)
	if rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503:\n%s", rr.Code, rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), "oauth_unconfigured") {
		t.Errorf("body = %q, want oauth_unconfigured", rr.Body.String())
	}
}

// TWO configured forges render the provider-choice page: one LINK per forge,
// each carrying the same next= return target. There is no form and no hidden
// field — the page is a pure navigation choice.
func TestAuthorize_DualForge_RendersChoicePage(t *testing.T) {
	srv := newForgeAwareAuthorizeServer(t, true, true)
	query := authorizeQuery(nil)
	rr := getAuthorize(srv, query, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", rr.Code, rr.Body.String())
	}
	if ct := rr.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Errorf("Content-Type = %q, want text/html", ct)
	}
	body := rr.Body.String()
	next := url.QueryEscape("/v0/oauth/authorize?" + query)
	for _, forge := range []string{"github", "gitlab"} {
		want := "/v0/auth/" + forge + "/login?next=" + next
		if !strings.Contains(body, want) {
			t.Errorf("choice page missing %s link %q:\n%s", forge, want, body)
		}
	}
}

// TestOAuthAuthorize_ChoicePage_EscapesNext is BC7, split into the two
// controls that are ACTUALLY load-bearing on this page, because the shape the
// condition names is not attainable through the handler: `next` is built from
// r.URL.Path + "?" + r.URL.RawQuery, and RawQuery is percent-encoded on the
// wire, so a raw `"` or `<` never reaches the handler at all. Counterfactuals
// confirmed that empirically — swapping the template to text/template AND
// deleting forgeLoginURL's url.QueryEscape both left an end-to-end version of
// this test GREEN. So each layer is pinned where it can actually fail.
//
// (1) forgeLoginURL percent-encodes the return target, so the next value
// cannot inject additional query parameters into the sign-in URL.
// (2) forgeChoiceTmpl escapes a hostile URL in the href context. Driven
// directly with a raw value, this is the assertion that goes red on a switch
// to text/template or to string concatenation — which is what BC7 exists to
// prevent.
func TestOAuthAuthorize_ChoicePage_EscapesNext(t *testing.T) {
	// A hostile return target that PASSES isSafeRelativeRedirect, so escaping
	// — not rejection — is what has to protect the page.
	const hostileNext = `/v0/oauth/authorize?state="><script>alert(1)</script>`
	if !isSafeRelativeRedirect(hostileNext) {
		t.Fatalf("fixture is not a safe relative redirect; the test would pass for the wrong reason")
	}

	t.Run("forgeLoginURL percent-encodes the return target", func(t *testing.T) {
		got := forgeLoginURL(identity.ProviderGitHub, hostileNext)
		if strings.Contains(got, "<") || strings.Contains(got, `"`) || strings.Contains(got, "&") {
			t.Fatalf("forgeLoginURL leaked raw markup/parameter separators: %q", got)
		}
		// Not-dropped control: the value survives, escaped.
		if !strings.Contains(got, "%3Cscript%3E") {
			t.Errorf("forgeLoginURL dropped the return target instead of escaping it: %q", got)
		}
	})

	t.Run("template escapes a raw href value", func(t *testing.T) {
		// Bypass forgeLoginURL deliberately: this sub-test isolates the
		// TEMPLATE, so it must be handed a value that is still raw.
		var buf bytes.Buffer
		if err := forgeChoiceTmpl.Execute(&buf, forgeChoiceView{Forges: []forgeChoice{
			{Provider: "github", LoginURL: `/v0/auth/github/login?next="><script>alert(1)</script>`},
		}}); err != nil {
			t.Fatal(err)
		}
		body := buf.String()
		if strings.Contains(body, "<script>") {
			t.Errorf("choice page rendered a raw <script> tag:\n%s", body)
		}
		if strings.Contains(body, `?next="><`) {
			t.Errorf("choice page rendered a raw attribute break:\n%s", body)
		}
		// Not-dropped control.
		if !strings.Contains(body, "script") {
			t.Errorf("choice page dropped the href value instead of escaping it:\n%s", body)
		}
	})
}

// TestOAuthAuthorize_ConsentGETSetsNoCSRFCookie is the done-means for the #2442
// clobber removal: a signed-in consent GET driven through the full stack returns
// 200 with a non-empty hidden csrf_token and sets NO __Host-csrf cookie, so an
// authorize navigation can never overwrite the SPA's cookie or a sibling tab's.
func TestOAuthAuthorize_ConsentGETSetsNoCSRFCookie(t *testing.T) {
	srv, sess := newOAuthStackServer(t)
	req := httptest.NewRequest(http.MethodGet, "/v0/oauth/authorize?"+authorizeQuery(nil), nil)
	req.AddCookie(sess) // session cookie only — no __Host-csrf, as on the cross-site arrival
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("consent GET: status = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	if consentFormTokenFromBody(t, w.Body.String()) == "" {
		t.Fatal("consent page embedded an empty csrf_token")
	}
	for _, c := range w.Result().Cookies() {
		if c.Name == CSRFCookieName {
			t.Fatalf("consent GET set a %s cookie (%q); the #2442 form token must not touch the cookie slot", CSRFCookieName, c.Value)
		}
	}
}

// TestOAuthAuthorize_ConsentRenderWithoutSessionCookieFailsClosed pins the
// renderConsent guard: a signed-in identity whose request carries NO
// fishhawk_session cookie (unreachable through the middleware, which sets
// SessionID only from that cookie) is refused 500 internal_error rather than
// rendering a page with an unkeyed token.
func TestOAuthAuthorize_ConsentRenderWithoutSessionCookieFailsClosed(t *testing.T) {
	store := newFakeOAuthStore()
	store.seedClient(storeClient("github", "client-x", []string{"https://app.example/cb"}))
	repo := newFakeAuthRepo()
	srv := New(Config{OAuthASIssuer: testIssuer, OAuthStore: store, OAuthCIMDFetcher: newCIMDFetcher(newCIMD()), AuthRepo: repo, AccountRoles: fakeAccountRoles{role: account.RoleAdmin}})
	id := signedInIdentity(repo, "github")
	req := httptest.NewRequest(http.MethodGet, "/v0/oauth/authorize?"+authorizeQuery(nil), nil)
	req = req.WithContext(context.WithValue(req.Context(), ctxKeyIdentity, id)) // identity, but no cookie
	rr := httptest.NewRecorder()
	srv.handleOAuthAuthorize(rr, req)
	if rr.Code != http.StatusInternalServerError || !strings.Contains(rr.Body.String(), "internal_error") {
		t.Fatalf("status = %d, want 500 internal_error; body=%s", rr.Code, rr.Body.String())
	}
	if strings.Contains(rr.Body.String(), `name="csrf_token"`) {
		t.Fatal("consent page rendered with no session cookie to key the token")
	}
}
