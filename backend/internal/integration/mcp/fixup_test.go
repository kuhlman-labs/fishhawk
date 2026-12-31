package mcpe2e_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/approval"
	"github.com/kuhlman-labs/fishhawk/backend/internal/artifact"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/bundle"
	"github.com/kuhlman-labs/fishhawk/backend/internal/concern"
	"github.com/kuhlman-labs/fishhawk/backend/internal/devfixtures"
	"github.com/kuhlman-labs/fishhawk/backend/internal/githubclient"
	"github.com/kuhlman-labs/fishhawk/backend/internal/mcpserver"
	"github.com/kuhlman-labs/fishhawk/backend/internal/orchestrator"
	"github.com/kuhlman-labs/fishhawk/backend/internal/planreview"
	runpkg "github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/server"
	"github.com/kuhlman-labs/fishhawk/backend/internal/signing"
	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
	"github.com/kuhlman-labs/fishhawk/backend/internal/tracestore"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// TestE2E_Fixup_ConcernRoutedBackAndBounded is the cross-component
// integration test for the implement-review fix-up stage (E22.X /
// #762). It drives the seam the per-layer unit tests can't cover on
// their own (cf. #618): a concern recorded on the implement-review
// audit entry → an operator triggering a fix-up through the REAL
// fishhawk-mcp binary → the run state machine re-opening the stage →
// the prompt renderer delivering the selected concern as a binding
// instruction → the bounded second pass being refused.
//
// What this harness CAN exercise end-to-end (real MCP binary → real
// backend HTTP → real Postgres):
//
//   - the MCP fix-up tool reaches the backend, the subject (operator
//     fhk_* token) authorizes, run.FixupStage re-opens the implement
//     stage awaiting_approval → pending, and the stage_fixup_triggered
//     audit entry lands in Postgres carrying the operator-selected
//     concern;
//   - the deterministic prompt renderer reads that audit entry back and
//     emits the "### Fix-up concerns" binding section (the #558 framing)
//     — the audit → prompt seam that sub-plan B wired;
//   - the bound: a second fix-up once the (default-1) budget is spent is
//     refused with fixup_budget_exhausted.
//
// The two legs this harness deliberately does NOT drive — the runner
// committing onto the SAME PR branch (sub-plan C, covered by
// runner/cmd/fishhawk-runner unit tests) and the implement review
// auto-re-running on the fix-up's trace upload (keyed to the trace
// upload, covered in backend/internal/server) — require a spawned
// runner + a real workflow dispatch that this fixture has no agent for.
func TestE2E_Fixup_ConcernRoutedBackAndBounded(t *testing.T) {
	t.Parallel()
	fx := newFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	// newFixture's server has no GitHub wired, but the prompt-render
	// handler short-circuits to 503 without it (issueGetter() == nil).
	// Stand up a second backend over the SAME pool with GitHub wired so
	// we can assert the rendered prompt. The run has no issue ref, so the
	// client never makes a GitHub call; New(nil) is enough to clear the
	// nil guard. The operator fhk_* token authenticates against the same
	// apitoken rows (same pool), so it works against this server too.
	auditRepo := audit.NewPostgresRepository(fx.pool)
	signingRepo := signing.NewPostgresRepository(fx.pool)
	// Configure the per-adapter allow-list (#1164) so the operator's
	// implement_model fix-up override is validated, not merely fail-open
	// accepted. The fixture run carries no WorkflowSpec, so the implement
	// adapter resolves to "claudecode" (the default spawn's adapter).
	const fixupModelOverride = "claude-haiku-4-5-20251001"
	srv := server.New(server.Config{
		Addr:                   "127.0.0.1:0",
		RunRepo:                fx.runRepo,
		AuditRepo:              auditRepo,
		SigningRepo:            signingRepo,
		APITokenRepo:           fx.apitokenRepo,
		GitHub:                 githubclient.New(nil),
		ImplementAllowedModels: server.AllowedModels{"claudecode": {fixupModelOverride: true}},
	})
	httpSrv := httptest.NewServer(srv.Handler())
	t.Cleanup(httpSrv.Close)

	// 1. Seed an implement stage parked at the review gate. CreateStage
	// lands it in pending; walk it pending → dispatched → running →
	// awaiting_approval so it is a valid fix-up candidate.
	stage, err := fx.runRepo.CreateStage(ctx, runpkg.CreateStageParams{
		RunID:            fx.runID,
		Sequence:         1,
		Type:             runpkg.StageTypeImplement,
		ExecutorKind:     runpkg.ExecutorAgent,
		ExecutorRef:      "fishhawk/runner@v1",
		RequiresApproval: true,
	})
	if err != nil {
		t.Fatalf("CreateStage: %v", err)
	}
	parkAtGate(t, ctx, fx.runRepo, stage.ID)

	// 2. Record the implement-review verdict the fix-up routes back:
	// approve_with_concerns with two concerns. The operator will select
	// the first (a scope concern naming a file).
	scopeConcern := planreview.Concern{
		Severity: planreview.SeverityMedium,
		Category: "scope",
		Note:     "guard backend/internal/run/fixup.go against a nil stage before transition",
	}
	styleConcern := planreview.Concern{
		Severity: planreview.SeverityLow,
		Category: "style",
		Note:     "rename the loop variable for clarity",
	}
	seedImplementReview(t, ctx, auditRepo, fx.runID, stage.ID, scopeConcern, styleConcern)

	// 3. Trigger the fix-up through the real fishhawk-mcp binary,
	// pointed at the GitHub-wired backend. Operator fhk_* token carries
	// write:stages, so the fix-up handler authorizes it.
	session := connectMCPClient(t, ctx, fx.mcpBinary, fx.operatorTok, httpSrv.URL)

	result, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "fishhawk_fixup_stage",
		Arguments: map[string]any{
			"stage_id":        stage.ID.String(),
			"concerns":        []int{0},
			"reason":          "address the scope concern on the existing branch",
			"implement_model": fixupModelOverride,
		},
	})
	if err != nil {
		t.Fatalf("CallTool fishhawk_fixup_stage: %v", err)
	}
	if result.IsError {
		t.Fatalf("fix-up tool returned error: %s", toolContentString(t, result))
	}

	// The re-opened stage comes back as pending (no orchestrator wired in
	// this fixture, so it stays in pending after the re-open rather than
	// advancing to dispatched).
	var fixupOut struct {
		Stage struct {
			ID    string `json:"id"`
			State string `json:"state"`
			Type  string `json:"type"`
		} `json:"stage"`
	}
	decodeStructured(t, result, &fixupOut)
	if fixupOut.Stage.ID != stage.ID.String() {
		t.Errorf("fix-up stage id = %q, want %s", fixupOut.Stage.ID, stage.ID)
	}
	if fixupOut.Stage.State != string(runpkg.StageStatePending) {
		t.Errorf("fix-up stage state = %q, want pending", fixupOut.Stage.State)
	}

	// 4. The stage_fixup_triggered audit entry landed in Postgres
	// carrying the selected concern — the durable record the bound is
	// counted against and the prompt renderer reads back.
	entries, err := auditRepo.ListForRunByCategory(ctx, fx.runID, server.CategoryStageFixupTriggered)
	if err != nil {
		t.Fatalf("ListForRunByCategory: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("stage_fixup_triggered entries = %d, want 1", len(entries))
	}
	var triggered struct {
		PassOrdinal      int                  `json:"pass_ordinal"`
		RemainingBudget  int                  `json:"remaining_budget"`
		Concerns         []planreview.Concern `json:"concerns"`
		FixupModel       string               `json:"fixup_model"`
		FixupModelSource string               `json:"fixup_model_source"`
	}
	if err := json.Unmarshal(entries[0].Payload, &triggered); err != nil {
		t.Fatalf("unmarshal stage_fixup_triggered payload: %v", err)
	}
	if triggered.PassOrdinal != 1 {
		t.Errorf("pass_ordinal = %d, want 1", triggered.PassOrdinal)
	}
	if triggered.RemainingBudget != 0 {
		t.Errorf("remaining_budget = %d, want 0 (default bound is 1)", triggered.RemainingBudget)
	}
	if len(triggered.Concerns) != 1 || triggered.Concerns[0].Category != "scope" {
		t.Fatalf("persisted concerns = %+v, want the single scope concern", triggered.Concerns)
	}
	// #1164: the operator's allow-listed implement_model override is pinned on
	// the stage_fixup_triggered entry at trigger time (the persist leg of the
	// seam).
	if triggered.FixupModel != fixupModelOverride {
		t.Errorf("fixup_model = %q, want the operator override %q", triggered.FixupModel, fixupModelOverride)
	}
	if triggered.FixupModelSource != "operator" {
		t.Errorf("fixup_model_source = %q, want operator", triggered.FixupModelSource)
	}

	// 5. The deterministic prompt now renders the selected concern as a
	// binding instruction. The stage is in pending (runnable) after the
	// re-open, so prompt-render serves it. Assert the binding section and
	// the concern note are both present (the #558 MANDATORY framing).
	rendered := getPromptRender(t, ctx, httpSrv.URL, stage.ID)
	if !strings.Contains(rendered, "### Fix-up concerns") {
		t.Errorf("rendered prompt missing the Fix-up concerns section:\n%s", rendered)
	}
	if !strings.Contains(rendered, "MANDATORY") {
		t.Errorf("rendered Fix-up concerns section missing the binding MANDATORY framing:\n%s", rendered)
	}
	if !strings.Contains(rendered, scopeConcern.Note) {
		t.Errorf("rendered prompt missing the selected concern note %q", scopeConcern.Note)
	}
	if strings.Contains(rendered, styleConcern.Note) {
		t.Errorf("rendered prompt leaked the UNSELECTED concern note %q", styleConcern.Note)
	}

	// 5b. #1164: the fix-up prompt response carries the pinned model on the
	// implement_model wire field — the read-back leg of the seam (the runner
	// threads this to --model). Read back via the prompt-render JSON so the
	// model survives audit-persist → prompt-fetch.
	var promptResp struct {
		ImplementModel string `json:"implement_model"`
	}
	getPromptRenderJSON(t, ctx, httpSrv.URL, stage.ID, &promptResp)
	if promptResp.ImplementModel != fixupModelOverride {
		t.Errorf("prompt implement_model = %q, want the pinned override %q", promptResp.ImplementModel, fixupModelOverride)
	}

	// 5c. #1164: GET /v0/runs/{id} distills the run's fix-up model into the
	// fixup_model status field — the run-status leg of the seam.
	var runResp struct {
		FixupModel *struct {
			Model       string `json:"model"`
			Source      string `json:"source"`
			PassOrdinal int    `json:"pass_ordinal"`
		} `json:"fixup_model"`
	}
	getRunJSON(t, ctx, httpSrv.URL, fx.operatorTok, fx.runID, &runResp)
	if runResp.FixupModel == nil {
		t.Fatalf("run-status fixup_model absent; want the surfaced pin")
	}
	if runResp.FixupModel.Model != fixupModelOverride || runResp.FixupModel.Source != "operator" || runResp.FixupModel.PassOrdinal != 1 {
		t.Errorf("run-status fixup_model = %+v, want {model:%q source:operator pass_ordinal:1}", *runResp.FixupModel, fixupModelOverride)
	}

	// 6. The bound: a second fix-up is refused. Re-park the stage at the
	// gate first (modelling the re-review landing it on awaiting_approval
	// again), so the only thing blocking the second pass is the spent
	// budget — not the state machine.
	parkAtGate(t, ctx, fx.runRepo, stage.ID)

	second, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "fishhawk_fixup_stage",
		Arguments: map[string]any{
			"stage_id": stage.ID.String(),
			"concerns": []int{0},
		},
	})
	if err != nil {
		t.Fatalf("CallTool second fishhawk_fixup_stage: %v", err)
	}
	if !second.IsError {
		t.Fatalf("second fix-up unexpectedly succeeded; want fixup_budget_exhausted")
	}
	if body := toolContentString(t, second); !strings.Contains(body, "fixup_budget_exhausted") {
		t.Errorf("second fix-up error missing fixup_budget_exhausted code: %s", body)
	}

	// Still exactly one stage_fixup_triggered entry — the refused pass
	// wrote none.
	entries, err = auditRepo.ListForRunByCategory(ctx, fx.runID, server.CategoryStageFixupTriggered)
	if err != nil {
		t.Fatalf("ListForRunByCategory (post-refusal): %v", err)
	}
	if len(entries) != 1 {
		t.Errorf("stage_fixup_triggered entries after refused pass = %d, want 1", len(entries))
	}
}

// TestE2E_Fixup_OperatorConcernRoutedToPrompt is the cross-boundary
// integration test for the free-text operator_concern path (#1311). It drives
// the seam the per-layer unit tests can't cover alone (cf. #618): the operator
// triggers a fix-up through the REAL fishhawk-mcp binary with ONLY an
// operator_concern (NO concern_ids, NO indices) on a gate-open implement stage
// that has NO recorded implement-review concern (the CodeQL case) → the backend
// folds it into a synthetic [high/operator] concern and re-opens the stage →
// the deterministic prompt renderer reads the audit entry back and emits the
// operator's VERBATIM text under the "### Fix-up concerns" MANDATORY /
// win-on-conflict heading. This is the layer-crossing assertion (MCP tool →
// server handler → audit payload → prompt renderer) that proves the operator
// instruction reaches the agent as a binding instruction with no pre-existing
// review concern.
func TestE2E_Fixup_OperatorConcernRoutedToPrompt(t *testing.T) {
	t.Parallel()
	fx := newFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	// GitHub-wired sibling server over the same pool so prompt-render serves
	// (same shape as TestE2E_Fixup_ConcernRoutedBackAndBounded).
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

	// 1. Implement stage parked at the review gate — with NO recorded
	// implement-review concern (the zero-concern gate-open CodeQL case).
	stage, err := fx.runRepo.CreateStage(ctx, runpkg.CreateStageParams{
		RunID:            fx.runID,
		Sequence:         1,
		Type:             runpkg.StageTypeImplement,
		ExecutorKind:     runpkg.ExecutorAgent,
		ExecutorRef:      "fishhawk/runner@v1",
		RequiresApproval: true,
	})
	if err != nil {
		t.Fatalf("CreateStage: %v", err)
	}
	parkAtGate(t, ctx, fx.runRepo, stage.ID)

	// 2. Trigger the fix-up through the real fishhawk-mcp binary with ONLY a
	// free-text operator_concern. No seedImplementReview — there is nothing to
	// address by id/index; the operator instruction is the entire routed set.
	const operatorConcern = "CodeQL high alert: sanitize the user-supplied path before passing it to os.Open in backend/internal/server/upload.go"
	session := connectMCPClient(t, ctx, fx.mcpBinary, fx.operatorTok, httpSrv.URL)
	result, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "fishhawk_fixup_stage",
		Arguments: map[string]any{
			"stage_id":         stage.ID.String(),
			"operator_concern": operatorConcern,
			"reason":           "required CodeQL gate has no Fishhawk review concern",
		},
	})
	if err != nil {
		t.Fatalf("CallTool fishhawk_fixup_stage: %v", err)
	}
	if result.IsError {
		t.Fatalf("operator-concern fix-up tool returned error: %s", toolContentString(t, result))
	}

	var fixupOut struct {
		Stage struct {
			ID    string `json:"id"`
			State string `json:"state"`
		} `json:"stage"`
	}
	decodeStructured(t, result, &fixupOut)
	if fixupOut.Stage.State != string(runpkg.StageStatePending) {
		t.Errorf("fix-up stage state = %q, want pending", fixupOut.Stage.State)
	}

	// 3. The stage_fixup_triggered audit entry persisted the synthetic
	// [high/operator] concern AND the raw operator_concern text.
	entries, err := auditRepo.ListForRunByCategory(ctx, fx.runID, server.CategoryStageFixupTriggered)
	if err != nil {
		t.Fatalf("ListForRunByCategory: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("stage_fixup_triggered entries = %d, want 1", len(entries))
	}
	var triggered struct {
		Concerns        []planreview.Concern `json:"concerns"`
		OperatorConcern string               `json:"operator_concern"`
	}
	if err := json.Unmarshal(entries[0].Payload, &triggered); err != nil {
		t.Fatalf("unmarshal stage_fixup_triggered payload: %v", err)
	}
	if triggered.OperatorConcern != operatorConcern {
		t.Errorf("persisted operator_concern = %q, want the verbatim text", triggered.OperatorConcern)
	}
	if len(triggered.Concerns) != 1 ||
		triggered.Concerns[0].Severity != planreview.SeverityHigh ||
		triggered.Concerns[0].Category != "operator" ||
		triggered.Concerns[0].Note != operatorConcern {
		t.Fatalf("persisted concerns = %+v, want one [high/operator] synthetic concern carrying the verbatim text", triggered.Concerns)
	}

	// 4. The done-means assertion: the deterministic prompt renders the
	// operator's verbatim text under the binding "### Fix-up concerns" MANDATORY
	// / win-on-conflict heading — the layer-crossing proof the operator
	// instruction reaches the agent.
	rendered := getPromptRender(t, ctx, httpSrv.URL, stage.ID)
	if !strings.Contains(rendered, "### Fix-up concerns") {
		t.Errorf("rendered prompt missing the Fix-up concerns section:\n%s", rendered)
	}
	if !strings.Contains(rendered, "MANDATORY") {
		t.Errorf("rendered Fix-up concerns section missing the binding MANDATORY framing:\n%s", rendered)
	}
	if !strings.Contains(rendered, "win on conflict") {
		t.Errorf("rendered Fix-up concerns section missing the win-on-conflict framing:\n%s", rendered)
	}
	if !strings.Contains(rendered, operatorConcern) {
		t.Errorf("rendered prompt missing the operator's verbatim instruction %q:\n%s", operatorConcern, rendered)
	}
}

// TestE2E_Fixup_PRBodyInstruction is the #2782 / E83.37 (#4022) cross-boundary
// integration test: the real fishhawk-mcp binary routes a fix-up whose
// operator_concern asks for a PR-body change against the real backend over real
// Postgres, once with the router-declared pr_body target and once with the SAME
// prose and a code target, and asserts the seam across every layer (cf. #618):
// (a) the tool result's warnings, (b) the persisted stage_fixup_triggered
// target key and the fixup_pr_body_unsatisfiable advisory entry, and (c) the
// served fix-up prompt, which re-derives the obligation from that persisted
// entry. Only the declared target raises the warning, the advisory and the
// prompt's cannot-write marker; the code-targeted prose is an ordinary
// reporting obligation. The review-time join over the persisted entry is pinned
// in the server package by TestFixupStage_DeclaredPRBodyTarget_RecordedAndReDerived
// and on the real review path by
// TestImplementReview_PRBodyObligation_UnsatisfiableEvenWhenMet /
// TestImplementReview_PRBodyProseCodeTarget_MetSuppressed.
func TestE2E_Fixup_PRBodyInstruction(t *testing.T) {
	t.Parallel()
	const prBodyInstruction = "Record the per-deletion counterfactual results in the PR body's ## Notes."
	const cannotWriteMarker = "this names the PULL-REQUEST BODY, which THIS pass cannot write; report it `declined`"
	for _, tc := range []struct {
		name       string
		target     string
		wantPRBody bool
	}{
		{"declared pr_body target", "pr_body", true},
		{"prose-only PR body with code target", "code", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fx := newFixture(t)
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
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

			stage, err := fx.runRepo.CreateStage(ctx, runpkg.CreateStageParams{
				RunID:            fx.runID,
				Sequence:         1,
				Type:             runpkg.StageTypeImplement,
				ExecutorKind:     runpkg.ExecutorAgent,
				ExecutorRef:      "fishhawk/runner@v1",
				RequiresApproval: true,
			})
			if err != nil {
				t.Fatalf("CreateStage: %v", err)
			}
			parkAtGate(t, ctx, fx.runRepo, stage.ID)

			session := connectMCPClient(t, ctx, fx.mcpBinary, fx.operatorTok, httpSrv.URL)
			result, err := session.CallTool(ctx, &mcp.CallToolParams{
				Name: "fishhawk_fixup_stage",
				Arguments: map[string]any{
					"stage_id":            stage.ID.String(),
					"operator_concern":    prBodyInstruction,
					"reason":              "route the reporting obligation",
					"instruction_targets": map[string]any{"operator_concern": tc.target},
				},
			})
			if err != nil {
				t.Fatalf("CallTool fishhawk_fixup_stage: %v", err)
			}
			if result.IsError {
				t.Fatalf("PR-body fix-up tool returned error: %s", toolContentString(t, result))
			}

			// (a) The tool result's routing-time warning.
			var fixupOut struct {
				Stage struct {
					State string `json:"state"`
				} `json:"stage"`
				Warnings []string `json:"warnings"`
			}
			decodeStructured(t, result, &fixupOut)
			if fixupOut.Stage.State != string(runpkg.StageStatePending) {
				t.Errorf("fix-up stage state = %q, want pending", fixupOut.Stage.State)
			}
			if !tc.wantPRBody {
				if len(fixupOut.Warnings) != 0 {
					t.Errorf("warnings = %+v, want none for a code-targeted instruction", fixupOut.Warnings)
				}
			} else {
				if len(fixupOut.Warnings) != 1 {
					t.Fatalf("warnings = %+v, want exactly 1 naming the PR-body limitation", fixupOut.Warnings)
				}
				// CROSS-BOUNDARY channel assertion (#2782): the warning names the
				// TRUE arrival channel — operator_concern — derived by the REAL
				// backend, not a value the test seeded.
				for _, w := range []string{"ob-1", "operator_concern", "PULL-REQUEST BODY", "instruction_targets: pr_body", "CANNOT update", "self-report sidecar"} {
					if !strings.Contains(fixupOut.Warnings[0], w) {
						t.Errorf("warning missing %q:\n%s", w, fixupOut.Warnings[0])
					}
				}
			}

			// (b) The persisted trigger entry carries the declared target (absent
			// for code), and the advisory entry exists only for pr_body.
			triggered, err := auditRepo.ListForRunByCategory(ctx, fx.runID, server.CategoryStageFixupTriggered)
			if err != nil || len(triggered) != 1 {
				t.Fatalf("stage_fixup_triggered entries = %d (err %v), want 1", len(triggered), err)
			}
			var trig map[string]any
			if err := json.Unmarshal(triggered[0].Payload, &trig); err != nil {
				t.Fatalf("unmarshal stage_fixup_triggered payload: %v", err)
			}
			if got, present := trig["operator_concern_target"]; tc.wantPRBody != present || (present && got != "pr_body") {
				t.Errorf("persisted operator_concern_target = %v (present %v), want pr_body only for the declared target", got, present)
			}
			entries, err := auditRepo.ListForRunByCategory(ctx, fx.runID, server.CategoryFixupPRBodyUnsatisfiable)
			if err != nil {
				t.Fatalf("ListForRunByCategory: %v", err)
			}
			if !tc.wantPRBody {
				if len(entries) != 0 {
					t.Errorf("fixup_pr_body_unsatisfiable entries = %d, want 0 for a code target", len(entries))
				}
			} else {
				if len(entries) != 1 {
					t.Fatalf("fixup_pr_body_unsatisfiable entries = %d, want 1", len(entries))
				}
				var payload struct {
					StageID         string `json:"stage_id"`
					ObligationCount int    `json:"obligation_count"`
					Obligations     []struct {
						ID          string `json:"id"`
						Source      string `json:"source"`
						TextExcerpt string `json:"text_excerpt"`
					} `json:"obligations"`
				}
				if err := json.Unmarshal(entries[0].Payload, &payload); err != nil {
					t.Fatalf("unmarshal fixup_pr_body_unsatisfiable payload: %v", err)
				}
				if payload.StageID != stage.ID.String() || payload.ObligationCount != 1 || len(payload.Obligations) != 1 {
					t.Fatalf("payload = %+v, want the stage id and one obligation", payload)
				}
				if payload.Obligations[0].ID != "ob-1" || payload.Obligations[0].Source != "operator_concern" || payload.Obligations[0].TextExcerpt != prBodyInstruction {
					t.Errorf("audit obligation = %+v, want ob-1/operator_concern with the PR-body excerpt", payload.Obligations[0])
				}
			}

			// (c) The served prompt re-derives from the persisted entry: both
			// kinds are reporting obligations (recording verb + report surface),
			// but only the declared pr_body target carries the cannot-write marker.
			rendered := getPromptRender(t, ctx, httpSrv.URL, stage.ID)
			if !strings.Contains(rendered, "### Reporting obligations routed with this fix-up") {
				t.Errorf("rendered prompt missing the reporting-obligations block:\n%s", rendered)
			}
			if got := strings.Contains(rendered, cannotWriteMarker); got != tc.wantPRBody {
				t.Errorf("rendered prompt carries the PR-body cannot-write marker = %v, want %v:\n%s", got, tc.wantPRBody, rendered)
			}
		})
	}
}

