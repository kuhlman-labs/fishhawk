package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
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
	// Grant-tagged tools without the grant: watch_grant_not_held, one row,
	// before the registry is built.
	for _, tool := range []string{"fishhawk_hold_dispatch", "fishhawk_promote_queued_stage", "fishhawk_promote_merge_queue_entry"} {
		before := len(f.refusals())
		status, body := mcpGateResult(t, f.s, newMCPToolCall(tool, bearer))
		if status != http.StatusForbidden || !strings.Contains(body, "watch_grant_not_held") || len(f.refusals()) != before+1 {
			t.Fatalf("%s without the grant: %d %s rows %d", tool, status, body, len(f.refusals())-before)
		}
	}
	if f.mcp.calls.Load() != 0 {
		t.Fatal("a refused grant tool built the registry")
	}
	// The promotion tools with the grant pass the gate (live since #6019).
	for _, tool := range []string{"fishhawk_promote_queued_stage", "fishhawk_promote_merge_queue_entry"} {
		p := newWatchFixture(t)
		promote, _ := p.attach("", watchseat.GrantPromotion)
		status, body := mcpGateResult(t, p.s, newMCPToolCall(tool, promote))
		if status == http.StatusForbidden || status == http.StatusUnauthorized || p.mcp.calls.Load() == 0 || len(p.refusals()) != 0 {
			t.Fatalf("%s with the grant: status %d, registry builds %d, rows %d; want it past the gate:\n%s", tool, status, p.mcp.calls.Load(), len(p.refusals()), body)
		}
	}
	// fishhawk_hold_dispatch with the grant passes the gate (it is live).
	h := newWatchFixture(t)
	hold, _ := h.attach("", watchseat.GrantHoldDispatch)
	status, body := mcpGateResult(t, h.s, newMCPToolCall("fishhawk_hold_dispatch", hold))
	if status == http.StatusForbidden || status == http.StatusUnauthorized || h.mcp.calls.Load() == 0 || len(h.refusals()) != 0 {
		t.Fatalf("hold_dispatch with the grant: status %d, registry builds %d, rows %d; want it past the gate:\n%s", status, h.mcp.calls.Load(), len(h.refusals()), body)
	}
	// Positive control: fishhawk_list_audit passes the gate.
	before := len(f.refusals())
	status, body = mcpGateResult(t, f.s, newMCPToolCall("fishhawk_list_audit", bearer))
	if status == http.StatusForbidden || status == http.StatusUnauthorized || f.mcp.calls.Load() == 0 || len(f.refusals()) != before {
		t.Fatalf("fishhawk_list_audit: status %d, registry builds %d; the watch bearer must pass the gate:\n%s", status, f.mcp.calls.Load(), body)
	}
	// Positive controls for the tools #5845 made live: each passes the gate
	// and builds the registry, with no refusal row. The arguments make each
	// tool fail LOCALLY (a malformed repo, a missing message, a non-positive
	// sequence), so this gate pin dials no REST route; the end-to-end reads
	// are TestWatchSeat_ReadsOverMCPHTTP's.
	for _, c := range []struct{ tool, args string }{
		{"fishhawk_get_watch_status", `{}`},
		{"fishhawk_await_watch_events", `{}`},
		{"fishhawk_send_crew_message", `{}`},
		{"fishhawk_read_crew_messages", `{"sequence":-1}`},
	} {
		before, builds := len(f.refusals()), f.mcp.calls.Load()
		status, body = mcpGateResult(t, f.s, wmcpToolCall(c.tool, bearer, c.args))
		if status == http.StatusForbidden || status == http.StatusUnauthorized || f.mcp.calls.Load() <= builds || len(f.refusals()) != before {
			t.Fatalf("%s: status %d, registry builds %d→%d (want more), refusal rows %d→%d; the watch bearer must pass the gate:\n%s",
				c.tool, status, builds, f.mcp.calls.Load(), before, len(f.refusals()), body)
		}
	}

	t.Run("all_stop_without_grant", func(t *testing.T) {
		g := newWatchFixture(t)
		tok, _ := g.attach("")
		status, body := mcpGateResult(t, g.s, wmcpToolCall("fishhawk_all_stop", tok, `{"action":"status","repo":"`+watchTestRepo+`"}`))
		rows := g.refusals()
		if status != 403 || !strings.Contains(body, "watch_grant_not_held") || g.mcp.calls.Load() != 0 ||
			len(rows) != 1 || rows[0]["grant"] != "all_stop" || rows[0]["tool"] != "fishhawk_all_stop" || rows[0]["code"] != "watch_grant_not_held" {
			t.Fatalf("missing grant: %d %s rows=%v", status, body, rows)
		}
	})
	t.Run("all_stop_authorized_listing", func(t *testing.T) {
		pg := newWatchAllStopE2E(t)
		mf := pg.mcpHTTP()
		seat, _ := pg.mint(watchAllStopE2ERepo, nil)
		// Follow the actual tools/list cursor with the same eligible caller
		// that subsequently uses the listed tool through its REST dial-back.
		seen := map[string]bool{}
		listed := 0
		for cursor := ""; ; {
			if seen[cursor] {
				t.Fatalf("repeated tools/list cursor %q", cursor)
			}
			seen[cursor] = true
			params := map[string]any{"_meta": newProtocolMeta()}
			if cursor != "" {
				params["cursor"] = cursor
			}
			body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list", "params": params})
			code, raw := mf.postMCP(t, seat.Token, "", string(body))
			for _, line := range strings.Split(raw, "\n") {
				if data, ok := strings.CutPrefix(line, "data:"); ok {
					raw = strings.TrimSpace(data)
					break
				}
			}
			var env struct {
				Result *mcp.ListToolsResult `json:"result"`
			}
			if code != 200 || json.Unmarshal([]byte(raw), &env) != nil || env.Result == nil {
				t.Fatalf("tools/list: %d %.500s", code, raw)
			}
			for _, tool := range env.Result.Tools {
				if tool.Name != "fishhawk_all_stop" {
					continue
				}
				listed++
				for _, phrase := range []string{"all_stop", "watch_repository_mismatch", "FISHHAWKD_WATCH_ALL_STOP_MAX_EXPIRY", "default 24h", "generation", "engagement", "expiry", "still blocks admission", "watch_all_stop_release_charter_lease", "charter_lease_unverifiable"} {
					if !strings.Contains(tool.Description, phrase) {
						t.Errorf("listed fishhawk_all_stop missing %q", phrase)
					}
				}
			}
			cursor = env.Result.NextCursor
			if cursor == "" {
				break
			}
		}
		if listed != 1 {
			t.Fatalf("fishhawk_all_stop listed %d times, want once", listed)
		}
		failed, raw, detail := wpgToolResult(t, mf, seat.Token, callToolBody(1, "fishhawk_all_stop", map[string]any{"action": "status", "repo": watchAllStopE2ERepo}))
		var got struct {
			Action, Repo string
			Frozen       *bool
		}
		if failed || json.Unmarshal(raw, &got) != nil || got.Action != "status" || got.Repo != watchAllStopE2ERepo || got.Frozen == nil || *got.Frozen {
			t.Fatalf("listed tool unavailable: %s %s", raw, detail)
		}
		before := pg.lastSequence()
		failed, _, detail = wpgToolResult(t, mf, seat.Token, callToolBody(2, "fishhawk_all_stop", map[string]any{"action": "status", "repo": "acme/another"}))
		if !failed || !strings.Contains(detail, "watch_repository_mismatch") || !strings.Contains(detail, "use the exact repository bound to this watch seat") {
			t.Fatalf("wrong repository: %s", detail)
		}
		pg.assertRefusal(before, "watch_repository_mismatch")
	})
}

