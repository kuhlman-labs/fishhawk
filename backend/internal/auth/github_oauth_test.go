package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kuhlman-labs/fishhawk/backend/internal/identity"
)

// fakeGitHub stands in for github.com / api.github.com. Tests
// configure responses via fields and assert on captured input.
type fakeGitHub struct {
	tokenResp    string // JSON for the /access_token endpoint
	tokenCode    int
	userResp     string
	userCode     int
	orgsResp     string
	orgsCode     int
	gotCode      string
	gotToken     string
	gotOrgsToken string
	gotOrgsQuery string
	gotRedir     string
	gotClient    string
	gotSecret    string
	tokenCalls   int
	userCalls    int
	orgsCalls    int
}

func newFakeGitHub(t *testing.T) (*fakeGitHub, OAuthURLs) {
	t.Helper()
	fg := &fakeGitHub{tokenCode: 200, userCode: 200, orgsCode: 200, orgsResp: `[]`}
	mux := http.NewServeMux()
	mux.HandleFunc("/login/oauth/access_token", func(w http.ResponseWriter, r *http.Request) {
		fg.tokenCalls++
		_ = r.ParseForm()
		fg.gotCode = r.PostForm.Get("code")
		fg.gotRedir = r.PostForm.Get("redirect_uri")
		fg.gotClient = r.PostForm.Get("client_id")
		fg.gotSecret = r.PostForm.Get("client_secret")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(fg.tokenCode)
		_, _ = w.Write([]byte(fg.tokenResp))
	})
	mux.HandleFunc("/user", func(w http.ResponseWriter, r *http.Request) {
		fg.userCalls++
		fg.gotToken = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(fg.userCode)
		_, _ = w.Write([]byte(fg.userResp))
	})
	mux.HandleFunc("/user/orgs", func(w http.ResponseWriter, r *http.Request) {
		fg.orgsCalls++
		fg.gotOrgsToken = r.Header.Get("Authorization")
		fg.gotOrgsQuery = r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(fg.orgsCode)
		_, _ = w.Write([]byte(fg.orgsResp))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	urls := OAuthURLs{
		AuthorizeURL: srv.URL + "/login/oauth/authorize",
		TokenURL:     srv.URL + "/login/oauth/access_token",
		UserURL:      srv.URL + "/user",
		OrgsURL:      srv.URL + "/user/orgs",
	}
	return fg, urls
}

func TestAuthorizeURL_BuildsExpectedShape(t *testing.T) {
	o := NewGitHubOAuth("client-abc", "secret-xyz", "https://example.com/callback", OAuthURLs{})
	got := o.AuthorizeURL("state-1")
	u, err := url.Parse(got)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	if q.Get("client_id") != "client-abc" {
		t.Errorf("client_id = %q", q.Get("client_id"))
	}
	if q.Get("state") != "state-1" {
		t.Errorf("state = %q", q.Get("state"))
	}
	if q.Get("redirect_uri") != "https://example.com/callback" {
		t.Errorf("redirect_uri = %q", q.Get("redirect_uri"))
	}
	if q.Get("scope") != "read:user user:email read:org" {
		t.Errorf("scope = %q (read:org is required so the auto-join /user/orgs read sees private org memberships)", q.Get("scope"))
	}
	if q.Get("allow_signup") != "false" {
		t.Errorf("allow_signup = %q (want 'false' to keep org-only installs from prompting account creation)", q.Get("allow_signup"))
	}
}

func TestExchangeCode_HappyPath(t *testing.T) {
	fg, urls := newFakeGitHub(t)
	fg.tokenResp = `{"access_token":"gho_xxx"}`
	o := NewGitHubOAuth("cid", "csec", "https://example.com/cb", urls)

	tok, err := o.ExchangeCode(context.Background(), "code-1")
	if err != nil {
		t.Fatalf("ExchangeCode: %v", err)
	}
	if tok != "gho_xxx" {
		t.Errorf("token = %q", tok)
	}
	if fg.gotCode != "code-1" {
		t.Errorf("code = %q", fg.gotCode)
	}
	if fg.gotClient != "cid" || fg.gotSecret != "csec" {
		t.Errorf("client/secret not forwarded: %q / %q", fg.gotClient, fg.gotSecret)
	}
	if fg.gotRedir != "https://example.com/cb" {
		t.Errorf("redirect_uri = %q", fg.gotRedir)
	}
}

func TestExchangeCode_OAuthErrorResponse(t *testing.T) {
	fg, urls := newFakeGitHub(t)
	fg.tokenResp = `{"error":"bad_verification_code","error_description":"code was wrong"}`
	o := NewGitHubOAuth("cid", "csec", "x", urls)

	_, err := o.ExchangeCode(context.Background(), "code")
	if err == nil || !strings.Contains(err.Error(), "bad_verification_code") {
		t.Errorf("err = %v, want bad_verification_code", err)
	}
}

func TestExchangeCode_HTTPNon200(t *testing.T) {
	fg, urls := newFakeGitHub(t)
	fg.tokenCode = 500
	o := NewGitHubOAuth("c", "s", "x", urls)
	_, err := o.ExchangeCode(context.Background(), "code")
	if err == nil || !strings.Contains(err.Error(), "500") {
		t.Errorf("err = %v, want 500", err)
	}
}

func TestExchangeCode_EmptyToken(t *testing.T) {
	fg, urls := newFakeGitHub(t)
	fg.tokenResp = `{}` // no access_token field
	o := NewGitHubOAuth("c", "s", "x", urls)
	_, err := o.ExchangeCode(context.Background(), "code")
	if err == nil || !strings.Contains(err.Error(), "access_token") {
		t.Errorf("err = %v", err)
	}
}

func TestExchangeCode_RejectsEmptyCode(t *testing.T) {
	o := NewGitHubOAuth("c", "s", "x", OAuthURLs{})
	_, err := o.ExchangeCode(context.Background(), "")
	if err == nil {
		t.Error("expected error on empty code")
	}
}

func TestFetchProfile_HappyPath(t *testing.T) {
	fg, urls := newFakeGitHub(t)
	body, _ := json.Marshal(map[string]any{
		"id":    int64(123),
		"login": "octocat",
		"name":  "The Octo Cat",
		"email": "octo@example.com",
	})
	fg.userResp = string(body)
	o := NewGitHubOAuth("c", "s", "x", urls)

	p, err := o.FetchProfile(context.Background(), "gho_xxx")
	if err != nil {
		t.Fatalf("FetchProfile: %v", err)
	}
	if p.ID != 123 || p.Login != "octocat" || p.Name != "The Octo Cat" {
		t.Errorf("profile = %+v", p)
	}
	if p.Email == nil || *p.Email != "octo@example.com" {
		t.Errorf("email = %v", p.Email)
	}
	if fg.gotToken != "Bearer gho_xxx" {
		t.Errorf("auth header = %q", fg.gotToken)
	}
}

// TestFetchProfile_EMULogin pins EMU handling (E44.2 / #1826): an Enterprise
// Managed User profile login carries a "<username>_<shortcode>" enterprise
// short-code suffix. FetchProfile must parse it without error and preserve the
// FULL login (short code included) on the profile — never stripped or split.
func TestFetchProfile_EMULogin(t *testing.T) {
	fg, urls := newFakeGitHub(t)
	fg.userResp = `{"id":42,"login":"alice_acme","name":"Alice"}`
	o := NewGitHubOAuth("c", "s", "x", urls)

	p, err := o.FetchProfile(context.Background(), "gho_emu")
	if err != nil {
		t.Fatalf("FetchProfile with an EMU login: %v", err)
	}
	if p.Login != "alice_acme" {
		t.Errorf("Login = %q, want alice_acme (full EMU login preserved)", p.Login)
	}
}

func TestFetchProfile_FallsBackToLoginWhenNameEmpty(t *testing.T) {
	fg, urls := newFakeGitHub(t)
	fg.userResp = `{"id":1,"login":"octocat","name":""}`
	o := NewGitHubOAuth("c", "s", "x", urls)
	p, err := o.FetchProfile(context.Background(), "tok")
	if err != nil {
		t.Fatal(err)
	}
	if p.Name != "octocat" {
		t.Errorf("Name = %q, want fallback to login", p.Name)
	}
}

func TestFetchProfile_RejectsMissingID(t *testing.T) {
	fg, urls := newFakeGitHub(t)
	fg.userResp = `{"login":"octocat"}`
	o := NewGitHubOAuth("c", "s", "x", urls)
	_, err := o.FetchProfile(context.Background(), "tok")
	if err == nil {
		t.Error("expected error when id is missing")
	}
}

func TestFetchProfile_HTTPError(t *testing.T) {
	fg, urls := newFakeGitHub(t)
	fg.userCode = 401
	o := NewGitHubOAuth("c", "s", "x", urls)
	_, err := o.FetchProfile(context.Background(), "tok")
	if err == nil || !strings.Contains(err.Error(), "401") {
		t.Errorf("err = %v", err)
	}
}

func TestFetchProfile_RejectsEmptyToken(t *testing.T) {
	o := NewGitHubOAuth("c", "s", "x", OAuthURLs{})
	_, err := o.FetchProfile(context.Background(), "")
	if err == nil {
		t.Error("expected error on empty token")
	}
}

func TestListUserOrgKeys_HappyPath(t *testing.T) {
	fg, urls := newFakeGitHub(t)
	fg.orgsResp = `[{"login":"acme-corp","id":1},{"login":"other-org","id":2}]`
	o := NewGitHubOAuth("c", "s", "x", urls)

	keys, err := o.ListUserOrgKeys(context.Background(), "gho_xxx")
	if err != nil {
		t.Fatalf("ListUserOrgKeys: %v", err)
	}
	if len(keys) != 2 || keys[0] != "acme-corp" || keys[1] != "other-org" {
		t.Errorf("keys = %v", keys)
	}
	// The USER's OAuth token, never an App token.
	if fg.gotOrgsToken != "Bearer gho_xxx" {
		t.Errorf("auth header = %q", fg.gotOrgsToken)
	}
	if !strings.Contains(fg.gotOrgsQuery, "per_page=100") {
		t.Errorf("query = %q, want per_page=100", fg.gotOrgsQuery)
	}
}

func TestListUserOrgKeys_HTTPError(t *testing.T) {
	fg, urls := newFakeGitHub(t)
	fg.orgsCode = 403 // e.g. token missing read:org
	o := NewGitHubOAuth("c", "s", "x", urls)
	_, err := o.ListUserOrgKeys(context.Background(), "tok")
	if err == nil || !strings.Contains(err.Error(), "403") {
		t.Errorf("err = %v, want 403", err)
	}
}

func TestListUserOrgKeys_RejectsEmptyToken(t *testing.T) {
	o := NewGitHubOAuth("c", "s", "x", OAuthURLs{})
	_, err := o.ListUserOrgKeys(context.Background(), "")
	if err == nil {
		t.Error("expected error on empty token")
	}
}

func TestListUserOrgKeys_EmptyList(t *testing.T) {
	fg, urls := newFakeGitHub(t)
	fg.orgsResp = `[]`
	o := NewGitHubOAuth("c", "s", "x", urls)
	keys, err := o.ListUserOrgKeys(context.Background(), "tok")
	if err != nil {
		t.Fatalf("ListUserOrgKeys: %v", err)
	}
	if len(keys) != 0 {
		t.Errorf("keys = %v, want empty", keys)
	}
}

// TestListUserOrgKeys_RejectsOversizedBody mirrors
// TestGitLabMembershipLister_OversizedBody_FailsClosed: an oversized
// orgs body is REJECTED rather than truncated-and-parsed. The body is
// valid JSON (whitespace padding inside an empty array) padded past
// gitHubMaxOrgsBytes, so a truncate-and-parse implementation would
// happily decode it — only a byte-cap check catches this.
func TestListUserOrgKeys_RejectsOversizedBody(t *testing.T) {
	fg, urls := newFakeGitHub(t)
	fg.orgsResp = "[" + strings.Repeat(" ", gitHubMaxOrgsBytes+1) + "]"
	o := NewGitHubOAuth("c", "s", "x", urls)

	keys, err := o.ListUserOrgKeys(context.Background(), "tok")
	if err == nil {
		t.Fatalf("ListUserOrgKeys = %v, want an error on an oversized body", keys)
	}
	if keys != nil {
		t.Errorf("keys = %v on the oversized-body path, want nil (fail closed)", keys)
	}
	if !strings.Contains(err.Error(), fmt.Sprintf("%d bytes", gitHubMaxOrgsBytes)) {
		t.Errorf("error = %v, want it to name the byte cap", err)
	}
}

// erroringBody is an io.ReadCloser whose Read always fails, simulating
// a connection drop mid-body so ListUserOrgKeys's io.ReadAll surfaces
// an error distinct from the oversized-body case above.
type erroringBody struct{}

func (erroringBody) Read([]byte) (int, error) { return 0, errors.New("simulated read failure") }
func (erroringBody) Close() error             { return nil }

type erroringBodyTransport struct{}

func (erroringBodyTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       erroringBody{},
	}, nil
}

// TestListUserOrgKeys_ReadError covers the io.ReadAll error path,
// distinct from the oversized-body rejection: a body that fails to
// read (e.g. a dropped connection) must surface as an error, not a
// decode of a truncated partial body.
func TestListUserOrgKeys_ReadError(t *testing.T) {
	_, urls := newFakeGitHub(t)
	o := NewGitHubOAuth("c", "s", "x", urls)
	o.http = &http.Client{Transport: erroringBodyTransport{}}

	keys, err := o.ListUserOrgKeys(context.Background(), "tok")
	if err == nil {
		t.Fatalf("ListUserOrgKeys = %v, want an error on a body read failure", keys)
	}
	if keys != nil {
		t.Errorf("keys = %v on the read-error path, want nil (fail closed)", keys)
	}
	if !strings.Contains(err.Error(), "read orgs") {
		t.Errorf("error = %v, want it to identify the orgs read", err)
	}
}

// TestWebOAuthFlow_DeploymentDefaultHostOnly is the DEFECT-2 sequencing guard
// (E44.16 / #2094, binding conditions 1 + 2): every web sign-in operation runs
// at or before identification, so each MUST target the single deployment-default
// host and NEVER a per-installation host. AuthorizeURL, ExchangeCode,
// FetchProfile, AND ListUserOrgKeys (the org-discovery read that establishes the
// installation) are all asserted here. The structural proof that no
// per-installation resolver is consulted is that GitHubOAuth carries no
// ResolveBaseURL field at all — there is nothing for these methods to route
// through — and every HTTP call lands on the one httptest host below.
func TestWebOAuthFlow_DeploymentDefaultHostOnly(t *testing.T) {
	seenHosts := map[string]string{} // path -> Host
	mux := http.NewServeMux()
	record := func(path string, body string) {
		mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
			seenHosts[path] = r.Host
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(body))
		})
	}
	record("/login/oauth/access_token", `{"access_token":"gho_default"}`)
	record("/user", `{"id":7,"login":"octocat","name":"Octo"}`)
	record("/user/orgs", `[{"login":"acme"}]`)

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	defaultHost := strings.TrimPrefix(srv.URL, "http://")

	urls := OAuthURLs{
		AuthorizeURL: srv.URL + "/login/oauth/authorize",
		TokenURL:     srv.URL + "/login/oauth/access_token",
		UserURL:      srv.URL + "/user",
		OrgsURL:      srv.URL + "/user/orgs",
	}
	o := NewGitHubOAuth("cid", "csec", "https://example.com/cb", urls)

	// AuthorizeURL: the browser-redirect host is the deployment default.
	authURL, err := url.Parse(o.AuthorizeURL("state-1"))
	if err != nil {
		t.Fatalf("parse authorize url: %v", err)
	}
	if authURL.Host != defaultHost {
		t.Errorf("AuthorizeURL host = %q, want deployment default %q (no per-installation routing pre-identification)", authURL.Host, defaultHost)
	}

	// ExchangeCode: still anonymous — must hit the default token host.
	tok, err := o.ExchangeCode(context.Background(), "code-1")
	if err != nil {
		t.Fatalf("ExchangeCode: %v", err)
	}
	if tok != "gho_default" {
		t.Fatalf("ExchangeCode token = %q, want gho_default", tok)
	}

	// FetchProfile: the initial identifying read — default host.
	if _, err := o.FetchProfile(context.Background(), tok); err != nil {
		t.Fatalf("FetchProfile: %v", err)
	}

	// ListUserOrgKeys: the org-discovery read that establishes the
	// installation — still default host (binding condition 2).
	keys, err := o.ListUserOrgKeys(context.Background(), tok)
	if err != nil {
		t.Fatalf("ListUserOrgKeys: %v", err)
	}
	if len(keys) != 1 || keys[0] != "acme" {
		t.Fatalf("ListUserOrgKeys = %v, want [acme]", keys)
	}

	// Every HTTP operation landed on the ONE deployment-default host.
	for _, path := range []string{"/login/oauth/access_token", "/user", "/user/orgs"} {
		got, ok := seenHosts[path]
		if !ok {
			t.Errorf("%s was never requested; the operation did not target the deployment-default host", path)
			continue
		}
		if got != defaultHost {
			t.Errorf("%s targeted host %q, want deployment default %q", path, got, defaultHost)
		}
	}
}