// TestE2E_Fixup_OperatorConcernMintedToDurableStore is the #2623 cross-boundary
// integration: the real fishhawk-mcp binary calls fishhawk_fixup_stage with ONLY
// an operator_concern against the real backend over a real Postgres concern store
// (concern.NewPostgresRepository), and asserts the durable addressed_pending row,
// its appearance on BOTH gate consumers (the run-status concerns block AND the
// gate view — binding condition 2), and the unchanged verbatim prompt render.
// Per-layer units each pass while that seam breaks (cf. #618). Distinct from
// TestE2E_Fixup_OperatorConcernRoutedToPrompt, which wires NO ConcernRepo and so
// pins the untracked-delivery degrade.
func TestE2E_Fixup_OperatorConcernMintedToDurableStore(t *testing.T) {
	t.Parallel()
	fx := newFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	auditRepo := audit.NewPostgresRepository(fx.pool)
	signingRepo := signing.NewPostgresRepository(fx.pool)
	concernRepo := concern.NewPostgresRepository(fx.pool)
	srv := server.New(server.Config{
		Addr:         "127.0.0.1:0",
		RunRepo:      fx.runRepo,
		AuditRepo:    auditRepo,
		SigningRepo:  signingRepo,
		ConcernRepo:  concernRepo,
		APITokenRepo: fx.apitokenRepo,
		GitHub:       githubclient.New(nil),
	})
	httpSrv := httptest.NewServer(srv.Handler())
	t.Cleanup(httpSrv.Close)

	// Implement stage parked at the review gate with NO recorded implement-review
	// concern (the zero-concern gate-open CodeQL case).
	stage, err := fx.runRepo.CreateStage(ctx, runpkg.CreateStageParams{
		RunID:            fx.runID,
		Sequence:         1,
		Type:             runpkg.StageTypeImplement,
		ExecutorKind:     runpkg.ExecutorAgent,
		ExecutorRef:      "fishhawk/runner@v1",
		RequiresApproval: true,
	})
	if err != nil {
		t.Fatalf("CreateStage: %v", err)
	}
	parkAtGate(t, ctx, fx.runRepo, stage.ID)

	const operatorConcern = "CodeQL high alert: sanitize the user-supplied path before passing it to os.Open in backend/internal/server/upload.go"
	const reason = "required CodeQL gate has no Fishhawk review concern"
	session := connectMCPClient(t, ctx, fx.mcpBinary, fx.operatorTok, httpSrv.URL)
	result, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "fishhawk_fixup_stage",
		Arguments: map[string]any{
			"stage_id":         stage.ID.String(),
			"operator_concern": operatorConcern,
			"reason":           reason,
		},
	})
	if err != nil {
		t.Fatalf("CallTool fishhawk_fixup_stage: %v", err)
	}
	if result.IsError {
		t.Fatalf("operator-concern fix-up tool returned error: %s", toolContentString(t, result))
	}

	// 1. The durable concern store holds exactly one addressed_pending row.
	rows, err := concernRepo.ListByRun(ctx, fx.runID)
	if err != nil {
		t.Fatalf("ListByRun: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("concern rows = %d, want 1 minted operator concern", len(rows))
	}
	row := rows[0]
	if row.StageKind != concern.StageKindImplement || row.Category != "operator" ||
		row.Severity != string(planreview.SeverityHigh) || row.Note != operatorConcern {
		t.Errorf("minted concern = %+v, want {implement, operator, high, verbatim note}", row)
	}
	if row.State != concern.StateAddressedPending {
		t.Errorf("minted concern State = %q, want addressed_pending", row.State)
	}
	if row.StateReason != reason {
		t.Errorf("minted concern StateReason = %q, want the fix-up reason", row.StateReason)
	}

	// 2. The run-status concerns block reports it OPEN.
	var runStatus struct {
		Concerns *struct {
			Open  int `json:"open"`
			Items []struct {
				ID       string `json:"id"`
				Category string `json:"category"`
				State    string `json:"state"`
			} `json:"items"`
		} `json:"concerns"`
	}
	getRunJSON(t, ctx, httpSrv.URL, fx.operatorTok, fx.runID, &runStatus)
	if runStatus.Concerns == nil || runStatus.Concerns.Open != 1 || len(runStatus.Concerns.Items) != 1 {
		t.Fatalf("run-status concerns block = %+v, want exactly 1 open", runStatus.Concerns)
	}
	if runStatus.Concerns.Items[0].ID != row.ID.String() || runStatus.Concerns.Items[0].Category != "operator" ||
		runStatus.Concerns.Items[0].State != string(concern.StateAddressedPending) {
		t.Errorf("run-status open concern = %+v, want the minted operator concern", runStatus.Concerns.Items[0])
	}

	// 3. The GATE VIEW reports it OPEN with its full note and a fix-up join
	// (binding condition 2 — the second gate consumer, not just the run block).
	gate := getGateViewJSON(t, ctx, httpSrv.URL, fx.operatorTok, fx.runID)
	if len(gate.Open) != 1 {
		t.Fatalf("gate-view open = %d, want 1", len(gate.Open))
	}
	gc := gate.Open[0]
	if gc.ID != row.ID.String() || gc.Note != operatorConcern || gc.State != string(concern.StateAddressedPending) {
		t.Errorf("gate-view open concern = %+v, want the minted operator concern with full note", gc)
	}
	if len(gc.Fixups) != 1 || gc.Fixups[0].Reason != reason {
		t.Errorf("gate-view open concern Fixups = %+v, want 1 join carrying the routing reason (via operator_concern_id/concern_ids)", gc.Fixups)
	}

	// 4. The prompt still renders the operator's verbatim instruction under the
	// binding Fix-up concerns heading — unchanged by the mint.
	rendered := getPromptRender(t, ctx, httpSrv.URL, stage.ID)
	for _, want := range []string{"### Fix-up concerns", "MANDATORY", "win on conflict", operatorConcern} {
		if !strings.Contains(rendered, want) {
			t.Errorf("rendered prompt missing %q:\n%s", want, rendered)
		}
	}
}

// TestE2E_Fixup_WaivedConcernsSuppressHintAndAgreeWithGateView is the #3043
// cross-boundary seam the per-layer units cannot cover: concern store → run
// HTTP response → MCP review-action hint → next_actions classifier, with the
// gate view read at the same instant. It drives an implement review that lands
// approve_with_concerns with 2 concerns (BOTH in the audit AND the durable
// store), asserts review_action_hint.concerns == 2 from the AUTHORITATIVE store
// (source=store) and next_actions.state == implement_concerns_open; then WAIVES
// every concern through the REAL waive path (fishhawk_waive_concern) and asserts
// on a fresh snapshot that the hint is ABSENT, next_actions is NOT
// implement_concerns_open, the run.concerns block is present with open:0 /
// open_implement:0, AND fishhawk_get_gate_view returns open:[] — the two
// surfaces agreeing at one instant, the defect's done-means.
func TestE2E_Fixup_WaivedConcernsSuppressHintAndAgreeWithGateView(t *testing.T) {
	t.Parallel()
	fx := newFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	auditRepo := audit.NewPostgresRepository(fx.pool)
	signingRepo := signing.NewPostgresRepository(fx.pool)
	concernRepo := concern.NewPostgresRepository(fx.pool)
	srv := server.New(server.Config{
		Addr:         "127.0.0.1:0",
		RunRepo:      fx.runRepo,
		AuditRepo:    auditRepo,
		SigningRepo:  signingRepo,
		ConcernRepo:  concernRepo,
		APITokenRepo: fx.apitokenRepo,
		GitHub:       githubclient.New(nil),
	})
	httpSrv := httptest.NewServer(srv.Handler())
	t.Cleanup(httpSrv.Close)

	// Implement stage parked at the review gate.
	stage, err := fx.runRepo.CreateStage(ctx, runpkg.CreateStageParams{
		RunID:            fx.runID,
		Sequence:         1,
		Type:             runpkg.StageTypeImplement,
		ExecutorKind:     runpkg.ExecutorAgent,
		ExecutorRef:      "fishhawk/runner@v1",
		RequiresApproval: true,
	})
	if err != nil {
		t.Fatalf("CreateStage: %v", err)
	}
	parkAtGate(t, ctx, fx.runRepo, stage.ID)

	// The audit records the approve_with_concerns verdict (what the audit
	// fallback would count), AND the durable store holds the two OPEN
	// implement-stage concern rows (the authoritative set).
	seedImplementReview(t, ctx, auditRepo, fx.runID, stage.ID,
		planreview.Concern{Severity: planreview.SeverityMedium, Category: "scope", Note: "guard the nil stage"},
		planreview.Concern{Severity: planreview.SeverityLow, Category: "style", Note: "rename the var"})
	rows, err := concernRepo.InsertRaised(ctx, concern.InsertRaisedParams{
		RunID:                fx.runID,
		StageID:              stage.ID,
		StageKind:            concern.StageKindImplement,
		ReviewerModel:        "claude-opus-4-8",
		OriginReviewSequence: 1,
		Concerns: []concern.RaisedConcern{
			{Severity: "medium", Category: "scope", Note: "guard the nil stage"},
			{Severity: "low", Category: "style", Note: "rename the var"},
		},
	})
	if err != nil {
		t.Fatalf("InsertRaised: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("seeded concern rows = %d, want 2", len(rows))
	}

	session := connectMCPClient(t, ctx, fx.mcpBinary, fx.operatorTok, httpSrv.URL)

	// Before waiving: the hint reports 2 from the AUTHORITATIVE store.
	hint := getReviewActionHint(t, ctx, session, fx.runID)
	if hint == nil {
		t.Fatalf("review_action_hint absent; want a populated hint with 2 concerns")
	}
	if hint.Concerns != 2 {
		t.Errorf("review_action_hint.concerns = %d, want 2", hint.Concerns)
	}
	if hint.Source != "store" {
		t.Errorf("review_action_hint.source = %q, want store (a wired concern store is authoritative)", hint.Source)
	}
	na := getNextActions(t, ctx, session, fx.runID)
	if na == nil || na.State != "implement_concerns_open" {
		t.Fatalf("next_actions = %+v, want implement_concerns_open before waiving", na)
	}

	// Waive BOTH concerns through the REAL waive path.
	for _, row := range rows {
		res, werr := session.CallTool(ctx, &mcp.CallToolParams{
			Name: "fishhawk_waive_concern",
			Arguments: map[string]any{
				"concern_id":    row.ID.String(),
				"reason":        "accepted trade-off; not blocking the merge",
				"judgement":     "tradeoff",
				"tradeoff_cost": "the concern ships unaddressed",
			},
		})
		if werr != nil {
			t.Fatalf("CallTool fishhawk_waive_concern: %v", werr)
		}
		if res.IsError {
			t.Fatalf("waive tool returned error: %s", toolContentString(t, res))
		}
	}

	// After waiving: the hint is SUPPRESSED and next_actions is no longer
	// implement_concerns_open — the two surfaces agree the gate is clear.
	if hint := getReviewActionHint(t, ctx, session, fx.runID); hint != nil {
		t.Errorf("review_action_hint = %+v, want ABSENT after every concern is waived (the #3043 defect)", hint)
	}
	na = getNextActions(t, ctx, session, fx.runID)
	if na == nil || na.State == "implement_concerns_open" {
		t.Errorf("next_actions = %+v, want a state that is NOT implement_concerns_open after waiving", na)
	}

	// The run.concerns block is present with open:0 / open_implement:0.
	var runStatus struct {
		Concerns *struct {
			Open          int `json:"open"`
			OpenImplement int `json:"open_implement"`
		} `json:"concerns"`
	}
	getRunJSON(t, ctx, httpSrv.URL, fx.operatorTok, fx.runID, &runStatus)
	if runStatus.Concerns == nil {
		t.Fatalf("run.concerns absent after waiving; want present with open:0 (authoritative read)")
	}
	if runStatus.Concerns.Open != 0 || runStatus.Concerns.OpenImplement != 0 {
		t.Errorf("run.concerns open=%d open_implement=%d, want 0/0", runStatus.Concerns.Open, runStatus.Concerns.OpenImplement)
	}

	// The gate view agrees at the same instant: open:[].
	gate := getGateViewJSON(t, ctx, httpSrv.URL, fx.operatorTok, fx.runID)
	if len(gate.Open) != 0 {
		t.Errorf("gate-view open = %d, want 0 (agreeing with the run-status open set)", len(gate.Open))
	}
}

// gateViewView is the minimal decode of GET /v0/runs/{run_id}/gate-view the
// #2623 integration test reads.
type gateViewView struct {
	Open []struct {
		ID     string `json:"id"`
		Note   string `json:"note"`
		State  string `json:"state"`
		Fixups []struct {
			Reason  string `json:"reason"`
			Outcome string `json:"outcome"`
		} `json:"fixups"`
	} `json:"open"`
}

// getGateViewJSON GETs /v0/runs/{id}/gate-view with the operator bearer token
// (read:audit) and decodes the gate-view response.
func getGateViewJSON(t *testing.T, ctx context.Context, baseURL, token string, runID uuid.UUID) gateViewView {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		baseURL+"/v0/runs/"+runID.String()+"/gate-view", nil)
	if err != nil {
		t.Fatalf("build gate-view request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("gate-view request: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("gate-view status %d: %s", resp.StatusCode, raw)
	}
	var out gateViewView
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode gate-view response: %v", err)
	}
	return out
}

// TestE2E_Fixup_AllowCreateFoldsIntoEffectiveScope is the cross-boundary
// integration test for the fix-up allow-create allow-list (#823). It
// drives the seam the per-layer unit tests can't cover alone (cf. #618):
// the MCP tool input → HTTP request → stage_fixup_triggered audit payload
// persist → prompt renderer's effective scope.files. Under the #1314
// full-plan-scope-retention behavior it proves three directions at once:
//
//   - a path DECLARED via allow_create is folded into the implement prompt's
//     effective scope.files (#823) — the exact set the runner's #818
//     created-out-of-scope gate diffs created files against — so the runner
//     stages it and the gate no longer trips for it;
//   - the full approved plan scope is RETAINED (#1314): the plan-only file NOT
//     named by the routed concern is PRESENT, so the agent's in-plan edits ship
//     in the fix-up commit rather than being drift-excluded (the silent-no-op
//     class #1314 fixes);
//   - a path NOT declared (nor in plan scope) does NOT appear in the effective
//     scope.files, so the #818 silent-strip hole stays closed: an undeclared
//     created file is still category-B.
func TestE2E_Fixup_AllowCreateFoldsIntoEffectiveScope(t *testing.T) {
	t.Parallel()
	fx := newFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	// Second backend over the SAME pool with GitHub + ArtifactRepo wired so
	// the implement prompt can load the approved plan's scope.files. (The
	// fixture's own server has neither.)
	auditRepo := audit.NewPostgresRepository(fx.pool)
	signingRepo := signing.NewPostgresRepository(fx.pool)
	artifactRepo := artifact.NewPostgresRepository(fx.pool)
	srv := server.New(server.Config{
		Addr:         "127.0.0.1:0",
		RunRepo:      fx.runRepo,
		AuditRepo:    auditRepo,
		SigningRepo:  signingRepo,
		ArtifactRepo: artifactRepo,
		APITokenRepo: fx.apitokenRepo,
		GitHub:       githubclient.New(nil),
	})
	httpSrv := httptest.NewServer(srv.Handler())
	t.Cleanup(httpSrv.Close)

	// 1. Seed a plan stage carrying an approved standard_v1 plan whose
	// scope.files is non-empty (the empty-scope fold guard requires it).
	planStage, err := fx.runRepo.CreateStage(ctx, runpkg.CreateStageParams{
		RunID:        fx.runID,
		Sequence:     1,
		Type:         runpkg.StageTypePlan,
		ExecutorKind: runpkg.ExecutorAgent,
		ExecutorRef:  "fishhawk/runner@v1",
	})
	if err != nil {
		t.Fatalf("CreateStage plan: %v", err)
	}
	finishPlan(t, ctx, fx.runRepo, planStage.ID)
	planContent, err := json.Marshal(map[string]any{
		"plan_version": "standard_v1",
		"summary":      "scoped plan",
		"verification": map[string]any{"test_strategy": "ts", "rollback_plan": "rb"},
		"scope": map[string]any{
			"files": []map[string]any{
				{"path": "backend/internal/server/prompt.go", "operation": "modify"},
			},
		},
	})
	if err != nil {
		t.Fatalf("marshal plan: %v", err)
	}
	sv := "standard_v1"
	sum := sha256.Sum256(planContent)
	if _, err := artifactRepo.Create(ctx, artifact.CreateParams{
		StageID:       planStage.ID,
		Kind:          artifact.KindPlan,
		SchemaVersion: &sv,
		Content:       planContent,
		ContentHash:   hex.EncodeToString(sum[:]),
	}); err != nil {
		t.Fatalf("Create plan artifact: %v", err)
	}

	// 2. Seed the implement stage parked at the review gate.
	implStage, err := fx.runRepo.CreateStage(ctx, runpkg.CreateStageParams{
		RunID:            fx.runID,
		Sequence:         2,
		Type:             runpkg.StageTypeImplement,
		ExecutorKind:     runpkg.ExecutorAgent,
		ExecutorRef:      "fishhawk/runner@v1",
		RequiresApproval: true,
	})
	if err != nil {
		t.Fatalf("CreateStage implement: %v", err)
	}
	parkAtGate(t, ctx, fx.runRepo, implStage.ID)

	// 3. Record the implement-review concern the fix-up routes back: a
	// concern requiring a NET-NEW file.
	concern := planreview.Concern{
		Severity: planreview.SeverityMedium,
		Category: "scope",
		Note:     "extract the helper into a new file backend/internal/server/helper.go",
	}
	seedImplementReview(t, ctx, auditRepo, fx.runID, implStage.ID, concern)

	// 4. Trigger the fix-up through the real MCP binary, declaring the
	// net-new file via allow_create. An UNDECLARED sibling path is named
	// only here in the test — never passed to the tool.
	const declared = "backend/internal/server/helper.go"
	const undeclared = "backend/internal/server/undeclared.go"
	session := connectMCPClient(t, ctx, fx.mcpBinary, fx.operatorTok, httpSrv.URL)
	result, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "fishhawk_fixup_stage",
		Arguments: map[string]any{
			"stage_id":     implStage.ID.String(),
			"concerns":     []int{0},
			"reason":       "create the declared helper file",
			"allow_create": []string{declared},
		},
	})
	if err != nil {
		t.Fatalf("CallTool fishhawk_fixup_stage: %v", err)
	}
	if result.IsError {
		t.Fatalf("fix-up tool returned error: %s", toolContentString(t, result))
	}

	// 5. The stage_fixup_triggered audit entry persisted the declared path.
	entries, err := auditRepo.ListForRunByCategory(ctx, fx.runID, server.CategoryStageFixupTriggered)
	if err != nil {
		t.Fatalf("ListForRunByCategory: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("stage_fixup_triggered entries = %d, want 1", len(entries))
	}
	var triggered struct {
		AllowCreate []string `json:"allow_create"`
	}
	if err := json.Unmarshal(entries[0].Payload, &triggered); err != nil {
		t.Fatalf("unmarshal stage_fixup_triggered payload: %v", err)
	}
	if len(triggered.AllowCreate) != 1 || triggered.AllowCreate[0] != declared {
		t.Fatalf("persisted allow_create = %v, want [%s]", triggered.AllowCreate, declared)
	}

	// 6. The end-to-end assertion: under #1314 the implement prompt's effective
	// scope.files RETAINS the full approved plan scope and folds the declared
	// allow_create path on top — it CONTAINS the plan-only file (so the agent's
	// in-plan edits ship rather than drift-excluded), CONTAINS the declared
	// allow_create path, and does NOT contain the undeclared sibling.
	scopeFiles := getPromptRenderScopeFiles(t, ctx, httpSrv.URL, implStage.ID)
	inScope := map[string]bool{}
	for _, p := range scopeFiles {
		inScope[p] = true
	}
	if !inScope["backend/internal/server/prompt.go"] {
		t.Errorf("approved-plan file must be RETAINED in the effective scope.files (#1314 full-scope retention): %v", scopeFiles)
	}
	if !inScope[declared] {
		t.Errorf("declared allow_create path %q missing from effective scope.files: %v", declared, scopeFiles)
	}
	if inScope[undeclared] {
		t.Errorf("undeclared path %q leaked into effective scope.files — #818 silent-strip hole reopened: %v", undeclared, scopeFiles)
	}
}

// TestE2E_Fixup_PushOpenPRReopensImplementAndReparksReview drives the
// push_and_open_pr fix-up seam end-to-end (#780): with push_and_open_pr
// the implement stage SUCCEEDS (it opens the PR) and the human gate is a
// SEPARATE review stage at awaiting_approval. A fix-up must re-open the
// succeeded implement stage AND re-park the review stage, both persisted
// through real MCP binary → backend HTTP → Postgres. This is the leg the
// per-layer unit tests can't cover on their own (cf. #618).
func TestE2E_Fixup_PushOpenPRReopensImplementAndReparksReview(t *testing.T) {
	t.Parallel()
	fx := newFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	auditRepo := audit.NewPostgresRepository(fx.pool)

	// 1. Implement stage that SUCCEEDED — the push_and_open_pr shape: it
	// committed and opened the PR, so it is terminal, not at a gate.
	impl, err := fx.runRepo.CreateStage(ctx, runpkg.CreateStageParams{
		RunID:            fx.runID,
		Sequence:         1,
		Type:             runpkg.StageTypeImplement,
		ExecutorKind:     runpkg.ExecutorAgent,
		ExecutorRef:      "fishhawk/runner@v1",
		RequiresApproval: false,
	})
	if err != nil {
		t.Fatalf("CreateStage(implement): %v", err)
	}
	walkToSucceeded(t, ctx, fx.runRepo, impl.ID)

	// 2. Separate review stage holding the human gate at awaiting_approval.
	review, err := fx.runRepo.CreateStage(ctx, runpkg.CreateStageParams{
		RunID:            fx.runID,
		Sequence:         2,
		Type:             runpkg.StageTypeReview,
		ExecutorKind:     runpkg.ExecutorAgent,
		ExecutorRef:      "fishhawk/runner@v1",
		RequiresApproval: true,
	})
	if err != nil {
		t.Fatalf("CreateStage(review): %v", err)
	}
	parkAtGate(t, ctx, fx.runRepo, review.ID)

	// 3. Record the implement-review concern keyed to the implement stage.
	scopeConcern := planreview.Concern{
		Severity: planreview.SeverityMedium,
		Category: "scope",
		Note:     "guard the new fix-up edge against a missing review stage",
	}
	seedImplementReview(t, ctx, auditRepo, fx.runID, impl.ID, scopeConcern)

	// 4. Trigger the fix-up through the real fishhawk-mcp binary.
	session := connectMCPClient(t, ctx, fx.mcpBinary, fx.operatorTok, fx.url)
	result, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "fishhawk_fixup_stage",
		Arguments: map[string]any{
			"stage_id": impl.ID.String(),
			"concerns": []int{0},
			"reason":   "address the scope concern on the open PR",
		},
	})
	if err != nil {
		t.Fatalf("CallTool fishhawk_fixup_stage: %v", err)
	}
	if result.IsError {
		t.Fatalf("fix-up tool returned error: %s", toolContentString(t, result))
	}

	// The succeeded implement stage re-opened to pending.
	var fixupOut struct {
		Stage struct {
			ID    string `json:"id"`
			State string `json:"state"`
		} `json:"stage"`
	}
	decodeStructured(t, result, &fixupOut)
	if fixupOut.Stage.ID != impl.ID.String() {
		t.Errorf("fix-up stage id = %q, want %s", fixupOut.Stage.ID, impl.ID)
	}
	if fixupOut.Stage.State != string(runpkg.StageStatePending) {
		t.Errorf("fix-up stage state = %q, want pending", fixupOut.Stage.State)
	}

	// The review stage was re-parked awaiting_approval → pending.
	curReview, err := fx.runRepo.GetStage(ctx, review.ID)
	if err != nil {
		t.Fatalf("GetStage(review): %v", err)
	}
	if curReview.State != runpkg.StageStatePending {
		t.Errorf("review state = %q, want pending (re-parked)", curReview.State)
	}

	// The stage_fixup_triggered audit entry landed carrying the selected
	// concern AND the re-parked review stage id (#780 CONDITION 3).
	entries, err := auditRepo.ListForRunByCategory(ctx, fx.runID, server.CategoryStageFixupTriggered)
	if err != nil {
		t.Fatalf("ListForRunByCategory: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("stage_fixup_triggered entries = %d, want 1", len(entries))
	}
	var triggered struct {
		PassOrdinal           int                  `json:"pass_ordinal"`
		PriorState            string               `json:"prior_state"`
		Concerns              []planreview.Concern `json:"concerns"`
		ReparkedReviewStageID string               `json:"reparked_review_stage_id"`
	}
	if err := json.Unmarshal(entries[0].Payload, &triggered); err != nil {
		t.Fatalf("unmarshal stage_fixup_triggered payload: %v", err)
	}
	if triggered.PassOrdinal != 1 {
		t.Errorf("pass_ordinal = %d, want 1", triggered.PassOrdinal)
	}
	if triggered.PriorState != string(runpkg.StageStateSucceeded) {
		t.Errorf("prior_state = %q, want succeeded", triggered.PriorState)
	}
	if triggered.ReparkedReviewStageID != review.ID.String() {
		t.Errorf("reparked_review_stage_id = %q, want %s", triggered.ReparkedReviewStageID, review.ID)
	}
	if len(triggered.Concerns) != 1 || triggered.Concerns[0].Category != "scope" {
		t.Fatalf("persisted concerns = %+v, want the single scope concern", triggered.Concerns)
	}
}

// TestE2E_Fixup_FailedRedispatchRestoresReviewGate drives the fix-up
// FAILURE-RECOVERY seam end to end (#788/#794): a push_fixup fix-up
// re-dispatch that FAILS must restore the run to its pre-fix-up review
// gate rather than leaving it an unrecoverable failed casualty. This
// crosses the run state-machine ↔ backend HTTP ↔ Postgres ↔ audit seam
// that per-layer units cannot (cf. #618): the per-function tests pass
// while the FailStage → maybeRecoverFixupFailure → RestoreFixupStage
// chain across the /pull-request handler could break.
//
// The flow: implement SUCCEEDED + review at the gate → fix-up re-open
// via the real MCP binary (implement → pending, review → pending) →
// simulate the re-dispatched implement FAILING via the backend's
// /pull-request {outcome:"failed"} report → assert the run is restored
// to its review gate (implement succeeded, review awaiting_approval, run
// running, a stage_fixup_recovered audit entry present) so the original
// PR stays mergeable.
func TestE2E_Fixup_FailedRedispatchRestoresReviewGate(t *testing.T) {
	t.Parallel()
	fx := newFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	auditRepo := audit.NewPostgresRepository(fx.pool)

	// Put the run in `running` (the state it holds while awaiting review
	// approval) so the post-recovery "still running, not failed" assertion
	// is meaningful.
	if _, err := fx.runRepo.TransitionRun(ctx, fx.runID, runpkg.StateRunning); err != nil {
		t.Fatalf("TransitionRun → running: %v", err)
	}

	// 1. push_and_open_pr shape: implement SUCCEEDED (PR opened), separate
	// review stage at the gate.
	impl, err := fx.runRepo.CreateStage(ctx, runpkg.CreateStageParams{
		RunID:            fx.runID,
		Sequence:         1,
		Type:             runpkg.StageTypeImplement,
		ExecutorKind:     runpkg.ExecutorAgent,
		ExecutorRef:      "fishhawk/runner@v1",
		RequiresApproval: false,
	})
	if err != nil {
		t.Fatalf("CreateStage(implement): %v", err)
	}
	walkToSucceeded(t, ctx, fx.runRepo, impl.ID)

	review, err := fx.runRepo.CreateStage(ctx, runpkg.CreateStageParams{
		RunID:            fx.runID,
		Sequence:         2,
		Type:             runpkg.StageTypeReview,
		ExecutorKind:     runpkg.ExecutorAgent,
		ExecutorRef:      "fishhawk/runner@v1",
		RequiresApproval: true,
	})
	if err != nil {
		t.Fatalf("CreateStage(review): %v", err)
	}
	parkAtGate(t, ctx, fx.runRepo, review.ID)

	// 2. Record the implement-review round (started with ConfiguredAgents:1,
	// so the count-gated status path — not the #1127 fallback — is what the
	// #3395 assertions below exercise) and its concern, then trigger the
	// fix-up through the real fishhawk-mcp binary — re-opens implement →
	// pending, re-parks review → pending, writes stage_fixup_triggered.
	seedImplementReviewStarted(t, ctx, auditRepo, fx.runID, impl.ID)
	seedImplementReview(t, ctx, auditRepo, fx.runID, impl.ID,
		planreview.Concern{Severity: planreview.SeverityMedium, Category: "scope", Note: "address the drift"})

	session := connectMCPClient(t, ctx, fx.mcpBinary, fx.operatorTok, fx.url)
	result, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "fishhawk_fixup_stage",
		Arguments: map[string]any{
			"stage_id": impl.ID.String(),
			"concerns": []int{0},
			"reason":   "address the scope concern on the open PR",
		},
	})
	if err != nil {
		t.Fatalf("CallTool fishhawk_fixup_stage: %v", err)
	}
	if result.IsError {
		t.Fatalf("fix-up tool returned error: %s", toolContentString(t, result))
	}
	// The fix-up opened a round that is purely the MCP floor: the round-1
	// verdict now sits below it and the status reads pending (#894).
	if st := getImplementReviewStatus(t, ctx, session, fx.runID); st == nil || st.Status != "pending" {
		t.Fatalf("implement_review_status after fix-up = %+v, want pending (the trigger floors the round-1 verdict)", st)
	}

	// 3. Ship the re-dispatched implement's trace bundle carrying push_fixup —
	// the trace handler walks pending → dispatched → running and the
	// fixupPushGated forward-gate DEFERS the terminal transition (#794). This
	// replaces a manual TransitionStage so the failure leg exercises the real
	// trace gate, not a simulated `running`.
	shipPushFixupTraceViaBackend(t, ctx, fx, impl.ID)

	// CONDITION 2: after the push_fixup trace upload and before any /pull-request
	// report, the fix-up implement stage is `running`, NOT succeeded — proving
	// the terminal transition is forward-gated so a later push failure can still
	// flip it to failed and fire #788 recovery.
	gated, err := fx.runRepo.GetStage(ctx, impl.ID)
	if err != nil {
		t.Fatalf("GetStage(implement) after trace: %v", err)
	}
	if gated.State != runpkg.StageStateRunning {
		t.Fatalf("implement state after push_fixup trace = %q, want running (forward-gated)", gated.State)
	}

	// Now simulate the re-dispatched implement FAILING its commit/push step.
	failPushPRViaBackend(t, ctx, fx, impl.ID)

	// 4. The run was restored to its pre-fix-up review gate — the PR stays
	// mergeable rather than the run becoming a failed casualty.
	curImpl, err := fx.runRepo.GetStage(ctx, impl.ID)
	if err != nil {
		t.Fatalf("GetStage(implement): %v", err)
	}
	if curImpl.State != runpkg.StageStateSucceeded {
		t.Errorf("implement state = %q, want succeeded (restored)", curImpl.State)
	}
	if curImpl.FailureCategory != nil {
		t.Errorf("implement FailureCategory = %v, want nil (cleared on recovery)", curImpl.FailureCategory)
	}
	curReview, err := fx.runRepo.GetStage(ctx, review.ID)
	if err != nil {
		t.Fatalf("GetStage(review): %v", err)
	}
	if curReview.State != runpkg.StageStateAwaitingApproval {
		t.Errorf("review state = %q, want awaiting_approval (restored)", curReview.State)
	}
	curRun, err := fx.runRepo.GetRun(ctx, fx.runID)
	if err != nil {
		t.Fatalf("GetRun: %v", err)
	}
	if curRun.State != runpkg.StateRunning {
		t.Errorf("run state = %q, want running (NOT failed)", curRun.State)
	}

	// 5. A stage_fixup_recovered audit entry landed recording the restore.
	recovered, err := auditRepo.ListForRunByCategory(ctx, fx.runID, server.CategoryStageFixupRecovered)
	if err != nil {
		t.Fatalf("ListForRunByCategory(recovered): %v", err)
	}
	if len(recovered) != 1 {
		t.Fatalf("stage_fixup_recovered entries = %d, want 1", len(recovered))
	}
	var payload struct {
		RestoredState         string `json:"restored_state"`
		RestoredReviewStageID string `json:"restored_review_stage_id"`
		SourceFailureCategory string `json:"source_failure_category"`
		DeliveredNothing      *bool  `json:"delivered_nothing"`
	}
	if err := json.Unmarshal(recovered[0].Payload, &payload); err != nil {
		t.Fatalf("unmarshal stage_fixup_recovered payload: %v", err)
	}
	if payload.RestoredState != string(runpkg.StageStateSucceeded) {
		t.Errorf("restored_state = %q, want succeeded", payload.RestoredState)
	}
	if payload.RestoredReviewStageID != review.ID.String() {
		t.Errorf("restored_review_stage_id = %q, want %s", payload.RestoredReviewStageID, review.ID)
	}
	if payload.SourceFailureCategory != "C" {
		t.Errorf("source_failure_category = %q, want C", payload.SourceFailureCategory)
	}
	// 6. #3395: the pass pushed nothing (no fixup_pushed after the trigger),
	// so the recovery closed the round it opened — stamped on the entry ...
	if payload.DeliveredNothing == nil || !*payload.DeliveredNothing {
		t.Fatalf("delivered_nothing = %v, want true (no fixup_pushed landed after the trigger)", payload.DeliveredNothing)
	}
	// ... and read by the real fishhawk-mcp binary: the server-written flag
	// voids the trigger as the status floor, so the round-1 verdict
	// resurfaces and the status reads complete. Before this change it read
	// pending with reviews:[] forever (run 91006d10 step 4).
	st := getImplementReviewStatus(t, ctx, session, fx.runID)
	if st == nil || st.Status != "complete" {
		t.Fatalf("implement_review_status after delivered-nothing recovery = %+v, want complete", st)
	}
	if len(st.Reviews) != 1 {
		t.Errorf("implement_review_status reviews = %d, want the 1 round-1 verdict to resurface", len(st.Reviews))
	}
	// 7. fishhawk_await_review returns complete immediately rather than
	// holding for a round nothing will ever settle.
	if out := callAwaitReview(t, ctx, session, fx.runID, 2); out.Status != "complete" {
		t.Errorf("await_review status = %q, want complete without waiting", out.Status)
	}
}

