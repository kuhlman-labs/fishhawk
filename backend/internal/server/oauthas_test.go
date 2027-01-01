package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/kuhlman-labs/fishhawk/backend/internal/account"
	"github.com/kuhlman-labs/fishhawk/backend/internal/oauthas"
	"github.com/kuhlman-labs/fishhawk/backend/internal/oauthstore"
)

// ---------------------------------------------------------------------------
// Shared in-memory oauthstore.Repository fake + CIMD round-tripper. Defined
// here (not an edit to a shared harness) and used across the OAuth AS tests.
// ---------------------------------------------------------------------------

// fakeOAuthStore is an in-memory oauthstore.Repository. It models
// verify-before-consume (RedeemAuthorizationCode / RotateRefreshToken call
// verify AFTER classification and BEFORE consuming; a verify error rolls back)
// and refresh-reuse lineage revocation, so the token tests read real state back.
type fakeOAuthStore struct {
	mu      sync.Mutex
	now     func() time.Time
	clients map[string]*oauthstore.Client            // client_id (globally unique, 0064)
	codes   map[string]*oauthstore.AuthorizationCode // plaintext
	access  map[string]*oauthstore.AccessToken       // plaintext
	refresh map[string]*oauthstore.RefreshToken      // plaintext
	getErr  error                                    // when set, GetClientByID returns it

	// authAccessErr, when set, is returned by AuthenticateAccessToken instead
	// of a lookup — used to drive the DB-unavailable seam. authAccessCalls
	// counts entries into AuthenticateAccessToken, so a "never dialed" assertion
	// (the AS-disabled fho_ counterfactual) is real rather than inferred.
	authAccessErr   error
	authAccessCalls int
}

// seedAccessToken registers a live access token under plaintext with the given
// audience/subject/scopes, so a test can present an AS-issued bearer built BY
// CONSTRUCTION — never by driving the control under test.
func (f *fakeOAuthStore) seedAccessToken(plaintext, subject, audience, accountID string, scopes []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.access[plaintext] = &oauthstore.AccessToken{
		ID:        uuid.New(),
		Subject:   subject,
		Audience:  audience,
		AccountID: accountID,
		Scopes:    scopes,
		IssuedAt:  f.now(),
		ExpiresAt: f.now().Add(time.Hour),
		PlainText: plaintext,
	}
}

func newFakeOAuthStore() *fakeOAuthStore {
	return &fakeOAuthStore{
		now:     time.Now,
		clients: map[string]*oauthstore.Client{},
		codes:   map[string]*oauthstore.AuthorizationCode{},
		access:  map[string]*oauthstore.AccessToken{},
		refresh: map[string]*oauthstore.RefreshToken{},
	}
}

func (f *fakeOAuthStore) seedClient(c *oauthstore.Client) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if c.ID == uuid.Nil {
		c.ID = uuid.New()
	}
	f.clients[c.ClientID] = c
}

func (f *fakeOAuthStore) UpsertClient(_ context.Context, in oauthstore.NewClient) (*oauthstore.Client, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := &oauthstore.Client{
		ID:                      uuid.New(),
		ClientID:                in.Metadata.ClientID,
		RedirectURIs:            in.Metadata.RedirectURIs,
		GrantTypes:              in.Metadata.GrantTypes,
		ResponseTypes:           in.Metadata.ResponseTypes,
		TokenEndpointAuthMethod: in.Metadata.TokenEndpointAuthMethod,
		ClientName:              in.Metadata.ClientName,
		ClientURI:               in.Metadata.ClientURI,
		LogoURI:                 in.Metadata.LogoURI,
		Scope:                   in.Metadata.Scope,
		AccountID:               in.AccountID,
	}
	f.clients[c.ClientID] = c
	return c, nil
}

func (f *fakeOAuthStore) GetClientByID(_ context.Context, clientID string) (*oauthstore.Client, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.getErr != nil {
		return nil, f.getErr
	}
	if c, ok := f.clients[clientID]; ok {
		cp := *c
		return &cp, nil
	}
	return nil, oauthstore.ErrNotFound
}

// ListClients mirrors the real store: copies sorted by client_id, an empty map
// yielding an empty (non-nil) slice rather than ErrNotFound — so a future
// server-side consumer cannot be written against a fake laxer than Postgres.
func (f *fakeOAuthStore) ListClients(_ context.Context) ([]*oauthstore.Client, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]*oauthstore.Client, 0, len(f.clients))
	for _, c := range f.clients {
		cp := *c
		out = append(out, &cp)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ClientID < out[j].ClientID })
	return out, nil
}

// DeleteClient mirrors the real store: ErrNotFound on a miss, so a caller can
// never observe a false success on a typo'd client_id.
func (f *fakeOAuthStore) DeleteClient(_ context.Context, clientID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.clients[clientID]; !ok {
		return oauthstore.ErrNotFound
	}
	delete(f.clients, clientID)
	return nil
}

func (f *fakeOAuthStore) CreateAuthorizationCode(_ context.Context, _ pgx.Tx, in oauthstore.NewAuthorizationCode) (*oauthstore.AuthorizationCode, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	pt, err := oauthstore.GeneratePlaintext(oauthstore.CodePrefix)
	if err != nil {
		return nil, err
	}
	code := &oauthstore.AuthorizationCode{
		ID:                  uuid.New(),
		ClientID:            in.ClientID,
		RedirectURI:         in.RedirectURI,
		CodeChallenge:       in.CodeChallenge,
		CodeChallengeMethod: in.CodeChallengeMethod,
		Scopes:              in.Scopes,
		Resource:            in.Resource,
		Subject:             in.Subject,
		Provider:            in.Provider,
		AccountID:           in.AccountID,
		IssuedAt:            f.now(),
		ExpiresAt:           in.ExpiresAt,
		GrantID:             in.GrantID,
		GrantRevision:       in.GrantRevision,
	}
	f.codes[pt] = code
	out := *code
	out.PlainText = pt
	return &out, nil
}

