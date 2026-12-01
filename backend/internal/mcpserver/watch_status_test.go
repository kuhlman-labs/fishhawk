package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/kuhlman-labs/fishhawk/backend/internal/apitoken"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/campaign"
	"github.com/kuhlman-labs/fishhawk/backend/internal/concurrency"
	"github.com/kuhlman-labs/fishhawk/backend/internal/dispatcherheartbeat"
	"github.com/kuhlman-labs/fishhawk/backend/internal/hostdispatcher"
	"github.com/kuhlman-labs/fishhawk/backend/internal/mergequeue"
	runpkg "github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/scopeamendment"
	"github.com/kuhlman-labs/fishhawk/backend/internal/server"
)

// The watch-status wire fakes (K12: defined here, no existing stub edited).
// Each serves seeded rows for one source of the REAL server.New read.

const (
	wsmRepo   = "acme/widgets"
	wsmAcct   = "00000000-0000-0000-0000-0000000000bb"
	wsmBearer = "fhk_watch_status_wire"
)

type wsmRunRepo struct {
	runpkg.BaseFake
	mu      sync.Mutex
	runs    map[uuid.UUID]*runpkg.Run
	stages  map[uuid.UUID][]*runpkg.Stage
	listErr error
}

func (f *wsmRunRepo) GetRun(_ context.Context, id uuid.UUID) (*runpkg.Run, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, ok := f.runs[id]
	if !ok {
		return nil, runpkg.ErrNotFound
	}
	cp := *r
	return &cp, nil
}

func (f *wsmRunRepo) ListRuns(_ context.Context, flt runpkg.ListRunsFilter) ([]*runpkg.Run, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []*runpkg.Run
	for _, r := range f.runs {
		switch {
		case flt.Repo != "" && r.Repo != flt.Repo,
			flt.State != "" && string(r.State) != flt.State,
			flt.ParentRunID != nil && (r.ParentRunID == nil || *r.ParentRunID != *flt.ParentRunID),
			flt.DecomposedFrom != nil && (r.DecomposedFrom == nil || *r.DecomposedFrom != *flt.DecomposedFrom),
			flt.AccountID != "" && r.AccountID != "" && r.AccountID != flt.AccountID:
			continue
		}
		cp := *r
		out = append(out, &cp)
	}
	return out, nil
}

func (f *wsmRunRepo) ListStagesForRun(_ context.Context, id uuid.UUID) ([]*runpkg.Stage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]*runpkg.Stage(nil), f.stages[id]...), nil
}

func (f *wsmRunRepo) GetStage(_ context.Context, id uuid.UUID) (*runpkg.Stage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, sts := range f.stages {
		for _, st := range sts {
			if st.ID == id {
				return st, nil
			}
		}
	}
	return nil, runpkg.ErrNotFound
}

type wsmCampaignRepo struct {
	campaign.BaseFake
	camps    []*campaign.Campaign
	accounts map[uuid.UUID]string
	items    map[uuid.UUID][]*campaign.Item
	holds    map[uuid.UUID]*campaign.DispatchHold
}

func (f *wsmCampaignRepo) ListCampaigns(_ context.Context, flt campaign.ListCampaignsFilter) ([]*campaign.Campaign, error) {
	var out []*campaign.Campaign
	for _, c := range f.camps {
		if (flt.Repo == "" || c.Repo == flt.Repo) && (flt.State == "" || string(c.State) == flt.State) {
			out = append(out, c)
		}
	}
	return out, nil
}

func (f *wsmCampaignRepo) GetCampaignAccountID(_ context.Context, id uuid.UUID) (string, error) {
	return f.accounts[id], nil
}

func (f *wsmCampaignRepo) ListCampaignItemsForCampaign(_ context.Context, id uuid.UUID) ([]*campaign.Item, error) {
	return f.items[id], nil
}

func (f *wsmCampaignRepo) GetDispatchHold(_ context.Context, id uuid.UUID) (*campaign.DispatchHold, error) {
	return f.holds[id], nil
}

type wsmAudit struct {
	audit.BaseFake
	rows map[uuid.UUID]map[string][]*audit.Entry
}

func (a *wsmAudit) ListForRunByCategory(_ context.Context, id uuid.UUID, cat string) ([]*audit.Entry, error) {
	return a.rows[id][cat], nil
}

type wsmConc struct {
	concurrency.Store
	rows map[uuid.UUID]concurrency.Status
}

