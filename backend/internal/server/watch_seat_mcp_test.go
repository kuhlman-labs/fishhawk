package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/kuhlman-labs/fishhawk/backend/internal/watchseat"
)

// Watch seat /mcp tests (ADR-151 D1, E116.2 / #5711), over both transports.

// watchWithheldTools are verb tools a watch seat must never call.
var watchWithheldTools = []string{
	"fishhawk_approve_plan", "fishhawk_reject_plan", "fishhawk_merge_run", "fishhawk_waive_concern",
	"fishhawk_decide_scope_amendment", "fishhawk_start_run", "fishhawk_cancel_run", "fishhawk_retry_stage",
	"fishhawk_reap_stage", "fishhawk_dispatch_stage", "fishhawk_file_issue",
	// Authenticated-only and absent from the watch tool table: the
	// counterfactual vehicle for the gate (without it the registry builds).
	"fishhawk_get_campaign_status",
}

// HTTP /mcp: each withheld tool is refused 403 watch_tool_forbidden with ONE
// watch_action_refused row naming the tool, before the tool registry is built.
func TestWatchSeat_MCPHTTPGate(t *testing.T) {
	f := newWatchFixture(t)
	bearer, seat := f.attach("", watchseat.GrantAllStop)
	for _, tool := range watchWithheldTools {
		before := len(f.refusals())
		status, body := mcpGateResult(t, f.s, newMCPToolCall(tool, bearer))
		if status != http.StatusForbidden || !strings.Contains(body, "watch_tool_forbidden") {
			t.Fatalf("%s: status %d, want 403 watch_tool_forbidden:\n%s", tool, status, body)
		}
		rows := f.refusals()
		if len(rows) != before+1 || rows[before]["tool"] != tool || rows[before]["code"] != "watch_tool_forbidden" || rows[before]["seat_id"] != seat.ID {
			t.Fatalf("%s: rows = %v", tool, rows[before:])
		}
	}
	if n := f.mcp.calls.Load(); n != 0 {
		t.Fatalf("the tool registry was built %d time(s) for a refused watch call", n)
	}
	// Grant-tagged pending tools: not held, then held but pending.
	status, body := mcpGateResult(t, f.s, newMCPToolCall("fishhawk_hold_dispatch", bearer))
	if status != http.StatusForbidden || !strings.Contains(body, "watch_grant_not_held") {
		t.Fatalf("hold_dispatch without the grant: %d %s", status, body)
	}
	g := newWatchFixture(t)
	hold, _ := g.attach("", watchseat.GrantHoldDispatch)
	status, body = mcpGateResult(t, g.s, newMCPToolCall("fishhawk_hold_dispatch", hold))
	if status != http.StatusForbidden || !strings.Contains(body, "watch_verb_unavailable") || len(g.refusals()) != 1 {
		t.Fatalf("hold_dispatch with the grant: %d %s rows %d", status, body, len(g.refusals()))
	}
	if g.mcp.calls.Load() != 0 || f.mcp.calls.Load() != 0 {
		t.Fatal("a refused grant tool built the registry")
	}
	// Positive control: fishhawk_list_audit passes the gate.
	before := len(f.refusals())
	status, body = mcpGateResult(t, f.s, newMCPToolCall("fishhawk_list_audit", bearer))
	if status == http.StatusForbidden || status == http.StatusUnauthorized || f.mcp.calls.Load() == 0 || len(f.refusals()) != before {
		t.Fatalf("fishhawk_list_audit: status %d, registry builds %d; the watch bearer must pass the gate:\n%s", status, f.mcp.calls.Load(), body)
	}
}

// stdio: mcpserver.NewServer on the SDK in-memory transport dials the REAL
// s.Handler() on an httptest listener with the watch bearer. Fixture
// preconditions: a live untenanted seat (grant all_stop) on watchTestRepo
// under the sitting captain, and one running run of that repository. The
// stdio server has no per-tool gate of its own, so each withheld tool reaches
// its REST route and the REST fence refuses it watch_route_forbidden, writing
// one watch_action_refused row. fishhawk_list_audit is the positive control.
func TestWatchSeat_MCPStdioRefusedByRESTFence(t *testing.T) {
	f := newWatchFixture(t)
	bearer, _ := f.attach("", watchseat.GrantAllStop)
	runID := f.seedRun(watchTestRepo, "")
	ts := httptest.NewServer(f.s.Handler())
	t.Cleanup(ts.Close)
	cs := stdioSession(t, ts.URL, bearer)
	ctx := context.Background()
	for _, ct := range []struct {
		tool string
		args map[string]any
	}{
		{"fishhawk_cancel_run", map[string]any{"run_id": runID.String()}},
		{"fishhawk_list_runs", map[string]any{}},
	} {
		before := len(f.refusals())
		res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: ct.tool, Arguments: ct.args})
		if err == nil && !res.IsError {
			t.Fatalf("%s SUCCEEDED for a watch bearer", ct.tool)
		}
		if text := toolFailureText(res, err); !strings.Contains(text, "watch_route_forbidden") {
			t.Fatalf("%s failure = %q, want watch_route_forbidden", ct.tool, text)
		}
		rows := f.refusals()
		if len(rows) <= before || rows[len(rows)-1]["code"] != "watch_route_forbidden" {
			t.Fatalf("%s: no watch_route_forbidden row (%v)", ct.tool, rows[before:])
		}
	}
	if f.runs.runs[runID].State != "running" {
		t.Fatalf("run state = %s; the cancel reached its handler", f.runs.runs[runID].State)
	}
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "fishhawk_list_audit", Arguments: map[string]any{"run_id": runID.String()}})
	if err != nil || res.IsError {
		t.Fatalf("fishhawk_list_audit failed for the watch bearer: %q", toolFailureText(res, err))
	}
}
