package server

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/mcptoken"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

const mcpToolsListBody = `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{"_meta":` + mcpProtocolMetaJSON + `}}`

// newMCPToolsList builds a tools/list POST. It reaches the tool registry and,
// unlike tools/call, makes no call back to the server's own address.
func newMCPToolsList(token string) *http.Request {
	req := newMCPPost(mcpToolsListBody)
	req.Header.Set("Mcp-Protocol-Version", mcpMinProtocolVersion)
	req.Header.Set("Mcp-Method", "tools/list")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	return req
}

// mcpLoopbackOAuthServer is a loopback deployment with the OAuth AS enabled,
// the posture of the local TLS front end (docs/local-tls.md). It returns a
// valid bare token; testFhoToken is its valid OAuth token.
func mcpLoopbackOAuthServer(t *testing.T) (*Server, string) {
	t.Helper()
	store := newFakeOAuthStore()
	store.seedAccessToken(testFhoToken, "github:octocat", testResource, "", []string{"read:runs"})
	repo, bare := mcpTestTokens(t)
	s := New(Config{
		Addr: "127.0.0.1:8080", APITokenRepo: repo, MCPServerFactory: testMCPServerFactory,
		OAuthASIssuer: testIssuer, OAuthStore: store, OAuthCIMDFetcher: newCIMDFetcher(newCIMD()),
	})
	if s.mcpRoute.mode != mcpRouteEnabled || s.mcpRoute.authenticatedOnly {
		t.Fatalf("mode = %v authOnly = %v, want a loopback route", s.mcpRoute.mode, s.mcpRoute.authenticatedOnly)
	}
	return s, bare
}

// On a loopback listener a bare token is served directly and refused through a
// proxy, whichever forwarding header the proxy adds. An OAuth token is served
// both ways. The refusal equals the one for a missing token.
func TestHandleMCP_ProxiedRequestNeedsOAuth(t *testing.T) {
	t.Parallel()
	s, bare := mcpLoopbackOAuthServer(t)
	send := func(token, header string) *httptest.ResponseRecorder {
		req := newMCPToolsList(token)
		if header != "" {
			req.Header.Set(header, "203.0.113.7")
		}
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		return rec
	}
	for _, token := range []string{bare, testFhoToken} {
		if rec := send(token, ""); rec.Code != http.StatusOK {
			t.Fatalf("direct request = %d, want 200:\n%s", rec.Code, rec.Body)
		}
	}
	missing := send("", "X-Forwarded-For")
	for _, h := range []string{"X-Forwarded-For", "X-Forwarded-Proto", "Forwarded", "Via", "X-Real-Ip"} {
		t.Run(h, func(t *testing.T) {
			rec := send(bare, h)
			if rec.Code != http.StatusUnauthorized || rec.Body.String() != missing.Body.String() ||
				rec.Header().Get("WWW-Authenticate") != missing.Header().Get("WWW-Authenticate") {
				t.Errorf("bare token = %d %q, want the missing-token 401", rec.Code, rec.Body)
			}
			if rec := send(testFhoToken, h); rec.Code != http.StatusOK {
				t.Errorf("OAuth token = %d, want 200:\n%s", rec.Code, rec.Body)
			}
		})
	}
}

