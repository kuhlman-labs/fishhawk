package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type amendmentRequest struct {
	path, query  string
	at, deadline time.Time
}

// The hook runs outside the accounting lock. Fixtures change between
// completed calls or inside the fake backend's synchronized callbacks.
type amendmentFixture struct {
	t                   *testing.T
	fb                  *fakeBackend
	r                   *runResolver
	handler             http.Handler
	session             *mcp.ClientSession
	verb, category, cid string
	anchor              uuid.UUID
	page                map[string]any
	hook                func(*http.Request, int) (*http.Response, error)
	progress            atomic.Int64
	heartbeat, long     bool
	mu                  sync.Mutex
	requests            []amendmentRequest
	counts              map[string]int
	active, peak        int
}

func (f *amendmentFixture) path(route string) string { return "/v0/runs/" + f.anchor.String() + route }

func (f *amendmentFixture) count(path string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.counts[path]
}

func amendmentResponse(code int, body string) *http.Response {
	return &http.Response{StatusCode: code, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}
}

func (f *amendmentFixture) RoundTrip(req *http.Request) (*http.Response, error) {
	path := req.URL.Path
	if req.Method != "GET" || (path != "/healthz" && req.Header.Get("Authorization") != "Bearer tok-test") || req.URL.Query().Has("wait") || (path == "/v0/attention" && req.URL.RawQuery != "limit=500") {
		f.t.Errorf("unexpected request %s %s or bearer", req.Method, req.URL)
	}
	if strings.HasPrefix(path, "/v0/runs/") && !strings.HasPrefix(path, f.path("")) && !strings.HasSuffix(path, "/scope-amendments") && !strings.HasSuffix(path, "/stages") {
		f.t.Errorf("unexpected peer lookup %s", path)
	}
	advisory := path == "/v0/attention" || strings.HasSuffix(path, "amendments") || strings.HasSuffix(path, "/stages")
	d, _ := req.Context().Deadline()
	f.mu.Lock()
	f.requests = append(f.requests, amendmentRequest{path, req.URL.RawQuery, time.Now(), d})
	f.counts[path]++
	n := f.counts[path]
	if advisory {
		f.active++
		f.peak = max(f.active, f.peak)
	}
	f.mu.Unlock()
	if advisory {
		defer func() { f.mu.Lock(); f.active--; f.mu.Unlock() }()
	}
	if f.hook != nil {
		if res, err := f.hook(req, n); res != nil || err != nil {
			return res, err
		}
	}
	if path == "/v0/attention" {
		raw, _ := json.Marshal(f.page)
		return amendmentResponse(200, string(raw)), nil
	}
	w := httptest.NewRecorder()
	f.handler.ServeHTTP(w, req)
	return w.Result(), nil
}