func (c *wsmConc) StatusForStages(_ context.Context, ids []uuid.UUID) (map[uuid.UUID]concurrency.Status, error) {
	out := map[uuid.UUID]concurrency.Status{}
	for _, id := range ids {
		if st, ok := c.rows[id]; ok {
			out[id] = st
		}
	}
	return out, nil
}

type wsmHeartbeats struct{ recs []dispatcherheartbeat.Record }

func (h *wsmHeartbeats) Upsert(context.Context, dispatcherheartbeat.Record) error { return nil }
func (h *wsmHeartbeats) Get(context.Context, string, string) (dispatcherheartbeat.Record, bool, error) {
	return dispatcherheartbeat.Record{}, false, nil
}
func (h *wsmHeartbeats) List(_ context.Context, acct string, _ int) ([]dispatcherheartbeat.Record, error) {
	var out []dispatcherheartbeat.Record
	for _, r := range h.recs {
		if acct == "" || r.AccountID == "" || r.AccountID == acct {
			out = append(out, r)
		}
	}
	return out, nil
}

// wsmQueue serves seeded bases, entries and ejections; it implements
// mergequeue.EjectionReader so ejections[] is populated.
type wsmQueue struct {
	mergequeue.Store
	bases     []mergequeue.Base
	entries   map[mergequeue.Base][]mergequeue.Entry
	ejections map[mergequeue.Base][]mergequeue.Entry
}

func (q *wsmQueue) ActiveBases(context.Context) ([]mergequeue.Base, error) { return q.bases, nil }
func (q *wsmQueue) ListForBase(_ context.Context, b mergequeue.Base) ([]mergequeue.Entry, error) {
	return q.entries[b], nil
}
func (q *wsmQueue) RecentLineTurns(context.Context, mergequeue.Base, int) ([]time.Duration, error) {
	return []time.Duration{10 * time.Minute}, nil
}
func (q *wsmQueue) MergeDispatch(context.Context, uuid.UUID) (mergequeue.DispatchClaim, bool, error) {
	return mergequeue.DispatchClaim{}, false, nil
}
func (q *wsmQueue) LatestForRun(context.Context, uuid.UUID) (mergequeue.Entry, bool, error) {
	return mergequeue.Entry{}, false, nil
}
func (q *wsmQueue) UnresolvedEjections(_ context.Context, b mergequeue.Base, _ int) ([]mergequeue.Entry, error) {
	return q.ejections[b], nil
}

type wsmAmendments struct {
	scopeamendment.Repository
	rows []*scopeamendment.Amendment
}

func (r *wsmAmendments) ListByRun(_ context.Context, id uuid.UUID) ([]*scopeamendment.Amendment, error) {
	var out []*scopeamendment.Amendment
	for _, a := range r.rows {
		if a.RunID == id {
			out = append(out, a)
		}
	}
	return out, nil
}

// wsmBodyRecorder tees every watch-status response body the server writes,
// so the test compares the MCP output against the exact REST body the tool
// consumed (a second GET would differ in generated_at and the age fields).
type wsmBodyRecorder struct {
	mu   sync.Mutex
	last []byte
	hits atomic.Int64
}

type wsmTee struct {
	http.ResponseWriter
	buf *bytes.Buffer
}

func (t wsmTee) Write(p []byte) (int, error) {
	t.buf.Write(p)
	return t.ResponseWriter.Write(p)
}

func (rec *wsmBodyRecorder) wrap(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.hits.Add(1)
		if !strings.HasSuffix(r.URL.Path, "/watch-status") {
			h.ServeHTTP(w, r)
			return
		}
		buf := &bytes.Buffer{}
		h.ServeHTTP(wsmTee{ResponseWriter: w, buf: buf}, r)
		rec.mu.Lock()
		rec.last = buf.Bytes()
		rec.mu.Unlock()
	})
}

type wsmWorld struct {
	runs  *wsmRunRepo
	camps *wsmCampaignRepo
	aud   *wsmAudit
	conc  *wsmConc
	hb    *wsmHeartbeats
	queue *wsmQueue
	sar   *wsmAmendments
	ids   map[string]string
}

