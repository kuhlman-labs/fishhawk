package mcpserver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The fishhawk_get_merge_queue tool (ADR-093 slice 1 D7, E87.4 / #4295) over a
// fake backend that serves the per-base read's RAW wire bytes, written as
// literals in the server's json-tag spelling (backend/internal/server/
// merge_queue_read.go) — never a re-encoding of the client mirror, so a tag
// drift between the two surfaces as an absent field here.

// mergeQueueWireBody is one base, main: A live (verifying) holds the line,
// B held at position 1 by the rebase path (no intent), C held at position 2
// by merge_run (intent). Median line turn 60s, so B's eta is 60 and C's 120;
// A's PR has moved past its anchor.
const mergeQueueWireBody = `{
  "repo": "x/y",
  "bases": [{
    "base_ref": "main",
    "entries": [
      {"run_id": "aaaaaaaa-0000-0000-0000-000000000001", "entry_id": "eeeeeeee-0000-0000-0000-000000000001", "state": "live", "phase": "verifying",
       "merge_intent": true, "merge_intent_at": "2026-10-21T06:00:00Z", "enqueued_at": "2026-10-21T05:59:00Z", "admitted_at": "2026-10-21T06:00:01Z",
       "anchored_head_sha": "a-anchor", "anchored_base_sha": "base-1"},
      {"run_id": "bbbbbbbb-0000-0000-0000-000000000002", "entry_id": "eeeeeeee-0000-0000-0000-000000000002", "state": "held", "position": 1,
       "merge_intent": false, "enqueued_at": "2026-10-21T06:01:00Z", "anchored_head_sha": "b-head", "eta_seconds": 60},
      {"run_id": "cccccccc-0000-0000-0000-000000000003", "entry_id": "eeeeeeee-0000-0000-0000-000000000003", "state": "held", "position": 2,
       "merge_intent": true, "merge_intent_at": "2026-10-21T06:02:00Z", "enqueued_at": "2026-10-21T06:02:00Z", "anchored_head_sha": "c-head", "eta_seconds": 120}
    ],
    "head_of_line": {"run_id": "aaaaaaaa-0000-0000-0000-000000000001", "entry_id": "eeeeeeee-0000-0000-0000-000000000001", "state": "live", "phase": "verifying",
      "anchored_head_sha": "a-anchor", "current_head_sha": "a-moved"},
    "eta_basis": {"samples": 3, "median_seconds": 60, "note": "eta_seconds = position x the median line-turn time"}
  }]
}`

// mergeQueueFake serves GET /v0/repos/{owner}/{name}/merge-queue with a fixed
// status + body and records each request's path and raw query.
type mergeQueueFake struct {
	mu      sync.Mutex
	status  int
	body    string
	paths   []string
	queries []string
}

func newMergeQueueFake(t *testing.T, fb *mergeQueueFake) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v0/repos/{owner}/{name}/merge-queue", func(w http.ResponseWriter, r *http.Request) {
		fb.mu.Lock()
		fb.paths = append(fb.paths, r.URL.EscapedPath())
		fb.queries = append(fb.queries, r.URL.RawQuery)
		status, body := fb.status, fb.body
		fb.mu.Unlock()
		if status == 0 {
			status = http.StatusOK
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func (fb *mergeQueueFake) requests() ([]string, []string) {
	fb.mu.Lock()
	defer fb.mu.Unlock()
	return append([]string(nil), fb.paths...), append([]string(nil), fb.queries...)
}

// callMergeQueueToolWire drives the REGISTERED fishhawk_get_merge_queue over a
// real MCP client session (so the SDK validates the structured output against
// the reflected schema) and returns it as GENERIC JSON.
func callMergeQueueToolWire(t *testing.T, srv *httptest.Server, args map[string]any) (*mcp.CallToolResult, map[string]any) {
	t.Helper()
	ctx := context.Background()
	server := mcp.NewServer(&mcp.Implementation{Name: "test-server", Version: "0"}, nil)
	registerGetMergeQueue(server, newMergeRunResolver(srv))
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0"}, nil)
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	serverSession, err := server.Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	t.Cleanup(func() { _ = serverSession.Close() })
	clientSession, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	t.Cleanup(func() { _ = clientSession.Close() })
	res, err := clientSession.CallTool(ctx, &mcp.CallToolParams{Name: "fishhawk_get_merge_queue", Arguments: args})
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	if res.IsError || res.StructuredContent == nil {
		return res, nil
	}
	raw, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatalf("marshal StructuredContent: %v", err)
	}
	var generic map[string]any
	if err := json.Unmarshal(raw, &generic); err != nil {
		t.Fatalf("decode tool output: %v; raw %s", err, raw)
	}
	return res, generic
}

// TestGetMergeQueue_HeadOfLineAndETA is the operator criterion
// merge-queue-read-head-of-line-and-eta on the MCP surface: the head of line
// carries both the anchored and the current head, held entries carry their
// position and eta_seconds (position x the 60s median), the live entry
// carries neither, merge_intent survives as true / false, and base_ref rides
// the query string. Every key is read as a literal off the tool's wire output.
func TestGetMergeQueue_HeadOfLineAndETA(t *testing.T) {
	fb := &mergeQueueFake{body: mergeQueueWireBody}
	srv := newMergeQueueFake(t, fb)
	_, out := callMergeQueueToolWire(t, srv, map[string]any{"repo": "x/y", "base_ref": "main"})
	if out == nil {
		t.Fatal("tool returned an error or no structured output")
	}
	paths, queries := fb.requests()
	if len(paths) != 1 || paths[0] != "/v0/repos/x/y/merge-queue" || queries[0] != "base_ref=main" {
		t.Fatalf("requests = %v ? %v, want one GET /v0/repos/x/y/merge-queue?base_ref=main", paths, queries)
	}
	if out["repo"] != "x/y" {
		t.Errorf("repo = %v, want x/y", out["repo"])
	}
	bases := wireArr(t, out, "bases", "output")
	if len(bases) != 1 {
		t.Fatalf("bases = %d, want 1", len(bases))
	}
	base := wireObj(t, bases[0], "bases[0]")
	if base["base_ref"] != "main" {
		t.Errorf("base_ref = %v, want main", base["base_ref"])
	}
	hol := wireObj(t, base["head_of_line"], "head_of_line")
	if hol["run_id"] != "aaaaaaaa-0000-0000-0000-000000000001" || hol["state"] != "live" || hol["phase"] != "verifying" ||
		hol["anchored_head_sha"] != "a-anchor" || hol["current_head_sha"] != "a-moved" {
		t.Errorf("head_of_line = %v, want A live/verifying anchored a-anchor, current a-moved", hol)
	}
	if _, present := hol["current_head_unavailable"]; present {
		t.Errorf("head_of_line carries current_head_unavailable on a successful read: %v", hol)
	}
	basis := wireObj(t, base["eta_basis"], "eta_basis")
	if basis["samples"] != float64(3) || basis["median_seconds"] != float64(60) || basis["note"] == "" {
		t.Errorf("eta_basis = %v, want samples 3, median 60, a note", basis)
	}
	entries := wireArr(t, base, "entries", "bases[0]")
	if len(entries) != 3 {
		t.Fatalf("entries = %d, want 3", len(entries))
	}
	want := []struct {
		state    string
		position any
		eta      any
		intent   bool
	}{
		{"live", nil, nil, true},
		{"held", float64(1), float64(60), false},
		{"held", float64(2), float64(120), true},
	}
	for i, w := range want {
		e := wireObj(t, entries[i], "entries[i]")
		if e["state"] != w.state || e["position"] != w.position || e["eta_seconds"] != w.eta {
			t.Errorf("entries[%d] = state %v position %v eta %v, want %s/%v/%v", i, e["state"], e["position"], e["eta_seconds"], w.state, w.position, w.eta)
		}
		intent, present := e["merge_intent"]
		if !present || intent != w.intent {
			t.Errorf("entries[%d].merge_intent = %v (present %v), want %v always on the wire", i, intent, present, w.intent)
		}
	}
}

// TestGetMergeQueue_NoBaseRefReadsEveryBase: an omitted base_ref sends no
// query at all, and an empty (or null) bases list stays an empty ARRAY on the
// tool output, which the reflected schema requires.
func TestGetMergeQueue_NoBaseRefReadsEveryBase(t *testing.T) {
	for _, body := range []string{`{"repo":"x/y","bases":[]}`, `{"repo":"x/y","bases":null}`} {
		fb := &mergeQueueFake{body: body}
		srv := newMergeQueueFake(t, fb)
		res, out := callMergeQueueToolWire(t, srv, map[string]any{"repo": "x/y"})
		if out == nil {
			t.Fatalf("body %s: tool error %+v", body, res.Content)
		}
		bases, ok := out["bases"].([]any)
		if !ok || len(bases) != 0 {
			t.Errorf("body %s: bases = %#v, want an empty array", body, out["bases"])
		}
		_, queries := fb.requests()
		if len(queries) != 1 || queries[0] != "" {
			t.Errorf("body %s: queries = %v, want one request with no query", body, queries)
		}
	}
}

// TestGetMergeQueue_MalformedRepoFailsLocally: a repo that is not owner/name
// is refused before the HTTP hop.
func TestGetMergeQueue_MalformedRepoFailsLocally(t *testing.T) {
	fb := &mergeQueueFake{body: mergeQueueWireBody}
	srv := newMergeQueueFake(t, fb)
	r := newMergeRunResolver(srv)
	for _, repo := range []string{"", "x", "/y", "x/", "x/y/z"} {
		if _, _, err := r.getMergeQueue(context.Background(), nil, getMergeQueueInput{Repo: repo}); err == nil || !strings.Contains(err.Error(), "owner/name") {
			t.Errorf("repo %q: err = %v, want an owner/name refusal", repo, err)
		}
	}
	if paths, _ := fb.requests(); len(paths) != 0 {
		t.Errorf("malformed repos reached the backend: %v", paths)
	}
}

// TestGetMergeQueue_BackendRefusalIsToolError: a backend refusal — the
// run-bound 403, the unwired-queue 503 — is a TOOL ERROR naming the code,
// never an empty queue.
func TestGetMergeQueue_BackendRefusalIsToolError(t *testing.T) {
	for _, tc := range []struct {
		status int
		code   string
	}{
		{http.StatusForbidden, "run_token_forbidden"},
		{http.StatusServiceUnavailable, "merge_queue_unconfigured"},
	} {
		fb := &mergeQueueFake{status: tc.status, body: `{"error":{"code":"` + tc.code + `","message":"refused"}}`}
		r := newMergeRunResolver(newMergeQueueFake(t, fb))
		_, out, err := r.getMergeQueue(context.Background(), nil, getMergeQueueInput{Repo: "x/y"})
		if err == nil || !strings.Contains(err.Error(), tc.code) {
			t.Errorf("%d: err = %v, want a tool error naming %s", tc.status, err, tc.code)
		}
		if out.Bases != nil {
			t.Errorf("%d: output carries bases %v on a refusal", tc.status, out.Bases)
		}
	}
}

// mergeQueueTrainWireBody is mergeQueueWireBody's main base plus every ADR-150
// D8 field (#5651), in the server's json-tag spelling
// (backend/internal/server/merge_queue_train_read.go): a declared 3 clamped
// to depth 1 by a D6 stop, a three-position train (A passed and reserved, B
// verifying with no candidate_sha yet, C failed and red-held behind B), and
// the wait statistics. A second base, release, carries no train and an
// UNPLACED reservation.
const mergeQueueTrainWireBody = `{
  "repo": "x/y",
  "bases": [{
    "base_ref": "main",
    "entries": [
      {"run_id": "aaaaaaaa-0000-0000-0000-000000000001", "entry_id": "eeeeeeee-0000-0000-0000-000000000001", "state": "live", "phase": "verifying",
       "merge_intent": true, "enqueued_at": "2026-10-21T05:59:00Z", "anchored_head_sha": "a-anchor"},
      {"run_id": "bbbbbbbb-0000-0000-0000-000000000002", "entry_id": "eeeeeeee-0000-0000-0000-000000000002", "state": "held", "position": 1,
       "merge_intent": false, "enqueued_at": "2026-10-21T06:01:00Z", "anchored_head_sha": "b-head", "eta_seconds": 60},
      {"run_id": "cccccccc-0000-0000-0000-000000000003", "entry_id": "eeeeeeee-0000-0000-0000-000000000003", "state": "held", "position": 2,
       "merge_intent": true, "enqueued_at": "2026-10-21T06:02:00Z", "anchored_head_sha": "c-head", "eta_seconds": 120}
    ],
    "eta_basis": {"samples": 3, "median_seconds": 60, "note": "eta_seconds = position x the median line-turn time"},
    "ejections": [],
    "effective_depth": {"declared": 3, "depth": 1, "reasons": ["base_stopped"],
      "stop": {"reason": "landed_tree_mismatch", "detail": "landed tree mismatch at [redacted]", "stopped_at": "2026-10-21T06:05:00Z"}},
    "train_revision": 7,
    "train": [
      {"position": 1, "entry_id": "eeeeeeee-0000-0000-0000-000000000001", "run_id": "aaaaaaaa-0000-0000-0000-000000000001", "head_sha": "a-anchor",
       "candidate": {"candidate_id": "dddddddd-0000-0000-0000-000000000001", "train_revision": 6, "position": 1, "state": "passed",
         "predecessor_sha": "base-1", "candidate_sha": "c-1", "verdict_reused": true},
       "pass_state": "passed", "red_held": false,
       "reservation": {"reservation_id": "ffffffff-0000-0000-0000-000000000001", "candidate_id": "dddddddd-0000-0000-0000-000000000001",
         "entry_id": "eeeeeeee-0000-0000-0000-000000000001", "run_id": "aaaaaaaa-0000-0000-0000-000000000001", "head_sha": "a-anchor",
         "candidate_sha": "c-1", "train_revision": 6, "reserved_at": "2026-10-21T06:04:00Z"}},
      {"position": 2, "entry_id": "eeeeeeee-0000-0000-0000-000000000002", "run_id": "bbbbbbbb-0000-0000-0000-000000000002", "head_sha": "b-head",
       "candidate": {"candidate_id": "dddddddd-0000-0000-0000-000000000002", "train_revision": 6, "position": 2, "state": "verifying",
         "predecessor_sha": "c-1", "verdict_reused": false},
       "pass_state": "pending", "red_held": false},
      {"position": 3, "entry_id": "eeeeeeee-0000-0000-0000-000000000003", "run_id": "cccccccc-0000-0000-0000-000000000003", "head_sha": "c-head",
       "candidate": {"candidate_id": "dddddddd-0000-0000-0000-000000000003", "train_revision": 6, "position": 3, "state": "failed",
         "predecessor_sha": "c-2", "candidate_sha": "c-3", "verdict_reused": false},
       "pass_state": "failed", "red_held": true}
    ],
    "wait": {"samples": 2, "median_seconds": 2700, "p90_seconds": 3600, "note": "wait = enqueue to landing"}
  }, {
    "base_ref": "release",
    "entries": [],
    "eta_basis": {"samples": 0, "note": "eta_seconds = position x the median line-turn time"},
    "ejections": [],
    "effective_depth": {"declared": 1, "depth": 1, "reasons": []},
    "train_revision": 2,
    "train": [],
    "unplaced_reservation": {"reservation_id": "ffffffff-0000-0000-0000-000000000002", "candidate_id": "dddddddd-0000-0000-0000-000000000009",
      "entry_id": "eeeeeeee-0000-0000-0000-000000000009", "run_id": "99999999-0000-0000-0000-000000000009", "head_sha": "z-head",
      "candidate_sha": "c-9", "train_revision": 2, "reserved_at": "2026-10-21T06:06:00Z"},
    "wait": {"samples": 0, "note": "wait = enqueue to landing"}
  }]
}`

// TestGetMergeQueue_TrainFieldsPassThrough: every ADR-150 D8 field survives
// the client.go mirror and the tool's structured output — effective_depth
// with its reasons and stop, train_revision, each train position's H_k,
// candidate identity, state, C_{k-1} / C_k, pass_state, red_held and placed
// reservation, an unplaced_reservation, and wait. Read as literals off the
// tool's wire output, so a drifted mirror tag decodes to an absent field.
func TestGetMergeQueue_TrainFieldsPassThrough(t *testing.T) {
	fb := &mergeQueueFake{body: mergeQueueTrainWireBody}
	_, out := callMergeQueueToolWire(t, newMergeQueueFake(t, fb), map[string]any{"repo": "x/y"})
	if out == nil {
		t.Fatal("tool returned an error or no structured output")
	}
	bases := wireArr(t, out, "bases", "output")
	if len(bases) != 2 {
		t.Fatalf("bases = %d, want 2", len(bases))
	}
	main := wireObj(t, bases[0], "bases[0]")

	eff := wireObj(t, main["effective_depth"], "effective_depth")
	if eff["declared"] != float64(3) || eff["depth"] != float64(1) {
		t.Errorf("effective_depth = %v, want declared 3, depth 1", eff)
	}
	if r := wireArr(t, eff, "reasons", "effective_depth"); len(r) != 1 || r[0] != "base_stopped" {
		t.Errorf("effective_depth.reasons = %v, want [base_stopped]", r)
	}
	stop := wireObj(t, eff["stop"], "effective_depth.stop")
	if stop["reason"] != "landed_tree_mismatch" || stop["detail"] != "landed tree mismatch at [redacted]" || stop["stopped_at"] != "2026-10-21T06:05:00Z" {
		t.Errorf("effective_depth.stop = %v, want landed_tree_mismatch with the sanitised detail and stopped_at", stop)
	}
	if main["train_revision"] != float64(7) {
		t.Errorf("train_revision = %v, want 7", main["train_revision"])
	}
	if _, present := main["unplaced_reservation"]; present {
		t.Errorf("main carries unplaced_reservation with its reservation placed on position 1: %v", main["unplaced_reservation"])
	}

	train := wireArr(t, main, "train", "bases[0]")
	if len(train) != 3 {
		t.Fatalf("train = %d positions, want 3", len(train))
	}
	want := []struct {
		entry, head, cand, state, pred, csha, pass string
		redHeld, reused                            bool
	}{
		{"eeeeeeee-0000-0000-0000-000000000001", "a-anchor", "dddddddd-0000-0000-0000-000000000001", "passed", "base-1", "c-1", "passed", false, true},
		{"eeeeeeee-0000-0000-0000-000000000002", "b-head", "dddddddd-0000-0000-0000-000000000002", "verifying", "c-1", "", "pending", false, false},
		{"eeeeeeee-0000-0000-0000-000000000003", "c-head", "dddddddd-0000-0000-0000-000000000003", "failed", "c-2", "c-3", "failed", true, false},
	}
	for i, w := range want {
		p := wireObj(t, train[i], "train[i]")
		if p["position"] != float64(i+1) || p["entry_id"] != w.entry || p["head_sha"] != w.head || p["pass_state"] != w.pass {
			t.Errorf("train[%d] = %v, want position %d entry %s head %s pass_state %s", i, p, i+1, w.entry, w.head, w.pass)
		}
		if rh, present := p["red_held"]; !present || rh != w.redHeld {
			t.Errorf("train[%d].red_held = %v (present %v), want %v always on the wire", i, rh, present, w.redHeld)
		}
		c := wireObj(t, p["candidate"], "train[i].candidate")
		if c["candidate_id"] != w.cand || c["state"] != w.state || c["predecessor_sha"] != w.pred || c["position"] != float64(i+1) ||
			c["train_revision"] != float64(6) || c["verdict_reused"] != w.reused {
			t.Errorf("train[%d].candidate = %v, want %s %s pred %s at position %d revision 6 verdict_reused %v", i, c, w.cand, w.state, w.pred, i+1, w.reused)
		}
		if csha, present := c["candidate_sha"]; (w.csha == "") == present || (present && csha != w.csha) {
			t.Errorf("train[%d].candidate.candidate_sha = %v (present %v), want %q (absent until built)", i, csha, present, w.csha)
		}
	}
	res := wireObj(t, wireObj(t, train[0], "train[0]")["reservation"], "train[0].reservation")
	if res["reservation_id"] != "ffffffff-0000-0000-0000-000000000001" || res["candidate_id"] != "dddddddd-0000-0000-0000-000000000001" ||
		res["entry_id"] != "eeeeeeee-0000-0000-0000-000000000001" || res["run_id"] != "aaaaaaaa-0000-0000-0000-000000000001" ||
		res["head_sha"] != "a-anchor" || res["candidate_sha"] != "c-1" || res["train_revision"] != float64(6) || res["reserved_at"] != "2026-10-21T06:04:00Z" {
		t.Errorf("train[0].reservation = %v, want the placed reservation verbatim", res)
	}
	for i := 1; i < 3; i++ {
		if _, present := wireObj(t, train[i], "train[i]")["reservation"]; present {
			t.Errorf("train[%d] carries a reservation that names position 1", i)
		}
	}

	wait := wireObj(t, main["wait"], "wait")
	if wait["samples"] != float64(2) || wait["median_seconds"] != float64(2700) || wait["p90_seconds"] != float64(3600) || wait["note"] != "wait = enqueue to landing" {
		t.Errorf("wait = %v, want samples 2, median 2700, p90 3600 and the note", wait)
	}

	release := wireObj(t, bases[1], "bases[1]")
	if tr := wireArr(t, release, "train", "bases[1]"); len(tr) != 0 {
		t.Errorf("release train = %v, want []", tr)
	}
	if r := wireArr(t, wireObj(t, release["effective_depth"], "release.effective_depth"), "reasons", "release.effective_depth"); len(r) != 0 {
		t.Errorf("release effective_depth.reasons = %v, want []", r)
	}
	un := wireObj(t, release["unplaced_reservation"], "release.unplaced_reservation")
	if un["reservation_id"] != "ffffffff-0000-0000-0000-000000000002" || un["entry_id"] != "eeeeeeee-0000-0000-0000-000000000009" || un["train_revision"] != float64(2) {
		t.Errorf("release.unplaced_reservation = %v, want reservation ffffffff-…02 naming entry eeeeeeee-…09 at revision 2", un)
	}
	rw := wireObj(t, release["wait"], "release.wait")
	if _, present := rw["median_seconds"]; present || rw["samples"] != float64(0) {
		t.Errorf("release.wait = %v, want samples 0 and no median", rw)
	}
}

// TestGetMergeQueue_OlderBackendOmitsTrainFields: a backend that predates
// ADR-150 D8 sends none of the fields. effective_depth and wait stay ABSENT
// (pointers: never a false depth 0 or zero samples), unplaced_reservation is
// absent, train normalizes to [] (the ejections precedent) and
// train_revision reads 0. A present effective_depth with a null reasons
// normalizes to [].
func TestGetMergeQueue_OlderBackendOmitsTrainFields(t *testing.T) {
	fb := &mergeQueueFake{body: mergeQueueWireBody}
	_, out := callMergeQueueToolWire(t, newMergeQueueFake(t, fb), map[string]any{"repo": "x/y", "base_ref": "main"})
	if out == nil {
		t.Fatal("tool returned an error or no structured output")
	}
	base := wireObj(t, wireArr(t, out, "bases", "output")[0], "bases[0]")
	for _, k := range []string{"effective_depth", "wait", "unplaced_reservation"} {
		if v, present := base[k]; present {
			t.Errorf("%s = %v on an older backend's body, want it absent", k, v)
		}
	}
	if tr := wireArr(t, base, "train", "bases[0]"); len(tr) != 0 {
		t.Errorf("train = %v, want []", tr)
	}
	if base["train_revision"] != float64(0) {
		t.Errorf("train_revision = %v, want 0", base["train_revision"])
	}

	fb = &mergeQueueFake{body: `{"repo":"x/y","bases":[{"base_ref":"main","entries":[],"eta_basis":{"samples":0,"note":"n"},` +
		`"effective_depth":{"declared":1,"depth":1,"reasons":null},"train":null}]}`}
	res, out := callMergeQueueToolWire(t, newMergeQueueFake(t, fb), map[string]any{"repo": "x/y"})
	if out == nil {
		t.Fatalf("null reasons / train: tool error %+v", res.Content)
	}
	base = wireObj(t, wireArr(t, out, "bases", "output")[0], "bases[0]")
	if r := wireArr(t, wireObj(t, base["effective_depth"], "effective_depth"), "reasons", "effective_depth"); len(r) != 0 {
		t.Errorf("effective_depth.reasons = %v, want [] for a null", r)
	}
	if tr := wireArr(t, base, "train", "bases[0]"); len(tr) != 0 {
		t.Errorf("train = %v, want [] for a null", tr)
	}
}

// TestGetMergeQueue_DescriptionDefinesTrainFields (#5651 approval condition
// C9): the REGISTERED fishhawk_get_merge_queue description defines each
// ADR-150 D8 field, and the description and the reflected output schema
// state the two rulings the operator bound: eta_seconds 0 at depth above 1
// means no train positions ahead (C5), and declared is 1 with no head-of-line
// run while stop is authoritative even when reasons omits base_stopped (C6).
func TestGetMergeQueue_DescriptionDefinesTrainFields(t *testing.T) {
	ctx := context.Background()
	server := mcp.NewServer(&mcp.Implementation{Name: "test-server", Version: "0"}, nil)
	registerGetMergeQueue(server, newMergeRunResolver(newMergeQueueFake(t, &mergeQueueFake{})))
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0"}, nil)
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	serverSession, err := server.Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	t.Cleanup(func() { _ = serverSession.Close() })
	clientSession, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	t.Cleanup(func() { _ = clientSession.Close() })
	tools, err := clientSession.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	var tool *mcp.Tool
	for _, tl := range tools.Tools {
		if tl.Name == "fishhawk_get_merge_queue" {
			tool = tl
		}
	}
	if tool == nil {
		t.Fatal("fishhawk_get_merge_queue is not registered")
	}
	// Whitespace-normalised, so re-wrapping the prose never breaks the pin.
	desc := strings.Join(strings.Fields(tool.Description), " ")
	for _, want := range []string{
		"- effective_depth", "- train_revision:", "- train[]:", "pass_state", "red_held", "- unplaced_reservation:", "- wait:",
		"eta_seconds 0 means no train positions ahead, not an immediate landing",
		"1 when no head-of-line run supplies a declaration (an empty base, or a run-read failure)",
		"AUTHORITATIVE even when reasons omits base_stopped",
	} {
		if !strings.Contains(desc, want) {
			t.Errorf("fishhawk_get_merge_queue description does not contain %q", want)
		}
	}
	schema, err := json.Marshal(tool.OutputSchema)
	if err != nil {
		t.Fatalf("marshal output schema: %v", err)
	}
	for _, want := range []string{
		"so 0 means no train positions ahead, not an immediate landing",
		"1 when no head-of-line run supplies a declaration (an empty base, or a run-read failure)",
		"AUTHORITATIVE for a stop even when reasons omits base_stopped",
	} {
		if !strings.Contains(string(schema), want) {
			t.Errorf("fishhawk_get_merge_queue output schema does not contain the field description %q", want)
		}
	}
}

// TestGetMergeQueue_HeadOfLineWireDescriptionNamesDerivedPhase (#5683 r7): the
// REGISTERED fishhawk_get_merge_queue description names the derived phase
// values, verify_next_step, merge_refusal with its caps and the watch
// fail-open difference. Counterfactual: revert the description → RED.
func TestGetMergeQueue_HeadOfLineWireDescriptionNamesDerivedPhase(t *testing.T) {
	ctx := context.Background()
	server := mcp.NewServer(&mcp.Implementation{Name: "test-server", Version: "0"}, nil)
	registerGetMergeQueue(server, newMergeRunResolver(newMergeQueueFake(t, &mergeQueueFake{})))
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0"}, nil)
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	serverSession, err := server.Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	t.Cleanup(func() { _ = serverSession.Close() })
	clientSession, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	t.Cleanup(func() { _ = clientSession.Close() })
	tools, err := clientSession.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	var desc string
	for _, tl := range tools.Tools {
		if tl.Name == "fishhawk_get_merge_queue" {
			desc = strings.Join(strings.Fields(tl.Description), " ")
		}
	}
	for _, want := range []string{"verify_queued", "verify_not_dispatched", "verify_settled", "verify_awaiting_scope_decision",
		"verify_next_step", "verify_stage_id", "merge_refusal", "at most 8", "not proof the overlap still holds", "keeps the recorded phase"} {
		if !strings.Contains(desc, want) {
			t.Errorf("fishhawk_get_merge_queue description lacks %q", want)
		}
	}
}

// mergeQueueWindowWireBody is a window-only base (no entry) carrying a
// standing merge window with EVERY field, in the server's json-tag spelling
// (merge_window_handlers.go mergeWindowView; ADR-156, #5886).
const mergeQueueWindowWireBody = `{"repo":"x/y","bases":[{"base_ref":"main","entries":[],"eta_basis":{"samples":0,"note":"n"},"ejections":[],"train":[],
 "merge_window":{"window_id":"77777777-0000-0000-0000-000000005886","repo":"x/y","base_ref":"main","pr_number":77,
  "pr_url":"https://github.com/x/y/pull/77","state":"in_effect","opened_by":"svc:operator","opened_at":"2026-12-03T10:00:00Z",
  "age_seconds":42,"effective_at":"2026-12-03T10:00:01Z","wait_paged_at":"2026-12-03T10:30:00Z","wait_bound_seconds":1800,
  "open_bound_seconds":3600,"last_forge_error":"forge read failed: 502","last_forge_error_at":"2026-12-03T10:01:00Z"}}]}`

// TestGetMergeQueue_MergeWindowPassesThrough: a base's merge_window block
// decodes field by field through the tool's wire output, last_forge_error and
// last_forge_error_at included, so a drifted client.go mirror tag reads as an
// absent field here.
func TestGetMergeQueue_MergeWindowPassesThrough(t *testing.T) {
	fb := &mergeQueueFake{body: mergeQueueWindowWireBody}
	res, out := callMergeQueueToolWire(t, newMergeQueueFake(t, fb), map[string]any{"repo": "x/y"})
	if out == nil {
		t.Fatalf("tool returned an error or no structured output: %+v", res.Content)
	}
	bases := wireArr(t, out, "bases", "output")
	if len(bases) != 1 {
		t.Fatalf("bases = %v, want the window-only base listed", bases)
	}
	base := wireObj(t, bases[0], "bases[0]")
	win := wireObj(t, base["merge_window"], "bases[0].merge_window")
	for k, want := range map[string]any{
		"window_id":           "77777777-0000-0000-0000-000000005886",
		"repo":                "x/y",
		"base_ref":            "main",
		"pr_number":           float64(77),
		"pr_url":              "https://github.com/x/y/pull/77",
		"state":               "in_effect",
		"opened_by":           "svc:operator",
		"opened_at":           "2026-12-03T10:00:00Z",
		"age_seconds":         float64(42),
		"effective_at":        "2026-12-03T10:00:01Z",
		"wait_paged_at":       "2026-12-03T10:30:00Z",
		"wait_bound_seconds":  float64(1800),
		"open_bound_seconds":  float64(3600),
		"last_forge_error":    "forge read failed: 502",
		"last_forge_error_at": "2026-12-03T10:01:00Z",
	} {
		if win[k] != want {
			t.Errorf("merge_window.%s = %v, want %v", k, win[k], want)
		}
	}
	for _, k := range []string{"closed_at", "close_reason", "closed_by", "merge_commit_sha"} {
		if v, present := win[k]; present {
			t.Errorf("merge_window.%s = %v on a standing window, want absent", k, v)
		}
	}
}

// TestGetMergeQueue_NoMergeWindowStaysAbsent: a body without merge_window
// (no window stands, or an older backend) leaves the pointer nil, absent from
// the tool output — never a zero window.
func TestGetMergeQueue_NoMergeWindowStaysAbsent(t *testing.T) {
	fb := &mergeQueueFake{body: mergeQueueWireBody}
	res, out := callMergeQueueToolWire(t, newMergeQueueFake(t, fb), map[string]any{"repo": "x/y", "base_ref": "main"})
	if out == nil {
		t.Fatalf("tool returned an error or no structured output: %+v", res.Content)
	}
	base := wireObj(t, wireArr(t, out, "bases", "output")[0], "bases[0]")
	if v, present := base["merge_window"]; present {
		t.Errorf("merge_window = %v with no window on the wire, want absent", v)
	}
	_, typed, err := newMergeRunResolver(newMergeQueueFake(t, fb)).getMergeQueue(context.Background(), nil, getMergeQueueInput{Repo: "x/y"})
	if err != nil {
		t.Fatalf("getMergeQueue: %v", err)
	}
	if typed.Bases[0].MergeWindow != nil {
		t.Errorf("MergeWindow = %+v, want nil", typed.Bases[0].MergeWindow)
	}
}