func (f *fakeOAuthStore) LookupAuthorizationCode(_ context.Context, plaintext string) (*oauthstore.AuthorizationCode, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if c, ok := f.codes[plaintext]; ok {
		cp := *c
		return &cp, nil
	}
	return nil, oauthstore.ErrNotFound
}

func (f *fakeOAuthStore) RedeemAuthorizationCode(_ context.Context, plaintext string, verify func(pgx.Tx, *oauthstore.AuthorizationCode) error, redeem oauthstore.RedemptionRequest) (*oauthstore.IssuedGrant, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	code, ok := f.codes[plaintext]
	if !ok {
		return nil, oauthstore.ErrNotFound
	}
	if code.IsConsumed() {
		return nil, oauthstore.ErrCodeConsumed
	}
	if code.IsExpired(f.now()) {
		return nil, oauthstore.ErrExpired
	}
	if verify != nil {
		if err := verify(nil, codeCopy(code)); err != nil {
			return nil, err // unchanged, no consume
		}
	}
	now := f.now()
	code.ConsumedAt = &now
	access := f.mintAccessLocked(code.Subject, code.ClientID, code.Resource, code.Scopes, code.Provider, code.AccountID, code.ID, redeem.AccessTokenExpiry)
	refresh := f.mintRefreshLocked(code.Subject, code.ClientID, code.Resource, code.Scopes, code.Provider, code.AccountID, code.ID, access.ID, redeem.RefreshTokenExpiry)
	return &oauthstore.IssuedGrant{Code: codeCopy(code), Access: access, Refresh: refresh}, nil
}

func (f *fakeOAuthStore) RevokeGrantsForCode(_ context.Context, codeID uuid.UUID) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.revokeLineageLocked(codeID), nil
}

// RevokeGrantsForSubject is the in-memory subject sweep (E66.5 / #2393): every
// live access and refresh token for subject — narrowed to clientID when
// non-empty — is stamped revoked, and the two counts are returned separately.
// The real store refuses an empty subject before any round-trip; the fake
// mirrors that so a server-side caller cannot pass a check here it would fail
// in production.
func (f *fakeOAuthStore) RevokeGrantsForSubject(_ context.Context, subject string, clientID string) (int64, int64, error) {
	if strings.TrimSpace(subject) == "" {
		return 0, 0, oauthstore.ErrSubjectRequired
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	now := f.now()
	var access, refresh int64
	for _, t := range f.refresh {
		if t.Subject == subject && (clientID == "" || t.ClientID == clientID) && t.RevokedAt == nil {
			t.RevokedAt = &now
			refresh++
		}
	}
	for _, t := range f.access {
		if t.Subject == subject && (clientID == "" || t.ClientID == clientID) && t.RevokedAt == nil {
			t.RevokedAt = &now
			access++
		}
	}
	return access, refresh, nil
}

func (f *fakeOAuthStore) AuthenticateAccessToken(_ context.Context, plaintext string) (*oauthstore.AccessToken, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.authAccessCalls++
	if f.authAccessErr != nil {
		return nil, f.authAccessErr
	}
	t, ok := f.access[plaintext]
	if !ok {
		return nil, oauthstore.ErrNotFound
	}
	if t.IsRevoked() {
		return nil, oauthstore.ErrRevoked
	}
	if t.IsExpired(f.now()) {
		return nil, oauthstore.ErrExpired
	}
	cp := *t
	cp.PlainText = ""
	return &cp, nil
}

func (f *fakeOAuthStore) codeByIDLocked(id uuid.UUID) *oauthstore.AuthorizationCode {
	for _, c := range f.codes {
		if c.ID == id {
			return codeCopy(c)
		}
	}
	return nil
}

func (f *fakeOAuthStore) RotateRefreshToken(_ context.Context, plaintext string, verify func(pgx.Tx, *oauthstore.RefreshToken, *oauthstore.AuthorizationCode) error, rotate oauthstore.RotationRequest) (*oauthstore.IssuedGrant, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	t, ok := f.refresh[plaintext]
	if !ok {
		return nil, oauthstore.ErrNotFound
	}
	// Classification order: revoked -> reused -> expired.
	if t.IsRevoked() {
		return nil, oauthstore.ErrRevoked
	}
	if t.IsConsumed() {
		f.revokeLineageLocked(t.AuthorizationCodeID) // committed before return
		return nil, oauthstore.ErrRefreshReused
	}
	if t.IsExpired(f.now()) {
		return nil, oauthstore.ErrExpired
	}
	if verify != nil {
		if err := verify(nil, refreshCopy(t), f.codeByIDLocked(t.AuthorizationCodeID)); err != nil {
			return nil, err // unchanged, no consume
		}
	}
	now := f.now()
	t.ConsumedAt = &now
	access := f.mintAccessLocked(t.Subject, t.ClientID, t.Audience, t.Scopes, t.Provider, t.AccountID, t.AuthorizationCodeID, rotate.AccessTokenExpiry)
	refresh := f.mintRefreshLocked(t.Subject, t.ClientID, t.Audience, t.Scopes, t.Provider, t.AccountID, t.AuthorizationCodeID, access.ID, rotate.RefreshTokenExpiry)
	t.ReplacedByID = &refresh.ID
	return &oauthstore.IssuedGrant{Access: access, Refresh: refresh}, nil
}

func (f *fakeOAuthStore) RevokeAccessToken(_ context.Context, id uuid.UUID) (*oauthstore.AccessToken, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, t := range f.access {
		if t.ID == id {
			if t.RevokedAt == nil {
				now := f.now()
				t.RevokedAt = &now
			}
			cp := *t
			cp.PlainText = ""
			return &cp, nil
		}
	}
	return nil, oauthstore.ErrNotFound
}

func (f *fakeOAuthStore) RevokeRefreshToken(_ context.Context, id uuid.UUID) (*oauthstore.RefreshToken, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, t := range f.refresh {
		if t.ID == id {
			if t.RevokedAt == nil {
				now := f.now()
				t.RevokedAt = &now
			}
			cp := *t
			cp.PlainText = ""
			return &cp, nil
		}
	}
	return nil, oauthstore.ErrNotFound
}

func (f *fakeOAuthStore) mintAccessLocked(subject, clientID, audience string, scopes []string, provider, accountID string, codeID uuid.UUID, exp time.Time) *oauthstore.AccessToken {
	pt, _ := oauthstore.GeneratePlaintext(oauthstore.AccessTokenPrefix)
	t := &oauthstore.AccessToken{
		ID:                  uuid.New(),
		Subject:             subject,
		ClientID:            clientID,
		Audience:            audience,
		Scopes:              scopes,
		Provider:            provider,
		AccountID:           accountID,
		AuthorizationCodeID: codeID,
		IssuedAt:            f.now(),
		ExpiresAt:           exp,
		PlainText:           pt,
	}
	f.access[pt] = t
	out := *t
	return &out
}

func (f *fakeOAuthStore) mintRefreshLocked(subject, clientID, audience string, scopes []string, provider, accountID string, codeID, accessID uuid.UUID, exp time.Time) *oauthstore.RefreshToken {
	pt, _ := oauthstore.GeneratePlaintext(oauthstore.RefreshTokenPrefix)
	t := &oauthstore.RefreshToken{
		ID:                  uuid.New(),
		Subject:             subject,
		ClientID:            clientID,
		Audience:            audience,
		Scopes:              scopes,
		Provider:            provider,
		AccountID:           accountID,
		AuthorizationCodeID: codeID,
		AccessTokenID:       accessID,
		IssuedAt:            f.now(),
		ExpiresAt:           exp,
		PlainText:           pt,
	}
	f.refresh[pt] = t
	out := *t
	return &out
}

func (f *fakeOAuthStore) revokeLineageLocked(codeID uuid.UUID) int64 {
	var n int64
	now := f.now()
	for _, t := range f.access {
		if t.AuthorizationCodeID == codeID && t.RevokedAt == nil {
			t.RevokedAt = &now
			n++
		}
	}
	for _, t := range f.refresh {
		if t.AuthorizationCodeID == codeID && t.RevokedAt == nil {
			t.RevokedAt = &now
			n++
		}
	}
	return n
}

func codeCopy(c *oauthstore.AuthorizationCode) *oauthstore.AuthorizationCode {
	cp := *c
	cp.PlainText = ""
	return &cp
}

func refreshCopy(t *oauthstore.RefreshToken) *oauthstore.RefreshToken {
	cp := *t
	cp.PlainText = ""
	return &cp
}

// cimdRoundTripper is a fetch-counting http.RoundTripper serving canned CIMD
// documents. It lets the never-dialed assertions be real (fetches()==0).
type cimdRoundTripper struct {
	mu    sync.Mutex
	count int
	docs  map[string]string // client_id URL -> JSON body
}

func newCIMD() *cimdRoundTripper { return &cimdRoundTripper{docs: map[string]string{}} }

func (rt *cimdRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	rt.mu.Lock()
	rt.count++
	body, ok := rt.docs[req.URL.String()]
	rt.mu.Unlock()
	h := http.Header{}
	if !ok {
		return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader("not found")), Header: h}, nil
	}
	h.Set("Content-Type", "application/json")
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: h}, nil
}

