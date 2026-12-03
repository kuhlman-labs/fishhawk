package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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
	// Grant-tagged tools: not held, then held but still pending (the
	// promotion verbs; fishhawk_hold_dispatch is live since E116.5 / #5714).
	status, body := mcpGateResult(t, f.s, newMCPToolCall("fishhawk_hold_dispatch", bearer))
	if status != http.StatusForbidden || !strings.Contains(body, "watch_grant_not_held") {
		t.Fatalf("hold_dispatch without the grant: %d %s", status, body)
	}
	g := newWatchFixture(t)
	promote, _ := g.attach("", watchseat.GrantPromotion)
	status, body = mcpGateResult(t, g.s, newMCPToolCall("fishhawk_promote_queued_stage", promote))
	if status != http.StatusForbidden || !strings.Contains(body, "watch_verb_unavailable") || len(g.refusals()) != 1 {
		t.Fatalf("promote_queued_stage with the grant: %d %s rows %d", status, body, len(g.refusals()))
	}
	if g.mcp.calls.Load() != 0 || f.mcp.calls.Load() != 0 {
		t.Fatal("a refused grant tool built the registry")
	}
	// fishhawk_hold_dispatch with the grant passes the gate (it is live).
	h := newWatchFixture(t)
	hold, _ := h.attach("", watchseat.GrantHoldDispatch)
	status, body = mcpGateResult(t, h.s, newMCPToolCall("fishhawk_hold_dispatch", hold))
	if status == http.StatusForbidden || status == http.StatusUnauthorized || h.mcp.calls.Load() == 0 || len(h.refusals()) != 0 {
		t.Fatalf("hold_dispatch with the grant: status %d, registry builds %d, rows %d; want it past the gate:\n%s", status, h.mcp.calls.Load(), len(h.refusals()), body)
	}
	// Positive control: fishhawk_list_audit passes the gate.
	before := len(f.refusals())
	status, body = mcpGateResult(t, f.s, newMCPToolCall("fishhawk_list_audit", bearer))
	if status == http.StatusForbidden || status == http.StatusUnauthorized || f.mcp.calls.Load() == 0 || len(f.refusals()) != before {
		t.Fatalf("fishhawk_list_audit: status %d, registry builds %d; the watch bearer must pass the gate:\n%s", status, f.mcp.calls.Load(), body)
	}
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
// route. Every other withheld tool reaches its verb route and is refused there
// by the REST fence.
var watchStdioLocalRefusals = map[string]string{
	// It prepares a LOCAL runner spawn before it dials its verb routes. This
	// fixture's run has no resolvable default branch and passes no base_branch,
	// so it fails in the stdio process with base_branch_unresolved after its
	// fenced reads (one row per refused read). With a resolvable base branch it
	// dials the run_auto_driven record and the host-dispatch marker, each
	// refused by the REST fence, and the refused marker stops the spawn:
	// TestWatchSeat_MCPStdioDispatchStageMarkerRefused.
	"fishhawk_dispatch_stage": "base_branch_unresolved on this fixture; refused locally after its fenced reads",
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
			"stage_id": impl.ID.String(), "runner_binary": "/nonexistent/fishhawk-runner"},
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
		_, local := watchStdioLocalRefusals[tool]
		if text := toolFailureText(res, err); !local && !strings.Contains(text, "watch_route_forbidden") {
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
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "fishhawk_list_audit", Arguments: map[string]any{"run_id": a}})
	if err != nil || res.IsError {
		t.Fatalf("fishhawk_list_audit failed for the watch bearer: %q", toolFailureText(res, err))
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
	mu.Lock()
	dialed := 0
	for _, h := range hits {
		if h.method == http.MethodPost && h.path == marker {
			dialed++
		}
	}
	mu.Unlock()
	if dialed != 1 {
		t.Fatalf("the host-dispatch marker POST %s was dialed %d time(s), want 1", marker, dialed)
	}
	markerRows := 0
	for _, row := range f.refusals()[before:] {
		if row["method"] == http.MethodPost && row["path"] == marker {
			markerRows++
			if row["code"] != "watch_route_forbidden" {
				t.Fatalf("the marker's watch_action_refused row = %v, want code watch_route_forbidden", row)
			}
		}
	}
	if markerRows != 1 {
		t.Fatalf("%d watch_action_refused rows name POST %s, want exactly 1", markerRows, marker)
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
