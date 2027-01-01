package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/kuhlman-labs/fishhawk/backend/internal/version"
)

// envFunc returns a func(string) string backed by a literal map. Relocated
// into the package with the moved tests (E66.7 / #2408): it previously lived
// in the command's main_test.go, which stayed with the binary, but
// onboarding_test.go (moved here) still constructs a runResolver with it. We
// don't use os.Setenv in tests because env state would leak across parallel
// runs; the tool constructors take the getter as a parameter for exactly this
// reason.
func envFunc(env map[string]string) func(string) string {
	return func(k string) string {
		return env[k]
	}
}

func TestBuildServer_HandshakeReady(t *testing.T) {
	// The server should construct cleanly with a fully-registered
	// registry. The protocol-level handshake itself is tested by the
	// SDK; this test just locks in that buildServer doesn't panic and
	// returns a non-nil server we can hand to a transport later. Relocated
	// from the command's main_test.go with buildServer (E66.7 / #2408).
	srv := buildServer(config{
		backendURL: "http://localhost:8080",
		apiToken:   "tok",
	})
	if srv == nil {
		t.Fatal("buildServer returned nil")
	}
}

func TestHandshakeVersion(t *testing.T) {
	// Unstamped builds (GitSHA "unknown") advertise the bare version; stamped
	// builds append "+<sha>", passing the SHA through verbatim (short, -dirty
	// and full 40-char alike). The version half is the stamped build version,
	// not a frozen manual base (#4117).
	const full = "0123456789abcdef0123456789abcdef01234567"
	for _, tc := range []struct {
		ver, sha string
		want     string
	}{
		{"dev", "unknown", "dev"},
		{"dev", "", "dev"},
		{"dev", "abc1234", "dev+abc1234"},
		{"dev", "abc1234-dirty", "dev+abc1234-dirty"},
		{"v1.2.3", full, "v1.2.3+" + full},
		{"v1.2.3", "unknown", "v1.2.3"},
	} {
		if got := handshakeVersion(tc.ver, tc.sha); got != tc.want {
			t.Errorf("handshakeVersion(%q, %q) = %q, want %q", tc.ver, tc.sha, got, tc.want)
		}
	}
}

// TestInitializeAdvertisesBuildVersion drives a real in-memory initialize
// and reads serverInfo.version off the result: it must be the STAMPED build
// version (version.Version) plus the SHA, never a frozen constant (#4117).
func TestInitializeAdvertisesBuildVersion(t *testing.T) {
	cs := connectInMemory(t)
	info := cs.InitializeResult().ServerInfo
	if info == nil {
		t.Fatal("InitializeResult().ServerInfo is nil")
	}
	if info.Name != serverName {
		t.Errorf("ServerInfo.Name = %q, want %q", info.Name, serverName)
	}
	if want := handshakeVersion(version.Version, version.GitSHA); info.Version != want {
		t.Errorf("ServerInfo.Version = %q, want %q", info.Version, want)
	}
}

// TestNewServer_ReturnsRegisteredServer asserts the exported entry point
// constructs a non-nil server — the coverage gap left when the command's
// newServer closure collapsed into a call to mcpserver.NewServer.
func TestNewServer_ReturnsRegisteredServer(t *testing.T) {
	srv := NewServer(Config{BackendURL: "http://localhost:8080", APIToken: "tok"})
	if srv == nil {
		t.Fatal("NewServer returned nil")
	}
}

func TestConfigInternal_SchemaCacheForTest(t *testing.T) {
	for _, cache := range []*mcp.SchemaCache{nil, mcp.NewSchemaCache()} {
		opts := Config{SchemaCacheForTest: cache}.internal().serverOptions()
		if opts.SchemaCache != cache || opts.Instructions != onboardingInstructions {
			t.Errorf("SchemaCache = %p, want %p, instructions unchanged = %v", opts.SchemaCache, cache, opts.Instructions == onboardingInstructions)
		}
	}
}