func (rt *cimdRoundTripper) fetches() int {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return rt.count
}

func newCIMDFetcher(rt *cimdRoundTripper) *oauthas.Fetcher {
	return &oauthas.Fetcher{HTTPClient: &http.Client{Transport: rt}}
}

// newEnabledOAuthServer builds an AS-enabled Server over the given store and
// fetcher, at issuer https://as.example (resource https://as.example/mcp).
func newEnabledOAuthServer(store oauthstore.Repository, fetcher *oauthas.Fetcher) *Server {
	return New(Config{
		OAuthASIssuer:    "https://as.example",
		OAuthStore:       store,
		OAuthCIMDFetcher: fetcher,
		AccountRoles:     fakeAccountRoles{role: account.RoleAdmin},
	})
}

const testIssuer = "https://as.example"
const testResource = "https://as.example/mcp"

// resolveReq builds a request whose RemoteAddr keys the CIMD limiter. Since
// resolveOAuthClient now derives the limiter source key from the request, the
// resolver tests hand it a request with an explicit RemoteAddr rather than a
// bare context.
func resolveReq(remoteAddr string) *http.Request {
	req := httptest.NewRequest(http.MethodGet, "/v0/oauth/authorize", nil)
	req.RemoteAddr = remoteAddr
	return req
}

// ---------------------------------------------------------------------------
// Metadata + AS-state tests.
// ---------------------------------------------------------------------------

func getMetadata(t *testing.T, srv *Server) (*httptest.ResponseRecorder, oauthASMetadata) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/.well-known/oauth-authorization-server", nil)
	rr := httptest.NewRecorder()
	srv.handleOAuthASMetadata(rr, req)
	var doc oauthASMetadata
	if rr.Code == http.StatusOK {
		if err := json.Unmarshal(rr.Body.Bytes(), &doc); err != nil {
			t.Fatalf("decode metadata: %v", err)
		}
	}
	return rr, doc
}

func TestOAuthASMetadata_AdvertisesCIMDSupported(t *testing.T) {
	srv := newEnabledOAuthServer(newFakeOAuthStore(), newCIMDFetcher(newCIMD()))
	_, doc := getMetadata(t, srv)
	if !doc.ClientIDMetadataDocumentSupported {
		t.Fatal("client_id_metadata_document_supported must be true")
	}
}

func TestOAuthASMetadata_AdvertisesNoneAuthMethod(t *testing.T) {
	srv := newEnabledOAuthServer(newFakeOAuthStore(), newCIMDFetcher(newCIMD()))
	_, doc := getMetadata(t, srv)
	if len(doc.TokenEndpointAuthMethodsSupported) != 1 || doc.TokenEndpointAuthMethodsSupported[0] != "none" {
		t.Fatalf("token_endpoint_auth_methods_supported = %v, want [none]", doc.TokenEndpointAuthMethodsSupported)
	}
}