// seedWatchWorld populates EVERY watch-status section relative to now: an
// untenanted spawnable run quiet for 30 minutes (stranded), a spawnable run
// in the caller's account behind its paused dispatcher (dispatcher-blocked),
// a held run holding a slot shared with a foreign holder (redacted) and
// carrying a dispatch hold and a pending amendment, a queued waiter, a live
// verifying queue head with a pending pass stage (verify_not_dispatched), a
// held entry with an ETA, an ejection, two heartbeats (one with a refusal)
// and a campaign whose items carry awaiting, plan_gate and pause_reason, a
// hotfix hold and campaign pending amendments.
func seedWatchWorld(now time.Time) *wsmWorld {
	w := &wsmWorld{
		runs:  &wsmRunRepo{runs: map[uuid.UUID]*runpkg.Run{}, stages: map[uuid.UUID][]*runpkg.Stage{}},
		camps: &wsmCampaignRepo{accounts: map[uuid.UUID]string{}, items: map[uuid.UUID][]*campaign.Item{}, holds: map[uuid.UUID]*campaign.DispatchHold{}},
		aud:   &wsmAudit{rows: map[uuid.UUID]map[string][]*audit.Entry{}},
		conc:  &wsmConc{rows: map[uuid.UUID]concurrency.Status{}},
		hb:    &wsmHeartbeats{},
		queue: &wsmQueue{entries: map[mergequeue.Base][]mergequeue.Entry{}, ejections: map[mergequeue.Base][]mergequeue.Entry{}},
		sar:   &wsmAmendments{},
		ids:   map[string]string{},
	}
	at := func(d time.Duration) time.Time { return now.Add(-d) }
	mkRun := func(name, acct string, spawnable bool) (*runpkg.Run, *runpkg.Stage) {
		r := &runpkg.Run{ID: uuid.New(), Repo: wsmRepo, WorkflowID: "feature_change", State: runpkg.StateRunning,
			AccountID: acct, RunnerKind: runpkg.RunnerKindGitHubActions, CreatedAt: at(time.Hour), UpdatedAt: at(time.Hour)}
		if spawnable {
			r.AutoDispatch, r.RunnerKind = true, runpkg.RunnerKindLocal
		}
		plan := &runpkg.Stage{ID: uuid.New(), RunID: r.ID, Sequence: 1, Type: runpkg.StageTypePlan, State: runpkg.StageStateSucceeded, UpdatedAt: at(time.Hour)}
		impl := &runpkg.Stage{ID: uuid.New(), RunID: r.ID, Sequence: 2, Type: runpkg.StageTypeImplement, State: runpkg.StageStatePending, UpdatedAt: at(30 * time.Minute)}
		w.runs.runs[r.ID] = r
		w.runs.stages[r.ID] = []*runpkg.Stage{plan, impl}
		w.ids[name] = r.ID.String()
		return r, impl
	}
	strand, _ := mkRun("stranded", "", true)
	_, _ = mkRun("blocked", wsmAcct, true)
	held, heldImpl := mkRun("held", "", false)
	waiting, waitingImpl := mkRun("waiting", "", false)
	head, _ := mkRun("head", "", false)
	ejected, _ := mkRun("ejected", "", false)
	_ = strand

	// Plan-gate runs for the campaign items.
	planGate := func(name string) (*runpkg.Run, *runpkg.Stage) {
		r := &runpkg.Run{ID: uuid.New(), Repo: wsmRepo, WorkflowID: "feature_change", State: runpkg.StateRunning,
			RunnerKind: runpkg.RunnerKindGitHubActions, CreatedAt: at(time.Hour), UpdatedAt: at(time.Hour)}
		plan := &runpkg.Stage{ID: uuid.New(), RunID: r.ID, Sequence: 1, Type: runpkg.StageTypePlan, State: runpkg.StageStateAwaitingApproval, UpdatedAt: at(20 * time.Minute)}
		w.runs.runs[r.ID] = r
		w.runs.stages[r.ID] = []*runpkg.Stage{plan}
		w.ids[name] = r.ID.String()
		return r, plan
	}
	gateRun, _ := planGate("gate")
	pausedRun, pausedPlan := planGate("paused")

	// Dispatch hold on the held run.
	actor := "github:op"
	w.aud.rows[held.ID] = map[string][]*audit.Entry{"run_dispatch_hold_set": {{ID: uuid.New(), Category: "run_dispatch_hold_set",
		Sequence: 4, Timestamp: at(time.Minute), ActorSubject: &actor, Payload: json.RawMessage(`{"reason":"held for review","actor":"github:op"}`)}}}

	// Concurrency: the held run holds a slot shared with a foreign holder;
	// the waiting run is queued behind it.
	foreignRun, foreignStage := uuid.New(), uuid.New()
	w.ids["foreign_holder_run"], w.ids["foreign_holder_stage"] = foreignRun.String(), foreignStage.String()
	acquired := at(5 * time.Minute)
	holders := []concurrency.Holder{{RunID: held.ID, StageID: heldImpl.ID, Since: acquired}, {RunID: foreignRun, StageID: foreignStage, Since: acquired}}
	group := concurrency.GroupState{Key: "host:devbox:capacity", Scope: concurrency.ScopeHost, Limit: 2, Holders: holders}
	w.conc.rows[heldImpl.ID] = concurrency.Status{State: concurrency.SlotHeld, GroupKey: group.Key, Limit: 2, Holders: holders,
		EnqueuedAt: at(6 * time.Minute), AcquiredAt: &acquired, Host: "devbox", Groups: []concurrency.GroupState{group}}
	queuedGroup := group
	queuedGroup.Position = 1
	w.conc.rows[waitingImpl.ID] = concurrency.Status{State: concurrency.SlotQueued, GroupKey: group.Key, Limit: 2, Position: 1,
		Holders: holders, EnqueuedAt: at(2 * time.Minute), WaiterLive: true, Groups: []concurrency.GroupState{queuedGroup}}

	// Pending amendments on the held run (top level and the campaign's).
	w.sar.rows = []*scopeamendment.Amendment{{ID: uuid.New(), RunID: held.ID, StageID: heldImpl.ID, Status: scopeamendment.StatusPending,
		Reason: "need the doc", Paths: []scopeamendment.PathEntry{{Path: "docs/x.md", Operation: "modify"}}, RequestedAt: at(5 * time.Minute)}}

	// Heartbeats: a fresh untenanted host with a refusal for the held run, and
	// the caller's paused host.
	w.hb.recs = []dispatcherheartbeat.Record{
		{AccountID: "", HostLabel: "devbox", ReceivedAt: at(10 * time.Second), Heartbeat: hostdispatcher.Heartbeat{IntervalSeconds: 30, InFlight: 1,
			RunRefusals: []hostdispatcher.RunRefusal{{RunID: held.ID.String(), StageID: heldImpl.ID.String(), Code: "dispatch_hold",
				Detail: "held for review", Disposition: hostdispatcher.DispositionWaiting, FirstAt: at(time.Minute), LastAt: at(10 * time.Second)}}}},
		{AccountID: wsmAcct, HostLabel: "paused-box", ReceivedAt: at(10 * time.Second), Heartbeat: hostdispatcher.Heartbeat{IntervalSeconds: 30, Paused: true}},
	}

	// Merge queue: a live verifying head, a held entry and an ejection.
	base := mergequeue.Base{AccountID: wsmAcct, Repo: wsmRepo, BaseRef: "main"}
	w.queue.bases = []mergequeue.Base{base}
	w.queue.entries[base] = []mergequeue.Entry{
		{ID: uuid.New(), RunID: head.ID, AccountID: wsmAcct, Repo: wsmRepo, BaseRef: "main", State: mergequeue.StateLive,
			Phase: mergequeue.PhaseVerifying, EnqueuedAt: at(15 * time.Minute), AnchoredHeadSHA: "head1", AdmittedAt: &acquired},
		{ID: uuid.New(), RunID: waiting.ID, AccountID: wsmAcct, Repo: wsmRepo, BaseRef: "main", State: mergequeue.StateHeld,
			EnqueuedAt: at(10 * time.Minute), AnchoredHeadSHA: "wait1"},
	}
	settled := at(3 * time.Minute)
	w.queue.ejections[base] = []mergequeue.Entry{{ID: uuid.New(), RunID: ejected.ID, AccountID: wsmAcct, Repo: wsmRepo, BaseRef: "main",
		State: mergequeue.StateEjected, EjectReason: "verify_failed", EnqueuedAt: at(time.Hour), AnchoredHeadSHA: "ej1", SettledAt: &settled}}

	// A campaign in the caller's account: a running item at a plan gate, a
	// paused item at a plan gate with a pause_reason, and a running item on
	// the held run (its amendment reaches the campaign's pending_amendments).
	c := &campaign.Campaign{ID: uuid.New(), Repo: wsmRepo, EpicRef: "issue:1", State: campaign.StateRunning,
		PausePolicy: campaign.PausePolicyPauseCampaign, CreatedAt: at(2 * time.Hour), UpdatedAt: at(2 * time.Hour)}
	w.camps.camps = []*campaign.Campaign{c}
	w.camps.accounts[c.ID] = wsmAcct
	gateItem := &campaign.Item{ID: uuid.New(), CampaignID: c.ID, IssueRef: "issue:2", State: campaign.ItemStateRunning, RunID: &gateRun.ID,
		Position: 0, CreatedAt: at(time.Hour), UpdatedAt: at(time.Hour)}
	pausedItem := &campaign.Item{ID: uuid.New(), CampaignID: c.ID, IssueRef: "issue:3", State: campaign.ItemStatePaused, RunID: &pausedRun.ID,
		Position: 1, DependsOn: []string{"issue:2"}, CreatedAt: at(time.Hour), UpdatedAt: at(time.Hour),
		PauseReason: &campaign.PauseReason{PageEvent: "campaign_gate_paged", RunID: &pausedRun.ID, StageID: &pausedPlan.ID, Gate: "plan"}}
	heldItem := &campaign.Item{ID: uuid.New(), CampaignID: c.ID, IssueRef: "issue:4", State: campaign.ItemStateRunning, RunID: &held.ID,
		Position: 2, CreatedAt: at(time.Hour), UpdatedAt: at(time.Hour)}
	w.camps.items[c.ID] = []*campaign.Item{gateItem, pausedItem, heldItem}
	w.camps.holds[c.ID] = &campaign.DispatchHold{CampaignID: c.ID, HotfixItemID: gateItem.ID, HeldAt: at(time.Minute), ExpiresAt: now.Add(time.Hour)}
	w.ids["campaign"] = c.ID.String()
	return w
}

