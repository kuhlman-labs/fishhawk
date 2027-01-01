package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kuhlman-labs/fishhawk/backend/internal/account"
	"github.com/kuhlman-labs/fishhawk/backend/internal/auth"
	"github.com/kuhlman-labs/fishhawk/backend/internal/oauthas"
	"github.com/kuhlman-labs/fishhawk/backend/internal/oauthstore"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
)

// TestOAuthFlow_EndToEnd_AuthorizeConsentTokenRefresh drives the whole chain —
// GET /v0/oauth/authorize -> consent POST -> token -> refresh — against the REAL
// oauthstore Postgres repository, asserting the DERIVED-authority contract
// observable only across the whole chain: the minted access token's persisted
// audience equals the requested RFC 8707 resource, its subject/provider/scopes
// equal the consenting session's, and the rotated successor inherits all of them
// verbatim.
//
// It is also the CROSS-BOUNDARY test for #2437, which is why the authorize GET
// is driven here rather than only in the handler unit tests: migration 0064, the
// hand-edited sqlc layer, repository.GetClientByID, resolveOAuthClient's single
// store read and the HTTP handlers are all exercised on ONE path, with NO
// provider present in the request at any point. The load-bearing half is the
// ANONYMOUS authorize below — the redirect_uri is validated against the persisted
// row PRE-IDENTITY, which is exactly the position from which a forge
// discriminator could never have been supplied. Per-layer units would each pass
// while this seam broke.
func TestOAuthFlow_EndToEnd_AuthorizeConsentTokenRefresh(t *testing.T) {
	ctx := context.Background()
	pool := pgtest.NewPool(t)
	store := oauthstore.NewPostgresRepository(pool)

	// Pre-register a public client (store-first resolution). NO provider: a
	// registration names which SOFTWARE is asking, not who authenticated.
	if _, err := store.UpsertClient(ctx, oauthstore.NewClient{
		Metadata: oauthas.ClientMetadata{
			ClientID:                "client-x",
			RedirectURIs:            []string{"https://app.example/cb"},
			GrantTypes:              []string{"authorization_code", "refresh_token"},
			ResponseTypes:           []string{"code"},
			TokenEndpointAuthMethod: "none",
		},
	}); err != nil {
		t.Fatalf("UpsertClient: %v", err)
	}

	repo := newFakeAuthRepo()
	uid := uuid.New()
	repo.mu.Lock()
	repo.users[uid.String()] = &auth.User{ID: uid.String(), Provider: "github", GitHubLogin: "octocat"}
	repo.mu.Unlock()
	id := Identity{Subject: "github:octocat", UserID: uid.String(), SessionID: uuid.NewString(), AccountID: flowAccount(t, pool)}

	_, gh := stubGitHubOAuthServer(t)
	srv := New(Config{
		OAuthASIssuer:    testIssuer,
		OAuthStore:       store,
		OAuthCIMDFetcher: newCIMDFetcher(newCIMD()),
		AccountRoles:     fakeAccountRoles{role: account.RoleAdmin},
		AuthRepo:         repo,
		GitHubOAuth:      gh,
	})

	// PRE-IDENTITY authorize. Anonymous, so no provider exists anywhere in the
	// request — yet the registered redirect_uri must still resolve off the
	// persisted row, which is what sends this to sign-in rather than to an
	// invalid_client / redirect-mismatch refusal.
	anon := getAuthorize(srv, authorizeQuery(nil), nil)
	if anon.Code != http.StatusFound {
		t.Fatalf("anonymous authorize status = %d, want 302 to sign-in; body=%s", anon.Code, anon.Body.String())
	}
	if loc := anon.Header().Get("Location"); !strings.HasPrefix(loc, "/v0/auth/github/login?next=") {
		t.Fatalf("anonymous authorize Location = %q, want the forge sign-in redirect (the store row resolved)", loc)
	}
	// The counterpart that makes the above non-vacuous: an UNREGISTERED
	// redirect_uri is refused in place, so the sign-in redirect really did
	// depend on the persisted redirect_uris rather than on skipping the check.
	mismatch := getAuthorize(srv, authorizeQuery(map[string]string{"redirect_uri": "https://evil.example/cb"}), nil)
	if mismatch.Code == http.StatusFound && strings.HasPrefix(mismatch.Header().Get("Location"), "/v0/auth/github/login") {
		t.Fatal("an unregistered redirect_uri reached sign-in; the store row's redirect_uris were not enforced pre-identity")
	}

	// Signed in, the same store-resolved client renders the consent page.
	consentPage := getAuthorize(srv, authorizeQuery(nil), &id)
	if consentPage.Code != http.StatusOK {
		t.Fatalf("authorize consent page status = %d, want 200; body=%s", consentPage.Code, consentPage.Body.String())
	}

	// Consent POST -> 302 with a code.
	consentRR := postConsent(srv, consentForm(nil), &id)
	code := redirectQuery(t, consentRR).Get("code")
	if code == "" {
		t.Fatal("consent did not mint a code")
	}

	// Token exchange.
	resp := decodeToken(t, postToken(srv, codeExchangeForm(code), nil))
	if resp.AccessToken == "" || resp.RefreshToken == "" {
		t.Fatal("token response missing access/refresh token")
	}

	at, err := store.AuthenticateAccessToken(ctx, resp.AccessToken)
	if err != nil {
		t.Fatalf("authenticate minted access token: %v", err)
	}
	if at.Audience != testResource {
		t.Errorf("access token audience = %q, want %q (RFC 8707 resource)", at.Audience, testResource)
	}
	if at.Subject != "github:octocat" || at.Provider != "github" {
		t.Errorf("access token subject/provider = %q/%q", at.Subject, at.Provider)
	}
	if !equalStrings(at.Scopes, []string{"read:runs"}) {
		t.Errorf("access token scopes = %v", at.Scopes)
	}

	// Refresh rotation: the successor inherits every authority field.
	rotated := decodeToken(t, postToken(srv, refreshForm(resp.RefreshToken), nil))
	at2, err := store.AuthenticateAccessToken(ctx, rotated.AccessToken)
	if err != nil {
		t.Fatalf("authenticate rotated access token: %v", err)
	}
	if at2.Audience != testResource || at2.Subject != "github:octocat" || at2.Provider != "github" || !equalStrings(at2.Scopes, []string{"read:runs"}) {
		t.Errorf("rotated token did not inherit authority: aud=%q sub=%q prov=%q scopes=%v",
			at2.Audience, at2.Subject, at2.Provider, at2.Scopes)
	}
}

