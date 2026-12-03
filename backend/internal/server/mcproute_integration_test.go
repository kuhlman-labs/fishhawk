package server

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/kuhlman-labs/fishhawk/backend/internal/account"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// ---------------------------------------------------------------------------
// Harness
// ---------------------------------------------------------------------------

// inboundCall is one request observed arriving at fishhawkd's own listener.
// The MCP tools reach data by dialling that listener, so a tool call shows up
// here as a second, inner request — which is the only place the token a tool
// ACTUALLY used can be observed. A response body could be plausible while the
// binding was stale; the inbound header cannot.
type inboundCall struct {
	method string
	path   string
	host   string
	auth   string
	// cookie is the inner request's Cookie header. An MCP tool re-dial
	// authenticates by bearer only, so it must always be empty: a forwarded
	// browser cookie would let /mcp act as the cookie's session (ADR-143 D1,
	// #5228; asserted by TestHumanOnlyProperty_MCPRedialForwardsNoCookie).
	cookie string
}

// inboundRecorder wraps the real fishhawkd handler and records every /v0/
// request that reaches it.
type inboundRecorder struct {
	next http.Handler

	mu    sync.Mutex
	calls []inboundCall
}

func (rec *inboundRecorder) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/v0/") {
		rec.mu.Lock()
		rec.calls = append(rec.calls, inboundCall{
			method: r.Method,
			path:   r.URL.Path,
			host:   r.Host,
			auth:   r.Header.Get("Authorization"),
			cookie: r.Header.Get("Cookie"),
		})
		rec.mu.Unlock()
	}
	rec.next.ServeHTTP(w, r)
}

func (rec *inboundRecorder) snapshot() []inboundCall {
	rec.mu.Lock()
	defer rec.mu.Unlock()
	return append([]inboundCall(nil), rec.calls...)
}

func (rec *inboundRecorder) reset() {
	rec.mu.Lock()
	rec.calls = nil
	rec.mu.Unlock()
}

// mcpFixture is a real fishhawkd serving on a real loopback listener, with
// its /mcp self URL pointed at that same listener.
type mcpFixture struct {
	ts       *httptest.Server
	server   *Server
	runs     *fakeRepo
	tokens   *fakeTokenRepo
	recorder *inboundRecorder
}

// newMCPFixture stands up the cross-layer harness.
//
// httptest.NewUnstartedServer allocates its listener at CONSTRUCTION and only
// begins serving on Start, so the listen address — and therefore the self URL
// the tools dial back on — is known BEFORE server.New builds the route state.
// Without that ordering the loopback round-trip would have no reachable base
// URL and every case here would fail outright.
func newMCPFixture(t *testing.T, mutate func(*Config)) *mcpFixture {
	t.Helper()

	ts := httptest.NewUnstartedServer(nil)
	t.Cleanup(ts.Close)
	addr := ts.Listener.Addr().String()

	runs := newFakeRepo()
	tokens := newFakeTokenRepo()
	cfg := Config{
		Addr:             addr,
		MCPSelfURL:       "http://" + addr,
		RunRepo:          runs,
		APITokenRepo:     tokens,
		AuditRepo:        newAuditFake(),
		AccountRoles:     fakeAccountRoles{role: account.RoleAdmin},
		MCPServerFactory: testMCPServerFactory,
	}
	if mutate != nil {
		mutate(&cfg)
	}
	s := New(cfg)
	if s.mcpRoute.mode != mcpRouteEnabled {
		t.Fatalf("route mode = %v (reason %q), want mcpRouteEnabled on a loopback httptest listener",
			s.mcpRoute.mode, s.mcpRoute.reason)
	}

	rec := &inboundRecorder{next: s.Handler()}
	ts.Config.Handler = rec
	ts.Start()

	return &mcpFixture{ts: ts, server: s, runs: runs, tokens: tokens, recorder: rec}
}