func TestOAuthASMetadata_CompleteRFC8414FieldSet(t *testing.T) {
	srv := newEnabledOAuthServer(newFakeOAuthStore(), newCIMDFetcher(newCIMD()))
	rr, doc := getMetadata(t, srv)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rr.Code)
	}
	if rr.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", rr.Header().Get("Cache-Control"))
	}
	if doc.Issuer != testIssuer {
		t.Errorf("issuer = %q", doc.Issuer)
	}
	if doc.AuthorizationEndpoint != testIssuer+"/v0/oauth/authorize" {
		t.Errorf("authorization_endpoint = %q", doc.AuthorizationEndpoint)
	}
	if doc.TokenEndpoint != testIssuer+"/v0/oauth/token" {
		t.Errorf("token_endpoint = %q", doc.TokenEndpoint)
	}
	if len(doc.ResponseTypesSupported) != 1 || doc.ResponseTypesSupported[0] != "code" {
		t.Errorf("response_types_supported = %v", doc.ResponseTypesSupported)
	}
	if !equalStrings(doc.GrantTypesSupported, []string{"authorization_code", "refresh_token"}) {
		t.Errorf("grant_types_supported = %v", doc.GrantTypesSupported)
	}
	if !doc.AuthorizationResponseISSParameterSupported {
		t.Error("authorization_response_iss_parameter_supported must be true")
	}
}

// TestOAuthASMetadata_ScopesSupportedMirrorsAdvertisedPosture asserts the AS
// metadata advertises the POSTURE (oauthas.DefaultScopes), not the whole
// mintable vocabulary. #2477 split the two: what a client is invited to request
// is deliberately narrower than what the server can mint.
func TestOAuthASMetadata_ScopesSupportedMirrorsAdvertisedPosture(t *testing.T) {
	srv := newEnabledOAuthServer(newFakeOAuthStore(), newCIMDFetcher(newCIMD()))
	_, doc := getMetadata(t, srv)
	if !equalStrings(doc.ScopesSupported, oauthas.DefaultScopes) {
		t.Fatalf("scopes_supported = %v, want %v (equal by value AND order)", doc.ScopesSupported, oauthas.DefaultScopes)
	}
	if containsOAuth(doc.ScopesSupported, "write:deploy") {
		t.Error("the AS metadata advertises write:deploy; it is reachable only through a registration that pins it")
	}
}

func TestOAuthASMetadata_S256OnlyAndIssParameterSupported(t *testing.T) {
	srv := newEnabledOAuthServer(newFakeOAuthStore(), newCIMDFetcher(newCIMD()))
	_, doc := getMetadata(t, srv)
	if len(doc.CodeChallengeMethodsSupported) != 1 || doc.CodeChallengeMethodsSupported[0] != "S256" {
		t.Fatalf("code_challenge_methods_supported = %v, want [S256]", doc.CodeChallengeMethodsSupported)
	}
	if !doc.AuthorizationResponseISSParameterSupported {
		t.Fatal("authorization_response_iss_parameter_supported must be true")
	}
}

func TestOAuthASMetadata_EndpointsAreIssuerRooted(t *testing.T) {
	srv := newEnabledOAuthServer(newFakeOAuthStore(), newCIMDFetcher(newCIMD()))
	_, doc := getMetadata(t, srv)
	if !strings.HasPrefix(doc.AuthorizationEndpoint, testIssuer) || !strings.HasPrefix(doc.TokenEndpoint, testIssuer) {
		t.Fatalf("endpoints not issuer-rooted: %q, %q", doc.AuthorizationEndpoint, doc.TokenEndpoint)
	}
}

func TestOAuthASState_DisabledWhenNoIssuer(t *testing.T) {
	srv := New(Config{}) // no issuer
	rr, _ := getMetadata(t, srv)
	assertUnconfigured(t, rr)
}

func TestOAuthASState_MisconfiguredIssuerReturns503(t *testing.T) {
	srv := New(Config{OAuthASIssuer: "http://as.example", OAuthStore: newFakeOAuthStore(), OAuthCIMDFetcher: newCIMDFetcher(newCIMD())})
	rr, _ := getMetadata(t, srv)
	assertUnconfigured(t, rr)
}

func TestOAuthASState_MisconfiguredResourceReturns503(t *testing.T) {
	srv := New(Config{OAuthASIssuer: testIssuer, OAuthASResource: "not a uri", OAuthStore: newFakeOAuthStore(), OAuthCIMDFetcher: newCIMDFetcher(newCIMD())})
	rr, _ := getMetadata(t, srv)
	assertUnconfigured(t, rr)
}

func TestOAuthASState_NilStoreIsMisconfigured(t *testing.T) {
	srv := New(Config{OAuthASIssuer: testIssuer, OAuthCIMDFetcher: newCIMDFetcher(newCIMD())})
	rr, _ := getMetadata(t, srv)
	assertUnconfigured(t, rr)
}

func TestOAuthASState_NilCIMDFetcherIsMisconfiguredNotEnabled(t *testing.T) {
	srv := New(Config{OAuthASIssuer: testIssuer, OAuthStore: newFakeOAuthStore()}) // fetcher nil
	// ALL FOUR route patterns must 503, and NONE render a metadata document.
	paths := []struct {
		method, path string
	}{
		{http.MethodGet, "/.well-known/oauth-authorization-server"},
		{http.MethodGet, "/v0/oauth/authorize"},
		{http.MethodPost, "/v0/oauth/authorize"},
		{http.MethodPost, "/v0/oauth/token"},
	}
	for _, p := range paths {
		req := httptest.NewRequest(p.method, p.path, nil)
		rr := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rr, req)
		if rr.Code != http.StatusServiceUnavailable {
			t.Fatalf("%s %s: status = %d, want 503", p.method, p.path, rr.Code)
		}
		if strings.Contains(rr.Body.String(), "client_id_metadata_document_supported") {
			t.Fatalf("%s %s: a fetcher-less server rendered a metadata document", p.method, p.path)
		}
	}
}

