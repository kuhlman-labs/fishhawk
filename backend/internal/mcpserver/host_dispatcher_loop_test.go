package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/hostdispatcher"
)

// host_dispatcher_loop_test.go drives the host-dispatcher tick loop (E88.2 /
// #4526): the REAL core and apiClient against the slice-2 fake backend
// (host_dispatcher_test.go), wrapped here with the list route, a temp state
// dir and a clock seam.

type hdLoopHarness struct {
	*hdHarness
	t          *testing.T
	dir        string
	clock      time.Time
	probe      runnerLivenessVerdict
	srv        *httptest.Server
	mu         sync.Mutex
	created    map[string]time.Time
	listQuery  []string
	terminated []string
	// onDriveView runs on every plain run read (the core's drive view).
	onDriveView func(runID string)
	// listCode non-zero answers the run list with that status.
	listCode int
	// heartbeat, when set, answers POST /v0/host-dispatchers/heartbeat (the
	// request is still recorded in b.reqs); nil answers 200.
	heartbeat http.HandlerFunc
	// passes is served as a list row's merge_candidate_pass ONLY when the list
	// request carries include=merge_candidate_pass (#5683), as the server does.
	passes map[string]*runMergeCandidatePass
}

func newHDLoopHarness(t *testing.T) *hdLoopHarness {
	t.Helper()
	h := newHDHarness(t)
	lh := &hdLoopHarness{
		hdHarness: h, t: t, dir: filepath.Join(t.TempDir(), "state"),
		clock: time.Now().UTC(), probe: runnerDead, created: map[string]time.Time{},
		passes: map[string]*runMergeCandidatePass{},
	}
	lh.srv = httptest.NewServer(http.HandlerFunc(lh.serve))
	t.Cleanup(lh.srv.Close)
	h.d.r.api.baseURL = lh.srv.URL
	return lh
}