type sessionOAuth interface {
	ExchangeForSession(context.Context, string) (OAuthExchange, error)
	FetchSessionProfile(context.Context, OAuthExchange) (*GitHubProfile, error)
	FetchProfile(context.Context, string) (*GitHubProfile, error)
}

type sessionClient func(OAuthURLs, ...OAuthOption) (sessionOAuth, *http.Client)

func TestGitHubSessionProfile(t *testing.T) {
	testSessionProfile(t, "github", func(urls OAuthURLs, opts ...OAuthOption) (sessionOAuth, *http.Client) {
		g := NewGitHubOAuth("id", "secret", "https://app.example/callback", urls, opts...)
		return g, g.http
	})
}

const sessionProfileID = 9007199254740993

type sessionForge struct {
	home, other, plain *httptest.Server
	transport          *http.Transport
	hits, profiles     atomic.Int32
}

func (f *sessionForge) expectReads(t *testing.T, requests, profiles int32) {
	t.Helper()
	start, reads := f.hits.Load(), f.profiles.Load()
	t.Cleanup(func() {
		if got, count := f.hits.Load()-start, f.profiles.Load()-reads; got != requests || count != profiles {
			t.Errorf("requests = %d, profile reads = %d, want %d and %d", got, count, requests, profiles)
		}
	})
}