// With no real pending tools, present one under a held grant to exercise
// the pending refusal before the registry can be built.
func TestWatchSeat_MCPPendingToolGate(t *testing.T) {
	var realPending []string
	for _, tool := range watchseat.Tools() {
		if tool.Status != watchseat.StatusLive {
			realPending = append(realPending, tool.Name+"/"+tool.Grant)
		}
	}
	if len(realPending) != 0 {
		t.Fatalf("real pending watch tools = %v, want none", realPending)
	}
	const probe = "fishhawk_watch_pending_probe"
	restore, err := watchseat.PresentPendingToolForTest(probe, watchseat.GrantAllStop)
	if err != nil {
		t.Fatalf("present pending tool: %v", err)
	}
	t.Cleanup(restore)
	var visited []string
	for _, tool := range watchseat.Tools() {
		if tool.Status == watchseat.StatusLive {
			continue
		}
		visited = append(visited, tool.Name)
		f := newWatchFixture(t)
		bearer, seat := f.attach("", tool.Grant)
		status, body := mcpGateResult(t, f.s, newMCPToolCall(tool.Name, bearer))
		if status != http.StatusForbidden || !strings.Contains(body, "watch_verb_unavailable") {
			t.Fatalf("%s (pending, grant %s held): %d %s; want 403 watch_verb_unavailable", tool.Name, tool.Grant, status, body)
		}
		rows := f.refusals()
		if len(rows) != 1 || rows[0]["code"] != "watch_verb_unavailable" || rows[0]["tool"] != tool.Name ||
			rows[0]["grant"] != tool.Grant || rows[0]["seat_id"] != seat.ID {
			t.Fatalf("%s: rows = %v, want one watch_verb_unavailable row naming the tool and grant", tool.Name, rows)
		}
		if n := f.mcp.calls.Load(); n != 0 {
			t.Fatalf("%s: a pending tool built the registry %d time(s)", tool.Name, n)
		}
	}
	if want := []string{probe}; !slices.Equal(visited, want) {
		t.Fatalf("the loop visited %v, want every real pending tool and the presented probe %v", visited, want)
	}
}

