package mcpe2e_test

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/githubclient"
	runpkg "github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/server"
	"github.com/kuhlman-labs/fishhawk/backend/internal/signing"
)

// stageDeadlineWorkflowSpec is a minimal feature_change spec whose implement
// stage declares an explicit 60m executor timeout, so resolveAgentTimeout
// resolves a deterministic 3600s agent wall clock (no plan/calibration widens
// it) — the value the whole seam under test must carry to the MCP surface.
var stageDeadlineWorkflowSpec = []byte(`version: "0.3"
workflows:
  feature_change:
    stages:
      - id: plan
        type: plan
        executor:
          agent: claude-code
        produces:
          - artifact: plan
            schema: standard_v1
      - id: implement
        type: implement
        executor:
          agent: claude-code
          timeout: 60m
`)

// TestE2E_StageDeadline_RemainingBudgetOnWaitStatus is the #2540 cross-boundary
// done-means test. It carries ONE spec-resolved agent budget through the WHOLE
// composition, which the per-layer units each cover only in isolation:
//
//	spec-resolved agent timeout (resolveAgentTimeout on the REAL backend)
//	→ REST serialization (stageResponse.agent_timeout_seconds on
//	  GET /v0/runs/{id}/stages)
//	→ MCP client decode (the client Stage mirror's json tag)
//	→ classification (stageWaitStatusFor folds elapsed + remaining)
//	→ the surfaced fields (implement_stage_wait_status.{elapsed_seconds,
//	  agent_timeout_seconds, deadline_seconds_remaining} on
//	  fishhawk_get_run_status)
//
// No fakeBackend anywhere: the router, the repos, the database and the MCP
// server process are all real. A json-tag mismatch at either seam — the wire
// mirror the per-layer tests cannot catch — passes every unit test and fails
// here (#618). It also asserts the identity elapsed + remaining ==
// agent_timeout (so a clock/derivation drift between the two shows as a failing
// identity, not silent skew) and that all three fields drop once the stage goes
// terminal.
func TestE2E_StageDeadline_RemainingBudgetOnWaitStatus(t *testing.T) {
	t.Parallel()
	fx := newFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	auditRepo := audit.NewPostgresRepository(fx.pool)
	signingRepo := signing.NewPostgresRepository(fx.pool)
	srv := server.New(server.Config{
		Addr:         "127.0.0.1:0",
		RunRepo:      fx.runRepo,
		AuditRepo:    auditRepo,
		SigningRepo:  signingRepo,
		APITokenRepo: fx.apitokenRepo,
		GitHub:       githubclient.New(nil),
	})
	httpSrv := httptest.NewServer(srv.Handler())
	t.Cleanup(httpSrv.Close)

	session := connectMCPClient(t, ctx, fx.mcpBinary, fx.operatorTok, httpSrv.URL)

	r, err := fx.runRepo.CreateRun(ctx, runpkg.CreateRunParams{
		Repo:          "kuhlman-labs/fishhawk",
		WorkflowID:    "feature_change",
		WorkflowSHA:   "deadbeef",
		TriggerSource: runpkg.TriggerCLI,
		WorkflowSpec:  stageDeadlineWorkflowSpec,
	})
	if err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	planStage, err := fx.runRepo.CreateStage(ctx, runpkg.CreateStageParams{
		RunID: r.ID, Sequence: 1, Type: runpkg.StageTypePlan,
		ExecutorKind: runpkg.ExecutorAgent, ExecutorRef: "fishhawk/runner@v1",
		RequiresApproval: true,
	})
	if err != nil {
		t.Fatalf("CreateStage(plan): %v", err)
	}
	finishPlan(t, ctx, fx.runRepo, planStage.ID)
	implStage, err := fx.runRepo.CreateStage(ctx, runpkg.CreateStageParams{
		RunID: r.ID, Sequence: 2, Type: runpkg.StageTypeImplement,
		ExecutorKind: runpkg.ExecutorAgent, ExecutorRef: "fishhawk/runner@v1",
	})
	if err != nil {
		t.Fatalf("CreateStage(implement): %v", err)
	}

	// Put the implement stage ~600s into its run. started_at is written under
	// COALESCE, so the transition ladder cannot backdate it — set it directly.
	// This is the fixture, not the control: the derivation under test reads it.
	const elapsed = 600
	const wantBudget = 3600 // the spec's 60m implement executor timeout
	startedAt := time.Now().UTC().Add(-elapsed * time.Second)
	for _, to := range []runpkg.StageState{runpkg.StageStateDispatched, runpkg.StageStateRunning} {
		if _, err := fx.runRepo.TransitionStage(ctx, implStage.ID, to, nil); err != nil {
			t.Fatalf("TransitionStage(implement → %s): %v", to, err)
		}
	}
	// Backdate BOTH started_at and dispatched_at to ~600s ago (#3335): a normal
	// running stage 600s in was dispatched 600s ago, so the per-attempt deadline
	// clock aligns with the cumulative elapsed clock and the identity below holds.
	if _, err := fx.pool.Exec(ctx,
		`UPDATE stages SET started_at = $1, dispatched_at = $1 WHERE id = $2`, startedAt, implStage.ID); err != nil {
		t.Fatalf("backdate implement started_at/dispatched_at: %v", err)
	}

	// Running: the deadline fields ride the surface, spec-resolved and consistent.
	ws := implementDeadlineStatus(t, ctx, session, r.ID)
	if ws == nil {
		t.Fatal("implement_stage_wait_status is nil")
	}
	if ws.Status != "running" {
		t.Fatalf("status = %q, want running", ws.Status)
	}
	if ws.AgentTimeoutSeconds != wantBudget {
		t.Errorf("agent_timeout_seconds = %d, want %d (the spec's 60m implement timeout)", ws.AgentTimeoutSeconds, wantBudget)
	}
	// elapsed is 600 plus the sliver between backdate and the server's clock read.
	if ws.ElapsedSeconds < elapsed || ws.ElapsedSeconds > elapsed+30 {
		t.Errorf("elapsed_seconds = %d, want ~%d", ws.ElapsedSeconds, elapsed)
	}
	if ws.DeadlineSecondsRemaining == nil {
		t.Fatal("deadline_seconds_remaining is nil, want present for a running stage with a known budget")
	}
	// The load-bearing identity: elapsed + remaining == agent_timeout. A drift
	// between the two clocks shows as a failing identity rather than silent skew.
	if ws.ElapsedSeconds+*ws.DeadlineSecondsRemaining != ws.AgentTimeoutSeconds {
		t.Errorf("elapsed + remaining != agent_timeout: %d + %d != %d",
			ws.ElapsedSeconds, *ws.DeadlineSecondsRemaining, ws.AgentTimeoutSeconds)
	}

	// Terminal: all three deadline fields drop (mirrors poll_interval_seconds).
	if _, err := fx.runRepo.TransitionStage(ctx, implStage.ID, runpkg.StageStateSucceeded, nil); err != nil {
		t.Fatalf("TransitionStage(implement → succeeded): %v", err)
	}
	term := implementDeadlineStatus(t, ctx, session, r.ID)
	if term == nil {
		t.Fatal("implement_stage_wait_status is nil after terminal")
	}
	if term.Status != "succeeded" {
		t.Fatalf("status = %q, want succeeded", term.Status)
	}
	if term.AgentTimeoutSeconds != 0 || term.ElapsedSeconds != 0 || term.DeadlineSecondsRemaining != nil {
		t.Errorf("terminal stage still carries deadline fields: elapsed=%d agent_timeout=%d remaining=%v",
			term.ElapsedSeconds, term.AgentTimeoutSeconds, term.DeadlineSecondsRemaining)
	}
}