// Both providers use the same numeric ID and different wire login fields.
// Virtual authorities dial only the private listeners, even for public URLs.
func newSessionForge(t *testing.T) *sessionForge {
	t.Helper()
	f := &sessionForge{}
	mux := http.NewServeMux()
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.hits.Add(1)
		mux.ServeHTTP(w, r)
	})
	home := httptest.NewTLSServer(handler)
	t.Cleanup(home.Close)
	other := httptest.NewTLSServer(handler)
	t.Cleanup(other.Close)
	plain := httptest.NewServer(handler)
	t.Cleanup(plain.Close)
	host := home.Listener.Addr().String()
	transport := home.Client().Transport.(*http.Transport).Clone()
	t.Cleanup(transport.CloseIdleConnections)
	transport.TLSClientConfig.ServerName = "example.com"
	transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		switch addr {
		case other.Listener.Addr().String(), "other.example:443":
			addr = other.Listener.Addr().String()
		case plain.Listener.Addr().String(), "forge.example:80":
			addr = plain.Listener.Addr().String()
		default:
			addr = host
		}
		return (&net.Dialer{}).DialContext(ctx, network, addr)
	}
	token := func(w http.ResponseWriter, r *http.Request) {
		code := r.FormValue("code")
		if code == "no-token" {
			fmt.Fprint(w, `{}`)
			return
		}
		if code == "denied" {
			fmt.Fprint(w, `{"error":"access_denied","error_description":"declined"}`)
			return
		}
		if code == "indirect" && r.URL.Path == "/token" {
			http.Redirect(w, r, other.URL+"/issue", http.StatusTemporaryRedirect)
			return
		}
		accessToken := "token-" + code
		if err := json.NewEncoder(w).Encode(map[string]string{"access_token": accessToken}); err != nil {
			t.Error(err)
		}
	}
	mux.HandleFunc("/token", token)
	mux.HandleFunc("/issue", token)
	mux.HandleFunc("/user", func(w http.ResponseWriter, r *http.Request) {
		f.profiles.Add(1)
		id := int64(sessionProfileID)
		switch r.Header.Get("Authorization") {
		case "Bearer token-ok":
		case "Bearer token-indirect":
			id++
		case "Bearer token-negative":
			id = -7
		case "Bearer token-zero":
			id = 0
		case "Bearer token-missing-id":
			fmt.Fprint(w, `{"login":"Alice_org","username":"Lab.User"}`)
			return
		case "Bearer token-missing-login":
			fmt.Fprint(w, `{"id":12}`)
			return
		case "Bearer token-blank-login":
			fmt.Fprint(w, `{"id":12,"login":"  ","username":"  "}`)
			return
		default:
			w.WriteHeader(http.StatusForbidden)
			return
		}
		fmt.Fprintf(w, `{"id":%d,"login":" Alice_org ","username":" Lab.User ","email":""}`, id)
	})
	for path, target := range map[string]string{
		"/jump/": other.URL, "/away/": other.URL + "/back", "/back/": home.URL,
		"/same/": home.URL, "/downgrade/": plain.URL, "/loop/": home.URL + "/loop",
	} {
		mux.HandleFunc(path+"{leg}", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target+"/"+r.PathValue("leg"), http.StatusTemporaryRedirect)
		})
	}
	f.home, f.other, f.plain, f.transport = home, other, plain, transport
	return f
}

