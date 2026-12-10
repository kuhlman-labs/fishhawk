package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The default-config tool listing, built ONCE per test process (#5817).
//
// Hundreds of tests read only a served tool description or schema, and each
// used to rebuild the whole registry (buildServer, registerTools with its
// jsonschema resolution, and an in-memory ListTools round trip) to do it. This
// file builds that listing once and hands every caller a freshly decoded deep
// copy, so no caller can change what another one reads.
//
// The listing is built EAGERLY in init(), before any test runs. No test can have
// swapped a package seam at that point, so the cached listing is always the
// default-config one. A test that changes a description-rendering variable
// (TestToolDescriptionsRenderWindowConstant) must call the UNCACHED
// toolRegCacheFreshTools instead. TestToolRegistryCache_MatchesFreshListing pins
// the cached listing against a fresh build, and
// TestToolRegistryCache_ReturnsIsolatedCopies pins the copy semantics.
//
// listRegisteredTools (resume_split_filing_test.go) deliberately stays on
// NewServer: it reads the production registration path, which this cache does
// not build.

// toolRegCacheSnapshot holds the marshalled ListTools result, or the error that
// stopped the build. A failed build fails every caller with that error; it
// never serves an empty listing.
type toolRegCacheSnapshot struct {
	raw []byte
	err error
}

// toolRegCacheListing is the process-wide snapshot that init fills.
var toolRegCacheListing toolRegCacheSnapshot

func init() {
	raw, err := toolRegCacheBuild()
	toolRegCacheListing = toolRegCacheSnapshot{raw: raw, err: err}
}

// toolRegCacheListTools builds the default-config registry: the config,
// resolver and registration every description/schema helper used before the
// cache. It returns the tools as served over a real in-memory ListTools.
func toolRegCacheListTools() ([]*mcp.Tool, error) {
	ctx := context.Background()
	cfg := config{backendURL: "http://localhost:8080", apiToken: "tok"}
	srv := buildServer(cfg)
	registerTools(srv, &runResolver{api: newAPIClient(cfg), getenv: envFuncFromMap(nil)})

	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0"}, nil)
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	serverSession, err := srv.Connect(ctx, serverTransport, nil)
	if err != nil {
		return nil, fmt.Errorf("server connect: %w", err)
	}
	defer func() { _ = serverSession.Close() }()
	clientSession, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		return nil, fmt.Errorf("client connect: %w", err)
	}
	defer func() { _ = clientSession.Close() }()

	res, err := clientSession.ListTools(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("ListTools: %w", err)
	}
	return res.Tools, nil
}

// toolRegCacheBuild lists the default-config tools and marshals them.
func toolRegCacheBuild() ([]byte, error) {
	tools, err := toolRegCacheListTools()
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(tools)
	if err != nil {
		return nil, fmt.Errorf("marshal tool listing: %w", err)
	}
	return raw, nil
}

// tools decodes a fresh copy of the snapshot. A recorded build error is
// returned as-is, before any decode.
func (s toolRegCacheSnapshot) tools() ([]*mcp.Tool, error) {
	if s.err != nil {
		return nil, fmt.Errorf("tool registry cache build failed: %w", s.err)
	}
	var out []*mcp.Tool
	if err := json.Unmarshal(s.raw, &out); err != nil {
		return nil, fmt.Errorf("decode cached tool listing: %w", err)
	}
	return out, nil
}

// toolRegCacheTools returns a private deep copy of the cached default-config
// listing, in ListTools order.
func toolRegCacheTools(t testing.TB) []*mcp.Tool {
	t.Helper()
	tools, err := toolRegCacheListing.tools()
	if err != nil {
		t.Fatalf("%v", err)
	}
	return tools
}

// toolRegCacheToolMap returns a private deep copy of the cached listing keyed
// by tool name.
func toolRegCacheToolMap(t testing.TB) map[string]*mcp.Tool {
	t.Helper()
	tools := toolRegCacheTools(t)
	out := make(map[string]*mcp.Tool, len(tools))
	for _, tool := range tools {
		out[tool.Name] = tool
	}
	return out
}

// toolRegCacheTool returns a private copy of one cached tool, failing the test
// when the tool is not registered.
func toolRegCacheTool(t testing.TB, name string) *mcp.Tool {
	t.Helper()
	tool, ok := toolRegCacheToolMap(t)[name]
	if !ok {
		t.Fatalf("%s is not registered/visible over ListTools", name)
	}
	return tool
}

// toolRegCacheDescriptions returns a private name -> description map from the
// cached listing.
func toolRegCacheDescriptions(t testing.TB) map[string]string {
	t.Helper()
	return toolRegCacheDescriptionMap(toolRegCacheTools(t))
}

// toolRegCacheFreshTools builds the default-config registry NOW, without the
// cache. Use it in a test that changes a description-rendering variable first.
func toolRegCacheFreshTools(t testing.TB) []*mcp.Tool {
	t.Helper()
	tools, err := toolRegCacheListTools()
	if err != nil {
		t.Fatalf("fresh tool listing: %v", err)
	}
	return tools
}

// toolRegCacheFreshDescriptions is the uncached name -> description map.
func toolRegCacheFreshDescriptions(t testing.TB) map[string]string {
	t.Helper()
	return toolRegCacheDescriptionMap(toolRegCacheFreshTools(t))
}

func toolRegCacheDescriptionMap(tools []*mcp.Tool) map[string]string {
	out := make(map[string]string, len(tools))
	for _, tool := range tools {
		out[tool.Name] = tool.Description
	}
	return out
}

// toolRegCacheJSON marshals v for a byte comparison.
func toolRegCacheJSON(t *testing.T, v any) []byte {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return raw
}