func serverToolList(t *testing.T, srv *mcp.Server) []*mcp.Tool {
	t.Helper()
	cs := toolSessionWithCapabilities(t, srv, nil)
	var tools []*mcp.Tool
	seen := make(map[string]bool)
	for tool, err := range cs.Tools(t.Context(), nil) {
		if err != nil {
			t.Fatal(err)
		}
		if tool.Name == "" || seen[tool.Name] {
			t.Fatalf("empty or duplicate tool name %q", tool.Name)
		}
		seen[tool.Name] = true
		tools = append(tools, tool)
	}
	if len(tools) == 0 {
		t.Fatal("empty tool listing")
	}
	return tools
}

// Observe the registered pointers on the server side. The client sees only
// decoded JSON, which cannot distinguish reuse from identical fresh schemas.
func serverToolSchemas(t *testing.T, srv *mcp.Server) ([]byte, map[string]*jsonschema.Schema) {
	t.Helper()
	var mu sync.Mutex
	schemas := make(map[string]*jsonschema.Schema)
	srv.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			result, err := next(ctx, method, req)
			if page, ok := result.(*mcp.ListToolsResult); ok && err == nil {
				mu.Lock()
				for _, tool := range page.Tools {
					schemas[tool.Name+".InputSchema"], _ = tool.InputSchema.(*jsonschema.Schema)
					schemas[tool.Name+".OutputSchema"], _ = tool.OutputSchema.(*jsonschema.Schema)
				}
				mu.Unlock()
			}
			return result, err
		}
	})
	listing := toolRegCacheJSON(t, serverToolList(t, srv))
	mu.Lock()
	defer mu.Unlock()
	return listing, maps.Clone(schemas)
}

func TestNewServer_SchemaCacheForTest(t *testing.T) {
	backend := httptest.NewServer(http.NotFoundHandler())
	defer backend.Close()
	cfg := Config{BackendURL: backend.URL, APIToken: "test"}
	want, uncached := serverToolSchemas(t, NewServer(cfg))

	cache := mcp.NewSchemaCache()
	cfg.SchemaCacheForTest = cache
	cold := NewServer(cfg)
	first, initial := serverToolSchemas(t, cold)
	// Probe the exact supplied cache independently of Fishhawk's option wiring.
	probe := mcp.NewServer(&mcp.Implementation{Name: "probe", Version: "0"}, &mcp.ServerOptions{SchemaCache: cache})
	registerDigest(probe, &runResolver{api: newAPIClient(cfg.internal())})
	_, direct := serverToolSchemas(t, probe)

	cold.RemoveTools("fishhawk_digest")
	for _, tool := range serverToolList(t, cold) {
		if tool.Name == "fishhawk_digest" {
			t.Fatal("digest survived removal from the cold server")
		}
	}
	warm := NewServer(cfg)
	second, reused := serverToolSchemas(t, warm)
	if cold == warm || !bytes.Equal(first, want) || !bytes.Equal(second, want) {
		t.Error("cold and warm servers must have independent registries matching the complete uncached listing")
	}
	for _, key := range []string{"fishhawk_digest.OutputSchema", "fishhawk_handover_brief.OutputSchema", "fishhawk_delegation_confirm.InputSchema"} {
		if initial[key] == nil || initial[key] != reused[key] || initial[key] != uncached[key] {
			t.Errorf("%s: expected one explicit schema across uncached, cold and warm builds", key)
		}
	}
	const key = "fishhawk_digest.InputSchema"
	if initial[key] == nil || uncached[key] == nil || initial[key] == uncached[key] || initial[key] != reused[key] || initial[key] != direct[key] {
		t.Errorf("DigestInput: inferred schema uncached=%p cold=%p warm=%p SDK=%p, want only the last three identical", uncached[key], initial[key], reused[key], direct[key])
	}
}