// TestE2E_Fixup_DeliveredNothingRecoveryReopensConcern drives the #3395
// concern half of the round closure across the real seams: a concern routed
// by stable id through the real fishhawk-mcp binary sits addressed_pending
// while the pass is live; the pass dies having pushed nothing; the recovery
// (running in the /pull-request handler against real Postgres) rolls the row
// back to `reopened` with a state_reason naming the recovery, and the gate
// view lists it open with the fix-up's outcome `recovered`. Both the fix-up
// serving server and the failure-reporting server carry the concern store,
// following bulk_concern_settlement_test.go.
func TestE2E_Fixup_DeliveredNothingRecoveryReopensConcern(t *testing.T) {
	t.Parallel()
	fx := newFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	auditRepo := audit.NewPostgresRepository(fx.pool)
	concernRepo := concern.NewPostgresRepository(fx.pool)
	srv := server.New(server.Config{
		Addr:         "127.0.0.1:0",
		RunRepo:      fx.runRepo,
		AuditRepo:    auditRepo,
		SigningRepo:  signing.NewPostgresRepository(fx.pool),
		ConcernRepo:  concernRepo,
		APITokenRepo: fx.apitokenRepo,
		GitHub:       githubclient.New(nil),
	})
	httpSrv := httptest.NewServer(srv.Handler())
	t.Cleanup(httpSrv.Close)

	if _, err := fx.runRepo.TransitionRun(ctx, fx.runID, runpkg.StateRunning); err != nil {
		t.Fatalf("TransitionRun → running: %v", err)
	}
	impl, err := fx.runRepo.CreateStage(ctx, runpkg.CreateStageParams{
		RunID:            fx.runID,
		Sequence:         1,
		Type:             runpkg.StageTypeImplement,
		ExecutorKind:     runpkg.ExecutorAgent,
		ExecutorRef:      "fishhawk/runner@v1",
		RequiresApproval: false,
	})
	if err != nil {
		t.Fatalf("CreateStage(implement): %v", err)
	}
	walkToSucceeded(t, ctx, fx.runRepo, impl.ID)
	review, err := fx.runRepo.CreateStage(ctx, runpkg.CreateStageParams{
		RunID:            fx.runID,
		Sequence:         2,
		Type:             runpkg.StageTypeReview,
		ExecutorKind:     runpkg.ExecutorAgent,
		ExecutorRef:      "fishhawk/runner@v1",
		RequiresApproval: true,
	})
	if err != nil {
		t.Fatalf("CreateStage(review): %v", err)
	}
	parkAtGate(t, ctx, fx.runRepo, review.ID)

	// A raised implement concern in the durable store, routed by stable id.
	rows, err := concernRepo.InsertRaised(ctx, concern.InsertRaisedParams{
		RunID:                fx.runID,
		StageID:              impl.ID,
		StageKind:            concern.StageKindImplement,
		ReviewerModel:        "claude-opus-4-8",
		OriginReviewSequence: 1,
		Concerns:             []concern.RaisedConcern{{Severity: "high", Category: "correctness", Note: "nil deref on the empty path"}},
	})
	if err != nil || len(rows) != 1 {
		t.Fatalf("InsertRaised: rows=%d err=%v", len(rows), err)
	}
	routed := rows[0]

	session := connectMCPClient(t, ctx, fx.mcpBinary, fx.operatorTok, httpSrv.URL)
	result, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "fishhawk_fixup_stage",
		Arguments: map[string]any{
			"stage_id":    impl.ID.String(),
			"concern_ids": []string{routed.ID.String()},
			"reason":      "address the nil deref",
		},
	})
	if err != nil {
		t.Fatalf("CallTool fishhawk_fixup_stage: %v", err)
	}
	if result.IsError {
		t.Fatalf("fix-up tool returned error: %s", toolContentString(t, result))
	}
	if got, _ := concernRepo.GetByIDs(ctx, []uuid.UUID{routed.ID}); len(got) != 1 || got[0].State != concern.StateAddressedPending {
		t.Fatalf("routed concern after fix-up = %+v, want addressed_pending", got)
	}

	shipPushFixupTraceViaBackend(t, ctx, fx, impl.ID)
	failPushPRViaBackendWithConcerns(t, ctx, fx, impl.ID, concernRepo)

	// The durable row rolled back to the open state `reopened`, naming why.
	got, err := concernRepo.GetByIDs(ctx, []uuid.UUID{routed.ID})
	if err != nil || len(got) != 1 {
		t.Fatalf("GetByIDs: rows=%d err=%v", len(got), err)
	}
	if got[0].State != concern.StateReopened {
		t.Errorf("routed concern state = %q, want reopened", got[0].State)
	}
	if !strings.Contains(got[0].StateReason, "delivered nothing") {
		t.Errorf("state_reason = %q, want it to name the delivered-nothing recovery", got[0].StateReason)
	}

	// The recovery entry names the reopened id.
	recovered, err := auditRepo.ListForRunByCategory(ctx, fx.runID, server.CategoryStageFixupRecovered)
	if err != nil || len(recovered) != 1 {
		t.Fatalf("stage_fixup_recovered entries = %d, err=%v, want 1", len(recovered), err)
	}
	var payload struct {
		DeliveredNothing   *bool    `json:"delivered_nothing"`
		ReopenedConcernIDs []string `json:"reopened_concern_ids"`
		ConcernReopenError string   `json:"concern_reopen_error"`
	}
	if err := json.Unmarshal(recovered[0].Payload, &payload); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	if payload.DeliveredNothing == nil || !*payload.DeliveredNothing {
		t.Errorf("delivered_nothing = %v, want true", payload.DeliveredNothing)
	}
	if len(payload.ReopenedConcernIDs) != 1 || payload.ReopenedConcernIDs[0] != routed.ID.String() {
		t.Errorf("reopened_concern_ids = %v, want [%s]", payload.ReopenedConcernIDs, routed.ID)
	}
	if payload.ConcernReopenError != "" {
		t.Errorf("concern_reopen_error = %q, want empty on a clean reopen", payload.ConcernReopenError)
	}

	// The gate view lists the concern OPEN with the fix-up's outcome recovered.
	gvBody := getJSON(t, ctx, httpSrv.URL+"/v0/runs/"+fx.runID.String()+"/gate-view", fx.operatorTok)
	var gv struct {
		Open []struct {
			ID     string `json:"id"`
			State  string `json:"state"`
			Fixups []struct {
				Outcome string `json:"outcome"`
			} `json:"fixups"`
		} `json:"open"`
	}
	if err := json.Unmarshal(gvBody, &gv); err != nil {
		t.Fatalf("decode gate-view body: %v\n%s", err, gvBody)
	}
	if len(gv.Open) != 1 || gv.Open[0].ID != routed.ID.String() {
		t.Fatalf("gate-view open concerns = %+v, want the reopened concern:\n%s", gv.Open, gvBody)
	}
	if gv.Open[0].State != string(concern.StateReopened) {
		t.Errorf("gate-view state = %q, want reopened", gv.Open[0].State)
	}
	if len(gv.Open[0].Fixups) != 1 || gv.Open[0].Fixups[0].Outcome != "recovered" {
		t.Errorf("gate-view fixups = %+v, want one with outcome recovered:\n%s", gv.Open[0].Fixups, gvBody)
	}
}

// failPushPRViaBackend POSTs a /pull-request {outcome:"failed"} report for
// the implement stage, signed with the run's signing key. It stands up a
// second backend server on the same Postgres pool with ArtifactRepo wired
// (the shared fixture omits it), since the /pull-request handler requires
// the artifact repo even on the failure variant. Both servers share the
// pool, so the state the recovery writes is visible through fx.runRepo.
// The Orchestrator is wired (as in production) so the post-failure Advance
// path is genuinely exercised — load-bearing for the #968 duplicate-report
// leg, where the old Advance completed the run with its review gate open.
func failPushPRViaBackend(t *testing.T, ctx context.Context, fx *e2eFixture, stageID uuid.UUID) {
	t.Helper()
	failPushPRViaBackendWithConcerns(t, ctx, fx, stageID, nil)
}

// failPushPRViaBackendWithConcerns is failPushPRViaBackend with a concern
// store wired (nil for none), so the #3395 recovery's concern reopen runs
// against the real Postgres repository.
func failPushPRViaBackendWithConcerns(t *testing.T, ctx context.Context, fx *e2eFixture, stageID uuid.UUID, concernRepo concern.Repository) {
	t.Helper()
	s := server.New(server.Config{
		Addr:         "127.0.0.1:0",
		RunRepo:      fx.runRepo,
		SigningRepo:  signing.NewPostgresRepository(fx.pool),
		AuditRepo:    audit.NewPostgresRepository(fx.pool),
		ArtifactRepo: artifact.NewPostgresRepository(fx.pool),
		Orchestrator: &orchestrator.Orchestrator{Runs: fx.runRepo},
		ConcernRepo:  concernRepo,
	})
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()

	body := []byte(`{"outcome":"failed","category":"C","reason":"commit/push onto PR branch failed"}`)
	digest := sha256.Sum256(body)
	signature := ed25519.Sign(fx.signingPriv, digest[:])
	url := srv.URL + "/v0/runs/" + fx.runID.String() + "/pull-request?stage_id=" + stageID.String()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		t.Fatalf("build pull-request request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Fishhawk-Signature", hex.EncodeToString(signature))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("pull-request failure POST: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("pull-request failure status %d: %s", resp.StatusCode, raw)
	}
}

// TestE2E_Fixup_PushFixupForwardGateDrivesTerminal drives the #794 fix-up
// forward-gate SUCCESS seam end to end: a fix-up re-dispatch whose trace bundle
// carries push_fixup must leave the implement stage in `running` at trace-upload
// time (CONDITION 2 — the terminal transition is deferred), and the subsequent
// /pull-request {outcome:"fixup_pushed"} report must drive the stage terminal
// AND write a fixup_pushed audit entry. This crosses the runner-emitted manifest
// flag → backend trace forward-gate → /pull-request terminal-drive seam the
// per-layer units cannot (cf. #618): without the gate the trace upload would
// terminalize the stage at upload time, swallowing a later push failure.
func TestE2E_Fixup_PushFixupForwardGateDrivesTerminal(t *testing.T) {
	t.Parallel()
	fx := newFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	auditRepo := audit.NewPostgresRepository(fx.pool)

	if _, err := fx.runRepo.TransitionRun(ctx, fx.runID, runpkg.StateRunning); err != nil {
		t.Fatalf("TransitionRun → running: %v", err)
	}

	// 1. Fix-up shape: implement SUCCEEDED (PR open), separate review at the gate.
	impl, err := fx.runRepo.CreateStage(ctx, runpkg.CreateStageParams{
		RunID:            fx.runID,
		Sequence:         1,
		Type:             runpkg.StageTypeImplement,
		ExecutorKind:     runpkg.ExecutorAgent,
		ExecutorRef:      "fishhawk/runner@v1",
		RequiresApproval: false,
	})
	if err != nil {
		t.Fatalf("CreateStage(implement): %v", err)
	}
	walkToSucceeded(t, ctx, fx.runRepo, impl.ID)

	review, err := fx.runRepo.CreateStage(ctx, runpkg.CreateStageParams{
		RunID:            fx.runID,
		Sequence:         2,
		Type:             runpkg.StageTypeReview,
		ExecutorKind:     runpkg.ExecutorAgent,
		ExecutorRef:      "fishhawk/runner@v1",
		RequiresApproval: true,
	})
	if err != nil {
		t.Fatalf("CreateStage(review): %v", err)
	}
	parkAtGate(t, ctx, fx.runRepo, review.ID)

	// 2. Trigger the fix-up through the real fishhawk-mcp binary — re-opens
	// implement → pending, re-parks review → pending.
	seedImplementReview(t, ctx, auditRepo, fx.runID, impl.ID,
		planreview.Concern{Severity: planreview.SeverityMedium, Category: "scope", Note: "address the drift"})
	session := connectMCPClient(t, ctx, fx.mcpBinary, fx.operatorTok, fx.url)
	result, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "fishhawk_fixup_stage",
		Arguments: map[string]any{
			"stage_id": impl.ID.String(),
			"concerns": []int{0},
			"reason":   "address the scope concern on the open PR",
		},
	})
	if err != nil {
		t.Fatalf("CallTool fishhawk_fixup_stage: %v", err)
	}
	if result.IsError {
		t.Fatalf("fix-up tool returned error: %s", toolContentString(t, result))
	}

	// 3. Ship the re-dispatched implement's trace bundle carrying push_fixup.
	// The trace handler walks pending → dispatched → running, then the
	// fixupPushGated forward-gate DEFERS the terminal transition.
	shipPushFixupTraceViaBackend(t, ctx, fx, impl.ID)

	// CONDITION 2: immediately after the push_fixup trace upload and BEFORE any
	// /pull-request report, the fix-up implement stage is `running`, NOT
	// succeeded — the terminal transition is forward-gated.
	curImpl, err := fx.runRepo.GetStage(ctx, impl.ID)
	if err != nil {
		t.Fatalf("GetStage(implement): %v", err)
	}
	if curImpl.State != runpkg.StageStateRunning {
		t.Fatalf("implement state after push_fixup trace = %q, want running (terminal transition must be forward-gated)", curImpl.State)
	}

	// 4. The /pull-request {fixup_pushed} report drives the deferred terminal
	// transition. RequiresApproval=false → succeeded. The report carries the
	// #1165/#1213 deterministic-apply provenance, crossing the runner-wire →
	// backend decode → audit-persist boundary the per-layer units cannot.
	succeedFixupPushViaBackend(t, ctx, fx, impl.ID, "applied")

	curImpl, err = fx.runRepo.GetStage(ctx, impl.ID)
	if err != nil {
		t.Fatalf("GetStage(implement) after report: %v", err)
	}
	if curImpl.State != runpkg.StageStateSucceeded {
		t.Errorf("implement state after fixup_pushed = %q, want succeeded (report drives the gated terminal transition)", curImpl.State)
	}

	// 5. A fixup_pushed audit entry landed pinning the pushed commit AND carrying
	// the apply_path provenance the report threaded end to end.
	pushed, err := auditRepo.ListForRunByCategory(ctx, fx.runID, "fixup_pushed")
	if err != nil {
		t.Fatalf("ListForRunByCategory(fixup_pushed): %v", err)
	}
	if len(pushed) != 1 {
		t.Fatalf("fixup_pushed entries = %d, want 1", len(pushed))
	}
	var pushedPayload map[string]any
	if err := json.Unmarshal(pushed[0].Payload, &pushedPayload); err != nil {
		t.Fatalf("unmarshal fixup_pushed payload: %v", err)
	}
	if pushedPayload["apply_path"] != "applied" {
		t.Errorf("fixup_pushed apply_path = %v, want applied (provenance must survive wire → decode → persist)", pushedPayload["apply_path"])
	}
}

// buildPushFixupBundle returns a gzipped JSONL trace bundle whose manifest
// carries push_fixup=true plus a git_diff event with fileCount files — the
// signed wire form the trace handler's fixupPushGated check reads (#794).
// Mirrors the per-layer makeFixupPushBundle helper in the server package; kept
// here because the integration test is in a different package.
func buildPushFixupBundle(t *testing.T, fileCount int) []byte {
	t.Helper()
	type line struct {
		Seq  int             `json:"seq"`
		TS   time.Time       `json:"ts"`
		Kind string          `json:"kind"`
		Data json.RawMessage `json:"data,omitempty"`
	}
	t0 := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	t1 := t0.Add(5 * time.Minute)
	mdata, err := json.Marshal(bundle.Manifest{BundleSchema: "v1", PushFixup: true})
	if err != nil {
		t.Fatal(err)
	}
	files := make([]map[string]string, 0, fileCount)
	for i := 0; i < fileCount; i++ {
		files = append(files, map[string]string{"path": fmt.Sprintf("file%d.go", i), "status": "modified"})
	}
	diffData, err := json.Marshal(map[string]any{
		"kind": "git_diff", "base_ref": "main", "files": files, "num_files": fileCount,
	})
	if err != nil {
		t.Fatal(err)
	}
	lines := []line{
		{Seq: 1, TS: t0.Add(-time.Second), Kind: bundle.EventKindManifest, Data: mdata},
		{Seq: 2, TS: t0, Kind: bundle.EventKindGitDiff, Data: diffData},
		{Seq: 3, TS: t1, Kind: "agent_end", Data: json.RawMessage(`{}`)},
		{Seq: 4, TS: t1.Add(time.Second), Kind: "trailer", Data: json.RawMessage(`{}`)},
	}
	var raw bytes.Buffer
	for _, l := range lines {
		b, err := json.Marshal(l)
		if err != nil {
			t.Fatal(err)
		}
		raw.Write(b)
		raw.WriteByte('\n')
	}
	var gz bytes.Buffer
	w := gzip.NewWriter(&gz)
	if _, err := w.Write(raw.Bytes()); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return gz.Bytes()
}

// shipPushFixupTraceViaBackend POSTs a signed push_fixup trace bundle for the
// implement stage, standing up a backend server with TraceStore wired (the
// shared fixture omits it). Both servers share the pool, so the state the trace
// handler writes is visible through fx.runRepo.
func shipPushFixupTraceViaBackend(t *testing.T, ctx context.Context, fx *e2eFixture, stageID uuid.UUID) {
	t.Helper()
	s := server.New(server.Config{
		Addr:        "127.0.0.1:0",
		RunRepo:     fx.runRepo,
		SigningRepo: signing.NewPostgresRepository(fx.pool),
		AuditRepo:   audit.NewPostgresRepository(fx.pool),
		TraceStore:  tracestore.NewMem(),
	})
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()

	body := buildPushFixupBundle(t, 2)
	message := signing.ComputeMessage(body)
	signature := ed25519.Sign(fx.signingPriv, message)
	url := srv.URL + "/v0/runs/" + fx.runID.String() + "/trace?stage_id=" + stageID.String() + "&variant=raw"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		t.Fatalf("build trace request: %v", err)
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("X-Fishhawk-Signature", hex.EncodeToString(signature))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("trace POST: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusAccepted {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("trace status %d: %s", resp.StatusCode, raw)
	}
}

// succeedFixupPushViaBackend POSTs a /pull-request {outcome:"fixup_pushed"}
// report for the implement stage, signed with the run's signing key. Mirrors
// failPushPRViaBackend's server wiring. An optional applyPath (#1165/#1213) is
// threaded onto the report body when non-empty, crossing the runner-wire →
// backend DisallowUnknownFields decode → fixup_pushed audit persist boundary.
func succeedFixupPushViaBackend(t *testing.T, ctx context.Context, fx *e2eFixture, stageID uuid.UUID, applyPath ...string) {
	t.Helper()
	s := server.New(server.Config{
		Addr:         "127.0.0.1:0",
		RunRepo:      fx.runRepo,
		SigningRepo:  signing.NewPostgresRepository(fx.pool),
		AuditRepo:    audit.NewPostgresRepository(fx.pool),
		ArtifactRepo: artifact.NewPostgresRepository(fx.pool),
	})
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()

	bodyFields := map[string]any{
		"outcome":             "fixup_pushed",
		"branch":              "fishhawk/fixup-branch",
		"head_sha":            "head-abc",
		"base_sha":            "base-def",
		"files_changed_count": 2,
	}
	if len(applyPath) > 0 && applyPath[0] != "" {
		bodyFields["apply_path"] = applyPath[0]
	}
	body, err := json.Marshal(bodyFields)
	if err != nil {
		t.Fatalf("marshal fixup_pushed body: %v", err)
	}
	digest := sha256.Sum256(body)
	signature := ed25519.Sign(fx.signingPriv, digest[:])
	url := srv.URL + "/v0/runs/" + fx.runID.String() + "/pull-request?stage_id=" + stageID.String()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		t.Fatalf("build pull-request request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Fishhawk-Signature", hex.EncodeToString(signature))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("fixup_pushed POST: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("fixup_pushed status %d: %s", resp.StatusCode, raw)
	}
}

