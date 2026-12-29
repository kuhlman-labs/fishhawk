package mcpserver

import (
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kuhlman-labs/fishhawk/backend/internal/dispatcherheartbeat"
	"github.com/kuhlman-labs/fishhawk/backend/internal/hostdispatcher"
	runpkg "github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/server"
)

// host_dispatcher_heartbeat_e2e_test.go is the #5489 cross-boundary e2e: the
// REAL hostDispatchLoop and its heartbeat publisher, under the harness's real
// host-dispatcher/e2e-host token, POST over real HTTP to the real server,
// which upserts into the real Postgres host_dispatcher_heartbeats table; the
// campaign status awaiting block is then read through the real MCP client
// (including its host_dispatcher mirror) and a raw operator GET.

const adE2EHeartbeatHost = "e2e-host"

// newAdE2EHeartbeatHarness is the plan-spec harness with the Postgres
// heartbeat repository wired and the loop's real publisher started; the
// returned channel receives every publish attempt.
func newAdE2EHeartbeatHarness(t *testing.T) (*adE2EHarness, <-chan hdHeartbeatDelivery) {
	t.Helper()
	h := newAdE2EHarnessWith(t, adE2EPlanSpecYAML, func(cfg *server.Config, pool *pgxpool.Pool) {
		cfg.HostDispatcherHeartbeatRepo = dispatcherheartbeat.NewPostgresRepository(pool)
	})
	got, _, _ := hdStartPublisher(t, h.loop)
	return h, got
}

// heartbeatTick runs one dispatcher tick and waits for its heartbeat POST,
// which must succeed.
func (h *adE2EHarness) heartbeatTick(got <-chan hdHeartbeatDelivery) {
	h.t.Helper()
	h.dispatcherTick()
	if d := hdAwaitDelivery(h.t, got, "dispatcher tick"); d.err != nil {
		h.t.Fatalf("heartbeat POST failed: %v", d.err)
	}
}