// issueToken mints a live bearer on the fixture's token repo.
func (f *mcpFixture) issueToken(t *testing.T, subject string, scopes ...string) string {
	t.Helper()
	tok, err := f.tokens.Issue(context.Background(), subject, scopes)
	if err != nil {
		t.Fatalf("issue token %s: %v", subject, err)
	}
	return tok.PlainText
}

// seedRun puts one run in the repo and returns it.
func (f *mcpFixture) seedRun(t *testing.T) *run.Run {
	t.Helper()
	r, err := f.runs.CreateRun(context.Background(), run.CreateRunParams{
		Repo: "kuhlman-labs/fishhawk", WorkflowID: "feature_change", WorkflowSHA: "deadbeef",
		TriggerSource: run.TriggerCLI,
	})
	if err != nil {
		t.Fatalf("seed run: %v", err)
	}
	return r
}

// postMCP sends one raw streamable-HTTP POST to /mcp bearing token, with a
// FABRICATED Mcp-Session-Id. Stateless mode ignores the header entirely; a
// raw POST (rather than an SDK client session) is what lets a test control it.
//
// It also sets the SEP-2243 standard headers a conforming go-sdk v1.7.0 client
// sets on every request, DERIVED FROM THE BODY (setMCPHeaders' own rule), so
// these cross-layer cases keep exercising what they were written for rather
// than stopping at the per-tool authorization gate (E66.30 / #2459). A test
// that wants a header-less request builds its own request instead.
func (f *mcpFixture) postMCP(t *testing.T, token, sessionID, body string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, f.ts.URL+"/mcp", strings.NewReader(body))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Authorization", "Bearer "+token)
	setStandardMCPHeaders(t, req, body)
	if sessionID != "" {
		req.Header.Set("Mcp-Session-Id", sessionID)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST /mcp: %v", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read /mcp response: %v", err)
	}
	return resp.StatusCode, string(raw)
}

// callToolBody renders a tools/call JSON-RPC request.
//
// params._meta carries the protocol version because go-sdk rejects a request
// bearing Mcp-Protocol-Version >= 2026-07-28 whose _meta does not carry the
// SAME value (mcp/streamable.go, SEP-2575). postMCP sets that header, so
// omitting the _meta here would turn every raw POST into an unrelated 400.
func callToolBody(id int, name string, args map[string]any) string {
	payload, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      name,
			"arguments": args,
			"_meta":     newProtocolMeta(),
		},
	})
	if err != nil {
		panic(err)
	}
	return string(payload)
}

// newProtocolMeta renders the params._meta a 2026-07-28 request must carry.
// go-sdk validateRequestMeta (mcp/shared.go) requires BOTH the protocol
// version AND clientCapabilities once the version is at or above the floor:
// in the sessionless protocol these fields replace the initialize handshake,
// so a request omitting them is answered -32602 rather than served.
func newProtocolMeta() map[string]any {
	return map[string]any{
		"io.modelcontextprotocol/protocolVersion":    mcpMinProtocolVersion,
		"io.modelcontextprotocol/clientCapabilities": map[string]any{},
	}
}

// setStandardMCPHeaders mirrors go-sdk's setMCPHeaders
// (mcp/streamable_headers.go): the protocol version, the body's method, and —
// for tools/call — the tool name from params.name. Deriving them FROM THE BODY
// rather than hardcoding them is what keeps a test that changes the body from
// silently sending a mismatched header the SDK would reject with -32020.
func setStandardMCPHeaders(t *testing.T, req *http.Request, body string) {
	t.Helper()
	var msg struct {
		Method string `json:"method"`
		Params struct {
			Name string `json:"name"`
		} `json:"params"`
	}
	if err := json.Unmarshal([]byte(body), &msg); err != nil {
		// A body that is not a single JSON object (a batch, or malformed) has
		// no headers to derive; leave them unset and let the route decide.
		return
	}
	req.Header.Set("Mcp-Protocol-Version", mcpMinProtocolVersion)
	if msg.Method != "" {
		req.Header.Set("Mcp-Method", msg.Method)
	}
	if msg.Method == "tools/call" && msg.Params.Name != "" {
		req.Header.Set("Mcp-Name", msg.Params.Name)
	}
}