func (lh *hdLoopHarness) serve(w http.ResponseWriter, req *http.Request) {
	if req.Method == http.MethodPost && req.URL.Path == hostdispatcher.HeartbeatRoute {
		body, _ := io.ReadAll(req.Body)
		req.Body = io.NopCloser(bytes.NewReader(body))
		lh.b.mu.Lock()
		lh.b.reqs = append(lh.b.reqs, hdRequest{Method: req.Method, Path: req.URL.Path, Body: string(body)})
		lh.b.mu.Unlock()
		lh.mu.Lock()
		h := lh.heartbeat
		lh.mu.Unlock()
		if h != nil {
			h(w, req)
			return
		}
		writeJSON(w, http.StatusOK, `{"dropped_refusals":0}`)
		return
	}
	if req.Method == http.MethodGet && req.URL.Path == "/v0/runs" {
		lh.mu.Lock()
		lh.listQuery = append(lh.listQuery, req.URL.RawQuery)
		code := lh.listCode
		lh.mu.Unlock()
		if code != 0 {
			writeJSON(w, code, apiErrBody("internal", "list failed"))
			return
		}
		state := req.URL.Query().Get("state")
		includePass := false
		for _, v := range req.URL.Query()["include"] {
			for _, part := range strings.Split(v, ",") {
				includePass = includePass || part == "merge_candidate_pass"
			}
		}
		lh.b.mu.Lock()
		ids := make([]string, 0, len(lh.b.runs))
		for id := range lh.b.runs {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		items := []map[string]any{}
		for _, id := range ids {
			r := lh.b.runs[id]
			if (state != "" && r.State != state) || (req.URL.Query().Get("runner_kind") != "" && r.RunnerKind != req.URL.Query().Get("runner_kind")) {
				continue
			}
			var m map[string]any
			_ = json.Unmarshal([]byte(lh.b.runJSON(r, "")), &m)
			lh.mu.Lock()
			m["created_at"] = lh.created[id].Format(time.RFC3339Nano)
			if p := lh.passes[id]; p != nil && includePass {
				m["merge_candidate_pass"] = p
			}
			lh.mu.Unlock()
			items = append(items, m)
		}
		lh.b.mu.Unlock()
		out, _ := json.Marshal(map[string]any{"items": items})
		writeJSON(w, 200, string(out))
		return
	}
	parts := strings.Split(strings.Trim(req.URL.Path, "/"), "/")
	if lh.onDriveView != nil && req.Method == http.MethodGet && len(parts) == 3 && req.URL.RawQuery == "" {
		lh.onDriveView(parts[2])
	}
	lh.b.serve(w, req)
}

func (lh *hdLoopHarness) cfg(mut func(*HostDispatcherConfig)) HostDispatcherConfig {
	cfg := HostDispatcherConfig{AllowedRoots: []string{lh.root}, StateDir: lh.dir, MaxInFlight: 10, PerTickCap: 10, DailyCap: 100, Log: io.Discard}
	if mut != nil {
		mut(&cfg)
	}
	out, err := cfg.withDefaults()
	if err != nil {
		lh.t.Fatalf("withDefaults: %v", err)
	}
	return out
}

// loop builds a fresh dispatcher (new core, empty in-process state) over the
// harness's state dir — a second call models a restart.
func (lh *hdLoopHarness) loop(mut func(*HostDispatcherConfig)) *hostDispatchLoop {
	lh.t.Helper()
	cfg := lh.cfg(mut)
	if err := prepareHostDispatchStateDir(cfg.StateDir, fileOwnerUID); err != nil {
		lh.t.Fatalf("prepare state dir: %v", err)
	}
	l := newHostDispatchLoop(cfg, lh.d.r, "/bin/fishhawk-runner")
	l.core.spawn = lh.spawner.spawn
	l.core.probe = func(context.Context, string) runnerLivenessVerdict { return lh.probe }
	l.core.environ = func() []string { return []string{"PATH=/usr/bin"} }
	l.core.lineageLock = lh.lineageLock
	l.now = func() time.Time { return lh.clock }
	l.lockHeld = func() bool { return true }
	l.terminate = func(runID string) int {
		lh.mu.Lock()
		defer lh.mu.Unlock()
		lh.terminated = append(lh.terminated, runID)
		return 1
	}
	return l
}

func (lh *hdLoopHarness) tick(l *hostDispatchLoop) {
	lh.t.Helper()
	if err := l.tick(context.Background()); err != nil {
		lh.t.Fatalf("tick: %v", err)
	}
}

func (lh *hdLoopHarness) add(createdOffset time.Duration, mut func(*hdRun)) *hdRun {
	r := lh.addRun(mut)
	lh.mu.Lock()
	lh.created[r.ID] = lh.clock.Add(createdOffset)
	lh.mu.Unlock()
	return r
}

func outcomeFor(l *hostDispatchLoop, runID string) (hostDispatchOutcome, bool) {
	for _, o := range l.outcomes {
		if o.RunID == runID {
			return o, true
		}
	}
	return hostDispatchOutcome{}, false
}

func queuedBody() string {
	return `{"error":{"code":"concurrency_slot_queued","message":"queued","details":{"group":"local-plan:devbox","limit":1,"position":1}}}`
}

func markersFor(b *hdBackend, runID string) int {
	return b.count(func(q hdRequest) bool { return isMarkerReq(q) && strings.Contains(q.Path, runID) })
}

// S3.1 / S3.10: a queued stage is admitted only by a LATER POST, and the
// later tick attempts it before an older fresh run.
func TestTick_QueuedStageSpawnedOnLaterTick(t *testing.T) {
	lh := newHDLoopHarness(t)
	queuedRun := lh.add(time.Minute, nil)
	posts := 0
	lh.b.marker = func(runID, _ string) (int, string) {
		if runID == queuedRun.ID {
			posts++
			if posts == 1 {
				return 409, queuedBody()
			}
		}
		return 200, `{"transitioned":true,"stage_state":"dispatched"}`
	}
	l := lh.loop(func(c *HostDispatcherConfig) { c.PerTickCap = 1 })
	lh.tick(l)
	if lh.spawner.n() != 0 || lh.b.stageState(queuedRun.ID, queuedRun.Stages[0].ID) != "awaiting_host_dispatch" {
		t.Fatalf("tick 1: spawns=%d stage=%s; want 0, awaiting_host_dispatch", lh.spawner.n(), lh.b.stageState(queuedRun.ID, queuedRun.Stages[0].ID))
	}
	// An OLDER fresh run arrives; the queued stage must still go first.
	older := lh.add(-time.Hour, nil)
	lh.tick(l)
	// ADR-104 A3 item 3: the queued run's refresh is not charged to the
	// per-tick cap of 1, so the older fresh run is reached too, AFTER it.
	if lh.spawner.n() != 2 || lh.spawner.spawns[0].Run != queuedRun.ID || lh.spawner.spawns[1].Run != older.ID {
		t.Fatalf("tick 2 spawns = %+v; want the queued run first, then the older fresh run", lh.spawner.spawns)
	}
	if markersFor(lh.b, older.ID) != 1 {
		t.Fatalf("older fresh run drew %d markers; want 1 (the uncharged refresh leaves the cap for it)", markersFor(lh.b, older.ID))
	}
	if len(lh.b.acts) != 2 {
		t.Fatalf("run_auto_driven rows = %d; want 2 (one per queue episode: the queued run's two POSTs share one)", len(lh.b.acts))
	}
}

// S3.10: deterministic order without a queue episode: created_at then id,
// and a run refused for campaign state last tick moves last.
func TestTick_DeterministicOrder(t *testing.T) {
	lh := newHDLoopHarness(t)
	held := lh.add(-3*time.Hour, func(r *hdRun) { r.Link = hdLinked("paused") })
	oldest := lh.add(-2*time.Hour, nil)
	newer := lh.add(-1*time.Hour, nil)
	l := lh.loop(func(c *HostDispatcherConfig) { c.PerTickCap = 1 })
	lh.tick(l) // the held (oldest) run is attempted first and refused for campaign state
	if o, _ := outcomeFor(l, held.ID); o.Refusal != hdRefuseCampaignNotRunning {
		t.Fatalf("tick 1 outcome for held = %+v; want campaign_not_running", o)
	}
	lh.tick(l) // held moves last: oldest goes next
	if lh.spawner.n() != 1 || lh.spawner.spawns[0].Run != oldest.ID {
		t.Fatalf("tick 2 spawns = %+v; want the oldest fresh run", lh.spawner.spawns)
	}
	lh.tick(l)
	if lh.spawner.n() != 2 || lh.spawner.spawns[1].Run != newer.ID {
		t.Fatalf("tick 3 spawns = %+v; want the newer run second", lh.spawner.spawns)
	}
}

// S3.2: a pause file between ticks stops every record-act and marker.
func TestTick_PauseFileBetweenTicks(t *testing.T) {
	lh := newHDLoopHarness(t)
	r := lh.add(0, nil)
	lh.b.marker = func(_, _ string) (int, string) { return 409, queuedBody() }
	l := lh.loop(nil)
	lh.tick(l)
	if markersFor(lh.b, r.ID) != 1 {
		t.Fatalf("tick 1 markers = %d; want 1", markersFor(lh.b, r.ID))
	}
	if err := SetHostDispatcherPaused(lh.dir, true); err != nil {
		t.Fatal(err)
	}
	lh.b.marker = nil
	acts := len(lh.b.acts)
	lh.tick(l)
	if markersFor(lh.b, r.ID) != 1 || len(lh.b.acts) != acts || lh.spawner.n() != 0 {
		t.Fatalf("paused tick: markers=%d acts=%d spawns=%d; want 1, %d, 0", markersFor(lh.b, r.ID), len(lh.b.acts), lh.spawner.n(), acts)
	}
	st, err := ReadHostDispatcherStatus(lh.dir)
	if err != nil || !st.Paused {
		t.Fatalf("status = %+v, %v; want paused", st, err)
	}
	if err := SetHostDispatcherPaused(lh.dir, false); err != nil {
		t.Fatal(err)
	}
	lh.tick(l)
	if lh.spawner.n() != 1 {
		t.Fatalf("resumed tick spawns = %d; want 1", lh.spawner.n())
	}
}

// S3.2b: a pause landing MID-tick (after the tick-start check) is caught by
// the gate before the marker.
func TestTick_PauseFileMidTick(t *testing.T) {
	lh := newHDLoopHarness(t)
	r := lh.add(0, nil)
	lh.onDriveView = func(string) { _ = SetHostDispatcherPaused(lh.dir, true) }
	l := lh.loop(nil)
	lh.tick(l)
	if markersFor(lh.b, r.ID) != 0 || lh.b.count(isRecordReq) != 0 || lh.spawner.n() != 0 {
		t.Fatalf("mid-tick pause: markers=%d acts=%d spawns=%d; want 0, 0, 0", markersFor(lh.b, r.ID), lh.b.count(isRecordReq), lh.spawner.n())
	}
	if o, _ := outcomeFor(l, r.ID); o.Refusal != hdRefusePaused {
		t.Fatalf("outcome = %+v; want paused", o)
	}
}

// S3.3: a campaign paused while a stage is queued: the next tick's fresh link
// read refuses although the marker would admit.
func TestTick_CampaignPausedWhileQueued(t *testing.T) {
	lh := newHDLoopHarness(t)
	r := lh.add(0, func(r *hdRun) { r.Link = hdLinked("running") })
	lh.b.marker = func(_, _ string) (int, string) { return 409, queuedBody() }
	l := lh.loop(nil)
	lh.tick(l)
	lh.b.mu.Lock()
	r.Link.Campaigns[0].State = "paused"
	lh.b.mu.Unlock()
	lh.b.marker = nil
	lh.tick(l)
	if markersFor(lh.b, r.ID) != 1 || lh.spawner.n() != 0 {
		t.Fatalf("paused campaign: markers=%d spawns=%d; want 1 (tick 1 only), 0", markersFor(lh.b, r.ID), lh.spawner.n())
	}
	if o, _ := outcomeFor(l, r.ID); o.Refusal != hdRefuseCampaignNotRunning {
		t.Fatalf("tick 2 outcome = %+v; want campaign_not_running", o)
	}
}

func seedLedger(t *testing.T, dir string, l hdLedger) {
	t.Helper()
	if err := prepareHostDispatchStateDir(dir, fileOwnerUID); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(l)
	if err := writeHostDispatchFile(dir, hostDispatchLedgerFile, raw); err != nil {
		t.Fatal(err)
	}
}

// S3.4: two ledger entries the server reports running fill max in-flight 2:
// a third eligible run gets no marker.
func TestTick_MaxInFlightNoMarker(t *testing.T) {
	lh := newHDLoopHarness(t)
	busy := func(r *hdRun) {
		r.AutoDispatch = false
		r.Stages[0].State = "running"
	}
	a, b := lh.add(0, busy), lh.add(0, busy)
	third := lh.add(0, nil)
	seedLedger(t, lh.dir, hdLedger{InFlight: map[string]hdLedgerEntry{
		a.Stages[0].ID: {RunID: a.ID, StageID: a.Stages[0].ID},
		b.Stages[0].ID: {RunID: b.ID, StageID: b.Stages[0].ID},
	}})
	l := lh.loop(func(c *HostDispatcherConfig) { c.MaxInFlight = 2 })
	lh.tick(l)
	if markersFor(lh.b, third.ID) != 0 || lh.spawner.n() != 0 {
		t.Fatalf("over max in-flight: markers=%d spawns=%d; want 0, 0", markersFor(lh.b, third.ID), lh.spawner.n())
	}
	if o, _ := outcomeFor(l, third.ID); o.Refusal != hdRefuseCapInFlight {
		t.Fatalf("outcome = %+v; want %s", o, hdRefuseCapInFlight)
	}
	// One entry ends: the third run is admitted.
	lh.b.setState(lh.b.runs[a.ID], a.Stages[0].ID, "succeeded")
	lh.tick(l)
	if lh.spawner.n() != 1 {
		t.Fatalf("after a slot freed: spawns = %d; want 1", lh.spawner.n())
	}
}

// S3.5: the per-tick cap bounds campaign-link reads and marker POSTs.
func TestTick_PerTickCapBoundsReadsAndPosts(t *testing.T) {
	lh := newHDLoopHarness(t)
	for i := 0; i < 6; i++ {
		lh.add(time.Duration(i)*time.Minute, nil)
	}
	l := lh.loop(func(c *HostDispatcherConfig) { c.PerTickCap = 4; c.MaxInFlight = 10 })
	lh.tick(l)
	if n := lh.b.count(isLinkReq); n != 4 {
		t.Fatalf("campaign-link reads = %d; want 4", n)
	}
	if n := lh.b.count(isMarkerReq); n != 4 {
		t.Fatalf("marker POSTs = %d; want 4", n)
	}
	st, _ := ReadHostDispatcherStatus(lh.dir)
	if st.LastRefusalCode != hdRefuseCapPerTick {
		t.Fatalf("last refusal = %q; want %s", st.LastRefusalCode, hdRefuseCapPerTick)
	}
	// #5402 R5: the per-tick cap is global-only, never a per-run entry.
	for id, ref := range st.RunRefusals {
		if ref.Code == hdRefuseCapPerTick {
			t.Fatalf("run_refusals[%s] = %+v; %s must stay global-only", id, ref, hdRefuseCapPerTick)
		}
	}
}

// S3.6: the daily cap is persisted and rolls over at 00:00:00Z.
func TestTick_DailyCapRollsOverAtUTCMidnight(t *testing.T) {
	lh := newHDLoopHarness(t)
	lh.clock = time.Date(2026, 11, 12, 23, 58, 0, 0, time.UTC)
	lh.probe = runnerLive // already-spawned stages are never re-spawned here
	var runs []*hdRun
	for i := 0; i < 4; i++ {
		runs = append(runs, lh.add(time.Duration(i)*time.Second, nil))
	}
	capCfg := func(c *HostDispatcherConfig) { c.DailyCap = 3 }
	l := lh.loop(capCfg)
	lh.tick(l)
	if lh.spawner.n() != 3 {
		t.Fatalf("spawns = %d; want 3", lh.spawner.n())
	}
	if o, _ := outcomeFor(l, runs[3].ID); o.Refusal != hdRefuseCapDaily {
		t.Fatalf("fourth = %+v; want %s", o, hdRefuseCapDaily)
	}
	lh.clock = time.Date(2026, 11, 12, 23, 59, 0, 0, time.UTC)
	restarted := lh.loop(capCfg)
	lh.tick(restarted)
	if lh.spawner.n() != 3 {
		t.Fatalf("restarted dispatcher spawned past the persisted daily count: %d", lh.spawner.n())
	}
	if o, _ := outcomeFor(restarted, runs[3].ID); o.Refusal != hdRefuseCapDaily {
		t.Fatalf("restarted fourth = %+v; want %s", o, hdRefuseCapDaily)
	}
	lh.clock = time.Date(2026, 11, 13, 0, 0, 5, 0, time.UTC)
	lh.tick(restarted)
	if lh.spawner.n() != 4 || lh.spawner.spawns[3].Run != runs[3].ID {
		t.Fatalf("next UTC day spawns = %d; want the fourth run spawned", lh.spawner.n())
	}
}

// ADR-104 A1: with no daily cap configured (DailyCap 0) the dispatcher spawns
// past the old default of 48. The ledger is seeded at exactly 48 for the
// current UTC day, so a restored default would refuse the first candidate;
// spawns_today stays an observation and the status file names no daily limit.
func TestTick_NoDailyCapSpawnsPast48(t *testing.T) {
	lh := newHDLoopHarness(t)
	first := lh.add(0, nil)
	second := lh.add(time.Second, nil)
	l := lh.loop(func(c *HostDispatcherConfig) { c.DailyCap = 0 })
	seed, err := json.Marshal(hdLedger{
		Day:         lh.clock.UTC().Format(time.DateOnly),
		SpawnsToday: 48,
		InFlight:    map[string]hdLedgerEntry{},
		Respawns:    map[string]bool{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(lh.dir, hostDispatchLedgerFile), seed, 0o600); err != nil {
		t.Fatal(err)
	}
	lh.tick(l)
	if lh.spawner.n() != 2 {
		t.Fatalf("spawns = %d; want both runs spawned with no daily cap", lh.spawner.n())
	}
	for _, r := range []*hdRun{first, second} {
		o, ok := outcomeFor(l, r.ID)
		if !ok || o.Refusal == hdRefuseCapDaily {
			t.Fatalf("run %s outcome = %+v (found %v); want no %s", r.ID, o, ok, hdRefuseCapDaily)
		}
	}
	st, err := ReadHostDispatcherStatus(lh.dir)
	if err != nil {
		t.Fatal(err)
	}
	if st.SpawnsToday != 50 || st.DailyCap != 0 {
		t.Fatalf("status spawns_today=%d daily_cap=%d; want 50 and 0", st.SpawnsToday, st.DailyCap)
	}
	raw, err := os.ReadFile(filepath.Join(lh.dir, hostDispatchStatusFile))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "daily_cap") {
		t.Fatalf("status.json names a daily limit with none set: %s", raw)
	}
}

// S3.7: the stale re-spawn counter survives a restart; a new marker epoch
// allows one more.
func TestTick_StaleRespawnPersistedAcrossRestart(t *testing.T) {
	lh := newHDLoopHarness(t)
	old := lh.clock.Add(-2 * time.Hour)
	r := lh.add(0, func(r *hdRun) { r.Stages[0].State = "dispatched"; r.Stages[0].UpdatedAt = old })
	a := lh.loop(nil)
	lh.tick(a)
	if lh.spawner.n() != 1 {
		t.Fatalf("dispatcher A spawns = %d; want one stale re-spawn", lh.spawner.n())
	}
	if o, _ := outcomeFor(a, r.ID); !o.Respawn {
		t.Fatalf("A outcome = %+v; want a respawn", o)
	}
	b := lh.loop(nil)
	lh.tick(b)
	if lh.spawner.n() != 1 {
		t.Fatalf("restarted dispatcher B re-spawned the same epoch: spawns = %d", lh.spawner.n())
	}
	if o, _ := outcomeFor(b, r.ID); o.Refusal != hdRefuseStaleRespawnCap {
		t.Fatalf("B outcome = %+v; want %s", o, hdRefuseStaleRespawnCap)
	}
	lh.b.mu.Lock()
	r.Stages[0].UpdatedAt = old.Add(time.Minute) // a new marker epoch
	lh.b.mu.Unlock()
	c := lh.loop(nil)
	lh.tick(c)
	if lh.spawner.n() != 2 {
		t.Fatalf("new epoch spawns = %d; want one more", lh.spawner.n())
	}
}

// S3.8: a run this process spawned turns cancelled; its runners are reaped.
func TestTick_ReapsOwnRunnerOnCancel(t *testing.T) {
	lh := newHDLoopHarness(t)
	r := lh.add(0, nil)
	other := lh.add(0, func(r *hdRun) { r.AutoDispatch = false })
	l := lh.loop(nil)
	lh.tick(l)
	if lh.spawner.n() != 1 {
		t.Fatalf("spawns = %d; want 1", lh.spawner.n())
	}
	lh.b.mu.Lock()
	r.State = "cancelled"
	other.State = "cancelled"
	lh.b.mu.Unlock()
	lh.tick(l)
	lh.tick(l)
	if len(lh.terminated) != 1 || lh.terminated[0] != r.ID {
		t.Fatalf("terminated = %v; want exactly this process's run %s once", lh.terminated, r.ID)
	}
	if n := len(l.ledger.InFlight); n != 0 {
		t.Fatalf("ledger in-flight = %d after the reap; want 0", n)
	}
}

// F7(b): a run whose linked campaign is cancelled is reaped although the run
// itself is still running.
func TestTick_ReapsOwnRunnerOnCampaignCancel(t *testing.T) {
	lh := newHDLoopHarness(t)
	r := lh.add(0, func(r *hdRun) { r.Link = hdLinked("running") })
	l := lh.loop(nil)
	lh.tick(l)
	if lh.spawner.n() != 1 {
		t.Fatalf("spawns = %d; want 1", lh.spawner.n())
	}
	lh.tick(l)
	if len(lh.terminated) != 0 {
		t.Fatalf("running campaign reaped: %v", lh.terminated)
	}
	lh.b.mu.Lock()
	r.Link.Campaigns[0].State = "cancelled"
	lh.b.mu.Unlock()
	lh.tick(l)
	if len(lh.terminated) != 1 || lh.terminated[0] != r.ID {
		t.Fatalf("terminated = %v; want %s after its campaign was cancelled", lh.terminated, r.ID)
	}
}

// S3.9: only pending and running local runs are listed, so a cancelled run's
// parked stage is never a candidate.
func TestTick_CancelledRunNotSpawned(t *testing.T) {
	lh := newHDLoopHarness(t)
	r := lh.add(0, func(r *hdRun) { r.State = "cancelled" })
	l := lh.loop(nil)
	lh.tick(l)
	if markersFor(lh.b, r.ID) != 0 || lh.spawner.n() != 0 {
		t.Fatalf("cancelled run: markers=%d spawns=%d; want 0, 0", markersFor(lh.b, r.ID), lh.spawner.n())
	}
	for _, q := range lh.listQuery {
		v := mustQuery(t, q)
		if v.Get("runner_kind") != "local" || (v.Get("state") != "pending" && v.Get("state") != "running") {
			t.Fatalf("list query %q; want runner_kind=local and state pending|running", q)
		}
	}
	if len(lh.listQuery) != 2 {
		t.Fatalf("list queries = %v; want one per state", lh.listQuery)
	}
}

func mustQuery(t *testing.T, raw string) interface{ Get(string) string } {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, "http://x/?"+raw, nil)
	if err != nil {
		t.Fatal(err)
	}
	return req.URL.Query()
}

// S3.11: the status file carries the tick fields, mode 0600.
func TestStatusFile_ReportsTickFields(t *testing.T) {
	lh := newHDLoopHarness(t)
	lh.add(0, nil)
	blocked := lh.add(time.Minute, nil)
	l := lh.loop(func(c *HostDispatcherConfig) { c.DailyCap = 1 })
	lh.tick(l)
	st, err := ReadHostDispatcherStatus(lh.dir)
	if err != nil {
		t.Fatal(err)
	}
	if st.Paused || !st.LastTickAt.Equal(lh.clock) || st.SpawnsToday != 1 || st.SpawnsDay != lh.clock.Format(time.DateOnly) || st.InFlight != 1 {
		t.Fatalf("status = %+v; want unpaused, last_tick_at=clock, 1 spawn today, 1 in flight", st)
	}
	if st.LastRefusalCode != hdRefuseCapDaily || st.LastRefusalRunID != blocked.ID || st.PID != os.Getpid() {
		t.Fatalf("status refusal = %q run=%s pid=%d; want %s for %s", st.LastRefusalCode, st.LastRefusalRunID, st.PID, hdRefuseCapDaily, blocked.ID)
	}
	if st.DailyCap != 1 {
		t.Fatalf("status daily_cap = %d; want the opt-in cap 1", st.DailyCap)
	}
	raw, err := os.ReadFile(filepath.Join(lh.dir, hostDispatchStatusFile))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"daily_cap":1`) {
		t.Fatalf("status.json lacks the daily_cap key: %s", raw)
	}
	if st.Stale(lh.clock.Add(89*time.Second)) || !st.Stale(lh.clock.Add(91*time.Second)) {
		t.Fatal("staleness is not 3 x the 30s interval")
	}
	assertMode(t, filepath.Join(lh.dir, hostDispatchStatusFile), 0o600)
	assertMode(t, filepath.Join(lh.dir, hostDispatchLedgerFile), 0o600)
}

func assertMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != want {
		t.Fatalf("%s mode = %o; want %o", path, fi.Mode().Perm(), want)
	}
}

// A ledger write failing at the reservation refuses with no record or marker.
func TestTick_LedgerWriteFailureRefuses(t *testing.T) {
	lh := newHDLoopHarness(t)
	r := lh.add(0, nil)
	l := lh.loop(nil)
	writes := 0
	l.writeFile = func(dir, name string, data []byte) error {
		if name == hostDispatchLedgerFile {
			writes++
			if writes == 2 { // the reservation (the first is the tick's own prune)
				return errors.New("disk full")
			}
		}
		return writeHostDispatchFile(dir, name, data)
	}
	lh.tick(l)
	if markersFor(lh.b, r.ID) != 0 || lh.b.count(isRecordReq) != 0 || lh.spawner.n() != 0 {
		t.Fatalf("ledger write failure: markers=%d acts=%d spawns=%d; want 0, 0, 0", markersFor(lh.b, r.ID), lh.b.count(isRecordReq), lh.spawner.n())
	}
	if o, _ := outcomeFor(l, r.ID); o.Refusal != hdRefuseLedgerWrite {
		t.Fatalf("outcome = %+v; want %s", o, hdRefuseLedgerWrite)
	}
	if l.ledger.SpawnsToday != 0 || len(l.ledger.InFlight) != 0 {
		t.Fatalf("refused reservation left state: %+v", l.ledger)
	}
}

// d27d6170 (persisted counter): a stale re-spawn whose record act fails is
// returned to the ledger, so the next tick still re-spawns once and a restart
// then refuses; a Release whose ledger write fails keeps the key (the epoch
// stays consumed, fail safe). Counterfactual run by hand: deleting the
// re-add after the failed persist let Allowed answer true, RED.
func TestTick_StaleRespawnReleasePersisted(t *testing.T) {
	lh := newHDLoopHarness(t)
	old := lh.clock.Add(-2 * time.Hour)
	r := lh.add(0, func(r *hdRun) { r.Stages[0].State = "dispatched"; r.Stages[0].UpdatedAt = old })
	lh.b.recordCode = 500
	a := lh.loop(nil)
	lh.tick(a)
	if o, _ := outcomeFor(a, r.ID); o.Refusal != hdRefuseRecordFailed || lh.spawner.n() != 0 {
		t.Fatalf("tick 1 = %+v spawns=%d; want record_act_failed, no spawn", o, lh.spawner.n())
	}
	if len(a.ledger.Respawns) != 0 {
		t.Fatalf("ledger respawns after a pre-spawn failure = %v; want the reservation returned", a.ledger.Respawns)
	}
	lh.b.recordCode = 0
	lh.tick(a)
	if lh.spawner.n() != 1 {
		t.Fatalf("tick 2 spawns = %d; want the epoch's one re-spawn", lh.spawner.n())
	}
	b := lh.loop(nil)
	lh.tick(b)
	if o, _ := outcomeFor(b, r.ID); o.Refusal != hdRefuseStaleRespawnCap {
		t.Fatalf("restart = %+v; want %s", o, hdRefuseStaleRespawnCap)
	}

	epoch := lh.clock.Add(-time.Hour)
	if ok, err := b.Reserve("stage-x", epoch); !ok || err != nil {
		t.Fatalf("Reserve = %v, %v", ok, err)
	}
	b.writeFile = func(string, string, []byte) error { return errors.New("disk full") }
	if err := b.Release("stage-x", epoch); err == nil {
		t.Fatal("Release with a failing ledger write returned nil")
	}
	if b.Allowed("stage-x", epoch) {
		t.Fatal("a failed Release freed the epoch; it must stay consumed")
	}
}

// A slot-queued answer releases the reservation (no spawn counted).
func TestTick_QueuedReleasesReservation(t *testing.T) {
	lh := newHDLoopHarness(t)
	lh.add(0, nil)
	lh.b.marker = func(_, _ string) (int, string) { return 409, queuedBody() }
	l := lh.loop(nil)
	lh.tick(l)
	if l.ledger.SpawnsToday != 0 || len(l.ledger.InFlight) != 0 {
		t.Fatalf("queued attempt kept the reservation: %+v", l.ledger)
	}
}

// S3.12 / R8: state-dir refusals and modes.
func TestStateDir_Refusals(t *testing.T) {
	base := t.TempDir()
	real := filepath.Join(base, "real")
	if err := os.Mkdir(real, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	if err := prepareHostDispatchStateDir(link, fileOwnerUID); err == nil || !strings.Contains(err.Error(), hdStateDirSymlink) {
		t.Fatalf("symlink state dir: err = %v; want %s", err, hdStateDirSymlink)
	}
	otherUID := func(os.FileInfo) (int, bool) { return os.Getuid() + 1, true }
	if err := prepareHostDispatchStateDir(real, otherUID); err == nil || !strings.Contains(err.Error(), hdStateDirNotOwned) {
		t.Fatalf("foreign-owned state dir: err = %v; want %s", err, hdStateDirNotOwned)
	}
	noUID := func(os.FileInfo) (int, bool) { return 0, false }
	if err := prepareHostDispatchStateDir(real, noUID); err == nil || !strings.Contains(err.Error(), hdStateDirNotOwned) {
		t.Fatalf("unverifiable owner: err = %v; want %s", err, hdStateDirNotOwned)
	}
	file := filepath.Join(base, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := prepareHostDispatchStateDir(file, fileOwnerUID); err == nil || !strings.Contains(err.Error(), hdStateDirNotDir) {
		t.Fatalf("file state dir: err = %v; want %s", err, hdStateDirNotDir)
	}
	created := filepath.Join(base, "a", "b")
	if err := prepareHostDispatchStateDir(created, fileOwnerUID); err != nil {
		t.Fatal(err)
	}
	assertMode(t, created, 0o700)
	loose := filepath.Join(base, "loose")
	if err := os.Mkdir(loose, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(loose, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := prepareHostDispatchStateDir(loose, fileOwnerUID); err != nil {
		t.Fatal(err)
	}
	assertMode(t, loose, 0o700)
	if err := SetHostDispatcherPaused(loose, true); err != nil {
		t.Fatal(err)
	}
	assertMode(t, filepath.Join(loose, hostDispatchPauseFile), 0o600)
	if err := writeHostDispatchFile(loose, hostDispatchLedgerFile, []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	assertMode(t, filepath.Join(loose, hostDispatchLedgerFile), 0o600)
	if uid, ok := fileOwnerUID(mustStat(t, loose)); !ok || uid != os.Getuid() {
		t.Fatalf("fileOwnerUID = %d, %v; want the current uid", uid, ok)
	}
}

func mustStat(t *testing.T, p string) os.FileInfo {
	t.Helper()
	fi, err := os.Lstat(p)
	if err != nil {
		t.Fatal(err)
	}
	return fi
}

// F7(e): the state-dir flock refuses a second dispatcher (naming the holder
// pid), is released when the holder's file closes, and leaves the lock file in
// place. Counterfactual run by hand: replacing the Flock call with a nil error
// let the second acquire succeed, RED.
func TestStateDirLock_SecondDispatcherRefused(t *testing.T) {
	dir := t.TempDir()
	a, err := acquireHostDispatchLock(dir)
	if err != nil {
		t.Fatal(err)
	}
	_, err = acquireHostDispatchLock(dir)
	if err == nil || !strings.Contains(err.Error(), hdStateDirLocked) || !strings.Contains(err.Error(), "pid "+strconv.Itoa(os.Getpid())) {
		t.Fatalf("second lock: err = %v; want %s naming pid %d", err, hdStateDirLocked, os.Getpid())
	}
	assertMode(t, filepath.Join(dir, hostDispatchLockFile), 0o600)
	a.unlock()
	if _, err := os.Stat(filepath.Join(dir, hostDispatchLockFile)); err != nil {
		t.Fatalf("unlock removed the lock file (a contender could lock a fresh inode): %v", err)
	}
	b, err := acquireHostDispatchLock(dir)
	if err != nil {
		t.Fatalf("lock not free after the holder released it: %v", err)
	}
	b.unlock()
}

// An unopenable lock path (the state dir is missing) refuses state_dir_locked
// naming the path, and a lock file that was removed and re-created between the
// open and the post-flock identity check is refused and closed, never held.
// Counterfactual run by hand: making held() return true let the replaced file
// through with no error, RED.
func TestStateDirLock_OpenAndReplacedRefusals(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "absent")
	if _, err := acquireHostDispatchLock(missing); err == nil || !strings.Contains(err.Error(), hdStateDirLocked) || !strings.Contains(err.Error(), filepath.Join(missing, hostDispatchLockFile)) {
		t.Fatalf("missing state dir: err = %v; want %s naming the lock path", err, hdStateDirLocked)
	}

	dir := t.TempDir()
	path := filepath.Join(dir, hostDispatchLockFile)
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	l, err := finishHostDispatchLock(f, path)
	if err == nil || l != nil || !strings.Contains(err.Error(), hdStateDirLocked) || !strings.Contains(err.Error(), "was replaced") {
		t.Fatalf("replaced lock file: lock = %v, err = %v; want %s ... was replaced", l, err, hdStateDirLocked)
	}
	if _, serr := f.Stat(); serr == nil {
		t.Fatal("the refused lock's file is still open")
	}
}

// hdContend starts n contenders at once over dir. Each winner holds the lock
// for a while and records how many winners were inside together.
func hdContend(t *testing.T, dir string, n int) (winners, maxInside int) {
	t.Helper()
	var (
		mu     sync.Mutex
		inside int
		wg     sync.WaitGroup
	)
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			lock, err := acquireHostDispatchLock(dir)
			if err != nil {
				if !strings.Contains(err.Error(), hdStateDirLocked) {
					t.Errorf("contender error = %v; want %s", err, hdStateDirLocked)
				}
				return
			}
			mu.Lock()
			winners++
			inside++
			if inside > maxInside {
				maxInside = inside
			}
			mu.Unlock()
			time.Sleep(50 * time.Millisecond) // the protected tick work
			if !lock.held() {
				t.Error("a winner lost its lock mid-hold")
			}
			mu.Lock()
			inside--
			mu.Unlock()
			lock.unlock()
		}()
	}
	close(start)
	wg.Wait()
	return winners, maxInside
}

// 8c4a6c05: concurrent dispatcher starts over one state dir; at most one is
// ever inside the protected work. Counterfactual run by hand: replacing the
// Flock call with a nil error let every contender in together, RED.
func TestStateDirLock_ConcurrentStartsExclusive(t *testing.T) {
	for round := 0; round < 5; round++ {
		winners, maxInside := hdContend(t, t.TempDir(), 16)
		if winners < 1 || maxInside != 1 {
			t.Fatalf("round %d: winners=%d max inside together=%d; want >=1 and exactly 1", round, winners, maxInside)
		}
	}
}

// 8c4a6c05: a dead holder's lock (an old pid file, a crashed process whose
// file the kernel closed) is taken over by exactly one of many concurrent
// contenders; none of them removes another's lock. Counterfactual run by
// hand: replacing the Flock call with a nil error let every contender take
// it over together, RED.
func TestStateDirLock_StaleTakeoverExclusive(t *testing.T) {
	dir := t.TempDir()
	// A pre-flock pid file naming a dead pid, then a holder that crashes: its
	// file is closed without the unlock path (the kernel's release on exit).
	if err := os.WriteFile(filepath.Join(dir, hostDispatchLockFile), []byte("2147483646"), 0o600); err != nil {
		t.Fatal(err)
	}
	crashed, err := acquireHostDispatchLock(dir)
	if err != nil {
		t.Fatalf("a stale pid file blocked the lock: %v", err)
	}
	_ = crashed.f.Close()
	for round := 0; round < 5; round++ {
		winners, maxInside := hdContend(t, dir, 16)
		if winners < 1 || maxInside != 1 {
			t.Fatalf("round %d: winners=%d max inside together=%d; want >=1 and exactly 1", round, winners, maxInside)
		}
	}
}

// A dispatcher whose lock file was removed and re-created (so another
// dispatcher could lock the new file) stops at its next tick before any
// request. Counterfactual run by hand: making held() return true let the
// tick proceed with no lock-lost error, RED.
func TestStateDirLock_ReplacedLockStopsTick(t *testing.T) {
	lh := newHDLoopHarness(t)
	l := lh.loop(nil)
	lock, err := acquireHostDispatchLock(lh.dir)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.unlock()
	l.lockHeld = lock.held
	lockPath := filepath.Join(lh.dir, hostDispatchLockFile)
	if err := os.Remove(lockPath); err != nil {
		t.Fatal(err)
	}
	other, err := acquireHostDispatchLock(lh.dir)
	if err != nil {
		t.Fatalf("the replacement lock: %v", err)
	}
	defer other.unlock()
	lh.add(0, nil)
	if err := l.tick(context.Background()); err == nil || !strings.Contains(err.Error(), hdRefuseLockLost) {
		t.Fatalf("tick with a replaced lock: err = %v; want %s", err, hdRefuseLockLost)
	}
	if lh.b.count(func(hdRequest) bool { return true }) != 0 || len(lh.listQuery) != 0 {
		t.Fatal("a dispatcher that lost its lock still made requests")
	}
}

// 667525a3: older runs whose marker the server keeps refusing (later-wave
// children held at 409 dependency_not_satisfied) cannot spend every tick's
// budget: a held run moves last, so a newer admissible run is spawned on the
// next tick, and each held dispatch records one row, not one per tick.
// Counterfactual run by hand: dropping `|| o.Held` from record() left the
// newer run unspawned after 3 ticks, RED.
func TestTick_HeldOlderRunsDoNotStarveNewer(t *testing.T) {
	lh := newHDLoopHarness(t)
	held := map[string]bool{}
	for i := 0; i < hostDispatchDefaultPerTick; i++ {
		r := lh.add(-time.Duration(10-i)*time.Hour, nil)
		held[r.ID] = true
	}
	newer := lh.add(0, nil)
	lh.b.marker = func(runID, _ string) (int, string) {
		if held[runID] {
			return 409, apiErrBody("dependency_not_satisfied", "wave 1 is not integrated")
		}
		return 200, `{"transitioned":true,"stage_state":"dispatched"}`
	}
	l := lh.loop(func(c *HostDispatcherConfig) { c.PerTickCap = hostDispatchDefaultPerTick })
	lh.tick(l)
	if markersFor(lh.b, newer.ID) != 0 {
		t.Fatal("tick 1 reached the newer run; the fixture needs per-tick-cap held runs ahead of it")
	}
	for tick := 2; tick <= 3 && lh.spawner.n() == 0; tick++ {
		lh.tick(l)
	}
	if lh.spawner.n() != 1 || lh.spawner.spawns[0].Run != newer.ID {
		t.Fatalf("spawns = %+v; want the newer run spawned by tick 3", lh.spawner.spawns)
	}
	if len(lh.b.acts) != hostDispatchDefaultPerTick+1 {
		t.Fatalf("run_auto_driven rows = %d; want one per held dispatch plus the spawn (%d)", len(lh.b.acts), hostDispatchDefaultPerTick+1)
	}
}

// #5246: within the deprioritised tier (tier 5), a run held once and admissible again
// is reached even while older runs stay held. PerTickCap+1 older runs are held
// forever and one newer run is held until the test clears it. Tier 5 rotates
// least-recently-evaluated first, so after the hold clears the newer run is
// re-evaluated within ceil((held+1)/PerTickCap) = 2 ticks (the bound holds over
// ticks that COMPLETE the candidate pass without a host_memory_pressure stop
// and while tiers 1 to 4 leave budget; this fixture has neither). Under a
// created_at-only tier 5 the first PerTickCap older runs take the whole budget
// on every tick and the newer run is never evaluated.
// Counterfactuals run by hand, each RED: `if la != lb {` -> `if false {` in
// order (the newer run is starved); deleting the `l.lastEvaluated[run.ID] =
// l.evalTick` stamp (every stamp reads 0, same starvation); deleting the
// `delete(l.lastEvaluated, id)` prune (the post-spawn bounded-map assertion).
func TestTick_OnceHeldNewerRunReachedWithinDeprioritisedRank(t *testing.T) {
	lh := newHDLoopHarness(t)
	perTick := hostDispatchDefaultPerTick
	older := map[string]bool{}
	for i := 0; i < perTick+1; i++ {
		r := lh.add(-time.Duration(10-i)*time.Hour, nil)
		older[r.ID] = true
	}
	newer := lh.add(0, nil)
	var newerHeld atomic.Bool
	newerHeld.Store(true)
	lh.b.marker = func(runID, _ string) (int, string) {
		if older[runID] || (runID == newer.ID && newerHeld.Load()) {
			return 409, apiErrBody("dependency_not_satisfied", "wave 1 is not integrated")
		}
		return 200, `{"transitioned":true,"stage_state":"dispatched"}`
	}
	l := lh.loop(func(c *HostDispatcherConfig) { c.PerTickCap = perTick })

	postsBefore := 0
	tickBounded := func(label string) {
		t.Helper()
		lh.tick(l)
		total := lh.b.count(isMarkerReq)
		if got := total - postsBefore; got > perTick {
			t.Fatalf("%s: %d marker POSTs; the per-tick budget bounds them at %d", label, got, perTick)
		}
		postsBefore = total
	}

	// Fixture guard: the newer run must be held (and so deprioritised) by tick 2.
	heldAt := 0
	for tick := 1; tick <= 2 && heldAt == 0; tick++ {
		tickBounded("hold phase")
		if o, ok := outcomeFor(l, newer.ID); ok && o.Held && o.Refusal == "dependency_not_satisfied" {
			heldAt = tick
		}
	}
	if heldAt == 0 {
		t.Fatalf("the newer run was not held by tick 2 (outcome %+v); the fixture needs it evaluated and held", l.outcomes)
	}
	if lh.spawner.n() != 0 {
		t.Fatalf("spawns = %+v during the hold; want none", lh.spawner.spawns)
	}

	newerHeld.Store(false)
	deprioritised := perTick + 2                     // perTick+1 older runs plus the newer one
	bound := (deprioritised + perTick - 1) / perTick // ceil(N / PerTickCap)
	for tick := 1; tick <= bound && lh.spawner.n() == 0; tick++ {
		tickBounded("after the hold cleared")
	}
	if lh.spawner.n() != 1 || lh.spawner.spawns[0].Run != newer.ID {
		t.Fatalf("spawns = %+v; want exactly the newer run within %d ticks of the hold clearing", lh.spawner.spawns, bound)
	}

	// Pruning: the spawned run left the deprioritised set, and the rotation
	// state is bounded by that set.
	if _, ok := l.lastEvaluated[newer.ID]; ok {
		t.Fatalf("lastEvaluated still has the spawned run %s; the map must be pruned to the deprioritised set", newer.ID)
	}
	for id := range l.lastEvaluated {
		if !l.deprioritised[id] {
			t.Fatalf("lastEvaluated[%s] outlives the deprioritised set %v", id, l.deprioritised)
		}
	}
}

// #5246: order's tier 5 is least-recently-evaluated first, then created_at and
// id. The seeded lastEvaluated values deliberately invert created_at order, so
// a created_at-only tier 5 fails the assertion.
func TestOrder_DeprioritisedLeastRecentlyEvaluatedFirst(t *testing.T) {
	base := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	run := func(id string, createdOffset time.Duration) Run {
		return Run{ID: id, CreatedAt: base.Add(createdOffset)}
	}
	now := base.Add(3 * time.Minute)
	l := &hostDispatchLoop{
		// Both records are live (last queued answer 10s ago); Since orders
		// tier 1.
		now: func() time.Time { return now },
		queued: map[string]hdQueueRecord{
			"q-late":  {Since: base.Add(2 * time.Minute), LastQueued: now.Add(-10 * time.Second)},
			"q-early": {Since: base.Add(time.Minute), LastQueued: now.Add(-10 * time.Second)},
		},
		deprioritised: map[string]bool{"d-old": true, "d-mid": true, "d-new": true, "d-tie-x": true, "d-tie-y": true},
		lastEvaluated: map[string]uint64{"d-old": 5, "d-mid": 2, "d-new": 2, "d-tie-x": 7, "d-tie-y": 7},
	}
	runs := []Run{
		run("d-tie-y", time.Hour),
		run("d-new", 3*time.Hour),
		run("n-new", 5*time.Hour),
		run("d-old", 0),
		run("q-late", 9*time.Hour),
		run("d-tie-x", time.Hour),
		run("n-old", 4*time.Hour),
		run("d-mid", 2*time.Hour),
		run("q-early", 8*time.Hour),
	}
	l.order(runs)
	var got []string
	for _, r := range runs {
		got = append(got, r.ID)
	}
	want := []string{
		"q-early", "q-late", // tier 1: oldest queue episode first
		"n-old", "n-new", // tier 4: created_at
		"d-mid", "d-new", // tier 5: lastEvaluated 2, then created_at
		"d-old",              // lastEvaluated 5, though it is the oldest run
		"d-tie-x", "d-tie-y", // lastEvaluated 7, same created_at: id
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("order = %v; want %v", got, want)
	}
}

// hdUnsetDeclarationEnv unsets the three host-declaration variables for the
// test (restored at cleanup), so a value in the developer's shell cannot arm
// the startup gate of a RunHostDispatcher-level test.
func hdUnsetDeclarationEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{hostCapacityEnv, hostImplementLimitEnv, hostGroupLimitsEnv} {
		t.Setenv(k, "")
		if err := os.Unsetenv(k); err != nil {
			t.Fatal(err)
		}
	}
}

// TestRunHostDispatcher_ConfigRefusals: RunHostDispatcher refuses an
// unconfined or out-of-bound configuration before touching the state dir.
func TestRunHostDispatcher_ConfigRefusals(t *testing.T) {
	hdUnsetDeclarationEnv(t)
	dir := filepath.Join(t.TempDir(), "state")
	ctx := context.Background()
	if err := RunHostDispatcher(ctx, HostDispatcherConfig{StateDir: dir}); err == nil || !strings.Contains(err.Error(), "allowed root") {
		t.Fatalf("no roots: err = %v", err)
	}
	if err := RunHostDispatcher(ctx, HostDispatcherConfig{StateDir: dir, AllowedRoots: []string{"/tmp"}, Interval: 31 * time.Second}); err == nil || !strings.Contains(err.Error(), "30s") {
		t.Fatalf("31s interval: err = %v; want a refusal naming the 30s bound", err)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a refused config created the state dir: %v", err)
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	err := RunHostDispatcher(cctx, HostDispatcherConfig{StateDir: dir, AllowedRoots: []string{"/tmp"}, BackendURL: "http://127.0.0.1:1", RunnerBinary: "/bin/true", Log: io.Discard})
	if err != nil {
		t.Fatalf("pre-cancelled run: %v; want one tick then a clean exit", err)
	}
	st, serr := ReadHostDispatcherStatus(dir)
	if serr != nil || st.LastTickAt.IsZero() || st.LastRefusalCode != hdRefuseListFailed {
		t.Fatalf("status after one tick = %+v, %v; want a tick with list_runs_failed", st, serr)
	}
	lock, lerr := acquireHostDispatchLock(dir)
	if lerr != nil {
		t.Fatalf("clean exit did not release the lock: %v", lerr)
	}
	lock.unlock()
}

// TestRunHostDispatcher_RefusesInvalidHostCapacity (#4241): an invalid
// FISHHAWK_HOST_CAPACITY refuses the start with an error naming the variable,
// before the state dir is created or locked. The config is otherwise valid
// and the context pre-cancelled, so without the check the dispatcher would
// tick once, create the state dir and exit cleanly.
func TestRunHostDispatcher_RefusesInvalidHostCapacity(t *testing.T) {
	hdUnsetDeclarationEnv(t)
	t.Setenv(hostCapacityEnv, "0")
	dir := filepath.Join(t.TempDir(), "state")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := RunHostDispatcher(ctx, HostDispatcherConfig{StateDir: dir, AllowedRoots: []string{"/tmp"}, BackendURL: "http://127.0.0.1:1", RunnerBinary: "/bin/true", Log: io.Discard})
	if err == nil || !errors.Is(err, errInvalidHostCapacity) || !strings.Contains(err.Error(), hostCapacityEnv) {
		t.Fatalf("err = %v, want a refusal naming %s", err, hostCapacityEnv)
	}
	if _, serr := os.Stat(dir); !errors.Is(serr, os.ErrNotExist) {
		t.Fatalf("a refused start created the state dir: %v", serr)
	}
}

// --- #5402: per-run refusals, completed-tick health, shared helpers ---------

// hdStatusFileRaw reads status.json as raw JSON, so a test sees exactly what
// the writer put in the FILE (absent keys included).
func hdStatusFileRaw(t *testing.T, dir string) map[string]json.RawMessage {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, hostDispatchStatusFile))
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("decode status.json: %v", err)
	}
	return m
}

func hdMustStatus(t *testing.T, dir string) HostDispatcherStatus {
	t.Helper()
	st, err := ReadHostDispatcherStatus(dir)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func hdHasControlRune(s string) bool {
	for _, r := range s {
		if unicode.IsControl(r) {
			return true
		}
	}
	return false
}

// Item 4: a non-benign refusal is recorded per run in the FILE, the spawned
// run has no entry, and the global last_refusal_* fields are unchanged. The
// writer bounds the detail (S4).
func TestHostDispatchLoop_RunRefusals_RecordedPerRun(t *testing.T) {
	lh := newHDLoopHarness(t)
	spawned := lh.add(0, nil)
	capped := lh.add(time.Minute, nil)
	l := lh.loop(func(c *HostDispatcherConfig) { c.DailyCap = 1 })
	lh.tick(l)
	st := hdMustStatus(t, lh.dir)
	ref, ok := st.RunRefusals[capped.ID]
	if !ok {
		t.Fatalf("status.json run_refusals = %+v; want an entry for the capped run %s", st.RunRefusals, capped.ID)
	}
	if ref.RunID != capped.ID || ref.Code != hdRefuseCapDaily || ref.StageID != capped.Stages[0].ID || !ref.FirstAt.Equal(lh.clock) || !ref.LastAt.Equal(lh.clock) {
		t.Fatalf("entry = %+v; want run %s, %s, stage %s, first_at == last_at == %s", ref, capped.ID, hdRefuseCapDaily, capped.Stages[0].ID, lh.clock)
	}
	if _, ok := st.RunRefusals[spawned.ID]; ok || lh.spawner.n() != 1 {
		t.Fatalf("spawned run has an entry (%v) or spawns = %d; want no entry and one spawn", ok, lh.spawner.n())
	}
	if st.LastRefusalCode != hdRefuseCapDaily || st.LastRefusalRunID != capped.ID || st.LastRefusalStageID != capped.Stages[0].ID {
		t.Fatalf("global last refusal = %q run=%s stage=%s; want %s for %s", st.LastRefusalCode, st.LastRefusalRunID, st.LastRefusalStageID, hdRefuseCapDaily, capped.ID)
	}

	// The writer bound: a long detail with control characters.
	long := strings.Repeat("x", 2500) + "\n\x1b[31m" + strings.Repeat("y", 2490)
	l.record(hostDispatchOutcome{RunID: capped.ID, StageID: capped.Stages[0].ID, Refusal: "marker_refused_by_test", Detail: long}, map[string]bool{}, nil)
	l.writeStatus()
	st = hdMustStatus(t, lh.dir)
	d := st.RunRefusals[capped.ID].Detail
	if len(d) == 0 || len(d) > hostDispatchTextMax || hdHasControlRune(d) || !utf8.ValidString(d) {
		t.Fatalf("file detail is %d bytes (control rune %v); want 1..%d bytes, utf8, no control rune", len(d), hdHasControlRune(d), hostDispatchTextMax)
	}
}

// Item 5: a spawn clears the run's entry, a benign outcome clears it (C is
// still a candidate, so only that branch removes it), and a run that is no
// longer a candidate (terminal) is pruned.
func TestHostDispatchLoop_RunRefusals_ClearedAndPruned(t *testing.T) {
	lh := newHDLoopHarness(t)
	later := filepath.Join(lh.root, "later")
	a := lh.add(0, func(r *hdRun) { r.WorkingDir = later })
	b := lh.add(time.Minute, func(r *hdRun) { r.Link = hdLinked("paused") })
	c := lh.add(2*time.Minute, func(r *hdRun) { r.WorkingDir = filepath.Join(lh.root, "never") })
	l := lh.loop(nil)
	lh.tick(l)
	st := hdMustStatus(t, lh.dir)
	if st.RunRefusals[a.ID].Code != hdRefuseWorkingDirAbsent || st.RunRefusals[b.ID].Code != hdRefuseCampaignNotRunning || st.RunRefusals[c.ID].Code != hdRefuseWorkingDirAbsent {
		t.Fatalf("tick 1 run_refusals = %+v; want A and C %s, B %s", st.RunRefusals, hdRefuseWorkingDirAbsent, hdRefuseCampaignNotRunning)
	}
	if err := os.Mkdir(later, 0o755); err != nil {
		t.Fatal(err)
	}
	lh.b.mu.Lock()
	b.State = "succeeded"
	c.AutoDispatch = false // tick 2 reads the benign not_eligible
	lh.b.mu.Unlock()
	lh.clock = lh.clock.Add(30 * time.Second)
	lh.tick(l)
	if lh.spawner.n() != 1 || lh.spawner.spawns[0].Run != a.ID {
		t.Fatalf("tick 2 spawns = %+v; want A spawned", lh.spawner.spawns)
	}
	st = hdMustStatus(t, lh.dir)
	if ref, ok := st.RunRefusals[a.ID]; ok {
		t.Fatalf("A's entry survived its spawn: %+v", ref)
	}
	if ref, ok := st.RunRefusals[b.ID]; ok {
		t.Fatalf("terminal B's entry was not pruned: %+v", ref)
	}
	if ref, ok := st.RunRefusals[c.ID]; ok {
		t.Fatalf("C's entry survived a benign outcome: %+v", ref)
	}
	if _, ok := hdStatusFileRaw(t, lh.dir)["run_refusals"]; ok {
		t.Fatal("status.json still carries a run_refusals key with no entries")
	}
}

// Item 6: a repeated refusal is logged once per run; first_at is kept and
// last_at advances; a code change logs again and resets first_at.
func TestHostDispatchLoop_RepeatedRefusalLoggedOnce(t *testing.T) {
	lh := newHDLoopHarness(t)
	later := filepath.Join(lh.root, "later")
	r := lh.add(0, func(r *hdRun) { r.WorkingDir = later })
	var logBuf bytes.Buffer
	l := lh.loop(func(c *HostDispatcherConfig) { c.Log = &logBuf })
	lines := func() int { return strings.Count(logBuf.String(), "refused run="+r.ID) }
	t0 := lh.clock
	for i := 0; i < 3; i++ {
		lh.tick(l)
		lh.clock = lh.clock.Add(30 * time.Second)
	}
	if n := lines(); n != 1 {
		t.Fatalf("refused lines after 3 identical refusals = %d; want 1:\n%s", n, logBuf.String())
	}
	ref := hdMustStatus(t, lh.dir).RunRefusals[r.ID]
	if !ref.FirstAt.Equal(t0) || !ref.LastAt.Equal(t0.Add(60*time.Second)) {
		t.Fatalf("entry = %+v; want first_at %s kept and last_at %s", ref, t0, t0.Add(60*time.Second))
	}
	if err := os.Mkdir(later, 0o755); err != nil {
		t.Fatal(err)
	}
	lh.b.mu.Lock()
	r.Link = hdLinked("paused")
	lh.b.mu.Unlock()
	lh.tick(l)
	if n := lines(); n != 2 {
		t.Fatalf("refused lines after a code change = %d; want 2:\n%s", n, logBuf.String())
	}
	ref = hdMustStatus(t, lh.dir).RunRefusals[r.ID]
	if ref.Code != hdRefuseCampaignNotRunning || !ref.FirstAt.Equal(lh.clock) {
		t.Fatalf("entry after the change = %+v; want %s with first_at reset to %s", ref, hdRefuseCampaignNotRunning, lh.clock)
	}
}

// Item 7 (R2): every non-paused early return records last_tick_failure, so a
// dispatcher whose ticks fail reads failing rather than live; a paused tick
// records none; a completed tick clears it.
func TestTick_EarlyReturnRecordsTickFailure(t *testing.T) {
	rows := []struct {
		code  string
		fault func(lh *hdLoopHarness, l *hostDispatchLoop)
	}{
		{hdRefuseLockLost, func(_ *hdLoopHarness, l *hostDispatchLoop) { l.lockHeld = func() bool { return false } }},
		{hdRefuseLedgerRead, func(lh *hdLoopHarness, _ *hostDispatchLoop) {
			path := filepath.Join(lh.dir, hostDispatchLedgerFile)
			target := filepath.Join(lh.t.TempDir(), "ledger.json")
			if err := os.WriteFile(target, []byte(`{}`), 0o600); err != nil {
				lh.t.Fatal(err)
			}
			if err := os.Remove(path); err != nil {
				lh.t.Fatal(err)
			}
			if err := os.Symlink(target, path); err != nil {
				lh.t.Fatal(err)
			}
		}},
		{hdRefuseLedgerWrite, func(_ *hdLoopHarness, l *hostDispatchLoop) {
			l.writeFile = func(dir, name string, data []byte) error {
				if name == hostDispatchLedgerFile {
					return errors.New("disk full")
				}
				return writeHostDispatchFile(dir, name, data)
			}
		}},
		{hdRefuseListFailed, func(lh *hdLoopHarness, _ *hostDispatchLoop) {
			lh.mu.Lock()
			lh.listCode = 500
			lh.mu.Unlock()
		}},
	}
	for _, row := range rows {
		t.Run(row.code, func(t *testing.T) {
			lh := newHDLoopHarness(t)
			l := lh.loop(nil)
			t0 := lh.clock
			lh.tick(l)
			t1 := t0.Add(30 * time.Second)
			lh.clock = t1
			row.fault(lh, l)
			_ = l.tick(context.Background()) // state_dir_lock_lost returns its error
			st := hdMustStatus(t, lh.dir)
			if !st.LastTickAt.Equal(t1) || !st.LastCompleteTickAt.Equal(t0) {
				t.Fatalf("last_tick_at=%s last_complete_tick_at=%s; want %s and %s", st.LastTickAt, st.LastCompleteTickAt, t1, t0)
			}
			if st.LastTickFailure == nil || st.LastTickFailure.Code != row.code || !st.LastTickFailure.At.Equal(t1) {
				t.Fatalf("last_tick_failure = %+v; want {%s %s}", st.LastTickFailure, row.code, t1)
			}
			if got := st.State(t1); got != "failing" {
				t.Fatalf("State = %q; want failing", got)
			}
			if row.code != hdRefuseListFailed {
				return
			}
			// Recovery: the fault clears and a completed tick drops the failure.
			lh.mu.Lock()
			lh.listCode = 0
			lh.mu.Unlock()
			t2 := t1.Add(30 * time.Second)
			lh.clock = t2
			lh.tick(l)
			if _, ok := hdStatusFileRaw(t, lh.dir)["last_tick_failure"]; ok {
				t.Fatal("status.json still carries last_tick_failure after a completed tick")
			}
			if st := hdMustStatus(t, lh.dir); !st.LastCompleteTickAt.Equal(t2) || st.State(t2) != "live" {
				t.Fatalf("after recovery last_complete_tick_at=%s state=%s; want %s, live", st.LastCompleteTickAt, st.State(t2), t2)
			}
		})
	}
	t.Run("paused", func(t *testing.T) {
		lh := newHDLoopHarness(t)
		l := lh.loop(nil)
		t0 := lh.clock
		lh.tick(l)
		t1 := t0.Add(30 * time.Second)
		lh.clock = t1
		if err := SetHostDispatcherPaused(lh.dir, true); err != nil {
			t.Fatal(err)
		}
		lh.tick(l)
		st := hdMustStatus(t, lh.dir)
		if !st.Paused || st.LastTickFailure != nil || !st.LastCompleteTickAt.Equal(t0) || st.State(t1) != "paused" {
			t.Fatalf("paused tick: paused=%v failure=%+v last_complete=%s state=%s; want true, nil, %s, paused", st.Paused, st.LastTickFailure, st.LastCompleteTickAt, st.State(t1), t0)
		}
	})
}

// Item 8: State's order and the S3 unknown-zero rule, on constructed statuses.
func TestHostDispatcherStatus_State(t *testing.T) {
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	iv := 30 * time.Second
	ago := func(n int) time.Time { return now.Add(-time.Duration(n) * iv) }
	fail := func(at time.Time) *hostDispatchTickFailure {
		return &hostDispatchTickFailure{Code: hdRefuseListFailed, At: at}
	}
	rows := []struct {
		name string
		st   HostDispatcherStatus
		want string
	}{
		{"live", HostDispatcherStatus{LastTickAt: ago(0), LastCompleteTickAt: ago(0)}, "live"},
		{"stale last tick", HostDispatcherStatus{LastTickAt: ago(4), LastCompleteTickAt: ago(4)}, "stale"},
		{"paused, old completed pass", HostDispatcherStatus{LastTickAt: ago(0), LastCompleteTickAt: ago(10), Paused: true}, "paused"},
		{"failure newer than last complete", HostDispatcherStatus{LastTickAt: ago(0), LastCompleteTickAt: ago(1), LastTickFailure: fail(ago(0))}, "failing"},
		{"failure older than last complete", HostDispatcherStatus{LastTickAt: ago(0), LastCompleteTickAt: ago(0), LastTickFailure: fail(ago(1))}, "live"},
		{"completed pass stale, no failure", HostDispatcherStatus{LastTickAt: ago(0), LastCompleteTickAt: ago(4)}, "stale"},
		{"S3 zero complete, fresh tick", HostDispatcherStatus{LastTickAt: ago(0)}, "live"},
		{"S3 zero complete, old tick", HostDispatcherStatus{LastTickAt: ago(4)}, "stale"},
		{"S3 zero complete, fresh failure", HostDispatcherStatus{LastTickAt: ago(0), LastTickFailure: fail(ago(0))}, "failing"},
	}
	for _, row := range rows {
		row.st.IntervalSeconds = iv.Seconds()
		if got := row.st.State(now); got != row.want {
			t.Errorf("%s: State = %q; want %q", row.name, got, row.want)
		}
	}
}

// Item 14 (S4): the shared text bound.
func TestBoundHostDispatchText(t *testing.T) {
	if got := boundHostDispatchText(strings.Repeat("a", 5000)); len(got) != hostDispatchTextMax {
		t.Errorf("5000-byte ASCII: len = %d; want %d", len(got), hostDispatchTextMax)
	}
	// 299 ASCII bytes then a 3-byte rune: the 300-byte cut falls inside it.
	split := strings.Repeat("a", 299) + "€" + "tail"
	if got := boundHostDispatchText(split); len(got) > hostDispatchTextMax || !utf8.ValidString(got) || got != strings.Repeat("a", 299) {
		t.Errorf("mid-rune cut: %d bytes valid=%v; want the 299-byte prefix", len(got), utf8.ValidString(got))
	}
	rows := map[string]string{
		"a\x1b[31mb\nc\u0085d": "a[31mbcd",
		"a\xffb":               "ab",
		"short clean text":     "short clean text",
		"tab\there\x7f":        "tabhere",
	}
	for in, want := range rows {
		if got := boundHostDispatchText(in); got != want {
			t.Errorf("boundHostDispatchText(%q) = %q; want %q", in, got, want)
		}
	}
}

// #5485 done-means: a re-opened implement stage whose lineage lock is still
// held by a live runner (the succeeded acceptance tearing down its preview) is
// deferred by a real tick with no marker and no spawn, and recorded in
// run_refusals; the first tick after the lock frees spawns it exactly once and
// clears the entry.
func TestTick_LineageLockHeldDefersReopenedImplementUntilFreed(t *testing.T) {
	lh := newHDLoopHarness(t)
	r := lh.add(0, func(r *hdRun) {
		r.Stages = []Stage{
			{ID: uuid.NewString(), RunID: r.ID, Sequence: 1, Type: "plan", State: "succeeded", UpdatedAt: lh.clock},
			{ID: uuid.NewString(), RunID: r.ID, Sequence: 2, Type: "implement", State: "awaiting_host_dispatch", UpdatedAt: lh.clock},
			{ID: uuid.NewString(), RunID: r.ID, Sequence: 3, Type: "acceptance", State: "succeeded", UpdatedAt: lh.clock},
		}
	})
	lh.setLock(hdHeldLock)
	l := lh.loop(nil)
	lh.tick(l)
	if lh.spawner.n() != 0 || lh.b.count(isMarkerReq) != 0 {
		t.Fatalf("held tick: spawns=%d markers=%d; want 0, 0", lh.spawner.n(), lh.b.count(isMarkerReq))
	}
	ref, ok := hdMustStatus(t, lh.dir).RunRefusals[r.ID]
	if !ok || ref.Code != hdRefuseLineageLockHeld || ref.StageID != r.Stages[1].ID {
		t.Fatalf("run_refusals entry = %+v (present %v); want %s for the implement stage", ref, ok, hdRefuseLineageLockHeld)
	}

	lh.setLock(hostDispatchLineageLock{LockPath: hdHeldLock.LockPath})
	lh.clock = lh.clock.Add(30 * time.Second)
	lh.tick(l)
	if lh.spawner.n() != 1 || lh.spawner.spawns[0].Run != r.ID {
		t.Fatalf("freed tick: spawns=%d; want exactly 1 for run %s", lh.spawner.n(), r.ID)
	}
	if _, ok := hdMustStatus(t, lh.dir).RunRefusals[r.ID]; ok {
		t.Fatal("the run_refusals entry survived the spawn")
	}
}

// E110.50 / #5486 (q), the issue's done-means: a wave-2 child of a held
// decomposed parent carries the inherited hold on its run view. One tick
// spawns nothing and records run_dispatch_held for the child in run_refusals;
// once the hold is dropped, the NEXT tick spawns the child.
func TestTick_RunDispatchHoldParksChildrenUntilCleared(t *testing.T) {
	lh := newHDLoopHarness(t)
	parent := lh.add(0, func(r *hdRun) { r.Stages = nil })
	wave2 := 1
	child := lh.add(time.Second, func(r *hdRun) {
		r.AutoDispatch = false
		r.SliceIndex = &wave2
		r.DecomposedFrom = parent.ID
		r.Stages = []Stage{{ID: uuid.NewString(), RunID: r.ID, Sequence: 1, Type: "implement", State: "awaiting_host_dispatch", UpdatedAt: lh.clock}}
		r.DispatchHold = hdTestHold(parent.ID, true)
	})
	l := lh.loop(nil)
	lh.tick(l)
	if lh.spawner.n() != 0 || lh.b.count(isMarkerReq) != 0 || lh.b.count(isRecordReq) != 0 {
		t.Fatalf("held tick: spawns=%d markers=%d acts=%d; want 0, 0, 0", lh.spawner.n(), lh.b.count(isMarkerReq), lh.b.count(isRecordReq))
	}
	ref, ok := hdMustStatus(t, lh.dir).RunRefusals[child.ID]
	if !ok || ref.Code != hdRefuseRunDispatchHeld || ref.StageID != child.Stages[0].ID {
		t.Fatalf("run_refusals entry = %+v (present %v); want %s for the child's implement stage", ref, ok, hdRefuseRunDispatchHeld)
	}
	// E116.46 / #6198 (D78 condition 1): the heartbeat's run_refusals detail
	// is re-served to readers who may not see the ancestor, so an inherited
	// hold's detail names neither the parent nor the reason.
	if strings.Contains(ref.Detail, hdHoldReason) || strings.Contains(ref.Detail, parent.ID) {
		t.Fatalf("run_refusals detail %q; want neither the held parent nor the hold reason named", ref.Detail)
	}

	lh.b.mu.Lock()
	child.DispatchHold = nil
	lh.b.mu.Unlock()
	lh.clock = lh.clock.Add(30 * time.Second)
	lh.tick(l)
	if lh.spawner.n() != 1 || lh.spawner.spawns[0].Run != child.ID {
		t.Fatalf("cleared tick: spawns=%d; want exactly 1 for child %s", lh.spawner.n(), child.ID)
	}
	if _, ok := hdMustStatus(t, lh.dir).RunRefusals[child.ID]; ok {
		t.Fatal("the run_refusals entry survived the spawn")
	}
}

// ADR-030 Amendment A1 / #5473 (F10): a budget_blocked refusal is recorded
// in run_refusals with its bounded detail, BudgetRefusals returns only the
// budget_blocked entries sorted by run id, and a later clear verdict spawns
// and clears the entry.
func TestHostDispatchLoop_BudgetBlocked_RecordedInRunRefusals(t *testing.T) {
	lh := newHDLoopHarness(t)
	a := lh.add(0, func(r *hdRun) { r.DispatchBudget = hdBlockedBudget(dispatchBudgetSourceLive) })
	b := lh.add(time.Minute, func(r *hdRun) { r.DispatchBudget = hdBlockedBudget(dispatchBudgetSourceAdmission) })
	other := lh.add(2*time.Minute, func(r *hdRun) { r.Link = hdLinked("paused") })
	l := lh.loop(nil)
	lh.tick(l)
	st := hdMustStatus(t, lh.dir)
	for _, r := range []*hdRun{a, b} {
		ref := st.RunRefusals[r.ID]
		if ref.Code != hdRefuseBudgetBlocked || ref.StageID != r.Stages[0].ID || !strings.Contains(ref.Detail, "spent $15.00 of $10.00") {
			t.Fatalf("run %s entry = %+v; want budget_blocked on stage %s with the spend", r.ID, ref, r.Stages[0].ID)
		}
		if len(ref.Detail) > hostDispatchTextMax {
			t.Fatalf("run %s detail is %d bytes; want <= %d", r.ID, len(ref.Detail), hostDispatchTextMax)
		}
	}
	if st.RunRefusals[other.ID].Code != hdRefuseCampaignNotRunning {
		t.Fatalf("paused run entry = %+v; want campaign_not_running", st.RunRefusals[other.ID])
	}
	got := st.BudgetRefusals()
	wantIDs := []string{a.ID, b.ID}
	sort.Strings(wantIDs)
	if len(got) != 2 || got[0].RunID != wantIDs[0] || got[1].RunID != wantIDs[1] {
		t.Fatalf("BudgetRefusals = %+v; want exactly %v in run-id order", got, wantIDs)
	}
	if lh.spawner.n() != 0 {
		t.Fatalf("spawns = %d; want 0 under a blocked budget", lh.spawner.n())
	}

	lh.b.mu.Lock()
	a.DispatchBudget = &runDispatchBudget{Status: dispatchBudgetStatusClear, BudgetSource: dispatchBudgetSourceLive}
	lh.b.mu.Unlock()
	lh.clock = lh.clock.Add(30 * time.Second)
	lh.tick(l)
	if lh.spawner.n() != 1 || lh.spawner.spawns[0].Run != a.ID {
		t.Fatalf("tick 2 spawns = %+v; want A spawned", lh.spawner.spawns)
	}
	st = hdMustStatus(t, lh.dir)
	if _, ok := st.RunRefusals[a.ID]; ok {
		t.Fatalf("A's budget entry survived the clear verdict's spawn: %+v", st.RunRefusals[a.ID])
	}
	if got := st.BudgetRefusals(); len(got) != 1 || got[0].RunID != b.ID {
		t.Fatalf("tick 2 BudgetRefusals = %+v; want only B", got)
	}
}

// --- server heartbeat (#5489) ------------------------------------------------

// hdHeartbeatDelivery is one publish attempt seen by the delivery hook.
type hdHeartbeatDelivery struct {
	hb  hostdispatcher.Heartbeat
	err error
}

// hdLockedLog is a goroutine-safe log sink: the tick and the publisher both log.
type hdLockedLog struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (w *hdLockedLog) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.Write(p)
}

func (w *hdLockedLog) count(sub string) int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return strings.Count(w.b.String(), sub)
}

