package server

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/kuhlman-labs/fishhawk/backend/internal/auth"
	"github.com/kuhlman-labs/fishhawk/backend/internal/captainrequest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/mcpserver"
	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
)

// ---------------------------------------------------------------------------
// Fixtures
// ---------------------------------------------------------------------------

// mcpTestTokens issues one live bearer against the package's existing
// apitoken.Repository fake and returns (repo, plaintext). Reusing the shared
// fake — rather than a bespoke stub — keeps these tests on the same
// hash-and-look-up path production authenticates through, so an unlisted
// plaintext is an ErrNotFound that bearerAuth resolves to the anonymous
// identity (the unknown-bearer case).
func mcpTestTokens(t *testing.T, scopes ...string) (*fakeTokenRepo, string) {
	t.Helper()
	repo := newFakeTokenRepo()
	if len(scopes) == 0 {
		scopes = []string{"read:runs", "write:runs"}
	}
	tok, err := repo.Issue(context.Background(), "svc:mcp-test", scopes)
	if err != nil {
		t.Fatalf("issue test token: %v", err)
	}
	return repo, tok.PlainText
}

// mcpTestSession signs a cookie session into the package's auth.Repository
// fake and returns (repo, cookie plaintext). Driving the cookie branch
// through a REAL resolved session — SessionID set, TokenID empty — is what
// makes the cookie-refusal assertion meaningful.
func mcpTestSession(t *testing.T) (*fakeAuthRepo, string) {
	t.Helper()
	repo := newFakeAuthRepo()
	_, sess, err := repo.SignIn(context.Background(), "github",
		auth.GitHubProfile{ID: 42, Login: "operator"}, uuid.Nil)
	if err != nil {
		t.Fatalf("sign in test session: %v", err)
	}
	return repo, sess.PlainText
}

// mcpTestServer builds a Server from cfg with a live bearer wired, and
// returns the server plus that bearer's plaintext.
func mcpTestServer(t *testing.T, cfg Config) (*Server, string) {
	t.Helper()
	repo, plain := mcpTestTokens(t)
	cfg.APITokenRepo = repo
	if cfg.MCPServerFactory == nil {
		cfg.MCPServerFactory = testMCPServerFactory
	}
	return New(cfg), plain
}

// Share only SDK schemas for this test binary. Each lookup still builds a
// fresh registry, resolver and API client bound to the supplied caller.
var newSchemaCachedMCPServer = func() func(mcpserver.Config) *mcp.Server {
	cache := mcp.NewSchemaCache()
	return func(cfg mcpserver.Config) *mcp.Server {
		cfg.SchemaCacheForTest = cache
		return mcpserver.NewServer(cfg)
	}
}()

// testMCPServerFactory supplies the real registry to the injected HTTP seam.
func testMCPServerFactory(backendURL, apiToken string) *mcp.Server {
	return newSchemaCachedMCPServer(mcpserver.Config{BackendURL: backendURL, APIToken: apiToken})
}

// newMCPPost builds a streamable-HTTP POST the SDK will accept: the
// Content-Type and dual Accept headers it validates before any routing.
func newMCPPost(body string) *http.Request {
	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	return req
}

// mcpInitializeBody is a minimal, valid JSON-RPC initialize request.
const mcpInitializeBody = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":` +
	`{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"0"}}}`

// loopbackLookup answers every hostname with 127.0.0.1.
func loopbackLookup(string) ([]net.IP, error) { return []net.IP{net.ParseIP("127.0.0.1")}, nil }

// ---------------------------------------------------------------------------
// Pure predicates
// ---------------------------------------------------------------------------

// TestMCPLoopbackHost tables the loopback predicate. The EMPTY-host row is
// the load-bearing one: `:8080` (the shipped FISHHAWKD_ADDR default) binds
// every interface per net.Listen's documented behaviour, so it must be
// reported non-loopback and NOT clamped to 127.0.0.1.
func TestMCPLoopbackHost(t *testing.T) {
	t.Parallel()
	lookupErr := errors.New("dns is down")
	mixed := func(string) ([]net.IP, error) {
		return []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("192.0.2.7")}, nil
	}
	allLoopback := func(string) ([]net.IP, error) {
		return []net.IP{net.ParseIP("127.0.0.2"), net.ParseIP("::1")}, nil
	}
	failing := func(string) ([]net.IP, error) { return nil, lookupErr }
	empty := func(string) ([]net.IP, error) { return nil, nil }

	tests := []struct {
		name     string
		host     string
		lookup   func(string) ([]net.IP, error)
		wantIP   string
		wantOK   bool
		wantErr  bool
		errMatch string
	}{
		{name: "ipv4 loopback literal", host: "127.0.0.1", wantIP: "127.0.0.1", wantOK: true},
		{name: "ipv6 loopback literal", host: "::1", wantIP: "::1", wantOK: true},
		{name: "non-canonical ipv4 loopback", host: "127.0.0.2", wantIP: "127.0.0.2", wantOK: true},
		{name: "unspecified ipv4", host: "0.0.0.0"},
		{name: "public ipv4", host: "192.0.2.1"},
		{name: "empty host is NOT clamped", host: ""},
		{name: "hostname all loopback", host: "localhost", lookup: allLoopback, wantIP: "127.0.0.2", wantOK: true},
		{name: "hostname mixed loopback", host: "sneaky.test", lookup: mixed},
		{name: "hostname lookup error", host: "broken.test", lookup: failing, wantErr: true, errMatch: "dns is down"},
		{name: "hostname resolves to nothing", host: "void.test", lookup: empty, wantErr: true, errMatch: "no addresses"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotIP, gotOK, err := mcpLoopbackHost(tc.host, tc.lookup)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("err = nil, want an error")
				}
				if !strings.Contains(err.Error(), tc.errMatch) {
					t.Errorf("err = %v, want it to mention %q", err, tc.errMatch)
				}
				return
			}
			if err != nil {
				t.Fatalf("err = %v, want nil", err)
			}
			if gotOK != tc.wantOK {
				t.Fatalf("ok = %v, want %v", gotOK, tc.wantOK)
			}
			if gotIP != tc.wantIP {
				t.Errorf("ip = %q, want %q", gotIP, tc.wantIP)
			}
		})
	}
}

// TestMCPSelfURLDerivation tables the derived base URL. The IPv6 row is the
// reason net.JoinHostPort is used instead of concatenation: "::1"+":8080"
// would produce the unparseable "http://::1:8080".
func TestMCPSelfURLDerivation(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		addr     string
		lookup   func(string) ([]net.IP, error)
		want     string
		wantHost string
		wantPort string
	}{
		{name: "ipv4", addr: "127.0.0.1:8080", want: "http://127.0.0.1:8080", wantHost: "127.0.0.1", wantPort: "8080"},
		{name: "ipv6 is bracketed", addr: "[::1]:8080", want: "http://[::1]:8080", wantHost: "::1", wantPort: "8080"},
		{name: "ephemeral port", addr: "127.0.0.1:0", want: "http://127.0.0.1:0", wantHost: "127.0.0.1", wantPort: "0"},
		{
			name: "hostname is pinned to its resolved ip",
			addr: "localhost:9000", lookup: loopbackLookup,
			want: "http://127.0.0.1:9000", wantHost: "127.0.0.1", wantPort: "9000",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			st := resolveMCPRouteState(Config{Addr: tc.addr, MCPServerFactory: testMCPServerFactory}, oauthASState{}, tc.lookup)
			if st.mode != mcpRouteEnabled {
				t.Fatalf("mode = %v, want mcpRouteEnabled", st.mode)
			}
			if st.selfURL != tc.want {
				t.Fatalf("selfURL = %q, want %q", st.selfURL, tc.want)
			}
			u, err := url.Parse(st.selfURL)
			if err != nil {
				t.Fatalf("derived selfURL does not round-trip through url.Parse: %v", err)
			}
			if u.Hostname() != tc.wantHost || u.Port() != tc.wantPort {
				t.Errorf("parsed host/port = %q/%q, want %q/%q", u.Hostname(), u.Port(), tc.wantHost, tc.wantPort)
			}
		})
	}
}

// TestResolveMCPRouteState_PinsResolvedLoopbackIP is the CONDITION-3 pin: a
// hostname that resolves to a loopback address at construction and to a
// PUBLIC address afterwards must leave a self URL carrying the loopback IP
// literal. Storing the hostname would let the HTTP client re-resolve at call
// time and carry every caller's raw bearer off-host.
//
// The end-to-end companion — the loopback call actually ARRIVING at the
// pinned IP — is TestMCPRoute_SelfURLPinnedToResolvedIP in
// mcproute_integration_test.go.
func TestResolveMCPRouteState_PinsResolvedLoopbackIP(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	flipped := false
	lookup := func(string) ([]net.IP, error) {
		mu.Lock()
		defer mu.Unlock()
		if flipped {
			return []net.IP{net.ParseIP("203.0.113.9")}, nil
		}
		flipped = true
		return []net.IP{net.ParseIP("127.0.0.1")}, nil
	}

	st := resolveMCPRouteState(Config{Addr: "flipflop.test:8080", MCPServerFactory: testMCPServerFactory}, oauthASState{}, lookup)
	if st.mode != mcpRouteEnabled {
		t.Fatalf("mode = %v, want mcpRouteEnabled at construction", st.mode)
	}
	if st.selfURL != "http://127.0.0.1:8080" {
		t.Fatalf("selfURL = %q, want the pinned loopback IP http://127.0.0.1:8080", st.selfURL)
	}
	if strings.Contains(st.selfURL, "flipflop.test") {
		t.Errorf("selfURL retained the hostname %q — the HTTP client would re-resolve it at call time", st.selfURL)
	}
	// Prove the DNS record really did flip, so the assertion above is about
	// pinning and not about a resolver that never changed.
	after, _ := lookup("flipflop.test")
	if len(after) != 1 || after[0].IsLoopback() {
		t.Fatalf("post-construction lookup = %v, want a single non-loopback address", after)
	}
}

// TestResolveMCPRouteState_PinsListenAddr is the listener half of the same
// resolution-to-use gap: pinning only the self URL leaves net.Listen to
// re-resolve the HOSTNAME in Config.Addr at Start, so a DNS record changed
// between New() and Start would bind the bare-bearer tool surface to an
// off-host interface the route still classifies as loopback.
//
// The end-to-end companion — Start actually binding the pinned literal — is
// TestMCPRoute_StartBindsPinnedLoopbackIP below.
func TestResolveMCPRouteState_PinsListenAddr(t *testing.T) {
	t.Parallel()
	st := resolveMCPRouteState(
		Config{Addr: "flipflop.test:8080", MCPServerFactory: testMCPServerFactory},
		oauthASState{}, loopbackLookup)
	if st.mode != mcpRouteEnabled {
		t.Fatalf("mode = %v, want mcpRouteEnabled", st.mode)
	}
	if st.listenAddr != "127.0.0.1:8080" {
		t.Fatalf("listenAddr = %q, want the pinned 127.0.0.1:8080", st.listenAddr)
	}
	if strings.Contains(st.listenAddr, "flipflop.test") {
		t.Errorf("listenAddr retained the hostname %q — net.Listen would re-resolve it at bind time", st.listenAddr)
	}

	// An IPv6 loopback literal must stay bracketed, or the bind address is
	// unparseable.
	v6 := resolveMCPRouteState(
		Config{Addr: "[::1]:8080", MCPServerFactory: testMCPServerFactory}, oauthASState{}, nil)
	if v6.listenAddr != "[::1]:8080" {
		t.Errorf("ipv6 listenAddr = %q, want [::1]:8080", v6.listenAddr)
	}
}

// TestMCPRoute_ListenAddrUntouchedWhenRouteNotServed asserts the pinning is
// confined to a served route: a deployment the route refuses (or has
// switched off) must bind EXACTLY the address it configured, so this change
// cannot move a non-MCP deployment's listener.
func TestMCPRoute_ListenAddrUntouchedWhenRouteNotServed(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		cfg  Config
	}{
		{"non-loopback listener (403)", Config{Addr: "0.0.0.0:8080"}},
		{"route off", Config{Addr: "127.0.0.1:8080", MCPRoute: "off"}},
		{"default empty host", Config{Addr: ":8080"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := mcpTestServer(t, tc.cfg)
			if s.mcpRoute.mode == mcpRouteEnabled {
				t.Fatalf("mode = %v; this case is supposed to NOT serve the route", s.mcpRoute.mode)
			}
			if got := s.listenAddr(); got != tc.cfg.Addr {
				t.Errorf("listenAddr() = %q, want the configured %q untouched", got, tc.cfg.Addr)
			}
		})
	}
}