// TestE2E_Fixup_ExpectedHeadAdvertisedAndNoChangeRefund drives the #967
// seams end to end through the real HTTP server, crossing the backend wire
// payload → runner consumption → budget-refund layers the per-layer units
// cannot (cf. #618):
//
//   - (a) after a fix-up trigger, the stage prompt payload carries
//     fixup=true, fixup_branch, AND fixup_expected_head_sha equal to the
//     run's recorded run-authored head (the NEWEST reported head across
//     the lineage-ledger audit categories) — the value the runner's
//     pre-invoke base establishment compares the fetched branch tip
//     against;
//   - (b) a {outcome:"fixup_no_changes"} /pull-request report refunds the
//     spent pass against the NORMAL budget (a second trigger is admitted
//     without force_additional_pass, with refunded_passes recorded on the
//     audit payload), and CREDITS the hard ceiling by one (#3335) so the
//     absolute cap here is 3 + 1 = 4 raw passes — the pass beyond THAT is
//     rejected fixup_ceiling_reached.
func TestE2E_Fixup_ExpectedHeadAdvertisedAndNoChangeRefund(t *testing.T) {
	t.Parallel()
	fx := newFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	auditRepo := audit.NewPostgresRepository(fx.pool)
	signingRepo := signing.NewPostgresRepository(fx.pool)

	// GitHub-wired sibling server over the same pool so prompt-render
	// serves (same shape as TestE2E_Fixup_ConcernRoutedBackAndBounded).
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

	// 1. Implement stage parked at the review gate, with a recorded
	// implement-review concern to route back.
	stage, err := fx.runRepo.CreateStage(ctx, runpkg.CreateStageParams{
		RunID:            fx.runID,
		Sequence:         1,
		Type:             runpkg.StageTypeImplement,
		ExecutorKind:     runpkg.ExecutorAgent,
		ExecutorRef:      "fishhawk/runner@v1",
		RequiresApproval: true,
	})
	if err != nil {
		t.Fatalf("CreateStage: %v", err)
	}
	parkAtGate(t, ctx, fx.runRepo, stage.ID)
	seedImplementReview(t, ctx, auditRepo, fx.runID, stage.ID,
		planreview.Concern{Severity: planreview.SeverityMedium, Category: "scope", Note: "address the drift"})

	// 2. Seed the reported-head ledger: an older PR-open head, then a NEWER
	// pushed head — the recorded run-authored head the prompt must advertise.
	const olderHead = "1111111111111111111111111111111111111111"
	const recordedHead = "2222222222222222222222222222222222222222"
	seedReportedHead(t, ctx, auditRepo, fx.runID, stage.ID, "pull_request_opened", olderHead, time.Now().Add(-2*time.Hour).UTC())
	seedReportedHead(t, ctx, auditRepo, fx.runID, stage.ID, "fixup_pushed", recordedHead, time.Now().Add(-1*time.Hour).UTC())

	// 3. Trigger the fix-up through the real fishhawk-mcp binary.
	session := connectMCPClient(t, ctx, fx.mcpBinary, fx.operatorTok, httpSrv.URL)
	callFixup := func(force bool) *mcp.CallToolResult {
		t.Helper()
		if cur, err := fx.runRepo.GetStage(ctx, stage.ID); err != nil {
			t.Fatalf("GetStage: %v", err)
		} else if cur.State != runpkg.StageStateAwaitingApproval {
			parkAtGate(t, ctx, fx.runRepo, stage.ID)
		}
		args := map[string]any{
			"stage_id": stage.ID.String(),
			"concerns": []int{0},
		}
		if force {
			args["force_additional_pass"] = true
		}
		res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "fishhawk_fixup_stage", Arguments: args})
		if err != nil {
			t.Fatalf("CallTool fishhawk_fixup_stage: %v", err)
		}
		return res
	}
	if res := callFixup(false); res.IsError {
		t.Fatalf("first fix-up returned error: %s", toolContentString(t, res))
	}

	// 4. Seam (a): the prompt payload advertises the fix-up routing AND the
	// recorded head — the value the runner's pre-invoke base establishment
	// verifies the fetched fixup_branch tip against (ADR-035).
	var promptOut struct {
		Fixup                bool   `json:"fixup"`
		FixupBranch          string `json:"fixup_branch"`
		FixupExpectedHeadSHA string `json:"fixup_expected_head_sha"`
	}
	getPromptRenderJSON(t, ctx, httpSrv.URL, stage.ID, &promptOut)
	if !promptOut.Fixup {
		t.Error("prompt fixup = false, want true after the fix-up trigger")
	}
	wantBranch := "fishhawk/run-" + fx.runID.String()[:8] + "/stage-" + stage.ID.String()[:8]
	if promptOut.FixupBranch != wantBranch {
		t.Errorf("prompt fixup_branch = %q, want %q", promptOut.FixupBranch, wantBranch)
	}
	if promptOut.FixupExpectedHeadSHA != recordedHead {
		t.Errorf("prompt fixup_expected_head_sha = %q, want the NEWEST recorded head %q (not the older %q)",
			promptOut.FixupExpectedHeadSHA, recordedHead, olderHead)
	}

	// 5. Seam (b): the re-dispatch produced no commit — ship the
	// {outcome:"fixup_no_changes"} report through the real /pull-request
	// handler, which writes the fixup_no_changes audit entry the refund
	// counts.
	reportFixupNoChangesViaBackend(t, ctx, fx, stage.ID, wantBranch)

	// 6. A second fix-up WITHOUT force is admitted — the no-change pass was
	// refunded against the normal budget — and the audit receipt records it.
	if res := callFixup(false); res.IsError {
		t.Fatalf("refunded second fix-up returned error: %s", toolContentString(t, res))
	}
	entries, err := auditRepo.ListForRunByCategory(ctx, fx.runID, server.CategoryStageFixupTriggered)
	if err != nil {
		t.Fatalf("ListForRunByCategory: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("stage_fixup_triggered entries = %d, want 2 after the refunded pass", len(entries))
	}
	var refunded struct {
		RefundedPasses int  `json:"refunded_passes"`
		Forced         bool `json:"forced"`
	}
	if err := json.Unmarshal(entries[len(entries)-1].Payload, &refunded); err != nil {
		t.Fatalf("unmarshal refunded payload: %v", err)
	}
	if refunded.RefundedPasses != 1 {
		t.Errorf("refunded_passes = %d, want 1", refunded.RefundedPasses)
	}
	if refunded.Forced {
		t.Error("refund-admitted pass audited as forced; want a normal-budget pass")
	}

	// 7. The single delivered-nothing refund CREDITS the ceiling by one (#3335),
	// so the absolute cap here is defaultFixupCeiling(3) + 1 = 4 raw passes.
	// Pass 3 (forced) and pass 4 (forced) are both admitted — the fourth is the
	// extra slot the credit bought — and only the FIFTH attempt is refused with
	// the DISTINCT ceiling error.
	if res := callFixup(true); res.IsError {
		t.Fatalf("third fix-up returned error: %s", toolContentString(t, res))
	}
	if res := callFixup(true); res.IsError {
		t.Fatalf("fourth fix-up (the credited ceiling slot) returned error: %s", toolContentString(t, res))
	}
	ceil := callFixup(true)
	if !ceil.IsError {
		t.Fatalf("fix-up beyond the credited ceiling unexpectedly succeeded; want fixup_ceiling_reached")
	}
	if body := toolContentString(t, ceil); !strings.Contains(body, "fixup_ceiling_reached") {
		t.Errorf("ceiling fix-up error missing fixup_ceiling_reached code: %s", body)
	}
}

// TestE2E_Fixup_ExpectedHeadAdvancesThroughRecordedRebase pins the E89.6 /
// #4574 seam end to end: the real fishhawk-mcp binary triggers the fix-up, the
// real fixup handler re-opens the stage, and the prompt-render wire reads the
// Postgres audit chain's own sequence order. A CLEAN branch_rebased row
// recorded after the run's recorded head advances fixup_expected_head_sha to
// the merge commit (the run 3fa73698 incident, where the runner refused every
// fix-up after fishhawk_rebase_run_branch with fixup_base_mismatch); a later
// row recording a concurrent push (new head != merge commit) leaves it at the
// merge commit, so a foreign head is never laundered into the fix-up base.
func TestE2E_Fixup_ExpectedHeadAdvancesThroughRecordedRebase(t *testing.T) {
	t.Parallel()
	fx := newFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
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

	stage, err := fx.runRepo.CreateStage(ctx, runpkg.CreateStageParams{
		RunID:            fx.runID,
		Sequence:         1,
		Type:             runpkg.StageTypeImplement,
		ExecutorKind:     runpkg.ExecutorAgent,
		ExecutorRef:      "fishhawk/runner@v1",
		RequiresApproval: true,
	})
	if err != nil {
		t.Fatalf("CreateStage: %v", err)
	}
	parkAtGate(t, ctx, fx.runRepo, stage.ID)
	seedImplementReview(t, ctx, auditRepo, fx.runID, stage.ID,
		planreview.Concern{Severity: planreview.SeverityMedium, Category: "scope", Note: "address the drift"})

	const (
		recordedHead = "3333333333333333333333333333333333333333"
		mergeCommit  = "4444444444444444444444444444444444444444"
		baseTip      = "5555555555555555555555555555555555555555"
		mergeCommit2 = "6666666666666666666666666666666666666666"
		foreignHead  = "7777777777777777777777777777777777777777"
	)
	seedReportedHead(t, ctx, auditRepo, fx.runID, stage.ID, "fixup_pushed", recordedHead, time.Now().Add(-1*time.Hour).UTC())
	appendBranchRebased(t, ctx, auditRepo, fx.runID, recordedHead, mergeCommit, mergeCommit, baseTip)

	session := connectMCPClient(t, ctx, fx.mcpBinary, fx.operatorTok, httpSrv.URL)
	res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "fishhawk_fixup_stage", Arguments: map[string]any{
		"stage_id": stage.ID.String(),
		"concerns": []int{0},
	}})
	if err != nil {
		t.Fatalf("CallTool fishhawk_fixup_stage: %v", err)
	}
	if res.IsError {
		t.Fatalf("fix-up returned error: %s", toolContentString(t, res))
	}

	var promptOut struct {
		Fixup                bool   `json:"fixup"`
		FixupExpectedHeadSHA string `json:"fixup_expected_head_sha"`
	}
	getPromptRenderJSON(t, ctx, httpSrv.URL, stage.ID, &promptOut)
	if !promptOut.Fixup {
		t.Fatal("precondition: prompt fixup = false, want true after the fix-up trigger")
	}
	if promptOut.FixupExpectedHeadSHA != mergeCommit {
		t.Errorf("prompt fixup_expected_head_sha = %q, want the clean recorded merge commit %q (not the pre-rebase head %q)",
			promptOut.FixupExpectedHeadSHA, mergeCommit, recordedHead)
	}

	// A later advance whose post-merge head is a FOREIGN push, not its merge
	// commit: the walk must not follow it.
	appendBranchRebased(t, ctx, auditRepo, fx.runID, mergeCommit, mergeCommit2, foreignHead, baseTip)
	promptOut.FixupExpectedHeadSHA = ""
	getPromptRenderJSON(t, ctx, httpSrv.URL, stage.ID, &promptOut)
	if promptOut.FixupExpectedHeadSHA != mergeCommit {
		t.Errorf("prompt fixup_expected_head_sha = %q after a concurrent-push advance, want it to stay %q (never the foreign %q or its merge %q)",
			promptOut.FixupExpectedHeadSHA, mergeCommit, foreignHead, mergeCommit2)
	}
}

// appendBranchRebased appends a branch_rebased row with the payload keys the
// rebase handler writes, recorded as a merge this advance performed with its
// parents verified (clean_verified true); newHead != merge records a
// concurrent push after the merge.
func appendBranchRebased(t *testing.T, ctx context.Context, repo audit.Repository, runID uuid.UUID, prior, merge, newHead, baseTip string) {
	t.Helper()
	payload, err := json.Marshal(map[string]any{
		"prior_head_sha":     prior,
		"merge_commit_sha":   merge,
		"new_head_sha":       newHead,
		"already_up_to_date": false,
		"clean_verified":     true,
		"base_tip_sha":       baseTip,
	})
	if err != nil {
		t.Fatalf("marshal branch_rebased payload: %v", err)
	}
	kind := audit.ActorSystem
	if _, err := repo.AppendChained(ctx, audit.ChainAppendParams{
		RunID:     runID,
		Timestamp: time.Now().UTC(),
		Category:  server.CategoryBranchRebased,
		ActorKind: &kind,
		Payload:   payload,
	}); err != nil {
		t.Fatalf("AppendChained branch_rebased: %v", err)
	}
}

// seedReportedHead appends a reported-head ledger audit entry
// (pull_request_opened / child_pushed / fixup_pushed) carrying a head_sha
// at the given timestamp — the source resolveFixupExpectedHeadSHA reads.
func seedReportedHead(t *testing.T, ctx context.Context, repo audit.Repository, runID, stageID uuid.UUID, category, headSHA string, ts time.Time) {
	t.Helper()
	payload, err := json.Marshal(map[string]any{"head_sha": headSHA})
	if err != nil {
		t.Fatalf("marshal %s payload: %v", category, err)
	}
	kind := audit.ActorKind("agent")
	if _, err := repo.AppendChained(ctx, audit.ChainAppendParams{
		RunID:     runID,
		StageID:   &stageID,
		Timestamp: ts,
		Category:  category,
		ActorKind: &kind,
		Payload:   payload,
	}); err != nil {
		t.Fatalf("AppendChained %s: %v", category, err)
	}
}

// getPromptRenderJSON fetches GET /v0/stages/{id}/prompt-render and decodes
// the full response body into out, so tests can assert wire fields beyond
// the prompt text (fixup routing, expected head).
func getPromptRenderJSON(t *testing.T, ctx context.Context, baseURL string, stageID uuid.UUID, out any) {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		baseURL+"/v0/stages/"+stageID.String()+"/prompt-render", nil)
	if err != nil {
		t.Fatalf("build prompt-render request: %v", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("prompt-render request: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("prompt-render status %d: %s", resp.StatusCode, raw)
	}
	if err := json.Unmarshal(raw, out); err != nil {
		t.Fatalf("decode prompt-render response: %v", err)
	}
}

// getRunJSON GETs /v0/runs/{id} with the operator bearer token and decodes the
// run-status response into out — the run-status leg of the #1164 fix-up model
// seam assertion.
func getRunJSON(t *testing.T, ctx context.Context, baseURL, token string, runID uuid.UUID, out any) {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		baseURL+"/v0/runs/"+runID.String(), nil)
	if err != nil {
		t.Fatalf("build run-status request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("run-status request: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("run-status status %d: %s", resp.StatusCode, raw)
	}
	if err := json.Unmarshal(raw, out); err != nil {
		t.Fatalf("decode run-status response: %v", err)
	}
}

// reportFixupNoChangesViaBackend POSTs a /pull-request
// {outcome:"fixup_no_changes"} report for the implement stage, signed with
// the run's signing key — the real #856 report path that writes the
// fixup_no_changes audit entry the #967 budget refund counts.
func reportFixupNoChangesViaBackend(t *testing.T, ctx context.Context, fx *e2eFixture, stageID uuid.UUID, branch string) {
	t.Helper()
	s := server.New(server.Config{
		Addr:         "127.0.0.1:0",
		RunRepo:      fx.runRepo,
		SigningRepo:  signing.NewPostgresRepository(fx.pool),
		AuditRepo:    audit.NewPostgresRepository(fx.pool),
		ArtifactRepo: artifact.NewPostgresRepository(fx.pool),
	})
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()

	body, err := json.Marshal(map[string]any{
		"outcome":  "fixup_no_changes",
		"branch":   branch,
		"base_sha": "2222222222222222222222222222222222222222",
	})
	if err != nil {
		t.Fatalf("marshal fixup_no_changes body: %v", err)
	}
	digest := sha256.Sum256(body)
	signature := ed25519.Sign(fx.signingPriv, digest[:])
	url := srv.URL + "/v0/runs/" + fx.runID.String() + "/pull-request?stage_id=" + stageID.String()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		t.Fatalf("build pull-request request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Fishhawk-Signature", hex.EncodeToString(signature))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("fixup_no_changes POST: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("fixup_no_changes status %d: %s", resp.StatusCode, raw)
	}
}

// TestE2E_Fixup_ReviewActionHintSurfacesAndOverride drives the
// review-action-hint + operator-override seam end to end (#777, #860): the
// audit-persistence → hint-compute → MCP-response and the MCP-input → HTTP →
// run-state-machine → audit layers in one test (cf. #618), which the
// per-function units can't express. An implement-review approve_with_concerns
// verdict in Postgres must surface as review_action_hint on
// fishhawk_get_run_status; once a fix-up pass spends the NORMAL budget the
// hint must NOT suppress (direction D) but report OverrideAvailable=true; the
// operator override (force_additional_pass=true) must be admitted and audited
// as forced; and at the hard ceiling fishhawk_fixup_stage must return the
// distinct fixup_ceiling_reached error. The ceiling assertion is the guard
// against a silently-drifted fixupCeiling mirror.
func TestE2E_Fixup_ReviewActionHintSurfacesAndOverride(t *testing.T) {
	t.Parallel()
	fx := newFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	auditRepo := audit.NewPostgresRepository(fx.pool)

	// 1. Implement stage parked at the review gate (a valid fix-up candidate).
	stage, err := fx.runRepo.CreateStage(ctx, runpkg.CreateStageParams{
		RunID:            fx.runID,
		Sequence:         1,
		Type:             runpkg.StageTypeImplement,
		ExecutorKind:     runpkg.ExecutorAgent,
		ExecutorRef:      "fishhawk/runner@v1",
		RequiresApproval: true,
	})
	if err != nil {
		t.Fatalf("CreateStage: %v", err)
	}
	parkAtGate(t, ctx, fx.runRepo, stage.ID)

	// 2. Record an implement-review approve_with_concerns verdict with two
	// concerns keyed to the stage.
	seedImplementReview(t, ctx, auditRepo, fx.runID, stage.ID,
		planreview.Concern{Severity: planreview.SeverityMedium, Category: "scope", Note: "guard the nil stage"},
		planreview.Concern{Severity: planreview.SeverityLow, Category: "style", Note: "rename the var"})

	session := connectMCPClient(t, ctx, fx.mcpBinary, fx.operatorTok, fx.url)

	// 3. fishhawk_get_run_status surfaces the hint: two concerns, full budget.
	hint := getReviewActionHint(t, ctx, session, fx.runID)
	if hint == nil {
		t.Fatalf("review_action_hint absent; want a populated hint with the recorded concerns")
	}
	if hint.Concerns != 2 {
		t.Errorf("review_action_hint.concerns = %d, want 2", hint.Concerns)
	}
	if hint.RemainingFixupBudget != 1 {
		t.Errorf("review_action_hint.remaining_fixup_budget = %d, want 1", hint.RemainingFixupBudget)
	}
	if !strings.Contains(hint.Message, "fishhawk_fixup_stage") {
		t.Errorf("review_action_hint.message should point at fishhawk_fixup_stage; got %q", hint.Message)
	}

	// #1024: the next_actions concern arm derives FROM the same hint
	// computation, so the two surfaces must agree on the remaining-budget
	// number before the fix-up pass.
	na := getNextActions(t, ctx, session, fx.runID)
	if na == nil || na.State != "implement_concerns_open" {
		t.Fatalf("next_actions = %+v, want state implement_concerns_open alongside the hint", na)
	}
	fixupAction := na.Actions[0]
	if fixupAction.Action != "fishhawk_fixup_stage" || fixupAction.Consumes != "fixup_budget" {
		t.Fatalf("actions[0] = %+v, want fishhawk_fixup_stage consuming fixup_budget below budget", fixupAction)
	}
	if want := fmt.Sprintf("%d normal fix-up pass(es) remain", hint.RemainingFixupBudget); !strings.Contains(fixupAction.Reason, want) {
		t.Errorf("next_actions fixup reason %q disagrees with review_action_hint remaining budget %d", fixupAction.Reason, hint.RemainingFixupBudget)
	}
	if fixupAction.Params["stage_id"] != stage.ID.String() {
		t.Errorf("fixup action params.stage_id = %q, want %s", fixupAction.Params["stage_id"], stage.ID)
	}

	// callFixup drives one fix-up through the real MCP binary; force toggles
	// the bounded operator override (#860). Re-parks the stage at the gate
	// first so only the budget/ceiling decision gates the pass.
	callFixup := func(force bool) *mcp.CallToolResult {
		t.Helper()
		// A prior fix-up leaves the stage in pending; re-park it at the gate
		// so only the budget/ceiling decision gates the pass. On the first
		// call the stage is already at the gate, so skip the (invalid) walk.
		if cur, err := fx.runRepo.GetStage(ctx, stage.ID); err != nil {
			t.Fatalf("GetStage: %v", err)
		} else if cur.State != runpkg.StageStateAwaitingApproval {
			parkAtGate(t, ctx, fx.runRepo, stage.ID)
		}
		args := map[string]any{
			"stage_id": stage.ID.String(),
			"concerns": []int{0},
			"reason":   "address the scope concern",
		}
		if force {
			args["force_additional_pass"] = true
		}
		res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "fishhawk_fixup_stage", Arguments: args})
		if err != nil {
			t.Fatalf("CallTool fishhawk_fixup_stage: %v", err)
		}
		return res
	}

	// 4. Spend the NORMAL fix-up budget via the real fix-up tool — one
	// stage_fixup_triggered entry lands in Postgres.
	if res := callFixup(false); res.IsError {
		t.Fatalf("first fix-up returned error: %s", toolContentString(t, res))
	}
	entries, err := auditRepo.ListForRunByCategory(ctx, fx.runID, server.CategoryStageFixupTriggered)
	if err != nil {
		t.Fatalf("ListForRunByCategory: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("stage_fixup_triggered entries = %d, want exactly 1", len(entries))
	}

	// 5. Direction D: the re-review lands a fresh concern AFTER the fix-up.
	// With the normal budget spent but the hard ceiling still open, the hint
	// must NOT suppress — it surfaces the exhaustion with OverrideAvailable.
	// Re-park the stage at its gate first (the shape the redispatched
	// fix-up's re-review leaves): the post-trigger `pending` interlude is a
	// dispatch state, not a concern state, and next_actions classifies it
	// as such.
	parkAtGate(t, ctx, fx.runRepo, stage.ID)
	seedImplementReview(t, ctx, auditRepo, fx.runID, stage.ID,
		planreview.Concern{Severity: planreview.SeverityMedium, Category: "scope", Note: "the re-review still sees drift"})
	hint = getReviewActionHint(t, ctx, session, fx.runID)
	if hint == nil {
		t.Fatalf("review_action_hint suppressed after budget spent; want it to surface with the override option (direction D)")
	}
	if hint.RemainingFixupBudget != 0 {
		t.Errorf("review_action_hint.remaining_fixup_budget = %d, want 0 (budget spent)", hint.RemainingFixupBudget)
	}
	if !hint.OverrideAvailable {
		t.Errorf("review_action_hint.override_available = false, want true (below the hard ceiling)")
	}

	// #1024 agreement, post-fix-up: with the normal budget spent and the
	// override open, next_actions must mirror the SAME hint state — the
	// forced fixup option plus merge-with-follow-up, no normal-budget pass.
	na = getNextActions(t, ctx, session, fx.runID)
	if na == nil || na.State != "implement_concerns_open" {
		t.Fatalf("post-fix-up next_actions = %+v, want state implement_concerns_open", na)
	}
	var sawForced, sawMergeFollowUp bool
	for _, a := range na.Actions {
		if a.Action == "fishhawk_fixup_stage" {
			if a.Params["force_additional_pass"] != "true" {
				t.Errorf("budget-spent fixup action must carry force_additional_pass=true; params = %v", a.Params)
			}
			sawForced = true
		}
		if a.Action == "merge_and_file_follow_up" {
			sawMergeFollowUp = true
		}
	}
	if !sawForced || !sawMergeFollowUp {
		t.Errorf("post-budget next_actions = %+v, want the forced-override fixup AND merge_and_file_follow_up (agreeing with override_available=%v)", na.Actions, hint.OverrideAvailable)
	}

	// 6. The operator override admits ONE pass beyond the budget, audited as
	// forced (#860).
	if res := callFixup(true); res.IsError {
		t.Fatalf("forced fix-up returned error: %s", toolContentString(t, res))
	}
	entries, err = auditRepo.ListForRunByCategory(ctx, fx.runID, server.CategoryStageFixupTriggered)
	if err != nil {
		t.Fatalf("ListForRunByCategory (post-override): %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("stage_fixup_triggered entries = %d, want 2 after the override", len(entries))
	}
	var forcedPayload struct {
		Forced bool `json:"forced"`
	}
	if err := json.Unmarshal(entries[len(entries)-1].Payload, &forcedPayload); err != nil {
		t.Fatalf("unmarshal forced payload: %v", err)
	}
	if !forcedPayload.Forced {
		t.Errorf("override fix-up audit forced = false, want true")
	}

	// 7. A third (forced) pass consumes the hard ceiling (3 total), then the
	// next attempt is refused with the DISTINCT fixup_ceiling_reached error —
	// the guard against a drifted fixupCeiling mirror.
	if res := callFixup(true); res.IsError {
		t.Fatalf("third fix-up returned error: %s", toolContentString(t, res))
	}
	ceil := callFixup(true)
	if !ceil.IsError {
		t.Fatalf("fix-up at the ceiling unexpectedly succeeded; want fixup_ceiling_reached")
	}
	if body := toolContentString(t, ceil); !strings.Contains(body, "fixup_ceiling_reached") {
		t.Errorf("ceiling fix-up error missing fixup_ceiling_reached code: %s", body)
	}
}

// TestE2E_Fixup_NoChangeRefundRestoresHintBudget drives the #1150 seam end to
// end: the MCP review-action hint must mirror the backend's no-change fix-up
// refund (#967). The per-layer units can't cover the seam (cf. #618) — it lives
// between the backend's refund accounting (handleFixupStage /
// fixupRefundedPasses, which widens MaxPasses so a refunded normal pass is
// admissible WITHOUT force_additional_pass) and the INDEPENDENT MCP surface
// (reviewActionHintFor, which before #1150 derived RemainingFixupBudget from the
// RAW stage_fixup_triggered count alone). Without the fix the operator saw
// remaining_budget=0 + a forced-override route after a verified no-op pass while
// the backend would actually admit a normal pass — the perceived wedge in run
// a4cfd41b.
//
// Flow: implement stage at the gate with an approve_with_concerns verdict → one
// real fix-up pass (spends the normal budget, one stage_fixup_triggered) → a
// {outcome:"fixup_no_changes"} /pull-request report (writes the fixup_no_changes
// audit entry the refund counts) → a fresh round-2 implement_reviewed concern
// after the fix-up boundary → assert get_run_status's review_action_hint reports
// RemainingFixupBudget==1 and OverrideAvailable==false, proving the surface
// agrees with the backend's admit-a-normal-pass decision rather than reporting a
// spent budget + forced override.
func TestE2E_Fixup_NoChangeRefundRestoresHintBudget(t *testing.T) {
	t.Parallel()
	fx := newFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	auditRepo := audit.NewPostgresRepository(fx.pool)

	// 1. Implement stage parked at the review gate (a valid fix-up candidate).
	stage, err := fx.runRepo.CreateStage(ctx, runpkg.CreateStageParams{
		RunID:            fx.runID,
		Sequence:         1,
		Type:             runpkg.StageTypeImplement,
		ExecutorKind:     runpkg.ExecutorAgent,
		ExecutorRef:      "fishhawk/runner@v1",
		RequiresApproval: true,
	})
	if err != nil {
		t.Fatalf("CreateStage: %v", err)
	}
	parkAtGate(t, ctx, fx.runRepo, stage.ID)

	// 2. Record an implement-review approve_with_concerns verdict keyed to the
	// stage — the round-1 concern routed back by the fix-up.
	seedImplementReview(t, ctx, auditRepo, fx.runID, stage.ID,
		planreview.Concern{Severity: planreview.SeverityMedium, Category: "scope", Note: "address the drift"})

	session := connectMCPClient(t, ctx, fx.mcpBinary, fx.operatorTok, fx.url)

	// 3. Spend the NORMAL fix-up budget via the real fix-up tool — one
	// stage_fixup_triggered entry lands in Postgres.
	res, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "fishhawk_fixup_stage",
		Arguments: map[string]any{
			"stage_id": stage.ID.String(),
			"concerns": []int{0},
			"reason":   "route the concern back onto the branch",
		},
	})
	if err != nil {
		t.Fatalf("CallTool fishhawk_fixup_stage: %v", err)
	}
	if res.IsError {
		t.Fatalf("fix-up tool returned error: %s", toolContentString(t, res))
	}

	// 4. The re-dispatch produced no commit — ship the
	// {outcome:"fixup_no_changes"} report through the real /pull-request
	// handler, which writes the fixup_no_changes audit entry the #967 refund
	// (and the #1150 hint mirror) count.
	branch := "fishhawk/run-" + fx.runID.String()[:8] + "/stage-" + stage.ID.String()[:8]
	reportFixupNoChangesViaBackend(t, ctx, fx, stage.ID, branch)

	// 5. The re-review of the fix-up head lands a fresh concern AFTER the
	// fix-up boundary (re-park the gate first, the shape the re-review leaves).
	// This both restores the implement review to 'complete' and supplies the
	// round-scoped concern the hint surfaces.
	parkAtGate(t, ctx, fx.runRepo, stage.ID)
	seedImplementReview(t, ctx, auditRepo, fx.runID, stage.ID,
		planreview.Concern{Severity: planreview.SeverityMedium, Category: "scope", Note: "the re-review still sees drift"})

	// 6. The hint mirrors the backend's refund: the no-change pass was refunded
	// against the NORMAL budget, so a normal route-back is restored —
	// RemainingFixupBudget==1 and OverrideAvailable==false, NOT remaining=0 +
	// forced override (the pre-#1150 wedge surface).
	hint := getReviewActionHint(t, ctx, session, fx.runID)
	if hint == nil {
		t.Fatalf("review_action_hint absent after the refunded no-change pass; want a populated hint")
	}
	if hint.RemainingFixupBudget != 1 {
		t.Errorf("review_action_hint.remaining_fixup_budget = %d, want 1 (the no-change pass was refunded against the normal budget — the surface must agree with the backend's admit-a-normal-pass decision)", hint.RemainingFixupBudget)
	}
	if hint.OverrideAvailable {
		t.Errorf("review_action_hint.override_available = true, want false (a normal pass is available after the refund — no forced override needed)")
	}
	if !strings.Contains(hint.Message, "fishhawk_fixup_stage") {
		t.Errorf("review_action_hint.message should point at fishhawk_fixup_stage; got %q", hint.Message)
	}

	// #1024 agreement: the next_actions concern arm derives FROM the same hint
	// value, so the two surfaces must agree — a below-budget normal fixup
	// (consuming fixup_budget), not a forced override.
	na := getNextActions(t, ctx, session, fx.runID)
	if na == nil || na.State != "implement_concerns_open" {
		t.Fatalf("next_actions = %+v, want state implement_concerns_open alongside the refunded hint", na)
	}
	fixupAction := na.Actions[0]
	if fixupAction.Action != "fishhawk_fixup_stage" || fixupAction.Consumes != "fixup_budget" {
		t.Fatalf("actions[0] = %+v, want a below-budget fishhawk_fixup_stage consuming fixup_budget", fixupAction)
	}
	if _, forced := fixupAction.Params["force_additional_pass"]; forced {
		t.Errorf("refunded-budget fixup action must NOT carry force_additional_pass; params = %v", fixupAction.Params)
	}
}