func (w *wsmWorld) config(scopes []string) server.Config {
	tok := &stubMCPAPITokens{tok: &apitoken.Token{ID: uuid.New(), Subject: "github:op", Scopes: scopes, PlainText: wsmBearer, AccountID: wsmAcct}}
	return server.Config{CampaignRepo: w.camps, RunRepo: w.runs, AuditRepo: w.aud, Concurrency: w.conc,
		HostDispatcherHeartbeatRepo: w.hb, MergeQueue: w.queue, ScopeAmendmentRepo: w.sar, APITokenRepo: tok}
}

// wsmSession serves cfg behind httptest (through rec) and returns an MCP
// client session over in-memory transports whose tools call it.
func wsmSession(t *testing.T, cfg server.Config, rec *wsmBodyRecorder) *mcp.ClientSession {
	t.Helper()
	ctx := context.Background()
	httpSrv := httptest.NewServer(rec.wrap(server.New(cfg).Handler()))
	t.Cleanup(httpSrv.Close)
	mcfg := config{backendURL: httpSrv.URL, apiToken: wsmBearer}
	srv := buildServer(mcfg)
	registerTools(srv, &runResolver{api: newAPIClient(mcfg), getenv: envFuncFromMap(nil)})
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	ss, err := srv.Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	t.Cleanup(func() { _ = ss.Close() })
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0"}, nil).Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return cs
}