// TestE2E_StageDeadline_RedispatchReportsPerAttemptBudget is the #3335
// cross-boundary vehicle (persistence → domain type → HTTP response → MCP
// projection): a stage whose started_at predates its whole budget but which was
// re-dispatched seconds ago must report a NEAR-FULL deadline_seconds_remaining
// (derived from the per-attempt dispatch clock), not 0 (a cumulative clock).
// Per-layer units each pass while the seam breaks; only the end-to-end read
// pins it.
func TestE2E_StageDeadline_RedispatchReportsPerAttemptBudget(t *testing.T) {
	t.Parallel()
	fx := newFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	srv := server.New(server.Config{
		Addr:         "127.0.0.1:0",
		RunRepo:      fx.runRepo,
		AuditRepo:    audit.NewPostgresRepository(fx.pool),
		SigningRepo:  signing.NewPostgresRepository(fx.pool),
		APITokenRepo: fx.apitokenRepo,
		GitHub:       githubclient.New(nil),
	})
	httpSrv := httptest.NewServer(srv.Handler())
	t.Cleanup(httpSrv.Close)
	session := connectMCPClient(t, ctx, fx.mcpBinary, fx.operatorTok, httpSrv.URL)

	r, err := fx.runRepo.CreateRun(ctx, runpkg.CreateRunParams{
		Repo: "kuhlman-labs/fishhawk", WorkflowID: "feature_change", WorkflowSHA: "deadbeef",
		TriggerSource: runpkg.TriggerCLI, WorkflowSpec: stageDeadlineWorkflowSpec,
	})
	if err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	planStage, err := fx.runRepo.CreateStage(ctx, runpkg.CreateStageParams{
		RunID: r.ID, Sequence: 1, Type: runpkg.StageTypePlan,
		ExecutorKind: runpkg.ExecutorAgent, ExecutorRef: "fishhawk/runner@v1", RequiresApproval: true,
	})
	if err != nil {
		t.Fatalf("CreateStage(plan): %v", err)
	}
	finishPlan(t, ctx, fx.runRepo, planStage.ID)
	implStage, err := fx.runRepo.CreateStage(ctx, runpkg.CreateStageParams{
		RunID: r.ID, Sequence: 2, Type: runpkg.StageTypeImplement,
		ExecutorKind: runpkg.ExecutorAgent, ExecutorRef: "fishhawk/runner@v1",
	})
	if err != nil {
		t.Fatalf("CreateStage(implement): %v", err)
	}

	const wantBudget = 3600 // spec's 60m implement executor timeout
	// Dispatch → running stamps dispatched_at (migration 0072 trigger) ~now, and
	// started_at ~now under COALESCE. Then backdate ONLY started_at to well past
	// the whole budget — the shape of a stage re-dispatched seconds ago whose
	// original start is ancient. deadline must come from the recent dispatch.
	for _, to := range []runpkg.StageState{runpkg.StageStateDispatched, runpkg.StageStateRunning} {
		if _, err := fx.runRepo.TransitionStage(ctx, implStage.ID, to, nil); err != nil {
			t.Fatalf("TransitionStage(implement → %s): %v", to, err)
		}
	}
	if _, err := fx.pool.Exec(ctx,
		`UPDATE stages SET started_at = $1 WHERE id = $2`,
		time.Now().UTC().Add(-4000*time.Second), implStage.ID); err != nil {
		t.Fatalf("backdate implement started_at: %v", err)
	}

	ws := implementDeadlineStatus(t, ctx, session, r.ID)
	if ws == nil {
		t.Fatal("implement_stage_wait_status is nil")
	}
	if ws.DeadlineSecondsRemaining == nil {
		t.Fatal("deadline_seconds_remaining is nil, want a near-full per-attempt budget")
	}
	// Near-full: the attempt started seconds ago, so the remaining budget is
	// within a small sliver of the whole 3600 — emphatically NOT 0.
	if *ws.DeadlineSecondsRemaining < wantBudget-120 {
		t.Errorf("deadline_seconds_remaining = %d, want near %d (per-attempt from the recent dispatch, not the 4000s-old start)",
			*ws.DeadlineSecondsRemaining, wantBudget)
	}
	// elapsed_seconds stays CUMULATIVE from the original start (>= 4000).
	if ws.ElapsedSeconds < 4000 {
		t.Errorf("elapsed_seconds = %d, want >= 4000 (cumulative from the original start)", ws.ElapsedSeconds)
	}
	// attempt_elapsed_seconds is the small per-attempt value the deadline derives from.
	if ws.AttemptElapsedSeconds == nil || *ws.AttemptElapsedSeconds > 120 {
		t.Errorf("attempt_elapsed_seconds = %v, want a small value (recent dispatch)", ws.AttemptElapsedSeconds)
	}
}