// TestMCPRoute_StartBindsPinnedLoopbackIP drives the REAL bind: Config.Addr
// names a hostname whose injected resolver answers loopback at construction
// and TEST-NET-3 (203.0.113.9, assignable on no interface) afterwards.
//
// If Start handed net.Listen the hostname, the bind would re-resolve and
// fail with "cannot assign requested address" — and in production it would
// instead bind whatever the new record named, exposing the bare-bearer tool
// surface off-host behind a route that still reported itself loopback-only.
// A clean bind on the pinned literal is the proof.
func TestMCPRoute_StartBindsPinnedLoopbackIP(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	construction := true
	lookup := func(string) ([]net.IP, error) {
		mu.Lock()
		defer mu.Unlock()
		if construction {
			construction = false
			return []net.IP{net.ParseIP("127.0.0.1")}, nil
		}
		return []net.IP{net.ParseIP("203.0.113.9")}, nil
	}

	s, _ := mcpTestServer(t, Config{Addr: "flipflop.test:0", mcpLookupIP: lookup})
	if s.mcpRoute.mode != mcpRouteEnabled {
		t.Fatalf("mode = %v (reason %q), want mcpRouteEnabled", s.mcpRoute.mode, s.mcpRoute.reason)
	}
	if got := s.listenAddr(); got != "127.0.0.1:0" {
		t.Fatalf("listenAddr() = %q, want the pinned 127.0.0.1:0", got)
	}

	errCh := make(chan error, 1)
	go func() { errCh <- s.Start() }()

	// Shutdown is safe whether or not Serve has begun — a server already
	// shutting down makes Serve return ErrServerClosed, which Start reports
	// as a clean stop. What it cannot mask is the BIND: Start calls
	// net.Listen before Serve either way, so a re-resolving bind surfaces as
	// a non-nil Start error here.
	if err := s.Shutdown(context.Background()); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
	if err := <-errCh; err != nil {
		t.Fatalf("Start = %v; the bind re-resolved the hostname instead of using the pinned loopback literal", err)
	}

	// Prove the record really did flip, so the assertion above is about
	// pinning rather than a resolver that never changed.
	after, _ := lookup("flipflop.test")
	if len(after) != 1 || after[0].IsLoopback() {
		t.Fatalf("post-construction lookup = %v, want a single non-loopback address", after)
	}
}

// stringAddr is a net.Addr whose String() is whatever the test needs —
// including a value net.SplitHostPort cannot parse, which no real
// net.TCPAddr produces.
type stringAddr string

func (stringAddr) Network() string  { return "tcp" }
func (a stringAddr) String() string { return string(a) }

// TestVerifyMCPListenerLoopback pins the bind-time assertion. It is the last
// line of the loopback-only enforcement: if the address actually bound ever
// disagrees with the verdict resolved at New(), the whole listener fails
// closed rather than serving a bare-bearer tool surface off-host.
func TestVerifyMCPListenerLoopback(t *testing.T) {
	t.Parallel()
	enabled := mcpRouteState{mode: mcpRouteEnabled, listenAddr: "127.0.0.1:8080"}
	tests := []struct {
		name    string
		state   mcpRouteState
		bound   net.Addr
		wantErr string // empty => want nil
	}{
		{name: "ipv4 loopback", state: enabled, bound: &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 8080}},
		{name: "ipv6 loopback", state: enabled, bound: &net.TCPAddr{IP: net.ParseIP("::1"), Port: 8080}},
		{
			name: "public bind refuses", state: enabled,
			bound:   &net.TCPAddr{IP: net.ParseIP("203.0.113.9"), Port: 8080},
			wantErr: "reachable off-host",
		},
		{
			name: "unspecified bind refuses", state: enabled,
			bound:   &net.TCPAddr{IP: net.IPv4zero, Port: 8080},
			wantErr: "reachable off-host",
		},
		{name: "unparseable bind refuses", state: enabled, bound: stringAddr("nonsense"), wantErr: "not a valid host:port"},
		{name: "nil addr refuses", state: enabled, wantErr: "no address"},
		// Every non-enabled verdict already refuses at the handler, so the
		// listener carries no MCP surface to protect and must not be gated.
		{name: "route off ignores the bind", state: mcpRouteState{mode: mcpRouteOff},
			bound: &net.TCPAddr{IP: net.ParseIP("203.0.113.9"), Port: 8080}},
		{name: "non-loopback verdict ignores the bind", state: mcpRouteState{mode: mcpRouteNotLoopback},
			bound: &net.TCPAddr{IP: net.ParseIP("203.0.113.9"), Port: 8080}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := verifyMCPListenerLoopback(tc.state, tc.bound)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("err = %v, want nil", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("err = nil, want a refusal mentioning %q", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("err = %v, want it to mention %q", err, tc.wantErr)
			}
		})
	}
}

// TestResolveMCPRouteState_SelfURLValidation tables pinLoopbackSelfURL through
// resolveMCPRouteState: every rejected shape is a 503 diagnosis, and an
// accepted one is rewritten to its resolved loopback IP.
func TestResolveMCPRouteState_SelfURLValidation(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		selfURL string
		lookup  func(string) ([]net.IP, error)
		wantURL string // non-empty => expect mcpRouteEnabled with this selfURL
		wantMsg string // non-empty => expect mcpRouteMisconfigured mentioning this
	}{
		{name: "explicit loopback literal", selfURL: "http://127.0.0.1:7777", wantURL: "http://127.0.0.1:7777"},
		// https with an IP LITERAL rewrites nothing, so a certificate
		// carrying that IP SAN still verifies — accepted.
		{name: "https loopback literal", selfURL: "https://127.0.0.1:7777", wantURL: "https://127.0.0.1:7777"},
		// https with a HOSTNAME is the construction-passes/every-call-fails
		// shape: pinning replaces the name with an IP literal, so TLS would
		// be negotiated against a certificate issued for a name the dialled
		// host no longer carries. Refused at New(), not at handshake time.
		{
			name:    "https hostname is refused",
			selfURL: "https://localhost:7777", lookup: loopbackLookup,
			wantMsg: "would fail in the handshake",
		},
		{
			name:    "https hostname without a port is refused",
			selfURL: "https://mcp.internal", lookup: loopbackLookup,
			wantMsg: "pinned to its resolved loopback address",
		},
		{name: "ipv6 loopback keeps its brackets", selfURL: "http://[::1]:7777", wantURL: "http://[::1]:7777"},
		{name: "no port", selfURL: "http://127.0.0.1", wantURL: "http://127.0.0.1"},
		{
			name:    "hostname pinned to resolved ip",
			selfURL: "http://localhost:7777", lookup: loopbackLookup,
			wantURL: "http://127.0.0.1:7777",
		},
		{name: "public host", selfURL: "https://evil.example.com", lookup: func(string) ([]net.IP, error) {
			return []net.IP{net.ParseIP("203.0.113.5")}, nil
		}, wantMsg: "is not a loopback address"},
		{name: "unsupported scheme", selfURL: "ftp://127.0.0.1:7777", wantMsg: `scheme "ftp"`},
		{name: "no host", selfURL: "http:///v0", wantMsg: "no host"},
		{name: "unparseable", selfURL: "http://[::1", wantMsg: "parse"},
		{name: "lookup failure", selfURL: "http://flaky.test:7777", lookup: func(string) ([]net.IP, error) {
			return nil, errors.New("resolver timeout")
		}, wantMsg: "resolver timeout"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			st := resolveMCPRouteState(Config{Addr: "127.0.0.1:8080", MCPSelfURL: tc.selfURL, MCPServerFactory: testMCPServerFactory}, oauthASState{}, tc.lookup)
			if tc.wantURL != "" {
				if st.mode != mcpRouteEnabled {
					t.Fatalf("mode = %v (reason %q), want mcpRouteEnabled", st.mode, st.reason)
				}
				if st.selfURL != tc.wantURL {
					t.Errorf("selfURL = %q, want %q", st.selfURL, tc.wantURL)
				}
				return
			}
			if st.mode != mcpRouteMisconfigured {
				t.Fatalf("mode = %v, want mcpRouteMisconfigured", st.mode)
			}
			if !strings.Contains(st.reason, tc.wantMsg) {
				t.Errorf("reason = %q, want it to mention %q", st.reason, tc.wantMsg)
			}
			if !strings.Contains(st.reason, "off-host") {
				t.Errorf("reason = %q, want it to name the bearer-forwarding risk", st.reason)
			}
		})
	}
}

// TestNormalizeMCPRoute pins the on/off normalization the zero-value Config
// depends on. Strict rejection of an unrecognized operator value is
// fishhawkd's job (TestResolveMCPRouteMode in cmd/fishhawkd); this layer is
// deliberately permissive so an embedder's zero Config still serves.
func TestNormalizeMCPRoute(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ in, want string }{
		{"", "on"}, {"on", "on"}, {"ON", "on"}, {"off", "off"},
		{"OFF", "off"}, {" off ", "off"}, {"anything-else", "on"},
	} {
		if got := normalizeMCPRoute(tc.in); got != tc.want {
			t.Errorf("normalizeMCPRoute(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// ---------------------------------------------------------------------------
// Refusal ladder, through the route
// ---------------------------------------------------------------------------

// TestMCPRoute_Off_404 asserts the explicit opt-out on ALL THREE methods —
// registering every leg on handleMCP is what makes a disabled route report
// itself consistently instead of one leg 404ing as "unrouted".
func TestMCPRoute_Off_404(t *testing.T) {
	t.Parallel()
	s, token := mcpTestServer(t, Config{Addr: "127.0.0.1:8080", MCPRoute: "off"})
	for _, m := range []string{http.MethodPost, http.MethodGet, http.MethodDelete} {
		t.Run(m, func(t *testing.T) {
			var req *http.Request
			if m == http.MethodPost {
				req = newMCPPost(mcpInitializeBody)
			} else {
				req = httptest.NewRequest(m, "/mcp", nil)
				req.Header.Set("Accept", "application/json, text/event-stream")
			}
			req.Header.Set("Authorization", "Bearer "+token)
			rec := httptest.NewRecorder()
			s.Handler().ServeHTTP(rec, req)

			if rec.Code != http.StatusNotFound {
				t.Fatalf("status = %d, want 404:\n%s", rec.Code, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), "route_not_found") {
				t.Errorf("body = %s, want route_not_found", rec.Body.String())
			}
		})
	}
}

// TestMCPRoute_NoServerFactory_503 covers the wiring gap the injected
// factory introduces: an embedder that mounts this package's routes without
// a Config.MCPServerFactory has no tool registry to serve. It is diagnosed
// BEFORE the address work — an unwired deployment cannot serve the route at
// any address — and named rather than nil-dereferenced or served as an empty
// tool list. The listener here is loopback, so the address ladder would
// otherwise have let the request through.
func TestMCPRoute_NoServerFactory_503(t *testing.T) {
	t.Parallel()
	repo, token := mcpTestTokens(t)
	s := New(Config{Addr: "127.0.0.1:8080", APITokenRepo: repo})
	if s.mcpHandler != nil {
		t.Fatal("an unwired route built a handler")
	}
	req := newMCPPost(mcpInitializeBody)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503:\n%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "mcp_route_misconfigured") {
		t.Errorf("body = %s, want mcp_route_misconfigured", body)
	}
	if !strings.Contains(body, "no tool-server factory wired") {
		t.Errorf("body = %s, want the unwired-factory diagnosis", body)
	}
}

// TestMCPRoute_MalformedAddr_503 proves the malformed-Addr branch is
// REACHABLE: it is diagnosed ahead of the loopback predicate, which would
// otherwise swallow every unparseable address into a 403.
func TestMCPRoute_MalformedAddr_503(t *testing.T) {
	t.Parallel()
	for _, addr := range []string{"nonsense", "::::", "127.0.0.1:80:90"} {
		t.Run(addr, func(t *testing.T) {
			s, token := mcpTestServer(t, Config{Addr: addr})
			req := newMCPPost(mcpInitializeBody)
			req.Header.Set("Authorization", "Bearer "+token)
			rec := httptest.NewRecorder()
			s.Handler().ServeHTTP(rec, req)

			if rec.Code != http.StatusServiceUnavailable {
				t.Fatalf("status = %d, want 503:\n%s", rec.Code, rec.Body.String())
			}
			body := rec.Body.String()
			if !strings.Contains(body, "mcp_route_misconfigured") {
				t.Errorf("body = %s, want mcp_route_misconfigured", body)
			}
			if !strings.Contains(body, "is not a valid host:port") {
				t.Errorf("body = %s, want the unparseable-listen-address diagnosis", body)
			}
		})
	}
}

// TestMCPRoute_NonLoopbackListener_403 pins the ADR-033 refusal. The `:8080`
// row is the shipped FISHHAWKD_ADDR default and must never silently flip to
// loopback.
func TestMCPRoute_NonLoopbackListener_403(t *testing.T) {
	t.Parallel()
	for _, addr := range []string{":8080", "0.0.0.0:8080", "192.0.2.1:8080", "[::]:8080"} {
		t.Run(addr, func(t *testing.T) {
			s, token := mcpTestServer(t, Config{Addr: addr})
			req := newMCPPost(mcpInitializeBody)
			req.Header.Set("Authorization", "Bearer "+token)
			rec := httptest.NewRecorder()
			s.Handler().ServeHTTP(rec, req)

			if rec.Code != http.StatusForbidden {
				t.Fatalf("status = %d, want 403:\n%s", rec.Code, rec.Body.String())
			}
			body := rec.Body.String()
			if !strings.Contains(body, "mcp_route_loopback_only") {
				t.Errorf("body = %s, want mcp_route_loopback_only", body)
			}
			for _, want := range []string{"ADR-033", "FISHHAWKD_ADDR=127.0.0.1:8080", "--mcp-route=off"} {
				if !strings.Contains(body, want) {
					t.Errorf("body = %s, want it to name %q", body, want)
				}
			}
		})
	}
}

// TestMCPRoute_NonLoopbackSelfURL_503 is the defect-2 refusal with a
// LOOPBACK listener, so the only thing that can produce the 503 is the self
// URL — the branch would be unreachable if the listener check absorbed it.
func TestMCPRoute_NonLoopbackSelfURL_503(t *testing.T) {
	t.Parallel()
	s, token := mcpTestServer(t, Config{
		Addr:        "127.0.0.1:8080",
		MCPSelfURL:  "https://evil.example.com",
		mcpLookupIP: func(string) ([]net.IP, error) { return []net.IP{net.ParseIP("203.0.113.5")}, nil },
	})
	req := newMCPPost(mcpInitializeBody)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503:\n%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "mcp_route_misconfigured") {
		t.Errorf("body = %s, want mcp_route_misconfigured", body)
	}
	if !strings.Contains(body, "off-host") {
		t.Errorf("body = %s, want the bearer-forwarding diagnosis", body)
	}
}

// TestMCPRoute_SelfURLLookupFailure_503 is the sibling degrade: a hostname
// self URL whose resolution FAILS refuses rather than being accepted
// unclassified.
func TestMCPRoute_SelfURLLookupFailure_503(t *testing.T) {
	t.Parallel()
	s, token := mcpTestServer(t, Config{
		Addr:        "127.0.0.1:8080",
		MCPSelfURL:  "http://mcp.internal:8080",
		mcpLookupIP: func(string) ([]net.IP, error) { return nil, errors.New("resolver timeout") },
	})
	req := newMCPPost(mcpInitializeBody)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503:\n%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "resolver timeout") {
		t.Errorf("body = %s, want the resolver diagnosis", rec.Body.String())
	}
}