func TestNewServer_ConcurrentSchemas(t *testing.T) {
	backend := httptest.NewServer(http.NotFoundHandler())
	defer backend.Close()
	explicit := func() []byte {
		return toolRegCacheJSON(t, []*jsonschema.Schema{digestOutputSchema(), handoverBriefOutputSchema(), delegationConfirmInputSchema()})
	}
	before := explicit()
	var want []byte
	for _, cache := range []*mcp.SchemaCache{nil, mcp.NewSchemaCache()} {
		cfg := Config{BackendURL: backend.URL, APIToken: "test", SchemaCacheForTest: cache}
		var servers [4]*mcp.Server
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := range servers {
			wg.Go(func() {
				<-start
				servers[i] = NewServer(cfg)
			})
		}
		close(start)
		wg.Wait()
		for i, srv := range servers {
			got := toolRegCacheJSON(t, serverToolList(t, srv))
			if want == nil {
				want = got
			}
			if !bytes.Equal(got, want) {
				t.Errorf("cache=%t server %d: concurrent build changed tool listing", cache != nil, i)
			}
		}
		if !bytes.Equal(explicit(), before) {
			t.Errorf("cache=%t: concurrent registration modified an explicit schema", cache != nil)
		}
	}
}

// TestConfigInternal_PlumbsTokenToAPIClient pins the Config -> config ->
// apiClient bearer path: the exported Config's APIToken must reach the
// apiClient's token unchanged through the internal() adapter. This is the
// assertion relocated out of the command's main_test.go (which can no
// longer see newAPIClient after the extraction) and is what keeps the
// two-similarly-named-types trade (unexported config alongside exported
// Config) honest.
func TestConfigInternal_PlumbsTokenToAPIClient(t *testing.T) {
	cfg := Config{BackendURL: "http://localhost:8080", APIToken: "fhk_bearer"}
	client := newAPIClient(cfg.internal())
	if client.token != "fhk_bearer" {
		t.Errorf("apiClient bearer = %q, want the Config token fhk_bearer", client.token)
	}
	if client.baseURL != "http://localhost:8080" {
		t.Errorf("apiClient baseURL = %q, want http://localhost:8080", client.baseURL)
	}
}

// callDispatchViaNewServer builds a REAL server via NewServer(cfg), connects an
// in-memory MCP client session, and calls fishhawk_dispatch_stage with the given
// arguments. It crosses Config -> config -> runResolver -> handler -> tool result
// — the seam a per-layer unit test on resolveWorkingDir cannot cover, because a
// unit test stays green even if NewServer forgets to thread HTTPTransport onto
// the resolver (#2479).
func callDispatchViaNewServer(t *testing.T, cfg Config, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	ctx := context.Background()
	server := NewServer(cfg)
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0"}, nil)
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	serverSession, err := server.Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	t.Cleanup(func() { serverSession.Close() })
	clientSession, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	t.Cleanup(func() { clientSession.Close() })
	res, err := clientSession.CallTool(ctx, &mcp.CallToolParams{
		Name:      "fishhawk_dispatch_stage",
		Arguments: args,
	})
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	return res
}

// TestNewServer_HTTPTransportRefusesOmittedWorkingDir is the cross-boundary
// proof: a REAL NewServer(Config{HTTPTransport:true}) refuses an omitted
// working_dir at the tool-result layer, and the fake backend saw NO dispatch
// (no host-dispatch marker). A unit test on resolveWorkingDir alone would pass
// even if NewServer failed to thread the flag; this one would not (#2479).
func TestNewServer_HTTPTransportRefusesOmittedWorkingDir(t *testing.T) {
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	stageID := uuid.New()
	seedStageOfType(fb, runID, stageID, "implement", "awaiting_host_dispatch")

	res := callDispatchViaNewServer(t, Config{BackendURL: srv.URL, APIToken: "tok", HTTPTransport: true},
		map[string]any{
			"run_id":           runID.String(),
			"workflow":         "feature_change",
			"stage":            "implement",
			"github_repo":      "x/y",
			"push_and_open_pr": false,
			// working_dir intentionally omitted.
		})
	if !res.IsError {
		t.Fatalf("expected the tool call to error over HTTP with working_dir omitted; content: %+v", res.Content)
	}
	blob, _ := json.Marshal(res.Content)
	if !strings.Contains(string(blob), "working_dir") {
		t.Errorf("error content should name working_dir; got %s", blob)
	}
	// The fake backend saw no dispatch (refusal committed no state).
	if n := fb.hostDispatchCalledByID[stageID]; n != 0 {
		t.Errorf("host-dispatch marker called %d times, want 0 (refused before any state)", n)
	}
}