func TestNew_OAuthASStateVerdicts(t *testing.T) {
	cases := []struct {
		name string
		cfg  Config
		mode oauthASMode
	}{
		{"disabled", Config{}, oauthASDisabled},
		{"enabled", Config{OAuthASIssuer: testIssuer, OAuthStore: newFakeOAuthStore(), OAuthCIMDFetcher: newCIMDFetcher(newCIMD())}, oauthASEnabled},
		{"bad-issuer", Config{OAuthASIssuer: "ftp://x", OAuthStore: newFakeOAuthStore(), OAuthCIMDFetcher: newCIMDFetcher(newCIMD())}, oauthASMisconfigured},
		{"nil-store", Config{OAuthASIssuer: testIssuer, OAuthCIMDFetcher: newCIMDFetcher(newCIMD())}, oauthASMisconfigured},
		{"nil-fetcher", Config{OAuthASIssuer: testIssuer, OAuthStore: newFakeOAuthStore()}, oauthASMisconfigured},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			srv := New(c.cfg) // must not panic
			if srv.oauthAS.mode != c.mode {
				t.Fatalf("mode = %d, want %d", srv.oauthAS.mode, c.mode)
			}
		})
	}
}

// TestOAuthASState_NotLoopbackWhenRequiredAndPublicBind (#2441 gate #14): the
// gate on + a public bind resolves to the not-loopback verdict.
func TestOAuthASState_NotLoopbackWhenRequiredAndPublicBind(t *testing.T) {
	srv := New(Config{
		Addr: "0.0.0.0:8080", OAuthASRequireLoopback: true,
		OAuthASIssuer: testIssuer, OAuthStore: newFakeOAuthStore(), OAuthCIMDFetcher: newCIMDFetcher(newCIMD()),
	})
	if srv.oauthAS.mode != oauthASNotLoopback {
		t.Fatalf("mode = %d, want oauthASNotLoopback (%d)", srv.oauthAS.mode, oauthASNotLoopback)
	}
	if srv.oauthAS.listenHost != "0.0.0.0" {
		t.Fatalf("listenHost = %q, want 0.0.0.0", srv.oauthAS.listenHost)
	}
}

// TestOAuthASState_LoopbackBindPassesGate: the gate on + a loopback bind still
// resolves ENABLED.
func TestOAuthASState_LoopbackBindPassesGate(t *testing.T) {
	srv := New(Config{
		Addr: "127.0.0.1:8080", OAuthASRequireLoopback: true,
		OAuthASIssuer: testIssuer, OAuthStore: newFakeOAuthStore(), OAuthCIMDFetcher: newCIMDFetcher(newCIMD()),
	})
	if srv.oauthAS.mode != oauthASEnabled {
		t.Fatalf("mode = %d, want oauthASEnabled on a loopback bind under the gate", srv.oauthAS.mode)
	}
}

// TestOAuthASState_DisabledBeatsLoopbackGate (#16): no issuer + gate on + public
// bind yields the DISABLED 503 verdict, pinning the ladder order (disabled is
// decided before the loopback check). Deleting the disabled-first ordering would
// surface not-loopback here instead.
func TestOAuthASState_DisabledBeatsLoopbackGate(t *testing.T) {
	srv := New(Config{Addr: "0.0.0.0:8080", OAuthASRequireLoopback: true}) // no issuer
	if srv.oauthAS.mode != oauthASDisabled {
		t.Fatalf("mode = %d, want oauthASDisabled (disabled must beat the loopback gate)", srv.oauthAS.mode)
	}
	rr, _ := getMetadata(t, srv)
	assertUnconfigured(t, rr)
}

// TestOAuthASState_MisconfiguredBeatsLoopbackGate: a defective issuer + gate on +
// public bind reports the CONFIG defect (503), not the 403 — the loopback check
// runs last on purpose.
func TestOAuthASState_MisconfiguredBeatsLoopbackGate(t *testing.T) {
	srv := New(Config{
		Addr: "0.0.0.0:8080", OAuthASRequireLoopback: true,
		OAuthASIssuer: "http://as.example", OAuthStore: newFakeOAuthStore(), OAuthCIMDFetcher: newCIMDFetcher(newCIMD()),
	})
	if srv.oauthAS.mode != oauthASMisconfigured {
		t.Fatalf("mode = %d, want oauthASMisconfigured (config defect beats the loopback gate)", srv.oauthAS.mode)
	}
}

// TestOAuthASState_LoopbackGateDefaultsOff (#17, DONE-MEANS): a Config that never
// mentions OAuthASRequireLoopback, on a 0.0.0.0 bind, resolves ENABLED and
// serves. This pins the SERVER-side (Config zero-value) default: a resolver that
// treated an unset gate as on would 403 here. The CLI flag default (serve.go's
// --oauth-require-loopback registration) is pinned separately by
// TestResolveOAuthCIMDLimiterFlags in the fishhawkd package.
func TestOAuthASState_LoopbackGateDefaultsOff(t *testing.T) {
	srv := New(Config{
		Addr:          "0.0.0.0:8080", // public bind, gate UNSET
		OAuthASIssuer: testIssuer, OAuthStore: newFakeOAuthStore(), OAuthCIMDFetcher: newCIMDFetcher(newCIMD()),
	})
	if srv.oauthAS.mode != oauthASEnabled {
		t.Fatalf("mode = %d, want oauthASEnabled — the loopback gate must default OFF", srv.oauthAS.mode)
	}
	rr, doc := getMetadata(t, srv)
	if rr.Code != http.StatusOK || !doc.ClientIDMetadataDocumentSupported {
		t.Fatalf("default-off AS must serve metadata on a public bind; status=%d", rr.Code)
	}
}