// TestE2E_Fixup_AwaitReviewWaitsForReReviewOfFixupHead drives the #894 seam
// end to end: fishhawk_await_review (and the get_run_status
// implement_review_status it shares) must NOT report the PRE-fix-up review as
// 'complete' once a fix-up re-opens the implement stage — it must wait for the
// re-review of the fix-up head. This crosses the HTTP audit endpoint →
// reviewStatusFor fix-up-boundary derivation → fishhawk_await_review /
// get_run_status seam (cf. #618), and is MANDATORY because the fix anchors on
// the real Postgres audit store's monotonic per-run Sequence: a fix-up entry
// written after the round-1 verdict always carries a HIGHER sequence, so the
// flooring drops the stale verdict. An in-process fake assigns sequences by
// append order and cannot fully vouch for that property.
//
// Flow: implement stage at the gate, round-1 implement_review_started +
// implement_reviewed(approve_with_concerns) in Postgres → a real
// fishhawk_fixup_stage call (writes stage_fixup_triggered at a higher
// sequence) → assert get_run_status.implement_review_status == 'pending' and
// fishhawk_await_review blocks to its timeout returning 'pending' (NOT an
// instant stale 'complete') → land a round-2 implement_reviewed(approve) →
// assert it resolves 'complete' carrying ONLY the round-2 verdict.
func TestE2E_Fixup_AwaitReviewWaitsForReReviewOfFixupHead(t *testing.T) {
	t.Parallel()
	fx := newFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	auditRepo := audit.NewPostgresRepository(fx.pool)

	// 1. Implement stage parked at the review gate (a valid fix-up candidate).
	stage, err := fx.runRepo.CreateStage(ctx, runpkg.CreateStageParams{
		RunID:            fx.runID,
		Sequence:         1,
		Type:             runpkg.StageTypeImplement,
		ExecutorKind:     runpkg.ExecutorAgent,
		ExecutorRef:      "fishhawk/runner@v1",
		RequiresApproval: true,
	})
	if err != nil {
		t.Fatalf("CreateStage: %v", err)
	}
	parkAtGate(t, ctx, fx.runRepo, stage.ID)

	// 2. Round 1: a review was dispatched (started proxy) and landed an
	// approve_with_concerns verdict. The started entry is what keeps the
	// post-fix-up status 'pending' (unfloored) rather than 'none'.
	seedImplementReviewStarted(t, ctx, auditRepo, fx.runID, stage.ID)
	seedImplementReview(t, ctx, auditRepo, fx.runID, stage.ID,
		planreview.Concern{Severity: planreview.SeverityMedium, Category: "scope", Note: "round-1 stale concern"})

	session := connectMCPClient(t, ctx, fx.mcpBinary, fx.operatorTok, fx.url)

	// Sanity: before any fix-up the implement review reads 'complete' with the
	// round-1 verdict — the pre-fix-up state the bug would wrongly preserve.
	if st := getImplementReviewStatus(t, ctx, session, fx.runID); st == nil || st.Status != "complete" {
		t.Fatalf("pre-fix-up implement_review_status = %+v, want complete", st)
	}

	// 3. Trigger a real fix-up through the MCP binary. This writes a
	// stage_fixup_triggered audit entry whose Postgres-assigned Sequence is
	// strictly higher than the round-1 implement_reviewed — the boundary the
	// fix floors the terminal-verdict reads to.
	res, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "fishhawk_fixup_stage",
		Arguments: map[string]any{
			"stage_id": stage.ID.String(),
			"concerns": []int{0},
			"reason":   "route the round-1 concern back onto the branch",
		},
	})
	if err != nil {
		t.Fatalf("CallTool fishhawk_fixup_stage: %v", err)
	}
	if res.IsError {
		t.Fatalf("fix-up tool returned error: %s", toolContentString(t, res))
	}

	// 4. get_run_status.implement_review_status now reads 'pending' — the
	// stale round-1 verdict is floored out and the re-review of the fix-up
	// head has not landed. Before the fix this read 'complete'.
	st := getImplementReviewStatus(t, ctx, session, fx.runID)
	if st == nil || st.Status != "pending" {
		t.Fatalf("post-fix-up implement_review_status = %+v, want pending (the stale verdict must not read complete)", st)
	}
	if len(st.Reviews) != 0 {
		t.Errorf("post-fix-up reviews = %+v, want empty while the re-review is in flight", st.Reviews)
	}

	// 5. fishhawk_await_review must BLOCK to its timeout and return 'pending'
	// rather than resolving instantly with the stale 'complete'. A short
	// timeout keeps the test fast; the assertion is that it waited ~timeout
	// (did not short-circuit) AND returned pending.
	const awaitTimeout = 2
	awaitStart := time.Now()
	awaitOut := callAwaitReview(t, ctx, session, fx.runID, awaitTimeout)
	elapsed := time.Since(awaitStart)
	if awaitOut.Status != "pending" {
		t.Fatalf("await_review status = %q, want pending (must not return the stale complete)", awaitOut.Status)
	}
	if elapsed < time.Duration(awaitTimeout)*time.Second/2 {
		t.Errorf("await_review returned after %s — it short-circuited instead of blocking on pending", elapsed)
	}

	// 6. Round 2: the re-review of the fix-up head lands a clean approve at a
	// sequence above the fix-up boundary.
	seedImplementReviewVerdict(t, ctx, auditRepo, fx.runID, stage.ID, planreview.ImplementReviewedPayload{
		ReviewerKind: "agent",
		Authority:    planreview.AuthorityAdvisory,
		Verdict:      planreview.VerdictApprove,
	})

	// 7. The status now resolves 'complete' carrying ONLY the round-2 verdict.
	st = getImplementReviewStatus(t, ctx, session, fx.runID)
	if st == nil || st.Status != "complete" {
		t.Fatalf("post-re-review implement_review_status = %+v, want complete", st)
	}
	if len(st.Reviews) != 1 {
		t.Fatalf("post-re-review reviews = %+v, want only the round-2 verdict", st.Reviews)
	}
	if st.Reviews[0].Verdict != "approve" {
		t.Errorf("post-re-review verdict = %q, want approve (round-2); the round-1 approve_with_concerns must be floored out", st.Reviews[0].Verdict)
	}

	// And await_review now returns 'complete' immediately with the round-2 verdict.
	finalOut := callAwaitReview(t, ctx, session, fx.runID, awaitTimeout)
	if finalOut.Status != "complete" {
		t.Errorf("final await_review status = %q, want complete", finalOut.Status)
	}
	if len(finalOut.Reviews) != 1 || finalOut.Reviews[0].Verdict != "approve" {
		t.Errorf("final await_review reviews = %+v, want only the round-2 approve verdict", finalOut.Reviews)
	}
}

// implementReviewStatus mirrors the MCP server's ReviewStatus output shape so
// the integration test can decode it off the get_run_status / await_review
// responses.
type implementReviewStatus struct {
	Stage   string `json:"stage"`
	Status  string `json:"status"`
	Reviews []struct {
		Verdict string `json:"verdict"`
	} `json:"reviews"`
}

// getImplementReviewStatus calls fishhawk_get_run_status and returns the
// decoded implement_review_status (nil when absent).
func getImplementReviewStatus(t *testing.T, ctx context.Context, session *mcp.ClientSession, runID uuid.UUID) *implementReviewStatus {
	t.Helper()
	result, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "fishhawk_get_run_status",
		Arguments: map[string]any{"run_id": runID.String()},
	})
	if err != nil {
		t.Fatalf("CallTool fishhawk_get_run_status: %v", err)
	}
	if result.IsError {
		t.Fatalf("get_run_status tool returned error: %s", toolContentString(t, result))
	}
	var out struct {
		ImplementReviewStatus *implementReviewStatus `json:"implement_review_status"`
	}
	decodeStructured(t, result, &out)
	return out.ImplementReviewStatus
}

// callAwaitReview calls fishhawk_await_review for the implement stage with the
// given timeout and returns the decoded output.
func callAwaitReview(t *testing.T, ctx context.Context, session *mcp.ClientSession, runID uuid.UUID, timeoutSeconds int) implementReviewStatus {
	t.Helper()
	result, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "fishhawk_await_review",
		Arguments: map[string]any{
			"run_id":          runID.String(),
			"stage":           "implement",
			"timeout_seconds": timeoutSeconds,
		},
	})
	if err != nil {
		t.Fatalf("CallTool fishhawk_await_review: %v", err)
	}
	if result.IsError {
		t.Fatalf("await_review tool returned error: %s", toolContentString(t, result))
	}
	var out implementReviewStatus
	decodeStructured(t, result, &out)
	return out
}

// seedImplementReviewStarted records an implement_review_started audit entry —
// the #600 proxy that keeps a not-yet-terminal review reading 'pending'
// (unfloored across the fix-up boundary, #894).
func seedImplementReviewStarted(t *testing.T, ctx context.Context, repo audit.Repository, runID, stageID uuid.UUID) {
	t.Helper()
	payload, err := json.Marshal(planreview.ReviewStartedPayload{
		ConfiguredAgents: 1,
		Authority:        planreview.AuthorityAdvisory,
	})
	if err != nil {
		t.Fatalf("marshal implement_review_started payload: %v", err)
	}
	kind := audit.ActorKind("agent")
	if _, err := repo.AppendChained(ctx, audit.ChainAppendParams{
		RunID:     runID,
		StageID:   &stageID,
		Timestamp: time.Now().UTC(),
		Category:  "implement_review_started",
		ActorKind: &kind,
		Payload:   payload,
	}); err != nil {
		t.Fatalf("AppendChained implement_review_started: %v", err)
	}
}

// seedImplementReviewVerdict records an implement_reviewed audit entry with an
// arbitrary verdict payload — used to land the round-2 re-review of the fix-up
// head at a sequence above the fix-up boundary.
func seedImplementReviewVerdict(t *testing.T, ctx context.Context, repo audit.Repository, runID, stageID uuid.UUID, p planreview.ImplementReviewedPayload) {
	t.Helper()
	payload, err := json.Marshal(p)
	if err != nil {
		t.Fatalf("marshal implement_reviewed payload: %v", err)
	}
	kind := audit.ActorKind("agent")
	if _, err := repo.AppendChained(ctx, audit.ChainAppendParams{
		RunID:     runID,
		StageID:   &stageID,
		Timestamp: time.Now().UTC(),
		Category:  "implement_reviewed",
		ActorKind: &kind,
		Payload:   payload,
	}); err != nil {
		t.Fatalf("AppendChained implement_reviewed (round 2): %v", err)
	}
}

// reviewActionHint mirrors the MCP server's ReviewActionHint output shape so
// the integration test can decode it off the get_run_status response.
type reviewActionHint struct {
	Concerns             int    `json:"concerns"`
	RemainingFixupBudget int    `json:"remaining_fixup_budget"`
	OverrideAvailable    bool   `json:"override_available"`
	Message              string `json:"message"`
	Source               string `json:"source"`
}

// getReviewActionHint calls fishhawk_get_run_status and returns the decoded
// review_action_hint (nil when absent).
func getReviewActionHint(t *testing.T, ctx context.Context, session *mcp.ClientSession, runID uuid.UUID) *reviewActionHint {
	t.Helper()
	result, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "fishhawk_get_run_status",
		Arguments: map[string]any{"run_id": runID.String()},
	})
	if err != nil {
		t.Fatalf("CallTool fishhawk_get_run_status: %v", err)
	}
	if result.IsError {
		t.Fatalf("get_run_status tool returned error: %s", toolContentString(t, result))
	}
	var out struct {
		ReviewActionHint *reviewActionHint `json:"review_action_hint"`
	}
	decodeStructured(t, result, &out)
	return out.ReviewActionHint
}

// walkToSucceeded walks a stage pending → dispatched → running →
// succeeded, the push_and_open_pr terminal shape for an implement stage
// that committed and opened the PR.
func walkToSucceeded(t *testing.T, ctx context.Context, repo runpkg.Repository, stageID uuid.UUID) {
	t.Helper()
	for _, to := range []runpkg.StageState{
		runpkg.StageStateDispatched,
		runpkg.StageStateRunning,
		runpkg.StageStateSucceeded,
	} {
		if _, err := repo.TransitionStage(ctx, stageID, to, nil); err != nil {
			t.Fatalf("TransitionStage → %s: %v", to, err)
		}
	}
}

// parkAtGate walks an implement stage pending → dispatched → running →
// awaiting_approval, the precondition for a fix-up. The stage may start
// in pending (fresh) or pending (just re-opened by a prior fix-up).
func parkAtGate(t *testing.T, ctx context.Context, repo runpkg.Repository, stageID uuid.UUID) {
	t.Helper()
	for _, to := range []runpkg.StageState{
		runpkg.StageStateDispatched,
		runpkg.StageStateRunning,
		runpkg.StageStateAwaitingApproval,
	} {
		if _, err := repo.TransitionStage(ctx, stageID, to, nil); err != nil {
			t.Fatalf("TransitionStage → %s: %v", to, err)
		}
	}
}

// seedImplementReview records an implement_reviewed audit entry with an
// approve_with_concerns verdict carrying the given concerns — the set
// the operator's fix-up indices address.
func seedImplementReview(t *testing.T, ctx context.Context, repo audit.Repository, runID, stageID uuid.UUID, concerns ...planreview.Concern) {
	t.Helper()
	payload, err := json.Marshal(planreview.ImplementReviewedPayload{
		ReviewerKind: "agent",
		Authority:    planreview.AuthorityAdvisory,
		Verdict:      planreview.VerdictApproveWithConcerns,
		Concerns:     concerns,
	})
	if err != nil {
		t.Fatalf("marshal implement_reviewed payload: %v", err)
	}
	kind := audit.ActorKind("agent")
	if _, err := repo.AppendChained(ctx, audit.ChainAppendParams{
		RunID:     runID,
		StageID:   &stageID,
		Timestamp: time.Now().UTC(),
		Category:  "implement_reviewed",
		ActorKind: &kind,
		Payload:   payload,
	}); err != nil {
		t.Fatalf("AppendChained implement_reviewed: %v", err)
	}
}

// getPromptRender fetches GET /v0/stages/{id}/prompt-render and returns
// the rendered prompt text. prompt-render needs no signature (unlike the
// runner-facing /prompt endpoint).
func getPromptRender(t *testing.T, ctx context.Context, baseURL string, stageID uuid.UUID) string {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		baseURL+"/v0/stages/"+stageID.String()+"/prompt-render", nil)
	if err != nil {
		t.Fatalf("build prompt-render request: %v", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("prompt-render request: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("prompt-render status %d: %s", resp.StatusCode, raw)
	}
	var out struct {
		Prompt string `json:"prompt"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode prompt-render response: %v", err)
	}
	return out.Prompt
}

// getPromptRenderScopeFiles fetches GET /v0/stages/{id}/prompt-render and
// returns the effective scope.files paths (the set the runner's #818
// created-out-of-scope gate diffs against), in order.
func getPromptRenderScopeFiles(t *testing.T, ctx context.Context, baseURL string, stageID uuid.UUID) []string {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		baseURL+"/v0/stages/"+stageID.String()+"/prompt-render", nil)
	if err != nil {
		t.Fatalf("build prompt-render request: %v", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("prompt-render request: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("prompt-render status %d: %s", resp.StatusCode, raw)
	}
	var out struct {
		ScopeFiles []struct {
			Path string `json:"path"`
		} `json:"scope_files"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode prompt-render response: %v", err)
	}
	paths := make([]string, 0, len(out.ScopeFiles))
	for _, f := range out.ScopeFiles {
		paths = append(paths, f.Path)
	}
	return paths
}

// decodeStructured marshals a tool result's StructuredContent and
// unmarshals it into dst, failing the test on any error.
func decodeStructured(t *testing.T, r *mcp.CallToolResult, dst any) {
	t.Helper()
	if r.StructuredContent == nil {
		t.Fatal("tool returned no StructuredContent")
	}
	raw, err := json.Marshal(r.StructuredContent)
	if err != nil {
		t.Fatalf("marshal structured content: %v", err)
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		t.Fatalf("decode structured output: %v", err)
	}
}

// TestE2E_Fixup_DuplicateFailureReportThenRefundedPass drives the full #968
// incident sequence AND the #1957 delivered-nothing refund across the MCP →
// server → run → orchestrator layers — the seam the per-layer units cannot
// cover (cf. #618):
//
//  1. a fix-up re-dispatch FAILS category-C and #788 recovery restores the run
//     to its review gate (implement succeeded, review awaiting_approval);
//  2. a DUPLICATE failure report for the same stage arrives. FailStage rejects
//     it (the stage is already recovered), and the fall-through Advance — which
//     in the incident stamped run 68e13183 succeeded with its gate open — must
//     leave the run RUNNING at its gate, with still exactly one recovery;
//  3. the re-review lands a fresh concern. The recovered category-C pass
//     delivered NOTHING to the PR branch, so under the operator-approved
//     delivered-nothing invariant (#1957) it REFUNDS against the normal budget:
//     the next pass is admitted WITHOUT force_additional_pass and re-parks the
//     review stage again (superseding the pre-#1957 forced-override path);
//  4. #3335: three delivered-nothing recoveries CREDIT the hard ceiling (bounded
//     by maxCeilingRefundCredits), so raw=3/refunds=3 admits a fourth pass rather
//     than hard-stopping — the run-26663b11 recovery the change unblocks; the
//     absolute cap (raw=6) is pinned separately by the cap tests.
func TestE2E_Fixup_DuplicateFailureReportThenRefundedPass(t *testing.T) {
	t.Parallel()
	fx := newFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	auditRepo := audit.NewPostgresRepository(fx.pool)

	if _, err := fx.runRepo.TransitionRun(ctx, fx.runID, runpkg.StateRunning); err != nil {
		t.Fatalf("TransitionRun → running: %v", err)
	}

	// push_and_open_pr shape: implement SUCCEEDED (PR open), separate
	// review stage holding the human gate.
	impl, err := fx.runRepo.CreateStage(ctx, runpkg.CreateStageParams{
		RunID:            fx.runID,
		Sequence:         1,
		Type:             runpkg.StageTypeImplement,
		ExecutorKind:     runpkg.ExecutorAgent,
		ExecutorRef:      "fishhawk/runner@v1",
		RequiresApproval: false,
	})
	if err != nil {
		t.Fatalf("CreateStage(implement): %v", err)
	}
	walkToSucceeded(t, ctx, fx.runRepo, impl.ID)

	review, err := fx.runRepo.CreateStage(ctx, runpkg.CreateStageParams{
		RunID:            fx.runID,
		Sequence:         2,
		Type:             runpkg.StageTypeReview,
		ExecutorKind:     runpkg.ExecutorAgent,
		ExecutorRef:      "fishhawk/runner@v1",
		RequiresApproval: true,
	})
	if err != nil {
		t.Fatalf("CreateStage(review): %v", err)
	}
	parkAtGate(t, ctx, fx.runRepo, review.ID)

	seedImplementReview(t, ctx, auditRepo, fx.runID, impl.ID,
		planreview.Concern{Severity: planreview.SeverityMedium, Category: "scope", Note: "address the drift"})

	// 1. Fix-up pass 1 through the real MCP binary, then the re-dispatch
	// fails its push step: #788 recovery restores the review gate.
	session := connectMCPClient(t, ctx, fx.mcpBinary, fx.operatorTok, fx.url)
	result, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "fishhawk_fixup_stage",
		Arguments: map[string]any{
			"stage_id": impl.ID.String(),
			"concerns": []int{0},
			"reason":   "address the scope concern on the open PR",
		},
	})
	if err != nil {
		t.Fatalf("CallTool fishhawk_fixup_stage: %v", err)
	}
	if result.IsError {
		t.Fatalf("fix-up tool returned error: %s", toolContentString(t, result))
	}
	shipPushFixupTraceViaBackend(t, ctx, fx, impl.ID)
	failPushPRViaBackend(t, ctx, fx, impl.ID)

	assertReviewGateRestored := func(step string) {
		t.Helper()
		curImpl, err := fx.runRepo.GetStage(ctx, impl.ID)
		if err != nil {
			t.Fatalf("%s: GetStage(implement): %v", step, err)
		}
		if curImpl.State != runpkg.StageStateSucceeded {
			t.Errorf("%s: implement state = %q, want succeeded", step, curImpl.State)
		}
		curReview, err := fx.runRepo.GetStage(ctx, review.ID)
		if err != nil {
			t.Fatalf("%s: GetStage(review): %v", step, err)
		}
		if curReview.State != runpkg.StageStateAwaitingApproval {
			t.Errorf("%s: review state = %q, want awaiting_approval", step, curReview.State)
		}
		curRun, err := fx.runRepo.GetRun(ctx, fx.runID)
		if err != nil {
			t.Fatalf("%s: GetRun: %v", step, err)
		}
		if curRun.State != runpkg.StateRunning {
			t.Errorf("%s: run state = %q, want running (never succeeded with the gate open)", step, curRun.State)
		}
	}
	assertReviewGateRestored("after recovery")

	// 2. The DUPLICATE failure report — the 68e13183 trigger. FailStage
	// rejects it (the stage already recovered to succeeded); the run must
	// stay running at its gate, not roll up succeeded.
	failPushPRViaBackend(t, ctx, fx, impl.ID)
	assertReviewGateRestored("after duplicate failure report")

	// The duplicate recovered nothing — still exactly one
	// stage_fixup_recovered entry.
	recovered, err := auditRepo.ListForRunByCategory(ctx, fx.runID, server.CategoryStageFixupRecovered)
	if err != nil {
		t.Fatalf("ListForRunByCategory(recovered): %v", err)
	}
	if len(recovered) != 1 {
		t.Errorf("stage_fixup_recovered entries = %d, want 1 (the duplicate must not recover again)", len(recovered))
	}

	// 3. The re-review lands a fresh concern. The recovered category-C pass
	// delivered NOTHING to the PR branch, so under the operator-approved
	// delivered-nothing invariant (#1957) it REFUNDS against the normal budget —
	// the next pass is admitted WITHOUT force_additional_pass (superseding the
	// pre-#1957 forced-override path this scenario used to require).
	seedImplementReview(t, ctx, auditRepo, fx.runID, impl.ID,
		planreview.Concern{Severity: planreview.SeverityMedium, Category: "scope", Note: "the re-review still sees drift"})

	// The MCP review_action_hint must AGREE with the backend's admit decision:
	// the delivered-nothing category-C recovery refunded the normal budget, so
	// the hint reports a remaining normal pass (RemainingFixupBudget=1,
	// OverrideAvailable=false) — NOT the pre-#1957 drift of 0/true that would
	// steer the operator at a needless force_additional_pass while the backend
	// admits the pass WITHOUT force. This is the exact #968 hint-vs-backend
	// disagreement class the infra-refund mirror closes.
	hintBeforeRefund := getReviewActionHint(t, ctx, session, fx.runID)
	if hintBeforeRefund == nil {
		t.Fatal("review_action_hint = nil before the refunded pass, want a populated hint agreeing with the backend")
	}
	if hintBeforeRefund.RemainingFixupBudget != 1 {
		t.Errorf("review_action_hint.remaining_fixup_budget = %d before the refunded pass, want 1 (the delivered-nothing category-C recovery is refunded, so the hint must agree with the backend admitting a normal pass without force)", hintBeforeRefund.RemainingFixupBudget)
	}
	if hintBeforeRefund.OverrideAvailable {
		t.Errorf("review_action_hint.override_available = true before the refunded pass, want false (a normal pass is available; no override is needed — the pre-#1957 drift surfaced 0/true here)")
	}

	refundedRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "fishhawk_fixup_stage",
		Arguments: map[string]any{
			"stage_id": impl.ID.String(),
			"concerns": []int{0},
			"reason":   "refunded normal pass after a delivered-nothing category-C recovery",
		},
	})
	if err != nil {
		t.Fatalf("CallTool refunded fishhawk_fixup_stage: %v", err)
	}
	if refundedRes.IsError {
		t.Fatalf("refunded fix-up refused — a delivered-nothing category-C recovery must refund the normal budget so the pass is admitted WITHOUT force (#1957): %s",
			toolContentString(t, refundedRes))
	}

	curImpl, err := fx.runRepo.GetStage(ctx, impl.ID)
	if err != nil {
		t.Fatalf("GetStage(implement) after refunded pass: %v", err)
	}
	if curImpl.State != runpkg.StageStatePending {
		t.Errorf("implement state after refunded pass = %q, want pending (re-opened)", curImpl.State)
	}
	curReview, err := fx.runRepo.GetStage(ctx, review.ID)
	if err != nil {
		t.Fatalf("GetStage(review) after refunded pass: %v", err)
	}
	if curReview.State != runpkg.StageStatePending {
		t.Errorf("review state after refunded pass = %q, want pending (re-parked, NOT stranded)", curReview.State)
	}

	// The refunded pass is durably audited: two stage_fixup_triggered entries,
	// the latest NOT forced (it rode the refunded normal budget, not an override)
	// and recording the refund + the re-parked review.
	triggered, err := auditRepo.ListForRunByCategory(ctx, fx.runID, server.CategoryStageFixupTriggered)
	if err != nil {
		t.Fatalf("ListForRunByCategory(triggered): %v", err)
	}
	if len(triggered) != 2 {
		t.Fatalf("stage_fixup_triggered entries = %d, want 2", len(triggered))
	}
	var refundedPayload struct {
		Forced                bool    `json:"forced"`
		RefundedPasses        float64 `json:"refunded_passes"`
		ReparkedReviewStageID string  `json:"reparked_review_stage_id"`
	}
	if err := json.Unmarshal(triggered[len(triggered)-1].Payload, &refundedPayload); err != nil {
		t.Fatalf("unmarshal refunded payload: %v", err)
	}
	if refundedPayload.Forced {
		t.Errorf("refunded fix-up audit forced = true, want false (admitted within the refunded normal budget, not an override)")
	}
	if refundedPayload.RefundedPasses != 1 {
		t.Errorf("refunded fix-up audit refunded_passes = %v, want 1 (the delivered-nothing category-C recovery is refunded)", refundedPayload.RefundedPasses)
	}
	if refundedPayload.ReparkedReviewStageID != review.ID.String() {
		t.Errorf("reparked_review_stage_id = %q, want %s", refundedPayload.ReparkedReviewStageID, review.ID)
	}

	// 4. The refund widens the NORMAL budget but NEVER the absolute ceiling: the
	// hard cap keeps counting RAW stage_fixup_triggered entries. Recover the
	// refunded pass (another delivered-nothing category-C), then drive raw
	// triggers to the ceiling of 3 — at which point even a forced pass is refused
	// fixup_ceiling_reached, proving no accumulation of refunds can extend the
	// raw-trigger loop bound.
	recoverCategoryC := func(step string) {
		t.Helper()
		shipPushFixupTraceViaBackend(t, ctx, fx, impl.ID)
		failPushPRViaBackend(t, ctx, fx, impl.ID)
		assertReviewGateRestored(step)
	}
	recoverCategoryC("after refunded pass recovery") // raw=2, refunds=2

	// Pass 3 (raw=3): still admitted without force — priorPasses(2) < refunded
	// budget(1+2). This is the last pass the raw ceiling permits.
	seedImplementReview(t, ctx, auditRepo, fx.runID, impl.ID,
		planreview.Concern{Severity: planreview.SeverityMedium, Category: "scope", Note: "still drifting"})
	thirdRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "fishhawk_fixup_stage",
		Arguments: map[string]any{
			"stage_id": impl.ID.String(),
			"concerns": []int{0},
			"reason":   "third refunded pass",
		},
	})
	if err != nil {
		t.Fatalf("CallTool third fishhawk_fixup_stage: %v", err)
	}
	if thirdRes.IsError {
		t.Fatalf("third refunded pass refused — two delivered-nothing recoveries must refund to admit the third raw trigger: %s",
			toolContentString(t, thirdRes))
	}
	recoverCategoryC("after third pass recovery") // raw=3, refunds=3

	// Pass 4: #3335 INVERTS the pre-change "refunds never extend the ceiling"
	// rule — three delivered-nothing recoveries now CREDIT the hard ceiling
	// (bounded by maxCeilingRefundCredits=3), so raw=3/refunds=3 leaves the
	// effective ceiling count at 0 and the fourth pass is ADMITTED. This is the
	// exact run-26663b11 recovery the change unblocks; the absolute cap (raw=6)
	// is pinned separately by the unit/e2e cap tests.
	seedImplementReview(t, ctx, auditRepo, fx.runID, impl.ID,
		planreview.Concern{Severity: planreview.SeverityMedium, Category: "scope", Note: "one drift too many"})

	// At raw=3/refunds=3 the credited ceiling leaves the route-back restored:
	// the hint agrees with the backend admitting a normal pass —
	// RemainingFixupBudget=1 and OverrideAvailable=false (a route-back, not an
	// override, and not a hard stop).
	hintAtCeiling := getReviewActionHint(t, ctx, session, fx.runID)
	if hintAtCeiling == nil {
		t.Fatal("review_action_hint = nil after three refunds, want a populated hint agreeing with the credited route-back")
	}
	if hintAtCeiling.RemainingFixupBudget != 1 {
		t.Errorf("review_action_hint.remaining_fixup_budget = %d after three refunds, want 1 (the ceiling is credited; the route-back is restored)", hintAtCeiling.RemainingFixupBudget)
	}
	if hintAtCeiling.OverrideAvailable {
		t.Errorf("review_action_hint.override_available = true, want false (a normal route-back is available, not an override)")
	}

	ceilingRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "fishhawk_fixup_stage",
		Arguments: map[string]any{
			"stage_id": impl.ID.String(),
			"concerns": []int{0},
			"reason":   "fourth pass — the credited ceiling admits it",
		},
	})
	if err != nil {
		t.Fatalf("CallTool fourth fishhawk_fixup_stage: %v", err)
	}
	if ceilingRes.IsError {
		t.Fatalf("fourth pass refused — three delivered-nothing recoveries must credit the ceiling and admit it (#3335): %s", toolContentString(t, ceilingRes))
	}

	triggeredFinal, err := auditRepo.ListForRunByCategory(ctx, fx.runID, server.CategoryStageFixupTriggered)
	if err != nil {
		t.Fatalf("ListForRunByCategory(triggered, final): %v", err)
	}
	if len(triggeredFinal) != 4 {
		t.Errorf("stage_fixup_triggered entries = %d, want 4 (the credited fourth pass writes a trigger)", len(triggeredFinal))
	}
}