func wsmCall(t *testing.T, cs *mcp.ClientSession, repo string) *mcp.CallToolResult {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "fishhawk_get_watch_status", Arguments: map[string]any{"repo": repo}})
	if err != nil {
		t.Fatalf("CallTool fishhawk_get_watch_status: %v", err)
	}
	return res
}

func wsmPath(t *testing.T, m any, path ...any) any {
	t.Helper()
	cur := m
	for _, p := range path {
		switch k := p.(type) {
		case string:
			mm, ok := cur.(map[string]any)
			if !ok {
				t.Fatalf("path %v: %T is not an object", path, cur)
			}
			cur = mm[k]
		case int:
			l, ok := cur.([]any)
			if !ok || k >= len(l) {
				t.Fatalf("path %v: %v has no index %d", path, cur, k)
			}
			cur = l[k]
		}
	}
	return cur
}

// TestGetWatchStatus_WireRoundTrip seeds a real server.New so EVERY section
// is populated, drives the REGISTERED tool over an in-memory MCP session, and
// requires its structured output to deep-equal, field for field, the REST body
// the server returned for that call. A mirror that drops, misnames or
// re-omits a field fails the comparison, and the SDK validates the output
// against the tool's schema.
func TestGetWatchStatus_WireRoundTrip(t *testing.T) {
	now := time.Now().UTC()
	w := seedWatchWorld(now)
	rec := &wsmBodyRecorder{}
	cs := wsmSession(t, w.config([]string{"read:runs", "read:audit"}), rec)

	res := wsmCall(t, cs, wsmRepo)
	if res.IsError {
		t.Fatalf("tool error: %+v", res.Content)
	}
	rec.mu.Lock()
	raw := append([]byte(nil), rec.last...)
	rec.mu.Unlock()
	var rest map[string]any
	if err := json.Unmarshal(raw, &rest); err != nil {
		t.Fatalf("decode REST body %q: %v", raw, err)
	}

	// Every top-level key is present and non-empty.
	for _, k := range []string{"repo", "generated_at", "campaigns", "runs", "concurrency_groups", "host_dispatchers", "merge_queue",
		"pending_amendments", "stranded_after_seconds", "stranded_stages", "dispatcher_blocked_stages", "unavailable"} {
		v, ok := rest[k]
		if !ok || v == nil || reflect.ValueOf(v).IsZero() {
			t.Errorf("REST body key %q is absent or empty: %v", k, v)
			continue
		}
		if l, isList := v.([]any); isList && len(l) == 0 {
			t.Errorf("REST body list %q is empty", k)
		}
	}
	for _, k := range []string{"campaigns_truncated", "runs_truncated"} {
		if _, ok := rest[k]; !ok {
			t.Errorf("REST body lacks %q", k)
		}
	}

	// The nested shapes the mirrors cover are populated too.
	item := func(i int) map[string]any { return wsmPath(t, rest, "campaigns", 0, "items", i).(map[string]any) }
	if item(0)["awaiting"] == nil || item(0)["plan_gate"] == nil || item(1)["plan_gate"] == nil || item(1)["pause_reason"] == nil {
		t.Errorf("campaign items lack awaiting / plan_gate / pause_reason: %v", wsmPath(t, rest, "campaigns", 0, "items"))
	}
	for _, k := range []string{"rollup", "dispatch_hold", "pending_amendments"} {
		if wsmPath(t, rest, "campaigns", 0, k) == nil {
			t.Errorf("campaign lacks %s", k)
		}
	}
	if l, _ := wsmPath(t, rest, "campaigns", 0, "pending_amendments", "items").([]any); len(l) != 1 {
		t.Errorf("campaign pending_amendments.items = %v, want one", l)
	}
	var sawHold, sawRedacted bool
	for _, r := range rest["runs"].([]any) {
		rm := r.(map[string]any)
		if rm["dispatch_hold"] != nil {
			sawHold = true
		}
		for _, st := range rm["stages"].([]any) {
			if c, ok := st.(map[string]any)["concurrency"].(map[string]any); ok && c["other_holders"].(float64) == 1 {
				sawRedacted = true
			}
		}
	}
	if !sawHold || !sawRedacted {
		t.Errorf("runs lack a dispatch_hold (%v) or a redacted concurrency block (%v)", sawHold, sawRedacted)
	}
	if l, _ := wsmPath(t, rest, "concurrency_groups", 0, "waiters").([]any); len(l) != 1 {
		t.Errorf("concurrency_groups[0].waiters = %v, want the queued stage", l)
	}
	if l, _ := wsmPath(t, rest, "host_dispatchers", 0, "run_refusals").([]any); len(l) != 1 {
		t.Errorf("host_dispatchers[0].run_refusals = %v, want one", l)
	}
	if got := wsmPath(t, rest, "merge_queue", 0, "head_of_line", "phase"); got != "verify_not_dispatched" {
		t.Errorf("head_of_line.phase = %v, want verify_not_dispatched", got)
	}
	if wsmPath(t, rest, "merge_queue", 0, "entries", 1, "eta_seconds") == nil || wsmPath(t, rest, "merge_queue", 0, "ejections", 0) == nil {
		t.Errorf("merge_queue lacks a held entry's ETA or an ejection: %v", rest["merge_queue"])
	}
	for _, foreign := range []string{w.ids["foreign_holder_run"], w.ids["foreign_holder_stage"]} {
		if bytes.Contains(raw, []byte(foreign)) {
			t.Errorf("the REST body names a foreign holder id %s", foreign)
		}
	}

	// The MCP structured output equals the REST body field for field.
	sc, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatalf("marshal structured content: %v", err)
	}
	var mcpOut map[string]any
	if err := json.Unmarshal(sc, &mcpOut); err != nil {
		t.Fatalf("decode structured content: %v", err)
	}
	if !reflect.DeepEqual(mcpOut, rest) {
		t.Errorf("MCP structured output differs from the REST body:\n%s", wsmDiff("", mcpOut, rest))
	}
}

