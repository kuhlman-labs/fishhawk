package mcpe2e_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/auditcomplete"
	"github.com/kuhlman-labs/fishhawk/backend/internal/planreview"
	runpkg "github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// TestE2E_AcceptancePreview_NamesAdvancedHead is the MCP consumer half of
// #4874: the REAL fishhawk-mcp binary renders the run_preview ritual step from
// the recent audit slice, and its expected_head_sha must name the head the
// server's acceptanceHeadAsOf would, not the un-advanced seed. Every row goes
// through the real server and Postgres chain, so the wire's `sequence` field
// is what orders the seed and the walk; a wire that dropped it would leave the
// walk at the seed and this test RED.
//
// Legs: a standalone run (pull_request_opened S + a clean rebase S -> M), a
// parent (integration_commit_recorded F + a clean rebase F -> P), a late
// integration leg (fixup_pushed H then integration_commit_recorded F2 names
// F2, then a newer fixup_pushed H2 names H2), an unclean rebase that keeps the
// seed, a window limited so only the rebase row is inside, where
// expected_head_sha is absent, a declared `target: {provisioner: none}` leg
// that names the declaration (#3796),
// a server-verified vouch S -> V (the payload shape #4856's handler writes)
// that names V, a legacy vouch with no advance keys that keeps S, and a
// legacy_env leg whose binary is spawned WITH FISHHAWK_ACCEPTANCE_PREVIEW_CMD.
//
// The binary's environment is deterministic: every head leg runs in a session
// whose env has the legacy pair SCRUBBED (connectPreviewMCPClient), so an
// ambient FISHHAWK_ACCEPTANCE_PREVIEW_CMD on a dev host cannot turn the
// unconfigured legs' expected_head_sha assertions vacuous.
func TestE2E_AcceptancePreview_NamesAdvancedHead(t *testing.T) {
	t.Parallel()
	fx := newFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	auditRepo := audit.NewPostgresRepository(fx.pool)
	session := connectPreviewMCPClient(t, ctx, fx.mcpBinary, fx.operatorTok, fx.url)

	const (
		seedS  = "5eed000000000000000000000000000000000001"
		mergeM = "3e7e000000000000000000000000000000000002"
		baseB  = "bba5e00000000000000000000000000000000003"
		fanF   = "fa11000000000000000000000000000000000004"
		parP   = "9a7e000000000000000000000000000000000005"
		fixH   = "f1c5000000000000000000000000000000000006"
		fanF2  = "fa12000000000000000000000000000000000007"
		fixH2  = "f1c6000000000000000000000000000000000008"
		vouchV = "7000000000000000000000000000000000000009"
	)

	t.Run("standalone: clean rebase S -> M names M", func(t *testing.T) {
		runID := seedPreviewRun(t, ctx, fx.runRepo, auditRepo)
		appendPreviewLedger(t, ctx, auditRepo, runID, "pull_request_opened", map[string]any{"head_sha": seedS})
		appendBranchRebased(t, ctx, auditRepo, runID, seedS, mergeM, mergeM, baseB)
		assertPreviewHead(t, ctx, session, runID, 0, mergeM)
	})

	t.Run("parent: integration F + clean rebase F -> P names P", func(t *testing.T) {
		runID := seedPreviewRun(t, ctx, fx.runRepo, auditRepo)
		appendPreviewLedger(t, ctx, auditRepo, runID, "integration_commit_recorded", map[string]any{"merge_sha": fanF})
		appendBranchRebased(t, ctx, auditRepo, runID, fanF, parP, parP, baseB)
		assertPreviewHead(t, ctx, session, runID, 0, parP)
	})

	t.Run("late integration: F2 beats older H, newer H2 beats F2", func(t *testing.T) {
		runID := seedPreviewRun(t, ctx, fx.runRepo, auditRepo)
		appendPreviewLedger(t, ctx, auditRepo, runID, "fixup_pushed", map[string]any{"head_sha": fixH})
		appendPreviewLedger(t, ctx, auditRepo, runID, "integration_commit_recorded", map[string]any{"merge_sha": fanF2})
		assertPreviewHead(t, ctx, session, runID, 0, fanF2)
		appendPreviewLedger(t, ctx, auditRepo, runID, "fixup_pushed", map[string]any{"head_sha": fixH2})
		assertPreviewHead(t, ctx, session, runID, 0, fixH2)
	})

	t.Run("unclean rebase keeps the seed", func(t *testing.T) {
		runID := seedPreviewRun(t, ctx, fx.runRepo, auditRepo)
		appendPreviewLedger(t, ctx, auditRepo, runID, "pull_request_opened", map[string]any{"head_sha": seedS})
		appendPreviewLedger(t, ctx, auditRepo, runID, "branch_rebased", map[string]any{
			"prior_head_sha": seedS, "merge_commit_sha": mergeM, "new_head_sha": mergeM,
			"already_up_to_date": false, "clean_verified": false, "base_tip_sha": baseB,
		})
		assertPreviewHead(t, ctx, session, runID, 0, seedS)
	})

	t.Run("verified vouch S -> V names V", func(t *testing.T) {
		runID := seedPreviewRun(t, ctx, fx.runRepo, auditRepo)
		appendPreviewLedger(t, ctx, auditRepo, runID, "pull_request_opened", map[string]any{"head_sha": seedS})
		appendPreviewLedger(t, ctx, auditRepo, runID, auditcomplete.CategoryOperatorCommitVouched, map[string]any{
			"run_id": runID.String(), "reason": "operator remediation commit",
			auditcomplete.VouchedSHAField:               vouchV,
			auditcomplete.VouchPriorHeadSHAField:        seedS,
			auditcomplete.VouchHeadAdvanceVerifiedField: true,
		})
		assertPreviewHead(t, ctx, session, runID, 0, vouchV)
	})

	t.Run("legacy vouch keeps the seed", func(t *testing.T) {
		runID := seedPreviewRun(t, ctx, fx.runRepo, auditRepo)
		appendPreviewLedger(t, ctx, auditRepo, runID, "pull_request_opened", map[string]any{"head_sha": seedS})
		appendPreviewLedger(t, ctx, auditRepo, runID, auditcomplete.CategoryOperatorCommitVouched, map[string]any{
			"run_id": runID.String(), "reason": "operator remediation commit",
			auditcomplete.VouchedSHAField: vouchV,
		})
		assertPreviewHead(t, ctx, session, runID, 0, seedS)
	})

	t.Run("declared none: names the declaration and the advanced head", func(t *testing.T) {
		runID := seedPreviewRunWithSpec(t, ctx, fx.runRepo, auditRepo, []byte(previewDeclaredNoneSpecYAML))
		appendPreviewLedger(t, ctx, auditRepo, runID, "pull_request_opened", map[string]any{"head_sha": seedS})
		appendBranchRebased(t, ctx, auditRepo, runID, seedS, mergeM, mergeM, baseB)
		assertPreviewDeclared(t, ctx, session, runID, mergeM)
	})

	t.Run("seed outside the window: SHA absent", func(t *testing.T) {
		runID := seedPreviewRun(t, ctx, fx.runRepo, auditRepo)
		appendPreviewLedger(t, ctx, auditRepo, runID, "pull_request_opened", map[string]any{"head_sha": seedS})
		appendBranchRebased(t, ctx, auditRepo, runID, seedS, mergeM, mergeM, baseB)
		assertPreviewHead(t, ctx, session, runID, 1, "")
	})

	// legacy_env: a SECOND binary spawned with the legacy variable set
	// explicitly on cmd.Env (t.Setenv is illegal beside t.Parallel). The
	// spawned runner provisions, so the acceptance dispatch is still offered
	// and NO run_preview is folded ahead of it; the variable's value never
	// reaches any rendered action.
	t.Run("legacy_env: dispatch offered, no run_preview, no command text", func(t *testing.T) {
		legacy := connectPreviewMCPClient(t, ctx, fx.mcpBinary, fx.operatorTok, fx.url,
			previewLegacyCmdEnv+"="+previewLegacySentinel)
		runID := seedPreviewRun(t, ctx, fx.runRepo, auditRepo)
		appendPreviewLedger(t, ctx, auditRepo, runID, "pull_request_opened", map[string]any{"head_sha": seedS})
		appendBranchRebased(t, ctx, auditRepo, runID, seedS, mergeM, mergeM, baseB)
		assertPreviewLegacyEnv(t, ctx, legacy, runID)
	})
}