// hdStartPublisher wires the delivery hook and starts the real publisher; the
// returned channel receives every publish attempt. Cleanup cancels and waits.
func hdStartPublisher(t *testing.T, l *hostDispatchLoop) (<-chan hdHeartbeatDelivery, context.CancelFunc, <-chan struct{}) {
	t.Helper()
	got := make(chan hdHeartbeatDelivery, 16)
	l.heartbeatDelivered = func(hb hostdispatcher.Heartbeat, err error) { got <- hdHeartbeatDelivery{hb, err} }
	ctx, cancel := context.WithCancel(context.Background())
	done := l.startHeartbeatPublisher(ctx)
	t.Cleanup(func() { cancel(); <-done })
	return got, cancel, done
}

func hdAwaitDelivery(t *testing.T, got <-chan hdHeartbeatDelivery, label string) hdHeartbeatDelivery {
	t.Helper()
	select {
	case d := <-got:
		return d
	case <-time.After(5 * time.Second):
		t.Fatalf("%s: no heartbeat delivered within 5s", label)
	}
	return hdHeartbeatDelivery{}
}

func hdHeartbeatPosts(b *hdBackend) []hdRequest {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []hdRequest
	for _, q := range b.reqs {
		if q.Method == http.MethodPost && q.Path == hostdispatcher.HeartbeatRoute {
			out = append(out, q)
		}
	}
	return out
}