// pkgSrcDir is this package's SOURCE directory, captured once at package init
// (go test runs the binary from it), so the shared wire golden resolves under
// -trimpath too — the backend/internal/testanchor rule (#4179).
var pkgSrcDir = mustGetwd()

func mustGetwd() string {
	dir, err := os.Getwd()
	if err != nil {
		panic(fmt.Sprintf("pkgSrcDir: os.Getwd: %v", err))
	}
	return dir
}

// fmtIntPtr renders an optional int for a failure message ("<nil>" or the value).
func fmtIntPtr(p *int) string {
	if p == nil {
		return "<nil>"
	}
	return strconv.Itoa(*p)
}

// TestE2E_StageDeadline_GatePhaseReportsGateBudget is the #4023 cross-boundary
// done-means test. A stage dispatched 79 minutes ago under a 60-minute agent
// budget is, by the legacy attempt clock, past its deadline (0 remaining) —
// the false stage_deadline_exceeded the issue observed while the verify gate
// was still running. With the runner reporting its GATE phase, the deadline
// must come from the gate budget instead. The whole seam is real:
//
//	runner-shaped wire body (the SHARED golden testdata/wire/stage_progress_phase.json)
//	→ the real ingest route POST /v0/runs/{id}/stages/{id}/progress
//	→ stages.progress JSONB → GET /v0/runs/{id}/stages
//	→ the fishhawk-mcp binary's client decode → stageWaitStatusFor
//	→ implement_stage_wait_status on fishhawk_get_run_status
//
// It then reports the AGENT phase and asserts the agent budget is charged by
// the runner's phase clock (3600 - phase_elapsed), not the 79-minute attempt.
func TestE2E_StageDeadline_GatePhaseReportsGateBudget(t *testing.T) {
	t.Parallel()
	fx := newFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	srv := server.New(server.Config{
		Addr:         "127.0.0.1:0",
		RunRepo:      fx.runRepo,
		AuditRepo:    audit.NewPostgresRepository(fx.pool),
		SigningRepo:  signing.NewPostgresRepository(fx.pool),
		APITokenRepo: fx.apitokenRepo,
		GitHub:       githubclient.New(nil),
	})
	httpSrv := httptest.NewServer(srv.Handler())
	t.Cleanup(httpSrv.Close)
	session := connectMCPClient(t, ctx, fx.mcpBinary, fx.operatorTok, httpSrv.URL)

	r, err := fx.runRepo.CreateRun(ctx, runpkg.CreateRunParams{
		Repo: "kuhlman-labs/fishhawk", WorkflowID: "feature_change", WorkflowSHA: "deadbeef",
		TriggerSource: runpkg.TriggerCLI, WorkflowSpec: stageDeadlineWorkflowSpec,
	})
	if err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	planStage, err := fx.runRepo.CreateStage(ctx, runpkg.CreateStageParams{
		RunID: r.ID, Sequence: 1, Type: runpkg.StageTypePlan,
		ExecutorKind: runpkg.ExecutorAgent, ExecutorRef: "fishhawk/runner@v1", RequiresApproval: true,
	})
	if err != nil {
		t.Fatalf("CreateStage(plan): %v", err)
	}
	finishPlan(t, ctx, fx.runRepo, planStage.ID)
	implStage, err := fx.runRepo.CreateStage(ctx, runpkg.CreateStageParams{
		RunID: r.ID, Sequence: 2, Type: runpkg.StageTypeImplement,
		ExecutorKind: runpkg.ExecutorAgent, ExecutorRef: "fishhawk/runner@v1",
	})
	if err != nil {
		t.Fatalf("CreateStage(implement): %v", err)
	}
	for _, to := range []runpkg.StageState{runpkg.StageStateDispatched, runpkg.StageStateRunning} {
		if _, err := fx.runRepo.TransitionStage(ctx, implStage.ID, to, nil); err != nil {
			t.Fatalf("TransitionStage(implement → %s): %v", to, err)
		}
	}
	// 79 minutes into a 60-minute agent budget by the attempt clock. Backdated
	// with the DATABASE clock so the later DB-stamped reported_at is after it
	// (the current-attempt guard compares the two in one clock domain).
	if _, err := fx.pool.Exec(ctx,
		`UPDATE stages SET started_at = now() - interval '79 minutes', dispatched_at = now() - interval '79 minutes' WHERE id = $1`,
		implStage.ID); err != nil {
		t.Fatalf("backdate implement started_at/dispatched_at: %v", err)
	}
	const wantBudget = 3600

	golden, err := os.ReadFile(filepath.Join(pkgSrcDir, "..", "..", "..", "..", "testdata", "wire", "stage_progress_phase.json"))
	if err != nil {
		t.Fatalf("read shared golden: %v", err)
	}
	postStageProgress(t, ctx, httpSrv.URL, fx.operatorTok, r.ID, implStage.ID, golden)

	gate := implementDeadlineStatus(t, ctx, session, r.ID)
	if gate == nil {
		t.Fatal("implement_stage_wait_status is nil")
	}
	if gate.AttemptElapsedSeconds == nil || *gate.AttemptElapsedSeconds < 79*60 {
		t.Fatalf("attempt_elapsed_seconds = %v, want >= %d (the fixture must put the attempt clock past the agent budget)",
			fmtIntPtr(gate.AttemptElapsedSeconds), 79*60)
	}
	if gate.AgentTimeoutSeconds != wantBudget {
		t.Errorf("agent_timeout_seconds = %d, want %d", gate.AgentTimeoutSeconds, wantBudget)
	}
	if gate.Phase != "gate" {
		t.Errorf("phase = %q, want gate", gate.Phase)
	}
	if gate.GateBudgetSeconds != 5400 {
		t.Errorf("gate_budget_seconds = %d, want 5400 (the golden's)", gate.GateBudgetSeconds)
	}
	if gate.GateSecondsRemaining == nil || gate.DeadlineSecondsRemaining == nil {
		t.Fatalf("gate_seconds_remaining/deadline_seconds_remaining = %v/%v, want both present",
			fmtIntPtr(gate.GateSecondsRemaining), fmtIntPtr(gate.DeadlineSecondsRemaining))
	}
	if *gate.DeadlineSecondsRemaining != *gate.GateSecondsRemaining || *gate.DeadlineSecondsRemaining <= 0 {
		t.Errorf("deadline_seconds_remaining = %d, gate_seconds_remaining = %d, want equal and > 0 (the attempt clock would say 0)",
			*gate.DeadlineSecondsRemaining, *gate.GateSecondsRemaining)
	}
	if gate.AgentSecondsRemaining != nil {
		t.Errorf("agent_seconds_remaining = %d in the gate phase, want absent", *gate.AgentSecondsRemaining)
	}

	// Agent phase: a fix re-invoke 600s in has 3600 - phase_elapsed left.
	postStageProgress(t, ctx, httpSrv.URL, fx.operatorTok, r.ID, implStage.ID,
		[]byte(`{"last_event":"agent_start","turns_this_attempt":0,"tokens_this_attempt":0,"phase":"agent","phase_elapsed_seconds":600}`))
	agent := implementDeadlineStatus(t, ctx, session, r.ID)
	if agent == nil {
		t.Fatal("implement_stage_wait_status is nil after the agent report")
	}
	if agent.Phase != "agent" {
		t.Errorf("phase = %q, want agent", agent.Phase)
	}
	if agent.PhaseElapsedSeconds == nil || agent.AgentSecondsRemaining == nil || agent.DeadlineSecondsRemaining == nil {
		t.Fatalf("phase_elapsed/agent_remaining/deadline = %v/%v/%v, want all present",
			fmtIntPtr(agent.PhaseElapsedSeconds), fmtIntPtr(agent.AgentSecondsRemaining), fmtIntPtr(agent.DeadlineSecondsRemaining))
	}
	// phase_elapsed is 600 plus the poll slack; the identity is exact because
	// both sides derive from the same since.
	if *agent.PhaseElapsedSeconds < 600 || *agent.PhaseElapsedSeconds > 600+60 {
		t.Errorf("phase_elapsed_seconds = %d, want ~600", *agent.PhaseElapsedSeconds)
	}
	if *agent.AgentSecondsRemaining != wantBudget-*agent.PhaseElapsedSeconds {
		t.Errorf("agent_seconds_remaining = %d, want %d - %d", *agent.AgentSecondsRemaining, wantBudget, *agent.PhaseElapsedSeconds)
	}
	if *agent.DeadlineSecondsRemaining != *agent.AgentSecondsRemaining {
		t.Errorf("deadline_seconds_remaining = %d, want agent_seconds_remaining %d", *agent.DeadlineSecondsRemaining, *agent.AgentSecondsRemaining)
	}
	if agent.GateBudgetSeconds != 0 || agent.GateSecondsRemaining != nil {
		t.Errorf("gate fields in the agent phase: budget=%d remaining=%v, want absent", agent.GateBudgetSeconds, fmtIntPtr(agent.GateSecondsRemaining))
	}
}