// wmcpToolCall is newMCPToolCall with explicit JSON arguments.
func wmcpToolCall(tool, bearer, args string) *http.Request {
	req := newMCPPost(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"` + tool +
		`","arguments":` + args + `,"_meta":` + mcpProtocolMetaJSON + `}}`)
	req.Header.Set("Authorization", "Bearer "+bearer)
	req.Header.Set("Mcp-Protocol-Version", "2026-07-28")
	req.Header.Set("Mcp-Method", "tools/call")
	req.Header.Set("Mcp-Name", tool)
	return req
}

// watchStagedRunRepo answers each run's seeded stages, so the stdio tools
// that resolve a stage first reach their verb route.
type watchStagedRunRepo struct{ *fakeRepo }

func (r watchStagedRunRepo) ListStagesForRun(_ context.Context, id uuid.UUID) ([]*run.Stage, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.stagesByRun[id], nil
}

// watchStdioLocalRefusals are the withheld tools that, on THIS test's
// fixture, the stdio server refuses LOCALLY before it dials the tool's verb
// route, each mapped to the substring its local tool error must carry. Every
// other withheld tool reaches its verb route and is refused there by the REST
// fence.
var watchStdioLocalRefusals = map[string]string{
	// It prepares a LOCAL runner spawn before it dials its verb routes. This
	// fixture's run has no resolvable default branch and passes github_repo but
	// no base_branch, so a local spawn precondition refuses it in the stdio
	// process with base_branch_unresolved after its fenced reads (one row per
	// refused read). With a resolvable base branch it dials the run_auto_driven record
	// and the host-dispatch marker, each refused by the REST fence, and the
	// refused marker stops the spawn:
	// TestWatchSeat_MCPStdioDispatchStageMarkerRefused.
	"fishhawk_dispatch_stage": "base_branch_unresolved",
}