// rawAwaiting reads GET /v0/campaigns/{id}/status under the operator bearer
// and returns the item's awaiting block as decoded JSON.
func (h *adE2EHarness) rawAwaiting() map[string]any {
	h.t.Helper()
	req, err := http.NewRequestWithContext(h.ctx, http.MethodGet, h.ts.URL+"/v0/campaigns/"+h.campaign.ID.String()+"/status", nil)
	if err != nil {
		h.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+h.operatorBearer)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatalf("raw campaign status: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		h.t.Fatalf("raw campaign status = %d", resp.StatusCode)
	}
	var body struct {
		Items []struct {
			IssueRef string         `json:"issue_ref"`
			Awaiting map[string]any `json:"awaiting"`
		} `json:"items"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		h.t.Fatalf("decode raw campaign status: %v", err)
	}
	for _, it := range body.Items {
		if it.IssueRef == h.item.IssueRef {
			return it.Awaiting
		}
	}
	h.t.Fatalf("raw campaign status has no item %s", h.item.IssueRef)
	return nil
}

// wantHeartbeatBlock asserts the MCP client's block reads kind/reason with
// host_dispatcher.state, and that the raw operator GET agrees.
func (h *adE2EHarness) wantHeartbeatBlock(step, kind, reason, state string) *campaignItemAwaiting {
	h.t.Helper()
	_, blk := h.status(h.operatorBearer)
	if blk == nil || blk.Kind != kind || blk.Reason != reason {
		h.t.Fatalf("%s: MCP awaiting = %+v; want %s/%s", step, blk, kind, reason)
	}
	if blk.HostDispatcher == nil || blk.HostDispatcher.State != state {
		h.t.Fatalf("%s: MCP host_dispatcher = %+v; want state %s", step, blk.HostDispatcher, state)
	}
	raw := h.rawAwaiting()
	hd, _ := raw["host_dispatcher"].(map[string]any)
	if raw["kind"] != kind || raw["reason"] != reason || hd == nil || hd["state"] != state {
		h.t.Fatalf("%s: raw awaiting = %v; want %s/%s with host_dispatcher.state %s", step, raw, kind, reason, state)
	}
	return blk
}

// TestHostDispatcherHeartbeatE2E_AwaitingNamesDispatcherState is #5489 test
// 32. (a) Before any dispatcher tick the parked plan item reads
// host_dispatcher_absent. (b) A paused tick's heartbeat reads
// host_dispatch_paused naming the harness host. (c) Resumed, the plan spawns
// and the item leaves the host_dispatch reasons. (d) With a daily cap of 1
// already spent, the parked implement stage reads host_dispatch_capped with
// cap_resets_at. (e) A working_dir outside the allowed roots reads
// host_dispatch_refused, refusing path_outside_allowed_roots. (f) A heartbeat
// aged 10 minutes reads host_dispatcher_absent, state stale.
func TestHostDispatcherHeartbeatE2E_AwaitingNamesDispatcherState(t *testing.T) {
	h, got := newAdE2EHeartbeatHarness(t)
	h.loop.cfg.DailyCap = 1
	h.loop.status.DailyCap = 1

	// (a) no heartbeat yet.
	h.driverTick()
	runID := h.runID()
	plan := h.stageOf(runID, runpkg.StageTypePlan)
	if blk := h.wantHeartbeatBlock("(a) before any tick", "human", "host_dispatcher_absent", "absent"); blk.StageID != plan.ID.String() {
		t.Fatalf("(a) awaiting stage = %s; want the plan stage %s", blk.StageID, plan.ID)
	}

	// (b) paused.
	if err := SetHostDispatcherPaused(h.loop.cfg.StateDir, true); err != nil {
		t.Fatal(err)
	}
	h.heartbeatTick(got)
	if blk := h.wantHeartbeatBlock("(b) paused", "human", "host_dispatch_paused", "paused"); blk.HostDispatcher.Host != adE2EHeartbeatHost {
		t.Fatalf("(b) host_dispatcher.host = %q; want %q", blk.HostDispatcher.Host, adE2EHeartbeatHost)
	}
	if n := len(h.spawner.recorded()); n != 0 {
		t.Fatalf("(b) spawns = %d while paused; want 0", n)
	}

	// (c) resumed: the plan spawns and parks at its gate.
	if err := SetHostDispatcherPaused(h.loop.cfg.StateDir, false); err != nil {
		t.Fatal(err)
	}
	h.heartbeatTick(got)
	if st := h.stageOf(runID, runpkg.StageTypePlan); st.State != runpkg.StageStateAwaitingApproval {
		t.Fatalf("(c) plan stage = %s after the resumed tick; want awaiting_approval", st.State)
	}
	if _, blk := h.status(h.operatorBearer); blk == nil || strings.HasPrefix(blk.Reason, "host_dispatch") || blk.Kind == "host_dispatcher" {
		t.Fatalf("(c) awaiting = %+v; want the item off the host_dispatch reasons", blk)
	}

	// (d) the cap of 1 is spent by the plan spawn: the approved plan's
	// implement stage reads capped.
	if code, ec := h.postApproval(h.operatorBearer, plan.ID); code >= 300 {
		t.Fatalf("(d) human plan approval = %d %s", code, ec)
	}
	h.heartbeatTick(got)
	capped := h.wantHeartbeatBlock("(d) capped", "human", "host_dispatch_capped", "capped")
	if capped.HostDispatcher.CapResetsAt.IsZero() || capped.HostDispatcher.DailyCap != 1 {
		t.Fatalf("(d) host_dispatcher = %+v; want daily_cap 1 and cap_resets_at", capped.HostDispatcher)
	}
	if got := spawnTypes(h.spawner.recorded()); strings.Join(got, ",") != "plan" {
		t.Fatalf("(d) spawns = %v; want only the plan under the cap", got)
	}

	// (e) the run's working_dir is outside the dispatcher's allowed roots.
	h.loop.core.r.allowedRoots = []string{filepath.Join(h.root, "elsewhere")}
	h.heartbeatTick(got)
	refused := h.wantHeartbeatBlock("(e) refused", "human", "host_dispatch_refused", "refusing")
	if refused.HostDispatcher.RefusalCode != hdRefusePathOutside {
		t.Fatalf("(e) refusal_code = %q; want %s", refused.HostDispatcher.RefusalCode, hdRefusePathOutside)
	}

	// (f) the heartbeat ages past three intervals.
	if _, err := h.pool.Exec(context.Background(), `UPDATE host_dispatcher_heartbeats SET received_at = $1`, time.Now().Add(-10*time.Minute)); err != nil {
		t.Fatalf("age heartbeat: %v", err)
	}
	stale := h.wantHeartbeatBlock("(f) stale", "human", "host_dispatcher_absent", "stale")
	if stale.HostDispatcher.Host != adE2EHeartbeatHost || stale.HostDispatcher.LastHeartbeatAt.IsZero() {
		t.Fatalf("(f) host_dispatcher = %+v; want host %s and last_heartbeat_at", stale.HostDispatcher, adE2EHeartbeatHost)
	}
	if !strings.HasSuffix(adE2EDispatcherSub, "/"+adE2EHeartbeatHost) || !hostdispatcher.RouteAllowed(http.MethodPost, hostdispatcher.HeartbeatRoute) {
		t.Fatal("harness dispatcher subject or allowlist drifted")
	}
}

// TestHostDispatcherHeartbeatE2E_EchoesHostLabelAndStoresDeclaration (#5614,
// ADR-094 A5) is cross-boundary: the REAL publish seam (postHeartbeat) under
// the harness's real host-dispatcher/e2e-host token POSTs over real HTTP to
// the real server and Postgres. (a) The 200 echoes host_label e2e-host and an
// in-range declaration lands in the row. (b) An out-of-range declaration
// answers dropped_declaration and the row keeps no declaration but records the
// dropped field. (c) Through the real publisher, a loop whose resolved label
// matches the token logs no label warning; (d) one whose resolved label
// differs logs exactly one, naming the server-echoed token label.
func TestHostDispatcherHeartbeatE2E_EchoesHostLabelAndStoresDeclaration(t *testing.T) {
	var repo *dispatcherheartbeat.PostgresRepository
	h := newAdE2EHarnessWith(t, adE2EPlanSpecYAML, func(cfg *server.Config, pool *pgxpool.Pool) {
		repo = dispatcherheartbeat.NewPostgresRepository(pool)
		cfg.HostDispatcherHeartbeatRepo = repo
	})
	now := time.Now().UTC()
	hb := func(capacity, implement int) hostdispatcher.Heartbeat {
		return hostdispatcher.Heartbeat{
			IntervalSeconds: 30, StartedAt: now.Add(-time.Minute), LastTickAt: now,
			HostCapacity: &capacity, HostImplementLimit: &implement,
		}
	}
	row := func(step string) dispatcherheartbeat.Record {
		t.Helper()
		rec, found, err := repo.Get(context.Background(), "", adE2EHeartbeatHost)
		if err != nil || !found {
			t.Fatalf("%s: Get(untenanted, %s) found=%v err=%v; want the dispatcher's row", step, adE2EHeartbeatHost, found, err)
		}
		return rec
	}

	// (a) in range.
	resp, status, err := h.loop.postHeartbeat(h.ctx, hb(4, 2))
	if err != nil || status != http.StatusOK {
		t.Fatalf("(a) postHeartbeat: status %d err %v; want 200", status, err)
	}
	if resp.HostLabel != adE2EHeartbeatHost || resp.DroppedDeclaration != "" {
		t.Fatalf("(a) response = %+v; want host_label %s and no dropped_declaration", resp, adE2EHeartbeatHost)
	}
	if rec := row("(a)"); rec.Heartbeat.HostCapacity == nil || *rec.Heartbeat.HostCapacity != 4 ||
		rec.Heartbeat.HostImplementLimit == nil || *rec.Heartbeat.HostImplementLimit != 2 || rec.DroppedDeclaration != "" {
		t.Fatalf("(a) stored = %+v dropped %q; want host_capacity 4, host_implement_limit 2", rec.Heartbeat, rec.DroppedDeclaration)
	}

	// (b) out of range: the whole declaration drops, the heartbeat stays.
	resp, status, err = h.loop.postHeartbeat(h.ctx, hb(4, 65))
	if err != nil || status != http.StatusOK {
		t.Fatalf("(b) postHeartbeat: status %d err %v; want 200", status, err)
	}
	if resp.DroppedDeclaration != hostdispatcher.DeclarationFieldHostImplementLimit || resp.HostLabel != adE2EHeartbeatHost {
		t.Fatalf("(b) response = %+v; want dropped_declaration host_implement_limit", resp)
	}
	if rec := row("(b)"); rec.Heartbeat.HostCapacity != nil || rec.Heartbeat.HostImplementLimit != nil ||
		rec.DroppedDeclaration != hostdispatcher.DeclarationFieldHostImplementLimit {
		t.Fatalf("(b) stored = %+v dropped %q; want no declaration carried forward and the dropped field recorded", rec.Heartbeat, rec.DroppedDeclaration)
	}

	// (c) and (d): the real publisher's label check against the real echo.
	const warn = "ADR-094 A5 matches a declaration's label exactly"
	log := &hdLockedLog{}
	h.loop.cfg.Log = log
	h.loop.hostLabel = adE2EHeartbeatHost
	got, _, _ := hdStartPublisher(t, h.loop)
	h.heartbeatTick(got)
	if n := log.count(warn); n != 0 {
		t.Fatalf("(c) matching labels logged %d warnings; want 0\n%s", n, log.b.String())
	}
	h.loop.hostLabel = "Mac"
	h.heartbeatTick(got)
	h.heartbeatTick(got)
	if n := log.count(warn); n != 1 || !strings.Contains(log.b.String(), "host-dispatcher/"+adE2EHeartbeatHost) {
		t.Fatalf("(d) mismatched labels logged %d warnings; want 1 naming host-dispatcher/%s\n%s", n, adE2EHeartbeatHost, log.b.String())
	}
}

// TestHostDispatcherHeartbeatE2E_DeclarationGatesFirstMarker (#5616, ADR-104
// A3 item 2) is cross-boundary: the REAL loop's startup gate POSTs its
// synchronous heartbeat over real HTTP to the real fishhawkd handler and
// Postgres. (a) Declaring host_capacity 4 and host_implement_limit 2, the
// FIRST tick stores the declaration, opens the gate and spawns the parked
// plan. (b) A fresh loop declaring host_implement_limit 65 gets the server's
// real dropped_declaration, so the gate stays closed: no spawn, the plan stays
// parked, and the tick fails declaration_unacknowledged.
func TestHostDispatcherHeartbeatE2E_DeclarationGatesFirstMarker(t *testing.T) {
	intp := func(n int) *int { return &n }
	t.Run("retained declaration opens the gate on the first tick", func(t *testing.T) {
		var repo *dispatcherheartbeat.PostgresRepository
		h := newAdE2EHarnessWith(t, adE2EPlanSpecYAML, func(cfg *server.Config, pool *pgxpool.Pool) {
			repo = dispatcherheartbeat.NewPostgresRepository(pool)
			cfg.HostDispatcherHeartbeatRepo = repo
		})
		h.loop.declaration = hostDeclaration{Capacity: intp(4), ImplementLimit: intp(2)}
		h.driverTick()
		runID := h.runID()
		h.dispatcherTick()
		if !h.loop.declarationAcked.Load() {
			t.Fatal("(a) the first tick's synchronous heartbeat did not acknowledge the declaration")
		}
		rec, found, err := repo.Get(context.Background(), "", adE2EHeartbeatHost)
		if err != nil || !found || rec.Heartbeat.HostCapacity == nil || *rec.Heartbeat.HostCapacity != 4 ||
			rec.Heartbeat.HostImplementLimit == nil || *rec.Heartbeat.HostImplementLimit != 2 {
			t.Fatalf("(a) stored row = %+v found=%v err=%v; want host_capacity 4, host_implement_limit 2", rec.Heartbeat, found, err)
		}
		if got := spawnTypes(h.spawner.recorded()); strings.Join(got, ",") != "plan" {
			t.Fatalf("(a) spawns after the first tick = %v; want the plan", got)
		}
		if st := h.stageOf(runID, runpkg.StageTypePlan); st.State != runpkg.StageStateAwaitingApproval {
			t.Fatalf("(a) plan stage = %s; want awaiting_approval", st.State)
		}
	})
	t.Run("dropped declaration keeps the gate closed", func(t *testing.T) {
		var repo *dispatcherheartbeat.PostgresRepository
		h := newAdE2EHarnessWith(t, adE2EPlanSpecYAML, func(cfg *server.Config, pool *pgxpool.Pool) {
			repo = dispatcherheartbeat.NewPostgresRepository(pool)
			cfg.HostDispatcherHeartbeatRepo = repo
		})
		h.loop.declaration = hostDeclaration{Capacity: intp(4), ImplementLimit: intp(65)}
		h.driverTick()
		runID := h.runID()
		before := h.stageOf(runID, runpkg.StageTypePlan).State
		h.dispatcherTick()
		h.dispatcherTick()
		if h.loop.declarationAcked.Load() {
			t.Fatal("(b) a dropped declaration acknowledged the gate")
		}
		rec, found, err := repo.Get(context.Background(), "", adE2EHeartbeatHost)
		if err != nil || !found || rec.DroppedDeclaration != hostdispatcher.DeclarationFieldHostImplementLimit {
			t.Fatalf("(b) stored row dropped=%q found=%v err=%v; want the server to record host_implement_limit dropped", rec.DroppedDeclaration, found, err)
		}
		if n := len(h.spawner.recorded()); n != 0 {
			t.Fatalf("(b) spawns = %d behind a dropped declaration; want 0", n)
		}
		if st := h.stageOf(runID, runpkg.StageTypePlan); st.State != before {
			t.Fatalf("(b) plan stage moved %s -> %s behind a dropped declaration; want it parked", before, st.State)
		}
		if st := hdMustStatus(t, h.loop.cfg.StateDir); st.LastTickFailure == nil || st.LastTickFailure.Code != hdRefuseDeclarationUnacked {
			t.Fatalf("(b) last_tick_failure = %+v; want %s", st.LastTickFailure, hdRefuseDeclarationUnacked)
		}
	})
}

// TestHostDispatcherHeartbeatE2E_DeclaresHostGroupLimits (#5662, ADR-104 A4)
// is cross-boundary: FISHHAWK_HOST_GROUP_LIMITS parsed by the production
// resolveHostDeclaration, snapshotted by the REAL loop, POSTed over real HTTP
// to the real fishhawkd handler and stored in Postgres. (a) verify=2 alone
// lands in the row, opens the startup gate and spawns the parked plan. (b) A
// reserved key sent past the client parse gets the server's real
// dropped_declaration, so the gate stays closed.
func TestHostDispatcherHeartbeatE2E_DeclaresHostGroupLimits(t *testing.T) {
	newHarness := func(t *testing.T) (*adE2EHarness, *dispatcherheartbeat.PostgresRepository) {
		t.Helper()
		var repo *dispatcherheartbeat.PostgresRepository
		h := newAdE2EHarnessWith(t, adE2EPlanSpecYAML, func(cfg *server.Config, pool *pgxpool.Pool) {
			repo = dispatcherheartbeat.NewPostgresRepository(pool)
			cfg.HostDispatcherHeartbeatRepo = repo
		})
		return h, repo
	}
	t.Run("group-limits-only declaration is stored and opens the gate", func(t *testing.T) {
		h, repo := newHarness(t)
		decl, err := resolveHostDeclaration(declEnv(map[string]string{hostGroupLimitsEnv: "verify=2"}))
		if err != nil {
			t.Fatal(err)
		}
		h.loop.declaration = decl
		h.driverTick()
		runID := h.runID()
		h.dispatcherTick()
		rec, found, err := repo.Get(context.Background(), "", adE2EHeartbeatHost)
		if err != nil || !found || !reflect.DeepEqual(rec.Heartbeat.HostGroupLimits, map[string]int{"verify": 2}) ||
			rec.Heartbeat.HostCapacity != nil || rec.Heartbeat.HostImplementLimit != nil || rec.DroppedDeclaration != "" {
			t.Fatalf("(a) stored row = %+v dropped %q found=%v err=%v; want host_group_limits {verify:2} alone", rec.Heartbeat, rec.DroppedDeclaration, found, err)
		}
		if !h.loop.declarationAcked.Load() {
			t.Fatal("(a) the first tick's synchronous heartbeat did not acknowledge the declaration")
		}
		if got := spawnTypes(h.spawner.recorded()); strings.Join(got, ",") != "plan" {
			t.Fatalf("(a) spawns after the first tick = %v; want the plan", got)
		}
		if st := h.stageOf(runID, runpkg.StageTypePlan); st.State != runpkg.StageStateAwaitingApproval {
			t.Fatalf("(a) plan stage = %s; want awaiting_approval", st.State)
		}
	})
	t.Run("dropped group limits keep the gate closed", func(t *testing.T) {
		h, repo := newHarness(t)
		h.loop.declaration = hostDeclaration{GroupLimits: map[string]int{hostdispatcher.HostGroupLimitKeyCapacity: 2}}
		h.driverTick()
		h.runID()
		h.dispatcherTick()
		want := hostdispatcher.HostGroupLimitField(hostdispatcher.HostGroupLimitKeyCapacity)
		rec, found, err := repo.Get(context.Background(), "", adE2EHeartbeatHost)
		if err != nil || !found || rec.DroppedDeclaration != want {
			t.Fatalf("(b) stored row dropped=%q found=%v err=%v; want %s", rec.DroppedDeclaration, found, err, want)
		}
		if h.loop.declarationAcked.Load() {
			t.Fatal("(b) a dropped declaration acknowledged the gate")
		}
		if n := len(h.spawner.recorded()); n != 0 {
			t.Fatalf("(b) spawns = %d behind a dropped declaration; want 0", n)
		}
		if st := hdMustStatus(t, h.loop.cfg.StateDir); st.LastTickFailure == nil || st.LastTickFailure.Code != hdRefuseDeclarationUnacked {
			t.Fatalf("(b) last_tick_failure = %+v; want %s", st.LastTickFailure, hdRefuseDeclarationUnacked)
		}
	})
}

// TestHostCapacityDoctorE2E_ReadsGoverningDeclaration (#5615, ADR-094 A5
// item 3) is cross-boundary: the REAL dispatcher heartbeat publish
// (postHeartbeat, under the harness's host-dispatcher/e2e-host token) into
// the real server and Postgres host_dispatcher_heartbeats, then the REAL
// governing read GET /v0/host-dispatchers/{host}/capacity with real bearer
// authorization, through the MCP client and the production
// r.hostCapacityRung. The bearer is a token minted for the row's
// (untenanted) account with read:audit; a bearer without it reads
// unverified.
func TestHostCapacityDoctorE2E_ReadsGoverningDeclaration(t *testing.T) {
	h := newAdE2EHarnessWith(t, adE2EPlanSpecYAML, func(cfg *server.Config, pool *pgxpool.Pool) {
		cfg.DefaultHostImplementLimit = 3
		cfg.HostDispatcherHeartbeatRepo = dispatcherheartbeat.NewPostgresRepository(pool)
	})
	now := time.Now().UTC()
	hb := func(capacity, implement int) hostdispatcher.Heartbeat {
		return hostdispatcher.Heartbeat{
			IntervalSeconds: 30, StartedAt: now.Add(-time.Minute), LastTickAt: now,
			HostCapacity: &capacity, HostImplementLimit: &implement,
		}
	}
	doctorAs := func(scopes ...string) *hostCapacityRung {
		t.Helper()
		tok, err := h.tokens.Issue(h.ctx, "github:e2e-doctor", scopes)
		if err != nil {
			t.Fatalf("issue doctor token: %v", err)
		}
		r := &runResolver{api: newAPIClient(config{backendURL: h.ts.URL, apiToken: tok.PlainText}), localHostRungs: true,
			getenv: envFunc(nil), lookupEnv: declEnv(map[string]string{hostImplementLimitEnv: "6"}),
			gateProbe: func(context.Context) doctorGateRuntime {
				return doctorGateRuntime{runtime: "docker", memoryBytes: 12 << 30, cpus: 8}
			}}
		r.api.hostLabel = fixedHostLabel(adE2EHeartbeatHost)
		r.api.hostCapacity = fixedHostCapacity(hostCapacityResolution{Capacity: 2, Source: hostCapacitySourceEnv, Raw: "2"}, nil)
		return r.hostCapacityRung(h.ctx, adE2EHeartbeatHost)
	}

	// (a) a fresh 4/2 declaration governs; this process's 2 is a mismatch.
	if _, status, err := h.loop.postHeartbeat(h.ctx, hb(4, 2)); err != nil || status != http.StatusOK {
		t.Fatalf("(a) postHeartbeat: status %d err %v; want 200", status, err)
	}
	rung := doctorAs("read:audit")
	g := rung.Governing
	if g == nil || g.Capacity != 4 || g.Source != "declaration" || g.DeclaringTokenID == "" ||
		g.HostImplementLimit == nil || *g.HostImplementLimit != 2 || g.Heartbeat != "fresh" ||
		g.CapacityGroup != "host:"+adE2EHeartbeatHost+":capacity" {
		t.Fatalf("(a) governing = %+v (rung %+v); want 4 declaration with declaring_token_id, host_implement_limit 2, fresh", g, rung)
	}
	if rung.GoverningCheck != governingCheckMismatch || !strings.Contains(rung.Warning, hostCapacityEnv+"=2") {
		t.Fatalf("(a) governing_check %q warning %q; want mismatch naming %s=2", rung.GoverningCheck, rung.Warning, hostCapacityEnv)
	}

	if c := g.ImplementCeiling; c == nil || c.Limit != 2 || c.Source != "declaration" || rung.GroupChecks[0].Check != "mismatch" || rung.GroupChecks[0].LocalLimit != 6 {
		t.Fatalf("declared ceiling %+v checks %+v", c, rung.GroupChecks)
	}
	// (b) an out-of-range host_implement_limit drops the whole declaration.
	if _, status, err := h.loop.postHeartbeat(h.ctx, hb(4, 65)); err != nil || status != http.StatusOK {
		t.Fatalf("(b) postHeartbeat: status %d err %v; want 200", status, err)
	}
	rung = doctorAs("read:audit")
	if g := rung.Governing; g == nil || g.DroppedDeclaration != hostdispatcher.DeclarationFieldHostImplementLimit ||
		g.Source == "declaration" || g.HostImplementLimit != nil || !strings.Contains(g.DroppedDeclarationReason, "1..64") {
		t.Fatalf("(b) governing = %+v; want dropped host_implement_limit with the server's reason, source not declaration", rung.Governing)
	}
	if !strings.Contains(rung.Warning, "dropped its declaration (host_implement_limit)") || !strings.Contains(rung.Warning, "was outside 1..64") {
		t.Fatalf("(b) warning = %q; want the dropped declaration with the server reason", rung.Warning)
	}

	if c := rung.Governing.ImplementCeiling; c == nil || c.Limit != 3 || c.Source != "fishhawkd_default" || c.IgnoredDeclaration == nil || c.IgnoredDeclaration.Reason != "dropped" || rung.GroupChecks[0].Check != "mismatch" {
		t.Fatalf("fallback ceiling %+v checks %+v", c, rung.GroupChecks)
	}
	// (c) a bearer without read:audit is refused by the real handler.
	rung = doctorAs("read:runs")
	if rung.GoverningCheck != governingCheckUnverified || rung.Governing != nil || !strings.Contains(rung.GoverningError, "insufficient_scope") {
		t.Fatalf("(c) rung = %+v; want unverified on insufficient_scope", rung)
	}
	checkDoctorRows(t, rung, "implement/env/6/unverified", "verify/unset/0/unverified", "preview-target/unset/0/unverified")
}