// lastInboundFor returns the most recent recorded inner call to path.
func lastInboundFor(t *testing.T, calls []inboundCall, path string) inboundCall {
	t.Helper()
	for i := len(calls) - 1; i >= 0; i-- {
		if calls[i].path == path {
			return calls[i]
		}
	}
	t.Fatalf("no inbound call to %s was recorded; observed %+v", path, calls)
	return inboundCall{}
}

// ---------------------------------------------------------------------------
// (a) The defect-1 regression pin
// ---------------------------------------------------------------------------

// TestMCPRoute_PerRequestBearerBinding is THE DEFECT-1 REGRESSION PIN.
//
// The property: the token a tool call authenticates with is the token on the
// HTTP request that triggered that call — never a token captured earlier and
// held by a reused session. It is what makes it safe to mount a
// multi-credential tool surface on a shared listener.
//
// Under stateless semantics there is no reusable session to capture and
// replay, so the procedure is: issue two requests bearing DIFFERENT bearers,
// both sending the SAME fabricated Mcp-Session-Id (which stateless ignores),
// and assert the downstream loopback call for the second request arrives
// carrying the SECOND token — observed on the recorded inbound Authorization
// header, never inferred from the response body, since a stale binding can
// still return a plausible answer.
//
// A missing Mcp-Session-Id response header is EXPECTED stateless behaviour,
// not a failure.
//
// This fails loudly if StreamableHTTPOptions.Stateless is ever removed from
// newMCPHandler, or if the SDK's getServer contract changes so the factory
// stops running per request.
func TestMCPRoute_PerRequestBearerBinding(t *testing.T) {
	t.Parallel()
	f := newMCPFixture(t, nil)
	tokenA := f.issueToken(t, "svc:alpha", "read:runs")
	tokenB := f.issueToken(t, "svc:bravo", "read:runs")
	if tokenA == tokenB {
		t.Fatal("the two bearers are identical; the test would be vacuous")
	}
	f.seedRun(t)

	const fabricatedSession = "fabricated-session-id-that-stateless-ignores"
	body := callToolBody(1, "fishhawk_list_runs", map[string]any{})

	statusA, respA := f.postMCP(t, tokenA, fabricatedSession, body)
	if statusA != http.StatusOK {
		t.Fatalf("first call status = %d, want 200:\n%s", statusA, respA)
	}
	firstInbound := lastInboundFor(t, f.recorder.snapshot(), "/v0/runs")
	if firstInbound.auth != "Bearer "+tokenA {
		t.Fatalf("first downstream call carried %q, want the FIRST token", firstInbound.auth)
	}

	f.recorder.reset()
	statusB, respB := f.postMCP(t, tokenB, fabricatedSession, body)
	if statusB != http.StatusOK {
		t.Fatalf("second call status = %d, want 200:\n%s", statusB, respB)
	}
	secondInbound := lastInboundFor(t, f.recorder.snapshot(), "/v0/runs")
	if secondInbound.auth == "Bearer "+tokenA {
		t.Fatal("the second request's tool call reached the backend carrying the FIRST request's token: " +
			"the tool server is bound per session, not per request (defect 1 has regressed)")
	}
	if secondInbound.auth != "Bearer "+tokenB {
		t.Fatalf("second downstream call carried %q, want the SECOND token", secondInbound.auth)
	}
}

