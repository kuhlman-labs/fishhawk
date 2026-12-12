package mcpserver

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/hostdispatcher"
	runpkg "github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// dispatch_hold_redact_test.go pins the MCP side of the dispatch-hold
// projection redaction (E116.46 / #6198): the host dispatcher's refusal
// detail never names an inherited hold's ancestor through the heartbeat the
// watch read re-serves; the watch and run-status tools serve a hidden
// ancestor's hold as exactly {held, inherited} and pass the SDK's output
// schema validation; and the real Postgres boundary from a persisted hold on
// a tenanted ancestor through the real GET handler, the client decode and
// the dispatcher.

// dhrMarker is a hold reason marker that must never reach a detail, a
// next_step or a redacted projection.
const dhrMarker = "REDACT-MARKER-6198"

// dhrHolder is the hidden ancestor's holder.
const dhrHolder = "github:hidden-holder"

// TestRunDispatchHeldRefusal_ReadBackThroughWatchStatus (D75 item 2): the
// details the dispatcher records for a FULL visible inherited hold (it can
// see the ancestor) and for full 409 details carrying a reason marker, stored
// as run_refusals of a visible live run's heartbeat, reach neither the REST
// watch body nor the fishhawk_get_watch_status structured output with the
// ancestor id, its holder or the marker. Both surfaces must also carry each
// refusal's run id and stage id together with the inherited detail, so the
// absence checks cannot pass on a read that dropped the refusals.
func TestRunDispatchHeldRefusal_ReadBackThroughWatchStatus(t *testing.T) {
	now := time.Now().UTC()
	w := seedWatchWorld(now)
	parent := uuid.NewString()
	fromRead := hdRunDispatchHeldDetail(&RunDispatchHold{HeldRunID: parent, Inherited: true, Reason: dhrMarker, HeldBy: dhrHolder, AuditSequence: 4})
	fromMarker := hdRunDispatchHeldDetail(runDispatchHoldFromDetails(map[string]any{
		"held_run_id": parent, "inherited": true, "held_by": dhrHolder, "reason": dhrMarker,
	}))
	heldRun, blockedRun := uuid.MustParse(w.ids["held"]), uuid.MustParse(w.ids["blocked"])
	stageOf := func(id uuid.UUID) string { return w.runs.stages[id][1].ID.String() }
	w.hb.recs[0].Heartbeat.RunRefusals = []hostdispatcher.RunRefusal{
		{RunID: heldRun.String(), StageID: stageOf(heldRun), Code: hdRefuseRunDispatchHeld, Detail: fromRead,
			Disposition: hostdispatcher.DispositionWaiting, FirstAt: now.Add(-time.Minute), LastAt: now.Add(-10 * time.Second)},
		{RunID: blockedRun.String(), StageID: stageOf(blockedRun), Code: hdRefuseRunDispatchHeld, Detail: fromMarker,
			Disposition: hostdispatcher.DispositionWaiting, FirstAt: now.Add(-time.Minute), LastAt: now.Add(-10 * time.Second)},
	}
	rec := &wsmBodyRecorder{}
	cs := wsmSession(t, w.config([]string{"read:runs", "read:audit"}), rec)
	res := wsmCall(t, cs, wsmRepo)
	if res.IsError {
		t.Fatalf("tool error: %+v", res.Content)
	}
	rec.mu.Lock()
	raw := string(rec.last)
	rec.mu.Unlock()
	structured, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(raw, hdRefuseRunDispatchHeld) {
		t.Fatalf("REST watch body carries no run_dispatch_held refusal; the fixture did not reach the read: %s", raw)
	}
	for name, body := range map[string]string{"REST watch body": raw, "structured tool output": string(structured)} {
		for _, bad := range []string{parent, dhrHolder, dhrMarker} {
			if strings.Contains(body, bad) {
				t.Errorf("%s names %q", name, bad)
			}
		}
		// Read-back strength (carried #6198 item 2): the absence checks
		// above hold vacuously if the watch overlay stops re-serving
		// run_refusals. Each seeded refusal must therefore come back as ONE
		// object naming its run id and stage id together with the inherited
		// detail, on both surfaces; dropping the re-serve (or rewriting the
		// detail) leaves no such object (RED).
		for _, id := range []uuid.UUID{heldRun, blockedRun} {
			if !dhrHasRefusal(t, body, id.String(), stageOf(id), hdRunDispatchHeldInheritedDetail) {
				t.Errorf("%s carries no object naming run %s and stage %s with the inherited detail: %s", name, id, stageOf(id), body)
			}
		}
	}
}