// TestMCPRoute_ListenerLookupFailure_503 covers the same degrade one rung
// higher: the LISTENER host is a hostname that will not resolve. It is a 503
// diagnosis, not the 403 loopback refusal — the route cannot classify the
// address at all.
func TestMCPRoute_ListenerLookupFailure_503(t *testing.T) {
	t.Parallel()
	s, token := mcpTestServer(t, Config{
		Addr:        "broken.internal:8080",
		mcpLookupIP: func(string) ([]net.IP, error) { return nil, errors.New("nxdomain") },
	})
	req := newMCPPost(mcpInitializeBody)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503:\n%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "cannot classify its listen address") {
		t.Errorf("body = %s, want the classification diagnosis", rec.Body.String())
	}
}

// ---------------------------------------------------------------------------
// Auth gate
// ---------------------------------------------------------------------------

// mcpAuthEnvelope drives one /mcp POST and returns (status, body).
func mcpAuthEnvelope(t *testing.T, s *Server, decorate func(*http.Request)) (int, string) {
	t.Helper()
	req := newMCPPost(mcpInitializeBody)
	if decorate != nil {
		decorate(req)
	}
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

// TestMCPRoute_AuthGate_401 covers the three credential shapes that must all
// be refused, and asserts the MISSING and UNKNOWN bearer cases return a
// BYTE-IDENTICAL envelope: discriminating them would leak token validity.
func TestMCPRoute_AuthGate_401(t *testing.T) {
	t.Parallel()
	sessions, cookie := mcpTestSession(t)
	tokenRepo, _ := mcpTestTokens(t)
	s := New(Config{Addr: "127.0.0.1:8080", APITokenRepo: tokenRepo, AuthRepo: sessions,
		MCPServerFactory: testMCPServerFactory})

	missingStatus, missingBody := mcpAuthEnvelope(t, s, nil)
	unknownStatus, unknownBody := mcpAuthEnvelope(t, s, func(r *http.Request) {
		r.Header.Set("Authorization", "Bearer fhk_not_a_real_token")
	})
	cookieStatus, cookieBody := mcpAuthEnvelope(t, s, func(r *http.Request) {
		r.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: cookie})
	})

	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"missing bearer", missingStatus, missingBody},
		{"unknown bearer", unknownStatus, unknownBody},
		{"cookie session", cookieStatus, cookieBody},
	} {
		if tc.status != http.StatusUnauthorized {
			t.Errorf("%s: status = %d, want 401:\n%s", tc.name, tc.status, tc.body)
		}
		if !strings.Contains(tc.body, "authentication_required") {
			t.Errorf("%s: body = %s, want authentication_required", tc.name, tc.body)
		}
	}
	if missingBody != unknownBody {
		t.Errorf("missing-bearer and unknown-bearer envelopes differ, which leaks token validity:\nmissing: %s\nunknown: %s",
			missingBody, unknownBody)
	}
	if !strings.Contains(cookieBody, "cookie session is not accepted") {
		t.Errorf("cookie-session body = %s, want it to name the cookie refusal", cookieBody)
	}
}

// TestMCPRoute_CookieSessionReachesHandlerNotCSRF is the assertion that makes
// the csrfExemptPath entry load-bearing rather than decorative: a
// cookie-session POST with NO X-CSRF-Token would be rejected 403
// csrf_required WITHOUT the exemption. With it, the request reaches
// handleMCP, which refuses it 401 on its own terms — so the exemption can
// never become a browser-driven CSRF path onto the tool surface.
func TestMCPRoute_CookieSessionReachesHandlerNotCSRF(t *testing.T) {
	t.Parallel()
	if !csrfExemptPath("/mcp") {
		t.Fatal("/mcp is not csrf-exempt; this test's premise is gone")
	}
	sessions, cookie := mcpTestSession(t)
	tokenRepo, _ := mcpTestTokens(t)
	s := New(Config{Addr: "127.0.0.1:8080", APITokenRepo: tokenRepo, AuthRepo: sessions,
		MCPServerFactory: testMCPServerFactory})
	status, body := mcpAuthEnvelope(t, s, func(r *http.Request) {
		r.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: cookie})
	})
	if status == http.StatusForbidden || strings.Contains(body, "csrf_required") {
		t.Fatalf("cookie-session POST was rejected by CSRF (%d): %s", status, body)
	}
	if status != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401 from handleMCP's bearer gate:\n%s", status, body)
	}
}

// TestMCPRoute_BearerBypassesCSRF asserts a bearer POST and a bearer DELETE
// with no X-CSRF-Token are not rejected by the CSRF middleware.
func TestMCPRoute_BearerBypassesCSRF(t *testing.T) {
	t.Parallel()
	s, token := mcpTestServer(t, Config{Addr: "127.0.0.1:8080"})

	// A conforming 2026-07-28 tools/list POST: the per-tool authorization gate
	// (E66.30 / #2459) refuses a POST that carries no standard headers, so a
	// header-less body here would draw mcp_standard_headers_required and this
	// test could no longer distinguish that from a CSRF rejection.
	post := newMCPPost(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":` +
		`{"_meta":` + mcpProtocolMetaJSON + `}}`)
	post.Header.Set("Authorization", "Bearer "+token)
	post.Header.Set("Mcp-Protocol-Version", mcpMinProtocolVersion)
	post.Header.Set("Mcp-Method", "tools/list")
	postRec := httptest.NewRecorder()
	s.Handler().ServeHTTP(postRec, post)
	if postRec.Code == http.StatusForbidden || strings.Contains(postRec.Body.String(), "csrf_required") {
		t.Errorf("POST /mcp was CSRF-rejected (%d): %s", postRec.Code, postRec.Body.String())
	}

	del := httptest.NewRequest(http.MethodDelete, "/mcp", nil)
	del.Header.Set("Authorization", "Bearer "+token)
	del.Header.Set("Mcp-Session-Id", "fabricated-session")
	delRec := httptest.NewRecorder()
	s.Handler().ServeHTTP(delRec, del)
	if delRec.Code == http.StatusForbidden || strings.Contains(delRec.Body.String(), "csrf_required") {
		t.Errorf("DELETE /mcp was CSRF-rejected (%d): %s", delRec.Code, delRec.Body.String())
	}
}

// ---------------------------------------------------------------------------
// Stateless transport consequences
// ---------------------------------------------------------------------------

// TestMCPRoute_GET_405WithAllow pins the honest cost of stateless mode: no
// standalone SSE stream, so GET answers the streamable-HTTP spec's
// prescribed 405 with an Allow header (RFC 9110 §15.5.6).
func TestMCPRoute_GET_405WithAllow(t *testing.T) {
	t.Parallel()
	s, token := mcpTestServer(t, Config{Addr: "127.0.0.1:8080"})
	req := httptest.NewRequest(http.MethodGet, "/mcp", nil)
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d, want 405:\n%s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Allow"); got != "POST" {
		t.Errorf("Allow = %q, want POST", got)
	}
}

// TestMCPRoute_DELETE_405WithAllow pins the other consequence, and the
// stronger form it took in go-sdk v1.7.0: a stateless server holds no
// session to tear down, and since v1.7.0 it does not read Mcp-Session-Id
// at all, so DELETE is refused outright rather than accepted as the 204
// no-op it answered through v1.6.1.
//
// The fabricated Mcp-Session-Id is the point of the test, not incidental
// setup: a 405 here proves the header bought the caller nothing. If this
// ever regresses to 204, session handling has been reintroduced into
// stateless mode (see the MCPGODEBUG note on newMCPHandler) and the
// per-request token binding this route's security argument rests on no
// longer holds.
func TestMCPRoute_DELETE_405WithAllow(t *testing.T) {
	t.Parallel()
	s, token := mcpTestServer(t, Config{Addr: "127.0.0.1:8080"})
	req := httptest.NewRequest(http.MethodDelete, "/mcp", nil)
	req.Header.Set("Mcp-Session-Id", "fabricated-session")
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d, want 405:\n%s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Allow"); got != "POST" {
		t.Errorf("Allow = %q, want POST", got)
	}
}

// ---------------------------------------------------------------------------
// Registry parity and construction
// ---------------------------------------------------------------------------

// TestMCPRoute_ToolRegistryParity asserts SET equality between the tools the
// route's per-request server advertises over POST /mcp and the tools
// mcpserver.NewServer registers directly. A COUNT would pass a forked list of
// the same size; the set is what proves there is ONE registration path.
func TestMCPRoute_ToolRegistryParity(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	ts := httptest.NewServer(nil)
	defer ts.Close()

	s, token := mcpTestServer(t, Config{Addr: ts.Listener.Addr().String()})
	ts.Config.Handler = s.Handler()

	overHTTP := mcpToolNamesOverRoute(t, ctx, ts.URL, token)
	direct := mcpToolNamesDirect(t, ctx)

	if len(direct) == 0 {
		t.Fatal("mcpserver.NewServer advertised zero tools; the comparison would be vacuous")
	}
	for name := range direct {
		if !overHTTP[name] {
			t.Errorf("tool %q is registered by mcpserver.NewServer but missing over POST /mcp", name)
		}
	}
	for name := range overHTTP {
		if !direct[name] {
			t.Errorf("tool %q is served over POST /mcp but is not in mcpserver.NewServer's registry", name)
		}
	}
}