// Construct the fake outside the bubble. No network traffic enters it:
// both the SDK and the short client's transport run entirely in process.
func withAmendment(t *testing.T, verb string, test func(*amendmentFixture)) {
	t.Helper()
	fb, srv := newFakeBackend(t)
	synctest.Test(t, func(t *testing.T) {
		f := &amendmentFixture{t: t, fb: fb, r: newResolver(srv, nil), handler: srv.Config.Handler, verb: verb, category: "slices_integrated", anchor: uuid.New(), cid: uuid.NewString(), counts: map[string]int{}, page: map[string]any{"items": []any{}}}
		f.r.api.http.Transport = f
		f.r.reviewPollInterval = time.Hour
		fb.getResp = Run{ID: f.anchor.String(), State: "running"}
		fb.healthzProcessStart = time.Now().Add(-time.Hour).Format(time.RFC3339Nano)
		if verb == "review" {
			seedReviewStartedAudit(fb, f.anchor, "implement_review_started", 1, "advisory")
			fb.perRunAuditByRun[f.anchor][0].Timestamp = time.Now()
		}
		fb.campaignAmendmentsByAnchor[f.anchor] = runCampaignPendingAmendments{RunID: f.anchor.String()}
		impl := &mcp.Implementation{Name: "amendment", Version: "0"}
		server := mcp.NewServer(impl, nil)
		registerAwaitAudit(server, f.r)
		registerAwaitReview(server, f.r)
		client := mcp.NewClient(impl, &mcp.ClientOptions{ProgressNotificationHandler: func(context.Context, *mcp.ProgressNotificationClientRequest) { f.progress.Add(1) }})
		a, b := mcp.NewInMemoryTransports()
		ss, err := server.Connect(t.Context(), a, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer ss.Close()
		cs, err := client.Connect(t.Context(), b, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer cs.Close()
		f.session = cs
		test(f)
	})
}

func bothAmendments(t *testing.T, test func(*amendmentFixture)) {
	for _, verb := range []string{"audit", "review"} {
		t.Run(verb, func(t *testing.T) { withAmendment(t, verb, test) })
	}
}

func filing(id uuid.UUID) campaignPendingAmendment {
	e := campaignAmendmentEntry(id, uuid.New(), "acme/widgets#6062", true)
	e.ItemRunID = uuid.NewString()
	e.Amendment.RequestedAt = time.Now().Format(time.RFC3339Nano)
	effective, capFiles := 13, 19
	e.Amendment.EffectiveScopeFilesAfterApproval = &effective
	e.Amendment.MaxFilesChanged = &capFiles
	return e
}

func (f *amendmentFixture) seed(e campaignPendingAmendment, state string) {
	id := uuid.MustParse(e.Amendment.RunID)
	f.fb.amendmentsByRun[id] = append(f.fb.amendmentsByRun[id], e.Amendment)
	f.fb.stagesByRun[id] = append(f.fb.stagesByRun[id], Stage{ID: e.Amendment.StageID, RunID: id.String(), State: state})
}

func attentionKey(e campaignPendingAmendment) map[string]any {
	a := e.Amendment
	return map[string]any{"kind": "scope_amendment", "run_id": a.RunID, "stage_id": a.StageID, "amendment_id": a.ID, "context": map[string]any{"reason": "unrelated attention prose", "detail_path": "/never"}}
}

func (f *amendmentFixture) peer(state string) campaignPendingAmendment {
	e := filing(uuid.New())
	f.seed(e, state)
	f.page["items"] = append(f.page["items"].([]any), attentionKey(e))
	return e
}

func (f *amendmentFixture) campaign(entries ...campaignPendingAmendment) {
	seedCampaignAmendments(f.fb, f.anchor, f.cid, entries...)
}

func (f *amendmentFixture) call(seconds int) map[string]any {
	f.t.Helper()
	args := map[string]any{"run_id": f.anchor.String(), "timeout_seconds": seconds, "long_wait": f.long}
	if f.verb == "audit" {
		args["category"] = f.category
		args["since_sequence"] = 7
	} else {
		args["stage"] = "implement"
	}
	params := &mcp.CallToolParams{Name: "fishhawk_await_" + f.verb, Arguments: args}
	if f.heartbeat {
		params.SetProgressToken("wait")
	}
	result, err := f.session.CallTool(f.t.Context(), params)
	if err != nil {
		f.t.Fatal(err)
	}
	if result.IsError {
		raw, _ := json.Marshal(result.Content)
		f.t.Fatalf("tool error: %s", raw)
	}
	return result.StructuredContent.(map[string]any)
}

func absentAmendmentKeys(t *testing.T, got map[string]any, keys ...string) {
	t.Helper()
	for _, key := range keys {
		if _, ok := got[key]; ok {
			t.Errorf("unexpected %s in %v", key, got)
		}
	}
}

func (f *amendmentFixture) ordinary(got map[string]any, status string) {
	f.t.Helper()
	if status == "" {
		status = "timeout"
		if f.verb == "review" {
			status = "pending"
		}
	}
	if got["status"] != status {
		f.t.Fatalf("want %s, got %v", status, got)
	}
	absentAmendmentKeys(f.t, got, "pending_amendment", "pending_amendment_run_id", "pending_amendment_issue_ref", "pending_amendment_campaign_id", "next_step")
}

func (f *amendmentFixture) hit(got map[string]any, e campaignPendingAmendment, campaign bool, seconds float64) {
	f.t.Helper()
	a := e.Amendment
	raw, _ := json.Marshal(a)
	var want map[string]any
	if err := json.Unmarshal(raw, &want); err != nil {
		f.t.Fatal(err)
	}
	capSeconds := 600.
	if f.heartbeat || f.long {
		capSeconds = 7200
	}
	if got["status"] != "amendment_pending" || got["pending_amendment_run_id"] != a.RunID || !reflect.DeepEqual(got["pending_amendment"], want) {
		f.t.Fatalf("want amendment_pending %s on %s, got %v", a.ID, a.RunID, got)
	}
	step, _ := got["next_step"].(map[string]any)
	if step["action"] != "fishhawk_decide_scope_amendment" || !reflect.DeepEqual(step["params"], map[string]any{"run_id": a.RunID, "amendment_id": a.ID}) {
		f.t.Fatalf("wrong filing decision: %v", step)
	}
	if campaign {
		if got["pending_amendment_campaign_id"] != f.cid || got["pending_amendment_issue_ref"] != e.IssueRef {
			f.t.Fatalf("wrong campaign metadata %v", got)
		}
	} else {
		absentAmendmentKeys(f.t, got, "pending_amendment_campaign_id", "pending_amendment_issue_ref")
	}
	absentAmendmentKeys(f.t, got, "entry", "reviews", "poll_interval_seconds")
	if got["waited_seconds"] != seconds || got["heartbeat"] != f.heartbeat || got["timeout_cap_seconds"] != capSeconds || (f.verb == "audit" && got["latest_sequence"] != 7.) || (f.verb == "review" && got["stage"] != "implement") {
		f.t.Fatalf("wait metadata want %gs: %v", seconds, got)
	}
	for _, part := range []string{f.verb, "re-arm", a.Reason, a.Paths[0].Path, "fishhawk_decide_scope_amendment"} {
		if !strings.Contains(got["message"].(string), part) {
			f.t.Errorf("missing %q in %s", part, got["message"])
		}
	}
}

func (f *amendmentFixture) finish() {
	if f.verb == "audit" {
		seedAuditEntry(f.fb, f.anchor, f.category, 7)
		seedAuditEntry(f.fb, f.anchor, f.category, 9)
		seedAuditEntry(f.fb, f.anchor, f.category, 12)
	} else {
		seedAuditEntryWithPayload(f.fb, f.anchor, "implement_reviewed", 9, map[string]any{"reviewer_kind": "agent", "authority": "advisory", "verdict": "approve"})
	}
}

func (f *amendmentFixture) finished(got map[string]any) {
	if f.verb == "audit" {
		f.ordinary(got, "found")
		if got["latest_sequence"] != 9. || got["entry"].(map[string]any)["sequence"] != 9. {
			f.t.Fatalf("lost anchor %v", got)
		}
	} else {
		f.ordinary(got, "complete")
		reviews, _ := got["reviews"].([]any)
		if len(reviews) != 1 || reviews[0].(map[string]any)["verdict"] != "approve" {
			f.t.Fatalf("want one approve verdict, got %v", got["reviews"])
		}
	}
}

// Virtual time cannot advance until the initial search has returned
// its miss. Only a subsequent tick can discover this filing.
func campaignMidPoll(f *amendmentFixture) {
	e := filing(uuid.New())
	f.r.reviewPollInterval = 3 * time.Second
	f.fb.campaignAmendmentsFunc = func(anchor uuid.UUID, n int) (runCampaignPendingAmendments, bool) {
		page := runCampaignPendingAmendments{RunID: anchor.String(), CampaignID: &f.cid}
		if n > 1 {
			page.Items = []campaignPendingAmendment{e}
		}
		return page, true
	}
	f.heartbeat = true
	f.hit(f.call(35), e, true, 15)
	synctest.Wait()
	if f.count("/v0/attention") != 1 || campaignAmendmentReads(f.fb, f.anchor) != 2 || f.progress.Load() != 5 {
		f.t.Fatalf("wrong search cadence %v progress %d", f.requests, f.progress.Load())
	}
}

// The tick is beyond both calls. Clearing the row models a decision,
// after which the original cursor or stage must still resolve.
func amendmentRearm(f *amendmentFixture) {
	e := filing(uuid.New())
	f.campaign(e)
	f.long = true
	for range 2 {
		f.hit(f.call(35), e, true, 0)
	}
	f.campaign()
	f.finish()
	f.finished(f.call(35))
	if campaignAmendmentReads(f.fb, f.anchor) != 2 {
		f.t.Fatal("unexpected campaign reads")
	}
}

func TestAwaitAmendment_OwnFirst(t *testing.T) {
	for _, bad := range []string{"standalone", "foreign", "approved", "denied", "lapsed", "order"} {
		t.Run(bad, func(t *testing.T) {
			bothAmendments(t, func(f *amendmentFixture) {
				first, want := filing(f.anchor), filing(f.anchor)
				if bad != "standalone" {
					f.peer("running")
					sibling := filing(uuid.New())
					sibling.Amendment.RequestedAt = time.Now().Add(-time.Minute).Format(time.RFC3339)
					f.campaign(sibling)
					if bad == "foreign" {
						first.Amendment.RunID = uuid.NewString()
					} else if bad != "order" {
						first.Amendment.Status = bad
					}
					f.fb.amendmentsByRun[f.anchor] = []ScopeAmendmentItem{first.Amendment}
					f.fb.stagesByRun[f.anchor] = []Stage{{RunID: f.anchor.String(), ID: first.Amendment.StageID, State: "running"}}
				} else {
					want.Amendment.MaxFilesChanged = nil
					want.Amendment.EffectiveScopeFilesAfterApproval = nil
				}
				f.seed(want, "running")
				if bad == "order" {
					want = first
				}
				for range 2 {
					f.hit(f.call(35), want, false, 0)
				}
				if f.count(f.path("/stages")) != 2 || f.count(f.path("/campaign-pending-amendments")) != 0 || f.count("/v0/attention") != 0 {
					f.t.Fatalf("unexpected priority reads %v", f.requests)
				}
			})
		})
	}
}

func TestAwaitAmendment_StaleOwn(t *testing.T) {
	for _, mode := range []string{"failed", "awaiting_approval", "campaign", "alone", "settles"} {
		t.Run(mode, func(t *testing.T) {
			bothAmendments(t, func(f *amendmentFixture) {
				state := "failed"
				if mode == "awaiting_approval" {
					state = mode
				}
				if mode == "settles" {
					state = "running"
					f.fb.amendmentsFlip = func(id uuid.UUID, _ int) { f.fb.stagesByRun[id][0].State = "failed" }
				}
				f.seed(filing(f.anchor), state)
				switch mode {
				case "alone":
					for range 2 {
						f.ordinary(f.call(35), "")
					}
				case "campaign":
					e := filing(uuid.New())
					f.campaign(e)
					f.hit(f.call(35), e, true, 0)
				default:
					e := filing(f.anchor)
					f.seed(e, "running")
					f.hit(f.call(35), e, false, 0)
				}
			})
		})
	}
}

func TestAwaitAmendment_FilingStages(t *testing.T) {
	for _, own := range []bool{true, false} {
		for _, state := range []string{"foreign", "wrong_id", "absent", "omitted", "null", "", "unknown", "failed", "succeeded", "cancelled", "superseded", "awaiting_approval", "awaiting_input", "awaiting_children", "awaiting_deploy_approval", "awaiting_host_dispatch", "queued", "dead", "other", "awaiting_scope_decision", "pending", "dispatched", "running", "awaiting_deployment"} {
			t.Run(fmt.Sprintf("own=%t/%s", own, state), func(t *testing.T) {
				bothAmendments(t, func(f *amendmentFixture) {
					id := f.anchor
					if !own {
						id = uuid.New()
					}
					first, second := filing(id), filing(id)
					f.seed(first, state)
					f.seed(second, "running")
					if !own {
						f.page["items"] = []any{attentionKey(first), attentionKey(second)}
					}
					st := map[string]any{"id": first.Amendment.StageID, "run_id": id.String(), "state": state}
					live := false
					switch state {
					case "foreign":
						st["run_id"] = uuid.NewString()
						st["state"] = "running"
					case "wrong_id":
						st["id"] = uuid.NewString()
						st["state"] = "running"
					case "omitted":
						delete(st, "state")
					case "null":
						st["state"] = nil
					case "queued", "dead", "other":
						st["state"] = "awaiting_host_dispatch"
						status := "awaiting_concurrency_slot"
						if state == "other" {
							status = "admitted"
						}
						st["concurrency"] = map[string]any{"status": status, "waiter_live": state != "dead"}
						live = own && state == "queued"
					case "awaiting_scope_decision":
						live = own
					case "pending", "dispatched", "running", "awaiting_deployment":
						live = true
					}
					stages := []any{f.fb.stagesByRun[id][1]}
					if state != "absent" {
						stages = append([]any{st}, stages...)
					}
					raw, _ := json.Marshal(map[string]any{"items": stages})
					f.hook = func(r *http.Request, _ int) (*http.Response, error) {
						if r.URL.Path == "/v0/runs/"+id.String()+"/stages" {
							return amendmentResponse(200, string(raw)), nil
						}
						return nil, nil
					}
					if live {
						second = first
					}
					f.hit(f.call(35), second, false, 0)
				})
			})
		}
	}
	for _, fault := range []string{"denied", "failed", "stall"} {
		t.Run(fault, func(t *testing.T) {
			bothAmendments(t, func(f *amendmentFixture) {
				f.seed(filing(f.anchor), "running")
				e := filing(uuid.New())
				f.campaign(e)
				f.hook = failAmendmentRoute(f.path("/stages"), fault)
				f.hit(f.call(35), e, true, faultSeconds(fault))
			})
		})
	}
}

func TestAwaitAmendment_CampaignOrder(t *testing.T) {
	for _, mode := range []string{"anchor", "approved", "settled", "order"} {
		t.Run(mode, func(t *testing.T) {
			bothAmendments(t, func(f *amendmentFixture) {
				first, want := filing(uuid.New()), filing(uuid.New())
				switch mode {
				case "anchor":
					first.Amendment.RunID = f.anchor.String()
				case "approved":
					first.Amendment.Status = "approved"
				case "settled":
					first.DecisionLive = false
				case "order":
					want = first
				}
				f.peer("running")
				f.fb.campaignAmendmentsByAnchor[f.anchor] = runCampaignPendingAmendments{RunID: f.anchor.String(), CampaignID: &f.cid, Items: []campaignPendingAmendment{first, want, filing(uuid.New())}, Truncated: true}
				f.hit(f.call(35), want, true, 0)
				if f.count("/v0/attention") != 0 {
					f.t.Error("workspace before campaign")
				}
			})
		})
	}
}

func TestAwaitAmendment_IncompleteRows(t *testing.T) {
	for _, field := range []string{"id", "run_id", "stage_id", "paths", "path", "operation", "reason", "requested_at", "status"} {
		for _, value := range []string{"", "bad", uuid.Nil.String()} {
			if value != "" && field != "id" && !strings.HasSuffix(field, "_id") {
				continue
			}
			t.Run(field+"/"+value, func(t *testing.T) {
				bothAmendments(t, func(f *amendmentFixture) {
					bad, want := filing(uuid.New()), filing(uuid.New())
					a := &bad.Amendment
					switch field {
					case "id":
						a.ID = value
					case "run_id":
						a.RunID = value
					case "stage_id":
						a.StageID = value
					case "paths":
						a.Paths = nil
					case "path":
						a.Paths[0].Path = ""
					case "operation":
						a.Paths[0].Operation = ""
					case "reason":
						a.Reason = ""
					case "requested_at":
						a.RequestedAt = ""
					case "status":
						a.Status = ""
					}
					f.campaign(bad, want)
					f.hit(f.call(35), want, true, 0)
				})
			})
		}
	}
}

func faultSeconds(fault string) float64 {
	if fault == "stall" {
		return 5
	}
	return 0
}

func failAmendmentRoute(path, fault string) func(*http.Request, int) (*http.Response, error) {
	return func(r *http.Request, _ int) (*http.Response, error) {
		if r.URL.Path != path {
			return nil, nil
		}
		switch fault {
		case "denied":
			return amendmentResponse(403, "{}"), nil
		case "failed":
			return amendmentResponse(503, "{}"), nil
		case "corrupt":
			return amendmentResponse(200, "{"), nil
		case "stall":
			<-r.Context().Done()
			return nil, r.Context().Err()
		case "transport":
			return nil, io.ErrUnexpectedEOF
		}
		return nil, nil
	}
}

func peerPath(e campaignPendingAmendment, route string) string {
	return "/v0/runs/" + e.Amendment.RunID + route
}

func TestAwaitAmendment_Workspace(t *testing.T) {
	for _, mode := range []string{"null", "attached", "truncated", "degraded", "both", "tail"} {
		t.Run(mode, func(t *testing.T) {
			bothAmendments(t, func(f *amendmentFixture) {
				if mode != "null" {
					f.campaign()
				}
				if mode == "truncated" || mode == "both" {
					f.page["truncated"] = true
					f.fb.campaignAmendmentsByAnchor[f.anchor] = runCampaignPendingAmendments{RunID: f.anchor.String(), CampaignID: &f.cid, Truncated: true}
				}
				if mode == "degraded" || mode == "both" {
					f.page["degraded"] = []any{map[string]string{"reason": "partial"}}
				}
				if mode == "tail" {
					for range 8 {
						f.peer("failed")
					}
				}
				e := f.peer("running")
				for range 2 {
					f.hit(f.call(35), e, false, 0)
				}
				f.fb.amendmentsByRun[uuid.MustParse(e.Amendment.RunID)][0].Status = "approved"
				f.ordinary(f.call(35), "")
				if f.count("/v0/attention") != 3 || f.count(peerPath(e, "/scope-amendments")) != 3 || f.count(peerPath(e, "/stages")) != 2 {
					f.t.Errorf("stale peer reads %v", f.requests)
				}
			})
		})
	}
}

func TestAwaitAmendment_WorkspaceFilters(t *testing.T) {
	for _, mode := range []string{"kind", "anchor", "classified", "list_run", "list_stage", "list_id", "decided", "run_id", "stage_id", "amendment_id", "zero_run_id", "zero_stage_id", "zero_amendment_id", "canonical"} {
		t.Run(mode, func(t *testing.T) {
			bothAmendments(t, func(f *amendmentFixture) {
				bad := f.peer("running")
				want := f.peer("running")
				key := f.page["items"].([]any)[0].(map[string]any)
				id := uuid.MustParse(bad.Amendment.RunID)
				row := &f.fb.amendmentsByRun[id][0]
				noLookup := true
				switch mode {
				case "kind":
					key["kind"] = "concern"
				case "anchor":
					key["run_id"] = f.anchor.String()
					// Only the erroneous peer read would see a full, live anchor row.
					f.hook = func(r *http.Request, n int) (*http.Response, error) {
						if r.URL.Path == f.path("/scope-amendments") && n == 2 && f.count(peerPath(want, "/stages")) == 0 {
							a := bad.Amendment
							a.RunID = f.anchor.String()
							raw, _ := json.Marshal(map[string]any{"items": []ScopeAmendmentItem{a}})
							return amendmentResponse(200, string(raw)), nil
						}
						return nil, nil
					}
				case "classified":
					bad.DecisionLive = false
					f.campaign(bad)
				case "list_run":
					row.RunID = uuid.NewString()
					noLookup = false
				case "list_stage":
					row.StageID = uuid.NewString()
					noLookup = false
				case "list_id":
					row.ID = uuid.NewString()
					noLookup = false
				case "decided":
					row.Status = "denied"
					noLookup = false
				case "canonical":
					for _, k := range []string{"run_id", "stage_id", "amendment_id"} {
						key[k] = "urn:uuid:" + key[k].(string)
					}
					f.hit(f.call(35), bad, false, 0)
					if f.count(peerPath(bad, "/scope-amendments")) != 1 {
						f.t.Error("did not use canonical key")
					}
					return
				default:
					value := "invalid"
					if strings.HasPrefix(mode, "zero_") {
						value = uuid.Nil.String()
					}
					key[strings.TrimPrefix(mode, "zero_")] = value
				}
				f.hit(f.call(35), want, false, 0)
				if f.count(peerPath(bad, "/stages")) != 0 || f.count(f.path("/stages")) != 0 || f.count(f.path("/scope-amendments")) != 2 {
					f.t.Fatalf("queried mismatched stage or anchor %v", f.requests)
				}
				if noLookup {
					for path := range f.counts {
						if strings.HasSuffix(path, "/scope-amendments") && path != f.path("/scope-amendments") && path != peerPath(want, "/scope-amendments") {
							f.t.Errorf("unexpected lookup %s", path)
						}
					}
				}
			})
		})
	}
}

func TestAwaitAmendment_ReadFailures(t *testing.T) {
	for _, route := range []string{"/scope-amendments", "/stages", "/v0/attention"} {
		for _, fault := range []string{"denied", "failed", "corrupt", "stall", "empty"} {
			t.Run(route+"/"+fault, func(t *testing.T) {
				bothAmendments(t, func(f *amendmentFixture) {
					bad := f.peer("running")
					for range 7 {
						f.peer("failed")
					}
					want := f.peer("running")
					if route == "/v0/attention" {
						if fault == "empty" {
							f.page = map[string]any{"items": []any{}, "degraded": []any{map[string]string{"reason": "partial"}}}
						}
						f.hook = failAmendmentRoute(route, fault)
						f.ordinary(f.call(35), "")
						if f.count(peerPath(bad, "/scope-amendments")) != 0 {
							f.t.Fatal("unreadable page used")
						}
						return
					}
					if fault == "empty" {
						id := uuid.MustParse(bad.Amendment.RunID)
						if route == "/stages" {
							delete(f.fb.stagesByRun, id)
						} else {
							delete(f.fb.amendmentsByRun, id)
						}
					}
					f.hook = failAmendmentRoute(peerPath(bad, route), fault)
					f.hit(f.call(35), want, false, faultSeconds(fault))
					if f.count(peerPath(bad, route)) != 1 || (route == "/scope-amendments" && f.count(peerPath(bad, "/stages")) != 0) {
						f.t.Fatalf("wrong peer trace %v", f.requests)
					}
				})
			})
		}
	}
}

func TestAwaitAmendment_Access(t *testing.T) {
	for _, mode := range []string{"own-failure", "bound", "401", "403-run_token_forbidden", "403-insufficient_scope", "404", "429", "418", "500", "503", "transport", "stall", "wrong", "corrupt", "omitted", "null_rows", "empty_id", "missing_items", "201", "deny_attention", "deny_list", "deny_stages"} {
		t.Run(mode, func(t *testing.T) {
			bothAmendments(t, func(f *amendmentFixture) {
				e := f.peer("running")
				campaign := f.path("/campaign-pending-amendments")
				switch mode {
				case "own-failure":
					f.seed(filing(f.anchor), "running")
					sibling := filing(uuid.New())
					f.campaign(sibling)
					f.hook = failAmendmentRoute(f.path("/scope-amendments"), "failed")
					f.hit(f.call(35), sibling, true, 0)
					return
				case "bound":
					f.r.runBoundToken = true
					f.campaign(filing(uuid.New()))
					f.ordinary(f.call(35), "")
					own := filing(f.anchor)
					f.seed(own, "running")
					f.hit(f.call(35), own, false, 0)
					if f.count(campaign) != 0 || f.count("/v0/attention") != 0 {
						f.t.Fatal("run-bound lookup escaped")
					}
					return
				}
				f.hook = func(r *http.Request, n int) (*http.Response, error) {
					if strings.HasPrefix(mode, "deny_") {
						if r.URL.Path == campaign {
							return amendmentResponse(503, "{}"), nil
						}
						path := map[string]string{"deny_attention": "/v0/attention", "deny_list": peerPath(e, "/scope-amendments"), "deny_stages": peerPath(e, "/stages")}[mode]
						return failAmendmentRoute(path, "denied")(r, n)
					}
					if r.URL.Path != campaign {
						return nil, nil
					}
					switch mode {
					case "corrupt", "stall", "transport":
						return failAmendmentRoute(campaign, mode)(r, n)
					case "wrong":
						return amendmentResponse(200, fmt.Sprintf(`{"run_id":%q,"campaign_id":null,"items":[]}`, uuid.NewString())), nil
					case "omitted":
						return amendmentResponse(200, fmt.Sprintf(`{"run_id":%q,"items":[]}`, f.anchor)), nil
					case "empty_id":
						return amendmentResponse(200, fmt.Sprintf(`{"run_id":%q,"campaign_id":"","items":[]}`, f.anchor)), nil
					case "null_rows":
						return amendmentResponse(200, fmt.Sprintf(`{"run_id":%q,"campaign_id":null,"items":[{}]}`, f.anchor)), nil
					case "missing_items":
						return amendmentResponse(200, fmt.Sprintf(`{"run_id":%q,"campaign_id":null}`, f.anchor)), nil
					case "201":
						return amendmentResponse(201, fmt.Sprintf(`{"run_id":%q,"campaign_id":null,"items":[]}`, f.anchor)), nil
					}
					var code int
					_, _ = fmt.Sscanf(mode, "%d", &code)
					return amendmentResponse(code, fmt.Sprintf(`{"error":{"code":%q}}`, strings.TrimPrefix(mode, "403-"))), nil
				}
				switch mode {
				case "500", "503", "transport", "stall":
					f.hit(f.call(90), e, false, 2*faultSeconds(mode))
				default:
					f.ordinary(f.call(35), "")
					if !strings.HasPrefix(mode, "deny_") && f.count("/v0/attention") != 0 {
						f.t.Errorf("attention contacted on %s", mode)
					}
				}
			})
		})
	}
}

type amendmentBody func([]byte) (int, error)

func (b amendmentBody) Read(p []byte) (int, error) { return b(p) }

func (amendmentBody) Close() error { return nil }

func brokenAmendmentResponse(ctx context.Context, code int, mode string) *http.Response {
	res := amendmentResponse(code, "")
	res.Body = amendmentBody(func(p []byte) (int, error) {
		switch mode {
		case "stall":
			<-ctx.Done()
			return 0, ctx.Err()
		case "partial":
			return copy(p, "{"), io.ErrUnexpectedEOF
		default:
			return 0, io.ErrClosedPipe
		}
	})
	return res
}

func TestAwaitAmendment_RefusalBody(t *testing.T) {
	for _, tc := range []struct {
		code int
		mode string
	}{{403, "broken"}, {401, "stall"}, {404, "partial"}, {503, "broken"}, {503, "stall"}, {503, "partial"}} {
		t.Run(fmt.Sprint(tc.code, tc.mode), func(t *testing.T) {
			bothAmendments(t, func(f *amendmentFixture) {
				e := f.peer("running")
				f.hook = func(r *http.Request, _ int) (*http.Response, error) {
					if r.URL.Path == f.path("/campaign-pending-amendments") {
						return brokenAmendmentResponse(r.Context(), tc.code, tc.mode), nil
					}
					return nil, nil
				}
				child, cancel := context.WithTimeout(f.t.Context(), 5*time.Second)
				page, code, err := f.r.api.readCampaignAmendments(child, f.anchor)
				cancel()
				if page != nil || code != tc.code || err == nil {
					f.t.Fatalf("body fault lost status %d %v %v", code, page, err)
				}
				if tc.code == 503 {
					f.hit(f.call(90), e, false, 2*faultSeconds(tc.mode))
				} else {
					f.ordinary(f.call(35), "")
					if f.count("/v0/attention") != 0 {
						f.t.Fatal("body failure masked refusal")
					}
				}
			})
		})
	}
}

func TestAwaitAmendment_RefusalRecovery(t *testing.T) {
	for _, mode := range []string{"transient", "omitted", "malformed", "invalid_id", "nonhex_id", "compact_id", "refresh"} {
		t.Run(mode, func(t *testing.T) {
			bothAmendments(t, func(f *amendmentFixture) {
				f.r.reviewPollInterval = 3 * time.Second
				want := f.peer("running")
				first := want
				if mode == "refresh" {
					want = f.peer("running")
				}
				badID := map[string]string{
					"invalid_id": "invalid",
					"nonhex_id":  "z" + f.cid[1:],
					"compact_id": strings.ReplaceAll(f.cid, "-", ""),
				}[mode]
				start := time.Now()
				f.hook = func(r *http.Request, n int) (*http.Response, error) {
					if r.URL.Path == "/v0/attention" && mode == "refresh" && n == 2 {
						raw, _ := json.Marshal(map[string]any{"items": []any{attentionKey(want)}})
						return amendmentResponse(200, string(raw)), nil
					}
					if r.URL.Path != f.path("/campaign-pending-amendments") {
						return nil, nil
					}
					if mode == "refresh" {
						n--
					}
					switch n {
					case 1:
						return brokenAmendmentResponse(r.Context(), 403, "partial"), nil
					case 2:
						if mode == "omitted" {
							return amendmentResponse(200, fmt.Sprintf(`{"run_id":%q,"items":[]}`, f.anchor)), nil
						}
						if mode == "malformed" {
							return amendmentResponse(200, "{"), nil
						}
						if badID != "" {
							return amendmentResponse(200, fmt.Sprintf(`{"run_id":%q,"campaign_id":%q,"items":[]}`, f.anchor, badID)), nil
						}
						return amendmentResponse(503, "{}"), nil
					case 4:
						// Only the preceding explicit null can authorize a
						// transient handoff after a refusal.
						if mode == "transient" {
							return amendmentResponse(503, "{}"), nil
						}
					case 3:
						if mode == "omitted" || mode == "malformed" || badID != "" {
							return amendmentResponse(503, "{}"), nil
						}
					}
					return nil, nil
				}
				seconds := 45.
				if mode == "transient" {
					seconds = 30
				}
				pages := 1
				if mode == "refresh" {
					seconds = 60
					pages = 2
				}
				f.hit(f.call(90), want, false, seconds)
				if f.count("/v0/attention") != pages || f.count(peerPath(first, "/scope-amendments")) != 1 {
					f.t.Fatalf("invalid recovery trace %v", f.requests)
				}
				for _, req := range f.requests {
					if req.path == "/v0/attention" && req.at.Sub(start).Seconds() != seconds && (mode != "refresh" || !req.at.Equal(start)) {
						f.t.Errorf("premature workspace access at %s", req.at.Sub(start))
					}
				}
			})
		})
	}
}

func amendmentPrecedence(f *amendmentFixture, mode string) {
	e := filing(uuid.New())
	f.campaign(e)
	switch mode {
	case "found", "complete":
		f.finish()
	case "run_terminal":
		f.fb.getResp.State = "failed"
	case "none":
		delete(f.fb.perRunAuditByRun, f.anchor)
	case "failed":
		seedReviewFailedAudit(f.fb, f.anchor, "implement_review_failed", "failed", "model", "advisory")
	case "skipped":
		seedReviewSkippedAudit(f.fb, f.anchor, "implement_review_skipped", "skipped", "advisory")
	case "stranded":
		f.fb.healthzProcessStart = time.Now().Add(time.Minute).Format(time.RFC3339Nano)
	case "campaign", "workspace", "extra_error", "extra_late":
		trigger := f.path("/campaign-pending-amendments")
		if mode == "workspace" {
			f.campaign()
			trigger = peerPath(f.peer("running"), "/stages")
		}
		f.hook = func(r *http.Request, _ int) (*http.Response, error) {
			if r.URL.Path == trigger && mode != "extra_error" {
				f.finish()
			}
			if r.URL.Path == f.path("/audit") && f.count(trigger) > 0 {
				if mode == "extra_error" {
					return amendmentResponse(500, "{}"), nil
				}
				if mode == "extra_late" && (f.verb == "audit" || r.URL.Query().Get("category") == "stage_override_retried") {
					time.Sleep(3100 * time.Millisecond)
				}
			}
			return nil, nil
		}
		got := f.call(60)
		switch mode {
		case "extra_error":
			f.hit(got, e, true, 0)
		case "extra_late":
			f.hit(got, e, true, 3.1)
		default:
			f.finished(got)
		}
		return
	}
	f.ordinary(f.call(60), mode)
	if f.count(f.path("/scope-amendments")) != 0 {
		f.t.Fatal("primary resolution started discovery")
	}
}

// The nested request has to be the final anchored query or a query *inside*
// reviewStatusFor, never the initial empty read. Observe its actual deadline
// and the ordered filters, so even a successful fallback at 30s fails.
func nestedAmendment(f *amendmentFixture, reviewCategory bool, mode string) {
	if reviewCategory {
		f.category = "implement_reviewed"
	}
	e := filing(uuid.New())
	f.campaign(e)
	if mode == "pending" {
		seedReviewStartedAudit(f.fb, f.anchor, "implement_review_started", 1, "advisory")
	}
	start := time.Now()
	var target context.Context
	var delivered bool
	var trace []string
	f.hook = func(r *http.Request, n int) (*http.Response, error) {
		if f.count(f.path("/campaign-pending-amendments")) == 0 {
			return nil, nil
		}
		if r.URL.Path == f.path("") {
			trace = append(trace, "run")
			if f.verb == "audit" {
				f.fb.getResp.State = "failed"
			}
			return nil, nil
		}
		if r.URL.Path != f.path("/audit") {
			return nil, nil
		}
		trace = append(trace, r.URL.RawQuery)
		cat := r.URL.Query().Get("category")
		if f.verb == "review" {
			if cat != "stage_override_retried" {
				return nil, nil
			}
		} else if reviewCategory && mode != "late_anchor" {
			if mode == "late" && cat != "stage_override_retried" || mode != "late" && cat != "stage_fixup_triggered" {
				return nil, nil
			}
		} else if n != 3 {
			return nil, nil
		}
		target = r.Context()
		switch mode {
		case "stall":
			<-target.Done()
			return nil, target.Err()
		case "deadline":
			return nil, context.DeadlineExceeded
		case "body":
			return brokenAmendmentResponse(target, 200, "partial"), nil
		case "found":
			f.finish()
		case "late", "late_anchor":
			res := amendmentResponse(200, "")
			res.Body = amendmentBody(func(p []byte) (int, error) {
				time.Sleep(3100 * time.Millisecond)
				delivered = true
				return copy(p, `{"items":[]}`), io.EOF
			})
			return res, nil
		}
		return nil, nil
	}
	got := f.call(60)
	expected := []string{"category=" + f.category + "&limit=1&since_sequence=7", "run", "category=" + f.category + "&limit=1&since_sequence=7"}
	if f.verb == "review" {
		expected = nil
	}
	if reviewCategory && mode != "late_anchor" || f.verb == "review" {
		for _, cat := range []string{"stage_fixup_triggered", "implement_reviewed", "implement_review_skipped", "implement_review_failed", "implement_review_started", "stage_retried", "stage_override_retried"} {
			expected = append(expected, "category="+cat+"&limit=50")
			if f.verb == "audit" && mode != "pending" && mode != "terminal" && mode != "late" {
				break
			}
		}
	}
	// The first 60s call uses the short client (30s). The advisory
	// deadline is then derived from the outer wait, not that client.
	if f.requests[0].deadline.Sub(start) != 30*time.Second {
		f.t.Fatal("unexpected short client deadline")
	}
	if target == nil || !reflect.DeepEqual(trace, expected) {
		f.t.Fatalf("nested trace %q want %q", trace, expected)
	}
	deadline, _ := target.Deadline()
	if deadline.Sub(start) != 3*time.Second || f.t.Context().Err() != nil || time.Since(start) >= 60*time.Second {
		f.t.Fatalf("nested deadline %v elapsed %v", deadline.Sub(start), time.Since(start))
	}
	seconds := 0.
	switch mode {
	case "found":
		f.finished(got)
		return
	case "terminal":
		f.ordinary(got, "run_terminal")
		return
	case "stall":
		seconds = 3
		if target.Err() != context.DeadlineExceeded {
			f.t.Errorf("child did not expire: %v", target.Err())
		}
	case "late", "late_anchor":
		seconds = 3.1
		if !delivered {
			f.t.Fatal("valid late body not delivered")
		}
	}
	f.hit(got, e, true, seconds)
}

func TestAwaitAmendment_BackstopFailureKeepsPolling(t *testing.T) {
	for _, category := range []string{"slices_integrated", "implement_reviewed"} {
		t.Run(category, func(t *testing.T) {
			withAmendment(t, "audit", func(f *amendmentFixture) {
				f.category = category
				f.fb.getResp.State = "failed"
				f.r.reviewPollInterval = 3 * time.Second
				f.hook = func(r *http.Request, n int) (*http.Response, error) {
					if r.URL.Path == f.path("/audit") && ((category == "slices_integrated" && n%2 == 0) || r.URL.Query().Get("category") == "stage_fixup_triggered") {
						return amendmentResponse(500, "{}"), nil
					}
					return nil, nil
				}
				got := f.call(10)
				f.ordinary(got, "timeout")
				if got["waited_seconds"] != 10. || f.count(f.path("")) != 4 {
					f.t.Errorf("abandoned polling %v %v", got, f.requests)
				}
			})
		})
	}
}

func TestAwaitAmendment_SlowPriority(t *testing.T) {
	for _, mode := range []string{"own", "campaign", "chain", "own_stall", "stage_stall", "campaign_stall", "midpoll"} {
		t.Run(mode, func(t *testing.T) {
			bothAmendments(t, func(f *amendmentFixture) {
				list, stages, campaign := f.path("/scope-amendments"), f.path("/stages"), f.path("/campaign-pending-amendments")
				e := filing(uuid.New())
				seconds := 7.
				order := []string{list, campaign}
				switch mode {
				case "own":
					e = filing(f.anchor)
					f.seed(e, "running")
					order = []string{list, stages}
				case "chain", "stage_stall":
					f.seed(filing(f.anchor), "failed")
					order = []string{list, stages, campaign}
					seconds = 10.5
				case "campaign_stall":
					e = f.peer("running")
					order = []string{list, campaign, "/v0/attention", peerPath(e, "/scope-amendments"), peerPath(e, "/stages"), list, campaign}
					seconds = 10
				case "midpoll":
					f.r.reviewPollInterval = 3 * time.Second
					seconds = 22
					order = []string{list, campaign, "/v0/attention", list, campaign}
				}
				if mode == "stage_stall" || mode == "own_stall" {
					seconds = 5
				}
				if mode != "own" && mode != "campaign_stall" {
					f.campaign(e)
				}
				f.hook = func(r *http.Request, n int) (*http.Response, error) {
					path := r.URL.Path
					if path != list && path != stages && path != campaign {
						return nil, nil
					}
					switch mode {
					case "own_stall":
						return failAmendmentRoute(list, "stall")(r, n)
					case "stage_stall":
						return failAmendmentRoute(stages, "stall")(r, n)
					case "campaign_stall":
						return failAmendmentRoute(campaign, "stall")(r, n)
					case "midpoll":
						if n%2 == 1 {
							if path == campaign {
								return amendmentResponse(200, fmt.Sprintf(`{"run_id":%q,"campaign_id":null,"items":[]}`, f.anchor)), nil
							}
							return nil, nil
						}
					}
					time.Sleep(3500 * time.Millisecond)
					return nil, nil
				}
				for range 2 {
					offset := len(f.requests)
					f.hit(f.call(90), e, mode != "own" && mode != "campaign_stall", seconds)
					var got []string
					for _, req := range f.requests[offset:] {
						if strings.HasSuffix(req.path, "amendments") || strings.HasSuffix(req.path, "/stages") || req.path == "/v0/attention" {
							got = append(got, req.path)
						}
					}
					if !reflect.DeepEqual(got, order) {
						f.t.Fatalf("priority order %v want %v", got, order)
					}
				}
			})
		})
	}
}

func TestAwaitAmendment_WorkspaceProgress(t *testing.T) {
	bothAmendments(t, func(f *amendmentFixture) {
		f.page["degraded"] = []any{map[string]string{"reason": "partial"}}
		f.page["truncated"] = true
		f.heartbeat = true
		waits := map[string]bool{}
		slow := map[string]bool{f.path("/scope-amendments"): true, f.path("/campaign-pending-amendments"): true}
		for range 8 {
			for i := range 8 {
				e := f.peer("failed")
				switch i {
				case 0:
					waits[peerPath(e, "/scope-amendments")] = true
				case 1:
					slow[peerPath(e, "/scope-amendments")] = true
					waits[peerPath(e, "/stages")] = true
				case 2:
					f.fb.amendmentsByRun[uuid.MustParse(e.Amendment.RunID)][0].ID = uuid.NewString()
				}
			}
		}
		want := f.peer("running")
		slow[peerPath(want, "/scope-amendments")] = true
		slow[peerPath(want, "/stages")] = true
		f.hook = func(r *http.Request, _ int) (*http.Response, error) {
			path := r.URL.Path
			switch {
			case path == "/v0/attention":
				time.Sleep(4 * time.Second)
			case waits[path]:
				<-r.Context().Done()
				return nil, r.Context().Err()
			case slow[path]:
				time.Sleep(3500 * time.Millisecond)
			}
			return nil, nil
		}
		for i, tick := range []time.Duration{3 * time.Second, time.Hour} {
			f.r.reviewPollInterval = tick
			// 7s initial priority + 4s page + 8 x 8.5s batches + 4 x 7s
			// periodic checks + 7s tail + 7s handoff. No additional tick.
			f.hit(f.call(360), want, false, 121)
			synctest.Wait()
			if f.progress.Load() != 40 || f.count(f.path("")) != 42+2*i || f.count("/v0/attention") != i+1 || f.count(f.path("/campaign-pending-amendments")) != 6*(i+1) {
				f.t.Fatalf("restart or starved ticks: %d progress, reads %v", f.progress.Load(), f.counts)
			}
			for path, n := range f.counts {
				if strings.HasPrefix(path, "/v0/runs/") && !strings.HasPrefix(path, f.path("")) && n != i+1 {
					f.t.Errorf("repeated peer lookup %s count %d", path, n)
				}
			}
		}
	})
	for _, mode := range []string{"reverse", "interleaved", "cancel_later"} {
		t.Run(mode, func(t *testing.T) {
			bothAmendments(t, func(f *amendmentFixture) {
				first := f.peer("running")
				second := f.peer("running")
				if mode == "interleaved" {
					f.fb.stagesByRun[uuid.MustParse(first.Amendment.RunID)][0].State = "failed"
					third := filing(uuid.MustParse(first.Amendment.RunID))
					f.seed(third, "running")
					f.page["items"] = append(f.page["items"].([]any), attentionKey(third))
					f.hit(f.call(60), second, false, 0)
					if f.count(peerPath(first, "/scope-amendments")) != 1 {
						f.t.Fatal("repeated interleaved read")
					}
					return
				}
				started := make(chan struct{})
				var stopped atomic.Bool
				f.hook = func(r *http.Request, _ int) (*http.Response, error) {
					switch r.URL.Path {
					case peerPath(first, "/scope-amendments"):
						<-started
						if mode == "reverse" {
							time.Sleep(2 * time.Second)
						}
					case peerPath(second, "/scope-amendments"):
						close(started)
						if mode == "cancel_later" {
							<-r.Context().Done()
							stopped.Store(true)
							return nil, r.Context().Err()
						}
					}
					return nil, nil
				}
				seconds := 2.
				if mode == "cancel_later" {
					seconds = 0
				}
				f.hit(f.call(60), first, false, seconds)
				if mode == "cancel_later" && !stopped.Load() {
					f.t.Fatal("later reader not cancelled")
				}
			})
		})
	}
}

func TestAwaitAmendment_LoadAndCadence(t *testing.T) {
	t.Run("full", func(t *testing.T) {
		bothAmendments(t, func(f *amendmentFixture) {
			f.seed(filing(f.anchor), "failed")
			for range 100 {
				id := uuid.New()
				for range 5 {
					e := filing(id)
					f.seed(e, "failed")
					f.page["items"] = append(f.page["items"].([]any), attentionKey(e))
				}
			}
			f.hook = func(r *http.Request, _ int) (*http.Response, error) {
				if strings.HasSuffix(r.URL.Path, "/scope-amendments") && r.URL.Path != f.path("/scope-amendments") {
					time.Sleep(time.Second)
				}
				return nil, nil
			}
			start := time.Now()
			f.ordinary(f.call(90), "")
			advisory := 0
			batches := map[time.Duration]int{}
			for _, req := range f.requests {
				if req.path == "/v0/attention" || strings.HasSuffix(req.path, "amendments") || strings.HasSuffix(req.path, "/stages") {
					advisory++
				}
				if strings.HasSuffix(req.path, "/scope-amendments") && req.path != f.path("/scope-amendments") {
					batches[req.at.Sub(start)]++
					if f.count(req.path) != 1 || f.count(strings.TrimSuffix(req.path, "scope-amendments")+"stages") != 1 {
						f.t.Fatal("ungrouped reads", req.path)
					}
				}
			}
			if f.peak != 8 || f.active != 0 || advisory != 204 || advisory > 243 || len(batches) != 13 || f.count("/v0/attention") != 1 {
				f.t.Fatalf("peak %d active %d requests %d batch starts %v", f.peak, f.active, advisory, batches)
			}
		})
	})
	for _, fault := range []string{"empty", "failed"} {
		t.Run(fault, func(t *testing.T) {
			bothAmendments(t, func(f *amendmentFixture) {
				f.r.reviewPollInterval = 3 * time.Second
				f.hook = func(r *http.Request, n int) (*http.Response, error) {
					if r.URL.Path == "/v0/attention" {
						time.Sleep(4 * time.Second)
						return failAmendmentRoute(r.URL.Path, fault)(r, n)
					}
					return nil, nil
				}
				start := time.Now()
				f.ordinary(f.call(73), "")
				f.ordinary(f.call(10), "")
				var priority, workspace []float64
				for _, req := range f.requests {
					switch req.path {
					case f.path("/scope-amendments"):
						priority = append(priority, req.at.Sub(start).Seconds())
					case "/v0/attention":
						workspace = append(workspace, req.at.Sub(start).Seconds())
					}
				}
				if !reflect.DeepEqual(priority, []float64{0, 21, 36, 51, 66, 73}) || !reflect.DeepEqual(workspace, []float64{0, 66, 73}) {
					f.t.Errorf("priority %v workspace %v", priority, workspace)
				}
			})
		})
	}
}

func TestAwaitAmendment_WorkspacePriority(t *testing.T) {
	for _, mode := range []string{"own", "sibling", "settled", "interleaved", "periodic"} {
		t.Run(mode, func(t *testing.T) {
			bothAmendments(t, func(f *amendmentFixture) {
				if mode == "periodic" {
					for range 16 {
						f.peer("failed")
					}
				}
				first := f.peer("running")
				second := f.peer("running")
				sibling := filing(uuid.New())
				own := filing(f.anchor)
				if mode == "interleaved" {
					id := uuid.MustParse(first.Amendment.RunID)
					extra := filing(id)
					f.seed(extra, "failed")
					// Cache A's result in the first batch. Reclassify its
					// second key while validating a different run in batch two.
					f.page["items"] = []any{attentionKey(extra)}
					for range 7 {
						f.peer("failed")
					}
					f.peer("failed")
					f.page["items"] = append(f.page["items"].([]any), attentionKey(first), attentionKey(second))
				}
				if mode == "own" {
					f.fb.amendmentsFlip = func(id uuid.UUID, n int) {
						if id == f.anchor && n == 2 {
							f.seed(own, "running")
						}
					}
				}
				f.fb.campaignAmendmentsFunc = func(id uuid.UUID, n int) (runCampaignPendingAmendments, bool) {
					if n == 1 {
						return runCampaignPendingAmendments{}, false
					}
					entry := sibling
					if mode == "settled" || mode == "interleaved" {
						entry = first
						entry.DecisionLive = false
					}
					return runCampaignPendingAmendments{RunID: id.String(), CampaignID: &f.cid, Items: []campaignPendingAmendment{entry}}, true
				}
				switch mode {
				case "own":
					f.hit(f.call(60), own, false, 0)
				case "sibling":
					f.hit(f.call(60), sibling, true, 0)
				case "periodic":
					f.hook = func(r *http.Request, _ int) (*http.Response, error) {
						if !strings.HasPrefix(r.URL.Path, f.path("")) && r.URL.Path != "/healthz" && r.URL.Path != "/v0/attention" {
							time.Sleep(4 * time.Second)
						}
						return nil, nil
					}
					f.hit(f.call(90), sibling, true, 16)
					if f.count(peerPath(first, "/scope-amendments")) != 0 {
						f.t.Fatal("walked past priority refresh")
					}
				default:
					f.hit(f.call(60), second, false, 0)
				}
				if mode == "interleaved" && f.count(peerPath(first, "/scope-amendments")) != 1 {
					f.t.Fatal("re-fetched cached peer")
				}
				if f.count("/v0/attention") != 1 || f.count(f.path("/scope-amendments")) != 2 {
					f.t.Fatal("wrong refresh count", f.counts)
				}
			})
		})
	}
}

func (f *amendmentFixture) direct(ctx context.Context, seconds int) (string, error) {
	if f.verb == "audit" {
		_, out, err := f.r.awaitAudit(ctx, nil, AwaitAuditInput{RunID: f.anchor.String(), Category: f.category, SinceSequence: 7, TimeoutSeconds: seconds})
		return out.Status, err
	}
	_, out, err := f.r.awaitReview(ctx, nil, AwaitReviewInput{RunID: f.anchor.String(), Stage: "implement", TimeoutSeconds: seconds})
	return out.Status, err
}

func (f *amendmentFixture) timeoutStatus() string {
	if f.verb == "audit" {
		return "timeout"
	}
	return "pending"
}

func TestAwaitAmendment_Deadline(t *testing.T) {
	for _, mode := range []string{"fast", "tick", "parent", "own", "stage", "campaign", "attention", "long_attention", "peer", "peer_stage", "short", "short_final", "final", "late_list", "late_stage", "late_attention"} {
		t.Run(mode, func(t *testing.T) {
			bothAmendments(t, func(f *amendmentFixture) {
				seconds := 24
				if mode == "short" || mode == "short_final" {
					seconds = 6
				}
				if mode == "parent" || mode == "long_attention" {
					seconds = 90
				}
				start := time.Now()
				campaign := f.path("/campaign-pending-amendments")
				target := f.path("/audit")
				want := filing(uuid.New())
				bound := 5 * time.Second
				var observed time.Duration
				switch mode {
				case "fast", "parent":
					bound = 24 * time.Second
				case "tick":
					f.r.reviewPollInterval = 3 * time.Second
					bound = 19 * time.Second
				case "own", "late_list", "short":
					f.seed(filing(f.anchor), "running")
					f.campaign(want)
					target = f.path("/scope-amendments")
					if mode == "short" {
						bound = 2 * time.Second
					}
				case "stage", "late_stage":
					f.seed(filing(f.anchor), "running")
					f.campaign(want)
					target = f.path("/stages")
				case "campaign":
					target = campaign
					want = f.peer("running")
				case "attention", "long_attention", "late_attention":
					target = "/v0/attention"
					bound = 8 * time.Second
					if mode == "long_attention" {
						bound = 10 * time.Second
					}
					f.peer("running")
				case "peer", "peer_stage":
					e := f.peer("running")
					target = peerPath(e, "/scope-amendments")
					if mode == "peer_stage" {
						target = peerPath(e, "/stages")
					}
					want = f.peer("running")
				case "final", "short_final":
					f.campaign(want)
					bound = 3 * time.Second
					if mode == "short_final" {
						bound = 2 * time.Second
					}
				}
				var blocked atomic.Bool
				f.hook = func(r *http.Request, n int) (*http.Response, error) {
					if r.URL.Path != target {
						return nil, nil
					}
					if mode == "tick" || mode == "final" || mode == "short_final" {
						if n == 1 {
							time.Sleep(2 * time.Second)
						}
						if f.count(f.path("/scope-amendments")) == 0 {
							return nil, nil
						}
					}
					if !blocked.CompareAndSwap(false, true) {
						return nil, nil
					}
					d, _ := r.Context().Deadline()
					observed = time.Until(d)
					if strings.HasPrefix(mode, "late_") {
						time.Sleep(bound + time.Millisecond)
						return nil, nil
					}
					<-r.Context().Done()
					return nil, r.Context().Err()
				}
				if mode == "parent" {
					ctx, cancel := context.WithTimeout(f.t.Context(), 24*time.Second)
					defer cancel()
					status, err := f.direct(ctx, seconds)
					if err != nil || status != f.timeoutStatus() {
						f.t.Fatalf("parent expiry %s %v", status, err)
					}
				} else {
					got := f.call(seconds)
					switch mode {
					case "fast", "tick", "attention", "long_attention", "late_attention":
						f.ordinary(got, "")
					case "peer", "peer_stage", "campaign":
						f.hit(got, want, false, 5)
					case "final", "short_final":
						f.hit(got, want, true, 2+bound.Seconds())
					case "late_list", "late_stage":
						f.hit(got, want, true, 5.001)
					default:
						f.hit(got, want, true, bound.Seconds())
					}
				}
				if !blocked.Load() || observed != bound {
					f.t.Errorf("%s deadline %v want %v", target, observed, bound)
				}
				if (mode == "fast" || mode == "tick" || mode == "parent") && time.Since(start) != 24*time.Second {
					f.t.Errorf("reset primary clock %v", time.Since(start))
				}
			})
		})
	}
}

func TestAwaitAmendment_Cancel(t *testing.T) {
	for _, source := range []string{"attention", "batch"} {
		for _, mode := range []string{"success", "error", "cancel", "expiry"} {
			t.Run(source+"/"+mode, func(t *testing.T) {
				bothAmendments(t, func(f *amendmentFixture) {
					f.r.reviewPollInterval = time.Second
					ctx, cancel := context.WithCancel(f.t.Context())
					defer cancel()
					path := "/v0/attention"
					if source == "batch" {
						path = peerPath(f.peer("running"), "/scope-amendments")
					}
					var started, stopped, exited atomic.Bool
					hold := make(chan struct{})
					var release sync.Once
					unblock := func() { release.Do(func() { close(hold) }) }
					defer unblock()
					f.hook = func(r *http.Request, _ int) (*http.Response, error) {
						if r.URL.Path == path {
							started.Store(true)
							<-r.Context().Done()
							stopped.Store(true)
							<-hold
							exited.Store(true)
							return nil, r.Context().Err()
						}
						if started.Load() && r.URL.Path == f.path("/audit") && mode == "error" {
							return amendmentResponse(500, "{}"), nil
						}
						return nil, nil
					}
					done := make(chan struct{})
					var status string
					var err error
					go func() { defer close(done); status, err = f.direct(ctx, 30) }()
					synctest.Wait()
					if !started.Load() {
						f.t.Fatal("worker did not start")
					}
					switch mode {
					case "success":
						f.finish()
						time.Sleep(time.Second)
					case "error":
						time.Sleep(time.Second)
					case "cancel":
						cancel()
					case "expiry":
						time.Sleep(30 * time.Second)
					}
					synctest.Wait()
					if !stopped.Load() {
						f.t.Error("handler did not cancel reader")
					}
					select {
					case <-done:
						f.t.Error("returned before reader cleanup")
					default:
					}
					unblock()
					<-done
					if !exited.Load() || f.active != 0 {
						f.t.Fatal("worker left active")
					}
					if mode == "error" {
						if err == nil || !strings.Contains(err.Error(), "poll") {
							f.t.Errorf("lost primary error %v", err)
						}
					} else {
						want := f.timeoutStatus()
						if mode == "success" {
							want = "found"
							if f.verb == "review" {
								want = "complete"
							}
						}
						if status != want || err != nil {
							f.t.Errorf("returned %s %v want %s", status, err, want)
						}
					}
				})
			})
		}
	}
	for _, mode := range []string{"cancel", "expiry"} {
		t.Run("late_"+mode, func(t *testing.T) {
			bothAmendments(t, func(f *amendmentFixture) {
				f.campaign(filing(uuid.New()))
				ctx, cancel := context.WithCancel(f.t.Context())
				defer cancel()
				var late atomic.Bool
				f.hook = func(r *http.Request, _ int) (*http.Response, error) {
					if late.Load() {
						f.t.Errorf("request after expiry %s", r.URL)
					}
					if r.URL.Path == f.path("/audit") && f.count(f.path("/campaign-pending-amendments")) > 0 {
						if mode == "cancel" {
							cancel()
						} else {
							time.Sleep(7 * time.Second)
						}
						late.Store(true)
						return nil, context.DeadlineExceeded
					}
					return nil, nil
				}
				status, err := f.direct(ctx, 6)
				if !late.Load() || status != f.timeoutStatus() || err != nil {
					f.t.Errorf("late result %s %v", status, err)
				}
			})
		})
	}
}

func TestAwaitAmendment_ToolDescriptions(t *testing.T) {
	withAmendment(t, "audit", func(f *amendmentFixture) {
		result, err := f.session.ListTools(f.t.Context(), nil)
		if err != nil {
			f.t.Fatal(err)
		}
		if len(result.Tools) != 2 {
			f.t.Fatalf("tool count %d", len(result.Tools))
		}
		for _, tool := range result.Tools {
			for _, term := range []string{"amendment_pending", "fishhawk_decide_scope_amendment", "filing run", "re-arm", "workspace", "campaign"} {
				if !strings.Contains(tool.Description, term) {
					f.t.Errorf("%s missing %s: update await tools, onboarding.go, runbook.md, both MCP READMEs, runner README and driving-a-run.md", tool.Name, term)
				}
			}
			raw, err := json.Marshal(tool.OutputSchema)
			if err != nil {
				f.t.Fatal(err)
			}
			var schema struct {
				Properties map[string]struct {
					Description string `json:"description"`
				} `json:"properties"`
				Required []string `json:"required"`
			}
			if err := json.Unmarshal(raw, &schema); err != nil {
				f.t.Fatal(err)
			}
			if !strings.Contains(schema.Properties["status"].Description, "amendment_pending") {
				f.t.Errorf("%s missing release status", tool.Name)
			}
			for _, field := range []string{"pending_amendment", "pending_amendment_run_id", "pending_amendment_campaign_id", "pending_amendment_issue_ref", "next_step"} {
				if schema.Properties[field].Description == "" || slices.Contains(schema.Required, field) {
					f.t.Errorf("%s missing optional %s", tool.Name, field)
				}
			}
		}
	})
}

// Exercise a transport finishing after the clock boundary but before
// cancellation notification. A check of Err alone accepts the late result.
type delayedWaitDeadline struct {
	context.Context
	at time.Time
}

func (d delayedWaitDeadline) Deadline() (time.Time, bool) { return d.at, true }

func TestAwaitAmendment_AbsoluteExpiry(t *testing.T) {
	bothAmendments(t, func(f *amendmentFixture) {
		f.finish()
		ctx := delayedWaitDeadline{Context: f.t.Context(), at: time.Now().Add(time.Second)}
		f.hook = func(r *http.Request, n int) (*http.Response, error) {
			if n == 1 && r.URL.Path == f.path("/audit") {
				time.Sleep(2 * time.Second)
			}
			return nil, nil
		}
		status, err := f.direct(ctx, 60)
		if ctx.Err() != nil || status != f.timeoutStatus() || err != nil {
			f.t.Errorf("accepted late result before timer delivery: %s %v", status, err)
		}
	})
}

func TestAwaitAmendment_CancelBetweenReads(t *testing.T) {
	for _, route := range []string{"/scope-amendments", "/campaign-pending-amendments"} {
		t.Run(route, func(t *testing.T) {
			bothAmendments(t, func(f *amendmentFixture) {
				ctx, cancel := context.WithCancel(f.t.Context())
				defer cancel()
				f.peer("running")
				f.hook = func(r *http.Request, _ int) (*http.Response, error) {
					if ctx.Err() != nil {
						f.t.Errorf("new read after cancellation: %s", r.URL.Path)
					}
					if r.URL.Path == f.path(route) {
						cancel()
						return nil, context.Canceled
					}
					return nil, nil
				}
				status, err := f.direct(ctx, 60)
				if ctx.Err() == nil || status != f.timeoutStatus() || err != nil {
					f.t.Errorf("cancel between reads: %s %v", status, err)
				}
			})
		})
	}
}

// Hold the tick primary read while discovery publishes its buffered hit.
// The caller cancels or expires before the handler can consume that hit.
func TestAwaitAmendment_BufferedHit(t *testing.T) {
	for _, mode := range []string{"expiry", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			bothAmendments(t, func(f *amendmentFixture) {
				f.r.reviewPollInterval = time.Second
				f.campaign(filing(uuid.New()))
				ctx, cancel := context.WithCancel(f.t.Context())
				defer cancel()
				tick, release := make(chan struct{}), make(chan struct{})
				var started atomic.Bool
				f.hook = func(r *http.Request, _ int) (*http.Response, error) {
					switch r.URL.Path {
					case f.path("/campaign-pending-amendments"):
						started.Store(true)
						<-tick
					case f.path("/audit"):
						if started.CompareAndSwap(true, false) {
							close(tick)
							<-release
							return nil, context.Canceled
						}
					}
					return nil, nil
				}
				var status string
				var err error
				done := make(chan struct{})
				go func() { defer close(done); status, err = f.direct(ctx, 12) }()
				synctest.Wait()
				time.Sleep(time.Second)
				synctest.Wait()
				before := len(f.requests)
				if mode == "cancel" {
					cancel()
				} else {
					time.Sleep(12 * time.Second)
				}
				close(release)
				<-done
				if f.count(f.path("/campaign-pending-amendments")) != 1 || err != nil || status != f.timeoutStatus() || len(f.requests) != before {
					f.t.Errorf("buffered release %s %v, reads %d -> %d", status, err, before, len(f.requests))
				}
			})
		})
	}
}

// A refresh in the first batch can classify the only apparent hit in
// the next one. A known settled ID must not trigger another handoff.
func TestAwaitAmendment_PriorClassification(t *testing.T) {
	bothAmendments(t, func(f *amendmentFixture) {
		first := f.peer("running")
		for range 7 {
			f.peer("failed")
		}
		last := f.peer("running")
		first.DecisionLive, last.DecisionLive = false, false
		f.fb.campaignAmendmentsFunc = func(id uuid.UUID, n int) (runCampaignPendingAmendments, bool) {
			if n == 1 {
				return runCampaignPendingAmendments{}, false
			}
			return runCampaignPendingAmendments{RunID: id.String(), CampaignID: &f.cid, Items: []campaignPendingAmendment{first, last}}, true
		}
		f.ordinary(f.call(60), "")
		if n := f.count(f.path("/campaign-pending-amendments")); n != 2 {
			f.t.Errorf("settled key caused %d priority checks, want 2", n)
		}
	})
}