// dhrHasRefusal reports whether body holds one JSON object (at any depth)
// with a string value equal to runID, a string value equal to stageID, and
// detail somewhere inside it (a watch text envelope may wrap the detail).
func dhrHasRefusal(t *testing.T, body, runID, stageID, detail string) bool {
	t.Helper()
	var v any
	if err := json.Unmarshal([]byte(body), &v); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	var walk func(any) bool
	walk = func(n any) bool {
		switch x := n.(type) {
		case map[string]any:
			hasRun, hasStage := false, false
			for _, val := range x {
				if sv, ok := val.(string); ok {
					hasRun = hasRun || sv == runID
					hasStage = hasStage || sv == stageID
				}
			}
			if hasRun && hasStage {
				if b, err := json.Marshal(x); err == nil && strings.Contains(string(b), detail) {
					return true
				}
			}
			for _, val := range x {
				if walk(val) {
					return true
				}
			}
		case []any:
			for _, val := range x {
				if walk(val) {
					return true
				}
			}
		}
		return false
	}
	return walk(v)
}

// TestWatchStatusMirror_HiddenAncestorRedacted: a live child of a held parent
// in another account is held through it; the tool call succeeds (the SDK
// validates the output against the inferred schema) and the child's
// runs[].dispatch_hold in the structured output is exactly {held, inherited}.
func TestWatchStatusMirror_HiddenAncestorRedacted(t *testing.T) {
	now := time.Now().UTC()
	w := seedWatchWorld(now)
	parent := &runpkg.Run{ID: uuid.New(), Repo: wsmRepo, WorkflowID: "feature_change", State: runpkg.StateRunning,
		AccountID: "00000000-0000-0000-0000-0000000000cc", RunnerKind: runpkg.RunnerKindLocal, CreatedAt: now.Add(-time.Hour), UpdatedAt: now.Add(-time.Hour)}
	child := &runpkg.Run{ID: uuid.New(), Repo: wsmRepo, WorkflowID: "feature_change", State: runpkg.StateRunning, AccountID: wsmAcct,
		RunnerKind: runpkg.RunnerKindLocal, AutoDispatch: true, DecomposedFrom: &parent.ID, CreatedAt: now.Add(-time.Hour), UpdatedAt: now.Add(-time.Hour)}
	w.runs.runs[parent.ID], w.runs.runs[child.ID] = parent, child
	w.runs.stages[child.ID] = []*runpkg.Stage{{ID: uuid.New(), RunID: child.ID, Sequence: 1, Type: runpkg.StageTypeImplement,
		State: runpkg.StageStatePending, UpdatedAt: now.Add(-time.Minute)}}
	holder := dhrHolder
	w.aud.rows[parent.ID] = map[string][]*audit.Entry{"run_dispatch_hold_set": {{ID: uuid.New(), Category: "run_dispatch_hold_set",
		Sequence: 3, Timestamp: now.Add(-time.Minute), ActorSubject: &holder,
		Payload: json.RawMessage(`{"reason":"` + dhrMarker + `","actor":"` + dhrHolder + `"}`)}}}

	rec := &wsmBodyRecorder{}
	cs := wsmSession(t, w.config([]string{"read:runs", "read:audit"}), rec)
	res := wsmCall(t, cs, wsmRepo)
	if res.IsError {
		t.Fatalf("tool error (output-schema validation included): %+v", res.Content)
	}
	structured, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	var out struct {
		Runs []struct {
			ID           string          `json:"run_id"`
			DispatchHold json.RawMessage `json:"dispatch_hold"`
		} `json:"runs"`
	}
	if err := json.Unmarshal(structured, &out); err != nil {
		t.Fatalf("decode structured output: %v", err)
	}
	found := false
	for _, r := range out.Runs {
		if r.ID == child.ID.String() {
			found = true
			dhAssertRedacted(t, "watch runs[child].dispatch_hold", r.DispatchHold)
		}
	}
	if !found {
		t.Fatalf("structured runs[] lacks the child %s: %s", child.ID, structured)
	}
	for _, bad := range []string{parent.ID.String(), dhrHolder, dhrMarker} {
		if strings.Contains(string(structured), bad) {
			t.Errorf("structured watch output names %q", bad)
		}
	}
}