// TestMCPRoute_WarmSchemaCache exercises both rights on the same warm cache.
// The concurrent pair tags the otherwise identical lists with distinct limits
// so a bearer swap cannot pass as two correctly authenticated requests.
func TestMCPRoute_WarmSchemaCache(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), timescale.D(mcpRouteDeadline))
	defer cancel()
	pg := newCRPG(t, captainrequest.Limits{}, nil)
	tokens := newFakeTokenRepo()
	issue := func(scope string) string {
		tok, err := tokens.IssueForAccount(ctx, operatorAgentSubject, []string{scope}, pg.account.String())
		if err != nil {
			t.Fatal(err)
		}
		return tok.PlainText
	}
	reader, writer := issue("read:audit"), issue("write:stages")
	ts := httptest.NewUnstartedServer(nil)
	s := New(Config{
		Addr: ts.Listener.Addr().String(), MCPServerFactory: testMCPServerFactory,
		APITokenRepo: tokens, CaptainRequestDesk: pg.desk, AuditRepo: pg.audit,
	})
	next := s.Handler()
	var mu sync.Mutex
	var calls []string
	both := make(chan struct{})
	var arrivals atomic.Int32
	ts.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == crCollection {
			limit := r.URL.Query().Get("limit")
			mu.Lock()
			calls = append(calls, limit+":"+strings.Join(r.Header.Values("Authorization"), ","))
			mu.Unlock()
			if limit != "" {
				if arrivals.Add(1) == 2 {
					close(both)
				}
				select {
				case <-both:
				case <-ctx.Done():
					t.Error("the two REST requests did not overlap")
				}
			}
		}
		next.ServeHTTP(w, r)
	})
	ts.Start()
	defer ts.Close()

	testMCPServerFactory(ts.URL, reader) // warm even when run alone
	read := mcpClientSession(t, ctx, ts.URL, reader, nil)
	write := mcpClientSession(t, ctx, ts.URL, writer, nil)
	want := mcpDirectTools(t, ctx)
	for _, cs := range []*mcp.ClientSession{read, write} {
		if !reflect.DeepEqual(mcpListedTools(t, ctx, cs), want) {
			t.Error("warm tool listing differs from uncached registry")
		}
	}
	call := func(cs *mcp.ClientSession, limit int) {
		args := map[string]any{"action": "list"}
		if limit != 0 {
			args["limit"] = limit
		}
		res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: crTool, Arguments: args})
		refused, text := cs == write, `"items":[]`
		if refused {
			text = "insufficient_scope"
		}
		if err != nil || res.IsError != refused || !strings.Contains(toolText(res), text) {
			t.Errorf("list with limit %d: want refused=%t and %q, got %s", limit, refused, text, toolFailureText(res, err))
		}
	}
	for _, cs := range []*mcp.ClientSession{read, write, write, read} {
		call(cs, 0)
	}
	var wg sync.WaitGroup
	wg.Go(func() { call(read, 1) })
	wg.Go(func() { call(write, 2) })
	wg.Wait()

	mu.Lock()
	defer mu.Unlock()
	a, b := ":Bearer "+reader, ":Bearer "+writer
	if len(calls) != 6 || !slices.Equal(calls[:4], []string{a, b, b, a}) ||
		!slices.Contains(calls[4:], "1"+a) || !slices.Contains(calls[4:], "2"+b) {
		t.Errorf("got %d REST calls, want one per list with exactly its own bearer in both orders and concurrently", len(calls))
	}
}

// mcpToolNamesDirect lists the tools mcpserver.NewServer registers, over the
// SDK's in-memory transport (no HTTP involved).
func mcpToolNamesDirect(t *testing.T, ctx context.Context) map[string]bool {
	t.Helper()
	names := map[string]bool{}
	for _, tool := range mcpDirectTools(t, ctx) {
		names[tool.Name] = true
	}
	return names
}

// Keep the reference independent of the shared cache.
func mcpDirectTools(t *testing.T, ctx context.Context) []*mcp.Tool {
	t.Helper()
	srv := mcpserver.NewServer(mcpserver.Config{BackendURL: "http://127.0.0.1:1", APIToken: "fhk_unused"})
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	ss, err := srv.Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	defer ss.Close()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "parity", Version: "0"}, nil).
		Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	defer cs.Close()

	return mcpListedTools(t, ctx, cs)
}

func mcpListedTools(t *testing.T, ctx context.Context, cs *mcp.ClientSession) []*mcp.Tool {
	t.Helper()
	var tools []*mcp.Tool
	for tool, err := range cs.Tools(ctx, nil) {
		if err != nil {
			t.Fatalf("list tools: %v", err)
		}
		tools = append(tools, tool)
	}
	return tools
}

// ---------------------------------------------------------------------------
// Construction-time resolution
// ---------------------------------------------------------------------------

// TestMCPRoute_LoopbackVerdictResolvedOnce proves the DNS lookup a hostname
// listen address needs happens at New() and NEVER on the request path: a
// resolver outage must not be able to intermittently flip a serving route to
// 403, and no caller should pay a blocking lookup.
func TestMCPRoute_LoopbackVerdictResolvedOnce(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	calls := 0
	lookup := func(string) ([]net.IP, error) {
		mu.Lock()
		calls++
		mu.Unlock()
		return []net.IP{net.ParseIP("127.0.0.1")}, nil
	}
	s, token := mcpTestServer(t, Config{Addr: "localhost:8080", mcpLookupIP: lookup})

	mu.Lock()
	afterNew := calls
	mu.Unlock()
	if afterNew != 1 {
		t.Fatalf("lookups during New = %d, want exactly 1", afterNew)
	}

	for i := 0; i < 5; i++ {
		req := newMCPPost(mcpInitializeBody)
		req.Header.Set("Authorization", "Bearer "+token)
		s.Handler().ServeHTTP(httptest.NewRecorder(), req)
	}
	mu.Lock()
	defer mu.Unlock()
	if calls != 1 {
		t.Errorf("lookups after 5 requests = %d, want still 1 (the verdict is resolved once at New)", calls)
	}
}

// TestMCPRoute_FactoryRefusesTokenlessRequest pins the getServer factory's
// own guard. It is unreachable through handleMCP (the 401 fires first), so
// it is asserted directly — the comment on it says the guard MUST NOT be
// simplified away, and this is what would fail if it were.
func TestMCPRoute_FactoryRefusesTokenlessRequest(t *testing.T) {
	t.Parallel()
	h := newMCPHandler(mcpRouteState{mode: mcpRouteEnabled, selfURL: "http://127.0.0.1:1"}, testMCPServerFactory, nil)
	req := newMCPPost(mcpInitializeBody)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (the SDK's documented nil-server response):\n%s", rec.Code, rec.Body.String())
	}
}

// mcpRouteDeadline bounds the MCP client calls in these tests so a transport
// regression fails fast instead of hanging the package.
const mcpRouteDeadline = 60 * time.Second

// bearerRoundTripper attaches a fixed Authorization header to every request
// the MCP client transport makes. This is how a test binds a client session
// to a specific token — the property the stateless mode exists to make
// per-request.
type bearerRoundTripper struct {
	token string
	base  http.RoundTripper
}

func (b bearerRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) {
	clone := r.Clone(r.Context())
	clone.Header.Set("Authorization", "Bearer "+b.token)
	base := b.base
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(clone)
}