// TestHostDispatchLoop_PublishesHeartbeatEachTick (#5489 test 25): a live, a
// paused and a failing tick each deliver one POST whose paused /
// tick_failure_code match status.json, every body passes the server's
// structural Validate, and every request the loop made passes
// hostdispatcher.RouteAllowed: the dispatcher-side request pin for the loop
// (TestHostDispatcher_RequestsStayOnServerAllowlist drives the core and never
// sees the heartbeat).
func TestHostDispatchLoop_PublishesHeartbeatEachTick(t *testing.T) {
	lh := newHDLoopHarness(t)
	lh.add(0, nil)
	l := lh.loop(nil)
	got, _, _ := hdStartPublisher(t, l)

	lh.tick(l)
	live := hdAwaitDelivery(t, got, "live tick")
	if live.err != nil || live.hb.Paused || live.hb.TickFailureCode != "" {
		t.Fatalf("live tick heartbeat = %+v err %v; want unpaused, no tick failure", live.hb, live.err)
	}
	if st := hdMustStatus(t, lh.dir); !live.hb.LastTickAt.Equal(st.LastTickAt) || live.hb.SpawnsToday != st.SpawnsToday || live.hb.InFlight != st.InFlight {
		t.Fatalf("live heartbeat %+v disagrees with status.json %+v", live.hb, st)
	}

	if err := SetHostDispatcherPaused(lh.dir, true); err != nil {
		t.Fatal(err)
	}
	lh.clock = lh.clock.Add(30 * time.Second)
	lh.tick(l)
	paused := hdAwaitDelivery(t, got, "paused tick")
	if st := hdMustStatus(t, lh.dir); !paused.hb.Paused || !st.Paused || !paused.hb.LastTickAt.Equal(st.LastTickAt) {
		t.Fatalf("paused tick heartbeat paused=%v (status.json paused=%v); want both true", paused.hb.Paused, st.Paused)
	}

	if err := SetHostDispatcherPaused(lh.dir, false); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(lh.dir, hostDispatchLedgerFile)
	target := filepath.Join(t.TempDir(), "ledger.json")
	if err := os.WriteFile(target, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(path)
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	lh.clock = lh.clock.Add(30 * time.Second)
	lh.tick(l)
	failing := hdAwaitDelivery(t, got, "failing tick")
	st := hdMustStatus(t, lh.dir)
	if st.LastTickFailure == nil || failing.hb.TickFailureCode != hdRefuseLedgerRead || st.LastTickFailure.Code != hdRefuseLedgerRead || failing.hb.Paused {
		t.Fatalf("failing tick heartbeat tick_failure_code %q paused %v (status.json %+v); want %s", failing.hb.TickFailureCode, failing.hb.Paused, st.LastTickFailure, hdRefuseLedgerRead)
	}

	posts := hdHeartbeatPosts(lh.b)
	if len(posts) != 3 {
		t.Fatalf("heartbeat POSTs = %d; want 3 (one per tick)", len(posts))
	}
	for i, q := range posts {
		var hb hostdispatcher.Heartbeat
		dec := json.NewDecoder(strings.NewReader(q.Body))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&hb); err != nil {
			t.Fatalf("POST %d body does not decode strictly as hostdispatcher.Heartbeat: %v\n%s", i, err, q.Body)
		}
		if err := hb.Validate(); err != nil {
			t.Fatalf("POST %d body fails the server's Validate: %v\n%s", i, err, q.Body)
		}
	}
	lh.b.mu.Lock()
	defer lh.b.mu.Unlock()
	for _, q := range lh.b.reqs {
		p, _, _ := strings.Cut(q.Path, "?")
		if !hostdispatcher.RouteAllowed(q.Method, p) {
			t.Errorf("loop request %s %s is outside the server's host-dispatcher allowlist", q.Method, q.Path)
		}
	}
}

// TestHostDispatchRefusalDisposition (#5489 test 26) pins the heartbeat
// disposition per code, in the overlay's arm order. The review-round holds
// read waiting, not in_flight (condition H2).
func TestHostDispatchRefusalDisposition(t *testing.T) {
	now := hdoNow
	rows := []struct {
		code string
		age  time.Duration
		want hostdispatcher.Disposition
	}{
		{"paused", time.Minute, hostdispatcher.DispositionPaused},
		{"pause_check_failed", time.Minute, hostdispatcher.DispositionPaused},
		{"cap_reached:daily", time.Minute, hostdispatcher.DispositionCapped},
		{"budget_blocked", time.Minute, hostdispatcher.DispositionBudgetBlocked},
		{"budget_check_failed", time.Minute, hostdispatcher.DispositionRefusing},
		{"campaign_not_running", time.Minute, hostdispatcher.DispositionHeld},
		{"campaign_dispatch_held", time.Minute, hostdispatcher.DispositionHeld},
		{"run_dispatch_held", time.Minute, hostdispatcher.DispositionHeld},
		{"dispatch_hold_unavailable", time.Minute, hostdispatcher.DispositionRefusing},
		{"repository_all_stop", time.Minute, hostdispatcher.DispositionHeld},
		{"repository_all_stop", 45 * time.Minute, hostdispatcher.DispositionHeld},
		{"repository_all_stop_unavailable", time.Minute, hostdispatcher.DispositionRefusing},
		{"implement_review_in_flight", time.Minute, hostdispatcher.DispositionWaiting},
		{"implement_review_not_started", 45 * time.Minute, hostdispatcher.DispositionWaiting},
		{"lineage_lock_held", time.Minute, hostdispatcher.DispositionWaiting},
		{"lineage_lock_held", 20 * time.Minute, hostdispatcher.DispositionRefusing},
		{"concurrency_slot_queued", time.Minute, hostdispatcher.DispositionWaiting},
		{"cap_reached:max_in_flight", time.Minute, hostdispatcher.DispositionWaiting},
		{"path_outside_allowed_roots", time.Minute, hostdispatcher.DispositionRefusing},
		{"working_dir_unbound", time.Minute, hostdispatcher.DispositionRefusing},
		{"some_new_code", time.Minute, hostdispatcher.DispositionRefusing},
	}
	for _, r := range rows {
		if got := hostDispatchRefusalDisposition(r.code, now.Add(-r.age), now); got != r.want {
			t.Errorf("hostDispatchRefusalDisposition(%q, first seen %s ago) = %q; want %q", r.code, r.age, got, r.want)
		}
	}
}

// TestHostDispatchLoop_HeartbeatBudgetSource (#5489 test 27): a budget_blocked
// refusal publishes disposition budget_blocked with the budget_source its
// detail names; a detail naming none publishes no budget_source. A tick
// driven without the publisher leaves its snapshot in the mailbox.
func TestHostDispatchLoop_HeartbeatBudgetSource(t *testing.T) {
	lh := newHDLoopHarness(t)
	a := lh.add(0, func(r *hdRun) { r.DispatchBudget = hdBlockedBudget(dispatchBudgetSourceLive) })
	b := lh.add(time.Minute, func(r *hdRun) { r.DispatchBudget = hdBlockedBudget(dispatchBudgetSourceAdmission) })
	l := lh.loop(nil)
	lh.tick(l)
	hb := <-l.heartbeats
	bySrc := map[string]hostdispatcher.RunRefusal{}
	for _, ref := range hb.RunRefusals {
		bySrc[ref.RunID] = ref
	}
	for _, c := range []struct {
		id, src string
	}{{a.ID, dispatchBudgetSourceLive}, {b.ID, dispatchBudgetSourceAdmission}} {
		ref := bySrc[c.id]
		if ref.Disposition != hostdispatcher.DispositionBudgetBlocked || ref.BudgetSource != c.src || !hostdispatcher.RefusalValid(ref) {
			t.Fatalf("run %s heartbeat entry = %+v; want budget_blocked with budget_source %s, on-grammar", c.id, ref, c.src)
		}
	}

	l.runRefusals = map[string]hostDispatchRunRefusal{a.ID: {RunID: a.ID, Code: hdRefuseBudgetBlocked, Detail: "budget over its limit", FirstAt: lh.clock, LastAt: lh.clock}}
	snap := l.heartbeatSnapshot()
	if len(snap.RunRefusals) != 1 || snap.RunRefusals[0].Disposition != hostdispatcher.DispositionBudgetBlocked || snap.RunRefusals[0].BudgetSource != "" {
		t.Fatalf("no-marker budget entry = %+v; want budget_blocked with no budget_source", snap.RunRefusals)
	}
}

// TestHostDispatchLoop_HeartbeatPublishFailureNeverFailsTick (#5489 test 28):
// a 500 then a 404 never fail a tick, status.json is still rewritten, a
// repeated failure is logged once, a distinct one is logged, and after a
// success the same failure is logged again. Each 5xx carries a fresh
// error_ref, as the server's writeError sets the per-request id on every
// 5xx, so "repeated" means the same status and code, not the same string.
func TestHostDispatchLoop_HeartbeatPublishFailureNeverFailsTick(t *testing.T) {
	lh := newHDLoopHarness(t)
	log := &hdLockedLog{}
	l := lh.loop(func(c *HostDispatcherConfig) { c.Log = log })
	got, _, _ := hdStartPublisher(t, l)
	var reqN int
	answer := func(code int) {
		lh.mu.Lock()
		defer lh.mu.Unlock()
		lh.heartbeat = func(w http.ResponseWriter, _ *http.Request) {
			if code == http.StatusOK {
				writeJSON(w, code, `{"dropped_refusals":0}`)
				return
			}
			if code >= http.StatusInternalServerError {
				reqN++
				writeJSON(w, code, fmt.Sprintf(`{"error":{"code":"internal_error","message":"failed to store the heartbeat","error_ref":"req-%d"}}`, reqN))
				return
			}
			writeJSON(w, code, apiErrBody("not_found", "no such route"))
		}
	}
	var prev5xx string
	const line = "heartbeat publish failed"
	steps := []struct {
		code    int
		wantErr bool
		logged  int
	}{
		{http.StatusInternalServerError, true, 1},
		{http.StatusInternalServerError, true, 1},
		{http.StatusNotFound, true, 2},
		{http.StatusOK, false, 2},
		{http.StatusInternalServerError, true, 3},
	}
	for i, step := range steps {
		answer(step.code)
		lh.clock = lh.clock.Add(30 * time.Second)
		if err := l.tick(context.Background()); err != nil {
			t.Fatalf("tick %d returned %v under a %d heartbeat; want nil", i+1, err, step.code)
		}
		if st := hdMustStatus(t, lh.dir); !st.LastTickAt.Equal(lh.clock) {
			t.Fatalf("tick %d: status.json last_tick_at = %s; want %s (still rewritten)", i+1, st.LastTickAt, lh.clock)
		}
		d := hdAwaitDelivery(t, got, fmt.Sprintf("tick %d", i+1))
		if (d.err != nil) != step.wantErr {
			t.Fatalf("tick %d publish err = %v; want error=%v", i+1, d.err, step.wantErr)
		}
		if step.code >= http.StatusInternalServerError {
			// The fixture must vary the error string, or the dedupe key is
			// untested.
			if msg := d.err.Error(); !strings.Contains(msg, "error_ref=req-") || msg == prev5xx {
				t.Fatalf("tick %d 5xx error %q; want a fresh error_ref (previous %q)", i+1, msg, prev5xx)
			}
			prev5xx = d.err.Error()
		}
		if n := log.count(line); n != step.logged {
			t.Fatalf("after tick %d (%d): %d %q lines; want %d\n%s", i+1, step.code, n, line, step.logged, log.b.String())
		}
	}
	if n := len(hdHeartbeatPosts(lh.b)); n != len(steps) {
		t.Fatalf("heartbeat POSTs = %d; want %d (every tick publishes again)", n, len(steps))
	}
}

// TestHostDispatchLoop_HeartbeatLogsDroppedRefusals: a 200 whose
// dropped_refusals is non-zero is logged once per distinct count (a repeat is
// not logged again, a zero resets it), and a dropped count is never a
// publish error.
func TestHostDispatchLoop_HeartbeatLogsDroppedRefusals(t *testing.T) {
	lh := newHDLoopHarness(t)
	log := &hdLockedLog{}
	l := lh.loop(func(c *HostDispatcherConfig) { c.Log = log })
	got, _, _ := hdStartPublisher(t, l)
	const line = "run_refusals entries dropped as off-grammar"
	steps := []struct{ dropped, logged int }{
		{0, 0}, {2, 1}, {2, 1}, {1, 2}, {0, 2}, {1, 3},
	}
	for i, step := range steps {
		lh.mu.Lock()
		lh.heartbeat = func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, http.StatusOK, fmt.Sprintf(`{"dropped_refusals":%d}`, step.dropped))
		}
		lh.mu.Unlock()
		lh.clock = lh.clock.Add(30 * time.Second)
		lh.tick(l)
		if d := hdAwaitDelivery(t, got, fmt.Sprintf("tick %d", i+1)); d.err != nil {
			t.Fatalf("tick %d publish err = %v under dropped_refusals %d; want nil", i+1, d.err, step.dropped)
		}
		if n := log.count(line); n != step.logged {
			t.Fatalf("after tick %d (dropped_refusals %d): %d %q lines; want %d\n%s", i+1, step.dropped, n, line, step.logged, log.b.String())
		}
	}
	if !strings.Contains(log.b.String(), "with 2 run_refusals entries dropped") {
		t.Fatalf("log names no dropped count:\n%s", log.b.String())
	}
}

// hdStallHeartbeat makes the heartbeat handler block until release is closed
// or the request is cancelled; entered receives once per request. release
// is idempotent and also runs at cleanup.
func hdStallHeartbeat(t *testing.T, lh *hdLoopHarness) (entered chan struct{}, releaseFn func()) {
	t.Helper()
	entered = make(chan struct{}, 16)
	release := make(chan struct{})
	var once sync.Once
	releaseFn = func() { once.Do(func() { close(release) }) }
	t.Cleanup(releaseFn)
	lh.mu.Lock()
	lh.heartbeat = func(w http.ResponseWriter, req *http.Request) {
		entered <- struct{}{}
		select {
		case <-release:
		case <-req.Context().Done():
			return
		}
		writeJSON(w, http.StatusOK, `{"dropped_refusals":0}`)
	}
	lh.mu.Unlock()
	return entered, releaseFn
}

// TestHostDispatchLoop_HeartbeatStallNeverDelaysTick (#5489 test 29): with
// the heartbeat handler stalled, three ticks each return in under 1s (the POST
// timeout is 5s). After release the next delivered POST carries tick 3's
// last_tick_at and at most two POSTs were sent: the stalled one, then the
// latest (tick 2's snapshot was replaced in the mailbox).
func TestHostDispatchLoop_HeartbeatStallNeverDelaysTick(t *testing.T) {
	lh := newHDLoopHarness(t)
	l := lh.loop(nil)
	entered, release := hdStallHeartbeat(t, lh)
	got, _, _ := hdStartPublisher(t, l)

	var ticks []time.Time
	for i := range 3 {
		lh.clock = lh.clock.Add(30 * time.Second)
		ticks = append(ticks, lh.clock)
		start := time.Now()
		lh.tick(l)
		if d := time.Since(start); d >= time.Second {
			t.Fatalf("tick %d took %s under a stalled heartbeat; want < 1s", i+1, d)
		}
		if i == 0 {
			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				t.Fatal("the publisher never POSTed tick 1's heartbeat")
			}
		}
	}
	release()
	first := hdAwaitDelivery(t, got, "stalled POST")
	if !first.hb.LastTickAt.Equal(ticks[0]) || first.err != nil {
		t.Fatalf("first delivery last_tick_at %s err %v; want tick 1 (%s), no error", first.hb.LastTickAt, first.err, ticks[0])
	}
	latest := hdAwaitDelivery(t, got, "latest POST")
	if !latest.hb.LastTickAt.Equal(ticks[2]) {
		t.Fatalf("next delivery last_tick_at %s; want tick 3's %s (latest wins)", latest.hb.LastTickAt, ticks[2])
	}
	select {
	case d := <-got:
		t.Fatalf("a third POST was delivered (last_tick_at %s); want at most two", d.hb.LastTickAt)
	case <-time.After(200 * time.Millisecond):
	}
	if n := len(hdHeartbeatPosts(lh.b)); n != 2 {
		t.Fatalf("heartbeat POSTs = %d; want 2", n)
	}
}

// TestHostDispatchLoop_HeartbeatPublisherStopsOnCancel (#5489 test 30):
// cancelling the publisher's context during a stalled POST makes the
// goroutine exit within 1s, well before the 5s POST timeout.
func TestHostDispatchLoop_HeartbeatPublisherStopsOnCancel(t *testing.T) {
	lh := newHDLoopHarness(t)
	l := lh.loop(nil)
	entered, _ := hdStallHeartbeat(t, lh)
	_, cancel, done := hdStartPublisher(t, l)
	lh.tick(l)
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the publisher never POSTed")
	}
	start := time.Now()
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatalf("publisher still running %s after cancel; want exit within 1s", time.Since(start))
	}
}