// stdio: mcpserver.NewServer on the SDK in-memory transport dials the REAL
// s.Handler() on an httptest listener with the watch bearer. Fixture
// preconditions: a live untenanted seat (grant all_stop) on watchTestRepo
// under the sitting captain; run A of that repository with a pull request
// URL, a plan stage awaiting approval and a pending implement stage; run B of
// that repository with a running review stage (the reap target). The stdio
// server has no per-tool gate of its own. For EVERY withheld tool the test
// records each request the stdio server dials: every request off the watch
// allow-list is refused watch_route_forbidden with exactly ONE
// watch_action_refused row naming its method and path, and at least one such
// request is dialed. A tool not in watchStdioLocalRefusals must surface the
// watch_route_forbidden refusal as its tool error. No verb reaches a handler.
// fishhawk_list_audit is the positive control.
func TestWatchSeat_MCPStdioRefusedByRESTFence(t *testing.T) {
	f := newWatchFixture(t)
	// The watch reads' sources, so the #5845 positive controls answer 200.
	f.build(Config{CampaignRepo: newFakeCampaignRepo(), AuditFeed: newWevFeed()})
	bearer, _ := f.attach("", watchseat.GrantAllStop)
	runA, runB := f.seedRun(watchTestRepo, ""), f.seedRun(watchTestRepo, "")
	pr := "https://github.com/" + watchTestRepo + "/pull/1"
	plan := &run.Stage{ID: uuid.New(), RunID: runA, Sequence: 0, Type: run.StageTypePlan, State: run.StageStateAwaitingApproval}
	impl := &run.Stage{ID: uuid.New(), RunID: runA, Sequence: 1, Type: run.StageTypeImplement, State: run.StageStatePending}
	review := &run.Stage{ID: uuid.New(), RunID: runB, Sequence: 0, Type: run.StageTypeReview, State: run.StageStateRunning}
	f.runs.mu.Lock()
	f.runs.runs[runA].PullRequestURL = &pr
	f.runs.stagesByRun = map[uuid.UUID][]*run.Stage{runA: {plan, impl}, runB: {review}}
	f.runs.mu.Unlock()
	f.s.cfg.RunRepo = watchStagedRunRepo{f.runs}

	type hit struct{ method, path string }
	var (
		mu   sync.Mutex
		hits []hit
	)
	h := f.s.Handler()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits = append(hits, hit{r.Method, r.URL.EscapedPath()})
		mu.Unlock()
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(ts.Close)
	cs := stdioSession(t, ts.URL, bearer)
	ctx := context.Background()
	a := runA.String()
	args := map[string]map[string]any{
		"fishhawk_approve_plan":           {"run_id": a},
		"fishhawk_reject_plan":            {"run_id": a, "reason": "no"},
		"fishhawk_merge_run":              {"run_id": a, "verdict": "merge"},
		"fishhawk_waive_concern":          {"concern_id": uuid.NewString(), "reason": "no"},
		"fishhawk_decide_scope_amendment": {"run_id": a, "amendment_id": uuid.NewString(), "decision": "approve"},
		"fishhawk_start_run": {"repo": watchTestRepo, "workflow_id": "feature_change", "runner_kind": "local",
			"workflow_sha": "0123456789abcdef0123456789abcdef01234567"},
		"fishhawk_cancel_run":  {"run_id": a},
		"fishhawk_retry_stage": {"stage_id": impl.ID.String()},
		"fishhawk_reap_stage":  {"run_id": runB.String(), "stage_id": review.ID.String(), "reason": "no"},
		"fishhawk_dispatch_stage": {"run_id": a, "workflow": "feature_change", "stage": "implement",
			"stage_id": impl.ID.String(), "runner_binary": "/nonexistent/fishhawk-runner",
			// Explicit, so the refusal never depends on the host checkout's
			// origin remote (a non-github.com origin fails repo auto-detect
			// before the base-branch precondition is reached).
			"github_repo": watchTestRepo},
		"fishhawk_file_issue":          {"type": "bug", "summary": "no", "repo": watchTestRepo},
		"fishhawk_get_campaign_status": {"campaign_id": uuid.NewString()},
	}
	for _, tool := range watchWithheldTools {
		in, ok := args[tool]
		if !ok {
			t.Fatalf("withheld tool %s has no stdio arguments; add it to this table", tool)
		}
		mu.Lock()
		hits = nil
		mu.Unlock()
		before := len(f.refusals())
		res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: in})
		if err == nil && !res.IsError {
			t.Fatalf("%s SUCCEEDED for a watch bearer", tool)
		}
		mu.Lock()
		var refused []string
		for _, h := range hits {
			if _, ok := watchseat.MatchRoute(h.method, h.path); !ok {
				refused = append(refused, h.method+" "+h.path)
			}
		}
		mu.Unlock()
		if len(refused) == 0 {
			t.Fatalf("%s dialed no route off the watch allow-list; its fixture no longer reaches a withheld route", tool)
		}
		rows := f.refusals()[before:]
		if len(rows) != len(refused) {
			t.Fatalf("%s: %d watch_action_refused rows for %d refused requests %v, want exactly one per request", tool, len(rows), len(refused), refused)
		}
		for i, row := range rows {
			if row["code"] != "watch_route_forbidden" || row["method"].(string)+" "+row["path"].(string) != refused[i] {
				t.Fatalf("%s: row %d = %v, want watch_route_forbidden for %s", tool, i, row, refused[i])
			}
		}
		text := toolFailureText(res, err)
		if want, local := watchStdioLocalRefusals[tool]; local {
			if !strings.Contains(text, want) {
				t.Fatalf("%s failure = %q, want the local refusal %s", tool, text, want)
			}
		} else if !strings.Contains(text, "watch_route_forbidden") {
			t.Fatalf("%s failure = %q, want watch_route_forbidden", tool, text)
		}
	}
	f.runs.mu.Lock()
	if f.runs.runs[runA].State != run.StateRunning || f.runs.runs[runB].State != run.StateRunning ||
		plan.State != run.StageStateAwaitingApproval || impl.State != run.StageStatePending || review.State != run.StageStateRunning {
		t.Errorf("a withheld verb reached its handler: runs %s/%s, stages %s/%s/%s",
			f.runs.runs[runA].State, f.runs.runs[runB].State, plan.State, impl.State, review.State)
	}
	f.runs.mu.Unlock()
	// Positive controls: the run audit read, and the watch's own D3 reads of
	// its own repository (#5845), each through the REST fence with no refusal
	// row.
	for _, c := range []struct {
		tool string
		args map[string]any
	}{
		{"fishhawk_list_audit", map[string]any{"run_id": a}},
		{"fishhawk_get_watch_status", map[string]any{"repo": watchTestRepo}},
		{"fishhawk_await_watch_events", map[string]any{"repo": watchTestRepo}},
	} {
		before := len(f.refusals())
		res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: c.tool, Arguments: c.args})
		if err != nil || res.IsError {
			t.Fatalf("%s failed for the watch bearer: %q", c.tool, toolFailureText(res, err))
		}
		if n := len(f.refusals()); n != before {
			t.Fatalf("%s wrote %d refusal row(s): %v", c.tool, n-before, f.refusals()[before:])
		}
	}
}

