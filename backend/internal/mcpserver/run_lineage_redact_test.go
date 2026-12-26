package mcpserver

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/kuhlman-labs/fishhawk/backend/internal/apitoken"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/campaign"
	"github.com/kuhlman-labs/fishhawk/backend/internal/defaultbranch"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	runpkg "github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/server"
)

// run_lineage_redact_test.go pins the MCP side of the run-lineage redaction
// (E116.48 / #6201, slice 3) across the REAL boundary: server authz, the
// lineage projection, the audit read-time projection, the JSON wire, the MCP
// client decode, the registered fishhawk_get_run_status tool, the bound
// ladder and the host dispatcher, over Postgres.
//
// The world is its OWN and hold-free (not newDHRHeldChild, which always holds
// the parent and persists only decomposed_from): a parent and an auto_dispatch
// child persisting BOTH decomposed_from and parent_run_id with slice_index set
// and an implement stage parked awaiting_host_dispatch, a plan_reused_from row
// on the child naming the parent, and a server with CampaignRepo wired so the
// campaign-link read the dispatcher makes resolves "unlinked" instead of
// refusing before the lineage-lock step. The hidden arm tenants the parent by
// SQL into an account the fixture's account-less bearer does not own.

// rlWorld is the Postgres world for the lineage-redaction tests.
type rlWorld struct {
	ctx           context.Context
	baseURL       string
	bearer        string
	r             *runResolver
	runRepo       runpkg.Repository
	parent, child *runpkg.Run
	stage         *runpkg.Stage
	root          string
}

// newRLWorld builds the world. hidden tenants the parent AFTER every write,
// so the only difference between the arms is the parent's visibility.
func newRLWorld(t *testing.T, hidden bool) *rlWorld {
	t.Helper()
	ctx := context.Background()
	pool := pgtest.NewPool(t)
	runRepo := runpkg.NewPostgresRepository(pool)
	auditRepo := audit.NewPostgresRepository(pool)
	const bearer = "fhk_lineage_redact_e2e"
	s := server.New(server.Config{
		RunRepo:      runRepo,
		AuditRepo:    auditRepo,
		CampaignRepo: campaign.NewPostgresRepository(pool),
		// A resolvable default branch, so the dispatcher's base-branch step
		// passes and the evaluation reaches the lineage-lock step.
		DefaultBranch: defaultbranch.Static("main"),
		APITokenRepo: &stubMCPAPITokens{tok: &apitoken.Token{
			ID: uuid.New(), Subject: "github:op", PlainText: bearer,
			Scopes: []string{"read:runs", "write:runs", "read:audit"},
		}},
	})
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	api := newAPIClient(config{backendURL: ts.URL, apiToken: bearer})
	api.hostLabel = fixedHostLabel("e2e-host")
	root := t.TempDir()
	r := &runResolver{api: api, getenv: func(string) string { return "" }, allowedRoots: []string{root}}

	parent, err := runRepo.CreateRun(ctx, runpkg.CreateRunParams{
		Repo: "x/y", WorkflowID: "feature_change", WorkflowSHA: "abc", TriggerSource: runpkg.TriggerCLI,
		RunnerKind: runpkg.RunnerKindLocal, WorkingDir: root, AutoDispatch: true,
	})
	if err != nil {
		t.Fatalf("create parent: %v", err)
	}
	slice := 0
	child, err := runRepo.CreateRun(ctx, runpkg.CreateRunParams{
		Repo: "x/y", WorkflowID: "feature_change", WorkflowSHA: "abc", TriggerSource: runpkg.TriggerCLI,
		RunnerKind: runpkg.RunnerKindLocal, WorkingDir: root,
		DecomposedFrom: &parent.ID, ParentRunID: &parent.ID, SliceIndex: &slice,
		// Marked itself, so eligible() never reads the (possibly hidden)
		// parent: the lineage-lock step is what the hidden arm exercises.
		AutoDispatch: true,
	})
	if err != nil {
		t.Fatalf("create child: %v", err)
	}
	if child.DecomposedFrom == nil || child.ParentRunID == nil {
		t.Fatalf("child row = %+v; want both lineage links persisted", child)
	}
	st, err := runRepo.CreateStage(ctx, runpkg.CreateStageParams{
		RunID: child.ID, Sequence: 1, Type: runpkg.StageTypeImplement,
		ExecutorKind: runpkg.ExecutorAgent, ExecutorRef: "claude-code",
	})
	if err != nil {
		t.Fatalf("create stage: %v", err)
	}
	if _, err = runRepo.TransitionStage(ctx, st.ID, runpkg.StageStateAwaitingHostDispatch, nil); err != nil {
		t.Fatalf("park stage: %v", err)
	}
	// The provenance row in writePlanReusedFromAudit's shape: the parent id
	// under parent_run_id, the rest of the payload benign.
	payload, _ := json.Marshal(map[string]any{
		"parent_run_id":           parent.ID.String(),
		"parent_failure_category": "B",
		"source":                  "operator_recovery",
		"reason":                  "lineage redaction fixture",
	})
	actor := audit.ActorUser
	subject := "github:op"
	if _, err := auditRepo.AppendChained(ctx, audit.ChainAppendParams{
		RunID: child.ID, Timestamp: time.Now().UTC(), Category: "plan_reused_from",
		ActorKind: &actor, ActorSubject: &subject, Payload: payload,
	}); err != nil {
		t.Fatalf("append plan_reused_from: %v", err)
	}
	if hidden {
		acct := uuid.New()
		if _, err := pool.Exec(ctx, `INSERT INTO accounts (id, account_key) VALUES ($1, $2)`, acct, "acct-"+acct.String()); err != nil {
			t.Fatalf("seed account: %v", err)
		}
		if _, err := pool.Exec(ctx, `UPDATE runs SET account_id = $1 WHERE id = $2`, acct, parent.ID); err != nil {
			t.Fatalf("tenant the parent: %v", err)
		}
	}
	return &rlWorld{ctx: ctx, baseURL: ts.URL, bearer: bearer, r: r, runRepo: runRepo, parent: parent, child: child, stage: st, root: root}
}