// TestOAuthASState_LoopbackGateFailsClosedOnUnclassifiableHost pins the two
// fail-closed branches of the loopback gate (#2441): under the gate, a listen
// address that cannot be PARSED (net.SplitHostPort fails) and one whose host
// cannot be CLASSIFIED (the DNS seam errors) both resolve MISCONFIGURED, never
// silently ENABLED. Without the gate on, the same defective Addr must NOT reach
// the classifier — the gate is what makes the listen host load-bearing — so the
// disabled-gate control still resolves enabled. Calls resolveOAuthASState
// directly to inject the DNS seam.
func TestOAuthASState_LoopbackGateFailsClosedOnUnclassifiableHost(t *testing.T) {
	base := func() Config {
		return Config{
			OAuthASIssuer:    testIssuer,
			OAuthStore:       newFakeOAuthStore(),
			OAuthCIMDFetcher: newCIMDFetcher(newCIMD()),
		}
	}
	// A DNS seam that always fails, standing in for a resolver outage while
	// classifying a non-IP listen host.
	failingLookup := func(string) ([]net.IP, error) {
		return nil, errors.New("resolver unreachable")
	}

	t.Run("unparseable listen address under the gate is misconfigured", func(t *testing.T) {
		cfg := base()
		cfg.Addr = "garbage-no-port" // net.SplitHostPort fails: missing port
		cfg.OAuthASRequireLoopback = true
		st := resolveOAuthASState(cfg, net.LookupIP)
		if st.mode != oauthASMisconfigured {
			t.Fatalf("mode = %d, want oauthASMisconfigured (%d) for an unparseable Addr under the gate", st.mode, oauthASMisconfigured)
		}
	})

	t.Run("unresolvable listen host under the gate is misconfigured", func(t *testing.T) {
		cfg := base()
		cfg.Addr = "as.internal.example:8080" // non-IP host → hits the DNS seam
		cfg.OAuthASRequireLoopback = true
		st := resolveOAuthASState(cfg, failingLookup)
		if st.mode != oauthASMisconfigured {
			t.Fatalf("mode = %d, want oauthASMisconfigured (%d) when the DNS seam errors under the gate", st.mode, oauthASMisconfigured)
		}
	})

	t.Run("without the gate a defective Addr never reaches the classifier", func(t *testing.T) {
		cfg := base()
		cfg.Addr = "garbage-no-port" // would fail SplitHostPort IF the gate ran
		// gate OFF, failing lookup that must never be called
		st := resolveOAuthASState(cfg, failingLookup)
		if st.mode != oauthASEnabled {
			t.Fatalf("mode = %d, want oauthASEnabled (%d) — a defective Addr must not matter when the gate is off", st.mode, oauthASEnabled)
		}
	})
}

// TestOAuthASRoutes_LoopbackGateRefusesAllFour (#15): with the gate on and a
// public bind, ALL FOUR OAuth route patterns answer 403 oauth_as_loopback_only
// and none renders a metadata document.
func TestOAuthASRoutes_LoopbackGateRefusesAllFour(t *testing.T) {
	srv := New(Config{
		Addr: "0.0.0.0:8080", OAuthASRequireLoopback: true,
		OAuthASIssuer: testIssuer, OAuthStore: newFakeOAuthStore(), OAuthCIMDFetcher: newCIMDFetcher(newCIMD()),
	})
	paths := []struct{ method, path string }{
		{http.MethodGet, "/.well-known/oauth-authorization-server"},
		{http.MethodGet, "/v0/oauth/authorize"},
		{http.MethodPost, "/v0/oauth/authorize"},
		{http.MethodPost, "/v0/oauth/token"},
	}
	for _, p := range paths {
		req := httptest.NewRequest(p.method, p.path, nil)
		rr := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rr, req)
		if rr.Code != http.StatusForbidden {
			t.Fatalf("%s %s: status = %d, want 403", p.method, p.path, rr.Code)
		}
		if !strings.Contains(rr.Body.String(), "oauth_as_loopback_only") {
			t.Fatalf("%s %s: body = %q, want oauth_as_loopback_only", p.method, p.path, rr.Body.String())
		}
		if strings.Contains(rr.Body.String(), "client_id_metadata_document_supported") {
			t.Fatalf("%s %s: gated route rendered a metadata document", p.method, p.path)
		}
	}
}

// TestResolveOAuthClient_StoreHitIsNeverRateLimited (#9, the PLACEMENT
// counterfactual): burst+10 store-resolved resolutions from ONE source all
// succeed, the counting round-tripper reports ZERO fetches, and the source's
// limiter token count is UNCHANGED (a state read). Moving the Allow call to the
// top of resolveOAuthClient turns this RED.
func TestResolveOAuthClient_StoreHitIsNeverRateLimited(t *testing.T) {
	store := newFakeOAuthStore()
	store.seedClient(storeClient("github", "client-x", []string{"https://app.example/cb"}))
	rt := newCIMD()
	srv := newEnabledOAuthServer(store, newCIMDFetcher(rt))
	const remote = "203.0.113.7:5555"
	key := oauthCIMDSourceKey(resolveReq(remote))
	n := defaultOAuthCIMDSourceBurst + 10
	for i := 0; i < n; i++ {
		if _, err := srv.resolveOAuthClient(resolveReq(remote), "client-x"); err != nil {
			t.Fatalf("store resolution %d must never be rate limited, got %v", i, err)
		}
	}
	if rt.fetches() != 0 {
		t.Fatalf("store hits dialled CIMD %d times", rt.fetches())
	}
	if got := srv.oauthCIMDLimiter.sourceTokens(key); got != float64(defaultOAuthCIMDSourceBurst) {
		t.Fatalf("store-hit path drained the source bucket: tokens = %v, want %d (untouched)", got, defaultOAuthCIMDSourceBurst)
	}
}