// postStageProgress POSTs body verbatim to the real progress ingest route and
// requires 204.
func postStageProgress(t *testing.T, ctx context.Context, baseURL, token string, runID, stageID uuid.UUID, body []byte) {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		baseURL+"/v0/runs/"+runID.String()+"/stages/"+stageID.String()+"/progress", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("build progress request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST progress: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("POST progress status = %d, want 204", resp.StatusCode)
	}
}

// implementDeadlineWaitStatus is the decoded implement_stage_wait_status,
// projecting the #2540 deadline fields and the #4023 phase fields alongside
// status.
type implementDeadlineWaitStatus struct {
	Stage                    string `json:"stage"`
	Status                   string `json:"status"`
	ElapsedSeconds           int    `json:"elapsed_seconds"`
	AttemptElapsedSeconds    *int   `json:"attempt_elapsed_seconds"`
	AgentTimeoutSeconds      int    `json:"agent_timeout_seconds"`
	DeadlineSecondsRemaining *int   `json:"deadline_seconds_remaining"`
	Phase                    string `json:"phase"`
	PhaseElapsedSeconds      *int   `json:"phase_elapsed_seconds"`
	AgentSecondsRemaining    *int   `json:"agent_seconds_remaining"`
	GateBudgetSeconds        int    `json:"gate_budget_seconds"`
	GateSecondsRemaining     *int   `json:"gate_seconds_remaining"`
}