// rawGet issues an authenticated GET against the real server and returns the
// raw body, so an assertion sees the bytes on the wire, not a decode.
func (w *rlWorld) rawGet(t *testing.T, path string) string {
	t.Helper()
	req, err := http.NewRequestWithContext(w.ctx, http.MethodGet, w.baseURL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+w.bearer)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s = %d: %s", path, resp.StatusCode, body)
	}
	return string(body)
}

// rlCountingLock is the lineage-lock probe fake: it counts calls and answers
// Held, so a probe that IS reached refuses lineage_lock_held.
type rlCountingLock struct{ calls atomic.Int64 }

func (l *rlCountingLock) probe(context.Context, hostDispatchLineageLockInput) hostDispatchLineageLock {
	l.calls.Add(1)
	return hostDispatchLineageLock{Held: true}
}

// evaluate runs the host dispatcher's evaluate on the child with no spawn
// possible and returns the outcome and the probe call count.
func (w *rlWorld) evaluate(t *testing.T) (hostDispatchOutcome, int64) {
	t.Helper()
	sp := &hdSpawner{}
	gate := &hdGate{}
	lock := &rlCountingLock{}
	d := newHostDispatcher(w.r, "/bin/fishhawk-runner", gate, newHDCounter())
	d.spawn = sp.spawn
	d.probe = func(context.Context, string) runnerLivenessVerdict { return runnerDead }
	d.environ = func() []string { return []string{"PATH=/usr/bin"} }
	d.lineageLock = lock.probe
	o := d.evaluate(w.ctx, w.child.ID)
	if o.Spawned || sp.n() != 0 || gate.admits != 0 {
		t.Fatalf("evaluate = %+v (spawns=%d admits=%d); want a refusal before the gate", o, sp.n(), gate.admits)
	}
	return o, lock.calls.Load()
}