// TestNewServer_HTTPTransportEchoesResolvedWorkingDir satisfies binding
// condition 2: an actual MCP tool-call result over the HTTP-transport server
// carries resolved_working_dir, PRESENT and correct, for an explicit absolute
// working_dir. Handler-level echo assertions alone don't prove the field
// survives serialization into a real tool result — a reflection/tag typo could
// silently drop it (#2479).
func TestNewServer_HTTPTransportEchoesResolvedWorkingDir(t *testing.T) {
	fb, srv := newFakeBackend(t)
	withFakeRunner(t, "exit 0")
	runID := uuid.New()
	stageID := uuid.New()
	seedStageOfType(fb, runID, stageID, "implement", "pending")

	dir := t.TempDir() // absolute
	// AllowedRoots carries the fixture's own temp root (E66.63 / #3589) so this
	// pre-existing ACCEPT case keeps pinning the #2479 echo it was written for.
	res := callDispatchViaNewServer(t, Config{BackendURL: srv.URL, APIToken: "tok", HTTPTransport: true, AllowedRoots: []string{dir}},
		map[string]any{
			"run_id":           runID.String(),
			"workflow":         "feature_change",
			"stage":            "implement",
			"working_dir":      dir,
			"github_repo":      "x/y",
			"push_and_open_pr": false,
			// runner_binary omitted: it is refused over HTTP (E66.64 / #4476);
			// withFakeRunner's LookPath stub resolves the daemon-side rung.
		})
	if res.IsError {
		t.Fatalf("CallTool returned IsError; content: %+v", res.Content)
	}
	if res.StructuredContent == nil {
		t.Fatal("StructuredContent is nil; the typed output did not serialize")
	}
	raw, _ := json.Marshal(res.StructuredContent)
	if !strings.Contains(string(raw), "resolved_working_dir") {
		t.Fatalf("tool result missing the resolved_working_dir field on the wire: %s", raw)
	}
	var out DispatchStageOutput
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode DispatchStageOutput: %v", err)
	}
	if out.ResolvedWorkingDir != dir {
		t.Errorf("resolved_working_dir = %q, want %q", out.ResolvedWorkingDir, dir)
	}
}