func assertUnconfigured(t *testing.T, rr *httptest.ResponseRecorder) {
	t.Helper()
	if rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", rr.Code)
	}
	if !strings.Contains(rr.Body.String(), "oauth_as_unconfigured") {
		t.Fatalf("body = %q, want oauth_as_unconfigured", rr.Body.String())
	}
	if strings.Contains(rr.Body.String(), "client_id_metadata_document_supported") {
		t.Fatal("a non-enabled AS rendered a metadata document")
	}
}

// ---------------------------------------------------------------------------
// Client resolution (FIX 1).
// ---------------------------------------------------------------------------

// storeClient builds a pre-registered client row.
//
// It sets NO provider — a registration names which SOFTWARE is asking
// (client_id is a CIMD document URL), not who authenticated, so oauth_clients
// carries no forge discriminator (0064 / #2437) and oauthstore.Client has no
// such field to set.
//
// The leading `_ string` is the VESTIGIAL provider argument, kept ONLY so the
// 16 call sites in oauthauthorize_test.go / oauthtoken_test.go / csrf_test.go —
// outside this change's declared scope — still compile. It is deliberately
// unnamed so it cannot be read, and deleting it (a one-argument sweep across
// those three files) is pure cleanup with no behavioural component.
func storeClient(_ string, clientID string, redirects []string) *oauthstore.Client {
	return &oauthstore.Client{
		ClientID:                clientID,
		RedirectURIs:            redirects,
		GrantTypes:              []string{"authorization_code", "refresh_token"},
		ResponseTypes:           []string{"code"},
		TokenEndpointAuthMethod: "none",
	}
}

// TestResolveOAuthClient_StoreHitResolvesWithoutCIMD is the store-first
// short-circuit: ONE store read resolves the client and the fetcher is never
// dialled.
//
// The two ambiguity tests that used to sit here — identical-across-providers
// resolves, divergent-across-providers fails closed — are DELETED, not
// weakened. They exercised the #2436 interim workaround, whose whole reason for
// existing was that oauth_clients was keyed UNIQUE (provider, client_id) and so
// could hold two rows for one client_id. Migration 0064 removes that
// possibility from the database, so the state they seeded is unrepresentable
// and their survival would mean the fix did not land. What holds the claim up
// is the schema assertion — oauthstore's
// TestSchema_OAuthClientsKeyedOnClientIDAlone — not a resolver unit test.
func TestResolveOAuthClient_StoreHitResolvesWithoutCIMD(t *testing.T) {
	store := newFakeOAuthStore()
	store.seedClient(storeClient("github", "client-x", []string{"https://app.example/cb"}))
	rt := newCIMD()
	srv := newEnabledOAuthServer(store, newCIMDFetcher(rt))
	c, err := srv.resolveOAuthClient(resolveReq("192.0.2.1:1234"), "client-x")
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if !equalStrings(c.RedirectURIs, []string{"https://app.example/cb"}) {
		t.Fatalf("redirect uris = %v", c.RedirectURIs)
	}
	if rt.fetches() != 0 {
		t.Fatalf("CIMD fetched %d times on a store hit", rt.fetches())
	}
}

func TestResolveOAuthClient_CIMDFetchOnStoreMiss(t *testing.T) {
	store := newFakeOAuthStore()
	rt := newCIMD()
	clientID := "https://client.example/cimd"
	rt.docs[clientID] = cimdDoc(clientID, []string{"https://client.example/cb"}, nil, nil, "")
	srv := newEnabledOAuthServer(store, newCIMDFetcher(rt))
	c, err := srv.resolveOAuthClient(resolveReq("192.0.2.1:1234"), clientID)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if !equalStrings(c.RedirectURIs, []string{"https://client.example/cb"}) {
		t.Fatalf("redirect uris = %v", c.RedirectURIs)
	}
	if rt.fetches() == 0 {
		t.Fatal("expected a CIMD fetch on store miss")
	}
}

func TestResolveOAuthClient_PreRegistrationBeatsCIMDCache(t *testing.T) {
	store := newFakeOAuthStore()
	clientID := "https://client.example/cimd"
	rt := newCIMD()
	// The CIMD document registers ONLY redirect B.
	rt.docs[clientID] = cimdDoc(clientID, []string{"https://client.example/B"}, nil, nil, "")
	srv := newEnabledOAuthServer(store, newCIMDFetcher(rt))

	// WARM THE CIMD CACHE FIRST. With no store row, the id resolves via CIMD (B)
	// and the fetcher now holds a cached document for clientID. This is the cache
	// hit the test's name claims: a cache-first resolver that consulted a
	// POPULATED cache before the store would serve B on the next call. (The prior
	// version started with an empty cache, so a cache-first resolver would miss
	// the cache, fall through to the store, and pass — the test was vacuous.)
	if c, err := srv.resolveOAuthClient(resolveReq("192.0.2.1:1234"), clientID); err != nil {
		t.Fatalf("warm: %v", err)
	} else if !equalStrings(c.RedirectURIs, []string{"https://client.example/B"}) {
		t.Fatalf("warm redirect uris = %v, want B", c.RedirectURIs)
	}
	if rt.fetches() != 1 {
		t.Fatalf("warm expected exactly one fetch, got %d", rt.fetches())
	}

	// Now pre-register the SAME client_id in the store with redirect A.
	store.seedClient(storeClient("github", clientID, []string{"https://client.example/A"}))

	// The store hit must beat the WARM CIMD cache entry (B), and must not trigger
	// a second fetch — store-first short-circuits before the fetcher is touched.
	c, err := srv.resolveOAuthClient(resolveReq("192.0.2.1:1234"), clientID)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if !equalStrings(c.RedirectURIs, []string{"https://client.example/A"}) {
		t.Fatalf("pre-registration must beat the warm cache: redirect uris = %v", c.RedirectURIs)
	}
	if rt.fetches() != 1 {
		t.Fatalf("store hit consulted CIMD again (%d fetches, want 1)", rt.fetches())
	}
}