// previewLegacyCmdEnv / previewLegacyTeardownEnv are the legacy runner-host
// pair. previewLegacySentinel is the legacy leg's command value: it must never
// appear in any rendered action.
const (
	previewLegacyCmdEnv      = "FISHHAWK_ACCEPTANCE_PREVIEW_CMD"
	previewLegacyTeardownEnv = "FISHHAWK_ACCEPTANCE_PREVIEW_TEARDOWN_CMD"
	previewLegacySentinel    = "SENTINEL-legacy-preview-up"
)

// connectPreviewMCPClient is connectMCPClient with a DETERMINISTIC legacy
// environment: os.Environ() with the legacy pair scrubbed, then extraEnv
// appended. Every head leg uses it with no extras, so the binary resolves an
// undeclared stage as unconfigured whatever the test host's shell carries; the
// legacy_env leg passes the variable explicitly.
func connectPreviewMCPClient(t *testing.T, ctx context.Context, binary, token, backendURL string, extraEnv ...string) *mcp.ClientSession {
	t.Helper()
	env := make([]string, 0, len(os.Environ())+2+len(extraEnv))
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, previewLegacyCmdEnv+"=") || strings.HasPrefix(kv, previewLegacyTeardownEnv+"=") {
			continue
		}
		env = append(env, kv)
	}
	env = append(env, "FISHHAWK_API_TOKEN="+token, "FISHHAWK_BACKEND_URL="+backendURL)
	env = append(env, extraEnv...)
	cmd := exec.Command(binary)
	cmd.Env = env
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	client := mcp.NewClient(&mcp.Implementation{Name: "fishhawk-e2e-test", Version: "v0.0.1"}, nil)
	session, err := client.Connect(ctx, &mcp.CommandTransport{Command: cmd}, nil)
	if err != nil {
		t.Fatalf("connect MCP client: %v\nstderr: %s", err, stderr.String())
	}
	t.Cleanup(func() {
		_ = session.Close()
		if t.Failed() && stderr.Len() > 0 {
			t.Logf("fishhawk-mcp stderr:\n%s", stderr.String())
		}
	})
	return session
}