// TestRunHostDispatcherLoop_PreCancelledNoHeartbeat: run() with a
// pre-cancelled context starts and stops the publisher without a POST.
func TestRunHostDispatcherLoop_PreCancelledNoHeartbeat(t *testing.T) {
	lh := newHDLoopHarness(t)
	l := lh.loop(nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := l.run(ctx); err != nil {
		t.Fatalf("run: %v", err)
	}
	if n := len(hdHeartbeatPosts(lh.b)); n != 0 {
		t.Fatalf("heartbeat POSTs = %d after a pre-cancelled run; want 0", n)
	}
}

// TestRunHostDispatcherLoop_RunStartsHeartbeatPublisher: run() on a live
// context starts the publisher itself, so its first tick reaches the server
// as a heartbeat POST with no test-side publisher; after a cancel run returns
// within 2s. Every other publishing test starts the publisher by hand.
func TestRunHostDispatcherLoop_RunStartsHeartbeatPublisher(t *testing.T) {
	lh := newHDLoopHarness(t)
	l := lh.loop(nil)
	posted := make(chan struct{}, 16)
	lh.mu.Lock()
	lh.heartbeat = func(w http.ResponseWriter, _ *http.Request) {
		posted <- struct{}{}
		writeJSON(w, http.StatusOK, `{"dropped_refusals":0}`)
	}
	lh.mu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errc := make(chan error, 1)
	go func() { errc <- l.run(ctx) }()
	select {
	case <-posted:
	case err := <-errc:
		t.Fatalf("run returned %v before any heartbeat POST", err)
	case <-time.After(5 * time.Second):
		cancel()
		<-errc
		t.Fatal("run() sent no heartbeat POST within 5s; it must start the publisher")
	}
	cancel()
	select {
	case err := <-errc:
		if err != nil {
			t.Fatalf("run: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("run still running 2s after cancel")
	}
}

// TestHostDispatchLoop_HeartbeatBoundsRunRefusals (#5489 test 31): 300
// refusals publish the 256 with the newest last_at, newest first, and the
// snapshot passes the server's Validate. A paused tick leaves run_refusals
// untouched, so the seeded map reaches the snapshot.
func TestHostDispatchLoop_HeartbeatBoundsRunRefusals(t *testing.T) {
	lh := newHDLoopHarness(t)
	l := lh.loop(nil)
	l.runRefusals = map[string]hostDispatchRunRefusal{}
	for i := range 300 {
		id := uuid.NewString()
		at := lh.clock.Add(-time.Duration(i) * time.Second)
		l.runRefusals[id] = hostDispatchRunRefusal{RunID: id, Code: hdRefuseSlotQueued, FirstAt: at, LastAt: at}
	}
	if err := SetHostDispatcherPaused(lh.dir, true); err != nil {
		t.Fatal(err)
	}
	lh.tick(l)
	hb := <-l.heartbeats
	if len(hb.RunRefusals) != hostdispatcher.MaxRunRefusals {
		t.Fatalf("run_refusals = %d entries; want %d", len(hb.RunRefusals), hostdispatcher.MaxRunRefusals)
	}
	oldestKept := lh.clock.Add(-time.Duration(hostdispatcher.MaxRunRefusals-1) * time.Second)
	for i, ref := range hb.RunRefusals {
		if ref.LastAt.Before(oldestKept) {
			t.Fatalf("entry %d last_at %s is older than the 256th newest (%s)", i, ref.LastAt, oldestKept)
		}
		if i > 0 && ref.LastAt.After(hb.RunRefusals[i-1].LastAt) {
			t.Fatalf("entry %d is newer than entry %d; want newest first", i, i-1)
		}
	}
	if err := hb.Validate(); err != nil {
		t.Fatalf("bounded heartbeat fails Validate: %v", err)
	}
}

// TestHostDispatchLoop_WarnsOnTokenLabelMismatch (#5614, ADR-094 A5 label
// match): the server echoes the label it stored the heartbeat under (the
// token subject's). When it differs from this process's resolved label, two
// heartbeats log exactly ONE warning naming both labels and the re-mint
// remedy. A matching echo, and an absent echo (an older server), log nothing.
// An empty resolved label reads as `unknown` and the remedy is
// FISHHAWK_HOST_LABEL, never a re-mint of an empty host-dispatcher/ subject
// (condition C6). Counterfactuals run by hand: removing the mismatch logf
// logged nothing, RED; removing the dedupe logged two warnings, RED.
func TestHostDispatchLoop_WarnsOnTokenLabelMismatch(t *testing.T) {
	const warn = "ADR-094 A5 matches a declaration's label exactly"
	for _, c := range []struct {
		name, resolved, echo string
		want                 int
		contains, absent     []string
	}{
		{
			name: "mismatch", resolved: "Mac", echo: "Bretts-MacBook-Pro", want: 1,
			contains: []string{
				"host-dispatcher/Bretts-MacBook-Pro", `markers send host label "Mac"`, "host:Mac:*",
				"fishhawkd token issue --subject host-dispatcher/Mac", "FISHHAWK_HOST_LABEL=Bretts-MacBook-Pro",
			},
		},
		{name: "match", resolved: "Mac", echo: "Mac", want: 0},
		{name: "older server omits host_label", resolved: "Mac", echo: "", want: 0},
		{
			name: "empty resolved label reads unknown", resolved: "", echo: "Mac", want: 1,
			contains: []string{"host-dispatcher/Mac", `file under host "unknown"`, "host:unknown:*", "Set FISHHAWK_HOST_LABEL=Mac"},
			absent:   []string{"token issue", "--subject host-dispatcher/ ", "host-dispatcher/)"},
		},
		{name: "empty resolved label and unknown token match", resolved: "", echo: "unknown", want: 0},
		{
			name: "control runes in the echo are stripped", resolved: "Mac", echo: "Ev\x07il\nX", want: 1,
			contains: []string{"host-dispatcher/EvilX"}, absent: []string{"\x07", "Evil\n"},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			lh := newHDLoopHarness(t)
			if c.resolved != "" {
				lh.d.r.api.hostLabel = fixedHostLabel(c.resolved)
			}
			log := &hdLockedLog{}
			l := lh.loop(func(cfg *HostDispatcherConfig) { cfg.Log = log })
			if l.hostLabel != c.resolved || l.status.Host != c.resolved {
				t.Fatalf("loop host label = %q / status %q; want %q", l.hostLabel, l.status.Host, c.resolved)
			}
			body := `{"dropped_refusals":0}`
			if c.echo != "" {
				echo, _ := json.Marshal(c.echo)
				body = fmt.Sprintf(`{"dropped_refusals":0,"host_label":%s}`, echo)
			}
			lh.mu.Lock()
			lh.heartbeat = func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, http.StatusOK, body) }
			lh.mu.Unlock()
			got, _, _ := hdStartPublisher(t, l)
			for i := 1; i <= 2; i++ {
				lh.clock = lh.clock.Add(30 * time.Second)
				lh.tick(l)
				if d := hdAwaitDelivery(t, got, fmt.Sprintf("tick %d", i)); d.err != nil {
					t.Fatalf("tick %d publish err = %v; want nil (a mismatch is a warning, not a failure)", i, d.err)
				}
			}
			out := log.b.String()
			if n := log.count(warn); n != c.want {
				t.Fatalf("%d label-mismatch warnings across two heartbeats; want %d\n%s", n, c.want, out)
			}
			for _, sub := range c.contains {
				if !strings.Contains(out, sub) {
					t.Errorf("warning lacks %q:\n%s", sub, out)
				}
			}
			for _, sub := range c.absent {
				if strings.Contains(out, sub) {
					t.Errorf("warning carries %q:\n%s", sub, out)
				}
			}
		})
	}
}

// --- #5616 (ADR-104 A3): declaration, startup gate, share, refresh, interval --

func hdIntp(n int) *int { return &n }

// hdRetainedBody is an A5 server's 200 for a retained declaration.
const hdRetainedBody = `{"dropped_refusals":0,"host_label":"devbox"}`

func (lh *hdLoopHarness) setHeartbeat(code int, body string) {
	lh.mu.Lock()
	defer lh.mu.Unlock()
	lh.heartbeat = func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, code, body) }
}

func (lh *hdLoopHarness) listCount() int {
	lh.mu.Lock()
	defer lh.mu.Unlock()
	return len(lh.listQuery)
}

// TestHostDispatchLoop_HeartbeatDeclarationFields (#5616 test 1): the raw
// heartbeat JSON omits an unset declaration key, and each field is sent
// independently of the others (host_group_limits since #5662). Mutation run:
// always assigning HostCapacity put host_capacity on the "neither" row, RED.
func TestHostDispatchLoop_HeartbeatDeclarationFields(t *testing.T) {
	for _, c := range []struct {
		name           string
		decl           hostDeclaration
		wantCap, wantI string // "" = key absent
		wantG          string // "" = key absent
	}{
		{name: "neither"},
		{name: "capacity only", decl: hostDeclaration{Capacity: hdIntp(4)}, wantCap: "4"},
		{name: "implement only", decl: hostDeclaration{ImplementLimit: hdIntp(2)}, wantI: "2"},
		{name: "both", decl: hostDeclaration{Capacity: hdIntp(4), ImplementLimit: hdIntp(2)}, wantCap: "4", wantI: "2"},
		{name: "group limits only", decl: hostDeclaration{GroupLimits: map[string]int{"verify": 2}}, wantG: `{"verify":2}`},
		{name: "all three", decl: hostDeclaration{Capacity: hdIntp(4), ImplementLimit: hdIntp(2), GroupLimits: map[string]int{"verify": 2}}, wantCap: "4", wantI: "2", wantG: `{"verify":2}`},
	} {
		t.Run(c.name, func(t *testing.T) {
			lh := newHDLoopHarness(t)
			l := lh.loop(nil)
			l.declaration = c.decl
			l.status.LastTickAt = lh.clock
			raw, err := json.Marshal(l.heartbeatSnapshot())
			if err != nil {
				t.Fatal(err)
			}
			var m map[string]json.RawMessage
			if err := json.Unmarshal(raw, &m); err != nil {
				t.Fatal(err)
			}
			for key, want := range map[string]string{hostdispatcher.DeclarationFieldHostCapacity: c.wantCap, hostdispatcher.DeclarationFieldHostImplementLimit: c.wantI, hostdispatcher.DeclarationFieldHostGroupLimits: c.wantG} {
				got, present := m[key]
				if want == "" && present {
					t.Errorf("%s present (%s) in %s; want the key absent", key, got, raw)
				}
				if want != "" && string(got) != want {
					t.Errorf("%s = %s in %s; want %s", key, got, raw, want)
				}
			}
			// A fresh copy: mutating the snapshot never reaches the declaration.
			hb := l.heartbeatSnapshot()
			if hb.HostCapacity != nil && hb.HostCapacity == c.decl.Capacity {
				t.Error("snapshot aliases the declaration's capacity pointer")
			}
			if hb.HostImplementLimit != nil && hb.HostImplementLimit == c.decl.ImplementLimit {
				t.Error("snapshot aliases the declaration's implement-limit pointer")
			}
			if hb.HostGroupLimits != nil {
				hb.HostGroupLimits["verify"] = 9
				if l.declaration.GroupLimits["verify"] != 2 {
					t.Error("snapshot aliases the declaration's group-limits map")
				}
			}
		})
	}
}

// TestRunHostDispatcher_InvalidImplementLimitRefusesStart (#5616 test 2): an
// invalid FISHHAWK_HOST_IMPLEMENT_LIMIT refuses the start naming the variable,
// before the state dir is created. Mechanism: without the check the
// pre-cancelled dispatcher ticks once and creates the dir.
func TestRunHostDispatcher_InvalidImplementLimitRefusesStart(t *testing.T) {
	hdUnsetDeclarationEnv(t)
	t.Setenv(hostImplementLimitEnv, "0")
	dir := filepath.Join(t.TempDir(), "state")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := RunHostDispatcher(ctx, HostDispatcherConfig{StateDir: dir, AllowedRoots: []string{"/tmp"}, BackendURL: "http://127.0.0.1:1", RunnerBinary: "/bin/true", Log: io.Discard})
	if err == nil || !errors.Is(err, errInvalidHostImplementLimit) || !strings.Contains(err.Error(), hostImplementLimitEnv) || !strings.Contains(err.Error(), "1..64") {
		t.Fatalf("err = %v, want a refusal naming %s and 1..64", err, hostImplementLimitEnv)
	}
	if _, serr := os.Stat(dir); !errors.Is(serr, os.ErrNotExist) {
		t.Fatalf("a refused start created the state dir: %v", serr)
	}
}

// TestRunHostDispatcher_DeclarationGatesBeforeAck (#5616 condition C1c): the
// PRODUCTION wiring. With both declaration variables set and a heartbeat
// route that fails, RunHostDispatcher's one tick POSTs a heartbeat carrying
// both fields, then lists no runs and POSTs no marker. Counterfactuals run by
// hand: dropping `l.declaration = decl` in RunHostDispatcher sent no fields
// and listed runs, RED; pre-setting declarationAcked true listed runs, RED.
func TestRunHostDispatcher_DeclarationGatesBeforeAck(t *testing.T) {
	hdUnsetDeclarationEnv(t)
	t.Setenv(hostCapacityEnv, "4")
	t.Setenv(hostImplementLimitEnv, "2")
	var mu sync.Mutex
	var heartbeats []string
	lists, other := 0, 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		mu.Lock()
		defer mu.Unlock()
		switch {
		case req.Method == http.MethodPost && req.URL.Path == hostdispatcher.HeartbeatRoute:
			heartbeats = append(heartbeats, string(body))
			writeJSON(w, http.StatusServiceUnavailable, apiErrBody("unavailable", "down"))
		case req.Method == http.MethodGet && req.URL.Path == "/v0/runs":
			lists++
			writeJSON(w, http.StatusOK, `{"items":[]}`)
		default:
			other++
			writeJSON(w, http.StatusNotFound, apiErrBody("not_found", "no"))
		}
	}))
	t.Cleanup(srv.Close)
	dir := filepath.Join(t.TempDir(), "state")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := RunHostDispatcher(ctx, HostDispatcherConfig{StateDir: dir, AllowedRoots: []string{"/tmp"}, BackendURL: srv.URL, RunnerBinary: "/bin/true", Log: io.Discard}); err != nil {
		t.Fatalf("RunHostDispatcher: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if lists != 0 || other != 0 {
		t.Fatalf("GET /v0/runs = %d, other requests = %d before a retained acknowledgement; want 0, 0", lists, other)
	}
	if len(heartbeats) == 0 {
		t.Fatal("no heartbeat POST before the candidate pass")
	}
	var hb hostdispatcher.Heartbeat
	if err := json.Unmarshal([]byte(heartbeats[0]), &hb); err != nil {
		t.Fatal(err)
	}
	if hb.HostCapacity == nil || *hb.HostCapacity != 4 || hb.HostImplementLimit == nil || *hb.HostImplementLimit != 2 {
		t.Fatalf("first heartbeat body = %s; want host_capacity 4 and host_implement_limit 2", heartbeats[0])
	}
	if st, err := ReadHostDispatcherStatus(dir); err != nil || st.LastTickFailure == nil || st.LastTickFailure.Code != hdRefuseDeclarationUnacked {
		t.Fatalf("status = %+v, %v; want last_tick_failure %s", st.LastTickFailure, err, hdRefuseDeclarationUnacked)
	}
}

// TestHostDispatchLoop_DeclarationGate_NoMarkerBeforeRetainedAck (#5616 test
// 3, condition C2): every way the heartbeat can fail to retain the
// declaration holds the gate: zero markers, zero spawns, zero GET /v0/runs,
// and last_tick_failure declaration_unacknowledged. A retained 200 on the
// next tick spawns. Mutations run: deleting the gate's return drew a marker
// on every row, RED; accepting any 200 opened the dropped and no-echo rows,
// RED; accepting any 2xx opened the 202 row, RED.
func TestHostDispatchLoop_DeclarationGate_NoMarkerBeforeRetainedAck(t *testing.T) {
	for _, c := range []struct {
		name    string
		code    int
		body    string
		timeout bool
	}{
		{name: "503", code: http.StatusServiceUnavailable, body: apiErrBody("unavailable", "down")},
		{name: "400 from a pre-A5 server", code: http.StatusBadRequest, body: apiErrBody("invalid_heartbeat", "unknown field host_capacity")},
		{name: "200 with dropped_declaration", code: http.StatusOK, body: `{"dropped_refusals":0,"dropped_declaration":"host_capacity","host_label":"devbox"}`},
		{name: "202 with an empty object", code: http.StatusAccepted, body: `{}`},
		{name: "202 with an otherwise retained body", code: http.StatusAccepted, body: hdRetainedBody},
		{name: "200 with no host_label echo", code: http.StatusOK, body: `{"dropped_refusals":0}`},
		{name: "200 with an empty object", code: http.StatusOK, body: `{}`},
		{name: "200 with an undecodable body", code: http.StatusOK, body: `not json`},
		{name: "timeout", timeout: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			lh := newHDLoopHarness(t)
			run := lh.add(0, nil)
			if c.timeout {
				hdStallHeartbeat(t, lh)
			} else {
				lh.setHeartbeat(c.code, c.body)
			}
			log := &hdLockedLog{}
			l := lh.loop(func(cfg *HostDispatcherConfig) { cfg.Log = log })
			l.declaration = hostDeclaration{Capacity: hdIntp(4)}
			l.heartbeatTimeout = 100 * time.Millisecond
			for i := 1; i <= 2; i++ {
				lh.clock = lh.clock.Add(30 * time.Second)
				lh.tick(l)
				if n := markersFor(lh.b, run.ID); n != 0 || lh.spawner.n() != 0 || lh.listCount() != 0 {
					t.Fatalf("tick %d: markers=%d spawns=%d lists=%d; want 0, 0, 0", i, n, lh.spawner.n(), lh.listCount())
				}
				st := hdMustStatus(t, lh.dir)
				if st.LastTickFailure == nil || st.LastTickFailure.Code != hdRefuseDeclarationUnacked || st.State(lh.clock) != "failing" {
					t.Fatalf("tick %d: last_tick_failure = %+v state %s; want %s, failing", i, st.LastTickFailure, st.State(lh.clock), hdRefuseDeclarationUnacked)
				}
			}
			// C6: the held line logs once per episode, not once per tick.
			if n := log.count("markers held until the host declaration is acknowledged"); n != 1 {
				t.Fatalf("held-markers line logged %d times across two held ticks; want 1\n%s", n, log.b.String())
			}
			lh.setHeartbeat(http.StatusOK, hdRetainedBody)
			lh.clock = lh.clock.Add(30 * time.Second)
			lh.tick(l)
			if lh.spawner.n() != 1 || markersFor(lh.b, run.ID) != 1 {
				t.Fatalf("after a retained 200: spawns=%d markers=%d; want 1, 1", lh.spawner.n(), markersFor(lh.b, run.ID))
			}
			if st := hdMustStatus(t, lh.dir); st.LastTickFailure != nil {
				t.Fatalf("after a retained 200: last_tick_failure = %+v; want none", st.LastTickFailure)
			}
		})
	}
}

// TestHostDispatchLoop_DeclarationGate_FirstHeartbeatBeforeCandidatePass
// (#5616 test 4): with no publisher goroutine and a retained 200, the FIRST
// tick spawns, its heartbeat POST precedes the first GET /v0/runs, and the
// token-label mismatch warning is logged before the list. Counterfactual run
// by hand: deleting the synchronous publish call left the first tick without
// an acknowledgement and without a spawn, RED.
func TestHostDispatchLoop_DeclarationGate_FirstHeartbeatBeforeCandidatePass(t *testing.T) {
	lh := newHDLoopHarness(t)
	lh.d.r.api.hostLabel = fixedHostLabel("Mac")
	run := lh.add(0, nil)
	heartbeatListsBefore := -1
	lh.mu.Lock()
	lh.heartbeat = func(w http.ResponseWriter, _ *http.Request) {
		lh.mu.Lock()
		if heartbeatListsBefore < 0 {
			heartbeatListsBefore = len(lh.listQuery)
		}
		lh.mu.Unlock()
		writeJSON(w, http.StatusOK, `{"dropped_refusals":0,"host_label":"Bretts-MacBook-Pro"}`)
	}
	lh.mu.Unlock()
	warnListsBefore := -1
	log := &hdOrderLog{onWrite: func(p string) {
		if strings.Contains(p, "ADR-094 A5 matches a declaration's label exactly") && warnListsBefore < 0 {
			warnListsBefore = lh.listCount()
		}
	}}
	l := lh.loop(func(cfg *HostDispatcherConfig) { cfg.Log = log })
	l.declaration = hostDeclaration{Capacity: hdIntp(4), ImplementLimit: hdIntp(2)}
	lh.tick(l)
	if lh.spawner.n() != 1 || markersFor(lh.b, run.ID) != 1 {
		t.Fatalf("first tick: spawns=%d markers=%d; want 1, 1 (the synchronous heartbeat opens the gate)", lh.spawner.n(), markersFor(lh.b, run.ID))
	}
	if heartbeatListsBefore != 0 || lh.listCount() == 0 {
		t.Fatalf("first heartbeat POST saw %d prior GET /v0/runs (total %d); want it before the first list", heartbeatListsBefore, lh.listCount())
	}
	if warnListsBefore != 0 {
		t.Fatalf("label-mismatch warning logged after %d GET /v0/runs; want it at startup, before the first list", warnListsBefore)
	}
}

// hdOrderLog is a log sink that calls onWrite with each line.
type hdOrderLog struct {
	mu      sync.Mutex
	onWrite func(string)
}

func (w *hdOrderLog) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.onWrite(string(p))
	return len(p), nil
}

// TestHostDispatchLoop_DeclarationGate_StaysOpenAfterAck (#5616 test 5): once
// acknowledged, a failing heartbeat no longer holds markers. Mutation run:
// resetting declarationAcked on a publish failure held run B, RED.
func TestHostDispatchLoop_DeclarationGate_StaysOpenAfterAck(t *testing.T) {
	lh := newHDLoopHarness(t)
	a := lh.add(0, nil)
	lh.setHeartbeat(http.StatusOK, hdRetainedBody)
	l := lh.loop(nil)
	l.declaration = hostDeclaration{ImplementLimit: hdIntp(2)}
	lh.tick(l)
	if lh.spawner.n() != 1 || lh.spawner.spawns[0].Run != a.ID {
		t.Fatalf("tick 1 spawns = %+v; want run A", lh.spawner.spawns)
	}
	lh.setHeartbeat(http.StatusServiceUnavailable, apiErrBody("unavailable", "down"))
	// The deferred tail's heartbeat fails too: drive it through publishOnce.
	if l.publishOnce(context.Background(), l.heartbeatSnapshot()) {
		t.Fatal("a 503 reported a retained acknowledgement")
	}
	b := lh.add(time.Minute, nil)
	lh.clock = lh.clock.Add(30 * time.Second)
	lh.tick(l)
	if lh.spawner.n() != 2 || markersFor(lh.b, b.ID) != 1 {
		t.Fatalf("after an acknowledgement then a 503: spawns=%d markers(B)=%d; want 2, 1", lh.spawner.n(), markersFor(lh.b, b.ID))
	}
}