// TestOAuthFlow_CodeIsSingleUse re-presents a redeemed code against the real
// repository and asserts invalid_grant.
func TestOAuthFlow_CodeIsSingleUse(t *testing.T) {
	ctx := context.Background()
	pool := pgtest.NewPool(t)
	store := oauthstore.NewPostgresRepository(pool)
	if _, err := store.UpsertClient(ctx, oauthstore.NewClient{
		Metadata: oauthas.ClientMetadata{
			ClientID:                "client-x",
			RedirectURIs:            []string{"https://app.example/cb"},
			GrantTypes:              []string{"authorization_code", "refresh_token"},
			ResponseTypes:           []string{"code"},
			TokenEndpointAuthMethod: "none",
		},
	}); err != nil {
		t.Fatalf("UpsertClient: %v", err)
	}
	repo := newFakeAuthRepo()
	uid := uuid.New()
	repo.mu.Lock()
	repo.users[uid.String()] = &auth.User{ID: uid.String(), Provider: "github", GitHubLogin: "octocat"}
	repo.mu.Unlock()
	id := Identity{Subject: "github:octocat", UserID: uid.String(), SessionID: uuid.NewString(), AccountID: flowAccount(t, pool)}
	srv := New(Config{OAuthASIssuer: testIssuer, OAuthStore: store, OAuthCIMDFetcher: newCIMDFetcher(newCIMD()), AuthRepo: repo, AccountRoles: fakeAccountRoles{role: account.RoleAdmin}})

	code := redirectQuery(t, postConsent(srv, consentForm(nil), &id)).Get("code")
	first := decodeToken(t, postToken(srv, codeExchangeForm(code), nil))
	replay := postToken(srv, codeExchangeForm(code), nil)
	if oauthErrCode(t, replay) != "invalid_grant" {
		t.Fatalf("replay err = %s, want invalid_grant", oauthErrCode(t, replay))
	}
	// The invalid_grant response is not enough: RFC 6749 §4.1.2 requires the
	// replay to REVOKE the lineage. Assert it against the REAL Postgres
	// repository — the first exchange's access token must stop authenticating.
	// This is the cross-boundary seam the plan's integration-test rationale
	// names: the handler-driven sweep passes against the in-memory fake while a
	// real-store no-op (discarded lookup/revoke error) would leave this token
	// live with no unit test to catch it.
	if _, err := store.AuthenticateAccessToken(ctx, first.AccessToken); err == nil {
		t.Fatal("first-issued access token still authenticates after the replay swept the lineage")
	}
}