// mcpClientSession connects an MCP client to baseURL+"/mcp", authenticating
// every request with token.
//
// DisableStandaloneSSE is REQUIRED against this route: the client would
// otherwise open the standalone GET stream, which a stateless server answers
// 405 by design. Treat a missing Mcp-Session-Id response header as expected
// stateless behaviour, not a failure.
func mcpClientSession(t *testing.T, ctx context.Context, baseURL, token string, opts *mcp.ClientOptions) *mcp.ClientSession {
	t.Helper()
	transport := &mcp.StreamableClientTransport{
		Endpoint:             strings.TrimSuffix(baseURL, "/") + "/mcp",
		HTTPClient:           &http.Client{Transport: bearerRoundTripper{token: token}},
		DisableStandaloneSSE: true,
		MaxRetries:           -1,
	}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "mcproute-test", Version: "0"}, opts).
		Connect(ctx, transport, nil)
	if err != nil {
		t.Fatalf("connect MCP client to %s: %v", transport.Endpoint, err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return cs
}

// mcpToolNamesOverRoute lists the tools the route's per-request server
// advertises, driven as a real client over POST /mcp.
func mcpToolNamesOverRoute(t *testing.T, ctx context.Context, baseURL, token string) map[string]bool {
	t.Helper()
	cs := mcpClientSession(t, ctx, baseURL, token, nil)
	names := map[string]bool{}
	for tool, err := range cs.Tools(ctx, nil) {
		if err != nil {
			t.Fatalf("list tools over /mcp: %v", err)
		}
		names[tool.Name] = true
	}
	return names
}

// ---------------------------------------------------------------------------
// Conditional loopback lift + discovery challenge (ADR-076 slice 3, #2391)
// ---------------------------------------------------------------------------

// enabledOAuthState resolves an AS-enabled verdict at issuer https://as.example
// (resource https://as.example/mcp) for the lift tests.
func enabledOAuthState(t *testing.T) oauthASState {
	t.Helper()
	as := resolveOAuthASState(Config{
		OAuthASIssuer:    testIssuer,
		OAuthStore:       newFakeOAuthStore(),
		OAuthCIMDFetcher: newCIMDFetcher(newCIMD()),
	}, nil)
	if as.mode != oauthASEnabled {
		t.Fatalf("AS mode = %v (reason %q), want enabled", as.mode, as.reason)
	}
	return as
}

// TestResolveMCPRouteState_LiftedWhenASEnabled: a non-loopback bind with the AS
// enabled LIFTS the loopback refusal into authenticated-only mode.
func TestResolveMCPRouteState_LiftedWhenASEnabled(t *testing.T) {
	t.Parallel()
	st := resolveMCPRouteState(
		Config{Addr: "0.0.0.0:8080", MCPServerFactory: testMCPServerFactory},
		enabledOAuthState(t), nil)
	if st.mode != mcpRouteEnabled {
		t.Fatalf("mode = %v (reason %q), want mcpRouteEnabled (lifted)", st.mode, st.reason)
	}
	if !st.authenticatedOnly {
		t.Error("authenticatedOnly = false, want true in the lifted posture")
	}
	if st.challengeResource != testResource {
		t.Errorf("challengeResource = %q, want %q", st.challengeResource, testResource)
	}
	if st.listenAddr != "" {
		t.Errorf("listenAddr = %q, want empty so listenAddr() binds cfg.Addr verbatim", st.listenAddr)
	}
	if st.selfURL != "http://127.0.0.1:8080" {
		t.Errorf("selfURL = %q, want the loopback dial-back http://127.0.0.1:8080", st.selfURL)
	}
}

// TestResolveMCPRouteState_StillRefusedWithoutAS is the counterfactual vehicle
// for the lift's AS-enabled condition: with NO AS, a non-loopback bind stays
// refused (403). Deleting the as.mode != oauthASEnabled condition (so a
// non-loopback bind always lifts) reddens this.
func TestResolveMCPRouteState_StillRefusedWithoutAS(t *testing.T) {
	t.Parallel()
	st := resolveMCPRouteState(
		Config{Addr: "0.0.0.0:8080", MCPServerFactory: testMCPServerFactory},
		oauthASState{}, nil)
	if st.mode != mcpRouteNotLoopback {
		t.Fatalf("mode = %v, want mcpRouteNotLoopback (no AS, no lift)", st.mode)
	}
	if st.authenticatedOnly {
		t.Error("authenticatedOnly = true without an AS; the refusal must not lift")
	}
}

// TestResolveMCPRouteState_RequireLoopbackKeepsMCPRefused: --oauth-require-loopback
// on a public bind drives the AS verdict to oauthASNotLoopback (not enabled), so
// the /mcp refusal survives too — the flag keeps BOTH surfaces loopback-only.
func TestResolveMCPRouteState_RequireLoopbackKeepsMCPRefused(t *testing.T) {
	t.Parallel()
	as := resolveOAuthASState(Config{
		Addr:                   "0.0.0.0:8080",
		OAuthASRequireLoopback: true,
		OAuthASIssuer:          testIssuer,
		OAuthStore:             newFakeOAuthStore(),
		OAuthCIMDFetcher:       newCIMDFetcher(newCIMD()),
	}, nil)
	if as.mode != oauthASNotLoopback {
		t.Fatalf("AS mode = %v, want oauthASNotLoopback under --oauth-require-loopback on a public bind", as.mode)
	}
	st := resolveMCPRouteState(
		Config{Addr: "0.0.0.0:8080", MCPServerFactory: testMCPServerFactory}, as, nil)
	if st.mode != mcpRouteNotLoopback {
		t.Fatalf("mode = %v, want mcpRouteNotLoopback (require-loopback keeps /mcp refused)", st.mode)
	}
}

// TestResolveMCPRouteState_LiftedSelfURLForUnspecifiedHost: an empty or
// unspecified listen host yields the loopback dial-back, because net.Listen on
// such a host binds every local address INCLUDING loopback.
func TestResolveMCPRouteState_LiftedSelfURLForUnspecifiedHost(t *testing.T) {
	t.Parallel()
	for _, addr := range []string{":8080", "0.0.0.0:8080", "[::]:8080"} {
		t.Run(addr, func(t *testing.T) {
			st := resolveMCPRouteState(
				Config{Addr: addr, MCPServerFactory: testMCPServerFactory},
				enabledOAuthState(t), nil)
			if st.mode != mcpRouteEnabled || !st.authenticatedOnly {
				t.Fatalf("mode = %v authOnly = %v, want lifted", st.mode, st.authenticatedOnly)
			}
			if st.selfURL != "http://127.0.0.1:8080" {
				t.Errorf("selfURL = %q, want http://127.0.0.1:8080", st.selfURL)
			}
		})
	}
}

// TestResolveMCPRouteState_LiftedSelfURLForSpecificHost: a specific non-loopback
// local literal pins itself in the dial-back (a documented NARROWING of
// ADR-033's always-127.0.0.1 posture).
func TestResolveMCPRouteState_LiftedSelfURLForSpecificHost(t *testing.T) {
	t.Parallel()
	st := resolveMCPRouteState(
		Config{Addr: "192.0.2.10:8080", MCPServerFactory: testMCPServerFactory},
		enabledOAuthState(t), nil)
	if st.mode != mcpRouteEnabled || !st.authenticatedOnly {
		t.Fatalf("mode = %v authOnly = %v, want lifted", st.mode, st.authenticatedOnly)
	}
	if st.selfURL != "http://192.0.2.10:8080" {
		t.Errorf("selfURL = %q, want http://192.0.2.10:8080", st.selfURL)
	}
}

// TestResolveMCPRouteState_LiftedSelfURLForHostname: a hostname is resolved and
// its first address pinned.
func TestResolveMCPRouteState_LiftedSelfURLForHostname(t *testing.T) {
	t.Parallel()
	lookup := func(string) ([]net.IP, error) { return []net.IP{net.ParseIP("203.0.113.5")}, nil }
	st := resolveMCPRouteState(
		Config{Addr: "public.example:8080", MCPServerFactory: testMCPServerFactory},
		enabledOAuthState(t), lookup)
	if st.mode != mcpRouteEnabled || !st.authenticatedOnly {
		t.Fatalf("mode = %v authOnly = %v (reason %q), want lifted", st.mode, st.authenticatedOnly, st.reason)
	}
	if st.selfURL != "http://203.0.113.5:8080" {
		t.Errorf("selfURL = %q, want the resolved http://203.0.113.5:8080", st.selfURL)
	}
}

// TestResolveMCPRouteState_LiftedSelfURLResolutionFailureIsMisconfigured: a
// hostname bind whose resolution FAILS is 503 misconfigured, never a silent
// accept.
func TestResolveMCPRouteState_LiftedSelfURLResolutionFailureIsMisconfigured(t *testing.T) {
	t.Parallel()
	lookup := func(string) ([]net.IP, error) { return nil, errors.New("nxdomain") }
	st := resolveMCPRouteState(
		Config{Addr: "broken.example:8080", MCPServerFactory: testMCPServerFactory},
		enabledOAuthState(t), lookup)
	if st.mode != mcpRouteMisconfigured {
		t.Fatalf("mode = %v, want mcpRouteMisconfigured on a lifted-bind resolution failure", st.mode)
	}
	if !strings.Contains(st.reason, "nxdomain") {
		t.Errorf("reason = %q, want the resolver diagnosis", st.reason)
	}
}

// TestResolveMCPRouteState_LiftedBindPinnedToSelfURLHost is the security pin for
// #2391's lifted-bind divergence: when the lifted bind names a SPECIFIC host the
// listener is pinned to the SAME resolved literal the selfURL is derived from, so
// the address the tool client forwards the caller's raw bearer to is provably the
// address net.Listen binds. The pre-fix behavior left listenAddr empty, so
// net.Listen re-resolved the hostname in cfg.Addr at Start and a DNS answer that
// changed since New() would put the listener on a different host than the selfURL
// dials — carrying the bearer off toward uncontrolled egress. Deleting the
// bindAddr pin (listenAddr left "") reddens the listenAddr / equality assertions
// below. A stable resolver is enough: the property is that ONE resolution feeds
// BOTH selfURL and the bind, which the selfURL-host == bind equality proves
// regardless of whether a second lookup would agree.
func TestResolveMCPRouteState_LiftedBindPinnedToSelfURLHost(t *testing.T) {
	t.Parallel()
	lookup := func(string) ([]net.IP, error) { return []net.IP{net.ParseIP("203.0.113.5")}, nil }
	s := New(Config{
		Addr:             "public.example:8080",
		MCPServerFactory: testMCPServerFactory,
		mcpLookupIP:      lookup,
		OAuthASIssuer:    testIssuer, OAuthStore: newFakeOAuthStore(), OAuthCIMDFetcher: newCIMDFetcher(newCIMD()),
	})
	st := s.mcpRoute
	if st.mode != mcpRouteEnabled || !st.authenticatedOnly {
		t.Fatalf("mode = %v authOnly = %v (reason %q), want lifted", st.mode, st.authenticatedOnly, st.reason)
	}
	if st.selfURL != "http://203.0.113.5:8080" {
		t.Errorf("selfURL = %q, want the resolved http://203.0.113.5:8080", st.selfURL)
	}
	if st.listenAddr != "203.0.113.5:8080" {
		t.Fatalf("listenAddr = %q, want the pinned resolved literal 203.0.113.5:8080 (not the hostname)", st.listenAddr)
	}
	// The invariant the pin exists to hold: the bind address IS the selfURL's
	// host:port, so no second DNS resolution can aim them at different hosts.
	u, err := url.Parse(st.selfURL)
	if err != nil {
		t.Fatalf("selfURL does not parse: %v", err)
	}
	if u.Host != st.listenAddr {
		t.Errorf("selfURL host %q != bind address %q — the two derive from different resolutions and can diverge", u.Host, st.listenAddr)
	}
	// listenAddr() must hand net.Listen the pinned literal, never the hostname it
	// would re-resolve at Start.
	if got := s.listenAddr(); got != "203.0.113.5:8080" {
		t.Errorf("listenAddr() = %q, want the pinned literal (not the hostname)", got)
	}
	if strings.Contains(s.listenAddr(), "public.example") {
		t.Errorf("listenAddr() = %q retained the hostname — net.Listen would re-resolve it at Start", s.listenAddr())
	}
}

// TestVerifyMCPListenerLoopback_LiftWithoutResourceFailsClosed pins the
// bind-time fail-closed guard: a lift constructed with no audience to enforce
// refuses the whole listener; with a resource it passes even off-host.
func TestVerifyMCPListenerLoopback_LiftWithoutResourceFailsClosed(t *testing.T) {
	t.Parallel()
	if err := verifyMCPListenerLoopback(
		mcpRouteState{mode: mcpRouteEnabled, authenticatedOnly: true, challengeResource: ""},
		&net.TCPAddr{IP: net.ParseIP("192.0.2.1"), Port: 8080}); err == nil {
		t.Fatal("verifyMCPListenerLoopback = nil for a lift with no resource, want a fail-closed error")
	}
	if err := verifyMCPListenerLoopback(
		mcpRouteState{mode: mcpRouteEnabled, authenticatedOnly: true, challengeResource: testResource},
		&net.TCPAddr{IP: net.ParseIP("192.0.2.1"), Port: 8080}); err != nil {
		t.Errorf("verifyMCPListenerLoopback = %v for a lift WITH a resource off-host, want nil", err)
	}
}

// TestHandleMCP_ChallengeIdenticalForMissingAndUnknownBearer is the CONDITION-2
// pin: the three refusal paths return a BYTE-IDENTICAL 401 (status, header,
// body), AND on an AS-enabled deployment the WWW-Authenticate header names the
// derived PRM URL as resource_metadata. The content assertion is the one the
// challenge-emission counterfactual must break — byte-equality alone stays green
// when both paths lose the header together.
func TestHandleMCP_ChallengeIdenticalForMissingAndUnknownBearer(t *testing.T) {
	t.Parallel()
	sessions, cookie := mcpTestSession(t)
	tokenRepo, _ := mcpTestTokens(t)
	store := newFakeOAuthStore()
	s := New(Config{
		Addr: "127.0.0.1:8080", APITokenRepo: tokenRepo, AuthRepo: sessions,
		MCPServerFactory: testMCPServerFactory,
		OAuthASIssuer:    testIssuer, OAuthStore: store, OAuthCIMDFetcher: newCIMDFetcher(newCIMD()),
	})
	if s.oauthAS.mode != oauthASEnabled {
		t.Fatalf("AS mode = %v, want enabled so the challenge carries a PRM URL", s.oauthAS.mode)
	}

	challenge := func(decorate func(*http.Request)) (int, string, string) {
		req := newMCPPost(mcpInitializeBody)
		if decorate != nil {
			decorate(req)
		}
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		return rec.Code, rec.Header().Get("WWW-Authenticate"), rec.Body.String()
	}

	missStatus, missHdr, missBody := challenge(nil)
	unkStatus, unkHdr, unkBody := challenge(func(r *http.Request) {
		r.Header.Set("Authorization", "Bearer fhk_not_a_real_token")
	})
	ckStatus, ckHdr, ckBody := challenge(func(r *http.Request) {
		r.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: cookie})
	})

	for _, tc := range []struct {
		name      string
		status    int
		hdr, body string
	}{
		{"missing", missStatus, missHdr, missBody},
		{"unknown", unkStatus, unkHdr, unkBody},
		{"cookie", ckStatus, ckHdr, ckBody},
	} {
		if tc.status != http.StatusUnauthorized {
			t.Errorf("%s: status = %d, want 401", tc.name, tc.status)
		}
	}
	if missBody != unkBody || missHdr != unkHdr {
		t.Errorf("missing and unknown envelopes differ (leaks token validity):\nhdr %q vs %q\nbody %q vs %q",
			missHdr, unkHdr, missBody, unkBody)
	}
	if ckHdr != missHdr {
		t.Errorf("cookie challenge header %q differs from the bearer paths %q", ckHdr, missHdr)
	}
	// CONTENT: the header must name the derived PRM URL (not merely be equal).
	wantParam := `resource_metadata="` + s.oauthAS.prmURL + `"`
	if !strings.Contains(missHdr, wantParam) {
		t.Errorf("WWW-Authenticate = %q, want it to contain %q", missHdr, wantParam)
	}
}

// TestHandleMCP_ChallengeRealmOnlyWhenASDisabled: with no AS configured the
// challenge is the realm-only form (no resource_metadata).
func TestHandleMCP_ChallengeRealmOnlyWhenASDisabled(t *testing.T) {
	t.Parallel()
	s, _ := mcpTestServer(t, Config{Addr: "127.0.0.1:8080"})
	req := newMCPPost(mcpInitializeBody)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", rec.Code)
	}
	if got := rec.Header().Get("WWW-Authenticate"); got != `Bearer realm="fishhawk"` {
		t.Errorf("WWW-Authenticate = %q, want realm-only", got)
	}
}