// watchDispatchSentinelRunner writes an executable stand-in for
// fishhawk-runner that creates sentinel when it runs, so a test can tell
// whether the stdio dispatch spawned a runner.
func watchDispatchSentinelRunner(t *testing.T) (binary, sentinel string) {
	t.Helper()
	dir := t.TempDir()
	sentinel = filepath.Join(dir, "spawned")
	binary = filepath.Join(dir, "fishhawk-runner")
	if err := os.WriteFile(binary, []byte("#!/bin/sh\ntouch '"+sentinel+"'\n"), 0o755); err != nil {
		t.Fatalf("write sentinel runner: %v", err)
	}
	return binary, sentinel
}

// stdio fishhawk_dispatch_stage on a host where every local precondition
// resolves (a runner binary, the repository, an explicit base_branch and a
// working directory): the verb dials the host-dispatch marker, the REST fence
// refuses it 403 watch_route_forbidden with exactly ONE watch_action_refused
// row naming it, the stage stays pending and no runner is spawned. This pins
// the fact the mcpserver README's withheld-verbs row, docs/OPERATING_MODEL.md
// § 1 and crew.md § "Watch seat" (Refusal record) state for this verb.
func TestWatchSeat_MCPStdioDispatchStageMarkerRefused(t *testing.T) {
	f := newWatchFixture(t)
	bearer, _ := f.attach("", watchseat.GrantAllStop)
	runA := f.seedRun(watchTestRepo, "")
	plan := &run.Stage{ID: uuid.New(), RunID: runA, Sequence: 0, Type: run.StageTypePlan, State: run.StageStateSucceeded}
	impl := &run.Stage{ID: uuid.New(), RunID: runA, Sequence: 1, Type: run.StageTypeImplement, State: run.StageStatePending}
	f.runs.mu.Lock()
	f.runs.stagesByRun = map[uuid.UUID][]*run.Stage{runA: {plan, impl}}
	f.runs.mu.Unlock()
	f.s.cfg.RunRepo = watchStagedRunRepo{f.runs}

	type hit struct{ method, path string }
	var (
		mu   sync.Mutex
		hits []hit
	)
	h := f.s.Handler()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits = append(hits, hit{r.Method, r.URL.EscapedPath()})
		mu.Unlock()
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(ts.Close)
	cs := stdioSession(t, ts.URL, bearer)

	binary, sentinel := watchDispatchSentinelRunner(t)
	marker := "/v0/runs/" + runA.String() + "/stages/" + impl.ID.String() + "/host-dispatch"
	before := len(f.refusals())
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "fishhawk_dispatch_stage", Arguments: map[string]any{
		"run_id": runA.String(), "workflow": "feature_change", "stage": "implement", "stage_id": impl.ID.String(),
		"runner_binary": binary, "github_repo": watchTestRepo, "base_branch": "main", "working_dir": t.TempDir(),
	}})
	if err == nil && !res.IsError {
		t.Fatal("fishhawk_dispatch_stage SUCCEEDED for a watch bearer")
	}
	if text := toolFailureText(res, err); !strings.Contains(text, "watch_route_forbidden") || !strings.Contains(text, "host-dispatch") {
		t.Fatalf("fishhawk_dispatch_stage failure = %q, want the host-dispatch marker refused watch_route_forbidden", text)
	}
	// Both verb routes it dials, the auto-drive attribution record first and
	// then the marker, are dialed exactly once and each refused
	// watch_route_forbidden with exactly one row naming it.
	acts := "/v0/runs/" + runA.String() + "/auto-drive/acts"
	for _, path := range []string{acts, marker} {
		mu.Lock()
		dialed := 0
		for _, h := range hits {
			if h.method == http.MethodPost && h.path == path {
				dialed++
			}
		}
		mu.Unlock()
		if dialed != 1 {
			t.Fatalf("POST %s was dialed %d time(s), want 1", path, dialed)
		}
		rows := 0
		for _, row := range f.refusals()[before:] {
			if row["method"] == http.MethodPost && row["path"] == path {
				rows++
				if row["code"] != "watch_route_forbidden" {
					t.Fatalf("the watch_action_refused row for POST %s = %v, want code watch_route_forbidden", path, row)
				}
			}
		}
		if rows != 1 {
			t.Fatalf("%d watch_action_refused rows name POST %s, want exactly 1", rows, path)
		}
	}
	f.runs.mu.Lock()
	state := impl.State
	f.runs.mu.Unlock()
	if state != run.StageStatePending {
		t.Fatalf("implement stage state = %s, want pending: the refused marker must leave it parked", state)
	}
	// The spawn is detached, so give a runner that did start time to land.
	time.Sleep(300 * time.Millisecond)
	if _, statErr := os.Stat(sentinel); statErr == nil {
		t.Fatal("a runner was spawned although the host-dispatch marker was refused")
	}
}