func TestResolveOAuthClient_UnknownClientIsInvalidClient(t *testing.T) {
	srv := newEnabledOAuthServer(newFakeOAuthStore(), newCIMDFetcher(newCIMD()))
	_, err := srv.resolveOAuthClient(resolveReq("192.0.2.1:1234"), "not-a-url")
	if err == nil || err.Code != oauthas.ErrCodeInvalidClient {
		t.Fatalf("err = %v, want invalid_client", err)
	}
}

// TestResolveOAuthClient_StoreErrorIsNotInvalidClient is the fail-closed branch
// of the (now single) store read: a non-ErrNotFound error means "we could not
// look", which is never "no such client". It must ABORT with
// temporarily_unavailable and must NOT fall through to CIMD — a fallthrough
// would silently downgrade an outage to an unregistered-client resolution.
//
// The client_id here is a well-formed CIMD URL with a document waiting for it,
// which is what makes the CIMD assertion non-vacuous: on a fallthrough the
// fetch would SUCCEED and the resolver would return a client rather than an
// error. (A non-URL client_id would fail ValidateClientIDURL and mask the
// difference behind an invalid_client.) MANDATED COUNTERFACTUAL (c): change the
// default branch to fall through and this goes red on both assertions.
func TestResolveOAuthClient_StoreErrorIsNotInvalidClient(t *testing.T) {
	store := newFakeOAuthStore()
	store.getErr = context.DeadlineExceeded
	clientID := "https://client.example/cimd"
	rt := newCIMD()
	rt.docs[clientID] = cimdDoc(clientID, []string{"https://client.example/cb"}, nil, nil, "")
	srv := newEnabledOAuthServer(store, newCIMDFetcher(rt))
	_, err := srv.resolveOAuthClient(resolveReq("192.0.2.1:1234"), clientID)
	if err == nil || err.Code != oauthas.ErrCodeTemporarilyUnavailable {
		t.Fatalf("err = %v, want temporarily_unavailable", err)
	}
	if rt.fetches() != 0 {
		t.Fatalf("a store outage fell through to CIMD (%d fetches); 'we could not look' must never resolve a client", rt.fetches())
	}
}

// cimdDoc renders a CIMD JSON document. grantTypes/responseTypes nil omits the
// field entirely (so the RFC 7591 default applies); scope "" omits scope.
func cimdDoc(clientID string, redirects, grantTypes, responseTypes []string, scope string) string {
	m := map[string]any{
		"client_id":                  clientID,
		"redirect_uris":              redirects,
		"token_endpoint_auth_method": "none",
	}
	if grantTypes != nil {
		m["grant_types"] = grantTypes
	}
	if responseTypes != nil {
		m["response_types"] = responseTypes
	}
	if scope != "" {
		m["scope"] = scope
	}
	b, _ := json.Marshal(m)
	return string(b)
}

// TestResolveOAuthASState_MisconfiguredWhenPRMURLUnderivable pins the
// fail-closed derivation fallback (#2391): an issuer that is valid but a
// resource whose scheme cannot host an RFC 9728 PRM document must resolve to
// MISCONFIGURED, never enabled. Deleting the derivation-error fallback in
// resolveOAuthASState (so the error is swallowed) reddens this.
func TestResolveOAuthASState_MisconfiguredWhenPRMURLUnderivable(t *testing.T) {
	st := resolveOAuthASState(Config{
		OAuthASIssuer:    testIssuer,
		OAuthASResource:  "ftp://as.example/mcp", // absolute + host, so ParseResourceIdentifier accepts it; not http(s), so PRM derivation refuses it
		OAuthStore:       newFakeOAuthStore(),
		OAuthCIMDFetcher: newCIMDFetcher(newCIMD()),
	}, nil)
	if st.mode != oauthASMisconfigured {
		t.Fatalf("mode = %v, want oauthASMisconfigured (PRM URL underivable)", st.mode)
	}
	if !strings.Contains(st.reason, "protected-resource metadata URL") {
		t.Errorf("reason = %q, want it to name the PRM derivation failure", st.reason)
	}
}

// TestResolveOAuthASState_DefaultAccessTokenTTLIsFifteenMinutes is the
// DONE-MEANS pin for E66.5 / #2393's short-lived access tokens: with
// Config.OAuthAccessTokenTTL ZERO, the RESOLVED state's accessTokenTTL — the
// value every minted token's expires_in is stamped from — is 15 minutes. It
// reads the shipped value through resolveOAuthASState rather than the
// constant's spelling, so a comment-only touch of the constant block, or a
// resolver that stopped applying the default, both fail here. The refresh
// default is asserted alongside as UNCHANGED (336h): the ticket shortens the
// bearer, not the session. An explicit operator TTL still wins, so a
// deployment that pinned 1h is unaffected by the new default.
func TestResolveOAuthASState_DefaultAccessTokenTTLIsFifteenMinutes(t *testing.T) {
	base := Config{
		OAuthASIssuer:    testIssuer,
		OAuthStore:       newFakeOAuthStore(),
		OAuthCIMDFetcher: newCIMDFetcher(newCIMD()),
	}
	st := resolveOAuthASState(base, nil)
	if st.mode != oauthASEnabled {
		t.Fatalf("mode = %v, want oauthASEnabled (reason %q)", st.mode, st.reason)
	}
	if st.accessTokenTTL != 15*time.Minute {
		t.Errorf("resolved accessTokenTTL with a zero Config TTL = %v, want 15m — the shipped default every expires_in derives from", st.accessTokenTTL)
	}
	if st.refreshTokenTTL != 336*time.Hour {
		t.Errorf("resolved refreshTokenTTL = %v, want 336h (unchanged by #2393)", st.refreshTokenTTL)
	}

	pinned := base
	pinned.OAuthAccessTokenTTL = time.Hour
	if got := resolveOAuthASState(pinned, nil).accessTokenTTL; got != time.Hour {
		t.Errorf("an explicitly configured 1h TTL resolved to %v — the default must apply only when the configured TTL is zero", got)
	}
}
