package mcpe2e_test

import (
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/githubclient"
	"github.com/kuhlman-labs/fishhawk/backend/internal/orchestrator"
	"github.com/kuhlman-labs/fishhawk/backend/internal/planreview"
	runpkg "github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/server"
	"github.com/kuhlman-labs/fishhawk/backend/internal/signing"
	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
)

// vouchHeadForge is the httptest GitHub the vouch probe compares against:
// compares maps "base...head" to the commit list; an unstubbed compare 404s.
// prHead is the run's live pull-request head the probe's live-head rung reads.
type vouchHeadForge struct {
	mu                         sync.Mutex
	compares                   map[string][]string
	prHead                     string
	headRepo, headRef, baseRef string
	parents                    [2]string
	baseTip                    string
	reads                      []string
}

type vouchHeadTokens struct{}

func (vouchHeadTokens) Token(context.Context, int64) (string, error) { return "ghs_vouch", nil }

func (g *vouchHeadForge) client(t *testing.T) *githubclient.Client {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /repos/{owner}/{repo}/compare/{basehead}", func(w http.ResponseWriter, r *http.Request) {
		commits, ok := g.compares[r.PathValue("basehead")]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		type c struct {
			SHA string `json:"sha"`
		}
		body := struct {
			Commits []c `json:"commits"`
		}{Commits: []c{}}
		for _, sha := range commits {
			body.Commits = append(body.Commits, c{SHA: sha})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(body)
	})
	mux.HandleFunc("GET /repos/{owner}/{repo}/pulls/{number}", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"node_id":"PR_vouch","state":"open","head":{"sha":%q,"ref":%q,"repo":{"full_name":%q}},"base":{"ref":%q}}`,
			g.prHead, g.headRef, g.headRepo, g.baseRef)
	})
	mux.HandleFunc("GET /repos/{owner}/{repo}/git/commits/{sha}", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, `{"sha":%q,"tree":{"sha":"eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"},"parents":[{"sha":%q},{"sha":%q}]}`,
			g.prHead, g.parents[0], g.parents[1])
	})
	// Both the trusted and retargeted branches have convincing ancestry.
	// The request trace must show no lookup of either after a retarget.
	mux.HandleFunc("GET /repos/{owner}/{repo}/git/ref/heads/{branch...}", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, `{"object":{"sha":%q}}`, g.baseTip)
	})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		g.reads = append(g.reads, r.URL.Path)
		g.mu.Unlock()
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return &githubclient.Client{
		BaseURL: srv.URL,
		Tokens:  vouchHeadTokens{},
		HTTP:    &http.Client{Timeout: timescale.D(10 * time.Second)},
		AppJWT:  func() (string, error) { return "ghs_jwt", nil },
	}
}

func (g *vouchHeadForge) backend(t *testing.T, fx *e2eFixture, auditRepo audit.Repository) *httptest.Server {
	t.Helper()
	srv := server.New(server.Config{
		Addr:         "127.0.0.1:0",
		RunRepo:      fx.runRepo,
		AuditRepo:    auditRepo,
		SigningRepo:  signing.NewPostgresRepository(fx.pool),
		APITokenRepo: fx.apitokenRepo,
		GitHub:       g.client(t),
	})
	httpSrv := httptest.NewServer(srv.Handler())
	t.Cleanup(httpSrv.Close)
	return httpSrv
}

func newVouchFixupRun(t *testing.T, ctx context.Context, fx *e2eFixture, auditRepo audit.Repository, repo, number string) (*runpkg.Run, *runpkg.Stage) {
	t.Helper()
	inst := int64(4856)
	requiresCharter := false
	runRow, err := fx.runRepo.CreateRun(ctx, runpkg.CreateRunParams{
		Repo: repo, WorkflowID: "feature_change", WorkflowSHA: "deadbeef",
		TriggerSource: runpkg.TriggerCLI, InstallationID: &inst, RequiresCharter: &requiresCharter,
	})
	if err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	// The probe advances only the run's live pull-request head (#4856).
	if _, err := fx.runRepo.SetRunPullRequestURL(ctx, runRow.ID, "https://github.com/"+repo+"/pull/"+number); err != nil {
		t.Fatalf("SetRunPullRequestURL: %v", err)
	}
	stage, err := fx.runRepo.CreateStage(ctx, runpkg.CreateStageParams{
		RunID: runRow.ID, Sequence: 1, Type: runpkg.StageTypeImplement,
		ExecutorKind: runpkg.ExecutorAgent, ExecutorRef: "fishhawk/runner@v1", RequiresApproval: true,
	})
	if err != nil {
		t.Fatalf("CreateStage: %v", err)
	}
	parkAtGate(t, ctx, fx.runRepo, stage.ID)
	seedImplementReview(t, ctx, auditRepo, runRow.ID, stage.ID,
		planreview.Concern{Severity: planreview.SeverityMedium, Category: "scope", Note: "address the drift"})
	return runRow, stage
}

// TestE2E_VouchCommit_AdvancesFixupExpectedHead pins the #4856 seam end to
// end: the real fishhawk-mcp binary calls fishhawk_vouch_commit, the real
// handler probes the forge and writes the Postgres audit row, the real
// fishhawk_fixup_stage re-opens the stage, and the prompt-render wire walks the
// chain. A verified fast-forward vouch of V over the recorded head H (the run
// 3a390a2e shape: H is an acceptance_scenarios_pushed head) makes
// fixup_expected_head_sha V; when the forge reports V is NOT a fast-forward of
// H the vouch is recorded membership-only and the expectation stays H. This
// crosses MCP request, HTTP handler, forge probe, audit persistence, the walk
// and the prompt wire.
func TestE2E_VouchCommit_AdvancesFixupExpectedHead(t *testing.T) {
	t.Parallel()
	const (
		recordedHead = "8888888888888888888888888888888888888888"
		vouchedTip   = "9999999999999999999999999999999999999999"
		foreign      = "aaaaaaaa00000000000000000000000000000000"
	)
	tests := []struct {
		name         string
		behind       []string
		wantAdvanced bool
		wantHead     string
	}{
		{"fast-forward advances to the vouched tip", []string{}, true, vouchedTip},
		{"not a fast-forward keeps the recorded head", []string{foreign}, false, recordedHead},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			fx := newFixture(t)
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()

			forge := &vouchHeadForge{compares: map[string][]string{
				vouchedTip + "..." + recordedHead: tt.behind,
				recordedHead + "..." + vouchedTip: {vouchedTip},
			}, prHead: vouchedTip, headRef: "run/branch", baseRef: "main"}
			auditRepo := audit.NewPostgresRepository(fx.pool)
			httpSrv := forge.backend(t, fx, auditRepo)
			runRow, stage := newVouchFixupRun(t, ctx, fx, auditRepo, "kuhlman-labs/fishhawk", "4856")
			seedReportedHead(t, ctx, auditRepo, runRow.ID, stage.ID, "acceptance_scenarios_pushed", recordedHead, time.Now().Add(-1*time.Hour).UTC())

			session := connectMCPClient(t, ctx, fx.mcpBinary, fx.operatorTok, httpSrv.URL)
			res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "fishhawk_vouch_commit", Arguments: map[string]any{
				"run_id": runRow.ID.String(), "sha": vouchedTip, "reason": "operator remediation commit",
			}})
			if err != nil {
				t.Fatalf("CallTool fishhawk_vouch_commit: %v", err)
			}
			if res.IsError {
				t.Fatalf("vouch returned error: %s", toolContentString(t, res))
			}
			var vouchOut struct {
				Result struct {
					RecordedHeadAdvanced    bool   `json:"recorded_head_advanced"`
					RecordedHeadAdvanceNote string `json:"recorded_head_advance_note"`
				} `json:"result"`
			}
			raw, _ := json.Marshal(res.StructuredContent)
			if err := json.Unmarshal(raw, &vouchOut); err != nil {
				t.Fatalf("decode vouch result %s: %v", raw, err)
			}
			if vouchOut.Result.RecordedHeadAdvanced != tt.wantAdvanced {
				t.Errorf("recorded_head_advanced = %v, want %v (note %q)", vouchOut.Result.RecordedHeadAdvanced, tt.wantAdvanced, vouchOut.Result.RecordedHeadAdvanceNote)
			}

			res, err = session.CallTool(ctx, &mcp.CallToolParams{Name: "fishhawk_fixup_stage", Arguments: map[string]any{
				"stage_id": stage.ID.String(), "concerns": []int{0},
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
			if promptOut.FixupExpectedHeadSHA != tt.wantHead {
				t.Errorf("prompt fixup_expected_head_sha = %q, want %q", promptOut.FixupExpectedHeadSHA, tt.wantHead)
			}
		})
	}
}

// TestE2E_VouchCommit_HandBaseMerge crosses the real stdio, HTTP and Postgres
// boundaries. Only the PR target changes in the refusal cases. The same pair
// of clean rebases can be followed only from the verified P -> V edge.
func TestE2E_VouchCommit_HandBaseMerge(t *testing.T) {
	t.Parallel()
	const (
		repo    = "example/widgets"
		base    = "release/x"
		prior   = "ab209cc700000000000000000000000000000000"
		vouched = "4d9b193c00000000000000000000000000000000"
		first   = "8c454d3e00000000000000000000000000000000"
		second  = "2d08c3a800000000000000000000000000000000"
		parent  = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		tip     = "cccccccccccccccccccccccccccccccccccccccc"
		reason  = "reviewed consolidated base merge"
	)
	for _, tc := range []struct {
		name, target      string
		rebased, advanced bool
		wantHead          string
	}{
		{"stable", base, false, true, vouched},
		{"pre-retarget", "release/y", false, false, prior},
		{"stable-rebased", base, true, true, second},
		{"pre-retarget-rebased", "release/y", true, false, prior},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fx := newFixture(t)
			ctx, cancel := context.WithTimeout(t.Context(), timescale.D(time.Minute))
			defer cancel()
			au := audit.NewPostgresRepository(fx.pool)
			run, stage := newVouchFixupRun(t, ctx, fx, au, repo, "5943")
			branch := orchestrator.ConsolidatedBranch(run.ID)
			seedVouchParent(t, ctx, fx, au, run, branch, base)
			seedReportedHead(t, ctx, au, run.ID, stage.ID, "fixup_pushed", prior, time.Now().UTC())

			forge := &vouchHeadForge{
				prHead: vouched, headRepo: repo, headRef: branch, baseRef: tc.target,
				parents: [2]string{prior, parent}, baseTip: tip,
				compares: map[string][]string{
					vouched + "..." + prior: {},
					prior + "..." + vouched: {parent, vouched},
					prior + "..." + tip:     {parent, tip},
				},
			}
			srv := forge.backend(t, fx, au)
			session := connectMCPClient(t, ctx, fx.mcpBinary, fx.operatorTok, srv.URL)
			res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "fishhawk_vouch_commit", Arguments: map[string]any{
				"run_id": run.ID.String(), "sha": vouched, "reason": reason,
			}})
			if err != nil || res.IsError {
				t.Fatalf("fishhawk_vouch_commit: %v, result %+v", err, res)
			}
			var out struct {
				Result       map[string]any `json:"result"`
				ApprovalNote string         `json:"approval_note"`
			}
			decodeStructured(t, res, &out)
			wantRow := map[string]any{"run_id": run.ID.String(), "vouched_sha": vouched, "reason": reason}
			wantResult := maps.Clone(wantRow)
			wantResult["recorded_head_advanced"] = tc.advanced
			wantResult["audit_check_republished"] = false // no publisher
			const prefix = "/repos/" + repo
			const pr = prefix + "/pulls/5943"
			const ref = prefix + "/git/ref/heads/" + base
			wantReads := []string{
				pr, prefix + "/compare/" + vouched + "..." + prior,
				prefix + "/compare/" + prior + "..." + vouched, prefix + "/git/commits/" + vouched,
			}
			if tc.advanced {
				wantRow["prior_head_sha"] = prior
				wantRow["head_advance_verified"] = true
				wantReads = append(wantReads, ref, prefix+"/compare/"+prior+"..."+tip, ref, pr)
			} else {
				note, _ := out.Result["recorded_head_advance_note"].(string)
				if !strings.Contains(note, "fork or retarget") {
					t.Errorf("want retarget refusal, got %q", note)
				}
				wantResult["recorded_head_advance_note"] = note
			}
			if !maps.Equal(out.Result, wantResult) || out.ApprovalNote == "" {
				t.Errorf("vouch response %+v, want %+v and approval_note", out, wantResult)
			}
			forge.mu.Lock()
			reads := slices.Clone(forge.reads)
			forge.mu.Unlock()
			if !slices.Equal(reads, wantReads) {
				t.Errorf("forge reads = %v, want %v", reads, wantReads)
			}
			rows, err := au.ListForRunByCategory(ctx, run.ID, server.CategoryOperatorCommitVouched)
			if err != nil || len(rows) != 1 || rows[0].ActorKind == nil || *rows[0].ActorKind != audit.ActorUser {
				t.Fatalf("want one operator vouch, got %+v, err %v", rows, err)
			}
			var row map[string]any
			if err := json.Unmarshal(rows[0].Payload, &row); err != nil || !maps.Equal(row, wantRow) {
				t.Errorf("persisted vouch %s, err %v, want %v", rows[0].Payload, err, wantRow)
			}
			t.Logf("advanced=%v audit seq=%d payload=%v forge reads=%d", out.Result["recorded_head_advanced"], rows[0].Sequence, row, len(reads))

			if tc.rebased {
				appendBranchRebased(t, ctx, au, run.ID, vouched, first, first, strings.Repeat("1", 40))
				appendBranchRebased(t, ctx, au, run.ID, first, second, second, strings.Repeat("2", 40))
			}
			res, err = session.CallTool(ctx, &mcp.CallToolParams{Name: "fishhawk_fixup_stage", Arguments: map[string]any{
				"stage_id": stage.ID.String(), "concerns": []int{0},
			}})
			if err != nil || res.IsError {
				t.Fatalf("fishhawk_fixup_stage: %v, result %+v", err, res)
			}
			trigger, err := au.ListForRunByCategory(ctx, run.ID, server.CategoryStageFixupTriggered)
			if err != nil || len(trigger) != 1 || trigger[0].StageID == nil || *trigger[0].StageID != stage.ID || trigger[0].Sequence <= rows[0].Sequence {
				t.Fatalf("want one later stage_fixup_triggered for %s, got %+v, err %v", stage.ID, trigger, err)
			}
			checkVouchPrompt(t, ctx, fx, srv.URL, stage, tc.wantHead)
		})
	}
}

func seedVouchParent(t *testing.T, ctx context.Context, fx *e2eFixture, au audit.Repository, run *runpkg.Run, branch, base string) {
	t.Helper()
	idx := 0
	child, err := fx.runRepo.CreateRun(ctx, runpkg.CreateRunParams{
		Repo: run.Repo, WorkflowID: run.WorkflowID, WorkflowSHA: run.WorkflowSHA,
		TriggerSource: runpkg.TriggerCLI, InstallationID: run.InstallationID,
		DecomposedFrom: &run.ID, ParentRunID: &run.ID, SliceIndex: &idx,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, state := range []runpkg.State{runpkg.StateRunning, runpkg.StateSucceeded} {
		if _, err := fx.runRepo.TransitionRun(ctx, child.ID, state); err != nil {
			t.Fatal(err)
		}
	}
	// The ordinary slice merge seeds acceptance, the wave names the base,
	// and the later fixup_pushed supplies a distinct prior for both walks.
	record := func(category string, fields map[string]any) {
		t.Helper()
		payload, err := json.Marshal(fields)
		if err != nil {
			t.Fatal(err)
		}
		kind := audit.ActorSystem
		if _, err := au.AppendChained(ctx, audit.ChainAppendParams{
			RunID: run.ID, Timestamp: time.Now().UTC(), Category: category, ActorKind: &kind, Payload: payload,
		}); err != nil {
			t.Fatalf("append %s: %v", category, err)
		}
	}
	merge := strings.Repeat("f", 40)
	record("integration_commit_recorded", map[string]any{
		"consolidated_branch": branch, "merge_sha": merge, "slice_index": idx, "child_run_id": child.ID.String(),
	})
	record("slices_integrated", map[string]any{
		"consolidated_branch": branch, "base_ref": base, "base_sha": strings.Repeat("a", 40),
		"slice_count": 1, "child_run_ids": []string{child.ID.String()},
		"integration_commit_shas": []string{merge}, "base_fold_outcome": "already_contained",
	})
}

func checkVouchPrompt(t *testing.T, ctx context.Context, fx *e2eFixture, url string, stage *runpkg.Stage, wantHead string) {
	t.Helper()
	issued, err := signing.NewPostgresRepository(fx.pool).Issue(ctx, stage.RunID, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	msg := signing.ComputeMessage([]byte("prompt:" + stage.ID.String()))
	valid := ed25519.Sign(issued.PrivateKey, msg)
	corrupt := slices.Clone(valid)
	corrupt[0] ^= 1
	for _, tc := range []struct {
		name      string
		signature []byte
		code      string
	}{
		{"missing", nil, "signature_missing"},
		{"corrupted", corrupt, "signature_invalid"},
		{"unrelated", ed25519.Sign(fx.signingPriv, msg), "signature_invalid"},
		{"signed", valid, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, url+"/v0/stages/"+stage.ID.String()+"/prompt", nil)
			if err != nil {
				t.Fatal(err)
			}
			if tc.signature != nil {
				req.Header.Set("X-Fishhawk-Signature", hex.EncodeToString(tc.signature))
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = resp.Body.Close() }()
			var prompt struct {
				Error struct {
					Code string `json:"code"`
				} `json:"error"`
				Fixup bool   `json:"fixup"`
				Head  string `json:"fixup_expected_head_sha"`
			}
			if err := json.NewDecoder(resp.Body).Decode(&prompt); err != nil {
				t.Fatal(err)
			}
			t.Logf("prompt HTTP %d code=%s fixup=%t head=%s", resp.StatusCode, prompt.Error.Code, prompt.Fixup, prompt.Head)
			if tc.code != "" {
				if resp.StatusCode != http.StatusUnauthorized || prompt.Error.Code != tc.code {
					t.Errorf("want 401 %s, got %d %+v", tc.code, resp.StatusCode, prompt)
				}
				return
			}
			if resp.StatusCode != http.StatusOK || !prompt.Fixup || prompt.Head != wantHead {
				t.Errorf("want 200 fixup=true head=%s, got %d %+v", wantHead, resp.StatusCode, prompt)
			}
		})
	}
}