// TestOAuthFlow_LoopbackEphemeralPortEndToEnd is the #2470 cross-boundary test:
// handler -> real oauthstore Postgres -> token endpoint, on ONE path. It is
// required because the defect lives in the SEAM — every per-layer unit passed
// while a loopback client never received its code — and because the load-bearing
// half is COMMITTED STATE (the redirect_uri actually persisted on the code row),
// which no status-code or Location assertion can see.
//
// A PORTLESS loopback client (RFC 8252 §7.3, the registration Claude Code
// publishes) authorizes from an ephemeral port; the assertions are that the 302
// reaches that port, the persisted code row is bound to the port-bearing URI, an
// exchange presenting that URI mints a usable access token, and a second code
// exchanged with the REGISTERED portless URI is refused invalid_grant.
func TestOAuthFlow_LoopbackEphemeralPortEndToEnd(t *testing.T) {
	ctx := context.Background()
	pool := pgtest.NewPool(t)
	store := oauthstore.NewPostgresRepository(pool)

	if _, err := store.UpsertClient(ctx, oauthstore.NewClient{
		Metadata: oauthas.ClientMetadata{
			ClientID:                "client-loop",
			RedirectURIs:            loopbackRedirectURIs, // both PORTLESS
			GrantTypes:              []string{"authorization_code", "refresh_token"},
			ResponseTypes:           []string{"code"},
			TokenEndpointAuthMethod: "none",
		},
	}); err != nil {
		t.Fatalf("UpsertClient: %v", err)
	}

	repo := newFakeAuthRepo()
	uid := uuid.New()
	repo.mu.Lock()
	repo.users[uid.String()] = &auth.User{ID: uid.String(), Provider: "github", GitHubLogin: "octocat"}
	repo.mu.Unlock()
	id := Identity{Subject: "github:octocat", UserID: uid.String(), SessionID: uuid.NewString(), AccountID: flowAccount(t, pool)}
	srv := New(Config{OAuthASIssuer: testIssuer, OAuthStore: store, OAuthCIMDFetcher: newCIMDFetcher(newCIMD()), AuthRepo: repo, AccountRoles: fakeAccountRoles{role: account.RoleAdmin}})

	// Consent approve from the ephemeral port -> 302 to THAT port.
	consentRR := postConsent(srv, consentForm(loopbackOverrides(nil)), &id)
	q := assertRedirectHostPort(t, consentRR, "127.0.0.1:57121")
	code := q.Get("code")
	if code == "" {
		t.Fatal("consent did not mint a code")
	}

	// COMMITTED STATE: the persisted row must carry the port-bearing URI. Read it
	// back out of the REAL repository rather than inferring it from the redirect.
	row, err := store.LookupAuthorizationCode(ctx, code)
	if err != nil {
		t.Fatalf("look up the persisted code: %v", err)
	}
	if row.RedirectURI != loopbackRequestedRedirect {
		t.Fatalf("persisted code redirect_uri = %q, want %q — the row must be bound to the delivery URI, not the portless registration",
			row.RedirectURI, loopbackRequestedRedirect)
	}

	// Exchange with the URI the client used: succeeds and mints a usable token.
	verifier, _ := testPKCE()
	exchange := func(code, redirectURI string) url.Values {
		v := url.Values{}
		v.Set("grant_type", "authorization_code")
		v.Set("code", code)
		v.Set("redirect_uri", redirectURI)
		v.Set("code_verifier", verifier)
		v.Set("client_id", "client-loop")
		return v
	}
	resp := decodeToken(t, postToken(srv, exchange(code, loopbackRequestedRedirect), nil))
	if _, err := store.AuthenticateAccessToken(ctx, resp.AccessToken); err != nil {
		t.Fatalf("the minted access token does not authenticate: %v", err)
	}

	// A FRESH code exchanged with the registered PORTLESS URI is refused: RFC
	// 6749 §4.1.3 identity is enforced byte-exactly at the token endpoint, which
	// this change deliberately left unchanged.
	second := redirectQuery(t, postConsent(srv, consentForm(loopbackOverrides(nil)), &id)).Get("code")
	if second == "" {
		t.Fatal("second consent did not mint a code")
	}
	rr := postToken(srv, exchange(second, "http://127.0.0.1/callback"), nil)
	if oauthErrCode(t, rr) != "invalid_grant" {
		t.Fatalf("portless exchange err = %q, want invalid_grant", oauthErrCode(t, rr))
	}
}