// TestHandleMCP_LiftedRefusesBareBearerToken is the counterfactual vehicle for
// the lifted-mode audience gate: in the lifted posture a bare fhk_ token (valid,
// TokenID set, but no OAuthAudience) is refused with the same 401, while an
// audience-bound fho_ identity is admitted. Deleting the
// `authenticatedOnly && OAuthAudience == ""` gate lets the bare token reach the
// streamable handler (status no longer 401), reddening this.
func TestHandleMCP_LiftedRefusesBareBearerToken(t *testing.T) {
	t.Parallel()
	store := newFakeOAuthStore()
	store.seedAccessToken(testFhoToken, "github:octocat", testResource, "", []string{"read:runs"})
	tokenRepo, bareToken := mcpTestTokens(t)
	s := New(Config{
		Addr:             "0.0.0.0:8080", // non-loopback → lifted because the AS is enabled
		APITokenRepo:     tokenRepo,
		MCPServerFactory: testMCPServerFactory,
		OAuthASIssuer:    testIssuer, OAuthStore: store, OAuthCIMDFetcher: newCIMDFetcher(newCIMD()),
	})
	if s.mcpRoute.mode != mcpRouteEnabled || !s.mcpRoute.authenticatedOnly {
		t.Fatalf("route mode = %v authOnly = %v (reason %q), want lifted", s.mcpRoute.mode, s.mcpRoute.authenticatedOnly, s.mcpRoute.reason)
	}

	envelope := func(decorate func(*http.Request)) (int, string, string) {
		req := newMCPPost(mcpInitializeBody)
		if decorate != nil {
			decorate(req)
		}
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		return rec.Code, rec.Header().Get("WWW-Authenticate"), rec.Body.String()
	}

	// A bare fhk_ token is refused off-host with the 401 challenge.
	bareStatus, bareHdr, bareBody := envelope(func(r *http.Request) {
		r.Header.Set("Authorization", "Bearer "+bareToken)
	})
	if bareStatus != http.StatusUnauthorized {
		t.Fatalf("bare fhk_ status = %d, want 401 (refused off-host in lifted mode):\n%s", bareStatus, bareBody)
	}
	if !strings.Contains(bareBody, "authentication_required") {
		t.Errorf("bare fhk_ body = %s, want authentication_required", bareBody)
	}

	// INDISTINGUISHABILITY on the off-loopback bare-token branch (concern
	// medium/verification): a VALID bare token refused in lifted mode must produce
	// a status/header/body BYTE-IDENTICAL to a MISSING bearer, or the difference
	// would let a caller tell a valid-but-unaudienced token from no token at all —
	// the token-validity leak the shared writeMCPAuthChallenge builder prevents.
	// This exercises handleMCP's `authenticatedOnly && OAuthAudience == ""` arm,
	// which the loopback-deployment identical-challenge test never reaches.
	missStatus, missHdr, missBody := envelope(nil)
	if bareStatus != missStatus || bareHdr != missHdr || bareBody != missBody {
		t.Errorf("off-loopback bare-token envelope differs from the missing-bearer envelope (leaks token validity):\n"+
			"status %d vs %d\nhdr %q vs %q\nbody %q vs %q",
			bareStatus, missStatus, bareHdr, missHdr, bareBody, missBody)
	}
	// And it is the real AS discovery challenge (names the derived PRM URL), not a
	// realm-only fallback that would satisfy byte-equality while breaking discovery.
	wantParam := `resource_metadata="` + s.oauthAS.prmURL + `"`
	if !strings.Contains(bareHdr, wantParam) {
		t.Errorf("bare-token WWW-Authenticate = %q, want it to name %q", bareHdr, wantParam)
	}

	// An audience-bound fho_ identity is admitted (reaches the streamable
	// handler; NOT a 401).
	okStatus, _, okBody := envelope(func(r *http.Request) {
		r.Header.Set("Authorization", "Bearer "+testFhoToken)
	})
	if okStatus == http.StatusUnauthorized {
		t.Fatalf("fho_ status = 401, want admitted to the tool surface:\n%s", okBody)
	}
}

// ---------------------------------------------------------------------------
// SEP-2243 header-driven per-tool authorization (E66.30 / #2459)
// ---------------------------------------------------------------------------

// countingMCPFactory wraps the production factory with an atomic call counter.
// It is the SEAM that makes "the refusal precedes the tool registry" an
// OBSERVABLE claim: a status code alone cannot distinguish a gate refusal from
// a refusal raised inside an already-constructed registry, so every refusal
// test below asserts the counter is ZERO as well as the error identity.
type countingMCPFactory struct{ calls atomic.Int64 }

func (f *countingMCPFactory) factory(backendURL, apiToken string) *mcp.Server {
	f.calls.Add(1)
	return testMCPServerFactory(backendURL, apiToken)
}

// mcpGateServer builds a loopback /mcp deployment whose factory is counted and
// whose bearer holds exactly scopes.
func mcpGateServer(t *testing.T, scopes ...string) (*Server, string, *countingMCPFactory) {
	t.Helper()
	repo := newFakeTokenRepo()
	tok, err := repo.Issue(context.Background(), "svc:mcp-gate-test", scopes)
	if err != nil {
		t.Fatalf("issue test token: %v", err)
	}
	f := &countingMCPFactory{}
	s := New(Config{Addr: "127.0.0.1:8080", APITokenRepo: repo, MCPServerFactory: f.factory})
	return s, tok.PlainText, f
}

// mcpProtocolMetaJSON is the params._meta a 2026-07-28 request must carry:
// go-sdk validateRequestMeta (mcp/shared.go) requires BOTH the protocol
// version AND clientCapabilities at or above the floor, because in the
// sessionless protocol these replace the initialize handshake.
const mcpProtocolMetaJSON = `{"io.modelcontextprotocol/protocolVersion":"` + mcpMinProtocolVersion +
	`","io.modelcontextprotocol/clientCapabilities":{}}`

// mcpToolCallBody is a minimal, valid tools/call JSON-RPC request naming tool.
func mcpToolCallBody(tool string) string {
	// _meta.protocolVersion is REQUIRED at or above 2026-07-28: go-sdk
	// mcp/streamable.go rejects a request carrying the header without a
	// matching _meta value (CodeHeaderMismatch / CodeInvalidParams). Carrying
	// it keeps an ADMITTED request a real end-to-end call rather than one the
	// SDK rejects for an unrelated reason.
	return `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"` + tool +
		`","arguments":{},"_meta":` + mcpProtocolMetaJSON + `}}`
}

// newMCPToolCall builds a conforming 2026-07-28 tools/call POST: body plus the
// three SEP-2243 standard headers a go-sdk v1.7.0 client would set.
func newMCPToolCall(tool, bearer string) *http.Request {
	req := newMCPPost(mcpToolCallBody(tool))
	req.Header.Set("Authorization", "Bearer "+bearer)
	req.Header.Set("Mcp-Protocol-Version", "2026-07-28")
	req.Header.Set("Mcp-Method", "tools/call")
	req.Header.Set("Mcp-Name", tool)
	return req
}