// TestHostDispatchLoop_NoDeclarationNoGate (#5616 test 6): an unconfigured
// dispatcher is never gated, even behind a failing heartbeat. Mutation run:
// deriving the gate from !acked alone (dropping configured()) held it, RED.
func TestHostDispatchLoop_NoDeclarationNoGate(t *testing.T) {
	lh := newHDLoopHarness(t)
	run := lh.add(0, nil)
	lh.setHeartbeat(http.StatusServiceUnavailable, apiErrBody("unavailable", "down"))
	l := lh.loop(nil)
	lh.tick(l)
	if lh.spawner.n() != 1 || markersFor(lh.b, run.ID) != 1 {
		t.Fatalf("unconfigured: spawns=%d markers=%d; want 1, 1", lh.spawner.n(), markersFor(lh.b, run.ID))
	}
	if n := len(hdHeartbeatPosts(lh.b)); n != 0 {
		t.Fatalf("unconfigured tick POSTed %d synchronous heartbeats; want 0 (no publisher is running)", n)
	}
}

// TestHostDispatchLoop_HeartbeatLogsDroppedDeclaration (#5616 test 7,
// condition C6): dropped host_capacity, host_capacity, host_implement_limit
// log two lines (once per distinct value), and the server-echoed value is
// bounded with hostdispatcher.BoundText. Mutations run: removing the dedupe
// logged 3, RED; removing BoundText logged the control rune, RED.
func TestHostDispatchLoop_HeartbeatLogsDroppedDeclaration(t *testing.T) {
	lh := newHDLoopHarness(t)
	log := &hdLockedLog{}
	l := lh.loop(func(c *HostDispatcherConfig) { c.Log = log })
	l.declaration = hostDeclaration{Capacity: hdIntp(4)}
	l.status.LastTickAt = lh.clock
	const line = "the server dropped this host's declaration"
	for i, step := range []struct {
		dropped string
		logged  int
	}{
		{"host_capacity", 1}, {"host_capacity", 1}, {"host_implement_limit", 2}, {"ev\x07il\nX", 3},
	} {
		dd, _ := json.Marshal(step.dropped)
		lh.setHeartbeat(http.StatusOK, fmt.Sprintf(`{"dropped_refusals":0,"dropped_declaration":%s,"host_label":"devbox"}`, dd))
		if l.publishOnce(context.Background(), l.heartbeatSnapshot()) {
			t.Fatalf("step %d: a dropped declaration reported retained", i+1)
		}
		if n := log.count(line); n != step.logged {
			t.Fatalf("step %d (%q): %d lines; want %d\n%s", i+1, step.dropped, n, step.logged, log.b.String())
		}
	}
	out := log.b.String()
	if !strings.Contains(out, "dropped_declaration=host_implement_limit") || !strings.Contains(out, "dropped_declaration=evilX") || strings.Contains(out, "\x07") {
		t.Fatalf("log does not name the bounded dropped field:\n%q", out)
	}
	// #5662: a dropped host_group_limits.<key> logs once per distinct value,
	// names the dispatcher variable to fix and claims no range violation.
	before := len(out)
	lh.setHeartbeat(http.StatusOK, `{"dropped_refusals":0,"dropped_declaration":"host_group_limits.verify","host_label":"devbox"}`)
	for range 2 {
		if l.publishOnce(context.Background(), l.heartbeatSnapshot()) {
			t.Fatal("a dropped host_group_limits.verify reported retained")
		}
	}
	if n := log.count(line); n != 4 {
		t.Fatalf("two host_group_limits.verify drops: %d lines in total; want 4\n%s", n, log.b.String())
	}
	added := log.b.String()[before:]
	if !strings.Contains(added, "dropped_declaration=host_group_limits.verify; fix "+hostGroupLimitsEnv+" ") {
		t.Fatalf("log does not name %s for a host_group_limits drop:\n%q", hostGroupLimitsEnv, added)
	}
	if strings.Contains(added, "outside 1..64") {
		t.Fatalf("log claims a range violation the server did not report:\n%q", added)
	}
	if l.declarationAcked.Load() {
		t.Fatal("a dropped declaration latched the acknowledgement")
	}
}

// TestRunHostDispatcher_InvalidHostGroupLimitsRefusesStart (#5662, ADR-104 A4
// item 1): through the PRODUCTION RunHostDispatcher, every refusal mode of
// FISHHAWK_HOST_GROUP_LIMITS refuses the start naming the variable and the
// entry, before the state dir is created. Mechanism: without the check the
// pre-cancelled dispatcher ticks once, creates the dir and returns nil.
func TestRunHostDispatcher_InvalidHostGroupLimitsRefusesStart(t *testing.T) {
	for _, c := range hdInvalidGroupLimits() {
		t.Run(c.name, func(t *testing.T) {
			hdUnsetDeclarationEnv(t)
			t.Setenv(hostGroupLimitsEnv, c.raw)
			dir := filepath.Join(t.TempDir(), "state")
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			err := RunHostDispatcher(ctx, HostDispatcherConfig{StateDir: dir, AllowedRoots: []string{"/tmp"}, BackendURL: "http://127.0.0.1:1", RunnerBinary: "/bin/true", Log: io.Discard})
			if !errors.Is(err, errInvalidHostGroupLimits) || !strings.Contains(err.Error(), hostGroupLimitsEnv) || !strings.Contains(err.Error(), c.names) {
				t.Fatalf("%q: err = %v, want a refusal naming %s and %q", c.raw, err, hostGroupLimitsEnv, c.names)
			}
			if _, serr := os.Stat(dir); !errors.Is(serr, os.ErrNotExist) {
				t.Fatalf("%q: a refused start created the state dir: %v", c.raw, serr)
			}
		})
	}
}

// TestRunHostDispatcher_GroupLimitsOnlyGatesBeforeAck (#5662, ADR-104 A4): the
// PRODUCTION wiring with ONLY FISHHAWK_HOST_GROUP_LIMITS set and a heartbeat
// route that fails. The one tick POSTs host_group_limits alone, then lists no
// runs and fails declaration_unacknowledged. Mechanism: with configured() not
// counting group limits the gate is unarmed and the tick lists runs.
func TestRunHostDispatcher_GroupLimitsOnlyGatesBeforeAck(t *testing.T) {
	hdUnsetDeclarationEnv(t)
	t.Setenv(hostGroupLimitsEnv, "verify=2")
	var mu sync.Mutex
	var heartbeats []string
	lists, other := 0, 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		mu.Lock()
		defer mu.Unlock()
		switch {
		case req.Method == http.MethodPost && req.URL.Path == hostdispatcher.HeartbeatRoute:
			heartbeats = append(heartbeats, string(body))
			writeJSON(w, http.StatusServiceUnavailable, apiErrBody("unavailable", "down"))
		case req.Method == http.MethodGet && req.URL.Path == "/v0/runs":
			lists++
			writeJSON(w, http.StatusOK, `{"items":[]}`)
		default:
			other++
			writeJSON(w, http.StatusNotFound, apiErrBody("not_found", "no"))
		}
	}))
	t.Cleanup(srv.Close)
	dir := filepath.Join(t.TempDir(), "state")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := RunHostDispatcher(ctx, HostDispatcherConfig{StateDir: dir, AllowedRoots: []string{"/tmp"}, BackendURL: srv.URL, RunnerBinary: "/bin/true", Log: io.Discard}); err != nil {
		t.Fatalf("RunHostDispatcher: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if lists != 0 || other != 0 {
		t.Fatalf("GET /v0/runs = %d, other requests = %d before a retained acknowledgement; want 0, 0", lists, other)
	}
	if len(heartbeats) == 0 {
		t.Fatal("no heartbeat POST before the candidate pass")
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal([]byte(heartbeats[0]), &body); err != nil {
		t.Fatal(err)
	}
	_, hasCap := body[hostdispatcher.DeclarationFieldHostCapacity]
	_, hasImpl := body[hostdispatcher.DeclarationFieldHostImplementLimit]
	if string(body[hostdispatcher.DeclarationFieldHostGroupLimits]) != `{"verify":2}` || hasCap || hasImpl {
		t.Fatalf("first heartbeat body = %s; want host_group_limits {\"verify\":2} alone", heartbeats[0])
	}
	if st, err := ReadHostDispatcherStatus(dir); err != nil || st.LastTickFailure == nil || st.LastTickFailure.Code != hdRefuseDeclarationUnacked {
		t.Fatalf("status = %+v, %v; want last_tick_failure %s", st.LastTickFailure, err, hdRefuseDeclarationUnacked)
	}
}

// TestHostDispatchLoop_DeclarationGate_GroupLimitsOnlyOpensOnRetainedAck
// (#5662): a group-limits-only declaration's retained 200 opens the gate.
// Mechanism: with heartbeatRetainedDeclaration ignoring host_group_limits the
// same 200 reads not retained and a group-only dispatcher deadlocks.
func TestHostDispatchLoop_DeclarationGate_GroupLimitsOnlyOpensOnRetainedAck(t *testing.T) {
	lh := newHDLoopHarness(t)
	run := lh.add(0, nil)
	lh.setHeartbeat(http.StatusOK, hdRetainedBody)
	l := lh.loop(nil)
	l.declaration = hostDeclaration{GroupLimits: map[string]int{"verify": 2}}
	if !l.declarationGateClosed() {
		t.Fatal("a group-limits-only declaration armed no gate")
	}
	lh.tick(l)
	if !l.declarationAcked.Load() || lh.spawner.n() != 1 || markersFor(lh.b, run.ID) != 1 {
		t.Fatalf("after a retained 200: acked=%v spawns=%d markers=%d; want true, 1, 1", l.declarationAcked.Load(), lh.spawner.n(), markersFor(lh.b, run.ID))
	}
	if st := hdMustStatus(t, lh.dir); st.LastTickFailure != nil {
		t.Fatalf("after a retained 200: last_tick_failure = %+v; want none", st.LastTickFailure)
	}
}

// TestHostDispatchLoop_UnsetGroupLimitsPassPreA6Server (#5662, ADR-104 A4
// Consequences): a strict fake of the pre-A6 heartbeat shape (every field but
// host_group_limits, unknown fields refused) retains a dispatcher that sets no
// group limits, which therefore sends no host_group_limits key, and 400s one
// that declares them.
func TestHostDispatchLoop_UnsetGroupLimitsPassPreA6Server(t *testing.T) {
	type preA6Heartbeat struct {
		IntervalSeconds    float64                     `json:"interval_seconds"`
		StartedAt          time.Time                   `json:"started_at"`
		LastTickAt         time.Time                   `json:"last_tick_at"`
		LastCompleteTickAt time.Time                   `json:"last_complete_tick_at"`
		Paused             bool                        `json:"paused"`
		TickFailureCode    string                      `json:"tick_failure_code"`
		DailyCap           int                         `json:"daily_cap"`
		SpawnsToday        int                         `json:"spawns_today"`
		SpawnsDay          string                      `json:"spawns_day"`
		InFlight           int                         `json:"in_flight"`
		RunRefusals        []hostdispatcher.RunRefusal `json:"run_refusals"`
		HostCapacity       *int                        `json:"host_capacity"`
		HostImplementLimit *int                        `json:"host_implement_limit"`
	}
	lh := newHDLoopHarness(t)
	var mu sync.Mutex
	var last string
	lh.mu.Lock()
	lh.heartbeat = func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		mu.Lock()
		last = string(body)
		mu.Unlock()
		dec := json.NewDecoder(bytes.NewReader(body))
		dec.DisallowUnknownFields()
		var hb preA6Heartbeat
		if err := dec.Decode(&hb); err != nil {
			writeJSON(w, http.StatusBadRequest, apiErrBody("invalid_heartbeat", "unknown field"))
			return
		}
		writeJSON(w, http.StatusOK, hdRetainedBody)
	}
	lh.mu.Unlock()
	lastBody := func() string {
		mu.Lock()
		defer mu.Unlock()
		return last
	}
	publish := func(decl hostDeclaration) bool {
		l := lh.loop(nil)
		l.declaration = decl
		l.status.LastTickAt = lh.clock
		return l.publishOnce(context.Background(), l.heartbeatSnapshot())
	}

	// The unset side comes from the production resolver.
	unset, err := resolveHostDeclaration(declEnv(map[string]string{hostCapacityEnv: "4"}))
	if err != nil {
		t.Fatal(err)
	}
	if !publish(unset) {
		t.Fatalf("a capacity-only dispatcher was refused by a pre-A6 server: %s", lastBody())
	}
	if body := lastBody(); !strings.Contains(body, `"host_capacity":4`) || strings.Contains(body, hostdispatcher.DeclarationFieldHostGroupLimits) {
		t.Fatalf("heartbeat body = %s; want host_capacity 4 and no host_group_limits key", body)
	}
	// The fake really does refuse the field.
	if publish(hostDeclaration{GroupLimits: map[string]int{"verify": 2}}) {
		t.Fatalf("a pre-A6 server retained host_group_limits: %s", lastBody())
	}
	if body := lastBody(); !strings.Contains(body, `"host_group_limits":{"verify":2}`) {
		t.Fatalf("heartbeat body = %s; want host_group_limits {\"verify\":2}", body)
	}
}