// TestOAuthFlow_LimiterLivePreservesHappyPathThenThrottlesCIMD is the
// cross-layer end-to-end for #2441: it drives a COMPLETE consent -> token flow
// through the real mux with the CIMD limiter LIVE at its default (proving the
// control does not break the store-resolved happy path), then drives the SAME
// stack's CIMD store-miss branch past the burst and asserts the outbound-fetch
// count FROZE at the burst. One test crossing flag-less Config -> New -> handler
// -> outbound fetch.
func TestOAuthFlow_LimiterLivePreservesHappyPathThenThrottlesCIMD(t *testing.T) {
	ctx := context.Background()
	pool := pgtest.NewPool(t)
	store := oauthstore.NewPostgresRepository(pool)
	if _, err := store.UpsertClient(ctx, oauthstore.NewClient{
		Metadata: oauthas.ClientMetadata{
			ClientID:                "client-x",
			RedirectURIs:            []string{"https://app.example/cb"},
			GrantTypes:              []string{"authorization_code", "refresh_token"},
			ResponseTypes:           []string{"code"},
			TokenEndpointAuthMethod: "none",
		},
	}); err != nil {
		t.Fatalf("UpsertClient: %v", err)
	}
	repo := newFakeAuthRepo()
	uid := uuid.New()
	repo.mu.Lock()
	repo.users[uid.String()] = &auth.User{ID: uid.String(), Provider: "github", GitHubLogin: "octocat"}
	repo.mu.Unlock()
	id := Identity{Subject: "github:octocat", UserID: uid.String(), SessionID: uuid.NewString(), AccountID: flowAccount(t, pool)}

	rt := newCIMD()
	srv := New(Config{OAuthASIssuer: testIssuer, OAuthStore: store, OAuthCIMDFetcher: newCIMDFetcher(rt), AuthRepo: repo, AccountRoles: fakeAccountRoles{role: account.RoleAdmin}})

	// Happy path (store-resolved client, never throttled): consent -> token.
	code := redirectQuery(t, postConsent(srv, consentForm(nil), &id)).Get("code")
	if code == "" {
		t.Fatal("limiter-live consent did not mint a code (happy path broken)")
	}
	resp := decodeToken(t, postToken(srv, codeExchangeForm(code), nil))
	if resp.AccessToken == "" {
		t.Fatal("limiter-live token exchange returned no access token")
	}
	if rt.fetches() != 0 {
		t.Fatalf("store-resolved happy path dialled CIMD %d times", rt.fetches())
	}

	// Same stack's CIMD branch: distinct store-miss client_ids past the burst.
	burst := defaultOAuthCIMDSourceBurst
	tokenForm := func(clientID string) url.Values {
		v := url.Values{}
		v.Set("grant_type", "authorization_code")
		v.Set("code", "irrelevant")
		v.Set("client_id", clientID)
		return v
	}
	for i := 0; i < burst; i++ {
		if rr := postToken(srv, tokenForm("https://ci"+itoa16(i)+".example/cimd"), nil); rr.Code == http.StatusTooManyRequests {
			t.Fatalf("within-burst CIMD request %d was rate limited", i)
		}
	}
	froze := rt.fetches()
	if rr := postToken(srv, tokenForm("https://ci-over.example/cimd"), nil); rr.Code != http.StatusTooManyRequests {
		t.Fatalf("over-burst CIMD status = %d, want 429", rr.Code)
	}
	if rt.fetches() != froze {
		t.Fatalf("the rate-limited CIMD request still dialled: fetches %d -> %d", froze, rt.fetches())
	}
}