// mcpGateResult drives one request and returns status + body.
func mcpGateResult(t *testing.T, s *Server, req *http.Request) (int, string) {
	t.Helper()
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

// assertMCPGateRefusal asserts BOTH halves of every refusal claim: the 4xx
// error IDENTITY, and that the per-request MCPServerFactory was never invoked.
func assertMCPGateRefusal(t *testing.T, s *Server, f *countingMCPFactory, req *http.Request, wantStatus int, wantCode string) string {
	t.Helper()
	status, body := mcpGateResult(t, s, req)
	if status != wantStatus {
		t.Errorf("status = %d, want %d:\n%s", status, wantStatus, body)
	}
	if !strings.Contains(body, wantCode) {
		t.Errorf("body = %s, want error code %q", body, wantCode)
	}
	if n := f.calls.Load(); n != 0 {
		t.Errorf("MCPServerFactory was invoked %d time(s); the refusal did NOT precede the tool registry", n)
	}
	return body
}

// TestHandleMCP_RefusesWithoutStandardHeaders covers rung (1) for an ABSENT
// Mcp-Protocol-Version: below the floor the SDK validates no header against
// the body, so the headers are unauthenticated hints and the call cannot be
// authorized from them.
func TestHandleMCP_RefusesWithoutStandardHeaders(t *testing.T) {
	t.Parallel()
	s, bearer, f := mcpGateServer(t, "write:runs")
	req := newMCPToolCall("fishhawk_start_run", bearer)
	// ISOLATE rung (1): Mcp-Method and Mcp-Name stay SET, so rung (2) and
	// rung (4) cannot produce this refusal and a green here could not be
	// another rung standing in for the version check.
	req.Header.Del("Mcp-Protocol-Version")
	body := assertMCPGateRefusal(t, s, f, req, http.StatusForbidden, "mcp_standard_headers_required")
	if !strings.Contains(body, "minimum_protocol_version") {
		t.Errorf("body = %s, want the floor named for diagnosis", body)
	}
}

// TestHandleMCP_RefusesStaleProtocolVersion covers rung (1) for a version
// BELOW the floor. It is also the test that would fail if the lexical
// comparison against "2026-07-28" were not a correct ordering test.
func TestHandleMCP_RefusesStaleProtocolVersion(t *testing.T) {
	t.Parallel()
	s, bearer, f := mcpGateServer(t, "write:runs")
	req := newMCPToolCall("fishhawk_start_run", bearer)
	req.Header.Set("Mcp-Protocol-Version", "2025-11-25")
	body := assertMCPGateRefusal(t, s, f, req, http.StatusForbidden, "mcp_standard_headers_required")
	if !strings.Contains(body, "2025-11-25") {
		t.Errorf("body = %s, want the observed version echoed for diagnosis", body)
	}
}

// TestHandleMCP_RefusesMissingMcpMethod covers rung (2): at or above the floor
// the SDK REQUIRES Mcp-Method, so its absence leaves nothing to authorize.
func TestHandleMCP_RefusesMissingMcpMethod(t *testing.T) {
	t.Parallel()
	s, bearer, f := mcpGateServer(t, "write:runs")
	req := newMCPToolCall("fishhawk_start_run", bearer)
	req.Header.Del("Mcp-Method")
	assertMCPGateRefusal(t, s, f, req, http.StatusForbidden, "mcp_standard_headers_required")
}

// TestHandleMCP_RefusesToolCallWithoutMcpName covers rung (4).
func TestHandleMCP_RefusesToolCallWithoutMcpName(t *testing.T) {
	t.Parallel()
	s, bearer, f := mcpGateServer(t, "write:runs")
	req := newMCPToolCall("fishhawk_start_run", bearer)
	req.Header.Del("Mcp-Name")
	assertMCPGateRefusal(t, s, f, req, http.StatusForbidden, "mcp_tool_name_required")
}

// TestHandleMCP_RefusesUnmappedTool covers rung (5). The tool name is
// DEFINITIONALLY unregistered, so the bad state is seeded by construction and
// the red lands on the behavioral assertion.
func TestHandleMCP_RefusesUnmappedTool(t *testing.T) {
	t.Parallel()
	s, bearer, f := mcpGateServer(t, "write:runs")
	const unmapped = "fishhawk_definitely_not_a_registered_tool"
	if _, ok := mcpToolScopeFor(unmapped); ok {
		t.Fatalf("%q resolved in the table; this test's premise is gone", unmapped)
	}
	body := assertMCPGateRefusal(t, s, f, newMCPToolCall(unmapped, bearer),
		http.StatusForbidden, "mcp_tool_not_authorized")
	if !strings.Contains(body, unmapped) {
		t.Errorf("body = %s, want details.tool naming the refused tool", body)
	}
}

// TestHandleMCP_RefusesInsufficientScope covers rung (6). The token is minted
// with a scope set DISJOINT from the requirement, so no fixture-setup guard is
// involved in producing the refusal.
func TestHandleMCP_RefusesInsufficientScope(t *testing.T) {
	t.Parallel()
	s, bearer, f := mcpGateServer(t, "read:runs")
	rule, ok := mcpToolScopeFor("fishhawk_start_run")
	if !ok {
		t.Fatal("fishhawk_start_run has no table entry; this test's premise is gone")
	}
	for _, sc := range rule.anyOf {
		if sc == "read:runs" {
			t.Fatalf("the seeded scope set is not disjoint from the requirement %v", rule.anyOf)
		}
	}
	body := assertMCPGateRefusal(t, s, f, newMCPToolCall("fishhawk_start_run", bearer),
		http.StatusForbidden, "insufficient_scope")
	if !strings.Contains(body, "required_scope") || !strings.Contains(body, "write:runs") {
		t.Errorf("body = %s, want details.required_scope naming write:runs", body)
	}
}

// TestHandleMCP_MergeRecoveryPairRequiresWriteRuns is the CROSS-BOUNDARY
// assertion for E45.95 / #3635: the table entry, the gate predicate and the
// wire envelope on ONE path, over the real HTTP /mcp transport, for BOTH
// merge-recovery tools.
//
// A unit test on mcpToolScopes alone would stay green if the gate stopped
// consulting the table; a unit test on the handler alone would stay green if
// the table row were reverted. This drives the whole stack: a bearer minted
// read:runs draws 403 insufficient_scope with details.required_scope naming
// write:runs and NEVER reaches the per-request tool registry, and a bearer
// minted write:runs passes the gate into the SDK.
func TestHandleMCP_MergeRecoveryPairRequiresWriteRuns(t *testing.T) {
	t.Parallel()
	for _, tool := range []string{"fishhawk_record_merge_observation", "fishhawk_reconcile_merge"} {
		t.Run(tool+"/refused", func(t *testing.T) {
			s, bearer, f := mcpGateServer(t, "read:runs")
			rule, ok := mcpToolScopeFor(tool)
			if !ok {
				t.Fatalf("%s has no table entry; this test's premise is gone", tool)
			}
			// Disjointness is asserted, not assumed: a refusal produced by an
			// overlapping fixture scope would prove nothing.
			for _, sc := range rule.anyOf {
				if sc == "read:runs" {
					t.Fatalf("the seeded scope set is not disjoint from the requirement %v", rule.anyOf)
				}
			}
			body := assertMCPGateRefusal(t, s, f, newMCPToolCall(tool, bearer),
				http.StatusForbidden, "insufficient_scope")
			if !strings.Contains(body, "required_scope") || !strings.Contains(body, "write:runs") {
				t.Errorf("body = %s, want details.required_scope naming write:runs", body)
			}
		})
		t.Run(tool+"/admitted", func(t *testing.T) {
			s, bearer, f := mcpGateServer(t, "write:runs")
			status, body := mcpGateResult(t, s, newMCPToolCall(tool, bearer))
			if status == http.StatusForbidden {
				t.Fatalf("a granted-scope tools/call was refused %d: %s", status, body)
			}
			if strings.Contains(body, "insufficient_scope") {
				t.Errorf("granted-scope call drew insufficient_scope: %s", body)
			}
			if f.calls.Load() == 0 {
				t.Error("the granted-scope call never reached the per-request tool registry")
			}
		})
	}
}

// TestHandleMCP_RefusesBatch covers rung (0), the operator's binding condition
// 1. The SDK validates header/body agreement only for a SINGLE non-batch
// message (`if !isBatch && len(incoming) == 1` in mcp/streamable.go), so a
// batch's Mcp-Name is checked against nothing: here the header names an
// ALLOWED read tool while a batched element carries an under-scoped
// tools/call. The gate must refuse the whole request by its own identity, with
// the factory never invoked.
func TestHandleMCP_RefusesBatch(t *testing.T) {
	t.Parallel()
	s, bearer, f := mcpGateServer(t, "read:runs")
	batch := `[` + mcpToolCallBody("fishhawk_get_run_status") + `,` +
		mcpToolCallBody("fishhawk_start_run") + `]`
	req := newMCPPost(batch)
	req.Header.Set("Authorization", "Bearer "+bearer)
	req.Header.Set("Mcp-Protocol-Version", "2026-07-28")
	req.Header.Set("Mcp-Method", "tools/call")
	// The header names a tool this token IS allowed to call; the batch's
	// second element is the one it is not.
	req.Header.Set("Mcp-Name", "fishhawk_get_run_status")
	assertMCPGateRefusal(t, s, f, req, http.StatusForbidden, "mcp_batch_not_supported")
}

// TestHandleMCP_RefusesBatchWithLeadingWhitespace pins the probe's whitespace
// skip: JSON permits leading whitespace, so a batch indented past the first
// byte must still be classified as a batch.
func TestHandleMCP_RefusesBatchWithLeadingWhitespace(t *testing.T) {
	t.Parallel()
	s, bearer, f := mcpGateServer(t, "read:runs")
	req := newMCPPost("\n\t  \r\n[" + mcpToolCallBody("fishhawk_get_run_status") + "]")
	req.Header.Set("Authorization", "Bearer "+bearer)
	req.Header.Set("Mcp-Protocol-Version", "2026-07-28")
	req.Header.Set("Mcp-Method", "tools/call")
	req.Header.Set("Mcp-Name", "fishhawk_get_run_status")
	assertMCPGateRefusal(t, s, f, req, http.StatusForbidden, "mcp_batch_not_supported")
}

// TestHandleMCP_RefusesUnclassifiableBody covers the probe's two fail-closed
// branches: a body that cannot be READ, and one carrying no non-whitespace
// byte at all. Neither can be classified as a single message or a batch, so
// both are refused rather than forwarded unauthorized.
func TestHandleMCP_RefusesUnclassifiableBody(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		body io.Reader
		// reason discriminates the two branches, which deliberately share
		// one error identity. Asserting the identity alone would stay GREEN
		// with either branch deleted, because the other catches the same
		// input and returns a byte-identical code.
		reason string
	}{
		{"unreadable body", iotest.ErrReader(errors.New("boom")), "read_error"},
		{"whitespace-only body", strings.NewReader("   \n\t "), "no_content"},
		{"empty body", strings.NewReader(""), "no_content"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, bearer, f := mcpGateServer(t, "write:runs")
			req := httptest.NewRequest(http.MethodPost, "/mcp", tc.body)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json, text/event-stream")
			req.Header.Set("Authorization", "Bearer "+bearer)
			req.Header.Set("Mcp-Protocol-Version", "2026-07-28")
			req.Header.Set("Mcp-Method", "tools/call")
			req.Header.Set("Mcp-Name", "fishhawk_start_run")
			body := assertMCPGateRefusal(t, s, f, req, http.StatusBadRequest, "mcp_request_unreadable")
			if !strings.Contains(body, `"reason":"`+tc.reason+`"`) {
				t.Errorf("body = %s, want details.reason = %q", body, tc.reason)
			}
		})
	}
}

// TestHandleMCP_RefusalPrecedesServerFactory is the SEAM test named by the
// plan and by binding condition 2, stated once on its own: for a refusal the
// factory counter must be exactly zero, and for an ADMITTED request it must be
// non-zero — the positive control that proves the counter is wired at all and
// that a zero is therefore evidence rather than an artifact.
func TestHandleMCP_RefusalPrecedesServerFactory(t *testing.T) {
	t.Parallel()
	s, bearer, f := mcpGateServer(t, "read:runs")
	assertMCPGateRefusal(t, s, f, newMCPToolCall("fishhawk_start_run", bearer),
		http.StatusForbidden, "insufficient_scope")

	admitted, bearer2, f2 := mcpGateServer(t, "write:runs")
	if _, body := mcpGateResult(t, admitted, newMCPToolCall("fishhawk_start_run", bearer2)); body == "" {
		t.Fatal("admitted request produced no body")
	}
	if n := f2.calls.Load(); n == 0 {
		t.Fatal("the factory counter stayed zero on an ADMITTED request; " +
			"a zero on a refusal would then be an artifact, not evidence")
	}
}

// TestHandleMCP_AllowsGrantedScope is the positive control for rung (6): a
// token holding the required scope reaches the SDK, so the response is a
// JSON-RPC answer rather than the gate's error envelope.
func TestHandleMCP_AllowsGrantedScope(t *testing.T) {
	t.Parallel()
	s, bearer, f := mcpGateServer(t, "write:runs")
	status, body := mcpGateResult(t, s, newMCPToolCall("fishhawk_start_run", bearer))
	if status == http.StatusForbidden {
		t.Fatalf("a granted-scope tools/call was refused %d: %s", status, body)
	}
	for _, code := range []string{"mcp_standard_headers_required", "mcp_tool_name_required",
		"mcp_tool_not_authorized", "insufficient_scope", "mcp_batch_not_supported"} {
		if strings.Contains(body, code) {
			t.Errorf("granted-scope call drew gate refusal %q: %s", code, body)
		}
	}
	if f.calls.Load() == 0 {
		t.Error("the granted-scope call never reached the per-request tool registry")
	}
}

// TestHandleMCP_AnyOfSatisfiedByEitherMember is the positive control for the
// any-of shape and the fhm_ non-regression at the HTTP layer: a token holding
// ONLY write:retries must still reach fishhawk_retry_stage, exactly as
// retry.go's `write:stages OR write:retries` admits it.
func TestHandleMCP_AnyOfSatisfiedByEitherMember(t *testing.T) {
	t.Parallel()
	for _, scope := range []string{"write:stages", "write:retries"} {
		s, bearer, f := mcpGateServer(t, scope)
		status, body := mcpGateResult(t, s, newMCPToolCall("fishhawk_retry_stage", bearer))
		if strings.Contains(body, "insufficient_scope") {
			t.Errorf("scope %q was refused (%d) for fishhawk_retry_stage: %s", scope, status, body)
		}
		if f.calls.Load() == 0 {
			t.Errorf("scope %q never reached the tool registry", scope)
		}
	}
}

// TestHandleMCP_NonToolCallMethodPasses is the positive control for rung (3):
// a non-tools/call method carries no tool to authorize, so it passes the gate
// and is answered by the SDK.
func TestHandleMCP_NonToolCallMethodPasses(t *testing.T) {
	t.Parallel()
	s, bearer, f := mcpGateServer(t, "read:runs")
	req := newMCPPost(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":` +
		`{"_meta":` + mcpProtocolMetaJSON + `}}`)
	req.Header.Set("Authorization", "Bearer "+bearer)
	req.Header.Set("Mcp-Protocol-Version", mcpMinProtocolVersion)
	req.Header.Set("Mcp-Method", "tools/list")
	status, body := mcpGateResult(t, s, req)
	if status == http.StatusForbidden {
		t.Fatalf("tools/list was refused by the per-tool gate (%d): %s", status, body)
	}
	if f.calls.Load() == 0 {
		t.Error("tools/list never reached the per-request tool registry")
	}
}

// TestHandleMCP_GateIsPOSTOnly proves GET and DELETE still reach the SDK and
// draw its spec-prescribed 405 + Allow: POST, rather than the gate's own
// refusal — they carry no JSON-RPC message to authorize.
func TestHandleMCP_GateIsPOSTOnly(t *testing.T) {
	t.Parallel()
	for _, method := range []string{http.MethodGet, http.MethodDelete} {
		s, bearer, _ := mcpGateServer(t, "read:runs")
		req := httptest.NewRequest(method, "/mcp", nil)
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("Authorization", "Bearer "+bearer)
		status, body := mcpGateResult(t, s, req)
		if status != http.StatusMethodNotAllowed {
			t.Errorf("%s /mcp: status = %d, want 405:\n%s", method, status, body)
		}
		for _, code := range []string{"mcp_standard_headers_required", "mcp_request_unreadable"} {
			if strings.Contains(body, code) {
				t.Errorf("%s /mcp drew the POST-only gate refusal %q: %s", method, code, body)
			}
		}
	}
}

// ---------------------------------------------------------------------------
// completion_blocked recovery-verb drift guards (E45.88 / #3623)
// ---------------------------------------------------------------------------
//
// TWO tests, closing the loop in both directions. `completion_blocked.recovery`
// (runs.go) hands an operator a CLOSED verb set, and the defect #3623 reports is
// a verb an operator is TOLD to call that no MCP tool reaches. One guard is not
// enough:
//
//   - TestCompletionBlockedRecoveryVerbsMatchEmission derives the set from the
//     EMISSION sites by go/ast and asserts two-directional equality with
//     completionBlockedRecoveryVerbs. Without it a fourth verb emitted somewhere
//     in the package but never added to the slice is simply not swept — the
//     hand-maintained-slice blind spot.
//   - TestCompletionBlockedRecoveryVerbsHaveMCPTools sweeps that slice against
//     the LIVE mcpserver registry, so a slice member with no registered tool is
//     RED.
//
// Together: an emitted verb missing from the slice fails the first; a slice verb
// with no tool fails the second.