// seedPreviewRun creates a LOCAL run whose next_actions offers the acceptance
// dispatch: plan and implement succeeded, acceptance pending, review parked
// behind it, with one implement review verdict on the chain. Every ledger row
// a leg appends lands after these, so it is inside the default window.
func seedPreviewRun(t *testing.T, ctx context.Context, repo runpkg.Repository, auditRepo audit.Repository) uuid.UUID {
	t.Helper()
	return seedPreviewRunWithSpec(t, ctx, repo, auditRepo, nil)
}

// seedPreviewRunWithSpec is seedPreviewRun pinning workflowSpec on the run, so
// the stage read derives acceptance_provisioner from it (#3796).
func seedPreviewRunWithSpec(t *testing.T, ctx context.Context, repo runpkg.Repository, auditRepo audit.Repository, workflowSpec []byte) uuid.UUID {
	t.Helper()
	run, err := repo.CreateRun(ctx, runpkg.CreateRunParams{
		Repo: "kuhlman-labs/fishhawk", WorkflowID: "feature_change", WorkflowSHA: "deadbeef",
		TriggerSource: runpkg.TriggerCLI, RunnerKind: runpkg.RunnerKindLocal,
		WorkflowSpec: workflowSpec,
	})
	if err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	if _, err := repo.TransitionRun(ctx, run.ID, runpkg.StateRunning); err != nil {
		t.Fatalf("TransitionRun → running: %v", err)
	}
	mk := func(seq int, typ runpkg.StageType, approval bool) *runpkg.Stage {
		t.Helper()
		st, err := repo.CreateStage(ctx, runpkg.CreateStageParams{
			RunID: run.ID, Sequence: seq, Type: typ,
			ExecutorKind: runpkg.ExecutorAgent, ExecutorRef: "fishhawk/runner@v1",
			RequiresApproval: approval,
		})
		if err != nil {
			t.Fatalf("CreateStage(%s): %v", typ, err)
		}
		return st
	}
	plan := mk(0, runpkg.StageTypePlan, false)
	driveStageToSucceeded(t, ctx, repo, plan.ID)
	impl := mk(1, runpkg.StageTypeImplement, false)
	driveStageToSucceeded(t, ctx, repo, impl.ID)
	mk(2, runpkg.StageTypeAcceptance, false)
	mk(3, runpkg.StageTypeReview, true)
	seedImplementReview(t, ctx, auditRepo, run.ID, impl.ID,
		planreview.Concern{Severity: planreview.SeverityMedium, Category: "scope", Note: "guard the nil stage"})
	return run.ID
}