// dhrHeldChild is the Postgres world for the real-boundary tests: an
// untenanted child decomposed from a parent that carries a hold whose reason
// is dhrMarker, with the child's implement stage parked for host dispatch.
// hidden tenants the parent into a seeded account the fixture's token (no
// account) does not own, AFTER the hold is set, so the parent is hidden.
type dhrHeldChild struct {
	f             *e2eSlotFixture
	parent, child *runpkg.Run
	stage         *runpkg.Stage
	setSequence   int64
	root          string
}

func newDHRHeldChild(t *testing.T, hidden bool) *dhrHeldChild {
	t.Helper()
	f := newE2ESlotFixture(t)
	root := t.TempDir()
	f.r.allowedRoots = []string{root}
	parent, err := f.runRepo.CreateRun(f.ctx, runpkg.CreateRunParams{
		Repo: "x/y", WorkflowID: "feature_change", WorkflowSHA: "abc", TriggerSource: runpkg.TriggerCLI,
		RunnerKind: runpkg.RunnerKindLocal, WorkingDir: root, AutoDispatch: true,
	})
	if err != nil {
		t.Fatalf("create parent: %v", err)
	}
	wave2 := 1
	child, err := f.runRepo.CreateRun(f.ctx, runpkg.CreateRunParams{
		Repo: "x/y", WorkflowID: "feature_change", WorkflowSHA: "abc", TriggerSource: runpkg.TriggerCLI,
		RunnerKind: runpkg.RunnerKindLocal, WorkingDir: root, DecomposedFrom: &parent.ID, SliceIndex: &wave2,
		// Marked itself, so the dispatcher's eligibility check never reads
		// the (possibly hidden) parent: the hold is what refuses.
		AutoDispatch: true,
	})
	if err != nil {
		t.Fatalf("create child: %v", err)
	}
	st, err := f.runRepo.CreateStage(f.ctx, runpkg.CreateStageParams{
		RunID: child.ID, Sequence: 1, Type: runpkg.StageTypeImplement,
		ExecutorKind: runpkg.ExecutorAgent, ExecutorRef: "claude-code",
	})
	if err != nil {
		t.Fatalf("create stage: %v", err)
	}
	if _, err = f.runRepo.TransitionStage(f.ctx, st.ID, runpkg.StageStateAwaitingHostDispatch, nil); err != nil {
		t.Fatalf("park stage: %v", err)
	}
	set, err := f.r.api.SetRunDispatchHold(f.ctx, parent.ID, "set", dhrMarker)
	if err != nil || !set.Changed || set.AuditSequence == 0 {
		t.Fatalf("set hold = %+v, %v; want changed with an audit sequence", set, err)
	}
	if hidden {
		acct := uuid.New()
		if _, err := f.pool.Exec(f.ctx, `INSERT INTO accounts (id, account_key) VALUES ($1, $2)`, acct, "acct-"+acct.String()); err != nil {
			t.Fatalf("seed account: %v", err)
		}
		if _, err := f.pool.Exec(f.ctx, `UPDATE runs SET account_id = $1 WHERE id = $2`, acct, parent.ID); err != nil {
			t.Fatalf("tenant the parent: %v", err)
		}
	}
	return &dhrHeldChild{f: f, parent: parent, child: child, stage: st, setSequence: set.AuditSequence, root: root}
}

// evaluate runs the host dispatcher's evaluate on the child with no spawn
// possible, and asserts nothing spawned and the stage is still parked.
func (w *dhrHeldChild) evaluate(t *testing.T) hostDispatchOutcome {
	t.Helper()
	sp := &hdSpawner{}
	gate := &hdGate{}
	d := newHostDispatcher(w.f.r, "/bin/fishhawk-runner", gate, newHDCounter())
	d.spawn = sp.spawn
	d.probe = func(context.Context, string) runnerLivenessVerdict { return runnerDead }
	d.environ = func() []string { return []string{"PATH=/usr/bin"} }
	d.lineageLock = func(context.Context, hostDispatchLineageLockInput) hostDispatchLineageLock {
		return hostDispatchLineageLock{}
	}
	o := d.evaluate(w.f.ctx, w.child.ID)
	if o.Spawned || o.Refusal != hdRefuseRunDispatchHeld || o.StageID != w.stage.ID.String() {
		t.Fatalf("held child = %+v; want run_dispatch_held on stage %s, no spawn", o, w.stage.ID)
	}
	if sp.n() != 0 || gate.admits != 0 {
		t.Fatalf("held child: spawns=%d admits=%d; want 0, 0", sp.n(), gate.admits)
	}
	if got, err := w.f.runRepo.GetStage(w.f.ctx, w.stage.ID); err != nil || got.State != runpkg.StageStateAwaitingHostDispatch {
		t.Fatalf("stage after the held evaluation = %+v, %v; want awaiting_host_dispatch", got, err)
	}
	return o
}