// recoveryVerbToolByVerb maps each non-`none` completion_blocked recovery verb
// onto the MCP tool an operator is expected to call for it. Declared HERE rather
// than in production code because it is the TEST's claim about the operator
// contract; a verb absent from this map fails the sweep below, which is the
// point (#3623).
var recoveryVerbToolByVerb = map[string]string{
	"record-merge-observation": "fishhawk_record_merge_observation",
	"reconcile-merge":          "fishhawk_reconcile_merge",
}

// TestCompletionBlockedRecoveryVerbsHaveMCPTools is the CROSS-PACKAGE sweep the
// #3623 defect asks for: it reads the recovery vocabulary from this package's
// runs.go and the tool list from a REAL mcpserver registry built through the
// same factory the /mcp route uses (mcpToolNamesDirect, the helper
// TestMCPRoute_ToolRegistryParity already relies on — the legal test-only import
// edge mcpscopes.go's header documents).
//
// A fourth recovery verb added to the slice without a tool fails on the map
// lookup; a tool registration dropped fails on the registry lookup.
func TestCompletionBlockedRecoveryVerbsHaveMCPTools(t *testing.T) {
	t.Parallel()
	registered := mcpToolNamesDirect(t, context.Background())
	if len(registered) == 0 {
		t.Fatal("mcpserver.NewServer advertised zero tools; the comparison would be vacuous")
	}
	if len(completionBlockedRecoveryVerbs) == 0 {
		t.Fatal("completionBlockedRecoveryVerbs is empty; the sweep would be vacuous")
	}
	swept := 0
	for _, verb := range completionBlockedRecoveryVerbs {
		if verb == completionBlockedRecoveryNone {
			// `none` names no verb by construction — it is the "no verb
			// applies" arm, whose reason says what the stage needs instead.
			continue
		}
		tool, ok := recoveryVerbToolByVerb[verb]
		if !ok {
			t.Errorf("completion_blocked.recovery=%q names a verb with NO entry in recoveryVerbToolByVerb; "+
				"an operator is told to apply it and an MCP-driven agent cannot reach it (the #3623 defect). "+
				"Register an MCP tool over the verb's REST route and map it here", verb)
			continue
		}
		if !registered[tool] {
			t.Errorf("completion_blocked.recovery=%q maps to MCP tool %q, which mcpserver.NewServer does NOT register; "+
				"the recovery the operator is handed is unreachable over MCP", verb, tool)
		}
		swept++
	}
	if swept == 0 {
		t.Fatal("the sweep covered zero verbs; every recovery value resolved to `none`, so this test proves nothing")
	}
	// Both directions: a stale map row whose verb left the vocabulary is a
	// claim about a contract that no longer exists.
	inVocabulary := map[string]bool{}
	for _, verb := range completionBlockedRecoveryVerbs {
		inVocabulary[verb] = true
	}
	for verb := range recoveryVerbToolByVerb {
		if !inVocabulary[verb] {
			t.Errorf("recoveryVerbToolByVerb carries a stale row %q that completionBlockedRecoveryVerbs no longer lists", verb)
		}
	}
}

// TestCompletionBlockedRecoveryVerbsMatchEmission derives the recovery
// vocabulary from the EMISSION sites — every string assigned to the struct field
// backing the `recovery` json tag, anywhere in this package's production code —
// and asserts SET EQUALITY with completionBlockedRecoveryVerbs in BOTH
// directions (operator binding condition 1).
//
// WHY: the sweep above reads a HAND-MAINTAINED slice, so a verb emitted by a new
// code path but never added to that slice would never be swept and the #3623
// defect would silently reopen. This guard is what makes the slice an assertion
// about reality rather than a list someone remembered to update.
//
// FAIL-CLOSED (operator binding condition 3): an emission whose value is not a
// string literal or a resolvable package-level string constant FAILS this test
// naming file:line, rather than being skipped. A scan that silently ignores what
// it cannot resolve is not a guard.
func TestCompletionBlockedRecoveryVerbsMatchEmission(t *testing.T) {
	t.Parallel()
	scan := scanRecoveryEmissions(t)

	got := map[string]bool{}
	for _, e := range scan.emissions {
		got[e.value] = true
	}
	want := map[string]bool{}
	for _, verb := range completionBlockedRecoveryVerbs {
		want[verb] = true
	}
	if len(got) == 0 {
		t.Fatalf("the AST scan found ZERO %s emissions in the package's production files; "+
			"the comparison would be vacuous — has the field been renamed or the payload moved?", scan.fieldName)
	}
	for v := range got {
		if !want[v] {
			t.Errorf("recovery value %q is EMITTED (%s) but is not in completionBlockedRecoveryVerbs; "+
				"an operator can be handed it and TestCompletionBlockedRecoveryVerbsHaveMCPTools never sweeps it, "+
				"so it can have no MCP tool with nothing going red", v, scan.sitesFor(v))
		}
	}
	for v := range want {
		if !got[v] {
			t.Errorf("completionBlockedRecoveryVerbs lists %q, which NOTHING in the package's production code emits; "+
				"either the emission was removed (drop it from the slice) or it moved out of this package (the scan cannot see it)", v)
		}
	}
}

// recoveryEmission is one resolved assignment to the recovery field.
type recoveryEmission struct {
	value string // the resolved string
	site  string // file:line
}

// recoveryScan is the AST scan's result.
type recoveryScan struct {
	fieldName string // the Go field name backing the `recovery` json tag
	emissions []recoveryEmission
}

// sitesFor renders the file:line list of every emission carrying value, so a
// failure names where to look.
func (s recoveryScan) sitesFor(value string) string {
	var out []string
	for _, e := range s.emissions {
		if e.value == value {
			out = append(out, e.site)
		}
	}
	sort.Strings(out)
	return strings.Join(out, ", ")
}

// scanRecoveryEmissions parses every non-test .go file in this package and
// collects every resolvable string assigned to the recovery field, in either of
// the two syntaxes the package uses: a composite-literal key
// (`&runCompletionBlockedPayload{Recovery: x}`) and a selector assignment
// (`out.Recovery = x`).
//
// The field NAME is not hardcoded: it is derived from the struct field carrying
// the `recovery` json tag, so a field rename is followed rather than silently
// turning the scan vacuous (the Fatal in the caller catches a rename the
// derivation cannot follow).
//
// Every unresolvable emission is a FATAL, not a skip (binding condition 3).
func scanRecoveryEmissions(t *testing.T) recoveryScan {
	t.Helper()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read package dir: %v", err)
	}
	fset := token.NewFileSet()
	var files []*ast.File
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, perr := parser.ParseFile(fset, name, nil, 0)
		if perr != nil {
			t.Fatalf("parse %s: %v", name, perr)
		}
		files = append(files, f)
	}
	if len(files) == 0 {
		t.Fatal("no production .go files parsed; the scan would be vacuous")
	}

	// Package-level string constants, so an emission naming one resolves.
	consts := map[string]string{}
	for _, f := range files {
		for _, decl := range f.Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok || gd.Tok != token.CONST {
				continue
			}
			for _, spec := range gd.Specs {
				vs, ok := spec.(*ast.ValueSpec)
				if !ok {
					continue
				}
				for i, nm := range vs.Names {
					if i >= len(vs.Values) {
						continue
					}
					bl, ok := vs.Values[i].(*ast.BasicLit)
					if !ok || bl.Kind != token.STRING {
						continue
					}
					if unq, uerr := strconv.Unquote(bl.Value); uerr == nil {
						consts[nm.Name] = unq
					}
				}
			}
		}
	}

	// Derive the field name from the `recovery` json tag, and — because the
	// scan matches by NAME and cannot resolve types without go/types — assert
	// that name is declared by exactly ONE struct in the package. If a second
	// struct ever declares it, this scan would over-collect, so it fails loudly
	// instead of quietly comparing the wrong set.
	fieldName := ""
	declaringStructs := 0
	for _, f := range files {
		ast.Inspect(f, func(n ast.Node) bool {
			st, ok := n.(*ast.StructType)
			if !ok || st.Fields == nil {
				return true
			}
			for _, fld := range st.Fields.List {
				if len(fld.Names) != 1 {
					continue
				}
				if fld.Tag == nil {
					continue
				}
				tag, uerr := strconv.Unquote(fld.Tag.Value)
				if uerr != nil {
					continue
				}
				if jsonFieldName(tag) != "recovery" {
					continue
				}
				declaringStructs++
				fieldName = fld.Names[0].Name
			}
			return true
		})
	}
	if fieldName == "" {
		t.Fatal("no struct field in the package carries the `recovery` json tag; " +
			"the completion_blocked payload has been renamed or moved and this guard is blind")
	}
	if declaringStructs != 1 {
		t.Fatalf("%d struct fields carry the `recovery` json tag; this name-matching scan would over-collect. "+
			"Narrow it to the completion_blocked payload's type before relying on it", declaringStructs)
	}
	// Guard the other half of the name-matching assumption: no OTHER struct in
	// the package may declare a field of the same name, or an unrelated
	// assignment to it would be collected as a recovery emission.
	for _, f := range files {
		ast.Inspect(f, func(n ast.Node) bool {
			st, ok := n.(*ast.StructType)
			if !ok || st.Fields == nil {
				return true
			}
			for _, fld := range st.Fields.List {
				for _, nm := range fld.Names {
					if nm.Name != fieldName {
						continue
					}
					tag := ""
					if fld.Tag != nil {
						if unq, uerr := strconv.Unquote(fld.Tag.Value); uerr == nil {
							tag = unq
						}
					}
					if jsonFieldName(tag) != "recovery" {
						t.Errorf("%s: a second struct declares a field named %q that does NOT carry the `recovery` "+
							"json tag; this name-matching scan would collect its assignments as recovery emissions",
							fset.Position(nm.Pos()), fieldName)
					}
				}
			}
			return true
		})
	}

	scan := recoveryScan{fieldName: fieldName}
	// resolve turns an emission's RHS into a string, or FAILS the test.
	resolve := func(expr ast.Expr, pos token.Pos) (string, bool) {
		switch e := expr.(type) {
		case *ast.BasicLit:
			if e.Kind == token.STRING {
				if unq, uerr := strconv.Unquote(e.Value); uerr == nil {
					return unq, true
				}
			}
		case *ast.Ident:
			if v, ok := consts[e.Name]; ok {
				return v, true
			}
		}
		t.Errorf("%s: the %s field is assigned a value this scan cannot resolve to a string constant "+
			"(%T). The guard FAILS CLOSED rather than skipping it: make the emission a string literal or a "+
			"package-level string constant, or teach scanRecoveryEmissions to resolve this form",
			fset.Position(pos), fieldName, expr)
		return "", false
	}

	for _, f := range files {
		ast.Inspect(f, func(n ast.Node) bool {
			switch node := n.(type) {
			case *ast.KeyValueExpr:
				// `runCompletionBlockedPayload{Recovery: x}`
				key, ok := node.Key.(*ast.Ident)
				if !ok || key.Name != fieldName {
					return true
				}
				if v, ok := resolve(node.Value, node.Value.Pos()); ok {
					scan.emissions = append(scan.emissions, recoveryEmission{
						value: v, site: fset.Position(node.Value.Pos()).String(),
					})
				}
			case *ast.AssignStmt:
				// `out.Recovery = x`
				for i, lhs := range node.Lhs {
					sel, ok := lhs.(*ast.SelectorExpr)
					if !ok || sel.Sel.Name != fieldName {
						continue
					}
					if i >= len(node.Rhs) {
						// A multi-value RHS (a call, a type assertion) cannot
						// be resolved positionally — fail closed.
						t.Errorf("%s: the %s field is assigned from a multi-value expression this scan cannot resolve",
							fset.Position(lhs.Pos()), fieldName)
						continue
					}
					if v, ok := resolve(node.Rhs[i], node.Rhs[i].Pos()); ok {
						scan.emissions = append(scan.emissions, recoveryEmission{
							value: v, site: fset.Position(node.Rhs[i].Pos()).String(),
						})
					}
				}
			}
			return true
		})
	}
	return scan
}

// jsonFieldName extracts the json NAME from a struct tag, dropping any options
// (`,omitempty`). Returns "" when the tag carries no json key.
func jsonFieldName(tag string) string {
	const key = `json:"`
	i := strings.Index(tag, key)
	if i < 0 {
		return ""
	}
	rest := tag[i+len(key):]
	j := strings.Index(rest, `"`)
	if j < 0 {
		return ""
	}
	name := rest[:j]
	if k := strings.Index(name, ","); k >= 0 {
		name = name[:k]
	}
	return name
}