// TestToolRegistryCache_MatchesFreshListing pins the cache against a fresh
// default-config build: the same tools in the same order, each with the same
// description and JSON-equal input and output schemas. A cache that dropped a
// tool, served a stale description or decoded a schema differently goes red.
func TestToolRegistryCache_MatchesFreshListing(t *testing.T) {
	t.Parallel()
	fresh := toolRegCacheFreshTools(t)
	cached := toolRegCacheTools(t)

	if len(fresh) == 0 {
		t.Fatal("fresh listing is empty; the comparison would be vacuous")
	}
	if len(cached) != len(fresh) {
		t.Fatalf("cached listing has %d tools, fresh has %d", len(cached), len(fresh))
	}
	for i := range fresh {
		f, c := fresh[i], cached[i]
		if c.Name != f.Name {
			t.Errorf("tool %d: cached name %q, fresh %q", i, c.Name, f.Name)
			continue
		}
		if c.Description != f.Description {
			t.Errorf("%s: cached description differs from the fresh build:\ncached: %q\nfresh:  %q", f.Name, c.Description, f.Description)
		}
		if got, want := toolRegCacheJSON(t, c.InputSchema), toolRegCacheJSON(t, f.InputSchema); !bytes.Equal(got, want) {
			t.Errorf("%s: cached input schema differs from the fresh build", f.Name)
		}
		if got, want := toolRegCacheJSON(t, c.OutputSchema), toolRegCacheJSON(t, f.OutputSchema); !bytes.Equal(got, want) {
			t.Errorf("%s: cached output schema differs from the fresh build", f.Name)
		}
	}
	// Whole-listing check, so a field this loop does not name (annotations,
	// title, _meta) cannot drift either.
	if got, want := toolRegCacheJSON(t, cached), toolRegCacheJSON(t, fresh); !bytes.Equal(got, want) {
		t.Error("cached listing is not byte-equal to the fresh listing once marshalled")
	}
	// The description map the helpers serve must agree with the fresh one too.
	freshDesc := toolRegCacheFreshDescriptions(t)
	cachedDesc := toolRegCacheDescriptions(t)
	if len(cachedDesc) != len(freshDesc) {
		t.Fatalf("cached description map has %d entries, fresh has %d", len(cachedDesc), len(freshDesc))
	}
	for name, want := range freshDesc {
		if got, ok := cachedDesc[name]; !ok || got != want {
			t.Errorf("%s: cached description map entry %q (present=%v), fresh %q", name, got, ok, want)
		}
	}
}

// TestToolRegistryCache_ReturnsIsolatedCopies mutates every kind of value the
// accessors return (a description map entry, a *mcp.Tool, and a nested input
// schema map) and asserts the next call is unaffected. An accessor that handed
// out the cached value by reference goes red here.
func TestToolRegistryCache_ReturnsIsolatedCopies(t *testing.T) {
	t.Parallel()
	const name = "fishhawk_get_run_status"
	wantDesc := toolRegCacheDescriptions(t)[name]
	if wantDesc == "" {
		t.Fatalf("%s has no cached description; the isolation check would be vacuous", name)
	}

	descs := toolRegCacheDescriptions(t)
	descs[name] = "poisoned"
	delete(descs, "fishhawk_start_run")

	tools := toolRegCacheTools(t)
	tools[0].Description = "poisoned"
	tools[0].Name = "poisoned"

	tool := toolRegCacheTool(t, name)
	tool.Description = "poisoned"
	schema, ok := tool.InputSchema.(map[string]any)
	if !ok {
		t.Fatalf("%s InputSchema is %T, want a JSON object map", name, tool.InputSchema)
	}
	props, ok := schema["properties"].(map[string]any)
	if !ok || len(props) == 0 {
		t.Fatalf("%s input schema has no properties to poison", name)
	}
	for k := range props {
		props[k] = "poisoned"
	}
	schema["poisoned"] = true

	if got := toolRegCacheDescriptions(t)[name]; got != wantDesc {
		t.Errorf("description map: next call sees %q after a caller mutated its copy; want %q", got, wantDesc)
	}
	if _, ok := toolRegCacheDescriptions(t)["fishhawk_start_run"]; !ok {
		t.Error("description map: a caller's delete removed fishhawk_start_run from the next call")
	}
	if got := toolRegCacheTools(t)[0]; got.Name == "poisoned" || got.Description == "poisoned" {
		t.Errorf("tool slice: next call sees the mutated tool %q", got.Name)
	}
	again := toolRegCacheTool(t, name)
	if again.Description != wantDesc {
		t.Errorf("tool: next call sees description %q; want %q", again.Description, wantDesc)
	}
	againSchema := again.InputSchema.(map[string]any)
	if _, poisoned := againSchema["poisoned"]; poisoned {
		t.Error("input schema: next call sees a key a caller added to its copy")
	}
	for k, v := range againSchema["properties"].(map[string]any) {
		if v == "poisoned" {
			t.Errorf("input schema: property %q is poisoned on the next call", k)
		}
	}
}

// TestToolRegistryCache_FailedBuildFailsEveryCaller pins the fail-closed arm: a
// snapshot whose build failed returns that error, wrapped, and no tools. It
// never decodes the missing bytes into an empty listing.
func TestToolRegistryCache_FailedBuildFailsEveryCaller(t *testing.T) {
	t.Parallel()
	sentinel := errors.New("toolRegCache sentinel build failure")
	snap := toolRegCacheSnapshot{raw: []byte("[]"), err: sentinel}
	for i := 0; i < 2; i++ {
		tools, err := snap.tools()
		if !errors.Is(err, sentinel) {
			t.Fatalf("call %d: err = %v, want the recorded build error", i, err)
		}
		if tools != nil {
			t.Fatalf("call %d: tools = %v, want nil on a failed build", i, tools)
		}
	}
}