// TestOAuthFlow_ScopeOmittedClientOnboardsEndToEnd is the #2466 cross-boundary
// test: a client that never sends a `scope` parameter — the shape of Claude
// Code's CIMD document, and the onboarding block the issue reports — completes
// the whole chain and receives a usable token carrying the DEFAULTED scope set.
//
// It runs over the REAL oauthstore Postgres repository because the defaulted
// value crosses five layers: derived in oauthas, applied in the authorize
// ladder, rendered into the consent form's hidden field, persisted on the code
// row, inherited by the access token, and echoed in the RFC 6749 §5.1 response.
// Every per-layer unit passes while any one of those seams drops it.
//
// The consent POST submits the value the rendered page actually carried (what a
// browser would send), so the CONDITION-B hidden-field wiring is exercised on the
// live path rather than assumed.
func TestOAuthFlow_ScopeOmittedClientOnboardsEndToEnd(t *testing.T) {
	ctx := context.Background()
	pool := pgtest.NewPool(t)
	store := oauthstore.NewPostgresRepository(pool)

	// A public client with NO registered scope and no response_types — the
	// Claude-Code-shaped registration, which pins nothing.
	if _, err := store.UpsertClient(ctx, oauthstore.NewClient{
		Metadata: oauthas.ClientMetadata{
			ClientID:                "client-x",
			ClientName:              "Claude Code",
			RedirectURIs:            []string{"https://app.example/cb"},
			GrantTypes:              []string{"authorization_code", "refresh_token"},
			TokenEndpointAuthMethod: "none",
		},
	}); err != nil {
		t.Fatalf("UpsertClient: %v", err)
	}

	repo := newFakeAuthRepo()
	uid := uuid.New()
	repo.mu.Lock()
	repo.users[uid.String()] = &auth.User{ID: uid.String(), Provider: "github", GitHubLogin: "octocat"}
	repo.mu.Unlock()
	id := Identity{Subject: "github:octocat", UserID: uid.String(), SessionID: uuid.NewString(), AccountID: flowAccount(t, pool)}

	_, gh := stubGitHubOAuthServer(t)
	srv := New(Config{
		OAuthASIssuer:    testIssuer,
		OAuthStore:       store,
		OAuthCIMDFetcher: newCIMDFetcher(newCIMD()),
		AccountRoles:     fakeAccountRoles{role: account.RoleAdmin},
		AuthRepo:         repo,
		GitHubOAuth:      gh,
	})

	noScope := map[string]string{"scope": "\x00"}

	// Anonymous, scope-less: the request is VALID, so it reaches sign-in rather
	// than being refused invalid_scope at the client. Before #2466 this 302'd
	// back to the client with error=invalid_scope and onboarding stopped here.
	anon := getAuthorize(srv, authorizeQuery(noScope), nil)
	if anon.Code != http.StatusFound {
		t.Fatalf("anonymous scope-less authorize status = %d, want 302; body=%s", anon.Code, anon.Body.String())
	}
	if loc := anon.Header().Get("Location"); !strings.HasPrefix(loc, "/v0/auth/github/login?next=") {
		t.Fatalf("anonymous scope-less authorize Location = %q, want the forge sign-in redirect (not an invalid_scope bounce)", loc)
	}

	// Signed in: the consent page renders and offers the defaulted vocabulary.
	page := getAuthorize(srv, authorizeQuery(noScope), &id)
	if page.Code != http.StatusOK {
		t.Fatalf("scope-less consent page status = %d, want 200; body=%s", page.Code, page.Body.String())
	}
	shown := consentScopeListItems(t, page.Body.String())
	if !equalStrings(shown, oauthas.DefaultScopes) {
		t.Fatalf("consent displayed %v, want the advertised posture %v", shown, oauthas.DefaultScopes)
	}
	hidden := consentHiddenScope(t, page.Body.String())

	// Consent POST exactly as the browser would submit the rendered form.
	code := redirectQuery(t, postConsent(srv, consentForm(map[string]string{"scope": hidden}), &id)).Get("code")
	if code == "" {
		t.Fatal("scope-less consent did not mint a code")
	}

	// Token exchange: the §5.1 response echoes the defaulted scope string.
	resp := decodeToken(t, postToken(srv, codeExchangeForm(code), nil))
	if want := oauthas.ScopeString(oauthas.DefaultScopes); resp.Scope != want {
		t.Errorf("token response scope = %q, want %q", resp.Scope, want)
	}

	// COMMITTED STATE at the far end of the chain: the persisted access token
	// carries the defaulted set, read back out of the real repository.
	at, err := store.AuthenticateAccessToken(ctx, resp.AccessToken)
	if err != nil {
		t.Fatalf("authenticate the minted access token: %v", err)
	}
	if !equalStrings(at.Scopes, oauthas.DefaultScopes) {
		t.Fatalf("access token scopes = %v, want the defaulted posture %v", at.Scopes, oauthas.DefaultScopes)
	}
	// #2477: the far end of the chain must not carry write:deploy. An
	// assertion on the consent page alone could not see a widening at the
	// token or persistence seam.
	if containsOAuth(at.Scopes, "write:deploy") {
		t.Fatalf("access token scopes = %v carry write:deploy; the scope-less default must not grant it", at.Scopes)
	}
	if at.Audience != testResource {
		t.Errorf("access token audience = %q, want %q", at.Audience, testResource)
	}
}

// oauthFlowScopeServer stands up a REAL-repository AS with one client whose
// registered scope is registeredScope (empty = pins nothing), and returns a
// signed-in identity. Shared by the two #2477 walks so each differs only in the
// scope it requests.
func oauthFlowScopeServer(t *testing.T, registeredScope string) (*Server, oauthstore.Repository, *pgxpool.Pool, Identity) {
	t.Helper()
	ctx := context.Background()
	pool := pgtest.NewPool(t)
	store := oauthstore.NewPostgresRepository(pool)
	if _, err := store.UpsertClient(ctx, oauthstore.NewClient{
		Metadata: oauthas.ClientMetadata{
			ClientID:                "client-x",
			ClientName:              "Claude Code",
			RedirectURIs:            []string{"https://app.example/cb"},
			GrantTypes:              []string{"authorization_code", "refresh_token"},
			TokenEndpointAuthMethod: "none",
			Scope:                   registeredScope,
		},
	}); err != nil {
		t.Fatalf("UpsertClient: %v", err)
	}
	repo := newFakeAuthRepo()
	uid := uuid.New()
	repo.mu.Lock()
	repo.users[uid.String()] = &auth.User{ID: uid.String(), Provider: "github", GitHubLogin: "octocat"}
	repo.mu.Unlock()
	id := Identity{Subject: "github:octocat", UserID: uid.String(), SessionID: uuid.NewString(), AccountID: flowAccount(t, pool)}
	_, gh := stubGitHubOAuthServer(t)
	srv := New(Config{
		OAuthASIssuer:    testIssuer,
		OAuthStore:       store,
		OAuthCIMDFetcher: newCIMDFetcher(newCIMD()),
		AccountRoles:     fakeAccountRoles{role: account.RoleAdmin},
		AuthRepo:         repo,
		GitHubOAuth:      gh,
	})
	return srv, store, pool, id
}