// The rule holds for every method, before the scope check, for an empty header
// value and for a run-bound token.
func TestHandleMCP_ProxiedRefusalComesFirst(t *testing.T) {
	t.Parallel()
	s, _ := mcpLoopbackOAuthServer(t)
	static := Identity{Subject: "mcp:run:" + uuid.NewString(), TokenID: "t", Scopes: []string{"mcp:read"}}
	oauth := static
	oauth.OAuthAudience = testResource
	call := newMCPToolCall("fishhawk_cancel_run", "unused")
	for _, c := range []struct {
		name string
		req  *http.Request
		want int    // without the rule
		code string // the error code that want carries
	}{
		{"GET", httptest.NewRequest(http.MethodGet, "/mcp", nil), http.StatusMethodNotAllowed, ""},
		{"DELETE", httptest.NewRequest(http.MethodDelete, "/mcp", nil), http.StatusMethodNotAllowed, ""},
		{"POST without the scope", call, http.StatusForbidden, "insufficient_scope"},
	} {
		t.Run(c.name, func(t *testing.T) {
			body, err := io.ReadAll(c.req.Body)
			if err != nil {
				t.Fatal(err)
			}
			send := func(id Identity, proxied bool) *httptest.ResponseRecorder {
				req := c.req.Clone(context.WithValue(context.Background(), ctxKeyIdentity, id))
				req.Body = io.NopCloser(bytes.NewReader(body))
				if proxied {
					req.Header["X-Forwarded-For"] = []string{""}
				}
				rec := httptest.NewRecorder()
				s.handleMCP(rec, req)
				return rec
			}
			if got := send(static, false); got.Code != c.want || !strings.Contains(got.Body.String(), c.code) {
				t.Errorf("direct static token = %d %s, want %d %s", got.Code, got.Body, c.want, c.code)
			}
			if got := send(static, true); got.Code != http.StatusUnauthorized {
				t.Errorf("proxied static token = %d, want 401", got.Code)
			}
			if got := send(oauth, true); got.Code != c.want || !strings.Contains(got.Body.String(), c.code) {
				t.Errorf("proxied OAuth token = %d %s, want %d %s", got.Code, got.Body, c.want, c.code)
			}
		})
	}
}

// A real run-bound token, through the whole middleware chain.
func TestHandleMCP_ProxiedRunTokenRefused(t *testing.T) {
	t.Parallel()
	runID := uuid.New()
	runs := newFakeRepo()
	runs.runs[runID] = &run.Run{ID: runID}
	tokens := newFakeMCPTokenRepo()
	tok, err := tokens.Issue(context.Background(), mcptoken.IssueParams{RunID: runID, Scopes: []string{"mcp:read"}})
	if err != nil {
		t.Fatal(err)
	}
	s, _ := mcpTestServer(t, Config{Addr: "127.0.0.1:8080", RunRepo: runs, MCPTokenRepo: tokens})
	for header, want := range map[string]int{"": http.StatusOK, "Via": http.StatusUnauthorized} {
		req := newMCPToolsList(tok.PlainText)
		if header != "" {
			req.Header.Set(header, "1.1 proxy")
		}
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		if rec.Code != want {
			t.Errorf("header %q = %d, want %d:\n%s", header, rec.Code, want, rec.Body)
		}
	}
}

// Without an AS there is no OAuth token, so a proxied request is refused.
func TestHandleMCP_ProxiedBareTokenRefusedWithoutAS(t *testing.T) {
	t.Parallel()
	s, bare := mcpTestServer(t, Config{Addr: "127.0.0.1:8080"})
	req := newMCPToolsList(bare)
	req.Header.Set("X-Forwarded-For", "203.0.113.7")
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401:\n%s", rec.Code, rec.Body)
	}
}

// A real reverse proxy that terminates TLS in front of a real loopback
// listener, as the local front end on port 8443 does.
func TestHandleMCP_ThroughTLSProxy(t *testing.T) {
	t.Parallel()
	s, bare := mcpLoopbackOAuthServer(t)
	backend := httptest.NewServer(s.Handler())
	t.Cleanup(backend.Close)
	target, err := url.Parse(backend.URL)
	if err != nil {
		t.Fatal(err)
	}
	front := httptest.NewTLSServer(&httputil.ReverseProxy{Rewrite: func(p *httputil.ProxyRequest) {
		p.SetURL(target)
		p.SetXForwarded()
	}})
	t.Cleanup(front.Close)

	for _, c := range []struct {
		name, base, token string
		want              int
	}{
		{"OAuth through the proxy", front.URL, testFhoToken, http.StatusOK},
		{"bare through the proxy", front.URL, bare, http.StatusUnauthorized},
		{"bare direct", backend.URL, bare, http.StatusOK},
	} {
		req, err := http.NewRequest(http.MethodPost, c.base+"/mcp", strings.NewReader(mcpToolsListBody))
		if err != nil {
			t.Fatal(err)
		}
		req.Header = newMCPToolsList(c.token).Header
		resp, err := front.Client().Do(req)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != c.want {
			t.Errorf("%s = %d, want %d", c.name, resp.StatusCode, c.want)
		}
	}
}