// appendPreviewLedger appends one chained system row on the run.
func appendPreviewLedger(t *testing.T, ctx context.Context, repo audit.Repository, runID uuid.UUID, category string, payload map[string]any) {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal %s: %v", category, err)
	}
	kind := audit.ActorSystem
	if _, err := repo.AppendChained(ctx, audit.ChainAppendParams{
		RunID: runID, Timestamp: time.Now().UTC(), Category: category, ActorKind: &kind, Payload: raw,
	}); err != nil {
		t.Fatalf("AppendChained %s: %v", category, err)
	}
}

// previewDeclaredNoneSpecYAML is a feature_change workflow whose acceptance
// stage declares `target: {provisioner: none}` (#3796): the declared leg's
// provisioning resolves to source none whatever the MCP binary's environment
// carries, so run_preview is folded and names the declaration.
const previewDeclaredNoneSpecYAML = `version: "2"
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
        inputs:
          - artifact: plan
            from_stage: plan
        produces:
          - artifact: pull_request
      - id: acceptance
        type: acceptance
        target:
          provisioner: none
        executor:
          agent: claude-code
        inputs:
          - artifact: plan
            from_stage: plan
          - artifact: pull_request
            from_stage: implement
        produces:
          - artifact: acceptance
      - id: review
        type: review
        executor:
          human: true
        inputs:
          - artifact: pull_request
            from_stage: implement
        gates:
          - type: approval
            approvals:
              count: 1
`

// assertPreviewHead reads fishhawk_get_run_status through the real binary
// (auditLimit 0 keeps the default window) for an UNDECLARED acceptance stage.
// The session's binary has the legacy variable scrubbed
// (connectPreviewMCPClient), so the stage resolves unconfigured: the
// run_preview step sits immediately before the acceptance dispatch with
// provisioner_source unconfigured, no provisioner and expected_head_sha ==
// want (absent for want ""). It never carries a command param (#3796).
func assertPreviewHead(t *testing.T, ctx context.Context, session *mcp.ClientSession, runID uuid.UUID, auditLimit int, want string) {
	t.Helper()
	params := previewParams(t, ctx, session, runID, auditLimit)
	if got := params["provisioner_source"]; got != "unconfigured" {
		t.Errorf("run_preview provisioner_source = %q, want unconfigured (params %v)", got, params)
	}
	if got, ok := params["provisioner"]; ok {
		t.Errorf("run_preview provisioner = %q on an undeclared stage, want it absent", got)
	}
	assertPreviewSHA(t, params, want)
}