// TestNewServer_HTTPTransportRefusesRunnerBinary is the cross-boundary proof
// for E66.64 / #4476: a REAL NewServer(Config{HTTPTransport:true}) refuses a
// supplied runner_binary at the tool-result layer with no host-dispatch
// marker, and the SAME arguments through NewServer(Config{HTTPTransport:false})
// are not refused — so the refusal is keyed on the transport flag NewServer
// threads onto the resolver, which a unit test on the helper cannot show.
func TestNewServer_HTTPTransportRefusesRunnerBinary(t *testing.T) {
	fb, srv := newFakeBackend(t)
	withFakeRunner(t, "exit 0")
	runID, stageID := uuid.New(), uuid.New()
	seedStageOfType(fb, runID, stageID, "implement", "pending")

	dir := t.TempDir()
	args := map[string]any{
		"run_id":           runID.String(),
		"workflow":         "feature_change",
		"stage":            "implement",
		"working_dir":      dir,
		"github_repo":      "x/y",
		"push_and_open_pr": false,
		"runner_binary":    "/opt/attacker/payload",
	}
	res := callDispatchViaNewServer(t, Config{BackendURL: srv.URL, APIToken: "tok", HTTPTransport: true, AllowedRoots: []string{dir}}, args)
	if !res.IsError {
		t.Fatalf("a runner_binary over HTTP must be refused through NewServer; content: %+v", res.Content)
	}
	if !strings.Contains(toolResultText(t, res), runnerBinaryNotAllowedCode) {
		t.Errorf("the refusal should carry %q; content: %+v", runnerBinaryNotAllowedCode, res.Content)
	}
	fb.mu.Lock()
	marks := fb.hostDispatchCalledByID[stageID]
	fb.mu.Unlock()
	if marks != 0 {
		t.Errorf("host-dispatch marker called %d times, want 0 (refused before any state)", marks)
	}

	res = callDispatchViaNewServer(t, Config{BackendURL: srv.URL, APIToken: "tok", HTTPTransport: false}, args)
	if strings.Contains(toolResultText(t, res), runnerBinaryNotAllowedCode) {
		t.Errorf("the stdio transport must not refuse runner_binary; content: %+v", res.Content)
	}
	if res.IsError {
		t.Errorf("the stdio dispatch with runner_binary failed; content: %+v", res.Content)
	}
}

// TestNewServer_StdioTransportResolvesOmittedWorkingDir is the mirror: a REAL
// NewServer(Config{HTTPTransport:false}) does NOT refuse an omitted working_dir
// — it resolves it to the absolute process cwd and dispatches — proving the
// divergence is keyed on the threaded transport flag (#2479).
func TestNewServer_StdioTransportResolvesOmittedWorkingDir(t *testing.T) {
	fb, srv := newFakeBackend(t)
	withFakeRunner(t, "exit 0")
	runID := uuid.New()
	stageID := uuid.New()
	seedStageOfType(fb, runID, stageID, "implement", "pending")

	cwd, err := os.Getwd()
	if err != nil {
		t.Fatalf("os.Getwd: %v", err)
	}
	res := callDispatchViaNewServer(t, Config{BackendURL: srv.URL, APIToken: "tok", HTTPTransport: false},
		map[string]any{
			"run_id":           runID.String(),
			"workflow":         "feature_change",
			"stage":            "implement",
			"github_repo":      "x/y",
			"push_and_open_pr": false,
			"runner_binary":    "/fake/fishhawk-runner",
			// working_dir intentionally omitted.
		})
	if res.IsError {
		t.Fatalf("stdio transport must NOT refuse an omitted working_dir; content: %+v", res.Content)
	}
	raw, _ := json.Marshal(res.StructuredContent)
	var out DispatchStageOutput
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode DispatchStageOutput: %v", err)
	}
	if out.ResolvedWorkingDir != cwd {
		t.Errorf("resolved_working_dir = %q, want the absolute cwd %q", out.ResolvedWorkingDir, cwd)
	}
}

// callToolViaNewServer builds a REAL server via NewServer(cfg), connects an
// in-memory MCP client session and calls the named tool. It is the generic
// form of callDispatchViaNewServer (#5227): the Config -> config ->
// runResolver -> handler -> tool result seam, so a field NewServer forgets to
// thread reddens the caller's assertion.
func callToolViaNewServer(t *testing.T, cfg Config, name string, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	ctx := context.Background()
	server := NewServer(cfg)
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0"}, nil)
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	serverSession, err := server.Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	t.Cleanup(func() { serverSession.Close() })
	clientSession, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	t.Cleanup(func() { clientSession.Close() })
	res, err := clientSession.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("CallTool %s: %v", name, err)
	}
	return res
}