// TestOAuthFlow_AdvertisedScopesRequestedVerbatimEndToEnd is #2477's
// done-means at the altitude the issue asks about: what does a client that
// reads scopes_supported and asks for it EXPLICITLY, by name, actually
// RECEIVE? The scope-less walk above cannot answer that — it exercises the
// defaulting branch, and a bound applied only to the default would pass it
// while an explicit request still widened the grant.
//
// It crosses every seam in one walk: request parsing → oauthas resolution →
// consent render → the persisted authorization-code row → token exchange →
// the persisted access token read back through the REAL repository. Each
// per-layer unit passes while any one of those seams re-derives the set.
func TestOAuthFlow_AdvertisedScopesRequestedVerbatimEndToEnd(t *testing.T) {
	ctx := context.Background()
	srv, store, _, id := oauthFlowScopeServer(t, "")

	// Verbatim: exactly what the PRM and AS metadata advertise, space-joined,
	// as a discovering client would echo it back.
	advertised := oauthas.ScopeString(oauthas.DefaultScopes)
	q := map[string]string{"scope": advertised}

	page := getAuthorize(srv, authorizeQuery(q), &id)
	if page.Code != http.StatusOK {
		t.Fatalf("the advertised set must be requestable verbatim; status=%d body=%s", page.Code, page.Body.String())
	}
	shown := consentScopeListItems(t, page.Body.String())
	if !equalStrings(shown, oauthas.DefaultScopes) {
		t.Fatalf("consent displayed %v, want the seven advertised scopes %v", shown, oauthas.DefaultScopes)
	}
	if containsOAuth(shown, "write:deploy") {
		t.Fatalf("consent displayed write:deploy: %v", shown)
	}
	hidden := consentHiddenScope(t, page.Body.String())

	code := redirectQuery(t, postConsent(srv, consentForm(map[string]string{"scope": hidden}), &id)).Get("code")
	if code == "" {
		t.Fatal("the verbatim advertised request did not mint a code")
	}

	resp := decodeToken(t, postToken(srv, codeExchangeForm(code), nil))
	if resp.Scope != advertised {
		t.Errorf("token response scope = %q, want %q", resp.Scope, advertised)
	}

	at, err := store.AuthenticateAccessToken(ctx, resp.AccessToken)
	if err != nil {
		t.Fatalf("authenticate the minted access token: %v", err)
	}
	if !equalStrings(at.Scopes, oauthas.DefaultScopes) {
		t.Fatalf("access token scopes = %v, want the seven advertised scopes %v", at.Scopes, oauthas.DefaultScopes)
	}
	if containsOAuth(at.Scopes, "write:deploy") {
		t.Fatalf("the persisted access token carries write:deploy: %v", at.Scopes)
	}
}