// TestMCPRoute_SingleTokenControl is the control for the pin above: with one
// token throughout, the same raw-POST procedure still works. Without it, a
// broken transport that never reached the backend at all would make the
// binding assertion vacuously pass.
func TestMCPRoute_SingleTokenControl(t *testing.T) {
	t.Parallel()
	f := newMCPFixture(t, nil)
	token := f.issueToken(t, "svc:solo", "read:runs")
	seeded := f.seedRun(t)

	status, resp := f.postMCP(t, token, "", callToolBody(1, "fishhawk_list_runs", map[string]any{}))
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", status, resp)
	}
	if !strings.Contains(resp, seeded.ID.String()) {
		t.Fatalf("tool result does not mention the seeded run %s:\n%s", seeded.ID, resp)
	}
	inbound := lastInboundFor(t, f.recorder.snapshot(), "/v0/runs")
	if inbound.auth != "Bearer "+token {
		t.Errorf("downstream call carried %q, want %q", inbound.auth, "Bearer "+token)
	}
}

// ---------------------------------------------------------------------------
// (b) End-to-end parity
// ---------------------------------------------------------------------------

// TestMCPRoute_ToolAnswerMatchesRESTAnswer is the seam no per-layer unit can
// cover: the tools reach data by dialling fishhawkd's OWN listener, so the
// route, the middleware chain, the self-URL derivation and the tool library
// must all be correct simultaneously for the answer to come back at all.
func TestMCPRoute_ToolAnswerMatchesRESTAnswer(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), mcpRouteDeadline)
	defer cancel()

	f := newMCPFixture(t, nil)
	token := f.issueToken(t, "svc:parity", "read:runs")
	seeded := f.seedRun(t)

	// Through the MCP route, driven as a real client session.
	cs := mcpClientSession(t, ctx, f.ts.URL, token, nil)
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name: "fishhawk_list_runs", Arguments: map[string]any{},
	})
	if err != nil {
		t.Fatalf("CallTool over /mcp: %v", err)
	}
	if res.IsError {
		t.Fatalf("CallTool returned IsError; content: %+v", res.Content)
	}
	var toolOut struct {
		Items []struct {
			ID string `json:"id"`
		} `json:"items"`
	}
	structured, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatalf("marshal structured content: %v", err)
	}
	if err := json.Unmarshal(structured, &toolOut); err != nil {
		t.Fatalf("decode tool output %s: %v", structured, err)
	}

	// The same question over REST, with the SAME token.
	req, err := http.NewRequest(http.MethodGet, f.ts.URL+"/v0/runs", nil)
	if err != nil {
		t.Fatalf("build REST request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET /v0/runs: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v0/runs status = %d, want 200", resp.StatusCode)
	}
	var restOut struct {
		Items []struct {
			ID string `json:"id"`
		} `json:"items"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&restOut); err != nil {
		t.Fatalf("decode REST response: %v", err)
	}

	var toolIDs, restIDs []string
	for _, it := range toolOut.Items {
		toolIDs = append(toolIDs, it.ID)
	}
	for _, it := range restOut.Items {
		restIDs = append(restIDs, it.ID)
	}
	if len(toolIDs) == 0 {
		t.Fatal("the MCP tool returned zero runs; the parity comparison would be vacuous")
	}
	if !slices.Equal(toolIDs, restIDs) {
		t.Errorf("MCP tool run ids %v != REST run ids %v", toolIDs, restIDs)
	}
	if len(toolIDs) != 1 || toolIDs[0] != seeded.ID.String() {
		t.Errorf("run ids = %v, want exactly the seeded run %s", toolIDs, seeded.ID)
	}
}

// ---------------------------------------------------------------------------
// (c) Denial parity
// ---------------------------------------------------------------------------

// TestMCPRoute_DenialParity asserts the route grants no privilege the REST
// surface would not: a token that GET/POST would refuse is refused
// identically through a tool call, because the tool authenticates by dialling
// the same REST route with the same bearer.
func TestMCPRoute_DenialParity(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), mcpRouteDeadline)
	defer cancel()

	f := newMCPFixture(t, nil)
	// read-only: enough to reach the tool surface, not enough to cancel.
	readOnly := f.issueToken(t, "svc:readonly", "read:runs")
	seeded := f.seedRun(t)

	// REST refuses.
	req, err := http.NewRequest(http.MethodPost, f.ts.URL+"/v0/runs/"+seeded.ID.String()+"/cancel", strings.NewReader("{}"))
	if err != nil {
		t.Fatalf("build REST request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+readOnly)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST cancel: %v", err)
	}
	restBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("REST cancel status = %d, want 403:\n%s", resp.StatusCode, restBody)
	}
	if !strings.Contains(string(restBody), "insufficient_scope") {
		t.Fatalf("REST cancel body = %s, want insufficient_scope", restBody)
	}

	// The MCP route refuses too — and since E66.30 (#2459) it refuses EARLIER,
	// at the HTTP layer, before the per-request tool registry exists. A go-sdk
	// client sees that as a transport-level Forbidden rather than a tool
	// result carrying the REST envelope, so the parity claim is now checked in
	// two halves: the SDK call must FAIL, and the raw HTTP envelope for the
	// same tools/call must be the same 403 insufficient_scope REST returned.
	cs := mcpClientSession(t, ctx, f.ts.URL, readOnly, nil)
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name: "fishhawk_cancel_run", Arguments: map[string]any{"run_id": seeded.ID.String()},
	})
	if err == nil && !res.IsError {
		t.Fatal("fishhawk_cancel_run SUCCEEDED through /mcp with a token REST refuses: " +
			"the route granted privilege the REST surface does not")
	}

	status, envelope := f.postMCP(t, readOnly, "",
		callToolBody(1, "fishhawk_cancel_run", map[string]any{"run_id": seeded.ID.String()}))
	if status != http.StatusForbidden {
		t.Errorf("/mcp cancel status = %d, want the 403 REST returned:\n%s", status, envelope)
	}
	if !strings.Contains(envelope, "insufficient_scope") {
		t.Errorf("/mcp cancel envelope = %s, want the same insufficient_scope REST returned", envelope)
	}
}

// TestMCPRoute_ScopeRefusalIsCrossLayer is the cross-boundary assertion the
// per-layer unit tests cannot make: authorization now spans HTTP middleware,
// the per-tool gate, the SDK transport, the registry seam and the inner REST
// call, so this drives a REAL tools/call against a real loopback fishhawkd
// with an under-scoped token and asserts BOTH the insufficient_scope envelope
// AND that the inboundRecorder saw NO inner /v0/ request at all — no registry
// was built and no dial-back happened.
func TestMCPRoute_ScopeRefusalIsCrossLayer(t *testing.T) {
	t.Parallel()
	f := newMCPFixture(t, nil)
	readOnly := f.issueToken(t, "svc:readonly", "read:runs")
	seeded := f.seedRun(t)

	f.recorder.reset()
	status, envelope := f.postMCP(t, readOnly, "",
		callToolBody(1, "fishhawk_cancel_run", map[string]any{"run_id": seeded.ID.String()}))
	if status != http.StatusForbidden {
		t.Fatalf("status = %d, want 403:\n%s", status, envelope)
	}
	if !strings.Contains(envelope, "insufficient_scope") {
		t.Errorf("envelope = %s, want insufficient_scope", envelope)
	}
	if calls := f.recorder.snapshot(); len(calls) != 0 {
		t.Errorf("the refused tools/call reached %d inner /v0/ request(s) (%v); "+
			"the refusal must precede the tool registry entirely", len(calls), calls)
	}
}

// TestMCPRoute_ForgedMcpNameRejected is the test that makes header-based
// authorization sound rather than forgeable. It sends an Mcp-Name naming an
// ALLOWED read tool while the BODY names a write tool the token may not call.
// At 2026-07-28 the SDK proves header/body agreement
// (mcp/streamable_headers.go validateMcpHeaders), so the disagreement is
// answered -32020 CodeHeaderMismatch and the body's tool never runs — zero
// inner /v0/ calls.
func TestMCPRoute_ForgedMcpNameRejected(t *testing.T) {
	t.Parallel()
	f := newMCPFixture(t, nil)
	readOnly := f.issueToken(t, "svc:readonly", "read:runs")
	seeded := f.seedRun(t)

	body := callToolBody(1, "fishhawk_cancel_run", map[string]any{"run_id": seeded.ID.String()})
	req, err := http.NewRequest(http.MethodPost, f.ts.URL+"/mcp", strings.NewReader(body))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Authorization", "Bearer "+readOnly)
	req.Header.Set("Mcp-Protocol-Version", mcpMinProtocolVersion)
	req.Header.Set("Mcp-Method", "tools/call")
	// The FORGERY: a tool this token IS allowed to call, over a body naming
	// one it is not. This header alone satisfies the per-tool scope gate.
	req.Header.Set("Mcp-Name", "fishhawk_list_runs")
	if rule, ok := mcpToolScopeFor("fishhawk_list_runs"); !ok || !rule.satisfiedBy(
		Identity{Subject: "svc:readonly", TokenID: "tok", Scopes: []string{"read:runs"}}) {
		t.Fatal("the forged Mcp-Name does not pass the scope gate; this test's premise is gone")
	}

	f.recorder.reset()
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST /mcp: %v", err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()

	if resp.StatusCode == http.StatusOK {
		t.Fatalf("a forged Mcp-Name was SERVED (200): %s", raw)
	}
	if !strings.Contains(string(raw), "-32020") {
		t.Errorf("body = %s, want the SDK's -32020 HeaderMismatch rejection", raw)
	}
	if calls := f.recorder.snapshot(); len(calls) != 0 {
		t.Errorf("the forged call reached %d inner /v0/ request(s) (%v); "+
			"the body's tool must never run", len(calls), calls)
	}
}

// toolFailureText renders whichever failure channel a tool call used — a
// transport error or an IsError result — as one comparable string.
func toolFailureText(res *mcp.CallToolResult, err error) string {
	if err != nil {
		return err.Error()
	}
	var b strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			b.WriteString(tc.Text)
		}
	}
	return b.String()
}

// ---------------------------------------------------------------------------
// (d) In-request progress notifications (CONDITION 2)
// ---------------------------------------------------------------------------

// TestMCPRoute_InRequestProgressNotification is the CONDITION-2 demonstration.
//
// Dropping the standalone SSE stream is only acceptable if IN-REQUEST
// notifications survive: Fishhawk's long-running tools (run_stage output,
// await_review/await_audit, the #1963 heartbeat) depend on them, and they
// ride the POST response's own stream rather than the standalone GET stream.
// The go-sdk documents this for stateless mode ("Server->Client notifications
// may reach the client if they are made in the context of an incoming
// request"), but a doc comment is not a demonstration — so this drives a real
// long-running tool over POST /mcp with a progressToken and asserts at least
// one progress notification reaches the client on that response.
//
// fishhawk_await_audit is the vehicle because it emits one heartbeat per poll
// tick. The tick interval is the tool's own 3s default and is not injectable
// from this package, so the call is armed with a timeout comfortably past one
// tick and the test costs a few seconds of wall clock. That is the price of
// proving the property at the real HTTP boundary rather than in-memory.
func TestMCPRoute_InRequestProgressNotification(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), mcpRouteDeadline)
	defer cancel()

	f := newMCPFixture(t, nil)
	token := f.issueToken(t, "svc:progress", "read:runs")
	seeded := f.seedRun(t)

	var mu sync.Mutex
	var notes []*mcp.ProgressNotificationParams
	cs := mcpClientSession(t, ctx, f.ts.URL, token, &mcp.ClientOptions{
		ProgressNotificationHandler: func(_ context.Context, req *mcp.ProgressNotificationClientRequest) {
			mu.Lock()
			notes = append(notes, req.Params)
			mu.Unlock()
		},
	})

	params := &mcp.CallToolParams{
		Name: "fishhawk_await_audit",
		Arguments: map[string]any{
			"run_id":          seeded.ID.String(),
			"category":        "implement_reviewed",
			"timeout_seconds": 5,
		},
	}
	params.SetProgressToken("mcproute-progress-1")

	start := time.Now()
	res, err := cs.CallTool(ctx, params)
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	if res.IsError {
		t.Fatalf("CallTool returned IsError; content: %+v", res.Content)
	}
	if elapsed := time.Since(start); elapsed < 3*time.Second {
		t.Fatalf("the await returned after %s, before the tool's first 3s poll tick — "+
			"no heartbeat could have been emitted, so this run proves nothing", elapsed)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(notes) == 0 {
		t.Fatal("ZERO progress notifications reached the client over POST /mcp. Stateless mode does not " +
			"deliver in-request notifications, which invalidates the transport-mode decision — STOP and " +
			"re-plan rather than relaxing this assertion")
	}
	for i, n := range notes {
		if n.ProgressToken != "mcproute-progress-1" {
			t.Errorf("notification[%d] progressToken = %v, want the request's token", i, n.ProgressToken)
		}
	}
}

// ---------------------------------------------------------------------------
// (e) CONDITION 3 end-to-end: the dialled URL carries the pinned IP
// ---------------------------------------------------------------------------

// TestMCPRoute_SelfURLPinnedToResolvedIP is the CONDITION-3 end-to-end proof.
//
// The self URL is configured as a HOSTNAME ("localhost:<port>") whose
// injected resolver answers loopback at construction and a PUBLIC address on
// every lookup afterwards. If the route stored the hostname, the HTTP client
// would re-resolve it at call time. The assertion is on the Host header the
// loopback call ACTUALLY arrives with: a pinned IP literal proves the
// hostname was resolved once and frozen, because the two are otherwise
// indistinguishable on this machine (localhost really does resolve to
// 127.0.0.1, so the call would still land — just with the wrong Host, and in
// production against the wrong host entirely).
func TestMCPRoute_SelfURLPinnedToResolvedIP(t *testing.T) {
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

	var listenPort string
	f := newMCPFixture(t, func(cfg *Config) {
		_, port, err := net.SplitHostPort(cfg.Addr)
		if err != nil {
			t.Fatalf("split listener addr %q: %v", cfg.Addr, err)
		}
		listenPort = port
		cfg.MCPSelfURL = "http://localhost:" + port
		cfg.mcpLookupIP = lookup
	})

	wantSelf := "http://127.0.0.1:" + listenPort
	if f.server.mcpRoute.selfURL != wantSelf {
		t.Fatalf("selfURL = %q, want the pinned %q", f.server.mcpRoute.selfURL, wantSelf)
	}

	token := f.issueToken(t, "svc:pinned", "read:runs")
	f.seedRun(t)
	status, resp := f.postMCP(t, token, "", callToolBody(1, "fishhawk_list_runs", map[string]any{}))
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", status, resp)
	}

	inbound := lastInboundFor(t, f.recorder.snapshot(), "/v0/runs")
	if inbound.host != "127.0.0.1:"+listenPort {
		t.Fatalf("the loopback call arrived with Host %q, want the pinned %q — the self URL kept the "+
			"hostname, so the HTTP client re-resolved it at call time and a DNS change would carry the "+
			"caller's bearer off-host", inbound.host, "127.0.0.1:"+listenPort)
	}

	// Prove the resolver really did flip, so the assertion above is about
	// pinning rather than a record that never changed.
	after, err := lookup("localhost")
	if err != nil || len(after) != 1 || after[0].IsLoopback() {
		t.Fatalf("post-construction lookup = %v (err %v), want a single non-loopback address", after, err)
	}
}

// ---------------------------------------------------------------------------
// (e) OAuth AS-issued (fho_) access tokens across all four layers (#2391)
// ---------------------------------------------------------------------------

// newOAuthMCPFixture stands up the cross-layer harness with the OAuth AS enabled
// over store (issuer https://as.example, resource https://as.example/mcp).
func newOAuthMCPFixture(t *testing.T, store *fakeOAuthStore) *mcpFixture {
	t.Helper()
	return newMCPFixture(t, func(cfg *Config) {
		cfg.OAuthASIssuer = testIssuer
		cfg.OAuthStore = store
		cfg.OAuthCIMDFetcher = newCIMDFetcher(newCIMD())
	})
}

// TestMCPRoute_OAuthTokenEndToEnd is the cross-layer proof (HTTP handler +
// middleware + oauthas domain + oauthstore persistence): a matching-audience
// fho_ access token presented at POST /mcp is accepted, drives a real tool call,
// and the tool's dial-back to fishhawkd's own REST API carries that same fho_
// token — which fails on a 401 unless the fho_ token authenticates on ordinary
// REST routes too (the assumption that drove audience validation into
// bearerAuth).
//
// The bearer is minted by driving the REAL token endpoint — an
// authorization-code redemption at POST /v0/oauth/token via handleOAuthToken,
// which persists the access token through the store's RedeemAuthorizationCode
// and hands back exactly the plaintext /mcp then validates. That closes the
// test_vacuity a hand-seeded record left open: a directly-fabricated
// AccessToken row would keep every assertion below green even if the token
// endpoint emitted an incompatible token or persistence could not authenticate
// one, because the endpoint and persistence would never be on the path. The
// code is seeded BY CONSTRUCTION (mintCode), never the access token; the token
// under assertion is the endpoint's own emission.
func TestMCPRoute_OAuthTokenEndToEnd(t *testing.T) {
	t.Parallel()
	store := newFakeOAuthStore()
	store.seedClient(storeClient("github", "client-x", []string{"https://app.example/cb"}))
	f := newOAuthMCPFixture(t, store)

	code := mintCode(t, store)
	fho := decodeToken(t, postToken(f.server, codeExchangeForm(code), nil)).AccessToken
	if !strings.HasPrefix(fho, "fho_") {
		t.Fatalf("token endpoint emitted %q, want an fho_ access token", fho)
	}
	seeded := f.seedRun(t)

	status, resp := f.postMCP(t, fho, "", callToolBody(1, "fishhawk_list_runs", map[string]any{}))
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", status, resp)
	}
	if !strings.Contains(resp, seeded.ID.String()) {
		t.Fatalf("tool result does not mention the seeded run %s:\n%s", seeded.ID, resp)
	}
	inbound := lastInboundFor(t, f.recorder.snapshot(), "/v0/runs")
	if inbound.auth != "Bearer "+fho {
		t.Errorf("dial-back carried %q, want the fho_ token %q", inbound.auth, "Bearer "+fho)
	}
}

// TestMCPRoute_ForeignAudienceTokenRejectedEndToEnd seeds a token whose audience
// is a DIFFERENT resource — bad state BY CONSTRUCTION, never by calling the
// control — and asserts /mcp answers the 401 discovery challenge, never admitting
// it to the tool surface.
func TestMCPRoute_ForeignAudienceTokenRejectedEndToEnd(t *testing.T) {
	t.Parallel()
	store := newFakeOAuthStore()
	f := newOAuthMCPFixture(t, store)
	const fho = "fho_foreignforeignforeignforeignforeign01"
	store.seedAccessToken(fho, "github:mallory", "https://other.example/mcp", "", []string{"read:runs"})
	f.seedRun(t)

	status, resp := f.postMCP(t, fho, "", callToolBody(1, "fishhawk_list_runs", map[string]any{}))
	if status != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401 (foreign audience rejected):\n%s", status, resp)
	}
	if !strings.Contains(resp, "authentication_required") {
		t.Errorf("body = %s, want authentication_required", resp)
	}
	// The foreign-audience token must never have reached the tool dial-back.
	for _, c := range f.recorder.snapshot() {
		if c.path == "/v0/runs" {
			t.Errorf("foreign-audience token reached the REST dial-back at %s; it must be refused at /mcp", c.path)
		}
	}
}