// TestE2E_Fixup_TwoNoPushCategoryADeathsLeaveAThirdPassAvailable is the #3335
// DONE-MEANS vehicle, driving the exact run-26663b11 sequence across the MCP →
// server → run → audit layers: pass 1 PUSHES a commit (fixup_pushed, so the push
// veto keeps it consuming a ceiling slot), then TWO forced passes each DIE
// category-A having pushed nothing (each a stage_fixup_recovered/source_failure_
// category:A, the #3085 delivered-nothing shape). Under #3335 those two
// delivered-nothing deaths CREDIT the hard ceiling, so the FOURTH fixup call is
// ADMITTED (200, not 422 fixup_ceiling_reached) and its audit receipt reports the
// credited counts. Before the change the fourth pass hit the raw ceiling and the
// run stranded with verified defects and no pass left.
func TestE2E_Fixup_TwoNoPushCategoryADeathsLeaveAThirdPassAvailable(t *testing.T) {
	t.Parallel()
	fx := newFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	auditRepo := audit.NewPostgresRepository(fx.pool)
	if _, err := fx.runRepo.TransitionRun(ctx, fx.runID, runpkg.StateRunning); err != nil {
		t.Fatalf("TransitionRun → running: %v", err)
	}

	// push_and_open_pr shape: implement SUCCEEDED (PR open), separate review
	// stage holding the human gate.
	impl, err := fx.runRepo.CreateStage(ctx, runpkg.CreateStageParams{
		RunID: fx.runID, Sequence: 1, Type: runpkg.StageTypeImplement,
		ExecutorKind: runpkg.ExecutorAgent, ExecutorRef: "fishhawk/runner@v1", RequiresApproval: false,
	})
	if err != nil {
		t.Fatalf("CreateStage(implement): %v", err)
	}
	walkToSucceeded(t, ctx, fx.runRepo, impl.ID)
	review, err := fx.runRepo.CreateStage(ctx, runpkg.CreateStageParams{
		RunID: fx.runID, Sequence: 2, Type: runpkg.StageTypeReview,
		ExecutorKind: runpkg.ExecutorAgent, ExecutorRef: "fishhawk/runner@v1", RequiresApproval: true,
	})
	if err != nil {
		t.Fatalf("CreateStage(review): %v", err)
	}
	parkAtGate(t, ctx, fx.runRepo, review.ID)

	session := connectMCPClient(t, ctx, fx.mcpBinary, fx.operatorTok, fx.url)

	fixupCall := func(force bool, reason string) *mcp.CallToolResult {
		t.Helper()
		seedImplementReview(t, ctx, auditRepo, fx.runID, impl.ID,
			planreview.Concern{Severity: planreview.SeverityMedium, Category: "scope", Note: "still drifting"})
		args := map[string]any{"stage_id": impl.ID.String(), "concerns": []int{0}, "reason": reason}
		if force {
			args["force_additional_pass"] = true
		}
		res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "fishhawk_fixup_stage", Arguments: args})
		if err != nil {
			t.Fatalf("CallTool fishhawk_fixup_stage (%s): %v", reason, err)
		}
		return res
	}

	// restoreGate models the death+recovery / push aftermath: the fix-up re-opened
	// implement→pending and review→pending; put the run back in the
	// push_and_open_pr gate shape so the next pass is applicable.
	restoreGate := func() {
		walkToSucceeded(t, ctx, fx.runRepo, impl.ID)
		parkAtGate(t, ctx, fx.runRepo, review.ID)
	}

	// Pass 1: admitted, then PUSHES a commit — the push veto keeps it consuming a
	// ceiling slot (it delivered something).
	if res := fixupCall(false, "pass 1 lands a commit"); res.IsError {
		t.Fatalf("pass 1 refused: %s", toolContentString(t, res))
	}
	seedReportedHead(t, ctx, auditRepo, fx.runID, impl.ID, server.CategoryFixupPushed, "cafebabe01", time.Now().UTC())
	restoreGate()

	// Pass 2: forced (normal budget spent), then dies category-A having pushed
	// nothing — a #3085 delivered-nothing recovery that refunds AND credits.
	if res := fixupCall(true, "pass 2 forced"); res.IsError {
		t.Fatalf("pass 2 refused: %s", toolContentString(t, res))
	}
	seedFixupRecoveredCategory(t, ctx, auditRepo, fx.runID, impl.ID, "A")
	restoreGate()

	// Pass 3: forced, then dies category-A having pushed nothing.
	if res := fixupCall(true, "pass 3 forced"); res.IsError {
		t.Fatalf("pass 3 refused: %s", toolContentString(t, res))
	}
	seedFixupRecoveredCategory(t, ctx, auditRepo, fx.runID, impl.ID, "A")
	restoreGate()

	// Pass 4: raw=3, refunds=2 (the two category-A deaths; pass 1's push is
	// vetoed). The two delivered-nothing deaths CREDIT the ceiling, so effective
	// ceiling count = 3 - 2 = 1 < 3 -> ADMITTED (was fixup_ceiling_reached before
	// #3335). A no-op touch of server/fixup.go leaves this RED.
	fourth := fixupCall(true, "pass 4 — the credited ceiling admits it")
	if fourth.IsError {
		t.Fatalf("FOURTH pass refused — two no-push category-A deaths must credit the ceiling and leave a pass available (#3335): %s", toolContentString(t, fourth))
	}

	triggered, err := auditRepo.ListForRunByCategory(ctx, fx.runID, server.CategoryStageFixupTriggered)
	if err != nil {
		t.Fatalf("ListForRunByCategory(triggered): %v", err)
	}
	if len(triggered) != 4 {
		t.Fatalf("stage_fixup_triggered entries = %d, want 4", len(triggered))
	}
	var receipt struct {
		RefundedPasses        float64 `json:"refunded_passes"`
		CeilingRefundedPasses float64 `json:"ceiling_refunded_passes"`
	}
	if err := json.Unmarshal(triggered[len(triggered)-1].Payload, &receipt); err != nil {
		t.Fatalf("unmarshal fourth-pass receipt: %v", err)
	}
	if receipt.RefundedPasses != 2 {
		t.Errorf("fourth-pass refunded_passes = %v, want 2 (the two category-A deaths)", receipt.RefundedPasses)
	}
	if receipt.CeilingRefundedPasses != 2 {
		t.Errorf("fourth-pass ceiling_refunded_passes = %v, want 2 (the credited ceiling slots)", receipt.CeilingRefundedPasses)
	}
}

// --- E68.31 / #3081: the fix-up-recovery marker on the MCP wait/status surfaces ---

// fixupRecoveredView is the local decode-only mirror of the #3081 marker the
// MCP surfaces carry on a stage wait status. Hand-mirrored (as the sibling
// views in this file are) so a json-tag drift on either side fails HERE.
type fixupRecoveredView struct {
	SourceFailureReason   string `json:"source_failure_reason"`
	SourceFailureCategory string `json:"source_failure_category"`
	RestoredState         string `json:"restored_state"`
	RestoredReviewStageID string `json:"restored_review_stage_id"`
	DetailsAvailable      bool   `json:"details_available"`
	Message               string `json:"message"`
}

type stageWaitStatusView struct {
	Stage          string              `json:"stage"`
	Status         string              `json:"status"`
	FixupRecovered *fixupRecoveredView `json:"fixup_recovered"`
}

type awaitStageView struct {
	Status          string               `json:"status"`
	State           string               `json:"state"`
	Terminal        bool                 `json:"terminal"`
	Message         string               `json:"message"`
	StageWaitStatus *stageWaitStatusView `json:"stage_wait_status"`
}

type runStatusWaitView struct {
	ImplementStageWaitStatus *stageWaitStatusView `json:"implement_stage_wait_status"`
}

// driveFixupToPushGate sets a run up in the push_and_open_pr shape (implement
// SUCCEEDED, review parked at its gate), records an implement-review concern,
// triggers the fix-up through the REAL fishhawk-mcp binary, and ships the
// re-dispatched implement's push_fixup trace so the stage sits `running` behind
// the #794 forward gate — the exact point from which a /pull-request report
// decides whether the pass LANDED or was RECOVERED. Returns the two stage rows.
func driveFixupToPushGate(t *testing.T, ctx context.Context, fx *e2eFixture, session *mcp.ClientSession, auditRepo audit.Repository) (*runpkg.Stage, *runpkg.Stage) {
	t.Helper()
	if _, err := fx.runRepo.TransitionRun(ctx, fx.runID, runpkg.StateRunning); err != nil {
		t.Fatalf("TransitionRun → running: %v", err)
	}
	impl, err := fx.runRepo.CreateStage(ctx, runpkg.CreateStageParams{
		RunID: fx.runID, Sequence: 1, Type: runpkg.StageTypeImplement,
		ExecutorKind: runpkg.ExecutorAgent, ExecutorRef: "fishhawk/runner@v1",
	})
	if err != nil {
		t.Fatalf("CreateStage(implement): %v", err)
	}
	walkToSucceeded(t, ctx, fx.runRepo, impl.ID)

	review, err := fx.runRepo.CreateStage(ctx, runpkg.CreateStageParams{
		RunID: fx.runID, Sequence: 2, Type: runpkg.StageTypeReview,
		ExecutorKind: runpkg.ExecutorAgent, ExecutorRef: "fishhawk/runner@v1",
		RequiresApproval: true,
	})
	if err != nil {
		t.Fatalf("CreateStage(review): %v", err)
	}
	parkAtGate(t, ctx, fx.runRepo, review.ID)

	seedImplementReview(t, ctx, auditRepo, fx.runID, impl.ID,
		planreview.Concern{Severity: planreview.SeverityMedium, Category: "scope", Note: "address the drift"})

	result, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "fishhawk_fixup_stage",
		Arguments: map[string]any{
			"stage_id": impl.ID.String(),
			"concerns": []int{0},
			"reason":   "address the scope concern on the open PR",
		},
	})
	if err != nil {
		t.Fatalf("CallTool fishhawk_fixup_stage: %v", err)
	}
	if result.IsError {
		t.Fatalf("fix-up tool returned error: %s", toolContentString(t, result))
	}
	shipPushFixupTraceViaBackend(t, ctx, fx, impl.ID)
	return impl, review
}

// callAwaitStageImplement calls fishhawk_await_stage for the run's implement
// stage through the REAL MCP binary and decodes the response.
func callAwaitStageImplement(t *testing.T, ctx context.Context, session *mcp.ClientSession, runID uuid.UUID) awaitStageView {
	t.Helper()
	result, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "fishhawk_await_stage",
		Arguments: map[string]any{
			"run_id":          runID.String(),
			"stage":           "implement",
			"timeout_seconds": 30,
		},
	})
	if err != nil {
		t.Fatalf("CallTool fishhawk_await_stage: %v", err)
	}
	if result.IsError {
		t.Fatalf("fishhawk_await_stage returned error: %s", toolContentString(t, result))
	}
	var out awaitStageView
	decodeStructured(t, result, &out)
	return out
}

// callGetRunStatusWait calls fishhawk_get_run_status through the REAL MCP
// binary and decodes just the implement wait-status block.
func callGetRunStatusWait(t *testing.T, ctx context.Context, session *mcp.ClientSession, runID uuid.UUID) runStatusWaitView {
	t.Helper()
	result, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "fishhawk_get_run_status",
		Arguments: map[string]any{"run_id": runID.String()},
	})
	if err != nil {
		t.Fatalf("CallTool fishhawk_get_run_status: %v", err)
	}
	if result.IsError {
		t.Fatalf("fishhawk_get_run_status returned error: %s", toolContentString(t, result))
	}
	var out runStatusWaitView
	decodeStructured(t, result, &out)
	return out
}

// TestE2E_Fixup_RecoveredPassIsReportedOnTheWaitSurfaces is the executable form
// of #3081's done-means, and the seam per-layer units structurally cannot cover:
// backend recovery writer → Postgres audit chain → MCP audit probe → tool
// response. It drives a REAL fix-up → re-dispatch FAILURE → backend recovery
// through the real MCP binary against real Postgres, then asserts BOTH surfaces
// an operator acts on report the recovery rather than a bare `succeeded`.
//
// Without the change, both surfaces report `succeeded` / `terminal: true` and
// seedFixupRecoveredCategory appends a stage_fixup_recovered audit entry for the
// stage carrying source_failure_category — the #788 recovery record. Used here
// to drive the #3085 category-A (harness-death) delivered-nothing arm, which has
// no HTTP report path to shape it the way failPushPRViaBackend shapes the
// category-C one.
func seedFixupRecoveredCategory(t *testing.T, ctx context.Context, repo audit.Repository, runID, stageID uuid.UUID, category string) {
	t.Helper()
	payload, err := json.Marshal(map[string]any{
		"stage_id":                stageID.String(),
		"restored_state":          string(runpkg.StageStateSucceeded),
		"source_failure_category": category,
		"source_failure_reason":   "agent harness terminated without a result",
	})
	if err != nil {
		t.Fatalf("marshal stage_fixup_recovered payload: %v", err)
	}
	kind := audit.ActorSystem
	if _, err := repo.AppendChained(ctx, audit.ChainAppendParams{
		RunID:     runID,
		StageID:   &stageID,
		Timestamp: time.Now().UTC(),
		Category:  server.CategoryStageFixupRecovered,
		ActorKind: &kind,
		Payload:   payload,
	}); err != nil {
		t.Fatalf("AppendChained stage_fixup_recovered: %v", err)
	}
}

// seedFixupPushedEntry appends a fixup_pushed audit entry for the stage — the
// PUSH VETO signal (#3085). A pass that landed a commit delivered SOMETHING, so
// its window is never refunded however the pass later died.
func seedFixupPushedEntry(t *testing.T, ctx context.Context, repo audit.Repository, runID, stageID uuid.UUID) {
	t.Helper()
	payload, err := json.Marshal(map[string]any{
		"run_id":   runID.String(),
		"stage_id": stageID.String(),
		"head_sha": "cafebabecafebabecafebabecafebabecafebabe",
		"branch":   "fishhawk/run-x/stage-y",
	})
	if err != nil {
		t.Fatalf("marshal fixup_pushed payload: %v", err)
	}
	kind := audit.ActorSystem
	if _, err := repo.AppendChained(ctx, audit.ChainAppendParams{
		RunID:     runID,
		StageID:   &stageID,
		Timestamp: time.Now().UTC(),
		Category:  server.CategoryFixupPushed,
		ActorKind: &kind,
		Payload:   payload,
	}); err != nil {
		t.Fatalf("AppendChained fixup_pushed: %v", err)
	}
}

// seedCrashRefundFixture builds the push_and_open_pr shape (implement SUCCEEDED
// with the PR open, a separate review stage holding the gate), routes ONE real
// fix-up pass through the MCP binary, and returns the two stages plus the live
// session. The caller then seeds whatever delivered-nothing / push history the
// case needs and re-parks the gate.
func seedCrashRefundFixture(t *testing.T, ctx context.Context, fx *e2eFixture, auditRepo audit.Repository) (*runpkg.Stage, *runpkg.Stage, *mcp.ClientSession) {
	t.Helper()
	if _, err := fx.runRepo.TransitionRun(ctx, fx.runID, runpkg.StateRunning); err != nil {
		t.Fatalf("TransitionRun → running: %v", err)
	}
	impl, err := fx.runRepo.CreateStage(ctx, runpkg.CreateStageParams{
		RunID: fx.runID, Sequence: 1, Type: runpkg.StageTypeImplement,
		ExecutorKind: runpkg.ExecutorAgent, ExecutorRef: "fishhawk/runner@v1",
	})
	if err != nil {
		t.Fatalf("CreateStage(implement): %v", err)
	}
	walkToSucceeded(t, ctx, fx.runRepo, impl.ID)

	review, err := fx.runRepo.CreateStage(ctx, runpkg.CreateStageParams{
		RunID: fx.runID, Sequence: 2, Type: runpkg.StageTypeReview,
		ExecutorKind: runpkg.ExecutorAgent, ExecutorRef: "fishhawk/runner@v1",
		RequiresApproval: true,
	})
	if err != nil {
		t.Fatalf("CreateStage(review): %v", err)
	}
	parkAtGate(t, ctx, fx.runRepo, review.ID)

	seedImplementReview(t, ctx, auditRepo, fx.runID, impl.ID,
		planreview.Concern{Severity: planreview.SeverityMedium, Category: "scope", Note: "address the drift"})

	session := connectMCPClient(t, ctx, fx.mcpBinary, fx.operatorTok, fx.url)
	res, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "fishhawk_fixup_stage",
		Arguments: map[string]any{
			"stage_id": impl.ID.String(),
			"concerns": []int{0},
			"reason":   "pass 1",
		},
	})
	if err != nil {
		t.Fatalf("CallTool fishhawk_fixup_stage (pass 1): %v", err)
	}
	if res.IsError {
		t.Fatalf("pass 1 fix-up refused: %s", toolContentString(t, res))
	}
	return impl, review, session
}

// restoreReviewGate puts the stages back at the #788-recovered shape — implement
// SUCCEEDED, review parked at the gate — the state a recovery leaves behind and
// the precondition for the next fix-up.
func restoreReviewGate(t *testing.T, ctx context.Context, fx *e2eFixture, implID, reviewID uuid.UUID) {
	t.Helper()
	walkToSucceeded(t, ctx, fx.runRepo, implID)
	parkAtGate(t, ctx, fx.runRepo, reviewID)
}

// TestE2E_Fixup_CategoryACrashRefundAgreesAcrossHintAndBackend is the #3085
// cross-boundary pin. The change spans the audit store, the HTTP handler, the
// auto-drive service path and the MCP hint surface, and per-layer units pass
// while the seam breaks — so this drives the real MCP binary against a real
// Postgres with real audit history.
//
// One fix-up pass is triggered, then dies category-A in the harness having
// pushed NOTHING. The hint and the backend must AGREE: review_action_hint
// reports remaining_fixup_budget 1 / override_available false, AND
// fishhawk_fixup_stage succeeds WITHOUT force_additional_pass, with the second
// stage_fixup_triggered payload carrying refunded_passes 1 / forced false.
// Before this change the refund keyed only on category "C", so the crash matched
// no signal, the hint read 0/true, and the operator burned the override.
func TestE2E_Fixup_CategoryACrashRefundAgreesAcrossHintAndBackend(t *testing.T) {
	t.Parallel()
	fx := newFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	auditRepo := audit.NewPostgresRepository(fx.pool)
	impl, review, session := seedCrashRefundFixture(t, ctx, fx, auditRepo)

	// The pass dies category-A in the harness, pushing NOTHING, and is recovered
	// back to the review gate.
	seedFixupRecoveredCategory(t, ctx, auditRepo, fx.runID, impl.ID, "A")
	restoreReviewGate(t, ctx, fx, impl.ID, review.ID)

	// A fresh re-review round so the hint has a concern to point at.
	seedImplementReview(t, ctx, auditRepo, fx.runID, impl.ID,
		planreview.Concern{Severity: planreview.SeverityMedium, Category: "scope", Note: "the re-review still sees drift"})

	hint := getReviewActionHint(t, ctx, session, fx.runID)
	if hint == nil {
		t.Fatal("review_action_hint = nil, want a populated hint agreeing with the backend")
	}
	if hint.RemainingFixupBudget != 1 {
		t.Errorf("review_action_hint.remaining_fixup_budget = %d, want 1 (the category-A death delivered nothing, so it refunds)", hint.RemainingFixupBudget)
	}
	if hint.OverrideAvailable {
		t.Errorf("review_action_hint.override_available = true, want false (a normal pass is available; no override is needed)")
	}

	res, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "fishhawk_fixup_stage",
		Arguments: map[string]any{
			"stage_id": impl.ID.String(),
			"concerns": []int{0},
			"reason":   "refunded normal pass after a category-A harness death",
		},
	})
	if err != nil {
		t.Fatalf("CallTool refunded fishhawk_fixup_stage: %v", err)
	}
	if res.IsError {
		t.Fatalf("refunded fix-up refused — a category-A death that pushed nothing must refund the normal budget (#3085): %s",
			toolContentString(t, res))
	}

	triggered, err := auditRepo.ListForRunByCategory(ctx, fx.runID, server.CategoryStageFixupTriggered)
	if err != nil {
		t.Fatalf("ListForRunByCategory(triggered): %v", err)
	}
	if len(triggered) != 2 {
		t.Fatalf("stage_fixup_triggered entries = %d, want 2", len(triggered))
	}
	var payload struct {
		Forced         bool    `json:"forced"`
		RefundedPasses float64 `json:"refunded_passes"`
	}
	if err := json.Unmarshal(triggered[len(triggered)-1].Payload, &payload); err != nil {
		t.Fatalf("unmarshal refunded payload: %v", err)
	}
	if payload.Forced {
		t.Errorf("refunded fix-up audit forced = true, want false (admitted within the refunded normal budget)")
	}
	if payload.RefundedPasses != 1 {
		t.Errorf("refunded fix-up audit refunded_passes = %v, want 1", payload.RefundedPasses)
	}
}

// TestE2E_Fixup_PushedThenCrashedConsumesBudgetAndReportsCrashCount drives the
// PUSH VETO and the crashed_without_push 422 detail through the REAL MCP error
// path (#3085). A pass that landed a commit on the PR branch and THEN died
// category-A delivered SOMETHING, so it consumes budget: fishhawk_fixup_stage
// returns fixup_budget_exhausted, and the error details name
// crashed_without_push so an operator can see what they would be overriding.
func TestE2E_Fixup_PushedThenCrashedConsumesBudgetAndReportsCrashCount(t *testing.T) {
	t.Parallel()
	fx := newFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	auditRepo := audit.NewPostgresRepository(fx.pool)
	impl, review, session := seedCrashRefundFixture(t, ctx, fx, auditRepo)

	// The pass PUSHED a commit, then died category-A. The push veto applies.
	seedFixupPushedEntry(t, ctx, auditRepo, fx.runID, impl.ID)
	seedFixupRecoveredCategory(t, ctx, auditRepo, fx.runID, impl.ID, "A")
	restoreReviewGate(t, ctx, fx, impl.ID, review.ID)
	seedImplementReview(t, ctx, auditRepo, fx.runID, impl.ID,
		planreview.Concern{Severity: planreview.SeverityMedium, Category: "scope", Note: "still drifting"})

	res, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "fishhawk_fixup_stage",
		Arguments: map[string]any{
			"stage_id": impl.ID.String(),
			"concerns": []int{0},
			"reason":   "second pass after a pushed-then-crashed pass",
		},
	})
	if err != nil {
		t.Fatalf("CallTool fishhawk_fixup_stage: %v", err)
	}
	if !res.IsError {
		t.Fatalf("fix-up admitted — a pass that PUSHED delivered something and must CONSUME budget however it later died (#3085)")
	}
	body := toolContentString(t, res)
	if !strings.Contains(body, "fixup_budget_exhausted") {
		t.Errorf("tool error missing fixup_budget_exhausted: %s", body)
	}
	if !strings.Contains(body, "crashed_without_push") {
		t.Errorf("tool error details missing crashed_without_push (#3085): %s", body)
	}
	// The veto held: NO second trigger entry was recorded.
	triggered, err := auditRepo.ListForRunByCategory(ctx, fx.runID, server.CategoryStageFixupTriggered)
	if err != nil {
		t.Fatalf("ListForRunByCategory(triggered): %v", err)
	}
	if len(triggered) != 1 {
		t.Errorf("stage_fixup_triggered entries = %d, want 1 (the budget refused the second pass)", len(triggered))
	}
}