// implementDeadlineStatus calls fishhawk_get_run_status through the MCP session
// and returns the decoded implement_stage_wait_status (nil when absent).
func implementDeadlineStatus(t *testing.T, ctx context.Context, session *mcp.ClientSession, runID uuid.UUID) *implementDeadlineWaitStatus {
	t.Helper()
	result, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "fishhawk_get_run_status",
		Arguments: map[string]any{"run_id": runID.String()},
	})
	if err != nil {
		t.Fatalf("CallTool fishhawk_get_run_status: %v", err)
	}
	if result.IsError {
		t.Fatalf("get_run_status returned error: %s", toolContentString(t, result))
	}
	var out struct {
		ImplementStageWaitStatus *implementDeadlineWaitStatus `json:"implement_stage_wait_status"`
	}
	decodeStructured(t, result, &out)
	return out.ImplementStageWaitStatus
}

// finishPlan walks a plan stage to succeeded: a later stage starts only then.
func finishPlan(t *testing.T, ctx context.Context, repo runpkg.Repository, id uuid.UUID) {
	t.Helper()
	for _, to := range []runpkg.StageState{runpkg.StageStateDispatched, runpkg.StageStateRunning, runpkg.StageStateSucceeded} {
		if _, err := repo.TransitionStage(ctx, id, to, nil); err != nil {
			t.Fatalf("plan stage → %s: %v", to, err)
		}
	}
}