// stdio fishhawk_dispatch_stage with stage: acceptance on a host where every
// local precondition resolves (a runner binary, the repository, an explicit
// base_branch and a working directory) is refused earlier than an implement
// dispatch: at the acceptance-admission request (POST
// /v0/stages/{stage_id}/acceptance-admission, maybeShortCircuitAcceptance),
// which the REST fence refuses 403 watch_route_forbidden with exactly ONE
// watch_action_refused row, and whose 4xx halts the dispatch. Neither the
// auto-drive attribution record nor the host-dispatch marker is dialed, the
// stage stays pending and no runner is spawned. Observed order: the run and
// stage reads (live routes), then the runner-self-host advisory's plan read
// (GET /v0/stages/{plan_stage_id}/artifacts, off the allow-list, refused
// watch_route_forbidden with one row; the advisory fails open, so it does not
// halt), then the admission. Those two are the only refused requests. This pins the fact the
// mcpserver README's withheld-verbs row and crew.md § "Watch seat" (Refusal
// record) state for an acceptance dispatch (#5719 review carry-over).
func TestWatchSeat_MCPStdioAcceptanceDispatchRefusedAtAdmission(t *testing.T) {
	f := newWatchFixture(t)
	bearer, _ := f.attach("", watchseat.GrantAllStop)
	runA := f.seedRun(watchTestRepo, "")
	pr := "https://github.com/" + watchTestRepo + "/pull/1"
	plan := &run.Stage{ID: uuid.New(), RunID: runA, Sequence: 0, Type: run.StageTypePlan, State: run.StageStateSucceeded}
	impl := &run.Stage{ID: uuid.New(), RunID: runA, Sequence: 1, Type: run.StageTypeImplement, State: run.StageStateSucceeded}
	review := &run.Stage{ID: uuid.New(), RunID: runA, Sequence: 2, Type: run.StageTypeReview, State: run.StageStateSucceeded}
	accept := &run.Stage{ID: uuid.New(), RunID: runA, Sequence: 3, Type: run.StageTypeAcceptance, State: run.StageStatePending}
	f.runs.mu.Lock()
	f.runs.runs[runA].PullRequestURL = &pr
	f.runs.stagesByRun = map[uuid.UUID][]*run.Stage{runA: {plan, impl, review, accept}}
	f.runs.mu.Unlock()
	f.s.cfg.RunRepo = watchStagedRunRepo{f.runs}

	type hit struct{ method, path string }
	var (
		mu   sync.Mutex
		hits []hit
	)
	h := f.s.Handler()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits = append(hits, hit{r.Method, r.URL.EscapedPath()})
		mu.Unlock()
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(ts.Close)
	cs := stdioSession(t, ts.URL, bearer)

	binary, sentinel := watchDispatchSentinelRunner(t)
	admission := "/v0/stages/" + accept.ID.String() + "/acceptance-admission"
	acts := "/v0/runs/" + runA.String() + "/auto-drive/acts"
	marker := "/v0/runs/" + runA.String() + "/stages/" + accept.ID.String() + "/host-dispatch"
	before := len(f.refusals())
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "fishhawk_dispatch_stage", Arguments: map[string]any{
		"run_id": runA.String(), "workflow": "feature_change", "stage": "acceptance", "stage_id": accept.ID.String(),
		"runner_binary": binary, "github_repo": watchTestRepo, "base_branch": "main", "working_dir": t.TempDir(),
	}})
	if err == nil && !res.IsError {
		t.Fatal("fishhawk_dispatch_stage (acceptance) SUCCEEDED for a watch bearer")
	}
	if text := toolFailureText(res, err); !strings.Contains(text, "watch_route_forbidden") || !strings.Contains(text, "acceptance-admission") {
		t.Fatalf("fishhawk_dispatch_stage (acceptance) failure = %q, want the acceptance-admission request refused watch_route_forbidden", text)
	}
	mu.Lock()
	count := map[string]int{}
	for _, h := range hits {
		if h.method == http.MethodPost {
			count[h.path]++
		}
	}
	mu.Unlock()
	if count[admission] != 1 {
		t.Fatalf("POST %s was dialed %d time(s), want 1", admission, count[admission])
	}
	for _, path := range []string{acts, marker} {
		if count[path] != 0 {
			t.Fatalf("POST %s was dialed %d time(s) after the refused admission, want 0", path, count[path])
		}
	}
	// Exactly two refused requests, one row each, in order: the fail-open
	// advisory's plan read, then the halting admission.
	want := []string{"GET /v0/stages/" + plan.ID.String() + "/artifacts", "POST " + admission}
	rows := f.refusals()[before:]
	if len(rows) != len(want) {
		t.Fatalf("watch_action_refused rows = %v, want exactly one each for %v", rows, want)
	}
	for i, row := range rows {
		if row["code"] != "watch_route_forbidden" || row["method"].(string)+" "+row["path"].(string) != want[i] {
			t.Fatalf("row %d = %v, want watch_route_forbidden for %s", i, row, want[i])
		}
	}
	f.runs.mu.Lock()
	state := accept.State
	f.runs.mu.Unlock()
	if state != run.StageStatePending {
		t.Fatalf("acceptance stage state = %s, want pending: the refused admission must leave it parked", state)
	}
	// The spawn is detached, so give a runner that did start time to land.
	time.Sleep(300 * time.Millisecond)
	if _, statErr := os.Stat(sentinel); statErr == nil {
		t.Fatal("a runner was spawned although the acceptance-admission request was refused")
	}
}