// are indistinguishable from a fix-up that landed a commit — the exact defect.
func TestE2E_Fixup_RecoveredPassIsReportedOnTheWaitSurfaces(t *testing.T) {
	t.Parallel()
	fx := newFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	auditRepo := audit.NewPostgresRepository(fx.pool)
	session := connectMCPClient(t, ctx, fx.mcpBinary, fx.operatorTok, fx.url)
	impl, review := driveFixupToPushGate(t, ctx, fx, session, auditRepo)

	// The re-dispatched implement FAILS its commit/push step — the backend
	// recovers the stage to its pre-fix-up good state and writes
	// stage_fixup_recovered.
	failPushPRViaBackend(t, ctx, fx, impl.ID)

	// Precondition: the stage really is back to `succeeded`, which is what makes
	// the bare status misleading.
	curImpl, err := fx.runRepo.GetStage(ctx, impl.ID)
	if err != nil {
		t.Fatalf("GetStage(implement): %v", err)
	}
	if curImpl.State != runpkg.StageStateSucceeded {
		t.Fatalf("implement state = %q, want succeeded (restored)", curImpl.State)
	}

	// Surface 1: fishhawk_await_stage.
	awaited := callAwaitStageImplement(t, ctx, session, fx.runID)
	if awaited.Status != "settled" || awaited.State != string(runpkg.StageStateSucceeded) {
		t.Fatalf("await_stage status/state = %q/%q, want settled/succeeded", awaited.Status, awaited.State)
	}
	if awaited.StageWaitStatus == nil || awaited.StageWaitStatus.FixupRecovered == nil {
		t.Fatalf("await_stage carried no fixup_recovered marker: %+v", awaited.StageWaitStatus)
	}
	rec := awaited.StageWaitStatus.FixupRecovered
	if rec.SourceFailureCategory != "C" {
		t.Errorf("await_stage source_failure_category = %q, want C", rec.SourceFailureCategory)
	}
	if !strings.Contains(rec.SourceFailureReason, "commit/push onto PR branch failed") {
		t.Errorf("await_stage source_failure_reason = %q, want the backend-recorded reason", rec.SourceFailureReason)
	}
	if rec.RestoredState != string(runpkg.StageStateSucceeded) {
		t.Errorf("await_stage restored_state = %q, want succeeded", rec.RestoredState)
	}
	if rec.RestoredReviewStageID != review.ID.String() {
		t.Errorf("await_stage restored_review_stage_id = %q, want %s", rec.RestoredReviewStageID, review.ID)
	}
	if !rec.DetailsAvailable {
		t.Error("await_stage details_available = false, want true for a well-formed recovery payload")
	}
	if awaited.Message == "" {
		t.Error("await_stage top-level message is empty; a recovered fix-up must not settle silently")
	}

	// Surface 2: fishhawk_get_run_status.
	status := callGetRunStatusWait(t, ctx, session, fx.runID)
	if status.ImplementStageWaitStatus == nil {
		t.Fatal("get_run_status carried no implement_stage_wait_status")
	}
	if status.ImplementStageWaitStatus.Status != "succeeded" {
		t.Errorf("get_run_status status = %q, want succeeded (the bucket vocabulary must NOT move)", status.ImplementStageWaitStatus.Status)
	}
	srec := status.ImplementStageWaitStatus.FixupRecovered
	if srec == nil {
		t.Fatalf("get_run_status carried no fixup_recovered marker: %+v", status.ImplementStageWaitStatus)
	}
	if srec.SourceFailureCategory != "C" {
		t.Errorf("get_run_status source_failure_category = %q, want C", srec.SourceFailureCategory)
	}
	if !strings.Contains(srec.SourceFailureReason, "commit/push onto PR branch failed") {
		t.Errorf("get_run_status source_failure_reason = %q", srec.SourceFailureReason)
	}
}

// TestE2E_Fixup_SucceededPassCarriesNoRecoveryMarker is the companion CONTROL
// on the SAME path: a fix-up that genuinely LANDS a commit must leave both
// surfaces byte-identical to today. Without it, a marker that fired
// unconditionally would pass the test above.
func TestE2E_Fixup_SucceededPassCarriesNoRecoveryMarker(t *testing.T) {
	t.Parallel()
	fx := newFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	auditRepo := audit.NewPostgresRepository(fx.pool)
	session := connectMCPClient(t, ctx, fx.mcpBinary, fx.operatorTok, fx.url)
	impl, _ := driveFixupToPushGate(t, ctx, fx, session, auditRepo)

	// The fix-up LANDS: the /pull-request report carries fixup_pushed, driving
	// the stage terminal with no recovery entry written.
	succeedFixupPushViaBackend(t, ctx, fx, impl.ID)

	recovered, err := auditRepo.ListForRunByCategory(ctx, fx.runID, server.CategoryStageFixupRecovered)
	if err != nil {
		t.Fatalf("ListForRunByCategory(recovered): %v", err)
	}
	if len(recovered) != 0 {
		t.Fatalf("stage_fixup_recovered entries = %d, want 0 for a fix-up that landed", len(recovered))
	}

	awaited := callAwaitStageImplement(t, ctx, session, fx.runID)
	if awaited.Status != "settled" {
		t.Fatalf("await_stage status = %q, want settled", awaited.Status)
	}
	if awaited.StageWaitStatus != nil && awaited.StageWaitStatus.FixupRecovered != nil {
		t.Errorf("await_stage carried a fixup_recovered marker for a fix-up that LANDED: %+v", awaited.StageWaitStatus.FixupRecovered)
	}
	if awaited.Message != "" {
		t.Errorf("await_stage message = %q, want empty on an ordinary settled response", awaited.Message)
	}

	status := callGetRunStatusWait(t, ctx, session, fx.runID)
	if status.ImplementStageWaitStatus != nil && status.ImplementStageWaitStatus.FixupRecovered != nil {
		t.Errorf("get_run_status carried a fixup_recovered marker for a fix-up that LANDED: %+v", status.ImplementStageWaitStatus.FixupRecovered)
	}
}

// TestE2E_Fixup_AcceptancePendingRefusesAndSurfacesRemedy is the #3116
// cross-boundary done-means, spanning concern store → run HTTP → MCP hint →
// next_actions classifier → the REAL fix-up endpoint. It seeds the exact
// topology the defect lives in — plan succeeded, implement SUCCEEDED, an
// acceptance stage NOT settled, a review stage NOT yet at its gate, and open
// implement-stage concerns in the durable store — then asserts AT ONE INSTANT
// that all three surfaces tell one story:
//
//	(a) next_actions recommends DISPATCHING ACCEPTANCE and offers NO
//	    fishhawk_fixup_stage (the classifier no longer names a refused verb);
//	(b) review_action_hint still reports the surviving remaining_fixup_budget
//	    and its message names dispatching acceptance first;
//	(c) a REAL fishhawk_fixup_stage call at that moment is refused
//	    fixup_not_applicable with a message naming the SAME remedy.
//
// Per-layer units pass while exactly this seam breaks (cf. #618): the
// classifier's mirror and the endpoint's predicate are in different packages,
// and the disagreement between them IS the bug.
func TestE2E_Fixup_AcceptancePendingRefusesAndSurfacesRemedy(t *testing.T) {
	t.Parallel()
	fx := newFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	auditRepo := audit.NewPostgresRepository(fx.pool)
	signingRepo := signing.NewPostgresRepository(fx.pool)
	concernRepo := concern.NewPostgresRepository(fx.pool)
	srv := server.New(server.Config{
		Addr:         "127.0.0.1:0",
		RunRepo:      fx.runRepo,
		AuditRepo:    auditRepo,
		SigningRepo:  signingRepo,
		ConcernRepo:  concernRepo,
		APITokenRepo: fx.apitokenRepo,
		GitHub:       githubclient.New(nil),
	})
	httpSrv := httptest.NewServer(srv.Handler())
	t.Cleanup(httpSrv.Close)

	mkStage := func(seq int, typ runpkg.StageType) *runpkg.Stage {
		t.Helper()
		st, err := fx.runRepo.CreateStage(ctx, runpkg.CreateStageParams{
			RunID:            fx.runID,
			Sequence:         seq,
			Type:             typ,
			ExecutorKind:     runpkg.ExecutorAgent,
			ExecutorRef:      "fishhawk/runner@v1",
			RequiresApproval: typ != runpkg.StageTypeAcceptance,
		})
		if err != nil {
			t.Fatalf("CreateStage %s: %v", typ, err)
		}
		return st
	}

	// The feature_change topology: acceptance ordered BEFORE review. Seeded BY
	// CONSTRUCTION — the plan and implement stages are walked to succeeded, the
	// acceptance and review stages are left in their creation state (pending), so
	// a counterfactual RED lands on a behavioral assertion, not on fixture setup.
	plan := mkStage(1, runpkg.StageTypePlan)
	walkToSucceeded(t, ctx, fx.runRepo, plan.ID)
	impl := mkStage(2, runpkg.StageTypeImplement)
	walkToSucceeded(t, ctx, fx.runRepo, impl.ID)
	mkStage(3, runpkg.StageTypeAcceptance)
	mkStage(4, runpkg.StageTypeReview)

	// The implement review landed approve_with_concerns, in BOTH the audit and
	// the durable store (the authoritative open set).
	seedImplementReview(t, ctx, auditRepo, fx.runID, impl.ID,
		planreview.Concern{Severity: planreview.SeverityMedium, Category: "scope", Note: "guard the nil stage"})
	if _, err := concernRepo.InsertRaised(ctx, concern.InsertRaisedParams{
		RunID:                fx.runID,
		StageID:              impl.ID,
		StageKind:            concern.StageKindImplement,
		ReviewerModel:        "claude-opus-4-8",
		OriginReviewSequence: 1,
		Concerns:             []concern.RaisedConcern{{Severity: "medium", Category: "scope", Note: "guard the nil stage"}},
	}); err != nil {
		t.Fatalf("InsertRaised: %v", err)
	}

	session := connectMCPClient(t, ctx, fx.mcpBinary, fx.operatorTok, httpSrv.URL)

	// (a) next_actions points at acceptance and offers NO fix-up verb.
	na := getNextActions(t, ctx, session, fx.runID)
	if na == nil || na.State != "implement_concerns_open_acceptance_pending" {
		t.Fatalf("next_actions = %+v, want state implement_concerns_open_acceptance_pending", na)
	}
	if len(na.Actions) == 0 {
		t.Fatal("next_actions carries zero actions")
	}
	// The first action must point at the ACCEPTANCE stage. Its exact shape is
	// runner-kind-dependent (dispatchOrPollActions offers fishhawk_dispatch_stage
	// on a local run and a poll on a github_actions one, which auto-dispatches);
	// this fixture's run carries the default kind, so the assertion is on WHICH
	// stage the action names, not on the verb. The unit-layer cases
	// (TestNextActions_GateClosedNeverOffersFixup,
	// TestGetRunStatus_NextActions_ConcernsOpenAcceptancePending) pin the
	// local-run fishhawk_dispatch_stage(stage=acceptance) shape exactly.
	if first := na.Actions[0]; first.Params["stage"] != "acceptance" && !strings.Contains(first.Reason, "acceptance stage") {
		t.Errorf("first action = %+v, want one naming the acceptance stage", first)
	}
	var sawDefer bool
	for _, a := range na.Actions {
		if a.Action == "fishhawk_fixup_stage" {
			t.Errorf("next_actions offers fishhawk_fixup_stage while the endpoint refuses it — the #3116 defect: %+v", a)
		}
		if a.Action == "fishhawk_defer_concern" {
			sawDefer = true
		}
	}
	if !sawDefer {
		t.Errorf("next_actions dropped fishhawk_defer_concern, which is legal now and spends no fix-up budget: %+v", na.Actions)
	}

	// (b) The hint reports the SURVIVING budget and names the ordering remedy.
	hint := getReviewActionHint(t, ctx, session, fx.runID)
	if hint == nil {
		t.Fatal("review_action_hint absent; the budget must still be reported while the gate is closed")
	}
	if hint.RemainingFixupBudget != 1 {
		t.Errorf("review_action_hint.remaining_fixup_budget = %d, want 1 — waiting for acceptance must not consume budget", hint.RemainingFixupBudget)
	}
	if !strings.Contains(hint.Message, "dispatch acceptance first") {
		t.Errorf("review_action_hint.message does not name the ordering remedy: %q", hint.Message)
	}

	// (c) The REAL endpoint refuses at that same moment, naming the same remedy.
	res, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "fishhawk_fixup_stage",
		Arguments: map[string]any{
			"stage_id": impl.ID.String(),
			"reason":   "route the scope concern back",
			"concerns": []int{0},
		},
	})
	if err != nil {
		t.Fatalf("CallTool fishhawk_fixup_stage: %v", err)
	}
	if !res.IsError {
		t.Fatal("fishhawk_fixup_stage SUCCEEDED while the review gate is closed; the endpoint must refuse fixup_not_applicable")
	}
	refusal := toolContentString(t, res)
	if !strings.Contains(refusal, "fixup_not_applicable") {
		t.Errorf("refusal does not carry the fixup_not_applicable code: %s", refusal)
	}
	if !strings.Contains(refusal, "acceptance stage") || !strings.Contains(refusal, "Dispatch the acceptance stage") {
		t.Errorf("refusal does not name the same remedy the surfaces do: %s", refusal)
	}
}

// fixupConcernNote returns a distinct single-line note of exactly n bytes.
func fixupConcernNote(i, n int) string {
	head := fmt.Sprintf("routed concern %02d: ", i)
	return head + strings.Repeat("y", n-len(head))
}

// newConcernFixupServer wires a backend over real Postgres with the durable
// concern store, parks an implement stage at its gate, and seeds count raised
// implement-review concerns with n-byte single-line notes.
func newConcernFixupServer(t *testing.T, ctx context.Context, fx *e2eFixture, count, n int, configure ...func(*server.Config)) (*httptest.Server, audit.Repository, concern.Repository, *runpkg.Stage, []*concern.Concern) {
	t.Helper()
	auditRepo := audit.NewPostgresRepository(fx.pool)
	concernRepo := concern.NewPostgresRepository(fx.pool)
	cfg := server.Config{
		Addr:         "127.0.0.1:0",
		RunRepo:      fx.runRepo,
		AuditRepo:    auditRepo,
		SigningRepo:  signing.NewPostgresRepository(fx.pool),
		ConcernRepo:  concernRepo,
		APITokenRepo: fx.apitokenRepo,
		GitHub:       githubclient.New(nil),
	}
	for _, apply := range configure {
		apply(&cfg)
	}
	httpSrv := httptest.NewServer(server.New(cfg).Handler())
	t.Cleanup(httpSrv.Close)

	stage, err := fx.runRepo.CreateStage(ctx, runpkg.CreateStageParams{
		RunID:            fx.runID,
		Sequence:         1,
		Type:             runpkg.StageTypeImplement,
		ExecutorKind:     runpkg.ExecutorAgent,
		ExecutorRef:      "fishhawk/runner@v1",
		RequiresApproval: true,
	})
	if err != nil {
		t.Fatalf("CreateStage: %v", err)
	}
	parkAtGate(t, ctx, fx.runRepo, stage.ID)

	raised := make([]concern.RaisedConcern, 0, count)
	for i := 0; i < count; i++ {
		raised = append(raised, concern.RaisedConcern{Severity: "medium", Category: "scope", Note: fixupConcernNote(i, n)})
	}
	rows, err := concernRepo.InsertRaised(ctx, concern.InsertRaisedParams{
		RunID:                fx.runID,
		StageID:              stage.ID,
		StageKind:            concern.StageKindImplement,
		ReviewerModel:        "claude-opus-4-8",
		OriginReviewSequence: 1,
		Concerns:             raised,
	})
	if err != nil || len(rows) != count {
		t.Fatalf("InsertRaised: rows=%d err=%v", len(rows), err)
	}
	return httpSrv, auditRepo, concernRepo, stage, rows
}

// TestE2E_Fixup_EveryRoutedConcernReachesPrompt is the #4284 done-means fixture
// across MCP tool → handler → audit payload → resolver → renderer: 6 concerns
// with 3000-byte notes plus a 3500-byte operator_concern (with
// operator_evidence) are routed through the REAL fishhawk-mcp binary, and the
// served prompt's "### Fix-up concerns" block names ALL 7 concern ids (the
// minted operator id read back from the trigger payload), each id beside its
// summary line, and the operator_concern in full. Before #4284 the shared
// 4000-byte block dropped every concern after the operator's.
func TestE2E_Fixup_EveryRoutedConcernReachesPrompt(t *testing.T) {
	t.Parallel()
	fx := newFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	httpSrv, auditRepo, _, stage, rows := newConcernFixupServer(t, ctx, fx, 6, 3000)

	ids := make([]any, 0, len(rows))
	for _, r := range rows {
		ids = append(ids, r.ID.String())
	}
	operatorConcern := "OPERATOR LIVENESS STEER: " + strings.Repeat("z", 3500-len("OPERATOR LIVENESS STEER: "))
	session := connectMCPClient(t, ctx, fx.mcpBinary, fx.operatorTok, httpSrv.URL)
	result, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "fishhawk_fixup_stage",
		Arguments: map[string]any{
			"stage_id":          stage.ID.String(),
			"concern_ids":       ids,
			"operator_concern":  operatorConcern,
			"operator_evidence": "operator reproduced the liveness hang locally",
			"reason":            "route every concern",
		},
	})
	if err != nil {
		t.Fatalf("CallTool fishhawk_fixup_stage: %v", err)
	}
	if result.IsError {
		t.Fatalf("fix-up tool returned error: %s", toolContentString(t, result))
	}

	entries, err := auditRepo.ListForRunByCategory(ctx, fx.runID, server.CategoryStageFixupTriggered)
	if err != nil || len(entries) != 1 {
		t.Fatalf("stage_fixup_triggered entries = %d (err %v), want 1", len(entries), err)
	}
	var payload struct {
		ConcernIDs             []string `json:"concern_ids"`
		OperatorConcernID      string   `json:"operator_concern_id"`
		ConcernBodiesTruncated bool     `json:"concern_bodies_truncated"`
		TruncatedConcernIDs    []string `json:"truncated_concern_ids"`
	}
	if err := json.Unmarshal(entries[0].Payload, &payload); err != nil {
		t.Fatalf("decode trigger payload: %v", err)
	}
	if len(payload.ConcernIDs) != 7 || payload.OperatorConcernID == "" || payload.ConcernIDs[6] != payload.OperatorConcernID {
		t.Fatalf("trigger concern_ids = %v operator_concern_id = %q, want 6 routed + the minted operator id last", payload.ConcernIDs, payload.OperatorConcernID)
	}
	if !payload.ConcernBodiesTruncated || len(payload.TruncatedConcernIDs) != 6 {
		t.Errorf("concern_bodies_truncated = %v truncated_concern_ids = %v, want true and the 6 reviewer ids", payload.ConcernBodiesTruncated, payload.TruncatedConcernIDs)
	}

	rendered := getPromptRender(t, ctx, httpSrv.URL, stage.ID)
	start := strings.Index(rendered, "### Fix-up concerns")
	if start < 0 {
		t.Fatalf("rendered prompt has no ### Fix-up concerns block:\n%s", rendered)
	}
	block := rendered[start:]
	if end := strings.Index(block[len("### Fix-up concerns"):], "\n### "); end >= 0 {
		block = block[:len("### Fix-up concerns")+end]
	}
	for i, r := range rows {
		want := "(concern " + r.ID.String() + ") [medium/scope] " + fixupConcernNote(i, 3000)[:300]
		if !strings.Contains(block, want) {
			t.Errorf("fix-up block missing concern %d's id + summary line %q", i, want[:80])
		}
	}
	wantOperator := "(concern " + payload.OperatorConcernID + ") [high/operator] " + operatorConcern + "\n"
	if !strings.Contains(block, wantOperator) {
		t.Errorf("fix-up block missing the minted operator concern id or its full text")
	}
	if strings.Contains(block, "remaining concerns truncated") {
		t.Errorf("fix-up block still carries the pre-#4284 tail-drop marker")
	}
}

// TestE2E_Fixup_ConcernsOverflowRefused (#4284): 40 routed concerns whose
// summary lines alone exceed the fix-up prompt's concern block are refused
// through the REAL fishhawk-mcp binary with a tool error naming
// fixup_concerns_overflow, and every seeded row is still `raised` — a concern
// the agent would not see is never marked addressed_pending.
func TestE2E_Fixup_ConcernsOverflowRefused(t *testing.T) {
	t.Parallel()
	fx := newFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	httpSrv, auditRepo, concernRepo, stage, rows := newConcernFixupServer(t, ctx, fx, 40, 450)

	ids := make([]any, 0, len(rows))
	for _, r := range rows {
		ids = append(ids, r.ID.String())
	}
	session := connectMCPClient(t, ctx, fx.mcpBinary, fx.operatorTok, httpSrv.URL)
	result, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "fishhawk_fixup_stage",
		Arguments: map[string]any{
			"stage_id":    stage.ID.String(),
			"concern_ids": ids,
			"reason":      "route all forty",
		},
	})
	if err != nil {
		t.Fatalf("CallTool fishhawk_fixup_stage: %v", err)
	}
	if !result.IsError {
		t.Fatalf("over-budget fix-up unexpectedly succeeded; want fixup_concerns_overflow")
	}
	if body := toolContentString(t, result); !strings.Contains(body, "fixup_concerns_overflow") {
		t.Errorf("tool error missing fixup_concerns_overflow: %s", body)
	}

	after, err := concernRepo.ListByRun(ctx, fx.runID)
	if err != nil {
		t.Fatalf("ListByRun: %v", err)
	}
	if len(after) != len(rows) {
		t.Fatalf("concern rows = %d, want %d (no operator concern minted)", len(after), len(rows))
	}
	for _, r := range after {
		if r.State != concern.StateRaised {
			t.Errorf("concern %s state = %q, want raised", r.ID, r.State)
		}
	}
	entries, err := auditRepo.ListForRunByCategory(ctx, fx.runID, server.CategoryStageFixupTriggered)
	if err != nil || len(entries) != 0 {
		t.Errorf("stage_fixup_triggered entries = %d (err %v), want 0", len(entries), err)
	}
}

// TestE2E_Fixup_InfraParkedAcceptanceAdmitsFixup drives #5249 across the real
// fishhawk-mcp binary → HTTP fix-up handler → run admission → Postgres repo →
// audit chain: a push_and_open_pr run whose acceptance stage is parked
// failed/category C (#4356) while review is still pending. next_actions from
// BOTH fishhawk_get_run_status and fishhawk_drive_run's acceptance_stage_failed
// stop offer retry → fishhawk_fixup_stage → cancel; the review_action_hint
// carries no "fix-up gate is not open yet" NOTE; the real fix-up is admitted
// and the rows read back from Postgres show implement / acceptance / review
// pending with acceptance's failure metadata cleared. The category-A variant
// offers no fix-up, keeps the NOTE, and the server refuses. This is the
// KEEP-IN-SYNC cross-check between run.findOpenReviewStage branch (e),
// next_actions' acceptanceParkFixupAction and review_action_hint's exemption.
func TestE2E_Fixup_InfraParkedAcceptanceAdmitsFixup(t *testing.T) {
	t.Parallel()
	fx := newFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	auditRepo := audit.NewPostgresRepository(fx.pool)
	session := connectMCPClient(t, ctx, fx.mcpBinary, fx.operatorTok, fx.url)

	seed := func(cat runpkg.FailureCategory) (runID uuid.UUID, impl, acc, review *runpkg.Stage) {
		t.Helper()
		r, err := fx.runRepo.CreateRun(ctx, runpkg.CreateRunParams{
			Repo: "kuhlman-labs/fishhawk", WorkflowID: "feature_change", WorkflowSHA: "deadbeef",
			TriggerSource: runpkg.TriggerCLI, RunnerKind: runpkg.RunnerKindLocal,
		})
		if err != nil {
			t.Fatalf("CreateRun: %v", err)
		}
		if _, err := fx.runRepo.TransitionRun(ctx, r.ID, runpkg.StateRunning); err != nil {
			t.Fatalf("run → running: %v", err)
		}
		mk := func(seq int, typ runpkg.StageType) *runpkg.Stage {
			st, err := fx.runRepo.CreateStage(ctx, runpkg.CreateStageParams{
				RunID: r.ID, Sequence: seq, Type: typ, ExecutorKind: runpkg.ExecutorAgent, ExecutorRef: "fishhawk/runner@v1",
			})
			if err != nil {
				t.Fatalf("CreateStage(%s): %v", typ, err)
			}
			return st
		}
		plan := mk(1, runpkg.StageTypePlan)
		walkToSucceeded(t, ctx, fx.runRepo, plan.ID)
		impl = mk(2, runpkg.StageTypeImplement)
		walkToSucceeded(t, ctx, fx.runRepo, impl.ID)
		acc = mk(3, runpkg.StageTypeAcceptance)
		review = mk(4, runpkg.StageTypeReview)
		for _, to := range []runpkg.StageState{runpkg.StageStateDispatched, runpkg.StageStateRunning} {
			if _, err := fx.runRepo.TransitionStage(ctx, acc.ID, to, nil); err != nil {
				t.Fatalf("acceptance → %s: %v", to, err)
			}
		}
		reason := "acceptance_preview_provision_failed"
		c := cat
		if _, err := fx.runRepo.TransitionStage(ctx, acc.ID, runpkg.StageStateFailed, &runpkg.StageCompletion{FailureCategory: &c, FailureReason: &reason}); err != nil {
			t.Fatalf("acceptance → failed/%s: %v", cat, err)
		}
		// An open implement concern so review_action_hint renders (K2).
		seedImplementReview(t, ctx, auditRepo, r.ID, impl.ID,
			planreview.Concern{Severity: planreview.SeverityMedium, Category: "correctness", Note: "the preview server does not boot"})
		return r.ID, impl, acc, review
	}
	statusActions := func(runID uuid.UUID) []string {
		t.Helper()
		res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "fishhawk_get_run_status", Arguments: map[string]any{"run_id": runID.String()}})
		if err != nil || res.IsError {
			t.Fatalf("get_run_status: %v %s", err, toolContentString(t, res))
		}
		var out struct {
			NextActions struct {
				Actions []struct {
					Action string            `json:"action"`
					Params map[string]string `json:"params"`
				} `json:"actions"`
			} `json:"next_actions"`
		}
		decodeStructured(t, res, &out)
		var names []string
		for _, a := range out.NextActions.Actions {
			names = append(names, a.Action+":"+a.Params["stage_id"]+a.Params["run_id"])
		}
		return names
	}
	driveActions := func(runID uuid.UUID) (string, []string) {
		t.Helper()
		// A stub runner binary: the drive stops at the acceptance park
		// before any spawn, so it is resolved but never executed.
		stub := filepath.Join(t.TempDir(), "fishhawk-runner")
		if err := os.WriteFile(stub, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
			t.Fatalf("write stub runner: %v", err)
		}
		res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "fishhawk_drive_run", Arguments: map[string]any{
			"run_id": runID.String(), "working_dir": t.TempDir(), "github_repo": "kuhlman-labs/fishhawk", "base_branch": "main", "max_minutes": 1,
			"runner_binary": stub,
		}})
		if err != nil || res.IsError {
			t.Fatalf("drive_run: %v %s", err, toolContentString(t, res))
		}
		var out struct {
			StoppedReason string `json:"stopped_reason"`
			NextActions   *struct {
				Actions []struct {
					Action string            `json:"action"`
					Params map[string]string `json:"params"`
				} `json:"actions"`
			} `json:"next_actions"`
		}
		decodeStructured(t, res, &out)
		var names []string
		if out.NextActions != nil {
			for _, a := range out.NextActions.Actions {
				names = append(names, a.Action+":"+a.Params["stage_id"]+a.Params["run_id"])
			}
		}
		return out.StoppedReason, names
	}
	const gateNote = "fix-up gate is not open yet"

	// --- Category C: the fix-up is offered and admitted. ---
	runID, impl, acc, review := seed(runpkg.FailureC)
	want := []string{
		"fishhawk_retry_stage:" + acc.ID.String(),
		"fishhawk_fixup_stage:" + impl.ID.String(),
		"fishhawk_cancel_run:" + runID.String(),
	}
	if got := statusActions(runID); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("get_run_status next_actions = %v, want %v", got, want)
	}
	// K1: the drive_run call site passes its stages.
	if reason, got := driveActions(runID); reason != "acceptance_stage_failed" || strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("drive_run stop = %q next_actions = %v, want acceptance_stage_failed %v", reason, got, want)
	}
	// K2: no contradictory gate NOTE where the fix-up is offered.
	if hint := getReviewActionHint(t, ctx, session, runID); hint == nil || strings.Contains(hint.Message, gateNote) {
		t.Errorf("review_action_hint = %+v, want a hint WITHOUT %q on the C park", hint, gateNote)
	}
	res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "fishhawk_fixup_stage", Arguments: map[string]any{
		"stage_id": impl.ID.String(), "operator_concern": "make the preview server boot", "reason": "#5249 C park",
	}})
	if err != nil || res.IsError {
		t.Fatalf("fishhawk_fixup_stage over the C park: %v %s", err, toolContentString(t, res))
	}
	for _, c := range []struct {
		id   uuid.UUID
		name string
	}{{impl.ID, "implement"}, {acc.ID, "acceptance"}, {review.ID, "review"}} {
		st, err := fx.runRepo.GetStage(ctx, c.id)
		if err != nil {
			t.Fatalf("GetStage(%s): %v", c.name, err)
		}
		if st.State != runpkg.StageStatePending {
			t.Errorf("%s = %q, want pending", c.name, st.State)
		}
		if c.name == "acceptance" && (st.FailureCategory != nil || st.FailureReason != nil) {
			t.Errorf("acceptance failure metadata not cleared: cat=%v reason=%v", st.FailureCategory, st.FailureReason)
		}
	}
	entries, err := auditRepo.ListForRunByCategory(ctx, runID, server.CategoryStageFixupTriggered)
	if err != nil || len(entries) != 1 {
		t.Fatalf("stage_fixup_triggered entries = %d (%v), want 1", len(entries), err)
	}
	var trig struct {
		From     string `json:"acceptance_reparked_from"`
		AccID    string `json:"reparked_acceptance_stage_id"`
		ReviewID string `json:"reparked_review_stage_id"`
	}
	if err := json.Unmarshal(entries[0].Payload, &trig); err != nil {
		t.Fatalf("unmarshal trigger: %v", err)
	}
	if trig.From != runpkg.AcceptanceReparkedFromFailedC || trig.AccID != acc.ID.String() || trig.ReviewID != "" {
		t.Errorf("trigger = %+v, want acceptance_reparked_from=failed_c on %s and no reparked_review_stage_id", trig, acc.ID)
	}

	// --- Category A: no fix-up offered, the NOTE stays, the server refuses. ---
	runA, implA, _, _ := seed(runpkg.FailureA)
	for _, a := range statusActions(runA) {
		if strings.HasPrefix(a, "fishhawk_fixup_stage:") {
			t.Errorf("category A next_actions offer a fix-up: %v", a)
		}
	}
	if _, got := driveActions(runA); strings.Contains(strings.Join(got, ","), "fishhawk_fixup_stage") {
		t.Errorf("category A drive_run next_actions offer a fix-up: %v", got)
	}
	if hint := getReviewActionHint(t, ctx, session, runA); hint == nil || !strings.Contains(hint.Message, gateNote) {
		t.Errorf("category A review_action_hint = %+v, want the %q NOTE", hint, gateNote)
	}
	resA, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "fishhawk_fixup_stage", Arguments: map[string]any{
		"stage_id": implA.ID.String(), "operator_concern": "make the preview server boot", "reason": "category A",
	}})
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	if !resA.IsError || !strings.Contains(toolContentString(t, resA), "fixup_not_applicable") {
		t.Errorf("category A fix-up = %s, want a fixup_not_applicable refusal", toolContentString(t, resA))
	}
}