func testSessionProfile(t *testing.T, provider string, newClient sessionClient) {
	login, missing, denial := "Alice_org", "auth: user response missing id or login", "auth: user endpoint returned 403"
	if provider == "gitlab" {
		login, missing, denial = "Lab.User", "auth: gitlab user response missing id or username", "auth: gitlab user endpoint returned 403"
	}
	want := func(host string, id int64) identity.ForgeUser {
		return identity.ForgeUser{Provider: provider, Host: host, Subject: provider + ":" + login, UserID: id}
	}

	defaultTransport := http.DefaultTransport
	f := newSessionForge(t)
	home, other, plain := f.home, f.other, f.plain
	host := home.Listener.Addr().String()
	option := WithOAuthTransport(f.transport)
	urls := OAuthURLs{AuthorizeURL: home.URL + "/authorize", TokenURL: home.URL + "/token", UserURL: home.URL + "/user"}
	exchange := func(t *testing.T, c sessionOAuth, code string) OAuthExchange {
		t.Helper()
		e, err := c.ExchangeForSession(t.Context(), code)
		if err != nil || e.AccessToken() != "token-"+code {
			t.Fatalf("exchange %q: unexpected token or error %v", code, err)
		}
		return e
	}
	checkProfile := func(t *testing.T, p *GitHubProfile, err error, id int64, observation identity.ForgeUser) {
		t.Helper()
		if err != nil || p == nil || p.ID != id || p.Login != login || p.Name != login {
			t.Errorf("ordinary profile = %+v, err = %v", p, err)
			return
		}
		if provider == "gitlab" && p.Email != nil || provider == "github" && (p.Email == nil || *p.Email != "") {
			t.Errorf("unexpected %s email normalization: %+v", provider, p)
		}
		if p.observation != observation {
			t.Errorf("raw observation = %+v, want %+v", p.observation, observation)
		}
	}
	const forge = "https://Forge.Example:8443"
	const secure = "https://forge.example"
	const insecure = "http://forge.example"
	const alt = "https://other.example"
	const api = "https://api.github.com"
	const public = "https://github.com"
	const residency = "https://api.tenant.ghe.com"
	type originCase struct {
		name, authorize, token, user, wantHost string
		requests                               int32
	}
	cases := []originCase{
		{"direct", home.URL, home.URL, home.URL, host, 2},
		{"canonical-port", forge, forge, forge, "forge.example:8443", 2},
		{"login-normalization", secure, secure, secure, "forge.example", 2},
		{"authorize-mismatch", alt, home.URL, home.URL, "", 2},
		{"authority-mismatch", home.URL, alt, home.URL, "", 2},
		{"user-mismatch", home.URL, home.URL, alt, "", 2},
		{"distinct-ports", home.URL, other.URL, home.URL, "", 2},
		{"insecure-url", plain.URL, plain.URL, plain.URL, "", 2},
		{"insecure-authorize", insecure, secure, secure, "", 2},
		{"insecure-token", secure, insecure, secure, "", 2},
		{"insecure-user", secure, secure, insecure, "", 2},
		{"invalid-authority", "https://user@" + host, home.URL, home.URL, "", 2},
		{"residency-mismatch", "https://tenant.ghe.com", "https://tenant.ghe.com", residency, "", 2},
		{"token-redirect", home.URL, home.URL + "/jump", home.URL, "", 3},
		{"profile-redirect", home.URL, home.URL, home.URL + "/jump", "", 3},
		{"same-host-token-redirect", home.URL, home.URL + "/same", home.URL, "", 3},
		{"same-host-profile-redirect", home.URL, home.URL, home.URL + "/same", "", 3},
		{"return-to-origin", home.URL, home.URL, home.URL + "/away", "", 4},
		{"token-return-to-origin", home.URL, home.URL + "/away", home.URL, "", 4},
		{"token-downgrade", home.URL, home.URL + "/downgrade", home.URL, "", 3},
		{"profile-downgrade", home.URL, home.URL, home.URL + "/downgrade", "", 3},
	}
	if provider == "github" {
		cases = append(cases,
			originCase{"public-mapping", public, public, api, "github.com", 2},
			originCase{"explicit-public-port", public, public, api + ":443", "", 2},
			originCase{"api-as-authorize", api, public, api, "", 2},
			originCase{"api-as-token", public, api, api, "", 2},
			originCase{"residency", residency, residency, residency, "", 2},
		)
	} else {
		cases = append(cases,
			originCase{"no-public-mapping", public, public, api, "", 2},
			originCase{"literal-api-host", api, api, api, "api.github.com", 2},
		)
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f.expectReads(t, tc.requests, 1)
			u := OAuthURLs{AuthorizeURL: tc.authorize + "/authorize", TokenURL: tc.token + "/token", UserURL: tc.user + "/user"}
			c, client := newClient(u, option)
			e := exchange(t, c, "ok")
			p, err := c.FetchSessionProfile(t.Context(), e)
			var observation identity.ForgeUser
			if tc.wantHost != "" {
				observation = want(tc.wantHost, sessionProfileID)
			}
			checkProfile(t, p, err, sessionProfileID, observation)
			// Inspect endpoint eligibility separately from ForgeUser.Valid.
			if tc.requests == 2 {
				if got, ok := e.sessionHost(client, u.UserURL); ok != (tc.wantHost != "") || ok && got != tc.wantHost {
					t.Errorf("endpoint eligibility = (%q, %t), want host %q", got, ok, tc.wantHost)
				}
			}
		})
	}

	t.Run("invalid-syntax", func(t *testing.T) {
		client := &http.Client{}
		e := OAuthExchange{client: client, provider: provider, authorizeURL: "://bad", tokenURL: "://bad"}
		if got, ok := e.sessionHost(client, "://bad"); ok {
			t.Errorf("malformed endpoint yielded %q", got)
		}
	})
	t.Run("negative-id", func(t *testing.T) {
		f.expectReads(t, 2, 1)
		c, _ := newClient(urls, option)
		p, err := c.FetchSessionProfile(t.Context(), exchange(t, c, "negative"))
		checkProfile(t, p, err, -7, identity.ForgeUser{})
	})
	for _, tc := range []struct{ code, message string }{
		{"missing-id", missing}, {"zero", missing}, {"missing-login", missing}, {"blank-login", missing}, {"forbidden", denial},
	} {
		t.Run(tc.code, func(t *testing.T) {
			f.expectReads(t, 2, 1)
			c, _ := newClient(urls, option)
			p, err := c.FetchSessionProfile(t.Context(), exchange(t, c, tc.code))
			if p != nil || err == nil || err.Error() != tc.message {
				t.Errorf("profile = %+v, error = %v, want nil and %q", p, err, tc.message)
			}
		})
	}
	noToken := "auth: token response missing access_token"
	if provider == "gitlab" {
		noToken = "auth: gitlab token response missing access_token"
	}
	for _, tc := range []struct {
		name, code, message string
		requests            int32
	}{
		{"exchange-denied", "denied", "auth: " + provider + " oauth error: access_denied: declined", 1},
		{"missing-token", "no-token", noToken, 1},
		{"empty-code", "", "auth: empty OAuth code", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f.expectReads(t, tc.requests, 0)
			c, _ := newClient(urls, option)
			e, err := c.ExchangeForSession(t.Context(), tc.code)
			if e != (OAuthExchange{}) || err == nil || err.Error() != tc.message {
				t.Errorf("expected empty exchange and %q, got error %v", tc.message, err)
			}
		})
	}
	t.Run("standalone", func(t *testing.T) {
		f.expectReads(t, 1, 1)
		c, _ := newClient(urls, option)
		p, err := c.FetchProfile(t.Context(), "token-ok")
		checkProfile(t, p, err, sessionProfileID, identity.ForgeUser{})
	})
	t.Run("sibling-exchange", func(t *testing.T) {
		f.expectReads(t, 2, 1)
		c, _ := newClient(urls, option)
		sibling, _ := newClient(urls, option)
		p, err := sibling.FetchSessionProfile(t.Context(), exchange(t, c, "ok"))
		checkProfile(t, p, err, sessionProfileID, identity.ForgeUser{})
	})
	t.Run("transport", func(t *testing.T) {
		f.expectReads(t, 2, 1)
		_, sibling := newClient(urls)
		c, client := newClient(urls, option)
		p, err := c.FetchSessionProfile(t.Context(), exchange(t, c, "ok"))
		checkProfile(t, p, err, sessionProfileID, want(host, sessionProfileID))
		copyClient, _ := observeOAuth(client)
		if copyClient == client || copyClient.Timeout != 30*time.Second ||
			client.Transport != f.transport || client.Timeout != 30*time.Second || client.CheckRedirect != nil ||
			sibling.Transport != nil || sibling.Timeout != 30*time.Second || sibling.CheckRedirect != nil ||
			http.DefaultTransport != defaultTransport {
			t.Error("transport option changed timeout, redirect policy, sibling or process defaults")
		}
	})
	t.Run("default-transport", func(t *testing.T) {
		f.expectReads(t, 2, 1)
		u := OAuthURLs{AuthorizeURL: plain.URL + "/authorize", TokenURL: plain.URL + "/token", UserURL: plain.URL + "/user"}
		c, _ := newClient(u)
		p, err := c.FetchSessionProfile(t.Context(), exchange(t, c, "ok"))
		checkProfile(t, p, err, sessionProfileID, identity.ForgeUser{})
	})
	t.Run("redirect-limit", func(t *testing.T) {
		f.expectReads(t, 11, 0)
		u := urls
		u.UserURL = home.URL + "/loop/user"
		c, _ := newClient(u, option)
		p, err := c.FetchSessionProfile(t.Context(), exchange(t, c, "ok"))
		if p != nil || err == nil || !strings.Contains(err.Error(), "stopped after 10 redirects") {
			t.Errorf("redirect loop: profile = %+v, error = %v", p, err)
		}
	})
	t.Run("redirect-policy", func(t *testing.T) {
		f.expectReads(t, 2, 0)
		u := urls
		u.UserURL = home.URL + "/jump/user"
		c, client := newClient(u, option)
		stop := errors.New("test policy refused hop")
		client.CheckRedirect = func(*http.Request, []*http.Request) error { return stop }
		p, err := c.FetchSessionProfile(t.Context(), exchange(t, c, "ok"))
		if p != nil || !errors.Is(err, stop) {
			t.Errorf("redirect refusal: profile = %+v, err = %v", p, err)
		}
	})
	t.Run("same-id-distinct-providers", func(t *testing.T) {
		f.expectReads(t, 4, 2)
		gh := NewGitHubOAuth("id", "secret", "cb", urls, option)
		gl := NewGitLabOAuth(home.URL, "id", "secret", "cb", GitLabOAuthURLs{
			AuthorizeURL: urls.AuthorizeURL, TokenURL: urls.TokenURL, UserURL: urls.UserURL,
		}, option)
		a, err := gh.FetchSessionProfile(t.Context(), exchange(t, gh, "ok"))
		if err != nil {
			t.Fatal(err)
		}
		b, err := gl.FetchSessionProfile(t.Context(), exchange(t, gl, "ok"))
		if err != nil {
			t.Fatal(err)
		}
		if a.observation != (identity.ForgeUser{Provider: "github", Subject: "github:Alice_org", Host: host, UserID: sessionProfileID}) ||
			b.observation != (identity.ForgeUser{Provider: "gitlab", Subject: "gitlab:Lab.User", Host: host, UserID: sessionProfileID}) {
			t.Errorf("provider collision: %+v and %+v", a.observation, b.observation)
		}
	})
	t.Run("concurrent-callbacks", func(t *testing.T) {
		f.expectReads(t, 5, 2)
		c, _ := newClient(urls, option)
		// Both exchanges finish before either profile read starts.
		var direct, indirect OAuthExchange
		var directErr, indirectErr error
		var wg sync.WaitGroup
		wg.Go(func() { direct, directErr = c.ExchangeForSession(t.Context(), "ok") })
		wg.Go(func() { indirect, indirectErr = c.ExchangeForSession(t.Context(), "indirect") })
		wg.Wait()
		if directErr != nil || indirectErr != nil || direct.AccessToken() != "token-ok" || indirect.AccessToken() != "token-indirect" {
			t.Fatalf("concurrent exchange failed or mixed tokens: %v, %v", directErr, indirectErr)
		}
		wg.Go(func() {
			p, err := c.FetchSessionProfile(t.Context(), direct)
			checkProfile(t, p, err, sessionProfileID, want(host, sessionProfileID))
		})
		wg.Go(func() {
			p, err := c.FetchSessionProfile(t.Context(), indirect)
			checkProfile(t, p, err, sessionProfileID+1, identity.ForgeUser{})
		})
		wg.Wait()
	})
}