// TestHostDispatchLoop_PublisherRaceWithSyncPublish (#5616 condition C5):
// under -race, the publisher goroutine keeps POSTing the deferred tail's
// snapshots while unacknowledged ticks publish synchronously, so both write
// the publisher-owned fields. Counterfactual run by hand: removing pubMu's
// Lock/Unlock in publishOnce reported a DATA RACE on heartbeatLastErr, RED.
func TestHostDispatchLoop_PublisherRaceWithSyncPublish(t *testing.T) {
	lh := newHDLoopHarness(t)
	l := lh.loop(nil)
	l.declaration = hostDeclaration{Capacity: hdIntp(4)}
	var calls atomic.Int64
	// Success without a host_label echo: never retained, and every call
	// writes heartbeatLastErr without logging.
	l.publishHeartbeat = func(context.Context, hostdispatcher.Heartbeat) (hostdispatcher.HeartbeatResponse, int, error) {
		calls.Add(1)
		time.Sleep(time.Millisecond)
		return hostdispatcher.HeartbeatResponse{}, http.StatusOK, nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := l.startHeartbeatPublisher(ctx)
	for range 30 {
		lh.clock = lh.clock.Add(30 * time.Second)
		lh.tick(l)
	}
	cancel()
	<-done
	if n := calls.Load(); n < 31 {
		t.Fatalf("publish calls = %d; want the 30 synchronous ones plus the publisher's", n)
	}
	if lh.listCount() != 0 || !l.declarationGateClosed() {
		t.Fatalf("lists = %d gate closed = %v; want 0, true", lh.listCount(), l.declarationGateClosed())
	}
}

// TestTick_MaxInFlightUnsetDoesNotBind (#5616 test 8, ADR-104 A3 item 1): with
// no dispatcher share (MaxInFlight 0), three running ledger entries do not
// stop a fourth run's marker. Mutation run: dropping the `> 0` guard refused
// cap_reached:max_in_flight, RED.
func TestTick_MaxInFlightUnsetDoesNotBind(t *testing.T) {
	lh := newHDLoopHarness(t)
	busy := func(r *hdRun) {
		r.AutoDispatch = false
		r.Stages[0].State = "running"
	}
	a, b, c := lh.add(0, busy), lh.add(0, busy), lh.add(0, busy)
	fourth := lh.add(0, nil)
	seedLedger(t, lh.dir, hdLedger{InFlight: map[string]hdLedgerEntry{
		a.Stages[0].ID: {RunID: a.ID, StageID: a.Stages[0].ID},
		b.Stages[0].ID: {RunID: b.ID, StageID: b.Stages[0].ID},
		c.Stages[0].ID: {RunID: c.ID, StageID: c.Stages[0].ID},
	}})
	l := lh.loop(func(cfg *HostDispatcherConfig) { cfg.MaxInFlight = 0 })
	if l.cfg.MaxInFlight != 0 {
		t.Fatalf("withDefaults MaxInFlight = %d; want 0 (no share)", l.cfg.MaxInFlight)
	}
	lh.tick(l)
	if markersFor(lh.b, fourth.ID) != 1 || lh.spawner.n() != 1 {
		t.Fatalf("no share: markers=%d spawns=%d; want 1, 1", markersFor(lh.b, fourth.ID), lh.spawner.n())
	}
	if o, _ := outcomeFor(l, fourth.ID); o.Refusal == hdRefuseCapInFlight {
		t.Fatalf("outcome = %+v; an unset share must not refuse %s", o, hdRefuseCapInFlight)
	}
}

// TestTick_QueuedRefreshesExemptFromPerTickCap (#5616 test 10, ADR-104 A3 item
// 3): with PerTickCap 1, three runs this process recorded as queued and two
// new runs, one tick POSTs the three refreshes plus ONE new marker; the fifth
// run is unreached and the tick records cap_reached:per_tick. An admitted
// refresh spawns without spending the cap. Mutation run: charging refreshes
// drew one marker, RED.
func TestTick_QueuedRefreshesExemptFromPerTickCap(t *testing.T) {
	lh := newHDLoopHarness(t)
	q1, q2, q3 := lh.add(0, nil), lh.add(time.Second, nil), lh.add(2*time.Second, nil)
	queuedPosts := map[string]int{}
	lh.b.marker = func(runID, _ string) (int, string) {
		if runID == q1.ID || runID == q2.ID || runID == q3.ID {
			queuedPosts[runID]++
			// q1 is admitted on its refresh; q2 and q3 stay queued.
			if runID == q1.ID && queuedPosts[runID] == 2 {
				return 200, `{"transitioned":true,"stage_state":"dispatched"}`
			}
			return 409, queuedBody()
		}
		return 200, `{"transitioned":true,"stage_state":"dispatched"}`
	}
	l := lh.loop(func(c *HostDispatcherConfig) { c.PerTickCap = 10 })
	lh.tick(l)
	if len(l.queued) != 3 {
		t.Fatalf("tick 1 queued %d runs; want 3", len(l.queued))
	}
	n1, n2 := lh.add(time.Hour, nil), lh.add(2*time.Hour, nil)
	l.cfg.PerTickCap = 1
	lh.clock = lh.clock.Add(30 * time.Second)
	lh.tick(l)
	for _, r := range []*hdRun{q1, q2, q3} {
		if n := markersFor(lh.b, r.ID); n != 2 {
			t.Fatalf("queued run %s drew %d markers across two ticks; want 2 (its refresh is uncharged)", r.ID, n)
		}
	}
	if markersFor(lh.b, n1.ID) != 1 || markersFor(lh.b, n2.ID) != 0 {
		t.Fatalf("new runs: markers(n1)=%d markers(n2)=%d; want 1, 0", markersFor(lh.b, n1.ID), markersFor(lh.b, n2.ID))
	}
	if lh.spawner.n() != 2 || lh.spawner.spawns[0].Run != q1.ID || lh.spawner.spawns[1].Run != n1.ID {
		t.Fatalf("spawns = %+v; want the admitted refresh q1, then the new run n1", lh.spawner.spawns)
	}
	if st := hdMustStatus(t, lh.dir); st.LastRefusalCode != hdRefuseCapPerTick || st.LastRefusalRunID != n2.ID {
		t.Fatalf("last refusal = %s run=%s; want %s on the fifth run %s", st.LastRefusalCode, st.LastRefusalRunID, hdRefuseCapPerTick, n2.ID)
	}
}

// TestHostDispatcherConfig_IntervalBound (#5616 test 11): the bound is half
// the queue TTL: 30s is accepted, 31s is refused with a message naming 30s.
func TestHostDispatcherConfig_IntervalBound(t *testing.T) {
	if HostDispatchMaxInterval != 30*time.Second || hostDispatchDefaultInterval != HostDispatchMaxInterval {
		t.Fatalf("HostDispatchMaxInterval = %s default %s; want 30s, 30s", HostDispatchMaxInterval, hostDispatchDefaultInterval)
	}
	base := HostDispatcherConfig{AllowedRoots: []string{"/tmp"}, StateDir: "/tmp/x"}
	ok := base
	ok.Interval = 30 * time.Second
	if _, err := ok.withDefaults(); err != nil {
		t.Fatalf("30s refused: %v", err)
	}
	bad := base
	bad.Interval = 31 * time.Second
	if _, err := bad.withDefaults(); err == nil || !strings.Contains(err.Error(), "30s") || !strings.Contains(err.Error(), "1m0s queue TTL") {
		t.Fatalf("31s: err = %v; want a refusal naming 30s and the 1m0s queue TTL", err)
	}
	neg := base
	neg.MaxInFlight = -1
	if _, err := neg.withDefaults(); err == nil {
		t.Fatal("a negative MaxInFlight was accepted")
	}
}

// --- #5615: the marker's capacity_warning in the log and status.json --------

// TestHostDispatchLoop_CapacityWarningStatus (#5615, ADR-094 A5, R3): rows run
// in sequence on ONE loop, reading status.json after each. A capacity-
// evaluated warning sets last_capacity_warning and logs once per distinct
// (request, governing, source) triple; an outcome the server did not evaluate
// capacity on (the 200 transitioned:false of R3) leaves the record unchanged;
// an evaluated warning-free admission or queued 409 clears it. The server's
// source is bounded with hostdispatcher.BoundText (E5).
func TestHostDispatchLoop_CapacityWarningStatus(t *testing.T) {
	lh := newHDLoopHarness(t)
	logs := &hdLockedLog{}
	l := lh.loop(func(c *HostDispatcherConfig) { c.Log = logs })
	r := lh.add(0, nil)
	stageID := r.Stages[0].ID
	const queuedWarnBody = `{"error":{"code":"concurrency_slot_queued","message":"queued","details":{"group":"host:devbox:capacity","limit":3,"position":1,` +
		`"capacity_warning":{"request_capacity":2,"governing_capacity":3,"source":"default"}}}}`
	const queuedPlainBody = `{"error":{"code":"concurrency_slot_queued","message":"queued","details":{"group":"host:devbox:capacity","limit":3,"position":1}}}`
	lines := func() int { return logs.count("capacity_warning run=") }
	status := func() *hostDispatchCapacityWarning { return hdMustStatus(t, lh.dir).LastCapacityWarning }
	step := func(o hostDispatchOutcome) {
		l.mu.Lock()
		defer l.mu.Unlock()
		l.record(o, map[string]bool{}, nil)
		l.writeStatus()
	}
	evaluated := func(w *hostCapacityWarning) hostDispatchOutcome {
		return hostDispatchOutcome{RunID: r.ID, StageID: stageID, StageType: "plan", Spawned: true, CapacityEvaluated: true, CapacityWarning: w}
	}
	want := func(row string, got *hostDispatchCapacityWarning, req, gov int, src string) {
		t.Helper()
		if got == nil || got.RequestCapacity != req || got.GoverningCapacity != gov || got.Source != src ||
			got.RunID != r.ID || got.StageID != stageID || got.At.IsZero() {
			t.Fatalf("%s: last_capacity_warning = %+v; want {%d %d %s} for run %s stage %s", row, got, req, gov, src, r.ID, stageID)
		}
	}

	// (1) A real tick whose queued 409 carries the warning: set, one line.
	lh.b.marker = func(_, _ string) (int, string) { return 409, queuedWarnBody }
	lh.tick(l)
	want("row 1", status(), 2, 3, "default")
	if raw := hdStatusFileRaw(t, lh.dir); raw["last_capacity_warning"] == nil {
		t.Fatalf("row 1: status.json lacks the last_capacity_warning key: %v", raw)
	}
	if n := lines(); n != 1 {
		t.Fatalf("row 1: capacity_warning log lines = %d; want 1", n)
	}
	// (2) The identical triple again: recorded, not re-logged.
	step(evaluated(&hostCapacityWarning{RequestCapacity: 2, GoverningCapacity: 3, Source: "default"}))
	want("row 2", status(), 2, 3, "default")
	if n := lines(); n != 1 {
		t.Fatalf("row 2: capacity_warning log lines = %d; want still 1 (same triple)", n)
	}
	// (3) A different triple: re-logged.
	step(evaluated(&hostCapacityWarning{RequestCapacity: 4, GoverningCapacity: 3, Source: "declaration"}))
	want("row 3", status(), 4, 3, "declaration")
	if n := lines(); n != 2 {
		t.Fatalf("row 3: capacity_warning log lines = %d; want 2 (new triple)", n)
	}
	// (4) Not capacity-evaluated (the 200 transitioned:false of R3), no
	// warning: the record is UNCHANGED.
	step(hostDispatchOutcome{RunID: r.ID, StageID: stageID, StageType: "plan", Refusal: hdRefuseMarkerNotTransitioned})
	want("row 4", status(), 4, 3, "declaration")
	// (5) An evaluated warning-free admission: cleared, and the key is absent.
	step(evaluated(nil))
	if got := status(); got != nil {
		t.Fatalf("row 5: last_capacity_warning = %+v; want cleared", got)
	}
	if raw := hdStatusFileRaw(t, lh.dir); raw["last_capacity_warning"] != nil {
		t.Fatalf("row 5: status.json still carries last_capacity_warning: %s", raw["last_capacity_warning"])
	}
	// (6) A warning, then a real tick whose queued 409 is warning-free:
	// cleared.
	step(evaluated(&hostCapacityWarning{RequestCapacity: 2, GoverningCapacity: 3, Source: "default"}))
	want("row 6 set", status(), 2, 3, "default")
	lh.b.marker = func(_, _ string) (int, string) { return 409, queuedPlainBody }
	lh.tick(l)
	if got := status(); got != nil {
		t.Fatalf("row 6: last_capacity_warning = %+v; want cleared by the warning-free queued 409", got)
	}
	// (7) E5: a hostile server source is bounded in status.json and the log.
	hostile := "evil\x1b[2J\n" + strings.Repeat("s", 2*hostdispatcher.MaxTextLen)
	step(evaluated(&hostCapacityWarning{RequestCapacity: 2, GoverningCapacity: 3, Source: hostile}))
	got := status()
	if got == nil || got.Source != hostdispatcher.BoundText(hostile) || strings.ContainsAny(got.Source, "\x1b\n") || len(got.Source) > hostdispatcher.MaxTextLen {
		t.Fatalf("row 7: last_capacity_warning = %+v; want the BoundText form of the source", got)
	}
	logs.mu.Lock()
	logged := logs.b.String()
	logs.mu.Unlock()
	if strings.Contains(logged, "\x1b") || strings.Contains(logged, strings.Repeat("s", hostdispatcher.MaxTextLen+1)) {
		t.Fatalf("row 7: the log carries the unbounded source")
	}
}

// #5683 slice 1: the five candidate tiers (headOfLineTierFor). The fake list
// serves lh.passes as merge_candidate_pass ONLY under
// include=merge_candidate_pass, so dropping the include from listCandidates
// leaves every pass run a plain or deprioritised candidate.

// headOfLineTierSetPass makes r's list row carry a merge-candidate pass on its
// implement stage under trigger sequence seq.
func headOfLineTierSetPass(lh *hdLoopHarness, r *hdRun, live bool, seq int64) {
	lh.mu.Lock()
	defer lh.mu.Unlock()
	lh.passes[r.ID] = &runMergeCandidatePass{StageID: r.Stages[1].ID, TriggerSequence: seq, LiveHead: live}
}

// headOfLineTierMarker answers a held 409 (dependency_not_satisfied, an
// after-gate refusal that sets Held) for every run in held, and admits the
// rest.
func headOfLineTierMarker(mu *sync.Mutex, held map[string]bool) func(runID, _ string) (int, string) {
	return func(runID, _ string) (int, string) {
		mu.Lock()
		defer mu.Unlock()
		if held[runID] {
			return 409, apiErrBody("dependency_not_satisfied", "wave 1 is not integrated")
		}
		return 200, `{"transitioned":true,"stage_state":"dispatched"}`
	}
}

// d1 (done-means 1): a live head's pass is reached in the tick its row first
// carries the pass, ahead of PerTickCap+1 OLDER plain candidates, although an
// earlier held refusal (recorded while its row carried NO pass, the review-gate
// case) left the run deprioritised. Mechanism: today's order puts the
// deprioritised run behind every plain candidate, so the cap is spent first.
// Counterfactuals (each RED): the live-head arm of headOfLineTierFor returns
// headOfLineTierPlain (the pass sorts by created_at behind the older plain
// runs); Include dropped from listCandidates (no pass reaches order).
func TestTick_HeadOfLineTierLivePassReachedSameTick(t *testing.T) {
	for _, perTick := range []int{1, 2, 4} {
		t.Run(fmt.Sprintf("per_tick_cap_%d", perTick), func(t *testing.T) {
			lh := newHDLoopHarness(t)
			pass := lh.add(0, nil)
			var mu sync.Mutex
			held := map[string]bool{pass.ID: true}
			lh.b.marker = headOfLineTierMarker(&mu, held)
			l := lh.loop(func(c *HostDispatcherConfig) { c.PerTickCap = perTick })
			lh.tick(l)
			if o, _ := outcomeFor(l, pass.ID); !o.Held || !l.deprioritised[pass.ID] || len(l.refusedPass) != 0 {
				t.Fatalf("fixture: tick 1 outcome %+v deprioritised=%v refusedPass=%v; want held, deprioritised, no pass key", o, l.deprioritised[pass.ID], l.refusedPass)
			}
			plain := make([]*hdRun, 0, perTick+1)
			for i := 0; i < perTick+1; i++ {
				plain = append(plain, lh.add(-time.Duration(i+1)*time.Hour, nil))
			}
			mu.Lock()
			delete(held, pass.ID)
			mu.Unlock()
			headOfLineTierSetPass(lh, pass, true, 41)
			before := markersFor(lh.b, pass.ID)
			lh.tick(l)
			if got := markersFor(lh.b, pass.ID) - before; got != 1 {
				t.Fatalf("live pass markers this tick = %d; want 1 (tier 2 ahead of %d older plain candidates)", got, len(plain))
			}
			if lh.spawner.n() == 0 || lh.spawner.spawns[0].Run != pass.ID {
				t.Fatalf("spawns = %+v; want the live pass first", lh.spawner.spawns)
			}
			reached := 0
			for _, p := range plain {
				reached += markersFor(lh.b, p.ID)
			}
			if reached != perTick-1 {
				t.Fatalf("plain candidates reached = %d; want %d (the pass is charged one unit of %d)", reached, perTick-1, perTick)
			}
			for _, q := range lh.listQuery {
				if !strings.Contains(q, "include=merge_candidate_pass") {
					t.Fatalf("list query %q lacks include=merge_candidate_pass", q)
				}
			}
		})
	}
}

// d2: the live-head pass is CHARGED (ADR-104 A3 item 3 unchanged): at
// PerTickCap 1 with an older plain candidate, only the pass is reached.
// Counterfactual: exempt a pass from attempts in tick → the plain candidate
// is reached too → RED.
func TestTick_HeadOfLineTierLivePassCharged(t *testing.T) {
	lh := newHDLoopHarness(t)
	plain := lh.add(-time.Hour, nil)
	pass := lh.add(0, nil)
	headOfLineTierSetPass(lh, pass, true, 7)
	l := lh.loop(func(c *HostDispatcherConfig) { c.PerTickCap = 1 })
	lh.tick(l)
	if markersFor(lh.b, pass.ID) != 1 || markersFor(lh.b, plain.ID) != 0 {
		t.Fatalf("markers pass=%d plain=%d; want 1, 0 (the pass spends the only charged unit)", markersFor(lh.b, pass.ID), markersFor(lh.b, plain.ID))
	}
}

// d3: an unrefused NON-live pass (tier 3) sorts ahead of an older plain
// candidate (tier 4). Counterfactual: collapse tier 3 into tier 4 → the older
// plain run takes the unit → RED.
func TestTick_HeadOfLineTierOtherPassAheadOfPlainNew(t *testing.T) {
	lh := newHDLoopHarness(t)
	plain := lh.add(-time.Hour, nil)
	pass := lh.add(0, nil)
	headOfLineTierSetPass(lh, pass, false, 9)
	l := lh.loop(func(c *HostDispatcherConfig) { c.PerTickCap = 1 })
	lh.tick(l)
	if markersFor(lh.b, pass.ID) != 1 || markersFor(lh.b, plain.ID) != 0 {
		t.Fatalf("markers pass=%d plain=%d; want 1, 0 (tier 3 ahead of tier 4)", markersFor(lh.b, pass.ID), markersFor(lh.b, plain.ID))
	}
}

// d4 (addendum fix 3): passes refused on their OWN evaluation (held while
// their rows carried the same pass key) sort with deprioritised runs, so they
// cannot starve a plain candidate. Three refused non-live passes and a plain
// candidate created last, PerTickCap 2: the plain candidate is reached.
// Counterfactual: headOfLineTierPassRefused returns false → the passes sort in
// tier 3 and spend both units → RED.
func TestTick_HeadOfLineTierRefusedPassesDoNotStarvePlain(t *testing.T) {
	lh := newHDLoopHarness(t)
	var mu sync.Mutex
	held := map[string]bool{}
	for i := 0; i < 3; i++ {
		r := lh.add(-time.Duration(3-i)*time.Hour, nil)
		headOfLineTierSetPass(lh, r, false, int64(10+i))
		held[r.ID] = true
	}
	lh.b.marker = headOfLineTierMarker(&mu, held)
	l := lh.loop(func(c *HostDispatcherConfig) { c.PerTickCap = 10 })
	lh.tick(l)
	if len(l.refusedPass) != 3 {
		t.Fatalf("fixture: refusedPass = %v; want the three pass keys refused on their own evaluation", l.refusedPass)
	}
	plain := lh.add(time.Hour, nil)
	l.cfg.PerTickCap = 2
	lh.tick(l)
	if markersFor(lh.b, plain.ID) != 1 {
		t.Fatalf("plain candidate markers = %d; want 1 (refused passes sort in tier 5)", markersFor(lh.b, plain.ID))
	}
}

// d5 (operator decision): a LIVE head's pass refused on its own evaluation
// drops to tier 5. PerTickCap 1: tick 1 holds the live pass (its row carries
// the key); tick 2 reaches a plain candidate and not the pass. A NEW trigger
// sequence on the same stage is a new key, so tick 3 reaches the pass ahead
// of a fresh plain candidate. Mechanism: kept in tier 2, the refused live pass
// would take the one charged unit every tick. Counterfactuals: as d4 (tick 2
// RED); keying refusedPass by stage id alone (tick 3 RED).
func TestTick_HeadOfLineTierRefusedLivePassDropsToDeprioritised(t *testing.T) {
	lh := newHDLoopHarness(t)
	pass := lh.add(-2*time.Hour, nil)
	headOfLineTierSetPass(lh, pass, true, 21)
	var mu sync.Mutex
	held := map[string]bool{pass.ID: true}
	lh.b.marker = headOfLineTierMarker(&mu, held)
	l := lh.loop(func(c *HostDispatcherConfig) { c.PerTickCap = 1 })
	lh.tick(l)
	if o, _ := outcomeFor(l, pass.ID); !o.Held || len(l.refusedPass) != 1 {
		t.Fatalf("fixture: tick 1 outcome %+v refusedPass=%v; want the live pass held under its key", o, l.refusedPass)
	}
	plain := lh.add(time.Hour, nil)
	lh.tick(l)
	if markersFor(lh.b, plain.ID) != 1 || markersFor(lh.b, pass.ID) != 1 {
		t.Fatalf("tick 2 markers plain=%d pass=%d; want 1, 1 (the refused live pass sorts after the plain candidate)", markersFor(lh.b, plain.ID), markersFor(lh.b, pass.ID))
	}
	// A later pass on the same stage (new trigger sequence) is not refused.
	plain2 := lh.add(-3*time.Hour, nil)
	headOfLineTierSetPass(lh, pass, true, 22)
	lh.tick(l)
	if markersFor(lh.b, pass.ID) != 2 || markersFor(lh.b, plain2.ID) != 0 {
		t.Fatalf("tick 3 markers pass=%d plain2=%d; want 2, 0 (a new pass key is tier 2)", markersFor(lh.b, pass.ID), markersFor(lh.b, plain2.ID))
	}
}

// d5b: the CampaignRefused arm keys the pass too (approval condition 1's
// lineage_lock_held, budget_check_failed and campaign-link refusals; the
// marker 409 fixtures above reach only fail(), which sets Held). PerTickCap 1:
// tick 1 refuses the live pass for a held lineage lock (CampaignRefused, not
// Held) with no marker posted; tick 2 reaches a plain candidate created AFTER
// the pass and does not evaluate the pass. Mechanism: kept in tier 2, the
// refused live pass would spend the only charged unit on every tick while
// its lock stays held. Counterfactual: narrow the refusedPass keying in
// record() to o.Held → the pass stays tier 2 and takes tick 2's unit → RED.
func TestTick_HeadOfLineTierLineageLockRefusedLivePassDropsToDeprioritised(t *testing.T) {
	lh := newHDLoopHarness(t)
	pass := lh.add(-2*time.Hour, nil)
	headOfLineTierSetPass(lh, pass, true, 31)
	l := lh.loop(func(c *HostDispatcherConfig) { c.PerTickCap = 1 })
	l.core.lineageLock = func(ctx context.Context, in hostDispatchLineageLockInput) hostDispatchLineageLock {
		if in.RunID == pass.ID {
			return hdHeldLock
		}
		return lh.lineageLock(ctx, in)
	}
	lh.tick(l)
	o, ok := outcomeFor(l, pass.ID)
	if !ok || !o.CampaignRefused || o.Held || o.Refusal != hdRefuseLineageLockHeld || markersFor(lh.b, pass.ID) != 0 {
		t.Fatalf("fixture: tick 1 outcome %+v (present %v) markers=%d; want a lineage_lock_held CampaignRefused (not Held) refusal and no marker",
			o, ok, markersFor(lh.b, pass.ID))
	}
	plain := lh.add(time.Hour, nil)
	lh.tick(l)
	if markersFor(lh.b, plain.ID) != 1 {
		t.Fatalf("tick 2 plain markers = %d; want 1 (the lock-refused live pass sorts in tier 5, behind the plain candidate)", markersFor(lh.b, plain.ID))
	}
	if n := len(l.outcomes); n != 1 || l.outcomes[0].RunID != plain.ID {
		t.Fatalf("tick 2 outcomes = %+v; want only the plain candidate (the refused pass is not charged the unit)", l.outcomes)
	}
}

// d6: queued refreshes stay first and uncharged: one refresh and a live pass
// at PerTickCap 1 are BOTH reached (the refresh first).
func TestTick_HeadOfLineTierRefreshesStillFirst(t *testing.T) {
	lh := newHDLoopHarness(t)
	queued := lh.add(time.Hour, nil)
	lh.b.marker = func(runID, _ string) (int, string) {
		if runID == queued.ID {
			return 409, queuedBody()
		}
		return 200, `{"transitioned":true,"stage_state":"dispatched"}`
	}
	l := lh.loop(func(c *HostDispatcherConfig) { c.PerTickCap = 1 })
	lh.tick(l)
	if _, ok := l.queued[queued.ID]; !ok {
		t.Fatalf("fixture: run %s not recorded as queued after tick 1", queued.ID)
	}
	pass := lh.add(-time.Hour, nil)
	headOfLineTierSetPass(lh, pass, true, 5)
	lh.tick(l)
	if markersFor(lh.b, queued.ID) != 2 || markersFor(lh.b, pass.ID) != 1 {
		t.Fatalf("markers queued=%d pass=%d; want 2 (re-POSTed uncharged), 1", markersFor(lh.b, queued.ID), markersFor(lh.b, pass.ID))
	}
	if len(l.outcomes) < 2 || l.outcomes[0].RunID != queued.ID || l.outcomes[1].RunID != pass.ID {
		t.Fatalf("tick 2 outcomes = %+v; want the refresh, then the live pass", l.outcomes)
	}
}

// d7: every evaluation forgets the run's older pass keys
// (headOfLineTierForgetRun in record), so a refusal logged while the row
// carried NO pass replaces the earlier keyed one. PerTickCap 1: tick 1 holds
// the live pass under its key; tick 2 holds the run again while its row
// carries no pass (a best-effort include that omitted the block); tick 3 the
// row carries the SAME key again and the hold clears. The latest
// deprioritisation was not logged under that key, so the pass is tier 2 and
// is reached ahead of an older plain candidate (plan step 8: a run
// deprioritised before its pass appeared). This fixture isolates the forget:
// on the planned c1-5 fixture (a NON-refused re-evaluation) the end-of-tick
// prune also drops the key, which masks the deletion. Counterfactual: delete
// the headOfLineTierForgetRun call in record() → the stale key keeps the pass
// in tier 5 and the plain candidate takes the only unit → RED.
func TestTick_HeadOfLineTierReRefusedWithoutPassForgetsKey(t *testing.T) {
	lh := newHDLoopHarness(t)
	pass := lh.add(-2*time.Hour, nil)
	headOfLineTierSetPass(lh, pass, true, 51)
	var mu sync.Mutex
	held := map[string]bool{pass.ID: true}
	lh.b.marker = headOfLineTierMarker(&mu, held)
	l := lh.loop(func(c *HostDispatcherConfig) { c.PerTickCap = 1 })
	lh.tick(l)
	if o, _ := outcomeFor(l, pass.ID); !o.Held || len(l.refusedPass) != 1 {
		t.Fatalf("fixture: tick 1 outcome %+v refusedPass=%v; want the live pass held under its key", o, l.refusedPass)
	}
	lh.mu.Lock()
	delete(lh.passes, pass.ID)
	lh.mu.Unlock()
	lh.tick(l)
	if o, _ := outcomeFor(l, pass.ID); !o.Held || !l.deprioritised[pass.ID] {
		t.Fatalf("fixture: tick 2 outcome %+v deprioritised=%v; want the run held again without a pass", o, l.deprioritised[pass.ID])
	}
	if len(l.refusedPass) != 0 {
		t.Fatalf("tick 2 refusedPass = %v; want empty (the re-evaluation forgot the run's older key)", l.refusedPass)
	}
	mu.Lock()
	delete(held, pass.ID)
	mu.Unlock()
	plain := lh.add(-3*time.Hour, nil)
	headOfLineTierSetPass(lh, pass, true, 51)
	lh.tick(l)
	if markersFor(lh.b, pass.ID) != 3 || markersFor(lh.b, plain.ID) != 0 {
		t.Fatalf("tick 3 markers pass=%d plain=%d; want 3, 0 (the pass key was forgotten, so the pass is tier 2)", markersFor(lh.b, pass.ID), markersFor(lh.b, plain.ID))
	}
}

// d8: refusedPass is bounded by the deprioritised set. A held pass run that
// leaves the candidate list (it went terminal) is never evaluated again, so
// only the end-of-tick prune drops its key. Counterfactual: delete the prune
// loop in tick → the key outlives the run → RED.
func TestTick_HeadOfLineTierRefusedPassPrunedWithDeprioritised(t *testing.T) {
	lh := newHDLoopHarness(t)
	pass := lh.add(-time.Hour, nil)
	headOfLineTierSetPass(lh, pass, false, 61)
	other := lh.add(0, nil)
	var mu sync.Mutex
	held := map[string]bool{pass.ID: true}
	lh.b.marker = headOfLineTierMarker(&mu, held)
	l := lh.loop(nil)
	lh.tick(l)
	if len(l.refusedPass) != 1 || !l.deprioritised[pass.ID] {
		t.Fatalf("fixture: tick 1 refusedPass=%v deprioritised=%v; want the pass key held", l.refusedPass, l.deprioritised)
	}
	lh.b.mu.Lock()
	lh.b.runs[pass.ID].State = "succeeded"
	lh.b.mu.Unlock()
	lh.tick(l)
	if _, ok := outcomeFor(l, other.ID); !ok {
		t.Fatalf("fixture: tick 2 did not complete a candidate pass (outcomes %+v)", l.outcomes)
	}
	if l.deprioritised[pass.ID] || len(l.refusedPass) != 0 {
		t.Fatalf("tick 2 deprioritised=%v refusedPass=%v; want both empty (the run left the list)", l.deprioritised, l.refusedPass)
	}
}

// hdTransientRefusalFixture is the #5725 refresh-standing fixture: tick 1
// queues A (409), tick 2 refuses A transiently (mode), and before tick 3 a
// NEW candidate N whose created_at is OLDER than A's arrives with
// PerTickCap 1. The clock advances step between ticks.
//
//   - "share": the evidence's mechanism (ADR-104 A3 item 1). MaxInFlight 1;
//     S (created after A) spawns at tick 1, so its in-flight entry refuses
//     A's tick-2 refresh with cap_reached:max_in_flight; S settles before
//     tick 3.
//   - "held": A's tick-2 marker answers 500 (Held, so tier 5 without a
//     retained refresh).
//
// hold, when set, puts a dispatch hold on A's run before tick 3.
type hdTransientRefusalFixture struct {
	lh   *hdLoopHarness
	l    *hostDispatchLoop
	a, n *hdRun
}

func newHDTransientRefusalFixture(t *testing.T, mode string, step time.Duration, hold bool) hdTransientRefusalFixture {
	t.Helper()
	lh := newHDLoopHarness(t)
	a := lh.add(0, nil)
	var s *hdRun
	if mode == "share" {
		s = lh.add(time.Second, func(r *hdRun) { r.Stages = r.Stages[:1] })
	}
	aPosts := 0
	lh.b.marker = func(runID, _ string) (int, string) {
		if runID == a.ID {
			aPosts++
			if mode == "held" && aPosts == 2 {
				return 500, apiErrBody("internal", "marker failed")
			}
			return 409, queuedBody()
		}
		return 200, `{"transitioned":true,"stage_state":"dispatched"}`
	}
	l := lh.loop(func(c *HostDispatcherConfig) {
		if mode == "share" {
			c.MaxInFlight = 1
		}
	})
	lh.tick(l)
	if o, _ := outcomeFor(l, a.ID); !o.QueueEpisode {
		t.Fatalf("fixture tick 1: A outcome = %+v; want a queue episode", o)
	}
	if mode == "share" && (lh.spawner.n() != 1 || lh.spawner.spawns[0].Run != s.ID) {
		t.Fatalf("fixture tick 1: spawns = %+v; want S holding the only in-flight entry", lh.spawner.spawns)
	}
	lh.clock = lh.clock.Add(10 * time.Second)
	lh.tick(l)
	o, _ := outcomeFor(l, a.ID)
	switch mode {
	case "share":
		if o.Refusal != hdRefuseCapInFlight || o.QueueEpisode {
			t.Fatalf("fixture tick 2: A outcome = %+v; want %s", o, hdRefuseCapInFlight)
		}
		lh.b.setState(lh.b.runs[s.ID], s.Stages[0].ID, "succeeded")
	case "held":
		if !o.Held || o.QueueEpisode {
			t.Fatalf("fixture tick 2: A outcome = %+v; want a Held marker failure", o)
		}
	}
	n := lh.add(-time.Hour, nil)
	l.cfg.PerTickCap = 1
	if hold {
		lh.b.mu.Lock()
		a.DispatchHold = hdTestHold(a.ID, false)
		lh.b.mu.Unlock()
	}
	lh.clock = lh.clock.Add(step)
	return hdTransientRefusalFixture{lh: lh, l: l, a: a, n: n}
}

// TestTick_TransientRefusalKeepsQueuedRefresh (#5725, an ADR-104 A3 item 3
// conformance fix adjacent to the 11-29 root cause): a one-tick transient
// refusal of a queued refresh keeps its uncharged tier-1 standing while its
// last queued answer is younger than QueueTTL. At tick 3 A is re-POSTed ahead
// of the older new candidate N, and N still reaches the gate under PerTickCap
// 1, so A was uncharged. Pre-fix, tick 2's refusal deleted l.queued[A]; A
// then sorted in tier 4 (share) or tier 5 (held) behind N, N spent the only
// charged unit and A drew no tick-3 marker.
//
// "dispatch hold" (approval condition 5): the retained standing never
// bypasses the hold. A is still evaluated FIRST at tick 3 (tier 1) and is
// refused run_dispatch_held with no marker, and N reaches the gate.
func TestTick_TransientRefusalKeepsQueuedRefresh(t *testing.T) {
	for _, mode := range []string{"share", "held"} {
		t.Run(mode, func(t *testing.T) {
			f := newHDTransientRefusalFixture(t, mode, 10*time.Second, false)
			before := markersFor(f.lh.b, f.a.ID)
			f.lh.tick(f.l)
			if got := markersFor(f.lh.b, f.a.ID); got != before+1 {
				t.Fatalf("tick 3: A drew %d markers (had %d); want one more (the retained refresh is re-POSTed)", got, before)
			}
			if got := markersFor(f.lh.b, f.n.ID); got != 1 {
				t.Fatalf("tick 3: N drew %d markers; want 1 (A's refresh is uncharged, so N gets the only unit)", got)
			}
			if len(f.l.outcomes) < 2 || f.l.outcomes[0].RunID != f.a.ID || f.l.outcomes[1].RunID != f.n.ID {
				t.Fatalf("tick 3 outcomes = %+v; want A (refresh) then N", f.l.outcomes)
			}
		})
	}
	t.Run("dispatch hold", func(t *testing.T) {
		f := newHDTransientRefusalFixture(t, "share", 10*time.Second, true)
		before := markersFor(f.lh.b, f.a.ID)
		f.lh.tick(f.l)
		if got := markersFor(f.lh.b, f.a.ID); got != before {
			t.Fatalf("tick 3: held A drew %d markers (had %d); want none while its run is held", got, before)
		}
		if len(f.l.outcomes) < 2 || f.l.outcomes[0].RunID != f.a.ID || f.l.outcomes[0].Refusal != hdRefuseRunDispatchHeld {
			t.Fatalf("tick 3 outcomes = %+v; want A first (retained tier 1) refused %s", f.l.outcomes, hdRefuseRunDispatchHeld)
		}
		if got := markersFor(f.lh.b, f.n.ID); got != 1 {
			t.Fatalf("tick 3: N drew %d markers; want 1", got)
		}
	})
}

// TestTick_EpisodeEndingRefusalDropsQueuedRefresh (#5725): an outcome that
// proves the stage is no longer queued-dispatchable drops the refresh standing
// even inside QueueTTL. Tick 2 reads A's stages with none dispatchable
// (nothing_dispatchable, empty StageID), so only the episode-ends table can
// drop the record.
func TestTick_EpisodeEndingRefusalDropsQueuedRefresh(t *testing.T) {
	lh := newHDLoopHarness(t)
	a := lh.add(0, func(r *hdRun) { r.Stages = r.Stages[:1] })
	lh.b.marker = func(runID, _ string) (int, string) {
		if runID == a.ID {
			return 409, queuedBody()
		}
		return 200, `{"transitioned":true,"stage_state":"dispatched"}`
	}
	l := lh.loop(nil)
	lh.tick(l)
	if _, ok := l.queued[a.ID]; !ok {
		t.Fatalf("fixture: A not recorded as queued after tick 1")
	}
	lh.b.setState(lh.b.runs[a.ID], a.Stages[0].ID, "succeeded")
	lh.clock = lh.clock.Add(10 * time.Second)
	lh.tick(l)
	if o, _ := outcomeFor(l, a.ID); o.Refusal != hdRefuseNothingDispatchable || o.StageID != "" {
		t.Fatalf("tick 2: A outcome = %+v; want %s with no stage", o, hdRefuseNothingDispatchable)
	}
	if _, ok := l.queued[a.ID]; ok {
		t.Fatalf("tick 2: l.queued still holds A after an episode-ending refusal")
	}
}

// TestTick_QueuedRefreshStandingLapsesAfterQueueTTL (#5725): the retained
// standing is bounded by the QueueTTL (ADR-104 A3 item 3's forfeit kept). The
// fixture of TestTick_TransientRefusalKeepsQueuedRefresh, but the clock
// passes 61s after A's last queued answer before tick 3: A is a charged new
// candidate again, sorts behind the older N at PerTickCap 1 and draws no
// marker, and l.queued holds no live record for it.
func TestTick_QueuedRefreshStandingLapsesAfterQueueTTL(t *testing.T) {
	// The fixture already advanced 10s since A's tick-1 queued answer.
	f := newHDTransientRefusalFixture(t, "share", 51*time.Second, false)
	before := markersFor(f.lh.b, f.a.ID)
	f.lh.tick(f.l)
	if got := markersFor(f.lh.b, f.a.ID); got != before {
		t.Fatalf("tick 3: A drew %d markers (had %d); want none (its standing lapsed past the QueueTTL)", got, before)
	}
	if got := markersFor(f.lh.b, f.n.ID); got != 1 {
		t.Fatalf("tick 3: N drew %d markers; want 1", got)
	}
	if _, ok := f.l.queuedLive(f.a.ID); ok {
		t.Fatalf("tick 3: l.queued holds a live record for A after the QueueTTL lapsed")
	}
}

// TestTick_OtherStageRefusalDropsQueuedRefresh (#5725): a retained standing is
// for the queued STAGE. When the run's dispatchable stage changes inside the
// QueueTTL and the new stage is refused transiently (a marker 500, Held), the
// record is dropped: the new stage has no queue row to keep live.
func TestTick_OtherStageRefusalDropsQueuedRefresh(t *testing.T) {
	lh := newHDLoopHarness(t)
	a := lh.add(0, nil)
	planID, implID := a.Stages[0].ID, a.Stages[1].ID
	lh.b.marker = func(runID, stageID string) (int, string) {
		if runID == a.ID && stageID == planID {
			return 409, queuedBody()
		}
		if runID == a.ID {
			return 500, apiErrBody("internal", "marker failed")
		}
		return 200, `{"transitioned":true,"stage_state":"dispatched"}`
	}
	l := lh.loop(nil)
	lh.tick(l)
	if q, ok := l.queued[a.ID]; !ok || q.StageID != planID {
		t.Fatalf("fixture: A record = %+v (present %v); want queued on the plan stage", q, ok)
	}
	lh.b.setState(lh.b.runs[a.ID], planID, "succeeded")
	lh.b.setState(lh.b.runs[a.ID], implID, "awaiting_host_dispatch")
	lh.clock = lh.clock.Add(10 * time.Second)
	lh.tick(l)
	if o, _ := outcomeFor(l, a.ID); !o.Held || o.StageID != implID {
		t.Fatalf("tick 2: A outcome = %+v; want a Held refusal of the implement stage", o)
	}
	if _, ok := l.queued[a.ID]; ok {
		t.Fatalf("tick 2: l.queued still holds A's plan-stage record after its implement stage was refused")
	}
}

// ADR-151 D5 / #5710 slice 7 (R1): a local stage parked under a stop needs no
// recovery. Tick 1's run read carries all_stop and the awaiting stage is
// refused before any marker; tick 2's read carries none (the stop was
// released) and the stage spawns with no operator act. The fake CAS marker
// does not model the server's stop guard, so without the early refusal tick 1
// would spawn.
func TestHostDispatcher_AllStopClearedSpawnsOnNextTick(t *testing.T) {
	lh := newHDLoopHarness(t)
	stopID := uuid.NewString()
	r := lh.add(0, func(r *hdRun) { r.AllStop = hdTestAllStop("acme/widgets", stopID) })
	l := lh.loop(nil)
	lh.tick(l)
	if o, _ := outcomeFor(l, r.ID); o.Refusal != hdRefuseRepositoryAllStop || o.Spawned {
		t.Fatalf("tick 1 = %+v; want repository_all_stop, no spawn", o)
	}
	if markersFor(lh.b, r.ID) != 0 || lh.spawner.n() != 0 {
		t.Fatalf("tick 1: markers=%d spawns=%d; want 0, 0", markersFor(lh.b, r.ID), lh.spawner.n())
	}
	if got := lh.b.stageState(r.ID, r.Stages[0].ID); got != "awaiting_host_dispatch" {
		t.Fatalf("tick 1 stage state = %q; want awaiting_host_dispatch (nothing changed)", got)
	}
	if ref, ok := hdMustStatus(t, lh.dir).RunRefusals[r.ID]; !ok || ref.Code != "repository_all_stop" {
		t.Fatalf("run_refusals entry = %+v (present %v); want repository_all_stop", ref, ok)
	}
	lh.b.mu.Lock()
	r.AllStop = nil
	lh.b.mu.Unlock()
	lh.tick(l)
	if o, _ := outcomeFor(l, r.ID); !o.Spawned {
		t.Fatalf("tick 2 = %+v; want spawned on the first tick after the release", o)
	}
	if lh.spawner.n() != 1 || len(lh.b.acts) != 1 {
		t.Fatalf("after release: spawns=%d acts=%d; want 1, 1", lh.spawner.n(), len(lh.b.acts))
	}
	if _, ok := hdMustStatus(t, lh.dir).RunRefusals[r.ID]; ok {
		t.Fatal("the spawn did not clear the run's repository_all_stop entry")
	}
}

// ADR-151 D5 / #5710 slice 7 (R4): the marker arm returns through fail(), so
// BOTH reservations come back. A stale dead-runner re-spawn candidate (older,
// so evaluated first) holds the only in-flight slot (MaxInFlight 1) and its
// epoch's re-spawn when the marker answers 200 transitioned:false WITH the
// all_stop block, which the client turns into repository_all_stop. The run
// read carries no block, isolating the marker arm from the early refusal. The
// epoch stays available and the second run, on another repository, spawns in
// the same tick.
func TestHostDispatcher_MarkerAllStopReturnsReservations(t *testing.T) {
	lh := newHDLoopHarness(t)
	old := lh.clock.Add(-2 * time.Hour)
	stopID := uuid.NewString()
	stale := lh.add(-time.Hour, func(r *hdRun) { r.Stages[0].State = "dispatched"; r.Stages[0].UpdatedAt = old })
	other := lh.add(0, func(r *hdRun) { r.Repo = "acme/other" })
	block, _ := json.Marshal(hdTestAllStop("acme/widgets", stopID))
	lh.b.marker = func(runID, stageID string) (int, string) {
		if runID == stale.ID {
			return 200, fmt.Sprintf(`{"transitioned":false,"stage_state":"dispatched","all_stop":%s}`, block)
		}
		return 200, `{"transitioned":true,"stage_state":"dispatched"}`
	}
	l := lh.loop(func(c *HostDispatcherConfig) { c.MaxInFlight = 1 })
	lh.tick(l)
	o, _ := outcomeFor(l, stale.ID)
	if o.Spawned || o.Refusal != hdRefuseRepositoryAllStop || !o.Respawn {
		t.Fatalf("stale candidate = %+v; want repository_all_stop on the re-spawn path, no spawn", o)
	}
	hdAssertAllStopDetail(t, o.Detail, stopID)
	if !l.Allowed(stale.Stages[0].ID, old) {
		t.Error("the marker refusal left the stale re-spawn epoch consumed; fail() must return it")
	}
	if got, _ := outcomeFor(l, other.ID); !got.Spawned {
		t.Fatalf("second run = %+v; want spawned in the same tick (the gate reservation was returned)", got)
	}
	if lh.spawner.n() != 1 || lh.spawner.spawns[0].Run != other.ID {
		t.Fatalf("spawns = %+v; want only the second run", lh.spawner.spawns)
	}
}

// ADR-151 D5 / #5710 slice 7: a marker 409 repository_all_stop whose details
// carry the stop's reason and owner is recorded in status.json's run_refusals
// with a detail naming the stop by id only, the overlay reads that published
// entry as held, and a run on a second repository dispatches in the same tick.
func TestHostDispatcher_MarkerRepositoryAllStopDetailIsStopIDOnly(t *testing.T) {
	lh := newHDLoopHarness(t)
	stopID := uuid.NewString()
	stopped := lh.add(-time.Hour, nil)
	other := lh.add(0, func(r *hdRun) { r.Repo = "acme/other" })
	lh.b.marker = func(runID, _ string) (int, string) {
		if runID == stopped.ID {
			return 409, fmt.Sprintf(`{"error":{"code":"repository_all_stop","message":"a repository all stop is engaged","details":{"repo":"acme/widgets","stops":[{"stop_id":%q,"engaged_at":"2026-12-01T00:00:00Z","expired":false,"reason":%q,"owner_subject":%q,"owner_kind":"human"}],"release_by":{"rule":"r","verb":"v","owner_subjects":[%q]},"next_step":"fishhawk_all_stop"}}}`,
				stopID, hdAllStopReason, hdAllStopOwner, hdAllStopOwner)
		}
		return 200, `{"transitioned":true,"stage_state":"dispatched"}`
	}
	l := lh.loop(nil)
	lh.tick(l)
	st := hdMustStatus(t, lh.dir)
	ref, ok := st.RunRefusals[stopped.ID]
	if !ok || ref.Code != "repository_all_stop" || ref.StageID != stopped.Stages[0].ID {
		t.Fatalf("run_refusals entry = %+v (present %v); want repository_all_stop on stage %s", ref, ok, stopped.Stages[0].ID)
	}
	hdAssertAllStopDetail(t, ref.Detail, stopID)
	if got, _ := outcomeFor(l, other.ID); !got.Spawned || lh.spawner.n() != 1 || lh.spawner.spawns[0].Run != other.ID {
		t.Fatalf("second repository's run = %+v spawns=%+v; want it spawned in the same tick", got, lh.spawner.spawns)
	}
	obs, v := observeHostDispatch(hostDispatchProbe{found: true, dir: lh.dir, st: st}, stopped.ID, stopped.Stages[0].ID, lh.clock)
	if obs.State != hostDispatchStateHeld {
		t.Fatalf("overlay state = %q; want held", obs.State)
	}
	for _, bad := range []string{hdAllStopReason, hdAllStopOwner} {
		if strings.Contains(v.NextStep, bad) || strings.Contains(obs.RefusalDetail, bad) {
			t.Fatalf("overlay next_step %q / detail %q carries %q", v.NextStep, obs.RefusalDetail, bad)
		}
	}
}

// ADR-151 D5 / #5710 slice 7 (R4): a status file whose run_refusals entry is
// repository_all_stop reads held, kind human, with a next_step naming
// fishhawk_all_stop (status, then release) and the next-tick spawn, never the
// campaign hold's text. repository_all_stop_unavailable stays on the default
// refusing arm.
func TestObserveHostDispatch_RepositoryAllStopReadsHeld(t *testing.T) {
	runID, stageID := uuid.NewString(), uuid.NewString()
	stopID := uuid.NewString()
	write := func(t *testing.T, code, detail string) *campaignItemAwaiting {
		t.Helper()
		dir := filepath.Join(t.TempDir(), "hd")
		st := hdoStatus()
		st.RunRefusals = map[string]hostDispatchRunRefusal{runID: {RunID: runID, StageID: stageID, Code: code,
			Detail: detail, FirstAt: hdoNow.Add(-time.Minute), LastAt: hdoNow.Add(-10 * time.Second)}}
		hdoWrite(t, dir, st)
		return hdoOverlayOne(t, hdoResolver(map[string]string{hostDispatchStateDirEnv: dir}, t.TempDir(), nil), runID, stageID)
	}
	t.Run("held", func(t *testing.T) {
		blk := write(t, "repository_all_stop", hdRepositoryAllStopDetail([]string{stopID}))
		if blk.HostDispatch.State != hostDispatchStateHeld || blk.Kind != hostDispatchAwaitKindHuman || blk.Reason != hostDispatchReasonRefused {
			t.Fatalf("awaiting = %s/%s state %q; want human/refused held (next_step %q)", blk.Kind, blk.Reason, blk.HostDispatch.State, blk.NextStep)
		}
		hdoContainsAll(t, "next_step", blk.NextStep, "repository all stop", "fishhawk_all_stop action status", "fishhawk_all_stop action release", "next tick", stopID, "Do not dispatch past the stop")
		hdoContainsNone(t, "next_step", blk.NextStep, "linked campaign is not running", "fishhawk_resume_campaign", "fishhawk_dispatch_stage dispatches the stage by hand")
	})
	t.Run("unavailable reads refusing", func(t *testing.T) {
		blk := write(t, "repository_all_stop_unavailable", hdRepositoryAllStopUnavailableDetail)
		if blk.HostDispatch.State != hostDispatchStateRefusing || blk.Kind != hostDispatchAwaitKindHuman || blk.Reason != hostDispatchReasonRefused {
			t.Fatalf("awaiting = %s/%s state %q; want human/refused refusing", blk.Kind, blk.Reason, blk.HostDispatch.State)
		}
		hdoContainsAll(t, "next_step", blk.NextStep, "repository_all_stop_unavailable")
	})
}

// Each tick is a new observation, even when the dispatcher cannot launch.
// The filtered token alias must disappear before the family scan.
func TestDoctor_SpecProvisionTickToResult(t *testing.T) {
	clearDoctorProvisionEnv(t)
	lh := newHDLoopHarness(t)
	lh.d.r.api.hostLabel = func() hostLabelResolution { return hostLabelResolution{Label: "builder"} }
	l := lh.loop(nil)
	fb, srv := newDoctorFakeBackend(t)
	fb.resp = &OnboardingReadinessReport{Repo: "Acme/Widgets", App: OnboardingApp{InstallationID: 42}}
	r := hlDispatcherDoctorResolver(t, srv, lh.dir)
	r.hostDispatchNow = func() time.Time { return lh.clock }
	reads := 0
	r.hostDispatchOwner = func(fi os.FileInfo) (int, bool) {
		reads++
		return fileOwnerUID(fi)
	}
	const (
		preview      = "FISHHAWK_ACCEPTANCE_PREVIEW_CMD"
		registration = "FISHHAWK_ACCEPTANCE_PROVISIONER_DEV_CMD"
	)
	for i, tc := range []struct {
		state, interactive, dispatcher string
	}{
		{"live", "on", "off"},
		{"live", "off", "on"},
		{"paused", "on", "off"},
		{"failing", "off", "on"},
	} {
		lh.clock = lh.clock.Add(time.Second)
		if err := SetHostDispatcherPaused(lh.dir, tc.state == "paused"); err != nil {
			t.Fatal(err)
		}
		if tc.state == "failing" {
			lh.mu.Lock()
			lh.listCode = 500
			lh.mu.Unlock()
		}
		env := []string{"FISHHAWK_ACCEPTANCE_PREVIEW_ALIAS=" + hdTestBearer}
		if tc.dispatcher == "on" {
			env = append(env, "FISHHAWK_RUNNER_SPEC_PROVISIONERS=1")
		}
		t.Setenv("FISHHAWK_RUNNER_SPEC_PROVISIONERS", map[string]string{"on": "1", "off": "0"}[tc.interactive])
		localNames, remoteNames := []string{}, []string{}
		localWarnings, remoteWarnings := []string{}, []string{}
		if i == 0 {
			t.Setenv(preview, "interactive-canary")
			localNames = append(localNames, preview)
			localWarnings = append(localWarnings, doctorPreviewWarning)
			env = append(env, registration+"=dispatcher-canary")
			remoteNames = append(remoteNames, registration)
			remoteWarnings = append(remoteWarnings, doctorRegistryWarning)
		} else if err := os.Unsetenv(preview); err != nil {
			t.Fatal(err)
		}
		l.core.environ = func() []string { return env }
		lh.tick(l)
		st := hdMustStatus(t, lh.dir)
		if st.State(lh.clock) != tc.state {
			t.Fatalf("tick %d state = %s, want %s", i, st.State(lh.clock), tc.state)
		}
		raw, err := os.ReadFile(filepath.Join(lh.dir, hostDispatchStatusFile))
		if err != nil {
			t.Fatal(err)
		}
		var file map[string]json.RawMessage
		if err := json.Unmarshal(raw, &file); err != nil {
			t.Fatal(err)
		}
		families := func(p, n []string) map[string]any {
			return map[string]any{"preview": map[string]any{"names": p, "omitted": 0}, "provisioner": map[string]any{"names": n, "omitted": 0}}
		}
		checkDoctorProvisionJSON(t, file["acceptance_provisioning"], map[string]any{
			"runner_switch_on": tc.dispatcher == "on", "deprecated_variables": families([]string{}, remoteNames),
		})
		heartbeat := mustMarshalJSON(t, l.heartbeatSnapshot())
		for _, key := range []string{"acceptance_provisioning", "runner_switch_on", "deprecated_variables", registration, "canary"} {
			if strings.Contains(heartbeat, key) {
				t.Fatalf("tick %d: local data in heartbeat: %s", i, heartbeat)
			}
		}
		_, out, err := r.doctor(t.Context(), nil, DoctorInput{Repo: "Acme/Widgets"})
		if err != nil {
			t.Fatal(err)
		}
		if reads != i+1 || out.HostLabel.DispatcherLabel != "builder" || out.HostDispatchBudget.Status != "ok" {
			t.Fatalf("tick %d reads=%d label=%+v budget=%+v", i, reads, out.HostLabel, out.HostDispatchBudget)
		}
		file = nil
		if err := json.Unmarshal([]byte(mustMarshalJSON(t, out)), &file); err != nil {
			t.Fatal(err)
		}
		checkDoctorProvisionJSON(t, file["report"], fb.resp)
		checkDoctorProvisionJSON(t, file["acceptance_provisioning"], map[string]any{
			"status": "ok", "entitlement_variable": "FISHHAWKD_ACCEPTANCE_SPEC_PROVISIONER_REPOS", "entitlement_entry": "Acme/Widgets",
			"runner_variable": "FISHHAWK_RUNNER_SPEC_PROVISIONERS", "replacement_field": "target.provision",
			"interactive": map[string]any{"supply": tc.interactive, "deprecated_variables": families(localNames, []string{}), "warnings": localWarnings},
			"dispatcher":  map[string]any{"host": "builder", "supply": tc.dispatcher, "deprecated_variables": families([]string{}, remoteNames), "warnings": remoteWarnings},
		})
	}
}