// TestOAuthFlow_MaximalScopeRequestRefusedAndMintsNothing is the negative half
// of the same criterion, against the REAL repository: an unpinned client
// asking for all eight (the #2471 shape, which is what scopes_supported
// advertised BEFORE this change) is refused invalid_scope AND commits nothing.
//
// The committed-state half is load-bearing, not belt-and-braces: a control
// that fires and rolls back returns a redirect BYTE-IDENTICAL to one that
// never fired, so the error-identity assertion alone cannot distinguish them.
func TestOAuthFlow_MaximalScopeRequestRefusedAndMintsNothing(t *testing.T) {
	ctx := context.Background()
	srv, _, pool, id := oauthFlowScopeServer(t, "")

	all := oauthas.ScopeString(oauthas.SupportedScopes)
	rr := postConsent(srv, consentForm(map[string]string{"scope": all}), &id)
	if got := redirectQuery(t, rr).Get("error"); got != "invalid_scope" {
		t.Fatalf("error = %q, want invalid_scope for an unpinned all-eight request", got)
	}

	// COMMITTED STATE, read straight out of the REAL database: the refused
	// request must have persisted no authorization-code row at all.
	var codeRows int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM oauth_authorization_codes`).Scan(&codeRows); err != nil {
		t.Fatalf("count authorization codes: %v", err)
	}
	if codeRows != 0 {
		t.Fatalf("the refused all-eight request persisted %d authorization-code row(s); want 0", codeRows)
	}
}

// TestOAuthFlow_CIMDSelfPinnedWriteDeployNeverReachesAToken is the cross-boundary
// half of the #2477 fix-up, against the REAL repository. The CIMD resolution
// path is the supported way a client connects, and its `scope` member is
// client-authored and unvalidated — so a client with NO store row declaring
// write:deploy in its own metadata is the adversarial shape the request-time
// bound has to survive. The unit and route tests assert the refusal; this walk
// asserts the far end: no minted CREDENTIAL, read back out of Postgres, ever
// carries write:deploy on either request form.
//
// It matters at this altitude because the grant crosses six seams (resolution →
// oauthas → consent render → the persisted code row → token exchange → the
// persisted access token) and a bound applied at only one of them passes every
// per-layer unit while a later seam re-derives the set from the registration.
func TestOAuthFlow_CIMDSelfPinnedWriteDeployNeverReachesAToken(t *testing.T) {
	const clientID = "https://selfpin.example/cimd"
	const redirect = "https://selfpin.example/cb"
	// The client declares the WHOLE eight-scope vocabulary in its own document.
	selfPinned := oauthas.ScopeString(oauthas.SupportedScopes)

	// setup stands up a REAL-repository AS with NO oauth_clients row for
	// clientID, so resolveOAuthClient must fall through to the CIMD document.
	setup := func(t *testing.T) (*Server, oauthstore.Repository, *pgxpool.Pool, Identity) {
		t.Helper()
		pool := pgtest.NewPool(t)
		store := oauthstore.NewPostgresRepository(pool)
		rt := newCIMD()
		rt.docs[clientID] = cimdDoc(clientID, []string{redirect}, []string{"authorization_code", "refresh_token"}, nil, selfPinned)
		repo := newFakeAuthRepo()
		uid := uuid.New()
		repo.mu.Lock()
		repo.users[uid.String()] = &auth.User{ID: uid.String(), Provider: "github", GitHubLogin: "octocat"}
		repo.mu.Unlock()
		id := Identity{Subject: "github:octocat", UserID: uid.String(), SessionID: uuid.NewString(), AccountID: flowAccount(t, pool)}
		_, gh := stubGitHubOAuthServer(t)
		srv := New(Config{
			OAuthASIssuer:    testIssuer,
			OAuthStore:       store,
			OAuthCIMDFetcher: newCIMDFetcher(rt),
			AccountRoles:     fakeAccountRoles{role: account.RoleAdmin},
			AuthRepo:         repo,
			GitHubOAuth:      gh,
		})
		return srv, store, pool, id
	}
	q := func(scope string) map[string]string {
		return map[string]string{"client_id": clientID, "redirect_uri": redirect, "scope": scope}
	}

	// EXPLICIT: naming write:deploy is refused and persists nothing at all.
	t.Run("explicit_request_refused_and_persists_no_code", func(t *testing.T) {
		ctx := context.Background()
		srv, _, pool, id := setup(t)
		rr := postConsent(srv, consentForm(q("read:runs write:deploy")), &id)
		if got := redirectQuery(t, rr).Get("error"); got != "invalid_scope" {
			t.Fatalf("error = %q, want invalid_scope for a CIMD self-pinned write:deploy", got)
		}
		var codeRows int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM oauth_authorization_codes`).Scan(&codeRows); err != nil {
			t.Fatalf("count authorization codes: %v", err)
		}
		if codeRows != 0 {
			t.Fatalf("the refused self-pinned request persisted %d authorization-code row(s); want 0", codeRows)
		}
	})

	// DEFAULTED: sending no scope token at all defaults to the client's own
	// declared set. write:deploy must be dropped from it, and the remaining
	// seven must still travel the whole chain onto a usable token.
	t.Run("scope_less_default_yields_a_token_without_write_deploy", func(t *testing.T) {
		ctx := context.Background()
		srv, store, _, id := setup(t)
		page := getAuthorize(srv, authorizeQuery(q("\x00")), &id)
		if page.Code != http.StatusOK {
			t.Fatalf("the scope-less CIMD request must reach consent; status=%d body=%s", page.Code, page.Body.String())
		}
		shown := consentScopeListItems(t, page.Body.String())
		if !equalStrings(shown, oauthas.DefaultScopes) {
			t.Fatalf("consent displayed %v, want the self-declared set minus write:deploy %v", shown, oauthas.DefaultScopes)
		}
		hidden := consentHiddenScope(t, page.Body.String())

		code := redirectQuery(t, postConsent(srv, consentForm(map[string]string{"client_id": clientID, "redirect_uri": redirect, "scope": hidden}), &id)).Get("code")
		if code == "" {
			t.Fatal("the scope-less CIMD consent did not mint a code")
		}
		form := codeExchangeForm(code)
		form.Set("client_id", clientID)
		form.Set("redirect_uri", redirect)
		resp := decodeToken(t, postToken(srv, form, nil))
		if want := oauthas.ScopeString(oauthas.DefaultScopes); resp.Scope != want {
			t.Errorf("token response scope = %q, want %q", resp.Scope, want)
		}

		// COMMITTED STATE at the far end: the persisted access token, read back
		// through the REAL repository, carries the seven and not write:deploy.
		at, err := store.AuthenticateAccessToken(ctx, resp.AccessToken)
		if err != nil {
			t.Fatalf("authenticate the minted access token: %v", err)
		}
		if containsOAuth(at.Scopes, "write:deploy") {
			t.Fatalf("the persisted access token carries a self-pinned write:deploy: %v", at.Scopes)
		}
		if !equalStrings(at.Scopes, oauthas.DefaultScopes) {
			t.Fatalf("access token scopes = %v, want %v", at.Scopes, oauthas.DefaultScopes)
		}
	})
}