// TestRunDispatchHold_RealServerHiddenAncestorRedacted crosses server authz,
// the projection, the JSON wire, the client decode and the host dispatcher
// over Postgres. Arm hidden: the parent is tenanted into an account the
// token does not own, so the child's decoded hold is the redacted shape
// (two keys on re-encode) and the dispatcher still refuses run_dispatch_held
// with the inherited constant. Arm visible: the parent stays untenanted, so
// the GET names it in full, yet the recorded detail names neither the parent
// nor its holder (the broader-visibility producer).
func TestRunDispatchHold_RealServerHiddenAncestorRedacted(t *testing.T) {
	t.Run("hidden", func(t *testing.T) {
		w := newDHRHeldChild(t, true)
		view, err := w.f.r.fetchRunDriveView(w.f.ctx, w.child.ID)
		if err != nil {
			t.Fatalf("fetchRunDriveView: %v", err)
		}
		if h := view.DispatchHold; h == nil || !h.redacted() || !h.Inherited {
			t.Fatalf("decoded child hold = %+v; want the redacted shape", h)
		}
		raw, _ := json.Marshal(view.DispatchHold)
		dhAssertRedacted(t, "decoded hidden-ancestor hold", raw)
		o := w.evaluate(t)
		if o.Detail != hdRunDispatchHeldInheritedDetail {
			t.Fatalf("detail %q; want hdRunDispatchHeldInheritedDetail", o.Detail)
		}
	})
	t.Run("visible", func(t *testing.T) {
		w := newDHRHeldChild(t, false)
		view, err := w.f.r.fetchRunDriveView(w.f.ctx, w.child.ID)
		if err != nil {
			t.Fatalf("fetchRunDriveView: %v", err)
		}
		if h := view.DispatchHold; h == nil || h.redacted() || h.HeldRunID != w.parent.ID.String() || h.Reason != dhrMarker || h.AuditSequence != w.setSequence {
			t.Fatalf("decoded child hold = %+v; want the full hold naming parent %s", h, w.parent.ID)
		}
		o := w.evaluate(t)
		for _, bad := range []string{w.parent.ID.String(), "github:op", dhrMarker} {
			if strings.Contains(o.Detail, bad) {
				t.Errorf("detail %q names %q", o.Detail, bad)
			}
		}
	})
}

// TestRunStatusTool_HiddenAncestorRedacted (D78 condition 3): the REGISTERED
// fishhawk_get_run_status tool, called through a real MCP session against the
// real server over Postgres, serves the hidden ancestor's hold as exactly
// {held, inherited} in its structured result, and the call succeeds, so the
// SDK's output-schema validation of the redacted shape passed.
func TestRunStatusTool_HiddenAncestorRedacted(t *testing.T) {
	w := newDHRHeldChild(t, true)
	ctx := context.Background()
	mcfg := config{backendURL: w.f.baseURL, apiToken: w.f.bearer}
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
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "fishhawk_get_run_status", Arguments: map[string]any{"run_id": w.child.ID.String()}})
	if err != nil {
		t.Fatalf("CallTool fishhawk_get_run_status: %v", err)
	}
	if res.IsError {
		t.Fatalf("tool error (output-schema validation included): %+v", res.Content)
	}
	structured, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	var out struct {
		Run struct {
			DispatchHold json.RawMessage `json:"dispatch_hold"`
		} `json:"run"`
	}
	if err := json.Unmarshal(structured, &out); err != nil {
		t.Fatalf("decode structured output: %v", err)
	}
	dhAssertRedacted(t, "get_run_status run.dispatch_hold", out.Run.DispatchHold)
	for _, bad := range []string{dhrMarker, `"held_by":"github:op"`} {
		if strings.Contains(string(structured), bad) {
			t.Errorf("structured run status names %q", bad)
		}
	}
}