// callRunStatus calls the REGISTERED fishhawk_get_run_status tool through a
// real MCP session and returns its structured output bytes.
func (w *rlWorld) callRunStatus(t *testing.T) []byte {
	t.Helper()
	mcfg := config{backendURL: w.baseURL, apiToken: w.bearer}
	srv := buildServer(mcfg)
	registerTools(srv, &runResolver{api: newAPIClient(mcfg), getenv: envFuncFromMap(nil)})
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	ss, err := srv.Connect(w.ctx, serverTransport, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	t.Cleanup(func() { _ = ss.Close() })
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0"}, nil).Connect(w.ctx, clientTransport, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	res, err := cs.CallTool(w.ctx, &mcp.CallToolParams{Name: "fishhawk_get_run_status", Arguments: map[string]any{"run_id": w.child.ID.String()}})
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
	return structured
}

// TestRunLineage_RealServerHiddenAncestor is the cross-boundary pin.
//
// Arm hidden: the parent is tenanted out of the bearer's visibility, so
//   - the raw GET body names no parent uuid and carries both flags;
//   - the client decode has both ids nil and both flags true (mirror tag drift
//     decodes the flags false and fails here);
//   - the registered fishhawk_get_run_status output names no parent uuid
//     anywhere (run block AND recent_audit) and carries decomposed_from_redacted
//     and the recent_audit parent_run_id_redacted marker;
//   - the host dispatcher refuses lineage_lock_probe_failed with the
//     visibility detail and ZERO probe calls (deleting the redaction check
//     makes the Held:true fake record a call and refuse lineage_lock_held);
//   - guardNoPRImplement blocks.
//
// Arm visible (the baseline that makes the hidden arm non-vacuous): the GET
// names the parent, and the probe IS reached (calls >= 1, lineage_lock_held).
func TestRunLineage_RealServerHiddenAncestor(t *testing.T) {
	t.Run("hidden", func(t *testing.T) {
		w := newRLWorld(t, true)
		parentID := w.parent.ID.String()

		raw := w.rawGet(t, "/v0/runs/"+w.child.ID.String())
		if strings.Contains(strings.ToLower(raw), parentID) {
			t.Errorf("raw GET body names the hidden parent %s: %s", parentID, raw)
		}
		for _, flag := range []string{`"parent_run_id_redacted":true`, `"decomposed_from_redacted":true`} {
			if !strings.Contains(raw, flag) {
				t.Errorf("raw GET body lacks %s: %s", flag, raw)
			}
		}

		got, err := w.r.api.GetRun(w.ctx, w.child.ID)
		if err != nil {
			t.Fatalf("client GetRun: %v", err)
		}
		if got.DecomposedFrom != nil || got.ParentRunID != nil {
			t.Errorf("decoded links = (%v, %v); want both nil for a hidden parent", got.DecomposedFrom, got.ParentRunID)
		}
		if !got.DecomposedFromRedacted || !got.ParentRunIDRedacted {
			t.Fatalf("decoded flags = (decomposed_from_redacted %v, parent_run_id_redacted %v); want both true", got.DecomposedFromRedacted, got.ParentRunIDRedacted)
		}
		if !got.isDecompositionChild() {
			t.Error("isDecompositionChild() = false for a redacted child")
		}

		structured := w.callRunStatus(t)
		if strings.Contains(strings.ToLower(string(structured)), parentID) {
			t.Errorf("fishhawk_get_run_status output names the hidden parent %s: %s", parentID, structured)
		}
		var out struct {
			Run struct {
				DecomposedFromRedacted bool `json:"decomposed_from_redacted"`
				ParentRunIDRedacted    bool `json:"parent_run_id_redacted"`
			} `json:"run"`
			RecentAudit []struct {
				Category string          `json:"category"`
				Payload  json.RawMessage `json:"payload"`
			} `json:"recent_audit"`
		}
		if err := json.Unmarshal(structured, &out); err != nil {
			t.Fatalf("decode structured output: %v", err)
		}
		if !out.Run.DecomposedFromRedacted || !out.Run.ParentRunIDRedacted {
			t.Errorf("tool run block flags = %+v; want both true", out.Run)
		}
		foundMarker := false
		for _, e := range out.RecentAudit {
			if e.Category == "plan_reused_from" && strings.Contains(string(e.Payload), `"parent_run_id_redacted":true`) {
				foundMarker = true
			}
		}
		if !foundMarker {
			t.Errorf("recent_audit lacks the plan_reused_from parent_run_id_redacted marker: %s", structured)
		}

		o, calls := w.evaluate(t)
		if o.Refusal != hdRefuseLineageLockProbeFailed || o.Detail != hdLineageLockRedactedParentDetail {
			t.Errorf("evaluate = %+v; want lineage_lock_probe_failed with the redacted-parent detail", o)
		}
		if calls != 0 {
			t.Errorf("lineage-lock probe calls = %d; want 0 (the lock root cannot be computed for a redacted parent)", calls)
		}
		if strings.Contains(o.Detail, parentID) {
			t.Errorf("refusal detail names the hidden parent: %q", o.Detail)
		}

		_, gerr := w.r.guardNoPRImplement(w.ctx, w.child.ID, "implement", false)
		if gerr == nil {
			t.Fatal("guardNoPRImplement must block a redacted decomposition child")
		}
		if !strings.Contains(gerr.Error(), decomposedFromRunPhrase) || strings.Contains(gerr.Error(), parentID) {
			t.Errorf("guardNoPRImplement refusal = %v; want the redacted phrase and no parent id", gerr)
		}
	})
	t.Run("visible", func(t *testing.T) {
		w := newRLWorld(t, false)
		parentID := w.parent.ID.String()

		raw := w.rawGet(t, "/v0/runs/"+w.child.ID.String())
		if !strings.Contains(raw, `"decomposed_from":"`+parentID+`"`) || strings.Contains(raw, "_redacted") {
			t.Errorf("visible raw GET body = %s; want decomposed_from = %s and no redaction flag", raw, parentID)
		}
		got, err := w.r.api.GetRun(w.ctx, w.child.ID)
		if err != nil {
			t.Fatalf("client GetRun: %v", err)
		}
		if got.DecomposedFrom == nil || *got.DecomposedFrom != parentID || got.DecomposedFromRedacted || got.ParentRunIDRedacted {
			t.Fatalf("visible decode = (%v, %v, %v); want decomposed_from %s, flags false", got.DecomposedFrom, got.DecomposedFromRedacted, got.ParentRunIDRedacted, parentID)
		}
		o, calls := w.evaluate(t)
		if o.Refusal != hdRefuseLineageLockHeld {
			t.Errorf("visible evaluate = %+v; want lineage_lock_held (the probe is reached)", o)
		}
		if calls < 1 {
			t.Errorf("visible lineage-lock probe calls = %d; want >= 1, else the hidden arm's 0 is vacuous", calls)
		}
	})
}

// TestRunLineage_BoundedStatusKeepsFlags: the hidden child's status bounded
// at the diagnosis skeleton and at the constant-size floor (budget 0) still
// carries both redaction flags and no parent uuid. Mechanism: the decoded
// hidden output has both flags true, so removing the carry from
// skeletonRunStatus or minimalRunStatusFrom drops them at that tier (RED).
func TestRunLineage_BoundedStatusKeepsFlags(t *testing.T) {
	w := newRLWorld(t, true)
	parentID := w.parent.ID.String()
	got, err := w.r.api.GetRun(w.ctx, w.child.ID)
	if err != nil {
		t.Fatalf("client GetRun: %v", err)
	}
	full := GetRunStatusOutput{Run: *got}
	sk, _, err := skeletonRunStatus(full, w.child.ID.String(), fixedBudget(1<<20))
	if err != nil {
		t.Fatalf("skeleton: %v", err)
	}
	floor, err := minimalRunStatus(full, w.child.ID.String(), fixedBudget(0))
	if err != nil {
		t.Fatalf("floor: %v", err)
	}
	for name, out := range map[string]GetRunStatusOutput{"skeleton": sk, "floor": floor} {
		if !out.Run.DecomposedFromRedacted || !out.Run.ParentRunIDRedacted {
			t.Errorf("%s tier flags = (decomposed_from_redacted %v, parent_run_id_redacted %v); want both true", name, out.Run.DecomposedFromRedacted, out.Run.ParentRunIDRedacted)
		}
		b, _ := json.Marshal(out)
		if strings.Contains(string(b), parentID) {
			t.Errorf("%s tier names the hidden parent: %s", name, b)
		}
	}
}