// Read only the fields under test. The expectation comes from the submitted
// IDs and the trigger envelope, independently of both transport projections.
type routeLink struct {
	StageID  string `json:"stage_id"`
	Sequence int64  `json:"trigger_sequence"`
}

type routeRef struct {
	routeLink
	Phase     string `json:"phase"`
	Kind      string `json:"actor_kind"`
	Subject   string `json:"actor_subject"`
	Delegated string `json:"delegated"`
}

type observedRoute struct {
	routeRef
	Type  string   `json:"stage_type"`
	State string   `json:"stage_state"`
	IDs   []string `json:"concern_ids"`
}

type routeObservation struct {
	Warning string          `json:"fixup_warning"`
	Routes  []observedRoute `json:"fixup_routes"`
}

type routeRow struct {
	ID       string     `json:"id"`
	State    string     `json:"state"`
	Stored   string     `json:"stored_state"`
	RoutedBy *routeLink `json:"routed_by"`
}

type routeGate struct {
	routeObservation
	Readiness *routeObservation `json:"merge_readiness"`
	Open      []routeRow        `json:"open"`
	Settled   []routeRow        `json:"settled"`
}

type routeRun struct {
	routeObservation
	Concerns struct {
		Open  *int       `json:"open"`
		Items []routeRow `json:"items"`
	} `json:"concerns"`
}

type routeStatus struct {
	Actions  *routeObservation `json:"next_actions"`
	Run      routeRun          `json:"run"`
	Elisions struct {
		Budget int    `json:"budget"`
		Source string `json:"budget_source"`
	} `json:"elisions"`
}

// The SDK supplies a separate visible content channel. toolContentString
// concatenates the two, which could mask a warning lost from one of them.
func routeTool(t *testing.T, ctx context.Context, cs *mcp.ClientSession, name string, args map[string]any, dst any) int {
	t.Helper()
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatal(err)
	}
	var visible any
	var text strings.Builder
	for _, block := range res.Content {
		if part, ok := block.(*mcp.TextContent); ok {
			text.WriteString(part.Text)
		}
	}
	if res.IsError || json.Unmarshal([]byte(text.String()), &visible) != nil || !reflect.DeepEqual(visible, res.StructuredContent) {
		t.Fatalf("%s failed or visible JSON differs from structuredContent: %s", name, text.String())
	}
	decodeStructured(t, res, dst)
	encoded, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	return max(text.Len(), len(encoded))
}

// The same observation must reach the run, gate, optional readiness and
// next_actions. nil means the first attempt or a settled pass.
func readRouteViews(t *testing.T, ctx context.Context, base, token string, id uuid.UUID, cs *mcp.ClientSession, want *observedRoute, pr bool) (routeRun, routeGate) {
	t.Helper()
	var run routeRun
	var gate routeGate
	getRunJSON(t, ctx, base, token, id, &run)
	fixupHTTP(t, ctx, base+"/v0/runs/"+id.String()+"/gate-view", token, "", nil, 200, &gate)
	var tool struct {
		Gate routeGate `json:"gate_view"`
	}
	routeTool(t, ctx, cs, "fishhawk_get_gate_view", map[string]any{"run_id": id.String()}, &tool)
	var status routeStatus
	routeTool(t, ctx, cs, "fishhawk_get_run_status", map[string]any{"run_id": id.String(), "audit_limit": 1}, &status)
	// REST emits an empty array for zero open concerns. The MCP status
	// mirror omits that empty items field while retaining the count.
	if !reflect.DeepEqual(gate, tool.Gate) || run.Concerns.Open == nil || !reflect.DeepEqual(run.Concerns.Open, status.Run.Concerns.Open) ||
		run.Concerns.Items == nil || (len(run.Concerns.Items) == 0 && status.Run.Concerns.Items != nil) ||
		!slices.EqualFunc(run.Concerns.Items, status.Run.Concerns.Items, func(a, b routeRow) bool { return reflect.DeepEqual(a, b) }) {
		t.Fatalf("HTTP/MCP gate or run concern disagreement: gate=%+v MCP=%+v run=%+v MCP=%+v", gate, tool.Gate, run.Concerns, status.Run.Concerns)
	}
	if (gate.Readiness != nil) != pr || (pr && !reflect.DeepEqual(*gate.Readiness, gate.routeObservation)) {
		t.Fatalf("PR=%v readiness=%+v gate=%+v", pr, gate.Readiness, gate.routeObservation)
	}
	if !reflect.DeepEqual(run.routeObservation, gate.routeObservation) || !reflect.DeepEqual(status.Actions, &gate.routeObservation) {
		t.Fatalf("run=%+v gate=%+v next_actions=%+v", run.routeObservation, gate.routeObservation, status.Actions)
	}
	if want == nil {
		if gate.Warning != "" || gate.Routes != nil {
			t.Fatalf("unexpected fix-up on clean read: %+v", gate.routeObservation)
		}
	} else if !reflect.DeepEqual(gate.Routes, []observedRoute{*want}) || !strings.Contains(gate.Warning, "WARNING") ||
		!strings.Contains(gate.Warning, want.StageID) || !strings.Contains(gate.Warning, want.Subject) ||
		!strings.Contains(gate.Warning, fmt.Sprintf("trigger %d", want.Sequence)) || !strings.Contains(gate.Warning, want.Delegated) ||
		!strings.Contains(gate.Warning, "move the head") || !strings.Contains(gate.Warning, "Wait for settlement") ||
		!strings.Contains(gate.Warning, "refresh and verify the PR head") || !strings.Contains(gate.Warning, "gate-view") ||
		(want.Phase == "queued" && !strings.Contains(gate.Warning, "Dispatch")) {
		t.Fatalf("gate=%+v, want warning and route %+v", gate.routeObservation, want)
	}
	return run, gate
}

// GET when body is empty, otherwise POST the supplied bytes unchanged.
func fixupHTTP(t *testing.T, ctx context.Context, url, bearer, body string, headers map[string]string, status int, dst any) {
	t.Helper()
	method := http.MethodGet
	if body != "" {
		method = http.MethodPost
	}
	req, err := http.NewRequestWithContext(ctx, method, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != status {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("%s %s: got %d, want %d: %s", method, url, resp.StatusCode, status, b)
	}
	if dst != nil {
		if err := json.NewDecoder(resp.Body).Decode(dst); err != nil {
			t.Fatal(err)
		}
	}
}

func triggerLink(t *testing.T, ctx context.Context, au audit.Repository, runID, stageID uuid.UUID) routeLink {
	t.Helper()
	entries, err := au.ListForRunByCategory(ctx, runID, server.CategoryStageFixupTriggered)
	if err != nil || len(entries) != 1 || entries[0].Sequence <= 0 ||
		entries[0].StageID == nil || *entries[0].StageID != stageID {
		t.Fatalf("trigger rows=%v err=%v", entries, err)
	}
	return routeLink{stageID.String(), entries[0].Sequence}
}

func checkRouteHistory(t *testing.T, ctx context.Context, base, token string, id uuid.UUID, want observedRoute, settled bool) {
	t.Helper()
	var history struct {
		Items []struct {
			Category string `json:"category"`
			Sequence int64  `json:"sequence"`
			StageID  string `json:"stage_id"`
			Kind     string `json:"actor_kind"`
			Subject  string `json:"actor_subject"`
			Payload  struct {
				IDs       []string `json:"concern_ids"`
				Delegated string   `json:"delegated"`
				Auth      string   `json:"auth_method"`
			} `json:"payload"`
		} `json:"items"`
	}
	fixupHTTP(t, ctx, base+"/v0/runs/"+id.String()+"/audit", token, "", nil, 200, &history)
	var triggers, outcomes int
	for _, e := range history.Items {
		switch e.Category {
		case server.CategoryStageFixupTriggered:
			triggers++
			if e.StageID != want.StageID || e.Sequence != want.Sequence || e.Kind != want.Kind || e.Subject != want.Subject ||
				e.Payload.Delegated != want.Delegated || !slices.Equal(e.Payload.IDs, want.IDs) {
				t.Fatalf("trigger=%+v, want %+v", e, want)
			}
		case "fixup_no_changes":
			outcomes++
			if e.StageID != want.StageID || e.Sequence <= want.Sequence || e.Payload.Auth != "ed25519" {
				t.Fatalf("wrong settlement %+v for %+v", e, want)
			}
		}
	}
	if triggers != 1 || outcomes > 1 || (outcomes == 1) != settled {
		t.Fatalf("settled=%v: trigger count %d, no-change count %d", settled, triggers, outcomes)
	}
}

func TestE2E_Fixup_RouteWarningThroughSettlement(t *testing.T) {
	t.Parallel()
	fx := newFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), timescale.D(60*time.Second))
	defer cancel()
	if _, err := fx.runRepo.TransitionRun(ctx, fx.runID, runpkg.StateRunning); err != nil {
		t.Fatal(err)
	}
	if _, err := fx.runRepo.SetRunPullRequestURL(ctx, fx.runID, "https://github.com/kuhlman-labs/fishhawk/pull/5762"); err != nil {
		t.Fatal(err)
	}
	forge := &vouchHeadForge{prHead: strings.Repeat("2", 40)}
	srv, au, cr, stage, rows := newConcernFixupServer(t, ctx, fx, 12, 48, func(cfg *server.Config) { cfg.GitHub = forge.client(t) })
	writer := connectMCPClient(t, ctx, fx.mcpBinary, fx.operatorTok, srv.URL)
	readerToken, err := fx.apitokenRepo.Issue(ctx, "github:other-reader", []string{"read:runs", "read:audit"})
	if err != nil {
		t.Fatal(err)
	}
	token := readerToken.PlainText
	reader := connectMCPClient(t, ctx, fx.mcpBinary, token, srv.URL)
	_, step, _ := strings.Cut(reader.InitializeResult().Instructions, "\n7. ")
	prefix, _, found := strings.Cut(step, "Approve the PR")
	if !found || !strings.Contains(prefix, "fishhawk_get_gate_view") || !strings.Contains(prefix, "Queued or running") || !strings.Contains(prefix, "settle") ||
		!strings.Contains(prefix, "refresh and verify") || strings.Contains(prefix, "gh pr review --approve") {
		t.Fatalf("stdio initialization missing pre-approval gate check: %s", prefix)
	}

	var ids []string
	for _, i := range []int{10, 2, 7, 1, 6, 5, 4, 0, 8, 9, 3} {
		ids = append(ids, rows[i].ID.String())
	}
	var result map[string]any
	callTool(t, ctx, writer, "fishhawk_fixup_stage", map[string]any{"stage_id": stage.ID.String(), "concern_ids": ids, "reason": "route in review order"}, &result)
	route := observedRoute{
		routeRef: routeRef{routeLink: triggerLink(t, ctx, au, fx.runID, stage.ID), Kind: "user", Subject: "brett@e2e-test", Phase: "queued"},
		Type:     "implement", State: "pending", IDs: ids,
	}
	check := func(waived, settled bool) {
		t.Helper()
		checkRouteHistory(t, ctx, srv.URL, token, fx.runID, route, settled)
		want := &route
		if settled {
			want = nil
		}
		run, gate := readRouteViews(t, ctx, srv.URL, token, fx.runID, reader, want, true)
		var ledger struct {
			Items []routeRow `json:"items"`
		}
		fixupHTTP(t, ctx, srv.URL+"/v0/runs/"+fx.runID.String()+"/concerns?state=all", token, "", nil, 200, &ledger)
		states := map[string]string{rows[11].ID.String(): "raised"}
		links := map[string]*routeLink{}
		for _, id := range ids {
			states[id] = "addressed_pending"
			if !settled {
				links[id] = &route.routeLink
			}
		}
		if waived {
			states[ids[0]] = "waived"
			delete(links, ids[0])
		}
		for surface, items := range map[string][]routeRow{"ledger": ledger.Items, "gate": slices.Concat(gate.Open, gate.Settled), "run": run.Concerns.Items} {
			seen := map[string]bool{}
			for _, row := range items {
				var link *routeLink
				if surface != "ledger" {
					link = links[row.ID]
				}
				if seen[row.ID] || states[row.ID] == "" || states[row.ID] != row.State || row.Stored != "" || !reflect.DeepEqual(row.RoutedBy, link) {
					t.Fatalf("%s row=%+v link=%+v, want %s link=%+v", surface, row, row.RoutedBy, states[row.ID], link)
				}
				seen[row.ID] = true
			}
			n := len(rows)
			if surface == "run" && waived {
				n--
			}
			if len(seen) != n || (surface == "run" && (waived && seen[ids[0]] ||
				*run.Concerns.Open != n || len(gate.Open) != n || len(gate.Settled) != len(rows)-n)) {
				t.Fatalf("%s membership=%v, want %d", surface, seen, n)
			}
		}
	}
	waive := func(id string, hit bool) {
		t.Helper()
		const reason = "accepted in this review"
		var out struct {
			Concern struct {
				routeRow
				Warning string     `json:"fixup_warning"`
				Refs    []routeRef `json:"fixup_refs"`
			} `json:"concern"`
		}
		routeTool(t, ctx, writer, "fishhawk_waive_concern", map[string]any{"concern_id": id, "reason": reason, "judgement": "tradeoff", "tradeoff_cost": "left for later"}, &out)
		got := out.Concern
		if got.ID != id || got.State != "waived" || (hit && (!strings.Contains(got.Warning, route.StageID) || !reflect.DeepEqual(got.Refs, []routeRef{route.routeRef}))) ||
			(!hit && (got.Warning != "" || got.Refs != nil)) {
			t.Fatalf("waive hit=%v: %+v", hit, got)
		}
		saved, err := cr.GetByIDs(ctx, []uuid.UUID{uuid.MustParse(id)})
		intents, auditErr := au.ListForRunByCategory(ctx, fx.runID, server.CategoryConcernWaived)
		var intent struct {
			ConcernID string `json:"concern_id"`
		}
		if err != nil || len(saved) != 1 || saved[0].State != concern.StateWaived || saved[0].StateReason != reason ||
			auditErr != nil || len(intents) == 0 || json.Unmarshal(intents[len(intents)-1].Payload, &intent) != nil || intent.ConcernID != id {
			t.Fatalf("waiver did not persist: row=%v error=%v intent=%+v error=%v", saved, err, intent, auditErr)
		}
	}
	check(false, false)
	waive(ids[0], true)
	check(true, false)
	for _, state := range []runpkg.StageState{runpkg.StageStateDispatched, runpkg.StageStateRunning} {
		if _, err := fx.runRepo.TransitionStage(ctx, stage.ID, state, nil); err != nil {
			t.Fatal(err)
		}
	}
	route.State, route.Phase = "running", "running"
	check(true, false)
	reportFixupNoChangesViaBackend(t, ctx, fx, stage.ID, "run/branch")
	check(true, true)
	waive(rows[11].ID.String(), false)
}

// Sessionless /mcp authenticates each tools/list and tools/call separately.
type previewBearer string

func (token previewBearer) RoundTrip(req *http.Request) (*http.Response, error) {
	r := req.Clone(req.Context())
	r.Header.Set("Authorization", "Bearer "+string(token))
	return http.DefaultTransport.RoundTrip(r)
}

func previewRouteClient(t *testing.T, ctx context.Context, base, token string) *mcp.ClientSession {
	t.Helper()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "preview", Version: "1"}, nil).Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint: base + "/mcp", HTTPClient: &http.Client{Transport: previewBearer(token)}, DisableStandaloneSSE: true, MaxRetries: -1,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	tools := map[string]string{}
	for tool, err := range cs.Tools(ctx, nil) {
		if err != nil {
			t.Fatal(err)
		}
		tools[tool.Name] = strings.ToLower(strings.Join(strings.Fields(tool.Description), " "))
	}
	for name, action := range map[string]string{
		"fishhawk_get_gate_view":  "before you approve the pull request",
		"fishhawk_get_run_status": "before approving or reapproving",
		"fishhawk_merge_run":      "gh pr review --approve",
		"fishhawk_vouch_commit":   "re-approve the vouched head",
	} {
		prefix, _, found := strings.Cut(tools[name], action)
		if !found || !strings.Contains(prefix, "fishhawk_get_gate_view") || !strings.Contains(prefix, "queued or running") ||
			!strings.Contains(prefix, "wait") || !strings.Contains(prefix, "settle") || !strings.Contains(prefix, "refresh and verify") {
			t.Fatalf("preview tools/list missing gate guidance before %q in %s", action, name)
		}
	}
	return cs
}

// The budget reader uses InitializeParams. Negotiate over stdio against
// the same preview run, separately from the sessionless HTTP tool calls.
func checkPreviewBudget(t *testing.T, ctx context.Context, fx *e2eFixture, base, token string, id uuid.UUID, warning string) {
	t.Helper()
	const limit = 4096
	au := audit.NewPostgresRepository(fx.pool)
	for i := range 20 {
		appendPreviewLedger(t, ctx, au, id, "cost_recorded", map[string]any{"index": i, "note": strings.Repeat("x", 400)})
	}
	cmd := exec.CommandContext(ctx, fx.mcpBinary)
	cmd.Env = append(os.Environ(), "FISHHAWK_API_TOKEN="+token, "FISHHAWK_BACKEND_URL="+base)
	caps := &mcp.ClientCapabilities{Extensions: map[string]any{"fishhawk/tool-result-limit": map[string]any{"bytes": limit}}}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "bounded", Version: "1"}, &mcp.ClientOptions{Capabilities: caps}).Connect(ctx, &mcp.CommandTransport{Command: cmd}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	var out routeStatus
	size := routeTool(t, ctx, cs, "fishhawk_get_run_status", map[string]any{"run_id": id.String(), "audit_limit": 50}, &out)
	if size > limit || out.Elisions.Budget != limit || out.Elisions.Source != "advertised" || out.Actions == nil || out.Actions.Warning != warning {
		t.Fatalf("bounded status: bytes=%d elisions=%+v actions=%+v", size, out.Elisions, out.Actions)
	}
}

func TestE2E_Fixup_PreviewRouteLifecycle(t *testing.T) {
	t.Parallel()
	fx := newFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), timescale.D(180*time.Second))
	defer cancel()
	au := audit.NewPostgresRepository(fx.pool)
	artifacts := artifact.NewPostgresRepository(fx.pool)
	approvals := approval.NewPostgresRepository(fx.pool)
	srv := httptest.NewUnstartedServer(nil)
	srv.Config.Handler = server.New(server.Config{
		Addr:    srv.Listener.Addr().String(),
		RunRepo: fx.runRepo, AuditRepo: au, ArtifactRepo: artifacts, ApprovalRepo: approvals,
		SigningRepo: signing.NewPostgresRepository(fx.pool), MCPTokenRepo: fx.mcpTokenRepo,
		ConcernRepo: concern.NewPostgresRepository(fx.pool),
		DevFixtures: devfixtures.NewApplier(devfixtures.Deps{Runs: fx.runRepo, Audit: au, Artifacts: artifacts, Approvals: approvals, Now: time.Now}),
		MCPServerFactory: func(url, token string) *mcp.Server {
			return mcpserver.NewServer(mcpserver.Config{BackendURL: url, APIToken: token, HTTPTransport: true})
		},
	}).Handler()
	srv.Start()
	t.Cleanup(srv.Close)
	var result devfixtures.Result
	fixupHTTP(t, ctx, srv.URL+"/v0/dev/fixtures", "", `{"scenario":"implement-running"}`, nil, 201, &result)
	for _, tc := range []struct {
		key, stage, state, phase, kind, subject, rule string
		count, series                                 int
	}{
		{"with-running-fixup", "fixup-running", "running", "running", "agent", "operator-agent/campaign", "convergent_concerns", 11, 1},
		{"with-queued-fixup", "fixup-queued", "pending", "queued", "user", "github:preview-operator", "", 10, 2},
		{key: "target-run", stage: "implement"},
	} {
		t.Run(tc.key, func(t *testing.T) {
			run := result.Runs[tc.key]
			root := srv.URL + "/v0/runs/" + run.ID.String()
			stage := run.Stages[tc.stage]
			var key struct {
				Private string `json:"private_key"`
			}
			fixupHTTP(t, ctx, root+"/signing-key", "", "{}", nil, 201, &key)
			signed := func(path, body string, status int, dst any) {
				t.Helper()
				var sign struct {
					Signature string `json:"signature"`
				}
				fixupHTTP(t, ctx, srv.URL+"/v0/dev/sign", "", body, map[string]string{"X-Fishhawk-Dev-Private-Key": key.Private}, 200, &sign)
				fixupHTTP(t, ctx, root+path, "", body, map[string]string{"X-Fishhawk-Signature": sign.Signature}, status, dst)
			}
			var issued struct {
				Token string `json:"token"`
			}
			signed("/mcp-token", "{}", 201, &issued)
			token := issued.Token
			cs := previewRouteClient(t, ctx, srv.URL, token)
			report := "/pull-request?stage_id=" + stage.String()
			if tc.key == "target-run" {
				readRouteViews(t, ctx, srv.URL, token, run.ID, cs, nil, false)
				// #4426 uses only this fresh first attempt. No fix-up is ever sent to it.
				signed(report, `{"outcome":"failed","category":"C","reason":"runner_lost"}`, 200, nil)
				var parked struct {
					State string `json:"state"`
				}
				getRunJSON(t, ctx, srv.URL, token, run.ID, &parked)
				var stages struct {
					Items []struct {
						ID       uuid.UUID `json:"id"`
						State    string    `json:"state"`
						Category string    `json:"failure_category"`
					} `json:"items"`
				}
				fixupHTTP(t, ctx, root+"/stages", token, "", nil, 200, &stages)
				st := stages.Items
				if parked.State != "running" || len(st) != 4 || st[1].ID != stage || st[1].State != "failed" || st[1].Category != "C" ||
					st[2].ID != run.Stages["acceptance"] || st[2].State != "pending" {
					t.Fatalf("first-attempt park: run=%s stages=%+v", parked.State, st)
				}
				return
			}
			route := observedRoute{
				routeRef: routeRef{routeLink: triggerLink(t, ctx, au, run.ID, stage), Kind: tc.kind, Subject: tc.subject, Delegated: tc.rule, Phase: tc.phase},
				Type:     "implement", State: tc.state,
			}
			for i := 1; i <= tc.count; i++ {
				route.IDs = append(route.IDs, fmt.Sprintf("5762%04d-0000-4000-8000-%012d", tc.series, i))
			}
			route.IDs[0], route.IDs[tc.count-1] = route.IDs[tc.count-1], route.IDs[0]
			checkRouteHistory(t, ctx, srv.URL, token, run.ID, route, false)
			_, gate := readRouteViews(t, ctx, srv.URL, token, run.ID, cs, &route, false)
			if len(gate.Open)+len(gate.Settled) != 0 {
				t.Fatal("audit-only fixture invented dispositions")
			}
			if tc.phase == "running" {
				checkPreviewBudget(t, ctx, fx, srv.URL, token, run.ID, gate.Warning)
				signed(report, `{"outcome":"fixup_no_changes","branch":"preview","base_sha":"2222222222222222222222222222222222222222"}`, 200, nil)
				checkRouteHistory(t, ctx, srv.URL, token, run.ID, route, true)
				readRouteViews(t, ctx, srv.URL, token, run.ID, cs, nil, false)
			}
		})
	}
}