// assertPreviewLegacyEnv is the legacy_env leg: next_actions is present, still
// suggests the acceptance dispatch, folds NO run_preview (the spawned runner
// provisions), and no action's params or reason carry the legacy value.
func assertPreviewLegacyEnv(t *testing.T, ctx context.Context, session *mcp.ClientSession, runID uuid.UUID) {
	t.Helper()
	na := previewNextActions(t, ctx, session, runID, 0)
	if na == nil {
		t.Fatal("next_actions absent under legacy_env")
	}
	dispatch := false
	for _, a := range na.Actions {
		if a.Action == "run_preview" {
			t.Errorf("run_preview folded under legacy_env: %+v", a)
		}
		if (a.Action == "fishhawk_dispatch_stage" || a.Action == "fishhawk_run_stage") && a.Params["stage"] == "acceptance" {
			dispatch = true
		}
		if strings.Contains(a.Reason, previewLegacySentinel) {
			t.Errorf("action %s reason carries the legacy command value: %q", a.Action, a.Reason)
		}
		for k, v := range a.Params {
			if strings.Contains(v, previewLegacySentinel) {
				t.Errorf("action %s param %s carries the legacy command value: %q", a.Action, k, v)
			}
		}
	}
	if !dispatch {
		t.Errorf("no acceptance dispatch suggested under legacy_env (actions %+v)", na.Actions)
	}
}

// assertPreviewDeclared is the declared leg: the acceptance stage declares
// `none`, so run_preview names provisioner_source none and provisioner none.
func assertPreviewDeclared(t *testing.T, ctx context.Context, session *mcp.ClientSession, runID uuid.UUID, want string) {
	t.Helper()
	params := previewParams(t, ctx, session, runID, 0)
	if params["provisioner_source"] != "none" || params["provisioner"] != "none" {
		t.Errorf("run_preview provisioner_source/provisioner = %q/%q, want none/none (params %v)",
			params["provisioner_source"], params["provisioner"], params)
	}
	assertPreviewSHA(t, params, want)
}

func assertPreviewSHA(t *testing.T, params map[string]string, want string) {
	t.Helper()
	if cmd, ok := params["command"]; ok {
		t.Errorf("run_preview carries a command param %q; the MCP surface never renders command text", cmd)
	}
	if want == "" {
		if got, ok := params["expected_head_sha"]; ok {
			t.Errorf("expected_head_sha = %q, want it absent", got)
		}
		return
	}
	if got := params["expected_head_sha"]; got != want {
		t.Errorf("run_preview expected_head_sha = %q, want %q", got, want)
	}
}

func previewNextActions(t *testing.T, ctx context.Context, session *mcp.ClientSession, runID uuid.UUID, auditLimit int) *nextActionsView {
	t.Helper()
	args := map[string]any{"run_id": runID.String()}
	if auditLimit > 0 {
		args["audit_limit"] = auditLimit
	}
	result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "fishhawk_get_run_status", Arguments: args})
	if err != nil {
		t.Fatalf("CallTool fishhawk_get_run_status: %v", err)
	}
	if result.IsError {
		t.Fatalf("get_run_status tool returned error: %s", toolContentString(t, result))
	}
	var out struct {
		NextActions *nextActionsView `json:"next_actions"`
	}
	decodeStructured(t, result, &out)
	return out.NextActions
}

// previewParams returns the run_preview params, asserting the step sits
// immediately before the acceptance dispatch.
func previewParams(t *testing.T, ctx context.Context, session *mcp.ClientSession, runID uuid.UUID, auditLimit int) map[string]string {
	t.Helper()
	na := previewNextActions(t, ctx, session, runID, auditLimit)
	if na == nil {
		t.Fatal("next_actions absent")
	}
	idx := -1
	for i, a := range na.Actions {
		if a.Action == "run_preview" {
			idx = i
			break
		}
	}
	if idx < 0 || idx+1 >= len(na.Actions) {
		t.Fatalf("no run_preview ahead of an action (actions %+v)", na.Actions)
	}
	if next := na.Actions[idx+1]; next.Params["stage"] != "acceptance" {
		t.Fatalf("run_preview precedes %s %v, want the acceptance dispatch", next.Action, next.Params)
	}
	return na.Actions[idx].Params
}