// TestGetWatchStatus_WireRoundTrip_AbsentAndEmptySections pins the two
// states a populated world cannot: a section OMITTED because its source is
// unwired (concurrency, heartbeats, merge queue, amendments) must stay absent
// in the MCP output, never null; and a section present but EMPTY (nothing on
// the repository) must stay an empty list, never dropped. Both compare the
// MCP output with the REST body field for field.
func TestGetWatchStatus_WireRoundTrip_AbsentAndEmptySections(t *testing.T) {
	for _, tc := range []struct {
		name    string
		mutate  func(*server.Config)
		present []string
		absent  []string
	}{
		{"unwired sources stay absent", func(c *server.Config) {
			c.Concurrency, c.HostDispatcherHeartbeatRepo, c.MergeQueue, c.ScopeAmendmentRepo = nil, nil, nil, nil
		}, nil, []string{"concurrency_groups", "host_dispatchers", "merge_queue", "pending_amendments",
			"stranded_after_seconds", "stranded_stages", "dispatcher_blocked_stages"}},
		{"empty sources stay empty lists", func(c *server.Config) {
			w := seedWatchWorld(time.Now().UTC())
			w.runs.runs, w.camps.camps, w.hb.recs, w.queue.bases = map[uuid.UUID]*runpkg.Run{}, nil, nil, nil
			c.RunRepo, c.CampaignRepo, c.HostDispatcherHeartbeatRepo, c.MergeQueue = w.runs, w.camps, w.hb, w.queue
		}, []string{"campaigns", "runs", "concurrency_groups", "host_dispatchers", "merge_queue", "pending_amendments",
			"stranded_stages", "dispatcher_blocked_stages"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := seedWatchWorld(time.Now().UTC())
			cfg := w.config([]string{"read:runs", "read:audit"})
			tc.mutate(&cfg)
			rec := &wsmBodyRecorder{}
			res := wsmCall(t, wsmSession(t, cfg, rec), wsmRepo)
			if res.IsError {
				t.Fatalf("tool error: %+v", res.Content)
			}
			rec.mu.Lock()
			raw := append([]byte(nil), rec.last...)
			rec.mu.Unlock()
			var rest, mcpOut map[string]any
			if err := json.Unmarshal(raw, &rest); err != nil {
				t.Fatalf("decode REST body: %v", err)
			}
			for _, k := range tc.absent {
				if _, ok := rest[k]; ok {
					t.Fatalf("fixture invalid: REST body carries %q, want it omitted", k)
				}
			}
			for _, k := range tc.present {
				if l, ok := rest[k].([]any); !ok || len(l) != 0 {
					t.Fatalf("fixture invalid: REST body %q = %v, want an empty list", k, rest[k])
				}
			}
			sc, _ := json.Marshal(res.StructuredContent)
			if err := json.Unmarshal(sc, &mcpOut); err != nil {
				t.Fatalf("decode structured content: %v", err)
			}
			if !reflect.DeepEqual(mcpOut, rest) {
				t.Errorf("MCP structured output differs from the REST body:\n%s", wsmDiff("", mcpOut, rest))
			}
		})
	}
}