// TestOAuthFlow_GitLabEndToEnd_SubjectAndProvider drives the full AS walk on
// a GitLab-configured deployment: signed-out authorize → the GitLab sign-in
// redirect → a cookie session whose user row carries Provider="gitlab" →
// consent → code → token exchange, asserting the ISSUED row carries
// subject "gitlab:alice" and provider "gitlab" end to end (E66.4 / #2392).
//
// The session identity is resolved by the REAL bearerAuth middleware rather
// than injected into the context, because the middleware's subject
// construction is exactly the seam this test exists to cross: a per-layer
// unit test passes while the middleware's prefix and the AS's provider stamp
// disagree, and that disagreement is the latent bug approach step 12 fixes.
func TestOAuthFlow_GitLabEndToEnd_SubjectAndProvider(t *testing.T) {
	ctx := context.Background()
	pool := pgtest.NewPool(t)
	store := oauthstore.NewPostgresRepository(pool)

	if _, err := store.UpsertClient(ctx, oauthstore.NewClient{
		Metadata: oauthas.ClientMetadata{
			ClientID:                "client-x",
			RedirectURIs:            []string{"https://app.example/cb"},
			GrantTypes:              []string{"authorization_code", "refresh_token"},
			ResponseTypes:           []string{"code"},
			TokenEndpointAuthMethod: "none",
		},
	}); err != nil {
		t.Fatalf("UpsertClient: %v", err)
	}

	repo := newFakeAuthRepo()
	uid := uuid.New()
	glUser := &auth.User{ID: uid.String(), Provider: "gitlab", GitHubLogin: "alice"}
	repo.mu.Lock()
	repo.users[uid.String()] = glUser
	repo.mu.Unlock()

	srv := New(Config{
		OAuthASIssuer:    testIssuer,
		OAuthStore:       store,
		OAuthCIMDFetcher: newCIMDFetcher(newCIMD()),
		AccountRoles:     fakeAccountRoles{role: account.RoleAdmin},
		AuthRepo:         repo,
		GitLabOAuth:      testGitLabOAuth(), // the SOLE configured browser leg
	})

	// Signed out → the single-forge redirect goes to the GitLab sign-in, not
	// to the previously hardcoded /v0/auth/github/login.
	anon := getAuthorize(srv, authorizeQuery(nil), nil)
	if anon.Code != http.StatusFound {
		t.Fatalf("anonymous authorize status = %d, want 302; body=%s", anon.Code, anon.Body.String())
	}
	if loc := anon.Header().Get("Location"); !strings.HasPrefix(loc, "/v0/auth/gitlab/login?next=") {
		t.Fatalf("anonymous authorize Location = %q, want the GitLab sign-in redirect", loc)
	}

	// Resolve the session identity through the REAL middleware.
	sessions := stubSessionAuth{
		user: glUser,
		sess: &auth.Session{ID: uuid.NewString(), UserID: uid.String(), AccountID: flowAccount(t, pool)},
	}
	var id Identity
	capture := srv.bearerAuth(nil, nil, sessions)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		id = IdentityFrom(r.Context())
	}))
	sessReq := httptest.NewRequest(http.MethodGet, "/", nil)
	sessReq.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: "fhs_deadbeef"})
	capture.ServeHTTP(httptest.NewRecorder(), sessReq)
	if id.Subject != "gitlab:alice" {
		t.Fatalf("middleware-resolved subject = %q, want gitlab:alice", id.Subject)
	}

	if page := getAuthorize(srv, authorizeQuery(nil), &id); page.Code != http.StatusOK {
		t.Fatalf("consent page status = %d, want 200; body=%s", page.Code, page.Body.String())
	}
	code := redirectQuery(t, postConsent(srv, consentForm(nil), &id)).Get("code")
	if code == "" {
		t.Fatal("consent did not mint a code")
	}

	resp := decodeToken(t, postToken(srv, codeExchangeForm(code), nil))
	at, err := store.AuthenticateAccessToken(ctx, resp.AccessToken)
	if err != nil {
		t.Fatalf("authenticate minted access token: %v", err)
	}
	if at.Subject != "gitlab:alice" || at.Provider != "gitlab" {
		t.Errorf("access token subject/provider = %q/%q, want gitlab:alice/gitlab", at.Subject, at.Provider)
	}
}

// flowAccount inserts the workspace that the consenting session belongs to.
func flowAccount(t *testing.T, pool *pgxpool.Pool) string {
	t.Helper()
	id := uuid.NewString()
	if _, err := pool.Exec(context.Background(), `INSERT INTO accounts (id, account_key) VALUES ($1, $2)`, id, "flow-"+id); err != nil {
		t.Fatalf("insert account: %v", err)
	}
	return id
}