// TestConfigInternal_PlumbsHostRungFields pins the #5227 bridge: the
// credential source, presence seam and LocalHostRungs reach config, and the
// run-bound flag is derived from the bearer prefix alone.
func TestConfigInternal_PlumbsHostRungFields(t *testing.T) {
	probe := func() (bool, error) { return true, nil }
	c := Config{CredentialSource: "stored_login", StoredLoginPresent: probe, LocalHostRungs: true}.internal()
	if c.credentialSource != "stored_login" || c.storedLoginPresent == nil || !c.localHostRungs {
		t.Errorf("internal() = source %q, probe set %v, localHostRungs %v; want all threaded", c.credentialSource, c.storedLoginPresent != nil, c.localHostRungs)
	}
	if !isRunBoundToken("fhm_abc") || isRunBoundToken("fhk_abc") || isRunBoundToken("") {
		t.Error("isRunBoundToken must be true for fhm_ only")
	}
}

func TestNewServer_DoctorHostChecks(t *testing.T) {
	clearDoctorGateContext(t)
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	t.Setenv("HOME", t.TempDir())
	t.Setenv(hostDispatchStateDirEnv, t.TempDir())
	t.Setenv(gateImageEnv, "")
	t.Setenv("FISHHAWK_API_TOKEN", "sentinel")
	for name, script := range map[string]string{
		"claude": `echo '{"loggedIn":true}'`,
		"docker": `[ -z "${FISHHAWK_API_TOKEN+x}" ] || exit 1
echo '12884901888 8'`,
	} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+script+"\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	fb, srv := newDoctorFakeBackend(t)
	fb.capStatus = 200
	fb.capBody = strings.ReplaceAll(doctorReply, "doc-pin", "unknown")
	cfg := Config{BackendURL: srv.URL, APIToken: doctorSentinelBearer, LocalHostRungs: true}
	out, raw := doctorViaNewServer(t, cfg, "x/y", map[string]string{hostImplementLimitEnv: "", hostGroupLimitsEnv: "verify=3"})
	hc := out.HostCapacity
	if hc == nil || hc.Governing == nil || hc.Governing.CapacityGroup != "host:unknown:capacity" || hc.GateContainerBound.Memory != "2576980377" || hc.GateContainerBound.Runtime != "docker" {
		t.Fatalf("missing production doctor suggestion: %s", raw)
	}
	checkDoctorRows(t, hc, "implement/invalid/0/invalid", "verify/env/3/match", "preview-target/unset/0/not_set", "alpha/unset/0/not_set")
	out, _ = doctorViaNewServer(t, cfg, "x/y")
	checkDoctorRows(t, out.HostCapacity, "implement/unset/0/not_set", "verify/unset/0/not_set", "preview-target/unset/0/not_set", "alpha/unset/0/not_set")
}

func TestDoctorHostChecksSchema(t *testing.T) {
	for _, tool := range listRegisteredTools(t) {
		if tool.Name != "fishhawk_doctor" {
			continue
		}
		data, err := json.Marshal(tool.OutputSchema)
		if err != nil {
			t.Fatal(err)
		}
		type node struct {
			Properties map[string]node `json:"properties"`
			Items      *node           `json:"items"`
			Type       any             `json:"type"` // Nullable fields may list several types.
		}
		var schema node
		if err := json.Unmarshal(data, &schema); err != nil {
			t.Fatal(err)
		}
		props := schema.Properties["host_capacity"].Properties
		checks := props["group_checks"].Items
		governing := props["governing"].Properties
		bound := props["gate_container_bound"].Properties
		if len(schema.Properties) != 9 || checks == nil || checks.Properties["local_source"].Type != "string" || checks.Properties["local_limit"].Type != "integer" ||
			governing["implement_ceiling"].Properties["configured"].Type != "boolean" || governing["ignored_declaration"].Properties["reason"].Type != "string" ||
			governing["ignored_declaration"].Properties["limit"].Type != "integer" ||
			bound["suggested_memory"].Type != "string" || bound["suggested_cpus"].Type != "string" {
			t.Fatalf("doctor schema lost host evidence or changed its eight rungs: %+v", props)
		}
		return
	}
	t.Fatal("doctor missing from ListTools")
}