// wsmDiff names every path at which got and want differ.
func wsmDiff(path string, got, want any) string {
	switch w := want.(type) {
	case map[string]any:
		g, ok := got.(map[string]any)
		if !ok {
			return path + ": got " + wsmJSON(got) + ", want object\n"
		}
		var b strings.Builder
		for k, wv := range w {
			gv, ok := g[k]
			if !ok {
				b.WriteString(path + "." + k + ": missing from the MCP output (want " + wsmJSON(wv) + ")\n")
				continue
			}
			b.WriteString(wsmDiff(path+"."+k, gv, wv))
		}
		for k, gv := range g {
			if _, ok := w[k]; !ok {
				b.WriteString(path + "." + k + ": extra in the MCP output (" + wsmJSON(gv) + ")\n")
			}
		}
		return b.String()
	case []any:
		g, ok := got.([]any)
		if !ok || len(g) != len(w) {
			return path + ": got " + wsmJSON(got) + ", want " + wsmJSON(want) + "\n"
		}
		var b strings.Builder
		for i := range w {
			b.WriteString(wsmDiff(path+"["+strings.TrimSpace(wsmJSON(i))+"]", g[i], w[i]))
		}
		return b.String()
	}
	if !reflect.DeepEqual(got, want) {
		return path + ": got " + wsmJSON(got) + ", want " + wsmJSON(want) + "\n"
	}
	return ""
}

func wsmJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// TestGetWatchStatus_BackendRefusalIsToolError: a 403 (a token without
// read:audit) and a 500 (the run list read fails) each surface as a TOOL
// ERROR carrying the backend's code, with no structured status, never an
// empty one.
func TestGetWatchStatus_BackendRefusalIsToolError(t *testing.T) {
	for _, tc := range []struct {
		name   string
		scopes []string
		break_ func(*wsmWorld)
		code   string
	}{
		{"403 insufficient_scope", []string{"read:runs"}, func(*wsmWorld) {}, "insufficient_scope"},
		{"500 run list read failed", []string{"read:runs", "read:audit"}, func(w *wsmWorld) { w.runs.listErr = errors.New("boom") }, "internal_error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := seedWatchWorld(time.Now().UTC())
			tc.break_(w)
			rec := &wsmBodyRecorder{}
			res := wsmCall(t, wsmSession(t, w.config(tc.scopes), rec), wsmRepo)
			if !res.IsError {
				t.Fatalf("backend refusal returned a non-error result: %+v", res.StructuredContent)
			}
			if res.StructuredContent != nil {
				t.Errorf("a refusal carried structured content %v; it must not read as a status", res.StructuredContent)
			}
			var text string
			for _, c := range res.Content {
				if tc, ok := c.(*mcp.TextContent); ok {
					text += tc.Text
				}
			}
			if !strings.Contains(text, tc.code) {
				t.Errorf("tool error %q does not name %s", text, tc.code)
			}
			if rec.hits.Load() == 0 {
				t.Error("the backend was never called; the refusal did not come from it")
			}
		})
	}
}

// TestGetWatchStatus_RejectsMalformedRepo: a repo that is not owner/name is
// refused before the HTTP hop; the hit-counting backend is never dialed.
func TestGetWatchStatus_RejectsMalformedRepo(t *testing.T) {
	var hits atomic.Int64
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(backend.Close)
	r := &runResolver{api: newAPIClient(config{backendURL: backend.URL, apiToken: "t"})}
	for _, repo := range []string{"", "acme", "acme/", "/widgets", "acme/widgets/extra", "  "} {
		_, out, err := r.getWatchStatus(context.Background(), nil, getWatchStatusInput{Repo: repo})
		if err == nil || !strings.Contains(err.Error(), "repo must be owner/name") {
			t.Errorf("repo %q: err = %v, want the owner/name refusal", repo, err)
		}
		if out.Repo != "" || out.Campaigns != nil || out.Unavailable != nil {
			t.Errorf("repo %q returned a status %+v alongside the refusal", repo, out)
		}
	}
	if n := hits.Load(); n != 0 {
		t.Errorf("backend dialed %d times; a malformed repo must be refused before the HTTP hop", n)
	}
	// Control: a well-formed repo DOES reach the backend, so the zero above
	// is the validation's doing, not an unreachable server.
	if _, _, err := r.getWatchStatus(context.Background(), nil, getWatchStatusInput{Repo: "acme/widgets"}); err != nil {
		t.Fatalf("well-formed repo: %v", err)
	}
	if hits.Load() != 1 {
		t.Errorf("well-formed repo hits = %d, want 1", hits.Load())
	}
}

// TestGetWatchStatus_DescriptionNamesEnvelopeAndInventory pins the
// registered description's UNTRUSTED TEXT paragraph to the ADR-151 D3
// containment (#5716): it names the watch text delimiter pair and every
// enveloped field, and no longer claims the fields are unenveloped.
func TestGetWatchStatus_DescriptionNamesEnvelopeAndInventory(t *testing.T) {
	cs := wsmSession(t, seedWatchWorld(time.Now().UTC()).config([]string{"read:runs", "read:audit"}), &wsmBodyRecorder{})
	list, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var desc string
	for _, tool := range list.Tools {
		if tool.Name == "fishhawk_get_watch_status" {
			desc = tool.Description
		}
	}
	if desc == "" {
		t.Fatal("fishhawk_get_watch_status is not registered")
	}
	flat := strings.Join(strings.Fields(desc), " ")
	for _, want := range []string{
		"<<<BEGIN UNTRUSTED WATCH TEXT>>>", "<<<END UNTRUSTED WATCH TEXT>>>",
		"pending_amendments[] reason, decision_reason and paths[].path",
		"campaigns[].pending_amendments.items[].amendment",
		"expedite_reason", "awaiting.dispatch_hold.reason", "awaiting.host_dispatcher.refusal_detail",
		"runs[].dispatch_hold.reason", "host_dispatchers[].run_refusals[].detail",
		"yield_detail and dispatch_claim.reason", "head_of_line.yield_detail", "ejections[] reason and forge_detail",
	} {
		if !strings.Contains(flat, want) {
			t.Errorf("description lacks %q", want)
		}
	}
	if strings.Contains(flat, "unenveloped") {
		t.Error("description still says the untrusted fields are unenveloped")
	}
}
